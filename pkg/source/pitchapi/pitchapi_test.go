package pitchapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	pqgo "github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	cases := []struct {
		name    string
		uri     string
		want    uriConfig
		wantErr string
	}{
		{
			name: "minimal",
			uri:  "pitchapi://?api_key=pk_live_test",
			want: uriConfig{apiKey: "pk_live_test", days: defaultDays, baseURL: defaultBaseURL},
		},
		{
			name: "every parameter",
			uri:  "pitchapi://?api_key=key&days=30&league=l_B8x2K9&season=2025/2026&base_url=https://example.test/v1/",
			want: uriConfig{
				apiKey:  "key",
				days:    30,
				league:  "l_B8x2K9",
				season:  "2025/2026",
				baseURL: "https://example.test/v1",
			},
		},
		{
			name:    "missing api key",
			uri:     "pitchapi://?days=3",
			wantErr: "api_key",
		},
		{
			name:    "wrong scheme",
			uri:     "https://api.pitchapi.dev/v1",
			wantErr: "pitchapi://",
		},
		{
			name:    "days is not a number",
			uri:     "pitchapi://?api_key=key&days=three",
			wantErr: "days",
		},
		{
			name:    "days is zero",
			uri:     "pitchapi://?api_key=key&days=0",
			wantErr: "days",
		},
		{
			name:    "league is not an opaque id",
			uri:     "pitchapi://?api_key=key&league=47",
			wantErr: "l_ id",
		},
		{
			name:    "season is not a year or a span",
			uri:     "pitchapi://?api_key=key&season=2025-2026",
			wantErr: "season",
		},
		{
			name: "calendar season",
			uri:  "pitchapi://?api_key=key&season=2026",
			want: uriConfig{apiKey: "key", days: defaultDays, season: "2026", baseURL: defaultBaseURL},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseURI(tc.uri)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestGetTableRejectsUnknown(t *testing.T) {
	src := NewPitchAPISource()

	_, err := src.GetTable(context.Background(), source.TableRequest{Name: "goals"})
	require.ErrorContains(t, err, "unsupported table: goals")
	require.ErrorContains(t, err, "supported tables are:")
	require.ErrorContains(t, err, "shots")
	require.ErrorContains(t, err, "shots_bulk")
}

func TestGetTableStrategies(t *testing.T) {
	src := NewPitchAPISource()

	cases := []struct {
		table      string
		primaryKey string
		key        string
		strategy   string
	}{
		{"leagues", "id", "", "replace"},
		{"matches", "id", "date", "merge"},
		{"shots", "match_id", "date", "delete+insert"},
		{"match_stats", "group_name", "date", "delete+insert"},
		{"shots_bulk", "match_id", "", "replace"},
		{"teams_bulk", "id", "", "replace"},
	}

	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			table, err := src.GetTable(context.Background(), source.TableRequest{Name: tc.table})
			require.NoError(t, err)
			require.Contains(t, table.PrimaryKeys(), tc.primaryKey)
			require.Equal(t, tc.key, table.IncrementalKey())
			require.Equal(t, tc.strategy, string(table.Strategy()))
		})
	}
}

func TestReadMatches(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "test-key", r.Header.Get("X-API-KEY"))
		require.Equal(t, "all", r.URL.Query().Get("status"))
		_, _ = fmt.Fprint(w, `{"data":{"date":"2026-11-29","matches":[
			{"id":"m_B8x2K9","league":{"id":"l_T4nV8s","name":"Premier League"},
			 "home_team":{"id":"t_A1b2C3","name":"Arsenal"},
			 "away_team":{"id":"t_D4e5F6","name":"Chelsea"},
			 "time_utc":"2026-11-29T15:00:00Z","status":"played",
			 "score_home":2,"score_away":1}]}}`)
	}))
	defer server.Close()

	src := connect(t, server, "")
	rows, err := readRows(t, src, "matches", singleDay("2026-11-29"))
	require.NoError(t, err)
	require.Len(t, rows, 1)

	require.Equal(t, "m_B8x2K9", rows[0].str("id"))
	require.Equal(t, "2026-11-29", rows[0].str("date"))
	require.Equal(t, "l_T4nV8s", rows[0].str("league_id"))
	require.Equal(t, "t_A1b2C3", rows[0].str("home_team_id"))
	require.Equal(t, float64(2), rows[0].get("score_home"))
	require.Equal(t, "Chelsea", rows[0].object("away_team")["name"])
}

func TestReadErrorEnvelope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"error":{"code":"PLAN_UPGRADE_REQUIRED","message":"bulk exports are part of the Data plan"}}`)
	}))
	defer server.Close()

	src := connect(t, server, "&season=2025/2026")
	_, err := readRows(t, src, "shots_bulk", source.ReadOptions{})
	require.ErrorContains(t, err, "Data plan (€9.99/month)")
	require.ErrorContains(t, err, "https://pitchapi.dev/pricing")
}

func TestDailyQuotaStops(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"code":"DAILY_QUOTA_EXCEEDED","message":"this account has used its 15,000 requests for today"}}`)
	}))
	defer server.Close()

	src := connect(t, server, "")
	_, err := readRows(t, src, "leagues", source.ReadOptions{})
	require.ErrorContains(t, err, "DAILY_QUOTA_EXCEEDED")
	require.ErrorContains(t, err, "15,000 requests")
	require.Equal(t, maxAttempts, calls, "429 is retried twice, then failed")
}

func TestTeamsSkipsALeagueWithNoMatches(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/leagues":
			_, _ = fmt.Fprint(w, `{"data":{"leagues":[{"id":"l_T4nV8s"},{"id":"l_EMPTY1"}]}}`)
		case r.URL.Path == "/leagues/l_T4nV8s/matches":
			_, _ = fmt.Fprint(w, `{"data":{"league":{"id":"l_T4nV8s"},"matches":[
				{"id":"m_B8x2K9","home_team":{"id":"t_A1b2C3","name":"Arsenal","image_url":"https://cdn.test/a.png"},
				 "away_team":{"id":"t_D4e5F6","name":"Chelsea"}}]}}`)
		case r.URL.Path == "/leagues/l_EMPTY1/matches":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"code":"INVALID_PARAMETER","message":"no match data for this league"}}`)
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()

	src := connect(t, server, "")
	rows, err := readRows(t, src, "teams", source.ReadOptions{})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "t_A1b2C3", rows[0].str("id"))
	require.Equal(t, "Arsenal", rows[0].str("name"))
}

func TestPerMatchTables(t *testing.T) {
	var shotsRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/date/"):
			_, _ = fmt.Fprint(w, `{"data":{"date":"2026-11-29","matches":[
				{"id":"m_B8x2K9","league":{"id":"l_T4nV8s"},"home_team":{"id":"t_A1b2C3"},"away_team":{"id":"t_D4e5F6"}}]}}`)
		case r.URL.Path == "/matches/m_B8x2K9/shots":
			shotsRequests++
			_, _ = fmt.Fprint(w, `{"data":{"match_id":"m_B8x2K9","periods":[
				{"period":"FirstHalf","shots":[
					{"id":"s_111111","player":{"id":"p_AAAAAA","name":"Saka"},"team_id":"t_A1b2C3",
					 "x":88.5,"y":34,"expected_goals":0.21,"is_on_target":true,"shot_type":"RightFoot",
					 "situation":"OpenPlay","minute":23,"event_type":"Goal"}]},
				{"period":"SecondHalf","shots":[
					{"id":"s_222222","player":{"id":"p_BBBBBB","name":"Palmer"},"team_id":"t_D4e5F6",
					 "x":70,"y":40,"is_on_target":false,"shot_type":"LeftFoot","situation":"SetPiece",
					 "minute":71,"event_type":"Miss"}]}]}}`)
		default:
			t.Fatalf("unexpected request %s", r.URL.Path)
		}
	}))
	defer server.Close()

	src := connect(t, server, "")
	rows, err := readRows(t, src, "shots", singleDay("2026-11-29"))
	require.NoError(t, err)
	require.Equal(t, 1, shotsRequests)
	require.Len(t, rows, 2)

	require.Equal(t, "m_B8x2K9", rows[0].str("match_id"))
	require.Equal(t, "s_111111", rows[0].str("id"))
	require.Equal(t, "FirstHalf", rows[0].str("period"))
	require.Equal(t, "p_AAAAAA", rows[0].str("player_id"))
	require.Equal(t, "Saka", rows[0].object("player")["name"])
	require.InDelta(t, 0.21, rows[0].get("expected_goals"), 0.0001)
	require.Equal(t, true, rows[0].get("is_on_target"))
	require.Equal(t, "2026-11-29", rows[0].str("date"))

	require.Equal(t, "SecondHalf", rows[1].str("period"))
	require.Equal(t, "s_222222", rows[1].str("id"))
}

func TestMatchWithoutDataIsSkipped(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/date/") {
			_, _ = fmt.Fprint(w, `{"data":{"date":"2026-11-29","matches":[
				{"id":"m_B8x2K9","league":{"id":"l_T4nV8s"},"home_team":{"id":"t_A1b2C3"},"away_team":{"id":"t_D4e5F6"}}]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"error":{"code":"ANALYTICS_UNAVAILABLE","message":"no advanced analytics for this match"}}`)
	}))
	defer server.Close()

	src := connect(t, server, "")
	rows, err := readRows(t, src, "shots", singleDay("2026-11-29"))
	require.NoError(t, err)
	require.Empty(t, rows, "a match that was never rated contributes no rows, and does not fail the run")
}

func TestLineupsOneRowPerTeam(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/date/") {
			_, _ = fmt.Fprint(w, `{"data":{"date":"2026-11-29","matches":[
				{"id":"m_B8x2K9","home_team":{"id":"t_A1b2C3"},"away_team":{"id":"t_D4e5F6"}}]}}`)
			return
		}
		require.Equal(t, "/matches/m_B8x2K9/lineups", r.URL.Path)
		_, _ = fmt.Fprint(w, `{"data":{"match_id":"m_B8x2K9",
			"home_team":{"id":"t_A1b2C3","name":"Arsenal"},
			"away_team":{"id":"t_D4e5F6","name":"Chelsea"},
			"home":{"formation":"4-3-3","confirmed":true,"coach":{"name":"Arteta"},
				"starters":[{"player_id":"p_AAAAAA","name":"Raya","shirt_number":"22","position_id":1,"is_captain":false,"pitch_x":50,"pitch_y":5}],
				"subs":[]},
			"away":{"formation":"4-2-3-1","confirmed":false,"lineup_type":"lastStarting11","coach":{"name":"Maresca"},
				"starters":[],"subs":[]}}}`)
	}))
	defer server.Close()

	src := connect(t, server, "")
	rows, err := readRows(t, src, "lineups", singleDay("2026-11-29"))
	require.NoError(t, err)
	require.Len(t, rows, 2)

	require.Equal(t, "t_A1b2C3", rows[0].str("team_id"))
	require.Equal(t, "4-3-3", rows[0].str("formation"))
	require.Equal(t, "Arteta", rows[0].str("coach_name"))
	require.Equal(t, true, rows[0].get("confirmed"))

	starters := rows[0].list("starters")
	require.Len(t, starters, 1)
	first, ok := starters[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "Raya", first["name"])

	require.Equal(t, "lastStarting11", rows[1].str("lineup_type"))
	require.Equal(t, false, rows[1].get("confirmed"))
	require.Nil(t, rows[1].get("starters"))
}

func TestBulkExport(t *testing.T) {
	parquetBytes := parquetFixture(t, []map[string]any{
		{"match_id": int64(1), "id": int64(10), "expected_goals": 0.4},
		{"match_id": int64(1), "id": int64(11), "expected_goals": nil},
	})

	exportPollInterval = time.Millisecond
	t.Cleanup(func() { exportPollInterval = 5 * time.Second })

	var (
		createBody map[string]any
		polls      int
		deleted    bool
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/exports":
			raw, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &createBody))
			_, _ = fmt.Fprint(w, `{"data":{"job":{"id":"ex_T4nV8s","status":"queued"},"queue_note":"poll this job"}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/exports/ex_T4nV8s":
			polls++
			if polls < 2 {
				_, _ = fmt.Fprint(w, `{"data":{"id":"ex_T4nV8s","dataset":"shots","format":"parquet","status":"running"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"data":{"id":"ex_T4nV8s","dataset":"shots","format":"parquet","status":"ready","download_url":%q}}`,
				"http://"+r.Host+"/download")
		case r.Method == http.MethodGet && r.URL.Path == "/download":
			w.Header().Set("Content-Type", "application/vnd.apache.parquet")
			_, _ = w.Write(parquetBytes)
		case r.Method == http.MethodDelete && r.URL.Path == "/exports/ex_T4nV8s":
			deleted = true
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()

	src := connect(t, server, "&season=2025/2026")
	records, err := collect(t, func() (<-chan source.RecordBatchResult, error) {
		table, err := src.GetTable(context.Background(), source.TableRequest{Name: "shots_bulk"})
		if err != nil {
			return nil, err
		}
		return table.Read(context.Background(), source.ReadOptions{})
	})
	require.NoError(t, err)
	require.Len(t, records, 1)

	require.Equal(t, "shots", createBody["dataset"])
	require.Equal(t, "parquet", createBody["format"])
	require.Equal(t, "2025/2026", createBody["season"])
	require.NotContains(t, createBody, "from")
	require.True(t, deleted, "the job is deleted once its file has been read")

	require.Equal(t, int64(2), records[0].NumRows())
	require.Contains(t, records[0].Schema().FieldIndices("expected_goals"), 0,
		"the export's columns are passed through")
}

func TestBulkRefusesFiltersOnWholeTableDatasets(t *testing.T) {
	src := connect(t, httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), "&league=l_B8x2K9")

	_, err := readRows(t, src, "teams_bulk", source.ReadOptions{})
	require.ErrorContains(t, err, "not match-scoped")
	require.ErrorContains(t, err, "teams_bulk")
}

func TestBulkNeedsBothIntervalBounds(t *testing.T) {
	src := connect(t, httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})), "")

	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	_, err := readRows(t, src, "shots_bulk", source.ReadOptions{IntervalStart: &start})
	require.ErrorContains(t, err, "both --interval-start and --interval-end")
}

// ── Helpers ─────────────────────────────────────────────────

func connect(t *testing.T, server *httptest.Server, extra string) *PitchAPISource {
	t.Helper()

	src := NewPitchAPISource()
	uri := "pitchapi://?api_key=test-key&base_url=" + url.QueryEscape(server.URL) + extra
	require.NoError(t, src.Connect(context.Background(), uri))
	t.Cleanup(func() { _ = src.Close(context.Background()) })
	return src
}

func singleDay(day string) source.ReadOptions {
	date, err := time.Parse("2006-01-02", day)
	if err != nil {
		panic(err)
	}
	return source.ReadOptions{IntervalStart: &date, IntervalEnd: &date}
}

// row is one row of one record, so a test can name a column instead of an
// index and stay readable when a column is added.
type row struct {
	t      *testing.T
	record arrow.RecordBatch
	index  int
}

func (r row) get(column string) any {
	r.t.Helper()

	indices := r.record.Schema().FieldIndices(column)
	require.Len(r.t, indices, 1, "column %q", column)
	return arrayValue(r.t, r.record.Column(indices[0]), r.index)
}

func (r row) str(column string) string {
	r.t.Helper()

	value, _ := r.get(column).(string)
	return value
}

func (r row) object(column string) map[string]any {
	r.t.Helper()

	value, _ := r.get(column).(map[string]any)
	return value
}

func (r row) list(column string) []any {
	r.t.Helper()

	value, _ := r.get(column).([]any)
	return value
}

func readRows(t *testing.T, src *PitchAPISource, tableName string, opts source.ReadOptions) ([]row, error) {
	t.Helper()

	records, err := collect(t, func() (<-chan source.RecordBatchResult, error) {
		table, err := src.GetTable(context.Background(), source.TableRequest{Name: tableName})
		if err != nil {
			return nil, err
		}
		return table.Read(context.Background(), opts)
	})
	if err != nil {
		return nil, err
	}

	var rows []row
	for _, record := range records {
		for i := 0; i < int(record.NumRows()); i++ {
			rows = append(rows, row{t: t, record: record, index: i})
		}
	}
	return rows, nil
}

func collect(t *testing.T, open func() (<-chan source.RecordBatchResult, error)) ([]arrow.RecordBatch, error) {
	t.Helper()

	results, err := open()
	if err != nil {
		return nil, err
	}

	var records []arrow.RecordBatch
	for result := range results {
		if result.Err != nil {
			return nil, result.Err
		}
		if result.Batch != nil {
			records = append(records, result.Batch)
		}
	}
	return records, nil
}

func arrayValue(t *testing.T, col arrow.Array, index int) any {
	t.Helper()

	if col.IsNull(index) {
		return nil
	}
	switch arr := col.(type) {
	case *array.String:
		return arr.Value(index)
	case *array.Boolean:
		return arr.Value(index)
	case *array.Int64:
		return arr.Value(index)
	case *array.Int32:
		return int64(arr.Value(index))
	case *array.Float64:
		return arr.Value(index)
	case *array.Float32:
		return float64(arr.Value(index))
	case *schema.UnknownArray:
		// Nested objects and lists of objects are stored as JSON text by
		// arrowconv until inference gives them a real type.
		storage, ok := arr.Storage().(*array.String)
		require.True(t, ok, "unknown array is not backed by strings")
		var decoded any
		require.NoError(t, json.Unmarshal([]byte(storage.Value(index)), &decoded))
		return decoded
	case *array.Struct:
		typ, ok := arr.DataType().(*arrow.StructType)
		require.True(t, ok, "struct array without a struct type")
		out := make(map[string]any, typ.NumFields())
		for i, field := range typ.Fields() {
			out[field.Name] = arrayValue(t, arr.Field(i), index)
		}
		return out
	case *array.List:
		start, end := arr.ValueOffsets(index)
		return listValues(t, arr.ListValues(), start, end)
	case *array.LargeList:
		start, end := arr.ValueOffsets(index)
		return listValues(t, arr.ListValues(), start, end)
	default:
		t.Fatalf("unsupported Arrow array type %T", col)
		return nil
	}
}

func listValues(t *testing.T, values arrow.Array, start, end int64) []any {
	t.Helper()

	out := make([]any, 0, end-start)
	for i := start; i < end; i++ {
		out = append(out, arrayValue(t, values, int(i)))
	}
	return out
}

func parquetFixture(t *testing.T, rows []map[string]any) []byte {
	t.Helper()

	record, err := arrowconv.ItemsToArrowRecordWithSchema(rows, nil, nil)
	require.NoError(t, err)
	defer record.Release()

	var buf bytes.Buffer
	writer, err := pqarrow.NewFileWriter(record.Schema(), &buf, pqgo.NewWriterProperties(), pqarrow.DefaultWriterProps())
	require.NoError(t, err)
	require.NoError(t, writer.Write(record))
	require.NoError(t, writer.Close())
	return buf.Bytes()
}
