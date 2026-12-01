package sageintacct

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      *intacctCredentials
		wantError string
	}{
		{
			name: "client credentials use the default endpoints",
			uri:  "sageintacct://?client_id=cid&client_secret=sec&username=api_user%40acme",
			want: &intacctCredentials{clientID: "cid", clientSecret: "sec", username: "api_user@acme", baseURL: defaultBaseURL, tokenURL: defaultBaseURL + "/oauth2/token"},
		},
		{
			name: "entity-level username keeps the pipe",
			uri:  "sageintacct://?client_id=cid&client_secret=sec&username=api_user@acme|US-100",
			want: &intacctCredentials{clientID: "cid", clientSecret: "sec", username: "api_user@acme|US-100", baseURL: defaultBaseURL, tokenURL: defaultBaseURL + "/oauth2/token"},
		},
		{
			name: "refresh token with entity",
			uri:  "sageintacct://?client_id=cid&client_secret=sec&refresh_token=r%2Bt&entity=US-100",
			want: &intacctCredentials{clientID: "cid", clientSecret: "sec", refreshToken: "r+t", entity: "US-100", baseURL: defaultBaseURL, tokenURL: defaultBaseURL + "/oauth2/token"},
		},
		{
			name: "access token only",
			uri:  "sageintacct://?access_token=at",
			want: &intacctCredentials{accessToken: "at", baseURL: defaultBaseURL, tokenURL: defaultBaseURL + "/oauth2/token"},
		},
		{
			name: "token_url follows base_url",
			uri:  "sageintacct://?access_token=at&base_url=http://127.0.0.1:8090/ia/api/v1/",
			want: &intacctCredentials{accessToken: "at", baseURL: "http://127.0.0.1:8090/ia/api/v1", tokenURL: "http://127.0.0.1:8090/ia/api/v1/oauth2/token"},
		},
		{
			name: "explicit token_url",
			uri:  "sageintacct://?client_id=cid&client_secret=sec&username=u@c&base_url=http://127.0.0.1:8090/ia/api/v1&token_url=http://127.0.0.1:9000/token",
			want: &intacctCredentials{clientID: "cid", clientSecret: "sec", username: "u@c", baseURL: "http://127.0.0.1:8090/ia/api/v1", tokenURL: "http://127.0.0.1:9000/token"},
		},
		{name: "wrong scheme", uri: "intacct://?access_token=at", wantError: "invalid sage intacct URI: must start with sageintacct://"},
		{name: "no credentials", uri: "sageintacct://", wantError: "sage intacct requires client_id + client_secret + username, client_id + client_secret + refresh_token, or access_token"},
		{name: "client id without a grant", uri: "sageintacct://?client_id=cid&client_secret=sec", wantError: "sage intacct requires username (client credentials) or refresh_token with client_id and client_secret"},
		{name: "username without secret", uri: "sageintacct://?client_id=cid&username=u@c", wantError: "sage intacct requires client_id and client_secret with username or refresh_token"},
		{name: "refresh token without client", uri: "sageintacct://?refresh_token=rt", wantError: "sage intacct requires client_id and client_secret with username or refresh_token"},
		{name: "both grants", uri: "sageintacct://?client_id=cid&client_secret=sec&username=u@c&refresh_token=rt", wantError: "sage intacct takes either username (client credentials) or refresh_token, not both"},
		{name: "relative base_url", uri: "sageintacct://?access_token=at&base_url=/ia/api/v1", wantError: `invalid sage intacct base_url "/ia/api/v1": must be an absolute http(s) URL`},
		{name: "non-http token_url", uri: "sageintacct://?access_token=at&token_url=ftp://example.com/token", wantError: `invalid sage intacct token_url "ftp://example.com/token": must be an absolute http(s) URL`},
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
	assert.Len(t, supportedTables, len(tableObjects)+1)
	for _, table := range supportedTables {
		assert.True(t, isValidTable(table), table)
	}
	for _, table := range []string{"", "Customers", "customer", "gl_account_balances", "accounts-receivable/customer"} {
		assert.False(t, isValidTable(table), table)
	}
}

func TestGetTableStrategies(t *testing.T) {
	s := NewSageIntacctSource()
	for name := range tableObjects {
		table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		require.NoError(t, err, name)
		assert.Equal(t, []string{"key"}, table.PrimaryKeys(), name)
		assert.Equal(t, "whenModified", table.IncrementalKey(), name)
		assert.Equal(t, config.StrategyMerge, table.Strategy(), name)
	}

	table, err := s.GetTable(context.Background(), source.TableRequest{Name: activityTable})
	require.NoError(t, err)
	assert.Empty(t, table.PrimaryKeys())
	assert.Equal(t, "entryDate", table.IncrementalKey())
	assert.Equal(t, config.StrategyDeleteInsert, table.Strategy())

	_, err = s.GetTable(context.Background(), source.TableRequest{Name: "budgets"})
	require.ErrorContains(t, err, "unsupported table: budgets")
}

func TestParseTable(t *testing.T) {
	name, p, err := parseTable("customers")
	require.NoError(t, err)
	assert.Equal(t, "customers", name)
	assert.Empty(t, p.Fields)

	name, p, err = parseTable("customers?fields=key,id,audit.modifiedDateTime")
	require.NoError(t, err)
	assert.Equal(t, "customers", name)
	assert.Equal(t, []string{"key", "id", "audit.modifiedDateTime"}, p.Fields)

	name, p, err = parseTable("gl_account_activity?dimensions=location,project")
	require.NoError(t, err)
	assert.Equal(t, activityTable, name)
	assert.Equal(t, []string{"location", "project"}, p.Dimensions)

	_, _, err = parseTable("gl_account_activity?dimensions=region")
	require.ErrorContains(t, err, `unsupported gl_account_activity dimension "region"`)
	_, _, err = parseTable("gl_account_activity?fields=key")
	require.ErrorContains(t, err, "gl_account_activity does not take fields")
	_, _, err = parseTable("customers?dimensions=location")
	require.ErrorContains(t, err, "only gl_account_activity takes dimensions")
	_, _, err = parseTable("customers?field=key")
	require.ErrorContains(t, err, "invalid sage intacct table")
}

func TestToRowNestsDottedFieldsAndLiftsWhenModified(t *testing.T) {
	var item map[string]any
	require.NoError(t, jsonUseNumber([]byte(`{
		"key": "68", "id": "C-1", "name": "Acme",
		"audit.modifiedDateTime": "2025-01-10T14:20:00Z", "audit.createdDateTime": "2024-02-01T10:00:00Z",
		"parent.key": null, "parent.id": null,
		"contacts.default.mailingAddress.city": "New York", "contacts.default.key": "301",
		"sum:baseAmount": "1.00"
	}`), &item))

	row := toRow(item)

	assert.Equal(t, "68", row["key"])
	assert.Equal(t, "2025-01-10T14:20:00Z", row["whenModified"])
	assert.Equal(t, map[string]any{"modifiedDateTime": "2025-01-10T14:20:00Z", "createdDateTime": "2024-02-01T10:00:00Z"}, row["audit"])
	assert.Equal(t, map[string]any{"key": nil, "id": nil}, row["parent"])
	assert.Equal(t, map[string]any{"default": map[string]any{"key": "301", "mailingAddress": map[string]any{"city": "New York"}}}, row["contacts"])
	assert.Equal(t, "1.00", row["sum:baseAmount"])
	assert.NotContains(t, row, "audit.modifiedDateTime")

	row = toRow(map[string]any{"key": "1", "status": "active", "status.label": "x"})
	assert.Equal(t, "active", row["status"], "a scalar is never overwritten by a nested field")
	assert.Equal(t, "x", row["status.label"])
	assert.Contains(t, row, "whenModified")
	assert.Nil(t, row["whenModified"])
}

func TestToActivityRow(t *testing.T) {
	row := toActivityRow(map[string]any{
		"entryDate": "2025-01-15", "glAccount.key": "120", "glAccount.id": "1200", "txnType": "credit",
		"currency.baseCurrency": "USD", "dimensions.location.id": "L1", "dimensions.project.id": nil, "sum:baseAmount": "1750.50",
	}, []string{"location", "project"})

	assert.Equal(t, map[string]any{
		"entryDate": "2025-01-15", "accountKey": "120", "accountId": "1200", "txnType": "credit", "baseCurrency": "USD",
		"locationId": "L1", "projectId": nil, "baseAmount": json.Number("1750.50"), "netAmount": json.Number("-1750.50"),
	}, row)

	assert.Equal(t, json.Number("-2.00"), signedAmount(json.Number("-2.00"), "debit"))
	assert.Equal(t, json.Number("2.00"), signedAmount(json.Number("-2.00"), "credit"))
	assert.Nil(t, signedAmount(nil, "credit"))
	assert.Nil(t, decimalNumber("n/a"))
	assert.Nil(t, decimalNumber(nil))
	assert.Equal(t, json.Number("5"), decimalNumber(json.Number("5")))
}

func TestIntervalFormatting(t *testing.T) {
	ts := time.Date(2025, 1, 1, 12, 0, 0, 700_000_000, time.FixedZone("x", 3*3600))
	assert.Equal(t, "2025-01-01T09:00:00Z", formatStart(ts))
	assert.Equal(t, "2025-01-01T09:00:01Z", formatEnd(ts), "the end is rounded up to the next second")
	exact := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, "2025-02-01T00:00:00Z", formatEnd(exact))
}

func TestRateLimitWait(t *testing.T) {
	h := http.Header{}
	_, ok := rateLimitWait(h)
	assert.False(t, ok)

	h.Set("X-IA-Throttle-Limit-Retry-After", "5")
	h.Set("X-IA-TENANT-Throttle-Limit-Retry-After", "60")
	wait, ok := rateLimitWait(h)
	require.True(t, ok)
	assert.Equal(t, time.Minute, wait, "the longest reset wins")

	h = http.Header{}
	h.Set(retryAfterHeader, "bogus")
	_, ok = rateLimitWait(h)
	assert.False(t, ok)
	h.Set(retryAfterHeader, "2.5")
	wait, ok = rateLimitWait(h)
	require.True(t, ok)
	assert.Equal(t, 2500*time.Millisecond, wait)
}

func TestParseAPIError(t *testing.T) {
	nested := []byte(`{"ia::result":{"ia::error":{"code":"invalidRequest","message":"Version is not supported."}},"ia::meta":{"totalError":1}}`)
	top := []byte(`{"ia::error":{"code":"GW-0010","message":"API rate limit exceeded"}}`)
	assert.Equal(t, &apiError{Code: "invalidRequest", Message: "Version is not supported."}, parseAPIError(nested))
	assert.Equal(t, "GW-0010", errorCode(top))
	assert.Nil(t, parseAPIError([]byte(`{"ia::result":[{"key":"1"}],"ia::meta":{"totalCount":1}}`)))
	assert.Nil(t, parseAPIError([]byte(`{"ia::result":{"fields":{}}}`)))
	assert.Nil(t, parseAPIError([]byte(`<html>`)))
	assert.Equal(t, "GW-0010: API rate limit exceeded", describeError(top))
	assert.Equal(t, "<html>", describeError([]byte(`<html>`)))
}

func TestJSONUseNumberKeepsLargeNumbers(t *testing.T) {
	var page queryResponse
	require.NoError(t, jsonUseNumber([]byte(`{"ia::result":[{"key":9007199254740993}],"ia::meta":{"next":null}}`), &page))
	assert.Equal(t, json.Number("9007199254740993"), page.Result[0]["key"])
	assert.Equal(t, json.Number(""), page.Meta.Next)
}

// fakeIntacct is an httptest server that answers like the Intacct REST API: OAuth token, model
// and query services. Tests replace query to shape the query responses.
type fakeIntacct struct {
	t      *testing.T
	server *httptest.Server

	mu          sync.Mutex
	tokenCalls  []tokenCall
	queries     []queryCall
	modelCalls  []http.Header
	issued      int
	tokenStatus int
	reject      map[string]bool
	model       string
	query       func(w http.ResponseWriter, q queryRequest, n int)
}

type tokenCall struct {
	contentType string
	params      map[string]string
}

type queryCall struct {
	header http.Header
	body   queryRequest
}

func newFakeIntacct(t *testing.T) *fakeIntacct {
	t.Helper()
	f := &fakeIntacct{t: t, reject: map[string]bool{}, model: `{"ia::result":{
		"fields":{"key":{"type":"string"},"id":{"type":"string"},"name":{"type":"string"},"taxId":{"type":"string","writeOnly":true}},
		"groups":{"audit":{"fields":{"createdDateTime":{"format":"date-time"},"modifiedDateTime":{"format":"date-time"}}},
			"contacts":{"refs":{"default":{"fields":{"key":{},"id":{}}}}}},
		"refs":{"parent":{"apiObject":"accounts-receivable/customer","fields":{"key":{},"id":{},"href":{"readOnly":true}}}},
		"lists":["lines"]}}`}
	mux := http.NewServeMux()
	mux.HandleFunc("/ia/api/v1/oauth2/token", f.token)
	mux.HandleFunc("/ia/api/v1/services/core/model", f.handleModel)
	mux.HandleFunc("/ia/api/v1/services/core/query", f.handleQuery)
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeIntacct) baseURL() string {
	return f.server.URL + "/ia/api/v1"
}

func (f *fakeIntacct) clientCredentialsURI(extra string) string {
	return "sageintacct://?client_id=cid&client_secret=sec&username=api_user@acme&base_url=" + url.QueryEscape(f.baseURL()) + extra
}

func (f *fakeIntacct) token(w http.ResponseWriter, r *http.Request) {
	require.Equal(f.t, http.MethodPost, r.Method)
	body, err := io.ReadAll(r.Body)
	require.NoError(f.t, err)
	params := map[string]string{}
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		require.NoError(f.t, json.Unmarshal(body, &params))
	} else {
		values, err := url.ParseQuery(string(body))
		require.NoError(f.t, err)
		for k := range values {
			params[k] = values.Get(k)
		}
	}

	f.mu.Lock()
	f.tokenCalls = append(f.tokenCalls, tokenCall{contentType: ct, params: params})
	f.issued++
	n, status := f.issued, f.tokenStatus
	f.mu.Unlock()

	if status != 0 {
		writeJSON(w, status, `{"ia::result":{"ia::error":{"code":"GW-0011","message":"Invalid Request"}}}`)
		return
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"token_type":"Bearer","access_token":"at-%d","refresh_token":"rt-%d","expires_in":43200}`, n, n))
}

func (f *fakeIntacct) authorized(w http.ResponseWriter, r *http.Request) bool {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	rejected := f.reject[token]
	f.mu.Unlock()
	if token == "" || rejected {
		writeJSON(w, http.StatusUnauthorized, `{"ia::error":{"code":"GW-0040","message":"Expired token"}}`)
		return false
	}
	return true
}

func (f *fakeIntacct) handleModel(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(w, r) {
		return
	}
	require.Equal(f.t, http.MethodGet, r.Method)
	f.mu.Lock()
	f.modelCalls = append(f.modelCalls, r.Header.Clone())
	f.mu.Unlock()
	assert.Equal(f.t, "accounts-receivable/customer", r.URL.Query().Get("name"))
	writeJSON(w, http.StatusOK, f.model)
}

func (f *fakeIntacct) handleQuery(w http.ResponseWriter, r *http.Request) {
	if !f.authorized(w, r) {
		return
	}
	require.Equal(f.t, http.MethodPost, r.Method)
	require.Equal(f.t, "application/json", r.Header.Get("Content-Type"))
	var q queryRequest
	require.NoError(f.t, json.NewDecoder(r.Body).Decode(&q))
	f.mu.Lock()
	f.queries = append(f.queries, queryCall{header: r.Header.Clone(), body: q})
	n := len(f.queries)
	handler := f.query
	f.mu.Unlock()
	if handler == nil {
		writeJSON(w, http.StatusOK, `{"ia::result":[],"ia::meta":{"totalCount":0,"start":1,"pageSize":4000,"next":null,"previous":null}}`)
		return
	}
	handler(w, q, n)
}

func (f *fakeIntacct) queryCalls() []queryCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]queryCall(nil), f.queries...)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func page(rows []string, start, total int, next any) string {
	nextJSON := "null"
	if next != nil {
		nextJSON = fmt.Sprint(next)
	}
	return fmt.Sprintf(`{"ia::result":[%s],"ia::meta":{"totalCount":%d,"start":%d,"pageSize":4000,"next":%s,"previous":null}}`,
		strings.Join(rows, ","), total, start, nextJSON)
}

func customer(key int, modified string) string {
	return fmt.Sprintf(`{"key":"%d","id":"C-%d","name":"Customer %d","audit.modifiedDateTime":"%s","audit.createdDateTime":"2024-01-01T00:00:00Z","parent.key":null,"parent.id":null,"parent.href":null}`, key, key, key, modified)
}

func connect(t *testing.T, uri string) *SageIntacctSource {
	t.Helper()
	s := NewSageIntacctSource()
	s.retryWait = time.Millisecond
	s.rateLimitWait = time.Millisecond
	require.NoError(t, s.Connect(context.Background(), uri))
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func readTable(t *testing.T, s *SageIntacctSource, table string, opts source.ReadOptions) ([]map[string]any, int, error) {
	t.Helper()
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
	require.NoError(t, err)
	ch, err := tbl.Read(context.Background(), opts)
	require.NoError(t, err)

	var rows []map[string]any
	batches := 0
	var readErr error
	for res := range ch {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		batches++
		rec := res.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]any{}
			for c, field := range rec.Schema().Fields() {
				col := rec.Column(c)
				if col.IsNull(i) {
					row[field.Name] = nil
					continue
				}
				var v any
				require.NoError(t, jsonUseNumber([]byte(col.(array.ExtensionArray).Storage().(*array.String).Value(i)), &v))
				row[field.Name] = v
			}
			rows = append(rows, row)
		}
		rec.Release()
	}
	return rows, batches, readErr
}

func keys(rows []map[string]any) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, fmt.Sprint(r["key"]))
	}
	return out
}

func TestConnectUsesClientCredentialsGrant(t *testing.T) {
	f := newFakeIntacct(t)
	connect(t, f.clientCredentialsURI(""))

	require.Len(t, f.tokenCalls, 1)
	assert.Equal(t, "application/json", f.tokenCalls[0].contentType, "the docs send client_credentials as JSON")
	assert.Equal(t, map[string]string{
		"grant_type": "client_credentials", "client_id": "cid", "client_secret": "sec", "username": "api_user@acme",
	}, f.tokenCalls[0].params)
}

func TestConnectUsesRefreshTokenGrant(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, "sageintacct://?client_id=cid&client_secret=sec&refresh_token=rt-0&base_url="+url.QueryEscape(f.baseURL()))

	require.Len(t, f.tokenCalls, 1)
	assert.Equal(t, "application/x-www-form-urlencoded", f.tokenCalls[0].contentType)
	assert.Equal(t, map[string]string{
		"grant_type": "refresh_token", "client_id": "cid", "client_secret": "sec", "refresh_token": "rt-0",
	}, f.tokenCalls[0].params)
	assert.Equal(t, "rt-1", s.tokens.refreshToken, "the newest refresh token is kept for later renewals")
}

func TestConnectReportsTokenErrors(t *testing.T) {
	f := newFakeIntacct(t)
	f.tokenStatus = http.StatusUnauthorized
	s := NewSageIntacctSource()
	err := s.Connect(context.Background(), f.clientCredentialsURI(""))
	require.ErrorContains(t, err, "sage intacct token endpoint returned status 401: GW-0011: Invalid Request")
}

func TestTokenIsRenewedBeforeItExpires(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, f.tokenCalls, 1, "a fresh token is reused")

	s.tokens.expiry = time.Now().Add(time.Minute)
	_, _, err = readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, f.tokenCalls, 2, "a token about to expire is renewed")
	assert.Equal(t, "Bearer at-2", f.queryCalls()[1].header.Get("Authorization"))
}

func TestReadRenewsTokenOnceAfter401(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))
	f.reject["at-1"] = true

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	assert.Len(t, f.tokenCalls, 2)
	assert.Equal(t, "Bearer at-2", f.queryCalls()[0].header.Get("Authorization"))
}

func TestReadFailsWhenRenewedTokenIsAlsoRejected(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))
	f.reject["at-1"] = true
	f.reject["at-2"] = true

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.ErrorContains(t, err, "returned status 401: GW-0040: Expired token")
	assert.Len(t, f.tokenCalls, 2, "only one renewal per request")
}

func TestAccessTokenWithoutCredentialsIsNotRenewed(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, "sageintacct://?access_token=bad&base_url="+url.QueryEscape(f.baseURL()))
	f.reject["bad"] = true

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.ErrorContains(t, err, "returned status 401")
	assert.Empty(t, f.tokenCalls)
}

func TestReadBuildsFieldsFromModelAndPaginatesToLastPage(t *testing.T) {
	f := newFakeIntacct(t)
	f.query = func(w http.ResponseWriter, q queryRequest, n int) {
		switch q.Start {
		case 1:
			writeJSON(w, http.StatusOK, page([]string{customer(1, "2025-01-01T00:00:00Z"), customer(2, "2025-01-02T00:00:00Z")}, 1, 5, 3))
		case 3:
			writeJSON(w, http.StatusOK, page([]string{customer(3, "2025-01-03T00:00:00Z"), customer(4, "2025-01-04T00:00:00Z")}, 3, 5, 5))
		case 5:
			writeJSON(w, http.StatusOK, page([]string{customer(5, "2025-01-05T00:00:00Z")}, 5, 5, nil))
		default:
			t.Errorf("unexpected start %d", q.Start)
		}
	}
	s := connect(t, f.clientCredentialsURI(""))

	rows, batches, err := readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"1", "2", "3", "4", "5"}, keys(rows))
	assert.Equal(t, 3, batches, "one batch per page")
	assert.Equal(t, "2025-01-05T00:00:00Z", rows[4]["whenModified"])
	assert.Equal(t, map[string]any{"key": nil, "id": nil, "href": nil}, rows[0]["parent"])

	calls := f.queryCalls()
	require.Len(t, calls, 3)
	assert.Len(t, f.modelCalls, 1, "the model is read once per table")
	for i, c := range calls {
		assert.Equal(t, "accounts-receivable/customer", c.body.Object)
		assert.Equal(t, []string{
			"audit.createdDateTime", "audit.modifiedDateTime", "contacts.default.id", "contacts.default.key",
			"id", "key", "name", "parent.href", "parent.id", "parent.key",
		}, c.body.Fields, "writeOnly fields and owned lists are not queried")
		assert.Equal(t, []map[string]string{{"key": "asc"}}, c.body.OrderBy)
		assert.Equal(t, maxPageSize, c.body.Size)
		assert.Equal(t, map[string]any{"includePrivate": true}, c.body.FilterParameters)
		assert.Empty(t, c.body.Filters, "no interval means no filter")
		assert.Equal(t, []int{1, 3, 5}[i], c.body.Start)
		assert.Empty(t, c.header.Get(entityHeader))
	}
}

func TestReadUsesFieldsFromTableParams(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))

	_, _, err := readTable(t, s, "customers?fields=id,name", source.ReadOptions{})
	require.NoError(t, err)
	assert.Empty(t, f.modelCalls)
	assert.Equal(t, []string{"id", "name", "key", "audit.modifiedDateTime"}, f.queryCalls()[0].body.Fields)
}

func TestReadSendsWhenModifiedFilter(t *testing.T) {
	ptr := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		require.NoError(t, err)
		return &v
	}
	tests := []struct {
		name  string
		opts  source.ReadOptions
		wants []map[string]map[string]any
	}{
		{
			name: "start and end",
			opts: source.ReadOptions{IntervalStart: ptr("2025-01-01T00:00:00Z"), IntervalEnd: ptr("2025-02-01T00:00:00.5Z")},
			wants: []map[string]map[string]any{
				{"$gte": {"audit.modifiedDateTime": "2025-01-01T00:00:00Z"}},
				{"$lte": {"audit.modifiedDateTime": "2025-02-01T00:00:01Z"}},
			},
		},
		{
			name:  "start only",
			opts:  source.ReadOptions{IntervalStart: ptr("2025-01-01T03:00:00+03:00")},
			wants: []map[string]map[string]any{{"$gte": {"audit.modifiedDateTime": "2025-01-01T00:00:00Z"}}},
		},
		{
			name:  "end only",
			opts:  source.ReadOptions{IntervalEnd: ptr("2025-02-01T00:00:00Z")},
			wants: []map[string]map[string]any{{"$lte": {"audit.modifiedDateTime": "2025-02-01T00:00:00Z"}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeIntacct(t)
			f.query = func(w http.ResponseWriter, q queryRequest, n int) {
				if n == 1 {
					writeJSON(w, http.StatusOK, page([]string{customer(1, "2025-01-15T00:00:00Z")}, 1, 2, 2))
					return
				}
				writeJSON(w, http.StatusOK, page([]string{customer(2, "2025-01-16T00:00:00Z")}, 2, 2, nil))
			}
			s := connect(t, f.clientCredentialsURI(""))

			rows, _, err := readTable(t, s, "customers", tt.opts)
			require.NoError(t, err)
			assert.Len(t, rows, 2)
			for _, c := range f.queryCalls() {
				assert.Equal(t, tt.wants, c.body.Filters, "the filter is kept on every page")
			}
		})
	}
}

func TestReadSendsEntityHeader(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI("&entity=US-100"))

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, f.modelCalls, 1)
	assert.Equal(t, "US-100", f.modelCalls[0].Get(entityHeader))
	assert.Equal(t, "US-100", f.queryCalls()[0].header.Get(entityHeader))
}

func TestReadEmptyResult(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))

	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	rows, batches, err := readTable(t, s, "customers", source.ReadOptions{IntervalStart: &start})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Zero(t, batches)
	assert.Len(t, f.queryCalls(), 1)
}

func TestReadStopsOnEmptyPageAndRejectsNonAdvancingNext(t *testing.T) {
	f := newFakeIntacct(t)
	f.query = func(w http.ResponseWriter, q queryRequest, n int) {
		writeJSON(w, http.StatusOK, page(nil, q.Start, 10, 5))
	}
	s := connect(t, f.clientCredentialsURI(""))
	rows, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	assert.Len(t, f.queryCalls(), 1)

	f2 := newFakeIntacct(t)
	f2.query = func(w http.ResponseWriter, q queryRequest, n int) {
		writeJSON(w, http.StatusOK, page([]string{customer(n, "2025-01-01T00:00:00Z")}, q.Start, 10, 1))
	}
	s = connect(t, f2.clientCredentialsURI(""))
	_, _, err = readTable(t, s, "customers", source.ReadOptions{})
	require.ErrorContains(t, err, "non-advancing next start 1")
}

func TestReadAccountActivity(t *testing.T) {
	f := newFakeIntacct(t)
	f.query = func(w http.ResponseWriter, q queryRequest, n int) {
		writeJSON(w, http.StatusOK, page([]string{
			`{"entryDate":"2025-01-15","glAccount.key":"120","glAccount.id":"1200","txnType":"debit","currency.baseCurrency":"USD","dimensions.location.id":"L1","dimensions.project.id":null,"sum:baseAmount":"1750.50"}`,
			`{"entryDate":"2025-01-15","glAccount.key":"400","glAccount.id":"4000","txnType":"credit","currency.baseCurrency":"USD","dimensions.location.id":"L1","dimensions.project.id":null,"sum:baseAmount":"1750.50"}`,
		}, 1, 2, nil))
	}
	s := connect(t, f.clientCredentialsURI(""))

	// In UTC these are January 14 and February 1; delete+insert deletes January 15 to 31.
	start := time.Date(2025, 1, 15, 1, 0, 0, 0, time.FixedZone("+03", 3*3600))
	end := time.Date(2025, 1, 31, 22, 0, 0, 0, time.FixedZone("-05", -5*3600))
	rows, _, err := readTable(t, s, "gl_account_activity?dimensions=location,project", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	assert.Equal(t, json.Number("1750.50"), rows[0]["netAmount"])
	assert.Equal(t, json.Number("-1750.50"), rows[1]["netAmount"])
	assert.Equal(t, "L1", rows[1]["locationId"])
	assert.Nil(t, rows[1]["projectId"])

	assert.Empty(t, f.modelCalls)
	q := f.queryCalls()[0].body
	assert.Equal(t, "general-ledger/journal-entry-line", q.Object)
	assert.Equal(t, []string{
		"entryDate", "glAccount.key", "glAccount.id", "txnType", "currency.baseCurrency",
		"dimensions.location.id", "dimensions.project.id", "sum:baseAmount",
	}, q.Fields)
	assert.Equal(t, []map[string]map[string]any{
		{"$in": {"state": []any{"posted", "reversalPending", "reversed", "reversal"}}},
		{"$gte": {"entryDate": "2025-01-15"}},
		{"$lte": {"entryDate": "2025-01-31"}},
	}, q.Filters, "whole days in the bounds' own zone, both ends inclusive, as delete+insert deletes them")
	assert.Equal(t, map[string]string{"entryDate": "asc"}, q.OrderBy[0])
	assert.Len(t, q.OrderBy, 7)
}

func TestReadAccountActivityDefaultsToLocationAndDepartment(t *testing.T) {
	f := newFakeIntacct(t)
	s := connect(t, f.clientCredentialsURI(""))

	rows, _, err := readTable(t, s, "gl_account_activity", source.ReadOptions{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	q := f.queryCalls()[0].body
	assert.Contains(t, q.Fields, "dimensions.location.id")
	assert.Contains(t, q.Fields, "dimensions.department.id")
	assert.Len(t, q.Filters, 1, "only the posted-state filter without an interval")
}

func TestRetriesRateLimitAndRecovers(t *testing.T) {
	tests := []struct {
		name   string
		status int
	}{
		{name: "429 with GW-0010", status: http.StatusTooManyRequests},
		{name: "GW-0010 under another 4xx", status: http.StatusBadRequest},
		{name: "503 overload", status: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeIntacct(t)
			f.query = func(w http.ResponseWriter, q queryRequest, n int) {
				if n == 1 {
					w.Header().Set("X-IA-Throttle-Limit-Retry-After", "0")
					writeJSON(w, tt.status, `{"ia::error":{"code":"GW-0010","message":"API rate limit exceeded"}}`)
					return
				}
				writeJSON(w, http.StatusOK, page([]string{customer(1, "2025-01-01T00:00:00Z")}, 1, 1, nil))
			}
			s := connect(t, f.clientCredentialsURI(""))

			rows, _, err := readTable(t, s, "customers", source.ReadOptions{})
			require.NoError(t, err)
			assert.Len(t, rows, 1)
			assert.Len(t, f.queryCalls(), 2)
		})
	}
}

func TestRateLimitWaitsForThrottleHeader(t *testing.T) {
	f := newFakeIntacct(t)
	f.query = func(w http.ResponseWriter, q queryRequest, n int) {
		if n == 1 {
			w.Header().Set("X-IA-Throttle-Limit-Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, `{"ia::error":{"code":"GW-0010","message":"API rate limit exceeded"}}`)
			return
		}
		writeJSON(w, http.StatusOK, page(nil, 1, 0, nil))
	}
	s := connect(t, f.clientCredentialsURI(""))

	started := time.Now()
	_, _, err := readTable(t, s, "customers?fields=key", source.ReadOptions{})
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(started), 900*time.Millisecond)
}

func TestReadErrors(t *testing.T) {
	tests := []struct {
		name      string
		handler   func(w http.ResponseWriter, n int)
		wantCalls int
		wantError string
	}{
		{
			name: "4xx error envelope fails immediately",
			handler: func(w http.ResponseWriter, n int) {
				writeJSON(w, http.StatusBadRequest, `{"ia::result":{"ia::error":{"code":"invalidRequest","message":"Field foo is not valid"}},"ia::meta":{"totalCount":1,"totalSuccess":0,"totalError":1}}`)
			},
			wantCalls: 1,
			wantError: "failed to fetch customers: sage intacct /services/core/query returned status 400: invalidRequest: Field foo is not valid",
		},
		{
			name: "module not subscribed",
			handler: func(w http.ResponseWriter, n int) {
				writeJSON(w, http.StatusUnprocessableEntity, `{"ia::error":{"code":"operationFailed","message":"The Contracts application is not subscribed"}}`)
			},
			wantCalls: 1,
			wantError: "returned status 422: operationFailed: The Contracts application is not subscribed",
		},
		{
			name: "5xx is retried and then returned",
			handler: func(w http.ResponseWriter, n int) {
				writeJSON(w, http.StatusInternalServerError, `{"ia::error":{"code":"GW-0001","message":"Unable to process request"}}`)
			},
			wantCalls: retryCount + 1,
			wantError: "returned status 500: GW-0001: Unable to process request",
		},
		{
			name: "transient 5xx recovers",
			handler: func(w http.ResponseWriter, n int) {
				if n == 1 {
					writeJSON(w, http.StatusBadGateway, `bad gateway`)
					return
				}
				writeJSON(w, http.StatusOK, page(nil, 1, 0, nil))
			},
			wantCalls: 2,
		},
		{
			name: "error envelope with a 200",
			handler: func(w http.ResponseWriter, n int) {
				writeJSON(w, http.StatusOK, `{"ia::result":{"ia::error":{"code":"operationFailed","message":"Query failed"}}}`)
			},
			wantCalls: 1,
			wantError: "returned error operationFailed: Query failed",
		},
		{
			name: "invalid JSON",
			handler: func(w http.ResponseWriter, n int) {
				writeJSON(w, http.StatusOK, `{"ia::result":[`)
			},
			wantCalls: 1,
			wantError: "failed to parse query response for accounts-receivable/customer",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeIntacct(t)
			f.query = func(w http.ResponseWriter, q queryRequest, n int) { tt.handler(w, n) }
			s := connect(t, f.clientCredentialsURI(""))

			_, _, err := readTable(t, s, "customers", source.ReadOptions{})
			if tt.wantError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantError)
			}
			assert.Len(t, f.queryCalls(), tt.wantCalls)
		})
	}
}

func TestModelErrorsNameTheTable(t *testing.T) {
	f := newFakeIntacct(t)
	f.model = `{"ia::result":{"ia::error":{"code":"invalidRequest","message":"Object not found"}}}`
	s := connect(t, f.clientCredentialsURI(""))

	_, _, err := readTable(t, s, "customers", source.ReadOptions{})
	require.ErrorContains(t, err, "failed to read the accounts-receivable/customer model for customers")
	assert.Empty(t, f.queryCalls())
}

func TestReadBoundsBatchesByBytes(t *testing.T) {
	f := newFakeIntacct(t)
	f.query = func(w http.ResponseWriter, q queryRequest, n int) {
		rows := make([]string, 0, 10)
		for i := 1; i <= 10; i++ {
			rows = append(rows, customer(i, "2025-01-01T00:00:00Z"))
		}
		writeJSON(w, http.StatusOK, page(rows, 1, 10, nil))
	}
	s := connect(t, f.clientCredentialsURI(""))

	rows, batches, err := readTable(t, s, "customers", source.ReadOptions{MaxBatchBytes: 1})
	require.NoError(t, err)
	assert.Len(t, rows, 10)
	assert.Equal(t, 10, batches, "every row exceeds the cap, so each lands in its own batch")
}
