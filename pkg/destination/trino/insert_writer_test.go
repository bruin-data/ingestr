package trino

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// gatedTrino runs every INSERT until onInsert returns, and reports an INSERT the client gave up on.
type gatedTrino struct {
	t         *testing.T
	connector string // empty if the user may not see it
	// onInsert returns an error name, or "" for success. A client that cancels closes canceled.
	onInsert      func(first int, canceled <-chan struct{}) string
	maxPartitions int // rejects an INSERT with more rows, as if each had its own partition

	server     *httptest.Server // close it, which waits for the handlers, before reading the fields below
	mu         sync.Mutex
	queries    map[string]string // statement by query id
	ran        [][]any           // rows of successful INSERTs
	started    []int             // first row id of each INSERT, in the order they were sent
	perInsert  []int
	running    int
	maxRunning int
	killed     []string // query ids
}

func (f *gatedTrino) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(response map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		response["stats"] = map[string]any{"state": "RUNNING"}
		_ = json.NewEncoder(w).Encode(response)
	}
	id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	switch r.Method {
	case http.MethodPost:
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		id = fmt.Sprintf("q%d", len(f.queries)+1)
		f.queries[id] = string(body)
		f.mu.Unlock()
		reply(map[string]any{"id": id, "nextUri": "http://" + r.Host + "/page/" + id})
	case http.MethodDelete:
		f.mu.Lock()
		f.killed = append(f.killed, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		f.mu.Lock()
		statement := f.queries[id]
		f.mu.Unlock()
		if strings.HasPrefix(statement, "SELECT connector_name ") {
			if f.connector == "" {
				reply(map[string]any{"id": id, "error": map[string]any{"message": "Access Denied", "errorName": "PERMISSION_DENIED"}})
				return
			}
			varchar := map[string]any{"rawType": "varchar", "arguments": []any{map[string]any{"kind": "LONG", "value": 2147483647}}}
			reply(map[string]any{
				"id":      id,
				"columns": []any{map[string]any{"name": "connector_name", "type": "varchar", "typeSignature": varchar}},
				"data":    [][]string{{f.connector}},
			})
			return
		}
		rows := insertedRows(statement)
		first := int(rows[0][0].(float64))
		f.mu.Lock()
		f.started = append(f.started, first)
		f.perInsert = append(f.perInsert, len(rows))
		f.running++
		f.maxRunning = max(f.maxRunning, f.running)
		f.mu.Unlock()
		errorName := ""
		if f.onInsert != nil {
			errorName = f.onInsert(first, r.Context().Done())
		}
		if f.maxPartitions > 0 && len(rows) > f.maxPartitions {
			errorName = "ICEBERG_TOO_MANY_OPEN_PARTITIONS"
		}
		f.mu.Lock()
		f.running--
		if errorName == "" {
			f.ran = append(f.ran, rows...)
		}
		f.mu.Unlock()
		if errorName == "LOST" {
			http.Error(w, "response lost", http.StatusInternalServerError)
			return
		}
		response := map[string]any{"id": id}
		if errorName != "" {
			response["error"] = map[string]any{"message": fmt.Sprintf("INSERT of row %d failed", first), "errorName": errorName}
		}
		reply(response)
	}
}

func (f *gatedTrino) open() *TrinoDestination {
	f.queries = map[string]string{}
	f.server = httptest.NewServer(f)
	f.t.Cleanup(f.server.Close)
	db, err := sql.Open("trino", strings.Replace(f.server.URL, "http://", "http://test@", 1))
	require.NoError(f.t, err)
	f.t.Cleanup(func() { _ = db.Close() })
	return &TrinoDestination{db: db, catalog: "cat", schema: "sch", hiveCatalogs: map[string]*hiveTypes{"cat": nil}}
}

// rowsSource sends n rows in batches of the given size and leaves the channel open if asked to.
func rowsSource(n, batchSize int, keepOpen bool) <-chan source.RecordBatchResult {
	records := make(chan source.RecordBatchResult, n/batchSize+1)
	for first := 0; first < n; first += batchSize {
		records <- source.RecordBatchResult{Batch: textBatch(first, repeated(min(batchSize, n-first), "x")...)}
	}
	if !keepOpen {
		close(records)
	}
	return records
}

func requireIDs(t *testing.T, want int, rows [][]any) {
	t.Helper()
	seen := map[int]bool{}
	for _, row := range rows {
		seen[int(row[0].(float64))] = true
	}
	require.Len(t, rows, want, "lost or duplicated rows")
	require.Len(t, seen, want, "lost or duplicated rows")
}

func TestWriteFillsInsertsAcrossBatches(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		rows      int
		batchSize int
		cap       int
		want      []int
	}{
		{name: "no rows", batchSize: 1},
		{name: "one row", rows: 1, batchSize: 1, want: []int{1}},
		{name: "small batches", rows: 50, batchSize: 1, want: []int{50}},
		{name: "row cap", rows: 25, batchSize: 7, cap: 10, want: []int{10, 10, 5}},
		{name: "rows match the cap", rows: 20, batchSize: 20, cap: 10, want: []int{10, 10}},
		{name: "default row cap", rows: defaultRowsPerInsert + 1, batchSize: 5000, want: []int{defaultRowsPerInsert, 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := &gatedTrino{t: t}
			d := server.open()
			require.NoError(t, d.WriteParallel(t.Context(), rowsSource(tt.rows, tt.batchSize, false), destination.WriteOptions{Table: "tbl", Parallelism: 5, LoaderFileSize: tt.cap}))
			server.server.Close()
			require.Equal(t, tt.want, server.perInsert)
			requireIDs(t, tt.rows, server.ran)
		})
	}

	t.Run("changed columns", func(t *testing.T) {
		t.Parallel()
		builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil))
		defer builder.Release()
		empty := builder.NewRecordBatch()
		builder.Field(0).(*array.Int64Builder).Append(2)
		records := make(chan source.RecordBatchResult, 5)
		records <- source.RecordBatchResult{Batch: textBatch(0, "a")}
		records <- source.RecordBatchResult{}
		records <- source.RecordBatchResult{Batch: textBatch(1, "b")}
		records <- source.RecordBatchResult{Batch: empty}
		records <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
		close(records)

		server := &gatedTrino{t: t}
		require.NoError(t, server.open().Write(t.Context(), records, destination.WriteOptions{Table: "tbl"}))
		server.server.Close()
		require.Equal(t, [][]any{{0.0, "a"}, {1.0, "b"}, {2.0}}, server.ran)
		require.Equal(t, []int{2, 1}, server.perInsert)
	})
}

func TestWriteParallelism(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name      string
		connector string
		opts      destination.WriteOptions
		want      int
	}{
		{name: "staging table on PostgreSQL", connector: "postgresql", opts: destination.WriteOptions{StagingTable: true, Parallelism: 3}, want: 3},
		{name: "staging table on memory", connector: "memory", opts: destination.WriteOptions{StagingTable: true, Parallelism: 2}, want: 2},
		{name: "staging table on Iceberg", connector: "iceberg", opts: destination.WriteOptions{StagingTable: true, Parallelism: 3}, want: 1},
		{name: "staging table on Hive", connector: "hive", opts: destination.WriteOptions{StagingTable: true, Parallelism: 3}, want: 1},
		{name: "staging table on an unknown connector", opts: destination.WriteOptions{StagingTable: true, Parallelism: 3}, want: 1},
		{name: "target table", connector: "postgresql", opts: destination.WriteOptions{Parallelism: 3}, want: 1},
		{name: "parallelism of one", connector: "postgresql", opts: destination.WriteOptions{StagingTable: true, Parallelism: 1}, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const inserts = 6 // a multiple of every wanted parallelism
			var mu sync.Mutex
			waiting, together := 0, make(chan struct{})
			server := &gatedTrino{t: t, connector: tt.connector}
			// Every INSERT waits until as many as wanted run at once, so fewer would hang.
			server.onInsert = func(int, <-chan struct{}) string {
				mu.Lock()
				group := together
				if waiting++; waiting == tt.want {
					waiting, together = 0, make(chan struct{})
					close(group)
				}
				mu.Unlock()
				<-group
				return ""
			}
			tt.opts.Table, tt.opts.LoaderFileSize = "tbl", 2
			require.NoError(t, server.open().WriteParallel(t.Context(), rowsSource(2*inserts, 5, false), tt.opts))
			server.server.Close()
			require.Equal(t, tt.want, server.maxRunning)
			requireIDs(t, 2*inserts, server.ran)
			if tt.want == 1 {
				require.Equal(t, []int{0, 2, 4, 6, 8, 10}, server.started)
			}
		})
	}
}

func TestWriteParallelismIsSharedByTables(t *testing.T) {
	t.Parallel()

	server := &gatedTrino{t: t, connector: "postgresql"}
	d := server.open()
	errs := make(chan error)
	for i := range 4 {
		go func() {
			opts := destination.WriteOptions{Table: fmt.Sprintf("tbl%d", i), StagingTable: true, Parallelism: 2, LoaderFileSize: 1}
			errs <- d.WriteParallel(t.Context(), rowsSource(10, 3, false), opts)
		}()
	}
	for range 4 {
		require.NoError(t, <-errs)
	}
	server.server.Close()
	require.LessOrEqual(t, server.maxRunning, 2)
	require.Len(t, server.ran, 40)
}

func TestWriteStopsAfterFailedInsert(t *testing.T) {
	t.Parallel()

	for _, failure := range []string{"GENERIC_INTERNAL_ERROR", "LOST"} {
		t.Run("parallel "+failure, func(t *testing.T) {
			t.Parallel()
			var running sync.WaitGroup
			running.Add(3)
			server := &gatedTrino{t: t, connector: "postgresql", onInsert: func(first int, canceled <-chan struct{}) string {
				running.Done()
				running.Wait()
				if first == 1 {
					return failure
				}
				<-canceled
				return "USER_CANCELED"
			}}
			opts := destination.WriteOptions{Table: "tbl", StagingTable: true, Parallelism: 3, LoaderFileSize: 1}
			// The source never ends, so the write has to stop on its own.
			err := server.open().WriteParallel(t.Context(), rowsSource(10, 10, true), opts)
			require.ErrorContains(t, err, "failed to insert rows 2-2")
			require.NotErrorIs(t, err, context.Canceled)
			if failure != "LOST" {
				require.ErrorContains(t, err, "INSERT of row 1 failed")
			}
			server.server.Close()
			require.ElementsMatch(t, []int{0, 1, 2}, server.started)
			require.Len(t, server.killed, 2)
		})

		t.Run("in order "+failure, func(t *testing.T) {
			t.Parallel()
			server := &gatedTrino{t: t, onInsert: func(first int, _ <-chan struct{}) string {
				if first == 2 {
					return failure
				}
				return ""
			}}
			err := server.open().WriteParallel(t.Context(), rowsSource(10, 10, true), destination.WriteOptions{Table: "tbl", Parallelism: 3, LoaderFileSize: 1})
			require.ErrorContains(t, err, "failed to insert rows 3-3")
			server.server.Close()
			require.Equal(t, []int{0, 1, 2}, server.started)
			require.Equal(t, [][]any{{0.0, "x"}, {1.0, "x"}}, server.ran)
		})
	}
}

func TestWriteSplitsInsertsWithTooManyPartitions(t *testing.T) {
	t.Parallel()

	t.Run("in order", func(t *testing.T) {
		t.Parallel()
		server := &gatedTrino{t: t, maxPartitions: 30}
		require.NoError(t, server.open().Write(t.Context(), rowsSource(250, 7, false), destination.WriteOptions{Table: "tbl", LoaderFileSize: 100}))
		server.server.Close()
		require.Equal(t, []int{100, 50}, server.perInsert[:2])
		for _, rows := range server.perInsert[2:] {
			require.LessOrEqual(t, rows, 25, "the lower limit must be kept")
		}
		requireIDs(t, 250, server.ran)
		for i, row := range server.ran {
			require.InDelta(t, i, row[0], 0)
		}
	})

	t.Run("in parallel", func(t *testing.T) {
		t.Parallel()
		server := &gatedTrino{t: t, connector: "postgresql", maxPartitions: 3}
		opts := destination.WriteOptions{Table: "tbl", StagingTable: true, Parallelism: 4, LoaderFileSize: 50}
		require.NoError(t, server.open().WriteParallel(t.Context(), rowsSource(500, 40, false), opts))
		server.server.Close()
		requireIDs(t, 500, server.ran)
	})

	t.Run("single row", func(t *testing.T) {
		t.Parallel()
		server := &gatedTrino{t: t, onInsert: func(int, <-chan struct{}) string { return "HIVE_TOO_MANY_OPEN_PARTITIONS" }}
		err := server.open().Write(t.Context(), rowsSource(4, 4, false), destination.WriteOptions{Table: "tbl"})
		require.ErrorContains(t, err, "failed to insert rows 1-1: ")
		server.server.Close()
		require.Equal(t, []int{4, 2, 1}, server.perInsert)
		require.Empty(t, server.ran)
	})
}

func TestWriteStopsWhenCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var running sync.WaitGroup
	running.Add(2)
	server := &gatedTrino{t: t, connector: "postgresql", onInsert: func(_ int, canceled <-chan struct{}) string {
		running.Done()
		running.Wait()
		cancel()
		<-canceled
		return "USER_CANCELED"
	}}
	opts := destination.WriteOptions{Table: "tbl", StagingTable: true, Parallelism: 2, LoaderFileSize: 1}
	err := server.open().WriteParallel(ctx, rowsSource(10, 10, true), opts)
	require.ErrorIs(t, err, context.Canceled)
	server.server.Close()
	require.Len(t, server.started, 2)
	require.Len(t, server.killed, 2)
}

func TestWriteReportsSourceError(t *testing.T) {
	t.Parallel()

	broken := errors.New("source broke")
	records := make(chan source.RecordBatchResult, 2)
	records <- source.RecordBatchResult{Batch: textBatch(0, "a", "b", "c")}
	records <- source.RecordBatchResult{Err: broken}
	server := &gatedTrino{t: t}
	err := server.open().WriteParallel(t.Context(), records, destination.WriteOptions{Table: "tbl", LoaderFileSize: 2})
	require.ErrorIs(t, err, broken)
	server.server.Close()
	require.Equal(t, [][]any{{0.0, "a"}, {1.0, "b"}}, server.ran)
}
