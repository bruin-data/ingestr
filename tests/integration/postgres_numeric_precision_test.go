//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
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
		return pipeline.New(cfg).Run(ctx)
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
