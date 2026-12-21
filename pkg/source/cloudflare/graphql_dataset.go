package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/tablespec"
)

const typeRefFragment = `kind name ofType { kind name ofType { kind name ofType { kind name } } }`

var metricGroups = []string{"sum", "avg", "uniq", "max", "min", "quantiles", "ratio"}

// timeFieldPreference orders the time fields used for window filters and output buckets.
var timeFieldPreference = []string{
	"datetime", "datetimeMinute", "datetimeFiveMinutes", "datetimeFifteenMinutes", "datetimeHour",
	"datetimeSixHours", "date", "timestamp", "ts", "time",
}

type datasetParams struct {
	Scope      string   `mapstructure:"scope"`
	Dimensions []string `mapstructure:"dimensions"`
	Metrics    []string `mapstructure:"metrics"`
	Fields     []string `mapstructure:"fields"`
	Filter     string   `mapstructure:"filter"`
	Window     string   `mapstructure:"window"`
	Limit      int      `mapstructure:"limit"`
	Lookback   string   `mapstructure:"lookback"`
}

type gqlField struct {
	name       string
	typeName   string
	kind       string
	isList     bool
	deprecated bool
}

type datasetSettings struct {
	Enabled           bool     `json:"enabled"`
	MaxDuration       int64    `json:"maxDuration"`
	MaxNumberOfFields int      `json:"maxNumberOfFields"`
	MaxPageSize       int      `json:"maxPageSize"`
	NotOlderThan      int64    `json:"notOlderThan"`
	AvailableFields   []string `json:"availableFields"`
}

type datasetPlan struct {
	dataset     string
	scope       string
	grouped     bool
	selection   string
	timeField   string
	timeType    string
	timeColumn  string
	dimensions  []string
	filter      map[string]interface{}
	hasLimit    bool
	hasOrderBy  bool
	orderBy     string
	limit       int
	window      time.Duration
	lookback    time.Duration
	notOlder    time.Duration
	liftedGroup string
}

func (s *CloudflareSource) datasetGraphQLTable(ctx context.Context, name string) (*tableDef, error) {
	raw := strings.TrimPrefix(name, graphqlTablePrefix)
	var p datasetParams
	dataset, hasParams, err := tablespec.Parse(raw, &p, tablespec.WithListSeparator(","))
	if err != nil {
		return nil, fmt.Errorf("invalid graphql dataset table %q: %w", name, err)
	}
	if !hasParams {
		dataset = raw
	}
	if dataset == "" {
		return nil, fmt.Errorf("graphql dataset table requires a dataset name, e.g. graphql:httpRequestsAdaptiveGroups")
	}
	if p.Scope != "" && p.Scope != "zone" && p.Scope != "account" {
		return nil, fmt.Errorf("scope must be zone or account, got %q", p.Scope)
	}

	plan, err := s.planDataset(ctx, dataset, p)
	if err != nil {
		return nil, err
	}

	def := &tableDef{
		strategy:       config.StrategyDeleteInsert,
		incrementalKey: plan.timeColumn,
		read: func(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
			return s.readDataset(ctx, plan, opts, results)
		},
	}
	if plan.grouped {
		def.primaryKeys = append([]string{plan.scope + "Tag"}, plan.dimensions...)
	}
	return def, nil
}

func (s *CloudflareSource) introspectFields(ctx context.Context, typeNames []string) (map[string][]gqlField, error) {
	var b strings.Builder
	b.WriteString("query {")
	for i, tn := range typeNames {
		fmt.Fprintf(&b, " t%d: __type(name: %q) { name fields(includeDeprecated: true) { name isDeprecated args { name } type { %s } } inputFields { name type { %s } } }", i, tn, typeRefFragment, typeRefFragment)
	}
	b.WriteString(" }")
	data, err := s.graphql(ctx, b.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("GraphQL introspection failed: %w", err)
	}
	root, _ := data.(map[string]interface{})
	out := map[string][]gqlField{}
	for i, tn := range typeNames {
		t, _ := root[fmt.Sprintf("t%d", i)].(map[string]interface{})
		if t == nil {
			continue
		}
		var fields []gqlField
		for _, key := range []string{"fields", "inputFields"} {
			list, _ := t[key].([]interface{})
			for _, f := range list {
				fm, _ := f.(map[string]interface{})
				fields = append(fields, parseField(fm))
			}
		}
		out[tn] = fields
	}
	return out, nil
}

func parseField(fm map[string]interface{}) gqlField {
	f := gqlField{name: stringValue(fm["name"])}
	f.deprecated, _ = fm["isDeprecated"].(bool)
	t, _ := fm["type"].(map[string]interface{})
	for t != nil {
		kind := stringValue(t["kind"])
		if kind == "LIST" {
			f.isList = true
		}
		if kind != "LIST" && kind != "NON_NULL" {
			f.kind = kind
			f.typeName = stringValue(t["name"])
			break
		}
		t, _ = t["ofType"].(map[string]interface{})
	}
	return f
}

type datasetField struct {
	gqlField
	args map[string]bool
}

func (s *CloudflareSource) datasetField(ctx context.Context, scopeType, dataset string) (*datasetField, error) {
	query := fmt.Sprintf(`query { __type(name: %q) { fields { name args { name } type { %s } } } }`, scopeType, typeRefFragment)
	data, err := s.graphql(ctx, query, nil)
	if err != nil {
		return nil, fmt.Errorf("GraphQL introspection failed: %w", err)
	}
	t, _ := lookup(data, "__type.fields")
	list, _ := t.([]interface{})
	for _, f := range list {
		fm, _ := f.(map[string]interface{})
		if stringValue(fm["name"]) != dataset {
			continue
		}
		df := &datasetField{gqlField: parseField(fm), args: map[string]bool{}}
		args, _ := fm["args"].([]interface{})
		for _, a := range args {
			am, _ := a.(map[string]interface{})
			df.args[stringValue(am["name"])] = true
		}
		return df, nil
	}
	return nil, nil
}

func (s *CloudflareSource) planDataset(ctx context.Context, dataset string, p datasetParams) (*datasetPlan, error) {
	plan := &datasetPlan{dataset: dataset, grouped: strings.HasSuffix(dataset, "Groups"), lookback: defaultLookback}

	scopes := []string{"zone", "account"}
	if p.Scope != "" {
		scopes = []string{p.Scope}
	}
	var df *datasetField
	for _, scope := range scopes {
		found, err := s.datasetField(ctx, scope, dataset)
		if err != nil {
			return nil, err
		}
		if found != nil {
			df, plan.scope = found, scope
			break
		}
	}
	if df == nil {
		return nil, fmt.Errorf("GraphQL dataset %q not found under %s scope", dataset, strings.Join(scopes, "/"))
	}
	if !df.isList || !df.args["filter"] || dataset == "zones" {
		return nil, fmt.Errorf("%q is a field of the %s scope, not an analytics dataset; use a custom graphql?query=... table instead", dataset, plan.scope)
	}
	plan.hasLimit, plan.hasOrderBy = df.args["limit"], df.args["orderBy"]

	types, err := s.introspectFields(ctx, []string{df.typeName, df.typeName + "Dimensions", filterTypeName(df.typeName)})
	if err != nil {
		return nil, err
	}
	top := types[df.typeName]
	if len(top) == 0 {
		return nil, fmt.Errorf("GraphQL dataset %q has no selectable fields", dataset)
	}
	plan.grouped = hasField(top, "dimensions")

	var subTypes []string
	for _, f := range top {
		if f.kind == "OBJECT" && !f.isList {
			subTypes = append(subTypes, f.typeName)
		}
	}
	if len(subTypes) > 0 {
		more, err := s.introspectFields(ctx, subTypes)
		if err != nil {
			return nil, err
		}
		for k, v := range more {
			types[k] = v
		}
	}

	settings, err := s.datasetSettings(ctx, plan.scope, dataset)
	if err != nil {
		return nil, err
	}
	if settings != nil && !settings.Enabled {
		return nil, fmt.Errorf("GraphQL dataset %q is not enabled for this %s (check your plan/entitlements)", dataset, plan.scope)
	}

	filterFields := map[string]string{}
	for _, f := range types[filterTypeName(df.typeName)] {
		filterFields[f.name] = f.typeName
	}
	if err := plan.chooseTimeField(top, types, filterFields); err != nil {
		return nil, err
	}

	available := map[string]bool{}
	maxFields := 0
	plan.limit = defaultGraphQLLimit
	if settings != nil {
		for _, f := range settings.AvailableFields {
			available[f] = true
		}
		maxFields = settings.MaxNumberOfFields
		if settings.MaxPageSize > 0 {
			plan.limit = settings.MaxPageSize
		}
		plan.window = time.Duration(settings.MaxDuration) * time.Second
		plan.notOlder = time.Duration(settings.NotOlderThan) * time.Second
	}
	if p.Limit > 0 {
		plan.limit = min(p.Limit, plan.limit)
	}
	if p.Window != "" {
		w, err := time.ParseDuration(p.Window)
		if err != nil || w <= 0 {
			return nil, fmt.Errorf("window must be a positive Go duration such as 1h")
		}
		if plan.window == 0 || w < plan.window {
			plan.window = w
		}
	} else if !plan.grouped && (plan.window == 0 || plan.window > time.Hour) {
		plan.window = time.Hour
	} else if plan.grouped && plan.window == 0 {
		plan.window = 24 * time.Hour
	}
	if plan.timeType == "Date" && plan.window < 24*time.Hour {
		plan.window = 24 * time.Hour
	}
	if p.Lookback != "" {
		lb, err := time.ParseDuration(p.Lookback)
		if err != nil || lb <= 0 {
			return nil, fmt.Errorf("lookback must be a positive Go duration such as 72h")
		}
		plan.lookback = lb
	} else if plan.timeType == "Date" {
		plan.lookback = 7 * 24 * time.Hour
	}

	if p.Filter != "" {
		if err := json.Unmarshal([]byte(p.Filter), &plan.filter); err != nil {
			return nil, fmt.Errorf("filter must be a JSON object of GraphQL filter fields: %w", err)
		}
	}

	if plan.grouped {
		return plan, plan.buildGroupedSelection(p, types, df.typeName, available, maxFields)
	}
	return plan, plan.buildRawSelection(p, top, types, available, maxFields)
}

func filterTypeName(datasetType string) string {
	return datasetType + "Filter_InputObject"
}

func (plan *datasetPlan) chooseTimeField(top []gqlField, types map[string][]gqlField, filterFields map[string]string) error {
	candidates := map[string]string{}
	if plan.grouped {
		for _, f := range top {
			if f.name == "dimensions" {
				for _, d := range types[f.typeName] {
					candidates[d.name] = d.typeName
				}
			}
		}
	} else {
		for _, f := range top {
			candidates[f.name] = f.typeName
		}
	}

	order := timeFieldPreference
	if plan.grouped {
		switch {
		case strings.HasSuffix(plan.dataset, "1mGroups"):
			order = append([]string{"datetimeMinute"}, order...)
		case strings.HasSuffix(plan.dataset, "1hGroups"):
			order = append([]string{"datetimeHour"}, order...)
		case strings.HasSuffix(plan.dataset, "1dGroups"):
			order = append([]string{"date"}, order...)
		default:
			order = append([]string{"datetimeHour", "date", "datetimeMinute"}, order...)
		}
	}
	var fallback []string
	for name, typ := range candidates {
		if typ == "Time" || typ == "Date" {
			fallback = append(fallback, name)
		}
	}
	sort.Slice(fallback, func(i, j int) bool {
		si, sj := strings.HasPrefix(fallback[i], "start"), strings.HasPrefix(fallback[j], "start")
		if si != sj {
			return si
		}
		return fallback[i] < fallback[j]
	})
	for _, name := range append(order, fallback...) {
		typ, ok := candidates[name]
		if !ok {
			continue
		}
		if _, ok := filterFields[name+"_geq"]; !ok {
			continue
		}
		plan.timeField, plan.timeType = name, typ
		plan.timeColumn = name
		return nil
	}
	return fmt.Errorf("GraphQL dataset %q has no filterable time field; use a custom graphql?query=... table instead", plan.dataset)
}

func scalar(f gqlField) bool {
	return (f.kind == "SCALAR" || f.kind == "ENUM") && !f.deprecated
}

// fieldBudget is how many selections fit: Cloudflare counts filter fields against maxNumberOfFields.
func (plan *datasetPlan) fieldBudget(maxFields int) int {
	if maxFields <= 0 {
		return 0
	}
	return max(1, maxFields-2-countFilterLeaves(plan.filter))
}

func countFilterLeaves(v interface{}) int {
	switch x := v.(type) {
	case map[string]interface{}:
		n := 0
		for _, child := range x {
			if _, nested := child.(map[string]interface{}); nested {
				n += countFilterLeaves(child)
			} else if list, ok := child.([]interface{}); ok && len(list) > 0 {
				if _, objs := list[0].(map[string]interface{}); objs {
					for _, e := range list {
						n += countFilterLeaves(e)
					}
					continue
				}
				n++
			} else {
				n++
			}
		}
		return n
	}
	return 0
}

func (plan *datasetPlan) buildGroupedSelection(p datasetParams, types map[string][]gqlField, datasetType string, available map[string]bool, maxFields int) error {
	byName := map[string]gqlField{}
	for _, f := range types[datasetType] {
		byName[f.name] = f
	}
	dimType := byName["dimensions"].typeName
	dimFields := map[string]bool{}
	for _, f := range types[dimType] {
		if scalar(f) {
			dimFields[f.name] = true
		}
	}

	dims := []string{plan.timeField}
	for _, d := range p.Dimensions {
		if !dimFields[d] {
			return fmt.Errorf("dataset %s has no dimension %q", plan.dataset, d)
		}
		if d != plan.timeField {
			dims = append(dims, d)
		}
	}
	plan.dimensions = dims

	ok := func(name string) bool { return len(available) == 0 || available[name] }
	var metrics []string
	if len(p.Metrics) > 0 {
		for _, m := range p.Metrics {
			if m == "count" {
				if _, has := byName["count"]; !has {
					return fmt.Errorf("dataset %s has no count metric", plan.dataset)
				}
				metrics = append(metrics, "count")
				continue
			}
			group, field, found := strings.Cut(m, ".")
			gf, has := byName[group]
			if !found || !has {
				return fmt.Errorf("metric %q must be count or <group>.<field> (groups: %s)", m, strings.Join(presentGroups(byName), ", "))
			}
			if field == "*" {
				for _, f := range types[gf.typeName] {
					if scalar(f) && !f.isList && ok(group+"_"+f.name) {
						metrics = append(metrics, group+"."+f.name)
					}
				}
				continue
			}
			if !hasField(types[gf.typeName], field) {
				return fmt.Errorf("dataset %s has no metric %q", plan.dataset, m)
			}
			metrics = append(metrics, m)
		}
	} else {
		if _, has := byName["count"]; has {
			metrics = append(metrics, "count")
		}
		addGroups := func(groups ...string) {
			for _, group := range groups {
				gf, has := byName[group]
				if !has {
					continue
				}
				for _, f := range types[gf.typeName] {
					if scalar(f) && !f.isList && ok(group+"_"+f.name) {
						metrics = append(metrics, group+"."+f.name)
					}
				}
			}
		}
		addGroups("sum", "avg", "uniq")
		if len(metrics) == 0 {
			// Gauge-style datasets (storage sizes, queue depths) only expose max/min.
			addGroups("max", "min")
		}
	}
	if budget := plan.fieldBudget(maxFields); budget > 0 && len(dims)+len(metrics) > budget {
		if len(p.Metrics) > 0 {
			return fmt.Errorf("dataset %s allows at most %d selected fields per query (filters count too); %d requested", plan.dataset, budget, len(dims)+len(metrics))
		}
		config.Debug("[CLOUDFLARE] %s: trimming default metrics to %d fields", plan.dataset, budget)
		metrics = metrics[:max(0, budget-len(dims))]
	}
	if len(metrics) == 0 {
		return fmt.Errorf("dataset %s: no metrics selected; pass metrics=count,sum.<field>", plan.dataset)
	}

	var b strings.Builder
	b.WriteString("dimensions { " + strings.Join(dims, " ") + " }")
	grouped := map[string][]string{}
	for _, m := range metrics {
		if m == "count" {
			b.WriteString(" count")
			continue
		}
		group, field, _ := strings.Cut(m, ".")
		grouped[group] = append(grouped[group], field)
	}
	for _, group := range metricGroups {
		if fields := grouped[group]; len(fields) > 0 {
			b.WriteString(" " + group + " { " + strings.Join(fields, " ") + " }")
		}
	}
	plan.selection = b.String()
	plan.liftedGroup = "dimensions"
	plan.orderBy = plan.timeField + "_ASC"
	return nil
}

func presentGroups(byName map[string]gqlField) []string {
	var out []string
	for _, g := range metricGroups {
		if _, ok := byName[g]; ok {
			out = append(out, g)
		}
	}
	return out
}

func hasField(fields []gqlField, name string) bool {
	for _, f := range fields {
		if f.name == name {
			return true
		}
	}
	return false
}

func (plan *datasetPlan) buildRawSelection(p datasetParams, top []gqlField, types map[string][]gqlField, available map[string]bool, maxFields int) error {
	byName := map[string]gqlField{}
	for _, f := range top {
		byName[f.name] = f
	}
	var fields []string
	if len(p.Fields) > 0 {
		for _, f := range p.Fields {
			if _, ok := byName[f]; !ok {
				return fmt.Errorf("dataset %s has no field %q", plan.dataset, f)
			}
			fields = append(fields, f)
		}
	} else {
		names := make([]string, 0, len(byName))
		for name, f := range byName {
			if scalar(f) && (len(available) == 0 || available[name]) {
				names = append(names, name)
			}
		}
		sort.Strings(names)
		fields = names
	}
	if !contains(fields, plan.timeField) {
		fields = append([]string{plan.timeField}, fields...)
	} else if len(p.Fields) == 0 {
		fields = append([]string{plan.timeField}, removeString(fields, plan.timeField)...)
	}
	if budget := plan.fieldBudget(maxFields); budget > 0 && len(fields) > budget {
		if len(p.Fields) > 0 {
			return fmt.Errorf("dataset %s allows at most %d selected fields per query (filters count too); %d requested", plan.dataset, budget, len(fields))
		}
		config.Debug("[CLOUDFLARE] %s: trimming default fields to %d", plan.dataset, budget)
		fields = fields[:budget]
	}

	var b strings.Builder
	for i, name := range fields {
		f := byName[name]
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(name)
		if f.kind == "OBJECT" {
			var sub []string
			for _, sf := range types[f.typeName] {
				if scalar(sf) {
					sub = append(sub, sf.name)
				}
			}
			if len(sub) == 0 {
				return fmt.Errorf("field %q of dataset %s has no scalar subfields", name, plan.dataset)
			}
			b.WriteString(" { " + strings.Join(sub, " ") + " }")
		}
	}
	plan.selection = b.String()
	plan.orderBy = plan.timeField + "_ASC"
	return nil
}

func removeString(list []string, v string) []string {
	out := make([]string, 0, len(list))
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func (s *CloudflareSource) datasetSettings(ctx context.Context, scope, dataset string) (*datasetSettings, error) {
	var targets []scopeTarget
	var err error
	if scope == "zone" {
		targets, err = s.zoneTargets(ctx)
	} else {
		targets, err = s.accountTargets(ctx)
	}
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no %ss are accessible with this token", scope)
	}
	scopeField, tagField, tag := "zones", "zoneTag", targets[0].zoneTag
	if scope == "account" {
		scopeField, tagField, tag = "accounts", "accountTag", targets[0].accountTag
	}
	query := fmt.Sprintf(`query { viewer { %s(filter: {%s: %q}) { settings { %s { enabled maxDuration maxNumberOfFields maxPageSize notOlderThan availableFields } } } } }`,
		scopeField, tagField, tag, dataset)
	data, err := s.graphql(ctx, query, nil)
	if err != nil {
		config.Debug("[CLOUDFLARE] settings for %s unavailable: %v", dataset, err)
		return nil, nil
	}
	list, _ := lookup(data, "viewer."+scopeField)
	scopes, _ := list.([]interface{})
	if len(scopes) == 0 {
		return nil, nil
	}
	raw, ok := lookup(scopes[0], "settings."+dataset)
	if !ok || raw == nil {
		return nil, nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var st datasetSettings
	if err := json.Unmarshal(encoded, &st); err != nil {
		return nil, fmt.Errorf("failed to decode %s settings: %w", dataset, err)
	}
	return &st, nil
}

func (s *CloudflareSource) readDataset(ctx context.Context, plan *datasetPlan, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var targets []scopeTarget
	var err error
	if plan.scope == "zone" {
		targets, err = s.zoneTargets(ctx)
	} else {
		targets, err = s.accountTargets(ctx)
	}
	if err != nil {
		return err
	}
	start, end := resolveInterval(opts, plan.lookback)
	if plan.notOlder > 0 {
		oldest := time.Now().UTC().Add(-plan.notOlder).Add(time.Minute).Truncate(time.Minute)
		if start.Before(oldest) {
			// The destination deletes from the requested start, so silently skipping older data would erase stored history.
			if opts.IntervalStart != nil {
				return fmt.Errorf("dataset %s only keeps %s of data: interval start %s is before the oldest available %s", plan.dataset, plan.notOlder, start.Format(time.RFC3339), oldest.Format(time.RFC3339))
			}
			start = oldest
		}
	}
	minSpan := time.Second
	if plan.timeType == "Date" {
		minSpan = 24 * time.Hour
		start = start.Truncate(minSpan)
	}
	if !end.After(start) {
		return nil
	}

	for _, target := range targets {
		fetch := func(w timeWindow) ([]map[string]interface{}, bool, error) {
			query := plan.query(target, w)
			config.Debug("[CLOUDFLARE] GraphQL: %s", query)
			data, err := s.graphql(ctx, query, nil)
			if err != nil {
				return nil, false, err
			}
			rows, maxList := extractGraphQLRows(data, target)
			plan.liftDimensions(rows)
			return rows, plan.hasLimit && maxList >= plan.limit, nil
		}
		emit := func(rows []map[string]interface{}) error { return emitRecords(ctx, rows, opts, results) }
		if err := walkAdaptive(ctx, plan.dataset, start, end, plan.window, minSpan, plan.limit, fetch, emit); err != nil {
			return err
		}
	}
	return nil
}

// walkAdaptive pages through [start, end] in time windows, halving a window that fills the
// result limit and growing it again while results stay sparse.
func walkAdaptive(ctx context.Context, label string, start, end time.Time, maxSpan, minSpan time.Duration, limit int,
	fetch func(timeWindow) ([]map[string]interface{}, bool, error), emit func([]map[string]interface{}) error,
) error {
	if maxSpan <= 0 {
		maxSpan = end.Sub(start)
	}
	span := maxSpan
	for cur := start; cur.Before(end); {
		if err := ctx.Err(); err != nil {
			return err
		}
		wEnd := cur.Add(span)
		if !wEnd.Before(end) {
			wEnd = end
		}
		w := timeWindow{start: cur, end: wEnd, last: !wEnd.Before(end)}
		rows, full, err := fetch(w)
		if err != nil {
			return err
		}
		if full && wEnd.Sub(cur) > minSpan {
			span = max(minSpan, (wEnd.Sub(cur) / 2).Truncate(minSpan))
			config.Debug("[CLOUDFLARE] %s: window %s-%s hit limit %d; shrinking to %s", label, cur.Format(time.RFC3339), wEnd.Format(time.RFC3339), limit, span)
			continue
		}
		if full {
			// Emitting a capped page would let delete+insert replace complete stored rows with a partial window.
			return fmt.Errorf("%s: %s to %s returns at least %d rows even at the smallest window (%s); raise limit or narrow the query with filter", label, cur.Format(time.RFC3339), wEnd.Format(time.RFC3339), limit, minSpan)
		}
		if err := emit(rows); err != nil {
			return err
		}
		if !full && len(rows) < limit/4 && span < maxSpan {
			span = min(maxSpan, span*2)
		}
		cur = wEnd
	}
	return nil
}

func (plan *datasetPlan) liftDimensions(rows []map[string]interface{}) {
	if plan.liftedGroup == "" {
		return
	}
	prefix := plan.liftedGroup + "_"
	for _, row := range rows {
		for k, v := range row {
			if strings.HasPrefix(k, prefix) {
				delete(row, k)
				row[strings.TrimPrefix(k, prefix)] = v
			}
		}
	}
}

func (plan *datasetPlan) query(target scopeTarget, w timeWindow) string {
	filter := map[string]interface{}{}
	for k, v := range plan.filter {
		filter[k] = v
	}
	if plan.timeType == "Date" {
		endDate := w.end
		if !w.last {
			endDate = endDate.Add(-24 * time.Hour)
		}
		filter[plan.timeField+"_geq"] = w.start.Format("2006-01-02")
		filter[plan.timeField+"_leq"] = endDate.Format("2006-01-02")
	} else {
		filter[plan.timeField+"_geq"] = w.start.Format(time.RFC3339)
		if w.last {
			filter[plan.timeField+"_leq"] = w.end.Format(time.RFC3339)
		} else {
			filter[plan.timeField+"_lt"] = w.end.Format(time.RFC3339)
		}
	}

	var args []string
	if plan.hasLimit {
		args = append(args, "limit: "+strconv.Itoa(plan.limit))
	}
	args = append(args, "filter: "+graphqlLiteral(filter))
	if plan.hasOrderBy && plan.orderBy != "" {
		args = append(args, "orderBy: ["+plan.orderBy+"]")
	}
	scopeField, tagField, tag := "zones", "zoneTag", target.zoneTag
	if plan.scope == "account" {
		scopeField, tagField, tag = "accounts", "accountTag", target.accountTag
	}
	return fmt.Sprintf("query { viewer { %s(filter: {%s: %q}) { %s(%s) { %s } } } }",
		scopeField, tagField, tag, plan.dataset, strings.Join(args, ", "), plan.selection)
}

// graphqlLiteral renders a JSON-like value as a GraphQL input literal (unquoted keys).
func graphqlLiteral(v interface{}) string {
	switch x := v.(type) {
	case map[string]interface{}:
		keys := sortedKeys(x)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+": "+graphqlLiteral(x[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []interface{}:
		parts := make([]string, 0, len(x))
		for _, e := range x {
			parts = append(parts, graphqlLiteral(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case string:
		return strconv.Quote(x)
	case nil:
		return "null"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	default:
		return fmt.Sprint(x)
	}
}
