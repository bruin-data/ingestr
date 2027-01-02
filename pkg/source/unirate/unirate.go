// Package unirate is a source for UniRate API (https://unirateapi.com): current exchange rates
// for fiat currencies, precious metals and crypto assets, the list of supported currency codes,
// and the standard VAT rates of EU member states.
//
// Only the endpoints of the free tier are used. The rates endpoint returns the current rates for
// one base currency and has no date filter, so exchange_rates is stamped with the UTC date of the
// run and loaded delete+insert on that date: a daily schedule accumulates one snapshot per day.
package unirate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	baseURL     = "https://api.unirateapi.com/"
	defaultBase = "USD"
	// A run issues one request per table; the limiter only matters for a misconfigured loop.
	rateLimit      = 2
	rateLimitBurst = 2
)

var supportedTables = []string{
	"currencies",
	"exchange_rates",
	"vat_rates",
}

// currencyCodePattern keeps the base currency to the code form the API uses (fiat ISO codes,
// metals and crypto tickers such as USDT or _1INCH), so the table name cannot change the query.
var currencyCodePattern = regexp.MustCompile(`^[A-Z0-9_]{1,20}$`)

var currencyFields = []schema.Column{
	{Name: "code", DataType: schema.TypeString, Nullable: false},
}

var rateFields = []schema.Column{
	{Name: "date", DataType: schema.TypeDate, Nullable: false},
	{Name: "base", DataType: schema.TypeString, Nullable: false},
	{Name: "quote", DataType: schema.TypeString, Nullable: false},
	{Name: "rate", DataType: schema.TypeFloat64, Nullable: false},
}

var vatFields = []schema.Column{
	{Name: "country_code", DataType: schema.TypeString, Nullable: false},
	{Name: "country_name", DataType: schema.TypeString, Nullable: true},
	{Name: "vat_rate", DataType: schema.TypeFloat64, Nullable: false},
	{Name: "date", DataType: schema.TypeDate, Nullable: true},
}

type Source struct {
	client *ingestrhttp.Client
	apiKey string
	now    func() time.Time
}

func New() *Source { return &Source{now: time.Now} }

func (s *Source) HandlesIncrementality() bool { return true }

func (s *Source) Schemes() []string { return []string{"unirate"} }

func (s *Source) Connect(ctx context.Context, uri string) error {
	if !strings.HasPrefix(uri, "unirate://") {
		return fmt.Errorf("invalid unirate URI: must start with unirate://")
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		return fmt.Errorf("invalid unirate URI: %w", err)
	}
	apiKey := strings.TrimSpace(parsed.Query().Get("api_key"))
	if apiKey == "" {
		return fmt.Errorf("unirate URI needs an api_key parameter: unirate://?api_key=<key> (free keys at https://unirateapi.com)")
	}
	s.apiKey = apiKey

	s.client = ingestrhttp.New(
		ingestrhttp.WithBaseURL(baseURL),
		ingestrhttp.WithTimeout(60*time.Second),
		ingestrhttp.WithAuth(ingestrhttp.NewAPIKeyAuth("api_key", apiKey, false)),
		ingestrhttp.WithHeader("Accept", "application/json"),
		ingestrhttp.WithRateLimiter(rateLimit, rateLimitBurst),
		ingestrhttp.WithDebug(config.DebugMode),
	)
	config.Debug("[UNIRATE] Connected")
	return nil
}

func (s *Source) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

// parseTableName splits "exchange_rates:EUR" into the table and the base currency.
func parseTableName(name string) (table, base string, err error) {
	table = name
	if strings.Contains(name, ":") {
		parts := strings.SplitN(name, ":", 2)
		table = parts[0]
		base = strings.ToUpper(strings.TrimSpace(parts[1]))
		if base == "" {
			return "", "", fmt.Errorf("empty base currency in %q, e.g. --source-table 'exchange_rates:EUR'", name)
		}
	}

	if !isValidTable(table) {
		return "", "", fmt.Errorf("unsupported table: %s (supported: %s)", table, strings.Join(supportedTables, ", "))
	}

	if table != "exchange_rates" {
		if base != "" {
			return "", "", fmt.Errorf("table %s takes no parameter", table)
		}
		return table, "", nil
	}

	if base == "" {
		base = defaultBase
	}
	if !currencyCodePattern.MatchString(base) {
		return "", "", fmt.Errorf("invalid base currency %q", base)
	}
	return table, base, nil
}

func (s *Source) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName, base, err := parseTableName(req.Name)
	if err != nil {
		return nil, err
	}

	tableSchema, primaryKeys := getSchema(tableName)

	strategy := config.StrategyReplace
	var incrementalKey, partitionBy string
	var ignoresInterval bool
	if tableName == "exchange_rates" {
		strategy = config.StrategyDeleteInsert
		incrementalKey = "date"
		partitionBy = "date"
		// The rates endpoint has no date filter, so the run interval is ignored.
		ignoresInterval = true
	}

	return &source.DynamicSourceTable{
		TableName:            tableName,
		TablePrimaryKeys:     primaryKeys,
		TableIncrementalKey:  incrementalKey,
		TableStrategy:        strategy,
		TablePartitionBy:     partitionBy,
		TableIgnoresInterval: ignoresInterval,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return tableSchema, nil
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, base, opts)
		},
	}, nil
}

func getSchema(table string) (*schema.TableSchema, []string) {
	var columns []schema.Column
	var primaryKeys []string

	switch table {
	case "currencies":
		columns = currencyFields
		primaryKeys = []string{"code"}
	case "exchange_rates":
		columns = rateFields
		primaryKeys = []string{"date", "base", "quote"}
	case "vat_rates":
		columns = vatFields
		primaryKeys = []string{"country_code"}
	}

	return &schema.TableSchema{Columns: columns, PrimaryKeys: primaryKeys}, primaryKeys
}

func isValidTable(table string) bool {
	for _, t := range supportedTables {
		if t == table {
			return true
		}
	}
	return false
}

func (s *Source) read(ctx context.Context, table, base string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "currencies":
			err = s.readCurrencies(ctx, opts, results)
		case "exchange_rates":
			err = s.readExchangeRates(ctx, base, opts, results)
		case "vat_rates":
			err = s.readVATRates(ctx, opts, results)
		default:
			err = fmt.Errorf("unsupported table: %s", table)
		}

		if err != nil {
			results <- source.RecordBatchResult{Err: ingestrhttp.RedactError(err, s.apiKey)}
		}
	}()

	return results, nil
}

func (s *Source) get(ctx context.Context, path string, query map[string]string) ([]byte, error) {
	resp, err := s.client.R(ctx).SetQueryParams(query).Get(path)
	if err != nil {
		return nil, fmt.Errorf("unirate request to %s failed: %w", path, err)
	}
	if !resp.IsSuccess() {
		var apiErr struct {
			Error string `json:"error"`
		}
		msg := ""
		if json.Unmarshal(resp.Body(), &apiErr) == nil && apiErr.Error != "" {
			msg = ": " + apiErr.Error
		}
		switch resp.StatusCode() {
		case 401:
			return nil, fmt.Errorf("unirate rejected the API key (status 401)%s", msg)
		case 403:
			return nil, fmt.Errorf("unirate denied %s for this API key (status 403)%s", path, msg)
		case 429:
			return nil, fmt.Errorf("unirate rate limit reached on %s (status 429)%s", path, msg)
		}
		return nil, fmt.Errorf("unirate request to %s failed with status %d%s", path, resp.StatusCode(), msg)
	}
	return resp.Body(), nil
}

func (s *Source) readCurrencies(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	body, err := s.get(ctx, "api/currencies", nil)
	if err != nil {
		return err
	}

	var result struct {
		Currencies []string `json:"currencies"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("failed to parse currencies response: %w", err)
	}

	codes := append([]string(nil), result.Currencies...)
	sort.Strings(codes)
	items := make([]map[string]interface{}, 0, len(codes))
	seen := make(map[string]bool, len(codes))
	for _, code := range codes {
		if code == "" || seen[code] {
			continue
		}
		seen[code] = true
		items = append(items, map[string]interface{}{"code": code})
	}

	if err := emit(items, currencyFields, opts, results); err != nil {
		return err
	}
	config.Debug("[UNIRATE] Fetched %d currencies", len(items))
	return nil
}

func (s *Source) readExchangeRates(ctx context.Context, base string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	body, err := s.get(ctx, "api/rates", map[string]string{"from": base})
	if err != nil {
		return err
	}

	var result struct {
		Base  string                     `json:"base"`
		Rates map[string]json.RawMessage `json:"rates"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("failed to parse rates response for %s: %w", base, err)
	}
	if len(result.Rates) == 0 {
		return fmt.Errorf("rates response for %s has no rates", base)
	}
	if result.Base != "" {
		base = strings.ToUpper(result.Base)
	}

	date := s.now().UTC().Format("2006-01-02")
	quotes := make([]string, 0, len(result.Rates))
	for q := range result.Rates {
		quotes = append(quotes, q)
	}
	sort.Strings(quotes)

	items := make([]map[string]interface{}, 0, len(quotes))
	for _, q := range quotes {
		rate, ok := parseNumber(result.Rates[q])
		if !ok || q == "" {
			continue
		}
		items = append(items, map[string]interface{}{
			"date":  date,
			"base":  base,
			"quote": q,
			"rate":  rate,
		})
	}

	if err := emit(items, rateFields, opts, results); err != nil {
		return err
	}
	config.Debug("[UNIRATE] Fetched %d rates for base %s on %s", len(items), base, date)
	return nil
}

func (s *Source) readVATRates(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	body, err := s.get(ctx, "api/vat/rates", nil)
	if err != nil {
		return err
	}

	type vatEntry struct {
		CountryCode string          `json:"country_code"`
		CountryName string          `json:"country_name"`
		VATRate     json.RawMessage `json:"vat_rate"`
	}
	var result struct {
		Date     string              `json:"date"`
		VATRates map[string]vatEntry `json:"vat_rates"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("failed to parse vat rates response: %w", err)
	}

	keys := make([]string, 0, len(result.VATRates))
	for k := range result.VATRates {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	items := make([]map[string]interface{}, 0, len(keys))
	for _, k := range keys {
		e := result.VATRates[k]
		rate, ok := parseNumber(e.VATRate)
		if !ok {
			continue
		}
		code := e.CountryCode
		if code == "" {
			code = k
		}
		row := map[string]interface{}{
			"country_code": code,
			"country_name": nil,
			"vat_rate":     rate,
			"date":         nil,
		}
		if e.CountryName != "" {
			row["country_name"] = e.CountryName
		}
		if result.Date != "" {
			row["date"] = result.Date
		}
		items = append(items, row)
	}

	if err := emit(items, vatFields, opts, results); err != nil {
		return err
	}
	config.Debug("[UNIRATE] Fetched %d VAT rates", len(items))
	return nil
}

// parseNumber accepts a JSON number or a numeric string; the API has served both.
func parseNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		var g float64
		if _, err := fmt.Sscanf(strings.TrimSpace(str), "%g", &g); err == nil {
			return g, true
		}
	}
	return 0, false
}

// emit sends items as Arrow batches, splitting them when opts.MaxBatchBytes is set.
func emit(items []map[string]interface{}, fields []schema.Column, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var batch []map[string]interface{}
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, fields, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert rows to Arrow: %w", err)
		}
		results <- source.RecordBatchResult{Batch: record}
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

var _ source.Source = (*Source)(nil)
