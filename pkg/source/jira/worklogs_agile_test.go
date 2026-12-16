package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	mockEmail = "bot@example.com"
	mockToken = "secret-token"
)

// newMockJiraSource points both API clients at srv with fast retries so 5xx tests don't sleep for seconds.
// Retry-After on a 429 is still honored because resty applies it before the min/max wait bounds.
func newMockJiraSource(srv *httptest.Server) *JiraSource {
	limiter := httpclient.NewRateLimiter(1000, 100)
	mk := func(path string) *httpclient.Client {
		return httpclient.New(
			httpclient.WithBaseURL(srv.URL+path),
			httpclient.WithRateLimiterInstance(limiter),
			httpclient.WithAuth(httpclient.NewBasicAuth(mockEmail, mockToken)),
			httpclient.WithRetry(2, time.Millisecond, 5*time.Millisecond),
		)
	}
	return &JiraSource{client: mk("/rest/api/3"), agileClient: mk("/rest/agile/1.0")}
}

func requireBasicAuth(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	user, pass, ok := r.BasicAuth()
	if !ok || user != mockEmail || pass != mockToken {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

type collected struct {
	rows []map[string]string
}

func readTable(t *testing.T, s *JiraSource, table string, opts source.ReadOptions) (collected, error) {
	t.Helper()
	ch, err := s.read(context.Background(), table, opts, false)
	if err != nil {
		t.Fatal(err)
	}
	var out collected
	var readErr error
	for res := range ch {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		rec := res.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]string{}
			for c := 0; c < int(rec.NumCols()); c++ {
				col := rec.Column(c)
				if col.IsNull(i) {
					continue
				}
				row[rec.ColumnName(c)] = cellString(t, col.GetOneForMarshal(i))
			}
			out.rows = append(out.rows, row)
		}
		rec.Release()
	}
	return out, readErr
}

// cellString renders a cell as plain text, unwrapping the JSON string encoding of inferred (unknown) columns.
func cellString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	for {
		var str string
		if json.Unmarshal(b, &str) != nil {
			return string(b)
		}
		b = []byte(str)
	}
}

// mockWorklogStore serves /worklog/updated, /worklog/deleted and /worklog/list with the shapes from the
// Jira platform REST v3 docs: pages ordered oldest to youngest, `since` exclusive, nextPage/until/lastPage.
type mockWorklogStore struct {
	t        *testing.T
	pageSize int
	updated  []worklogChange
	deleted  []worklogChange

	mu          sync.Mutex
	sinceCalls  map[string][]int64
	listBatches [][]int64
}

func (m *mockWorklogStore) changesPage(w http.ResponseWriter, r *http.Request, endpoint string, all []worklogChange) {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil {
		http.Error(w, `{"errorMessages":["since must be a number"]}`, http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.sinceCalls[endpoint] = append(m.sinceCalls[endpoint], since)
	m.mu.Unlock()

	var rest []worklogChange
	for _, c := range all {
		if c.UpdatedTime > since {
			rest = append(rest, c)
		}
	}
	page := rest
	if len(page) > m.pageSize {
		page = page[:m.pageSize]
	}
	values := make([]map[string]any, 0, len(page))
	for _, c := range page {
		values = append(values, map[string]any{"worklogId": c.WorklogID, "updatedTime": c.UpdatedTime, "properties": []any{}})
	}
	resp := map[string]any{
		"self":     fmt.Sprintf("https://your-domain.atlassian.net/rest/api/3%s?since=%d", endpoint, since),
		"since":    since,
		"lastPage": len(rest) <= m.pageSize,
		"values":   values,
	}
	if len(page) > 0 {
		until := page[len(page)-1].UpdatedTime
		resp["until"] = until
		// Deliberately unreachable host: the source must re-issue against its own base URL.
		resp["nextPage"] = fmt.Sprintf("https://your-domain.atlassian.net/rest/api/3%s?since=%d", endpoint, until)
	}
	writeJSON(w, resp)
}

func (m *mockWorklogStore) list(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "expected JSON POST", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > worklogBatchSize {
		http.Error(w, `{"errorMessages":["ids must contain between 1 and 1000 items"]}`, http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	m.listBatches = append(m.listBatches, body.IDs)
	m.mu.Unlock()

	updatedAt := map[int64]int64{}
	for _, c := range m.updated {
		updatedAt[c.WorklogID] = c.UpdatedTime
	}
	out := make([]map[string]any, 0, len(body.IDs))
	for _, id := range body.IDs {
		ts, ok := updatedAt[id]
		if !ok {
			continue
		}
		updated := time.UnixMilli(ts).UTC().Format("2006-01-02T15:04:05.000-0700")
		out = append(out, map[string]any{
			"id":               strconv.FormatInt(id, 10),
			"issueId":          "10002",
			"self":             fmt.Sprintf("https://your-domain.atlassian.net/rest/api/3/issue/10002/worklog/%d", id),
			"author":           map[string]any{"accountId": "5b10a2844c20165700ede21g", "displayName": "Mia Krystof", "active": false},
			"updateAuthor":     map[string]any{"accountId": "5b10a2844c20165700ede21g", "displayName": "Mia Krystof", "active": false},
			"comment":          map[string]any{"type": "doc", "version": 1, "content": []any{}},
			"created":          "2021-01-17T12:34:00.000+0000",
			"updated":          updated,
			"started":          "2021-01-17T12:34:00.000+0000",
			"timeSpent":        "3h 20m",
			"timeSpentSeconds": 12000,
		})
	}
	writeJSON(w, out)
}

func newMockWorklogServer(t *testing.T, m *mockWorklogStore) *httptest.Server {
	m.t = t
	m.sinceCalls = map[string][]int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireBasicAuth(t, w, r) {
			return
		}
		switch r.URL.Path {
		case "/rest/api/3/worklog/updated":
			m.changesPage(w, r, "/worklog/updated", m.updated)
		case "/rest/api/3/worklog/deleted":
			m.changesPage(w, r, "/worklog/deleted", m.deleted)
		case "/rest/api/3/worklog/list":
			m.list(w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func makeChanges(firstID int64, n int, baseMs, stepMs int64) []worklogChange {
	out := make([]worklogChange, n)
	for i := range out {
		out[i] = worklogChange{WorklogID: firstID + int64(i), UpdatedTime: baseMs + int64(i)*stepMs}
	}
	return out
}

func TestJiraWorklogsBatchesIDsAcrossPages(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	// 2500 IDs over pages of 700 forces the 1000-ID list batches to span updated pages.
	m := &mockWorklogStore{pageSize: 700, updated: makeChanges(10000, 2500, base, 1000)}
	s := newMockJiraSource(newMockWorklogServer(t, m))

	got, err := readTable(t, s, "worklogs", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 2500 {
		t.Fatalf("rows=%d want 2500", len(got.rows))
	}

	sizes := make([]int, 0, len(m.listBatches))
	seen := map[int64]bool{}
	for _, b := range m.listBatches {
		sizes = append(sizes, len(b))
		for _, id := range b {
			if seen[id] {
				t.Fatalf("worklog %d requested twice", id)
			}
			seen[id] = true
		}
	}
	sort.Sort(sort.Reverse(sort.IntSlice(sizes)))
	if fmt.Sprint(sizes) != "[1000 1000 500]" {
		t.Fatalf("list batch sizes=%v want [1000 1000 500]", sizes)
	}

	wantSince := []int64{0, base + 699*1000, base + 1399*1000, base + 2099*1000}
	if fmt.Sprint(m.sinceCalls["/worklog/updated"]) != fmt.Sprint(wantSince) {
		t.Fatalf("updated since calls=%v want %v", m.sinceCalls["/worklog/updated"], wantSince)
	}
	if fmt.Sprint(m.sinceCalls["/worklog/deleted"]) != "[0]" {
		t.Fatalf("deleted since calls=%v want [0]", m.sinceCalls["/worklog/deleted"])
	}

	// List batches run in parallel, so rows aren't in ID order.
	var row map[string]string
	for _, r := range got.rows {
		if r["id"] == "10000" {
			row = r
		}
	}
	if row["is_deleted"] != "false" || row["issueId"] != "10002" || row["timeSpentSeconds"] != "12000" ||
		row["started"] != "2021-01-17T12:34:00Z" || row["updated"] != "2026-01-01T00:00:00Z" ||
		!strings.Contains(row["author"], "Mia Krystof") {
		t.Fatalf("unexpected worklog row %v", row)
	}
}

func TestJiraWorklogsIncrementalWindow(t *testing.T) {
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	m := &mockWorklogStore{
		pageSize: 3,
		updated:  makeChanges(500, 10, base.UnixMilli(), int64(time.Hour/time.Millisecond)),
		deleted:  makeChanges(900, 10, base.UnixMilli(), int64(time.Hour/time.Millisecond)),
	}
	s := newMockJiraSource(newMockWorklogServer(t, m))

	start := base.Add(90 * time.Minute)
	end := base.Add(5 * time.Hour)
	got, err := readTable(t, s, "worklogs", source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
	if err != nil {
		t.Fatal(err)
	}

	var live, dead []string
	for _, r := range got.rows {
		if r["is_deleted"] == "true" {
			dead = append(dead, r["id"])
		} else {
			live = append(live, r["id"])
		}
	}
	sort.Strings(live)
	sort.Strings(dead)
	// Changes at hours 2..5 fall inside (start, end].
	if fmt.Sprint(live) != "[502 503 504 505]" {
		t.Fatalf("live ids=%v", live)
	}
	if fmt.Sprint(dead) != "[902 903 904 905]" {
		t.Fatalf("deleted ids=%v", dead)
	}
	if calls := m.sinceCalls["/worklog/updated"]; calls[0] != start.Add(-time.Minute).UnixMilli() || len(calls) != 2 {
		t.Fatalf("updated since calls=%v: want since=interval start minus 1m and a stop at the page past interval end", calls)
	}
	if calls := m.sinceCalls["/worklog/deleted"]; calls[0] != start.Add(-time.Minute).UnixMilli() {
		t.Fatalf("deleted since calls=%v: want since=interval start minus 1m", calls)
	}
}

func TestJiraWorklogsDeletedTombstones(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	m := &mockWorklogStore{
		pageSize: 1000,
		updated:  []worklogChange{{WorklogID: 1, UpdatedTime: base}, {WorklogID: 2, UpdatedTime: base + 1}},
		deleted:  []worklogChange{{WorklogID: 2, UpdatedTime: base + 5000}, {WorklogID: 77, UpdatedTime: base + 6000}},
	}
	s := newMockJiraSource(newMockWorklogServer(t, m))

	got, err := readTable(t, s, "worklogs", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 4 {
		t.Fatalf("rows=%d want 4 (2 live + 2 tombstones): %v", len(got.rows), got.rows)
	}
	tombstones := got.rows[2:]
	if tombstones[0]["id"] != "2" || tombstones[0]["is_deleted"] != "true" || tombstones[0]["deleted_at"] == "" {
		t.Fatalf("unexpected tombstone %v", tombstones[0])
	}
	if tombstones[1]["id"] != "77" || tombstones[1]["updated"] != tombstones[1]["deleted_at"] {
		t.Fatalf("tombstone updated must equal deleted_at so merge keeps it over the live row: %v", tombstones[1])
	}
	live := got.rows[1]
	if live["id"] != "2" || tombstones[0]["updated"] <= live["updated"] {
		t.Fatalf("tombstone updated %q must sort after live updated %q", tombstones[0]["updated"], live["updated"])
	}
}

func TestJiraWorklogsEmpty(t *testing.T) {
	m := &mockWorklogStore{pageSize: 1000}
	s := newMockJiraSource(newMockWorklogServer(t, m))

	got, err := readTable(t, s, "worklogs", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 0 || len(m.listBatches) != 0 {
		t.Fatalf("rows=%d list calls=%d, want 0 and 0 (an empty ids list is a 400)", len(got.rows), len(m.listBatches))
	}
}

func TestJiraWorklogsStuckCursor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"lastPage": false,
			"until":    5,
			"nextPage": "https://x.atlassian.net/rest/api/3/worklog/updated?since=5",
			"values":   []map[string]any{{"worklogId": 1, "updatedTime": 5}},
		})
	}))
	defer srv.Close()

	start := time.UnixMilli(5).Add(time.Minute)
	_, err := readTable(t, newMockJiraSource(srv), "worklogs", source.ReadOptions{IntervalStart: &start})
	if err == nil || !strings.Contains(err.Error(), "did not advance") {
		t.Fatalf("expected a stuck-cursor error, got %v", err)
	}
}

type mockBoard struct {
	ID      int
	Type    string
	Sprints []map[string]any
	// Status fails the first sprint page (with ErrorBody if set); LaterPageStatus fails every page after it.
	Status          int
	ErrorBody       string
	LaterPageStatus int
}

// newMockAgileServer serves /board and /board/{id}/sprint like the Jira Software Agile API: startAt/maxResults
// offset pages (maxResults capped at 50), an isLast flag, and 400 for boards that don't support sprints.
func newMockAgileServer(t *testing.T, boards []mockBoard, boardStartAts *[]int) *httptest.Server {
	byID := map[string]mockBoard{}
	for _, b := range boards {
		byID[strconv.Itoa(b.ID)] = b
	}
	var mu sync.Mutex

	page := func(w http.ResponseWriter, r *http.Request, values []map[string]any) int {
		startAt, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
		maxResults, _ := strconv.Atoi(r.URL.Query().Get("maxResults"))
		if maxResults <= 0 || maxResults > 50 {
			maxResults = 50
		}
		end := min(startAt+maxResults, len(values))
		pageValues := []map[string]any{}
		if startAt < len(values) {
			pageValues = values[startAt:end]
		}
		writeJSON(w, map[string]any{
			"maxResults": maxResults,
			"startAt":    startAt,
			"total":      len(values),
			"isLast":     end >= len(values),
			"values":     pageValues,
		})
		return startAt
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireBasicAuth(t, w, r) {
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/rest/agile/1.0")
		if path == "/board" {
			values := make([]map[string]any, 0, len(boards))
			for _, b := range boards {
				values = append(values, map[string]any{
					"id":       b.ID,
					"self":     fmt.Sprintf("https://your-domain.atlassian.net/rest/agile/1.0/board/%d", b.ID),
					"name":     fmt.Sprintf("%s board %d", b.Type, b.ID),
					"type":     b.Type,
					"location": map[string]any{"projectId": 10000, "projectKey": "ENG", "projectName": "Engineering"},
				})
			}
			startAt := page(w, r, values)
			if boardStartAts != nil {
				mu.Lock()
				*boardStartAts = append(*boardStartAts, startAt)
				mu.Unlock()
			}
			return
		}
		if id, ok := strings.CutPrefix(path, "/board/"); ok && strings.HasSuffix(id, "/sprint") {
			b, ok := byID[strings.TrimSuffix(id, "/sprint")]
			if !ok {
				http.Error(w, `{"errorMessages":["Board does not exist or you do not have permission to see it."]}`, http.StatusNotFound)
				return
			}
			if b.Type == "kanban" {
				t.Errorf("sprints requested for kanban board %d", b.ID)
			}
			if got := r.URL.Query().Get("state"); got != "future,active,closed" {
				t.Errorf("state=%q want future,active,closed", got)
			}
			if b.Status != 0 {
				body := b.ErrorBody
				if body == "" {
					body = `{"errorMessages":["The board does not support sprints"]}`
				}
				http.Error(w, body, b.Status)
				return
			}
			if b.LaterPageStatus != 0 && r.URL.Query().Get("startAt") != "0" {
				http.Error(w, `{"errorMessages":["startAt is invalid"]}`, b.LaterPageStatus)
				return
			}
			page(w, r, b.Sprints)
			return
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mockSprints(firstID, n, originBoard int) []map[string]any {
	out := make([]map[string]any, n)
	for i := range out {
		id := firstID + i
		out[i] = map[string]any{
			"id":            id,
			"self":          fmt.Sprintf("https://your-domain.atlassian.net/rest/agile/1.0/sprint/%d", id),
			"state":         "closed",
			"name":          fmt.Sprintf("sprint %d", id),
			"startDate":     "2015-04-11T15:22:00.000+10:00",
			"endDate":       "2015-04-20T01:22:00.000+10:00",
			"completeDate":  "2015-04-20T11:04:00.000+10:00",
			"createdDate":   "2015-04-01T09:00:00.000Z",
			"originBoardId": originBoard,
			"goal":          "sprint goal",
		}
	}
	return out
}

func TestJiraBoardsPaginateWithIsLast(t *testing.T) {
	boards := make([]mockBoard, 120)
	for i := range boards {
		boards[i] = mockBoard{ID: i + 1, Type: "scrum"}
	}
	var startAts []int
	s := newMockJiraSource(newMockAgileServer(t, boards, &startAts))

	got, err := readTable(t, s, "boards", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 120 {
		t.Fatalf("rows=%d want 120", len(got.rows))
	}
	if fmt.Sprint(startAts) != "[0 50 100]" {
		t.Fatalf("startAt sequence=%v want [0 50 100]", startAts)
	}
	if got.rows[0]["id"] != "1" || got.rows[0]["type"] != "scrum" || !strings.Contains(got.rows[0]["location"], "ENG") {
		t.Fatalf("unexpected board row %v", got.rows[0])
	}
}

func TestJiraSprintsAcrossBoards(t *testing.T) {
	shared := mockSprints(1000, 1, 1)
	boards := []mockBoard{
		{ID: 1, Type: "scrum", Sprints: append(mockSprints(1, 120, 1), shared...)},
		{ID: 2, Type: "scrum", Sprints: append(mockSprints(500, 3, 2), shared...)},
		{ID: 3, Type: "kanban"},
		{ID: 4, Type: "simple", Status: http.StatusBadRequest},
		{ID: 5, Type: "simple"},
	}
	s := newMockJiraSource(newMockAgileServer(t, boards, nil))

	got, err := readTable(t, s, "sprints", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 124 {
		t.Fatalf("rows=%d want 124 (120 + 3 + 1 shared sprint once)", len(got.rows))
	}
	ids := map[string]int{}
	for _, r := range got.rows {
		ids[r["id"]]++
	}
	if ids["1000"] != 1 {
		t.Fatalf("shared sprint emitted %d times", ids["1000"])
	}
	for _, r := range got.rows {
		if r["id"] == "1" && (r["startDate"] != "2015-04-11T05:22:00Z" || r["originBoardId"] != "1") {
			t.Fatalf("unexpected sprint row %v (startDate must be normalized to UTC)", r)
		}
	}
}

func TestJiraSprintsSkipOnlyMissingBoards(t *testing.T) {
	withNilID := append(mockSprints(1, 2, 2), map[string]any{"name": "no id", "state": "future"}, map[string]any{"name": "no id either", "state": "future"})
	boards := []mockBoard{
		{ID: 1, Type: "scrum", Status: http.StatusNotFound},
		{ID: 2, Type: "scrum", Sprints: withNilID},
	}
	got, err := readTable(t, newMockJiraSource(newMockAgileServer(t, boards, nil)), "sprints", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 2 {
		t.Fatalf("rows=%d want 2: the 404 board is skipped and sprints without an id are dropped: %v", len(got.rows), got.rows)
	}

	boards = []mockBoard{
		{ID: 2, Type: "scrum", Sprints: mockSprints(1, 2, 2)},
		{ID: 4, Type: "scrum", Status: http.StatusBadRequest, ErrorBody: `{"errorMessages":["The value 'x' is invalid for state"]}`},
	}
	_, err = readTable(t, newMockJiraSource(newMockAgileServer(t, boards, nil)), "sprints", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "sprints for board 4 returned status 400") {
		t.Fatalf("an unexpected 400 must fail the replace run instead of dropping the board's sprints, got %v", err)
	}

	boards = []mockBoard{{ID: 3, Type: "scrum", Sprints: mockSprints(1, 120, 3), LaterPageStatus: http.StatusBadRequest}}
	_, err = readTable(t, newMockJiraSource(newMockAgileServer(t, boards, nil)), "sprints", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "sprints for board 3 returned status 400") {
		t.Fatalf("a 400 after the first page must fail the run instead of dropping the board's remaining sprints, got %v", err)
	}
}

func TestJiraAgileStopsWithErrorAtPageCap(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		writeJSON(w, map[string]any{"isLast": false, "values": []map[string]any{{"id": n, "type": "scrum"}}})
	}))
	defer srv.Close()

	_, err := readTable(t, newMockJiraSource(srv), "boards", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "exceeded 1000 pages") {
		t.Fatalf("expected a page-cap error instead of a silently partial table, got %v", err)
	}
	if hits != agileMaxPages {
		t.Fatalf("hits=%d want %d", hits, agileMaxPages)
	}
}

func TestJiraIssuesStopWithErrorAtPageCap(t *testing.T) {
	orig := issueSearchMaxPages
	issueSearchMaxPages = 3
	defer func() { issueSearchMaxPages = orig }()

	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/api/3/field" {
			writeJSON(w, []map[string]any{})
			return
		}
		n := atomic.AddInt32(&hits, 1)
		writeJSON(w, map[string]any{
			"issues":        []map[string]any{{"id": strconv.Itoa(int(n)), "fields": map[string]any{"updated": "2026-01-01T00:00:00.000+0000"}}},
			"nextPageToken": fmt.Sprintf("page-%d", n),
		})
	}))
	defer srv.Close()

	got, err := readTable(t, newMockJiraSource(srv), "issues", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "exceeded 3 pages") {
		t.Fatalf("expected a page-cap error instead of a silently partial issues load, got %v (rows=%d)", err, len(got.rows))
	}
	if hits != 3 {
		t.Fatalf("hits=%d want 3", hits)
	}
}

func TestInsecureRemoteURL(t *testing.T) {
	for raw, want := range map[string]bool{
		"https://proxy.example.com": false,
		"http://127.0.0.1:8089":     false,
		"http://localhost:8089":     false,
		"http://[::1]:8089":         false,
		"http://proxy.example.com":  true,
		"http://10.0.0.5:8080":      true,
	} {
		if got := insecureRemoteURL(raw); got != want {
			t.Errorf("insecureRemoteURL(%q)=%v want %v", raw, got, want)
		}
	}
}

func TestJiraAgileEmpty(t *testing.T) {
	s := newMockJiraSource(newMockAgileServer(t, nil, nil))
	for _, table := range []string{"boards", "sprints"} {
		got, err := readTable(t, s, table, source.ReadOptions{})
		if err != nil {
			t.Fatalf("%s: %v", table, err)
		}
		if len(got.rows) != 0 {
			t.Fatalf("%s rows=%d want 0", table, len(got.rows))
		}
	}
}

func TestJiraRetriesRateLimitWithRetryAfter(t *testing.T) {
	var updatedHits, listHits, boardHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		throttle := func(hits *int32) bool {
			if atomic.AddInt32(hits, 1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.Header().Set("RateLimit-Reason", "jira-burst-based")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
			return false
		}
		switch r.URL.Path {
		case "/rest/api/3/worklog/updated":
			if !throttle(&updatedHits) {
				writeJSON(w, map[string]any{"lastPage": true, "values": []map[string]any{{"worklogId": 1, "updatedTime": 1}}})
			}
		case "/rest/api/3/worklog/list":
			if !throttle(&listHits) {
				writeJSON(w, []map[string]any{{"id": "1", "issueId": "10", "updated": "2026-01-01T00:00:00.000+0000"}})
			}
		case "/rest/api/3/worklog/deleted":
			writeJSON(w, map[string]any{"lastPage": true, "values": []any{}})
		case "/rest/agile/1.0/board":
			if !throttle(&boardHits) {
				writeJSON(w, map[string]any{"isLast": true, "values": []map[string]any{{"id": 1, "type": "scrum"}}})
			}
		}
	}))
	defer srv.Close()
	s := newMockJiraSource(srv)

	for _, tc := range []struct {
		table string
		rows  int
		hits  []*int32
	}{
		{"worklogs", 1, []*int32{&updatedHits, &listHits}},
		{"boards", 1, []*int32{&boardHits}},
	} {
		started := time.Now()
		got, err := readTable(t, s, tc.table, source.ReadOptions{})
		if err != nil {
			t.Fatalf("%s: %v", tc.table, err)
		}
		if len(got.rows) != tc.rows {
			t.Fatalf("%s rows=%d want %d", tc.table, len(got.rows), tc.rows)
		}
		for _, h := range tc.hits {
			if atomic.LoadInt32(h) != 2 {
				t.Fatalf("%s: endpoint hit %d times, want 2 (429 then 200)", tc.table, *h)
			}
		}
		if wait := time.Duration(len(tc.hits)) * time.Second; time.Since(started) < wait {
			t.Fatalf("%s finished in %s: Retry-After of 1s per 429 was not honored", tc.table, time.Since(started))
		}
	}
}

func TestJiraNewTablesSurfaceHTTPErrors(t *testing.T) {
	tests := []struct {
		name     string
		table    string
		failPath string
		status   int
		wantHits int32
		wantMsg  string
	}{
		{"worklog updated 401", "worklogs", "/rest/api/3/worklog/updated", http.StatusUnauthorized, 1, "updated worklogs returned status 401"},
		{"worklog updated 403", "worklogs", "/rest/api/3/worklog/updated", http.StatusForbidden, 1, "updated worklogs returned status 403"},
		{"worklog list 400", "worklogs", "/rest/api/3/worklog/list", http.StatusBadRequest, 1, "worklog list returned status 400"},
		{"worklog list 500 retried", "worklogs", "/rest/api/3/worklog/list", http.StatusInternalServerError, 3, "worklog list returned status 500"},
		{"worklog deleted 503 retried", "worklogs", "/rest/api/3/worklog/deleted", http.StatusServiceUnavailable, 3, "deleted worklogs returned status 503"},
		{"boards 403", "boards", "/rest/agile/1.0/board", http.StatusForbidden, 1, "boards returned status 403"},
		{"boards 500 retried", "boards", "/rest/agile/1.0/board", http.StatusInternalServerError, 3, "boards returned status 500"},
		{"sprints 401", "sprints", "/rest/agile/1.0/board/7/sprint", http.StatusUnauthorized, 1, "sprints for board 7 returned status 401"},
		{"sprints 502 retried", "sprints", "/rest/agile/1.0/board/7/sprint", http.StatusBadGateway, 3, "sprints for board 7 returned status 502"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tt.failPath {
					atomic.AddInt32(&hits, 1)
					_, _ = io.Copy(io.Discard, r.Body)
					http.Error(w, `{"errorMessages":["mock failure"]}`, tt.status)
					return
				}
				switch r.URL.Path {
				case "/rest/api/3/worklog/updated", "/rest/api/3/worklog/deleted":
					writeJSON(w, map[string]any{"lastPage": true, "values": []map[string]any{{"worklogId": 1, "updatedTime": 1}}})
				case "/rest/api/3/worklog/list":
					writeJSON(w, []map[string]any{{"id": "1"}})
				case "/rest/agile/1.0/board":
					writeJSON(w, map[string]any{"isLast": true, "values": []map[string]any{{"id": 7, "type": "scrum"}}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			_, err := readTable(t, newMockJiraSource(srv), tt.table, source.ReadOptions{})
			if err == nil || !strings.Contains(err.Error(), tt.wantMsg) || !strings.Contains(err.Error(), "mock failure") {
				t.Fatalf("expected error containing %q and the body, got %v", tt.wantMsg, err)
			}
			if got := atomic.LoadInt32(&hits); got != tt.wantHits {
				t.Fatalf("failing endpoint hit %d times, want %d", got, tt.wantHits)
			}
		})
	}
}

func TestJiraConnectWithBaseURLRoutesBothAPIs(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if !requireBasicAuth(t, w, r) {
			return
		}
		switch r.URL.Path {
		case "/rest/api/3/myself":
			writeJSON(w, map[string]any{"accountId": "abc"})
		case "/rest/agile/1.0/board":
			writeJSON(w, map[string]any{"isLast": true, "values": []map[string]any{{"id": 1, "type": "scrum"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	uri := func(token string) string {
		return fmt.Sprintf("jira://mock?email=%s&api_token=%s&base_url=%s", url.QueryEscape(mockEmail), token, url.QueryEscape(srv.URL))
	}

	s := NewJiraSource()
	if err := s.Connect(context.Background(), uri(mockToken)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close(context.Background()) }()
	got, err := readTable(t, s, "boards", source.ReadOptions{})
	if err != nil || len(got.rows) != 1 {
		t.Fatalf("boards rows=%d err=%v", len(got.rows), err)
	}
	if fmt.Sprint(paths) != "[/rest/api/3/myself /rest/agile/1.0/board]" {
		t.Fatalf("unexpected paths %v", paths)
	}

	if err := NewJiraSource().Connect(context.Background(), uri("wrong")); err == nil || !strings.Contains(err.Error(), "rejected the credentials") {
		t.Fatalf("expected a credentials error for a wrong token, got %v", err)
	}
}

func TestJiraNewTablesStrategy(t *testing.T) {
	s := NewJiraSource()
	tests := []struct {
		table           string
		strategy        string
		incrementalKey  string
		ignoresInterval bool
	}{
		{"worklogs", "merge", "updated", false},
		{"boards", "replace", "", true},
		{"sprints", "replace", "", true},
	}
	for _, tt := range tests {
		tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: tt.table})
		if err != nil {
			t.Fatal(err)
		}
		dt := tbl.(*source.DynamicSourceTable)
		if string(dt.Strategy()) != tt.strategy || dt.IncrementalKey() != tt.incrementalKey ||
			dt.IgnoresInterval() != tt.ignoresInterval || fmt.Sprint(dt.PrimaryKeys()) != "[id]" {
			t.Fatalf("%s: strategy=%s key=%q ignoresInterval=%v pks=%v", tt.table, dt.Strategy(), dt.IncrementalKey(), dt.IgnoresInterval(), dt.PrimaryKeys())
		}
	}
}

func TestAddAgileFields(t *testing.T) {
	ids := agileFieldIDs{sprint: "customfield_10020", epicLink: "customfield_10014"}
	sprints := []any{map[string]any{"id": json.Number("7"), "name": "Sprint 7", "state": "closed", "boardId": json.Number("1")}}
	epicParent := map[string]any{"key": "ENG-1", "fields": map[string]any{"issuetype": map[string]any{"hierarchyLevel": json.Number("1")}}}
	storyParent := map[string]any{"key": "ENG-2", "fields": map[string]any{"issuetype": map[string]any{"hierarchyLevel": json.Number("0")}}}

	tests := []struct {
		name        string
		ids         agileFieldIDs
		flat        map[string]any
		wantEpic    any
		wantSprints bool
	}{
		{"epic link field wins", ids, map[string]any{"fields_customfield_10014": "ENG-9", "fields_parent": epicParent, "fields_customfield_10020": sprints}, "ENG-9", true},
		{"parent epic fallback", ids, map[string]any{"fields_parent": epicParent}, "ENG-1", true},
		{"parent is not an epic", ids, map[string]any{"fields_parent": storyParent}, nil, true},
		{"no agile fields on the site", agileFieldIDs{}, map[string]any{"fields_parent": epicParent}, "ENG-1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addAgileFields(tt.flat, tt.ids)
			if tt.flat["epic_key"] != tt.wantEpic {
				t.Fatalf("epic_key=%v want %v", tt.flat["epic_key"], tt.wantEpic)
			}
			if _, ok := tt.flat["sprints"]; ok != tt.wantSprints {
				t.Fatalf("sprints present=%v want %v", ok, tt.wantSprints)
			}
		})
	}
}

func TestJiraIssuesIncludeSprintsAndEpicKey(t *testing.T) {
	fieldStatus := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/3/field":
			if fieldStatus != http.StatusOK {
				w.WriteHeader(fieldStatus)
				return
			}
			writeJSON(w, []map[string]any{
				{"id": "summary", "custom": false, "schema": map[string]any{"type": "string", "system": "summary"}},
				{"id": "customfield_10020", "custom": true, "name": "Sprint", "schema": map[string]any{"type": "array", "items": "json", "custom": sprintFieldType, "customId": 10020}},
				{"id": "customfield_10014", "custom": true, "name": "Epic Link", "schema": map[string]any{"type": "any", "custom": epicLinkFieldType, "customId": 10014}},
			})
		case "/rest/api/3/search/jql":
			writeJSON(w, map[string]any{"issues": []map[string]any{{
				"id": "10010", "key": "ENG-5",
				"fields": map[string]any{
					"updated":           "2026-01-02T10:00:00.000+0000",
					"customfield_10020": []map[string]any{{"id": 7, "name": "Sprint 7", "state": "active", "boardId": 1}},
					"parent":            map[string]any{"id": "10001", "key": "ENG-1", "fields": map[string]any{"issuetype": map[string]any{"hierarchyLevel": 1}}},
				},
			}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	s := newMockJiraSource(srv)

	got, err := readTable(t, s, "issues", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.rows) != 1 || got.rows[0]["epic_key"] != "ENG-1" || !strings.Contains(got.rows[0]["sprints"], "Sprint 7") {
		t.Fatalf("unexpected issue row %v", got.rows)
	}

	fieldStatus = http.StatusForbidden
	got, err = readTable(t, s, "issues", source.ReadOptions{})
	if err == nil || !strings.Contains(err.Error(), "sprint and epic link fields") || len(got.rows) != 0 {
		t.Fatalf("issues must fail before emitting rows when /field fails, or merge would NULL out sprints/epic_key: rows=%d err=%v", len(got.rows), err)
	}
}

// JQL has no zone suffix and Jira reads it in the account's profile zone, so the interval start is converted to it.
func TestJiraIssuesJQLUsesAccountTimeZone(t *testing.T) {
	tests := []struct {
		timeZone string
		want     string
	}{
		{"America/New_York", "updated >= '2026-01-15 05:00'"},
		{"Europe/Istanbul", "updated >= '2026-01-15 13:00'"},
		{"", "updated >= '2026-01-14 22:00'"},
		{"Not/AZone", "updated >= '2026-01-14 22:00'"},
	}
	for _, tt := range tests {
		t.Run(tt.timeZone, func(t *testing.T) {
			var jql string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/rest/api/3/myself":
					writeJSON(w, map[string]any{"accountId": "abc", "timeZone": tt.timeZone})
				case "/rest/api/3/field":
					writeJSON(w, []map[string]any{})
				case "/rest/api/3/search/jql":
					jql = r.URL.Query().Get("jql")
					writeJSON(w, map[string]any{"issues": []map[string]any{}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			s := NewJiraSource()
			uri := fmt.Sprintf("jira://mock?email=%s&api_token=%s&base_url=%s", url.QueryEscape(mockEmail), mockToken, url.QueryEscape(srv.URL))
			if err := s.Connect(context.Background(), uri); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close(context.Background()) }()

			start := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
			if _, err := readTable(t, s, "issues", source.ReadOptions{IntervalStart: &start}); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(jql, tt.want) {
				t.Fatalf("jql = %q, want prefix %q", jql, tt.want)
			}
		})
	}
}
