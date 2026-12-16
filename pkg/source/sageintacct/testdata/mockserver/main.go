// Command mockserver is a small stand-in for the Sage Intacct REST API (v1), built from the public
// docs at developer.sage.com/intacct, for end-to-end runs of the sageintacct source without a live
// company:
//
//	go run ./pkg/source/sageintacct/testdata/mockserver -addr 127.0.0.1:8090 -page-size 2
//	ingestr ingest --source-uri 'sageintacct://?client_id=mock-client&client_secret=mock-secret&username=api_user@mockco&base_url=http://127.0.0.1:8090/ia/api/v1' ...
//
// It implements the OAuth token endpoint (client_credentials as JSON, refresh_token as a form), the
// model service, and the query service with field projection, filters, orderBy, start/size paging,
// sum: aggregates, the X-IA-API-Param-Entity header and filterParameters.includePrivate.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const apiPrefix = "/ia/api/v1"

type mock struct {
	clientID      string
	clientSecret  string
	refreshToken  string
	tokenTTL      time.Duration
	maxPageSize   int
	throttleFirst bool
	contracts     bool

	mu        sync.Mutex
	tokens    map[string]time.Time
	issued    int
	queries   int
	throttled bool
	objects   map[string]*object
	entities  map[string]bool
}

// object is one REST object: its model and its records. Records carry two hidden attributes:
// _entity (owning entity id, "" for top level) and _private (visible at top level only on request).
type object struct {
	model   map[string]any
	records []map[string]any
	module  string
}

func main() {
	m := &mock{tokens: map[string]time.Time{}}
	addr := flag.String("addr", "127.0.0.1:8090", "listen address")
	flag.StringVar(&m.clientID, "client-id", "mock-client", "accepted OAuth client_id")
	flag.StringVar(&m.clientSecret, "client-secret", "mock-secret", "accepted OAuth client_secret")
	flag.StringVar(&m.refreshToken, "refresh-token", "mock-refresh", "accepted OAuth refresh_token")
	flag.DurationVar(&m.tokenTTL, "token-ttl", 12*time.Hour, "access token lifetime (expires_in)")
	flag.IntVar(&m.maxPageSize, "page-size", 4000, "cap on records per page, to force pagination on the small dataset")
	flag.BoolVar(&m.throttleFirst, "throttle-first", false, "answer the first query with 429 GW-0010")
	flag.BoolVar(&m.contracts, "contracts", true, "whether the Contracts module is subscribed")
	flag.Parse()

	m.objects, m.entities = fixtures()

	mux := http.NewServeMux()
	mux.HandleFunc(apiPrefix+"/oauth2/token", m.token)
	mux.HandleFunc(apiPrefix+"/services/core/model", m.authed(m.model))
	mux.HandleFunc(apiPrefix+"/services/core/query", m.authed(m.query))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "invalidRequest", "Malformed URL")
	})

	log.Printf("sage intacct mock listening on http://%s%s", *addr, apiPrefix)
	srv := &http.Server{Addr: *addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s entity=%q", r.Method, r.URL.RequestURI(), r.Header.Get("X-IA-API-Param-Entity"))
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"ia::result": map[string]any{
			"ia::error": map[string]any{"code": code, "message": message, "supportId": "mock-support-id"},
		},
		"ia::meta": map[string]any{"totalCount": 1, "totalSuccess": 0, "totalError": 1},
	})
}

func (m *mock) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "GW-0033", "Invalid Token Endpoint")
		return
	}
	body, _ := io.ReadAll(r.Body)
	params := map[string]string{}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "application/json":
		if err := json.Unmarshal(body, &params); err != nil {
			writeError(w, http.StatusBadRequest, "GW-0032", "Invalid Token Payload")
			return
		}
	case "application/x-www-form-urlencoded":
		values, err := url.ParseQuery(string(body))
		if err != nil {
			writeError(w, http.StatusBadRequest, "GW-0032", "Invalid Token Payload")
			return
		}
		for k := range values {
			params[k] = values.Get(k)
		}
	default:
		writeError(w, http.StatusBadRequest, "GW-0035", "Missing Token Payload")
		return
	}

	if params["client_id"] == "" {
		writeError(w, http.StatusBadRequest, "GW-0037", "Missing Client ID")
		return
	}
	if params["client_id"] != m.clientID || params["client_secret"] != m.clientSecret {
		writeError(w, http.StatusUnauthorized, "GW-0011", "Invalid Request")
		return
	}
	switch params["grant_type"] {
	case "client_credentials":
		username, ok := params["username"]
		if ok && username == "" {
			writeError(w, http.StatusBadRequest, "GW-0036", "Missing User Name")
			return
		}
		if !strings.Contains(username, "@") || strings.HasSuffix(username, "@") {
			writeError(w, http.StatusBadRequest, "GW-0012", "Missing Tenant Data")
			return
		}
	case "refresh_token":
		if params["refresh_token"] != m.refreshToken {
			writeError(w, http.StatusUnauthorized, "invalidGrant", "Invalid refresh token")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "GW-0032", "Invalid Token Payload")
		return
	}

	m.mu.Lock()
	m.issued++
	token := fmt.Sprintf("mock-access-%d", m.issued)
	m.tokens[token] = time.Now().Add(m.tokenTTL)
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"token_type":    "Bearer",
		"access_token":  token,
		"refresh_token": m.refreshToken,
		"expires_in":    int(m.tokenTTL.Seconds()),
	})
}

func (m *mock) authed(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") {
			writeError(w, http.StatusUnauthorized, "GW-0034", "Invalid Authorization Header")
			return
		}
		m.mu.Lock()
		expiry, ok := m.tokens[strings.TrimPrefix(auth, "Bearer ")]
		m.mu.Unlock()
		if !ok {
			writeError(w, http.StatusUnauthorized, "GW-0031", "Invalid Token")
			return
		}
		if time.Now().After(expiry) {
			writeError(w, http.StatusUnauthorized, "GW-0040", "Expired token")
			return
		}
		entity := r.Header.Get("X-IA-API-Param-Entity")
		if entity != "" && !m.entities[entity] {
			writeError(w, http.StatusBadRequest, "invalidRequest", fmt.Sprintf("Entity %s is not valid", entity))
			return
		}
		next(w, r, entity)
	}
}

func (m *mock) lookup(w http.ResponseWriter, name string) *object {
	obj, ok := m.objects[name]
	if !ok {
		writeError(w, http.StatusNotFound, "invalidRequest", fmt.Sprintf("Object %s is not found", name))
		return nil
	}
	if obj.module == "contracts" && !m.contracts {
		writeError(w, http.StatusBadRequest, "operationFailed", "The Contracts application is not subscribed")
		return nil
	}
	return obj
}

func (m *mock) model(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "Method not allowed")
		return
	}
	obj := m.lookup(w, r.URL.Query().Get("name"))
	if obj == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ia::result": obj.model,
		"ia::meta":   map[string]any{"totalCount": 1, "totalSuccess": 1, "totalError": 0},
	})
}

type queryRequest struct {
	Object           string                      `json:"object"`
	Fields           []string                    `json:"fields"`
	Filters          []map[string]map[string]any `json:"filters"`
	FilterExpression string                      `json:"filterExpression"`
	FilterParameters map[string]any              `json:"filterParameters"`
	OrderBy          []map[string]string         `json:"orderBy"`
	Start            *int                        `json:"start"`
	Size             *int                        `json:"size"`
}

func (m *mock) query(w http.ResponseWriter, r *http.Request, entity string) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "methodNotAllowed", "Method not allowed")
		return
	}
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/json" {
		writeError(w, http.StatusBadRequest, "GW-0014", "Invalid Content Type")
		return
	}

	m.mu.Lock()
	m.queries++
	throttle := m.throttleFirst && !m.throttled
	m.throttled = true
	m.mu.Unlock()
	if throttle {
		w.Header().Set("X-IA-Throttle-Limit", "6")
		w.Header().Set("X-IA-Throttle-Limit-Remaining", "0")
		w.Header().Set("X-IA-Throttle-Limit-Retry-After", "1")
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"ia::error": map[string]any{"code": "GW-0010", "message": "API rate limit exceeded"},
		})
		return
	}

	var q queryRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil {
		writeError(w, http.StatusBadRequest, "invalidRequest", "Invalid query payload: "+err.Error())
		return
	}
	if q.Object == "" || len(q.Fields) == 0 {
		writeError(w, http.StatusBadRequest, "invalidRequest", "object and fields are required")
		return
	}
	obj := m.lookup(w, q.Object)
	if obj == nil {
		return
	}
	start, size := 1, 100
	if q.Start != nil {
		start = *q.Start
	}
	if q.Size != nil {
		size = *q.Size
	}
	if start < 1 || size < 1 || size > 4000 {
		writeError(w, http.StatusBadRequest, "invalidRequest", "start must be >= 1 and size between 1 and 4000")
		return
	}
	size = min(size, m.maxPageSize)

	valid := queryableFields(obj.model)
	aggregate := false
	for _, f := range q.Fields {
		name := f
		if fn, field, ok := strings.Cut(f, ":"); ok {
			if fn != "sum" && fn != "count" && fn != "avg" && fn != "min" && fn != "max" {
				writeError(w, http.StatusBadRequest, "invalidRequest", fmt.Sprintf("Unsupported aggregate function %s", fn))
				return
			}
			aggregate, name = true, field
		}
		if !valid[name] {
			writeError(w, http.StatusBadRequest, "invalidRequest", fmt.Sprintf("Field %s is not a queryable field of %s", name, q.Object))
			return
		}
	}

	includePrivate, _ := q.FilterParameters["includePrivate"].(bool)
	var rows []map[string]any
	for _, rec := range obj.records {
		owner, _ := rec["_entity"].(string)
		private, _ := rec["_private"].(bool)
		if entity != "" && owner != "" && owner != entity {
			continue
		}
		if entity == "" && private && !includePrivate {
			continue
		}
		ok, err := matches(rec, q.Filters, valid)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalidRequest", err.Error())
			return
		}
		if ok {
			rows = append(rows, rec)
		}
	}

	var result []map[string]any
	if aggregate {
		result = aggregateRows(rows, q.Fields)
	} else {
		for _, rec := range rows {
			out := map[string]any{}
			for _, f := range q.Fields {
				out[f] = get(rec, f)
			}
			result = append(result, out)
		}
	}
	if err := sortRows(result, q.OrderBy); err != nil {
		writeError(w, http.StatusBadRequest, "invalidRequest", err.Error())
		return
	}

	total := len(result)
	from := min(start-1, total)
	to := min(from+size, total)
	page := result[from:to]
	if page == nil {
		page = []map[string]any{}
	}
	var next, previous any
	if to < total {
		next = to + 1
	}
	if from > 0 {
		previous = max(1, from-size+1)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ia::result": page,
		"ia::meta":   map[string]any{"totalCount": total, "start": start, "pageSize": size, "next": next, "previous": previous},
	})
}

// queryableFields flattens a model into dot-separated field names; owned lists aren't queryable.
func queryableFields(model map[string]any) map[string]bool {
	out := map[string]bool{}
	var walk func(m map[string]any, prefix string)
	walk = func(m map[string]any, prefix string) {
		if fields, ok := m["fields"].(map[string]any); ok {
			for name, def := range fields {
				if d, ok := def.(map[string]any); ok && d["writeOnly"] == true {
					continue
				}
				out[prefix+name] = true
			}
		}
		for _, kind := range []string{"groups", "refs"} {
			if sub, ok := m[kind].(map[string]any); ok {
				for name, v := range sub {
					if vm, ok := v.(map[string]any); ok {
						walk(vm, prefix+name+".")
					}
				}
			}
		}
	}
	walk(model, "")
	return out
}

func get(rec map[string]any, path string) any {
	var cur any = rec
	for _, p := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

// matches applies the filters joined by "and", the documented default filterExpression.
func matches(rec map[string]any, filters []map[string]map[string]any, valid map[string]bool) (bool, error) {
	for _, filter := range filters {
		for op, cond := range filter {
			for field, want := range cond {
				if !valid[field] {
					return false, fmt.Errorf("Field %s cannot be used in a filter", field)
				}
				got := fmt.Sprint(get(rec, field))
				if get(rec, field) == nil {
					got = ""
				}
				ok, err := compare(op, field, got, want)
				if err != nil {
					return false, err
				}
				if !ok {
					return false, nil
				}
			}
		}
	}
	return true, nil
}

// compare compares as strings, which orders ISO dates and timestamps with a Z suffix correctly.
func compare(op, field, got string, want any) (bool, error) {
	switch op {
	case "$in", "$notIn":
		list, ok := want.([]any)
		if !ok {
			return false, fmt.Errorf("%s takes an array", op)
		}
		found := false
		for _, v := range list {
			if fmt.Sprint(v) == got {
				found = true
			}
		}
		return found == (op == "$in"), nil
	}
	w, ok := want.(string)
	if !ok {
		w = fmt.Sprint(want)
	}
	if strings.HasSuffix(field, "DateTime") {
		if _, err := time.Parse(time.RFC3339, w); err != nil {
			return false, fmt.Errorf("invalid date-time value %q", w)
		}
	}
	switch op {
	case "$eq":
		return got == w, nil
	case "$ne":
		return got != w, nil
	case "$gt":
		return got != "" && got > w, nil
	case "$gte":
		return got != "" && got >= w, nil
	case "$lt":
		return got != "" && got < w, nil
	case "$lte":
		return got != "" && got <= w, nil
	}
	return false, fmt.Errorf("unsupported filter operator %s", op)
}

func aggregateRows(rows []map[string]any, fields []string) []map[string]any {
	groups := map[string]map[string]any{}
	var order []string
	for _, rec := range rows {
		keyParts := []string{}
		for _, f := range fields {
			if !strings.Contains(f, ":") {
				keyParts = append(keyParts, fmt.Sprint(get(rec, f)))
			}
		}
		key := strings.Join(keyParts, "\x00")
		g, ok := groups[key]
		if !ok {
			g = map[string]any{}
			for _, f := range fields {
				if !strings.Contains(f, ":") {
					g[f] = get(rec, f)
				} else {
					g[f] = 0.0
				}
			}
			groups[key] = g
			order = append(order, key)
		}
		for _, f := range fields {
			fn, field, ok := strings.Cut(f, ":")
			if !ok {
				continue
			}
			v, _ := strconv.ParseFloat(fmt.Sprint(get(rec, field)), 64)
			switch fn {
			case "sum":
				g[f] = g[f].(float64) + v
			case "count":
				g[f] = g[f].(float64) + 1
			}
		}
	}
	out := make([]map[string]any, 0, len(order))
	for _, k := range order {
		g := groups[k]
		for f, v := range g {
			if strings.HasPrefix(f, "sum:") {
				g[f] = strconv.FormatFloat(v.(float64), 'f', 2, 64)
			}
		}
		out = append(out, g)
	}
	return out
}

func sortRows(rows []map[string]any, orderBy []map[string]string) error {
	type key struct {
		field string
		desc  bool
	}
	var keys []key
	for _, o := range orderBy {
		for f, dir := range o {
			if dir != "asc" && dir != "desc" {
				return fmt.Errorf("invalid orderBy direction %q", dir)
			}
			keys = append(keys, key{f, dir == "desc"})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		for _, k := range keys {
			a, b := fmt.Sprint(rows[i][k.field]), fmt.Sprint(rows[j][k.field])
			// key is a numeric string; compare it as a number.
			if ai, err1 := strconv.Atoi(a); err1 == nil {
				if bi, err2 := strconv.Atoi(b); err2 == nil {
					a, b = fmt.Sprintf("%020d", ai), fmt.Sprintf("%020d", bi)
				}
			}
			if a == b {
				continue
			}
			return (a < b) != k.desc
		}
		return false
	})
	return nil
}
