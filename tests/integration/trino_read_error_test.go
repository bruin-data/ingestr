//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

// A read error must fail the load and keep the target, including when it is the
// first thing a batch reads.
func TestTrinoSourceReadErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	requireDocker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	trinoAddr := startTrinoForArrayTest(t, ctx)

	src, err := sql.Open("trino", fmt.Sprintf("http://test@%s?catalog=memory&schema=read_errors", trinoAddr))
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	for _, statement := range []string{
		"CREATE SCHEMA memory.read_errors",
		"CREATE TABLE good (id INTEGER, d DATE)",
		"INSERT INTO good SELECT i, DATE '2026-01-01' FROM UNNEST(sequence(1, 6)) t(i)",
		"CREATE TABLE empty (id INTEGER, d DATE)",
		// The Trino client cannot parse a five-digit year.
		"CREATE TABLE bad_only (id INTEGER, d DATE)",
		"INSERT INTO bad_only VALUES (1, DATE '+10000-01-01')",
		"CREATE TABLE bad_third (id INTEGER, d DATE)",
		"INSERT INTO bad_third SELECT * FROM (VALUES (11, DATE '2026-02-01'), (12, DATE '2026-02-02'), (13, DATE '+10000-01-01'), (14, DATE '2026-02-04')) t(id, d) ORDER BY id",
		"CREATE TABLE large AS SELECT CAST(orderkey AS INTEGER) AS id, orderdate AS d FROM tpch.sf1.orders",
	} {
		_, err := src.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}

	dests := map[string]func(t *testing.T) (*sql.DB, string, string){
		"duckdb": func(t *testing.T) (*sql.DB, string, string) {
			path := filepath.Join(t.TempDir(), "dest.duckdb")
			return nil, "duckdb:///" + path, "main.dest_"
		},
		"postgres": func(t *testing.T) (*sql.DB, string, string) {
			uri := sharedPostgresURI(t, "dest")
			schemaName := uniqueSchemaName(t, "trino_read_err")
			ensurePostgresSchema(t, ctx, uri, schemaName)
			t.Cleanup(func() { dropPostgresSchema(t, context.Background(), uri, schemaName) })
			db, err := sql.Open("pgx", uri)
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			return db, uri, schemaName + ".dest_"
		},
	}

	for destName, newDest := range dests {
		t.Run(destName, func(t *testing.T) {
			db, destURI, tablePrefix := newDest(t)
			load := func(ctx context.Context, table string, strategy config.IncrementalStrategy, target string, pageSize int) error {
				return pipeline.New(&config.IngestConfig{
					SourceURI:   fmt.Sprintf("trino://test@%s/memory/read_errors", trinoAddr),
					SourceTable: table, DestURI: destURI, DestTable: tablePrefix + target,
					IncrementalStrategy: strategy, PrimaryKeys: []string{"id"}, PageSize: pageSize,
				}).Run(ctx)
			}
			requireIDs := func(t *testing.T, target string, wantCount, wantSum int64) {
				t.Helper()
				conn := db
				if conn == nil {
					conn = openDuckDBForTest(t, destURI[len("duckdb:///"):])
					defer func() { _ = conn.Close() }()
				}
				var count, sum int64
				require.NoError(t, conn.QueryRow("SELECT COUNT(*), CAST(COALESCE(SUM(id), 0) AS BIGINT) FROM "+tablePrefix+target).Scan(&count, &sum))
				require.Equal(t, []int64{wantCount, wantSum}, []int64{count, sum})
			}

			for _, strategy := range []config.IncrementalStrategy{config.StrategyReplace, config.StrategyMerge, config.StrategySCD2} {
				target := string(strategy)
				require.NoError(t, load(ctx, "read_errors.good", strategy, target, 0))
				for mode, table := range map[string]string{"table": "read_errors.%s", "query": "query:SELECT * FROM %s"} {
					t.Run(target+"/"+mode, func(t *testing.T) {
						for name, pageSize := range map[string]int{"bad_only": 0, "bad_third": 2} {
							require.ErrorContains(t, load(ctx, fmt.Sprintf(table, name), strategy, target, pageSize), "+10000-01-01", name)
							requireIDs(t, target, 6, 21)
						}
					})
				}
			}

			t.Run("killed query", func(t *testing.T) {
				runCtx, cancelRun := context.WithTimeout(ctx, 2*time.Minute)
				defer cancelRun()
				done := make(chan error, 1)
				// With one row per batch, the error is always at a batch boundary. Trino
				// moves to FINISHING once the remaining rows are buffered.
				go func() { done <- load(runCtx, "read_errors.large", config.StrategyReplace, "replace", 1) }()

				var loadErr error
				var killed bool
				require.Eventually(t, func() bool {
					select {
					case loadErr = <-done:
						return true
					default:
					}
					var queryID string
					if err := src.QueryRowContext(ctx, `SELECT query_id FROM system.runtime.queries
						WHERE state IN ('RUNNING', 'FINISHING') AND query LIKE 'SELECT "id"%"large"%'`).Scan(&queryID); err == nil {
						_, err := src.ExecContext(ctx, fmt.Sprintf("CALL system.runtime.kill_query(query_id => '%s', message => 'killed by test')", queryID))
						killed = killed || err == nil
					}
					return false
				}, 2*time.Minute, 200*time.Millisecond)
				require.True(t, killed, "the load finished before its query was killed: %v", loadErr)
				require.ErrorContains(t, loadErr, "killed by test")
				requireIDs(t, "replace", 6, 21)
			})

			t.Run("no error", func(t *testing.T) {
				for _, pageSize := range []int{1, 2, 3, 6, 7} {
					require.NoError(t, load(ctx, "read_errors.good", config.StrategyReplace, "replace", pageSize))
					requireIDs(t, "replace", 6, 21)
				}
				require.NoError(t, load(ctx, "query:SELECT * FROM good WHERE false", config.StrategyAppend, "replace", 2))
				requireIDs(t, "replace", 6, 21)
				require.NoError(t, load(ctx, "read_errors.empty", config.StrategyReplace, "replace", 2))
				requireIDs(t, "replace", 0, 0)
			})
		})
	}
}
