package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	graphqlPath         = "/graphql"
	defaultGraphQLLimit = 10000
	defaultLookback     = 24 * time.Hour
)

var variableDeclRe = regexp.MustCompile(`\$([A-Za-z_][A-Za-z0-9_]*)\s*:`)

type graphQLResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Path    []any  `json:"path"`
	} `json:"errors"`
}

func (s *CloudflareSource) graphql(ctx context.Context, query string, variables map[string]interface{}) (interface{}, error) {
	payload := map[string]interface{}{"query": query}
	if len(variables) > 0 {
		payload["variables"] = variables
	}
	resp, err := s.gqlClient.R(ctx).SetHeader("Content-Type", "application/json").SetBody(payload).Post(graphqlPath)
	if err != nil {
		return nil, fmt.Errorf("GraphQL request failed: %w", err)
	}
	if !resp.IsSuccess() {
		return nil, newAPIError("POST", resp.StatusCode(), graphqlPath, resp.Body())
	}
	var out graphQLResponse
	if err := json.Unmarshal(resp.Body(), &out); err != nil {
		return nil, fmt.Errorf("failed to decode GraphQL response: %w", err)
	}
	if len(out.Errors) > 0 {
		msgs := make([]string, 0, len(out.Errors))
		for _, e := range out.Errors {
			msgs = append(msgs, e.Message)
		}
		return nil, fmt.Errorf("GraphQL errors: %s", strings.Join(msgs, "; "))
	}
	if len(out.Data) == 0 || string(out.Data) == "null" {
		return nil, nil
	}
	return decodeJSON(out.Data)
}

// scopeTarget is one zone or account a GraphQL query runs against.
type scopeTarget struct {
	zoneTag    string
	accountTag string
}

func (s *CloudflareSource) zoneTargets(ctx context.Context) ([]scopeTarget, error) {
	zones, err := s.zoneRefs(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]scopeTarget, 0, len(zones))
	for _, z := range zones {
		targets = append(targets, scopeTarget{zoneTag: z.id, accountTag: z.accountID})
	}
	return targets, nil
}

func (s *CloudflareSource) accountTargets(ctx context.Context) ([]scopeTarget, error) {
	ids, err := s.accountIDs(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]scopeTarget, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, scopeTarget{accountTag: id})
	}
	return targets, nil
}

// timeWindow is a half-open [start, end) span; last marks the final window, whose end is inclusive.
type timeWindow struct {
	start, end time.Time
	last       bool
}

func resolveInterval(opts source.ReadOptions, lookback time.Duration) (time.Time, time.Time) {
	end := time.Now().UTC().Truncate(time.Second)
	if opts.IntervalEnd != nil {
		end = opts.IntervalEnd.UTC()
	}
	start := end.Add(-lookback)
	if opts.IntervalStart != nil {
		start = opts.IntervalStart.UTC()
	}
	return start, end
}

// flattenRow lifts nested GraphQL selection objects into prefixed columns; lists stay as JSON.
func flattenRow(prefix string, in map[string]interface{}, out map[string]interface{}) {
	for k, v := range in {
		key := k
		if prefix != "" {
			key = prefix + "_" + k
		}
		if m, ok := v.(map[string]interface{}); ok {
			flattenRow(key, m, out)
			continue
		}
		out[key] = v
	}
}

// --- custom queries -------------------------------------------------------------

type customQueryParams struct {
	query     string
	variables map[string]interface{}
	window    time.Duration
	limit     int
	lookback  time.Duration
}

func (s *CloudflareSource) customGraphQLTable(name string) (*tableDef, error) {
	_, rawQuery, _ := strings.Cut(name, "?")
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid graphql table parameters (URL-encode the query or use query_file): %w", err)
	}
	p := customQueryParams{limit: defaultGraphQLLimit, lookback: defaultLookback}
	for key, vals := range values {
		v := vals[len(vals)-1]
		switch key {
		case "query":
			p.query = v
		case "query_file":
			raw, err := os.ReadFile(v)
			if err != nil {
				return nil, fmt.Errorf("failed to read query_file: %w", err)
			}
			p.query = string(raw)
		case "variables":
			if err := json.Unmarshal([]byte(v), &p.variables); err != nil {
				return nil, fmt.Errorf("variables must be a JSON object: %w", err)
			}
		case "window":
			if p.window, err = time.ParseDuration(v); err != nil || p.window <= 0 {
				return nil, fmt.Errorf("window must be a positive Go duration such as 1h or 24h")
			}
		case "lookback":
			if p.lookback, err = time.ParseDuration(v); err != nil || p.lookback <= 0 {
				return nil, fmt.Errorf("lookback must be a positive Go duration such as 24h")
			}
		case "limit":
			if p.limit, err = strconv.Atoi(v); err != nil || p.limit <= 0 {
				return nil, fmt.Errorf("limit must be a positive integer")
			}
		default:
			return nil, fmt.Errorf("unknown graphql table parameter %q (supported: query, query_file, variables, window, lookback, limit)", key)
		}
	}
	if strings.TrimSpace(p.query) == "" {
		return nil, fmt.Errorf("graphql table requires query=<GraphQL query> or query_file=<path>")
	}

	declared := declaredVariables(p.query)
	strategy := config.StrategyReplace
	ignores := true
	if declared["start"] || declared["end"] || declared["startDate"] || declared["endDate"] {
		strategy = config.StrategyAppend
		ignores = false
	}
	return &tableDef{
		strategy:        strategy,
		ignoresInterval: ignores,
		read: func(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
			return s.readCustomGraphQL(ctx, p, declared, opts, results)
		},
	}, nil
}

func declaredVariables(query string) map[string]bool {
	header := query
	if i := strings.Index(query, "{"); i >= 0 {
		header = query[:i]
	}
	out := map[string]bool{}
	for _, m := range variableDeclRe.FindAllStringSubmatch(header, -1) {
		out[m[1]] = true
	}
	return out
}

func (s *CloudflareSource) readCustomGraphQL(ctx context.Context, p customQueryParams, declared map[string]bool, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	targets := []scopeTarget{{}}
	var err error
	switch {
	case declared["zoneTag"]:
		targets, err = s.zoneTargets(ctx)
	case declared["accountTag"]:
		targets, err = s.accountTargets(ctx)
	}
	if err != nil {
		return err
	}
	if declared["zoneTag"] && declared["accountTag"] {
		accounts, aerr := s.accountIDs(ctx)
		if aerr != nil {
			return aerr
		}
		for i := range targets {
			if targets[i].accountTag == "" && len(accounts) > 0 {
				targets[i].accountTag = accounts[0]
			}
		}
	}

	timed := declared["start"] || declared["end"] || declared["startDate"] || declared["endDate"]
	for _, target := range targets {
		fetch := func(w timeWindow) ([]map[string]interface{}, bool, error) {
			data, err := s.graphql(ctx, p.query, customVariables(p, declared, target, w, timed))
			if err != nil {
				return nil, false, err
			}
			rows, maxList := extractGraphQLRows(data, target)
			return rows, declared["limit"] && timed && maxList >= p.limit, nil
		}
		emit := func(rows []map[string]interface{}) error { return emitRecords(ctx, rows, opts, results) }
		if !timed {
			rows, _, err := fetch(timeWindow{last: true})
			if err != nil {
				return err
			}
			if err := emit(rows); err != nil {
				return err
			}
			continue
		}
		start, end := resolveInterval(opts, p.lookback)
		if err := walkAdaptive(ctx, "graphql", start, end, p.window, time.Second, p.limit, fetch, emit); err != nil {
			return err
		}
	}
	return nil
}

func customVariables(p customQueryParams, declared map[string]bool, target scopeTarget, w timeWindow, timed bool) map[string]interface{} {
	vars := map[string]interface{}{}
	for k, v := range p.variables {
		vars[k] = v
	}
	set := func(name string, v interface{}) {
		if declared[name] {
			if _, user := p.variables[name]; !user {
				vars[name] = v
			}
		}
	}
	set("zoneTag", target.zoneTag)
	set("accountTag", target.accountTag)
	set("limit", p.limit)
	if timed {
		set("start", w.start.Format(time.RFC3339))
		set("end", w.end.Format(time.RFC3339))
		set("startDate", w.start.Format("2006-01-02"))
		endDate := w.end
		if !w.last {
			endDate = endDate.Add(-time.Nanosecond)
		}
		set("endDate", endDate.Format("2006-01-02"))
	}
	return vars
}

// extractGraphQLRows returns one row per element of each dataset list under viewer.zones/accounts.
func extractGraphQLRows(data interface{}, target scopeTarget) ([]map[string]interface{}, int) {
	var rows []map[string]interface{}
	maxList := 0
	root, _ := data.(map[string]interface{})
	viewer, _ := root["viewer"].(map[string]interface{})
	if viewer == nil {
		viewer = root
	}
	scoped := false
	for _, scopeKey := range []string{"zones", "accounts", "organizations"} {
		scopes, ok := viewer[scopeKey].([]interface{})
		if !ok {
			continue
		}
		scoped = true
		for _, sc := range scopes {
			obj, _ := sc.(map[string]interface{})
			base := map[string]interface{}{}
			if target.zoneTag != "" && scopeKey == "zones" {
				base["zoneTag"] = target.zoneTag
			}
			if target.accountTag != "" && scopeKey == "accounts" {
				base["accountTag"] = target.accountTag
			}
			for _, k := range []string{"zoneTag", "accountTag"} {
				if v, ok := obj[k]; ok {
					base[k] = v
				}
			}
			keys := sortedKeys(obj)
			multi := countLists(obj) > 1
			for _, k := range keys {
				list, ok := obj[k].([]interface{})
				if !ok {
					continue
				}
				maxList = max(maxList, len(list))
				for _, elem := range list {
					m, ok := elem.(map[string]interface{})
					if !ok {
						continue
					}
					row := make(map[string]interface{}, len(base)+len(m))
					for bk, bv := range base {
						row[bk] = bv
					}
					flattenRow("", m, row)
					if multi {
						row["dataset"] = k
					}
					rows = append(rows, row)
				}
			}
		}
	}
	if !scoped {
		for _, k := range sortedKeys(viewer) {
			if list, ok := viewer[k].([]interface{}); ok {
				maxList = max(maxList, len(list))
				for _, elem := range list {
					if m, ok := elem.(map[string]interface{}); ok {
						row := map[string]interface{}{}
						flattenRow("", m, row)
						rows = append(rows, row)
					}
				}
			}
		}
	}
	return rows, maxList
}

func countLists(m map[string]interface{}) int {
	n := 0
	for _, v := range m {
		if _, ok := v.([]interface{}); ok {
			n++
		}
	}
	return n
}

func sortedKeys(m map[string]interface{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
