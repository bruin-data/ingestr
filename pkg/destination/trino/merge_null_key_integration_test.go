//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

type nullKeyRow struct {
	Region *string `json:"region"`
	ID     *int64  `json:"id"`
	Ver    int64   `json:"ver"`
	Val    string  `json:"val"`
}

func (r nullKeyRow) String() string {
	region, id := "NULL", "NULL"
	if r.Region != nil {
		region = fmt.Sprintf("%q", *r.Region)
	}
	if r.ID != nil {
		id = fmt.Sprint(*r.ID)
	}
	return fmt.Sprintf("%s|%s|%d|%s", region, id, r.Ver, r.Val)
}

func TestTrinoMergeNullKeys(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino NULL key integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	destURI, trinoDB := openIcebergSchema(t, ctx, "nullkeys")

	row := func(region, id any, ver int64, val string) nullKeyRow {
		r := nullKeyRow{Ver: ver, Val: val}
		if v, ok := region.(string); ok {
			r.Region = &v
		}
		if v, ok := id.(int); ok {
			n := int64(v)
			r.ID = &n
		}
		return r
	}
	merge := func(t *testing.T, table string, primaryKeys []string, batch []nullKeyRow) {
		t.Helper()
		require.NoError(t, pipeline.New(&config.IngestConfig{
			SourceURI:           writeDedupJSONL(t, batch),
			SourceTable:         "rows",
			DestURI:             destURI,
			DestTable:           "nullkeys." + table,
			IncrementalStrategy: config.StrategyMerge,
			IncrementalKey:      "ver",
			PrimaryKeys:         primaryKeys,
		}).Run(ctx))
	}
	requireRows := func(t *testing.T, table string, want ...nullKeyRow) {
		t.Helper()
		var expected []string
		for _, r := range want {
			expected = append(expected, r.String())
		}
		require.ElementsMatch(t, expected, readNullKeyRows(t, ctx, trinoDB, table))
	}

	t.Run("single key", func(t *testing.T) {
		keys := []string{"id"}
		first := []nullKeyRow{
			row("eu", nil, 1, "null-old"), row("eu", nil, 3, "null-latest"), row("eu", nil, 2, "null-middle"),
			row("eu", 0, 1, "zero"), row("eu", 1, 1, "one"),
		}
		merge(t, "single", keys, first)
		requireRows(t, "single", first[1], first[3], first[4])
		updated := row("us", nil, 4, "null-updated")
		merge(t, "single", keys, []nullKeyRow{updated, first[4]})
		requireRows(t, "single", updated, first[3], first[4])
		withoutNull := row("us", 1, 5, "one-updated")
		merge(t, "single", keys, []nullKeyRow{withoutNull})
		requireRows(t, "single", updated, first[3], withoutNull)
	})

	t.Run("composite key", func(t *testing.T) {
		keys := []string{"region", "id"}
		first := []nullKeyRow{
			row("eu", 1, 1, "full"), row("eu", nil, 1, "no-id"), row(nil, 1, 1, "no-region"), row(nil, nil, 1, "none"),
			row("", 1, 1, "empty-region"), row("", nil, 1, "empty-region-no-id"), row("eu", 0, 1, "zero-id"), row(nil, 0, 1, "zero-id-no-region"),
			row("us", nil, 1, "other-region-no-id"),
		}
		merge(t, "composite", keys, first)
		requireRows(t, "composite", first...)
		second := []nullKeyRow{
			row("eu", nil, 3, "no-id-latest"), row("eu", nil, 2, "no-id-old"),
			row(nil, 1, 2, "no-region-new"), row(nil, nil, 2, "none-new"), row("eu", 1, 2, "full-new"),
			row(nil, 7, 1, "inserted"),
		}
		for range 2 {
			merge(t, "composite", keys, second)
			requireRows(t, "composite", append(slices.Clone(first[4:]), second[0], second[2], second[3], second[4], second[5])...)
		}
	})

	t.Run("target already has duplicate NULL keys", func(t *testing.T) {
		for _, stmt := range []string{
			`CREATE TABLE iceberg.nullkeys.duplicated (region varchar, id bigint, ver bigint, val varchar)`,
			`INSERT INTO iceberg.nullkeys.duplicated VALUES ('eu', NULL, 1, 'copy-1'), ('eu', NULL, 1, 'copy-2'), ('eu', 1, 1, 'one')`,
		} {
			_, err := trinoDB.ExecContext(ctx, stmt)
			require.NoError(t, err)
		}
		updated, kept := row("us", nil, 2, "updated"), row("eu", 1, 1, "one")
		merge(t, "duplicated", []string{"id"}, []nullKeyRow{updated, kept})
		requireRows(t, "duplicated", updated, updated, kept)
	})

	t.Run("key types", func(t *testing.T) {
		dest := trino.NewTrinoDestination()
		require.NoError(t, dest.Connect(ctx, destURI))
		defer func() { _ = dest.Close(ctx) }()
		var keys, target, stage []string
		for i, tt := range []struct{ target, staging, zero, value string }{
			{"bigint", "bigint", "0", "1"},
			{"bigint", "integer", "0", "1"},
			{"varchar", "varchar", "''", "'a'"},
			{"varbinary", "varbinary", "X''", "X'00'"},
			{"uuid", "uuid", "'00000000-0000-0000-0000-000000000000'", "'00000000-0000-0000-0000-000000000001'"},
			{"boolean", "boolean", "false", "true"},
			{"date", "date", "DATE '1970-01-01'", "DATE '2024-01-01'"},
			{"time(6)", "time(6)", "TIME '00:00:00'", "TIME '01:00:00'"},
			{"timestamp(6)", "timestamp(6)", "TIMESTAMP '1970-01-01 00:00:00'", "TIMESTAMP '2024-01-01 00:00:00'"},
			{"timestamp(6) with time zone", "timestamp(6) with time zone", "TIMESTAMP '1970-01-01 00:00:00 UTC'", "TIMESTAMP '2024-01-01 00:00:00 UTC'"},
			{"decimal(38, 9)", "decimal(10, 2)", "0", "1.5"},
			{"double", "real", "0", "1.5"},
		} {
			// Each row differs from the all-zero row by one key, either NULL or nonzero.
			key := fmt.Sprintf("k%d", i+1)
			keys = append(keys, key)
			expr := fmt.Sprintf("CASE n WHEN -%d THEN NULL WHEN %d THEN %s ELSE %s END", i+1, i+1, tt.value, tt.zero)
			target = append(target, fmt.Sprintf("CAST(%s AS %s) AS %s", expr, tt.target, key))
			stage = append(stage, fmt.Sprintf("CAST(%s AS %s) AS %s", expr, tt.staging, key))
		}
		for table, columns := range map[string][]string{"typed": target, "staged": stage} {
			_, err := trinoDB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE iceberg.nullkeys.%s AS SELECT %s,
				'%s' || CAST(n AS VARCHAR) AS val FROM UNNEST(sequence(-%d, %d)) AS r(n)`,
				table, strings.Join(columns, ", "), table, len(keys), len(keys)))
			require.NoError(t, err)
		}
		require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
			TargetTable: "nullkeys.typed", StagingTable: "nullkeys.staged",
			PrimaryKeys: keys, Columns: append(keys, "val"),
		}))
		var want []string
		for n := -len(keys); n <= len(keys); n++ {
			want = append(want, fmt.Sprintf("staged%d", n))
		}
		require.ElementsMatch(t, want, queryTexts(t, ctx, trinoDB, "SELECT val FROM iceberg.nullkeys.typed"))
	})
}

func readNullKeyRows(t *testing.T, ctx context.Context, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT region, id, ver, val FROM iceberg.nullkeys."+table)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var row nullKeyRow
		require.NoError(t, rows.Scan(&row.Region, &row.ID, &row.Ver, &row.Val))
		got = append(got, row.String())
	}
	require.NoError(t, rows.Err())
	return got
}
