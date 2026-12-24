package kommo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/tablespec"
)

const (
	// Kommo allows 7 requests per second and blocks the IP address after repeated violations.
	rateLimit      = 5.6
	rateLimitBurst = 1
	maxPageSize    = 250
	retryCount     = 5
	retryMaxWait   = 60 * time.Second
)

type tableConfig struct {
	path string
	// itemsKey is the key under _embedded that holds the rows.
	itemsKey       string
	params         map[string]string
	primaryKeys    []string
	incrementalKey string
	strategy       config.IncrementalStrategy
}

var supportedTables = []string{
	"leads", "deleted_leads", "contacts", "companies", "tasks", "events", "pipelines", "users", "custom_fields",
}

var tables = map[string]tableConfig{
	"leads": {
		path:     "/leads",
		itemsKey: "leads",
		params: map[string]string{
			"with":      "contacts,loss_reason,source,source_id,catalog_elements,is_price_modified_by_robot",
			"order[id]": "asc",
		},
		primaryKeys:    []string{"id"},
		incrementalKey: "updated_at",
		strategy:       config.StrategyMerge,
	},
	"deleted_leads": {
		path:           "/leads",
		itemsKey:       "leads",
		params:         map[string]string{"with": "only_deleted", "order[id]": "asc"},
		primaryKeys:    []string{"id"},
		incrementalKey: "updated_at",
		strategy:       config.StrategyMerge,
	},
	"contacts": {
		path:           "/contacts",
		itemsKey:       "contacts",
		params:         map[string]string{"with": "leads,catalog_elements", "order[id]": "asc"},
		primaryKeys:    []string{"id"},
		incrementalKey: "updated_at",
		strategy:       config.StrategyMerge,
	},
	"companies": {
		path:           "/companies",
		itemsKey:       "companies",
		params:         map[string]string{"with": "contacts,leads,catalog_elements", "order[id]": "asc"},
		primaryKeys:    []string{"id"},
		incrementalKey: "updated_at",
		strategy:       config.StrategyMerge,
	},
	"tasks": {
		path:           "/tasks",
		itemsKey:       "tasks",
		params:         map[string]string{"order[id]": "asc"},
		primaryKeys:    []string{"id"},
		incrementalKey: "updated_at",
		strategy:       config.StrategyMerge,
	},
	"events": {
		path:           "/events",
		itemsKey:       "events",
		primaryKeys:    []string{"id"},
		incrementalKey: "created_at",
		strategy:       config.StrategyMerge,
	},
	"pipelines": {
		path:        "/leads/pipelines",
		itemsKey:    "pipelines",
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
	},
	"users": {
		path:        "/users",
		itemsKey:    "users",
		params:      map[string]string{"with": "role,group"},
		primaryKeys: []string{"id"},
		strategy:    config.StrategyReplace,
	},
	"custom_fields": {
		itemsKey:    "custom_fields",
		primaryKeys: []string{"entity_type", "id"},
		strategy:    config.StrategyReplace,
	},
}

var customFieldEntities = []string{"leads", "contacts", "companies"}

// The API returns these fields as Unix seconds.
var timestampFields = []string{"created_at", "updated_at", "closed_at", "closest_task_at", "complete_till"}

var subdomainPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?$`)

type tableParams struct {
	Type []string `mapstructure:"type"`
}

type KommoSource struct {
	client *httpclient.Client
}

func NewKommoSource() *KommoSource {
	return &KommoSource{}
}

func (s *KommoSource) Schemes() []string {
	return []string{"kommo"}
}

func (s *KommoSource) HandlesIncrementality() bool {
	return true
}

func (s *KommoSource) Connect(ctx context.Context, uri string) error {
	subdomain, apiToken, err := parseURI(uri)
	if err != nil {
		return err
	}

	baseURL := fmt.Sprintf("https://%s.kommo.com/api/v4", subdomain)
	s.client = newClient(baseURL, apiToken)
	config.Debug("[KOMMO] Connected to %s", baseURL)
	return nil
}

func newClient(baseURL, apiToken string) *httpclient.Client {
	return httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(60*time.Second),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, time.Second, retryMaxWait),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(httpclient.NewBearerAuth(apiToken)),
	)
}

func parseURI(uri string) (subdomain, apiToken string, err error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", "", fmt.Errorf("invalid kommo URI: %w", err)
	}
	if parsed.Scheme != "kommo" {
		return "", "", fmt.Errorf("invalid kommo URI: must start with kommo://")
	}

	query := parsed.Query()
	subdomain = query.Get("subdomain")
	if subdomain == "" {
		return "", "", fmt.Errorf("subdomain is required in kommo URI: kommo://?subdomain=<subdomain>&api_token=<long_lived_token>")
	}
	if !subdomainPattern.MatchString(subdomain) {
		return "", "", fmt.Errorf("invalid subdomain in kommo URI: use only the part before .kommo.com")
	}
	apiToken = query.Get("api_token")
	if apiToken == "" {
		return "", "", fmt.Errorf("api_token is required in kommo URI: kommo://?subdomain=<subdomain>&api_token=<long_lived_token>")
	}
	return subdomain, apiToken, nil
}

func (s *KommoSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func isValidTable(table string) bool {
	_, ok := tables[table]
	return ok
}

func parseTableSpec(raw string) (string, tableParams, error) {
	var params tableParams
	name, hasParams, err := tablespec.Parse(raw, &params, tablespec.WithListSeparator(","))
	if err != nil {
		return "", tableParams{}, fmt.Errorf("invalid kommo table: %w", err)
	}
	if !isValidTable(name) {
		return "", tableParams{}, fmt.Errorf("unsupported table: %s (supported: %s)", name, strings.Join(supportedTables, ", "))
	}
	if hasParams && name != "events" {
		return "", tableParams{}, fmt.Errorf("table parameters are only supported for events")
	}
	return name, params, nil
}

func (s *KommoSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	name, params, err := parseTableSpec(req.Name)
	if err != nil {
		return nil, err
	}
	table := tables[name]

	return &source.DynamicSourceTable{
		TableName:            name,
		TablePrimaryKeys:     table.primaryKeys,
		TableIncrementalKey:  table.incrementalKey,
		TableStrategy:        table.strategy,
		TableIgnoresInterval: table.incrementalKey == "",
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("kommo source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, name, params, opts)
		},
	}, nil
}

func (s *KommoSource) read(ctx context.Context, name string, params tableParams, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch name {
		case "events":
			err = s.readEvents(ctx, params, opts, results)
		case "custom_fields":
			err = s.readCustomFields(ctx, opts, results)
		case "pipelines", "users":
			err = s.paginateAndSend(ctx, name, tables[name].path, tables[name].params, nil, opts, results)
		default:
			err = s.readByUpdatedAt(ctx, name, opts, results)
		}
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: err})
		}
	}()

	return results, nil
}

// readByUpdatedAt filters the interval end here, not in the request: a row edited during the read
// would leave a bounded result, shift the later pages, and make the read skip an unrelated row.
func (s *KommoSource) readByUpdatedAt(ctx context.Context, name string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	table := tables[name]
	params := copyParams(table.params)
	if opts.IntervalStart != nil {
		params["filter[updated_at][from]"] = strconv.FormatInt(opts.IntervalStart.Unix(), 10)
	}

	transform := func(item map[string]any) map[string]any {
		updatedAt, ok := item["updated_at"].(time.Time)
		if ok && opts.IntervalEnd != nil && updatedAt.After(*opts.IntervalEnd) {
			return nil
		}
		if name == "deleted_leads" {
			// Every other field of a deleted lead is null.
			return map[string]any{
				"id":         item["id"],
				"is_deleted": item["is_deleted"],
				"updated_at": item["updated_at"],
			}
		}
		return item
	}
	return s.paginateAndSend(ctx, name, table.path, params, transform, opts, results)
}

func (s *KommoSource) readEvents(ctx context.Context, tableParams tableParams, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	// Events are listed newest first, so a fixed end keeps new events from shifting the pages.
	end := time.Now()
	if opts.IntervalEnd != nil && opts.IntervalEnd.Before(end) {
		end = *opts.IntervalEnd
	}
	var start int64
	if opts.IntervalStart != nil {
		start = opts.IntervalStart.Unix()
	}
	params := map[string]string{
		// The API rejects "to" without "from".
		"filter[created_at][from]": strconv.FormatInt(start, 10),
		// The API includes the "from" second but excludes the "to" second.
		"filter[created_at][to]": strconv.FormatInt(end.Unix()+1, 10),
	}
	if len(tableParams.Type) > 0 {
		params["filter[type]"] = strings.Join(tableParams.Type, ",")
	}
	return s.paginateAndSend(ctx, "events", tables["events"].path, params, nil, opts, results)
}

func (s *KommoSource) readCustomFields(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	for _, entity := range customFieldEntities {
		transform := func(item map[string]any) map[string]any {
			item["entity_type"] = entity
			return item
		}
		if err := s.paginateAndSend(ctx, "custom_fields", "/"+entity+"/custom_fields", nil, transform, opts, results); err != nil {
			return err
		}
	}
	return nil
}

func copyParams(params map[string]string) map[string]string {
	copied := make(map[string]string, len(params)+2)
	for k, v := range params {
		copied[k] = v
	}
	return copied
}

// paginateAndSend sends one batch per page. A transform that returns nil drops the row.
func (s *KommoSource) paginateAndSend(ctx context.Context, name, path string, params map[string]string, transform func(map[string]any) map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	query := copyParams(params)
	query["limit"] = strconv.Itoa(maxPageSize)

	for page := 1; ; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		query["page"] = strconv.Itoa(page)
		items, hasNext, err := s.fetchPage(ctx, path, tables[name].itemsKey, query)
		if err != nil {
			return fmt.Errorf("failed to fetch %s page %d: %w", name, page, err)
		}

		rows := make([]map[string]any, 0, len(items))
		for _, item := range items {
			// _links only holds the API address of the row.
			delete(item, "_links")
			if err := convertTimestamps(item); err != nil {
				return fmt.Errorf("failed to read %s: %w", name, err)
			}
			if transform != nil {
				item = transform(item)
			}
			if item != nil {
				rows = append(rows, item)
			}
		}
		if err := sendItems(ctx, name, rows, opts, results); err != nil {
			return err
		}
		config.Debug("[KOMMO] %s page %d: %d of %d rows sent", name, page, len(rows), len(items))

		if !hasNext {
			return nil
		}
	}
}

type listResponse struct {
	Links struct {
		Next *struct {
			Href string `json:"href"`
		} `json:"next"`
	} `json:"_links"`
	Embedded map[string]json.RawMessage `json:"_embedded"`
}

func (s *KommoSource) fetchPage(ctx context.Context, path, itemsKey string, params map[string]string) (items []map[string]any, hasNext bool, err error) {
	resp, err := s.client.R(ctx).SetQueryParams(params).Get(path)
	if err != nil {
		return nil, false, err
	}
	if !resp.IsSuccess() {
		return nil, false, fmt.Errorf("kommo API %s returned status %d: %s", path, resp.StatusCode(), resp.String())
	}
	// Kommo answers 204 with no body when nothing matches.
	if len(bytes.TrimSpace(resp.Body())) == 0 {
		return nil, false, nil
	}
	return decodePage(resp.Body(), itemsKey)
}

func decodePage(body []byte, itemsKey string) (items []map[string]any, hasNext bool, err error) {
	var page listResponse
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, false, fmt.Errorf("failed to parse response: %w", err)
	}
	raw, ok := page.Embedded[itemsKey]
	if !ok {
		return nil, false, fmt.Errorf("response has no _embedded.%s", itemsKey)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&items); err != nil {
		return nil, false, fmt.Errorf("failed to parse %s: %w", itemsKey, err)
	}
	return items, page.Links.Next != nil, nil
}

func convertTimestamps(item map[string]any) error {
	for _, field := range timestampFields {
		value, ok := item[field].(json.Number)
		if !ok {
			continue
		}
		seconds, err := value.Int64()
		if err != nil {
			return fmt.Errorf("field %s is not a Unix timestamp: %w", field, err)
		}
		item[field] = time.Unix(seconds, 0).UTC()
	}
	return nil
}

func sendItems(ctx context.Context, table string, rows []map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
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
		if !source.SendResult(ctx, results, source.RecordBatchResult{Batch: record}) {
			return ctx.Err()
		}
		batch = nil
		accBytes = 0
		return nil
	}

	for _, row := range rows {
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

var _ source.Source = (*KommoSource)(nil)
