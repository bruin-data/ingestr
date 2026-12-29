//go:build integration

package integration

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func TestDuckDBSourceUHugeInt(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	tmpDir := t.TempDir()
	srcPath, destPath := filepath.Join(tmpDir, "src.duckdb"), filepath.Join(tmpDir, "dest.duckdb")

	const largest = "170141183460469231731687303715884105727" // 2^127 - 1
	src := openDuckDBForTest(t, srcPath)
	execDuckDB(t, src, fmt.Sprintf("CREATE TABLE fits AS SELECT 42::UHUGEINT AS v, [%s::UHUGEINT] AS l", largest))
	execDuckDB(t, src, "CREATE TABLE too_big AS SELECT 170141183460469231731687303715884105728::UHUGEINT AS v")
	execDuckDB(t, src, "CREATE TABLE too_big_list AS SELECT [340282366920938463463374607431768211455::UHUGEINT] AS v")
	require.NoError(t, src.Close())

	run := func(table string) error {
		return pipeline.New(&config.IngestConfig{
			SourceURI:           fmt.Sprintf("duckdb:///%s", srcPath),
			SourceTable:         "main." + table,
			DestURI:             fmt.Sprintf("duckdb:///%s", destPath),
			DestTable:           "main.t",
			IncrementalStrategy: "replace",
		}).Run(context.Background())
	}
	require.NoError(t, run("fits"))
	require.ErrorContains(t, run("too_big"), "170141183460469231731687303715884105728")
	require.ErrorContains(t, run("too_big_list"), "340282366920938463463374607431768211455")

	dest := openDuckDBForTest(t, destPath)
	defer func() { _ = dest.Close() }()
	var columnType, value, first string
	require.NoError(t, dest.QueryRow("SELECT typeof(v), v::VARCHAR, l[1]::VARCHAR FROM main.t").Scan(&columnType, &value, &first))
	require.Equal(t, "DECIMAL(38,0)", columnType)
	require.Equal(t, "42", value)
	require.Equal(t, largest, first)
}
