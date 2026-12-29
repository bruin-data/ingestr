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
	t.Parallel()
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
		exec(t, `CREATE TABLE iceberg.delins.batches WITH (partitioning = ARRAY['val']) AS SELECT * FROM (VALUES
			(BIGINT '1', BIGINT '1', CAST('a' AS VARCHAR)), (2, 2, 'b'), (3, 2, 'c'), (4, 3, 'd'), (6, NULL, 'f')) AS r(id, k, val)`)
		// Replace key 2, keep duplicate rows and leave existing NULL keys outside the interval.
		rows := intervalRows(2, 2, "B", 5, 2, "e", 5, 2, "e", 6, nil, "f", 7, 2, nil)
		for _, batch := range [][]intervalRow{rows, nil} {
			require.NoError(t, load(t, "batches", "id:bigint,k:bigint,val:varchar", batch))
			requireRows(t, "batches", "1 1 a", "2 2 B", "5 2 e", "5 2 e", "4 3 d", "6 NULL f", "6 NULL f", "7 2 NULL")
		}
		// One snapshot for the seed and one for the nonempty load.
		require.Equal(t, []string{"2"}, queryTexts(t, ctx, db, `SELECT CAST(count(*) AS VARCHAR) FROM iceberg.delins."batches$snapshots"`))
	})

	day := time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC)
	t.Run("explicit interval includes both ends", func(t *testing.T) {
		t.Parallel()
		exec(t, `CREATE TABLE iceberg.delins.by_timestamptz AS SELECT * FROM (VALUES
			(BIGINT '1', TIMESTAMP '2024-03-09 23:59:59.999999 UTC', 'a'),
			(BIGINT '2', TIMESTAMP '2024-03-10 00:00:00 UTC', 'b'),
			(BIGINT '3', TIMESTAMP '2024-03-10 01:00:00 UTC', 'c'),
			(BIGINT '4', TIMESTAMP '2024-03-10 01:00:00.000001 UTC', 'd')) AS r(id, k, val)`)
		// The source has no rows left in the interval.
		require.NoError(t, load(t, "by_timestamptz", "id:bigint,k:timestamptz,val:varchar", nil, interval(day, day.Add(time.Hour))))
		requireRows(t, "by_timestamptz", "1 2024-03-09 23:59:59.999999 UTC a", "4 2024-03-10 01:00:00.000001 UTC d")
	})

	t.Run("derived decimal bounds are exact", func(t *testing.T) {
		t.Parallel()
		for _, val := range []string{"old", "new"} {
			rows := intervalRows(1, "-1.000000001", val, 2, "12345678901234567890123456789.123456789", val)
			require.NoError(t, load(t, "by_decimal", "k:decimal(38,9),val:varchar", rows))
		}
		require.Equal(t, []string{"new", "new"}, queryTexts(t, ctx, db, "SELECT val FROM iceberg.delins.by_decimal"))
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
}
