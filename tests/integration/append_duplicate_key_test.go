//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

// Appending rows that already exist in a primary-keyed Oracle table fails with
// ORA-00001 on an early batch, and the Oracle destination stops reading the
// stream. The run used to hang in the Postgres source's Close because the
// reader stayed blocked on a send while holding its pooled connection.
func TestPostgresToOracleAppendDuplicateKeyReturnsError(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	const rows = 50000
	ctx := t.Context()

	sourceURI := sharedPostgresURI(t, "source")
	sourceSchema := uniqueSchemaName(t, "src")
	ensurePostgresSchema(t, ctx, sourceURI, sourceSchema)
	t.Cleanup(func() { dropPostgresSchema(t, context.Background(), sourceURI, sourceSchema) })
	pg, err := sql.Open("pgx", sourceURI)
	require.NoError(t, err)
	defer func() { _ = pg.Close() }()
	_, err = pg.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (id BIGINT PRIMARY KEY, name VARCHAR(100))`, pqTable(sourceSchema, "items")))
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s SELECT i, 'name ' || i FROM generate_series(1, %d) AS i`, pqTable(sourceSchema, "items"), rows))
	require.NoError(t, err)

	ora, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ora.Close() })
	table := "DUP_APPEND_" + uniqueSuffix()
	t.Cleanup(func() {
		_, _ = ora.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", quoteTableOracle(table)))
	})
	_, err = ora.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (ID NUMBER(19) PRIMARY KEY, NAME VARCHAR2(100))`, quoteTableOracle(table)))
	require.NoError(t, err)
	_, err = ora.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s SELECT LEVEL, 'name ' || LEVEL FROM dual CONNECT BY LEVEL <= %d`, quoteTableOracle(table), rows))
	require.NoError(t, err)

	cfg := &config.IngestConfig{
		SourceURI:                   sourceURI,
		SourceTable:                 sourceSchema + ".items",
		DestURI:                     oracleDest.uri,
		DestTable:                   table,
		IncrementalStrategy:         config.StrategyAppend,
		IncrementalStrategyExplicit: true,
		PageSize:                    1000,
	}
	done := make(chan error, 1)
	go func() { done <- pipeline.New(cfg).Run(context.Background()) }()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "ORA-00001")
	case <-time.After(3 * time.Minute):
		t.Fatal("pipeline hung after the destination rejected a duplicate key")
	}
}
