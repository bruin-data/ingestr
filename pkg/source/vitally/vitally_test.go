package vitally

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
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
		name        string
		uri         string
		wantKey     string
		wantBaseURL string
		wantErr     string
	}{
		{name: "us default region", uri: "vitally://?api_key=sk_1&subdomain=acme", wantKey: "sk_1", wantBaseURL: "https://acme.rest.vitally.io/resources"},
		{name: "us explicit region", uri: "vitally://?api_key=sk_1&subdomain=acme&region=US", wantKey: "sk_1", wantBaseURL: "https://acme.rest.vitally.io/resources"},
		{name: "eu ignores subdomain", uri: "vitally://?api_key=sk_1&region=eu", wantKey: "sk_1", wantBaseURL: "https://rest.vitally-eu.io/resources"},
		{name: "missing api key", uri: "vitally://?subdomain=acme", wantErr: "api_key is required"},
		{name: "us without subdomain", uri: "vitally://?api_key=sk_1&region=us", wantErr: "subdomain is required"},
		{name: "unknown region", uri: "vitally://?api_key=sk_1&subdomain=acme&region=au", wantErr: "unsupported vitally region"},
		{name: "wrong scheme", uri: "attio://?api_key=sk_1&subdomain=acme", wantErr: "must start with vitally://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, baseURL, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if key != tt.wantKey || baseURL != tt.wantBaseURL {
				t.Fatalf("got (%q, %q), want (%q, %q)", key, baseURL, tt.wantKey, tt.wantBaseURL)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for table := range supportedTables {
		if !isValidTable(table) {
			t.Errorf("%s should be valid", table)
		}
	}
	for _, table := range []string{"", "Accounts", "messages", "npsResponses"} {
		if isValidTable(table) {
			t.Errorf("%q should be invalid", table)
		}
	}
}

func TestGetTableStrategies(t *testing.T) {
	mergeTables := map[string]bool{
		"accounts": true, "organizations": true, "users": true, "conversations": true, "notes": true,
		"tasks": true, "projects": true, "meetings": true, "nps_responses": true, "custom_object_instances": true,
	}
	s := NewVitallySource()
	for name := range supportedTables {
		tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		dt := tbl.(*source.DynamicSourceTable)
		wantStrategy := config.StrategyReplace
		if mergeTables[name] {
			wantStrategy = config.StrategyMerge
			if dt.TableIncrementalKey != "updatedAt" || dt.TableIgnoresInterval {
				t.Errorf("%s: incremental key %q, ignores interval %v", name, dt.TableIncrementalKey, dt.TableIgnoresInterval)
			}
		} else if !dt.TableIgnoresInterval {
			t.Errorf("%s: replace table must ignore the interval", name)
		}
		if dt.TableStrategy != wantStrategy {
			t.Errorf("%s: strategy %s, want %s", name, dt.TableStrategy, wantStrategy)
		}
	}
}

type mockVitally struct {
	t        *testing.T
	mu       sync.Mutex
	requests []*url.URL
	handle   func(path string, q url.Values) (status int, body any)
}

func (m *mockVitally) start() *VitallySource {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("sk_test:")) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.mu.Lock()
		m.requests = append(m.requests, r.URL)
		m.mu.Unlock()
		status, body := m.handle(strings.TrimPrefix(r.URL.Path, "/resources"), r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("RateLimit-Reset", "0")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	m.t.Cleanup(srv.Close)
	return &VitallySource{client: newClient(srv.URL+"/resources", "sk_test")}
}

func page(next string, rows ...map[string]any) map[string]any {
	var n any
	if next != "" {
		n = next
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	return map[string]any{"results": rows, "next": n}
}

func row(id, updatedAt string) map[string]any {
	return map[string]any{"id": id, "updatedAt": updatedAt, "traits": map[string]any{"plan": "pro"}}
}

func readAll(t *testing.T, s *VitallySource, table string, opts source.ReadOptions) []map[string]any {
	t.Helper()
	results, err := s.read(context.Background(), table, opts)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for res := range results {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		for i := 0; i < int(res.Batch.NumRows()); i++ {
			r := map[string]any{}
			for c, f := range res.Batch.Schema().Fields() {
				col := res.Batch.Column(c)
				if ext, ok := col.(array.ExtensionArray); ok {
					col = ext.Storage()
				}
				if col.IsNull(i) {
					continue
				}
				v := col.ValueStr(i)
				var str string
				if json.Unmarshal([]byte(v), &str) == nil {
					v = str
				}
				r[f.Name] = v
			}
			rows = append(rows, r)
		}
		res.Batch.Release()
	}
	return rows
}

func ids(rows []map[string]any) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprint(r["id"]))
	}
	return out
}

func mustTime(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestIncrementalReadStopsAtIntervalStartAndReadsArchived(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		if path != "/notes" || q.Get("sortBy") != "updatedAt" || q.Get("limit") != "100" {
			return http.StatusBadRequest, map[string]any{"error": "unexpected request " + path + "?" + q.Encode()}
		}
		switch {
		case q.Get("archived") == "true":
			return http.StatusOK, page("", row("archived-in", "2026-03-05T00:00:00.000Z"), row("archived-old", "2026-02-01T00:00:00.000Z"))
		case q.Get("from") == "":
			return http.StatusOK, page("cur2",
				row("too-new", "2026-04-02T00:00:00.000Z"),
				row("n1", "2026-03-20T10:00:00.123Z"))
		case q.Get("from") == "cur2":
			return http.StatusOK, page("cur3",
				row("n2", "2026-03-01T00:00:00.000Z"),
				row("old", "2026-02-28T23:59:59.999Z"),
				row("older-same-page", "2026-02-01T00:00:00.000Z"))
		}
		return http.StatusBadRequest, map[string]any{"error": "read past the interval start: from=" + q.Get("from")}
	}
	s := m.start()

	rows := readAll(t, s, "notes", source.ReadOptions{
		IntervalStart: mustTime("2026-03-01T00:00:00Z"),
		IntervalEnd:   mustTime("2026-04-01T00:00:00Z"),
	})

	got := ids(rows)
	want := []string{"n1", "n2", "archived-in"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ids = %v, want %v", got, want)
	}
	if len(m.requests) != 3 {
		t.Fatalf("requests = %d, want 3 (2 active pages, 1 archived page)", len(m.requests))
	}
	if !strings.Contains(fmt.Sprint(rows[0]["traits"]), `"plan":"pro"`) {
		t.Fatalf("nested traits should land as JSON, got %v", rows[0]["traits"])
	}
}

func TestFullReadSortsByCreatedAtAndKeepsTableParams(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		if path != "/accounts" || q.Get("sortBy") != "createdAt" || q.Get("status") != "activeOrChurned" || q.Has("archived") {
			return http.StatusBadRequest, map[string]any{"error": "unexpected request " + path + "?" + q.Encode()}
		}
		if q.Get("from") == "" {
			return http.StatusOK, page("next-page", row("a1", "2020-01-01T00:00:00.000Z"))
		}
		return http.StatusOK, page("", row("a2", "2026-01-01T00:00:00.000Z"))
	}
	s := m.start()

	got := ids(readAll(t, s, "accounts", source.ReadOptions{}))
	if strings.Join(got, ",") != "a1,a2" {
		t.Fatalf("ids = %v", got)
	}
}

func TestReplaceTableIgnoresIntervalAndOmitsSortBy(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		if path != "/admins" || q.Has("sortBy") {
			return http.StatusBadRequest, map[string]any{"error": "unexpected request " + path + "?" + q.Encode()}
		}
		return http.StatusOK, map[string]any{"results": []map[string]any{{"id": "ad1", "name": "Ann"}, {"id": "ad2", "updatedAt": "2001-01-01T00:00:00Z"}}, "next": nil, "atEnd": true}
	}
	s := m.start()

	got := ids(readAll(t, s, "admins", source.ReadOptions{IntervalStart: mustTime("2026-01-01T00:00:00Z")}))
	if strings.Join(got, ",") != "ad1,ad2" {
		t.Fatalf("ids = %v", got)
	}
}

func TestCustomObjectInstancesFanOut(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		switch path {
		case "/customObjects":
			if q.Get("from") == "" {
				return http.StatusOK, page("p2", map[string]any{"id": "co1"})
			}
			return http.StatusOK, page("", map[string]any{"id": "co2"})
		case "/customObjects/co1/instances":
			if q.Get("archived") == "true" {
				return http.StatusOK, page("", row("i1-archived", "2026-01-01T00:00:00Z"))
			}
			return http.StatusOK, page("", map[string]any{"id": "i1", "updatedAt": "2026-01-01T00:00:00Z", "customObjectId": "co1"})
		case "/customObjects/co2/instances":
			if q.Get("archived") == "true" {
				return http.StatusOK, page("")
			}
			return http.StatusOK, page("", row("i2", "2026-01-01T00:00:00Z"))
		}
		return http.StatusNotFound, map[string]any{"error": "not found " + path}
	}
	s := m.start()

	rows := readAll(t, s, "custom_object_instances", source.ReadOptions{})
	got := map[string]string{}
	for _, r := range rows {
		got[fmt.Sprint(r["id"])] = fmt.Sprint(r["customObjectId"])
	}
	want := map[string]string{"i1": "co1", "i1-archived": "co1", "i2": "co2"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("instances = %v, want %v", got, want)
	}
}

func TestCustomFieldsReadsEveryModel(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		switch path {
		case "/customObjects":
			return http.StatusOK, page("", map[string]any{"id": "co1"})
		case "/customFields":
			model := q.Get("model")
			if model == "customObjects" && q.Get("customObjectId") != "co1" {
				return http.StatusBadRequest, map[string]any{"error": "customObjectId is required"}
			}
			return http.StatusOK, []map[string]any{{"label": "Next step", "type": "textarea", "path": "vitally.custom." + model}}
		}
		return http.StatusNotFound, map[string]any{"error": "not found " + path}
	}
	s := m.start()

	rows := readAll(t, s, "custom_fields", source.ReadOptions{})
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%v/%v/%v", r["model"], r["customObjectId"], r["path"]))
	}
	sort.Strings(got)
	want := []string{
		"accounts/<nil>/vitally.custom.accounts",
		"conversations/<nil>/vitally.custom.conversations",
		"customObjects/co1/vitally.custom.customObjects",
		"notes/<nil>/vitally.custom.notes",
		"organizations/<nil>/vitally.custom.organizations",
		"projects/<nil>/vitally.custom.projects",
		"tasks/<nil>/vitally.custom.tasks",
		"team/<nil>/vitally.custom.team",
		"users/<nil>/vitally.custom.users",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("custom fields:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRetriesAfterRateLimit(t *testing.T) {
	m := &mockVitally{t: t}
	calls := 0
	m.handle = func(path string, q url.Values) (int, any) {
		calls++
		if calls == 1 {
			return http.StatusTooManyRequests, map[string]any{"error": "Too Many Requests"}
		}
		return http.StatusOK, page("", map[string]any{"id": "c1", "name": "Onboarding"})
	}
	s := m.start()

	got := ids(readAll(t, s, "note_categories", source.ReadOptions{}))
	if strings.Join(got, ",") != "c1" || calls != 2 {
		t.Fatalf("ids = %v after %d calls", got, calls)
	}
}

func TestRetryStrategyUsesRateLimitReset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("RateLimit-Reset", "3")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	resp, err := httpclient.New(httpclient.WithBaseURL(srv.URL), httpclient.WithDisableRetry()).R(context.Background()).Get("/")
	if err != nil {
		t.Fatal(err)
	}
	wait, _ := retryStrategy(resp, nil)
	if wait != 4*time.Second {
		t.Fatalf("wait = %s, want 4s (RateLimit-Reset + 1s)", wait)
	}
}

func TestByteCapSplitsPages(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		rows := make([]map[string]any, 0, 50)
		for i := 0; i < 50; i++ {
			rows = append(rows, map[string]any{"id": fmt.Sprint(i), "name": wide})
		}
		return http.StatusOK, page("", rows...)
	}
	s := m.start()

	results, err := s.read(context.Background(), "organizations", source.ReadOptions{MaxBatchBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	var batches, total int64
	for res := range results {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		batches++
		total += res.Batch.NumRows()
		res.Batch.Release()
	}
	if batches <= 1 || total != 50 {
		t.Fatalf("batches = %d rows = %d, want >1 batches and 50 rows", batches, total)
	}
}

func TestNPSResponsesReadsBothTargetsOnce(t *testing.T) {
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		if path != "/npsResponses" {
			return http.StatusNotFound, map[string]any{"error": "not found " + path}
		}
		switch q.Get("target") {
		case "accounts":
			return http.StatusOK, page("", row("shared", "2026-01-02T00:00:00Z"), row("acc-only", "2026-01-01T00:00:00Z"))
		case "organizations":
			return http.StatusOK, page("", row("org-only", "2026-01-03T00:00:00Z"), row("shared", "2026-01-02T00:00:00Z"))
		}
		return http.StatusBadRequest, map[string]any{"error": "target is required by this mock"}
	}
	s := m.start()

	got := ids(readAll(t, s, "nps_responses", source.ReadOptions{}))
	if strings.Join(got, ",") != "shared,acc-only,org-only" {
		t.Fatalf("ids = %v, want each response once", got)
	}
}

func TestReadStopsWhenConsumerCancels(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	m := &mockVitally{t: t}
	m.handle = func(path string, q url.Values) (int, any) {
		rows := make([]map[string]any, 0, 50)
		for i := 0; i < 50; i++ {
			rows = append(rows, map[string]any{"id": fmt.Sprint(i), "name": wide})
		}
		return http.StatusOK, page("", rows...)
	}
	s := m.start()

	ctx, cancel := context.WithCancel(context.Background())
	results, err := s.read(ctx, "organizations", source.ReadOptions{MaxBatchBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	// One row per batch fills the 8-slot channel long before 50 rows; a blocked send must give up on cancel.
	time.Sleep(200 * time.Millisecond)
	cancel()
	time.Sleep(200 * time.Millisecond)

	var rows int64
	for res := range results {
		if res.Batch != nil {
			rows += res.Batch.NumRows()
			res.Batch.Release()
		}
	}
	if rows >= 50 {
		t.Fatalf("read delivered all %d rows after cancellation; the send ignored ctx", rows)
	}
}
