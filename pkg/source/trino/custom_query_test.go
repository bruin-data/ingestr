package trino

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// The response goes through the real client: it is the client that names a scalar decimal
// only "DECIMAL" and hands its precision and scale over separately.
func TestExecuteCustomQueryKeepsDecimalSize(t *testing.T) {
	const response = `{
		"id": "q1",
		"columns": [
			{"name": "a", "type": "decimal(19,18)", "typeSignature": {"rawType": "decimal", "arguments": [{"kind": "LONG", "value": 19}, {"kind": "LONG", "value": 18}]}},
			{"name": "b", "type": "decimal(38,0)", "typeSignature": {"rawType": "decimal", "arguments": [{"kind": "LONG", "value": 38}, {"kind": "LONG", "value": 0}]}},
			{"name": "c", "type": "decimal(10,10)", "typeSignature": {"rawType": "decimal", "arguments": [{"kind": "LONG", "value": 10}, {"kind": "LONG", "value": 10}]}},
			{"name": "ts", "type": "timestamp(6)", "typeSignature": {"rawType": "timestamp", "arguments": [{"kind": "LONG", "value": 6}]}}
		],
		"data": [["1.123456789012345678", "12345678901234567890123456789012345678", "0.0000000001", "2024-03-15 10:20:30.123456"]],
		"stats": {"state": "FINISHED"}
	}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			_, _ = fmt.Fprintf(w, `{"id": "q1", "nextUri": "http://%s/v1/statement/q1/1", "stats": {"state": "QUEUED"}}`, r.Host)
			return
		}
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()

	db, err := sql.Open("trino", "http://user@"+server.Listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	results, err := (&TrinoSource{db: db}).ExecuteCustomQuery(context.Background(), "SELECT a, b, c, ts FROM dec", source.ReadOptions{})
	require.NoError(t, err)

	rows := 0
	for result := range results {
		require.NoError(t, result.Err)
		batch := result.Batch
		rows += int(batch.NumRows())
		for i, want := range []struct {
			precision, scale int32
			value            string
		}{
			{19, 18, "1.123456789012345678"},
			{38, 0, "12345678901234567890123456789012345678"},
			{10, 10, "0.0000000001"},
		} {
			decimalType, ok := batch.Schema().Field(i).Type.(*arrow.Decimal128Type)
			require.True(t, ok, "column %d is %s", i, batch.Schema().Field(i).Type)
			require.Equal(t, want.precision, decimalType.Precision)
			require.Equal(t, want.scale, decimalType.Scale)
			column, ok := batch.Column(i).(*array.Decimal128)
			require.True(t, ok)
			require.False(t, column.IsNull(0))
			require.Equal(t, want.value, column.Value(0).ToString(decimalType.Scale))
		}
		require.Equal(t, arrow.TIMESTAMP, batch.Schema().Field(3).Type.ID())
		batch.Release()
	}
	require.Equal(t, 1, rows)
}
