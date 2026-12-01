package elevenx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"golang.org/x/sync/errgroup"
)

const (
	scheme         = "11x"
	defaultBaseURL = "https://julian.11x.ai/api/v1"
	apiKeyHeader   = "x-api-key"
	// 11x documents 600 req/min (10 req/s) with 429 + Retry-After; read endpoints state no
	// limit of their own, so the same budget is assumed. 80% of 10 req/s.
	rateLimit       = 8.0
	rateLimitBurst  = 5
	retryCount      = 5
	searchPageSize  = 500 // maximum `limit` on GET /conversations/search/{agentId}
	maxPages        = 10000
	metadataWorkers = 4
	dateLayout      = "2006-01-02"
	// Search requires a window; with no interval, conversations covers the last 30 days.
	defaultConversationDays = 30
)

type tableConfig struct {
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
	requiresOrgID  bool
}

var tableConfigs = map[string]tableConfig{
	"agents": {
		primaryKeys:   []string{"agentId"},
		strategy:      config.StrategyReplace,
		requiresOrgID: true,
	},
	"outcomes": {
		primaryKeys:   []string{"agentId", "outcomeDefinitionId"},
		strategy:      config.StrategyReplace,
		requiresOrgID: true,
	},
	"input_variables": {
		primaryKeys:   []string{"agentId", "slug"},
		strategy:      config.StrategyReplace,
		requiresOrgID: true,
	},
	"extracted_variables": {
		primaryKeys:   []string{"agentId", "slug"},
		strategy:      config.StrategyReplace,
		requiresOrgID: true,
	},
	// One row per (date, agent); agentId is null for spend not attributed to an agent, so no PK.
	"credit_usage": {
		incrementalKey: "date",
		strategy:       config.StrategyDeleteInsert,
	},
	"conversations": {
		primaryKeys:    []string{"callId"},
		incrementalKey: "updatedAt",
		strategy:       config.StrategyMerge,
		requiresOrgID:  true,
	},
}

// agentChildEndpoints maps the per-agent definition tables to their path suffix and response key.
var agentChildEndpoints = map[string]struct {
	path        string
	responseKey string
}{
	"outcomes":            {path: "outcomes", responseKey: "outcomes"},
	"input_variables":     {path: "input-variables", responseKey: "inputVariables"},
	"extracted_variables": {path: "extracted-variables", responseKey: "extractedVariables"},
}

type ElevenXSource struct {
	orgID        string
	client       *ingestrhttp.Client
	now          func() time.Time
	retryWait    time.Duration
	retryMaxWait time.Duration
	rateLimit    float64
}

type credentials struct {
	apiKey  string
	orgID   string
	baseURL string
}

func NewElevenXSource() *ElevenXSource {
	return &ElevenXSource{
		now:          time.Now,
		retryWait:    time.Second,
		retryMaxWait: 30 * time.Second,
		rateLimit:    rateLimit,
	}
}

func (s *ElevenXSource) HandlesIncrementality() bool {
	return true
}

func (s *ElevenXSource) Schemes() []string {
	return []string{scheme}
}

func parseURI(uri string) (*credentials, error) {
	prefix := scheme + "://"
	if !strings.HasPrefix(uri, prefix) {
		return nil, fmt.Errorf("invalid 11x URI: must start with %s", prefix)
	}

	rest := strings.TrimPrefix(strings.TrimPrefix(uri, prefix), "?")
	values, err := url.ParseQuery(rest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse 11x URI query: %w", err)
	}

	apiKey := values.Get("api_key")
	if apiKey == "" {
		return nil, errors.New("api_key is required in 11x URI (11x://?api_key=...&org_id=...)")
	}

	baseURL := values.Get("base_url")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid base_url %q: must be an absolute http(s) URL", baseURL)
	}

	return &credentials{
		apiKey:  apiKey,
		orgID:   values.Get("org_id"),
		baseURL: strings.TrimRight(baseURL, "/"),
	}, nil
}

func (s *ElevenXSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.orgID = creds.orgID
	s.client = ingestrhttp.New(
		ingestrhttp.WithBaseURL(creds.baseURL),
		ingestrhttp.WithTimeout(60*time.Second),
		ingestrhttp.WithRetry(retryCount, s.retryWait, s.retryMaxWait),
		ingestrhttp.WithRateLimiter(s.rateLimit, rateLimitBurst),
		ingestrhttp.WithDebug(config.DebugMode),
		ingestrhttp.WithHeader(apiKeyHeader, creds.apiKey),
	)

	config.Debug("[11X] Connected to %s", creds.baseURL)
	return nil
}

func (s *ElevenXSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func supportedTables() []string {
	names := make([]string, 0, len(tableConfigs))
	for name := range tableConfigs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func isValidTable(table string) bool {
	_, ok := tableConfigs[table]
	return ok
}

func (s *ElevenXSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName := req.Name
	if !isValidTable(tableName) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", tableName, strings.Join(supportedTables(), ", "))
	}
	cfg := tableConfigs[tableName]
	if cfg.requiresOrgID && s.orgID == "" {
		return nil, fmt.Errorf("org_id is required in the 11x URI to read %s: it is needed to list agents", tableName)
	}

	return &source.DynamicSourceTable{
		TableName:            tableName,
		TablePrimaryKeys:     cfg.primaryKeys,
		TableIncrementalKey:  cfg.incrementalKey,
		TableStrategy:        cfg.strategy,
		TableIgnoresInterval: cfg.strategy == config.StrategyReplace,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("11x source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, opts)
		},
	}, nil
}

func (s *ElevenXSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "agents":
			err = s.readAgents(ctx, opts, results)
		case "outcomes", "input_variables", "extracted_variables":
			err = s.readAgentDefinitions(ctx, table, opts, results)
		case "credit_usage":
			err = s.readCreditUsage(ctx, opts, results)
		case "conversations":
			err = s.readConversations(ctx, opts, results)
		default:
			err = fmt.Errorf("unsupported table: %s", table)
		}

		if err != nil {
			select {
			case results <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
		}
	}()

	return results, nil
}

// getJSON issues a GET and decodes the body with UseNumber so large integers keep their precision.
func (s *ElevenXSource) getJSON(ctx context.Context, path string, params map[string]string, what string, out interface{}) error {
	req := s.client.R(ctx)
	if len(params) > 0 {
		req.SetQueryParams(params)
	}
	resp, err := req.Get(path)
	if err != nil {
		return fmt.Errorf("failed to fetch %s: %w", what, err)
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("failed to fetch %s: status %d: %s", what, resp.StatusCode(), resp.String())
	}

	decoder := json.NewDecoder(bytes.NewReader(resp.Body()))
	decoder.UseNumber()
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("failed to parse %s response: %w", what, err)
	}
	return nil
}

type agentsResponse struct {
	Agents     []map[string]interface{} `json:"agents"`
	Pagination struct {
		Page       int  `json:"page"`
		TotalPages int  `json:"totalPages"`
		HasMore    bool `json:"hasMore"`
	} `json:"pagination"`
}

// forEachAgentPage walks GET /agents (page-number pagination, fixed 100 per page).
func (s *ElevenXSource) forEachAgentPage(ctx context.Context, fn func([]map[string]interface{}) error) error {
	for page := 1; ; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if page > maxPages {
			config.Debug("[11X] agents: stopped after %d pages", maxPages)
			return nil
		}

		var body agentsResponse
		params := map[string]string{"orgId": s.orgID, "page": strconv.Itoa(page)}
		if err := s.getJSON(ctx, "/agents", params, fmt.Sprintf("agents page %d", page), &body); err != nil {
			return err
		}
		if len(body.Agents) > 0 {
			if err := fn(body.Agents); err != nil {
				return err
			}
		}
		if !body.Pagination.HasMore || len(body.Agents) == 0 {
			return nil
		}
	}
}

func (s *ElevenXSource) listAgentIDs(ctx context.Context) ([]string, error) {
	var ids []string
	err := s.forEachAgentPage(ctx, func(agents []map[string]interface{}) error {
		for _, agent := range agents {
			if id, ok := agent["agentId"].(string); ok && id != "" {
				ids = append(ids, id)
			}
		}
		return nil
	})
	return ids, err
}

func (s *ElevenXSource) readAgents(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[11X] reading agents")
	return s.forEachAgentPage(ctx, func(agents []map[string]interface{}) error {
		return sendBatch(ctx, agents, opts, results)
	})
}

func (s *ElevenXSource) readAgentDefinitions(ctx context.Context, table string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[11X] reading %s", table)
	endpoint := agentChildEndpoints[table]

	agentIDs, err := s.listAgentIDs(ctx)
	if err != nil {
		return fmt.Errorf("failed to list agents for %s: %w", table, err)
	}

	for _, agentID := range agentIDs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var body map[string]json.RawMessage
		what := fmt.Sprintf("%s for agent %s", table, agentID)
		path := "/agents/" + url.PathEscape(agentID) + "/" + endpoint.path
		if err := s.getJSON(ctx, path, nil, what, &body); err != nil {
			return err
		}
		raw, ok := body[endpoint.responseKey]
		if !ok {
			return fmt.Errorf("failed to parse %s response: missing %q", what, endpoint.responseKey)
		}
		var items []map[string]interface{}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&items); err != nil {
			return fmt.Errorf("failed to parse %s response: %w", what, err)
		}
		for _, item := range items {
			item["agentId"] = agentID
		}
		if err := sendBatch(ctx, items, opts, results); err != nil {
			return err
		}
	}
	return nil
}

type creditUsageResponse struct {
	Agents []map[string]interface{} `json:"agents"`
}

// readCreditUsage requests one UTC day per call (range mode, startDate == endDate) so each
// row is a (date, agent) slice that delete+insert can replace.
func (s *ElevenXSource) readCreditUsage(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	first, last := creditUsageDays(opts.IntervalStart, opts.IntervalEnd, s.now().UTC())
	config.Debug("[11X] reading credit_usage from %s to %s", first.Format(dateLayout), last.Format(dateLayout))

	for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		date := day.Format(dateLayout)
		var body creditUsageResponse
		params := map[string]string{"startDate": date, "endDate": date}
		if err := s.getJSON(ctx, "/credits/usage", params, "credit_usage for "+date, &body); err != nil {
			return err
		}
		for _, row := range body.Agents {
			row["date"] = date
		}
		if err := sendBatch(ctx, body.Agents, opts, results); err != nil {
			return err
		}
	}
	return nil
}

// creditUsageDays returns the inclusive day range to fetch. delete+insert truncates the
// interval to whole dates for a DATE key, so it must cover [day(start), day(end)].
func creditUsageDays(start, end *time.Time, now time.Time) (time.Time, time.Time) {
	today := truncateDay(now)

	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	if start != nil {
		first = truncateDay(*start)
	}

	last := today
	if end != nil {
		if endDay := truncateDay(*end); endDay.Before(today) {
			last = endDay
		}
	}
	return first, last
}

type searchResponse struct {
	SequenceIDs []string `json:"sequenceIds"`
	Pagination  struct {
		Total   int  `json:"total"`
		HasMore bool `json:"hasMore"`
	} `json:"pagination"`
}

type metadataResponse struct {
	SequenceID string                   `json:"sequenceId"`
	Metadata   []map[string]interface{} `json:"metadata"`
}

// readConversations searches each agent's sequences one scheduled day at a time, then
// hydrates each sequence into one row per call step.
func (s *ElevenXSource) readConversations(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	first, last := conversationDays(opts.IntervalStart, opts.IntervalEnd, s.now().UTC())
	config.Debug("[11X] reading conversations from %s to %s", first.Format(dateLayout), last.Format(dateLayout))

	agentIDs, err := s.listAgentIDs(ctx)
	if err != nil {
		return fmt.Errorf("failed to list agents for conversations: %w", err)
	}

	for _, agentID := range agentIDs {
		// A sequence spans call steps on several days; hydrate it only once per run.
		seen := map[string]struct{}{}
		for day := first; !day.After(last); day = day.AddDate(0, 0, 1) {
			if err := s.readConversationDay(ctx, agentID, day.Format(dateLayout), seen, opts, results); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ElevenXSource) readConversationDay(ctx context.Context, agentID, date string, seen map[string]struct{}, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	path := "/conversations/search/" + url.PathEscape(agentID)
	for page, offset := 1, 0; ; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if page > maxPages {
			config.Debug("[11X] conversations: stopped after %d pages for agent %s on %s", maxPages, agentID, date)
			return nil
		}

		var body searchResponse
		params := map[string]string{
			"start":  date,
			"end":    date,
			"limit":  strconv.Itoa(searchPageSize),
			"offset": strconv.Itoa(offset),
		}
		what := fmt.Sprintf("conversation search for agent %s on %s", agentID, date)
		if err := s.getJSON(ctx, path, params, what, &body); err != nil {
			return err
		}

		var fresh []string
		for _, id := range body.SequenceIDs {
			if _, ok := seen[id]; ok || id == "" {
				continue
			}
			seen[id] = struct{}{}
			fresh = append(fresh, id)
		}

		rows, err := s.hydrateSequences(ctx, agentID, fresh)
		if err != nil {
			return err
		}
		if err := sendBatch(ctx, rows, opts, results); err != nil {
			return err
		}

		if !body.Pagination.HasMore || len(body.SequenceIDs) == 0 {
			return nil
		}
		offset += len(body.SequenceIDs)
	}
}

func (s *ElevenXSource) hydrateSequences(ctx context.Context, agentID string, sequenceIDs []string) ([]map[string]interface{}, error) {
	if len(sequenceIDs) == 0 {
		return nil, nil
	}

	perSequence := make([][]map[string]interface{}, len(sequenceIDs))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(metadataWorkers)
	for i, sequenceID := range sequenceIDs {
		group.Go(func() error {
			var body metadataResponse
			path := "/conversations/metadata/" + url.PathEscape(sequenceID)
			if err := s.getJSON(groupCtx, path, nil, "conversation metadata for "+sequenceID, &body); err != nil {
				return err
			}
			for _, row := range body.Metadata {
				if _, ok := row["sequenceId"]; !ok {
					row["sequenceId"] = sequenceID
				}
				if _, ok := row["agentId"]; !ok {
					row["agentId"] = agentID
				}
			}
			perSequence[i] = body.Metadata
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	var rows []map[string]interface{}
	for _, metadata := range perSequence {
		rows = append(rows, metadata...)
	}
	return rows, nil
}

func conversationDays(start, end *time.Time, now time.Time) (time.Time, time.Time) {
	last := truncateDay(now)
	if end != nil {
		last = truncateDay(*end)
	}
	first := last.AddDate(0, 0, -(defaultConversationDays - 1))
	if start != nil {
		first = truncateDay(*start)
	}
	return first, last
}

// truncateDay keeps the bound's own calendar day, matching the days delete+insert deletes.
func truncateDay(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func sendBatch(ctx context.Context, items []map[string]interface{}, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var batch []map[string]interface{}
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		batch = nil
		accBytes = 0
		if err != nil {
			return fmt.Errorf("failed to convert 11x response to Arrow: %w", err)
		}
		select {
		case results <- source.RecordBatchResult{Batch: record}:
			return nil
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		}
	}

	for _, item := range items {
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(item)
			if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			accBytes += rowBytes
		}
		batch = append(batch, item)
	}
	return flush()
}
