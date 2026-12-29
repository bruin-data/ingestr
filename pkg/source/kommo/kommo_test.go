package kommo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name          string
		uri           string
		wantSubdomain string
		wantToken     string
		wantErr       string
	}{
		{name: "valid", uri: "kommo://?subdomain=acme-1&api_token=tok", wantSubdomain: "acme-1", wantToken: "tok"},
		{name: "missing subdomain", uri: "kommo://?api_token=tok", wantErr: "subdomain is required"},
		{name: "missing token", uri: "kommo://?subdomain=acme", wantErr: "api_token is required"},
		{name: "full host", uri: "kommo://?subdomain=acme.kommo.com&api_token=tok", wantErr: "invalid subdomain"},
		{name: "host injection", uri: "kommo://?subdomain=evil.com%2F&api_token=tok", wantErr: "invalid subdomain"},
		{name: "wrong scheme", uri: "pipedrive://?subdomain=acme&api_token=tok", wantErr: "must start with kommo://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			subdomain, token, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if subdomain != tt.wantSubdomain || token != tt.wantToken {
				t.Fatalf("got %q, %q", subdomain, token)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	if len(supportedTables) != len(tables) {
		t.Fatalf("supportedTables has %d tables, tables has %d", len(supportedTables), len(tables))
	}
	for _, table := range supportedTables {
		if !isValidTable(table) {
			t.Errorf("%s should be valid", table)
		}
	}
	for _, table := range []string{"", "Leads", "lead", "customers"} {
		if isValidTable(table) {
			t.Errorf("%q should be invalid", table)
		}
	}
}

func TestGetTable(t *testing.T) {
	want := map[string]struct {
		keys, incrementalKey string
		strategy             config.IncrementalStrategy
	}{
		"leads":         {"id", "updated_at", config.StrategyMerge},
		"deleted_leads": {"id", "updated_at", config.StrategyMerge},
		"contacts":      {"id", "updated_at", config.StrategyMerge},
		"companies":     {"id", "updated_at", config.StrategyMerge},
		"tasks":         {"id", "updated_at", config.StrategyMerge},
		"events":        {"id", "created_at", config.StrategyMerge},
		"pipelines":     {"id", "", config.StrategyReplace},
		"users":         {"id", "", config.StrategyReplace},
		"custom_fields": {"entity_type,id", "", config.StrategyReplace},
	}
	s := NewKommoSource()
	for _, name := range supportedTables {
		tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		dt := tbl.(*source.DynamicSourceTable)
		w := want[name]
		if got := strings.Join(dt.TablePrimaryKeys, ","); got != w.keys {
			t.Errorf("%s: primary keys %s, want %s", name, got, w.keys)
		}
		if dt.TableIncrementalKey != w.incrementalKey || dt.TableStrategy != w.strategy {
			t.Errorf("%s: got %s on %q", name, dt.TableStrategy, dt.TableIncrementalKey)
		}
		if dt.TableIgnoresInterval != (w.strategy == config.StrategyReplace) {
			t.Errorf("%s: ignores interval = %v", name, dt.TableIgnoresInterval)
		}
	}
}

func TestGetTableRejectsInvalidSpecs(t *testing.T) {
	tests := map[string]string{
		"customers":                       "unsupported table",
		"leads?type=lead_added":           "only supported for events",
		"events?kind=lead_status_changed": "kind",
	}
	for name, wantErr := range tests {
		_, err := NewKommoSource().GetTable(context.Background(), source.TableRequest{Name: name})
		if err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("%s: err = %v, want it to contain %q", name, err, wantErr)
		}
	}
}

type mockKommo struct {
	t        *testing.T
	mu       sync.Mutex
	requests []*url.URL
	handle   func(path string, q url.Values) (status int, body string)
}

func (m *mockKommo) start() *KommoSource {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, r.URL)
		m.mu.Unlock()
		status, body := m.handle(r.URL.Path, r.URL.Query())
		w.Header().Set("Content-Type", "application/hal+json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	m.t.Cleanup(srv.Close)
	return &KommoSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL), httpclient.WithDisableRetry())}
}

func (m *mockKommo) query(i int) url.Values {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[i].Query()
}

func page(key string, hasNext bool, items ...string) string {
	links := `{"self":{"href":"https://acme.kommo.com/x"}}`
	if hasNext {
		links = `{"self":{"href":"https://acme.kommo.com/x"},"next":{"href":"https://acme.kommo.com/x?page=2"}}`
	}
	return fmt.Sprintf(`{"_page":1,"_links":%s,"_embedded":{%q:[%s]}}`, links, key, strings.Join(items, ","))
}

func collect(t *testing.T, s *KommoSource, table string, opts source.ReadOptions) (rows []map[string]string, batches int, err error) {
	t.Helper()
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := tbl.Read(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	for res := range ch {
		if res.Err != nil {
			err = res.Err
			continue
		}
		batches++
		rec := res.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]string{}
			for c, f := range rec.Schema().Fields() {
				col := rec.Column(c)
				if ext, ok := col.(array.ExtensionArray); ok {
					col = ext.Storage()
				}
				if !col.IsNull(i) {
					row[f.Name] = strings.Trim(col.ValueStr(i), `"`)
				}
			}
			rows = append(rows, row)
		}
		rec.Release()
	}
	return rows, batches, err
}

func ids(rows []map[string]string) string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row["id"])
	}
	return strings.Join(out, ",")
}

func interval(start, end int64) source.ReadOptions {
	s, e := time.Unix(start, 0), time.Unix(end, 0)
	return source.ReadOptions{IntervalStart: &s, IntervalEnd: &e}
}

func TestReadLeadsFollowsPagesAndAppliesTheIntervalEndLocally(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) {
		if q.Get("page") == "1" {
			return 200, page("leads", true, `{"id":1,"updated_at":100,"_links":{}}`, `{"id":2,"updated_at":200}`)
		}
		return 200, page("leads", false, `{"id":3,"updated_at":201}`, `{"id":4,"updated_at":150}`)
	}}
	rows, batches, err := collect(t, m.start(), "leads", interval(100, 200))
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(rows); got != "1,2,4" {
		t.Fatalf("ids = %s", got)
	}
	if batches != 2 {
		t.Fatalf("batches = %d, want one per page", batches)
	}
	if _, ok := rows[0]["_links"]; ok {
		t.Fatal("_links should be dropped")
	}
	q := m.query(0)
	if q.Get("filter[updated_at][from]") != "100" || q.Has("filter[updated_at][to]") {
		t.Fatalf("unexpected interval filter: %v", q)
	}
	if q.Get("order[id]") != "asc" || q.Get("limit") != "250" {
		t.Fatalf("unexpected paging params: %v", q)
	}
}

func TestReadDeletedLeadsKeepsOnlyTheFieldsTheAPIFills(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) {
		return 200, page("leads", false, `{"id":1,"name":null,"is_deleted":true,"updated_at":100}`)
	}}
	rows, _, err := collect(t, m.start(), "deleted_leads", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0]) != 3 || rows[0]["is_deleted"] != "true" {
		t.Fatalf("rows = %v", rows)
	}
	if got := m.query(0).Get("with"); got != "only_deleted" {
		t.Fatalf("with = %s", got)
	}
}

func TestReadEventsSendsAnInclusiveIntervalAndTypes(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) {
		if q.Has("filter[created_at][to]") && !q.Has("filter[created_at][from]") {
			return 400, `{"errors":{"key":"created_at","value":"Array"},"title":"Bad Request"}`
		}
		return 200, page("events", false, `{"id":"01a","type":"lead_added","created_at":100}`)
	}}
	s := m.start()
	if _, _, err := collect(t, s, "events?type=lead_added,lead_status_changed", interval(100, 200)); err != nil {
		t.Fatal(err)
	}
	q := m.query(0)
	if q.Get("filter[created_at][from]") != "100" || q.Get("filter[created_at][to]") != "201" {
		t.Fatalf("unexpected interval filter: %v", q)
	}
	if got := q.Get("filter[type]"); got != "lead_added,lead_status_changed" {
		t.Fatalf("filter[type] = %s", got)
	}

	if _, _, err := collect(t, s, "events", source.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	q = m.query(1)
	if !q.Has("filter[created_at][to]") || q.Get("filter[created_at][from]") != "0" || q.Has("filter[type]") {
		t.Fatalf("unexpected filters without an interval: %v", q)
	}
}

func TestReadCustomFieldsCoversEachEntity(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) {
		if path == "/companies/custom_fields" {
			return 204, ""
		}
		return 200, page("custom_fields", false, `{"id":7,"name":"City"}`)
	}}
	rows, _, err := collect(t, m.start(), "custom_fields", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0]["entity_type"] != "leads" || rows[1]["entity_type"] != "contacts" {
		t.Fatalf("rows = %v", rows)
	}
}

func TestReadEmptyTable(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) { return 204, "" }}
	rows, batches, err := collect(t, m.start(), "companies", source.ReadOptions{})
	if err != nil || len(rows) != 0 || batches != 0 {
		t.Fatalf("rows = %v, batches = %d, err = %v", rows, batches, err)
	}
}

func TestReadFailsOnUnusableResponses(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"http error", 401, `{"title":"Unauthorized"}`, "status 401"},
		{"missing items", 200, `{"_embedded":{}}`, "no _embedded.leads"},
		{"not json", 200, `<html>`, "failed to parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) { return tt.status, tt.body }}
			_, _, err := collect(t, m.start(), "leads", source.ReadOptions{})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), "leads page 1") {
				t.Fatalf("err = %v, want it to contain %q and the page", err, tt.wantErr)
			}
		})
	}
}

func TestReadSplitsBatchesByBytes(t *testing.T) {
	m := &mockKommo{t: t, handle: func(path string, q url.Values) (int, string) {
		return 200, page("users", false, `{"id":1}`, `{"id":2}`, `{"id":3}`)
	}}
	rows, batches, err := collect(t, m.start(), "users", source.ReadOptions{MaxBatchBytes: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ids(rows) != "1,2,3" || batches != 3 {
		t.Fatalf("ids = %s, batches = %d", ids(rows), batches)
	}
}

func TestNewClientSendsBearerToken(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	s := &KommoSource{client: newClient(srv.URL, "tok")}
	if _, _, err := s.fetchPage(context.Background(), "/leads", "leads", nil); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer tok" {
		t.Fatalf("Authorization = %q", auth)
	}
}

func TestJsonUseNumber(t *testing.T) {
	items, _, err := decodePage([]byte(page("leads", false, `{"id":9007199254740993}`)), "leads")
	if err != nil {
		t.Fatal(err)
	}
	if got := items[0]["id"].(json.Number).String(); got != "9007199254740993" {
		t.Fatalf("id = %s", got)
	}
}

func TestConvertTimestamps(t *testing.T) {
	item := map[string]any{"created_at": json.Number("1700000000"), "closed_at": nil, "price": json.Number("5")}
	if err := convertTimestamps(item); err != nil {
		t.Fatal(err)
	}
	if got := item["created_at"].(time.Time); !got.Equal(time.Unix(1700000000, 0)) || got.Location() != time.UTC {
		t.Fatalf("created_at = %v", got)
	}
	if item["closed_at"] != nil || item["price"] != json.Number("5") {
		t.Fatalf("other fields changed: %v", item)
	}
	if err := convertTimestamps(map[string]any{"created_at": json.Number("1.5")}); err == nil {
		t.Fatal("expected an error for a fractional timestamp")
	}
}
