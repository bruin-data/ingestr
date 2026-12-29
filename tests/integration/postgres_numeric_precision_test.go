//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func duckDBTextRows(t *testing.T, path, query string) []string {
	t.Helper()
	db, err := sql.Open("adbc_generic", "driver=duckdb;path="+path)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	rows, err := db.Query(query)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var value sql.NullString
		require.NoError(t, rows.Scan(&value))
		if !value.Valid {
			value.String = "NULL"
		}
		got = append(got, value.String)
	}
	require.NoError(t, rows.Err())
	return got
}

func TestPostgresNumericPrecision(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	ctx := context.Background()
	container, sourceURI := setupPostgresCDCContainer(t, ctx)
	t.Cleanup(func() { _ = container.Terminate(ctx) })
	pool, err := pgxpool.New(ctx, sourceURI)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := pool.Exec(ctx, statement)
		require.NoError(t, err)
	}
	exec(t, `ALTER USER testuser REPLICATION;
		CREATE TABLE exact (id int PRIMARY KEY, v numeric, a numeric[]);
		INSERT INTO exact VALUES
			(1, 0.1234567890123, '{0.1234567890123,1.5}'),
			(2, -0.1234567899999, '{-0.0000000005,NULL}'),
			(3, 1.500000000000, '{}'),
			(4, 12345678901234567890123456789, NULL);
		CREATE TABLE declared (id int PRIMARY KEY, v numeric(20,12), n numeric(5,-2), z numeric(3,5), a numeric(20,12)[]);
		INSERT INTO declared VALUES (1, 12345678.123456789012, 12345, 0.00123, '{1.123456789012}');
		CREATE TABLE unstorable (kind text PRIMARY KEY, v numeric);
		INSERT INTO unstorable VALUES ('nan', 'NaN'), ('digits', 123456789012345678901234567890);`)
	major := 0
	require.NoError(t, pool.QueryRow(ctx, `SELECT current_setting('server_version_num')::int / 10000`).Scan(&major))
	infinities := major >= 14
	if infinities {
		exec(t, `INSERT INTO unstorable VALUES ('inf', 'Infinity'), ('neginf', '-Infinity')`)
	}

	load := func(t *testing.T, path, table, columns string, change func(*config.IngestConfig)) error {
		t.Helper()
		cfg := &config.IngestConfig{
			SourceURI: sourceURI, SourceTable: table, Columns: columns,
			DestURI: "duckdb:///" + path, DestTable: "main.out",
			IncrementalStrategy: config.StrategyReplace,
		}
		if change != nil {
			change(cfg)
		}
		runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		return pipeline.New(cfg).Run(runCtx)
	}

	rounded := []string{"0.123456789", "-0.123456790", "1.500000000", "12345678901234567890123456789.000000000"}
	exact := []string{"0.1234567890123", "-0.1234567899999", "1.500000000000", "12345678901234567890123456789"}
	for name, table := range map[string]string{"table": "public.exact", "query": "query:SELECT * FROM exact"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "out.duckdb")
			for range 2 {
				require.NoError(t, load(t, path, table, "", nil))
				assert.Equal(t, rounded, duckDBTextRows(t, path, `SELECT v::VARCHAR FROM out ORDER BY id`))
				assert.Equal(t, []string{"[0.123456789, 1.500000000]", "[-0.000000001, NULL]", "[]", "NULL"}, duckDBTextRows(t, path, `SELECT a::VARCHAR FROM out ORDER BY id`))
				assert.Equal(t, []string{"DECIMAL(38,9)"}, duckDBTextRows(t, path, `SELECT DISTINCT typeof(v) FROM out`))
			}

			require.NoError(t, load(t, path, table, "v:string,a:string", nil))
			assert.Equal(t, exact, duckDBTextRows(t, path, `SELECT v FROM out ORDER BY id`))
			assert.Contains(t, duckDBTextRows(t, path, `SELECT a::VARCHAR FROM out WHERE id = 1`)[0], "0.1234567890123")

			err := load(t, path, table, "v:decimal(38,18)", nil)
			require.ErrorContains(t, err, "29 digits before the decimal point exceeds DECIMAL(38,18)")
		})
	}

	t.Run("wider decimal keeps decimals", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "out.duckdb")
		require.NoError(t, load(t, path, "query:SELECT id, v FROM exact WHERE id < 3", "v:decimal(38,18)", nil))
		assert.Equal(t, []string{"0.123456789012300000", "-0.123456789999900000"}, duckDBTextRows(t, path, `SELECT v::VARCHAR FROM out ORDER BY id`))
	})

	t.Run("decimal(38,18) override", func(t *testing.T) {
		const wide = "v:decimal(38,18),a:decimal(38,18)"
		exec(t, `CREATE TABLE precise (id int PRIMARY KEY, v numeric, a numeric[]);
			INSERT INTO precise VALUES (1, 0.1234567890123, '{0.1234567890123,NULL}'), (2, 1.123456789012345678, '{1.123456789012345678}');
			CREATE TABLE precise_more (id int PRIMARY KEY, v numeric, a numeric[]);
			INSERT INTO precise_more VALUES (1, 0.12345678901234567890, '{0.12345678901234567890}');
			CREATE TABLE precise_nan (id int PRIMARY KEY, v numeric, a numeric[]);
			INSERT INTO precise_nan VALUES (1, 1, '{NaN}');
			CREATE TABLE precise_nan_scalar (id int PRIMARY KEY, v numeric);
			INSERT INTO precise_nan_scalar VALUES (1, 'NaN');
			CREATE PUBLICATION precise_pub FOR TABLE precise;`)
		const values = `SELECT concat_ws(' ', v::VARCHAR, typeof(v), a::VARCHAR, typeof(a)) FROM out ORDER BY id`
		exact := []string{
			"0.123456789012300000 DECIMAL(38,18) [0.123456789012300000, NULL] DECIMAL(38,18)[]",
			"1.123456789012345678 DECIMAL(38,18) [1.123456789012345678] DECIMAL(38,18)[]",
		}
		pgRows := func(table string) []string {
			rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT concat_ws(' ', v, a, (SELECT string_agg(format_type(atttypid, atttypmod), ' ' ORDER BY attname DESC) FROM pg_attribute WHERE attrelid = '%[1]s'::regclass AND attname IN ('v', 'a'))) FROM %[1]s ORDER BY id`, table))
			require.NoError(t, err)
			got, err := pgx.CollectRows(rows, pgx.RowTo[string])
			require.NoError(t, err)
			return got
		}
		toPostgres := func(table string, strategy config.IncrementalStrategy) func(*config.IngestConfig) {
			return func(cfg *config.IngestConfig) {
				cfg.DestURI, cfg.DestTable = sourceURI, table
				cfg.IncrementalStrategy, cfg.PrimaryKeys = strategy, []string{"id"}
			}
		}

		for name, prefix := range map[string]string{"table": "public.", "query": "query:SELECT * FROM "} {
			path := filepath.Join(t.TempDir(), "out.duckdb")
			require.NoError(t, load(t, path, prefix+"precise", wide, nil))
			assert.Equal(t, exact, duckDBTextRows(t, path, values), name)

			require.NoError(t, load(t, path, prefix+"precise", wide, toPostgres("public.wide_"+name, config.StrategyReplace)))
			assert.Equal(t, []string{
				"0.123456789012300000 {0.123456789012300000,NULL} numeric(38,18) numeric(38,18)[]",
				"1.123456789012345678 {1.123456789012345678} numeric(38,18) numeric(38,18)[]",
			}, pgRows("public.wide_"+name))

			require.NoError(t, load(t, path, prefix+"precise_more", wide, nil))
			assert.Equal(t, []string{"0.123456789012345679 DECIMAL(38,18) [0.123456789012345679] DECIMAL(38,18)[]"}, duckDBTextRows(t, path, values))
			require.ErrorContains(t, load(t, path, prefix+"precise_nan", wide, nil), `column "a": NaN cannot be stored as DECIMAL(38,18)`)
			require.ErrorContains(t, load(t, path, prefix+"precise_nan_scalar", "v:decimal(38,18)", nil), `column "v": NaN cannot be stored as DECIMAL(38,18)`)
		}

		for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge} {
			old := "query:SELECT 0 AS id, 1.5::numeric AS v, '{1.5}'::numeric[] AS a"
			path := filepath.Join(t.TempDir(), "old.duckdb")
			require.NoError(t, load(t, path, old, "", nil))
			require.NoError(t, load(t, path, "public.precise", wide, func(cfg *config.IngestConfig) {
				cfg.IncrementalStrategy, cfg.PrimaryKeys = strategy, []string{"id"}
			}))
			assert.Equal(t, []string{
				"1.500000000 DECIMAL(38,9) [1.500000000] DECIMAL(38,9)[]",
				"0.123456789 DECIMAL(38,9) [0.123456789, NULL] DECIMAL(38,9)[]",
				"1.123456789 DECIMAL(38,9) [1.123456789] DECIMAL(38,9)[]",
			}, duckDBTextRows(t, path, values), "DuckDB cannot widen the column")

			table := "public.old_" + string(strategy)
			require.NoError(t, load(t, path, old, "", toPostgres(table, config.StrategyReplace)))
			require.NoError(t, load(t, path, "public.precise", wide, toPostgres(table, strategy)))
			assert.Equal(t, []string{
				"1.500000000000000000 {1.500000000000000000} numeric(47,18) numeric(47,18)[]",
				"0.123456789012300000 {0.123456789012300000,NULL} numeric(47,18) numeric(47,18)[]",
				"1.123456789012345678 {1.123456789012345678} numeric(47,18) numeric(47,18)[]",
			}, pgRows(table), "Postgres widens the column")
		}

		for _, option := range []string{"", "&binary=true"} {
			exec(t, `DELETE FROM precise WHERE id > 2`)
			path := filepath.Join(t.TempDir(), "cdc.duckdb")
			run := func() error {
				return load(t, path, "public.precise", wide, func(cfg *config.IngestConfig) {
					cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=precise_pub" + option
					cfg.IncrementalStrategy = config.StrategyMerge
				})
			}
			require.NoError(t, run())
			assert.Equal(t, exact, duckDBTextRows(t, path, values), "snapshot")
			exec(t, `INSERT INTO precise VALUES (3, 1.123456789012345678, '{1.123456789012345678}')`)
			require.NoError(t, run())
			assert.Equal(t, append(exact[:2:2], exact[1]), duckDBTextRows(t, path, values), "changes")
			exec(t, `INSERT INTO precise VALUES (4, 12345678901234567890123456789, NULL)`)
			require.ErrorContains(t, run(), "29 digits before the decimal point exceeds DECIMAL(38,18)")
			exec(t, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE NOT active`)
		}
	})

	t.Run("decimal override of a declaration too wide for decimals", func(t *testing.T) {
		exec(t, `CREATE TABLE very_wide (id int PRIMARY KEY, v numeric(100,2), a numeric(100,2)[]);
			INSERT INTO very_wide VALUES (1, 1.23, '{1.23,NULL}');
			CREATE PUBLICATION very_wide_pub FOR TABLE very_wide;`)
		const wide = "v:decimal(38,18),a:decimal(38,18)"
		const values = `SELECT concat_ws(' ', v::VARCHAR, typeof(v), a::VARCHAR, typeof(a)) FROM out ORDER BY id`
		want := "1.230000000000000000 DECIMAL(38,18) [1.230000000000000000, NULL] DECIMAL(38,18)[]"
		for _, table := range []string{"public.very_wide", "query:SELECT * FROM very_wide"} {
			path := filepath.Join(t.TempDir(), "out.duckdb")
			require.NoError(t, load(t, path, table, wide, nil), table)
			assert.Equal(t, []string{want}, duckDBTextRows(t, path, values), table)
			require.NoError(t, load(t, path, table, "v:decimal,a:decimal", nil), table)
			assert.Equal(t, []string{"1.230000000 DECIMAL(38,9) [1.230000000, NULL] DECIMAL(38,9)[]"}, duckDBTextRows(t, path, values), table)
		}

		t.Cleanup(func() {
			exec(t, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE NOT active`)
		})
		path := filepath.Join(t.TempDir(), "cdc.duckdb")
		run := func() error {
			return load(t, path, "public.very_wide", wide, func(cfg *config.IngestConfig) {
				cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=very_wide_pub"
				cfg.IncrementalStrategy = config.StrategyMerge
			})
		}
		require.NoError(t, run())
		exec(t, `INSERT INTO very_wide VALUES (2, 1.23, '{1.23,NULL}')`)
		require.NoError(t, run())
		assert.Equal(t, []string{want, want}, duckDBTextRows(t, path, values), "cdc")
	})

	t.Run("unstorable values fail", func(t *testing.T) {
		kinds := map[string]string{"nan": "NaN", "digits": "30 digits"}
		if infinities {
			kinds["inf"], kinds["neginf"] = "Infinity", "-Infinity"
		}
		for kind, want := range kinds {
			path := filepath.Join(t.TempDir(), kind+".duckdb")
			query := fmt.Sprintf("query:SELECT * FROM unstorable WHERE kind = '%s'", kind)
			err := load(t, path, query, "", nil)
			require.ErrorContains(t, err, want)
			require.ErrorContains(t, err, `column "v"`)
			require.ErrorContains(t, err, `--columns "v:string"`)
			require.NoError(t, load(t, path, query, "v:string", nil))
		}
		require.ErrorContains(t, load(t, filepath.Join(t.TempDir(), "t.duckdb"), "public.unstorable", "", nil), `column "v"`)
	})

	t.Run("query uses declared precision", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "out.duckdb")
		require.NoError(t, load(t, path, "query:SELECT *, v / 3 AS computed FROM declared", "", nil))
		assert.Equal(t, []string{"12345678.123456789012|12300|0.00123|[1.123456789012]|4115226.041152263"},
			duckDBTextRows(t, path, `SELECT concat_ws('|', v, n, z::DECIMAL(6,5), a::VARCHAR, computed) FROM out`))
		assert.Equal(t, []string{"DECIMAL(20,12) DECIMAL(7,0) DECIMAL(5,5) DECIMAL(20,12)[] DECIMAL(38,9)"},
			duckDBTextRows(t, path, `SELECT concat_ws(' ', typeof(v), typeof(n), typeof(z), typeof(a), typeof(computed)) FROM out`))
	})

	t.Run("precision above the destination maximum", func(t *testing.T) {
		exec(t, `CREATE TABLE wide (id int PRIMARY KEY, v numeric(40,2)); INSERT INTO wide VALUES (1, 1.23)`)
		for _, table := range []string{"public.wide", "query:SELECT * FROM wide"} {
			path := filepath.Join(t.TempDir(), "out.duckdb")
			err := load(t, path, table, "", nil)
			t.Logf("%s: %v", table, err)
			require.Error(t, err)
			require.NoError(t, load(t, path, table, "v:decimal(38,2)", nil))
			assert.Equal(t, []string{"1.23 DECIMAL(38,2)"}, duckDBTextRows(t, path, `SELECT v || ' ' || typeof(v) FROM out`))
		}
	})

	t.Run("append and merge into a DECIMAL(38,9) table round", func(t *testing.T) {
		for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge} {
			path := filepath.Join(t.TempDir(), string(strategy)+".duckdb")
			require.NoError(t, load(t, path, "query:SELECT 0 AS id, 1.5::numeric AS v", "", nil))
			require.NoError(t, load(t, path, "query:SELECT 1 AS id, (-1.1234567895)::numeric(20,12) AS v", "", func(cfg *config.IngestConfig) {
				cfg.IncrementalStrategy = strategy
				cfg.PrimaryKeys = []string{"id"}
			}))
			assert.Equal(t, []string{"1.500000000", "-1.123456790"}, duckDBTextRows(t, path, `SELECT v::VARCHAR FROM out ORDER BY id`))
		}
	})

	t.Run("NaN in declared columns fails", func(t *testing.T) {
		exec(t, `CREATE TABLE declared_nan (id numeric(10,0) PRIMARY KEY, v numeric(10,2), a numeric(20,12)[]);
			INSERT INTO declared_nan VALUES (1, 19.90, '{1.5}'), (2, 'NaN', '{1.5}'), (3, 7, '{1.5,NaN}')`)
		if infinities {
			_, err := pool.Exec(ctx, `INSERT INTO declared_nan VALUES (4, 'Infinity', NULL)`)
			require.ErrorContains(t, err, "numeric field overflow", "a declared numeric never holds an infinity")
		}
		for name, table := range map[string]string{"table": "public.declared_nan", "query": "query:SELECT * FROM declared_nan"} {
			path := filepath.Join(t.TempDir(), "out.duckdb")
			require.ErrorContains(t, load(t, path, table, "a:string", nil), `column "v": NaN cannot be stored as DECIMAL(10,2); load the column as text with --columns "v:string"`)
			require.ErrorContains(t, load(t, path, table, "v:string", nil), `column "a": NaN cannot be stored as DECIMAL(20,12); load the column as text with --columns "a:string"`)
			require.NoError(t, load(t, path, table, "v:string,a:string", nil), name)
			assert.Equal(t, "NaN", duckDBTextRows(t, path, `SELECT v FROM out WHERE id = 2`)[0])
			assert.Contains(t, duckDBTextRows(t, path, `SELECT a::VARCHAR FROM out WHERE id = 3`)[0], "NaN")
			require.NoError(t, load(t, path, table, "v:double,a:string", nil), name)
			assert.Equal(t, []string{"true"}, duckDBTextRows(t, path, `SELECT isnan(v)::VARCHAR FROM out WHERE id = 2`))
		}

		path := filepath.Join(t.TempDir(), "no-inference.duckdb")
		require.NoError(t, load(t, path, "public.declared_nan", "v:string,a:string", func(cfg *config.IngestConfig) { cfg.NoInference = true }))
		assert.Equal(t, []string{"19.9", "NaN", "7"}, duckDBTextRows(t, path, `SELECT v FROM out ORDER BY id`))

		path = filepath.Join(t.TempDir(), "partitioned.duckdb")
		require.NoError(t, load(t, path, "public.declared_nan", "id:string,v:string,a:string", func(cfg *config.IngestConfig) {
			cfg.ExtractPartitionBy = "id"
			cfg.ExtractPartitionNumericInterval = 2
		}))
		assert.Equal(t, []string{"1 19.9", "2 NaN", "3 7"}, duckDBTextRows(t, path, `SELECT id || ' ' || v FROM out ORDER BY id`))
	})

	freeSlots := func(t *testing.T) {
		t.Cleanup(func() {
			exec(t, `SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE NOT active`)
		})
	}

	t.Run("cdc multiple tables", func(t *testing.T) {
		freeSlots(t)
		exec(t, `CREATE TABLE multi_a (id int PRIMARY KEY, v numeric(10,2)); INSERT INTO multi_a VALUES (1, 1.5);
			CREATE TABLE multi_b (id int PRIMARY KEY, v numeric(10,2)); INSERT INTO multi_b VALUES (1, 2.5);
			CREATE PUBLICATION multi_pub FOR TABLE multi_a, multi_b;`)
		path := filepath.Join(t.TempDir(), "multi.duckdb")
		run := func(columns string) error {
			return load(t, path, "", columns, func(cfg *config.IngestConfig) {
				cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=multi_pub&dest_schema=main"
				cfg.SourceTables = []string{"public.multi_a", "public.multi_b"}
				cfg.DestTable = ""
				cfg.IncrementalStrategy = config.StrategyMerge
			})
		}
		require.NoError(t, run(""))
		exec(t, `INSERT INTO multi_b VALUES (2, 'NaN')`)
		exec(t, `INSERT INTO multi_b VALUES (3, 3.5)`)
		require.ErrorContains(t, run(""), `column "v": NaN cannot be stored as DECIMAL(10,2)`)
		require.NoError(t, run("v:string"))
		tables := duckDBTextRows(t, path, `SELECT table_name FROM information_schema.tables WHERE table_name LIKE '%multi_b' AND table_schema = 'main'`)
		require.Len(t, tables, 1)
		rows := duckDBTextRows(t, path, `SELECT v FROM main."`+tables[0]+`" ORDER BY id`)
		assert.Equal(t, "NaN", rows[1])
		assert.Len(t, rows, 3)
	})

	t.Run("cdc multiple tables warn before rounding arrays", func(t *testing.T) {
		freeSlots(t)
		exec(t, `CREATE TABLE multi_list (id int PRIMARY KEY, a numeric[]); INSERT INTO multi_list VALUES (1, '{1.5}');
			CREATE PUBLICATION multi_list_pub FOR TABLE multi_list;`)
		path := filepath.Join(t.TempDir(), "multi.duckdb")
		run := func(columns string) error {
			return load(t, path, "", columns, func(cfg *config.IngestConfig) {
				cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=multi_list_pub&dest_schema=main"
				cfg.SourceTables = []string{"public.multi_list"}
				cfg.DestTable = ""
				cfg.IncrementalStrategy = config.StrategyMerge
			})
		}
		require.NoError(t, run(""))
		exec(t, `INSERT INTO multi_list VALUES (2, '{0.1234567890123}')`)
		require.NoError(t, run("a:decimal(38,18)"))
		tables := duckDBTextRows(t, path, `SELECT table_name FROM information_schema.tables WHERE table_name LIKE '%multi_list' AND table_schema = 'main'`)
		require.Len(t, tables, 1)
		assert.Equal(t, []string{"[1.500000000] DECIMAL(38,9)[]", "[0.123456789] DECIMAL(38,9)[]"},
			duckDBTextRows(t, path, `SELECT a::VARCHAR || ' ' || typeof(a) FROM main."`+tables[0]+`" ORDER BY id`))
	})

	t.Run("cdc multiple tables create the overridden decimal", func(t *testing.T) {
		exec(t, `CREATE TABLE multi_typed (id int PRIMARY KEY, v numeric(20,12), u numeric); INSERT INTO multi_typed VALUES (1, 1.123456789012, 1.123456789012345678);
			CREATE PUBLICATION multi_typed_pub FOR TABLE multi_typed;`)
		for columns, want := range map[string]string{
			"v:decimal(38,18),u:decimal(38,18)": "1.123456789012000000 DECIMAL(38,18) 1.123456789012345678 DECIMAL(38,18)",
			"v:decimal(12,4),u:decimal(12,4)":   "1.1235 DECIMAL(12,4) 1.1235 DECIMAL(12,4)",
		} {
			path := filepath.Join(t.TempDir(), "multi.duckdb")
			run := func() error {
				return load(t, path, "", columns, func(cfg *config.IngestConfig) {
					cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=multi_typed_pub&dest_schema=main"
					cfg.SourceTables = []string{"public.multi_typed"}
					cfg.DestTable = ""
					cfg.IncrementalStrategy = config.StrategyMerge
				})
			}
			require.NoError(t, run())
			exec(t, `INSERT INTO multi_typed VALUES (2, 1.123456789012, 1.123456789012345678)`)
			require.NoError(t, run())
			tables := duckDBTextRows(t, path, `SELECT table_name FROM information_schema.tables WHERE table_name LIKE '%multi_typed' AND table_schema = 'main'`)
			require.Len(t, tables, 1)
			assert.Equal(t, []string{want, want}, duckDBTextRows(t, path, `SELECT concat_ws(' ', v::VARCHAR, typeof(v), u::VARCHAR, typeof(u)) FROM main."`+tables[0]+`" ORDER BY id`))
			exec(t, `DELETE FROM multi_typed WHERE id = 2; SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE NOT active`)
		}
	})

	t.Run("cdc multiple tables keep keys distinct", func(t *testing.T) {
		freeSlots(t)
		exec(t, `CREATE TABLE multi_key (id numeric(10,2) PRIMARY KEY, v int); INSERT INTO multi_key VALUES (1.21, 1), (1.22, 2);
			CREATE PUBLICATION multi_key_pub FOR TABLE multi_key;`)
		path := filepath.Join(t.TempDir(), "multi.duckdb")
		require.NoError(t, load(t, path, "", "id:decimal(10,1)", func(cfg *config.IngestConfig) {
			cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=multi_key_pub&dest_schema=main"
			cfg.SourceTables = []string{"public.multi_key"}
			cfg.DestTable = ""
			cfg.IncrementalStrategy = config.StrategyMerge
		}))
		tables := duckDBTextRows(t, path, `SELECT table_name FROM information_schema.tables WHERE table_name LIKE '%multi_key' AND table_schema = 'main'`)
		require.Len(t, tables, 1)
		assert.Equal(t, []string{"1.21 1", "1.22 2"}, duckDBTextRows(t, path, `SELECT id::VARCHAR || ' ' || v FROM main."`+tables[0]+`" ORDER BY id`))
	})

	t.Run("append and merge into an unbounded Postgres column", func(t *testing.T) {
		exec(t, `CREATE TABLE unbounded_src (id int PRIMARY KEY, v numeric(100,2), a numeric(100,2)[], b numeric[], c numeric(20,12)[]);
			INSERT INTO unbounded_src VALUES (1, 1.23, '{1.23,NULL}', '{1.23}', '{1.23}')`)
		for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge} {
			for _, columns := range []string{"", "v:decimal(38,18),a:decimal(38,18),b:decimal(38,18),c:decimal(38,18)"} {
				for _, table := range []string{"public.unbounded_src", "query:SELECT * FROM unbounded_src"} {
					if columns == "" {
						table = strings.Replace(table, "unbounded_src", "unbounded_small", 1)
					}
					exec(t, `DROP TABLE IF EXISTS unbounded_dst, unbounded_small;
						CREATE TABLE unbounded_small AS SELECT id, v::numeric, a::numeric[], b, c FROM unbounded_src;
						CREATE TABLE unbounded_dst (id int PRIMARY KEY, v numeric, a numeric[], b numeric[], c numeric[])`)
					require.NoError(t, load(t, "", table, columns, func(cfg *config.IngestConfig) {
						cfg.DestURI, cfg.DestTable = sourceURI, "public.unbounded_dst"
						cfg.IncrementalStrategy, cfg.PrimaryKeys = strategy, []string{"id"}
					}))
					var same bool
					var got string
					require.NoError(t, pool.QueryRow(ctx, `SELECT d.v = s.v AND d.a = s.a AND d.b = s.b AND d.c = s.c, d::text FROM unbounded_dst d JOIN unbounded_src s USING (id)`).Scan(&same, &got))
					assert.True(t, same, "%s %s %q: %s", strategy, table, columns, got)
				}
			}
		}

		freeSlots(t)
		exec(t, `CREATE PUBLICATION unbounded_pub FOR TABLE unbounded_src; CREATE SCHEMA unbounded_cdc`)
		run := func() error {
			return load(t, "", "", "v:decimal(38,18),a:decimal(38,18),b:decimal(38,18)", func(cfg *config.IngestConfig) {
				cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=unbounded_pub&dest_schema=unbounded_cdc"
				cfg.SourceTables = []string{"public.unbounded_src"}
				cfg.DestURI, cfg.DestTable = sourceURI, ""
				cfg.IncrementalStrategy = config.StrategyMerge
			})
		}
		require.NoError(t, run())
		var table string
		require.NoError(t, pool.QueryRow(ctx, `SELECT format('%I.%I', table_schema, table_name) FROM information_schema.tables WHERE table_schema = 'unbounded_cdc' AND table_name LIKE '%unbounded_src'`).Scan(&table))
		exec(t, `ALTER TABLE `+table+` ALTER a TYPE numeric[], ALTER b TYPE numeric[], ALTER c TYPE numeric[];
			INSERT INTO unbounded_src VALUES (2, 1.23, '{1.23,NULL}', '{1.23}', '{1.23}')`)
		require.NoError(t, run())
		var same int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+table+` d JOIN unbounded_src s USING (id) WHERE d.v = s.v AND d.a = s.a AND d.b = s.b AND d.c = s.c`).Scan(&same))
		assert.Equal(t, 2, same, "cdc multiple tables")
	})

	t.Run("rows stored in an unbounded Postgres column", func(t *testing.T) {
		exec(t, `CREATE TABLE stored_src (id int PRIMARY KEY, v numeric(10,2), n bigint); INSERT INTO stored_src VALUES (1, 1.50, 7)`)
		for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge, config.StrategyDeleteInsert} {
			t.Run(string(strategy), func(t *testing.T) {
				exec(t, `DROP TABLE IF EXISTS stored_dst; CREATE TABLE stored_dst (id int PRIMARY KEY, v numeric, n numeric);
					INSERT INTO stored_dst VALUES (0, 0.1234567890123, 0.1234567890123)`)
				require.NoError(t, load(t, "", "public.stored_src", "", func(cfg *config.IngestConfig) {
					cfg.DestURI, cfg.DestTable = sourceURI, "public.stored_dst"
					cfg.IncrementalStrategy, cfg.PrimaryKeys, cfg.IncrementalKey = strategy, []string{"id"}, "id"
				}))
				var rows, types string
				require.NoError(t, pool.QueryRow(ctx, `SELECT string_agg(concat_ws(' ', id, v, n), ', ' ORDER BY id) FROM stored_dst`).Scan(&rows))
				require.NoError(t, pool.QueryRow(ctx, `SELECT string_agg(format_type(atttypid, atttypmod), ', ' ORDER BY attnum) FROM pg_attribute
					WHERE attrelid = 'stored_dst'::regclass AND attname IN ('v', 'n')`).Scan(&types))
				assert.Equal(t, "0 0.1234567890123 0.1234567890123, 1 1.50 7", rows)
				assert.Equal(t, "numeric, numeric", types)
			})
		}
	})

	t.Run("values above the declared precision into an unbounded Postgres column", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "wide.duckdb")
		db := openDuckDBForTest(t, path)
		_, err := db.Exec(`CREATE TABLE wide AS
			SELECT 1 AS id, 1234567890.12::DOUBLE AS f, 1234.567::DECIMAL(12,3) AS d, 123456::BIGINT AS n, 170141183460469231731687303715884105727::HUGEINT AS h
			UNION ALL SELECT 2, -1234567890.12, -1234.567, -123456, -170141183460469231731687303715884105727`)
		require.NoError(t, err)
		require.NoError(t, db.Close())
		for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge, config.StrategyDeleteInsert} {
			t.Run(string(strategy), func(t *testing.T) {
				exec(t, `DROP TABLE IF EXISTS wide_dst; CREATE TABLE wide_dst (id int PRIMARY KEY, f numeric, d numeric, n numeric, h numeric)`)
				require.NoError(t, load(t, "", "main.wide", "f:decimal(10,2),d:decimal(5,2),n:decimal(5,2)", func(cfg *config.IngestConfig) {
					cfg.SourceURI, cfg.DestURI, cfg.DestTable = "duckdb:///"+path, sourceURI, "public.wide_dst"
					cfg.IncrementalStrategy, cfg.PrimaryKeys, cfg.IncrementalKey = strategy, []string{"id"}, "id"
				}))
				var rows []string
				require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(concat_ws(' ', f, d, n, h) ORDER BY id) FROM wide_dst`).Scan(&rows))
				assert.Equal(t, []string{
					"1234567890.12 1234.56 123456.00 170141183460469231731687303715884105727",
					"-1234567890.12 -1234.56 -123456.00 -170141183460469231731687303715884105727",
				}, rows)
			})
		}
	})

	t.Run("cdc snapshot of a declared NaN", func(t *testing.T) {
		freeSlots(t)
		exec(t, `CREATE TABLE cdc_nan (id int PRIMARY KEY, v numeric(10,2)); INSERT INTO cdc_nan VALUES (1, 'NaN'), (2, 19.90);
			CREATE PUBLICATION cdc_nan_pub FOR TABLE cdc_nan;`)
		path := filepath.Join(t.TempDir(), "cdc.duckdb")
		run := func(columns string) error {
			return load(t, path, "public.cdc_nan", columns, func(cfg *config.IngestConfig) {
				cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=cdc_nan_pub"
				cfg.IncrementalStrategy = config.StrategyMerge
			})
		}
		require.ErrorContains(t, run(""), `column "v": NaN cannot be stored as DECIMAL(10,2)`)
		require.NoError(t, run("v:string"))
		assert.Equal(t, []string{"NaN", "19.9"}, duckDBTextRows(t, path, `SELECT v FROM out ORDER BY id`))
	})

	for _, option := range []string{"", "&binary=true"} {
		t.Run("cdc declared"+strings.TrimPrefix(option, "&"), func(t *testing.T) {
			freeSlots(t)
			table := "cdc_declared_text"
			if option != "" {
				table = "cdc_declared_binary"
			}
			exec(t, fmt.Sprintf(`CREATE TABLE %[1]s (id int PRIMARY KEY, v numeric(10,2), a numeric(10,2)[]);
				INSERT INTO %[1]s VALUES (1, 19.90, '{1.25}');
				CREATE PUBLICATION %[1]s_pub FOR TABLE %[1]s;`, table))
			path := filepath.Join(t.TempDir(), "cdc.duckdb")
			stream := false
			run := func(columns string) error {
				return load(t, path, "public."+table, columns, func(cfg *config.IngestConfig) {
					cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=" + table + "_pub" + option
					cfg.IncrementalStrategy = config.StrategyMerge
					cfg.Stream = stream
					cfg.FlushInterval = time.Second
				})
			}
			require.NoError(t, run(""))
			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (2, 'NaN', '{1.25}')`, table))
			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (3, 7.25, '{1.25}')`, table))
			for _, stream = range []bool{true, false} {
				require.ErrorContains(t, run(""), `column "v": NaN cannot be stored as DECIMAL(10,2); load the column as text with --columns "v:string"`)
			}
			assert.Equal(t, []string{"19.90"}, duckDBTextRows(t, path, `SELECT v::VARCHAR FROM out ORDER BY id`), "a failed value must not be skipped")
			require.NoError(t, run("v:string"))
			assert.Equal(t, []string{"19.90", "NaN", "7.25"}, duckDBTextRows(t, path, `SELECT v FROM out ORDER BY id`))

			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (4, 1, '{NaN}')`, table))
			require.ErrorContains(t, run("v:string"), `column "a": NaN cannot be stored`)
		})
	}

	for _, option := range []string{"", "&binary=true"} {
		t.Run("cdc"+strings.TrimPrefix(option, "&"), func(t *testing.T) {
			table := "cdc_text"
			if option != "" {
				table = "cdc_binary"
			}
			exec(t, fmt.Sprintf(`CREATE TABLE %[1]s (id int PRIMARY KEY, v numeric);
				INSERT INTO %[1]s VALUES (1, 0.1234567890123), (2, 1.500000000000);
				CREATE PUBLICATION %[1]s_pub FOR TABLE %[1]s;`, table))
			path := filepath.Join(t.TempDir(), "cdc.duckdb")
			run := func(columns string) error {
				return load(t, path, "public."+table, columns, func(cfg *config.IngestConfig) {
					cfg.SourceURI = "postgres+cdc://" + strings.TrimPrefix(sourceURI, "postgres://") + "&publication=" + table + "_pub" + option
					cfg.IncrementalStrategy = config.StrategyMerge
				})
			}
			values := func() []string { return duckDBTextRows(t, path, `SELECT v::VARCHAR FROM out ORDER BY id`) }

			require.NoError(t, run(""))
			assert.Equal(t, []string{"0.123456789", "1.500000000"}, values())
			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (3, -0.1234567899999)`, table))
			require.NoError(t, run(""))
			assert.Equal(t, []string{"0.123456789", "1.500000000", "-0.123456790"}, values())

			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (4, 'NaN')`, table))
			exec(t, fmt.Sprintf(`INSERT INTO %s VALUES (5, 5.12345678901)`, table))
			for range 2 {
				require.ErrorContains(t, run(""), `NaN cannot be stored as DECIMAL(38,9); load the column as text with --columns "v:string"`)
			}
			assert.Len(t, values(), 3, "a failed value must not be skipped")

			require.NoError(t, run("v:string"))
			assert.Equal(t, []string{"0.123456789", "1.500000000", "-0.123456790", "NaN", "5.12345678901"}, values())
		})
	}
}
