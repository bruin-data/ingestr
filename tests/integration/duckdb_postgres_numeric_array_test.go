//go:build integration

package integration

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

func TestDuckDBDecimalArraysIntoUnboundedPostgresColumn(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	ctx := context.Background()
	container, uri := setupPostgresCDCContainer(t, ctx)
	t.Cleanup(func() { _ = container.Terminate(ctx) })
	pool, err := pgxpool.New(ctx, uri)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	srcPath := filepath.Join(t.TempDir(), "src.duckdb")
	src := openDuckDBForTest(t, srcPath)
	execDuckDB(t, src, "CREATE TABLE lists AS SELECT 1 AS id, [1.23::DECIMAL(10,2)] AS a")
	require.NoError(t, src.Close())

	for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge, config.StrategyDeleteInsert} {
		t.Run(string(strategy), func(t *testing.T) {
			_, err := pool.Exec(ctx, `DROP TABLE IF EXISTS lists; CREATE TABLE lists (id int PRIMARY KEY, a numeric[]);
				INSERT INTO lists VALUES (0, '{0.1234567890123}')`)
			require.NoError(t, err)

			cfg := &config.IngestConfig{
				SourceURI:           "duckdb:///" + srcPath,
				SourceTable:         "main.lists",
				DestURI:             uri,
				DestTable:           "public.lists",
				IncrementalStrategy: strategy,
				PrimaryKeys:         []string{"id"},
				NoLoadTimestamp:     true,
			}
			if strategy == config.StrategyDeleteInsert {
				cfg.IncrementalKey = "id"
			}
			require.NoError(t, pipeline.New(cfg).Run(ctx))

			var rows []string
			require.NoError(t, pool.QueryRow(ctx, `SELECT array_agg(a::text ORDER BY id) FROM lists`).Scan(&rows))
			require.Equal(t, []string{"{0.1234567890123}", "{1.23}"}, rows)
		})
	}
}
