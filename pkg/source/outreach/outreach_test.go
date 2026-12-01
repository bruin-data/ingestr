package outreach

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      *outreachCredentials
		wantError string
	}{
		{
			name: "refresh credentials use the default endpoints",
			uri:  "outreach://?client_id=cid&client_secret=sec&refresh_token=rt",
			want: &outreachCredentials{clientID: "cid", clientSecret: "sec", refreshToken: "rt", baseURL: defaultBaseURL, tokenURL: defaultTokenURL},
		},
		{
			name: "access token only",
			uri:  "outreach://?access_token=at",
			want: &outreachCredentials{accessToken: "at", baseURL: defaultBaseURL, tokenURL: defaultTokenURL},
		},
		{
			name: "base_url and token_url overrides",
			uri:  "outreach://?client_id=cid&client_secret=sec&refresh_token=r%2Bt&base_url=http://127.0.0.1:8089/api/v2/&token_url=http://127.0.0.1:8089/oauth/token",
			want: &outreachCredentials{clientID: "cid", clientSecret: "sec", refreshToken: "r+t", baseURL: "http://127.0.0.1:8089/api/v2", tokenURL: "http://127.0.0.1:8089/oauth/token"},
		},
		{name: "wrong scheme", uri: "outreachio://?access_token=at", wantError: "invalid outreach URI: must start with outreach://"},
		{name: "no credentials", uri: "outreach://", wantError: "outreach requires access_token, client_id + client_secret + refresh_token, or s2s_app_id + install_id + private_key"},
		{name: "missing client_secret", uri: "outreach://?client_id=cid&refresh_token=rt", wantError: "outreach requires client_id, client_secret and refresh_token together"},
		{name: "missing refresh_token", uri: "outreach://?client_id=cid&client_secret=sec&access_token=at", wantError: "outreach requires client_id, client_secret and refresh_token together"},
		{name: "relative base_url", uri: "outreach://?access_token=at&base_url=/api/v2", wantError: `invalid outreach base_url "/api/v2": must be an absolute http(s) URL`},
		{name: "non-http token_url", uri: "outreach://?access_token=at&token_url=ftp://example.com/token", wantError: `invalid outreach token_url "ftp://example.com/token": must be an absolute http(s) URL`},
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
	assert.Len(t, tableEndpoints, len(supportedTables))
	for _, table := range []string{"", "Prospects", "prospect", "opportunityStages", "events"} {
		assert.False(t, isValidTable(table), table)
	}
}

func TestGetTableMergesOnIDByUpdatedAt(t *testing.T) {
	s := NewOutreachSource()
	for _, name := range supportedTables {
		table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		require.NoError(t, err, name)
		assert.Equal(t, []string{"id"}, table.PrimaryKeys(), name)
		assert.Equal(t, "updatedAt", table.IncrementalKey(), name)
		assert.Equal(t, config.StrategyMerge, table.Strategy(), name)
	}

	_, err := s.GetTable(context.Background(), source.TableRequest{Name: "events"})
	require.ErrorContains(t, err, "unsupported table: events")
}

func TestUpdatedAtFilter(t *testing.T) {
	ptr := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		require.NoError(t, err)
		return &v
	}

	assert.Empty(t, updatedAtFilter(nil, nil))
	assert.Equal(t, "2025-01-01T00:00:00Z..2025-02-01T00:00:00Z", updatedAtFilter(ptr("2025-01-01T00:00:00Z"), ptr("2025-02-01T00:00:00Z")))
	assert.Equal(t, "2025-01-01T00:00:00Z..inf", updatedAtFilter(ptr("2025-01-01T00:00:00Z"), nil))
	assert.Equal(t, "neginf..2025-02-01T00:00:00Z", updatedAtFilter(nil, ptr("2025-02-01T00:00:00Z")))
	assert.Equal(t, "2025-01-01T09:00:00Z..2025-01-01T10:00:01Z", updatedAtFilter(ptr("2025-01-01T12:00:00.7+03:00"), ptr("2025-01-01T10:00:00.2Z")),
		"converts to UTC, floors the start and rounds the end up to the next second")
}

func TestToRow(t *testing.T) {
	var resource map[string]any
	require.NoError(t, jsonUseNumber([]byte(`{
		"type": "prospect",
		"id": 9007199254740993,
		"attributes": {"firstName": "Sally", "updatedAt": "2025-01-01T00:00:00.000Z", "trashedAt": null, "stageId": "attribute wins"},
		"relationships": {
			"account": {"data": {"type": "account", "id": 7}},
			"persona": {"data": null},
			"stage": {"data": {"type": "stage", "id": 3}},
			"emailAddresses": {"data": [{"type": "emailAddress", "id": 1}]},
			"mailings": {"links": {"related": "https://api.outreach.io/api/v2/mailings?filter[prospect][id]=1"}}
		},
		"links": {"self": "https://api.outreach.io/api/v2/prospects/1"}
	}`), &resource))

	row := toRow(resource)

	assert.Equal(t, json.Number("9007199254740993"), row["id"])
	assert.Equal(t, "prospect", row["type"])
	assert.Equal(t, "Sally", row["firstName"])
	assert.Equal(t, "2025-01-01T00:00:00.000Z", row["updatedAt"])
	assert.Contains(t, row, "trashedAt")
	assert.Nil(t, row["trashedAt"])
	assert.Equal(t, json.Number("7"), row["accountId"])
	assert.Contains(t, row, "personaId")
	assert.Nil(t, row["personaId"])
	assert.Equal(t, "attribute wins", row["stageId"], "an attribute with the same name is never overwritten")
	assert.NotContains(t, row, "emailAddressesId", "to-many relationships are not lifted")
	assert.NotContains(t, row, "mailingsId")
	assert.NotContains(t, row, "attributes")
	assert.NotContains(t, row, "links")
	assert.Equal(t, resource["relationships"], row["relationships"])
}

func TestParseResetValue(t *testing.T) {
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		value string
		want  time.Duration
	}{
		{"30", 30 * time.Second},
		{"1.5", 1500 * time.Millisecond},
		{strconv.FormatInt(now.Add(90*time.Second).Unix(), 10), 91 * time.Second},
		{strconv.FormatInt(now.Add(90*time.Second).UnixMilli(), 10), 90 * time.Second},
		{"2026-03-01T12:02:00Z", 2 * time.Minute},
		{"Sun, 01 Mar 2026 12:03:00 GMT", 3 * time.Minute},
		{"2026-03-01T12:04:00", 4 * time.Minute},
	}
	for _, tt := range tests {
		got, ok := parseResetValue(tt.value, now)
		require.True(t, ok, tt.value)
		assert.Equal(t, tt.want, got, tt.value)
	}
	for _, v := range []string{"", "soon", "-"} {
		_, ok := parseResetValue(v, now)
		assert.False(t, ok, v)
	}

	h := http.Header{}
	h.Set(retryAfterHeader, "12")
	wait, ok := rateLimitWait(h, now)
	require.True(t, ok)
	assert.Equal(t, 12*time.Second, wait, "falls back to the moved Retry-After alias")
	h.Set("X-RateLimit-Reset", "5")
	wait, _ = rateLimitWait(h, now)
	assert.Equal(t, 5*time.Second, wait, "prefers X-RateLimit-Reset")
}

func TestJSONUseNumberKeepsLargeIDs(t *testing.T) {
	var page jsonAPIPage
	require.NoError(t, jsonUseNumber([]byte(`{"data":[{"id":9007199254740993}]}`), &page))
	assert.Equal(t, json.Number("9007199254740993"), page.Data[0]["id"])
}

type tokenCall struct {
	method      string
	contentType string
	form        url.Values
}

// fakeOutreach serves POST /oauth/token (issuing token-1, token-2, ...) and hands /api/v2/* to api.
type fakeOutreach struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	tokens    []tokenCall
	expiresIn int
	rotate    bool
	tokenErr  int
	throttle  int
	api       http.HandlerFunc
}

func newFakeOutreach(t *testing.T, api http.HandlerFunc) *fakeOutreach {
	f := &fakeOutreach{t: t, expiresIn: 7200, api: api}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth/token" {
			f.token(w, r)
			return
		}
		f.api(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOutreach) token(w http.ResponseWriter, r *http.Request) {
	require.NoError(f.t, r.ParseForm())
	f.mu.Lock()
	f.tokens = append(f.tokens, tokenCall{method: r.Method, contentType: r.Header.Get("Content-Type"), form: r.PostForm})
	n := len(f.tokens)
	f.mu.Unlock()

	if f.throttle > 0 {
		f.throttle--
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate_limited"}`))
		return
	}
	if f.tokenErr != 0 {
		w.WriteHeader(f.tokenErr)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	refresh := r.PostForm.Get("refresh_token")
	if f.rotate {
		refresh = fmt.Sprintf("rt-%d", n+1)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"access_token":"token-%d","token_type":"Bearer","expires_in":%d,"refresh_token":%q,"scope":"prospects.read","created_at":1706289101}`, n, f.expiresIn, refresh)
}

func (f *fakeOutreach) tokenCalls() []tokenCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]tokenCall(nil), f.tokens...)
}

func (f *fakeOutreach) refreshURI() string {
	return "outreach://?client_id=cid&client_secret=sec&refresh_token=rt&base_url=" + url.QueryEscape(f.srv.URL+"/api/v2") + "&token_url=" + url.QueryEscape(f.srv.URL+"/oauth/token")
}

func (f *fakeOutreach) accessTokenURI(token string) string {
	return "outreach://?access_token=" + token + "&base_url=" + url.QueryEscape(f.srv.URL+"/api/v2") + "&token_url=" + url.QueryEscape(f.srv.URL+"/oauth/token")
}

func connect(t *testing.T, uri string) *OutreachSource {
	t.Helper()
	s := NewOutreachSource()
	s.retryWait = time.Millisecond
	require.NoError(t, s.Connect(context.Background(), uri))
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func readTable(t *testing.T, s *OutreachSource, table string, opts source.ReadOptions) ([]map[string]any, int, error) {
	t.Helper()
	st, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
	require.NoError(t, err)
	ch, err := st.Read(context.Background(), opts)
	require.NoError(t, err)

	var rows []map[string]any
	batches := 0
	var readErr error
	for r := range ch {
		if r.Err != nil {
			readErr = r.Err
			continue
		}
		batches++
		for i := 0; i < int(r.Batch.NumRows()); i++ {
			row := map[string]any{}
			for c, field := range r.Batch.Schema().Fields() {
				col := r.Batch.Column(c)
				if col.IsNull(i) {
					row[field.Name] = nil
					continue
				}
				var v any
				require.NoError(t, json.Unmarshal([]byte(col.(array.ExtensionArray).Storage().(*array.String).Value(i)), &v))
				row[field.Name] = v
			}
			rows = append(rows, row)
		}
		r.Batch.Release()
	}
	return rows, batches, readErr
}

func writeJSONAPI(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", jsonAPIContentType)
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func resourceJSON(typ string, id int, updatedAt string) string {
	return fmt.Sprintf(`{"type":%q,"id":%d,"attributes":{"name":"r%d","updatedAt":%q},"relationships":{"owner":{"data":{"type":"user","id":%d}}}}`, typ, id, id, updatedAt, id*10)
}

func ids(rows []map[string]any) []float64 {
	out := make([]float64, 0, len(rows))
	for _, r := range rows {
		out = append(out, r["id"].(float64))
	}
	return out
}

func TestConnectExchangesRefreshTokenForAccessToken(t *testing.T) {
	var auth []string
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		writeJSONAPI(w, http.StatusOK, `{"data":[]}`)
	})
	s := connect(t, f.refreshURI())

	calls := f.tokenCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, http.MethodPost, calls[0].method)
	assert.Equal(t, "application/x-www-form-urlencoded", calls[0].contentType)
	assert.Equal(t, url.Values{
		"client_id":     {"cid"},
		"client_secret": {"sec"},
		"grant_type":    {"refresh_token"},
		"refresh_token": {"rt"},
	}, calls[0].form)

	_, _, err := readTable(t, s, "users", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer token-1"}, auth)
	assert.Len(t, f.tokenCalls(), 1, "a fresh token is reused")
}

func TestConnectFailsWhenTokenExchangeFails(t *testing.T) {
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("no API call expected")
	})
	f.tokenErr = http.StatusBadRequest

	s := NewOutreachSource()
	err := s.Connect(context.Background(), f.refreshURI())
	require.ErrorContains(t, err, "outreach token endpoint returned status 400")
	require.ErrorContains(t, err, "invalid_grant")
}

func TestConnectWaitsOutTokenRateLimit(t *testing.T) {
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONAPI(w, http.StatusOK, `{"data":[]}`)
	})
	f.throttle = 1

	s := NewOutreachSource()
	s.retryWait = time.Millisecond
	s.rateLimitWait = 300 * time.Millisecond
	started := time.Now()
	require.NoError(t, s.Connect(context.Background(), f.refreshURI()))
	t.Cleanup(func() { _ = s.Close(context.Background()) })

	assert.GreaterOrEqual(t, time.Since(started), 300*time.Millisecond, "a 429 without reset headers waits the token request interval")
	assert.Len(t, f.tokenCalls(), 2)
}

func TestReadFollowsLinksNextToTheLastPage(t *testing.T) {
	var queries []url.Values
	f := newFakeOutreach(t, nil)
	f.api = func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v2/prospects", r.URL.Path)
		assert.Equal(t, jsonAPIContentType, r.Header.Get("Accept"))
		assert.Equal(t, jsonAPIContentType, r.Header.Get("Content-Type"))
		q := r.URL.Query()
		queries = append(queries, q)
		switch q.Get("page[after]") {
		case "":
			// Outreach's links point at its own host; only the query should be replayed against base_url.
			writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("prospect", 1, "2025-01-01T00:00:00.000Z")+`,`+resourceJSON("prospect", 2, "2025-01-02T00:00:00.000Z")+`],
				"links":{"first":"https://api.outreach.io/api/v2/prospects?page%5Bsize%5D=1000","next":"https://api.outreach.io/api/v2/prospects?count=false&page%5Bsize%5D=1000&page%5Bafter%5D=c2"}}`)
		case "c2":
			writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("prospect", 3, "2025-01-03T00:00:00.000Z")+`],
				"links":{"next":"`+f.srv.URL+`/api/v2/prospects?count=false&page%5Bsize%5D=1000&page%5Bafter%5D=c3"}}`)
		case "c3":
			writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("prospect", 4, "2025-01-04T00:00:00.000Z")+`],"links":{"first":"x","prev":"y"}}`)
		default:
			t.Fatalf("unexpected cursor %q", q.Get("page[after]"))
		}
	}
	s := connect(t, f.refreshURI())

	rows, batches, err := readTable(t, s, "prospects", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, []float64{1, 2, 3, 4}, ids(rows))
	assert.Equal(t, 3, batches, "one batch per page")
	require.Len(t, queries, 3)
	assert.Equal(t, url.Values{"page[size]": {"1000"}, "count": {"false"}}, queries[0])
	assert.Equal(t, url.Values{"page[size]": {"1000"}, "count": {"false"}, "page[after]": {"c2"}}, queries[1])
	assert.Equal(t, "c3", queries[2].Get("page[after]"))

	assert.Equal(t, "r1", rows[0]["name"])
	assert.Equal(t, "2025-01-01T00:00:00.000Z", rows[0]["updatedAt"])
	assert.Equal(t, float64(10), rows[0]["ownerId"])
	assert.Equal(t, map[string]any{"owner": map[string]any{"data": map[string]any{"type": "user", "id": float64(10)}}}, rows[0]["relationships"])
}

func TestReadSendsUpdatedAtFilter(t *testing.T) {
	start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2025, 6, 30, 23, 59, 59, 0, time.UTC)
	tests := []struct {
		name   string
		opts   source.ReadOptions
		filter string
	}{
		{"no interval", source.ReadOptions{}, ""},
		{"start and end", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}, "2025-01-01T00:00:00Z..2025-06-30T23:59:59Z"},
		{"start only", source.ReadOptions{IntervalStart: &start}, "2025-01-01T00:00:00Z..inf"},
		{"end only", source.ReadOptions{IntervalEnd: &end}, "neginf..2025-06-30T23:59:59Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []url.Values
			f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
				got = append(got, r.URL.Query())
				q := r.URL.Query()
				if q.Get("page[after]") == "" {
					q.Set("page[after]", "p2")
					writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("mailing", 1, "2025-03-01T00:00:00.000Z")+`],"links":{"next":"https://api.outreach.io/api/v2/mailings?`+q.Encode()+`"}}`)
					return
				}
				writeJSONAPI(w, http.StatusOK, `{"data":[]}`)
			})
			s := connect(t, f.refreshURI())

			_, _, err := readTable(t, s, "mailings", tt.opts)
			require.NoError(t, err)
			require.Len(t, got, 2)
			for _, q := range got {
				if tt.filter == "" {
					assert.NotContains(t, q, "filter[updatedAt]")
				} else {
					assert.Equal(t, tt.filter, q.Get("filter[updatedAt]"), "the filter is kept on every page")
				}
			}
		})
	}
}

func TestReadEmptyResult(t *testing.T) {
	calls := 0
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSONAPI(w, http.StatusOK, `{"data":[],"links":{"first":"https://api.outreach.io/api/v2/calls?page%5Bsize%5D=1000"}}`)
	})
	s := connect(t, f.refreshURI())

	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	rows, batches, err := readTable(t, s, "calls", source.ReadOptions{IntervalStart: &start})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Zero(t, batches)
	assert.Equal(t, 1, calls)
}

func TestReadStopsOnEmptyPageEvenWithNextLink(t *testing.T) {
	calls := 0
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSONAPI(w, http.StatusOK, `{"data":[],"links":{"next":"https://api.outreach.io/api/v2/tasks?page%5Bafter%5D=again"}}`)
	})
	s := connect(t, f.refreshURI())

	_, _, err := readTable(t, s, "tasks", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
}

func TestReadRefreshesTokenOnceAfter401(t *testing.T) {
	var auth []string
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer token-1" {
			writeJSONAPI(w, http.StatusUnauthorized, `{"errors":[{"id":"unauthorized","title":"Unauthorized"}]}`)
			return
		}
		writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("account", 1, "2025-01-01T00:00:00.000Z")+`]}`)
	})
	s := connect(t, f.refreshURI())

	rows, _, err := readTable(t, s, "accounts", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, []float64{1}, ids(rows))
	assert.Equal(t, []string{"Bearer token-1", "Bearer token-2"}, auth)
	assert.Len(t, f.tokenCalls(), 2)
}

func TestReadFailsWhenRefreshedTokenIsAlsoRejected(t *testing.T) {
	calls := 0
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		writeJSONAPI(w, http.StatusUnauthorized, `{"errors":[{"id":"unauthorized","title":"Unauthorized"}]}`)
	})
	s := connect(t, f.refreshURI())

	_, _, err := readTable(t, s, "accounts", source.ReadOptions{})
	require.ErrorContains(t, err, "failed to fetch accounts: outreach /accounts returned status 401")
	assert.Equal(t, 2, calls, "refreshes once, then gives up")
	assert.Len(t, f.tokenCalls(), 2)
}

func TestTokenIsRefreshedBeforeItExpires(t *testing.T) {
	var auth []string
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		writeJSONAPI(w, http.StatusOK, `{"data":[]}`)
	})
	// Tokens that expire inside the refresh skew are renewed before each use, with the rotated refresh token.
	f.expiresIn = 60
	f.rotate = true
	s := connect(t, f.refreshURI())

	_, _, err := readTable(t, s, "stages", source.ReadOptions{})
	require.NoError(t, err)

	calls := f.tokenCalls()
	require.Len(t, calls, 2)
	assert.Equal(t, "rt", calls[0].form.Get("refresh_token"))
	assert.Equal(t, "rt-2", calls[1].form.Get("refresh_token"))
	assert.Equal(t, []string{"Bearer token-2"}, auth)
}

func TestAccessTokenWithoutRefreshCredentials(t *testing.T) {
	var auth []string
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		writeJSONAPI(w, http.StatusUnauthorized, `{"errors":[{"id":"unauthorized"}]}`)
	})
	s := connect(t, f.accessTokenURI("static"))

	_, _, err := readTable(t, s, "users", source.ReadOptions{})
	require.ErrorContains(t, err, "returned status 401")
	assert.Equal(t, []string{"Bearer static"}, auth, "no refresh is possible, so the 401 is returned")
	assert.Empty(t, f.tokenCalls())
}

func TestRetries429AfterRateLimitReset(t *testing.T) {
	calls := 0
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			// Retry-After aliases X-RateLimit-Reset; resty alone would read this epoch as decades of seconds.
			reset := strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10)
			w.Header().Set("X-RateLimit-Limit", "10000")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", reset)
			w.Header().Set("Retry-After", reset)
			writeJSONAPI(w, http.StatusTooManyRequests, `{"errors":[{"id":"rateLimitExceeded","title":"Rate Limit Exceeded","detail":"You have exceeded your permitted rate limit of 10,000; please try again at 2017-01-01T00:00:00."}]}`)
			return
		}
		writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("sequence", 1, "2025-01-01T00:00:00.000Z")+`]}`)
	})
	s := connect(t, f.refreshURI())

	started := time.Now()
	rows, _, err := readTable(t, s, "sequences", source.ReadOptions{})
	elapsed := time.Since(started)
	require.NoError(t, err)
	assert.Equal(t, []float64{1}, ids(rows))
	assert.Equal(t, 2, calls)
	assert.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "waits for the reset")
	assert.Less(t, elapsed, 10*time.Second)
}

func TestReadErrors(t *testing.T) {
	t.Run("4xx is returned without retrying", func(t *testing.T) {
		calls := 0
		f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeJSONAPI(w, http.StatusUnprocessableEntity, `{"errors":[{"id":"validationError","title":"Validation Error","detail":"Page limits must not be larger than 1000."}]}`)
		})
		s := connect(t, f.refreshURI())

		_, _, err := readTable(t, s, "opportunities", source.ReadOptions{})
		require.ErrorContains(t, err, "failed to fetch opportunities: outreach /opportunities returned status 422")
		require.ErrorContains(t, err, "Page limits must not be larger than 1000.")
		assert.Equal(t, 1, calls)
	})

	t.Run("5xx is retried then returned", func(t *testing.T) {
		calls := 0
		f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			writeJSONAPI(w, http.StatusInternalServerError, `{"errors":[{"id":"internalServerError"}]}`)
		})
		s := connect(t, f.refreshURI())

		_, _, err := readTable(t, s, "sequence_steps", source.ReadOptions{})
		require.ErrorContains(t, err, "failed to fetch sequence_steps: outreach /sequenceSteps returned status 500")
		assert.Equal(t, retryCount+1, calls)
	})

	t.Run("transient 5xx recovers", func(t *testing.T) {
		calls := 0
		f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				writeJSONAPI(w, http.StatusServiceUnavailable, `{"errors":[{"id":"serviceUnavailable"}]}`)
				return
			}
			writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("sequenceState", 5, "2025-01-01T00:00:00.000Z")+`]}`)
		})
		s := connect(t, f.refreshURI())

		rows, _, err := readTable(t, s, "sequence_states", source.ReadOptions{})
		require.NoError(t, err)
		assert.Equal(t, []float64{5}, ids(rows))
	})

	t.Run("invalid JSON", func(t *testing.T) {
		f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
			writeJSONAPI(w, http.StatusOK, `<html>`)
		})
		s := connect(t, f.refreshURI())

		_, _, err := readTable(t, s, "opportunity_stages", source.ReadOptions{})
		require.ErrorContains(t, err, "failed to parse /opportunityStages response")
	})
}

func TestReadBoundsBatchesByBytes(t *testing.T) {
	f := newFakeOutreach(t, func(w http.ResponseWriter, r *http.Request) {
		items := make([]string, 0, 5)
		for i := 1; i <= 5; i++ {
			items = append(items, resourceJSON("task", i, "2025-01-01T00:00:00.000Z"))
		}
		writeJSONAPI(w, http.StatusOK, `{"data":[`+strings.Join(items, ",")+`]}`)
	})
	s := connect(t, f.refreshURI())

	rows, batches, err := readTable(t, s, "tasks", source.ReadOptions{MaxBatchBytes: 1})
	require.NoError(t, err)
	assert.Equal(t, []float64{1, 2, 3, 4, 5}, ids(rows))
	assert.Equal(t, 5, batches)
}

func testS2SKey(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return key, base64.StdEncoding.EncodeToString(pemBytes)
}

func TestParseURIS2S(t *testing.T) {
	key, keyB64 := testS2SKey(t)

	creds, err := parseURI("outreach://?s2s_app_id=app-guid&install_id=inst/1&private_key=" + url.QueryEscape(keyB64))
	require.NoError(t, err)
	assert.Equal(t, "app-guid", creds.s2sAppID)
	assert.True(t, key.Equal(creds.privateKey))
	assert.Equal(t, "https://api.outreach.io/api/app/installs/inst%2F1/actions/accessToken", creds.tokenURL)
	assert.Equal(t, defaultBaseURL, creds.baseURL)

	unescaped, err := parseURI("outreach://?s2s_app_id=a&install_id=i&private_key=" + keyB64)
	require.NoError(t, err, "a raw base64 key whose + decoded to spaces still parses")
	assert.True(t, key.Equal(unescaped.privateKey))

	for _, tt := range []struct{ uri, wantError string }{
		{"outreach://?s2s_app_id=a&install_id=i", "outreach requires s2s_app_id, install_id and private_key together"},
		{"outreach://?install_id=i&private_key=" + url.QueryEscape(keyB64), "outreach requires s2s_app_id, install_id and private_key together"},
		{"outreach://?s2s_app_id=a&install_id=i&private_key=" + url.QueryEscape(keyB64) + "&access_token=at", "outreach accepts either S2S credentials (s2s_app_id, install_id, private_key) or OAuth credentials, not both"},
		{"outreach://?s2s_app_id=a&install_id=i&private_key=" + url.QueryEscape(keyB64) + "&client_id=c&client_secret=s&refresh_token=r", "outreach accepts either S2S credentials (s2s_app_id, install_id, private_key) or OAuth credentials, not both"},
		{"outreach://?s2s_app_id=a&install_id=i&private_key=" + base64.StdEncoding.EncodeToString([]byte("not a pem")), "invalid outreach private_key: invalid key: Key must be a PEM encoded PKCS1 or PKCS8 key"},
	} {
		_, err := parseURI(tt.uri)
		require.EqualError(t, err, tt.wantError, tt.uri)
	}
}

func TestS2SMintsTokenFromPrivateKey(t *testing.T) {
	key, keyB64 := testS2SKey(t)
	var mints int
	var apiAuth []string
	f := newFakeOutreach(t, nil)
	f.api = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/app/installs/inst-1/actions/accessToken" {
			assert.Equal(t, http.MethodPost, r.Method)
			claims := jwt.RegisteredClaims{}
			_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), &claims,
				func(*jwt.Token) (any, error) { return &key.PublicKey, nil }, jwt.WithValidMethods([]string{"RS256"}))
			require.NoError(t, err)
			assert.Equal(t, "app-guid", claims.Issuer)
			assert.InDelta(t, time.Hour.Seconds(), claims.ExpiresAt.Sub(claims.IssuedAt.Time).Seconds(), 1)
			mints++
			writeJSONAPI(w, http.StatusOK, fmt.Sprintf(`{"data":{"type":"install","meta":{"accessToken":"s2s-%d"}}}`, mints))
			return
		}
		auth := r.Header.Get("Authorization")
		apiAuth = append(apiAuth, auth)
		if auth == "Bearer s2s-1" {
			writeJSONAPI(w, http.StatusUnauthorized, `{"errors":[{"id":"unauthorized"}]}`)
			return
		}
		writeJSONAPI(w, http.StatusOK, `{"data":[`+resourceJSON("prospect", 1, "2025-01-01T00:00:00.000Z")+`]}`)
	}
	s := connect(t, "outreach://?s2s_app_id=app-guid&install_id=inst-1&private_key="+url.QueryEscape(keyB64)+
		"&base_url="+url.QueryEscape(f.srv.URL+"/api/v2")+"&token_url="+url.QueryEscape(f.srv.URL+"/api/app/installs/inst-1/actions/accessToken"))

	rows, _, err := readTable(t, s, "prospects", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, []float64{1}, ids(rows))
	assert.Equal(t, []string{"Bearer s2s-1", "Bearer s2s-2"}, apiAuth, "a rejected S2S token is minted again")
	assert.Empty(t, f.tokenCalls(), "S2S never calls the OAuth token endpoint")

	for table := range oauthOnlyTables {
		_, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
		require.ErrorContains(t, err, "outreach table "+table+" is not available with S2S credentials", table)
	}
}
