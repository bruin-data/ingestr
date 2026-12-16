package avalara

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	productionBaseURL = "https://rest.avatax.com/api/v2"
	sandboxBaseURL    = "https://sandbox-rest.avatax.com/api/v2"

	maxPageSize = 1000
	maxPages    = 100000

	// AvaTax publishes no request-rate limit, only a concurrency limit (RateLimitExceededError, 1723).
	// Requests run one at a time; the limiter just spaces them out.
	rateLimit      = 4.0
	rateLimitBurst = 1

	retryCount   = 5
	retryWait    = 2 * time.Second
	retryMaxWait = 60 * time.Second

	defaultHistoryStart = "2000-01-01"
	historyStartLayout  = "2006-01-02"
	filterTimeLayout    = "2006-01-02T15:04:05Z"

	transactionIncludes = "Lines,Details,Summary"
	clientHeader        = "ingestr; 1.0; ingestr; 1.0; ingestr"

	rateLimitErrorCode   = "RateLimitExceededError"
	rateLimitErrorNumber = "1723"
)

type tableConfig struct {
	path           string
	strategy       config.IncrementalStrategy
	incrementalKey string
	perCompany     bool
}

var tables = map[string]tableConfig{
	"companies":    {path: "/companies", strategy: config.StrategyReplace},
	"transactions": {strategy: config.StrategyMerge, incrementalKey: "modifiedDate", perCompany: true},
	"nexus":        {path: "/nexus", strategy: config.StrategyReplace},
	"tax_codes":    {path: "/taxcodes", strategy: config.StrategyReplace},
	"items":        {path: "/items", strategy: config.StrategyReplace},
}

// AvaTax path segments use their own escapes for these characters, per the ListTransactionsByCompany docs.
var codeEscaper = strings.NewReplacer(
	"/", "_-ava2f-_",
	"+", "_-ava2b-_",
	"?", "_-ava3f-_",
	"%", "_-ava25-_",
	"#", "_-ava23-_",
)

type fetchResult struct {
	RecordsetCount int                      `json:"@recordsetCount"`
	Value          []map[string]interface{} `json:"value"`
	NextLink       string                   `json:"@nextLink"`
}

type errorResult struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Target  string `json:"target"`
		Details []struct {
			Code        string      `json:"code"`
			Number      json.Number `json:"number"`
			Message     string      `json:"message"`
			Description string      `json:"description"`
		} `json:"details"`
	} `json:"error"`
	Title  string `json:"title"`
	Detail string `json:"detail"`
}

type connConfig struct {
	accountID    string
	licenseKey   string
	baseURL      string
	historyStart time.Time
}

type AvalaraSource struct {
	client       *httpclient.Client
	historyStart time.Time
}

func NewAvalaraSource() *AvalaraSource {
	return &AvalaraSource{}
}

func (s *AvalaraSource) Schemes() []string {
	return []string{"avalara"}
}

func (s *AvalaraSource) HandlesIncrementality() bool {
	return true
}

func (s *AvalaraSource) Connect(ctx context.Context, uri string) error {
	cfg, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.historyStart = cfg.historyStart
	s.client = newClient(cfg.baseURL, cfg.accountID, cfg.licenseKey)

	config.Debug("[AVALARA] Connected to %s", cfg.baseURL)
	return nil
}

func newClient(baseURL, accountID, licenseKey string) *httpclient.Client {
	return httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(120*time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(httpclient.NewBasicAuth(accountID, licenseKey)),
		httpclient.WithHeader("X-Avalara-Client", clientHeader),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, retryWait, retryMaxWait),
		httpclient.WithRetryCondition(isConcurrencyLimitError),
	)
}

func parseURI(uri string) (*connConfig, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("failed to parse avalara URI: %w", err)
	}
	if parsed.Scheme != "avalara" {
		return nil, fmt.Errorf("invalid avalara URI: must start with avalara://")
	}

	values := parsed.Query()
	cfg := &connConfig{
		accountID:  values.Get("account_id"),
		licenseKey: values.Get("license_key"),
	}
	if cfg.accountID == "" {
		return nil, fmt.Errorf("account_id is required in the avalara URI, expected format: avalara://?account_id=<id>&license_key=<key>")
	}
	if cfg.licenseKey == "" {
		return nil, fmt.Errorf("license_key is required in the avalara URI")
	}

	switch env := values.Get("environment"); env {
	case "", "production":
		cfg.baseURL = productionBaseURL
	case "sandbox":
		cfg.baseURL = sandboxBaseURL
	default:
		return nil, fmt.Errorf("invalid environment %q in avalara URI: must be 'production' or 'sandbox'", env)
	}

	if raw := values.Get("base_url"); raw != "" {
		u, perr := url.Parse(raw)
		if perr != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("invalid base_url %q in avalara URI: must be an absolute http(s) URL", raw)
		}
		cfg.baseURL = strings.TrimRight(raw, "/")
	}

	historyStart := values.Get("history_start")
	if historyStart == "" {
		historyStart = defaultHistoryStart
	}
	cfg.historyStart, err = time.Parse(historyStartLayout, historyStart)
	if err != nil {
		return nil, fmt.Errorf("invalid history_start %q in avalara URI: must be a YYYY-MM-DD date", historyStart)
	}

	return cfg, nil
}

func (s *AvalaraSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func isValidTable(name string) bool {
	_, ok := tables[name]
	return ok
}

func supportedTables() string {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

func (s *AvalaraSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if !isValidTable(req.Name) {
		return nil, fmt.Errorf("unsupported avalara table %q, supported tables are: %s", req.Name, supportedTables())
	}
	tc := tables[req.Name]

	return &source.DynamicSourceTable{
		TableName:            req.Name,
		TablePrimaryKeys:     []string{"id"},
		TableIncrementalKey:  tc.incrementalKey,
		TableStrategy:        tc.strategy,
		TableIgnoresInterval: tc.strategy == config.StrategyReplace,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return emptyExtractSchema(req.Name, tc)
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, req.Name, opts)
		},
	}, nil
}

// emptyExtractSchema lets an empty replace load still run with the documented columns, so rows
// deleted upstream are cleared without dropping columns.
func emptyExtractSchema(name string, tc tableConfig) (*schema.TableSchema, error) {
	cols, ok := referenceColumns[name]
	if tc.strategy != config.StrategyReplace || !ok {
		return nil, fmt.Errorf("avalara source does not have a predefined schema; schema inference is required")
	}
	return &schema.TableSchema{
		Name:        name,
		Columns:     cols.columns(),
		PrimaryKeys: []string{"id"},
	}, nil
}

func (s *AvalaraSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 4)

	go func() {
		defer close(results)
		var err error
		if tables[table].perCompany {
			err = s.readTransactions(ctx, opts, results)
		} else {
			err = s.paginateAndSend(ctx, table, tables[table].path, url.Values{}, opts, results)
		}
		if err != nil {
			results <- source.RecordBatchResult{Err: err}
		}
	}()

	return results, nil
}

func (s *AvalaraSource) readTransactions(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[AVALARA] reading transactions")

	codes, err := s.listCompanyCodes(ctx)
	if err != nil {
		return err
	}

	filter := transactionsFilter(s.historyStart, opts.IntervalStart, opts.IntervalEnd)
	for _, code := range codes {
		params := url.Values{}
		params.Set("$filter", filter)
		params.Set("$include", transactionIncludes)
		path := "/companies/" + escapeCode(code) + "/transactions"
		if err := s.paginateAndSend(ctx, "transactions for company "+code, path, params, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *AvalaraSource) listCompanyCodes(ctx context.Context) ([]string, error) {
	var codes []string
	err := s.paginate(ctx, "companies", "/companies", url.Values{}, func(page []map[string]interface{}) error {
		for _, c := range page {
			code, _ := c["companyCode"].(string)
			if code == "" {
				config.Debug("[AVALARA] skipping company %v without a companyCode", c["id"])
				continue
			}
			codes = append(codes, code)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	config.Debug("[AVALARA] found %d companies", len(codes))
	return codes, nil
}

// transactionsFilter always bounds `date`: without a date criterion AvaTax only returns the last 30 days.
func transactionsFilter(historyStart time.Time, start, end *time.Time) string {
	modifiedFrom := historyStart
	if start != nil && !start.IsZero() {
		modifiedFrom = *start
	}
	clauses := []string{
		"date ge " + historyStart.Format(historyStartLayout),
		"modifiedDate ge " + modifiedFrom.UTC().Format(filterTimeLayout),
	}
	if end != nil && !end.IsZero() {
		// Filter literals are whole seconds: the start rounds down, so round the end up to keep the window inclusive.
		until := end.UTC()
		if t := until.Truncate(time.Second); !t.Equal(until) {
			until = t.Add(time.Second)
		}
		clauses = append(clauses, "modifiedDate le "+until.Format(filterTimeLayout))
	}
	return strings.Join(clauses, " and ")
}

func escapeCode(code string) string {
	return url.PathEscape(codeEscaper.Replace(code))
}

func (s *AvalaraSource) paginateAndSend(ctx context.Context, what, path string, params url.Values, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var batch []map[string]interface{}
	var accBytes int64
	total := 0

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		rec, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert avalara %s to arrow: %w", what, err)
		}
		total += len(batch)
		config.Debug("[AVALARA] sending batch of %d %s (total: %d)", len(batch), what, total)
		select {
		case results <- source.RecordBatchResult{Batch: rec}:
		case <-ctx.Done():
			rec.Release()
			return ctx.Err()
		}
		batch = nil
		accBytes = 0
		return nil
	}

	err := s.paginate(ctx, what, path, params, func(page []map[string]interface{}) error {
		for _, item := range page {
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
	})
	if err != nil {
		return err
	}

	config.Debug("[AVALARA] finished reading %s, total: %d", what, total)
	return nil
}

func (s *AvalaraSource) paginate(ctx context.Context, what, path string, params url.Values, handle func([]map[string]interface{}) error) error {
	query := url.Values{}
	for k, v := range params {
		query[k] = v
	}
	query.Set("$top", strconv.Itoa(maxPageSize))
	query.Set("$orderBy", "id ASC")

	skip := 0
	for page := 0; ; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if page >= maxPages {
			return fmt.Errorf("avalara %s: stopped after %d pages without reaching the last page", what, maxPages)
		}

		query.Set("$skip", strconv.Itoa(skip))
		resp, err := s.client.R(ctx).SetQueryParamValues(query).Get(path)
		if err != nil {
			return fmt.Errorf("failed to fetch avalara %s: %w", what, err)
		}
		if !resp.IsSuccess() {
			return apiError(what, resp.StatusCode(), resp.Body())
		}

		result, err := decodeFetchResult(resp.Body())
		if err != nil {
			return fmt.Errorf("failed to decode avalara %s response: %w", what, err)
		}
		if len(result.Value) == 0 {
			return nil
		}
		if err := handle(result.Value); err != nil {
			return err
		}

		skip += len(result.Value)
		if !hasMore(result, skip) {
			return nil
		}
	}
}

func hasMore(result *fetchResult, fetched int) bool {
	if result.NextLink != "" || fetched < result.RecordsetCount {
		return true
	}
	return result.RecordsetCount == 0 && len(result.Value) >= maxPageSize
}

func decodeFetchResult(body []byte) (*fetchResult, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var result fetchResult
	if err := dec.Decode(&result); err != nil {
		return nil, err
	}
	return &result, nil
}

func apiError(what string, status int, body []byte) error {
	var envelope errorResult
	if err := json.Unmarshal(body, &envelope); err == nil {
		if e := envelope.Error; e != nil && (e.Code != "" || e.Message != "") {
			msg := fmt.Sprintf("%s: %s", e.Code, e.Message)
			for _, d := range e.Details {
				if d.Description != "" && d.Description != e.Message {
					msg += " (" + d.Description + ")"
				}
			}
			return fmt.Errorf("avalara %s request failed with status %d: %s", what, status, msg)
		}
		if envelope.Title != "" || envelope.Detail != "" {
			return fmt.Errorf("avalara %s request failed with status %d: %s %s", what, status, envelope.Title, envelope.Detail)
		}
	}
	return fmt.Errorf("avalara %s request failed with status %d: %s", what, status, truncate(string(body), 500))
}

// The default retry condition already covers 429 and 5xx; this also catches a 1723 sent with another status.
func isConcurrencyLimitError(resp *httpclient.Response, err error) bool {
	if err != nil || resp == nil || resp.IsSuccess() || resp.StatusCode() == http.StatusTooManyRequests {
		return false
	}
	body := resp.Body()
	if !bytes.Contains(body, []byte(rateLimitErrorCode)) {
		return false
	}
	var envelope errorResult
	if json.Unmarshal(body, &envelope) != nil || envelope.Error == nil {
		return false
	}
	if envelope.Error.Code == rateLimitErrorCode {
		return true
	}
	for _, d := range envelope.Error.Details {
		if d.Code == rateLimitErrorCode || d.Number.String() == rateLimitErrorNumber {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

var _ source.Source = (*AvalaraSource)(nil)
