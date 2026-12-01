package gong

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"resty.dev/v3"
)

const (
	defaultBaseURL = "https://api.gong.io"

	// Gong allows 3 requests/s and 10,000 requests/day per company. A burst of 1 keeps any
	// one-second window at 3 requests or fewer.
	rateLimit      = 3 * 0.8
	rateLimitBurst = 1
	retryCount     = 5
	// A longer Retry-After means the daily quota is spent; fail instead of sleeping for hours.
	maxRetryAfter    = 2 * time.Minute
	retryAfterHeader = "X-Gong-Retry-After"

	// Gong pages hold at most 100 records; transcripts are requested for that many call IDs at once.
	transcriptBatchSize = 100

	dayLayout        = "2006-01-02"
	defaultStatsDays = 30
	// Stats endpoints reject a toDate after the current day in the company's timezone, which can
	// be as far as UTC-12.
	companyDayLag = 12 * time.Hour
)

type tableConfig struct {
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
}

var tableConfigs = map[string]tableConfig{
	"users":                     {primaryKeys: []string{"id"}, strategy: config.StrategyReplace},
	"workspaces":                {primaryKeys: []string{"id"}, strategy: config.StrategyReplace},
	"scorecards":                {primaryKeys: []string{"scorecardId"}, strategy: config.StrategyReplace},
	"calls":                     {primaryKeys: []string{"id"}, incrementalKey: "started", strategy: config.StrategyMerge},
	"call_transcripts":          {primaryKeys: []string{"callId"}, incrementalKey: "started", strategy: config.StrategyMerge},
	"stats_activity_day_by_day": {primaryKeys: []string{"userId", "date"}, incrementalKey: "date", strategy: config.StrategyDeleteInsert},
	"stats_interaction":         {primaryKeys: []string{"userId", "date"}, incrementalKey: "date", strategy: config.StrategyDeleteInsert},
}

var supportedTables = []string{
	"users",
	"workspaces",
	"scorecards",
	"calls",
	"call_transcripts",
	"stats_activity_day_by_day",
	"stats_interaction",
}

var callsContentSelector = map[string]interface{}{
	"context": "Extended",
	"exposedFields": map[string]interface{}{
		"parties": true,
		"content": map[string]interface{}{
			"structure":   true,
			"topics":      true,
			"trackers":    true,
			"brief":       true,
			"outline":     true,
			"highlights":  true,
			"callOutcome": true,
			"keyPoints":   true,
		},
		"interaction": map[string]interface{}{
			"speakers":               true,
			"video":                  true,
			"personInteractionStats": true,
			"questions":              true,
		},
		"collaboration": map[string]interface{}{
			"publicComments": true,
		},
	},
}

type credentials struct {
	accessKey       string
	accessKeySecret string
	accessToken     string
	baseURL         string
}

type GongSource struct {
	client *httpclient.Client
	now    func() time.Time
}

func NewGongSource() *GongSource {
	return &GongSource{now: time.Now}
}

func (s *GongSource) Schemes() []string {
	return []string{"gong"}
}

func (s *GongSource) HandlesIncrementality() bool {
	return true
}

func (s *GongSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.client = newClient(creds)
	config.Debug("[GONG] connected to %s", creds.baseURL)
	return nil
}

func newClient(creds credentials, extra ...httpclient.Option) *httpclient.Client {
	var auth httpclient.Authenticator = httpclient.NewBasicAuth(creds.accessKey, creds.accessKeySecret)
	if creds.accessToken != "" {
		auth = httpclient.NewBearerAuth(creds.accessToken)
	}

	opts := []httpclient.Option{
		httpclient.WithBaseURL(creds.baseURL),
		httpclient.WithTimeout(120 * time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(auth),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, time.Second, maxRetryAfter),
		httpclient.WithRetryStrategy(gongRetryStrategy),
		// The list endpoints are read-only POSTs.
		httpclient.WithAllowNonIdempotentRetry(),
	}
	client := httpclient.New(append(opts, extra...)...)
	client.Resty().AddResponseMiddleware(moveRetryAfter)
	return client
}

func (s *GongSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func parseURI(uri string) (credentials, error) {
	var creds credentials
	if !strings.HasPrefix(uri, "gong://") {
		return creds, fmt.Errorf("invalid gong URI: must start with gong://")
	}

	rest := strings.TrimPrefix(strings.TrimPrefix(uri, "gong://"), "?")
	values, err := url.ParseQuery(rest)
	if err != nil {
		return creds, fmt.Errorf("failed to parse gong URI query: %w", err)
	}

	creds.accessKey = values.Get("access_key")
	creds.accessKeySecret = values.Get("access_key_secret")
	creds.accessToken = values.Get("access_token")

	switch {
	case creds.accessToken != "" && (creds.accessKey != "" || creds.accessKeySecret != ""):
		return creds, fmt.Errorf("gong URI takes either access_token or access_key and access_key_secret, not both")
	case creds.accessToken == "" && (creds.accessKey == "" || creds.accessKeySecret == ""):
		return creds, fmt.Errorf("access_key and access_key_secret (or access_token) are required in gong URI")
	}

	creds.baseURL = defaultBaseURL
	if raw := values.Get("base_url"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return creds, fmt.Errorf("invalid base_url %q in gong URI: must be an http(s) URL such as https://api.gong.io", raw)
		}
		creds.baseURL = strings.TrimSuffix(raw, "/")
	}

	return creds, nil
}

// moveRetryAfter hides Retry-After from resty, which would otherwise wait it out without
// calling gongRetryStrategy, however long it is.
func moveRetryAfter(_ *resty.Client, resp *resty.Response) error {
	h := resp.Header()
	if v := h.Get("Retry-After"); v != "" {
		h.Del("Retry-After")
		h.Set(retryAfterHeader, v)
	}
	return nil
}

func gongRetryStrategy(resp *httpclient.Response, _ error) (time.Duration, error) {
	attempt := 1
	if resp != nil {
		if resp.StatusCode() == http.StatusTooManyRequests {
			if secs, err := strconv.Atoi(resp.Header().Get(retryAfterHeader)); err == nil && secs >= 0 {
				wait := time.Duration(secs) * time.Second
				if wait > maxRetryAfter {
					return 0, fmt.Errorf("gong API rate limit exceeded and Gong asked to wait %v; the daily quota (10,000 requests by default) is probably used up, try again later", wait)
				}
				return wait, nil
			}
		}
		if a := resp.Attempt(); a > 0 {
			attempt = a
		}
	}
	return time.Duration(math.Pow(2, float64(attempt))) * time.Second, nil
}

func (s *GongSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	cfg, ok := tableConfigs[req.Name]
	if !ok {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", req.Name, strings.Join(supportedTables, ", "))
	}

	tableName := req.Name
	return &source.DynamicSourceTable{
		TableName:            tableName,
		TablePrimaryKeys:     cfg.primaryKeys,
		TableIncrementalKey:  cfg.incrementalKey,
		TableStrategy:        cfg.strategy,
		TableIgnoresInterval: cfg.strategy == config.StrategyReplace,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("gong source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, opts)
		},
	}, nil
}

func isValidTable(table string) bool {
	_, ok := tableConfigs[table]
	return ok
}

func (s *GongSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)
		config.Debug("[GONG] reading %s", table)

		var err error
		switch table {
		case "users":
			err = s.readUsers(ctx, opts, results)
		case "workspaces":
			err = s.readWorkspaces(ctx, opts, results)
		case "scorecards":
			err = s.readScorecards(ctx, opts, results)
		case "calls":
			err = s.readCalls(ctx, opts, results)
		case "call_transcripts":
			err = s.readCallTranscripts(ctx, opts, results)
		case "stats_activity_day_by_day":
			err = s.readActivityDayByDay(ctx, opts, results)
		case "stats_interaction":
			err = s.readInteractionStats(ctx, opts, results)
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

type pageRequest struct {
	table    string
	method   string
	endpoint string
	query    map[string]string
	body     map[string]interface{}
	// emptyOn404 treats Gong's JSON 404 on the first page as "no records", as the docs specify
	// for the calls, transcript, stats and scorecards endpoints.
	emptyOn404 bool
}

// paginate follows records.cursor until Gong stops returning one. Cursors are only passed
// between pages of one run, never persisted, since Gong expires them.
func (s *GongSource) paginate(ctx context.Context, pr pageRequest, onPage func(page map[string]interface{}) error) error {
	cursor := ""
	for pageNum := 1; ; pageNum++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req := s.client.R(ctx)
		var resp *httpclient.Response
		var err error
		if pr.method == http.MethodGet {
			req.SetQueryParams(pr.query)
			if cursor != "" {
				req.SetQueryParam("cursor", cursor)
			}
			resp, err = req.Get(pr.endpoint)
		} else {
			body := make(map[string]interface{}, len(pr.body)+1)
			for k, v := range pr.body {
				body[k] = v
			}
			if cursor != "" {
				body["cursor"] = cursor
			}
			resp, err = req.SetHeader("Content-Type", "application/json").SetBody(body).Post(pr.endpoint)
		}
		if err != nil {
			return fmt.Errorf("failed to fetch %s from %s: %w", pr.table, pr.endpoint, err)
		}
		if pageNum == 1 && pr.emptyOn404 && resp.StatusCode() == http.StatusNotFound && isGongErrorBody(resp.Body()) {
			config.Debug("[GONG] %s: %s returned no records: %s", pr.table, pr.endpoint, resp.String())
			return nil
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("gong API %s %s returned status %d: %s", pr.method, pr.endpoint, resp.StatusCode(), resp.String())
		}

		page, err := decodeJSON(resp.Body())
		if err != nil {
			return fmt.Errorf("failed to parse %s response from %s: %w", pr.table, pr.endpoint, err)
		}
		if err := onPage(page); err != nil {
			return err
		}

		next := pageCursor(page)
		if next == "" {
			return nil
		}
		if next == cursor {
			return fmt.Errorf("gong API %s returned the same cursor twice for %s", pr.endpoint, pr.table)
		}
		cursor = next
	}
}

// isGongErrorBody tells Gong's {"requestId": ..., "errors": [...]} apart from a 404 that
// didn't come from the Gong API, such as a wrong base_url.
func isGongErrorBody(body []byte) bool {
	var e struct {
		RequestID string   `json:"requestId"`
		Errors    []string `json:"errors"`
	}
	return json.Unmarshal(body, &e) == nil && e.RequestID != ""
}

func decodeJSON(body []byte) (map[string]interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var out map[string]interface{}
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func pageCursor(page map[string]interface{}) string {
	records, _ := page["records"].(map[string]interface{})
	cursor, _ := records["cursor"].(string)
	return cursor
}

func pageItems(page map[string]interface{}, key string) []map[string]interface{} {
	raw, _ := page[key].([]interface{})
	items := make([]map[string]interface{}, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]interface{}); ok {
			items = append(items, m)
		}
	}
	return items
}

func (s *GongSource) readUsers(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	pr := pageRequest{table: "users", method: http.MethodGet, endpoint: "/v2/users"}
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		return sendItems(ctx, pageItems(page, "users"), opts, results)
	})
}

func (s *GongSource) readWorkspaces(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	pr := pageRequest{table: "workspaces", method: http.MethodGet, endpoint: "/v2/workspaces"}
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		return sendItems(ctx, pageItems(page, "workspaces"), opts, results)
	})
}

func (s *GongSource) readScorecards(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	pr := pageRequest{table: "scorecards", method: http.MethodGet, endpoint: "/v2/settings/scorecards", emptyOn404: true}
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		return sendItems(ctx, pageItems(page, "scorecards"), opts, results)
	})
}

// callsFilter turns the interval into Gong's fromDateTime (inclusive) / toDateTime (exclusive)
// filter on the call's start time; the end moves one second later so it is inclusive.
func callsFilter(opts source.ReadOptions) map[string]interface{} {
	filter := map[string]interface{}{}
	if opts.IntervalStart != nil {
		filter["fromDateTime"] = opts.IntervalStart.UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	if opts.IntervalEnd != nil {
		filter["toDateTime"] = opts.IntervalEnd.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339)
	}
	return filter
}

func (s *GongSource) readCalls(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	pr := pageRequest{
		table:      "calls",
		method:     http.MethodPost,
		endpoint:   "/v2/calls/extensive",
		body:       map[string]interface{}{"filter": callsFilter(opts), "contentSelector": callsContentSelector},
		emptyOn404: true,
	}
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		calls := pageItems(page, "calls")
		for _, call := range calls {
			if meta, ok := call["metaData"].(map[string]interface{}); ok {
				call["id"] = meta["id"]
				call["started"] = meta["started"]
			}
		}
		return sendItems(ctx, calls, opts, results)
	})
}

// readCallTranscripts lists the calls in the window, then fetches their transcripts in batches of
// call IDs, so each transcript row also gets the call's start time as its incremental key.
func (s *GongSource) readCallTranscripts(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	filter := callsFilter(opts)
	list := pageRequest{
		table:      "call_transcripts",
		method:     http.MethodPost,
		endpoint:   "/v2/calls/extensive",
		body:       map[string]interface{}{"filter": filter},
		emptyOn404: true,
	}
	return s.paginate(ctx, list, func(page map[string]interface{}) error {
		started := map[string]interface{}{}
		var ids []string
		for _, call := range pageItems(page, "calls") {
			meta, _ := call["metaData"].(map[string]interface{})
			id, _ := meta["id"].(string)
			if id == "" {
				continue
			}
			ids = append(ids, id)
			started[id] = meta["started"]
		}
		for i := 0; i < len(ids); i += transcriptBatchSize {
			batch := ids[i:min(i+transcriptBatchSize, len(ids))]
			if err := s.fetchTranscripts(ctx, filter, batch, started, opts, results); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *GongSource) fetchTranscripts(ctx context.Context, window map[string]interface{}, callIDs []string, started map[string]interface{}, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	filter := map[string]interface{}{"callIds": callIDs}
	for k, v := range window {
		filter[k] = v
	}
	pr := pageRequest{
		table:      "call_transcripts",
		method:     http.MethodPost,
		endpoint:   "/v2/calls/transcript",
		body:       map[string]interface{}{"filter": filter},
		emptyOn404: true,
	}
	config.Debug("[GONG] fetching transcripts for %d calls", len(callIDs))
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		transcripts := pageItems(page, "callTranscripts")
		for _, t := range transcripts {
			if id, ok := t["callId"].(string); ok {
				t["started"] = started[id]
			}
		}
		return sendItems(ctx, transcripts, opts, results)
	})
}

// statsDays returns the inclusive day range for the stats tables, capped at the last day Gong
// can serve. It errors when no requested day can be served yet, so those days aren't skipped.
func (s *GongSource) statsDays(ctx context.Context, table string, opts source.ReadOptions) (time.Time, time.Time, error) {
	lastDay := calendarDay(s.now().UTC().Add(-companyDayLag)).AddDate(0, 0, -1)
	zone := "UTC-12"

	end := lastDay
	if opts.IntervalEnd != nil {
		end = calendarDay(*opts.IntervalEnd)
	}
	start := end.AddDate(0, 0, -(defaultStatsDays - 1))
	if opts.IntervalStart != nil {
		start = calendarDay(*opts.IntervalStart)
	}
	if start.After(end) {
		return time.Time{}, time.Time{}, fmt.Errorf("%s: interval start %s is after interval end %s", table, start.Format(dayLayout), end.Format(dayLayout))
	}
	if end.After(lastDay) {
		loc, err := s.companyLocation(ctx, lastDay)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("%s: %w; retry, or end the interval at %s", table, err, lastDay.Format(dayLayout))
		}
		if loc != nil {
			lastDay = calendarDay(s.now().In(loc)).AddDate(0, 0, -1)
			zone = loc.String()
		}
	}
	if start.After(lastDay) {
		return time.Time{}, time.Time{}, fmt.Errorf("%s: Gong only serves stats through %s (%s), so %s is not available yet; run this interval again once the day is over", table, lastDay.Format(dayLayout), zone, start.Format(dayLayout))
	}
	if end.After(lastDay) {
		output.Warnf("\n[GONG] Warning: %s: Gong only serves stats through %s (%s), later days are not loaded in this run\n", table, lastDay.Format(dayLayout), zone)
		end = lastDay
	}
	return start, end, nil
}

// companyLocation reads the company's time zone, which Gong reports only in stats responses.
// Only an access denial falls back to UTC-12 (nil): it repeats on every run with these
// credentials. Other failures error, since a retry capped earlier than a previous run would
// delete days that run loaded without loading them again.
func (s *GongSource) companyLocation(ctx context.Context, safeDay time.Time) (*time.Location, error) {
	resp, err := s.client.R(ctx).SetHeader("Content-Type", "application/json").SetBody(map[string]interface{}{"filter": map[string]interface{}{
		"fromDate": safeDay.AddDate(0, 0, -(defaultStatsDays - 1)).Format(dayLayout),
		"toDate":   safeDay.AddDate(0, 0, 1).Format(dayLayout),
	}}).Post("/v2/stats/activity/aggregate")
	if err != nil {
		return nil, fmt.Errorf("failed to read the company time zone: %w", err)
	}
	if resp.StatusCode() == http.StatusUnauthorized || resp.StatusCode() == http.StatusForbidden {
		config.Debug("[GONG] no access to the company time zone, assuming UTC-12: status %d: %s", resp.StatusCode(), resp.String())
		return nil, nil
	}
	if !resp.IsSuccess() {
		return nil, fmt.Errorf("failed to read the company time zone: gong API POST /v2/stats/activity/aggregate returned status %d: %s", resp.StatusCode(), resp.String())
	}
	var body struct {
		TimeZone string `json:"timeZone"`
	}
	if err := json.Unmarshal(resp.Body(), &body); err != nil || body.TimeZone == "" {
		return nil, fmt.Errorf("failed to read the company time zone: the stats response has no timeZone")
	}
	loc, err := time.LoadLocation(body.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("failed to read the company time zone: unknown time zone %q: %w", body.TimeZone, err)
	}
	return loc, nil
}

func calendarDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func (s *GongSource) readActivityDayByDay(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	table := "stats_activity_day_by_day"
	start, end, err := s.statsDays(ctx, table, opts)
	if err != nil {
		return err
	}
	pr := pageRequest{
		table:    table,
		method:   http.MethodPost,
		endpoint: "/v2/stats/activity/day-by-day",
		body: map[string]interface{}{"filter": map[string]interface{}{
			"fromDate": start.Format(dayLayout),
			"toDate":   end.AddDate(0, 0, 1).Format(dayLayout),
		}},
		emptyOn404: true,
	}
	first, last := start.Format(dayLayout), end.Format(dayLayout)
	return s.paginate(ctx, pr, func(page map[string]interface{}) error {
		var rows []map[string]interface{}
		for _, user := range pageItems(page, "usersDetailedActivities") {
			for _, day := range pageItems(user, "userDailyActivityStats") {
				// fromDate is the day's start in the company's timezone, so its date part is that day.
				from, _ := day["fromDate"].(string)
				if len(from) < len(dayLayout) {
					return fmt.Errorf("%s: daily stats of user %v have no fromDate", table, user["userId"])
				}
				date := from[:len(dayLayout)]
				if date < first || date > last {
					continue
				}
				day["userId"] = user["userId"]
				day["userEmailAddress"] = user["userEmailAddress"]
				day["date"] = date
				rows = append(rows, day)
			}
		}
		return sendItems(ctx, rows, opts, results)
	})
}

// readInteractionStats requests one day at a time: Gong aggregates interaction stats over the
// whole requested range.
func (s *GongSource) readInteractionStats(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	table := "stats_interaction"
	start, end, err := s.statsDays(ctx, table, opts)
	if err != nil {
		return err
	}
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		date := day.Format(dayLayout)
		pr := pageRequest{
			table:    table,
			method:   http.MethodPost,
			endpoint: "/v2/stats/interaction",
			body: map[string]interface{}{"filter": map[string]interface{}{
				"fromDate": date,
				"toDate":   day.AddDate(0, 0, 1).Format(dayLayout),
			}},
			emptyOn404: true,
		}
		err := s.paginate(ctx, pr, func(page map[string]interface{}) error {
			rows := pageItems(page, "peopleInteractionStats")
			for _, row := range rows {
				row["date"] = date
				row["timeZone"] = page["timeZone"]
			}
			return sendItems(ctx, rows, opts, results)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func sendItems(ctx context.Context, items []map[string]interface{}, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var batch []map[string]interface{}
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert gong records to Arrow: %w", err)
		}
		select {
		case results <- source.RecordBatchResult{Batch: record}:
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		}
		batch = nil
		accBytes = 0
		return nil
	}

	for _, row := range items {
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(row)
			if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			accBytes += rowBytes
		}
		batch = append(batch, row)
	}
	return flush()
}
