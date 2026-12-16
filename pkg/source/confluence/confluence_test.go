package confluence

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/atlassian"
)

func TestMain(m *testing.M) {
	retryWait, retryMaxWait = time.Millisecond, 5*time.Millisecond
	os.Exit(m.Run())
}

var testCreds = confluenceCredentials{email: "bot@example.com", apiToken: "tok"}

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		want    confluenceCredentials
		wantErr string
	}{
		{
			name: "full domain",
			uri:  "confluence://acme.atlassian.net?email=a@b.com&api_token=tok",
			want: confluenceCredentials{domain: "acme.atlassian.net", email: "a@b.com", apiToken: "tok"},
		},
		{
			name: "bare site name gets atlassian.net",
			uri:  "confluence://acme?email=a@b.com&api_token=tok&cloud_id=abc&body_format=storage",
			want: confluenceCredentials{domain: "acme.atlassian.net", email: "a@b.com", apiToken: "tok", cloudID: "abc", bodyFormat: "storage"},
		},
		{
			name: "base_url without domain, trailing /wiki stripped",
			uri:  "confluence://?email=a@b.com&api_token=tok&base_url=http://127.0.0.1:8080/wiki/&body_format=atlas_doc_format",
			want: confluenceCredentials{email: "a@b.com", apiToken: "tok", baseURL: "http://127.0.0.1:8080", bodyFormat: "atlas_doc_format"},
		},
		{name: "wrong scheme", uri: "jira://acme?email=a&api_token=b", wantErr: "must start with confluence://"},
		{name: "missing domain", uri: "confluence://?email=a&api_token=b", wantErr: "domain is required"},
		{name: "missing email", uri: "confluence://acme?api_token=b", wantErr: "email query parameter is required"},
		{name: "missing token", uri: "confluence://acme?email=a", wantErr: "api_token query parameter is required"},
		{name: "bad body format", uri: "confluence://acme?email=a&api_token=b&body_format=view", wantErr: "invalid body_format"},
		{name: "bad base_url", uri: "confluence://acme?email=a&api_token=b&base_url=ftp://x", wantErr: "base_url must be an http(s) URL"},
		{name: "base_url with cloud_id", uri: "confluence://acme?email=a&api_token=b&base_url=http://x&cloud_id=c", wantErr: "cannot be used together"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, table := range supportedTables {
		if !isValidTable(table) {
			t.Errorf("%s should be valid", table)
		}
	}
	for _, table := range []string{"", "Pages", "comments", "page_versions:x"} {
		if isValidTable(table) {
			t.Errorf("%q should be invalid", table)
		}
	}
}

func TestGetTableStrategies(t *testing.T) {
	s := NewConfluenceSource()
	tests := map[string]struct {
		pks      []string
		incKey   string
		strategy config.IncrementalStrategy
	}{
		"spaces":          {[]string{"id"}, "", config.StrategyReplace},
		"labels":          {[]string{"id"}, "", config.StrategyReplace},
		"users":           {[]string{"accountId"}, "", config.StrategyReplace},
		"pages":           {[]string{"id"}, "lastModifiedAt", config.StrategyMerge},
		"blogposts":       {[]string{"id"}, "lastModifiedAt", config.StrategyMerge},
		"footer_comments": {[]string{"id"}, "lastModifiedAt", config.StrategyMerge},
		"page_versions":   {[]string{"page_id", "number"}, "createdAt", config.StrategyMerge},
	}
	for name, want := range tests {
		table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		dt := table.(*source.DynamicSourceTable)
		if strings.Join(dt.TablePrimaryKeys, ",") != strings.Join(want.pks, ",") || dt.TableIncrementalKey != want.incKey || dt.TableStrategy != want.strategy {
			t.Errorf("%s: got pks=%v inc=%q strategy=%s", name, dt.TablePrimaryKeys, dt.TableIncrementalKey, dt.TableStrategy)
		}
		if dt.TableIgnoresInterval != (want.strategy == config.StrategyReplace) {
			t.Errorf("%s: TableIgnoresInterval=%v", name, dt.TableIgnoresInterval)
		}
	}
	if _, err := s.GetTable(context.Background(), source.TableRequest{Name: "nope"}); err == nil {
		t.Fatal("expected error for unknown table")
	}
}

func TestBuildCQL(t *testing.T) {
	start := time.Date(2024, 3, 10, 12, 30, 0, 0, time.UTC)
	end := time.Date(2024, 3, 12, 0, 0, 0, 0, time.FixedZone("x", 3600))

	got := buildCQL("page", &start, &end)
	want := `type = page AND lastmodified >= "2024-03-09 12:30" AND lastmodified <= "2024-03-12 23:00" ORDER BY lastmodified ASC`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got := buildCQL("blogpost", nil, &end); got != `type = blogpost AND lastmodified <= "2024-03-12 23:00" ORDER BY lastmodified ASC` {
		t.Fatalf("unexpected end-only CQL: %s", got)
	}
}

func TestResolveNext(t *testing.T) {
	tests := []struct {
		root, next, want string
	}{
		{"https://acme.atlassian.net", "/wiki/api/v2/pages?cursor=abc", "https://acme.atlassian.net/wiki/api/v2/pages?cursor=abc"},
		{"https://acme.atlassian.net", "/rest/api/content/search?cql=type%3Dpage&cursor=x", "https://acme.atlassian.net/wiki/rest/api/content/search?cql=type%3Dpage&cursor=x"},
		{"https://api.atlassian.com/ex/confluence/cid", "/wiki/api/v2/pages?cursor=abc", "https://api.atlassian.com/ex/confluence/cid/wiki/api/v2/pages?cursor=abc"},
		{"https://api.atlassian.com/ex/confluence/cid", "https://acme.atlassian.net/wiki/api/v2/pages?cursor=abc", "https://api.atlassian.com/ex/confluence/cid/wiki/api/v2/pages?cursor=abc"},
		{"http://127.0.0.1:9", "http://127.0.0.1:9/wiki/api/v2/spaces?cursor=z", "http://127.0.0.1:9/wiki/api/v2/spaces?cursor=z"},
	}
	for _, tt := range tests {
		s := &ConfluenceSource{rootURL: tt.root}
		got, err := s.resolveNext(tt.next)
		if err != nil || got != tt.want {
			t.Errorf("resolveNext(%q, %q) = %q, %v; want %q", tt.root, tt.next, got, err, tt.want)
		}
	}
}

func TestJsonUseNumber(t *testing.T) {
	var v map[string]any
	if err := jsonUseNumber([]byte(`{"id": 98765432109876543}`), &v); err != nil {
		t.Fatal(err)
	}
	if stringValue(v["id"]) != "98765432109876543" {
		t.Fatalf("lost precision: %v", v["id"])
	}
}

// --- httptest helpers ---

type recordedRequest struct {
	path  string
	query url.Values
	auth  string
}

type mockAPI struct {
	t        *testing.T
	mu       sync.Mutex
	requests []recordedRequest
	routes   map[string]http.HandlerFunc
	srv      *httptest.Server
}

func newMockAPI(t *testing.T) *mockAPI {
	m := &mockAPI{t: t, routes: map[string]http.HandlerFunc{}}
	m.routes["/wiki/rest/api/user/current"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"type": "known", "accountId": "me"})
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, recordedRequest{path: r.URL.Path, query: r.URL.Query(), auth: r.Header.Get("Authorization")})
		h, ok := m.routes[r.URL.Path]
		m.mu.Unlock()
		if !ok {
			t.Errorf("unexpected request %s", r.URL.String())
			w.WriteHeader(http.StatusNotFound)
			return
		}
		h(w, r)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockAPI) requestsTo(path string) []recordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []recordedRequest
	for _, r := range m.requests {
		if r.path == path {
			out = append(out, r)
		}
	}
	return out
}

func (m *mockAPI) source(t *testing.T, bodyFormat string) *ConfluenceSource {
	t.Helper()
	s := &ConfluenceSource{bodyFormat: bodyFormat}
	if err := s.connectTo(context.Background(), m.srv.URL, testCreds); err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// cursorPages serves rows in pages of `size`, linking pages the way the v2 docs describe: a relative
// Link header (rel="next") plus _links.next. headerOnly/bodyOnly drop one of the two.
func cursorPages(rows []map[string]any, size int, linkStyle string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		offset := 0
		if c := r.URL.Query().Get("cursor"); c != "" {
			raw, _ := base64.RawURLEncoding.DecodeString(c)
			offset, _ = strconv.Atoi(string(raw))
		}
		end := min(offset+size, len(rows))
		links := map[string]any{"base": "https://acme.atlassian.net/wiki"}
		if end < len(rows) {
			q := r.URL.Query()
			q.Set("cursor", base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end))))
			next := r.URL.Path + "?" + q.Encode()
			if linkStyle != "bodyOnly" {
				w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <https://acme.atlassian.net/wiki>; rel="base"`, next))
			}
			if linkStyle != "headerOnly" {
				links["next"] = next
			}
		}
		writeJSON(w, map[string]any{"results": rows[offset:end], "_links": links})
	}
}

func readAll(t *testing.T, s *ConfluenceSource, table string, opts source.ReadOptions) ([]map[string]any, error) {
	t.Helper()
	ch, err := s.read(context.Background(), table, opts)
	if err != nil {
		return nil, err
	}
	var rows []map[string]any
	var readErr error
	for res := range ch {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		for i := 0; i < int(res.Batch.NumRows()); i++ {
			row := map[string]any{}
			for c := 0; c < int(res.Batch.NumCols()); c++ {
				if v := res.Batch.Column(c).GetOneForMarshal(i); v != nil {
					row[res.Batch.ColumnName(c)] = strings.Trim(fmt.Sprint(v), `"`)
				}
			}
			rows = append(rows, row)
		}
		res.Batch.Release()
	}
	return rows, readErr
}

func page(id int, modified time.Time, withBody bool) map[string]any {
	p := map[string]any{
		"id":       strconv.Itoa(id),
		"status":   "current",
		"title":    fmt.Sprintf("Page %d", id),
		"spaceId":  "100",
		"authorId": "acc-1",
		"version":  map[string]any{"number": 1, "createdAt": modified.UTC().Format("2006-01-02T15:04:05.000Z"), "authorId": "acc-1"},
	}
	if withBody {
		p["body"] = map[string]any{"storage": map[string]any{"representation": "storage", "value": fmt.Sprintf("<p>body %d</p>", id)}}
	}
	return p
}

func idsOf(rows []map[string]any, col string) []string {
	var out []string
	for _, r := range rows {
		out = append(out, fmt.Sprint(r[col]))
	}
	sort.Strings(out)
	return out
}

// --- behavior tests ---

func TestBasicAuthHeader(t *testing.T) {
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/labels"] = cursorPages(nil, 10, "")
	s := m.source(t, "")
	if _, err := readAll(t, s, "labels", source.ReadOptions{}); err != nil {
		t.Fatal(err)
	}

	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("bot@example.com:tok"))
	for _, r := range m.requests {
		if r.auth != want {
			t.Fatalf("%s sent Authorization %q, want %q", r.path, r.auth, want)
		}
	}
	if len(m.requestsTo("/wiki/rest/api/user/current")) != 1 {
		t.Fatal("expected credentials to be verified once on connect")
	}
}

func TestVerifyCredentials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"anonymous", http.StatusOK, `{"type":"anonymous"}`, errUnauthorized},
		{"401", http.StatusUnauthorized, `{}`, errUnauthorized},
		{"403", http.StatusForbidden, `<html>no</html>`, errForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			s := &ConfluenceSource{}
			err := s.connectTo(context.Background(), srv.URL, testCreds)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestConnectFallsBackToGateway(t *testing.T) {
	var gatewayPaths []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayPaths = append(gatewayPaths, r.URL.Path)
		if user, pass, ok := r.BasicAuth(); !ok || user != testCreds.email || pass != testCreds.apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeJSON(w, map[string]any{"type": "known"})
	}))
	defer gateway.Close()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_edge/tenant_info":
			_, _ = w.Write([]byte(`{"cloudId":"abc-123"}`))
		case "/wiki/rest/api/user/current":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Errorf("unexpected site path %s", r.URL.Path)
		}
	}))
	defer site.Close()

	orig := atlassian.GatewayURL
	atlassian.GatewayURL = gateway.URL
	defer func() { atlassian.GatewayURL = orig }()

	s := &ConfluenceSource{}
	if err := s.connect(context.Background(), site.URL, testCreds); err != nil {
		t.Fatalf("expected gateway fallback to succeed, got %v", err)
	}
	if len(gatewayPaths) != 1 || gatewayPaths[0] != "/confluence/abc-123/wiki/rest/api/user/current" {
		t.Fatalf("unexpected gateway calls %v", gatewayPaths)
	}
	if s.rootURL != gateway.URL+"/confluence/abc-123" {
		t.Fatalf("next links would resolve against %s", s.rootURL)
	}

	gatewayPaths = nil
	creds := testCreds
	creds.cloudID = "explicit"
	if err := s.connect(context.Background(), site.URL, creds); err != nil {
		t.Fatal(err)
	}
	if len(gatewayPaths) != 1 || gatewayPaths[0] != "/confluence/explicit/wiki/rest/api/user/current" {
		t.Fatalf("unexpected gateway calls %v", gatewayPaths)
	}
}

func TestCursorPaginationToLastPage(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	var rows []map[string]any
	for i := 1; i <= 600; i++ {
		rows = append(rows, page(i, base, false))
	}

	for _, style := range []string{"", "headerOnly", "bodyOnly"} {
		t.Run("links="+style, func(t *testing.T) {
			m := newMockAPI(t)
			m.routes["/wiki/api/v2/pages"] = cursorPages(rows, maxPageSize, style)
			got, err := readAll(t, m.source(t, ""), "pages", source.ReadOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 600 {
				t.Fatalf("got %d rows, want 600", len(got))
			}
			reqs := m.requestsTo("/wiki/api/v2/pages")
			if len(reqs) != 3 {
				t.Fatalf("got %d page requests, want 3", len(reqs))
			}
			first := reqs[0].query
			if first.Get("limit") != "250" || first.Get("cursor") != "" {
				t.Fatalf("unexpected first request %v", first)
			}
			if strings.Join(first["status"], ",") != "current,archived,trashed,deleted" {
				t.Fatalf("pages should request every status, got %v", first["status"])
			}
			if reqs[2].query.Get("cursor") == "" {
				t.Fatal("later requests must follow the server's cursor")
			}
			if got[0]["lastModifiedAt"] != "2024-01-01T00:00:00.000Z" {
				t.Fatalf("version.createdAt should be lifted to lastModifiedAt, got %v", got[0]["lastModifiedAt"])
			}
		})
	}
}

func TestPaginationLoopGuard(t *testing.T) {
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/labels"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `</wiki/api/v2/labels?cursor=same>; rel="next"`)
		writeJSON(w, map[string]any{"results": []map[string]any{{"id": "1"}}})
	}
	_, err := readAll(t, m.source(t, ""), "labels", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "already fetched") {
		t.Fatalf("expected loop error, got %v", err)
	}
}

func TestBodyFormat(t *testing.T) {
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, bodyFormat := range []string{"", "storage", "atlas_doc_format"} {
		t.Run("body="+bodyFormat, func(t *testing.T) {
			m := newMockAPI(t)
			handler := func(w http.ResponseWriter, r *http.Request) {
				withBody := r.URL.Query().Get("body-format") != ""
				cursorPages([]map[string]any{page(1, base, withBody)}, 10, "")(w, r)
			}
			m.routes["/wiki/api/v2/pages"] = handler
			m.routes["/wiki/api/v2/blogposts"] = handler
			m.routes["/wiki/api/v2/footer-comments"] = handler
			s := m.source(t, bodyFormat)

			for table, path := range map[string]string{"pages": "/wiki/api/v2/pages", "blogposts": "/wiki/api/v2/blogposts", "footer_comments": "/wiki/api/v2/footer-comments"} {
				rows, err := readAll(t, s, table, source.ReadOptions{})
				if err != nil {
					t.Fatal(err)
				}
				_, hasBody := rows[0]["body"]
				if hasBody != (bodyFormat != "") {
					t.Fatalf("%s: body column present=%v with body_format=%q", table, hasBody, bodyFormat)
				}
				reqs := m.requestsTo(path)
				if got := reqs[len(reqs)-1].query.Get("body-format"); got != bodyFormat {
					t.Fatalf("%s: body-format=%q, want %q", table, got, bodyFormat)
				}
			}
		})
	}
}

// cqlSearch mimics v1 content search: it applies the lastmodified bounds of the CQL, caps the
// page size (1000, or 50 when a body is expanded), and links pages with a v1-style _links.next.
func cqlSearch(t *testing.T, modified map[string]time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		cql := q.Get("cql")
		var from, to time.Time
		for _, part := range strings.Split(cql, " AND ") {
			var v string
			if _, err := fmt.Sscanf(part, "lastmodified >= %q", &v); err == nil {
				from, _ = time.Parse(cqlDateFormat, v)
			}
			if _, err := fmt.Sscanf(strings.TrimSuffix(part, " ORDER BY lastmodified ASC"), "lastmodified <= %q", &v); err == nil {
				to, _ = time.Parse(cqlDateFormat, v)
			}
		}
		if from.IsZero() {
			t.Errorf("CQL missing lastmodified lower bound: %s", cql)
		}

		limit, _ := strconv.Atoi(q.Get("limit"))
		maxLimit := 1000
		if strings.Contains(q.Get("expand"), "body") {
			maxLimit = 50
		}
		limit = min(max(limit, 1), maxLimit)

		var ids []string
		for id, ts := range modified {
			if !ts.Before(from) && (to.IsZero() || !ts.After(to)) {
				ids = append(ids, id)
			}
		}
		sort.Slice(ids, func(i, j int) bool { a, _ := strconv.Atoi(ids[i]); b, _ := strconv.Atoi(ids[j]); return a < b })

		offset, _ := strconv.Atoi(q.Get("cursor"))
		end := min(offset+limit, len(ids))
		results := []map[string]any{}
		for _, id := range ids[offset:end] {
			results = append(results, map[string]any{"id": id, "type": "page", "status": "current", "title": "p" + id})
		}
		links := map[string]any{"base": "https://acme.atlassian.net/wiki", "context": "/wiki"}
		if end < len(ids) {
			q.Set("cursor", strconv.Itoa(end))
			links["next"] = "/rest/api/content/search?" + q.Encode()
		}
		writeJSON(w, map[string]any{"results": results, "start": offset, "limit": limit, "size": len(results), "_links": links})
	}
}

// v2ByID serves the v2 list endpoint filtered by the comma-separated id param.
func v2ByID(t *testing.T, modified map[string]time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("id"), ",")
		if len(ids) > maxPageSize {
			t.Errorf("id filter takes at most 250 ids, got %d", len(ids))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var rows []map[string]any
		for _, id := range ids {
			n, _ := strconv.Atoi(id)
			rows = append(rows, page(n, modified[id], r.URL.Query().Get("body-format") != ""))
		}
		cursorPages(rows, maxPageSize, "")(w, r)
	}
}

func TestIncrementalPagesUseCQL(t *testing.T) {
	start := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 6, 30, 0, 0, 0, 0, time.UTC)

	// 1200 pages modified inside the window, 5 just outside it (within the CQL time-zone slack), 5 far outside.
	modified := map[string]time.Time{}
	for i := 1; i <= 1200; i++ {
		modified[strconv.Itoa(i)] = start.Add(time.Duration(i) * time.Minute)
	}
	for i := 2001; i <= 2005; i++ {
		modified[strconv.Itoa(i)] = start.Add(-2 * time.Hour)
	}
	for i := 3001; i <= 3005; i++ {
		modified[strconv.Itoa(i)] = start.AddDate(0, -2, 0)
	}

	m := newMockAPI(t)
	m.routes["/wiki/rest/api/content/search"] = cqlSearch(t, modified)
	m.routes["/wiki/api/v2/pages"] = v2ByID(t, modified)

	rows, err := readAll(t, m.source(t, "storage"), "pages", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1200 {
		t.Fatalf("got %d rows, want the 1200 modified in the window", len(rows))
	}

	searches := m.requestsTo("/wiki/rest/api/content/search")
	if len(searches) != 2 {
		t.Fatalf("got %d CQL requests, want 2 (1000 + 200)", len(searches))
	}
	first := searches[0].query
	wantCQL := `type = page AND lastmodified >= "2024-05-31 00:00" AND lastmodified <= "2024-07-01 00:00" ORDER BY lastmodified ASC`
	if first.Get("cql") != wantCQL || first.Get("limit") != "1000" || first.Get("expand") != "" {
		t.Fatalf("unexpected CQL request %v", first)
	}
	if searches[1].query.Get("cursor") != "1000" || searches[1].query.Get("cql") != wantCQL {
		t.Fatalf("second CQL request must follow _links.next, got %v", searches[1].query)
	}

	fetches := m.requestsTo("/wiki/api/v2/pages")
	if len(fetches) != 5 {
		t.Fatalf("got %d v2 fetches, want 5 batches of <=250 ids (1205 matched by CQL)", len(fetches))
	}
	for _, f := range fetches {
		if f.query.Get("body-format") != "storage" {
			t.Fatal("v2 fetch must carry body-format")
		}
	}
	if _, ok := rows[0]["body"]; !ok {
		t.Fatal("expected body column")
	}
}

func TestCQLRequestStaysUnderBodyCap(t *testing.T) {
	// If the source expanded bodies in CQL, the 50-row cap would kick in and this test would see 20 requests.
	modified := map[string]time.Time{}
	start := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= 1000; i++ {
		modified[strconv.Itoa(i)] = start.Add(time.Hour)
	}
	m := newMockAPI(t)
	m.routes["/wiki/rest/api/content/search"] = cqlSearch(t, modified)
	m.routes["/wiki/api/v2/pages"] = v2ByID(t, modified)
	end := start.AddDate(0, 0, 1)
	if _, err := readAll(t, m.source(t, "storage"), "pages", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}); err != nil {
		t.Fatal(err)
	}
	if n := len(m.requestsTo("/wiki/rest/api/content/search")); n != 1 {
		t.Fatalf("got %d CQL requests, want 1", n)
	}
}

func TestIncrementalBlogpostsUseCQLType(t *testing.T) {
	start := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	modified := map[string]time.Time{"7": start.Add(time.Hour)}
	m := newMockAPI(t)
	m.routes["/wiki/rest/api/content/search"] = cqlSearch(t, modified)
	m.routes["/wiki/api/v2/blogposts"] = v2ByID(t, modified)
	rows, err := readAll(t, m.source(t, ""), "blogposts", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if q := m.requestsTo("/wiki/rest/api/content/search")[0].query.Get("cql"); !strings.HasPrefix(q, "type = blogpost AND") {
		t.Fatalf("unexpected CQL %s", q)
	}
	if s := m.requestsTo("/wiki/api/v2/blogposts")[0].query["status"]; strings.Join(s, ",") != "current,trashed,deleted" {
		t.Fatalf("unexpected blogpost statuses %v", s)
	}
}

func TestEmptyResults(t *testing.T) {
	m := newMockAPI(t)
	for _, p := range []string{"/wiki/api/v2/spaces", "/wiki/api/v2/pages", "/wiki/api/v2/blogposts", "/wiki/api/v2/footer-comments", "/wiki/api/v2/labels"} {
		m.routes[p] = cursorPages(nil, 10, "")
	}
	m.routes["/wiki/rest/api/search/user"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"results": []any{}, "start": 0, "limit": 100, "size": 0, "totalSize": 0})
	}
	m.routes["/wiki/rest/api/content/search"] = cqlSearch(t, nil)
	s := m.source(t, "storage")

	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	for _, table := range supportedTables {
		for _, opts := range []source.ReadOptions{{}, {IntervalStart: &start, IntervalEnd: &end}} {
			rows, err := readAll(t, s, table, opts)
			if err != nil || len(rows) != 0 {
				t.Fatalf("%s: rows=%d err=%v", table, len(rows), err)
			}
		}
	}
	if n := len(m.requestsTo("/wiki/api/v2/spaces")); n != 6 {
		t.Fatalf("spaces should be listed once per status, got %d requests", n)
	}
}

func TestRetryAfterBackoff(t *testing.T) {
	m := newMockAPI(t)
	var hits int32
	var firstAt, secondAt time.Time
	m.routes["/wiki/api/v2/labels"] = func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) == 1 {
			firstAt = time.Now()
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		secondAt = time.Now()
		cursorPages([]map[string]any{{"id": "1", "name": "x", "prefix": "global"}}, 10, "")(w, r)
	}

	rows, err := readAll(t, m.source(t, ""), "labels", source.ReadOptions{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	if hits != 2 {
		t.Fatalf("expected one retry, got %d requests", hits)
	}
	if wait := secondAt.Sub(firstAt); wait < 900*time.Millisecond {
		t.Fatalf("retried after %v, want >= Retry-After of 1s", wait)
	}
}

func TestRateLimitExhaustsRetries(t *testing.T) {
	m := newMockAPI(t)
	var hits int32
	m.routes["/wiki/api/v2/labels"] = func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
	}
	_, err := readAll(t, m.source(t, ""), "labels", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "status 429") {
		t.Fatalf("expected 429 error, got %v", err)
	}
	if hits != retryCount+1 {
		t.Fatalf("got %d requests, want %d", hits, retryCount+1)
	}
}

func TestHTTPErrors(t *testing.T) {
	for _, tc := range []struct {
		status   int
		wantHits int32
	}{
		{http.StatusBadRequest, 1},
		{http.StatusNotFound, 1},
		{http.StatusInternalServerError, retryCount + 1},
		{http.StatusServiceUnavailable, retryCount + 1},
	} {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			m := newMockAPI(t)
			var hits int32
			m.routes["/wiki/api/v2/footer-comments"] = func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&hits, 1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"errors":[{"status":` + strconv.Itoa(tc.status) + `,"title":"boom"}]}`))
			}
			_, err := readAll(t, m.source(t, ""), "footer_comments", source.ReadOptions{})
			if err == nil || !strings.Contains(err.Error(), "footer_comments") || !strings.Contains(err.Error(), fmt.Sprintf("status %d", tc.status)) || !strings.Contains(err.Error(), "boom") {
				t.Fatalf("expected a descriptive error, got %v", err)
			}
			if hits != tc.wantHits {
				t.Fatalf("got %d requests, want %d", hits, tc.wantHits)
			}
		})
	}
}

func TestErrorMidPagination(t *testing.T) {
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/spaces"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cursor") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Link", `</wiki/api/v2/spaces?cursor=x>; rel="next"`)
		writeJSON(w, map[string]any{"results": []map[string]any{{"id": "1"}}})
	}
	if _, err := readAll(t, m.source(t, ""), "spaces", source.ReadOptions{}); err == nil {
		t.Fatal("an error on a later page must fail the read, not return a partial table")
	}
}

func TestFooterCommentsStopAtIntervalStart(t *testing.T) {
	start := time.Date(2024, 6, 10, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 6, 20, 0, 0, 0, 0, time.UTC)

	// Newest first, one comment per day from Jun 30 back to May 2.
	var rows []map[string]any
	for d := 0; d < 60; d++ {
		ts := time.Date(2024, 6, 30, 12, 0, 0, 0, time.UTC).AddDate(0, 0, -d)
		rows = append(rows, map[string]any{"id": strconv.Itoa(d), "pageId": "1", "version": map[string]any{"number": 1, "createdAt": ts.Format(time.RFC3339)}})
	}
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/footer-comments"] = cursorPages(rows, 5, "")

	got, err := readAll(t, m.source(t, ""), "footer_comments", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 {
		t.Fatalf("got %d comments, want the 10 modified Jun 10-19", len(got))
	}
	reqs := m.requestsTo("/wiki/api/v2/footer-comments")
	if reqs[0].query.Get("sort") != "-modified-date" {
		t.Fatalf("comments must be read newest first, got sort=%q", reqs[0].query.Get("sort"))
	}
	if len(reqs) != 5 {
		t.Fatalf("got %d requests, want 5 (stop on the first page older than the start)", len(reqs))
	}
}

func TestPageVersions(t *testing.T) {
	versions := func(pageID string, n int, newest time.Time) []map[string]any {
		var out []map[string]any
		for v := n; v >= 1; v-- {
			out = append(out, map[string]any{
				"number":    v,
				"createdAt": newest.AddDate(0, 0, v-n).Format(time.RFC3339),
				"authorId":  "acc-1",
				"page":      map[string]any{"id": pageID, "title": "p" + pageID},
			})
		}
		return out
	}
	newest := time.Date(2024, 6, 30, 0, 0, 0, 0, time.UTC)

	m := newMockAPI(t)
	m.routes["/wiki/api/v2/pages"] = cursorPages([]map[string]any{page(1, newest, false), page(2, newest, false)}, 1, "")
	for _, id := range []string{"1", "2"} {
		m.routes["/wiki/api/v2/pages/"+id+"/versions"] = cursorPages(versions(id, 300, newest), maxPageSize, "")
	}
	m.routes["/wiki/rest/api/content/search"] = cqlSearch(t, map[string]time.Time{"1": newest})

	s := m.source(t, "storage")
	rows, err := readAll(t, s, "page_versions", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 600 {
		t.Fatalf("full run: got %d versions, want 600", len(rows))
	}
	if rows[0]["page_id"] == nil {
		t.Fatal("page_id must be lifted for the primary key")
	}
	if got := m.requestsTo("/wiki/api/v2/pages")[0].query.Get("body-format"); got != "" {
		t.Fatalf("listing page IDs must not fetch bodies, got body-format=%q", got)
	}

	before := len(m.requestsTo("/wiki/api/v2/pages/1/versions"))
	start := newest.AddDate(0, 0, -9)
	end := newest
	rows, err = readAll(t, s, "page_versions", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 10 || idsOf(rows, "page_id")[0] != "1" || idsOf(rows, "page_id")[9] != "1" {
		t.Fatalf("incremental run: got %d versions (%v), want the 10 newest of page 1 only", len(rows), idsOf(rows, "page_id"))
	}
	if n := len(m.requestsTo("/wiki/api/v2/pages/1/versions")) - before; n != 1 {
		t.Fatalf("incremental run made %d version requests for page 1, want 1 (stop once past the start)", n)
	}

	// Page 1 was last modified after this window, but its versions inside the window must still load.
	start, end = newest.AddDate(0, 0, -20), newest.AddDate(0, 0, -10)
	rows, err = readAll(t, s, "page_versions", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 11 {
		t.Fatalf("past window: got %d versions, want 11", len(rows))
	}
	searches := m.requestsTo("/wiki/rest/api/content/search")
	if cql := searches[len(searches)-1].query.Get("cql"); strings.Contains(cql, "<=") {
		t.Fatalf("page_versions CQL must not have an upper bound, got %s", cql)
	}
}

func TestUsersOffsetPagination(t *testing.T) {
	m := newMockAPI(t)
	total := 230
	m.routes["/wiki/rest/api/search/user"] = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("cql") != "type = user" || q.Get("sitePermissionTypeFilter") != "all" {
			t.Errorf("unexpected user search %v", q)
		}
		start, _ := strconv.Atoi(q.Get("start"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		limit = min(limit, 50) // a server-side cap smaller than requested must not end pagination early
		var results []map[string]any
		for i := start; i < min(start+limit, total); i++ {
			results = append(results, map[string]any{
				"user":       map[string]any{"type": "known", "accountId": fmt.Sprintf("acc-%d", i), "displayName": fmt.Sprintf("User %d", i)},
				"title":      fmt.Sprintf("User %d", i),
				"entityType": "user",
			})
		}
		writeJSON(w, map[string]any{"results": results, "start": start, "limit": limit, "size": len(results), "totalSize": total})
	}
	rows, err := readAll(t, m.source(t, ""), "users", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != total {
		t.Fatalf("got %d users, want %d", len(rows), total)
	}
	if _, ok := rows[0]["accountId"]; !ok {
		t.Fatalf("users should be unwrapped from results[].user, got columns %v", rows[0])
	}
}

func TestSpacesRequestEveryStatus(t *testing.T) {
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/spaces"] = func(w http.ResponseWriter, r *http.Request) {
		status := r.URL.Query().Get("status")
		cursorPages([]map[string]any{{"id": status, "key": strings.ToUpper(status), "status": status}}, 10, "")(w, r)
	}
	rows, err := readAll(t, m.source(t, ""), "spaces", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(idsOf(rows, "id"), ","); got != "archived,current,trashed" {
		t.Fatalf("got spaces %s", got)
	}
}

func TestBatchByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	var rows []map[string]any
	for i := 0; i < 50; i++ {
		rows = append(rows, map[string]any{"id": strconv.Itoa(i), "name": wide})
	}
	m := newMockAPI(t)
	m.routes["/wiki/api/v2/labels"] = cursorPages(rows, maxPageSize, "")
	s := m.source(t, "")

	count := func(maxBytes int64) (batches, total int64) {
		ch, _ := s.read(context.Background(), "labels", source.ReadOptions{MaxBatchBytes: maxBytes})
		for res := range ch {
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			batches++
			total += res.Batch.NumRows()
			res.Batch.Release()
		}
		return batches, total
	}
	offB, offR := count(0)
	onB, onR := count(4096)
	if offB != 1 || onB <= 1 || offR != 50 || onR != 50 {
		t.Fatalf("cap off: %d batches/%d rows, cap on: %d batches/%d rows", offB, offR, onB, onR)
	}
}
