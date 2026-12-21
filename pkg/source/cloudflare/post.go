package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
)

// Query endpoints that read data through POST. Anything not listed here stays GET-only.
const (
	d1QueryTable            = "d1_query"
	observabilityQueryTable = "workers_observability_query"

	d1DatabasesPath    = "/accounts/{account_id}/d1/database"
	d1QueryPath        = "/accounts/{account_id}/d1/database/{database_id}/query"
	observabilityPath  = "/accounts/{account_id}/workers/observability/telemetry/query"
	observabilityLimit = 2000
)

var (
	readOnlySQLRe = regexp.MustCompile(`(?i)^\s*(select|with|pragma|explain|values)\b`)
	sqlWriteRe    = regexp.MustCompile(`(?i)\b(insert|update|delete|upsert|create|drop|alter|attach|detach|vacuum|reindex|truncate|replace\s+into|insert\s+or)\b`)
)

func isPostTable(base string) bool {
	return base == d1QueryTable || base == observabilityQueryTable
}

func (s *CloudflareSource) postTable(name string) (*tableDef, error) {
	base, rawQuery, _ := strings.Cut(name, "?")
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid query parameters in table %q: %w", name, err)
	}
	switch base {
	case d1QueryTable:
		return s.d1QueryTable(values)
	default:
		return s.observabilityTable(values)
	}
}

func (s *CloudflareSource) d1QueryTable(values url.Values) (*tableDef, error) {
	var sql string
	var params []interface{}
	var databases []string
	for key, vals := range values {
		v := vals[len(vals)-1]
		switch key {
		case "sql":
			sql = v
		case "params":
			if err := json.Unmarshal([]byte(v), &params); err != nil {
				return nil, fmt.Errorf("params must be a JSON array: %w", err)
			}
		case "database_id":
			databases = splitList(vals)
		default:
			return nil, fmt.Errorf("unknown %s parameter %q (supported: sql, params, database_id)", d1QueryTable, key)
		}
	}
	if !isReadOnlySQL(sql) {
		return nil, fmt.Errorf("%s requires sql=<SELECT/WITH/PRAGMA/EXPLAIN statement>; other statements are rejected", d1QueryTable)
	}
	ep := &endpoint{Name: d1QueryTable, Path: d1QueryPath, Params: []pathParam{
		{Name: "account_id"},
		{Name: "database_id", Parent: d1DatabasesPath, Field: "uuid"},
	}}
	return &tableDef{
		strategy:        config.StrategyReplace,
		ignoresInterval: true,
		read: func(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
			units, err := s.expandUnits(ctx, ep, map[string][]string{"database_id": databases})
			if err != nil {
				return err
			}
			for _, unit := range units {
				path := fillPath(d1QueryPath, unit)
				body := map[string]interface{}{"sql": sql}
				if params != nil {
					body["params"] = params
				}
				data, err := s.post(ctx, path, body)
				if err != nil {
					return err
				}
				list, _ := lookup(data, "result")
				batches, _ := list.([]interface{})
				for _, b := range batches {
					rows := extractItems(b, "results")
					for _, row := range rows {
						row["account_id"], row["database_id"] = unit["account_id"], unit["database_id"]
					}
					if err := emitRecords(ctx, rows, opts, results); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}, nil
}

// isReadOnlySQL accepts a single read statement. Comments and quoted text are blanked before
// checking, so a write can't hide behind WITH, a second statement, or a comment.
func isReadOnlySQL(sql string) bool {
	code := sqlCode(sql)
	if trimmed := strings.TrimSpace(code); strings.Contains(strings.TrimSuffix(trimmed, ";"), ";") {
		return false
	}
	if !readOnlySQLRe.MatchString(code) || sqlWriteRe.MatchString(code) {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(code)), "pragma") && strings.Contains(code, "=") {
		return false
	}
	return true
}

// sqlCode replaces comments and quoted strings/identifiers with spaces.
func sqlCode(sql string) string {
	var b strings.Builder
	for i := 0; i < len(sql); i++ {
		c := sql[i]
		switch {
		case c == '-' && i+1 < len(sql) && sql[i+1] == '-':
			for i < len(sql) && sql[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && i+1 < len(sql) && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return b.String()
			}
			i += end + 3
			b.WriteByte(' ')
		case c == '\'' || c == '"' || c == '`' || c == '[':
			closer := c
			if c == '[' {
				closer = ']'
			}
			for i++; i < len(sql); i++ {
				if sql[i] == closer {
					if i+1 < len(sql) && sql[i+1] == closer && closer != ']' {
						i++
						continue
					}
					break
				}
			}
			b.WriteString(" x ")
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (s *CloudflareSource) observabilityTable(values url.Values) (*tableDef, error) {
	body := map[string]interface{}{}
	lookback := defaultLookback
	for key, vals := range values {
		v := vals[len(vals)-1]
		switch key {
		case "body":
			if err := json.Unmarshal([]byte(v), &body); err != nil {
				return nil, fmt.Errorf("body must be a JSON object: %w", err)
			}
		case "view":
			body["view"] = v
		case "parameters":
			var p map[string]interface{}
			if err := json.Unmarshal([]byte(v), &p); err != nil {
				return nil, fmt.Errorf("parameters must be a JSON object: %w", err)
			}
			body["parameters"] = p
		case "lookback":
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("lookback must be a positive Go duration such as 24h")
			}
			lookback = d
		default:
			return nil, fmt.Errorf("unknown %s parameter %q (supported: view, parameters, body, lookback)", observabilityQueryTable, key)
		}
	}
	if _, ok := body["queryId"]; !ok {
		body["queryId"] = "ingestr"
	}
	if _, ok := body["view"]; !ok {
		body["view"] = "events"
	}
	view := stringValue(body["view"])
	def := &tableDef{
		read: func(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
			return s.readObservability(ctx, body, view, lookback, opts, results)
		},
	}
	if view == "events" {
		def.strategy = config.StrategyMerge
		def.primaryKeys = []string{"account_id", "event_id"}
		def.incrementalKey = "timestamp"
	} else {
		def.strategy = config.StrategyAppend
	}
	return def, nil
}

func (s *CloudflareSource) readObservability(ctx context.Context, template map[string]interface{}, view string, lookback time.Duration, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	accounts, err := s.accountIDs(ctx)
	if err != nil {
		return err
	}
	start, end := resolveInterval(opts, lookback)
	for _, account := range accounts {
		body := map[string]interface{}{}
		for k, v := range template {
			body[k] = v
		}
		body["timeframe"] = map[string]interface{}{"from": start.UnixMilli(), "to": end.UnixMilli()}
		limit := observabilityLimit
		if raw, ok := body["limit"]; ok {
			if n, err := strconv.Atoi(stringValue(raw)); err == nil && n > 0 {
				limit = n
			}
		}
		body["limit"] = limit
		path := strings.Replace(observabilityPath, "{account_id}", account, 1)
		for page := 0; page < maxPages; page++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			data, err := s.post(ctx, path, body)
			if err != nil {
				return err
			}
			rows := observabilityRows(data, view)
			for _, row := range rows {
				row["account_id"] = account
				if id, ok := lookup(row, "$metadata.id"); ok {
					row["event_id"] = id
				}
			}
			if err := emitRecords(ctx, rows, opts, results); err != nil {
				return err
			}
			if view != "events" || len(rows) < limit {
				break
			}
			last, _ := lookup(rows[len(rows)-1], "$metadata.id")
			if stringValue(last) == "" {
				break
			}
			body["offset"] = stringValue(last)
			body["offsetDirection"] = "next"
		}
	}
	return nil
}

func observabilityRows(data interface{}, view string) []map[string]interface{} {
	switch view {
	case "events":
		return extractItems(data, "result.events.events")
	case "invocations":
		raw, _ := lookup(data, "result.invocations")
		groups, _ := raw.(map[string]interface{})
		var rows []map[string]interface{}
		for _, k := range sortedKeys(groups) {
			for _, row := range extractItems(groups[k], "") {
				row["invocation_id"] = k
				rows = append(rows, row)
			}
		}
		return rows
	case "calculations", "traces", "trace-summaries", "requests", "agents":
		key := map[string]string{"trace-summaries": "traces"}[view]
		if key == "" {
			key = view
		}
		return extractItems(data, "result."+key)
	}
	return extractItems(data, "result")
}

func (s *CloudflareSource) post(ctx context.Context, path string, body interface{}) (interface{}, error) {
	resp, err := s.client.R(ctx).SetHeader("Content-Type", "application/json").SetBody(body).SetAllowNonIdempotentRetry().Post(path)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", path, err)
	}
	if !resp.IsSuccess() {
		return nil, newAPIError("POST", resp.StatusCode(), path, resp.Body())
	}
	data, err := decodeJSON(resp.Body())
	if err != nil {
		return nil, fmt.Errorf("failed to decode %s: %w", path, err)
	}
	if err := envelopeError(data); err != nil {
		return nil, fmt.Errorf("POST %s: %w", path, err)
	}
	return data, nil
}
