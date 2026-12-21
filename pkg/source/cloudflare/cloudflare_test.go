package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		uri     string
		want    credentials
		wantErr string
	}{
		{name: "token", uri: "cloudflare://?api_token=tok", want: credentials{apiToken: "tok", concurrency: defaultConcurrency}},
		{
			name: "token with scopes",
			uri:  "cloudflare://?api_token=tok&account_id=a1,a2&zone_id=z1&zone_id=z2&concurrency=8",
			want: credentials{apiToken: "tok", accountIDs: []string{"a1", "a2"}, zoneIDs: []string{"z1", "z2"}, concurrency: 8},
		},
		{name: "global key", uri: "cloudflare://?api_key=k&email=e%40x.com", want: credentials{apiKey: "k", email: "e@x.com", concurrency: defaultConcurrency}},
		{name: "missing credentials", uri: "cloudflare://", wantErr: "api_token"},
		{name: "key without email", uri: "cloudflare://?api_key=k", wantErr: "api_token"},
		{name: "token and key", uri: "cloudflare://?api_token=t&api_key=k&email=e", wantErr: "not both"},
		{name: "wrong scheme", uri: "cloudflare-radar://?api_token=t", wantErr: "cloudflare://"},
		{name: "host instead of query", uri: "cloudflare://tok", wantErr: "query parameters"},
		{name: "unknown param", uri: "cloudflare://?api_token=t&zone=z", wantErr: "unknown Cloudflare URI parameter"},
		{name: "bad concurrency", uri: "cloudflare://?api_token=t&concurrency=0", wantErr: "concurrency"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsValidTable(t *testing.T) {
	t.Parallel()
	for _, name := range []string{
		"zones", "zone_dns_records", "zone_dns_records?type=A", "workers_scripts", "accounts",
		"api:/zones/{zone_id}/dns_records", "graphql:httpRequests1dGroups", "graphql?query=x", "graphql",
		"d1_query?sql=select 1", "workers_observability_query",
	} {
		assert.True(t, isValidTable(name), name)
	}
	for _, name := range []string{"", "Zones", "dns_records", "not_a_table", "graphqlx"} {
		assert.False(t, isValidTable(name), name)
	}
}

// TestCatalogIntegrity guards the generated catalog: unique names, resolvable parents and
// supported formats, so a regenerated catalog can't ship dangling fan-out references.
func TestCatalogIntegrity(t *testing.T) {
	t.Parallel()
	c, err := loadCatalog()
	require.NoError(t, err)
	require.Greater(t, len(c.names), 1000)

	seen := map[string]bool{}
	for _, name := range c.names {
		require.False(t, seen[name], "duplicate table name %s", name)
		seen[name] = true
		ep := c.byName[name]
		assert.Regexp(t, `^[a-z0-9_]+$`, name)
		assert.Contains(t, []string{formatJSON, formatSCIM, formatNDJSON, formatCSV, formatText, formatBinary}, ep.Format, name)
		assert.False(t, strings.HasPrefix(ep.Path, "/radar"), name)
		for _, p := range ep.Params {
			assert.Contains(t, ep.Path, "{"+p.Name+"}", name)
			if p.Parent == "" {
				continue
			}
			parent, ok := c.byPath[p.Parent]
			require.True(t, ok, "%s: parent %s of {%s} is not in the catalog", name, p.Parent, p.Name)
			assert.True(t, parent.List, "%s: parent %s is not a list", name, p.Parent)
			for _, pp := range parent.Params {
				assert.True(t, ep.hasParam(pp.Name), "%s: parent %s needs {%s}", name, p.Parent, pp.Name)
			}
		}
		if ep.Time != nil {
			assert.Contains(t, []string{timeRFC3339, timeDate, timeUnix, timeUnixMS}, ep.Time.Format, name)
		}
	}
	for _, want := range []string{"zones", "accounts", "zone_dns_records", "zone_settings", "workers_scripts", "zone_logs_received", "storage_kv_namespaces_keys"} {
		assert.Contains(t, c.byName, want)
	}
	assert.NotContains(t, c.byPath, "/live")
	assert.NotContains(t, c.byPath, "/accounts/{account_id}/browser-rendering/devtools/browser/{session_id}/json/activate/{target_id}")
}

func TestCatalogTableDefinitions(t *testing.T) {
	t.Parallel()
	s := NewCloudflareSource()

	def, err := s.catalogTable("zone_dns_records")
	require.NoError(t, err)
	assert.Equal(t, config.StrategyReplace, def.strategy)
	assert.True(t, def.ignoresInterval)
	assert.Equal(t, []string{"zone_id", "id"}, def.primaryKeys)

	def, err = s.catalogTable("workers_scripts_settings")
	require.NoError(t, err)
	assert.Equal(t, []string{"account_id", "script_name"}, def.primaryKeys)

	def, err = s.catalogTable("audit_logs")
	require.NoError(t, err)
	assert.Equal(t, config.StrategyMerge, def.strategy)
	assert.False(t, def.ignoresInterval)

	_, err = s.catalogTable("zone_dns_records?typo=1")
	require.ErrorContains(t, err, "does not accept parameter")

	_, err = s.catalogTable("analytics_engine_sql")
	require.ErrorContains(t, err, `requires query parameter "query"`)

	_, err = s.catalogTable("zone_api_gateway_labels_managed_detail")
	require.ErrorContains(t, err, `requires path parameter "name"`)

	_, err = s.catalogTable("zone_api_gateway_labels_managed_detail?name=x")
	require.NoError(t, err)

	_, err = s.catalogTable("no_such_table")
	require.ErrorContains(t, err, "unsupported Cloudflare table")
}

func TestParamColumn(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "script_name", paramColumn("/accounts/{account_id}/workers/scripts/{script_name}/settings", "script_name"))
	assert.Equal(t, "integrations_id", paramColumn("/accounts/{account_id}/one/integrations/{id}/oauth-apps", "id"))
	assert.Equal(t, "zone_id", paramColumn("/zones/{zone_id}/dns_records", "zone_id"))
}

func TestFormatTime(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	assert.Equal(t, "2026-03-04T05:06:07Z", formatTime(ts, timeRFC3339, false, "until"))
	assert.Equal(t, "2026-03-04", formatTime(ts, timeDate, false, "before"))
	assert.Equal(t, "2026-03-05", formatTime(ts, timeDate, true, "before"))
	assert.Equal(t, "2026-03-04", formatTime(ts.Truncate(24*time.Hour), timeDate, true, "before"))
	assert.Equal(t, strconv.FormatInt(ts.Unix(), 10), formatTime(ts, timeUnix, false, ""))
	assert.Equal(t, strconv.FormatInt(ts.UnixMilli(), 10), formatTime(ts, timeUnixMS, false, ""))
}

func TestTimeWindows(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	tf := &timeFilter{Start: "since", End: "until", Format: timeRFC3339}

	got := timeWindows(tf, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}, nil)
	assert.Equal(t, [][2]string{{"2026-01-01T00:00:00Z", "2026-01-01T01:00:00Z"}}, got)

	assert.Equal(t, [][2]string{{"", ""}}, timeWindows(tf, source.ReadOptions{}, nil), "optional filter without interval")

	req := &timeFilter{Start: "since", End: "before", Format: timeDate, Required: true}
	got = timeWindows(req, source.ReadOptions{}, nil)
	require.Len(t, got, 1)
	assert.NotEmpty(t, got[0][0])

	user := map[string][]string{"since": {"2020-01-01"}}
	assert.Equal(t, [][2]string{{"", ""}}, timeWindows(req, source.ReadOptions{IntervalStart: &start}, user), "user-supplied filter wins")
}

func TestIsReadOnlySQL(t *testing.T) {
	t.Parallel()
	for _, q := range []string{
		"SELECT 1", " with x as (select 1) select * from x", "-- c\nselect 1", "/* c */ PRAGMA table_list", "explain select 1",
		"select 'delete from t' as s", `select "update" from t;`, "select replace(name, 'a', 'b') from t", "pragma table_info(t)",
		"select updated_at from t -- drop table t",
	} {
		assert.True(t, isReadOnlySQL(q), q)
	}
	for _, q := range []string{
		"", "DELETE FROM t", "insert into t values (1)", "drop table t", "-- select\ndelete from t", "update t set a=1",
		"WITH x AS (SELECT 1) DELETE FROM t", "with x as (select 1) insert into t select * from x", "select 1; delete from t",
		"select 1; select 2", "pragma user_version = 3", "with x as (select 1) replace into t select * from x",
	} {
		assert.False(t, isReadOnlySQL(q), q)
	}
}

func TestDeclaredVariables(t *testing.T) {
	t.Parallel()
	q := `query Q($zoneTag: string!, $start: Time!, $end: Time, $limit: uint64!) { viewer { zones(filter: {zoneTag: $zoneTag}) { x(limit: $limit) { a } } } }`
	assert.Equal(t, map[string]bool{"zoneTag": true, "start": true, "end": true, "limit": true}, declaredVariables(q))
	assert.Empty(t, declaredVariables(`{ viewer { zones { x { a } } } }`))
}

func TestGraphQLLiteral(t *testing.T) {
	t.Parallel()
	var filter map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(`{"b": 2, "a": "x\"y", "OR": [{"c_in": ["1", "2"]}], "n": null, "t": true}`), &filter))
	assert.Equal(t, `{OR: [{c_in: ["1", "2"]}], a: "x\"y", b: 2, n: null, t: true}`, graphqlLiteral(filter))
	assert.Equal(t, 5, countFilterLeaves(filter))
}

func TestExtractItems(t *testing.T) {
	t.Parallel()
	body, err := decodeJSON([]byte(`{"success": true, "result": [{"id": 1}, "x"], "result_info": {"page": 1}}`))
	require.NoError(t, err)
	assert.Len(t, extractItems(body, "result"), 2)

	body, _ = decodeJSON([]byte(`{"success": true, "result": {"id": "obj"}}`))
	assert.Equal(t, []map[string]interface{}{{"id": "obj"}}, extractItems(body, "result"))

	body, _ = decodeJSON([]byte(`{"success": true, "result": null}`))
	assert.Empty(t, extractItems(body, "result"))

	body, _ = decodeJSON([]byte(`{"schemas": ["x"], "id": "cfg"}`))
	assert.Len(t, extractItems(body, "Resources"), 1, "non-envelope object without the list key is one row")
}

func TestJSONUseNumber(t *testing.T) {
	t.Parallel()
	body, err := decodeJSON([]byte(`{"result": [{"id": 9007199254740993}]}`))
	require.NoError(t, err)
	items := extractItems(body, "result")
	assert.Equal(t, json.Number("9007199254740993"), items[0]["id"])
}

// fakeCloudflare is a minimal in-memory Cloudflare API for exercising pagination and fan-out.
type fakeCloudflare struct {
	t        *testing.T
	mu       sync.Mutex
	requests []string
	handlers map[string]http.HandlerFunc
}

func newFake(t *testing.T) (*fakeCloudflare, *CloudflareSource) {
	t.Helper()
	f := &fakeCloudflare{t: t, handlers: map[string]http.HandlerFunc{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
		h, ok := f.handlers[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":7003,"message":"not found"}],"result":null}`)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)

	s := NewCloudflareSource()
	s.baseURL = srv.URL
	s.restRPS, s.graphqlRPS = 1000, 1000
	require.NoError(t, s.Connect(context.Background(), "cloudflare://?api_token=test-token&account_id=acc1"))
	return f, s
}

func (f *fakeCloudflare) handle(method, path string, h http.HandlerFunc) {
	f.handlers[method+" "+path] = h
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envelope(result interface{}, info map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{"success": true, "errors": []interface{}{}, "result": result}
	if info != nil {
		out["result_info"] = info
	}
	return out
}

func items(prefix string, from, to int) []map[string]interface{} {
	var out []map[string]interface{}
	for i := from; i < to; i++ {
		out = append(out, map[string]interface{}{"id": fmt.Sprintf("%s%d", prefix, i)})
	}
	return out
}

func readAll(t *testing.T, s *CloudflareSource, req source.TableRequest, opts source.ReadOptions) ([]map[string]interface{}, source.SourceTable, error) {
	t.Helper()
	tbl, err := s.GetTable(context.Background(), req)
	if err != nil {
		return nil, nil, err
	}
	ch, err := tbl.Read(context.Background(), opts)
	require.NoError(t, err)
	var rows []map[string]interface{}
	var readErr error
	for batch := range ch {
		if batch.Err != nil {
			readErr = batch.Err
			continue
		}
		data, err := batch.Batch.MarshalJSON()
		require.NoError(t, err)
		var decoded []map[string]interface{}
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		require.NoError(t, dec.Decode(&decoded))
		for _, row := range decoded {
			for k, v := range row {
				// Schema-less columns carry JSON-encoded values until inference runs.
				if str, ok := v.(string); ok {
					var inner interface{}
					if json.Unmarshal([]byte(str), &inner) == nil {
						row[k] = inner
					}
				}
			}
		}
		rows = append(rows, decoded...)
		batch.Batch.Release()
	}
	return rows, tbl, readErr
}

func ids(rows []map[string]interface{}) []string {
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprint(r["id"]))
	}
	return out
}

func TestPagePagination(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/zones", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "acc1", r.URL.Query().Get("account.id"))
		writeJSON(w, envelope([]map[string]interface{}{{"id": "z1", "account": map[string]interface{}{"id": "acc1"}}}, map[string]interface{}{"page": 1, "total_pages": 1}))
	})
	f.handle("GET", "/zones/z1/dns_records", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == 0 {
			page = 1
		}
		assert.Equal(t, "1000", r.URL.Query().Get("per_page"))
		writeJSON(w, envelope(items("r", (page-1)*2, page*2), map[string]interface{}{"page": page, "per_page": 2, "total_pages": 3}))
	})

	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "zone_dns_records"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"r0", "r1", "r2", "r3", "r4", "r5"}, ids(rows))
	assert.Equal(t, "z1", rows[0]["zone_id"])
	assert.Equal(t, []string{"zone_id", "id"}, tbl.PrimaryKeys())
	assert.Equal(t, config.StrategyReplace, tbl.Strategy())
}

func TestCursorPagination(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/storage/kv/namespaces/ns1/keys", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("cursor") {
		case "":
			writeJSON(w, envelope([]map[string]interface{}{{"name": "a"}, {"name": "b"}}, map[string]interface{}{"count": 2, "cursor": "c2"}))
		case "c2":
			writeJSON(w, envelope([]map[string]interface{}{{"name": "c"}}, map[string]interface{}{"count": 1, "cursor": ""}))
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
		}
	})
	rows, _, err := readAll(t, s, source.TableRequest{Name: "storage_kv_namespaces_keys?namespace_id=ns1"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, rows, 3)
	assert.Equal(t, "ns1", rows[0]["namespace_id"])
}

func TestFanOutOverParentsSkipsMissingChildren(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/workers/scripts", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, envelope([]map[string]interface{}{{"id": "alpha"}, {"id": "beta"}, {"id": "gone"}}, nil))
	})
	for _, name := range []string{"alpha", "beta"} {
		f.handle("GET", "/accounts/acc1/workers/scripts/"+name+"/settings", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, envelope(map[string]interface{}{"logpush": true, "name": name}, nil))
		})
	}
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "workers_scripts_settings"}, source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	var scripts []string
	for _, r := range rows {
		scripts = append(scripts, fmt.Sprint(r["script_name"]))
		assert.Equal(t, "acc1", r["account_id"])
	}
	assert.ElementsMatch(t, []string{"alpha", "beta"}, scripts)
	assert.Equal(t, []string{"account_id", "script_name"}, tbl.PrimaryKeys())
}

func TestErrorsSurface(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/workers/scripts", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":10000,"message":"Authentication error"}]}`)
	})
	_, _, err := readAll(t, s, source.TableRequest{Name: "workers_scripts"}, source.ReadOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 403")
	assert.Contains(t, err.Error(), "Authentication error")

	f.handle("GET", "/accounts/acc1/rulesets", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"success": false, "errors": []interface{}{map[string]interface{}{"message": "boom"}}})
	})
	_, _, err = readAll(t, s, source.TableRequest{Name: "rulesets"}, source.ReadOptions{})
	require.ErrorContains(t, err, "boom")
}

func TestTimeFilteredTable(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	var gotQuery string
	f.handle("GET", "/accounts/acc1/audit_logs", func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		writeJSON(w, envelope(items("a", 0, 1), map[string]interface{}{"page": 1, "total_pages": 1}))
	})
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "audit_logs"}, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, err)
	assert.Len(t, rows, 1)
	assert.Contains(t, gotQuery, "since=2026-05-01T00%3A00%3A00Z")
	assert.Contains(t, gotQuery, "before=2026-05-02T00%3A00%3A00Z")
	assert.Equal(t, config.StrategyMerge, tbl.Strategy())
}

func TestNDJSONAndRawFormats(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/zones/z1/logs/received/fields", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"RayID": "ray", "EdgeStartTimestamp": "ts"})
	})
	var windows []string
	var mu sync.Mutex
	f.handle("GET", "/zones/z1/logs/received", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		assert.Equal(t, "EdgeStartTimestamp,RayID", q.Get("fields"))
		assert.Equal(t, "rfc3339", q.Get("timestamps"))
		mu.Lock()
		windows = append(windows, q.Get("start")+"/"+q.Get("end"))
		mu.Unlock()
		_, _ = fmt.Fprintf(w, "{\"RayID\":\"%s-1\"}\n{\"RayID\":\"%s-2\"}\n", q.Get("start"), q.Get("start"))
	})
	f.handle("GET", "/zones/z1/dns_records/export", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "example.com. 300 IN A 192.0.2.1\n")
	})

	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(150 * time.Minute)
	s.creds.zoneIDs = []string{"z1"}
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "zone_logs_received"}, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, err)
	assert.Len(t, rows, 6)
	assert.Equal(t, []string{
		"2026-05-01T00:00:00Z/2026-05-01T01:00:00Z",
		"2026-05-01T01:00:00Z/2026-05-01T02:00:00Z",
		"2026-05-01T02:00:00Z/2026-05-01T02:30:00Z",
	}, windows)
	assert.Equal(t, []string{"zone_id", "RayID"}, tbl.PrimaryKeys())

	rows, _, err = readAll(t, s, source.TableRequest{Name: "zone_dns_records_export"}, source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "example.com. 300 IN A 192.0.2.1\n", rows[0]["content"])
	assert.Equal(t, "utf-8", rows[0]["content_encoding"])
}

func TestRawAPITable(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/some/new/endpoint", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "v", r.URL.Query().Get("filter"))
		page := r.URL.Query().Get("page")
		if page == "" {
			writeJSON(w, envelope(items("n", 0, 2), map[string]interface{}{"page": 1, "total_pages": 2}))
			return
		}
		writeJSON(w, envelope(items("n", 2, 3), map[string]interface{}{"page": 2, "total_pages": 2}))
	})
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "api:/accounts/{account_id}/some/new/endpoint?filter=v"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"n0", "n1", "n2"}, ids(rows))
	assert.Equal(t, config.StrategyReplace, tbl.Strategy())

	_, err = s.GetTable(context.Background(), source.TableRequest{Name: "api:/accounts/{account_id}/x/{thing_id}"})
	require.ErrorContains(t, err, "{thing_id}")
	_, err = s.GetTable(context.Background(), source.TableRequest{Name: "api:../etc"})
	require.Error(t, err)
}

func TestUserStrategyOverride(t *testing.T) {
	t.Parallel()
	_, s := newFake(t)
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: "zones", Strategy: config.StrategyMerge, StrategySet: true, PrimaryKeys: []string{"name"}})
	require.NoError(t, err)
	assert.Equal(t, config.StrategyMerge, tbl.Strategy())
	assert.Equal(t, []string{"name"}, tbl.PrimaryKeys())
}

func TestCustomGraphQL(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	s.creds.zoneIDs = []string{"z1", "z2"}
	var mu sync.Mutex
	var seen []string
	f.handle("POST", "/graphql", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string                 `json:"query"`
			Variables map[string]interface{} `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.NotContains(t, req.Variables, "accountTag", "undeclared variables are not sent")
		mu.Lock()
		seen = append(seen, fmt.Sprintf("%v %v %v", req.Variables["zoneTag"], req.Variables["start"], req.Variables["endDate"]))
		mu.Unlock()
		writeJSON(w, map[string]interface{}{"data": map[string]interface{}{"viewer": map[string]interface{}{"zones": []interface{}{
			map[string]interface{}{"series": []interface{}{
				map[string]interface{}{"dimensions": map[string]interface{}{"date": req.Variables["startDate"]}, "sum": map[string]interface{}{"requests": 5}, "tags": []interface{}{"a"}},
			}},
		}}}})
	})

	q := `query($zoneTag: string!, $start: Time!, $end: Time!, $startDate: Date!, $endDate: Date!) { viewer { zones(filter: {zoneTag: $zoneTag}) { series: httpRequests1dGroups(limit: 10, filter: {date_geq: $startDate, date_leq: $endDate}) { dimensions { date } sum { requests } } } } }`
	start := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(48 * time.Hour)
	name := "graphql?window=24h&query=" + strings.NewReplacer("&", "%26", "+", "%2B").Replace(q)
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: name}, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, err)
	assert.Len(t, rows, 4)
	assert.Equal(t, config.StrategyAppend, tbl.Strategy())
	assert.Contains(t, rows[0], "dimensions_date")
	assert.Contains(t, rows[0], "sum_requests")
	assert.Contains(t, rows[0], "zoneTag")
	assert.ElementsMatch(t, []string{
		"z1 2026-05-01T00:00:00Z 2026-05-01", "z1 2026-05-02T00:00:00Z 2026-05-03",
		"z2 2026-05-01T00:00:00Z 2026-05-01", "z2 2026-05-02T00:00:00Z 2026-05-03",
	}, seen)
}

func TestWalkAdaptiveShrinksAndGrows(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	busyUntil := start.Add(time.Hour)
	var windows []timeWindow
	emitted := 0
	fetch := func(w timeWindow) ([]map[string]interface{}, bool, error) {
		windows = append(windows, w)
		full := w.start.Before(busyUntil) && w.end.Sub(w.start) > 15*time.Minute
		return []map[string]interface{}{{"start": w.start}}, full, nil
	}
	emit := func(rows []map[string]interface{}) error {
		emitted += len(rows)
		return nil
	}
	require.NoError(t, walkAdaptive(context.Background(), "t", start, end, 2*time.Hour, time.Second, 100, fetch, emit))

	assert.Equal(t, 2*time.Hour, windows[0].end.Sub(windows[0].start))
	var accepted []timeWindow
	for _, w := range windows {
		full := w.start.Before(busyUntil) && w.end.Sub(w.start) > 15*time.Minute
		if !full {
			accepted = append(accepted, w)
		}
	}
	assert.Equal(t, len(accepted), emitted, "full windows are retried, not emitted")
	assert.Equal(t, start, accepted[0].start)
	for i := 1; i < len(accepted); i++ {
		assert.Equal(t, accepted[i-1].end, accepted[i].start, "accepted windows are contiguous")
	}
	last := accepted[len(accepted)-1]
	assert.Equal(t, end, last.end)
	assert.True(t, last.last)
	assert.Greater(t, last.end.Sub(last.start), 15*time.Minute, "window grows back once sparse")
}

func TestDatasetGraphQLTable(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	s.creds.zoneIDs = []string{"z1"}
	scalarType := func(name string) map[string]interface{} {
		return map[string]interface{}{"kind": "NON_NULL", "ofType": map[string]interface{}{"kind": "SCALAR", "name": name}}
	}
	objType := func(name string) map[string]interface{} {
		return map[string]interface{}{"kind": "OBJECT", "name": name}
	}
	field := func(name string, typ map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{"name": name, "type": typ, "isDeprecated": false}
	}
	var dataQueries []string
	f.handle("POST", "/graphql", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query string `json:"query"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		q := req.Query
		switch {
		case strings.Contains(q, `__type(name: "zone")`):
			writeJSON(w, map[string]interface{}{"data": map[string]interface{}{"__type": map[string]interface{}{"fields": []interface{}{
				map[string]interface{}{"name": "fooGroups", "args": []interface{}{map[string]interface{}{"name": "limit"}, map[string]interface{}{"name": "filter"}, map[string]interface{}{"name": "orderBy"}}, "type": map[string]interface{}{"kind": "LIST", "ofType": objType("ZoneFooGroups")}},
			}}}})
		case strings.Contains(q, "t0: __type") && strings.Contains(q, `"ZoneFooGroups"`):
			writeJSON(w, map[string]interface{}{"data": map[string]interface{}{
				"t0": map[string]interface{}{"fields": []interface{}{field("dimensions", objType("ZoneFooGroupsDimensions")), field("sum", objType("ZoneFooGroupsSum")), field("count", scalarType("uint64"))}},
				"t2": map[string]interface{}{"inputFields": []interface{}{field("datetimeHour_geq", scalarType("Time")), field("datetimeHour_lt", scalarType("Time"))}},
			}})
		case strings.Contains(q, "t0: __type"):
			writeJSON(w, map[string]interface{}{"data": map[string]interface{}{
				"t0": map[string]interface{}{"fields": []interface{}{field("datetimeHour", scalarType("Time")), field("country", scalarType("string"))}},
				"t1": map[string]interface{}{"fields": []interface{}{field("bytes", scalarType("uint64")), field("old", scalarType("uint64"))}},
			}})
		case strings.Contains(q, "settings"):
			writeJSON(w, map[string]interface{}{"data": map[string]interface{}{"viewer": map[string]interface{}{"zones": []interface{}{map[string]interface{}{
				"settings": map[string]interface{}{"fooGroups": map[string]interface{}{"enabled": true, "maxDuration": 7200, "maxNumberOfFields": 10, "maxPageSize": 2, "notOlderThan": 86400 * 30, "availableFields": []string{"count", "sum_bytes", "dimensions_country", "dimensions_datetimeHour"}}},
			}}}}})
		default:
			dataQueries = append(dataQueries, q)
			writeJSON(w, map[string]interface{}{"data": map[string]interface{}{"viewer": map[string]interface{}{"zones": []interface{}{map[string]interface{}{
				"fooGroups": []interface{}{map[string]interface{}{"dimensions": map[string]interface{}{"datetimeHour": "2026-05-01T00:00:00Z", "country": "TR"}, "count": 1, "sum": map[string]interface{}{"bytes": 10}}},
			}}}}})
		}
	})

	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Hour)
	end := start.Add(3 * time.Hour)
	rows, tbl, err := readAll(t, s, source.TableRequest{Name: "graphql:fooGroups?dimensions=country"}, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, err)
	assert.Equal(t, config.StrategyDeleteInsert, tbl.Strategy())
	assert.Equal(t, "datetimeHour", tbl.IncrementalKey())
	assert.Equal(t, []string{"zoneTag", "datetimeHour", "country"}, tbl.PrimaryKeys())
	require.Len(t, dataQueries, 2, "3h interval with a 2h maxDuration needs two windows")
	assert.Contains(t, dataQueries[0], "datetimeHour_lt")
	assert.Contains(t, dataQueries[1], "datetimeHour_leq")
	assert.Contains(t, dataQueries[0], "dimensions { datetimeHour country } count sum { bytes }")
	assert.NotContains(t, dataQueries[0], "old", "fields outside availableFields are not selected")
	assert.Contains(t, dataQueries[0], "orderBy: [datetimeHour_ASC]")
	require.Len(t, rows, 2)
	assert.Equal(t, "TR", rows[0]["country"])
	assert.Contains(t, rows[0], "sum_bytes")

	tooOld := time.Now().UTC().Add(-40 * 24 * time.Hour)
	_, _, err = readAll(t, s, source.TableRequest{Name: "graphql:fooGroups?dimensions=country"}, source.ReadOptions{IntervalStart: &tooOld, IntervalEnd: &end})
	require.ErrorContains(t, err, "only keeps")
}

func TestD1QueryTable(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/d1/database", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, envelope([]map[string]interface{}{{"uuid": "db1", "name": "main"}}, map[string]interface{}{"page": 1, "total_pages": 1}))
	})
	f.handle("POST", "/accounts/acc1/d1/database/db1/query", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		assert.Equal(t, "select * from t", body["sql"])
		writeJSON(w, envelope([]map[string]interface{}{{"results": []map[string]interface{}{{"a": 1}, {"a": 2}}, "success": true}}, nil))
	})
	rows, _, err := readAll(t, s, source.TableRequest{Name: "d1_query?sql=select * from t"}, source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, "db1", rows[0]["database_id"])

	_, err = s.GetTable(context.Background(), source.TableRequest{Name: "d1_query?sql=delete from t"})
	require.ErrorContains(t, err, "rejected")
}

func TestOffsetAndSCIMPagination(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/cloudforce-one/rules/search", func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		assert.Equal(t, "100", r.URL.Query().Get("limit"))
		end := min(offset+100, 250)
		writeJSON(w, map[string]interface{}{"results": items("o", offset, end)})
	})
	rows, _, err := readAll(t, s, source.TableRequest{Name: "cloudforce_one_rules_search?query=x"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, rows, 250)

	rows, _, err = readAll(t, s, source.TableRequest{Name: "cloudforce_one_rules_search?query=x&offset=200"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, rows, 50, "paging continues from the caller's offset")

	f.handle("GET", "/accounts/acc1/scim/v2/Users", func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.Atoi(r.URL.Query().Get("startIndex"))
		if start == 0 {
			start = 1
		}
		end := min(start+2, 6)
		w.Header().Set("Content-Type", "application/scim+json")
		writeJSON(w, map[string]interface{}{"totalResults": 5, "startIndex": start, "itemsPerPage": 2, "Resources": items("u", start, end)})
	})
	rows, _, err = readAll(t, s, source.TableRequest{Name: "scim_v2_users"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"u1", "u2", "u3", "u4", "u5"}, ids(rows))
}

func TestRepeatedPageStops(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	calls := 0
	f.handle("GET", "/accounts/acc1/brand/new", func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSON(w, envelope(items("x", 0, 50), map[string]interface{}{"per_page": 50}))
	})
	rows, _, err := readAll(t, s, source.TableRequest{Name: "api:/accounts/{account_id}/brand/new"}, source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, rows, 50)
	assert.Equal(t, 2, calls)
}

func TestEnumFanOutSkipsUnsupportedValues(t *testing.T) {
	t.Parallel()
	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/logpush/datasets/http_requests/fields", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, envelope(map[string]interface{}{"ClientIP": "string"}, nil))
	})
	rows, _, err := readAll(t, s, source.TableRequest{Name: "logpush_datasets_fields"}, source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "http_requests", rows[0]["dataset_id"])

	_, s2 := newFake(t)
	_, _, err = readAll(t, s2, source.TableRequest{Name: "logpush_datasets_fields"}, source.ReadOptions{})
	require.Error(t, err)
}

func TestFanOutToleratesPartialForbidden(t *testing.T) {
	t.Parallel()
	forbidden := func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"message":"request is not authorized"}]}`)
	}
	scripts := func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, envelope([]map[string]interface{}{{"id": "mine"}, {"id": "managed"}}, nil))
	}

	f, s := newFake(t)
	f.handle("GET", "/accounts/acc1/workers/scripts", scripts)
	f.handle("GET", "/accounts/acc1/workers/scripts/mine/settings", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, envelope(map[string]interface{}{"logpush": true}, nil))
	})
	f.handle("GET", "/accounts/acc1/workers/scripts/managed/settings", forbidden)
	rows, _, err := readAll(t, s, source.TableRequest{Name: "workers_scripts_settings"}, source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "mine", rows[0]["script_name"])

	f2, s2 := newFake(t)
	f2.handle("GET", "/accounts/acc1/workers/scripts", scripts)
	f2.handle("GET", "/accounts/acc1/workers/scripts/mine/settings", forbidden)
	f2.handle("GET", "/accounts/acc1/workers/scripts/managed/settings", forbidden)
	_, _, err = readAll(t, s2, source.TableRequest{Name: "workers_scripts_settings"}, source.ReadOptions{})
	require.ErrorContains(t, err, "403")
}

func TestWalkAdaptiveErrorsWhenSmallestWindowIsFull(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	emitted := 0
	fetch := func(w timeWindow) ([]map[string]interface{}, bool, error) {
		return []map[string]interface{}{{"a": 1}}, true, nil
	}
	emit := func(rows []map[string]interface{}) error {
		emitted += len(rows)
		return nil
	}
	err := walkAdaptive(context.Background(), "t", start, start.Add(48*time.Hour), 24*time.Hour, 24*time.Hour, 1, fetch, emit)
	require.ErrorContains(t, err, "smallest window")
	assert.Zero(t, emitted)
}
