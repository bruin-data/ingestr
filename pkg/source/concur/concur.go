package concur

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"golang.org/x/sync/errgroup"
	"resty.dev/v3"
)

const (
	defaultGeolocation = "us"
	tokenPath          = "/oauth2/v0/token"

	digestsPath   = "/api/v3.0/invoice/paymentrequestdigests"
	invoicePath   = "/api/v3.0/invoice/paymentrequest/"
	poPath        = "/api/v3.0/invoice/purchaseorders/"
	receiptsPath  = "/api/v3.0/invoice/purchaseorderreceipts"
	vendorsPath   = "/api/v3.1/invoice/vendors"
	localizedPath = "/api/v3.0/invoice/localizeddata"
	paymentsPath  = "/invoice/payment-confirmation/v4/payments"

	v3PageSize       = 1000
	paymentsPageSize = 500
	maxPages         = 100000
	workerCount      = 5
	invoiceChunkSize = 50

	// Concur publishes no request limits for the Invoice APIs, so stay conservative
	// and rely on the client's 429 retries.
	rateLimit      = 4.0
	rateLimitBurst = 4

	tokenSkew  = 2 * time.Minute
	dateLayout = "2006-01-02"
)

type tableConfig struct {
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
}

var tables = map[string]tableConfig{
	"invoice_digests":         {primaryKeys: []string{"ID"}, incrementalKey: "LastModifiedDate", strategy: config.StrategyMerge},
	"invoices":                {primaryKeys: []string{"ID"}, incrementalKey: "LastModifiedDate", strategy: config.StrategyMerge},
	"purchase_orders":         {primaryKeys: []string{"ID"}, strategy: config.StrategyReplace},
	"purchase_order_receipts": {primaryKeys: []string{"PurchaseOrderNumber", "LineItemExternalID", "GoodsReceiptNumber"}, strategy: config.StrategyReplace},
	"vendors":                 {primaryKeys: []string{"ID"}, strategy: config.StrategyReplace},
	"invoice_payments":        {primaryKeys: []string{"requestId"}, incrementalKey: "paymentStatusDate", strategy: config.StrategyMerge},
	"localized_data":          {primaryKeys: []string{"Type", "Code", "LangCode"}, strategy: config.StrategyReplace},
}

var localizedTypes = []string{
	"approvalStatus", "paymentStatus", "expenseType", "ledgerCode",
	"dataSourceCode", "payMethod", "receiptConfirmation", "unitOfMeasure",
}

// Production and implementation data centers from developer.concur.com/platform/base-uris.html.
var geolocations = []string{"us", "us2", "emea", "eu2", "apj1", "usg", "glz", "us-impl", "emea-impl"}

var errNotFound = errors.New("not found")

type connConfig struct {
	clientID     string
	clientSecret string
	refreshToken string
	accessToken  string
	baseURL      string
	lang         string
}

type ConcurSource struct {
	client      *httpclient.Client
	tokenClient *httpclient.Client
	lang        string
}

func NewConcurSource() *ConcurSource {
	return &ConcurSource{}
}

func (s *ConcurSource) Schemes() []string {
	return []string{"concur", "sapconcur"}
}

func (s *ConcurSource) HandlesIncrementality() bool {
	return true
}

func parseURI(uri string) (*connConfig, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return nil, fmt.Errorf("failed to parse concur URI: %w", err)
	}
	if parsed.Scheme != "concur" && parsed.Scheme != "sapconcur" {
		return nil, fmt.Errorf("invalid concur URI: must start with concur:// or sapconcur://")
	}

	v := parsed.Query()
	cfg := &connConfig{
		clientID:     v.Get("client_id"),
		clientSecret: v.Get("client_secret"),
		refreshToken: v.Get("refresh_token"),
		accessToken:  v.Get("access_token"),
		lang:         v.Get("lang"),
	}
	if cfg.accessToken == "" && (cfg.clientID == "" || cfg.clientSecret == "" || cfg.refreshToken == "") {
		return nil, fmt.Errorf("concur requires either access_token, or client_id + client_secret + refresh_token, expected format: concur://?client_id=<id>&client_secret=<secret>&refresh_token=<token>&geolocation=<geolocation>")
	}

	geo := v.Get("geolocation")
	if geo == "" {
		geo = defaultGeolocation
	}
	if !slices.Contains(geolocations, geo) {
		return nil, fmt.Errorf("invalid geolocation %q in concur URI: must be one of %s", geo, strings.Join(geolocations, ", "))
	}
	cfg.baseURL = "https://" + geo + ".api.concursolutions.com"

	if raw := v.Get("base_url"); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("invalid base_url %q in concur URI: must be an absolute http(s) URL", raw)
		}
		cfg.baseURL = strings.TrimRight(raw, "/")
	}
	return cfg, nil
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        any    `json:"expires_in"`
	Geolocation      string `json:"geolocation"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// tokenAuth renews the one-hour access token, since loading invoices one by one can outlast it.
type tokenAuth struct {
	mu      sync.Mutex
	token   string
	expiry  time.Time
	refresh func(ctx context.Context) (*tokenResponse, error)
}

func (a *tokenAuth) set(tok *tokenResponse) {
	// Concur documents expires_in as a quoted string ("3600"), so accept a string or a number.
	secs, _ := strconv.Atoi(strings.TrimSpace(fmt.Sprint(tok.ExpiresIn)))
	ttl := time.Duration(secs) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	if ttl <= tokenSkew {
		a.expiry = time.Now().Add(ttl / 2)
	} else {
		a.expiry = time.Now().Add(ttl - tokenSkew)
	}
	a.token = tok.AccessToken
}

func (a *tokenAuth) Apply(req *resty.Request) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Now().After(a.expiry) {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		tok, err := a.refresh(ctx)
		if err != nil {
			return fmt.Errorf("concur: failed to refresh access token: %w", err)
		}
		a.set(tok)
		config.Debug("[CONCUR] refreshed access token")
	}
	req.SetAuthToken(a.token)
	return nil
}

func (a *tokenAuth) Name() string { return "concur-oauth2" }

func (s *ConcurSource) Connect(ctx context.Context, uri string) error {
	cfg, err := parseURI(uri)
	if err != nil {
		return err
	}
	s.lang = cfg.lang
	baseURL := cfg.baseURL

	var auth httpclient.Authenticator
	if cfg.accessToken != "" {
		auth = httpclient.NewBearerAuth(cfg.accessToken)
	} else {
		s.tokenClient = httpclient.New(
			httpclient.WithBaseURL(cfg.baseURL),
			httpclient.WithTimeout(60*time.Second),
			httpclient.WithDebug(config.DebugMode),
			httpclient.WithAllowNonIdempotentRetry(),
		)
		refreshToken := cfg.refreshToken
		refresh := func(ctx context.Context) (*tokenResponse, error) {
			var tok tokenResponse
			resp, err := s.tokenClient.R(ctx).
				SetFormData(map[string]string{
					"client_id":     cfg.clientID,
					"client_secret": cfg.clientSecret,
					"grant_type":    "refresh_token",
					"refresh_token": refreshToken,
				}).
				Post(tokenPath)
			if err != nil {
				return nil, err
			}
			decodeErr := json.Unmarshal(resp.Body(), &tok)
			if !resp.IsSuccess() {
				return nil, fmt.Errorf("token endpoint returned status %d: %s %s", resp.StatusCode(), tok.Error, tok.ErrorDescription)
			}
			if decodeErr != nil {
				return nil, fmt.Errorf("failed to decode token response: %w", decodeErr)
			}
			if tok.AccessToken == "" {
				return nil, fmt.Errorf("token endpoint returned no access_token")
			}
			if tok.RefreshToken != "" {
				refreshToken = tok.RefreshToken
			}
			return &tok, nil
		}

		tok, err := refresh(ctx)
		if err != nil {
			return fmt.Errorf("failed to obtain concur access token: %w", err)
		}
		if tok.Geolocation != "" {
			baseURL = strings.TrimRight(tok.Geolocation, "/")
		}
		ta := &tokenAuth{refresh: refresh}
		ta.set(tok)
		auth = ta
	}

	s.client = httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(120*time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(auth),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithHeader("concur-correlationid", "ingestr"),
	)
	config.Debug("[CONCUR] Connected to %s", baseURL)
	return nil
}

func (s *ConcurSource) Close(ctx context.Context) error {
	if s.tokenClient != nil {
		_ = s.tokenClient.Close()
	}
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

func (s *ConcurSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if !isValidTable(req.Name) {
		return nil, fmt.Errorf("unsupported concur table %q, supported tables are: %s", req.Name, supportedTables())
	}
	tc := tables[req.Name]

	return &source.DynamicSourceTable{
		TableName:            req.Name,
		TablePrimaryKeys:     tc.primaryKeys,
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

func (s *ConcurSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 4)

	go func() {
		defer close(results)
		e := &emitter{ctx: ctx, what: table, opts: opts, results: results}
		err := s.readTable(ctx, table, opts, e)
		if err == nil {
			err = e.flush()
		}
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: err})
			return
		}
		config.Debug("[CONCUR] finished reading %s, total: %d", table, e.total)
	}()

	return results, nil
}

func (s *ConcurSource) readTable(ctx context.Context, table string, opts source.ReadOptions, e *emitter) error {
	switch table {
	case "invoice_digests":
		return s.paginateV3(ctx, "invoice digests", digestsPath, digestParams(opts), e.addAll)
	case "vendors":
		return s.paginateV3(ctx, "vendors", vendorsPath, url.Values{}, e.addAll)
	case "localized_data":
		return s.readLocalizedData(ctx, e)
	case "invoice_payments":
		return s.readPayments(ctx, opts, e)
	case "invoices":
		return s.walkInvoices(ctx, opts, e.addAll)
	// A PO can change without its invoices changing, so these always read every invoice.
	case "purchase_orders":
		return s.readPurchaseOrders(ctx, source.ReadOptions{}, e)
	case "purchase_order_receipts":
		return s.readReceipts(ctx, source.ReadOptions{}, e)
	}
	return fmt.Errorf("unsupported concur table %q", table)
}

// digestParams widens the window by a day on each side: Concur filters on whole dates and
// doesn't say whether After/Before are inclusive. Merge removes the overlap.
func digestParams(opts source.ReadOptions) url.Values {
	q := url.Values{}
	if opts.IntervalStart != nil && !opts.IntervalStart.IsZero() {
		q.Set("lastModifiedDateAfter", opts.IntervalStart.UTC().AddDate(0, 0, -1).Format(dateLayout))
	}
	if opts.IntervalEnd != nil && !opts.IntervalEnd.IsZero() {
		q.Set("lastModifiedDateBefore", opts.IntervalEnd.UTC().AddDate(0, 0, 1).Format(dateLayout))
	}
	return q
}

func (s *ConcurSource) readLocalizedData(ctx context.Context, e *emitter) error {
	for _, typ := range localizedTypes {
		q := url.Values{"type": {typ}}
		if s.lang != "" {
			q.Set("langCode", s.lang)
		}
		body, err := s.getJSON(ctx, "localized data "+typ, localizedPath, q)
		if err != nil {
			return err
		}
		items := asList(body["LocalizationData"])
		if len(items) == 0 {
			items = asList(body["Items"])
		}
		for _, item := range items {
			item["Type"] = typ
			if err := e.add(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *ConcurSource) readPayments(ctx context.Context, opts source.ReadOptions, e *emitter) error {
	q := url.Values{"limit": {strconv.Itoa(paymentsPageSize)}}
	if opts.IntervalStart != nil && !opts.IntervalStart.IsZero() {
		q.Set("payStatusFromDate", opts.IntervalStart.UTC().Format(dateLayout))
	}
	if opts.IntervalEnd != nil && !opts.IntervalEnd.IsZero() {
		q.Set("payStatusToDate", opts.IntervalEnd.UTC().Format(dateLayout))
	}

	for page := 1; ; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page > maxPages {
			return fmt.Errorf("concur invoice payments: stopped after %d pages without reaching the last page", maxPages)
		}
		q.Set("page", strconv.Itoa(page))
		body, err := s.getJSON(ctx, "invoice payments", paymentsPath, q)
		if err != nil {
			return err
		}
		items := asList(body["paymentsList"])
		if err := e.addAll(items); err != nil {
			return err
		}
		if len(items) < paymentsPageSize {
			return nil
		}
	}
}

// walkInvoices fetches the full invoice for every digest in the window, a chunk at a time so
// only invoiceChunkSize invoices are held in memory.
func (s *ConcurSource) walkInvoices(ctx context.Context, opts source.ReadOptions, handle func([]map[string]any) error) error {
	return s.paginateV3(ctx, "invoice digests", digestsPath, digestParams(opts), func(page []map[string]any) error {
		for digests := range slices.Chunk(page, invoiceChunkSize) {
			if err := s.fetchInvoices(ctx, digests, handle); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *ConcurSource) fetchInvoices(ctx context.Context, digests []map[string]any, handle func([]map[string]any) error) error {
	invoices, err := fetchAll(ctx, digests, func(ctx context.Context, d map[string]any) ([]map[string]any, error) {
		id := str(d["PaymentRequestId"])
		if id == "" {
			id = str(d["ID"])
		}
		if id == "" {
			return nil, nil
		}
		inv, err := s.getJSON(ctx, "invoice "+id, invoicePath+url.PathEscape(id), nil)
		if errors.Is(err, errNotFound) {
			config.Debug("[CONCUR] invoice %s returned 404, skipping", id)
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if str(inv["ID"]) == "" {
			inv["ID"] = id
		}
		for _, k := range []string{"LastModifiedDate", "IsDeleted"} {
			if _, ok := inv[k]; !ok && d[k] != nil {
				inv[k] = d[k]
			}
		}
		return []map[string]any{inv}, nil
	})
	if err != nil {
		return err
	}
	return handle(invoices)
}

// newPONumbers returns the purchase order numbers on these invoices and their line items not yet in seen.
func newPONumbers(invoices []map[string]any, seen map[string]bool) []string {
	var numbers []string
	for _, inv := range invoices {
		candidates := []string{str(inv["PurchaseOrderNumber"])}
		for _, line := range asList(inv["LineItems"]) {
			candidates = append(candidates, str(line["PurchaseOrderNumber"]))
		}
		for _, n := range candidates {
			if n != "" && !seen[n] {
				seen[n] = true
				numbers = append(numbers, n)
			}
		}
	}
	return numbers
}

func (s *ConcurSource) readPurchaseOrders(ctx context.Context, opts source.ReadOptions, e *emitter) error {
	seen := map[string]bool{}
	var missing atomic.Int64
	err := s.walkInvoices(ctx, opts, func(invoices []map[string]any) error {
		pos, err := fetchAll(ctx, newPONumbers(invoices, seen), func(ctx context.Context, n string) ([]map[string]any, error) {
			po, err := s.getJSON(ctx, "purchase order "+n, poPath+url.PathEscape(n), nil)
			if errors.Is(err, errNotFound) {
				missing.Add(1)
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			return []map[string]any{po}, nil
		})
		if err != nil {
			return err
		}
		return e.addAll(pos)
	})
	if n := missing.Load(); n > 0 {
		output.Warnf("Warning: %d of %d purchase orders referenced by Concur invoices returned 404\n", n, len(seen))
	}
	return err
}

// readReceipts lists every receipt on each purchase order the invoices reference. SAP's own sample
// queries by purchaseOrderNumber alone, though the swagger marks goodsReceiptNumber required.
func (s *ConcurSource) readReceipts(ctx context.Context, opts source.ReadOptions, e *emitter) error {
	seen := map[string]bool{}
	return s.walkInvoices(ctx, opts, func(invoices []map[string]any) error {
		receipts, err := fetchAll(ctx, newPONumbers(invoices, seen), func(ctx context.Context, n string) ([]map[string]any, error) {
			var items []map[string]any
			err := s.paginateV3(ctx, "receipts for purchase order "+n, receiptsPath, url.Values{"purchaseOrderNumber": {n}}, func(page []map[string]any) error {
				items = append(items, page...)
				return nil
			})
			if errors.Is(err, errNotFound) {
				return nil, nil
			}
			return items, err
		})
		if err != nil {
			return err
		}
		return e.addAll(receipts)
	})
}

// paginateV3 walks a v3 collection. NextPage is a full URL, possibly on another host, so only
// its offset is reused against our own base URL.
func (s *ConcurSource) paginateV3(ctx context.Context, what, path string, params url.Values, handle func([]map[string]any) error) error {
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	q.Set("limit", strconv.Itoa(v3PageSize))

	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if page >= maxPages {
			return fmt.Errorf("concur %s: stopped after %d pages without reaching the last page", what, maxPages)
		}
		body, err := s.getJSON(ctx, what, path, q)
		if err != nil {
			return err
		}
		if err := handle(asList(body["Items"])); err != nil {
			return err
		}

		offset := nextOffset(str(body["NextPage"]))
		if offset == "" {
			return nil
		}
		if offset == q.Get("offset") {
			return fmt.Errorf("concur %s: NextPage repeated offset %q", what, offset)
		}
		q.Set("offset", offset)
	}
}

func nextOffset(nextPage string) string {
	if nextPage == "" {
		return ""
	}
	u, err := url.Parse(nextPage)
	if err != nil {
		return ""
	}
	for k, v := range u.Query() {
		if strings.EqualFold(k, "offset") && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

func (s *ConcurSource) getJSON(ctx context.Context, what, path string, query url.Values) (map[string]any, error) {
	req := s.client.R(ctx)
	if query != nil {
		req = req.SetQueryParamValues(query)
	}
	resp, err := req.Get(path)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch concur %s: %w", what, err)
	}
	if resp.StatusCode() == http.StatusNotFound {
		return nil, fmt.Errorf("concur %s: %w", what, errNotFound)
	}
	if !resp.IsSuccess() {
		return nil, fmt.Errorf("concur %s request failed with status %d: %s", what, resp.StatusCode(), truncate(resp.String(), 500))
	}

	var body map[string]any
	dec := json.NewDecoder(bytes.NewReader(resp.Body()))
	dec.UseNumber()
	if err := dec.Decode(&body); err != nil {
		return nil, fmt.Errorf("failed to decode concur %s response: %w", what, err)
	}
	return body, nil
}

// fetchAll runs fn for every key with a bounded worker pool and concatenates the rows in input order.
func fetchAll[K any](ctx context.Context, keys []K, fn func(context.Context, K) ([]map[string]any, error)) ([]map[string]any, error) {
	out := make([][]map[string]any, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workerCount)
	for i, k := range keys {
		g.Go(func() error {
			rows, err := fn(gctx, k)
			out[i] = rows
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	var rows []map[string]any
	for _, items := range out {
		rows = append(rows, items...)
	}
	return rows, nil
}

// asList accepts a JSON array, a wrapper object holding one array (Concur's {"LineItem": [...]}),
// or a single object.
func asList(v any) []map[string]any {
	switch t := v.(type) {
	case []any:
		items := make([]map[string]any, 0, len(t))
		for _, el := range t {
			if m, ok := el.(map[string]any); ok {
				items = append(items, m)
			}
		}
		return items
	case map[string]any:
		if len(t) == 1 {
			for _, inner := range t {
				if arr, ok := inner.([]any); ok {
					return asList(arr)
				}
			}
		}
		return []map[string]any{t}
	}
	return nil
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

type emitter struct {
	ctx      context.Context
	what     string
	opts     source.ReadOptions
	results  chan<- source.RecordBatchResult
	batch    []map[string]any
	accBytes int64
	total    int
}

func (e *emitter) add(item map[string]any) error {
	if e.opts.MaxBatchBytes > 0 {
		rowBytes := arrowconv.RowBytes(item)
		if len(e.batch) > 0 && e.accBytes+rowBytes > e.opts.MaxBatchBytes {
			if err := e.flush(); err != nil {
				return err
			}
		}
		e.accBytes += rowBytes
	}
	e.batch = append(e.batch, item)
	return nil
}

// addAll adds a page of rows and emits them, so each API page streams as it arrives.
func (e *emitter) addAll(items []map[string]any) error {
	for _, item := range items {
		if err := e.add(item); err != nil {
			return err
		}
	}
	return e.flush()
}

func (e *emitter) flush() error {
	if len(e.batch) == 0 {
		return nil
	}
	rec, err := arrowconv.ItemsToArrowRecordWithSchema(e.batch, nil, e.opts.ExcludeColumns)
	if err != nil {
		return fmt.Errorf("failed to convert concur %s to arrow: %w", e.what, err)
	}
	e.total += len(e.batch)
	config.Debug("[CONCUR] sending batch of %d %s (total: %d)", len(e.batch), e.what, e.total)
	select {
	case e.results <- source.RecordBatchResult{Batch: rec}:
	case <-e.ctx.Done():
		rec.Release()
		return e.ctx.Err()
	}
	e.batch = nil
	e.accBytes = 0
	return nil
}

var _ source.Source = (*ConcurSource)(nil)
