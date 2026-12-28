//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

// The driver can't parse a five-digit year. Fail after one complete batch and
// check that none of it reaches the target. The source unit tests inject query
// failures, disconnects and unreadable values at every batch position.
func testTrinoSourceReadErrors(t *testing.T, ctx context.Context, address string) {
	src, err := sql.Open("trino", "http://test@"+address+"?catalog=memory&schema=read_errors")
	require.NoError(t, err)
	defer func() { _ = src.Close() }()
	for _, statement := range []string{
		"CREATE SCHEMA memory.read_errors",
		"CREATE TABLE good AS SELECT 1 AS id, DATE '2026-01-01' AS d",
		"CREATE TABLE bad AS SELECT * FROM (VALUES (11, DATE '2026-02-01'), (12, DATE '2026-02-02'), (13, DATE '+10000-01-01')) t(id, d) ORDER BY id",
	} {
		_, err := src.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}

	for _, dest := range []string{"duckdb", "postgres"} {
		t.Run(dest, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dest.duckdb")
			uri, schemaName := "duckdb:///"+path, "main"
			var db *sql.DB
			if dest == "postgres" {
				uri = sharedPostgresURI(t, "dest")
				schemaName = uniqueSchemaName(t, "trino_read_err")
				ensurePostgresSchema(t, ctx, uri, schemaName)
				t.Cleanup(func() { dropPostgresSchema(t, context.Background(), uri, schemaName) })
				db, err = sql.Open("pgx", uri)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
			}
			for _, strategy := range []config.IncrementalStrategy{config.StrategyReplace, config.StrategyMerge, config.StrategySCD2} {
				t.Run(string(strategy), func(t *testing.T) {
					table := schemaName + ".dest_" + string(strategy)
					load := func(source string) error {
						return pipeline.New(&config.IngestConfig{
							SourceURI:   fmt.Sprintf("trino://test@%s/memory/read_errors", address),
							SourceTable: source, DestURI: uri, DestTable: table,
							IncrementalStrategy: strategy, PrimaryKeys: []string{"id"}, PageSize: 2,
						}).Run(ctx)
					}
					require.NoError(t, load("read_errors.good"))
					require.ErrorContains(t, load("query:SELECT * FROM bad ORDER BY id"), "+10000-01-01")
					conn := db
					if conn == nil {
						conn = openDuckDBForTest(t, path)
						defer func() { _ = conn.Close() }()
					}
					var count, id int64
					require.NoError(t, conn.QueryRowContext(ctx, "SELECT COUNT(*), MIN(id) FROM "+table).Scan(&count, &id))
					require.Equal(t, []int64{1, 1}, []int64{count, id})
				})
			}
		})
	}
}
