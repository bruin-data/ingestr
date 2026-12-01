package avalara

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	testAccountID  = "1100012345"
	testLicenseKey = "test-license-key"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name             string
		uri              string
		wantBaseURL      string
		wantHistoryStart string
		wantErr          string
	}{
		{
			name:             "defaults to production",
			uri:              "avalara://?account_id=1100012345&license_key=KEY",
			wantBaseURL:      productionBaseURL,
			wantHistoryStart: defaultHistoryStart,
		},
		{
			name:             "explicit production",
			uri:              "avalara://?account_id=1100012345&license_key=KEY&environment=production",
			wantBaseURL:      productionBaseURL,
			wantHistoryStart: defaultHistoryStart,
		},
		{
			name:             "sandbox",
			uri:              "avalara://?account_id=1100012345&license_key=KEY&environment=sandbox",
			wantBaseURL:      sandboxBaseURL,
			wantHistoryStart: defaultHistoryStart,
		},
		{
			name:             "base_url overrides environment and trims trailing slash",
			uri:              "avalara://?account_id=1&license_key=KEY&environment=sandbox&base_url=http://127.0.0.1:8089/api/v2/",
			wantBaseURL:      "http://127.0.0.1:8089/api/v2",
			wantHistoryStart: defaultHistoryStart,
		},
		{
			name:             "history_start",
			uri:              "avalara://?account_id=1&license_key=KEY&history_start=2019-07-01",
			wantBaseURL:      productionBaseURL,
			wantHistoryStart: "2019-07-01",
		},
		{name: "wrong scheme", uri: "avatax://?account_id=1&license_key=KEY", wantErr: "must start with avalara://"},
		{name: "missing account_id", uri: "avalara://?license_key=KEY", wantErr: "account_id is required"},
		{name: "missing license_key", uri: "avalara://?account_id=1", wantErr: "license_key is required"},
		{name: "invalid environment", uri: "avalara://?account_id=1&license_key=KEY&environment=staging", wantErr: "must be 'production' or 'sandbox'"},
		{name: "environment is case sensitive", uri: "avalara://?account_id=1&license_key=KEY&environment=Sandbox", wantErr: "invalid environment"},
		{name: "relative base_url", uri: "avalara://?account_id=1&license_key=KEY&base_url=/api/v2", wantErr: "invalid base_url"},
		{name: "non-http base_url", uri: "avalara://?account_id=1&license_key=KEY&base_url=ftp://mock/api/v2", wantErr: "invalid base_url"},
		{name: "invalid history_start", uri: "avalara://?account_id=1&license_key=KEY&history_start=2019/07/01", wantErr: "invalid history_start"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseURI() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseURI() unexpected error: %v", err)
			}
			if cfg.baseURL != tt.wantBaseURL {
				t.Errorf("baseURL = %q, want %q", cfg.baseURL, tt.wantBaseURL)
			}
			if got := cfg.historyStart.Format(historyStartLayout); got != tt.wantHistoryStart {
				t.Errorf("historyStart = %q, want %q", got, tt.wantHistoryStart)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, name := range []string{"companies", "transactions", "nexus", "tax_codes", "items"} {
		if !isValidTable(name) {
			t.Errorf("isValidTable(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "Companies", "transaction", "taxcodes", "lines"} {
		if isValidTable(name) {
			t.Errorf("isValidTable(%q) = true, want false", name)
		}
	}
}

func TestGetTable(t *testing.T) {
	s := NewAvalaraSource()
	for name, tc := range tables {
		table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		if err != nil {
			t.Fatalf("GetTable(%q): %v", name, err)
		}
		dt := table.(*source.DynamicSourceTable)
		if got := dt.PrimaryKeys(); len(got) != 1 || got[0] != "id" {
			t.Errorf("%s primary keys = %v, want [id]", name, got)
		}
		if dt.Strategy() != tc.strategy {
			t.Errorf("%s strategy = %s, want %s", name, dt.Strategy(), tc.strategy)
		}
		if dt.IgnoresInterval() != (tc.strategy == config.StrategyReplace) {
			t.Errorf("%s IgnoresInterval = %v", name, dt.IgnoresInterval())
		}
	}

	tx, _ := s.GetTable(context.Background(), source.TableRequest{Name: "transactions"})
	if tx.Strategy() != config.StrategyMerge || tx.IncrementalKey() != "modifiedDate" {
		t.Errorf("transactions = %s on %q, want merge on modifiedDate", tx.Strategy(), tx.IncrementalKey())
	}

	for name, tc := range tables {
		table, _ := s.GetTable(context.Background(), source.TableRequest{Name: name})
		sch, err := table.GetSchema(context.Background())
		if tc.strategy != config.StrategyReplace {
			if err == nil {
				t.Errorf("%s: expected no fallback schema for %s", name, tc.strategy)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: empty-extract fallback schema: %v", name, err)
		}
		seen := map[string]bool{}
		for _, c := range sch.Columns {
			if seen[c.Name] {
				t.Errorf("%s: duplicate fallback column %q", name, c.Name)
			}
			seen[c.Name] = true
		}
		for _, want := range []string{"id", "modifiedDate", "createdDate"} {
			if !seen[want] {
				t.Errorf("%s: fallback schema is missing %q", name, want)
			}
		}
		if sch.Columns[0].Name != "id" || !sch.Columns[0].IsPrimaryKey || sch.Columns[0].Nullable {
			t.Errorf("%s: first fallback column = %+v, want non-null PK id", name, sch.Columns[0])
		}
	}

	if _, err := s.GetTable(context.Background(), source.TableRequest{Name: "lines"}); err == nil {
		t.Error("expected error for unsupported table")
	}
}

func TestTransactionsFilter(t *testing.T) {
	history := time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2024, 3, 1, 10, 30, 0, 0, time.UTC)
	end := time.Date(2024, 3, 2, 0, 0, 0, 0, time.FixedZone("EST", -5*3600))

	tests := []struct {
		name       string
		start, end *time.Time
		want       string
	}{
		{
			name: "no interval still bounds date and modifiedDate",
			want: "date ge 2018-01-01 and modifiedDate ge 2018-01-01T00:00:00Z",
		},
		{
			name:  "start only",
			start: &start,
			want:  "date ge 2018-01-01 and modifiedDate ge 2024-03-01T10:30:00Z",
		},
		{
			name:  "start and end, end converted to UTC",
			start: &start,
			end:   &end,
			want:  "date ge 2018-01-01 and modifiedDate ge 2024-03-01T10:30:00Z and modifiedDate le 2024-03-02T05:00:00Z",
		},
		{
			name:  "fractional bounds widen to whole seconds",
			start: ptrTime(time.Date(2024, 3, 1, 12, 0, 0, 500_000_000, time.UTC)),
			end:   ptrTime(time.Date(2024, 3, 1, 12, 0, 0, 500_000_000, time.UTC)),
			want:  "date ge 2018-01-01 and modifiedDate ge 2024-03-01T12:00:00Z and modifiedDate le 2024-03-01T12:00:01Z",
		},
		{
			name:  "zero times treated as unset",
			start: &time.Time{},
			end:   &time.Time{},
			want:  "date ge 2018-01-01 and modifiedDate ge 2018-01-01T00:00:00Z",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := transactionsFilter(history, tt.start, tt.end); got != tt.want {
				t.Errorf("transactionsFilter() = %q, want %q", got, tt.want)
			}
		})
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestEscapeCode(t *testing.T) {
	tests := map[string]string{
		"DEFAULT":       "DEFAULT",
		"ACME/WEST":     "ACME_-ava2f-_WEST",
		"A+B":           "A_-ava2b-_B",
		"WHY?":          "WHY_-ava3f-_",
		"100%":          "100_-ava25-_",
		"NO#1":          "NO_-ava23-_1",
		"Acme Holdings": "Acme%20Holdings",
	}
	for in, want := range tests {
		if got := escapeCode(in); got != want {
			t.Errorf("escapeCode(%q) = %q, want %q", in, got, want)
		}
	}
}

// mockAvaTax serves FetchResult pages from fixed record sets, honoring $top/$skip like AvaTax does.
type mockAvaTax struct {
	t        *testing.T
	mu       sync.Mutex
	requests []*http.Request
	data     map[string][]map[string]interface{}
	maxTop   int
	before   func(w http.ResponseWriter, r *http.Request) bool
}

func newMockAvaTax(t *testing.T, data map[string][]map[string]interface{}) (*mockAvaTax, *httptest.Server) {
	m := &mockAvaTax{t: t, data: data, maxTop: maxPageSize}
	srv := httptest.NewServer(m)
	t.Cleanup(srv.Close)
	return m, srv
}

func (m *mockAvaTax) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.requests = append(m.requests, r.Clone(context.Background()))
	m.mu.Unlock()

	if m.before != nil && m.before(w, r) {
		return
	}

	records, ok := m.data[r.URL.EscapedPath()]
	if !ok {
		writeAvaTaxError(w, http.StatusNotFound, "EntityNotFoundError", "path not found: "+r.URL.EscapedPath(), 0)
		return
	}

	q := r.URL.Query()
	top, _ := strconv.Atoi(q.Get("$top"))
	skip, _ := strconv.Atoi(q.Get("$skip"))
	if top <= 0 || top > m.maxTop {
		top = m.maxTop
	}
	end := min(skip+top, len(records))
	page := []map[string]interface{}{}
	if skip < len(records) {
		page = records[skip:end]
	}
	resp := map[string]interface{}{"@recordsetCount": len(records), "value": page}
	if end < len(records) {
		resp["@nextLink"] = fmt.Sprintf("%s?$top=%d&$skip=%d", r.URL.Path, top, end)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *mockAvaTax) requestsTo(path string) []*http.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*http.Request
	for _, r := range m.requests {
		if r.URL.EscapedPath() == path {
			out = append(out, r)
		}
	}
	return out
}

func writeAvaTaxError(w http.ResponseWriter, status int, code, message string, number int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"error": map[string]interface{}{
			"code":    code,
			"message": message,
			"target":  "HttpRequest",
			"details": []map[string]interface{}{{
				"code":        code,
				"number":      number,
				"message":     message,
				"description": message,
				"faultCode":   "Client",
				"helpLink":    "http://developer.avalara.com/avatax/errors/" + code,
				"severity":    "Error",
			}},
		},
	})
}

func records(n int, mk func(i int) map[string]interface{}) []map[string]interface{} {
	out := make([]map[string]interface{}, n)
	for i := range out {
		out[i] = mk(i)
	}
	return out
}

func newTestSource(baseURL string) *AvalaraSource {
	s := &AvalaraSource{
		client:       newClient(baseURL, testAccountID, testLicenseKey),
		historyStart: time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	s.client.Resty().SetRetryWaitTime(5 * time.Millisecond).SetRetryMaxWaitTime(20 * time.Millisecond)
	return s
}

func readAll(t *testing.T, s *AvalaraSource, table string, opts source.ReadOptions) ([]map[string]interface{}, int, error) {
	t.Helper()
	results, err := s.read(context.Background(), table, opts)
	if err != nil {
		return nil, 0, err
	}
	var rows []map[string]interface{}
	batches := 0
	for res := range results {
		if res.Err != nil {
			return rows, batches, res.Err
		}
		batches++
		data, err := res.Batch.MarshalJSON()
		res.Batch.Release()
		if err != nil {
			t.Fatalf("marshal batch: %v", err)
		}
		var batchRows []map[string]interface{}
		if err := json.Unmarshal(data, &batchRows); err != nil {
			t.Fatalf("unmarshal batch: %v", err)
		}
		rows = append(rows, batchRows...)
	}
	return rows, batches, nil
}

func TestBasicAuthAndClientHeader(t *testing.T) {
	m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/companies": {{"id": 1, "companyCode": "DEFAULT"}},
	})

	rows, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "companies", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}

	req := m.requestsTo("/api/v2/companies")[0]
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(testAccountID+":"+testLicenseKey))
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	if got := req.Header.Get("X-Avalara-Client"); got != clientHeader {
		t.Errorf("X-Avalara-Client = %q, want %q", got, clientHeader)
	}
}

func TestTopSkipPaginationToLastPage(t *testing.T) {
	m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/items": records(2500, func(i int) map[string]interface{} {
			return map[string]interface{}{"id": i + 1, "itemCode": fmt.Sprintf("SKU-%d", i+1), "companyId": 1}
		}),
	})

	rows, batches, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "items", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2500 || batches != 3 {
		t.Fatalf("got %d rows in %d batches, want 2500 in 3", len(rows), batches)
	}

	reqs := m.requestsTo("/api/v2/items")
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3 (no request past the last page)", len(reqs))
	}
	for i, r := range reqs {
		q := r.URL.Query()
		if q.Get("$top") != "1000" || q.Get("$skip") != strconv.Itoa(i*1000) || q.Get("$orderBy") != "id ASC" {
			t.Errorf("request %d: $top=%q $skip=%q $orderBy=%q", i, q.Get("$top"), q.Get("$skip"), q.Get("$orderBy"))
		}
	}
	if rows[0]["id"] != "1" || rows[2499]["id"] != "2500" {
		t.Errorf("first/last ids = %#v/%#v", rows[0]["id"], rows[2499]["id"])
	}
}

func TestPaginationWhenServerCapsPageSize(t *testing.T) {
	m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/nexus": records(7, func(i int) map[string]interface{} {
			return map[string]interface{}{"id": i + 1, "region": "WA"}
		}),
	})
	m.maxTop = 3

	rows, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "nexus", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 7 {
		t.Fatalf("got %d rows, want 7", len(rows))
	}
	var skips []string
	for _, r := range m.requestsTo("/api/v2/nexus") {
		skips = append(skips, r.URL.Query().Get("$skip"))
	}
	if strings.Join(skips, ",") != "0,3,6" {
		t.Errorf("$skip sequence = %v, want 0,3,6", skips)
	}
}

func TestTransactionsPerCompanyWithFilters(t *testing.T) {
	tx := func(company, n int) []map[string]interface{} {
		return records(n, func(i int) map[string]interface{} {
			return map[string]interface{}{
				"id":           company*1000 + i,
				"companyId":    company,
				"code":         fmt.Sprintf("INV-%d-%d", company, i),
				"date":         "2024-03-01",
				"modifiedDate": "2024-03-01T12:00:00",
				"lines":        []map[string]interface{}{{"id": 1, "details": []map[string]interface{}{{"id": 9, "rate": 0.065}}}},
				"summary":      []map[string]interface{}{{"jurisName": "WASHINGTON", "tax": 6.5}},
			}
		})
	}
	m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/companies": {
			{"id": 1, "companyCode": "DEFAULT"},
			{"id": 2, "companyCode": "ACME/WEST"},
			{"id": 3, "companyCode": "Acme Holdings"},
		},
		"/api/v2/companies/DEFAULT/transactions":           tx(1, 1001),
		"/api/v2/companies/ACME_-ava2f-_WEST/transactions": tx(2, 2),
		"/api/v2/companies/Acme%20Holdings/transactions":   {},
	})

	start := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 3, 2, 0, 0, 0, 0, time.UTC)
	rows, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "transactions", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1003 {
		t.Fatalf("got %d transactions, want 1003", len(rows))
	}

	wantFilter := "date ge 2015-01-01 and modifiedDate ge 2024-03-01T00:00:00Z and modifiedDate le 2024-03-02T00:00:00Z"
	perCompany := map[string]int{
		"/api/v2/companies/DEFAULT/transactions":           2,
		"/api/v2/companies/ACME_-ava2f-_WEST/transactions": 1,
		"/api/v2/companies/Acme%20Holdings/transactions":   1,
	}
	total := 0
	for path, wantReqs := range perCompany {
		reqs := m.requestsTo(path)
		if len(reqs) != wantReqs {
			t.Errorf("%s: %d requests, want %d", path, len(reqs), wantReqs)
		}
		for _, r := range reqs {
			q := r.URL.Query()
			if q.Get("$filter") != wantFilter {
				t.Errorf("%s: $filter = %q, want %q", path, q.Get("$filter"), wantFilter)
			}
			if q.Get("$include") != "Lines,Details,Summary" {
				t.Errorf("%s: $include = %q", path, q.Get("$include"))
			}
		}
		total += len(reqs)
	}
	for _, r := range m.requests {
		if strings.HasSuffix(r.URL.Path, "/transactions") {
			total--
		}
	}
	if total != 0 {
		t.Errorf("unexpected transactions requests outside the listed companies")
	}

	lines, ok := rows[0]["lines"].(string)
	if !ok || !strings.Contains(lines, `"rate":0.065`) {
		t.Errorf("lines should pass through as JSON with nested details, got %#v", rows[0]["lines"])
	}
}

func TestTransactionsWithoutIntervalStillFilterDateAndModifiedDate(t *testing.T) {
	m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/companies":                      {{"id": 1, "companyCode": "DEFAULT"}},
		"/api/v2/companies/DEFAULT/transactions": {{"id": 1, "modifiedDate": "2024-03-01T12:00:00"}},
	})

	if _, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "transactions", source.ReadOptions{}); err != nil {
		t.Fatal(err)
	}
	f := m.requestsTo("/api/v2/companies/DEFAULT/transactions")[0].URL.Query().Get("$filter")
	if f != "date ge 2015-01-01 and modifiedDate ge 2015-01-01T00:00:00Z" {
		t.Errorf("$filter = %q", f)
	}
}

func TestEmptyResults(t *testing.T) {
	for _, table := range []string{"companies", "nexus", "tax_codes", "items", "transactions"} {
		t.Run(table, func(t *testing.T) {
			m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
				"/api/v2/companies": {},
				"/api/v2/nexus":     {},
				"/api/v2/taxcodes":  {},
				"/api/v2/items":     {},
			})
			rows, batches, err := readAll(t, newTestSource(srv.URL+"/api/v2"), table, source.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 || batches != 0 {
				t.Errorf("got %d rows in %d batches, want none", len(rows), batches)
			}
			if len(m.requests) != 1 {
				t.Errorf("got %d requests, want 1", len(m.requests))
			}
		})
	}

	t.Run("company without transactions", func(t *testing.T) {
		_, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
			"/api/v2/companies":                      {{"id": 1, "companyCode": "DEFAULT"}},
			"/api/v2/companies/DEFAULT/transactions": {},
		})
		rows, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "transactions", source.ReadOptions{})
		if err != nil || len(rows) != 0 {
			t.Fatalf("rows=%d err=%v, want 0 rows and no error", len(rows), err)
		}
	})
}

func TestRateLimitBackoff(t *testing.T) {
	tests := []struct {
		name   string
		status int
		header string
	}{
		{name: "429 with RateLimitExceededError", status: http.StatusTooManyRequests},
		{name: "429 with Retry-After", status: http.StatusTooManyRequests, header: "1"},
		{name: "1723 envelope with a non-429 status", status: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
				"/api/v2/taxcodes": {{"id": 1, "taxCode": "P0000000"}},
			})
			var calls int
			m.before = func(w http.ResponseWriter, r *http.Request) bool {
				calls++
				if calls > 2 {
					return false
				}
				if tt.header != "" {
					w.Header().Set("Retry-After", tt.header)
				}
				writeAvaTaxError(w, tt.status, rateLimitErrorCode, "The request has exceeded the maximum number of concurrent transactions.", 1723)
				return true
			}

			began := time.Now()
			rows, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "tax_codes", source.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || calls != 3 {
				t.Fatalf("rows=%d calls=%d, want 1 row after 3 calls", len(rows), calls)
			}
			if tt.header != "" && time.Since(began) < 2*time.Second {
				t.Errorf("Retry-After: %s not honored, finished in %v", tt.header, time.Since(began))
			}
		})
	}

	t.Run("gives up after the retry budget", func(t *testing.T) {
		m, srv := newMockAvaTax(t, nil)
		var calls int
		m.before = func(w http.ResponseWriter, r *http.Request) bool {
			calls++
			writeAvaTaxError(w, http.StatusTooManyRequests, rateLimitErrorCode, "The request has exceeded the maximum number of concurrent transactions.", 1723)
			return true
		}
		_, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "companies", source.ReadOptions{})
		if err == nil || !strings.Contains(err.Error(), "status 429") || !strings.Contains(err.Error(), rateLimitErrorCode) {
			t.Fatalf("err = %v, want a 429 RateLimitExceededError", err)
		}
		if calls != retryCount+1 {
			t.Errorf("calls = %d, want %d", calls, retryCount+1)
		}
	})
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		wantCalls int
		wantErr   []string
	}{
		{
			name:      "401 AvaTax envelope",
			status:    http.StatusUnauthorized,
			body:      `{"error":{"code":"AuthenticationException","message":"Authentication failed.","target":"HttpRequest","details":[{"code":"AuthenticationException","number":34,"message":"Authentication failed.","description":"Missing authentication or unable to authenticate the user or the account.","faultCode":"Client","severity":"Error"}]}}`,
			wantCalls: 1,
			wantErr:   []string{"status 401", "AuthenticationException: Authentication failed.", "unable to authenticate"},
		},
		{
			name:      "400 invalid filter",
			status:    http.StatusBadRequest,
			body:      `{"error":{"code":"InvalidQueryField","message":"Unable to parse filter.","target":"IncorrectData","details":[{"code":"InvalidQueryField","number":64,"message":"Unable to parse filter.","description":"The field named 'modifiedDate' could not be found.","severity":"Error"}]}}`,
			wantCalls: 1,
			wantErr:   []string{"status 400", "InvalidQueryField", "'modifiedDate' could not be found"},
		},
		{
			name:      "404 problem details",
			status:    http.StatusNotFound,
			body:      `{"type":"https://tools.ietf.org/html/rfc7231#section-6.5.4","title":"Not Found","status":404,"detail":"Company not found"}`,
			wantCalls: 1,
			wantErr:   []string{"status 404", "Not Found Company not found"},
		},
		{
			name:      "500 is retried then reported",
			status:    http.StatusInternalServerError,
			body:      `{"error":{"code":"UnhandledException","message":"An unhandled exception occurred.","target":"Unknown","details":[]}}`,
			wantCalls: retryCount + 1,
			wantErr:   []string{"status 500", "UnhandledException"},
		},
		{
			name:      "503 non-JSON body",
			status:    http.StatusServiceUnavailable,
			body:      "<html>Service Unavailable</html>",
			wantCalls: retryCount + 1,
			wantErr:   []string{"status 503", "<html>Service Unavailable</html>"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, srv := newMockAvaTax(t, nil)
			var calls int
			m.before = func(w http.ResponseWriter, r *http.Request) bool {
				calls++
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
				return true
			}
			_, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "nexus", source.ReadOptions{})
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range append(tt.wantErr, "avalara nexus") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if calls != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}

	t.Run("transactions error names the company", func(t *testing.T) {
		m, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
			"/api/v2/companies": {{"id": 1, "companyCode": "DEFAULT"}},
		})
		m.before = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/transactions") {
				return false
			}
			writeAvaTaxError(w, http.StatusForbidden, "PermissionRequired", "The operation requires AvaTaxPro.", 125)
			return true
		}
		_, _, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "transactions", source.ReadOptions{})
		if err == nil || !strings.Contains(err.Error(), "transactions for company DEFAULT") || !strings.Contains(err.Error(), "status 403") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestIsConcurrencyLimitError(t *testing.T) {
	envelope := func(code string, number int) string {
		return fmt.Sprintf(`{"error":{"code":"%s","message":"m","details":[{"code":"%s","number":%d}]}}`, code, code, number)
	}
	tests := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"400 with RateLimitExceededError", 400, envelope(rateLimitErrorCode, 1723), true},
		{"400 with detail number 1723 only", 400, `{"error":{"code":"RateLimitExceededError_Wrapper","details":[{"code":"Other","number":1723}]}}`, true},
		{"400 other error", 400, envelope("InvalidQueryField", 64), false},
		{"400 non-JSON mentioning the code", 400, "RateLimitExceededError", false},
		{"429 left to the default condition", 429, envelope(rateLimitErrorCode, 1723), false},
		{"200", 200, `{"value":[]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()
			resp, err := httpclient.New(httpclient.WithBaseURL(srv.URL), httpclient.WithDisableRetry()).R(context.Background()).Get("/")
			if err != nil {
				t.Fatal(err)
			}
			if got := isConcurrencyLimitError(resp, nil); got != tt.want {
				t.Errorf("isConcurrencyLimitError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	_, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/companies": records(50, func(i int) map[string]interface{} {
			return map[string]interface{}{"id": i, "name": wide}
		}),
	})

	_, offBatches, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "companies", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rows, onBatches, err := readAll(t, newTestSource(srv.URL+"/api/v2"), "companies", source.ReadOptions{MaxBatchBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if offBatches != 1 || onBatches <= 1 || len(rows) != 50 {
		t.Fatalf("batches off=%d on=%d rows=%d, want 1, >1, 50", offBatches, onBatches, len(rows))
	}
}

func TestLargeIDPrecision(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"@recordsetCount":1,"value":[{"id":9007199254740993,"code":"INV-1"}]}`))
	}))
	defer srv.Close()

	results, err := newTestSource(srv.URL).read(context.Background(), "items", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for res := range results {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		data, _ := res.Batch.MarshalJSON()
		res.Batch.Release()
		if !strings.Contains(string(data), "9007199254740993") {
			t.Errorf("id lost precision: %s", data)
		}
	}
}

func TestContextCancellation(t *testing.T) {
	_, srv := newMockAvaTax(t, map[string][]map[string]interface{}{
		"/api/v2/items": records(10, func(i int) map[string]interface{} { return map[string]interface{}{"id": i} }),
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results, err := newTestSource(srv.URL+"/api/v2").read(ctx, "items", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var gotErr error
	for res := range results {
		if res.Err != nil {
			gotErr = res.Err
		}
	}
	if gotErr == nil {
		t.Fatal("expected a context error")
	}
}
