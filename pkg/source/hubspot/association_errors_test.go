package hubspot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/output"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	assocTestKey     = "pat-na1-test-key"
	assocTestEmail   = "jane@example.com"
	assocTestRetries = 2
)

// assocServer is a HubSpot API with the live deals 1, 2, 3 and the archived deals 4, 5, 6.
// Deal n belongs to company 10n and contact 20n; deals 3 and 6 have no contact.
type assocServer struct {
	// fail may answer an association request itself; it then returns true.
	fail func(w http.ResponseWriter, r *http.Request, toType string, ids []string) bool

	mu       sync.Mutex
	requests map[string]int
}

func (a *assocServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/crm/v3/properties/deals":
		_, _ = fmt.Fprint(w, `{"results":[{"name":"hs_object_id"}]}`)
		return
	case "/crm/v3/objects/deals/search":
		_, _ = fmt.Fprint(w, `{"results":[{"id":"1","properties":{"hs_object_id":"1"}},{"id":"2","properties":{"hs_object_id":"2"}},{"id":"3","properties":{"hs_object_id":"3"}}]}`)
		return
	case "/crm/v3/objects/deals":
		_, _ = fmt.Fprint(w, `{"results":[{"id":"4"},{"id":"5"},{"id":"6"}]}`)
		return
	case "/crm/v3/objects/deals/batch/read":
		_, _ = fmt.Fprint(w, `{"results":[{"id":"4","properties":{"hs_object_id":"4"}},{"id":"5","properties":{"hs_object_id":"5"}},{"id":"6","properties":{"hs_object_id":"6"}}]}`)
		return
	}

	toType := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/crm/v4/associations/deals/"), "/batch/read")
	prefix, ok := map[string]string{"companies": "10", "contacts": "20"}[toType]
	if !ok {
		http.Error(w, "unexpected path "+r.URL.Path, http.StatusTeapot)
		return
	}
	a.mu.Lock()
	if a.requests == nil {
		a.requests = map[string]int{}
	}
	a.requests[toType]++
	a.mu.Unlock()

	var body struct {
		Inputs []struct {
			ID string `json:"id"`
		} `json:"inputs"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	ids := make([]string, 0, len(body.Inputs))
	for _, in := range body.Inputs {
		ids = append(ids, in.ID)
	}
	if a.fail != nil && a.fail(w, r, toType, ids) {
		return
	}

	links := []string{}
	for _, id := range ids {
		if toType == "contacts" && (id == "3" || id == "6") {
			continue
		}
		links = append(links, fmt.Sprintf(`{"from":{"id":%q},"to":[{"toObjectId":%s%s}]}`, id, prefix, id))
	}
	_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(links, ","))
}

func (a *assocServer) requestCount(toType string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.requests[toType]
}

// lockedBuffer collects the warnings, which come from one goroutine per association type.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// readDeals reads the deals table and returns "companies|contacts" for every loaded deal,
// the errors sent to the pipeline and the warnings shown to the user.
func readDeals(ctx context.Context, t *testing.T, api *assocServer, associations []string) (map[string]string, []error, string) {
	t.Helper()

	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)

	stdout, stderr, mode := output.Current()
	var out lockedBuffer
	output.Init(&out, &out, output.ModeText)
	t.Cleanup(func() { output.Init(stdout, stderr, mode) })

	client := httpclient.New(
		httpclient.WithBaseURL(srv.URL),
		httpclient.WithRetry(assocTestRetries, time.Millisecond, time.Millisecond),
		httpclient.WithRetryStrategy(func(*httpclient.Response, error) (time.Duration, error) { return time.Millisecond, nil }),
		httpclient.WithAllowNonIdempotentRetry(),
		httpclient.WithAuth(httpclient.NewBearerAuth(assocTestKey)),
	)
	t.Cleanup(func() { _ = client.Close() })

	s := &Hubspotsource{client: client, searchClient: client}
	results, err := s.read(ctx, "deals", nil, associations, source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}

	rows := map[string]string{}
	var errs []error
	timeout := time.After(20 * time.Second)
	for {
		select {
		case res, open := <-results:
			if !open {
				return rows, errs, out.String()
			}
			if res.Err != nil {
				errs = append(errs, res.Err)
				continue
			}
			for row := 0; row < int(res.Batch.NumRows()); row++ {
				var links []string
				for _, toType := range []string{"companies", "contacts"} {
					if len(res.Batch.Schema().FieldIndices(toType)) == 0 {
						links = append(links, "no column")
						continue
					}
					var ids []string
					values, _ := unknownValue(t, res.Batch, toType, row).([]any)
					for _, v := range values {
						ids = append(ids, fmt.Sprint(v.(map[string]any)[toType+"_id"]))
					}
					links = append(links, strings.Join(ids, ","))
				}
				rows[fmt.Sprint(unknownValue(t, res.Batch, "hs_object_id", row))] = strings.Join(links, "|")
			}
			res.Batch.Release()
		case <-timeout:
			t.Fatal("the read did not end")
		}
	}
}

func answer(status int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"status":"error","message":"no answer for %s with %s"}`, assocTestEmail, assocTestKey)
	}
}

func dropConnection(w http.ResponseWriter) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func TestFailedAssociations(t *testing.T) {
	stages := []struct {
		name string
		ids  []string
	}{
		{name: "live", ids: []string{"1", "2", "3"}},
		{name: "archived", ids: []string{"4", "5", "6"}},
	}
	tests := []struct {
		name string
		// onlyOne fails the requests that contain the second deal, not all of them.
		onlyOne bool
		respond func(http.ResponseWriter)
		// wantErr is empty when the load must go on.
		wantErr string
		// wantRequests is the number of requests to companies for this page of three deals.
		// A failed page is split and its first half asked again, each with the retries.
		wantRequests int
		wantLost     []int
		wantWarning  bool
	}{
		{name: "503", respond: answer(503), wantErr: "status 503", wantRequests: 2 * (1 + assocTestRetries)},
		{name: "500", respond: answer(500), wantErr: "status 500", wantRequests: 2 * (1 + assocTestRetries)},
		{name: "429 after the retries", respond: answer(429), wantErr: "status 429", wantRequests: 2 * (1 + assocTestRetries)},
		{name: "401", respond: answer(401), wantErr: "status 401", wantRequests: 2},
		{name: "dropped connection", respond: dropConnection, wantErr: "EOF", wantRequests: 1 + assocTestRetries},
		{name: "503 on one deal", onlyOne: true, respond: answer(503), wantErr: "status 503"},
		{name: "400 on one deal", onlyOne: true, respond: answer(400), wantLost: []int{1}},
		{name: "400", respond: answer(400), wantLost: []int{0, 1, 2}},
		{name: "404", respond: answer(404), wantLost: []int{0, 1, 2}},
		{name: "403", respond: answer(403), wantRequests: 1, wantLost: []int{0, 1, 2}, wantWarning: true},
	}

	for _, stage := range stages {
		for _, tt := range tests {
			t.Run(stage.name+" "+tt.name, func(t *testing.T) {
				api := &assocServer{fail: func(w http.ResponseWriter, _ *http.Request, toType string, ids []string) bool {
					hit := slices.Contains(stage.ids, ids[0])
					if tt.onlyOne {
						hit = slices.Contains(ids, stage.ids[1])
					}
					if toType != "companies" || !hit {
						return false
					}
					tt.respond(w)
					return true
				}}
				rows, errs, warnings := readDeals(context.Background(), t, api, []string{"companies", "contacts"})

				want := map[string]string{"1": "101|201", "2": "102|202", "3": "103|", "4": "104|204", "5": "105|205", "6": "106|"}
				if tt.wantErr != "" {
					for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
						if id >= stage.ids[0] {
							delete(want, id)
						}
					}
				}
				for _, i := range tt.wantLost {
					id := stage.ids[i]
					want[id] = strings.TrimPrefix(want[id], "10"+id)
				}
				if !reflect.DeepEqual(rows, want) {
					t.Errorf("rows = %v, want %v", rows, want)
				}

				if tt.wantErr == "" {
					if len(errs) != 0 {
						t.Errorf("errors = %v, want none", errs)
					}
				} else {
					if len(errs) != 1 || !strings.Contains(errs[0].Error(), "deals->companies") || !strings.Contains(errs[0].Error(), tt.wantErr) {
						t.Errorf("errors = %v, want one that names deals->companies and %q", errs, tt.wantErr)
					}
				}
				if got := strings.Contains(warnings, "Warning: deals->companies associations skipped"); got != tt.wantWarning {
					t.Errorf("warning shown = %v, want %v: %q", got, tt.wantWarning, warnings)
				}
				if shown := fmt.Sprint(errs) + warnings; strings.Contains(shown, assocTestKey) || strings.Contains(shown, assocTestEmail) {
					t.Errorf("the key or the response body is shown: %s", shown)
				}

				if tt.wantRequests != 0 {
					// The other page takes one good request, unless a live failure ends the load.
					wantRequests := tt.wantRequests
					if stage.name == "archived" || tt.wantErr == "" {
						wantRequests++
					}
					if got := api.requestCount("companies"); got != wantRequests {
						t.Errorf("requests to companies = %d, want %d", got, wantRequests)
					}
				}
			})
		}
	}
}

func TestForbiddenAssociationsWarnOncePerPair(t *testing.T) {
	api := &assocServer{fail: func(w http.ResponseWriter, _ *http.Request, _ string, _ []string) bool {
		answer(http.StatusForbidden)(w)
		return true
	}}
	rows, errs, warnings := readDeals(context.Background(), t, api, []string{"companies", "contacts"})

	if len(rows) != 6 || len(errs) != 0 {
		t.Fatalf("rows = %v, errors = %v, want 6 deals and no error", rows, errs)
	}
	for _, pair := range []string{"deals->companies", "deals->contacts"} {
		if got := strings.Count(warnings, pair); got != 1 {
			t.Errorf("%d warnings about %s, want 1: %q", got, pair, warnings)
		}
	}
}

func TestNoAssociationsRequested(t *testing.T) {
	api := &assocServer{fail: func(w http.ResponseWriter, _ *http.Request, _ string, _ []string) bool {
		answer(http.StatusServiceUnavailable)(w)
		return true
	}}
	rows, errs, _ := readDeals(context.Background(), t, api, []string{})

	if len(rows) != 6 || len(errs) != 0 {
		t.Fatalf("rows = %v, errors = %v, want 6 deals and no error", rows, errs)
	}
	if got := api.requestCount("companies") + api.requestCount("contacts"); got != 0 {
		t.Fatalf("%d association requests, want 0", got)
	}
}

// The contacts request hangs until the client gives up on it. Both a failure of companies
// and the end of the caller's context must stop it.
func TestAssociationsStopEachOther(t *testing.T) {
	for _, firstID := range []string{"1", "4"} {
		for _, callerCancels := range []bool{false, true} {
			t.Run(fmt.Sprintf("from deal %s, caller cancels %v", firstID, callerCancels), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				hanging := make(chan struct{})
				var once sync.Once
				api := &assocServer{fail: func(w http.ResponseWriter, r *http.Request, toType string, ids []string) bool {
					if ids[0] != firstID {
						return false
					}
					if toType == "contacts" {
						once.Do(func() { close(hanging) })
						select {
						case <-r.Context().Done():
						case <-time.After(30 * time.Second):
						}
						return true
					}
					<-hanging
					if callerCancels {
						cancel()
						return false
					}
					answer(http.StatusUnauthorized)(w)
					return true
				}}

				start := time.Now()
				_, errs, _ := readDeals(ctx, t, api, []string{"companies", "contacts"})
				if took := time.Since(start); took > 10*time.Second {
					t.Errorf("the read took %s", took)
				}
				if len(errs) != 1 {
					t.Fatalf("errors = %v, want one", errs)
				}
				if callerCancels && !errors.Is(errs[0], context.Canceled) {
					t.Errorf("error = %v, want context.Canceled", errs[0])
				}
				if !callerCancels && !strings.Contains(errs[0].Error(), "deals->companies: status 401") {
					t.Errorf("error = %v, want the failure of deals->companies", errs[0])
				}
			})
		}
	}
}
