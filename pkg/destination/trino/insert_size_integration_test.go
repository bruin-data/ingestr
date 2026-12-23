//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination/trino"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/jsonl"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func sizeTestConfig(t *testing.T, destURI, table string, strategy config.IncrementalStrategy, rows []map[string]any) *config.IngestConfig {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	file, err := os.Create(path)
	require.NoError(t, err)
	encoder := json.NewEncoder(file)
	for _, row := range rows {
		require.NoError(t, encoder.Encode(row))
	}
	require.NoError(t, file.Close())
	return &config.IngestConfig{
		SourceURI:           "jsonl://" + path,
		SourceTable:         "rows",
		DestURI:             destURI,
		DestTable:           table,
		IncrementalStrategy: strategy,
		PrimaryKeys:         []string{"id"},
		NoLoadTimestamp:     true,
		NoRunID:             true,
	}
}

func requirePayloads(t *testing.T, ctx context.Context, db *sql.DB, table string, want []map[string]any) {
	t.Helper()
	rows, err := db.QueryContext(ctx, "SELECT id, payload FROM "+table+" ORDER BY id")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	got := []map[string]any{}
	for rows.Next() {
		var id int
		var payload string
		require.NoError(t, rows.Scan(&id, &payload))
		got = append(got, map[string]any{"id": id, "payload": payload})
	}
	require.NoError(t, rows.Err())
	require.Len(t, got, len(want))
	for i := range want {
		if got[i]["id"] != want[i]["id"] || got[i]["payload"] != want[i]["payload"] {
			t.Fatalf("row %d of %s differs", i, table)
		}
	}
}

func payloadRows(payloads ...string) []map[string]any {
	rows := make([]map[string]any, len(payloads))
	for i, payload := range payloads {
		rows[i] = map[string]any{"id": i, "payload": payload}
	}
	return rows
}

// TestTrinoInsertQueryLength covers loads that need several INSERTs because of Trino's query.max-length.
func TestTrinoInsertQueryLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "sizes")

	longRows := make([]string, 200)
	for i := range longRows {
		longRows[i] = strings.Repeat(`漢é😀'\ x`, 1400) + fmt.Sprint(i)
	}
	longRows[70] = strings.Repeat("o", 1_200_000)

	random := rand.New(rand.NewSource(1))
	incompressible := make([]byte, 3_000_000)
	for i := range incompressible {
		incompressible[i] = byte('0' + random.Intn(75))
	}

	for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyReplace, config.StrategyMerge} {
		t.Run("long rows "+string(strategy), func(t *testing.T) {
			table := "sizes.long_" + string(strategy)
			rows := payloadRows(longRows...)
			require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, table, strategy, rows)).Run(ctx))
			requirePayloads(t, ctx, db, "iceberg."+table, rows)

			if strategy == config.StrategyAppend {
				return
			}
			err := pipeline.New(sizeTestConfig(t, destURI, table, strategy, payloadRows("small", string(incompressible)))).Run(ctx)
			require.ErrorContains(t, err, "query.max-length")
			require.ErrorContains(t, err, `column "payload"`)
			requirePayloads(t, ctx, db, "iceberg."+table, rows)
		})
	}

	t.Run("500 columns", func(t *testing.T) {
		rows := make([]map[string]any, 100)
		for i := range rows {
			rows[i] = map[string]any{"id": i}
			for c := range 500 {
				rows[i][fmt.Sprintf("c%d", c)] = i*1000 + c
			}
		}
		require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "sizes.wide", config.StrategyMerge, rows)).Run(ctx))

		sums := make([]string, 500) // added up with reduce, because 500 nested additions can overflow Trino's stack
		for c := range sums {
			sums[c] = fmt.Sprintf("count_if(c%d = id * 1000 + %d)", c, c)
		}
		var total, distinct, matching int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*), count(DISTINCT id), reduce(ARRAY["+strings.Join(sums, ", ")+"], BIGINT '0', (total, n) -> total + n, total -> total) FROM iceberg.sizes.wide").Scan(&total, &distinct, &matching))
		require.Equal(t, []int{100, 100, 50_000}, []int{total, distinct, matching})
	})
}

func numberedRows(n int) []map[string]any {
	payloads := make([]string, n)
	for i := range payloads {
		payloads[i] = fmt.Sprintf("row '%d'", i)
	}
	return payloadRows(payloads...)
}

func TestTrinoIcebergFilesPerLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "files")

	rows := numberedRows(30_000)
	for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyReplace, config.StrategyMerge} {
		t.Run(string(strategy), func(t *testing.T) {
			table := "files.many_" + string(strategy)
			cfg := sizeTestConfig(t, destURI, table, strategy, rows)
			cfg.PageSize = 1000 // small source batches must not make small files
			require.NoError(t, pipeline.New(cfg).Run(ctx))
			requirePayloads(t, ctx, db, "iceberg."+table, rows)
			if strategy == config.StrategyAppend {
				var files int
				require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM iceberg.files."many_append$files"`).Scan(&files))
				require.LessOrEqual(t, files, 2)
			}
		})
	}
}

// TestTrinoInsertManyPartitions loads more partitions than Trino's writers may have open in one INSERT.
func TestTrinoInsertManyPartitions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "partitions")

	_, err := db.ExecContext(ctx, "CREATE TABLE iceberg.partitions.many (id BIGINT, payload VARCHAR) WITH (partitioning = ARRAY['payload'])")
	require.NoError(t, err)
	rows := numberedRows(2000)
	require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "partitions.many", config.StrategyAppend, rows)).Run(ctx))
	requirePayloads(t, ctx, db, "iceberg.partitions.many", rows)

	var snapshots int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM iceberg.partitions."many$snapshots"`).Scan(&snapshots))
	require.Greater(t, snapshots, 2, "one INSERT held all partitions, so this test covers nothing")
}

func TestTrinoInsertLowerServerQueryLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			Env:          map[string]string{"JAVA_TOOL_OPTIONS": trino.TrinoJavaOptions},
			ExposedPorts: []string{"8080/tcp"},
			Files: []testcontainers.ContainerFile{{
				Reader: strings.NewReader(`coordinator=true
node-scheduler.include-coordinator=true
discovery.uri=http://localhost:8080
catalog.management=${ENV:CATALOG_MANAGEMENT}
query.max-length=20000
`),
				ContainerFilePath: "/etc/trino/config.properties",
				FileMode:          0o644,
			}},
			WaitingFor: wait.ForLog("======== SERVER STARTED ========").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	db, err := sql.Open("trino", fmt.Sprintf("http://test@%s:%s", host, port.Port()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	payloads := make([]string, 150)
	for i := range payloads {
		payloads[i] = strings.Repeat("x'", 400) + fmt.Sprint(i)
	}
	payloads[40] = strings.Repeat("o", 30_000)
	rows := payloadRows(payloads...)
	destURI := fmt.Sprintf("trino://test@%s:%s/memory/default", host, port.Port())
	require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "default.low", config.StrategyAppend, rows)).Run(ctx))
	requirePayloads(t, ctx, db, "memory.default.low", rows)
}
