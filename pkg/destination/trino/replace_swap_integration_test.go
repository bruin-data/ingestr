//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/jsonl"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestTrinoPostgresAndMemory(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino PostgreSQL and memory integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	address, networkName := trino.SharedTrino(t)
	postgres, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          "postgres:16-alpine",
			Env:            map[string]string{"POSTGRES_PASSWORD": "testpass"},
			Networks:       []string{networkName},
			NetworkAliases: map[string][]string{networkName: {"postgres"}},
			WaitingFor:     wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = postgres.Terminate(context.Background(), testcontainers.StopTimeout(0)) })

	db, err := sql.Open("trino", "http://test@"+address)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, `CREATE CATALOG pg USING postgresql WITH (
		"connection-url" = 'jdbc:postgresql://postgres:5432/postgres',
		"connection-user" = 'postgres', "connection-password" = 'testpass')`)
	require.NoError(t, err)
	t.Cleanup(func() {
		for _, stmt := range []string{"DROP CATALOG pg", "DROP SCHEMA IF EXISTS memory.shop CASCADE", "DROP SCHEMA IF EXISTS memory.wide CASCADE"} {
			_, err := db.ExecContext(context.Background(), stmt)
			require.NoError(t, err)
		}
	})
	t.Run("replace", func(t *testing.T) { testTrinoReplaceWithoutCreateOrReplace(t, ctx, address, db, postgres) })
	t.Run("column widening", func(t *testing.T) { testTrinoWidensColumnsWithoutIceberg(t, ctx, address, db) })
}

// PostgreSQL and memory have no CREATE OR REPLACE TABLE. PostgreSQL also can't rename across schemas.
func testTrinoReplaceWithoutCreateOrReplace(t *testing.T, ctx context.Context, address string, db *sql.DB, postgres testcontainers.Container) {
	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	query := func(t *testing.T, statement string) []string { return queryTexts(t, ctx, db, statement) }

	for _, catalog := range []string{"pg", "memory"} {
		exec(t, "CREATE SCHEMA "+catalog+".shop")
		t.Run(catalog, func(t *testing.T) {
			exec(t, "CREATE TABLE "+catalog+".shop.orders AS SELECT BIGINT '9' AS tenant, BIGINT '9' AS id, BIGINT '0' AS ver, CAST('old' AS VARCHAR) AS val")

			batch := []string{
				`{"tenant":1,"id":1,"ver":3,"val":"latest"}`,
				`{"tenant":1,"id":2,"ver":null,"val":"null"}`,
				`{"tenant":2,"id":1,"ver":1,"val":"other tenant"}`,
				`{"tenant":null,"id":1,"ver":1,"val":"old null tenant"}`,
				`{"tenant":1,"id":1,"ver":2,"val":"stale"}`,
				`{"tenant":1,"id":2,"ver":-1,"val":"set"}`,
				`{"tenant":null,"id":1,"ver":2,"val":"new null tenant"}`,
			}
			source := filepath.Join(t.TempDir(), "rows.jsonl")
			require.NoError(t, os.WriteFile(source, []byte(strings.Join(batch, "\n")+"\n"), 0o600))
			cfg := &config.IngestConfig{
				SourceURI: "jsonl://" + source, SourceTable: "rows",
				DestURI: fmt.Sprintf("trino://test@%s/%s/default", address, catalog), DestTable: "shop.orders",
				IncrementalStrategy: config.StrategyReplace, PrimaryKeys: []string{"tenant", "id"}, IncrementalKey: "ver",
				StagingDataset:         "shop_staging",
				DestinationParallelism: 3, LoaderFileSize: 3, // put repeated keys in different INSERTs
				NoLoadTimestamp: true, NoRunID: true,
			}
			require.NoError(t, pipeline.New(cfg).Run(ctx))
			want := []string{"1|1|3|latest", "1|2|-1|set", "2|1|1|other tenant", "NULL|1|2|new null tenant"}
			require.Equal(t, want, query(t, fmt.Sprintf(`SELECT concat_ws('|', coalesce(CAST(tenant AS VARCHAR), 'NULL'), CAST(id AS VARCHAR), CAST(ver AS VARCHAR), val)
FROM %s.shop.orders ORDER BY tenant, id`, catalog)))
			require.Equal(t, []string{"orders"}, query(t, "SELECT table_name FROM "+catalog+".information_schema.tables WHERE table_schema = 'shop'"))
		})
	}

	t.Run("PostgreSQL merge after replace", func(t *testing.T) {
		uri := "trino://test@" + address + "/pg/shop"
		source := filepath.Join(t.TempDir(), "rows.jsonl")
		require.NoError(t, os.WriteFile(source, []byte(`{"id":1,"val":"a"}`+"\n"), 0o600))
		require.NoError(t, pipeline.New(&config.IngestConfig{
			SourceURI: "jsonl://" + source, SourceTable: "rows", DestURI: uri, DestTable: "shop.keyed",
			IncrementalStrategy: config.StrategyReplace, PrimaryKeys: []string{"id"}, NoLoadTimestamp: true, NoRunID: true,
		}).Run(ctx))

		dest := trino.NewTrinoDestination()
		require.NoError(t, dest.Connect(ctx, uri))
		t.Cleanup(func() { _ = dest.Close(context.Background()) })
		exec(t, `CREATE TABLE pg.shop.stage AS SELECT BIGINT '1' AS id, CAST('b' AS VARCHAR) AS val`)
		opts := destination.MergeOptions{
			TargetTable: "keyed", StagingTable: "stage", PrimaryKeys: []string{"id"}, Columns: []string{"id", "val"},
		}
		require.ErrorContains(t, dest.MergeTable(ctx, opts), `add a primary key on ("id") to "pg"."shop"."keyed"`)
		exec(t, `CALL pg.system.execute(query => 'ALTER TABLE shop.keyed ADD PRIMARY KEY (id)')`)
		require.NoError(t, dest.MergeTable(ctx, opts))
		require.Equal(t, []string{"1 b"}, query(t, "SELECT concat_ws(' ', CAST(id AS VARCHAR), val) FROM pg.shop.keyed"))
	})

	t.Run("PostgreSQL view on the target", func(t *testing.T) {
		exec(t, "CREATE TABLE pg.shop.viewed AS SELECT BIGINT '1' AS id")
		psql := func(statement string) {
			code, _, err := postgres.Exec(ctx, []string{"psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-c", statement})
			require.NoError(t, err)
			require.Zero(t, code, statement)
		}
		psql("CREATE VIEW shop.viewed_ids AS SELECT id FROM shop.viewed")

		source := filepath.Join(t.TempDir(), "rows.jsonl")
		require.NoError(t, os.WriteFile(source, []byte(`{"id":2}`+"\n"), 0o600))
		cfg := &config.IngestConfig{
			SourceURI: "jsonl://" + source, SourceTable: "rows",
			DestURI: fmt.Sprintf("trino://test@%s/pg/default", address), DestTable: "shop.viewed",
			IncrementalStrategy: config.StrategyReplace, NoLoadTimestamp: true, NoRunID: true,
		}
		err := pipeline.New(cfg).Run(ctx)
		require.ErrorContains(t, err, "other objects depend on it")
		require.ErrorContains(t, err, `the new rows are kept in "pg"."shop"."viewed__ingestr_new_`)
		require.Equal(t, []string{"1"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed"))
		require.Equal(t, []string{"1"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed_ids"))
		psql("DROP VIEW shop.viewed_ids")
		require.NoError(t, pipeline.New(cfg).Run(ctx))
		require.Equal(t, []string{"2"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed"))
	})
}
