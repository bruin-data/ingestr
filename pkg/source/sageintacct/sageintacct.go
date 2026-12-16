package sageintacct

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/tablespec"
	"resty.dev/v3"
)

const (
	defaultBaseURL = "https://api.intacct.com/ia/api/v1"
	tokenPath      = "/oauth2/token"
	queryPath      = "/services/core/query"
	modelPath      = "/services/core/model"
	entityHeader   = "X-IA-API-Param-Entity"

	// Intacct publishes no request rate, only concurrency (Tier 1: 6 per app, 8 per company) and a
	// metered monthly transaction quota. Requests here are strictly sequential; this only caps bursts.
	rateLimit      = 2.0
	rateLimitBurst = 2

	// The query service returns at most 4,000 records per request; each request is a metered transaction.
	maxPageSize = 4000

	retryCount       = 5
	defaultRetryWait = time.Second
	// Throttle windows are a minute or an hour; a 429 without a reset header waits a minute.
	defaultRateLimitWait = time.Minute
	maxRateLimitWait     = 65 * time.Minute
	retryAfterHeader     = "X-Ingestr-Retry-After"
	rateLimitErrorCode   = "GW-0010"

	defaultTokenTTL  = 12 * time.Hour
	tokenRefreshSkew = 5 * time.Minute

	modifiedField  = "audit.modifiedDateTime"
	incrementalKey = "whenModified"

	activityTable = "gl_account_activity"
)

// tableObjects maps each merge table to its REST object.
var tableObjects = map[string]string{
	"gl_accounts":                     "general-ledger/account",
	"gl_journal_entries":              "general-ledger/journal-entry",
	"gl_journal_entry_lines":          "general-ledger/journal-entry-line",
	"gl_reporting_periods":            "general-ledger/reporting-period",
	"customers":                       "accounts-receivable/customer",
	"vendors":                         "accounts-payable/vendor",
	"ar_invoices":                     "accounts-receivable/invoice",
	"ar_invoice_lines":                "accounts-receivable/invoice-line",
	"ar_payments":                     "accounts-receivable/payment",
	"ap_bills":                        "accounts-payable/bill",
	"ap_bill_lines":                   "accounts-payable/bill-line",
	"contracts":                       "contracts/contract",
	"contract_lines":                  "contracts/contract-line",
	"contract_revenue_schedules":      "contracts/revenue-schedule",
	"contract_revenue_schedule_lines": "contracts/revenue-schedule-line",
	"departments":                     "company-config/department",
	"locations":                       "company-config/location",
	"classes":                         "company-config/class",
	"projects":                        "projects/project",
	"entities":                        "company-config/entity",
}

var supportedTables = func() []string {
	tables := []string{activityTable}
	for name := range tableObjects {
		tables = append(tables, name)
	}
	sort.Strings(tables)
	return tables
}()

// Journal entry line states that have hit the GL. Drafts, pending approvals and declined entries haven't.
var postedLineStates = []string{"posted", "reversalPending", "reversed", "reversal"}

var defaultActivityDimensions = []string{"location", "department"}

// Dimensions of a journal entry line (dimension-ref in the REST spec) that can be grouped by.
var activityDimensions = []string{
	"location", "department", "employee", "project", "customer", "vendor", "item", "warehouse",
	"class", "task", "costType", "asset", "contract", "affiliateEntity",
}

type SageIntacctSource struct {
	tokens        *tokenSource
	client        *httpclient.Client
	entity        string
	retryWait     time.Duration
	rateLimitWait time.Duration
}

func NewSageIntacctSource() *SageIntacctSource {
	return &SageIntacctSource{retryWait: defaultRetryWait, rateLimitWait: defaultRateLimitWait}
}

func (s *SageIntacctSource) HandlesIncrementality() bool {
	return true
}

func (s *SageIntacctSource) Schemes() []string {
	return []string{"sageintacct"}
}

func (s *SageIntacctSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.entity = creds.entity
	s.tokens = &tokenSource{
		client:       s.newHTTPClient(httpclient.WithAllowNonIdempotentRetry()),
		tokenURL:     creds.tokenURL,
		clientID:     creds.clientID,
		clientSecret: creds.clientSecret,
		username:     creds.username,
		refreshToken: creds.refreshToken,
		accessToken:  creds.accessToken,
	}
	if _, err := s.tokens.get(ctx); err != nil {
		return fmt.Errorf("failed to obtain sage intacct access token: %w", err)
	}

	s.client = s.newHTTPClient(
		httpclient.WithBaseURL(creds.baseURL),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		// Queries are read-only POSTs, so retrying them is safe.
		httpclient.WithAllowNonIdempotentRetry(),
		httpclient.WithHeader("Content-Type", "application/json"),
	)

	config.Debug("[SAGEINTACCT] Connected successfully (base_url=%s, grant=%s, entity=%q)", creds.baseURL, s.tokens.grant(), creds.entity)
	return nil
}

func (s *SageIntacctSource) newHTTPClient(opts ...httpclient.Option) *httpclient.Client {
	base := []httpclient.Option{
		httpclient.WithTimeout(120 * time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithRetry(retryCount, s.retryWait, maxRateLimitWait),
		httpclient.WithRetryCondition(isRateLimited),
		httpclient.WithRetryStrategy(s.retryStrategy),
	}
	client := httpclient.New(append(base, opts...)...)
	client.Resty().AddResponseMiddleware(moveRetryAfter)
	return client
}

func (s *SageIntacctSource) Close(ctx context.Context) error {
	var closeErr error
	if s.client != nil {
		closeErr = s.client.Close()
	}
	if s.tokens != nil && s.tokens.client != nil {
		if err := s.tokens.client.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

type intacctCredentials struct {
	accessToken  string
	clientID     string
	clientSecret string
	username     string
	refreshToken string
	entity       string
	baseURL      string
	tokenURL     string
}

func parseURI(uri string) (*intacctCredentials, error) {
	if !strings.HasPrefix(uri, "sageintacct://") {
		return nil, fmt.Errorf("invalid sage intacct URI: must start with sageintacct://")
	}

	rest := strings.TrimPrefix(strings.TrimPrefix(uri, "sageintacct://"), "?")
	values, err := url.ParseQuery(rest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse sage intacct URI query: %w", err)
	}

	creds := &intacctCredentials{
		accessToken:  values.Get("access_token"),
		clientID:     values.Get("client_id"),
		clientSecret: values.Get("client_secret"),
		username:     values.Get("username"),
		refreshToken: values.Get("refresh_token"),
		entity:       values.Get("entity"),
		baseURL:      values.Get("base_url"),
		tokenURL:     values.Get("token_url"),
	}

	if creds.username != "" && creds.refreshToken != "" {
		return nil, fmt.Errorf("sage intacct takes either username (client credentials) or refresh_token, not both")
	}
	grant := creds.username != "" || creds.refreshToken != ""
	if grant && (creds.clientID == "" || creds.clientSecret == "") {
		return nil, fmt.Errorf("sage intacct requires client_id and client_secret with username or refresh_token")
	}
	if !grant && (creds.clientID != "" || creds.clientSecret != "") {
		return nil, fmt.Errorf("sage intacct requires username (client credentials) or refresh_token with client_id and client_secret")
	}
	if creds.accessToken == "" && !grant {
		return nil, fmt.Errorf("sage intacct requires client_id + client_secret + username, client_id + client_secret + refresh_token, or access_token")
	}

	if creds.baseURL == "" {
		creds.baseURL = defaultBaseURL
	}
	if err := validateHTTPURL("base_url", creds.baseURL); err != nil {
		return nil, err
	}
	creds.baseURL = strings.TrimRight(creds.baseURL, "/")
	if creds.tokenURL == "" {
		creds.tokenURL = creds.baseURL + tokenPath
	}
	if err := validateHTTPURL("token_url", creds.tokenURL); err != nil {
		return nil, err
	}

	return creds, nil
}

func validateHTTPURL(param, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid sage intacct %s %q: must be an absolute http(s) URL", param, raw)
	}
	return nil
}

// tokenSource hands out the current access token and mints a new one shortly before it expires or
// after the API rejects it, using the client-credentials or refresh-token grant.
type tokenSource struct {
	mu           sync.Mutex
	client       *httpclient.Client
	tokenURL     string
	clientID     string
	clientSecret string
	username     string
	refreshToken string
	accessToken  string
	expiry       time.Time
}

func (t *tokenSource) grant() string {
	switch {
	case t.username != "":
		return "client_credentials"
	case t.refreshToken != "":
		return "refresh_token"
	default:
		return "access_token"
	}
}

func (t *tokenSource) canRenew() bool {
	return t.username != "" || t.refreshToken != ""
}

func (t *tokenSource) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.accessToken != "" && (t.expiry.IsZero() || time.Until(t.expiry) > tokenRefreshSkew) {
		return t.accessToken, nil
	}
	if !t.canRenew() {
		return "", fmt.Errorf("sage intacct access token expired and no credentials to renew it were provided")
	}
	return t.renewLocked(ctx)
}

// invalidate drops a token the API rejected so the next get renews it, unless another caller
// already replaced it. It reports whether retrying with a new token can help.
func (t *tokenSource) invalidate(stale string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.canRenew() {
		return false
	}
	if t.accessToken == stale {
		t.accessToken = ""
	}
	return true
}

func (t *tokenSource) renewLocked(ctx context.Context) (string, error) {
	req := t.client.R(ctx)
	if t.username != "" {
		// The docs send the client-credentials grant as JSON, and the other grants form-encoded.
		req = req.SetHeader("Content-Type", "application/json").SetBody(map[string]string{
			"grant_type":    "client_credentials",
			"client_id":     t.clientID,
			"client_secret": t.clientSecret,
			"username":      t.username,
		})
	} else {
		req = req.SetFormData(map[string]string{
			"grant_type":    "refresh_token",
			"client_id":     t.clientID,
			"client_secret": t.clientSecret,
			"refresh_token": t.refreshToken,
		})
	}

	resp, err := req.Post(t.tokenURL)
	if err != nil {
		return "", fmt.Errorf("failed to request sage intacct access token: %w", err)
	}
	if !resp.IsSuccess() {
		return "", fmt.Errorf("sage intacct token endpoint returned status %d: %s", resp.StatusCode(), describeError(resp.Body()))
	}

	var body struct {
		AccessToken  string      `json:"access_token"`
		RefreshToken string      `json:"refresh_token"`
		ExpiresIn    json.Number `json:"expires_in"`
	}
	if err := jsonUseNumber(resp.Body(), &body); err != nil {
		return "", fmt.Errorf("failed to parse sage intacct token response: %w", err)
	}
	if body.AccessToken == "" {
		return "", fmt.Errorf("access_token missing in sage intacct token response")
	}

	ttl := defaultTokenTTL
	if secs, err := body.ExpiresIn.Int64(); err == nil && secs > 0 {
		ttl = time.Duration(secs) * time.Second
	}
	t.accessToken = body.AccessToken
	t.expiry = time.Now().Add(ttl)
	// Refresh tokens may be single-use; keep the newest one for the rest of the run.
	if t.refreshToken != "" && body.RefreshToken != "" {
		t.refreshToken = body.RefreshToken
	}
	config.Debug("[SAGEINTACCT] Obtained access token via %s, expires in %s", t.grant(), ttl)
	return t.accessToken, nil
}

// moveRetryAfter hides Retry-After from resty, which would otherwise wait it out unclamped.
func moveRetryAfter(_ *resty.Client, resp *resty.Response) error {
	h := resp.Header()
	if v := h.Get("Retry-After"); v != "" {
		h.Del("Retry-After")
		h.Set(retryAfterHeader, v)
	}
	return nil
}

// isRateLimited also retries a GW-0010 ("API rate limit exceeded") envelope whatever its status.
func isRateLimited(resp *httpclient.Response, _ error) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode() == http.StatusTooManyRequests {
		return true
	}
	return !resp.IsSuccess() && errorCode(resp.Body()) == rateLimitErrorCode
}

func (s *SageIntacctSource) retryStrategy(resp *httpclient.Response, _ error) (time.Duration, error) {
	if isRateLimited(resp, nil) {
		wait, ok := rateLimitWait(resp.Header())
		if !ok {
			wait = s.rateLimitWait
		}
		wait = min(max(wait, s.retryWait), maxRateLimitWait)
		output.Warnf("\nWarning: Sage Intacct rate limit exceeded, waiting %v before retrying\n", wait.Round(time.Second))
		return wait, nil
	}
	attempt := 1
	if resp != nil && resp.Attempt() > 0 {
		attempt = resp.Attempt()
	}
	return s.retryWait << (attempt - 1), nil
}

// rateLimitWait reads the longest documented throttle reset header, in seconds.
func rateLimitWait(h http.Header) (time.Duration, bool) {
	var wait time.Duration
	found := false
	for _, name := range []string{
		"X-IA-Throttle-Limit-Retry-After",
		"X-IA-TENANT-Throttle-Limit-Retry-After",
		"X-IA-Hour-Rate-Limit-Retry-After",
		retryAfterHeader,
	} {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		secs, err := strconv.ParseFloat(v, 64)
		if err != nil || secs < 0 {
			if t, err := http.ParseTime(v); err == nil {
				secs = time.Until(t).Seconds()
			} else {
				continue
			}
		}
		if d := time.Duration(secs * float64(time.Second)); !found || d > wait {
			wait = d
		}
		found = true
	}
	return wait, found
}

type apiError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// parseAPIError reads ia::error, which the docs show both inside ia::result and at the top level.
func parseAPIError(body []byte) *apiError {
	var env struct {
		Result json.RawMessage `json:"ia::result"`
		Error  *apiError       `json:"ia::error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil
	}
	if env.Error != nil {
		return env.Error
	}
	var nested struct {
		Error *apiError `json:"ia::error"`
	}
	if len(env.Result) > 0 && env.Result[0] == '{' && json.Unmarshal(env.Result, &nested) == nil {
		return nested.Error
	}
	return nil
}

func errorCode(body []byte) string {
	if e := parseAPIError(body); e != nil {
		return e.Code
	}
	return ""
}

func describeError(body []byte) string {
	if e := parseAPIError(body); e != nil && (e.Code != "" || e.Message != "") {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return string(body)
}

func isValidTable(table string) bool {
	_, ok := tableObjects[table]
	return ok || table == activityTable
}

// tableParams are the optional query params on a source table, e.g. customers?fields=key,id,name.
type tableParams struct {
	Fields     []string `mapstructure:"fields"`
	Dimensions []string `mapstructure:"dimensions"`
}

func parseTable(name string) (string, *tableParams, error) {
	var p tableParams
	base, hasParams, err := tablespec.Parse(name, &p, tablespec.WithListSeparator(","))
	if err != nil {
		return "", nil, fmt.Errorf("invalid sage intacct table %q: %w", name, err)
	}
	if !hasParams {
		return name, &p, nil
	}
	if !isValidTable(base) {
		return base, &p, nil
	}
	if base == activityTable && len(p.Fields) > 0 {
		return "", nil, fmt.Errorf("%s does not take fields; use dimensions", activityTable)
	}
	if base != activityTable && len(p.Dimensions) > 0 {
		return "", nil, fmt.Errorf("only %s takes dimensions", activityTable)
	}
	for _, d := range p.Dimensions {
		if !slices.Contains(activityDimensions, d) {
			return "", nil, fmt.Errorf("unsupported %s dimension %q (supported: %s)", activityTable, d, strings.Join(activityDimensions, ", "))
		}
	}
	return base, &p, nil
}

func (s *SageIntacctSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName, params, err := parseTable(req.Name)
	if err != nil {
		return nil, err
	}
	if !isValidTable(tableName) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", tableName, strings.Join(supportedTables, ", "))
	}

	schemaFn := func(ctx context.Context) (*schema.TableSchema, error) {
		return nil, fmt.Errorf("sage intacct source does not have a predefined schema; schema inference is required")
	}

	if tableName == activityTable {
		dims := params.Dimensions
		if len(dims) == 0 {
			dims = defaultActivityDimensions
		}
		return &source.DynamicSourceTable{
			TableName:           tableName,
			TableIncrementalKey: "entryDate",
			TableStrategy:       config.StrategyDeleteInsert,
			KnownSchema:         false,
			SchemaFn:            schemaFn,
			ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
				return s.read(ctx, tableName, func(results chan<- source.RecordBatchResult) error {
					return s.readAccountActivity(ctx, dims, opts, results)
				})
			},
		}, nil
	}

	object := tableObjects[tableName]
	return &source.DynamicSourceTable{
		TableName:           tableName,
		TablePrimaryKeys:    []string{"key"},
		TableIncrementalKey: incrementalKey,
		TableStrategy:       config.StrategyMerge,
		KnownSchema:         false,
		SchemaFn:            schemaFn,
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, func(results chan<- source.RecordBatchResult) error {
				return s.readObject(ctx, tableName, object, params.Fields, opts, results)
			})
		},
	}, nil
}

func (s *SageIntacctSource) read(ctx context.Context, table string, fn func(chan<- source.RecordBatchResult) error) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)
		config.Debug("[SAGEINTACCT] reading %s", table)
		if err := fn(results); err != nil {
			select {
			case results <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
		}
	}()

	return results, nil
}

// readObject queries every field of an object, filtered on audit.modifiedDateTime when an interval is set.
func (s *SageIntacctSource) readObject(ctx context.Context, table, object string, fields []string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	if len(fields) == 0 {
		var err error
		fields, err = s.objectFields(ctx, object)
		if err != nil {
			return fmt.Errorf("failed to read the %s model for %s: %w", object, table, err)
		}
	}
	fields = withRequiredFields(fields, "key", modifiedField)

	q := &queryRequest{
		Object:  object,
		Fields:  fields,
		OrderBy: []map[string]string{{"key": "asc"}},
	}
	if opts.IntervalStart != nil {
		q.Filters = append(q.Filters, map[string]map[string]any{"$gte": {modifiedField: formatStart(*opts.IntervalStart)}})
	}
	if opts.IntervalEnd != nil {
		q.Filters = append(q.Filters, map[string]map[string]any{"$lte": {modifiedField: formatEnd(*opts.IntervalEnd)}})
	}

	return s.paginateAndSend(ctx, table, q, toRow, opts, results)
}

// readAccountActivity sums posted journal entry lines per day, account, transaction type and the
// chosen dimensions. REST has no account-balance object, so balances are rolled up from these rows.
func (s *SageIntacctSource) readAccountActivity(ctx context.Context, dims []string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	groupBy := []string{"entryDate", "glAccount.key", "glAccount.id", "txnType", "currency.baseCurrency"}
	for _, d := range dims {
		groupBy = append(groupBy, "dimensions."+d+".id")
	}
	orderBy := make([]map[string]string, 0, len(groupBy))
	for _, f := range groupBy {
		orderBy = append(orderBy, map[string]string{f: "asc"})
	}

	q := &queryRequest{
		Object:  "general-ledger/journal-entry-line",
		Fields:  append(slices.Clone(groupBy), "sum:baseAmount"),
		Filters: []map[string]map[string]any{{"$in": {"state": postedLineStates}}},
		OrderBy: orderBy,
	}
	// Dates are taken in the bounds' own zone, as delete+insert does when it deletes the days.
	if opts.IntervalStart != nil {
		q.Filters = append(q.Filters, map[string]map[string]any{"$gte": {"entryDate": opts.IntervalStart.Format(time.DateOnly)}})
	}
	if opts.IntervalEnd != nil {
		q.Filters = append(q.Filters, map[string]map[string]any{"$lte": {"entryDate": opts.IntervalEnd.Format(time.DateOnly)}})
	}

	return s.paginateAndSend(ctx, activityTable, q, func(item map[string]any) map[string]any {
		return toActivityRow(item, dims)
	}, opts, results)
}

type queryRequest struct {
	Object           string                      `json:"object"`
	Fields           []string                    `json:"fields"`
	Filters          []map[string]map[string]any `json:"filters,omitempty"`
	FilterParameters map[string]any              `json:"filterParameters,omitempty"`
	OrderBy          []map[string]string         `json:"orderBy,omitempty"`
	Start            int                         `json:"start"`
	Size             int                         `json:"size"`
}

type queryResponse struct {
	Result []map[string]any `json:"ia::result"`
	Meta   struct {
		TotalCount json.Number `json:"totalCount"`
		Next       json.Number `json:"next"`
	} `json:"ia::meta"`
}

func (s *SageIntacctSource) paginateAndSend(ctx context.Context, table string, q *queryRequest, convert func(map[string]any) map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	q.Start = 1
	q.Size = maxPageSize
	// Top-level queries skip records private to an entity unless asked for them.
	q.FilterParameters = map[string]any{"includePrivate": true}

	total := 0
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
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		case results <- source.RecordBatchResult{Batch: record}:
		}
		total += len(batch)
		config.Debug("[SAGEINTACCT] %s: sent %d records (total: %d)", table, len(batch), total)
		batch = nil
		accBytes = 0
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		page, err := s.query(ctx, q)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", table, err)
		}
		config.Debug("[SAGEINTACCT] %s: page at %d returned %d of %s records", table, q.Start, len(page.Result), page.Meta.TotalCount)

		for _, item := range page.Result {
			row := convert(item)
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
		if err := flush(); err != nil {
			return err
		}

		next, err := page.Meta.Next.Int64()
		if page.Meta.Next == "" || err != nil || next <= 0 || len(page.Result) == 0 {
			break
		}
		if int(next) <= q.Start {
			return fmt.Errorf("sage intacct returned a non-advancing next start %d for %s", next, table)
		}
		q.Start = int(next)
	}

	config.Debug("[SAGEINTACCT] finished reading %s: %d total records", table, total)
	return nil
}

func (s *SageIntacctSource) query(ctx context.Context, q *queryRequest) (*queryResponse, error) {
	body, err := s.do(ctx, http.MethodPost, queryPath, nil, q)
	if err != nil {
		return nil, err
	}
	var page queryResponse
	if err := jsonUseNumber(body, &page); err != nil {
		return nil, fmt.Errorf("failed to parse query response for %s: %w", q.Object, err)
	}
	return &page, nil
}

// do sends an authenticated API request, renewing the token once if the API rejects it.
func (s *SageIntacctSource) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	renewed := false
	for {
		token, err := s.tokens.get(ctx)
		if err != nil {
			return nil, err
		}

		req := s.client.R(ctx).SetHeader("Authorization", "Bearer "+token)
		if s.entity != "" {
			req = req.SetHeader(entityHeader, s.entity)
		}
		if query != nil {
			req = req.SetQueryParamValues(query)
		}
		var resp *httpclient.Response
		if method == http.MethodPost {
			resp, err = req.SetBody(body).Post(path)
		} else {
			resp, err = req.Get(path)
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode() == http.StatusUnauthorized && !renewed && s.tokens.invalidate(token) {
			config.Debug("[SAGEINTACCT] %s returned 401, renewing the access token", path)
			renewed = true
			continue
		}
		if !resp.IsSuccess() {
			return nil, fmt.Errorf("sage intacct %s returned status %d: %s", path, resp.StatusCode(), describeError(resp.Body()))
		}
		// An error envelope can come back with a 2xx status.
		if e := parseAPIError(resp.Body()); e != nil {
			return nil, fmt.Errorf("sage intacct %s returned error %s: %s", path, e.Code, e.Message)
		}
		return resp.Body(), nil
	}
}

type fieldModel struct {
	WriteOnly bool `json:"writeOnly"`
}

type objectModel struct {
	Fields map[string]fieldModel   `json:"fields"`
	Groups map[string]*objectModel `json:"groups"`
	Refs   map[string]*objectModel `json:"refs"`
}

// objectFields lists every readable field of an object from the model service, since the query
// service takes no wildcard. Owned lists (e.g. lines) are left to their own tables.
func (s *SageIntacctSource) objectFields(ctx context.Context, object string) ([]string, error) {
	body, err := s.do(ctx, http.MethodGet, modelPath, url.Values{"name": {object}}, nil)
	if err != nil {
		return nil, err
	}
	var resp struct {
		Result objectModel `json:"ia::result"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse model response: %w", err)
	}
	var fields []string
	collectFields(&resp.Result, "", &fields)
	if len(fields) == 0 {
		return nil, fmt.Errorf("model for %s has no fields", object)
	}
	sort.Strings(fields)
	return fields, nil
}

func collectFields(m *objectModel, prefix string, out *[]string) {
	if m == nil {
		return
	}
	for name, f := range m.Fields {
		if !f.WriteOnly {
			*out = append(*out, prefix+name)
		}
	}
	for name, g := range m.Groups {
		collectFields(g, prefix+name+".", out)
	}
	for name, r := range m.Refs {
		collectFields(r, prefix+name+".", out)
	}
}

func withRequiredFields(fields []string, required ...string) []string {
	out := slices.Clone(fields)
	for _, f := range required {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// toRow rebuilds the nested object from the query's dot-separated keys and lifts the last-modified
// time to whenModified, the incremental key.
func toRow(item map[string]any) map[string]any {
	row := make(map[string]any, len(item)+1)
	keys := make([]string, 0, len(item))
	for k := range item {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		setPath(row, strings.Split(k, "."), item[k])
	}
	row[incrementalKey] = lookupPath(row, strings.Split(modifiedField, "."))
	return row
}

func setPath(m map[string]any, path []string, v any) {
	for _, p := range path[:len(path)-1] {
		child, ok := m[p].(map[string]any)
		if !ok {
			if m[p] != nil {
				// A scalar already sits here; keep the dotted key rather than overwrite it.
				m[strings.Join(path, ".")] = v
				return
			}
			child = map[string]any{}
			m[p] = child
		}
		m = child
	}
	m[path[len(path)-1]] = v
}

func lookupPath(m map[string]any, path []string) any {
	var cur any = m
	for _, p := range path {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[p]
	}
	return cur
}

// toActivityRow names the grouped and summed fields as plain columns and adds a signed amount.
func toActivityRow(item map[string]any, dims []string) map[string]any {
	amount := decimalNumber(item["sum:baseAmount"])
	row := map[string]any{
		"entryDate":    item["entryDate"],
		"accountKey":   item["glAccount.key"],
		"accountId":    item["glAccount.id"],
		"txnType":      item["txnType"],
		"baseCurrency": item["currency.baseCurrency"],
		"baseAmount":   amount,
		"netAmount":    signedAmount(amount, item["txnType"]),
	}
	for _, d := range dims {
		row[d+"Id"] = item["dimensions."+d+".id"]
	}
	return row
}

// decimalNumber turns the API's decimal strings (e.g. "100.45") into numbers, keeping their text.
func decimalNumber(v any) any {
	var s string
	switch n := v.(type) {
	case string:
		s = strings.TrimSpace(n)
	case json.Number:
		s = n.String()
	default:
		return nil
	}
	if _, err := strconv.ParseFloat(s, 64); err != nil {
		return nil
	}
	return json.Number(s)
}

// signedAmount makes debits positive and credits negative.
func signedAmount(amount, txnType any) any {
	n, ok := amount.(json.Number)
	if !ok {
		return nil
	}
	if txnType != "credit" {
		return n
	}
	if after, ok := strings.CutPrefix(n.String(), "-"); ok {
		return json.Number(after)
	}
	return json.Number("-" + n.String())
}

// formatStart floors to the second; formatEnd rounds up so sub-second edits at the boundary stay in.
func formatStart(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format(time.RFC3339)
}

func formatEnd(t time.Time) string {
	e := t.UTC()
	if f := e.Truncate(time.Second); !f.Equal(e) {
		e = f.Add(time.Second)
	}
	return e.Format(time.RFC3339)
}

func jsonUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}
