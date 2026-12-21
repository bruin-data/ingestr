package applovin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	baseURL               = "https://r.applovin.com"
	defaultParallelism    = 5
	parallelThresholdDays = 7 // if date range > this, use parallel fetching
)

type ReportType string

const (
	ReportTypePublisher  ReportType = "publisher"
	ReportTypeAdvertiser ReportType = "advertiser"
)

var publisherColumns = []string{
	"ad_type", "application", "application_is_hidden", "bidding_integration",
	"clicks", "country", "ctr", "day", "device_type", "ecpm", "hour",
	"impressions", "package_name", "placement_type", "platform", "revenue",
	"size", "store_id", "zone", "zone_id",
}

var advertiserColumns = []string{
	"ad", "ad_creative_type", "ad_id", "ad_type", "average_cpa", "average_cpc",
	"campaign", "campaign_ad_type", "campaign_bid_goal", "campaign_id_external",
	"campaign_package_name", "campaign_roas_goal", "campaign_store_id",
	"campaign_type", "clicks", "conversions", "conversion_rate", "cost",
	"country", "creative_set", "creative_set_id", "ctr", "custom_page_id",
	"day", "device_type", "external_placement_id", "first_purchase", "hour",
	"impressions", "installs", "optimization_day_target", "placement_type",
	"platform", "redownloads", "sales", "size", "target_event", "traffic_source",
}

// probabilisticColumns excludes "installs" and "redownloads" from advertiser columns
var probabilisticColumns = []string{
	"ad", "ad_creative_type", "ad_id", "ad_type", "average_cpa", "average_cpc",
	"campaign", "campaign_ad_type", "campaign_bid_goal", "campaign_id_external",
	"campaign_package_name", "campaign_roas_goal", "campaign_store_id",
	"campaign_type", "clicks", "conversions", "conversion_rate", "cost",
	"country", "creative_set", "creative_set_id", "ctr", "custom_page_id",
	"day", "device_type", "external_placement_id", "first_purchase", "hour",
	"impressions", "optimization_day_target", "placement_type",
	"platform", "sales", "size", "target_event", "traffic_source",
}

// skaColumns same as advertiser columns
var skaColumns = []string{
	"ad", "ad_creative_type", "ad_id", "ad_type", "average_cpa", "average_cpc",
	"campaign", "campaign_ad_type", "campaign_bid_goal", "campaign_id_external",
	"campaign_package_name", "campaign_roas_goal", "campaign_store_id",
	"campaign_type", "clicks", "conversions", "conversion_rate", "cost",
	"country", "creative_set", "creative_set_id", "ctr", "custom_page_id",
	"day", "device_type", "external_placement_id", "first_purchase", "hour",
	"impressions", "installs", "optimization_day_target", "placement_type",
	"platform", "redownloads", "sales", "size", "target_event", "traffic_source",
}

// typeHints defines the expected data types for columns
// AppLovin API returns all values as strings, so we need to convert them
var typeHints = map[string]schema.DataType{
	"application_is_hidden": schema.TypeBoolean,
	"average_cpa":           schema.TypeFloat64,
	"average_cpc":           schema.TypeFloat64,
	"campaign_bid_goal":     schema.TypeFloat64,
	"campaign_roas_goal":    schema.TypeFloat64,
	"clicks":                schema.TypeInt64,
	"conversions":           schema.TypeInt64,
	"conversion_rate":       schema.TypeFloat64,
	"cost":                  schema.TypeFloat64,
	"ctr":                   schema.TypeFloat64,
	"day":                   schema.TypeDate,
	"ecpm":                  schema.TypeFloat64,
	"first_purchase":        schema.TypeInt64,
	"impressions":           schema.TypeInt64,
	"installs":              schema.TypeInt64,
	"redownloads":           schema.TypeInt64,
	"revenue":               schema.TypeFloat64,
	"sales":                 schema.TypeFloat64,
}

type dateFetchTask struct {
	startDate string
	endDate   string
}

type dateFetchResult struct {
	data []map[string]interface{}
	err  error
}

type reportRequest struct {
	endpoint   string
	columns    []string
	reportType ReportType
	filters    url.Values
}

type AppLovinSource struct {
	apiKey string
	client *httpclient.Client
}

func NewAppLovinSource() *AppLovinSource {
	return &AppLovinSource{}
}

func (s *AppLovinSource) Schemes() []string {
	return []string{"applovin"}
}

func (s *AppLovinSource) Connect(ctx context.Context, uri string) error {
	apiKey, err := parseAppLovinURI(uri)
	if err != nil {
		return err
	}

	s.apiKey = apiKey
	s.client = httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(5*time.Minute),
		httpclient.WithRateLimiter(5, 2),
		httpclient.WithDebug(config.DebugMode),
	)

	config.Debug("[APPLOVIN] Connected successfully")
	return nil
}

func parseAppLovinURI(uri string) (string, error) {
	if !strings.HasPrefix(uri, "applovin://") {
		return "", fmt.Errorf("invalid applovin URI: must start with applovin://")
	}

	rest := strings.TrimPrefix(uri, "applovin://")
	if rest == "" || rest == "?" {
		return "", fmt.Errorf("api_key is required in applovin URI")
	}

	rest = strings.TrimPrefix(rest, "?")

	values, err := url.ParseQuery(rest)
	if err != nil {
		return "", fmt.Errorf("failed to parse applovin URI query: %w", err)
	}

	apiKey := values.Get("api_key")
	if apiKey == "" {
		return "", fmt.Errorf("api_key is required in applovin URI")
	}

	return apiKey, nil
}

func (s *AppLovinSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *AppLovinSource) HandlesIncrementality() bool {
	return true
}

// Every AppLovin report response is the complete set of rows for the requested
// days, and dimension columns may come back null, so tables are keyless and each
// run replaces the requested days wholesale via delete+insert on "day".
func (s *AppLovinSource) dayReplaceTable(name string, req reportRequest) source.SourceTable {
	return &source.DynamicSourceTable{
		TableName:           name,
		TableIncrementalKey: "day",
		TableStrategy:       config.StrategyDeleteInsert,
		KnownSchema:         false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("applovin source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.readTable(ctx, req, opts)
		},
	}
}

func (s *AppLovinSource) getTables(filters url.Values) map[string]source.SourceTable {
	table := func(name, endpoint string, columns []string, reportType ReportType) source.SourceTable {
		return s.dayReplaceTable(name, reportRequest{endpoint: endpoint, columns: columns, reportType: reportType, filters: filters})
	}
	return map[string]source.SourceTable{
		"publisher-report":                table("publisher-report", "report", publisherColumns, ReportTypePublisher),
		"advertiser-report":               table("advertiser-report", "report", advertiserColumns, ReportTypeAdvertiser),
		"advertiser-probabilistic-report": table("advertiser-probabilistic-report", "probabilisticReport", probabilisticColumns, ReportTypeAdvertiser),
		"advertiser-ska-report":           table("advertiser-ska-report", "skaReport", skaColumns, ReportTypeAdvertiser),
	}
}

func (s *AppLovinSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	name, filters, err := parseTableFilters(req.Name)
	if err != nil {
		return nil, err
	}

	// Handle custom reports: custom:{endpoint}:{report_type}:{dimensions}
	if strings.HasPrefix(name, "custom:") {
		return s.createCustomReportTable(name, filters)
	}

	tables := s.getTables(filters)
	table, ok := tables[name]
	if !ok {
		names := make([]string, 0, len(tables))
		for t := range tables {
			names = append(names, t)
		}
		slices.Sort(names)
		return nil, fmt.Errorf("unsupported table: %s (supported: %v, or custom:{endpoint}:{report_type}:{dimensions})", name, names)
	}
	return table, nil
}

// parseTableFilters splits an optional "?filter_<column>=<v1,v2>&..." suffix off
// a table name. The filters are forwarded verbatim to the AppLovin API.
func parseTableFilters(name string) (string, url.Values, error) {
	base, query, found := strings.Cut(name, "?")
	if !found {
		return name, nil, nil
	}
	filters, err := url.ParseQuery(query)
	if err != nil {
		return "", nil, fmt.Errorf("failed to parse applovin table filters %q: %w", query, err)
	}
	for key, values := range filters {
		if !strings.HasPrefix(key, "filter_") || key == "filter_" {
			return "", nil, fmt.Errorf("unsupported applovin table parameter %q: only filter_<column> parameters are allowed (e.g. %s?filter_campaign_package_name=com.example.app)", key, base)
		}
		if len(values) != 1 {
			return "", nil, fmt.Errorf("applovin filter %q is given %d times; pass multiple values comma-separated instead", key, len(values))
		}
	}
	return base, filters, nil
}

func (s *AppLovinSource) createCustomReportTable(spec string, filters url.Values) (source.SourceTable, error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 4 {
		return nil, fmt.Errorf("custom report should be in format 'custom:{endpoint}:{report_type}:{dimensions}'")
	}

	endpoint := strings.TrimSpace(parts[1])
	reportTypeStr := strings.TrimSpace(parts[2])
	dimensionsStr := strings.TrimSpace(parts[3])

	var reportType ReportType
	switch reportTypeStr {
	case "publisher":
		reportType = ReportTypePublisher
	case "advertiser":
		reportType = ReportTypeAdvertiser
	default:
		return nil, fmt.Errorf("invalid report_type: %s (must be 'publisher' or 'advertiser')", reportTypeStr)
	}

	columns := strings.Split(dimensionsStr, ",")
	for i := range columns {
		columns[i] = strings.TrimSpace(columns[i])
	}

	// Ensure "day" is included for API request
	if !slices.Contains(columns, "day") {
		columns = append(columns, "day")
	}

	return s.dayReplaceTable("custom_report", reportRequest{endpoint: endpoint, columns: columns, reportType: reportType, filters: filters}), nil
}

func (s *AppLovinSource) readTable(ctx context.Context, req reportRequest, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	schemaCols := buildSchemaColumns(req.columns)
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		if err := s.fetch(ctx, req, schemaCols, opts, results); err != nil {
			select {
			case results <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
		}
	}()

	return results, nil
}

// fetch requests the interval (one request per day for long ranges) and fails
// on the first failed request: delete+insert replaces every requested day, so
// skipping a failed day would delete its existing rows.
func (s *AppLovinSource) fetch(ctx context.Context, req reportRequest, schemaCols []schema.Column, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	start, end, err := parseTimeInterval(opts.IntervalStart, opts.IntervalEnd)
	if err != nil {
		return err
	}

	start, end = calendarDay(start), calendarDay(end)
	startDate := start.Format("2006-01-02")
	endDate := end.Format("2006-01-02")
	config.Debug("[APPLOVIN] Reading %s report from %s to %s", req.endpoint, startDate, endDate)

	var dateRanges []dateFetchTask
	if int(end.Sub(start).Hours()/24) > parallelThresholdDays {
		for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
			dateStr := d.Format("2006-01-02")
			dateRanges = append(dateRanges, dateFetchTask{startDate: dateStr, endDate: dateStr})
		}
	} else {
		dateRanges = append(dateRanges, dateFetchTask{startDate: startDate, endDate: endDate})
	}

	parallelism := opts.Parallelism
	if parallelism <= 0 {
		parallelism = defaultParallelism
	}
	parallelism = min(parallelism, len(dateRanges))

	config.Debug("[APPLOVIN] Fetching %d range(s) with parallelism %d", len(dateRanges), parallelism)

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	taskChan := make(chan dateFetchTask, len(dateRanges))
	for _, dr := range dateRanges {
		taskChan <- dr
	}
	close(taskChan)

	resultChan := make(chan dateFetchResult)
	var wg sync.WaitGroup
	for i := 0; i < parallelism; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for task := range taskChan {
				if ctx.Err() != nil {
					return
				}
				data, err := s.fetchReport(ctx, req, task.startDate, task.endDate)
				if err != nil {
					err = fmt.Errorf("failed to fetch applovin %s report for %s to %s: %w", req.endpoint, task.startDate, task.endDate, err)
				} else {
					config.Debug("[APPLOVIN] Fetched %d records for %s to %s", len(data), task.startDate, task.endDate)
				}
				select {
				case resultChan <- dateFetchResult{data: data, err: err}:
				case <-ctx.Done():
					return
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(resultChan)
	}()

	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 1000
	}

	totalLimit := opts.Limit
	totalSent := 0
	var pendingData []map[string]interface{}
	var accBytes int64

	sendBatch := func() error {
		if len(pendingData) == 0 {
			return nil
		}

		record, err := arrowconv.ItemsToArrowRecordWithSchema(pendingData, schemaCols, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert to Arrow: %w", err)
		}

		select {
		case results <- source.RecordBatchResult{Batch: record}:
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		}
		config.Debug("[APPLOVIN] Sent batch with %d records (total: %d)", len(pendingData), totalSent+len(pendingData))
		totalSent += len(pendingData)
		pendingData = nil
		accBytes = 0
		return nil
	}

	for result := range resultChan {
		if result.err != nil {
			return result.err
		}

		for _, item := range result.data {
			if totalLimit > 0 && totalSent+len(pendingData) >= totalLimit {
				return fmt.Errorf("applovin %s report has more than %d rows for %s to %s; a row limit would drop part of a day that delete+insert replaces in full, so raise or remove the limit", req.endpoint, totalLimit, startDate, endDate)
			}

			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(item)
				if len(pendingData) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := sendBatch(); err != nil {
						return err
					}
				}
				accBytes += rowBytes
			}
			pendingData = append(pendingData, item)

			if len(pendingData) >= batchSize {
				if err := sendBatch(); err != nil {
					return err
				}
			}
		}
	}

	return sendBatch()
}

func (s *AppLovinSource) fetchAPI(ctx context.Context, endpoint string, params map[string]string) (map[string]interface{}, error) {
	config.Debug("[APPLOVIN] Fetching: %s/%s", baseURL, endpoint)

	var result map[string]interface{}
	resp, err := s.client.R(ctx).SetQueryParams(params).SetResult(&result).Get("/" + endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch %s: %w", endpoint, errors.New(sanitizeError(err, s.apiKey)))
	}

	config.Debug("[APPLOVIN] Response status: %d, body length: %d", resp.StatusCode(), len(resp.String()))
	if len(resp.String()) < 2000 {
		config.Debug("[APPLOVIN] Response body: %s", resp.String())
	}

	if resp.StatusCode() >= 400 {
		return nil, fmt.Errorf("API returned status %d for %s: %s", resp.StatusCode(), endpoint, sanitizeError(errors.New(resp.String()), s.apiKey))
	}

	return result, nil
}

func (s *AppLovinSource) fetchReport(ctx context.Context, req reportRequest, startDate, endDate string) ([]map[string]interface{}, error) {
	params := map[string]string{
		"api_key":     s.apiKey,
		"format":      "json",
		"report_type": string(req.reportType),
		"columns":     strings.Join(req.columns, ","),
		"start":       startDate,
		"end":         endDate,
	}
	for key := range req.filters {
		params[key] = req.filters.Get(key)
	}

	result, err := s.fetchAPI(ctx, req.endpoint, params)
	if err != nil {
		return nil, err
	}

	if result == nil {
		return nil, nil
	}

	// Extract results array from response
	if results, ok := result["results"].([]interface{}); ok {
		var data []map[string]interface{}
		for _, item := range results {
			if m, ok := item.(map[string]interface{}); ok {
				data = append(data, m)
			}
		}
		config.Debug("[APPLOVIN] Parsed %d records from response", len(data))
		return data, nil
	}

	return nil, fmt.Errorf("unexpected response format: missing 'results' array")
}

func parseTimeInterval(intervalStart, intervalEnd interface{}) (startTime, endTime time.Time, err error) {
	config.Debug("[APPLOVIN] parseTimeInterval called with start=%v (%T), end=%v (%T)", intervalStart, intervalStart, intervalEnd, intervalEnd)

	// interval_start is required
	if intervalStart == nil || isNilPointer(intervalStart) {
		return time.Time{}, time.Time{}, fmt.Errorf("interval_start is required for AppLovin source. Use --interval-start flag (e.g., --interval-start 2024-01-01)")
	}

	// interval_end is required
	if intervalEnd == nil || isNilPointer(intervalEnd) {
		return time.Time{}, time.Time{}, fmt.Errorf("interval_end is required for AppLovin source. Use --interval-end flag (e.g., --interval-end 2024-12-31)")
	}

	startTime = parseTimestamp(intervalStart, time.Time{})
	endTime = parseTimestamp(intervalEnd, time.Time{})

	if startTime.IsZero() {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid interval_start value")
	}
	if endTime.IsZero() {
		return time.Time{}, time.Time{}, fmt.Errorf("invalid interval_end value")
	}

	config.Debug("[APPLOVIN] Parsed time: start=%s, end=%s", startTime.Format("2006-01-02"), endTime.Format("2006-01-02"))
	return startTime, endTime, nil
}

// calendarDay drops the time of day without shifting the date, matching how
// delete+insert turns the interval bounds into the days it deletes.
func calendarDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func parseTimestamp(value interface{}, defaultVal time.Time) time.Time {
	if value == nil {
		return defaultVal
	}

	switch v := value.(type) {
	case time.Time:
		return v
	case *time.Time:
		if v != nil {
			return *v
		}
	}
	return defaultVal
}

func isNilPointer(v interface{}) bool {
	if v == nil {
		return true
	}
	switch val := v.(type) {
	case *time.Time:
		return val == nil
	}
	return false
}

func sanitizeError(err error, apiKey string) string {
	return strings.ReplaceAll(err.Error(), apiKey, "***")
}

func excludeColumns(columns []string, exclude map[string]bool) []string {
	result := make([]string, 0, len(columns))
	for _, col := range columns {
		if !exclude[col] {
			result = append(result, col)
		}
	}
	return result
}

func buildSchemaColumns(columns []string) []schema.Column {
	cols := make([]schema.Column, len(columns))
	for i, name := range columns {
		dt, ok := typeHints[name]
		if !ok {
			dt = schema.TypeString
		}
		cols[i] = schema.Column{
			Name:     name,
			DataType: dt,
			Nullable: true,
		}
	}
	return cols
}

var _ source.Source = (*AppLovinSource)(nil)
