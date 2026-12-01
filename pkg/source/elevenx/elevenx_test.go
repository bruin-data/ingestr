package elevenx

import (
	"context"
	"encoding/json"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testAPIKey = "test-key"

func TestParseURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      *credentials
		errSubstr string
	}{
		{
			name: "api key and org id with default base url",
			uri:  "11x://?api_key=abc&org_id=organization-test-123",
			want: &credentials{apiKey: "abc", orgID: "organization-test-123", baseURL: defaultBaseURL},
		},
		{
			name: "org id is optional at parse time",
			uri:  "11x://?api_key=abc",
			want: &credentials{apiKey: "abc", baseURL: defaultBaseURL},
		},
		{
			name: "custom base url without trailing slash",
			uri:  "11x://?api_key=abc&base_url=http%3A%2F%2F127.0.0.1%3A8080%2Fapi%2Fv1%2F",
			want: &credentials{apiKey: "abc", baseURL: "http://127.0.0.1:8080/api/v1"},
		},
		{
			name: "escaped api key",
			uri:  "11x://?api_key=sk%2Fab%3Dc",
			want: &credentials{apiKey: "sk/ab=c", baseURL: defaultBaseURL},
		},
		{name: "wrong scheme", uri: "elevenx://?api_key=abc", errSubstr: "must start with 11x://"},
		{name: "no params", uri: "11x://", errSubstr: "api_key is required"},
		{name: "empty api key", uri: "11x://?api_key=&org_id=o", errSubstr: "api_key is required"},
		{name: "relative base url", uri: "11x://?api_key=abc&base_url=/api/v1", errSubstr: "invalid base_url"},
		{name: "non-http base url", uri: "11x://?api_key=abc&base_url=ftp://host/api", errSubstr: "invalid base_url"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.errSubstr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.errSubstr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, table := range []string{"agents", "outcomes", "input_variables", "extracted_variables", "credit_usage", "conversations"} {
		assert.True(t, isValidTable(table), table)
	}
	for _, table := range []string{"", "Agents", "calls", "recordings", "credits"} {
		assert.False(t, isValidTable(table), table)
	}
}

func TestGetTableConfig(t *testing.T) {
	src := NewElevenXSource()
	src.orgID = "org"

	tests := []struct {
		table          string
		primaryKeys    []string
		incrementalKey string
		strategy       config.IncrementalStrategy
	}{
		{"agents", []string{"agentId"}, "", config.StrategyReplace},
		{"outcomes", []string{"agentId", "outcomeDefinitionId"}, "", config.StrategyReplace},
		{"input_variables", []string{"agentId", "slug"}, "", config.StrategyReplace},
		{"extracted_variables", []string{"agentId", "slug"}, "", config.StrategyReplace},
		{"credit_usage", nil, "date", config.StrategyDeleteInsert},
		{"conversations", []string{"callId"}, "updatedAt", config.StrategyMerge},
	}
	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			table, err := src.GetTable(context.Background(), source.TableRequest{Name: tt.table})
			require.NoError(t, err)
			assert.Equal(t, tt.primaryKeys, table.PrimaryKeys())
			assert.Equal(t, tt.incrementalKey, table.IncrementalKey())
			assert.Equal(t, tt.strategy, table.Strategy())
			ignoring, ok := table.(source.IntervalIgnoringTable)
			require.True(t, ok)
			assert.Equal(t, tt.strategy == config.StrategyReplace, ignoring.IgnoresInterval())
		})
	}

	_, err := src.GetTable(context.Background(), source.TableRequest{Name: "recordings"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported table")
}

func TestGetTableRequiresOrgIDForAgentTables(t *testing.T) {
	src := NewElevenXSource()
	for _, table := range []string{"agents", "outcomes", "input_variables", "extracted_variables", "conversations"} {
		_, err := src.GetTable(context.Background(), source.TableRequest{Name: table})
		require.Error(t, err, table)
		assert.Contains(t, err.Error(), "org_id is required")
	}
	_, err := src.GetTable(context.Background(), source.TableRequest{Name: "credit_usage"})
	require.NoError(t, err)
}

func TestCreditUsageDays(t *testing.T) {
	now := time.Date(2026, 11, 20, 15, 4, 5, 0, time.UTC)
	ts := func(s string) *time.Time {
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return &v
	}

	tests := []struct {
		name       string
		start, end *time.Time
		wantFirst  string
		wantLast   string
	}{
		{"no interval is current month to today", nil, nil, "2026-11-01", "2026-11-20"},
		{"midnight bounds are inclusive", ts("2026-10-01T00:00:00Z"), ts("2026-10-03T00:00:00Z"), "2026-10-01", "2026-10-03"},
		{"mid-day bounds cover their whole days", ts("2026-10-01T12:00:00Z"), ts("2026-10-03T23:59:59Z"), "2026-10-01", "2026-10-03"},
		{"future end is clamped to today", ts("2026-11-18T00:00:00Z"), ts("2026-12-31T00:00:00Z"), "2026-11-18", "2026-11-20"},
		{"start only runs to today", ts("2026-11-19T00:00:00Z"), nil, "2026-11-19", "2026-11-20"},
		{"non-UTC offsets keep their own calendar day", ts("2026-10-01T02:00:00+02:00"), ts("2026-10-02T01:00:00+02:00"), "2026-10-01", "2026-10-02"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, last := creditUsageDays(tt.start, tt.end, now)
			assert.Equal(t, tt.wantFirst, first.Format(dateLayout))
			assert.Equal(t, tt.wantLast, last.Format(dateLayout))
		})
	}
}

func TestConversationDays(t *testing.T) {
	now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	start := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)

	first, last := conversationDays(nil, nil, now)
	assert.Equal(t, "2026-10-22", first.Format(dateLayout))
	assert.Equal(t, "2026-11-20", last.Format(dateLayout))

	first, last = conversationDays(&start, &end, now)
	assert.Equal(t, "2026-11-01", first.Format(dateLayout))
	assert.Equal(t, "2026-11-05", last.Format(dateLayout))

	first, last = conversationDays(&start, nil, now)
	assert.Equal(t, "2026-11-01", first.Format(dateLayout))
	assert.Equal(t, "2026-11-20", last.Format(dateLayout))
}

// fakeAPI reproduces the documented request/response shapes of the 11x API
// (https://docs.julian.11x.ai/openapi.json) for the endpoints the source reads.
type fakeAPI struct {
	mu       sync.Mutex
	requests []*url.URL
	headers  []string

	orgID         string
	agents        []map[string]interface{}
	outcomes      map[string][]map[string]interface{}
	creditsByDay  map[string][]map[string]interface{}
	sequencesByDy map[string]map[string][]string // agentId -> day -> sequence ids
	metadata      map[string][]map[string]interface{}
}

func (f *fakeAPI) log(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.URL)
	f.headers = append(f.headers, r.Header.Get(apiKeyHeader))
}

func (f *fakeAPI) paths(prefix string) []*url.URL {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*url.URL
	for _, u := range f.requests {
		if strings.HasPrefix(u.Path, prefix) {
			out = append(out, u)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.log(r)
	if r.Header.Get(apiKeyHeader) != testAPIKey {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "INVALID_API_KEY", "message": "API key missing or invalid"})
		return
	}

	q := r.URL.Query()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	switch {
	case path == "/agents":
		if q.Get("orgId") != f.orgID {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "INVALID_ORG_ID", "message": "orgId does not match API key"})
			return
		}
		page := 1
		if p := q.Get("page"); p != "" {
			page, _ = strconv.Atoi(p)
		}
		const pageSize = 100
		total := len(f.agents)
		totalPages := (total + pageSize - 1) / pageSize
		from := min((page-1)*pageSize, total)
		to := min(from+pageSize, total)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"agents": f.agents[from:to],
			"pagination": map[string]interface{}{
				"page": page, "pageSize": pageSize, "totalItems": total, "totalPages": totalPages, "hasMore": page < totalPages,
			},
		})
	case strings.HasPrefix(path, "/agents/") && strings.HasSuffix(path, "/outcomes"):
		agentID := strings.TrimSuffix(strings.TrimPrefix(path, "/agents/"), "/outcomes")
		outcomes := f.outcomes[agentID]
		if outcomes == nil {
			outcomes = []map[string]interface{}{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"outcomes": outcomes})
	case strings.HasPrefix(path, "/agents/") && strings.HasSuffix(path, "/input-variables"):
		agentID := strings.TrimSuffix(strings.TrimPrefix(path, "/agents/"), "/input-variables")
		writeJSON(w, http.StatusOK, map[string]interface{}{"inputVariables": []map[string]interface{}{
			{"slug": "account_id", "displayName": "Account ID", "description": "CRM account for " + agentID},
		}})
	case strings.HasPrefix(path, "/agents/") && strings.HasSuffix(path, "/extracted-variables"):
		writeJSON(w, http.StatusOK, map[string]interface{}{"extractedVariables": []map[string]interface{}{
			{"slug": "budget", "displayName": "Budget", "description": "Stated budget", "type": "NUMBER"},
			{"slug": "stage", "displayName": "Stage", "description": "Buying stage", "type": "DROPDOWN", "dropdownOptions": []string{"early", "late"}},
		}})
	case path == "/credits/usage":
		start, end := q.Get("startDate"), q.Get("endDate")
		if start == "" || end == "" || q.Get("month") != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "INVALID_DATE_RANGE", "message": "startDate and endDate are required"})
			return
		}
		agents := f.creditsByDay[start]
		if agents == nil {
			agents = []map[string]interface{}{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"period":       map[string]interface{}{"type": "range", "startDate": start, "endDate": end},
			"organization": map[string]interface{}{"allocatedCredits": nil, "spentCredits": 0, "remainingCredits": nil, "percentageUsed": nil},
			"agents":       agents,
		})
	case strings.HasPrefix(path, "/conversations/search/"):
		agentID := strings.TrimPrefix(path, "/conversations/search/")
		start, end := q.Get("start"), q.Get("end")
		if start == "" || end == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "INVALID_DATE_RANGE", "message": "start and end are required"})
			return
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		if limit < 1 || limit > 500 || offset < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "INVALID_PAGINATION", "message": "bad limit/offset"})
			return
		}
		ids := f.sequencesByDy[agentID][start]
		from := min(offset, len(ids))
		to := min(from+limit, len(ids))
		page := ids[from:to]
		if page == nil {
			page = []string{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"sequenceIds": page,
			"pagination":  map[string]interface{}{"total": len(ids), "limit": limit, "offset": offset, "hasMore": to < len(ids)},
		})
	case strings.HasPrefix(path, "/conversations/metadata/"):
		sequenceID := strings.TrimPrefix(path, "/conversations/metadata/")
		rows, ok := f.metadata[sequenceID]
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "CONVERSATION_NOT_FOUND", "message": "not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"sequenceId": sequenceID, "metadata": rows})
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "NOT_FOUND", "message": path})
	}
}

func newTestSource(t *testing.T, serverURL string) *ElevenXSource {
	t.Helper()
	src := NewElevenXSource()
	src.retryWait = 10 * time.Millisecond
	src.retryMaxWait = 50 * time.Millisecond
	src.rateLimit = 1000
	src.now = func() time.Time { return time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC) }
	uri := "11x://?api_key=" + testAPIKey + "&org_id=org-1&base_url=" + url.QueryEscape(serverURL+"/api/v1")
	require.NoError(t, src.Connect(context.Background(), uri))
	t.Cleanup(func() { _ = src.Close(context.Background()) })
	return src
}

type readResult struct {
	rows    []map[string]string
	batches int
	err     error
}

func readTable(t *testing.T, src *ElevenXSource, table string, opts source.ReadOptions) readResult {
	t.Helper()
	tbl, err := src.GetTable(context.Background(), source.TableRequest{Name: table})
	require.NoError(t, err)
	ch, err := tbl.Read(context.Background(), opts)
	require.NoError(t, err)

	var out readResult
	for res := range ch {
		if res.Err != nil {
			out.err = res.Err
			continue
		}
		out.batches++
		rec := res.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]string{}
			for c, field := range rec.Schema().Fields() {
				col := rec.Column(c)
				if col.IsNull(i) {
					continue
				}
				if ext, ok := col.(array.ExtensionArray); ok {
					col = ext.Storage()
				}
				value := col.ValueStr(i)
				var unquoted string
				if json.Unmarshal([]byte(value), &unquoted) == nil {
					value = unquoted
				}
				row[field.Name] = value
			}
			out.rows = append(out.rows, row)
		}
		rec.Release()
	}
	return out
}

func makeAgents(n int) []map[string]interface{} {
	agents := make([]map[string]interface{}, n)
	for i := range agents {
		agents[i] = map[string]interface{}{"agentId": fmt.Sprintf("agent.%03d", i), "name": fmt.Sprintf("Agent %d", i), "status": "ACTIVE"}
	}
	return agents
}

func TestSendsAPIKeyHeaderOnEveryRequest(t *testing.T) {
	api := &fakeAPI{orgID: "org-1", agents: makeAgents(2), outcomes: map[string][]map[string]interface{}{
		"agent.000": {{"outcomeDefinitionId": "od_1", "name": "interested"}},
	}}
	server := httptest.NewServer(api)
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "outcomes", source.ReadOptions{})
	require.NoError(t, res.err)
	require.Len(t, api.headers, 3)
	for _, h := range api.headers {
		assert.Equal(t, testAPIKey, h)
	}
}

func TestInvalidAPIKeyReturnsDescriptiveError(t *testing.T) {
	api := &fakeAPI{orgID: "org-1"}
	server := httptest.NewServer(api)
	defer server.Close()

	src := NewElevenXSource()
	require.NoError(t, src.Connect(context.Background(), "11x://?api_key=wrong&org_id=org-1&base_url="+url.QueryEscape(server.URL+"/api/v1")))
	defer func() { _ = src.Close(context.Background()) }()

	res := readTable(t, src, "agents", source.ReadOptions{})
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "agents page 1")
	assert.Contains(t, res.err.Error(), "status 401")
	assert.Contains(t, res.err.Error(), "INVALID_API_KEY")
	assert.Len(t, api.requests, 1, "4xx must not be retried")
}

func TestAgentsPaginatesToLastPage(t *testing.T) {
	api := &fakeAPI{orgID: "org-1", agents: makeAgents(205)}
	server := httptest.NewServer(api)
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "agents", source.ReadOptions{})
	require.NoError(t, res.err)
	assert.Len(t, res.rows, 205)
	assert.Equal(t, 3, res.batches)
	assert.Equal(t, "agent.204", res.rows[204]["agentId"])
	assert.Equal(t, "ACTIVE", res.rows[0]["status"])

	reqs := api.paths("/api/v1/agents")
	require.Len(t, reqs, 3)
	for i, u := range reqs {
		assert.Equal(t, "org-1", u.Query().Get("orgId"))
		assert.Equal(t, strconv.Itoa(i+1), u.Query().Get("page"))
	}
}

func TestAgentsEmpty(t *testing.T) {
	api := &fakeAPI{orgID: "org-1"}
	server := httptest.NewServer(api)
	defer server.Close()

	src := newTestSource(t, server.URL)
	for _, table := range []string{"agents", "outcomes", "conversations"} {
		res := readTable(t, src, table, source.ReadOptions{})
		require.NoError(t, res.err, table)
		assert.Empty(t, res.rows, table)
		assert.Zero(t, res.batches, table)
	}
}

func TestAgentDefinitionTablesFanOutPerAgent(t *testing.T) {
	api := &fakeAPI{orgID: "org-1", agents: makeAgents(3), outcomes: map[string][]map[string]interface{}{
		"agent.000": {{"outcomeDefinitionId": "od_1", "name": "interested"}, {"outcomeDefinitionId": "od_2", "name": "not_interested"}},
		"agent.002": {{"outcomeDefinitionId": "od_3", "name": "meeting_booked"}},
	}}
	server := httptest.NewServer(api)
	defer server.Close()
	src := newTestSource(t, server.URL)

	res := readTable(t, src, "outcomes", source.ReadOptions{})
	require.NoError(t, res.err)
	require.Len(t, res.rows, 3)
	assert.Equal(t, map[string]string{"agentId": "agent.000", "outcomeDefinitionId": "od_1", "name": "interested"}, res.rows[0])
	assert.Equal(t, "agent.002", res.rows[2]["agentId"])
	assert.Len(t, api.paths("/api/v1/agents/"), 3, "one outcomes request per agent")

	res = readTable(t, src, "input_variables", source.ReadOptions{})
	require.NoError(t, res.err)
	require.Len(t, res.rows, 3)
	assert.Equal(t, "account_id", res.rows[1]["slug"])
	assert.Equal(t, "agent.001", res.rows[1]["agentId"])

	res = readTable(t, src, "extracted_variables", source.ReadOptions{})
	require.NoError(t, res.err)
	require.Len(t, res.rows, 6)
	assert.JSONEq(t, `["early","late"]`, res.rows[1]["dropdownOptions"])
	assert.Equal(t, "DROPDOWN", res.rows[1]["type"])
}

func TestAgentDefinitionMissingResponseKeyErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agents" {
			writeJSON(w, http.StatusOK, map[string]interface{}{"agents": makeAgents(1), "pagination": map[string]interface{}{"hasMore": false}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"unexpected": []string{}})
	}))
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "outcomes", source.ReadOptions{})
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), `missing "outcomes"`)
}

func TestCreditUsageRequestsOneDayPerCall(t *testing.T) {
	api := &fakeAPI{creditsByDay: map[string][]map[string]interface{}{
		"2026-11-02": {
			{"agentId": "agent.001", "agentName": "Inbound", "spentCredits": 12.5, "transactionCount": 4},
			{"agentId": nil, "agentName": nil, "spentCredits": 1, "transactionCount": 1},
		},
		"2026-11-03": {{"agentId": "agent.001", "agentName": "Inbound", "spentCredits": 3, "transactionCount": 9007199254740993}},
	}}
	server := httptest.NewServer(api)
	defer server.Close()

	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	res := readTable(t, newTestSource(t, server.URL), "credit_usage", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, res.err)

	reqs := api.paths("/api/v1/credits/usage")
	require.Len(t, reqs, 3)
	for i, day := range []string{"2026-11-01", "2026-11-02", "2026-11-03"} {
		assert.Equal(t, day, reqs[i].Query().Get("startDate"))
		assert.Equal(t, day, reqs[i].Query().Get("endDate"))
		assert.Empty(t, reqs[i].Query().Get("month"))
	}

	require.Len(t, res.rows, 3)
	assert.Equal(t, "2026-11-02", res.rows[0]["date"])
	assert.Equal(t, "agent.001", res.rows[0]["agentId"])
	assert.Equal(t, "12.5", res.rows[0]["spentCredits"])
	_, hasAgent := res.rows[1]["agentId"]
	assert.False(t, hasAgent, "unattributed spend keeps a null agentId")
	assert.Equal(t, "2026-11-03", res.rows[2]["date"])
	assert.Equal(t, "9007199254740993", res.rows[2]["transactionCount"], "large integers keep precision")
}

func TestCreditUsageDefaultWindowIsCurrentMonth(t *testing.T) {
	api := &fakeAPI{}
	server := httptest.NewServer(api)
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "credit_usage", source.ReadOptions{})
	require.NoError(t, res.err)
	assert.Empty(t, res.rows)

	reqs := api.paths("/api/v1/credits/usage")
	require.Len(t, reqs, 20)
	assert.Equal(t, "2026-11-01", reqs[0].Query().Get("startDate"))
	assert.Equal(t, "2026-11-20", reqs[19].Query().Get("endDate"))
}

func conversationRow(callID, agentID, sequenceID, scheduledAt, updatedAt string) map[string]interface{} {
	return map[string]interface{}{
		"agentId":     agentID,
		"agentName":   "Inbound",
		"callId":      callID,
		"scheduledAt": scheduledAt,
		"direction":   "outbound",
		"duration":    95,
		"callResult": map[string]interface{}{
			"resultType":    "Goal Completed",
			"transcription": "Agent: Hi\nLead: Hello",
			"outcomes":      []map[string]interface{}{{"name": "interested", "reasoning": "asked for pricing"}},
		},
		"sequence":   map[string]interface{}{"sequenceId": sequenceID, "lifecycleStatus": "done"},
		"attempt":    1,
		"createdAt":  scheduledAt,
		"updatedAt":  updatedAt,
		"callStatus": "completed",
	}
}

func TestConversationsSearchesPerDayPaginatesAndHydrates(t *testing.T) {
	var day1 []string
	metadata := map[string][]map[string]interface{}{}
	for i := 0; i < 501; i++ {
		id := fmt.Sprintf("call-sequence.%03d", i)
		day1 = append(day1, id)
		metadata[id] = []map[string]interface{}{conversationRow(fmt.Sprintf("call.%03d", i), "agent.000", id, "2026-11-01T10:00:00Z", "2026-11-01T10:05:00Z")}
	}
	// call-sequence.000 has a second step on the next day; it must be hydrated only once.
	metadata["call-sequence.000"] = append(metadata["call-sequence.000"],
		conversationRow("call.000b", "agent.000", "call-sequence.000", "2026-11-02T10:00:00Z", "2026-11-02T10:06:00Z"))
	metadata["call-sequence.agent1"] = []map[string]interface{}{conversationRow("call.a1", "agent.001", "call-sequence.agent1", "2026-11-02T09:00:00Z", "2026-11-02T09:01:00Z")}

	api := &fakeAPI{
		orgID:  "org-1",
		agents: makeAgents(2),
		sequencesByDy: map[string]map[string][]string{
			"agent.000": {"2026-11-01": day1, "2026-11-02": {"call-sequence.000"}},
			"agent.001": {"2026-11-02": {"call-sequence.agent1"}},
		},
		metadata: metadata,
	}
	server := httptest.NewServer(api)
	defer server.Close()

	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	res := readTable(t, newTestSource(t, server.URL), "conversations", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	require.NoError(t, res.err)
	assert.Len(t, res.rows, 503)

	searches := api.paths("/api/v1/conversations/search/")
	require.Len(t, searches, 5, "agent.000: day1 x2 pages + day2; agent.001: day1 + day2")
	assert.Equal(t, "/api/v1/conversations/search/agent.000", searches[0].Path)
	assert.Equal(t, "2026-11-01", searches[0].Query().Get("start"))
	assert.Equal(t, "2026-11-01", searches[0].Query().Get("end"))
	assert.Equal(t, "500", searches[0].Query().Get("limit"))
	assert.Equal(t, "0", searches[0].Query().Get("offset"))
	assert.Equal(t, "500", searches[1].Query().Get("offset"))
	assert.Equal(t, "2026-11-02", searches[2].Query().Get("start"))

	hydrations := api.paths("/api/v1/conversations/metadata/")
	assert.Len(t, hydrations, 502, "each sequence is hydrated once")
	for _, u := range hydrations {
		assert.Empty(t, u.Query().Get("includeRecording"), "signed recording URLs are never requested")
	}

	byCall := map[string]map[string]string{}
	for _, row := range res.rows {
		byCall[row["callId"]] = row
	}
	row := byCall["call.000b"]
	require.NotNil(t, row)
	assert.Equal(t, "call-sequence.000", row["sequenceId"])
	assert.Equal(t, "agent.000", row["agentId"])
	assert.Contains(t, row["callResult"], `"transcription":"Agent: Hi\nLead: Hello"`)
	assert.JSONEq(t, `{"sequenceId":"call-sequence.000","lifecycleStatus":"done"}`, row["sequence"])
	assert.Equal(t, "agent.001", byCall["call.a1"]["agentId"])
}

func TestConversationsMetadataNotFoundErrors(t *testing.T) {
	api := &fakeAPI{
		orgID:         "org-1",
		agents:        makeAgents(1),
		sequencesByDy: map[string]map[string][]string{"agent.000": {"2026-11-20": {"call-sequence.gone"}}},
	}
	server := httptest.NewServer(api)
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "conversations", source.ReadOptions{})
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "conversation metadata for call-sequence.gone")
	assert.Contains(t, res.err.Error(), "status 404")
}

func TestRetriesAfter429HonoringRetryAfter(t *testing.T) {
	var calls int
	var mu sync.Mutex
	var gotSecond time.Time
	var firstAt time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			firstAt = time.Now()
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-RateLimit-Limit", "600")
			w.Header().Set("X-RateLimit-Remaining", "0")
			writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{"error": "RATE_LIMITED", "message": "Rate limit exceeded", "retryable": true})
			return
		}
		gotSecond = time.Now()
		writeJSON(w, http.StatusOK, map[string]interface{}{"agents": makeAgents(1), "pagination": map[string]interface{}{"hasMore": false}})
	}))
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "agents", source.ReadOptions{})
	require.NoError(t, res.err)
	assert.Len(t, res.rows, 1)
	assert.Equal(t, 2, calls)
	assert.GreaterOrEqual(t, gotSecond.Sub(firstAt), 900*time.Millisecond, "waits for Retry-After")
}

func TestPersistent5xxFailsAfterRetries(t *testing.T) {
	var calls int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "INTERNAL_SERVER_ERROR", "message": "boom"})
	}))
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "credit_usage", source.ReadOptions{})
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "credit_usage for 2026-11-01")
	assert.Contains(t, res.err.Error(), "status 500")
	assert.Equal(t, retryCount+1, calls)
}

func TestTransient5xxRecovers(t *testing.T) {
	var calls int
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"agents": makeAgents(2), "pagination": map[string]interface{}{"hasMore": false}})
	}))
	defer server.Close()

	res := readTable(t, newTestSource(t, server.URL), "agents", source.ReadOptions{})
	require.NoError(t, res.err)
	assert.Len(t, res.rows, 2)
	assert.Equal(t, 2, calls)
}

func TestBatchesAreBoundedByBytes(t *testing.T) {
	api := &fakeAPI{orgID: "org-1", agents: makeAgents(50)}
	for _, agent := range api.agents {
		agent["name"] = strings.Repeat("x", 2048)
	}
	server := httptest.NewServer(api)
	defer server.Close()
	src := newTestSource(t, server.URL)

	uncapped := readTable(t, src, "agents", source.ReadOptions{})
	capped := readTable(t, src, "agents", source.ReadOptions{MaxBatchBytes: 4096})
	require.NoError(t, uncapped.err)
	require.NoError(t, capped.err)
	assert.Equal(t, 1, uncapped.batches)
	assert.Greater(t, capped.batches, 1)
	assert.Len(t, capped.rows, 50)
}

func TestContextCancellationStopsRead(t *testing.T) {
	api := &fakeAPI{}
	server := httptest.NewServer(api)
	defer server.Close()
	src := newTestSource(t, server.URL)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tbl, err := src.GetTable(ctx, source.TableRequest{Name: "credit_usage"})
	require.NoError(t, err)
	ch, err := tbl.Read(ctx, source.ReadOptions{})
	require.NoError(t, err)
	for res := range ch {
		require.ErrorIs(t, res.Err, context.Canceled)
	}
	assert.Empty(t, api.requests)
}
