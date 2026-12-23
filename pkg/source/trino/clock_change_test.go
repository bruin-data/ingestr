package trino

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// The server answers in the form Trino uses for the SQL it gets, and the answer goes
// through the real client, because it is the client that parses the values.
func TestReadKeepsValuesAroundClockChanges(t *testing.T) {
	// Havana skips midnight, which moves dates as well as timestamps.
	havana, err := time.LoadLocation("America/Havana")
	require.NoError(t, err)
	oldLocal := time.Local
	time.Local = havana
	t.Cleanup(func() { time.Local = oldLocal })

	var query string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			query = string(body)
			_, _ = fmt.Fprintf(w, `{"id": "q1", "nextUri": "http://%s/v1/statement/q1/1", "stats": {"state": "QUEUED"}}`, r.Host)
			return
		}

		naiveType, dateType := "timestamp(6)", "date"
		if strings.Contains(query, `CAST("naive" AS VARCHAR)`) {
			naiveType = "varchar"
		}
		if strings.Contains(query, `CAST("day" AS VARCHAR)`) {
			dateType = "varchar"
		}
		first, second := "2024-10-27 02:30:00.000000 Europe/Berlin", "2024-10-27 02:30:00.000000 Europe/Berlin"
		if strings.Contains(query, `"zoned" AT TIME ZONE 'UTC'`) {
			first, second = "2024-10-27 00:30:00.000000 UTC", "2024-10-27 01:30:00.000000 UTC"
		}

		column := func(name, typeName string) map[string]any {
			raw, _, _ := strings.Cut(typeName, "(")
			return map[string]any{"name": name, "type": typeName, "typeSignature": map[string]any{"rawType": raw, "arguments": []any{}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "q1",
			"columns": []any{
				column("naive", naiveType),
				column("day", dateType),
				map[string]any{"name": "zoned", "type": "timestamp(6) with time zone", "typeSignature": map[string]any{"rawType": "timestamp with time zone", "arguments": []any{}}},
			},
			"data": [][]any{
				{"2024-03-10 00:30:00.123456", "2024-03-10", first},
				{"2024-07-01 12:00:00.000000", "1969-12-31", second},
				{nil, nil, nil},
			},
			"stats": map[string]any{"state": "FINISHED"},
		})
	}))
	defer server.Close()

	db, err := sql.Open("trino", fmt.Sprintf("http://user@%s", server.Listener.Addr()))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	tableSchema := &schema.TableSchema{Columns: []schema.Column{
		{Name: "naive", DataType: schema.TypeTimestamp, Nullable: true},
		{Name: "day", DataType: schema.TypeDate, Nullable: true},
		{Name: "zoned", DataType: schema.TypeTimestampTZ, Nullable: true},
	}}
	results, err := (&TrinoSource{db: db, catalog: "c", schema: "s"}).read(context.Background(), "t", tableSchema, source.ReadOptions{})
	require.NoError(t, err)

	var naive, zoned, days []string
	for result := range results {
		require.NoError(t, result.Err)
		for row := range int(result.Batch.NumRows()) {
			stamp := func(column int) string {
				values := result.Batch.Column(column).(*array.Timestamp)
				if values.IsNull(row) {
					return "null"
				}
				return values.Value(row).ToTime(arrow.Microsecond).Format("2006-01-02 15:04:05.000000")
			}
			naive = append(naive, stamp(0))
			zoned = append(zoned, stamp(2))
			if dates := result.Batch.Column(1).(*array.Date32); dates.IsNull(row) {
				days = append(days, "null")
			} else {
				days = append(days, dates.Value(row).FormattedString())
			}
		}
		result.Batch.Release()
	}
	require.Equal(t, []string{"2024-03-10 00:30:00.123456", "2024-07-01 12:00:00.000000", "null"}, naive)
	require.Equal(t, []string{"2024-03-10", "1969-12-31", "null"}, days)
	require.Equal(t, []string{"2024-10-27 00:30:00.000000", "2024-10-27 01:30:00.000000", "null"}, zoned)
}

func TestConvertValueRejectsUnreadableText(t *testing.T) {
	for _, dataType := range []schema.DataType{schema.TypeDate, schema.TypeTimestamp} {
		_, err := convertValue("not a date", schema.Column{Name: "c", DataType: dataType})
		require.Error(t, err)
	}
}
