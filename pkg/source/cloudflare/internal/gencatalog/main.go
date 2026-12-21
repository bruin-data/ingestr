// Command gencatalog builds the Cloudflare REST endpoint catalog from Cloudflare's
// public OpenAPI schema (https://github.com/cloudflare/api-schemas).
//
//	go run ./pkg/source/cloudflare/internal/gencatalog -spec <path-or-url> -out pkg/source/cloudflare/catalog.json
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

const defaultSpecURL = "https://raw.githubusercontent.com/cloudflare/api-schemas/main/openapi.json"

type Paging struct {
	Page       string `json:"page,omitempty"`
	Size       string `json:"size,omitempty"`
	MaxSize    int    `json:"max_size,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Offset     string `json:"offset,omitempty"`
	StartIndex bool   `json:"start_index,omitempty"`
}

type TimeFilter struct {
	Start    string `json:"start,omitempty"`
	End      string `json:"end,omitempty"`
	Format   string `json:"format"`
	Required bool   `json:"required,omitempty"`
}

type Param struct {
	Name   string   `json:"name"`
	Parent string   `json:"parent,omitempty"`
	Field  string   `json:"field,omitempty"`
	Enum   []string `json:"enum,omitempty"`
}

type Endpoint struct {
	Name           string      `json:"name"`
	Path           string      `json:"path"`
	Summary        string      `json:"summary,omitempty"`
	Format         string      `json:"format"`
	ResultPath     string      `json:"result_path,omitempty"`
	List           bool        `json:"list,omitempty"`
	Paging         *Paging     `json:"paging,omitempty"`
	Time           *TimeFilter `json:"time,omitempty"`
	PrimaryKey     []string    `json:"pk,omitempty"`
	IncrementalKey string      `json:"incremental_key,omitempty"`
	Params         []Param     `json:"params,omitempty"`
	Query          []string    `json:"query,omitempty"`
	Required       []string    `json:"required,omitempty"`
	Deprecated     bool        `json:"deprecated,omitempty"`
}

type spec struct {
	root map[string]any
}

func (s *spec) resolve(v any) map[string]any {
	m, _ := v.(map[string]any)
	for depth := 0; m != nil && depth < 32; depth++ {
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		var cur any = s.root
		for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			next, _ := cur.(map[string]any)
			cur = next[part]
		}
		m, _ = cur.(map[string]any)
	}
	return m
}

// properties merges object properties across allOf/anyOf/oneOf compositions.
func (s *spec) properties(v any, depth int) map[string]any {
	out := map[string]any{}
	m := s.resolve(v)
	if m == nil || depth > 8 {
		return out
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		subs, _ := m[key].([]any)
		for _, sub := range subs {
			for k, p := range s.properties(sub, depth+1) {
				out[k] = p
			}
		}
	}
	props, _ := m["properties"].(map[string]any)
	for k, p := range props {
		out[k] = p
	}
	return out
}

// isArray reports whether a schema is (or composes into) an array, returning the item schema.
func (s *spec) isArray(v any, depth int) (bool, any) {
	m := s.resolve(v)
	if m == nil || depth > 8 {
		return false, nil
	}
	if t, _ := m["type"].(string); t == "array" {
		return true, m["items"]
	}
	if types, ok := m["type"].([]any); ok {
		for _, t := range types {
			if t == "array" {
				return true, m["items"]
			}
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		subs, _ := m[key].([]any)
		for _, sub := range subs {
			if ok, items := s.isArray(sub, depth+1); ok {
				return true, items
			}
		}
	}
	return false, nil
}

func main() {
	specPath := flag.String("spec", defaultSpecURL, "path or URL of the Cloudflare OpenAPI schema")
	outPath := flag.String("out", "pkg/source/cloudflare/catalog.json", "output catalog path")
	docsPath := flag.String("docs", "", "optional path for the generated table reference (markdown)")
	flag.Parse()

	raw, err := load(*specPath)
	if err != nil {
		log.Fatalf("load spec: %v", err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		log.Fatalf("decode spec: %v", err)
	}
	s := &spec{root: root}
	endpoints := s.build()

	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, ep := range endpoints {
		line, err := json.Marshal(ep)
		if err != nil {
			log.Fatalf("encode %s: %v", ep.Path, err)
		}
		buf.Write(line)
		if i < len(endpoints)-1 {
			buf.WriteByte(',')
		}
		buf.WriteByte('\n')
	}
	buf.WriteString("]\n")
	if err := os.WriteFile(*outPath, buf.Bytes(), 0o644); err != nil {
		log.Fatalf("write catalog: %v", err)
	}
	log.Printf("wrote %d endpoints to %s", len(endpoints), *outPath)
	if *docsPath != "" {
		if err := os.WriteFile(*docsPath, []byte(renderDocs(endpoints)), 0o644); err != nil {
			log.Fatalf("write docs: %v", err)
		}
	}
}

// renderDocs lists every catalog table grouped by product area.
func renderDocs(endpoints []Endpoint) string {
	groups := map[string][]Endpoint{}
	for _, ep := range endpoints {
		groups[productArea(ep.Path)] = append(groups[productArea(ep.Path)], ep)
	}
	areas := make([]string, 0, len(groups))
	for a := range groups {
		areas = append(areas, a)
	}
	sort.Strings(areas)

	var b strings.Builder
	b.WriteString("# Cloudflare tables\n\n")
	b.WriteString("<!-- Code generated by pkg/source/cloudflare/internal/gencatalog. DO NOT EDIT. -->\n\n")
	fmt.Fprintf(&b, "Every table the [Cloudflare source](/supported-sources/cloudflare.md) exposes out of the box: %d REST GET endpoints from Cloudflare's public OpenAPI schema, grouped by product. ", len(endpoints))
	b.WriteString("`{placeholders}` in a path are filled automatically from the listed parent table; parameters marked *required* must be passed on the table name, e.g. `table?param=value`.\n\n")
	for _, area := range areas {
		fmt.Fprintf(&b, "## %s\n\n| Table | Endpoint | Notes |\n| --- | --- | --- |\n", area)
		for _, ep := range groups[area] {
			var notes []string
			if ep.Summary != "" {
				notes = append(notes, strings.TrimSuffix(ep.Summary, "."))
			}
			for _, p := range ep.Params {
				if p.Name == "account_id" || p.Name == "zone_id" || p.Parent != "" || len(p.Enum) > 0 {
					continue
				}
				notes = append(notes, "required `"+p.Name+"`")
			}
			for _, r := range ep.Required {
				notes = append(notes, "required `"+r+"`")
			}
			if ep.Time != nil {
				lower := strings.ToLower(ep.Time.Start)
				if ep.Time.Required || (!strings.Contains(lower, "created") && !strings.Contains(lower, "published")) {
					notes = append(notes, "interval-filtered")
				}
			}
			if ep.Deprecated {
				notes = append(notes, "deprecated")
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | %s |\n", ep.Name, ep.Path, strings.ReplaceAll(strings.Join(notes, "; "), "|", "\\|"))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func productArea(p string) string {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	scope := "Global"
	switch {
	case len(segs) >= 2 && segs[1] == "{account_id}":
		scope, segs = "Account", segs[2:]
	case len(segs) >= 2 && segs[1] == "{zone_id}":
		scope, segs = "Zone", segs[2:]
	case len(segs) > 0 && (segs[0] == "user" || segs[0] == "organizations" || segs[0] == "tenants"):
		scope, segs = strings.ToUpper(segs[0][:1])+segs[0][1:], segs[1:]
	}
	if len(segs) == 0 || strings.HasPrefix(segs[0], "{") {
		return scope
	}
	return scope + ": " + segs[0]
}

func load(src string) ([]byte, error) {
	if !strings.HasPrefix(src, "http://") && !strings.HasPrefix(src, "https://") {
		return os.ReadFile(src)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", src, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

type rawEndpoint struct {
	path      string
	op        map[string]any
	params    []map[string]any
	itemProps map[string]any
	ep        Endpoint
}

var (
	paramRe     = regexp.MustCompile(`\{([^}]+)\}`)
	nonWordRe   = regexp.MustCompile(`[^a-z0-9]+`)
	camelRe     = regexp.MustCompile(`([a-z0-9])([A-Z])`)
	textFormats = map[string]bool{
		"text/plain": true, "text/html": true, "text/markdown": true, "text/vtt": true,
		"application/javascript": true, "application/x-pem-file": true, "application/xml": true,
		"message/rfc822": true, "text/tab-separated-values": true,
	}
)

func (s *spec) build() []Endpoint {
	paths, _ := s.root["paths"].(map[string]any)
	var raws []*rawEndpoint
	seen := map[string]bool{}
	keys := make([]string, 0, len(paths))
	for p := range paths {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	for _, p := range keys {
		if strings.HasPrefix(p, "/radar") || skipPath(p) {
			continue
		}
		item, _ := paths[p].(map[string]any)
		op, _ := item["get"].(map[string]any)
		if op == nil {
			continue
		}
		var params []map[string]any
		for _, src := range []any{item["parameters"], op["parameters"]} {
			list, _ := src.([]any)
			for _, pv := range list {
				if pm := s.resolve(pv); pm != nil {
					params = append(params, pm)
				}
			}
		}
		for _, concrete := range expandScope(p) {
			if seen[concrete] {
				continue
			}
			seen[concrete] = true
			raws = append(raws, &rawEndpoint{path: concrete, op: op, params: params})
		}
	}

	byPath := map[string]*rawEndpoint{}
	for _, r := range raws {
		s.describe(r)
		byPath[r.path] = r
	}

	// Candidate parent lists keyed by param name, used when the direct path prefix isn't a list.
	globalParents := map[string][]*rawEndpoint{}
	for _, r := range raws {
		segs := strings.Split(r.path, "/")
		for i, seg := range segs {
			m := paramRe.FindStringSubmatch(seg)
			if m == nil || m[0] != seg {
				continue
			}
			parent := byPath[strings.Join(segs[:i], "/")]
			if isListSource(parent) && !containsEndpoint(globalParents[m[1]], parent) {
				globalParents[m[1]] = append(globalParents[m[1]], parent)
			}
		}
	}

	for _, r := range raws {
		s.resolveParams(r, byPath, globalParents)
	}
	assignNames(raws)

	out := make([]Endpoint, 0, len(raws))
	for _, r := range raws {
		out = append(out, r.ep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func expandScope(p string) []string {
	const generic = "/{account_or_zone}/{account_or_zone_id}"
	if !strings.HasPrefix(p, generic) {
		return []string{p}
	}
	rest := strings.TrimPrefix(p, generic)
	return []string{"/accounts/{account_id}" + rest, "/zones/{zone_id}" + rest}
}

func (s *spec) describe(r *rawEndpoint) {
	op := r.op
	ep := Endpoint{Path: r.path, Format: "json"}
	ep.Summary, _ = op["summary"].(string)
	ep.Deprecated, _ = op["deprecated"].(bool)

	queryParams := map[string]map[string]any{}
	for _, p := range r.params {
		name, _ := p["name"].(string)
		if in, _ := p["in"].(string); in == "query" && name != "" {
			if _, dup := queryParams[name]; !dup {
				queryParams[name] = p
				ep.Query = append(ep.Query, name)
			}
		}
	}
	sort.Strings(ep.Query)

	responses, _ := op["responses"].(map[string]any)
	var ok map[string]any
	for _, code := range []string{"200", "201", "202", "203", "206"} {
		if v, found := responses[code]; found {
			ok = s.resolve(v)
			break
		}
	}
	content, _ := ok["content"].(map[string]any)
	var jsonSchema any
	switch {
	case content["application/json"] != nil:
		media, _ := content["application/json"].(map[string]any)
		jsonSchema = media["schema"]
	case content["application/scim+json"] != nil:
		ep.Format = "scim"
		media, _ := content["application/scim+json"].(map[string]any)
		jsonSchema = media["schema"]
	case content["application/x-ndjson"] != nil:
		ep.Format = "ndjson"
	case content["text/csv"] != nil:
		ep.Format = "csv"
	case len(content) == 0:
		ep.Format = "json"
	default:
		ep.Format = "binary"
		for ct := range content {
			if textFormats[ct] {
				ep.Format = "text"
			}
		}
	}

	switch ep.Format {
	case "json":
		ep.ResultPath, ep.List, r.itemProps = s.resultShape(jsonSchema, queryParams)
	case "scim":
		if !endsWithParam(r.path) {
			ep.ResultPath, ep.List = "Resources", true
		}
	case "ndjson", "csv":
		ep.List = true
	}

	ep.Paging = detectPaging(queryParams, s)
	ep.Time = detectTime(queryParams, s)
	for name, p := range queryParams {
		if req, _ := p["required"].(bool); req && !isPagingParam(name) && (ep.Time == nil || (name != ep.Time.Start && name != ep.Time.End)) {
			ep.Required = append(ep.Required, name)
		}
	}
	sort.Strings(ep.Required)
	applyOverrides(&ep)
	r.ep = ep
}

func endsWithParam(p string) bool {
	return strings.HasSuffix(p, "}")
}

var listContainerKeys = []string{"items", "data", "results", "Resources", "records", "entries", "list"}

// resultShape finds where the rows live in a JSON response and whether it is a list.
func (s *spec) resultShape(schema any, query map[string]map[string]any) (string, bool, map[string]any) {
	props := s.properties(schema, 0)
	if result, ok := props["result"]; ok {
		if isArr, items := s.isArray(result, 0); isArr {
			return "result", true, s.properties(items, 0)
		}
		resultProps := s.properties(result, 0)
		if hasPaging(query) {
			if key, items := s.singleArrayProp(resultProps); key != "" {
				return "result." + key, true, s.properties(items, 0)
			}
		}
		return "result", false, resultProps
	}
	if isArr, items := s.isArray(schema, 0); isArr {
		return "", true, s.properties(items, 0)
	}
	for _, key := range listContainerKeys {
		if p, ok := props[key]; ok {
			if isArr, items := s.isArray(p, 0); isArr {
				return key, true, s.properties(items, 0)
			}
			if hasPaging(query) {
				if inner, items := s.singleArrayProp(s.properties(p, 0)); inner != "" {
					return key + "." + inner, true, s.properties(items, 0)
				}
			}
		}
	}
	return "", false, props
}

func (s *spec) singleArrayProp(props map[string]any) (string, any) {
	var found string
	var items any
	for k, p := range props {
		if isArr, it := s.isArray(p, 0); isArr {
			if found != "" {
				return "", nil
			}
			found, items = k, it
		}
	}
	return found, items
}

func hasPaging(query map[string]map[string]any) bool {
	for name := range query {
		if isPagingParam(name) {
			return true
		}
	}
	return false
}

func isPagingParam(name string) bool {
	switch name {
	case "page", "per_page", "cursor", "limit", "offset", "page_token", "page_size", "pageSize",
		"page_no", "startIndex", "count", "continuation_token", "continuationToken":
		return true
	}
	return false
}

func intValue(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return 0
}

func detectPaging(query map[string]map[string]any, s *spec) *Paging {
	p := &Paging{}
	has := func(name string) bool { _, ok := query[name]; return ok }
	for _, name := range []string{"page", "page_no"} {
		if has(name) {
			p.Page = name
			break
		}
	}
	for _, name := range []string{"per_page", "page_size", "pageSize", "limit"} {
		if has(name) {
			p.Size = name
			break
		}
	}
	for _, name := range []string{"cursor", "page_token", "continuation_token", "continuationToken"} {
		if has(name) {
			p.Cursor = name
			break
		}
	}
	if has("offset") {
		p.Offset = "offset"
		if p.Size == "" && has("limit") {
			p.Size = "limit"
		}
	}
	if has("startIndex") {
		p.StartIndex = true
		if has("count") {
			p.Size = "count"
		}
	}
	if p.Size == "" && p.Cursor != "" && has("count") {
		p.Size = "count"
	}
	if p.Size != "" {
		schema := s.resolve(query[p.Size]["schema"])
		p.MaxSize = intValue(schema["maximum"])
	}
	if *p == (Paging{}) {
		return nil
	}
	return p
}

var timePairs = [][2]string{
	{"since", "until"},
	{"since", "before"},
	{"start", "end"},
	{"start_time", "end_time"},
	{"from", "to"},
	{"date_from", "date_to"},
	{"from_date", "to_date"},
	{"start_date", "end_date"},
	{"date_start", "date_end"},
	{"startDate", "endDate"},
	{"created_after", "created_before"},
	{"createdAfter", "createdBefore"},
	{"published_after", "published_before"},
	{"start_at", "end_at"},
	{"modified_after", "modified_before"},
	{"min_updated_at", "max_updated_at"},
	{"seen_after", "seen_before"},
	{"fetched_after", "fetched_before"},
	{"since", ""},
	{"start", ""},
}

func detectTime(query map[string]map[string]any, s *spec) *TimeFilter {
	for _, pair := range timePairs {
		start, ok := query[pair[0]]
		if !ok {
			continue
		}
		var end map[string]any
		if pair[1] != "" {
			if end, ok = query[pair[1]]; !ok {
				continue
			}
		}
		format := timeFormat(s, start)
		if format == "" {
			continue
		}
		tf := &TimeFilter{Start: pair[0], End: pair[1], Format: format}
		if req, _ := start["required"].(bool); req {
			tf.Required = true
		}
		if end != nil {
			if req, _ := end["required"].(bool); req {
				tf.Required = true
			}
		}
		return tf
	}
	return nil
}

var rfc3339Example = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}`)

func timeFormat(s *spec, param map[string]any) string {
	schema := s.resolve(param["schema"])
	variants := []map[string]any{schema}
	for _, key := range []string{"oneOf", "anyOf"} {
		subs, _ := schema[key].([]any)
		for _, sub := range subs {
			if m := s.resolve(sub); m != nil {
				variants = append(variants, m)
			}
		}
	}
	desc := strings.ToLower(fmt.Sprint(param["description"], " ", schema["description"]))
	has := func(match func(map[string]any) bool) bool {
		for _, v := range variants {
			if match(v) {
				return true
			}
		}
		return false
	}
	formatIs := func(f string) func(map[string]any) bool {
		return func(v map[string]any) bool { got, _ := v["format"].(string); return got == f }
	}
	switch {
	case has(formatIs("date-time")):
		return "rfc3339"
	case has(formatIs("date")):
		return "date"
	case has(func(v map[string]any) bool { ex, _ := v["example"].(string); return rfc3339Example.MatchString(ex) }):
		return "rfc3339"
	case has(func(v map[string]any) bool { t, _ := v["type"].(string); return t == "integer" || t == "number" }):
		if strings.Contains(desc, "milli") || strings.Contains(desc, " ms") {
			return "unix_ms"
		}
		if strings.Contains(desc, "unix") || strings.Contains(desc, "epoch") || strings.Contains(desc, "timestamp") {
			return "unix"
		}
		return ""
	case strings.Contains(desc, "rfc3339") || strings.Contains(desc, "rfc 3339") || strings.Contains(desc, "iso 8601") || strings.Contains(desc, "iso8601") || strings.Contains(desc, "datetime") || strings.Contains(desc, "timestamp"):
		return "rfc3339"
	}
	return ""
}

var pkCandidates = []string{"id", "uuid", "tag", "uid", "key", "slug"}

var incrementalCandidates = []string{
	"updated_at", "modified_on", "updated_on", "last_updated", "modified_at", "updatedAt",
	"when", "timestamp", "datetime", "occurred_at", "created_at", "created_on", "created", "createdAt", "sent", "alert_time",
}

func (s *spec) resolveParams(r *rawEndpoint, byPath map[string]*rawEndpoint, globalParents map[string][]*rawEndpoint) {
	segs := strings.Split(r.path, "/")
	pathParamSchemas := map[string]map[string]any{}
	for _, p := range r.params {
		if in, _ := p["in"].(string); in == "path" {
			name, _ := p["name"].(string)
			pathParamSchemas[name] = p
		}
	}
	for i, seg := range segs {
		for _, m := range paramRe.FindAllStringSubmatch(seg, -1) {
			name := m[1]
			param := Param{Name: name}
			switch name {
			case "account_id", "zone_id":
				r.ep.Params = append(r.ep.Params, param)
				continue
			}
			if m[0] == seg {
				prefix := strings.Join(segs[:i], "/")
				parent := byPath[prefix]
				if !isListSource(parent) {
					parent = pluralSibling(byPath, prefix)
				}
				if !isListSource(parent) && !s.hasEnum(pathParamSchemas[name]) {
					parent = closestParent(globalParents[name], r.path, segs[i-1], name)
				}
				if o, ok := lookupParentOverride(r.path, name); ok {
					parent = byPath[o.parent]
					param.Field = o.field
				}
				if parent != nil && parent != r {
					param.Parent = parent.path
					if param.Field == "" {
						param.Field = parentField(name, parent.itemProps)
					}
				}
			}
			if param.Parent == "" {
				param.Enum = s.enumValues(pathParamSchemas[name])
			}
			r.ep.Params = append(r.ep.Params, param)
		}
	}

	if r.ep.List {
		for _, c := range pkCandidates {
			if _, ok := r.itemProps[c]; ok {
				r.ep.PrimaryKey = []string{c}
				break
			}
		}
		if _, ok := r.itemProps["version"]; ok && strings.HasSuffix(r.path, "/versions") && len(r.ep.PrimaryKey) > 0 {
			// Version items repeat their parent's id.
			r.ep.PrimaryKey = append(r.ep.PrimaryKey, "version")
		}
		if r.ep.Time != nil {
			for _, c := range incrementalCandidates {
				if _, ok := r.itemProps[c]; ok {
					r.ep.IncrementalKey = c
					break
				}
			}
		}
	}
	if override, ok := keyOverrides[r.ep.Path]; ok {
		r.ep.PrimaryKey, r.ep.IncrementalKey = override.pk, override.incremental
	}
}

func isListSource(r *rawEndpoint) bool {
	return r != nil && r.ep.List && (r.ep.Format == "json" || r.ep.Format == "scim")
}

// pluralSibling finds /foo/policies for a /foo/policy/{id} route.
func pluralSibling(byPath map[string]*rawEndpoint, prefix string) *rawEndpoint {
	base, last := path.Split(prefix)
	for _, candidate := range []string{last + "s", last + "es", strings.TrimSuffix(last, "y") + "ies"} {
		if r := byPath[base+candidate]; isListSource(r) {
			return r
		}
	}
	return nil
}

func containsEndpoint(list []*rawEndpoint, r *rawEndpoint) bool {
	for _, x := range list {
		if x == r {
			return true
		}
	}
	return false
}

func (s *spec) enumValues(param map[string]any) []string {
	if param == nil {
		return nil
	}
	enum, _ := s.resolve(param["schema"])["enum"].([]any)
	out := make([]string, 0, len(enum))
	for _, e := range enum {
		out = append(out, fmt.Sprint(e))
	}
	return out
}

func (s *spec) hasEnum(param map[string]any) bool { return len(s.enumValues(param)) > 0 }

// closestParent picks the candidate list sharing the longest path prefix with the child;
// it must share at least one segment beyond the account/zone scope.
func closestParent(all []*rawEndpoint, child, resource, param string) *rawEndpoint {
	childSegs := strings.Split(child, "/")
	scope := 1
	if len(childSegs) > 2 && (childSegs[2] == "{account_id}" || childSegs[2] == "{zone_id}") {
		scope = 3
	}
	var candidates, unique []*rawEndpoint
	for _, c := range all {
		base := path.Base(c.path)
		resourceMatch := sameResource(base, resource) && (sameProduct(c.path, child) || topLevel(c.path))
		stemMatch := sameResource(base, paramStem(param)) && sameProduct(c.path, child)
		if !resourceMatch && !stemMatch {
			continue
		}
		candidates = append(candidates, c)
		if paramsSubset(c.path, child) {
			unique = append(unique, c)
		}
	}
	if len(unique) == 1 {
		return unique[0]
	}
	var best *rawEndpoint
	bestShared := scope
	for _, c := range candidates {
		if !paramsSubset(c.path, child) {
			continue
		}
		segs := strings.Split(c.path, "/")
		shared := 0
		for shared < len(segs) && shared < len(childSegs) && segs[shared] == childSegs[shared] {
			shared++
		}
		if shared > bestShared || (shared == bestShared && best != nil && len(c.path) < len(best.path)) {
			best, bestShared = c, shared
		}
	}
	return best
}

// paramStem is the collection a param names (bucket_name -> bucket); generic names have none.
func paramStem(param string) string {
	for _, suffix := range []string{"_identifier", "_id", "_name", "_tag", "_uuid", "_slug"} {
		if stem := strings.TrimSuffix(param, suffix); stem != param {
			return stem
		}
	}
	return ""
}

func topLevel(p string) bool {
	segs := strings.Split(p, "/")
	return len(segs) == 2 || (len(segs) == 4 && strings.HasPrefix(segs[2], "{"))
}

// sameProduct compares the first path segment after the account/zone scope (r2 vs r2-catalog match).
func sameProduct(a, b string) bool {
	product := func(p string) string {
		segs := strings.Split(p, "/")
		i := 1
		if len(segs) > 2 && strings.HasPrefix(segs[2], "{") {
			i = 3
		}
		if i >= len(segs) {
			return ""
		}
		return strings.FieldsFunc(segs[i], func(r rune) bool { return r == '-' || r == '_' })[0]
	}
	pa := product(a)
	return pa != "" && pa == product(b)
}

// sameResource requires the list to name the same collection as the segment before the
// child's parameter (scripts/{script_name}), so a nearby but unrelated list is never used.
func sameResource(list, resource string) bool {
	norm := func(x string) string {
		x = strings.ReplaceAll(strings.ToLower(x), "-", "_")
		switch {
		case strings.HasSuffix(x, "ies"):
			return strings.TrimSuffix(x, "ies") + "y"
		case strings.HasSuffix(x, "ses"), strings.HasSuffix(x, "xes"):
			return strings.TrimSuffix(x, "es")
		}
		return strings.TrimSuffix(x, "s")
	}
	return resource != "" && norm(list) == norm(resource)
}

func paramsSubset(parentPath, childPath string) bool {
	child := map[string]bool{}
	for _, m := range paramRe.FindAllStringSubmatch(childPath, -1) {
		child[m[1]] = true
	}
	for _, m := range paramRe.FindAllStringSubmatch(parentPath, -1) {
		if !child[m[1]] {
			return false
		}
	}
	return true
}

func parentField(param string, props map[string]any) string {
	if _, ok := props[param]; ok {
		return param
	}
	stripped := param
	for _, suffix := range []string{"_identifier", "_id", "_name", "_tag", "_uuid", "_slug"} {
		stripped = strings.TrimSuffix(stripped, suffix)
	}
	for _, c := range []string{"id", "name", "tag", "uuid", "slug", "key"} {
		if strings.HasSuffix(param, "_"+c) || param == c {
			if _, ok := props[c]; ok {
				return c
			}
		}
	}
	if _, ok := props[stripped]; ok && stripped != param {
		return stripped
	}
	if i := strings.LastIndex(param, "_"); i >= 0 {
		if _, ok := props[param[i+1:]]; ok {
			return param[i+1:]
		}
	}
	for _, c := range []string{"id", "name", "tag", "uuid", "slug", "key"} {
		if _, ok := props[c]; ok {
			return c
		}
	}
	return "id"
}

func snake(s string) string {
	s = camelRe.ReplaceAllString(s, "${1}_${2}")
	s = nonWordRe.ReplaceAllString(strings.ToLower(s), "_")
	return strings.Trim(s, "_")
}

func baseName(p string) (string, string) {
	segs := strings.Split(strings.Trim(p, "/"), "/")
	prefix := ""
	switch {
	case len(segs) >= 2 && segs[0] == "accounts" && segs[1] == "{account_id}":
		segs = segs[2:]
		if len(segs) == 0 {
			return "account", ""
		}
	case len(segs) >= 2 && segs[0] == "zones" && segs[1] == "{zone_id}":
		segs = segs[2:]
		prefix = "zone_"
		if len(segs) == 0 {
			return "zone", ""
		}
	}
	var parts []string
	lastParam := ""
	for _, seg := range segs {
		clean := paramRe.ReplaceAllString(seg, "")
		if clean != seg {
			matches := paramRe.FindAllStringSubmatch(seg, -1)
			lastParam = matches[len(matches)-1][1]
		} else {
			lastParam = ""
		}
		if c := snake(clean); c != "" {
			parts = append(parts, c)
		}
	}
	name := prefix + strings.Join(parts, "_")
	if strings.HasSuffix(p, "}") {
		name += "_detail"
	}
	return name, lastParam
}

func assignNames(raws []*rawEndpoint) {
	groups := map[string][]*rawEndpoint{}
	for _, r := range raws {
		name, _ := baseName(r.path)
		r.ep.Name = name
		groups[name] = append(groups[name], r)
	}
	for name, group := range groups {
		if len(group) < 2 {
			continue
		}
		scoped, unscoped := 0, 0
		for _, r := range group {
			if strings.HasPrefix(r.path, "/accounts/{account_id}") {
				scoped++
			} else if !strings.HasPrefix(r.path, "/zones/{zone_id}") {
				unscoped++
			}
		}
		if scoped == 1 && unscoped == 1 && len(group) == 2 {
			for _, r := range group {
				if strings.HasPrefix(r.path, "/accounts/{account_id}") {
					r.ep.Name = "account_" + name
				}
			}
			continue
		}
		for _, r := range group {
			var ps []string
			for _, p := range r.ep.Params {
				if p.Name != "account_id" && p.Name != "zone_id" {
					ps = append(ps, snake(p.Name))
				}
			}
			if len(ps) > 0 {
				r.ep.Name = name + "_by_" + strings.Join(ps, "_")
			}
		}
	}
	final := map[string]int{}
	for _, r := range raws {
		final[r.ep.Name]++
	}
	counter := map[string]int{}
	for _, r := range raws {
		if final[r.ep.Name] > 1 {
			counter[r.ep.Name]++
			if counter[r.ep.Name] > 1 {
				r.ep.Name = fmt.Sprintf("%s_%d", r.ep.Name, counter[r.ep.Name])
			}
		}
	}
}
