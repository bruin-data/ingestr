//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

type intervalRow struct {
	ID  int64   `json:"id"`
	K   any     `json:"k"`
	Val *string `json:"val"`
}

func intervalRows(values ...any) []intervalRow {
	rows := make([]intervalRow, 0, len(values)/3)
	for i := 0; i < len(values); i += 3 {
		row := intervalRow{ID: int64(values[i].(int)), K: values[i+1]}
		if val, ok := values[i+2].(string); ok {
			row.Val = &val
		}
		rows = append(rows, row)
	}
	return rows
}

func queryTexts(t *testing.T, ctx context.Context, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	got := []string{}
	for rows.Next() {
		var text string
		require.NoError(t, rows.Scan(&text))
		got = append(got, text)
	}
	require.NoError(t, rows.Err())
	return got
}

func TestTrinoDeleteInsertIceberg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino delete+insert integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	t.Cleanup(cancel)
	destURI, db := openIcebergSchema(t, ctx, "delins")

	load := func(t *testing.T, table, columns string, rows []intervalRow, options ...func(*config.IngestConfig)) error {
		t.Helper()
		cfg := &config.IngestConfig{
			SourceURI:           writeDedupJSONL(t, rows),
			SourceTable:         "rows",
			DestURI:             destURI,
			DestTable:           "delins." + table,
			IncrementalStrategy: config.StrategyDeleteInsert,
			IncrementalKey:      "k",
			Columns:             columns,
			NoLoadTimestamp:     true,
			NoRunID:             true,
		}
		for _, option := range options {
			option(cfg)
		}
		return pipeline.New(cfg).Run(ctx)
	}
	interval := func(start, end time.Time) func(*config.IngestConfig) {
		return func(cfg *config.IngestConfig) { cfg.IntervalStart, cfg.IntervalEnd = &start, &end }
	}
	requireRows := func(t *testing.T, table string, want ...string) {
		t.Helper()
		require.ElementsMatch(t, want, queryTexts(t, ctx, db, fmt.Sprintf(
			"SELECT concat_ws(' ', CAST(id AS VARCHAR), coalesce(CAST(k AS VARCHAR), 'NULL'), coalesce(val, 'NULL')) FROM iceberg.delins.%s", table)))
	}
	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}

	t.Run("replaces the interval of the staged rows in one snapshot", func(t *testing.T) {
		t.Parallel()
		exec(t, "CREATE TABLE iceberg.delins.batches (id BIGINT, k BIGINT, val VARCHAR) WITH (partitioning = ARRAY['val'])")
		steps := []struct {
			rows []intervalRow
			want []string
		}{
			{intervalRows(1, 1, "a", 2, 2, "b", 3, 2, "c", 4, 3, "d"), []string{"1 1 a", "2 2 b", "3 2 c", "4 3 d"}},
			{intervalRows(1, 1, "a", 2, 2, "b", 3, 2, "c", 4, 3, "d"), []string{"1 1 a", "2 2 b", "3 2 c", "4 3 d"}},
			// Row 2 changes, row 3 is gone at the source, and rows 5 are duplicates.
			{intervalRows(2, 2, "B", 5, 2, "e", 5, 2, "e"), []string{"1 1 a", "2 2 B", "5 2 e", "5 2 e", "4 3 d"}},
			// NULL keys are in no interval: they are inserted and never deleted.
			{intervalRows(6, nil, "f", 7, 5, nil), []string{"1 1 a", "2 2 B", "5 2 e", "5 2 e", "4 3 d", "6 NULL f", "7 5 NULL"}},
			{intervalRows(6, nil, "f", 7, 5, nil), []string{"1 1 a", "2 2 B", "5 2 e", "5 2 e", "4 3 d", "6 NULL f", "6 NULL f", "7 5 NULL"}},
			{nil, []string{"1 1 a", "2 2 B", "5 2 e", "5 2 e", "4 3 d", "6 NULL f", "6 NULL f", "7 5 NULL"}},
		}
		for i, step := range steps {
			require.NoError(t, load(t, "batches", "id:bigint,k:bigint,val:varchar", step.rows), "load %d", i+1)
			requireRows(t, "batches", step.want...)
		}
		// One for the created table and one for each load that had rows.
		require.Equal(t, []string{"6"}, queryTexts(t, ctx, db, `SELECT CAST(count(*) AS VARCHAR) FROM iceberg.delins."batches$snapshots"`))
	})

	t.Run("primary key keeps the latest duplicate", func(t *testing.T) {
		t.Parallel()
		withKey := func(cfg *config.IngestConfig) { cfg.PrimaryKeys = []string{"id"} }
		for range 2 {
			require.NoError(t, load(t, "keyed", "", intervalRows(1, 1, "stale", 1, 3, "latest", 2, 2, "only"), withKey))
			requireRows(t, "keyed", "1 3 latest", "2 2 only")
		}
	})

	day := time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)
	t.Run("explicit interval includes both ends", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			table, columns string
			end            time.Time
			rows           []intervalRow
			outside        []string
		}{
			{
				"by_date", "k:date", day.AddDate(0, 0, 1),
				intervalRows(1, "2024-03-09", "a", 2, "2024-03-10", "b", 3, "2024-03-11", "c", 4, "2024-03-12", "d"),
				[]string{"1 2024-03-09 a", "4 2024-03-12 d"},
			},
			{
				"by_timestamp", "k:timestamp_ntz", day.Add(time.Hour),
				intervalRows(1, "2024-03-09T23:59:59.999999", "a", 2, "2024-03-10T00:00:00", "b", 3, "2024-03-10T01:00:00", "c", 4, "2024-03-10T01:00:00.000001", "d"),
				[]string{"1 2024-03-09 23:59:59.999999 a", "4 2024-03-10 01:00:00.000001 d"},
			},
			{
				"by_timestamptz", "k:timestamptz", day.Add(time.Hour),
				intervalRows(1, "2024-03-09T23:59:59.999999Z", "a", 2, "2024-03-10T00:00:00Z", "b", 3, "2024-03-10T01:00:00Z", "c", 4, "2024-03-10T01:00:00.000001Z", "d"),
				[]string{"1 2024-03-09 23:59:59.999999 UTC a", "4 2024-03-10 01:00:00.000001 UTC d"},
			},
		} {
			t.Run(tt.table, func(t *testing.T) {
				t.Parallel()
				require.NoError(t, load(t, tt.table, tt.columns+",val:varchar", tt.rows))
				require.Len(t, queryTexts(t, ctx, db, "SELECT val FROM iceberg.delins."+tt.table), 4)
				// The source has no rows left in the interval.
				require.NoError(t, load(t, tt.table, "id:bigint,"+tt.columns+",val:varchar", nil, interval(day, tt.end)))
				requireRows(t, tt.table, tt.outside...)
			})
		}
	})

	t.Run("derived bounds are exact", func(t *testing.T) {
		t.Parallel()
		for _, tt := range []struct {
			table, columns string
			low, high      any
		}{
			{"by_text", "", "it's", "ğ"},
			{"by_double", "", -0.1, 1e300},
			{"by_decimal", "k:decimal(38,9),val:varchar", "-1.000000001", "12345678901234567890123456789.123456789"},
		} {
			t.Run(tt.table, func(t *testing.T) {
				t.Parallel()
				for _, val := range []string{"old", "new"} {
					require.NoError(t, load(t, tt.table, tt.columns, intervalRows(1, tt.low, val, 2, tt.high, val)))
				}
				require.Equal(t, []string{"new", "new"}, queryTexts(t, ctx, db, "SELECT val FROM iceberg.delins."+tt.table))
			})
		}
	})

	t.Run("a bound of the wrong type leaves the target alone", func(t *testing.T) {
		t.Parallel()
		exec(t, "CREATE TABLE iceberg.delins.typed AS SELECT BIGINT '1' AS id, BIGINT '1' AS k, VARCHAR 'a' AS val")
		err := load(t, "typed", "", intervalRows(1, 1, "x"), interval(day, day.AddDate(0, 0, 1)))
		require.ErrorContains(t, err, "can't be compared with a column of type bigint")
		requireRows(t, "typed", "1 1 a")
	})

	t.Run("concurrent loads of one interval", func(t *testing.T) {
		t.Parallel()
		exec(t, "CREATE TABLE iceberg.delins.race AS SELECT * FROM (VALUES (BIGINT '1', VARCHAR 'old')) AS v (k, val)")
		vals := []string{"first", "second", "third"}
		errs := make([]error, len(vals))
		var loads sync.WaitGroup
		for i, val := range vals {
			exec(t, fmt.Sprintf("CREATE TABLE iceberg.delins.race_%s AS SELECT BIGINT '1' AS k, CAST('%s' AS VARCHAR) AS val FROM UNNEST(sequence(1, 3))", val, val))
			dest := trino.NewTrinoDestination()
			require.NoError(t, dest.Connect(ctx, destURI))
			defer func() { _ = dest.Close(context.Background()) }()
			loads.Go(func() {
				errs[i] = dest.DeleteInsertTable(ctx, destination.DeleteInsertOptions{
					StagingTable: "delins.race_" + val, TargetTable: "delins.race", Columns: []string{"k", "val"},
					IncrementalKey: "k", IncrementalKeyType: schema.TypeInt64, IntervalStart: int64(1), IntervalEnd: int64(1),
				})
			})
		}
		loads.Wait()
		var allowed []string
		for i, err := range errs {
			if err == nil {
				allowed = append(allowed, strings.Repeat(vals[i], 3))
			}
		}
		require.NotEmpty(t, allowed, "every load failed: %v", errs)
		require.Contains(t, allowed, strings.Join(queryTexts(t, ctx, db, "SELECT val FROM iceberg.delins.race"), ""))
	})

	t.Run("unsupported connector", func(t *testing.T) {
		t.Parallel()
		err := load(t, "", "", intervalRows(1, 1, "a"), func(cfg *config.IngestConfig) {
			cfg.DestURI = strings.Replace(destURI, "/iceberg/delins", "/memory/default", 1)
			cfg.DestTable = "default.delins"
		})
		require.ErrorContains(t, err, "cannot run delete+insert on Trino table default.delins, nothing was changed")
		require.Empty(t, queryTexts(t, ctx, db, "SELECT table_schema || '.' || table_name FROM memory.information_schema.tables WHERE table_name LIKE '%delins%'"))
	})
}
