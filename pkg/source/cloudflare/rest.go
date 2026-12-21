package cloudflare

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"golang.org/x/sync/errgroup"
)

var placeholderRe = regexp.MustCompile(`\{([^}]+)\}`)

// genericParamNames are path params whose bare name would collide with item fields.
var genericParamNames = map[string]bool{
	"id": true, "identifier": true, "name": true, "uuid": true, "tag": true, "key": true, "hash": true,
}

type restTable struct {
	src        *CloudflareSource
	ep         *endpoint
	pathValues map[string][]string
	query      url.Values
	dynamic    bool
	// queryScopes maps scope query params (e.g. ?zone_id=) that are fanned out like path params.
	queryScopes map[string]string
}

var scopeQueryParams = map[string]string{
	"zone_id": "zone_id", "zone_tag": "zone_id", "account_id": "account_id", "account_tag": "account_id",
}

func (s *CloudflareSource) catalogTable(name string) (*tableDef, error) {
	c, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	base, rawQuery, _ := strings.Cut(name, "?")
	ep, ok := c.byName[base]
	if !ok {
		return nil, fmt.Errorf("unsupported Cloudflare table %q: use one of the %d catalog tables (see docs), api:<path> for any REST GET endpoint, graphql:<dataset> or graphql?query=<query>", base, len(c.names))
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid query parameters in table %q: %w", name, err)
	}

	t := &restTable{src: s, ep: ep, pathValues: map[string][]string{}, query: url.Values{}}
	for key, vals := range values {
		switch {
		case ep.hasParam(key):
			t.pathValues[key] = splitList(vals)
		case ep.acceptsQuery(key):
			t.query[key] = vals
		default:
			return nil, fmt.Errorf("table %s does not accept parameter %q (path params: %s; query params: %s)", base, key, strings.Join(paramNames(ep), ", "), strings.Join(ep.Query, ", "))
		}
	}
	for _, req := range ep.Required {
		if _, ok := t.query[req]; ok {
			continue
		}
		if scope, ok := scopeQueryParams[req]; ok && !ep.hasParam(scope) {
			t.addQueryScope(req, scope)
			continue
		}
		return nil, fmt.Errorf("table %s requires query parameter %q, e.g. %s?%s=<value>", base, req, base, req)
	}
	for _, p := range ep.Params {
		if p.Name == "account_id" || p.Name == "zone_id" || p.Parent != "" || len(p.Enum) > 0 {
			continue
		}
		if len(t.pathValues[p.Name]) == 0 {
			return nil, fmt.Errorf("table %s requires path parameter %q, e.g. %s?%s=<value>", base, p.Name, base, p.Name)
		}
	}
	return t.definition(), nil
}

func (s *CloudflareSource) rawAPITable(name string) (*tableDef, error) {
	raw := strings.TrimPrefix(name, apiTablePrefix)
	pathPart, rawQuery, _ := strings.Cut(raw, "?")
	pathPart = "/" + strings.Trim(strings.TrimPrefix(pathPart, "/client/v4"), "/")
	if pathPart == "/" || strings.Contains(pathPart, "..") || strings.Contains(pathPart, "://") {
		return nil, fmt.Errorf("invalid Cloudflare API table %q: expected api:/<path>, e.g. api:/zones/{zone_id}/dns_records", name)
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("invalid query parameters in table %q: %w", name, err)
	}

	c, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	ep, known := c.byPath[pathPart]
	if !known {
		ep = &endpoint{Name: name, Path: pathPart, Format: formatJSON, ResultPath: "result"}
		for _, m := range placeholderRe.FindAllStringSubmatch(pathPart, -1) {
			ep.Params = append(ep.Params, pathParam{Name: m[1]})
		}
	}
	t := &restTable{src: s, ep: ep, pathValues: map[string][]string{}, query: url.Values{}, dynamic: !known}
	for key, vals := range values {
		if ep.hasParam(key) {
			t.pathValues[key] = splitList(vals)
		} else {
			t.query[key] = vals
		}
	}
	for _, p := range ep.Params {
		if p.Name == "account_id" || p.Name == "zone_id" || p.Parent != "" || len(p.Enum) > 0 {
			continue
		}
		if len(t.pathValues[p.Name]) == 0 {
			return nil, fmt.Errorf("API table %s needs a value for {%s}: append ?%s=<value>", name, p.Name, p.Name)
		}
	}
	def := t.definition()
	if !known {
		def.primaryKeys = nil
		def.strategy = config.StrategyReplace
		def.ignoresInterval = true
	}
	return def, nil
}

// addQueryScope fans a required scope query param out over every zone/account.
func (t *restTable) addQueryScope(queryName, scope string) {
	clone := *t.ep
	clone.Params = append([]pathParam{{Name: scope}}, t.ep.Params...)
	t.ep = &clone
	if t.queryScopes == nil {
		t.queryScopes = map[string]string{}
	}
	t.queryScopes[queryName] = scope
}

func paramNames(ep *endpoint) []string {
	names := make([]string, 0, len(ep.Params))
	for _, p := range ep.Params {
		names = append(names, p.Name)
	}
	return names
}

// paramColumn names the column a path param value lands in on each row.
func paramColumn(path, name string) string {
	if !genericParamNames[name] {
		return name
	}
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if seg == "{"+name+"}" && i > 0 && !strings.Contains(segs[i-1], "{") {
			return snakeCase(segs[i-1]) + "_" + name
		}
	}
	return "path_" + name
}

func snakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r + ('a' - 'A'))
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func (t *restTable) definition() *tableDef {
	ep := t.ep
	var pk []string
	for _, p := range ep.Params {
		pk = append(pk, paramColumn(ep.Path, p.Name))
	}
	switch {
	case ep.List && len(ep.PrimaryKey) > 0:
		pk = append(pk, ep.PrimaryKey...)
	case ep.List:
		pk = nil
	}

	def := &tableDef{primaryKeys: pk, read: t.read}
	incremental := ep.Time != nil && (ep.Time.Required || !isCreationFilter(ep.Time.Start))
	switch {
	case incremental && len(pk) > 0:
		// Event-style rows with a stable id: re-reading an overlapping window is idempotent.
		def.strategy = config.StrategyMerge
		def.incrementalKey = ep.IncrementalKey
	case incremental && ep.IncrementalKey != "":
		def.strategy = config.StrategyDeleteInsert
		def.incrementalKey = ep.IncrementalKey
	case incremental:
		// Window reports without a row key: each run lands the requested window as a snapshot.
		def.strategy = config.StrategyReplace
	default:
		def.strategy = config.StrategyReplace
		def.ignoresInterval = true
	}
	return def
}

// isCreationFilter reports whether a time filter selects by creation time, which misses later
// edits; such tables are fully re-read instead of filtered by the run interval.
func isCreationFilter(param string) bool {
	p := strings.ToLower(param)
	return strings.Contains(p, "created") || strings.Contains(p, "published")
}

func (t *restTable) read(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[CLOUDFLARE] reading %s (%s)", t.ep.Name, t.ep.Path)
	units, err := t.src.expandUnits(ctx, t.ep, t.pathValues)
	if err != nil {
		return err
	}
	config.Debug("[CLOUDFLARE] %s fans out over %d request unit(s)", t.ep.Name, len(units))
	if len(units) == 0 {
		return nil
	}
	fanout := len(units) > 1 || hasParentParam(t.ep)
	speculative := len(derivedParams(t.ep, t.pathValues)) > 0 && len(units) > 1

	var mu sync.Mutex
	var firstSkipped error
	skipped := 0
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(t.src.creds.concurrency)
	for _, unit := range units {
		g.Go(func() error {
			err := t.readUnit(gctx, unit, opts, results)
			switch {
			case err == nil:
				return nil
			case speculative && isClientError(err):
				// Enum values are schema guesses and some parents are off-limits; fail only if every unit does.
				config.Debug("[CLOUDFLARE] %s: skipping %v: %v", t.ep.Name, unit, err)
				mu.Lock()
				skipped++
				if firstSkipped == nil {
					firstSkipped = err
				}
				mu.Unlock()
				return nil
			case fanout && isNotFound(err):
				config.Debug("[CLOUDFLARE] %s: skipping %v (404)", t.ep.Name, unit)
				return nil
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if skipped == len(units) && firstSkipped != nil {
		return firstSkipped
	}
	return nil
}

// derivedParams lists params expanded from parent lists or schema enums rather than user input.
func derivedParams(ep *endpoint, explicit map[string][]string) map[string]bool {
	out := map[string]bool{}
	for _, p := range ep.Params {
		if len(explicit[p.Name]) == 0 && (p.Parent != "" || len(p.Enum) > 0) {
			out[p.Name] = true
		}
	}
	return out
}

func isClientError(err error) bool {
	var ae *apiError
	if !asAPIError(err, &ae) {
		return false
	}
	switch ae.status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func hasParentParam(ep *endpoint) bool {
	for _, p := range ep.Params {
		if p.Parent != "" || len(p.Enum) > 0 {
			return true
		}
	}
	return false
}

func (t *restTable) readUnit(ctx context.Context, unit map[string]string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	path := fillPath(t.ep.Path, unit)
	enrich := func(items []map[string]interface{}) {
		for _, item := range items {
			for _, p := range t.ep.Params {
				col := paramColumn(t.ep.Path, p.Name)
				if _, exists := item[col]; !exists {
					item[col] = unit[p.Name]
				}
			}
		}
	}
	emit := func(items []map[string]interface{}) error {
		enrich(items)
		return emitRecords(ctx, items, opts, results)
	}

	if t.ep.Path == logpullPath {
		return t.src.readLogpull(ctx, path, t.query, opts, emit)
	}

	baseQuery := t.query
	if len(t.queryScopes) > 0 {
		baseQuery = cloneValues(t.query)
		for q, scope := range t.queryScopes {
			baseQuery.Set(q, unit[scope])
		}
	}
	windows := [][2]string{{"", ""}}
	if t.ep.Time != nil && !t.definitionIgnoresInterval() {
		windows = timeWindows(t.ep.Time, opts, baseQuery)
	}
	for _, w := range windows {
		query := cloneValues(baseQuery)
		if w[0] != "" {
			query.Set(t.ep.Time.Start, w[0])
		}
		if w[1] != "" && t.ep.Time.End != "" {
			query.Set(t.ep.Time.End, w[1])
		}
		if err := t.src.fetchPages(ctx, t.ep, path, query, t.dynamic, emit); err != nil {
			return err
		}
	}
	return nil
}

func (t *restTable) definitionIgnoresInterval() bool {
	return t.ep.Time != nil && !t.ep.Time.Required && isCreationFilter(t.ep.Time.Start)
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vals := range v {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

func fillPath(template string, unit map[string]string) string {
	return placeholderRe.ReplaceAllStringFunc(template, func(m string) string {
		return url.PathEscape(unit[m[1:len(m)-1]])
	})
}

// timeWindows maps the run interval onto the endpoint's server-side time filter.
func timeWindows(tf *timeFilter, opts source.ReadOptions, query url.Values) [][2]string {
	if query.Get(tf.Start) != "" || (tf.End != "" && query.Get(tf.End) != "") {
		return [][2]string{{"", ""}}
	}
	start, end := opts.IntervalStart, opts.IntervalEnd
	if start == nil && end == nil && !tf.Required {
		return [][2]string{{"", ""}}
	}
	now := time.Now().UTC()
	if end == nil {
		end = &now
	}
	if start == nil {
		s := end.Add(-24 * time.Hour)
		start = &s
	}
	return [][2]string{{formatTime(*start, tf.Format, false, tf.End), formatTime(*end, tf.Format, true, tf.End)}}
}

func formatTime(t time.Time, format string, isEnd bool, endParam string) string {
	t = t.UTC()
	switch format {
	case timeDate:
		if isEnd && (endParam == "before" || endParam == "until") && !t.Equal(t.Truncate(24*time.Hour)) {
			t = t.AddDate(0, 0, 1)
		}
		return t.Format("2006-01-02")
	case timeUnix:
		return fmt.Sprintf("%d", t.Unix())
	case timeUnixMS:
		return fmt.Sprintf("%d", t.UnixMilli())
	default:
		return t.Format(time.RFC3339)
	}
}

// expandUnits resolves every path parameter into the cross product of concrete values.
func (s *CloudflareSource) expandUnits(ctx context.Context, ep *endpoint, explicit map[string][]string) ([]map[string]string, error) {
	derived := derivedParams(ep, explicit)
	units := []map[string]string{{}}
	for _, p := range ep.Params {
		var next []map[string]string
		var firstSkipped error
		for _, unit := range units {
			values, err := s.paramValues(ctx, ep, p, unit, explicit)
			// Nested lists can be off-limits for some parents (e.g. Cloudflare-managed rulesets).
			if err != nil && len(units) > 1 && unitUsesAny(unit, derived) && isClientError(err) {
				config.Debug("[CLOUDFLARE] %s: skipping %v: %v", ep.Name, unit, err)
				if firstSkipped == nil {
					firstSkipped = err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, v := range values {
				u := make(map[string]string, len(unit)+1)
				for k, x := range unit {
					u[k] = x
				}
				u[p.Name] = v
				next = append(next, u)
			}
		}
		units = next
		if len(units) == 0 {
			return nil, firstSkipped
		}
	}
	return units, nil
}

func unitUsesAny(unit map[string]string, names map[string]bool) bool {
	for k := range unit {
		if names[k] {
			return true
		}
	}
	return false
}

func (s *CloudflareSource) paramValues(ctx context.Context, ep *endpoint, p pathParam, unit map[string]string, explicit map[string][]string) ([]string, error) {
	if vals := explicit[p.Name]; len(vals) > 0 {
		return vals, nil
	}
	switch {
	case p.Name == "account_id":
		return s.accountIDs(ctx)
	case p.Name == "zone_id":
		zones, err := s.zoneRefs(ctx)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(zones))
		for _, z := range zones {
			ids = append(ids, z.id)
		}
		return ids, nil
	case p.Parent != "":
		return s.parentValues(ctx, p, unit)
	case len(p.Enum) > 0:
		return p.Enum, nil
	}
	return nil, fmt.Errorf("table %s needs a value for path parameter %q", ep.Name, p.Name)
}

func (s *CloudflareSource) accountIDs(ctx context.Context) ([]string, error) {
	if len(s.creds.accountIDs) > 0 {
		return s.creds.accountIDs, nil
	}
	s.mu.Lock()
	cached := s.accounts
	s.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	items, err := s.listAll(ctx, "/accounts", "/accounts", url.Values{})
	if err != nil {
		return nil, fmt.Errorf("failed to list accounts: %w", err)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		if id := stringValue(item["id"]); id != "" {
			ids = append(ids, id)
		}
	}
	s.mu.Lock()
	s.accounts = ids
	s.mu.Unlock()
	return ids, nil
}

func (s *CloudflareSource) zoneRefs(ctx context.Context) ([]zoneRef, error) {
	s.mu.Lock()
	cached := s.zones
	s.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	var refs []zoneRef
	if len(s.creds.zoneIDs) > 0 {
		for _, id := range s.creds.zoneIDs {
			refs = append(refs, zoneRef{id: id})
		}
	} else {
		filters := []url.Values{{}}
		if len(s.creds.accountIDs) > 0 {
			filters = nil
			for _, a := range s.creds.accountIDs {
				filters = append(filters, url.Values{"account.id": {a}})
			}
		}
		for _, f := range filters {
			items, err := s.listAll(ctx, "/zones", "/zones", f)
			if err != nil {
				return nil, fmt.Errorf("failed to list zones: %w", err)
			}
			for _, item := range items {
				ref := zoneRef{id: stringValue(item["id"])}
				if acct, ok := item["account"].(map[string]interface{}); ok {
					ref.accountID = stringValue(acct["id"])
				}
				if ref.id != "" {
					refs = append(refs, ref)
				}
			}
		}
	}
	if refs == nil {
		refs = []zoneRef{}
	}
	s.mu.Lock()
	s.zones = refs
	s.mu.Unlock()
	return refs, nil
}

func (s *CloudflareSource) parentValues(ctx context.Context, p pathParam, unit map[string]string) ([]string, error) {
	path := fillPath(p.Parent, unit)
	queries, err := s.parentQueries(ctx, p.Parent, unit)
	if err != nil {
		return nil, err
	}
	var items []map[string]interface{}
	for _, q := range queries {
		page, err := s.listAll(ctx, p.Parent, path, q)
		if err != nil {
			if isNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to list %s to resolve {%s}: %w", path, p.Name, err)
		}
		items = append(items, page...)
	}
	field := p.Field
	if field == "" {
		field = "id"
	}
	seen := map[string]bool{}
	var values []string
	for _, item := range items {
		v := stringValue(item[field])
		if v == "" {
			for _, alt := range []string{"id", "name", "tag", "uuid"} {
				if v = stringValue(item[alt]); v != "" {
					break
				}
			}
		}
		if v != "" && !seen[v] {
			seen[v] = true
			values = append(values, v)
		}
	}
	sort.Strings(values)
	return values, nil
}

// parentQueries fans a parent list over zones/accounts when it requires a scope query param.
func (s *CloudflareSource) parentQueries(ctx context.Context, parentPath string, unit map[string]string) ([]url.Values, error) {
	queries := []url.Values{{}}
	c, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	parent := c.byPath[parentPath]
	if parent == nil {
		return queries, nil
	}
	for _, req := range parent.Required {
		scope, ok := scopeQueryParams[req]
		if !ok {
			continue
		}
		values := []string{unit[scope]}
		if values[0] == "" {
			if values, err = s.paramValues(ctx, parent, pathParam{Name: scope}, unit, nil); err != nil {
				return nil, err
			}
		}
		var next []url.Values
		for _, q := range queries {
			for _, v := range values {
				nq := cloneValues(q)
				nq.Set(req, v)
				next = append(next, nq)
			}
		}
		queries = next
	}
	return queries, nil
}

// listAll fetches every item of a list endpoint, caching by resolved path for fan-out reuse.
func (s *CloudflareSource) listAll(ctx context.Context, template, path string, query url.Values) ([]map[string]interface{}, error) {
	key := path + "?" + query.Encode()
	s.mu.Lock()
	if items, ok := s.listCache[key]; ok {
		s.mu.Unlock()
		return items, nil
	}
	s.mu.Unlock()

	c, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	ep := c.byPath[template]
	dynamic := ep == nil
	if dynamic {
		ep = &endpoint{Path: path, Format: formatJSON, ResultPath: "result", List: true}
	}
	var all []map[string]interface{}
	err = s.fetchPages(ctx, ep, path, query, dynamic, func(items []map[string]interface{}) error {
		all = append(all, items...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.listCache[key] = all
	s.mu.Unlock()
	return all, nil
}

func stringValue(v interface{}) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	case float64, int, int64, bool:
		return fmt.Sprint(x)
	}
	return ""
}

type apiError struct {
	method string
	status int
	path   string
	body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s %s: status %d: %s", e.method, e.path, e.status, e.body)
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var ae *apiError
	if asAPIError(err, &ae) {
		return ae.status == http.StatusNotFound
	}
	return false
}
