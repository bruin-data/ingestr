package applovin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAppLovinURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		wantKey   string
		wantError bool
	}{
		{
			name:    "valid URI with api_key",
			uri:     "applovin://?api_key=test_key_123",
			wantKey: "test_key_123",
		},
		{
			name:    "valid URI with extra params",
			uri:     "applovin://?api_key=my_key&other=value",
			wantKey: "my_key",
		},
		{
			name:      "missing api_key",
			uri:       "applovin://?other=value",
			wantError: true,
		},
		{
			name:      "empty api_key",
			uri:       "applovin://?api_key=",
			wantError: true,
		},
		{
			name:      "invalid URI",
			uri:       "://invalid",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, err := parseAppLovinURI(tt.uri)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantKey, key)
			}
		})
	}
}

func TestParseTimeInterval(t *testing.T) {
	now := time.Now()

	tests := []struct {
		name      string
		start     interface{}
		end       interface{}
		wantError bool
	}{
		{
			name:  "valid time.Time values",
			start: now,
			end:   now.AddDate(0, 0, 7),
		},
		{
			name:  "valid *time.Time values",
			start: &now,
			end:   func() *time.Time { t := now.AddDate(0, 0, 7); return &t }(),
		},
		{
			name:      "nil start",
			start:     nil,
			end:       now,
			wantError: true,
		},
		{
			name:      "nil end",
			start:     now,
			end:       nil,
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end, err := parseTimeInterval(tt.start, tt.end)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.False(t, start.IsZero())
				assert.False(t, end.IsZero())
			}
		})
	}
}

func TestParseTimestamp(t *testing.T) {
	now := time.Now()
	defaultTime := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		value    interface{}
		defVal   time.Time
		expected time.Time
	}{
		{
			name:     "time.Time value",
			value:    now,
			defVal:   defaultTime,
			expected: now,
		},
		{
			name:     "*time.Time value",
			value:    &now,
			defVal:   defaultTime,
			expected: now,
		},
		{
			name:     "nil returns default",
			value:    nil,
			defVal:   defaultTime,
			expected: defaultTime,
		},
		{
			name:     "nil pointer returns default",
			value:    (*time.Time)(nil),
			defVal:   defaultTime,
			expected: defaultTime,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseTimestamp(tt.value, tt.defVal)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestExcludeColumns(t *testing.T) {
	tests := []struct {
		name     string
		columns  []string
		exclude  map[string]bool
		expected []string
	}{
		{
			name:     "exclude some columns",
			columns:  []string{"a", "b", "c", "d"},
			exclude:  map[string]bool{"b": true, "d": true},
			expected: []string{"a", "c"},
		},
		{
			name:     "exclude none",
			columns:  []string{"a", "b", "c"},
			exclude:  map[string]bool{},
			expected: []string{"a", "b", "c"},
		},
		{
			name:     "exclude all",
			columns:  []string{"a", "b"},
			exclude:  map[string]bool{"a": true, "b": true},
			expected: []string{},
		},
		{
			name:     "exclude non-existent",
			columns:  []string{"a", "b"},
			exclude:  map[string]bool{"x": true, "y": true},
			expected: []string{"a", "b"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := excludeColumns(tt.columns, tt.exclude)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestCreateCustomReportTable(t *testing.T) {
	source := NewAppLovinSource()

	tests := []struct {
		name      string
		spec      string
		wantError bool
	}{
		{
			name:      "valid spec",
			spec:      "custom:report:publisher:day,country,clicks",
			wantError: false,
		},
		{
			name:      "valid advertiser spec",
			spec:      "custom:probabilisticReport:advertiser:day,campaign,impressions",
			wantError: false,
		},
		{
			name:      "invalid format - missing parts",
			spec:      "custom:report",
			wantError: true,
		},
		{
			name:      "invalid report_type",
			spec:      "custom:report:invalid_type:day,country",
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table, err := source.createCustomReportTable(tt.spec, nil)
			if tt.wantError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, table)
			}
		})
	}
}

func TestAppLovinByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	const nRows = 50

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := make([]map[string]interface{}, 0, nRows)
		for i := 0; i < nRows; i++ {
			rows = append(rows, map[string]interface{}{
				"day":  "2024-01-01",
				"blob": wide,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": rows})
	}))
	defer srv.Close()

	day := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	run := func(maxBytes int64) (int64, int64) {
		s := &AppLovinSource{
			apiKey: "dummy",
			client: httpclient.New(httpclient.WithBaseURL(srv.URL)),
		}
		results, err := s.readTable(context.Background(), reportRequest{endpoint: "report", columns: []string{"day", "blob"}, reportType: ReportTypeAdvertiser}, source.ReadOptions{
			IntervalStart: &day,
			IntervalEnd:   &day,
			MaxBatchBytes: maxBytes,
		})
		if err != nil {
			t.Fatal(err)
		}
		var batches, rows int64
		for res := range results {
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			batches++
			rows += res.Batch.NumRows()
			res.Batch.Release()
		}
		return batches, rows
	}

	offB, offR := run(0)
	onB, onR := run(4096)

	if offB != 1 {
		t.Fatalf("cap-off batches=%d want 1", offB)
	}
	if onB <= 1 {
		t.Fatalf("cap-on batches=%d want >1", onB)
	}
	if offR != onR || offR != nRows {
		t.Fatalf("row mismatch off=%d on=%d want %d", offR, onR, nRows)
	}
}

func TestTablesAreKeylessDayReplace(t *testing.T) {
	s := NewAppLovinSource()
	for _, name := range []string{
		"publisher-report",
		"advertiser-report",
		"advertiser-probabilistic-report",
		"advertiser-ska-report",
		"custom:report:advertiser:campaign,app_id_external,cost",
		"custom:skaReport:advertiser:day,campaign,cost?filter_campaign_package_name=com.a.app",
	} {
		t.Run(name, func(t *testing.T) {
			table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
			require.NoError(t, err)
			assert.Empty(t, table.PrimaryKeys(), "a key on a subset of dimensions collapses rows")
			assert.Equal(t, "day", table.IncrementalKey())
			assert.Equal(t, config.StrategyDeleteInsert, table.Strategy())
		})
	}
}

func readAll(t *testing.T, s *AppLovinSource, name string, start, end time.Time, limit int) (int64, error) {
	t.Helper()
	table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
	require.NoError(t, err)
	results, err := table.Read(context.Background(), source.ReadOptions{IntervalStart: &start, IntervalEnd: &end, Limit: limit})
	require.NoError(t, err)
	var rows int64
	var readErr error
	for res := range results {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		rows += res.Batch.NumRows()
		res.Batch.Release()
	}
	return rows, readErr
}

func TestFailedDayFailsRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		day := r.URL.Query().Get("start")
		if day == "2024-01-05" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{{"day": day, "cost": "1"}}})
	}))
	defer srv.Close()

	s := &AppLovinSource{apiKey: "secret-key", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
	_, err := readAll(t, s, "advertiser-ska-report",
		time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC), 0)
	require.Error(t, err, "a failed day must fail the run; delete+insert would otherwise wipe it")
	assert.Contains(t, err.Error(), "2024-01-05")
	assert.NotContains(t, err.Error(), "secret-key")
}

func TestLimitThatTruncatesFailsWithoutHanging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := make([]map[string]interface{}, 10)
		for i := range rows {
			rows[i] = map[string]interface{}{"day": r.URL.Query().Get("start"), "cost": "1"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": rows})
	}))
	defer srv.Close()

	s := &AppLovinSource{apiKey: "dummy", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
	read := func(limit int) (int64, error) {
		done := make(chan struct{})
		var rows int64
		var err error
		go func() {
			defer close(done)
			rows, err = readAll(t, s, "advertiser-report",
				time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC), limit)
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("read did not finish after reaching the limit")
		}
		return rows, err
	}

	_, err := read(15)
	require.Error(t, err, "a truncating limit must fail; delete+insert would otherwise drop the rest of the day")

	rows, err := read(310)
	require.NoError(t, err)
	assert.Equal(t, int64(310), rows)
}

func TestNonMidnightBoundsFetchWholeDays(t *testing.T) {
	var mu sync.Mutex
	var days []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		days = append(days, r.URL.Query().Get("start")+".."+r.URL.Query().Get("end"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{}})
	}))
	defer srv.Close()

	s := &AppLovinSource{apiKey: "dummy", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
	_, err := readAll(t, s, "advertiser-report",
		time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC), time.Date(2024, 1, 10, 0, 0, 0, 0, time.UTC), 0)
	require.NoError(t, err)
	assert.Len(t, days, 10)
	assert.Contains(t, days, "2024-01-10..2024-01-10")

	days = nil
	_, err = readAll(t, s, "advertiser-report",
		time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC), time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"2024-01-01..2024-01-02"}, days)

	days = nil
	plus2 := time.FixedZone("+02", 2*60*60)
	_, err = readAll(t, s, "advertiser-report",
		time.Date(2024, 1, 2, 0, 30, 0, 0, plus2), time.Date(2024, 1, 3, 0, 30, 0, 0, plus2), 0)
	require.NoError(t, err)
	assert.Equal(t, []string{"2024-01-02..2024-01-03"}, days, "fetched days must match the days delete+insert deletes")
}

func TestParseTableFilters(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantBase  string
		wantQuery url.Values
		wantError bool
	}{
		{name: "no filters", input: "advertiser-report", wantBase: "advertiser-report"},
		{
			name:      "package filter",
			input:     "advertiser-report?filter_campaign_package_name=com.a.app,com.b.app",
			wantBase:  "advertiser-report",
			wantQuery: url.Values{"filter_campaign_package_name": {"com.a.app,com.b.app"}},
		},
		{
			name:      "custom report with multiple filters",
			input:     "custom:skaReport:advertiser:day,campaign,cost?filter_campaign_package_name=com.a.app&filter_not_country=us",
			wantBase:  "custom:skaReport:advertiser:day,campaign,cost",
			wantQuery: url.Values{"filter_campaign_package_name": {"com.a.app"}, "filter_not_country": {"us"}},
		},
		{name: "non-filter parameter", input: "advertiser-report?api_key=x", wantError: true},
		{name: "bare filter_ prefix", input: "advertiser-report?filter_=x", wantError: true},
		{name: "repeated filter", input: "advertiser-report?filter_country=us&filter_country=de", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, query, err := parseTableFilters(tt.input)
			if tt.wantError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantBase, base)
			assert.Equal(t, tt.wantQuery, query)
		})
	}
}

func TestTableFiltersForwardedToAPI(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"results": []map[string]interface{}{
			{"day": "2024-01-01", "campaign_package_name": "com.a.app", "cost": "1.5"},
		}})
	}))
	defer srv.Close()

	s := &AppLovinSource{apiKey: "dummy", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
	table, err := s.GetTable(context.Background(), source.TableRequest{
		Name: "advertiser-ska-report?filter_campaign_package_name=com.a.app,com.b.app",
	})
	require.NoError(t, err)

	day := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	results, err := table.Read(context.Background(), source.ReadOptions{IntervalStart: &day, IntervalEnd: &day})
	require.NoError(t, err)
	for res := range results {
		require.NoError(t, res.Err)
		res.Batch.Release()
	}

	assert.Equal(t, "com.a.app,com.b.app", gotQuery.Get("filter_campaign_package_name"))
	assert.Equal(t, "advertiser", gotQuery.Get("report_type"))
	assert.Equal(t, "2024-01-01", gotQuery.Get("start"))
}

func TestAPIKeyIsNotExposed(t *testing.T) {
	const apiKey = "secret-key/with+symbols="

	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name:    "timeout",
			handler: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			wantErr: "deadline exceeded",
		},
		{
			name: "key echoed in error body",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "invalid key "+r.URL.Query().Get("api_key"), http.StatusForbidden)
			},
			wantErr: "status 403",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(tt.handler)
			defer srv.Close()

			var logs bytes.Buffer
			stdout, stderr, mode := output.Current()
			output.Init(&logs, io.Discard, output.ModeText)
			config.DebugMode = true
			defer func() {
				config.DebugMode = false
				output.Init(stdout, stderr, mode)
			}()

			s := NewAppLovinSource()
			require.NoError(t, s.Connect(context.Background(), "applovin://?"+url.Values{"api_key": {apiKey}}.Encode()))
			s.client.Resty().SetBaseURL(srv.URL).SetTimeout(100 * time.Millisecond).
				SetRetryCount(1).SetRetryWaitTime(time.Millisecond).SetRetryMaxWaitTime(time.Millisecond)

			day := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
			_, err := readAll(t, s, "publisher-report", day, day, 0)
			require.ErrorContains(t, err, tt.wantErr)
			require.Contains(t, logs.String(), "[HTTP] Request: GET")

			for _, form := range []string{apiKey, url.QueryEscape(apiKey)} {
				assert.NotContains(t, err.Error(), form)
				assert.NotContains(t, logs.String(), form)
			}
		})
	}
}
