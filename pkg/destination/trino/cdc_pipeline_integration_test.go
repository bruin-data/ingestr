//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	_ "github.com/bruin-data/ingestr/internal/testutil/quiettc"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/postgres_cdc"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	_ "github.com/trinodb/trino-go-client/trino"
)

// openIcebergSchema creates a schema on the shared Trino server.
func openIcebergSchema(t *testing.T, ctx context.Context, schemaName string) (string, *sql.DB) {
	t.Helper()
	return openCatalogSchema(t, ctx, "iceberg", schemaName)
}

func openCatalogSchema(t *testing.T, ctx context.Context, catalog, schemaName string) (string, *sql.DB) {
	t.Helper()
	address := trino.SharedIcebergAddress(t, catalog, schemaName)
	db, err := sql.Open("trino", fmt.Sprintf("http://test@%s?catalog=%s&schema=%s", address, catalog, schemaName))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(ctx, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS %s."%s"`, catalog, schemaName))
	require.NoError(t, err)
	return fmt.Sprintf("trino://test@%s/%s/%s", address, catalog, schemaName), db
}

func TestTrinoPostgresCDCPipeline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino postgres+cdc integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	pgContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "postgres:16-alpine",
			Env: map[string]string{
				"POSTGRES_USER":     "testuser",
				"POSTGRES_PASSWORD": "testpass",
				"POSTGRES_DB":       "testdb",
			},
			ExposedPorts: []string{"5432/tcp"},
			Cmd: []string{
				"postgres",
				"-c", "wal_level=logical",
				"-c", "max_replication_slots=4",
				"-c", "max_wal_senders=4",
			},
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background(), testcontainers.StopTimeout(0)) })
	t.Parallel()
	require.NoError(t, wait.ForLog("database system is ready to accept connections").
		WithOccurrence(2).WithStartupTimeout(time.Minute).WaitUntilReady(ctx, pgContainer))

	pgHost, err := pgContainer.Host(ctx)
	require.NoError(t, err)
	pgPort, err := pgContainer.MappedPort(ctx, "5432")
	require.NoError(t, err)
	pgConnStr := fmt.Sprintf("postgres://testuser:testpass@%s:%s/testdb?sslmode=disable", pgHost, pgPort.Port())

	pool, err := pgxpool.New(ctx, pgConnStr)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	largeToastPayload := strings.Repeat("toast-payload-", 400) // > 5KB to force Postgres TOAST storage
	_, err = pool.Exec(ctx, `
		CREATE TABLE public.orders (
			id INT PRIMARY KEY,
			name VARCHAR(100) NOT NULL,
			big_payload TEXT NOT NULL,
			meta JSONB NOT NULL DEFAULT '{"tier":"gold"}'::jsonb
		);
		ALTER TABLE public.orders ALTER COLUMN big_payload SET STORAGE EXTERNAL;
		CREATE TABLE public.shipments (id INT PRIMARY KEY, status TEXT NOT NULL);
		INSERT INTO public.shipments VALUES (1, 'new'), (2, 'new');
		CREATE PUBLICATION trino_cdc_pub FOR TABLE public.orders, public.shipments;
		ALTER USER testuser REPLICATION;
	`)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		INSERT INTO public.orders (id, name, big_payload) VALUES
			(1, 'item1', $1),
			(2, 'item2', 'small2'),
			(3, 'item3', 'small3')
	`, largeToastPayload)
	require.NoError(t, err)

	pgCDCURI := "postgres+cdc://" + pgConnStr[len("postgres://"):] + "&publication=trino_cdc_pub"
	destURI, trinoDB := openCatalogSchema(t, ctx, "pgcdc", "cdc_pg")

	// Soft-delete pipeline: initial snapshot + incremental update (with TOAST unchanged col), insert, delete.
	softCfg := &config.IngestConfig{
		SourceURI:           pgCDCURI,
		SourceTables:        []string{"public.orders", "public.shipments"},
		DestURI:             destURI,
		IncrementalStrategy: config.StrategyMerge,
	}
	require.NoError(t, pipeline.New(softCfg).Run(ctx))

	var count int
	require.NoError(t, trinoDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM "orders" WHERE "_cdc_deleted" = false`).Scan(&count))
	require.Equal(t, 3, count)
	require.Equal(t, []string{"1", "2"}, queryTexts(t, ctx, trinoDB, `SELECT CAST(id AS VARCHAR) FROM shipments ORDER BY id`))

	// One source transaction exercises atomic publish across both targets.
	_, err = pool.Exec(ctx, `
		UPDATE public.orders SET name = 'item1_v2' WHERE id = 1;
		DELETE FROM public.orders WHERE id = 2;
		INSERT INTO public.orders (id, name, big_payload) VALUES (4, 'item4', 'fresh4');
		UPDATE public.shipments SET status = 'packed' WHERE id = 1;
		DELETE FROM public.shipments WHERE id = 2;
		INSERT INTO public.shipments VALUES (4, 'new');
	`)
	require.NoError(t, err)

	require.NoError(t, pipeline.New(softCfg).Run(ctx))

	rows, err := trinoDB.QueryContext(ctx, `SELECT id, name, length(big_payload), "_cdc_deleted" FROM "orders" ORDER BY id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var gotSoft []string
	for rows.Next() {
		var id, payloadLen int
		var name string
		var deleted bool
		require.NoError(t, rows.Scan(&id, &name, &payloadLen, &deleted))
		gotSoft = append(gotSoft, fmt.Sprintf("%d:%s:%d:%t", id, name, payloadLen, deleted))
	}
	require.NoError(t, rows.Err())
	require.Equal(t, []string{
		fmt.Sprintf("1:item1_v2:%d:false", len(largeToastPayload)),
		"2:item2:6:true",
		"3:item3:6:false",
		"4:item4:6:false",
	}, gotSoft)
	require.Equal(t, []string{"1:packed", "4:new"}, queryTexts(t, ctx, trinoDB,
		`SELECT CAST(id AS VARCHAR) || ':' || status FROM shipments WHERE NOT "_cdc_deleted" ORDER BY id`))
}
