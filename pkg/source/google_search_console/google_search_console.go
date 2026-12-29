package google_search_console

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"google.golang.org/api/option"
	searchconsole "google.golang.org/api/searchconsole/v1"
	htransport "google.golang.org/api/transport/http"
)

const (
	maxRowsPerRequest   = 25000
	defaultParallelism  = 5
	defaultLookbackDays = 30
	timeColumn          = "date"
)

// Search Analytics `scope` values. The API's `scope` request field selects
// overall performance (the default, which already includes generative AI
// features) or generative AI features only (AI Overviews and AI Mode, data from
// 2026-05-18, valid for type web/webMultimodal/discover, no position returned).
// The Go client library (google.golang.org/api searchconsole/v1, checked up to
// v0.317.0) has no Scope field, so a scoped query is sent as raw JSON.
const (
	scopeOverall      = "overall"
	scopeGenerativeAI = "generativeAi"
	defaultAPIBaseURL = "https://searchconsole.googleapis.com/webmasters/v3"
)

const (
	granularityHourly = "hourly"
	granularityDaily  = "daily"
)

var validDimensions = map[string]struct{}{
	"country":          {},
	"device":           {},
	"page":             {},
	"query":            {},
	"searchAppearance": {},
}

type tableConfig struct {
	name           string
	granularity    string
	dimensions     []string
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
}

func (cfg *tableConfig) timeDimension() string {
	switch cfg.granularity {
	case granularityHourly:
		return "hour"
	case granularityDaily:
		return "date"
	default:
		return ""
	}
}

func (cfg *tableConfig) apiDimensions() []string {
	dims := make([]string, 0, len(cfg.dimensions)+1)
	if td := cfg.timeDimension(); td != "" {
		dims = append(dims, td)
	}
	return append(dims, cfg.dimensions...)
}

func (cfg *tableConfig) dataState() string {
	if cfg.granularity == granularityHourly {
		return "HOURLY_ALL"
	}
	return ""
}

type GoogleSearchConsoleSource struct {
	client *searchconsole.Service
	sites  []string

	// scope is "" (SDK path, unchanged behaviour), "overall" or "generativeAi".
	// A non-empty scope sends Search Analytics queries through httpClient.
	scope      string
	httpClient *http.Client
	apiBaseURL string
}

func NewGoogleSearchConsoleSource() *GoogleSearchConsoleSource {
	return &GoogleSearchConsoleSource{}
}

func (s *GoogleSearchConsoleSource) Schemes() []string {
	return []string{"gsc", "googlesearchconsole"}
}

func (s *GoogleSearchConsoleSource) Connect(ctx context.Context, uri string) error {
	credJSON, sites, err := parseConnectionURI(uri)
	if err != nil {
		return err
	}

	var opts []option.ClientOption
	if len(credJSON) > 0 {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, credJSON))
	}

	scope, err := parseScope(uri)
	if err != nil {
		return err
	}

	client, err := searchconsole.NewService(ctx, opts...)
	if err != nil {
		return fmt.Errorf("failed to create search console service: %w", err)
	}

	if scope != "" {
		httpOpts := append([]option.ClientOption{option.WithScopes(searchconsole.WebmastersReadonlyScope)}, opts...)
		hc, _, err := htransport.NewClient(ctx, httpOpts...)
		if err != nil {
			return fmt.Errorf("failed to create search console http client: %w", err)
		}
		s.httpClient = hc
		s.apiBaseURL = defaultAPIBaseURL
	}

	s.client = client
	s.sites = sites
	s.scope = scope

	config.Debug("[GOOGLE SEARCH CONSOLE] Connected to %d sites", len(sites))
	return nil
}

func (s *GoogleSearchConsoleSource) Close(ctx context.Context) error {
	return nil
}

func (s *GoogleSearchConsoleSource) HandlesIncrementality() bool {
	return true
}

func (s *GoogleSearchConsoleSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("table name is required for google search console source")
	}

	cfg, err := buildTableConfig(req.Name)
	if err != nil {
		return nil, err
	}
	if err := validateScopeDimensions(s.scope, cfg); err != nil {
		return nil, err
	}

	// `sites`, `sitemaps` and `searchAppearance` default to StrategyReplace because
	// each is a full snapshot. But sitemaps and searchAppearance are PER-SITE API
	// calls, and all three declare primary keys that already include site_url — so a
	// caller ingesting SEVERAL sites into ONE destination table must be able to ask
	// for merge. Without this, every site truncates the previous one and only the
	// last survives, silently.
	// Honour an explicitly-supplied strategy, exactly as other sources do. The
	// replace default is unchanged when the caller says nothing.
	strategy := cfg.strategy
	if req.StrategySet {
		strategy = req.Strategy
	}

	return &source.DynamicSourceTable{
		TableName:           req.Name,
		TablePrimaryKeys:    cfg.primaryKeys,
		TableIncrementalKey: cfg.incrementalKey,
		TableStrategy:       strategy,
		KnownSchema:         false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("google search console source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, cfg, opts)
		},
	}, nil
}

func buildTableConfig(table string) (*tableConfig, error) {
	switch table {
	case "sites":
		return &tableConfig{
			name:        table,
			primaryKeys: []string{"site_url"},
			strategy:    config.StrategyReplace,
		}, nil
	case "sitemaps":
		return &tableConfig{
			name:        table,
			primaryKeys: []string{"site_url", "path"},
			strategy:    config.StrategyReplace,
		}, nil
	case "searchAppearance":
		// Search appearance cannot be combined with any other dimension
		return &tableConfig{
			name:        table,
			dimensions:  []string{"searchAppearance"},
			primaryKeys: []string{"site_url", "searchAppearance"},
			strategy:    config.StrategyReplace,
		}, nil
	}

	return buildSearchAnalyticsConfig(table)
}

// buildSearchAnalyticsConfig parses a "<granularity>:<dimensions>" table name,
// e.g. "daily:query,country". The dimensions part is optional
func buildSearchAnalyticsConfig(table string) (*tableConfig, error) {
	gran, rest, _ := strings.Cut(table, ":")
	gran = strings.ToLower(strings.TrimSpace(gran))
	if !isValidGranularity(gran) {
		return nil, fmt.Errorf("invalid table %q; expected one of: sites, sitemaps, searchAppearance, or <granularity>:<dimensions> where granularity is hourly or daily (e.g. daily:query,country)", table)
	}

	dims, err := parseDimensions(rest)
	if err != nil {
		return nil, err
	}
	for _, dim := range dims {
		if dim == "searchAppearance" {
			return nil, fmt.Errorf("searchAppearance cannot be combined with a time granularity or other dimensions; request it on its own with --source-table searchAppearance")
		}
	}

	pks := make([]string, 0, len(dims)+2)
	pks = append(pks, "site_url", timeColumn)
	pks = append(pks, dims...)

	return &tableConfig{
		name:           table,
		granularity:    gran,
		dimensions:     dims,
		primaryKeys:    pks,
		incrementalKey: timeColumn,
		strategy:       config.StrategyMerge,
	}, nil
}

func isValidGranularity(gran string) bool {
	switch gran {
	case granularityHourly, granularityDaily:
		return true
	default:
		return false
	}
}

// parseDimensions splits and validates the comma-separated group-by dimensions.
// An empty list is allowed (a time-only report).
func parseDimensions(raw string) ([]string, error) {
	dims := make([]string, 0)
	for _, dim := range strings.Split(raw, ",") {
		dim = strings.TrimSpace(dim)
		if dim == "" {
			continue
		}
		if _, ok := validDimensions[dim]; !ok {
			return nil, fmt.Errorf("invalid dimension %q; valid dimensions are country, device, page, query, searchAppearance", dim)
		}
		dims = append(dims, dim)
	}
	return dims, nil
}

func (s *GoogleSearchConsoleSource) read(ctx context.Context, cfg *tableConfig, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	// The sites table is a single global call rather than a per-site fan-out.
	if cfg.name == "sites" {
		results := make(chan source.RecordBatchResult, 1)
		go func() {
			defer close(results)
			if err := s.fetchSites(ctx, opts, results); err != nil {
				select {
				case results <- source.RecordBatchResult{Err: err}:
				case <-ctx.Done():
				}
			}
		}()
		return results, nil
	}

	return s.readPerSite(ctx, opts, func(ctx context.Context, siteURL string, out chan<- source.RecordBatchResult) error {
		if cfg.name == "sitemaps" {
			return s.fetchSitemaps(ctx, opts, siteURL, out)
		}
		return s.fetchSearchAnalytics(ctx, cfg, opts, siteURL, out)
	}), nil
}

func (s *GoogleSearchConsoleSource) readPerSite(ctx context.Context, opts source.ReadOptions, fn func(ctx context.Context, siteURL string, out chan<- source.RecordBatchResult) error) <-chan source.RecordBatchResult {
	parallelism := opts.Parallelism
	if parallelism <= 0 {
		parallelism = defaultParallelism
	}
	if parallelism > len(s.sites) {
		parallelism = len(s.sites)
	}

	ctx, cancel := context.WithCancel(ctx)
	taskChan := make(chan string, len(s.sites))
	results := make(chan source.RecordBatchResult, parallelism*2)

	var wg sync.WaitGroup
	for range parallelism {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for siteURL := range taskChan {
				select {
				case <-ctx.Done():
					return
				default:
				}

				if err := fn(ctx, siteURL, results); err != nil {
					select {
					case results <- source.RecordBatchResult{Err: err}:
					case <-ctx.Done():
					}
					cancel()
					return
				}
			}
		}()
	}

	go func() {
		defer close(taskChan)
		for _, siteURL := range s.sites {
			select {
			case taskChan <- siteURL:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		wg.Wait()
		close(results)
		cancel()
	}()

	return results
}

func (s *GoogleSearchConsoleSource) fetchSearchAnalytics(ctx context.Context, cfg *tableConfig, opts source.ReadOptions, siteURL string, out chan<- source.RecordBatchResult) error {
	now := time.Now().UTC()
	startDate := now.AddDate(0, 0, -defaultLookbackDays)
	endDate := now
	if opts.IntervalStart != nil {
		startDate = *opts.IntervalStart
	}
	if opts.IntervalEnd != nil {
		endDate = *opts.IntervalEnd
	}

	apiDims := cfg.apiDimensions()
	hasTime := cfg.timeDimension() != ""
	dataState := cfg.dataState()

	var items []map[string]any
	var accBytes int64
	flush := func() error {
		if len(items) == 0 {
			return nil
		}
		rec, err := arrowconv.ItemsToArrowRecordWithSchema(items, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert to arrow: %w", err)
		}
		select {
		case out <- source.RecordBatchResult{Batch: rec}:
		case <-ctx.Done():
			return ctx.Err()
		}
		items = nil
		accBytes = 0
		return nil
	}

	for startRow := int64(0); ; startRow += maxRowsPerRequest {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		req := &searchconsole.SearchAnalyticsQueryRequest{
			StartDate:  startDate.Format("2006-01-02"),
			EndDate:    endDate.Format("2006-01-02"),
			Dimensions: apiDims,
			RowLimit:   maxRowsPerRequest,
			StartRow:   startRow,
			// AggregationType is left as the default (AUTO): the API aggregates by page
			// for page/searchAppearance dimensions and by property otherwise.
		}
		if dataState != "" {
			req.DataState = dataState
		}

		resp, err := s.querySearchAnalytics(ctx, siteURL, req)
		if err != nil {
			return fmt.Errorf("failed to query search analytics for site %q: %w", siteURL, err)
		}
		if len(resp.Rows) == 0 {
			break
		}

		for _, row := range resp.Rows {
			item := make(map[string]any, len(apiDims)+5)
			item["site_url"] = siteURL
			for i, dim := range apiDims {
				if i >= len(row.Keys) {
					continue
				}
				if i == 0 && hasTime {
					raw := row.Keys[i]
					if cfg.granularity == granularityHourly {
						if t, err := time.Parse(time.RFC3339, raw); err == nil {
							item[timeColumn] = t.UTC()
						} else {
							item[timeColumn] = raw
						}
					} else if t, err := time.ParseInLocation("2006-01-02", raw, time.UTC); err == nil {
						item[timeColumn] = t
					} else {
						item[timeColumn] = raw
					}
				} else {
					item[dim] = row.Keys[i]
				}
			}
			item["clicks"] = int64(row.Clicks)
			item["impressions"] = int64(row.Impressions)
			item["ctr"] = row.Ctr
			// generativeAi responses carry no position; writing Go's zero value would
			// read as "rank 0", so the column is left out for that scope.
			if s.scope != scopeGenerativeAI {
				item["position"] = row.Position
			}

			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(item)
				if len(items) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						return err
					}
				}
				accBytes += rowBytes
			}
			items = append(items, item)
		}

		if err := flush(); err != nil {
			return err
		}

		config.Debug("[GOOGLE SEARCH CONSOLE] Site %q: fetched %d rows (startRow: %d)", siteURL, len(resp.Rows), startRow)

		if int64(len(resp.Rows)) < maxRowsPerRequest {
			break
		}
	}

	return nil
}

func (s *GoogleSearchConsoleSource) fetchSites(ctx context.Context, opts source.ReadOptions, out chan<- source.RecordBatchResult) error {
	resp, err := s.client.Sites.List().Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("failed to list sites: %w", err)
	}

	if len(resp.SiteEntry) == 0 {
		return nil
	}

	var items []map[string]any
	var accBytes int64
	flush := func() error {
		if len(items) == 0 {
			return nil
		}
		rec, err := arrowconv.ItemsToArrowRecordWithSchema(items, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert to arrow: %w", err)
		}
		select {
		case out <- source.RecordBatchResult{Batch: rec}:
		case <-ctx.Done():
			return ctx.Err()
		}
		items = nil
		accBytes = 0
		return nil
	}

	for _, site := range resp.SiteEntry {
		item := map[string]any{
			"site_url":         site.SiteUrl,
			"permission_level": site.PermissionLevel,
		}
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(item)
			if len(items) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			accBytes += rowBytes
		}
		items = append(items, item)
	}

	if err := flush(); err != nil {
		return err
	}

	config.Debug("[GOOGLE SEARCH CONSOLE] fetched %d sites", len(resp.SiteEntry))
	return nil
}

func (s *GoogleSearchConsoleSource) fetchSitemaps(ctx context.Context, opts source.ReadOptions, siteURL string, out chan<- source.RecordBatchResult) error {
	resp, err := s.client.Sitemaps.List(siteURL).Context(ctx).Do()
	if err != nil {
		return fmt.Errorf("failed to list sitemaps for site %q: %w", siteURL, err)
	}

	if len(resp.Sitemap) == 0 {
		return nil
	}

	var items []map[string]any
	var accBytes int64
	flush := func() error {
		if len(items) == 0 {
			return nil
		}
		rec, err := arrowconv.ItemsToArrowRecordWithSchema(items, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert to arrow: %w", err)
		}
		select {
		case out <- source.RecordBatchResult{Batch: rec}:
		case <-ctx.Done():
			return ctx.Err()
		}
		items = nil
		accBytes = 0
		return nil
	}

	for _, sm := range resp.Sitemap {
		item := map[string]any{
			"site_url":          siteURL,
			"path":              sm.Path,
			"type":              sm.Type,
			"is_pending":        sm.IsPending,
			"is_sitemaps_index": sm.IsSitemapsIndex,
			"last_downloaded":   parseTimestamp(sm.LastDownloaded),
			"last_submitted":    parseTimestamp(sm.LastSubmitted),
			"errors":            sm.Errors,
			"warnings":          sm.Warnings,
		}
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(item)
			if len(items) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			accBytes += rowBytes
		}
		items = append(items, item)
	}

	if err := flush(); err != nil {
		return err
	}

	config.Debug("[GOOGLE SEARCH CONSOLE] Site %q: fetched %d sitemaps", siteURL, len(resp.Sitemap))
	return nil
}

func parseTimestamp(raw string) any {
	if raw == "" {
		return nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC()
	}
	return raw
}

// parseScope reads the optional `scope` URI parameter. Matching is
// case-insensitive; the canonical API spelling is returned.
func parseScope(uri string) (string, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("failed to parse google search console URI: %w", err)
	}
	raw := strings.TrimSpace(parsed.Query().Get("scope"))
	switch strings.ToLower(raw) {
	case "":
		return "", nil
	case strings.ToLower(scopeOverall):
		return scopeOverall, nil
	case strings.ToLower(scopeGenerativeAI), "generative_ai":
		return scopeGenerativeAI, nil
	default:
		return "", fmt.Errorf("invalid scope %q; valid values are overall and generativeAi", raw)
	}
}

// querySearchAnalytics runs one Search Analytics page. Without a scope it uses
// the client library exactly as before; with one it POSTs the same request plus
// `scope` and decodes the documented response shape.
func (s *GoogleSearchConsoleSource) querySearchAnalytics(ctx context.Context, siteURL string, req *searchconsole.SearchAnalyticsQueryRequest) (*searchconsole.SearchAnalyticsQueryResponse, error) {
	if s.scope == "" {
		return s.client.Searchanalytics.Query(siteURL, req).Context(ctx).Do()
	}

	// Marshal the library's request, then add `scope`. Embedding the request in a
	// wrapper struct does NOT work: SearchAnalyticsQueryRequest has its own
	// MarshalJSON, which the wrapper inherits, so the extra field is dropped.
	base, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to encode search analytics request: %w", err)
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(base, &fields); err != nil {
		return nil, fmt.Errorf("failed to encode search analytics request: %w", err)
	}
	fields["scope"], _ = json.Marshal(s.scope)
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("failed to encode search analytics request: %w", err)
	}
	endpoint := fmt.Sprintf("%s/sites/%s/searchAnalytics/query", s.apiBaseURL, url.PathEscape(siteURL))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	httpResp, err := s.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = httpResp.Body.Close() }()
	respBody, err := io.ReadAll(io.LimitReader(httpResp.Body, 256<<20))
	if err != nil {
		return nil, fmt.Errorf("failed to read search analytics response: %w", err)
	}
	if httpResp.StatusCode != http.StatusOK {
		msg := string(respBody)
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return nil, fmt.Errorf("search analytics query (scope=%s) returned HTTP %d: %s", s.scope, httpResp.StatusCode, msg)
	}

	var out searchconsole.SearchAnalyticsQueryResponse
	if err := json.Unmarshal(respBody, &out); err != nil {
		return nil, fmt.Errorf("failed to decode search analytics response: %w", err)
	}
	return &out, nil
}

// validateScopeDimensions fails early on a grouping the API refuses for the
// generativeAi scope. Measured 2026-12-10: grouping by query answers HTTP 400
// "Request for scope GENERATIVE_AI cannot be grouped by QUERY", and
// searchAppearance is refused too; date, page, country and device work.
func validateScopeDimensions(scope string, cfg *tableConfig) error {
	if scope != scopeGenerativeAI {
		return nil
	}
	if cfg.name == "sites" || cfg.name == "sitemaps" {
		return fmt.Errorf("scope=%s applies to search analytics tables only, not %q", scope, cfg.name)
	}
	for _, dim := range cfg.dimensions {
		if dim == "query" || dim == "searchAppearance" {
			return fmt.Errorf("scope=%s cannot be grouped by %s (the API refuses it); use page, country or device", scope, dim)
		}
	}
	return nil
}

func parseConnectionURI(uri string) (credJSON []byte, sites []string, err error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse google search console URI: %w", err)
	}

	if parsed.Scheme != "gsc" && parsed.Scheme != "googlesearchconsole" {
		return nil, nil, fmt.Errorf("invalid google search console URI: must start with gsc:// or googlesearchconsole://")
	}

	params := parsed.Query()

	credPath := params.Get("credentials_path")
	credBase64 := params.Get("credentials_base64")

	// Credentials are optional: when neither is provided, the client falls back
	// to Application Default Credentials (e.g. the gcloud ADC file on the machine).
	switch {
	case credPath != "":
		credJSON, err = os.ReadFile(credPath)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read credentials file: %w", err)
		}
	case credBase64 != "":
		credJSON, err = base64.StdEncoding.DecodeString(credBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to decode credentials_base64: %w", err)
		}
	}

	rawSite := params.Get("site_url")
	if rawSite == "" {
		return nil, nil, fmt.Errorf("site_url is required to connect to Google Search Console")
	}

	seen := make(map[string]struct{})
	for _, site := range strings.Split(rawSite, ",") {
		site = strings.TrimSpace(site)
		if site == "" {
			continue
		}
		if _, ok := seen[site]; ok {
			continue
		}
		seen[site] = struct{}{}
		sites = append(sites, site)
	}
	if len(sites) == 0 {
		return nil, nil, fmt.Errorf("site_url is required to connect to Google Search Console")
	}

	return credJSON, sites, nil
}

var _ source.Source = (*GoogleSearchConsoleSource)(nil)
