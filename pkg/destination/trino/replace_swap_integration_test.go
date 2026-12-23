//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/jsonl"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TestTrinoReplaceWithoutCreateOrReplace covers replace on the PostgreSQL and memory connectors, which
// have no CREATE OR REPLACE TABLE. PostgreSQL also can't rename across schemas.
func TestTrinoReplaceWithoutCreateOrReplace(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino replace integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	testNetwork, err := network.New(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = testNetwork.Remove(context.Background()) })

	postgres, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:          "postgres:16-alpine",
			Env:            map[string]string{"POSTGRES_PASSWORD": "testpass"},
			ExposedPorts:   []string{"5432/tcp"},
			Networks:       []string{testNetwork.Name},
			NetworkAliases: map[string][]string{testNetwork.Name: {"postgres"}},
			WaitingFor:     wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = postgres.Terminate(context.Background()) })

	trinoContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			ExposedPorts: []string{"8080/tcp"},
			Networks:     []string{testNetwork.Name},
			Files: []testcontainers.ContainerFile{{
				Reader: strings.NewReader(`connector.name=postgresql
connection-url=jdbc:postgresql://postgres:5432/postgres
connection-user=postgres
connection-password=testpass
`),
				ContainerFilePath: "/etc/trino/catalog/pg.properties",
				FileMode:          0o644,
			}},
			WaitingFor: wait.ForLog("======== SERVER STARTED ========").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = trinoContainer.Terminate(context.Background()) })

	host, err := trinoContainer.Host(ctx)
	require.NoError(t, err)
	port, err := trinoContainer.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	db, err := sql.Open("trino", fmt.Sprintf("http://test@%s:%s", host, port.Port()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	query := func(t *testing.T, statement string) []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, statement)
		require.NoError(t, err, statement)
		defer func() { _ = rows.Close() }()
		got := []string{}
		for rows.Next() {
			var value string
			require.NoError(t, rows.Scan(&value))
			got = append(got, value)
		}
		require.NoError(t, rows.Err())
		return got
	}

	for _, catalog := range []string{"pg", "memory"} {
		t.Run(catalog, func(t *testing.T) {
			load := func(t *testing.T, table string, strategy config.IncrementalStrategy, stagingDataset string, lines ...string) error {
				t.Helper()
				source := filepath.Join(t.TempDir(), "rows.jsonl")
				require.NoError(t, os.WriteFile(source, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
				return pipeline.New(&config.IngestConfig{
					SourceURI:           "jsonl://" + source,
					SourceTable:         "rows",
					DestURI:             fmt.Sprintf("trino://test@%s:%s/%s/default", host, port.Port(), catalog),
					DestTable:           table,
					IncrementalStrategy: strategy,
					StagingDataset:      stagingDataset,
					NoLoadTimestamp:     true,
					NoRunID:             true,
				}).Run(ctx)
			}
			rows := func(t *testing.T, table string) []string {
				t.Helper()
				result, err := db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %s.%s ORDER BY id", catalog, table))
				require.NoError(t, err)
				defer func() { _ = result.Close() }()
				columns, err := result.Columns()
				require.NoError(t, err)
				got := []string{}
				for result.Next() {
					values, targets := make([]any, len(columns)), make([]any, len(columns))
					for i := range values {
						targets[i] = &values[i]
					}
					require.NoError(t, result.Scan(targets...))
					row := make(map[string]any, len(columns))
					for i, column := range columns {
						row[column] = values[i]
					}
					line, err := json.Marshal(row)
					require.NoError(t, err)
					got = append(got, string(line))
				}
				require.NoError(t, result.Err())
				return got
			}
			tables := func(t *testing.T, schemaName string) []string {
				t.Helper()
				return query(t, fmt.Sprintf("SELECT table_name FROM %s.information_schema.tables WHERE table_schema = '%s' ORDER BY 1", catalog, schemaName))
			}

			for _, staging := range []string{"", "shop", "shop_staging"} {
				t.Run("staging dataset "+strconv.Quote(staging), func(t *testing.T) {
					exec(t, fmt.Sprintf("DROP TABLE IF EXISTS %s.shop.orders", catalog))
					for _, step := range []struct {
						name  string
						lines []string
						want  []string
					}{
						{"missing target", []string{`{"id":1,"name":"a"}`, `{"id":2,"name":null}`}, []string{`{"id":1,"name":"a"}`, `{"id":2,"name":null}`}},
						{"same columns", []string{`{"id":2,"name":"b"}`, `{"id":3,"name":"it's"}`}, []string{`{"id":2,"name":"b"}`, `{"id":3,"name":"it's"}`}},
						{"added column", []string{`{"id":4,"name":"d","qty":7}`}, []string{`{"id":4,"name":"d","qty":7}`}},
						{"removed column", []string{`{"id":5,"qty":8}`}, []string{`{"id":5,"qty":8}`}},
						{"changed type", []string{`{"id":6,"qty":"many"}`}, []string{`{"id":6,"qty":"many"}`}},
					} {
						require.NoError(t, load(t, "shop.orders", config.StrategyReplace, staging, step.lines...), step.name)
						require.Equal(t, step.want, rows(t, "shop.orders"), step.name)
						require.Equal(t, []string{"orders"}, tables(t, "shop"), step.name)
					}
				})
			}

			t.Run("interrupted swap", func(t *testing.T) {
				interrupt := func() {
					exec(t, fmt.Sprintf("DROP TABLE IF EXISTS %s.shop.orders", catalog))
					exec(t, fmt.Sprintf("CREATE TABLE %s.shop.orders__ingestr_backup AS SELECT BIGINT '1' AS id, VARCHAR 'kept' AS name", catalog))
					exec(t, fmt.Sprintf("CREATE TABLE %s.shop.orders__ingestr_new_00000001aaaa AS SELECT BIGINT '2' AS id, VARCHAR 'unfinished' AS name", catalog))
				}

				interrupt()
				require.NoError(t, load(t, "shop.orders", config.StrategyAppend, "", `{"id":3,"name":"appended"}`))
				require.Equal(t, []string{`{"id":1,"name":"kept"}`, `{"id":3,"name":"appended"}`}, rows(t, "shop.orders"))

				exec(t, fmt.Sprintf("DROP TABLE %s.shop.orders__ingestr_new_00000001aaaa", catalog))
				interrupt()
				require.NoError(t, load(t, "shop.orders", config.StrategyReplace, "", `{"id":4,"name":"replaced"}`))
				require.Equal(t, []string{`{"id":4,"name":"replaced"}`}, rows(t, "shop.orders"))
				require.Equal(t, []string{"orders"}, tables(t, "shop"))
			})
		})
	}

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
			DestURI: fmt.Sprintf("trino://test@%s:%s/pg/default", host, port.Port()), DestTable: "shop.viewed",
			IncrementalStrategy: config.StrategyReplace, NoLoadTimestamp: true, NoRunID: true,
		}
		for range 2 {
			err := pipeline.New(cfg).Run(ctx)
			require.ErrorContains(t, err, "other objects depend on it")
			require.ErrorContains(t, err, `the new rows are kept in "pg"."shop"."viewed__ingestr_new_`)
			require.Equal(t, []string{"1"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed"))
			require.Equal(t, []string{"1"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed_ids"))
		}
		psql("DROP VIEW shop.viewed_ids")
		require.NoError(t, pipeline.New(cfg).Run(ctx))
		require.Equal(t, []string{"2"}, query(t, "SELECT CAST(id AS VARCHAR) FROM pg.shop.viewed"))
	})
}
