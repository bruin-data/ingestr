package google_search_console

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseScope(t *testing.T) {
	cases := map[string]string{
		"gsc://?site_url=sc-domain%3Aexample.com":                    "",
		"gsc://?site_url=x&scope=overall":                            scopeOverall,
		"gsc://?site_url=x&scope=generativeAi":                       scopeGenerativeAI,
		"gsc://?site_url=x&scope=GENERATIVEAI":                       scopeGenerativeAI,
		"googlesearchconsole://?site_url=x&scope=generative_ai":      scopeGenerativeAI,
		"googlesearchconsole://?scope=%20generativeAi%20&site_url=x": scopeGenerativeAI,
	}
	for uri, want := range cases {
		got, err := parseScope(uri)
		if err != nil {
			t.Fatalf("parseScope(%q) error: %v", uri, err)
		}
		if got != want {
			t.Errorf("parseScope(%q) = %q, want %q", uri, got, want)
		}
	}
	if _, err := parseScope("gsc://?site_url=x&scope=aiOverviews"); err == nil {
		t.Fatal("expected an error for an unknown scope")
	}
}

// A scoped table sends `scope` with the usual request fields, pages like the SDK
// path, and leaves `position` out for generativeAi.
func TestScopedSearchAnalyticsRequestAndRows(t *testing.T) {
	var bodies []map[string]any
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		if err := json.Unmarshal(raw, &b); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		bodies = append(bodies, b)
		paths = append(paths, r.URL.EscapedPath())
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"rows":[
			{"keys":["2026-11-09","https://example.com/a","cze"],"clicks":3,"impressions":40,"ctr":0.075},
			{"keys":["2026-11-10","https://example.com/b","svk"],"clicks":0,"impressions":7,"ctr":0}
		],"responseAggregationType":"byPage"}`)
	}))
	defer srv.Close()

	s := &GoogleSearchConsoleSource{
		sites:      []string{"sc-domain:example.com"},
		scope:      scopeGenerativeAI,
		httpClient: srv.Client(),
		apiBaseURL: srv.URL,
	}
	cfg, err := buildTableConfig("daily:page,country")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	out := make(chan source.RecordBatchResult, 4)
	if err := s.fetchSearchAnalytics(context.Background(), cfg, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}, "sc-domain:example.com", out); err != nil {
		t.Fatalf("fetchSearchAnalytics: %v", err)
	}
	close(out)

	if len(bodies) != 1 {
		t.Fatalf("expected 1 request (2 rows < page size), got %d", len(bodies))
	}
	b := bodies[0]
	if b["scope"] != scopeGenerativeAI {
		t.Errorf("scope = %v, want %s", b["scope"], scopeGenerativeAI)
	}
	if b["startDate"] != "2026-11-09" || b["endDate"] != "2026-11-10" {
		t.Errorf("dates = %v..%v", b["startDate"], b["endDate"])
	}
	dims, _ := b["dimensions"].([]any)
	if len(dims) != 3 || dims[0] != "date" || dims[1] != "page" || dims[2] != "country" {
		t.Errorf("dimensions = %v", b["dimensions"])
	}
	if want := "/sites/sc-domain:example.com/searchAnalytics/query"; paths[0] != want {
		t.Errorf("path = %s, want %s", paths[0], want)
	}

	rows := 0
	for res := range out {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		rec := res.Batch
		rows += int(rec.NumRows())
		names := make([]string, 0)
		for _, f := range rec.Schema().Fields() {
			names = append(names, f.Name)
		}
		joined := "," + strings.Join(names, ",") + ","
		if strings.Contains(joined, ",position,") {
			t.Errorf("generativeAi batch must not carry position, columns: %v", names)
		}
		for _, c := range []string{"site_url", "date", "page", "country", "clicks", "impressions", "ctr"} {
			if !strings.Contains(joined, ","+c+",") {
				t.Errorf("missing column %s in %v", c, names)
			}
		}
	}
	if rows != 2 {
		t.Errorf("rows = %d, want 2", rows)
	}
}

// An API error surfaces with its status instead of being read as zero rows.
func TestScopedSearchAnalyticsHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":400,"message":"scope not supported for type image"}}`)
	}))
	defer srv.Close()
	s := &GoogleSearchConsoleSource{sites: []string{"x"}, scope: scopeGenerativeAI, httpClient: srv.Client(), apiBaseURL: srv.URL}
	cfg, _ := buildTableConfig("daily:query")
	out := make(chan source.RecordBatchResult, 1)
	err := s.fetchSearchAnalytics(context.Background(), cfg, source.ReadOptions{}, "x", out)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected an HTTP 400 error, got %v", err)
	}
}

func TestGenerativeAIRejectsUnsupportedGrouping(t *testing.T) {
	s := &GoogleSearchConsoleSource{sites: []string{"x"}, scope: scopeGenerativeAI}
	for _, table := range []string{"daily:query", "daily:query,page,country", "searchAppearance", "sites", "sitemaps"} {
		if _, err := s.GetTable(context.Background(), source.TableRequest{Name: table}); err == nil {
			t.Errorf("table %q with scope=generativeAi should be rejected", table)
		}
	}
	for _, table := range []string{"daily:", "daily:page,country", "daily:country,device", "hourly:page"} {
		if _, err := s.GetTable(context.Background(), source.TableRequest{Name: table}); err != nil {
			t.Errorf("table %q with scope=generativeAi should be accepted: %v", table, err)
		}
	}
	overall := &GoogleSearchConsoleSource{sites: []string{"x"}}
	if _, err := overall.GetTable(context.Background(), source.TableRequest{Name: "daily:query,page,country"}); err != nil {
		t.Errorf("no scope must keep query grain working: %v", err)
	}
}
