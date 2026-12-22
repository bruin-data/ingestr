//go:build integration

package trino_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestTrinoTypedLiterals(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino typed literal integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	destURI, trinoDB := startTrinoIcebergContainer(t, ctx, "literals")

	pgContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			Env:          map[string]string{"POSTGRES_PASSWORD": "testpass"},
			ExposedPorts: []string{"5432/tcp"},
			Cmd:          []string{"postgres", "-c", "wal_level=logical"},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background()) })

	host, err := pgContainer.Host(ctx)
	require.NoError(t, err)
	port, err := pgContainer.MappedPort(ctx, "5432")
	require.NoError(t, err)
	pgURI := fmt.Sprintf("postgres://postgres:testpass@%s:%s/postgres?sslmode=disable", host, port.Port())

	pool, err := pgxpool.New(ctx, pgURI)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `
		CREATE TABLE public.typed (
			id INT PRIMARY KEY, amount NUMERIC(12,2), tags INT[], ref UUID, refs UUID[], ratio DOUBLE PRECISION, small REAL
		);
		INSERT INTO public.typed VALUES
			(1, 10.50, '{1,NULL}', 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{b1ffcd88-8d1a-3de7-aa5c-5aa8ac270b22,NULL}', 0.5, 'NaN'),
			(2, NULL, NULL, NULL, NULL, 'NaN', 'Infinity'),
			(3, 7.25, '{}', 'b1ffcd88-8d1a-3de7-aa5c-5aa8ac270b22', '{}', 'Infinity', '-Infinity'),
			(4, NULL, NULL, NULL, NULL, '-Infinity', 0.5),
			(5, NULL, NULL, NULL, NULL, NULL, NULL);
		CREATE PUBLICATION typed_pub FOR TABLE public.typed;
	`)
	require.NoError(t, err)

	cdcURI := strings.Replace(pgURI, "postgres://", "postgres+cdc://", 1) + "&publication=typed_pub"
	want := []string{
		"1|10.50|[1,null]|a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11|[b1ffcd88-8d1a-3de7-aa5c-5aa8ac270b22,null]|0.5|NaN",
		"2|-|-|-|-|NaN|Infinity",
		"3|7.25|[]|b1ffcd88-8d1a-3de7-aa5c-5aa8ac270b22|[]|Infinity|-Infinity",
		"4|-|-|-|-|-Infinity|0.5",
		"5|-|-|-|-|-|-",
	}

	for _, tt := range []struct {
		name      string
		sourceURI string
		strategy  config.IncrementalStrategy
	}{
		{name: "replace", sourceURI: pgURI, strategy: config.StrategyReplace},
		{name: "merge", sourceURI: pgURI, strategy: config.StrategyMerge},
		{name: "cdc", sourceURI: cdcURI, strategy: config.StrategyMerge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.IngestConfig{
				SourceURI:           tt.sourceURI,
				SourceTable:         "public.typed",
				DestURI:             destURI,
				DestTable:           "literals.typed_" + tt.name,
				IncrementalStrategy: tt.strategy,
			}
			for range 2 {
				require.NoError(t, pipeline.New(cfg).Run(ctx))
			}

			rows, err := trinoDB.QueryContext(ctx, fmt.Sprintf(`
				SELECT concat_ws('|',
					CAST(id AS VARCHAR),
					coalesce(CAST(amount AS VARCHAR), '-'),
					coalesce(json_format(CAST(tags AS JSON)), '-'),
					coalesce(CAST(ref AS VARCHAR), '-'),
					coalesce('[' || array_join(CAST(refs AS ARRAY(VARCHAR)), ',', 'null') || ']', '-'),
					CASE WHEN ratio = 0.5 THEN '0.5' ELSE coalesce(CAST(ratio AS VARCHAR), '-') END,
					CASE WHEN small = REAL '0.5' THEN '0.5' ELSE coalesce(CAST(small AS VARCHAR), '-') END),
					typeof(amount), typeof(tags), typeof(ref), typeof(refs)
				FROM iceberg.literals.typed_%s ORDER BY id`, tt.name))
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()

			var got []string
			for rows.Next() {
				var row, amount, tags, ref, refs string
				require.NoError(t, rows.Scan(&row, &amount, &tags, &ref, &refs))
				require.Equal(t, []string{"decimal(12,2)", "array(integer)", "uuid", "array(uuid)"}, []string{amount, tags, ref, refs})
				got = append(got, row)
			}
			require.NoError(t, rows.Err())
			require.Equal(t, want, got)
		})
	}
}
