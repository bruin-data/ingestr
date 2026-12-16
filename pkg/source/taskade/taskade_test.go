package taskade

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		wantKey string
		wantErr string
	}{
		{name: "valid", uri: "taskade://?api_key=tskdp_1", wantKey: "tskdp_1"},
		{name: "missing api key", uri: "taskade://", wantErr: "api_key is required"},
		{name: "empty api key", uri: "taskade://?api_key=", wantErr: "api_key is required"},
		{name: "wrong scheme", uri: "asana://?api_key=tskdp_1", wantErr: "must start with taskade://"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if key != tt.wantKey {
				t.Fatalf("got %q, want %q", key, tt.wantKey)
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
	for _, table := range []string{"", "Tasks", "agents", "task"} {
		if isValidTable(table) {
			t.Errorf("%q should be invalid", table)
		}
	}
}

func TestGetTable(t *testing.T) {
	s := NewTaskadeSource()
	for _, name := range supportedTables {
		tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		dt := tbl.(*source.DynamicSourceTable)
		if dt.TableStrategy != config.StrategyReplace || !dt.TableIgnoresInterval {
			t.Errorf("%s: strategy %s, ignores interval %v", name, dt.TableStrategy, dt.TableIgnoresInterval)
		}
		wantKeys := "id"
		if name == "tasks" {
			wantKeys = "projectId,id"
		}
		if got := strings.Join(dt.TablePrimaryKeys, ","); got != wantKeys {
			t.Errorf("%s: primary keys %s, want %s", name, got, wantKeys)
		}
	}

	if _, err := s.GetTable(context.Background(), source.TableRequest{Name: "agents"}); err == nil || !strings.Contains(err.Error(), "unsupported table") {
		t.Fatalf("err = %v, want unsupported table", err)
	}
}

func TestNewClientSendsBearerToken(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}})
	}))
	t.Cleanup(srv.Close)

	s := &TaskadeSource{client: newClient(srv.URL, "tskdp_test")}
	if _, err := s.listWorkspaces(context.Background()); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer tskdp_test" {
		t.Fatalf("Authorization = %q", auth)
	}
}

type mockTaskade struct {
	t        *testing.T
	mu       sync.Mutex
	requests []*url.URL
	handle   func(path string, q url.Values) (status int, body any)
}

func (m *mockTaskade) start() *TaskadeSource {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests = append(m.requests, r.URL)
		m.mu.Unlock()
		status, body := m.handle(r.URL.Path, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	m.t.Cleanup(srv.Close)
	return &TaskadeSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL), httpclient.WithDisableRetry())}
}

func (m *mockTaskade) paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	paths := make([]string, 0, len(m.requests))
	for _, u := range m.requests {
		paths = append(paths, u.Path)
	}
	return paths
}

func items(rows ...any) map[string]any {
	if rows == nil {
		rows = []any{}
	}
	return map[string]any{"ok": true, "items": rows}
}

func taskPage(next string, rows ...any) map[string]any {
	page := items(rows...)
	page["hasMore"] = next != ""
	if next != "" {
		page["nextCursor"] = next
	} else {
		page["nextCursor"] = nil
	}
	return page
}

func workspaceTree(path string, q url.Values) (int, any) {
	switch path {
	case "/workspaces":
		return 200, items(map[string]any{"id": "ws1", "name": "Team"}, nil)
	case "/workspaces/ws1/folders":
		return 200, items(map[string]any{"id": "ws1", "name": "Home"}, map[string]any{"id": "f1", "name": "Clients"})
	case "/folders/ws1/projects":
		return 200, items(map[string]any{"id": "p1", "name": "Roadmap"})
	case "/folders/f1/projects":
		return 200, items(map[string]any{"id": "p2", "name": "Onboarding"})
	case "/projects/p1/tasks":
		if q.Get("after") == "" {
			return 200, taskPage("t2", map[string]any{"id": "t1", "text": "Roadmap"}, map[string]any{"id": "t2", "text": "Ship it", "parentId": "t1", "completed": false})
		}
		return 200, taskPage("", map[string]any{"id": "t3", "text": "Done", "parentId": "t1", "completed": true})
	case "/projects/p2/tasks":
		return 200, taskPage("", map[string]any{"id": "t2", "text": "Ship it", "parentId": "t1", "completed": false})
	}
	return 404, map[string]any{"ok": false, "message": "Not Found", "code": "NOT_FOUND"}
}

func readAll(t *testing.T, s *TaskadeSource, table string, opts source.ReadOptions) ([]map[string]any, int) {
	t.Helper()
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := tbl.Read(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	batches := 0
	for res := range ch {
		if res.Err != nil {
			t.Fatal(res.Err)
		}
		batches++
		rec := res.Batch
		for i := 0; i < int(rec.NumRows()); i++ {
			row := map[string]any{}
			for c, f := range rec.Schema().Fields() {
				col := rec.Column(c)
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
				row[f.Name] = v
			}
			rows = append(rows, row)
		}
		rec.Release()
	}
	return rows, batches
}

func ids(rows []map[string]any, keys ...string) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, row[k].(string))
		}
		out = append(out, strings.Join(parts, "/"))
	}
	return out
}

func TestReadWorkspacesSkipsNullItems(t *testing.T) {
	m := &mockTaskade{t: t, handle: workspaceTree}
	rows, _ := readAll(t, m.start(), "workspaces", source.ReadOptions{})

	if got := strings.Join(ids(rows, "id"), ","); got != "ws1" {
		t.Fatalf("workspaces = %s", got)
	}
}

func TestReadFoldersAddsWorkspaceID(t *testing.T) {
	m := &mockTaskade{t: t, handle: workspaceTree}
	rows, _ := readAll(t, m.start(), "folders", source.ReadOptions{})

	if got := strings.Join(ids(rows, "workspaceId", "id"), ","); got != "ws1/ws1,ws1/f1" {
		t.Fatalf("folders = %s", got)
	}
}

func TestReadProjectsReadsWorkspaceAndEachFolderOnce(t *testing.T) {
	m := &mockTaskade{t: t, handle: workspaceTree}
	rows, _ := readAll(t, m.start(), "projects", source.ReadOptions{})

	if got := strings.Join(ids(rows, "workspaceId", "folderId", "id"), ","); got != "ws1/ws1/p1,ws1/f1/p2" {
		t.Fatalf("projects = %s", got)
	}
	want := "/workspaces,/workspaces/ws1/folders,/folders/ws1/projects,/folders/f1/projects"
	if got := strings.Join(m.paths(), ","); got != want {
		t.Fatalf("requests = %s, want %s", got, want)
	}
}

func TestReadTasksPaginatesAndKeysByProject(t *testing.T) {
	m := &mockTaskade{t: t, handle: workspaceTree}
	rows, _ := readAll(t, m.start(), "tasks", source.ReadOptions{})

	if got := strings.Join(ids(rows, "projectId", "id"), ","); got != "p1/t1,p1/t2,p1/t3,p2/t2" {
		t.Fatalf("tasks = %s", got)
	}

	var cursors []string
	m.mu.Lock()
	for _, u := range m.requests {
		if strings.HasSuffix(u.Path, "/tasks") {
			if u.Query().Get("limit") != "1000" {
				t.Errorf("%s: limit = %q", u.Path, u.Query().Get("limit"))
			}
			cursors = append(cursors, u.Path+"?after="+u.Query().Get("after"))
		}
	}
	m.mu.Unlock()
	want := "/projects/p1/tasks?after=,/projects/p1/tasks?after=t2,/projects/p2/tasks?after="
	if got := strings.Join(cursors, ","); got != want {
		t.Fatalf("task requests = %s, want %s", got, want)
	}
}

func readProjectTasksErr(t *testing.T, page map[string]any) error {
	t.Helper()
	m := &mockTaskade{t: t, handle: func(string, url.Values) (int, any) { return 200, page }}
	s := m.start()

	ch := make(chan source.RecordBatchResult, 8)
	go func() {
		defer close(ch)
		if err := s.readProjectTasks(context.Background(), "p1", source.ReadOptions{}, ch); err != nil {
			ch <- source.RecordBatchResult{Err: err}
		}
	}()
	var err error
	for res := range ch {
		if res.Batch != nil {
			res.Batch.Release()
		}
		if res.Err != nil {
			err = res.Err
		}
	}
	return err
}

func TestReadTasksFailsOnRepeatedCursor(t *testing.T) {
	err := readProjectTasksErr(t, taskPage("t1", map[string]any{"id": "t1", "text": "Loop"}))
	if err == nil || !strings.Contains(err.Error(), "same cursor") {
		t.Fatalf("err = %v, want a repeated cursor error", err)
	}
}

func TestReadTasksFailsWhenMorePagesHaveNoCursor(t *testing.T) {
	page := taskPage("", map[string]any{"id": "t1", "text": "Only page"})
	page["hasMore"] = true
	err := readProjectTasksErr(t, page)
	if err == nil || !strings.Contains(err.Error(), "no cursor") {
		t.Fatalf("err = %v, want a missing cursor error", err)
	}
}

func TestErrorNamesEndpointAndStatus(t *testing.T) {
	m := &mockTaskade{t: t, handle: func(string, url.Values) (int, any) {
		return 401, map[string]any{"ok": false, "message": "Unauthorized", "code": "UNAUTHORIZED"}
	}}
	tbl, err := m.start().GetTable(context.Background(), source.TableRequest{Name: "projects"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := tbl.Read(context.Background(), source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var readErr error
	for res := range ch {
		if res.Err != nil {
			readErr = res.Err
		}
	}
	if readErr == nil || !strings.Contains(readErr.Error(), "/workspaces returned status 401") {
		t.Fatalf("err = %v", readErr)
	}
}

func TestByteCapSplitsPages(t *testing.T) {
	m := &mockTaskade{t: t, handle: workspaceTree}
	rows, batches := readAll(t, m.start(), "tasks", source.ReadOptions{MaxBatchBytes: 1})

	if len(rows) != 4 || batches != 4 {
		t.Fatalf("rows = %d, batches = %d, want 4 and 4", len(rows), batches)
	}
}
