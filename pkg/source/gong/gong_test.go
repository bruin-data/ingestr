package gong

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      credentials
		wantError string
	}{
		{
			name: "basic auth",
			uri:  "gong://?access_key=KEY&access_key_secret=SECRET",
			want: credentials{accessKey: "KEY", accessKeySecret: "SECRET", baseURL: defaultBaseURL},
		},
		{
			name: "oauth token with customer base url",
			uri:  "gong://?access_token=tok&base_url=https://company-17.api.gong.io/",
			want: credentials{accessToken: "tok", baseURL: "https://company-17.api.gong.io"},
		},
		{
			name: "url-encoded secret and mock base url",
			uri:  "gong://?access_key=k&access_key_secret=a%2Bb%3D&base_url=http%3A%2F%2F127.0.0.1%3A8089",
			want: credentials{accessKey: "k", accessKeySecret: "a+b=", baseURL: "http://127.0.0.1:8089"},
		},
		{name: "wrong scheme", uri: "gongio://?access_key=k&access_key_secret=s", wantError: "invalid gong URI: must start with gong://"},
		{name: "no credentials", uri: "gong://", wantError: "access_key and access_key_secret (or access_token) are required in gong URI"},
		{name: "missing secret", uri: "gong://?access_key=k", wantError: "access_key and access_key_secret (or access_token) are required in gong URI"},
		{name: "missing key", uri: "gong://?access_key_secret=s", wantError: "access_key and access_key_secret (or access_token) are required in gong URI"},
		{name: "both auth modes", uri: "gong://?access_token=t&access_key=k&access_key_secret=s", wantError: "gong URI takes either access_token or access_key and access_key_secret, not both"},
		{name: "base url without scheme", uri: "gong://?access_token=t&base_url=api.gong.io", wantError: `invalid base_url "api.gong.io" in gong URI: must be an http(s) URL such as https://api.gong.io`},
		{name: "base url with other scheme", uri: "gong://?access_token=t&base_url=ftp://api.gong.io", wantError: `invalid base_url "ftp://api.gong.io" in gong URI: must be an http(s) URL such as https://api.gong.io`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.wantError != "" {
				require.EqualError(t, err, tt.wantError)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, table := range supportedTables {
		assert.True(t, isValidTable(table), table)
	}
	assert.Len(t, tableConfigs, len(supportedTables))
	for _, table := range []string{"", "Calls", "transcripts", "stats", "users:all"} {
		assert.False(t, isValidTable(table), table)
	}
}

func TestGetTableStrategies(t *testing.T) {
	s := NewGongSource()
	tests := []struct {
		table          string
		primaryKeys    []string
		incrementalKey string
		strategy       config.IncrementalStrategy
	}{
		{"users", []string{"id"}, "", config.StrategyReplace},
		{"workspaces", []string{"id"}, "", config.StrategyReplace},
		{"scorecards", []string{"scorecardId"}, "", config.StrategyReplace},
		{"calls", []string{"id"}, "started", config.StrategyMerge},
		{"call_transcripts", []string{"callId"}, "started", config.StrategyMerge},
		{"stats_activity_day_by_day", []string{"userId", "date"}, "date", config.StrategyDeleteInsert},
		{"stats_interaction", []string{"userId", "date"}, "date", config.StrategyDeleteInsert},
	}
	for _, tt := range tests {
		table, err := s.GetTable(context.Background(), source.TableRequest{Name: tt.table})
		require.NoError(t, err, tt.table)
		dt := table.(*source.DynamicSourceTable)
		assert.Equal(t, tt.primaryKeys, dt.TablePrimaryKeys, tt.table)
		assert.Equal(t, tt.incrementalKey, dt.TableIncrementalKey, tt.table)
		assert.Equal(t, tt.strategy, dt.TableStrategy, tt.table)
		assert.Equal(t, tt.strategy == config.StrategyReplace, dt.TableIgnoresInterval, tt.table)
		assert.False(t, dt.KnownSchema, tt.table)
	}

	_, err := s.GetTable(context.Background(), source.TableRequest{Name: "deals"})
	require.ErrorContains(t, err, "unsupported table: deals")
}

// recorded is one request the fake Gong server received.
type recorded struct {
	method, path, auth, cursor string
	body                       map[string]interface{}
}

// fakeGong records every request and answers it with respond.
type fakeGong struct {
	mu       sync.Mutex
	requests []recorded
	server   *httptest.Server
}

func newFakeGong(t *testing.T, respond func(n int, req recorded, w http.ResponseWriter)) *fakeGong {
	t.Helper()
	f := &fakeGong{}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := recorded{method: r.Method, path: r.URL.Path, auth: r.Header.Get("Authorization"), cursor: r.URL.Query().Get("cursor")}
		if r.Method == http.MethodPost {
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			raw, _ := io.ReadAll(r.Body)
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			assert.NoError(t, dec.Decode(&req.body), string(raw))
			if c, ok := req.body["cursor"].(string); ok {
				req.cursor = c
			}
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		n := len(f.requests)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		respond(n, req, w)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGong) recorded() []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.requests...)
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func gongNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]interface{}{"requestId": "4al018gzaztcr8nbukw", "errors": []string{"No calls found corresponding to the provided filters"}})
}

func records(cursor string, size int) map[string]interface{} {
	r := map[string]interface{}{"totalRecords": 250, "currentPageSize": size, "currentPageNumber": 0}
	if cursor != "" {
		r["cursor"] = cursor
	}
	return r
}

func connect(t *testing.T, f *fakeGong, extra ...httpclient.Option) *GongSource {
	t.Helper()
	s := NewGongSource()
	s.client = newClient(credentials{accessKey: "AK", accessKeySecret: "SECRET", baseURL: f.server.URL}, extra...)
	return s
}

// readTable runs the table's read and returns every emitted row with JSON-decoded values.
func readTable(t *testing.T, s *GongSource, table string, opts source.ReadOptions) ([]map[string]interface{}, error) {
	t.Helper()
	ch, err := s.read(context.Background(), table, opts)
	require.NoError(t, err)
	var rows []map[string]interface{}
	var readErr error
	for r := range ch {
		if r.Err != nil {
			readErr = r.Err
			continue
		}
		rec := r.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]interface{}{}
			for c, field := range rec.Schema().Fields() {
				col := rec.Column(c)
				if col.IsNull(i) {
					row[field.Name] = nil
					continue
				}
				var raw string
				if ext, ok := col.(array.ExtensionArray); ok {
					raw = ext.Storage().(*array.String).Value(i)
				} else {
					raw = col.ValueStr(i)
				}
				dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
				dec.UseNumber()
				var v interface{}
				if err := dec.Decode(&v); err != nil {
					v = raw
				}
				row[field.Name] = v
			}
			rows = append(rows, row)
		}
		rec.Release()
	}
	return rows, readErr
}

func timePtr(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return &t
}

func TestBasicAuthHeader(t *testing.T) {
	f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "workspaces": []map[string]interface{}{{"id": "1", "name": "Sales"}}})
	})
	s := NewGongSource()
	require.NoError(t, s.Connect(context.Background(), "gong://?access_key=AK&access_key_secret=SECRET&base_url="+f.server.URL))

	rows, err := readTable(t, s, "workspaces", source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 1)

	reqs := f.recorded()
	require.Len(t, reqs, 1)
	assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("AK:SECRET")), reqs[0].auth)
	assert.Equal(t, http.MethodGet, reqs[0].method)
	assert.Equal(t, "/v2/workspaces", reqs[0].path)
}

func TestBearerAuthHeader(t *testing.T) {
	f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "workspaces": []map[string]interface{}{}})
	})
	s := NewGongSource()
	require.NoError(t, s.Connect(context.Background(), "gong://?access_token=oauth-token&base_url="+f.server.URL))

	_, err := readTable(t, s, "workspaces", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, "Bearer oauth-token", f.recorded()[0].auth)
}

func TestUsersFollowsCursorToLastPage(t *testing.T) {
	pages := map[string]map[string]interface{}{
		"": {"requestId": "r1", "records": records("c-page-2", 2), "users": []map[string]interface{}{
			{"id": "234599484848423", "emailAddress": "a@x.io", "active": true, "settings": map[string]interface{}{"emailsImported": true}},
			{"id": "234599484848424", "emailAddress": "b@x.io", "active": false},
		}},
		"c-page-2": {"requestId": "r2", "records": records("c-page-3", 1), "users": []map[string]interface{}{{"id": "234599484848425", "emailAddress": "c@x.io", "active": true}}},
		"c-page-3": {"requestId": "r3", "records": records("", 1), "users": []map[string]interface{}{{"id": "234599484848426", "emailAddress": "d@x.io", "active": true}}},
	}
	f := newFakeGong(t, func(_ int, req recorded, w http.ResponseWriter) {
		writeJSON(w, http.StatusOK, pages[req.cursor])
	})
	s := connect(t, f)

	rows, err := readTable(t, s, "users", source.ReadOptions{})
	require.NoError(t, err)

	var cursors []string
	for _, r := range f.recorded() {
		assert.Equal(t, "/v2/users", r.path)
		cursors = append(cursors, r.cursor)
	}
	assert.Equal(t, []string{"", "c-page-2", "c-page-3"}, cursors)

	var ids []string
	for _, r := range rows {
		ids = append(ids, r["id"].(string))
	}
	assert.Equal(t, []string{"234599484848423", "234599484848424", "234599484848425", "234599484848426"}, ids, "IDs stay exact strings")
	assert.Equal(t, map[string]interface{}{"emailsImported": true}, rows[0]["settings"], "nested objects are kept as JSON")
}

func TestCallsSendsDateFilterAndContentSelector(t *testing.T) {
	f := newFakeGong(t, func(n int, req recorded, w http.ResponseWriter) {
		if req.cursor == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("next", 1), "calls": []map[string]interface{}{{
				"metaData": map[string]interface{}{"id": "7782342274025937895", "started": "2026-11-01T15:00:00Z", "title": "Intro"},
				"parties":  []map[string]interface{}{{"speakerId": "s1", "affiliation": "External"}},
				"context":  []map[string]interface{}{{"system": "Salesforce", "objects": []map[string]interface{}{{"objectType": "Opportunity", "objectId": "006"}}}},
			}}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("", 1), "calls": []map[string]interface{}{{
			"metaData": map[string]interface{}{"id": "7782342274025937896", "started": "2026-11-02T10:30:00Z"},
		}}})
	})
	s := connect(t, f)

	rows, err := readTable(t, s, "calls", source.ReadOptions{
		IntervalStart: timePtr("2026-11-01T00:00:00Z"),
		IntervalEnd:   timePtr("2026-11-02T23:59:59.5+03:00"),
	})
	require.NoError(t, err)

	reqs := f.recorded()
	require.Len(t, reqs, 2)
	for _, r := range reqs {
		assert.Equal(t, http.MethodPost, r.method)
		assert.Equal(t, "/v2/calls/extensive", r.path)
		assert.Equal(t, map[string]interface{}{
			"fromDateTime": "2026-11-01T00:00:00Z",
			// toDateTime is exclusive; the inclusive interval end moves to the next whole second, in UTC.
			"toDateTime": "2026-11-02T21:00:00Z",
		}, r.body["filter"])
		selector := r.body["contentSelector"].(map[string]interface{})
		assert.Equal(t, "Extended", selector["context"])
		exposed := selector["exposedFields"].(map[string]interface{})
		assert.Equal(t, true, exposed["parties"])
		assert.Contains(t, exposed, "content")
		assert.Contains(t, exposed, "interaction")
		assert.Contains(t, exposed, "collaboration")
		assert.NotContains(t, exposed, "media", "media URLs expire after 8 hours and need an extra scope")
	}
	assert.Nil(t, reqs[0].body["cursor"])
	assert.Equal(t, "next", reqs[1].body["cursor"], "POST endpoints take the cursor in the body")

	require.Len(t, rows, 2)
	assert.Equal(t, "7782342274025937895", rows[0]["id"])
	assert.Equal(t, "2026-11-01T15:00:00Z", rows[0]["started"])
	assert.Equal(t, "Intro", rows[0]["metaData"].(map[string]interface{})["title"])
	assert.NotNil(t, rows[0]["parties"])
	assert.NotNil(t, rows[0]["context"])
}

func TestCallsWithoutIntervalSendsNoDateFilter(t *testing.T) {
	f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) { gongNotFound(w) })
	s := connect(t, f)

	rows, err := readTable(t, s, "calls", source.ReadOptions{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Equal(t, map[string]interface{}{}, f.recorded()[0].body["filter"])
}

func TestTranscriptsAreRequestedInBatchesOfCallIDs(t *testing.T) {
	const totalCalls = 250
	callID := func(i int) string { return strconv.Itoa(7782342274025930000 + i) }
	f := newFakeGong(t, func(_ int, req recorded, w http.ResponseWriter) {
		switch req.path {
		case "/v2/calls/extensive":
			assert.NotContains(t, req.body, "contentSelector", "the listing pass only needs call metadata")
			offset := 0
			if req.cursor != "" {
				offset, _ = strconv.Atoi(req.cursor)
			}
			end := min(offset+100, totalCalls)
			var calls []map[string]interface{}
			for i := offset; i < end; i++ {
				calls = append(calls, map[string]interface{}{"metaData": map[string]interface{}{"id": callID(i), "started": fmt.Sprintf("2026-11-01T%02d:%02d:00Z", i/60%24, i%60)}})
			}
			cursor := ""
			if end < totalCalls {
				cursor = strconv.Itoa(end)
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records(cursor, len(calls)), "calls": calls})
		case "/v2/calls/transcript":
			filter := req.body["filter"].(map[string]interface{})
			ids := filter["callIds"].([]interface{})
			// Every transcript comes back on two pages to check pagination inside a batch.
			half := len(ids) / 2
			page, cursor := ids[:half], "second-half"
			if req.cursor == "second-half" {
				page, cursor = ids[half:], ""
			}
			var transcripts []map[string]interface{}
			for _, id := range page {
				transcripts = append(transcripts, map[string]interface{}{"callId": id, "transcript": []map[string]interface{}{{"speakerId": "s1", "topic": "Intro", "sentences": []map[string]interface{}{{"start": 0, "end": 900, "text": "hi"}}}}})
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records(cursor, len(transcripts)), "callTranscripts": transcripts})
		default:
			t.Errorf("unexpected path %s", req.path)
		}
	})
	s := connect(t, f)

	rows, err := readTable(t, s, "call_transcripts", source.ReadOptions{
		IntervalStart: timePtr("2026-11-01T00:00:00Z"),
		IntervalEnd:   timePtr("2026-11-01T23:59:59Z"),
	})
	require.NoError(t, err)

	var batchSizes []int
	for _, r := range f.recorded() {
		filter := r.body["filter"].(map[string]interface{})
		assert.Equal(t, "2026-11-01T00:00:00Z", filter["fromDateTime"], r.path)
		assert.Equal(t, "2026-11-02T00:00:00Z", filter["toDateTime"], r.path)
		if r.path == "/v2/calls/transcript" && r.cursor == "" {
			batchSizes = append(batchSizes, len(filter["callIds"].([]interface{})))
		}
	}
	assert.Equal(t, []int{100, 100, 50}, batchSizes)

	require.Len(t, rows, totalCalls)
	seen := map[string]bool{}
	for _, r := range rows {
		id := r["callId"].(string)
		assert.False(t, seen[id], "duplicate transcript %s", id)
		seen[id] = true
		assert.NotEmpty(t, r["started"], "transcript rows carry the call's start time")
		assert.NotNil(t, r["transcript"])
	}
	assert.Equal(t, "2026-11-01T00:00:00Z", rows[0]["started"])
}

func TestEmptyResults(t *testing.T) {
	t.Run("gong 404 means no calls", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) { gongNotFound(w) })
		rows, err := readTable(t, connect(t, f), "calls", source.ReadOptions{IntervalStart: timePtr("2020-01-01T00:00:00Z")})
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("no transcripts when the window has no calls", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) { gongNotFound(w) })
		rows, err := readTable(t, connect(t, f), "call_transcripts", source.ReadOptions{IntervalStart: timePtr("2020-01-01T00:00:00Z")})
		require.NoError(t, err)
		assert.Empty(t, rows)
		require.Len(t, f.recorded(), 1, "transcripts are not requested without call IDs")
	})

	t.Run("empty users list", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("", 0), "users": []interface{}{}})
		})
		rows, err := readTable(t, connect(t, f), "users", source.ReadOptions{})
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("no scorecards", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"requestId": "r", "errors": []string{"Scorecards not found"}})
		})
		rows, err := readTable(t, connect(t, f), "scorecards", source.ReadOptions{})
		require.NoError(t, err)
		assert.Empty(t, rows)
	})

	t.Run("a 404 that is not from Gong is an error", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("404 page not found"))
		})
		_, err := readTable(t, connect(t, f), "calls", source.ReadOptions{})
		require.ErrorContains(t, err, "gong API POST /v2/calls/extensive returned status 404: 404 page not found")
	})

	t.Run("a 404 after the first page is an error", func(t *testing.T) {
		f := newFakeGong(t, func(n int, _ recorded, w http.ResponseWriter) {
			if n == 1 {
				writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("expired", 1), "calls": []map[string]interface{}{{"metaData": map[string]interface{}{"id": "1"}}}})
				return
			}
			gongNotFound(w)
		})
		_, err := readTable(t, connect(t, f), "calls", source.ReadOptions{})
		require.ErrorContains(t, err, "returned status 404")
	})
}

func TestRateLimitRetriesAfterRetryAfter(t *testing.T) {
	f := newFakeGong(t, func(n int, _ recorded, w http.ResponseWriter) {
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{"requestId": "r", "errors": []string{"API request limit exceeded"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("", 1), "calls": []map[string]interface{}{{"metaData": map[string]interface{}{"id": "1", "started": "2026-11-01T00:00:00Z"}}}})
	})
	s := connect(t, f)

	start := time.Now()
	rows, err := readTable(t, s, "calls", source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, rows, 1)
	assert.GreaterOrEqual(t, time.Since(start), 900*time.Millisecond, "waits for Retry-After")

	reqs := f.recorded()
	require.Len(t, reqs, 2, "the throttled POST is retried")
	assert.Equal(t, reqs[0].body, reqs[1].body)
}

func TestRateLimitWithLongRetryAfterFailsFast(t *testing.T) {
	f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
		w.Header().Set("Retry-After", "36000")
		writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{"requestId": "r", "errors": []string{"API request limit exceeded"}})
	})
	s := connect(t, f)

	start := time.Now()
	_, err := readTable(t, s, "users", source.ReadOptions{})
	require.ErrorContains(t, err, "daily quota")
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Len(t, f.recorded(), 1)
}

func TestHTTPErrors(t *testing.T) {
	fastRetry := httpclient.WithRetry(2, time.Millisecond, time.Millisecond)
	tests := []struct {
		status       int
		wantRequests int
	}{
		{http.StatusBadRequest, 1},
		{http.StatusUnauthorized, 1},
		{http.StatusForbidden, 1},
		{http.StatusInternalServerError, 3},
		{http.StatusServiceUnavailable, 3},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
				writeJSON(w, tt.status, map[string]interface{}{"requestId": "r", "errors": []string{"boom"}})
			})
			_, err := readTable(t, connect(t, f, fastRetry), "calls", source.ReadOptions{})
			require.ErrorContains(t, err, fmt.Sprintf("gong API POST /v2/calls/extensive returned status %d", tt.status))
			require.ErrorContains(t, err, "boom")
			assert.Len(t, f.recorded(), tt.wantRequests)
		})
	}

	t.Run("repeated cursor", func(t *testing.T) {
		f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("same", 1), "users": []map[string]interface{}{{"id": "1"}}})
		})
		_, err := readTable(t, connect(t, f), "users", source.ReadOptions{})
		require.ErrorContains(t, err, "returned the same cursor twice")
	})
}

func TestScorecardsKeepLargeIntegers(t *testing.T) {
	f := newFakeGong(t, func(_ int, _ recorded, w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"requestId":"r","scorecards":[{"scorecardId":9007199254740993,"workspaceId":623457276584334,"scorecardName":"Discovery","questions":[]}]}`))
	})
	rows, err := readTable(t, connect(t, f), "scorecards", source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, json.Number("9007199254740993"), rows[0]["scorecardId"])
}

func fixedNow(s string) func() time.Time {
	return func() time.Time { return *timePtr(s) }
}

func TestStatsDays(t *testing.T) {
	day := func(d string) time.Time { return *timePtr(d + "T00:00:00Z") }
	// 10:00 UTC is still 2026-11-23 at UTC-12, so without the company's time zone the last
	// full day Gong can serve is the 22nd.
	failWith := func(status int) string { return "status:" + strconv.Itoa(status) }
	sourceIn := func(t *testing.T, timeZone string) (*GongSource, *fakeGong) {
		f := newFakeGong(t, func(_ int, req recorded, w http.ResponseWriter) {
			assert.Equal(t, "/v2/stats/activity/aggregate", req.path)
			assert.Equal(t, map[string]interface{}{"fromDate": "2026-10-24", "toDate": "2026-11-23"}, req.body["filter"])
			if status, ok := strings.CutPrefix(timeZone, "status:"); ok {
				code, _ := strconv.Atoi(status)
				writeJSON(w, code, map[string]interface{}{"requestId": "r", "errors": []string{"failed"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "timeZone": timeZone, "usersAggregateActivityStats": []interface{}{}})
		})
		s := connect(t, f, httpclient.WithRetry(1, time.Millisecond, time.Millisecond))
		s.now = fixedNow("2026-11-24T10:00:00Z")
		return s, f
	}
	ctx := context.Background()

	s, f := sourceIn(t, "Europe/Istanbul")
	start, end, err := s.statsDays(ctx, "t", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, day("2026-10-24"), start)
	assert.Equal(t, day("2026-11-22"), end)

	start, end, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-01T23:00:00Z"), IntervalEnd: timePtr("2026-11-05T00:00:00Z")})
	require.NoError(t, err)
	assert.Equal(t, day("2026-11-01"), start)
	assert.Equal(t, day("2026-11-05"), end, "the end day stays inclusive to match the delete+insert bound")
	assert.Empty(t, f.recorded(), "the time zone is only looked up when the interval reaches recent days")

	start, end, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-23T00:00:00Z"), IntervalEnd: timePtr("2026-11-24T00:00:00Z")})
	require.NoError(t, err)
	assert.Equal(t, day("2026-11-23"), start, "the 23rd is over in Istanbul, so it is loaded")
	assert.Equal(t, day("2026-11-23"), end, "the 24th is not over yet")
	assert.Len(t, f.recorded(), 1)

	s, _ = sourceIn(t, "Pacific/Pago_Pago")
	_, _, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-23T00:00:00Z"), IntervalEnd: timePtr("2026-11-24T00:00:00Z")})
	require.ErrorContains(t, err, "Gong only serves stats through 2026-11-22 (Pacific/Pago_Pago), so 2026-11-23 is not available yet", "a skipped day would never be loaded by later windows")

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		s, _ = sourceIn(t, failWith(status))
		start, end, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-20T00:00:00Z"), IntervalEnd: timePtr("2026-11-24T10:00:00Z")})
		require.NoError(t, err, status)
		assert.Equal(t, day("2026-11-20"), start, status)
		assert.Equal(t, day("2026-11-22"), end, "without access to the time zone, days not over at UTC-12 are capped")
		_, _, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-23T00:00:00Z"), IntervalEnd: timePtr("2026-11-24T00:00:00Z")})
		require.ErrorContains(t, err, "through 2026-11-22 (UTC-12)")
	}

	// A run that loaded the 23rd in Istanbul is retried while the lookup fails. Capping at UTC-12
	// would replace the 20th-24th with only the 20th-22nd and lose the 23rd, so the retry fails.
	for _, timeZone := range []string{failWith(http.StatusNotFound), failWith(http.StatusInternalServerError), "", "Mars/Olympus_Mons"} {
		s, _ = sourceIn(t, timeZone)
		_, _, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-20T00:00:00Z"), IntervalEnd: timePtr("2026-11-24T10:00:00Z")})
		require.ErrorContains(t, err, "t: failed to read the company time zone", timeZone)
		require.ErrorContains(t, err, "retry, or end the interval at 2026-11-22", timeZone)
	}

	_, _, err = s.statsDays(ctx, "t", source.ReadOptions{IntervalStart: timePtr("2026-11-05T00:00:00Z"), IntervalEnd: timePtr("2026-11-01T00:00:00Z")})
	require.ErrorContains(t, err, "interval start 2026-11-05 is after interval end 2026-11-01")
}

func TestActivityDayByDayExplodesDaysWithinTheInterval(t *testing.T) {
	f := newFakeGong(t, func(_ int, req recorded, w http.ResponseWriter) {
		assert.Equal(t, "/v2/stats/activity/day-by-day", req.path)
		day := func(d string, calls ...string) map[string]interface{} {
			return map[string]interface{}{"fromDate": d + "T00:00:00-05:00", "toDate": d + "T23:59:59-05:00", "callsAsHost": calls, "callsAttended": []string{}}
		}
		if req.cursor == "" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("u2", 1), "usersDetailedActivities": []map[string]interface{}{
				{"userId": "234599484848423", "userEmailAddress": "a@x.io", "userDailyActivityStats": []map[string]interface{}{day("2026-11-01", "1"), day("2026-11-02")}},
			}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"requestId": "r", "records": records("", 1), "usersDetailedActivities": []map[string]interface{}{
			// A day outside the requested range must not be inserted: delete+insert would never delete it.
			{"userId": "234599484848424", "userEmailAddress": "b@x.io", "userDailyActivityStats": []map[string]interface{}{day("2026-11-02", "2"), day("2026-11-03")}},
		}})
	})
	s := connect(t, f)
	s.now = fixedNow("2026-11-24T10:00:00Z")

	rows, err := readTable(t, s, "stats_activity_day_by_day", source.ReadOptions{
		IntervalStart: timePtr("2026-11-01T00:00:00Z"),
		IntervalEnd:   timePtr("2026-11-02T00:00:00Z"),
	})
	require.NoError(t, err)

	reqs := f.recorded()
	require.Len(t, reqs, 2)
	for _, r := range reqs {
		assert.Equal(t, map[string]interface{}{"fromDate": "2026-11-01", "toDate": "2026-11-03"}, r.body["filter"], "toDate is exclusive")
	}
	assert.Equal(t, "u2", reqs[1].cursor)

	type key struct{ user, date string }
	var got []key
	for _, r := range rows {
		got = append(got, key{r["userId"].(string), r["date"].(string)})
		assert.Contains(t, r, "callsAsHost")
		assert.Contains(t, r, "userEmailAddress")
	}
	assert.Equal(t, []key{{"234599484848423", "2026-11-01"}, {"234599484848423", "2026-11-02"}, {"234599484848424", "2026-11-02"}}, got)
}

func TestInteractionStatsRequestsOneDayAtATime(t *testing.T) {
	f := newFakeGong(t, func(_ int, req recorded, w http.ResponseWriter) {
		assert.Equal(t, "/v2/stats/interaction", req.path)
		filter := req.body["filter"].(map[string]interface{})
		if filter["fromDate"] == "2026-11-02" {
			writeJSON(w, http.StatusNotFound, map[string]interface{}{"requestId": "r", "errors": []string{"No stats found for the specified period"}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"requestId": "r", "records": records("", 1), "timeZone": "America/New_York",
			"peopleInteractionStats": []map[string]interface{}{{"userId": "234599484848423", "userEmailAddress": "a@x.io", "personInteractionStats": []map[string]interface{}{{"name": "Patience", "value": 0.8}}}},
		})
	})
	s := connect(t, f)
	s.now = fixedNow("2026-11-24T10:00:00Z")

	rows, err := readTable(t, s, "stats_interaction", source.ReadOptions{
		IntervalStart: timePtr("2026-11-01T00:00:00Z"),
		IntervalEnd:   timePtr("2026-11-03T12:00:00Z"),
	})
	require.NoError(t, err)

	var filters []interface{}
	for _, r := range f.recorded() {
		filters = append(filters, r.body["filter"])
	}
	assert.Equal(t, []interface{}{
		map[string]interface{}{"fromDate": "2026-11-01", "toDate": "2026-11-02"},
		map[string]interface{}{"fromDate": "2026-11-02", "toDate": "2026-11-03"},
		map[string]interface{}{"fromDate": "2026-11-03", "toDate": "2026-11-04"},
	}, filters)

	require.Len(t, rows, 2)
	assert.Equal(t, "2026-11-01", rows[0]["date"])
	assert.Equal(t, "2026-11-03", rows[1]["date"])
	assert.Equal(t, "America/New_York", rows[0]["timeZone"])
	assert.Equal(t, "234599484848423", rows[0]["userId"])
}

func TestSendItemsHonorsMaxBatchBytes(t *testing.T) {
	items := []map[string]interface{}{{"id": "1", "v": "aaaaaaaaaa"}, {"id": "2", "v": "bbbbbbbbbb"}, {"id": "3", "v": "cccccccccc"}}
	results := make(chan source.RecordBatchResult, 10)
	require.NoError(t, sendItems(context.Background(), items, source.ReadOptions{MaxBatchBytes: 1}, results))
	close(results)
	var batches int
	for r := range results {
		require.NoError(t, r.Err)
		assert.EqualValues(t, 1, r.Batch.NumRows())
		r.Batch.Release()
		batches++
	}
	assert.Equal(t, 3, batches)
}
