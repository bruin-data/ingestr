//go:build integration

package trino

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/stretchr/testify/require"
)

const cdcMetaDDL = `"_cdc_lsn" VARCHAR, "_cdc_deleted" BOOLEAN, "_cdc_synced_at" TIMESTAMP(6) WITH TIME ZONE`

func TestTrinoCDCMergeWideTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino CDC merge integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest, _ := connectIcebergForCDC(t, ctx, "cdc_wide")

	// Trino allows 150 stages per query. With one join per column, 25 columns were too many.
	const last = 99
	columns := []string{"id"}
	ddl := []string{"id BIGINT"}
	middle := make([]string, 0, last)
	for i := range last + 1 {
		col := fmt.Sprintf("c%d", i)
		columns = append(columns, col)
		ddl = append(ddl, col+" BIGINT")
		if i > 0 && i < last {
			middle = append(middle, col)
		}
	}
	columns = append(columns, destination.CDCMetadataColumns()...)
	// row gives column i the value base+i, except for the first and the last column.
	row := func(id int, first string, base int, end, lsn string, deleted bool) string {
		vals := []string{fmt.Sprint(id), first}
		for i := 1; i < last; i++ {
			if deleted {
				vals = append(vals, "NULL")
			} else {
				vals = append(vals, fmt.Sprint(base+i))
			}
		}
		return strings.Join(append(vals, end, "'"+lsn+"'", fmt.Sprint(deleted), "CURRENT_TIMESTAMP"), ", ")
	}

	for _, hardDelete := range []bool{false, true} {
		t.Run(fmt.Sprintf("hard delete %t", hardDelete), func(t *testing.T) {
			target := fmt.Sprintf("cdc_wide.target_%t", hardDelete)
			stage := fmt.Sprintf("cdc_wide.stage_%t", hardDelete)
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (%s, %s)", target, strings.Join(ddl, ", "), cdcMetaDDL)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (%s, %s, "_cdc_unchanged_cols" VARCHAR)`, stage, strings.Join(ddl, ", "), cdcMetaDDL)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (%s), (%s), (%s)", target,
				row(1, "10", 1000, "11", "010", false),
				row(2, "20", 2000, "21", "010", false),
				row(3, "30", 3000, "31", "010", false),
			)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf("INSERT INTO %s VALUES (%s, '%s'), (%s, '[]'), (%s, '%s'), (%s, '[]'), (%s, '[]')", stage,
				row(1, "NULL", 1500, "NULL", "020", false), `["C0", "c99"]`,
				row(2, "NULL", 2500, "25", "020", false),
				row(2, "NULL", 2600, "NULL", "030", false), `["c99"]`,
				row(3, "NULL", 0, "NULL", "020", true),
				row(4, "40", 4000, "41", "020", false),
			)))

			// Merging the same changes again must not change anything.
			for range 2 {
				require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
					TargetTable:   target,
					StagingTable:  stage,
					PrimaryKeys:   []string{"id"},
					Columns:       columns,
					CDCHardDelete: hardDelete,
				}))
				got := queryStrings(t, ctx, dest, fmt.Sprintf(
					"SELECT concat_ws('|', CAST(id AS VARCHAR), COALESCE(CAST(c0 AS VARCHAR), 'NULL'), CAST(%s AS VARCHAR), CAST(c99 AS VARCHAR), CAST(\"_cdc_deleted\" AS VARCHAR)) FROM %s ORDER BY id",
					strings.Join(middle, " + "), target,
				))
				sum := func(base int) int { return (last-1)*base + last*(last-1)/2 }
				want := []string{
					fmt.Sprintf("1|10|%d|11|false", sum(1500)),
					fmt.Sprintf("2|NULL|%d|25|false", sum(2600)),
					fmt.Sprintf("3|30|%d|31|true", sum(3000)),
					fmt.Sprintf("4|40|%d|41|false", sum(4000)),
				}
				if hardDelete {
					want = append(want[:2], want[3])
				}
				require.Equal(t, want, got)
			}
		})
	}
}

func TestTrinoCDCMergeNullKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino CDC merge integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest, _ := connectIcebergForCDC(t, ctx, "cdc_null_keys")

	// The merge key can be NULL when it is given with --primary-key instead of coming from the source.
	require.NoError(t, dest.Exec(ctx, "CREATE TABLE cdc_null_keys.target (region VARCHAR, id BIGINT, val VARCHAR, note VARCHAR, "+cdcMetaDDL+")"))
	stage := "cdc_null_keys.stage"
	for i, batch := range []struct{ staged, want []string }{
		{
			[]string{
				"NULL, 1, 'a', 'n1', '010', false, CURRENT_TIMESTAMP, '[]'", "NULL, NULL, 'b', 'n2', '010', false, CURRENT_TIMESTAMP, '[]'",
				"'eu', NULL, 'c', 'n3', '010', false, CURRENT_TIMESTAMP, '[]'", "'eu', 1, 'd', 'n4', '010', false, CURRENT_TIMESTAMP, '[]'",
			},
			[]string{"NULL|1|a|n1", "NULL|NULL|b|n2", "eu|1|d|n4", "eu|NULL|c|n3"},
		},
		{
			[]string{
				"NULL, 1, 'a', 'n1', '010', false, CURRENT_TIMESTAMP, '[]'", "NULL, 1, 'a2', NULL, '020', false, CURRENT_TIMESTAMP, '[\"note\"]'",
				"NULL, NULL, 'b2', NULL, '020', false, CURRENT_TIMESTAMP, '[\"note\"]'", "'eu', NULL, NULL, NULL, '020', true, CURRENT_TIMESTAMP, '[]'",
			},
			[]string{"NULL|1|a2|n1", "NULL|NULL|b2|n2", "eu|1|d|n4"},
		},
		{
			[]string{"NULL, 1, NULL, NULL, '030', true, CURRENT_TIMESTAMP, '[]'", "NULL, NULL, 'b3', 'n5', '030', false, CURRENT_TIMESTAMP, '[]'"},
			[]string{"NULL|NULL|b3|n5", "eu|1|d|n4"},
		},
	} {
		require.NoError(t, dest.Exec(ctx, "DROP TABLE IF EXISTS "+stage))
		require.NoError(t, dest.Exec(ctx, "CREATE TABLE "+stage+" (region VARCHAR, id BIGINT, val VARCHAR, note VARCHAR, "+cdcMetaDDL+`, "_cdc_unchanged_cols" VARCHAR)`))
		require.NoError(t, dest.Exec(ctx, "INSERT INTO "+stage+" VALUES ("+strings.Join(batch.staged, "), (")+")"))
		for range 2 {
			require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
				TargetTable:   "cdc_null_keys.target",
				StagingTable:  stage,
				PrimaryKeys:   []string{"region", "id"},
				Columns:       append([]string{"region", "id", "val", "note"}, destination.CDCMetadataColumns()...),
				CDCHardDelete: true,
			}))
			require.Equal(t, batch.want, queryStrings(t, ctx, dest,
				"SELECT concat_ws('|', COALESCE(region, 'NULL'), COALESCE(CAST(id AS VARCHAR), 'NULL'), val, note) AS r FROM cdc_null_keys.target ORDER BY r"), "batch %d", i)
		}
	}
}

// TestTrinoMergeNullKeysIntoLargeTable covers the plan Trino uses when the target is much larger than the
// staged rows: it reads only the target rows that pass a filter built from the staged keys.
func TestTrinoMergeNullKeysIntoLargeTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino merge integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest, _ := connectIcebergForCDC(t, ctx, "large_null_keys")
	// Several threads collect the staged keys, as on a cluster with several nodes.
	db, err := sql.Open("trino", "http://test@"+SharedIcebergAddress(t, "large_null_keys")+"?catalog=iceberg&session_properties=join_partitioned_build_min_row_count%3A1")
	require.NoError(t, err)
	require.NoError(t, dest.db.Close())
	dest.db = db

	const existing = 1000
	for _, cdc := range []bool{false, true} {
		t.Run(fmt.Sprintf("cdc %t", cdc), func(t *testing.T) {
			target, stage := fmt.Sprintf("large_null_keys.target_%t", cdc), fmt.Sprintf("large_null_keys.stage_%t", cdc)
			columns, metaDDL := []string{"region", "id", "val"}, ""
			if cdc {
				columns, metaDDL = append(columns, destination.CDCMetadataColumns()...), ", "+cdcMetaDDL
			}
			meta := func(lsn int) string {
				if !cdc {
					return ""
				}
				return fmt.Sprintf(", '%03d', false, CURRENT_TIMESTAMP", lsn)
			}
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (region VARCHAR, id BIGINT, val VARCHAR%s)", target, metaDDL)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(
				"INSERT INTO %s SELECT region, id, 'old'%s FROM (SELECT IF(n %% 2 = 1, 'eu'), n FROM UNNEST(sequence(1, %d)) AS s(n) UNION ALL VALUES ('eu', NULL), (NULL, NULL)) AS r(region, id)",
				target, meta(0), existing,
			)))
			want := map[string]string{"eu|NULL": "old", "NULL|NULL": "old"}
			for n := 1; n <= existing; n++ {
				want[fmt.Sprintf("%s|%d", []string{"NULL", "eu"}[n%2], n)] = "old"
			}

			for i, keys := range [][]string{
				{"NULL|2", "NULL|500", "NULL|5000"},
				{"eu|NULL"},
				{"us|NULL", "NULL|NULL"},
				{"NULL|4", "eu|5", "NULL|6", "eu|7", "NULL|8", "NULL|10", "NULL|12", "NULL|14"},
			} {
				var staged []string
				for _, key := range keys {
					region, id, _ := strings.Cut(key, "|")
					if region != "NULL" {
						region = "'" + region + "'"
					}
					want[key] = fmt.Sprintf("batch %d", i)
					row := fmt.Sprintf("%s, %s, '%s'%s", region, id, want[key], meta(i+1))
					if cdc {
						row += ", '[]'"
					}
					staged = append(staged, row)
				}
				stageDDL := metaDDL
				if cdc {
					stageDDL += `, "_cdc_unchanged_cols" VARCHAR`
				}
				require.NoError(t, dest.Exec(ctx, "DROP TABLE IF EXISTS "+stage))
				require.NoError(t, dest.Exec(ctx, fmt.Sprintf("CREATE TABLE %s (region VARCHAR, id BIGINT, val VARCHAR%s)", stage, stageDDL)))
				require.NoError(t, dest.Exec(ctx, "INSERT INTO "+stage+" VALUES ("+strings.Join(staged, "), (")+")"))
				require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
					TargetTable: target, StagingTable: stage, PrimaryKeys: []string{"region", "id"}, Columns: columns,
				}))

				wantRows := make([]string, 0, len(want))
				for key, val := range want {
					wantRows = append(wantRows, key+"|"+val)
				}
				require.ElementsMatch(t, wantRows, queryStrings(t, ctx, dest,
					"SELECT concat_ws('|', COALESCE(region, 'NULL'), COALESCE(CAST(id AS VARCHAR), 'NULL'), val) FROM "+target), "batch %d", i)
			}
		})
	}
}

func TestTrinoCDCMergeKeepsNewerCopies(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping Trino integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest, _ := connectIcebergForCDC(t, ctx, "cdc_copies")

	// Older versions added a row with a NULL key again on every run, so its copies can have different LSNs.
	require.NoError(t, dest.Exec(ctx, "CREATE TABLE cdc_copies.target (id BIGINT, val VARCHAR, note VARCHAR, "+cdcMetaDDL+")"))
	require.NoError(t, dest.Exec(ctx, "INSERT INTO cdc_copies.target VALUES (NULL, 'v1', 'n1', '010', false, CURRENT_TIMESTAMP), (NULL, 'v3', 'n3', '030', false, CURRENT_TIMESTAMP)"))
	require.NoError(t, dest.Exec(ctx, "CREATE TABLE cdc_copies.stage (id BIGINT, val VARCHAR, note VARCHAR, "+cdcMetaDDL+`, "_cdc_unchanged_cols" VARCHAR)`))
	require.NoError(t, dest.Exec(ctx, "INSERT INTO cdc_copies.stage VALUES (NULL, 'v2', 'n2', '020', false, CURRENT_TIMESTAMP, '[]'), (NULL, 'v4', NULL, '040', false, CURRENT_TIMESTAMP, '[\"note\"]')"))
	require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
		TargetTable:  "cdc_copies.target",
		StagingTable: "cdc_copies.stage",
		PrimaryKeys:  []string{"id"},
		Columns:      append([]string{"id", "val", "note"}, destination.CDCMetadataColumns()...),
	}))
	require.Equal(t, []string{"v4|n2|040", "v4|n3|040"}, queryStrings(t, ctx, dest,
		`SELECT concat_ws('|', val, note, "_cdc_lsn") AS r FROM cdc_copies.target ORDER BY r`))
}

func queryStrings(t *testing.T, ctx context.Context, dest *TrinoDestination, query string) []string {
	t.Helper()
	rows, err := dest.db.QueryContext(ctx, query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}
