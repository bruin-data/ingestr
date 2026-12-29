package trino

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

const injectedReadError = "injected read error"

var readErrorColumns = []schema.Column{{Name: "id", DataType: schema.TypeInt64, Nullable: true}}

// fakeTrino serves one query over Trino's HTTP protocol, one row per response,
// and calls finish once all rows are served.
func fakeTrino(t *testing.T, columns []any, rows [][]any, finish func(w http.ResponseWriter, r *http.Request, final map[string]any)) *TrinoSource {
	t.Helper()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	mux.HandleFunc("POST /v1/statement", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "q1", "nextUri": server.URL + "/page/0"})
	})
	mux.HandleFunc("DELETE /v1/query/q1", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /page/{page}", func(w http.ResponseWriter, r *http.Request) {
		var page int
		_, _ = fmt.Sscan(r.PathValue("page"), &page)
		response := map[string]any{"id": "q1", "columns": columns}
		if page == len(rows) {
			finish(w, r, response)
			return
		}
		response["data"] = [][]any{rows[page]}
		response["nextUri"] = fmt.Sprintf("%s/page/%d", server.URL, page+1)
		_ = json.NewEncoder(w).Encode(response)
	})

	src := NewTrinoSource()
	require.NoError(t, src.Connect(t.Context(), strings.Replace(server.URL, "http://", "trino://", 1)+"/memory/default"))
	t.Cleanup(func() { _ = src.Close(context.Background()) })
	return src
}

func fakeColumns(typeName string, names ...string) []any {
	columns := make([]any, len(names))
	for i, name := range names {
		columns[i] = map[string]any{
			"name": name, "type": typeName,
			"typeSignature": map[string]any{"rawType": typeName, "arguments": []any{}},
		}
	}
	return columns
}

func bigintRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{i + 1}
	}
	return rows
}

func finishOK(w http.ResponseWriter, _ *http.Request, final map[string]any) {
	_ = json.NewEncoder(w).Encode(final)
}

func finishFailed(w http.ResponseWriter, _ *http.Request, final map[string]any) {
	final["error"] = map[string]any{"message": injectedReadError, "errorName": "ADMINISTRATIVELY_KILLED", "errorType": "USER_ERROR"}
	_ = json.NewEncoder(w).Encode(final)
}

func finishDisconnected(http.ResponseWriter, *http.Request, map[string]any) {
	panic(http.ErrAbortHandler)
}

func finishTruncated(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	_, _ = io.WriteString(w, `{"id":"q1","columns":[`)
}

type readFunc func(ctx context.Context, src *TrinoSource, opts source.ReadOptions) (<-chan source.RecordBatchResult, error)

var readModes = map[string]readFunc{
	"table": func(ctx context.Context, src *TrinoSource, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
		return src.read(ctx, "t", &schema.TableSchema{Name: "t", Columns: readErrorColumns}, opts)
	},
	"query": func(ctx context.Context, src *TrinoSource, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
		return src.ExecuteCustomQuery(ctx, "SELECT id FROM t", opts)
	},
}

func collectRows(results <-chan source.RecordBatchResult) (rows int64, err error) {
	for result := range results {
		if result.Batch != nil {
			rows += result.Batch.NumRows()
			result.Batch.Release()
		}
		err = errors.Join(err, result.Err)
	}
	return rows, err
}

func TestReadReturnsErrorAtEveryBatchPosition(t *testing.T) {
	const batchSize = 3
	failures := map[string]struct {
		finish func(http.ResponseWriter, *http.Request, map[string]any)
		want   string
	}{
		"query failed": {finishFailed, injectedReadError},
		"disconnected": {finishDisconnected, "EOF"},
		"truncated":    {finishTruncated, "unexpected EOF"},
	}
	// With batches of 3, an error after 3 or 6 rows is the first thing the next
	// batch reads. Before any row, it is returned by the query itself.
	for mode, read := range readModes {
		for name, failure := range failures {
			for rowsBeforeError := range 2*batchSize + 1 {
				t.Run(fmt.Sprintf("%s/%s/after %d rows", mode, name, rowsBeforeError), func(t *testing.T) {
					src := fakeTrino(t, fakeColumns("bigint", "id"), bigintRows(rowsBeforeError), failure.finish)
					results, err := read(t.Context(), src, source.ReadOptions{PageSize: batchSize})
					require.NoError(t, err)
					rows, err := collectRows(results)
					require.ErrorContains(t, err, failure.want)
					require.Equal(t, int64(rowsBeforeError/batchSize*batchSize), rows)
				})
			}
		}
	}
}

func TestReadReturnsUnreadableValueAtEveryBatchPosition(t *testing.T) {
	const batchSize = 3
	for mode, read := range readModes {
		for badRow := range 2 * batchSize {
			t.Run(fmt.Sprintf("%s/row %d", mode, badRow+1), func(t *testing.T) {
				rows := bigintRows(2 * batchSize)
				rows[badRow] = []any{"not a number"}
				src := fakeTrino(t, fakeColumns("bigint", "id"), rows, finishOK)
				results, err := read(t.Context(), src, source.ReadOptions{PageSize: batchSize})
				require.NoError(t, err)
				got, err := collectRows(results)
				require.ErrorContains(t, err, "not a number")
				require.Equal(t, int64(badRow/batchSize*batchSize), got)
			})
		}
	}
}

func TestReadReturnsErrorAfterByteLimitedBatch(t *testing.T) {
	for mode, read := range readModes {
		t.Run(mode, func(t *testing.T) {
			src := fakeTrino(t, fakeColumns("bigint", "id"), bigintRows(2), finishFailed)
			results, err := read(t.Context(), src, source.ReadOptions{PageSize: 100, MaxBatchBytes: 1})
			require.NoError(t, err)
			rows, err := collectRows(results)
			require.ErrorContains(t, err, injectedReadError)
			require.Equal(t, int64(2), rows)
		})
	}
}

func TestReadInvalidDateAtBatchBoundary(t *testing.T) {
	for _, good := range []int{0, 2} {
		rows := [][]any{{"2026-02-01"}, {"2026-02-02"}}
		rows = append(rows[:good], []any{"+10000-01-01"}, []any{"2026-02-04"})
		src := fakeTrino(t, fakeColumns("date", "d"), rows, finishOK)
		results, err := src.ExecuteCustomQuery(t.Context(), "SELECT d FROM t", source.ReadOptions{PageSize: 2})
		require.NoError(t, err)
		got, err := collectRows(results)
		require.ErrorContains(t, err, "+10000-01-01")
		require.Equal(t, int64(good), got)
	}
}

func TestReadSucceedsWithoutError(t *testing.T) {
	for mode, read := range readModes {
		for _, rowCount := range []int{0, 1, 2, 3, 4, 6} {
			t.Run(fmt.Sprintf("%s/%d rows", mode, rowCount), func(t *testing.T) {
				src := fakeTrino(t, fakeColumns("bigint", "id"), bigintRows(rowCount), finishOK)
				results, err := read(t.Context(), src, source.ReadOptions{PageSize: 3})
				require.NoError(t, err)
				rows, err := collectRows(results)
				require.NoError(t, err)
				require.Equal(t, int64(rowCount), rows)
			})
		}
	}
}

func TestReadReturnsCancellationAtBatchBoundary(t *testing.T) {
	for mode, read := range readModes {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			src := fakeTrino(t, fakeColumns("bigint", "id"), bigintRows(3), func(_ http.ResponseWriter, r *http.Request, _ map[string]any) {
				cancel()
				select {
				case <-r.Context().Done():
				case <-time.After(10 * time.Second):
				}
			})
			results, err := read(ctx, src, source.ReadOptions{PageSize: 3})
			require.NoError(t, err)
			_, err = collectRows(results)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestGetSchemaReturnsReadError(t *testing.T) {
	rows := [][]any{{"id", "bigint", "YES"}}
	src := fakeTrino(t, fakeColumns("varchar", "column_name", "data_type", "is_nullable"), rows, finishFailed)
	_, err := src.GetTable(t.Context(), source.TableRequest{Name: "t"})
	require.ErrorContains(t, err, injectedReadError)
}
