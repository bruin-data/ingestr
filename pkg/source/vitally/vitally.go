package vitally

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	usBaseURLFormat = "https://%s.rest.vitally.io/resources"
	euBaseURL       = "https://rest.vitally-eu.io/resources"
	// Vitally REST API: 1000 requests/min token bucket; we use ~800/min.
	rateLimit      = 13.3
	rateLimitBurst = 5
	maxPageSize    = 100
	retryCount     = 5
	retryMaxWait   = 60 * time.Second
	updatedAtField = "updatedAt"
)

type tableMeta struct {
	endpoint string
	params   map[string]string
	// merge tables are read sorted by updatedAt and merged on id.
	merge bool
	// archived tables are read twice: active items, then archived=true for deleted ones.
	archived bool
}

var supportedTables = map[string]tableMeta{
	"accounts":                {endpoint: "/accounts", params: map[string]string{"status": "activeOrChurned"}, merge: true},
	"organizations":           {endpoint: "/organizations", merge: true},
	"users":                   {endpoint: "/users", merge: true},
	"conversations":           {endpoint: "/conversations", merge: true},
	"notes":                   {endpoint: "/notes", merge: true, archived: true},
	"tasks":                   {endpoint: "/tasks", merge: true, archived: true},
	"projects":                {endpoint: "/projects", merge: true, archived: true},
	"meetings":                {endpoint: "/meetings", merge: true, archived: true},
	"nps_responses":           {endpoint: "/npsResponses", merge: true},
	"custom_object_instances": {merge: true, archived: true},
	"custom_objects":          {endpoint: "/customObjects"},
	"admins":                  {endpoint: "/admins"},
	"note_categories":         {endpoint: "/noteCategories"},
	"custom_fields":           {},
}

// customFieldModels are the values /customFields accepts for model; customObjects is read per custom object.
var customFieldModels = []string{"users", "accounts", "organizations", "tasks", "notes", "projects", "conversations", "team"}

type VitallySource struct {
	client *httpclient.Client
}

func NewVitallySource() *VitallySource {
	return &VitallySource{}
}

func (s *VitallySource) Schemes() []string {
	return []string{"vitally"}
}

func (s *VitallySource) HandlesIncrementality() bool {
	return true
}

func (s *VitallySource) Connect(ctx context.Context, uri string) error {
	apiKey, baseURL, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.client = newClient(baseURL, apiKey)
	config.Debug("[VITALLY] Connected to %s", baseURL)
	return nil
}

func newClient(baseURL, apiKey string) *httpclient.Client {
	return httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(60*time.Second),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, time.Second, retryMaxWait),
		httpclient.WithRetryStrategy(retryStrategy),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(httpclient.NewBasicAuth(apiKey, "")),
	)
}

func parseURI(uri string) (apiKey, baseURL string, err error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("invalid vitally URI: %w", err)
	}
	if parsed.Scheme != "vitally" {
		return "", "", fmt.Errorf("invalid vitally URI: must start with vitally://")
	}

	q := parsed.Query()
	apiKey = q.Get("api_key")
	if apiKey == "" {
		return "", "", fmt.Errorf("api_key is required in vitally URI: vitally://?api_key=<key>&subdomain=<subdomain>&region=us")
	}

	region := strings.ToLower(q.Get("region"))
	switch region {
	case "", "us":
		subdomain := q.Get("subdomain")
		if subdomain == "" {
			return "", "", fmt.Errorf("subdomain is required in vitally URI for the us region, e.g. vitally://?api_key=<key>&subdomain=acme")
		}
		return apiKey, fmt.Sprintf(usBaseURLFormat, subdomain), nil
	case "eu":
		return apiKey, euBaseURL, nil
	default:
		return "", "", fmt.Errorf("unsupported vitally region: %s (supported: us, eu)", region)
	}
}

// retryStrategy waits RateLimit-Reset seconds on 429 and backs off exponentially otherwise.
func retryStrategy(resp *httpclient.Response, _ error) (time.Duration, error) {
	attempt := 1
	if resp != nil {
		if resp.StatusCode() == http.StatusTooManyRequests {
			if secs, err := strconv.ParseFloat(resp.Header().Get("RateLimit-Reset"), 64); err == nil && secs >= 0 {
				return time.Duration(secs*float64(time.Second)) + time.Second, nil
			}
		}
		if a := resp.Attempt(); a > 0 {
			attempt = a
		}
	}
	return time.Duration(math.Pow(2, float64(attempt))) * time.Second, nil
}

func (s *VitallySource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func isValidTable(table string) bool {
	_, ok := supportedTables[table]
	return ok
}

func (s *VitallySource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	meta, ok := supportedTables[req.Name]
	if !ok {
		tables := make([]string, 0, len(supportedTables))
		for t := range supportedTables {
			tables = append(tables, t)
		}
		sort.Strings(tables)
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", req.Name, strings.Join(tables, ", "))
	}

	primaryKeys := []string{"id"}
	incrementalKey := ""
	strategy := config.StrategyReplace
	if meta.merge {
		incrementalKey = updatedAtField
		strategy = config.StrategyMerge
	}
	if req.Name == "custom_fields" {
		primaryKeys = nil
	}

	return &source.DynamicSourceTable{
		TableName:            req.Name,
		TablePrimaryKeys:     primaryKeys,
		TableIncrementalKey:  incrementalKey,
		TableStrategy:        strategy,
		TableIgnoresInterval: strategy == config.StrategyReplace,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("vitally source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, req.Name, opts)
		},
	}, nil
}

func (s *VitallySource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	meta, ok := supportedTables[table]
	if !ok {
		return nil, fmt.Errorf("unsupported table: %s", table)
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "custom_object_instances":
			err = s.readCustomObjectInstances(ctx, opts, results)
		case "nps_responses":
			err = s.readNPSResponses(ctx, meta, opts, results)
		case "custom_fields":
			err = s.readCustomFields(ctx, opts, results)
		default:
			err = s.readTable(ctx, table, meta, nil, opts, results)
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

func (s *VitallySource) readTable(ctx context.Context, table string, meta tableMeta, transform func(map[string]any) bool, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	if err := s.paginateAndSend(ctx, table, meta, meta.params, transform, opts, results); err != nil {
		return err
	}
	if !meta.archived {
		return nil
	}

	archivedParams := map[string]string{"archived": "true"}
	for k, v := range meta.params {
		archivedParams[k] = v
	}
	return s.paginateAndSend(ctx, table, meta, archivedParams, transform, opts, results)
}

// paginateAndSend walks one cursor-paginated list. Incremental reads sort by updatedAt descending
// and stop at the first row older than the interval start, since Vitally has no updatedAt filter.
func (s *VitallySource) paginateAndSend(ctx context.Context, table string, meta tableMeta, params map[string]string, transform func(map[string]any) bool, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	sortBy := ""
	var start, end *time.Time
	if meta.merge {
		start, end = opts.IntervalStart, opts.IntervalEnd
		sortBy = "createdAt"
		if start != nil {
			sortBy = updatedAtField
		}
	}

	cursor := ""
	totalSent := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req := s.client.R(ctx).
			SetQueryParams(params).
			SetQueryParam("limit", strconv.Itoa(maxPageSize))
		// Vitally falls back to its default sort on any page that omits sortBy, so send it on every page.
		if sortBy != "" {
			req = req.SetQueryParam("sortBy", sortBy)
		}
		if cursor != "" {
			req = req.SetQueryParam("from", cursor)
		}

		config.Debug("[VITALLY] Fetching %s %s params=%v sortBy=%q from=%q", table, meta.endpoint, params, sortBy, cursor)

		resp, err := req.Get(meta.endpoint)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", table, err)
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("vitally API %s returned status %d: %s", meta.endpoint, resp.StatusCode(), resp.String())
		}

		var page struct {
			Results []map[string]any `json:"results"`
			Next    *string          `json:"next"`
		}
		if err := jsonUseNumber(resp.Body(), &page); err != nil {
			return fmt.Errorf("failed to parse %s response: %w", table, err)
		}

		reachedStart := false
		items := make([]map[string]any, 0, len(page.Results))
		for _, item := range page.Results {
			updatedAt := parseTime(item[updatedAtField])
			if updatedAt != nil {
				if start != nil && updatedAt.Before(*start) {
					reachedStart = true
					break
				}
				if end != nil && updatedAt.After(*end) {
					continue
				}
			}
			if transform != nil && !transform(item) {
				continue
			}
			items = append(items, item)
		}

		n, err := sendItems(ctx, table, items, opts, results)
		if err != nil {
			return err
		}
		totalSent += n

		if reachedStart {
			config.Debug("[VITALLY] %s reached rows older than %s, stopping", table, start)
			break
		}
		if page.Next == nil || *page.Next == "" || len(page.Results) == 0 {
			break
		}
		cursor = *page.Next
	}

	config.Debug("[VITALLY] Finished %s %s: %d records", table, meta.endpoint, totalSent)
	return nil
}

// readNPSResponses reads both targets; a response can be listed under an account and an organization.
func (s *VitallySource) readNPSResponses(ctx context.Context, meta tableMeta, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	seen := map[string]bool{}
	unseen := func(item map[string]any) bool {
		id := fmt.Sprint(item["id"])
		if seen[id] {
			return false
		}
		seen[id] = true
		return true
	}
	for _, target := range []string{"accounts", "organizations"} {
		if err := s.paginateAndSend(ctx, "nps_responses", meta, map[string]string{"target": target}, unseen, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *VitallySource) listCustomObjectIDs(ctx context.Context) ([]string, error) {
	var ids []string
	cursor := ""
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		req := s.client.R(ctx).SetQueryParam("limit", strconv.Itoa(maxPageSize))
		if cursor != "" {
			req = req.SetQueryParam("from", cursor)
		}
		resp, err := req.Get("/customObjects")
		if err != nil {
			return nil, fmt.Errorf("failed to fetch custom objects: %w", err)
		}
		if !resp.IsSuccess() {
			return nil, fmt.Errorf("vitally API /customObjects returned status %d: %s", resp.StatusCode(), resp.String())
		}

		var page struct {
			Results []struct {
				ID string `json:"id"`
			} `json:"results"`
			Next *string `json:"next"`
		}
		if err := json.Unmarshal(resp.Body(), &page); err != nil {
			return nil, fmt.Errorf("failed to parse custom objects response: %w", err)
		}
		for _, obj := range page.Results {
			if obj.ID != "" {
				ids = append(ids, obj.ID)
			}
		}
		if page.Next == nil || *page.Next == "" || len(page.Results) == 0 {
			return ids, nil
		}
		cursor = *page.Next
	}
}

func (s *VitallySource) readCustomObjectInstances(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	ids, err := s.listCustomObjectIDs(ctx)
	if err != nil {
		return err
	}

	for _, id := range ids {
		meta := supportedTables["custom_object_instances"]
		meta.endpoint = "/customObjects/" + url.PathEscape(id) + "/instances"
		setParent := func(item map[string]any) bool {
			if _, ok := item["customObjectId"]; !ok {
				item["customObjectId"] = id
			}
			return true
		}
		if err := s.readTable(ctx, "custom_object_instances", meta, setParent, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *VitallySource) readCustomFields(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	for _, model := range customFieldModels {
		if err := s.sendCustomFields(ctx, map[string]string{"model": model}, opts, results); err != nil {
			return err
		}
	}

	ids, err := s.listCustomObjectIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.sendCustomFields(ctx, map[string]string{"model": "customObjects", "customObjectId": id}, opts, results); err != nil {
			return err
		}
	}
	return nil
}

// sendCustomFields reads one /customFields call, which returns a plain array without paging.
// The query params are copied onto each row because the fields themselves don't name their model.
func (s *VitallySource) sendCustomFields(ctx context.Context, params map[string]string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[VITALLY] Fetching custom_fields params=%v", params)

	resp, err := s.client.R(ctx).SetQueryParams(params).Get("/customFields")
	if err != nil {
		return fmt.Errorf("failed to fetch custom_fields for %v: %w", params, err)
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("vitally API /customFields %v returned status %d: %s", params, resp.StatusCode(), resp.String())
	}

	var items []map[string]any
	if err := jsonUseNumber(resp.Body(), &items); err != nil {
		return fmt.Errorf("failed to parse custom_fields response for %v: %w", params, err)
	}
	for _, item := range items {
		for k, v := range params {
			item[k] = v
		}
	}

	_, err = sendItems(ctx, "custom_fields", items, opts, results)
	return err
}

func sendItems(ctx context.Context, table string, rows []map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) (int, error) {
	sent := 0
	var batch []map[string]any
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to build arrow record for %s: %w", table, err)
		}
		select {
		case results <- source.RecordBatchResult{Batch: record}:
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		}
		sent += len(batch)
		batch = nil
		accBytes = 0
		return nil
	}

	for _, row := range rows {
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(row)
			if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return sent, err
				}
			}
			accBytes += rowBytes
		}
		batch = append(batch, row)
	}
	err := flush()
	return sent, err
}

func jsonUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

func parseTime(v any) *time.Time {
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil
	}
	return &t
}

var _ source.Source = (*VitallySource)(nil)
