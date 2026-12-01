// Package pitchapi reads football data from PitchAPI.
//
// Two families of tables share the package. The REST tables read the API one
// match at a time: discovery is a date range or a league-season, then one
// request per match per table. The *_bulk tables read the Data plan's export
// API instead, which builds a single Parquet file per dataset and filter — the
// only practical way to load a full history, because the REST path costs one
// request per match and the API meters requests per day.
package pitchapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet/file"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	defaultBaseURL = "https://api.pitchapi.dev/v1"
	// The REST tables need a match list; with no interval the last three days
	// are enough to refresh what changed, which is what the API's own fill
	// sweep covers.
	defaultDays   = 3
	maxLookback   = 3660 // ten years, in days
	ratePerSecond = 8.0  // Free allows 600/min (~10/s); 8/s leaves headroom
	rateBurst     = 5

	// An export is built by a background worker: seconds for a small dataset,
	// minutes for a full season of shots.
	exportPollTimeout  = 15 * time.Minute
	exportDownloadTime = 10 * time.Minute

	// A retry only ever covers a 429. Everything else is a real answer: 403
	// means the plan does not include the resource and 404 means the match was
	// never rated, and retrying either wastes the caller's quota.
	maxAttempts       = 3
	defaultRetryAfter = 5 * time.Second
	maxRetryAfter     = 60 * time.Second

	parquetBatchSize = 10000

	pricingURL = "https://pitchapi.dev/pricing"
)

// exportPollInterval is a variable so tests do not have to wait five seconds a
// poll to prove the state machine works.
var exportPollInterval = 5 * time.Second

type tableConfig struct {
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
	// dataset is the export dataset a *_bulk table reads. Empty for REST tables.
	dataset string
	// unfiltered marks the whole-table datasets (teams and players), which
	// refuse a league, season or date filter rather than ignoring one.
	unfiltered bool
}

type PitchAPISource struct {
	client  *httpclient.Client
	apiKey  string
	baseURL string
	league  string
	season  string
	days    int
}

func NewPitchAPISource() *PitchAPISource {
	return &PitchAPISource{}
}

func (s *PitchAPISource) Schemes() []string {
	return []string{"pitchapi"}
}

func (s *PitchAPISource) Connect(ctx context.Context, uri string) error {
	cfg, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.apiKey = cfg.apiKey
	s.baseURL = cfg.baseURL
	s.league = cfg.league
	s.season = cfg.season
	s.days = cfg.days
	s.client = httpclient.New(
		httpclient.WithBaseURL(cfg.baseURL),
		httpclient.WithTimeout(60*time.Second),
		// Not Authorization: every other football source in this repo is
		// bearer-authenticated, PitchAPI is not.
		httpclient.WithHeader("X-API-KEY", cfg.apiKey),
		httpclient.WithRateLimiter(ratePerSecond, rateBurst),
		// Retries are handled in do(), because the API's 429 carries a
		// Retry-After in seconds and its 403s must never be retried at all.
		httpclient.WithDisableRetry(),
		httpclient.WithDebug(config.DebugMode),
	)
	return nil
}

type uriConfig struct {
	apiKey  string
	days    int
	league  string
	season  string
	baseURL string
}

func parseURI(raw string) (uriConfig, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return uriConfig{}, fmt.Errorf("failed to parse pitchapi URI: %w", err)
	}
	if parsed.Scheme != "pitchapi" {
		return uriConfig{}, fmt.Errorf("invalid pitchapi URI: must start with pitchapi://")
	}

	values := parsed.Query()
	cfg := uriConfig{
		apiKey:  values.Get("api_key"),
		days:    defaultDays,
		league:  values.Get("league"),
		season:  values.Get("season"),
		baseURL: strings.TrimRight(values.Get("base_url"), "/"),
	}
	if cfg.apiKey == "" {
		return uriConfig{}, fmt.Errorf("invalid pitchapi URI: api_key query parameter is required")
	}
	if rawDays := values.Get("days"); rawDays != "" {
		days, err := strconv.Atoi(rawDays)
		if err != nil || days < 1 || days > maxLookback {
			return uriConfig{}, fmt.Errorf("invalid pitchapi URI: days must be an integer between 1 and %d", maxLookback)
		}
		cfg.days = days
	}
	if cfg.league != "" && !strings.HasPrefix(cfg.league, "l_") {
		return uriConfig{}, fmt.Errorf("invalid pitchapi URI: league must be an l_ id, for example l_B8x2K9")
	}
	if cfg.season != "" && !validSeason(cfg.season) {
		return uriConfig{}, fmt.Errorf("invalid pitchapi URI: season must be a year (2026) or a span (2025/2026)")
	}
	if cfg.baseURL == "" {
		cfg.baseURL = defaultBaseURL
	}
	return cfg, nil
}

func validSeason(season string) bool {
	parts := strings.Split(season, "/")
	if len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		if len(part) != 4 {
			return false
		}
		if _, err := strconv.Atoi(part); err != nil {
			return false
		}
	}
	return true
}

func (s *PitchAPISource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *PitchAPISource) HandlesIncrementality() bool {
	return true
}

func (s *PitchAPISource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	cfg, ok := tables[req.Name]
	if !ok {
		return nil, fmt.Errorf("unsupported table: %s, supported tables are: %s", req.Name, strings.Join(tableNames(), ", "))
	}

	return &source.DynamicSourceTable{
		TableName:           req.Name,
		TablePrimaryKeys:    cfg.primaryKeys,
		TableIncrementalKey: cfg.incrementalKey,
		TableStrategy:       cfg.strategy,
		// A league-season read always covers the whole season, so delete+insert
		// takes its bounds from the rows read rather than from the CLI interval.
		TableIgnoresInterval: cfg.dataset == "" && s.league != "",
		KnownSchema:          false,
		SchemaFn: func(context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("pitchapi source relies on schema inference")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, req.Name, cfg, opts)
		},
	}, nil
}

// tables is the catalogue. Order is imposed by tableNames() so the unsupported
// table error does not shuffle between builds.
var tables = map[string]tableConfig{
	"leagues": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
	},
	// teams and players are reference tables, not slices of matches: a team
	// catalogue is the same list every run. teams reads every league, so
	// replace is safe there; players is derived from the matches in the window,
	// so replacing would keep only those players and merge is the honest
	// strategy.
	"teams": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
	},
	"players": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyMerge,
	},
	// matches keeps merge: a rescheduled match changes its date, so a delete
	// over the window would leave the old row behind.
	"matches": {
		primaryKeys:    []string{"id"},
		incrementalKey: "date",
		strategy:       config.StrategyMerge,
	},
	// shots, events and match_stats are replaced day by day, so a row the
	// provider corrects or removes does not linger as merge would leave it.
	"shots": {
		primaryKeys:    []string{"match_id", "id"},
		incrementalKey: "date",
		strategy:       config.StrategyDeleteInsert,
	},
	"events": {
		primaryKeys:    []string{"match_id", "event_type", "minute", "minute_added", "team_id", "player_id"},
		incrementalKey: "date",
		strategy:       config.StrategyDeleteInsert,
	},
	"lineups": {
		primaryKeys: []string{"match_id", "team_id"},
		strategy:    config.StrategyMerge,
	},
	"player_stats": {
		primaryKeys: []string{"match_id", "player_id"},
		strategy:    config.StrategyMerge,
	},
	// "Top stats" repeats keys from the other groups, so group_name is part of the key.
	"match_stats": {
		primaryKeys:    []string{"match_id", "period", "group_name", "key"},
		incrementalKey: "date",
		strategy:       config.StrategyDeleteInsert,
	},

	// Bulk tables: one export job per read, so every one of them replaces the
	// destination. Filtering is the export API's, not ours.
	"matches_bulk": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
		dataset:     "matches",
	},
	"shots_bulk": {
		primaryKeys: []string{"match_id", "id"},
		strategy:    config.StrategyReplace,
		dataset:     "shots",
	},
	"events_bulk": {
		primaryKeys: []string{"match_id", "event_type", "minute", "minute_added", "team_id", "player_id"},
		strategy:    config.StrategyReplace,
		dataset:     "events",
	},
	"lineups_bulk": {
		primaryKeys: []string{"match_id", "team_id"},
		strategy:    config.StrategyReplace,
		dataset:     "lineups",
	},
	"player_stats_bulk": {
		primaryKeys: []string{"match_id", "player_id"},
		strategy:    config.StrategyReplace,
		dataset:     "player_stats",
	},
	"match_stats_bulk": {
		primaryKeys: []string{"match_id", "period", "key"},
		strategy:    config.StrategyReplace,
		dataset:     "match_stats",
	},
	"teams_bulk": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
		dataset:     "teams",
		unfiltered:  true,
	},
	"players_bulk": {
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
		dataset:     "players",
		unfiltered:  true,
	},
}

func tableNames() []string {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (s *PitchAPISource) read(ctx context.Context, name string, cfg tableConfig, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 1)

	go func() {
		defer close(results)
		var err error
		switch {
		case cfg.dataset != "":
			err = s.streamBulk(ctx, cfg, opts, results)
		default:
			err = s.streamREST(ctx, name, opts, results)
		}
		if err != nil {
			results <- source.RecordBatchResult{Err: err}
		}
	}()

	return results, nil
}

// ── REST tables ─────────────────────────────────────────────

func (s *PitchAPISource) streamREST(ctx context.Context, name string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[PITCHAPI] reading %s", name)

	switch name {
	case "leagues":
		return s.streamLeagues(ctx, opts, results)
	case "teams":
		return s.streamTeams(ctx, opts, results)
	case "players":
		return s.streamPlayers(ctx, opts, results)
	case "matches":
		return s.streamMatches(ctx, opts, results)
	case "shots":
		return s.streamShots(ctx, opts, results)
	case "events":
		return s.streamEvents(ctx, opts, results)
	case "lineups":
		return s.streamLineups(ctx, opts, results)
	case "player_stats":
		return s.streamPlayerStats(ctx, opts, results)
	case "match_stats":
		return s.streamMatchStats(ctx, opts, results)
	default:
		return fmt.Errorf("unsupported table: %s", name)
	}
}

func (s *PitchAPISource) streamLeagues(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var data struct {
		Leagues []map[string]any `json:"leagues"`
	}
	if err := s.get(ctx, "/leagues", nil, &data); err != nil {
		return err
	}
	return sendRows(data.Leagues, opts, results)
}

// streamTeams reads the team catalogue from the match lists rather than calling
// /teams/{id} once per team: a match summary already carries the same id, name
// and image, so 77 requests replace roughly fifteen hundred of them.
func (s *PitchAPISource) streamTeams(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	leagueIDs, err := s.leagueIDs(ctx)
	if err != nil {
		return err
	}

	seen := make(map[string]bool)
	for _, leagueID := range leagueIDs {
		matches, err := s.leagueMatches(ctx, leagueID, "all")
		if err != nil {
			// A league the catalogue lists but has no fixtures for yet answers
			// "no match data for this league"; it contributes no teams rather
			// than failing the catalogue.
			if isInvalidParameter(err) {
				config.Debug("[PITCHAPI] league %s has no matches yet", leagueID)
				continue
			}
			return err
		}
		rows := make([]map[string]any, 0, len(matches)*2)
		for i := range matches {
			for _, team := range []map[string]any{matches[i].HomeTeam, matches[i].AwayTeam} {
				id, _ := team["id"].(string)
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				rows = append(rows, map[string]any{
					"id":        id,
					"name":      team["name"],
					"image_url": team["image_url"],
				})
			}
		}
		if err := sendRows(rows, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *PitchAPISource) streamPlayers(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	seen := make(map[string]bool)

	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var players []map[string]any
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/players", &players)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}

		rows := make([]map[string]any, 0, len(players))
		for _, entry := range players {
			player := nestedMap(entry, "player")
			id, _ := player["id"].(string)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true

			var profile map[string]any
			found, err := s.getOptional(ctx, "/players/"+id, &profile)
			if err != nil {
				return err
			}
			if !found {
				// The match line named a player the profile endpoint does not
				// hold. Keep the match's own view rather than dropping them.
				profile = player
			}
			rows = append(rows, map[string]any{
				"id":           id,
				"name":         profile["name"],
				"short_name":   profile["short_name"],
				"shirt_number": profile["shirt_number"],
				"position_id":  profile["position_id"],
				"country_code": profile["country_code"],
				"image_url":    profile["image_url"],
			})
		}
		return sendRows(rows, opts, results)
	})
}

func (s *PitchAPISource) streamMatches(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	// A league-season is one request for the whole fixture list; without one,
	// the date range is the cursor.
	if s.league != "" {
		matches, err := s.leagueMatches(ctx, s.league, "all")
		if err != nil {
			return err
		}
		rows := make([]map[string]any, 0, len(matches))
		for i := range matches {
			rows = append(rows, matchRow(matches[i], ""))
		}
		return sendRows(rows, opts, results)
	}

	start, end, err := s.dateWindow(opts)
	if err != nil {
		return err
	}
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return err
		}
		day := date.Format("2006-01-02")
		matches, err := s.matchesOn(ctx, day)
		if err != nil {
			return err
		}
		rows := make([]map[string]any, 0, len(matches))
		for i := range matches {
			rows = append(rows, matchRow(matches[i], day))
		}
		if err := sendRows(rows, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *PitchAPISource) streamShots(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var data struct {
			Periods []struct {
				Period string           `json:"period"`
				Shots  []map[string]any `json:"shots"`
			} `json:"periods"`
		}
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/shots", &data)
		if err != nil || !found {
			return err
		}

		rows := make([]map[string]any, 0, 32)
		for _, period := range data.Periods {
			for _, shot := range period.Shots {
				rows = append(rows, shotRow(match, period.Period, shot))
			}
		}
		return sendRows(rows, opts, results)
	})
}

func (s *PitchAPISource) streamEvents(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var data struct {
			Events []map[string]any `json:"events"`
		}
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/events", &data)
		if err != nil || !found {
			return err
		}

		rows := make([]map[string]any, 0, len(data.Events))
		for _, event := range data.Events {
			rows = append(rows, eventRow(match, event))
		}
		return sendRows(rows, opts, results)
	})
}

func (s *PitchAPISource) streamLineups(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var data struct {
			HomeTeam map[string]any `json:"home_team"`
			AwayTeam map[string]any `json:"away_team"`
			Home     lineupSide     `json:"home"`
			Away     lineupSide     `json:"away"`
		}
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/lineups", &data)
		if err != nil || !found {
			return err
		}

		rows := make([]map[string]any, 0, 2)
		for _, side := range []struct {
			team map[string]any
			data lineupSide
		}{
			{data.HomeTeam, data.Home},
			{data.AwayTeam, data.Away},
		} {
			teamID, _ := side.team["id"].(string)
			if teamID == "" {
				continue
			}
			rows = append(rows, lineupRow(match, teamID, side.data))
		}
		return sendRows(rows, opts, results)
	})
}

func (s *PitchAPISource) streamPlayerStats(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var players []map[string]any
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/players", &players)
		if err != nil || !found {
			return err
		}

		rows := make([]map[string]any, 0, len(players))
		for _, entry := range players {
			player := nestedMap(entry, "player")
			rows = append(rows, map[string]any{
				"match_id":    match.ID,
				"date":        nilIfEmpty(match.Date),
				"player_id":   player["id"],
				"player_name": player["name"],
				"team_id":     entry["team_id"],
				"position_id": player["position_id"],
				"player":      rawOrNil(player),
				"stats":       entry["stats"],
			})
		}
		return sendRows(rows, opts, results)
	})
}

func (s *PitchAPISource) streamMatchStats(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	return s.forEachMatch(ctx, opts, func(match matchRef) error {
		var data struct {
			Periods []struct {
				Period string `json:"period"`
				Groups []struct {
					GroupName string           `json:"group_name"`
					Items     []map[string]any `json:"items"`
				} `json:"groups"`
			} `json:"periods"`
		}
		found, err := s.getOptional(ctx, "/matches/"+match.ID+"/stats", &data)
		if err != nil || !found {
			return err
		}

		rows := make([]map[string]any, 0, 64)
		for _, period := range data.Periods {
			for _, group := range period.Groups {
				for _, item := range group.Items {
					rows = append(rows, map[string]any{
						"match_id":    match.ID,
						"date":        nilIfEmpty(match.Date),
						"period":      period.Period,
						"group_name":  group.GroupName,
						"key":         item["key"],
						"title":       item["title"],
						"home":        item["home"],
						"away":        item["away"],
						"format_type": item["format_type"],
					})
				}
			}
		}
		return sendRows(rows, opts, results)
	})
}

// ── Discovery ───────────────────────────────────────────────

type matchRef struct {
	ID   string
	Date string
}

type matchSummary struct {
	ID        string         `json:"id"`
	Date      *string        `json:"date"`
	League    map[string]any `json:"league"`
	HomeTeam  map[string]any `json:"home_team"`
	AwayTeam  map[string]any `json:"away_team"`
	TimeUTC   *string        `json:"time_utc"`
	Status    *string        `json:"status"`
	ScoreHome *int           `json:"score_home"`
	ScoreAway *int           `json:"score_away"`
}

func (s *PitchAPISource) leagueIDs(ctx context.Context) ([]string, error) {
	if s.league != "" {
		return []string{s.league}, nil
	}

	var data struct {
		Leagues []struct {
			ID string `json:"id"`
		} `json:"leagues"`
	}
	if err := s.get(ctx, "/leagues", nil, &data); err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(data.Leagues))
	for _, league := range data.Leagues {
		if league.ID != "" {
			ids = append(ids, league.ID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("pitchapi returned no leagues")
	}
	return ids, nil
}

func (s *PitchAPISource) leagueMatches(ctx context.Context, leagueID, status string) ([]matchSummary, error) {
	query := url.Values{}
	query.Set("status", status)
	if s.season != "" {
		query.Set("season", s.season)
	}

	var data struct {
		Matches []matchSummary `json:"matches"`
	}
	if err := s.get(ctx, "/leagues/"+leagueID+"/matches", query, &data); err != nil {
		return nil, err
	}
	return data.Matches, nil
}

func (s *PitchAPISource) matchesOn(ctx context.Context, date string) ([]matchSummary, error) {
	query := url.Values{}
	query.Set("status", "all")

	var data struct {
		Matches []matchSummary `json:"matches"`
	}
	if err := s.get(ctx, "/date/"+date, query, &data); err != nil {
		return nil, err
	}
	return data.Matches, nil
}

// dateWindow resolves the days the REST tables read. --interval-start/--interval-end
// win when given; otherwise the last days-value days, today included.
func (s *PitchAPISource) dateWindow(opts source.ReadOptions) (start, end time.Time, err error) {
	now := time.Now().UTC()
	end = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	start = end.AddDate(0, 0, -(s.days - 1))

	if opts.IntervalStart != nil {
		t := opts.IntervalStart.UTC()
		start = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}
	if opts.IntervalEnd != nil {
		t := opts.IntervalEnd.UTC()
		end = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	}

	if start.After(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid interval: --interval-start (%s) is after --interval-end (%s)",
			start.Format("2006-01-02"), end.Format("2006-01-02"))
	}
	if end.Sub(start) > maxLookback*24*time.Hour {
		return time.Time{}, time.Time{}, fmt.Errorf("interval is too large: read at most %d days at a time", maxLookback)
	}
	return start, end, nil
}

// forEachMatch runs fn once per match in the discovery window. A per-match 404
// — no shots, no lineups, never rated — is not an error; the match simply has
// nothing to contribute to that table.
func (s *PitchAPISource) forEachMatch(ctx context.Context, opts source.ReadOptions, fn func(matchRef) error) error {
	matches, err := s.discoverMatches(ctx, opts)
	if err != nil {
		return err
	}
	for _, match := range matches {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(match); err != nil {
			return err
		}
	}
	return nil
}

func (s *PitchAPISource) discoverMatches(ctx context.Context, opts source.ReadOptions) ([]matchRef, error) {
	if s.league != "" {
		matches, err := s.leagueMatches(ctx, s.league, "all")
		if err != nil {
			return nil, err
		}
		refs := make([]matchRef, 0, len(matches))
		for _, match := range matches {
			date := ""
			if match.Date != nil {
				date = *match.Date
			}
			refs = append(refs, matchRef{ID: match.ID, Date: date})
		}
		return refs, nil
	}

	start, end, err := s.dateWindow(opts)
	if err != nil {
		return nil, err
	}

	var refs []matchRef
	for date := start; !date.After(end); date = date.AddDate(0, 0, 1) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		day := date.Format("2006-01-02")
		matches, err := s.matchesOn(ctx, day)
		if err != nil {
			return nil, err
		}
		for _, match := range matches {
			if match.ID != "" {
				refs = append(refs, matchRef{ID: match.ID, Date: day})
			}
		}
	}
	return refs, nil
}

// ── Row shapes ──────────────────────────────────────────────

func matchRow(match matchSummary, fallbackDate string) map[string]any {
	date := fallbackDate
	if match.Date != nil && *match.Date != "" {
		date = *match.Date
	}

	return map[string]any{
		"id":           match.ID,
		"date":         nilIfEmpty(date),
		"league_id":    match.League["id"],
		"league":       rawOrNil(match.League),
		"home_team_id": match.HomeTeam["id"],
		"home_team":    rawOrNil(match.HomeTeam),
		"away_team_id": match.AwayTeam["id"],
		"away_team":    rawOrNil(match.AwayTeam),
		"time_utc":     match.TimeUTC,
		"status":       match.Status,
		"score_home":   match.ScoreHome,
		"score_away":   match.ScoreAway,
	}
}

func shotRow(match matchRef, period string, shot map[string]any) map[string]any {
	player := nestedMap(shot, "player")
	keeper := nestedMap(shot, "keeper")

	return map[string]any{
		"match_id":                 match.ID,
		"date":                     nilIfEmpty(match.Date),
		"period":                   nilIfEmpty(period),
		"id":                       shot["id"],
		"player_id":                player["id"],
		"player":                   rawOrNil(player),
		"team_id":                  shot["team_id"],
		"x":                        shot["x"],
		"y":                        shot["y"],
		"expected_goals":           shot["expected_goals"],
		"expected_goals_on_target": shot["expected_goals_on_target"],
		"is_on_target":             shot["is_on_target"],
		"goal_crossed_y":           shot["goal_crossed_y"],
		"goal_crossed_z":           shot["goal_crossed_z"],
		"is_inside_box":            shot["is_inside_box"],
		"shot_type":                shot["shot_type"],
		"situation":                shot["situation"],
		"minute":                   shot["minute"],
		"minute_added":             shot["minute_added"],
		"event_type":               shot["event_type"],
		"is_blocked":               shot["is_blocked"],
		"blocked_x":                shot["blocked_x"],
		"blocked_y":                shot["blocked_y"],
		"is_own_goal":              shot["is_own_goal"],
		"is_saved_off_line":        shot["is_saved_off_line"],
		"keeper_id":                keeper["id"],
		"keeper":                   rawOrNil(keeper),
	}
}

func eventRow(match matchRef, event map[string]any) map[string]any {
	player := nestedMap(event, "player")
	subIn := nestedMap(event, "sub_in_player")

	return map[string]any{
		"match_id":         match.ID,
		"date":             nilIfEmpty(match.Date),
		"event_type":       event["event_type"],
		"minute":           event["minute"],
		"minute_added":     event["minute_added"],
		"period":           event["period"],
		"team_id":          event["team_id"],
		"player_id":        player["id"],
		"player":           rawOrNil(player),
		"sub_in_player_id": subIn["id"],
		"sub_in_player":    rawOrNil(subIn),
		"score_home":       event["score_home"],
		"score_away":       event["score_away"],
		"is_own_goal":      event["is_own_goal"],
		"is_penalty":       event["is_penalty"],
	}
}

type lineupSide struct {
	Formation  string `json:"formation"`
	Confirmed  bool   `json:"confirmed"`
	LineupType string `json:"lineup_type"`
	Coach      *struct {
		Name string `json:"name"`
	} `json:"coach"`
	Starters []map[string]any `json:"starters"`
	Subs     []map[string]any `json:"subs"`
}

func lineupRow(match matchRef, teamID string, side lineupSide) map[string]any {
	coach := ""
	if side.Coach != nil {
		coach = side.Coach.Name
	}

	return map[string]any{
		"match_id":    match.ID,
		"date":        nilIfEmpty(match.Date),
		"team_id":     teamID,
		"formation":   nilIfEmpty(side.Formation),
		"coach_name":  nilIfEmpty(coach),
		"confirmed":   side.Confirmed,
		"lineup_type": nilIfEmpty(side.LineupType),
		"starters":    rawSlice(side.Starters),
		"subs":        rawSlice(side.Subs),
	}
}

// ── Bulk exports ────────────────────────────────────────────

type exportJob struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"`
	Error       *string `json:"error"`
	DownloadURL string  `json:"download_url"`
}

func (s *PitchAPISource) streamBulk(ctx context.Context, cfg tableConfig, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	body := map[string]any{"dataset": cfg.dataset, "format": "parquet"}

	if cfg.unfiltered {
		// The API refuses a filter on teams and players; refusing it here too
		// means the caller hears about the mistake before a job is spent.
		if s.league != "" || s.season != "" {
			return fmt.Errorf("the %s dataset is not match-scoped: remove league and season from the URI to read %s_bulk", cfg.dataset, cfg.dataset)
		}
	} else {
		if s.league != "" {
			body["league"] = s.league
		}
		if s.season != "" {
			body["season"] = s.season
		}
		from, to, err := exportRange(opts)
		if err != nil {
			return err
		}
		if from != "" {
			body["from"] = from
			body["to"] = to
		}
	}

	var created struct {
		Job exportJob `json:"job"`
	}
	if err := s.do(ctx, http.MethodPost, "/exports", nil, body, &created); err != nil {
		return err
	}
	if created.Job.ID == "" {
		return fmt.Errorf("pitchapi: the export API returned no job")
	}
	config.Debug("[PITCHAPI] queued %s export %s", cfg.dataset, created.Job.ID)

	job, err := s.waitForExport(ctx, created.Job.ID)
	if err != nil {
		return err
	}

	// The file is downloadable for seven days and costs storage the whole time;
	// a read that succeeded has no reason to leave it behind. Detached from the
	// caller's context so a cancelled run still frees the object.
	defer s.deleteExport(context.WithoutCancel(ctx), job.ID)

	if job.DownloadURL == "" {
		return fmt.Errorf("pitchapi export %s is %s but has no download URL; its file has expired — queue a new export", job.ID, job.Status)
	}

	path, cleanup, err := s.downloadExport(ctx, job.DownloadURL)
	if err != nil {
		return err
	}
	defer cleanup()

	return streamParquet(ctx, path, opts, results)
}

func (s *PitchAPISource) waitForExport(ctx context.Context, id string) (exportJob, error) {
	deadline := time.Now().Add(exportPollTimeout)

	for {
		var job exportJob
		if err := s.get(ctx, "/exports/"+id, nil, &job); err != nil {
			return job, err
		}

		switch job.Status {
		case "ready":
			return job, nil
		case "failed", "expired":
			reason := "no reason given"
			if job.Error != nil && *job.Error != "" {
				reason = *job.Error
			}
			return job, fmt.Errorf("pitchapi export %s %s: %s", job.ID, job.Status, reason)
		}

		if time.Now().After(deadline) {
			return job, fmt.Errorf("pitchapi export %s is still %s after %s; narrow the filter (a season or a date range) and try again",
				job.ID, job.Status, exportPollTimeout)
		}

		config.Debug("[PITCHAPI] export %s is %s; polling again in %s", job.ID, job.Status, exportPollInterval)
		if err := sleep(ctx, exportPollInterval); err != nil {
			return job, err
		}
	}
}

// exportRange turns the read interval into the export API's from/to. The API
// refuses a one-sided range — one bound alone is an unbounded range in
// disguise — so say that here rather than spending a job on a 400.
func exportRange(opts source.ReadOptions) (from, to string, err error) {
	if (opts.IntervalStart == nil) != (opts.IntervalEnd == nil) {
		return "", "", fmt.Errorf("pitchapi exports need both --interval-start and --interval-end: the API refuses a one-sided range")
	}
	if opts.IntervalStart == nil {
		return "", "", nil
	}
	return opts.IntervalStart.UTC().Format("2006-01-02"), opts.IntervalEnd.UTC().Format("2006-01-02"), nil
}

func (s *PitchAPISource) deleteExport(ctx context.Context, id string) {
	if err := s.do(ctx, http.MethodDelete, "/exports/"+id, nil, nil, nil); err != nil {
		config.Debug("[PITCHAPI] could not delete export %s: %v", id, err)
		return
	}
	config.Debug("[PITCHAPI] deleted export %s", id)
}

// downloadExport spools the signed URL to a temporary file. The URL is signed
// and belongs to object storage: it is fetched with a plain client, because
// sending the API key to a storage host would leak it.
func (s *PitchAPISource) downloadExport(ctx context.Context, url string) (path string, cleanup func(), err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return "", nil, fmt.Errorf("pitchapi: invalid export download URL: %w", err)
	}

	client := &http.Client{Timeout: exportDownloadTime}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("pitchapi: failed to download the export: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("pitchapi: export download failed with status %d", resp.StatusCode)
	}

	f, err := os.CreateTemp("", "pitchapi-export-*.parquet")
	if err != nil {
		return "", nil, fmt.Errorf("pitchapi: could not create a temporary file for the export: %w", err)
	}
	name := f.Name()
	cleanup = func() { _ = os.Remove(name) }

	if _, err := io.Copy(f, resp.Body); err != nil {
		_ = f.Close()
		cleanup()
		return "", nil, fmt.Errorf("pitchapi: failed to write the export to disk: %w", err)
	}
	if err := f.Close(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("pitchapi: failed to write the export to disk: %w", err)
	}
	return name, cleanup, nil
}

func streamParquet(ctx context.Context, path string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open the downloaded export: %w", err)
	}
	defer func() { _ = f.Close() }()

	pr, err := file.NewParquetReader(f)
	if err != nil {
		return fmt.Errorf("failed to read the downloaded export: %w", err)
	}
	defer func() { _ = pr.Close() }()

	fr, err := pqarrow.NewFileReader(pr, pqarrow.ArrowReadProperties{BatchSize: parquetBatchSize}, memory.DefaultAllocator)
	if err != nil {
		return fmt.Errorf("failed to read the downloaded export: %w", err)
	}
	rr, err := fr.GetRecordReader(ctx, nil, nil)
	if err != nil {
		return fmt.Errorf("failed to read the downloaded export: %w", err)
	}
	defer rr.Release()

	for rr.Next() {
		rec := rr.RecordBatch()
		rec.Retain()

		projected, allocated := projectColumns(rec, opts.ExcludeColumns)
		if allocated {
			rec.Release()
		}
		if projected.NumRows() == 0 {
			projected.Release()
			continue
		}

		select {
		case results <- source.RecordBatchResult{Batch: projected}:
		case <-ctx.Done():
			projected.Release()
			return ctx.Err()
		}
	}
	if err := rr.Err(); err != nil {
		return fmt.Errorf("failed to read the downloaded export: %w", err)
	}
	return nil
}

func projectColumns(rec arrow.RecordBatch, exclude []string) (arrow.RecordBatch, bool) {
	if len(exclude) == 0 {
		return rec, false
	}

	skip := make(map[string]struct{}, len(exclude))
	for _, name := range exclude {
		skip[strings.ToLower(name)] = struct{}{}
	}

	fields := make([]arrow.Field, 0, rec.NumCols())
	columns := make([]arrow.Array, 0, rec.NumCols())
	for i, field := range rec.Schema().Fields() {
		if _, gone := skip[strings.ToLower(field.Name)]; gone {
			continue
		}
		fields = append(fields, field)
		columns = append(columns, rec.Column(i))
	}
	if len(fields) == int(rec.NumCols()) {
		return rec, false
	}
	metadata := rec.Schema().Metadata()
	return array.NewRecordBatch(arrow.NewSchema(fields, &metadata), columns, rec.NumRows()), true
}

// ── HTTP ────────────────────────────────────────────────────

// get fetches a path and unmarshals its envelope's data member into out.
func (s *PitchAPISource) get(ctx context.Context, path string, query url.Values, out any) error {
	return s.do(ctx, http.MethodGet, path, query, nil, out)
}

// getOptional is get for a per-match endpoint: a 404 means the match has nothing
// for this table, which is ordinary (coverage is not universal) rather than a
// failure. It must never be retried — the answer is permanent.
func (s *PitchAPISource) getOptional(ctx context.Context, path string, out any) (bool, error) {
	err := s.get(ctx, path, nil, out)
	if err == nil {
		return true, nil
	}
	if isMissingData(err) {
		config.Debug("[PITCHAPI] %s: nothing stored for this match", path)
		return false, nil
	}
	return false, err
}

func (s *PitchAPISource) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	if s.client == nil {
		return fmt.Errorf("pitchapi source is not connected")
	}

	for attempt := 1; ; attempt++ {
		req := s.client.R(ctx).SetQueryParamValues(query)
		if body != nil {
			req.SetHeader("Content-Type", "application/json").SetBody(body)
		}

		var (
			resp *httpclient.Response
			err  error
		)
		switch method {
		case http.MethodPost:
			resp, err = req.Post(path)
		case http.MethodDelete:
			resp, err = req.Delete(path)
		default:
			resp, err = req.Get(path)
		}
		if err != nil {
			return fmt.Errorf("failed to reach pitchapi at %s: %w", path, err)
		}

		// A 429 is the one answer worth repeating: the daily allowance or the
		// per-minute budget resets and Retry-After says when.
		if resp.StatusCode() == http.StatusTooManyRequests && attempt < maxAttempts {
			wait := retryAfter(resp)
			config.Debug("[PITCHAPI] %s rate limited; retrying in %s (attempt %d of %d)", path, wait, attempt, maxAttempts)
			if err := sleep(ctx, wait); err != nil {
				return err
			}
			continue
		}

		return decodeResponse(resp, path, out)
	}
}

type apiError struct {
	Path    string
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	switch e.Code {
	case "PLAN_UPGRADE_REQUIRED":
		if strings.HasPrefix(e.Path, "/exports") {
			return fmt.Sprintf("pitchapi bulk datasets need the Data plan (€9.99/month): %s", pricingURL)
		}
		return fmt.Sprintf("pitchapi: this resource needs a paid plan: %s (%s)", pricingURL, e.Code)
	case "EXPORT_QUOTA_EXCEEDED":
		return "pitchapi's daily export allowance (25 jobs) is used up; it resets at 00:00 UTC"
	case "EXPORTS_UNAVAILABLE":
		return "this pitchapi deployment does not sell bulk exports"
	}

	message := e.Message
	if message == "" {
		message = http.StatusText(e.Status)
	}
	if e.Code == "" {
		return fmt.Sprintf("pitchapi %s: %s (status %d)", e.Path, message, e.Status)
	}
	return fmt.Sprintf("pitchapi %s: %s (%s)", e.Path, message, e.Code)
}

func isInvalidParameter(err error) bool {
	var api *apiError
	if !errors.As(err, &api) {
		return false
	}
	return api.Code == "INVALID_PARAMETER"
}

func isMissingData(err error) bool {
	var api *apiError
	if !errors.As(err, &api) {
		return false
	}
	switch api.Code {
	case "ANALYTICS_UNAVAILABLE", "HALVES_UNAVAILABLE", "RESOURCE_NOT_FOUND":
		return true
	}
	return false
}

func decodeResponse(resp *httpclient.Response, path string, out any) error {
	var envelope struct {
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	// A non-JSON body is itself the error case, and unmarshalling it here only
	// loses the detail the status line already carries.
	_ = json.Unmarshal(resp.Body(), &envelope)

	if !resp.IsSuccess() {
		api := &apiError{Path: path, Status: resp.StatusCode()}
		if envelope.Error != nil {
			api.Code = envelope.Error.Code
			api.Message = envelope.Error.Message
		}
		return api
	}

	if out == nil {
		return nil
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("malformed pitchapi response from %s: %w", path, err)
	}
	return nil
}

func retryAfter(resp *httpclient.Response) time.Duration {
	raw := strings.TrimSpace(resp.Header().Get("Retry-After"))
	if raw == "" {
		return defaultRetryAfter
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds < 0 {
		return defaultRetryAfter
	}
	wait := time.Duration(seconds) * time.Second
	if wait > maxRetryAfter {
		return maxRetryAfter
	}
	return wait
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// ── Arrow ───────────────────────────────────────────────────

// sendRows converts one page of rows to an Arrow record and streams it. Rows
// are flushed early when MaxBatchBytes is set, so a page of shots from a busy
// match does not have to fit in one record.
func sendRows(rows []map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	if len(rows) == 0 {
		return nil
	}

	send := func(batch []map[string]any) error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert pitchapi data to Arrow: %w", err)
		}
		results <- source.RecordBatchResult{Batch: record}
		return nil
	}

	if opts.MaxBatchBytes <= 0 {
		return send(rows)
	}

	var (
		batch []map[string]any
		bytes int64
	)
	for _, row := range rows {
		rowBytes := arrowconv.RowBytes(row)
		if len(batch) > 0 && bytes+rowBytes > opts.MaxBatchBytes {
			if err := send(batch); err != nil {
				return err
			}
			batch = nil
			bytes = 0
		}
		batch = append(batch, row)
		bytes += rowBytes
	}
	return send(batch)
}

// ── Small helpers ───────────────────────────────────────────

func nestedMap(item map[string]any, key string) map[string]any {
	raw, ok := item[key].(map[string]any)
	if !ok || raw == nil {
		return map[string]any{}
	}
	return raw
}

// rawOrNil keeps a nested object as a JSON column, so a row carries both the
// lifted id and the name it was attached to.
func rawOrNil(item map[string]any) any {
	if len(item) == 0 {
		return nil
	}
	return item
}

func rawSlice(items []map[string]any) any {
	if len(items) == 0 {
		return nil
	}
	return items
}

func nilIfEmpty(value string) any {
	if value == "" {
		return nil
	}
	return value
}

var _ source.Source = (*PitchAPISource)(nil)
