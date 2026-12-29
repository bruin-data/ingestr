package anthropic

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schemainfer"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testRetries = 2
	usagePath   = "/v1/organizations/usage_report/claude_code"
	emptyPage   = `{"data":[],"has_more":false,"next_page":null}`
)

// usageDay is one record of 100 dollars, the cost in cents.
func usageDay(day string) string {
	return fmt.Sprintf(`{"data":[{"date":"%sT00:00:00Z","model_breakdown":[{"model":"claude","estimated_cost":{"currency":"USD","amount":10000}}]}],"has_more":false,"next_page":null}`, day)
}

func answer(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, `{"type":"error","error":{"message":"no answer"}}`)
	}
}

func dropConnection(w http.ResponseWriter, _ *http.Request) {
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		_ = conn.Close()
	}
}

type readResult struct {
	// values holds the asked column of every row, in the order the rows arrived.
	values []any
	err    error
	// requests counts the requests per day, or per path for the other tables.
	requests map[string]int
}

// readAll reads a table to its end. An error must be the last result.
func readAll(ctx context.Context, t *testing.T, handler http.HandlerFunc, table, column string, opts source.ReadOptions) readResult {
	t.Helper()

	var mu sync.Mutex
	got := readResult{requests: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if key == usagePath {
			key = r.URL.Query().Get("starting_at")
		}
		mu.Lock()
		got.requests[key]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	defer srv.Close()

	client := httpclient.New(
		httpclient.WithBaseURL(srv.URL),
		httpclient.WithRetry(testRetries, time.Millisecond, time.Millisecond),
	)
	defer func() { _ = client.Close() }()

	s := &AnthropicSource{apiKey: "dummy", client: client}
	results, err := s.read(ctx, table, opts)
	require.NoError(t, err)

	timeout := time.After(20 * time.Second)
	for {
		select {
		case res, open := <-results:
			if !open {
				return got
			}
			require.NoError(t, got.err, "a result arrived after the error")
			if res.Err != nil {
				got.err = res.Err
				continue
			}
			for row := 0; row < int(res.Batch.NumRows()); row++ {
				got.values = append(got.values, valueAt(t, res.Batch, column, row))
			}
			res.Batch.Release()
		case <-timeout:
			t.Fatal("the read did not end")
		}
	}
}

func valueAt(t *testing.T, record arrow.RecordBatch, column string, row int) any {
	t.Helper()
	idx := record.Schema().FieldIndices(column)
	require.Len(t, idx, 1, column)
	ext, ok := record.Column(idx[0]).(array.ExtensionArray)
	require.True(t, ok, column)
	raw, ok := schemainfer.StringValueAt(ext.Storage(), row)
	require.True(t, ok, column)
	v, err := schemainfer.DecodeUnknownValue(raw)
	require.NoError(t, err)
	return v
}

func november() source.ReadOptions {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	return source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}
}

func TestClaudeCodeUsageFailedDay(t *testing.T) {
	const middle = "2026-11-15"

	tests := []struct {
		name string
		// day is the day that respond answers; empty means every day.
		day     string
		respond http.HandlerFunc
		// wantErr is empty when the load must go on.
		wantErr    string
		wantErrDay string
		wantRows   int
		wantDays   int
		// wantRequests is 0 where net/http may retry a dropped connection by itself.
		wantRequests int
	}{
		{name: "every day answers", day: "none", wantRows: 30, wantDays: 30, wantRequests: 30},
		{name: "404 is a day without data", day: middle, respond: answer(404), wantRows: 29, wantDays: 30, wantRequests: 30},
		{
			name: "empty day", day: middle, wantRows: 29, wantDays: 30, wantRequests: 30,
			respond: func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, emptyPage) },
		},
		{name: "503 after the retries", day: middle, respond: answer(503), wantErr: "status 503", wantErrDay: middle, wantDays: 15, wantRequests: 15 + testRetries},
		{name: "429 after the retries", day: middle, respond: answer(429), wantErr: "status 429", wantErrDay: middle, wantDays: 15, wantRequests: 15 + testRetries},
		{name: "dropped connection", day: middle, respond: dropConnection, wantErr: "EOF", wantErrDay: middle, wantDays: 15},
		{name: "400", day: middle, respond: answer(400), wantErr: "status 400", wantErrDay: middle, wantDays: 15, wantRequests: 15},
		{name: "503 on the last day", day: "2026-11-30", respond: answer(503), wantErr: "status 503", wantErrDay: "2026-11-30", wantDays: 30, wantRequests: 30 + testRetries},
		{name: "every day 401", respond: answer(401), wantErr: "status 401", wantErrDay: "2026-11-01", wantDays: 1, wantRequests: 1},
		{name: "every day 403", respond: answer(403), wantErr: "status 403", wantErrDay: "2026-11-01", wantDays: 1, wantRequests: 1},
		{
			name: "503 on the second page of a day", day: middle, wantErr: "status 503", wantErrDay: middle, wantDays: 15, wantRequests: 16 + testRetries,
			respond: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "" {
					answer(503)(w, r)
					return
				}
				_, _ = fmt.Fprint(w, strings.Replace(usageDay(middle), `"has_more":false,"next_page":null`, `"has_more":true,"next_page":"page_2"`, 1))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				day := r.URL.Query().Get("starting_at")
				if tt.day == "" || tt.day == day {
					tt.respond(w, r)
					return
				}
				_, _ = fmt.Fprint(w, usageDay(day))
			}
			got := readAll(context.Background(), t, handler, "claude_code_usage", "total_estimated_cost_cents", november())

			if tt.wantErr == "" {
				require.NoError(t, got.err)
			} else {
				require.ErrorContains(t, got.err, "claude_code_usage for "+tt.wantErrDay)
				require.ErrorContains(t, got.err, tt.wantErr)
			}

			var cents float64
			for _, v := range got.values {
				var amount float64
				_, err := fmt.Sscan(fmt.Sprint(v), &amount)
				require.NoError(t, err)
				cents += amount
			}
			assert.Len(t, got.values, tt.wantRows)
			assert.InDelta(t, 10000*tt.wantRows, cents, 0)

			total := 0
			for _, n := range got.requests {
				total += n
			}
			assert.Len(t, got.requests, tt.wantDays)
			if tt.wantRequests != 0 {
				assert.Equal(t, tt.wantRequests, total)
			}
		})
	}
}

// Both tables have sent two full batches and hold one more row when the request fails.
func TestFailedRequestKeepsSentBatches(t *testing.T) {
	bucket := `{"starting_at":"2026-11-01T00:00:00Z","ending_at":"2026-11-02T00:00:00Z","results":[{"model":"claude"}]}`
	tests := []struct {
		table   string
		column  string
		handler http.HandlerFunc
	}{
		{
			table: "claude_code_usage", column: "date",
			handler: func(w http.ResponseWriter, r *http.Request) {
				day := r.URL.Query().Get("starting_at")
				if day == "2026-11-06" {
					answer(503)(w, r)
					return
				}
				_, _ = fmt.Fprint(w, usageDay(day))
			},
		},
		{
			table: "usage_report", column: "bucket_start",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") != "" {
					answer(503)(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `{"data":[%s],"has_more":true,"next_page":"page_2"}`, strings.Join([]string{bucket, bucket, bucket, bucket, bucket}, ","))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			opts := november()
			opts.PageSize = 2
			got := readAll(context.Background(), t, tt.handler, tt.table, tt.column, opts)
			require.ErrorContains(t, got.err, "status 503")
			assert.Len(t, got.values, 4)
		})
	}
}

func TestWorkspaceMembersFailedWorkspace(t *testing.T) {
	membersPath := func(id string) string { return "/v1/organizations/workspaces/" + id + "/members" }

	tests := []struct {
		name    string
		respond http.HandlerFunc
		// wantErr is empty when only this workspace is skipped.
		wantErr string
	}{
		{name: "400", respond: answer(400)},
		{name: "403", respond: answer(403)},
		{name: "404", respond: answer(404)},
		{name: "401", respond: answer(401), wantErr: "status 401"},
		{name: "429 after the retries", respond: answer(429), wantErr: "status 429"},
		{name: "503 after the retries", respond: answer(503), wantErr: "status 503"},
		{name: "dropped connection", respond: dropConnection, wantErr: "EOF"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/organizations/workspaces":
					_, _ = fmt.Fprint(w, `{"data":[{"id":"ws1"},{"id":"ws2"},{"id":"ws3"}],"has_more":false}`)
				case membersPath("ws2"):
					tt.respond(w, r)
				default:
					_, _ = fmt.Fprint(w, `{"data":[{"user_id":"user"}],"has_more":false}`)
				}
			}
			got := readAll(context.Background(), t, handler, "workspace_members", "workspace_id", source.ReadOptions{})

			if tt.wantErr == "" {
				require.NoError(t, got.err)
				assert.Equal(t, []any{"ws1", "ws3"}, got.values)
				return
			}
			require.ErrorContains(t, got.err, "workspace ws2")
			require.ErrorContains(t, got.err, tt.wantErr)
			assert.Empty(t, got.values)
			assert.Zero(t, got.requests[membersPath("ws3")])
		})
	}
}

// The context ends while the last request of the table is waiting for its answer.
func TestCancelDuringLastRequest(t *testing.T) {
	tests := []struct {
		table    string
		lastCall string
		opts     source.ReadOptions
	}{
		{table: "claude_code_usage", lastCall: "starting_at=2026-11-30", opts: november()},
		{table: "workspace_members", lastCall: "/ws2/members"},
	}

	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			handler := func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.String(), tt.lastCall) {
					cancel()
					<-r.Context().Done()
					return
				}
				if r.URL.Path == "/v1/organizations/workspaces" {
					_, _ = fmt.Fprint(w, `{"data":[{"id":"ws1"},{"id":"ws2"}],"has_more":false}`)
					return
				}
				_, _ = fmt.Fprint(w, usageDay("2026-11-01"))
			}
			got := readAll(ctx, t, handler, tt.table, "date", tt.opts)
			require.ErrorIs(t, got.err, context.Canceled)
			assert.Empty(t, got.values)
		})
	}
}
