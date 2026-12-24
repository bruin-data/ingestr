//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

type scd2ZoneVersion struct {
	id       string
	val      string
	from, to string
	current  bool
}

func TestTrinoSCD2NonUTCServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino SCD2 time zone integration test in short mode")
	}
	for _, zone := range []string{"America/New_York", "Asia/Kolkata"} {
		t.Run(zone, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()
			destURI, trinoDB := openIcebergSchemaAt(t, ctx, trino.StartIcebergServer(t, ctx, zone), "scd2zone")
			var serverZone string
			require.NoError(t, trinoDB.QueryRowContext(ctx, "SELECT current_timezone()").Scan(&serverZone))
			require.Equal(t, zone, serverZone)

			t.Run("pipeline", func(t *testing.T) { testSCD2ZonePipeline(t, ctx, destURI, trinoDB) })
			for _, columnType := range []string{"TIMESTAMP(6) WITH TIME ZONE", "TIMESTAMP(6)"} {
				t.Run("instants "+columnType, func(t *testing.T) { testSCD2ZoneInstants(t, ctx, destURI, trinoDB, columnType) })
			}
		})
	}
}

func testSCD2ZonePipeline(t *testing.T, ctx context.Context, destURI string, db *sql.DB) {
	type row struct {
		ID  *int64 `json:"id"`
		Val string `json:"val"`
	}
	id := func(n int64) *int64 { return &n }
	runs := [][]row{
		{{nil, "n"}, {id(1), "a"}, {id(2), "b"}, {id(3), "c"}},
		{{nil, "n"}, {id(1), "a"}, {id(2), "b2"}},
		{{nil, "n"}, {id(1), "a"}, {id(2), "b2"}, {id(3), "c"}},
		{{nil, "n2"}, {id(1), "a2"}, {id(3), "c"}},
	}
	var before, after []time.Time
	for _, rows := range runs {
		before = append(before, time.Now().Truncate(time.Microsecond))
		require.NoError(t, pipeline.New(&config.IngestConfig{
			SourceURI:           writeDedupJSONL(t, rows),
			SourceTable:         "rows",
			DestURI:             destURI,
			DestTable:           "scd2zone.history",
			IncrementalStrategy: config.StrategySCD2,
			PrimaryKeys:         []string{"id"},
		}).Run(ctx))
		after = append(after, time.Now())
	}

	got := readSCD2ZoneVersions(t, ctx, db, "history", "TIMESTAMP(6) WITH TIME ZONE")
	runTime := map[int]string{}
	runOf := func(value string) int {
		if value == "" {
			return -1
		}
		at, err := time.Parse("2006-01-02 15:04:05.000000", value)
		require.NoError(t, err)
		for i := range runs {
			if !at.Before(before[i]) && !at.After(after[i]) {
				if runTime[i] == "" {
					runTime[i] = value
				}
				require.Equal(t, runTime[i], value, "one run must use one timestamp")
				return i
			}
		}
		require.Failf(t, "timestamp outside every run", "%s", value)
		return -1
	}
	var history []string
	for _, v := range got {
		history = append(history, fmt.Sprintf("%s %s %d..%d %t", v.id, v.val, runOf(v.from), runOf(v.to), v.current))
	}
	require.Equal(t, []string{
		"1 a 0..3 false", "1 a2 3..-1 true",
		"2 b 0..1 false", "2 b2 1..3 false",
		"3 c 0..1 false", "3 c 2..-1 true",
		"NULL n 0..3 false", "NULL n2 3..-1 true",
	}, history)
}

// Each instant is a wall-clock time that America/New_York skips or repeats.
func testSCD2ZoneInstants(t *testing.T, ctx context.Context, destURI string, db *sql.DB, columnType string) {
	dest := trino.NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, destURI))
	defer func() { _ = dest.Close(ctx) }()

	for i, closedAt := range []time.Time{
		time.Date(2024, 3, 10, 2, 30, 0, 123456000, time.UTC),
		time.Date(2024, 11, 3, 1, 30, 0, 1000, time.UTC),
		time.Date(2024, 7, 1, 23, 59, 59, 999999000, time.UTC),
	} {
		at := closedAt.Format("2006-01-02 15:04:05.000000")
		suffix := fmt.Sprintf("%d_%d", i, len(columnType))
		target, stage := "target_"+suffix, "stage_"+suffix
		for _, table := range []string{target, stage} {
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`CREATE TABLE iceberg.scd2zone.%s (id BIGINT, val VARCHAR,
_scd_valid_from %[2]s, _scd_valid_to %[2]s, _scd_is_current BOOLEAN)`, table, columnType)))
		}
		require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`INSERT INTO iceberg.scd2zone.%s VALUES
(1, 'old', TIMESTAMP '2024-01-01 00:00:00.000000 UTC', NULL, true),
(2, 'gone', TIMESTAMP '2024-01-01 00:00:00.000000 UTC', NULL, true)`, target)))
		require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`INSERT INTO iceberg.scd2zone.%s VALUES
(1, 'new', TIMESTAMP '%s UTC', NULL, true)`, stage, at)))
		require.NoError(t, dest.SCD2Table(ctx, destination.SCD2Options{
			TargetTable: target, StagingTable: stage, Columns: []string{"id", "val"},
			PrimaryKeys: []string{"id"}, Timestamp: closedAt,
		}))
		start := "2024-01-01 00:00:00.000000"
		require.Equal(t, []scd2ZoneVersion{
			{"1", "old", start, at, false},
			{"1", "new", at, "", true},
			{"2", "gone", start, at, false},
		}, readSCD2ZoneVersions(t, ctx, db, target, columnType))
	}
}

func readSCD2ZoneVersions(t *testing.T, ctx context.Context, db *sql.DB, table, columnType string) []scd2ZoneVersion {
	t.Helper()
	utc := func(column string) string {
		if columnType == "TIMESTAMP(6) WITH TIME ZONE" {
			column += " AT TIME ZONE 'UTC'"
		}
		return fmt.Sprintf("coalesce(CAST(CAST(%s AS TIMESTAMP(6)) AS VARCHAR), '')", column)
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf(
		"SELECT coalesce(CAST(id AS VARCHAR), 'NULL'), val, %s, %s, _scd_is_current FROM iceberg.scd2zone.%s ORDER BY 1, _scd_valid_from",
		utc("_scd_valid_from"), utc("_scd_valid_to"), table,
	))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []scd2ZoneVersion
	for rows.Next() {
		var v scd2ZoneVersion
		require.NoError(t, rows.Scan(&v.id, &v.val, &v.from, &v.to, &v.current))
		got = append(got, v)
	}
	require.NoError(t, rows.Err())
	return got
}
