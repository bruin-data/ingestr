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
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/jsonl"
	"github.com/stretchr/testify/require"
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
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "sizes")
	longRows := []string{`漢é😀'\ x`, strings.Repeat("o", 1_000_001), "tail"}

	random := rand.New(rand.NewSource(1))
	incompressible := make([]byte, 3_000_000)
	for i := range incompressible {
		incompressible[i] = byte('0' + random.Intn(75))
	}

	t.Run("long rows", func(t *testing.T) {
		rows := payloadRows(longRows...)
		require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "sizes.payloads", config.StrategyReplace, rows)).Run(ctx))
		requirePayloads(t, ctx, db, "iceberg.sizes.payloads", rows)
		err := pipeline.New(sizeTestConfig(t, destURI, "sizes.payloads", config.StrategyReplace, payloadRows("small", string(incompressible)))).Run(ctx)
		require.ErrorContains(t, err, "query.max-length")
		require.ErrorContains(t, err, `column "payload"`)
		requirePayloads(t, ctx, db, "iceberg.sizes.payloads", rows)
	})

	t.Run("500 columns", func(t *testing.T) {
		rows := make([]map[string]any, 2)
		for i := range rows {
			rows[i] = map[string]any{"id": i}
			for c := range 500 {
				rows[i][fmt.Sprintf("c%d", c)] = i*1000 + c
			}
		}
		require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "sizes.wide", config.StrategyMerge, rows)).Run(ctx))

		result, err := db.QueryContext(ctx, "SELECT * FROM iceberg.sizes.wide ORDER BY id")
		require.NoError(t, err)
		defer func() { _ = result.Close() }()
		names, err := result.Columns()
		require.NoError(t, err)
		require.Len(t, names, 501)
		for _, want := range rows {
			require.True(t, result.Next())
			values, targets := make([]int, len(names)), make([]any, len(names))
			for i := range names {
				targets[i] = &values[i]
			}
			require.NoError(t, result.Scan(targets...))
			for i, name := range names {
				require.Equal(t, want[name], values[i], name)
			}
		}
		require.False(t, result.Next())
		require.NoError(t, result.Err())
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
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "files")

	rows := numberedRows(30)
	cfg := sizeTestConfig(t, destURI, "files.many", config.StrategyAppend, rows)
	cfg.PageSize = 3 // small source batches must not make small files
	cfg.LoaderFileSize = 15
	require.NoError(t, pipeline.New(cfg).Run(ctx))
	requirePayloads(t, ctx, db, "iceberg.files.many", rows)
	var files int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM iceberg.files."many$files"`).Scan(&files))
	require.Equal(t, 2, files)
}

// TestTrinoInsertManyPartitions loads more partitions than Trino's writers may have open in one INSERT.
func TestTrinoInsertManyPartitions(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino insert size integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, db := openIcebergSchema(t, ctx, "partitions")

	_, err := db.ExecContext(ctx, "CREATE TABLE iceberg.partitions.many (id BIGINT, payload VARCHAR) WITH (partitioning = ARRAY['payload'])")
	require.NoError(t, err)
	rows := numberedRows(40)
	require.NoError(t, pipeline.New(sizeTestConfig(t, destURI, "partitions.many", config.StrategyAppend, rows)).Run(ctx))
	requirePayloads(t, ctx, db, "iceberg.partitions.many", rows)

	var snapshots int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM iceberg.partitions."many$snapshots"`).Scan(&snapshots))
	require.Greater(t, snapshots, 2, "one INSERT held all partitions, so this test covers nothing")
}
