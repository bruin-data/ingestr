//go:build integration

package trino

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/bruin-data/ingestr/internal/testutil/quiettc"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/stretchr/testify/require"
)

func TestSCD2Iceberg(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, "trino://test@"+SharedIcebergAddress(t, "iceberg", "scd2")+"/iceberg/scd2"))
	defer func() { _ = dest.Close(context.Background()) }()
	require.NoError(t, dest.Exec(ctx, "CREATE SCHEMA iceberg.scd2"))

	for _, incremental := range []bool{false, true} {
		name := "snapshot"
		if incremental {
			name = "incremental"
		}
		t.Run(name, func(t *testing.T) {
			target, stage := name+"_target", name+"_stage"
			for _, table := range []string{target, stage} {
				require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`CREATE TABLE iceberg.scd2.%s (
tenant BIGINT, id BIGINT, value VARCHAR, _scd_valid_from TIMESTAMP(6),
_scd_valid_to TIMESTAMP(6), _scd_is_current BOOLEAN)`, table)))
			}
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`INSERT INTO iceberg.scd2.%s VALUES
(1, 1, 'old', TIMESTAMP '2026-01-01', NULL, true),
(1, 2, 'gone', TIMESTAMP '2026-01-01', NULL, true),
(1, 3, NULL, TIMESTAMP '2026-01-01', NULL, true),
(2, 1, 'keep', TIMESTAMP '2026-01-01', NULL, true)`, target)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`INSERT INTO iceberg.scd2.%s VALUES
(1, 1, 'new', TIMESTAMP '2026-02-03 04:05:06.123456', NULL, true),
(1, 3, 'set', TIMESTAMP '2026-02-03 04:05:06.123456', NULL, true),
(1, 4, 'fresh', TIMESTAMP '2026-02-03 04:05:06.123456', NULL, true),
(2, 1, 'keep', TIMESTAMP '2026-02-03 04:05:06.123456', NULL, true)`, stage)))
			opts := destination.SCD2Options{
				TargetTable: target, StagingTable: stage, Columns: []string{"tenant", "id", "value"},
				PrimaryKeys: []string{"tenant", "id"}, Timestamp: time.Date(2026, 2, 4, 4, 5, 6, 123456000, time.UTC),
			}
			if incremental {
				opts.IncrementalKey = "id"
			}
			require.NoError(t, dest.SCD2Table(ctx, opts))
			var snapshots int
			require.NoError(t, dest.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT count(*) FROM iceberg.scd2."%s$snapshots" WHERE operation <> 'append'`, target)).Scan(&snapshots))
			require.Equal(t, 1, snapshots, "versions must be closed and inserted in one commit")
			rows, err := dest.db.QueryContext(ctx, fmt.Sprintf(`SELECT tenant, id, coalesce(value, '<NULL>'),
_scd_is_current, coalesce(CAST(_scd_valid_to AS VARCHAR), '') FROM iceberg.scd2.%s
ORDER BY tenant, id, _scd_is_current`, target))
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			var got []string
			for rows.Next() {
				var tenant, id int64
				var current bool
				var value, validTo string
				require.NoError(t, rows.Scan(&tenant, &id, &value, &current, &validTo))
				got = append(got, fmt.Sprintf("%d/%d %s %t %s", tenant, id, value, current, validTo))
			}
			require.NoError(t, rows.Err())
			missing := "1/2 gone false 2026-02-04 04:05:06.123456"
			if incremental {
				missing = "1/2 gone true "
			}
			require.Equal(t, []string{
				"1/1 old false 2026-02-03 04:05:06.123456", "1/1 new true ", missing,
				"1/3 <NULL> false 2026-02-03 04:05:06.123456", "1/3 set true ",
				"1/4 fresh true ", "2/1 keep true ",
			}, got)
		})
	}
}

// If all changed keys have a NULL in one column, Trino 483 drops the NULLs of the other side of a join with
// IS NOT DISTINCT FROM. It does so only if the target has many more rows.
func TestSCD2ChangesOnlyNullKeys(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, "trino://test@"+SharedIcebergAddress(t, "iceberg", "scd2null")+"/iceberg/scd2null"))
	defer func() { _ = dest.Close(context.Background()) }()
	require.NoError(t, dest.Exec(ctx, "CREATE SCHEMA iceberg.scd2null"))

	const rows = `SELECT CAST(tenant AS VARCHAR) AS tenant, id, CAST(value AS VARCHAR) AS value, TIMESTAMP '%s UTC' AS _scd_valid_from,
CAST(NULL AS TIMESTAMP(6) WITH TIME ZONE) AS _scd_valid_to, true AS _scd_is_current FROM (%s) AS r(tenant, id, value)`
	const others = " UNION ALL SELECT 'a', id, 'same' FROM UNNEST(sequence(1, 3000)) AS u(id)"
	for _, incrementalKey := range []string{"", "value"} {
		staged := "VALUES (NULL, BIGINT '1', 'new'), (NULL, 1, 'new too'), (NULL, 2, 'new')"
		if incrementalKey == "" {
			staged += others
		}
		require.NoError(t, dest.Exec(ctx, "CREATE OR REPLACE TABLE iceberg.scd2null.target AS "+
			fmt.Sprintf(rows, "2026-01-01 00:00:00.000000", "VALUES (NULL, BIGINT '1', 'old'), (NULL, 2, 'old')"+others)))
		require.NoError(t, dest.Exec(ctx, "CREATE OR REPLACE TABLE iceberg.scd2null.stage AS "+fmt.Sprintf(rows, "2026-02-01 00:00:00.000000", staged)))
		require.NoError(t, dest.SCD2Table(ctx, destination.SCD2Options{
			TargetTable: "target", StagingTable: "stage", Columns: []string{"tenant", "id", "value"}, PrimaryKeys: []string{"tenant", "id"},
			IncrementalKey: incrementalKey, Timestamp: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		}))
		var versions, others string
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT array_join(array_agg(format('%s %s %s', id, value, _scd_is_current) ORDER BY id, value) FILTER (WHERE tenant IS NULL), ', '),
format('%s of %s', count_if(tenant = 'a' AND _scd_is_current), count(tenant)) FROM iceberg.scd2null.target`).Scan(&versions, &others))
		require.Equal(t, "1 new true, 1 new too true, 1 old false, 2 new true, 2 old false", versions, "incremental key %q", incrementalKey)
		require.Equal(t, "3000 of 3000", others)
	}
}

type scd2Version struct {
	key, data []int // positions in the literals of each column
	from, to  int   // the load that started and closed the version, -1 if it is current
}

// TestSCD2RandomChanges compares the history with a model of the rules after every load. The keys include
// NULL and NaN, and a batch can hold several rows for one key.
func TestSCD2RandomChanges(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, "trino://test@"+SharedIcebergAddress(t, "iceberg", "scd2random")+"/iceberg/scd2random"))
	defer func() { _ = dest.Close(context.Background()) }()
	require.NoError(t, dest.Exec(ctx, "CREATE SCHEMA iceberg.scd2random"))

	type column struct {
		name, dataType string
		literals       []string
	}
	// The data columns have the names that the statement uses itself. A new run ID alone makes no new version.
	keys := []column{
		{"t", "VARCHAR", []string{"NULL", "''", "'a'"}},
		{"s", "DOUBLE", []string{"NULL", "nan()", "0", "1", "2", "3"}},
	}
	data := []column{
		{"data", "DOUBLE", []string{"NULL", "nan()", "1.5", "infinity()"}},
		{"k1", "VARCHAR", []string{"NULL", "''", "'a'", "'a '"}},
		{"staged", "ARRAY(DOUBLE)", []string{"NULL", "ARRAY[]", "ARRAY[NULL]", "ARRAY[nan()]", "ARRAY[1, NULL]"}},
		{"differs", "ROW(x INTEGER, y VARCHAR)", []string{"NULL", "ROW(NULL, NULL)", "ROW(1, NULL)", "ROW(1, 'a')"}},
		{"started_at", "VARIANT", []string{"NULL", `CAST(JSON '{"a":1}' AS VARIANT)`, `CAST(JSON '{"a":null}' AS VARIANT)`, `CAST(JSON '[]' AS VARIANT)`}},
		{"rn", "DECIMAL(38, 10)", []string{"NULL", "1", "DECIMAL '1.0000000001'"}},
		{"load", "TIMESTAMP(6)", []string{"NULL", "TIMESTAMP '2024-01-01'", "TIMESTAMP '2024-01-01 00:00:00.000001'"}},
		{"ambiguous", "VARBINARY", []string{"NULL", "X''", "X'00'"}},
		{"current", "UUID", []string{"NULL", "UUID '00000000-0000-0000-0000-000000000000'"}},
	}
	columns := slices.Concat(keys, data)
	var names, definitions []string
	for _, col := range columns {
		names = append(names, col.name)
		definitions = append(definitions, quoteIdentifier(col.name)+" "+col.dataType)
	}
	create := func(table string) {
		require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`CREATE OR REPLACE TABLE iceberg.scd2random.%s (%s, _ingestr_run_id VARCHAR, _scd_valid_from TIMESTAMP(6) WITH TIME ZONE,
_scd_valid_to TIMESTAMP(6) WITH TIME ZONE, _scd_is_current BOOLEAN) WITH (format_version = 3)`, table, strings.Join(definitions, ", "))))
	}
	loadTime := func(load int) time.Time { return time.Date(2026, 1, 1+load, 3, 4, 5, 678901000, time.UTC) }
	fill := func(table string, versions []scd2Version) {
		create(table)
		if len(versions) == 0 {
			return
		}
		var rows []string
		for _, v := range versions {
			var values []string
			for i, literal := range slices.Concat(v.key, v.data) {
				values = append(values, fmt.Sprintf("CAST(%s AS %s)", columns[i].literals[literal], columns[i].dataType))
			}
			to := "NULL"
			if v.to >= 0 {
				to = fmt.Sprintf("TIMESTAMP '%s UTC'", loadTime(v.to).Format("2006-01-02 15:04:05.000000"))
			}
			rows = append(rows, fmt.Sprintf("(%s, 'load %d', TIMESTAMP '%s UTC', %s, %t)", strings.Join(values, ", "), v.from, loadTime(v.from).Format("2006-01-02 15:04:05.000000"), to, v.to < 0))
		}
		require.NoError(t, dest.Exec(ctx, "INSERT INTO iceberg.scd2random."+table+" VALUES "+strings.Join(rows, ", ")))
	}

	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))
	pick := func(columns []column) []int {
		literals := make([]int, len(columns))
		for i, col := range columns {
			literals[i] = random.IntN(len(col.literals))
		}
		return literals
	}
	create("target")
	var history, source []scd2Version
	for load := range 5 {
		incremental := load == 2
		source = slices.DeleteFunc(source, func(scd2Version) bool { return random.IntN(5) == 0 })
		for i := range source {
			if random.IntN(3) == 0 {
				source[i].data = slices.Clone(source[i].data)
				col := random.IntN(len(data))
				source[i].data[col] = random.IntN(len(data[col].literals))
			}
		}
		for range 6 {
			source = append(source, scd2Version{key: pick(keys), data: pick(data)})
		}
		if load == 3 {
			source = nil
		}
		staged := slices.Clone(source)
		for i := range staged {
			staged[i].from, staged[i].to = load, -1
		}

		matching := func(versions []scd2Version, key []int) []scd2Version {
			return slices.DeleteFunc(slices.Clone(versions), func(v scd2Version) bool { return v.to >= 0 || !slices.Equal(v.key, key) })
		}
		for i, v := range history {
			rows := matching(staged, v.key)
			changed := slices.ContainsFunc(rows, func(row scd2Version) bool { return !slices.Equal(row.data, v.data) })
			if v.to < 0 && (changed || len(rows) == 0 && !incremental) {
				history[i].to = load
			}
		}
		history = append(history, slices.DeleteFunc(slices.Clone(staged), func(row scd2Version) bool { return len(matching(history, row.key)) > 0 })...)

		fill("stage", staged)
		opts := destination.SCD2Options{
			TargetTable: "target", StagingTable: "stage", Columns: append(slices.Clone(names), "_ingestr_run_id"), PrimaryKeys: []string{"t", "s"}, Timestamp: loadTime(load),
		}
		if incremental {
			opts.IncrementalKey = "rn"
		}
		require.NoError(t, dest.SCD2Table(ctx, opts), "load %d", load)

		fill("expected", history)
		var wrong int
		var example *string
		group := strings.Join(quoteColumns(names), ", ") + ", _ingestr_run_id, _scd_valid_from, _scd_valid_to, _scd_is_current"
		require.NoError(t, dest.db.QueryRowContext(ctx, fmt.Sprintf(`
SELECT count(*), max(format('%%s more rows than expected for t=%%s s=%%s from %%s to %%s', n, t, s, _scd_valid_from, _scd_valid_to))
FROM (SELECT t, s, _scd_valid_from, _scd_valid_to, sum(n) AS n FROM (
  SELECT *, 1 AS n FROM iceberg.scd2random.target UNION ALL SELECT *, -1 FROM iceberg.scd2random.expected
) GROUP BY %s HAVING sum(n) <> 0)`, group)).Scan(&wrong, &example))
		if wrong > 0 {
			require.Failf(t, "wrong history", "load %d: %d versions differ: %s", load, wrong, *example)
		}
	}
}
