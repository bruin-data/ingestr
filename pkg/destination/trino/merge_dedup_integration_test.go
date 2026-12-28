//go:build integration

package trino_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/jsonl"
	"github.com/stretchr/testify/require"
)

func TestTrinoMergeVariantIncrementalKey(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino variant key integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, trinoDB := openIcebergSchema(t, ctx, "dedup")
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(`{"id":1,"k":{"n":1},"val":"old"}
{"id":1,"k":{"n":3},"val":"latest"}
{"id":1,"k":{"n":2},"val":"middle"}
{"id":2,"k":null,"val":"null"}
{"id":2,"k":{"n":1},"val":"set"}
`), 0o600))

	for _, strategy := range []config.IncrementalStrategy{config.StrategyMerge, config.StrategyReplace} {
		t.Run(string(strategy), func(t *testing.T) {
			require.NoError(t, pipeline.New(&config.IngestConfig{
				SourceURI:           "jsonl://" + path,
				SourceTable:         "rows",
				DestURI:             destURI + "?json_type=variant",
				DestTable:           "dedup.variant_" + string(strategy),
				IncrementalStrategy: strategy,
				IncrementalKey:      "k",
				LoaderFileSize:      2,
				PrimaryKeys:         []string{"id"},
			}).Run(ctx))
			var keyType, winners string
			require.NoError(t, trinoDB.QueryRowContext(ctx, fmt.Sprintf(
				"SELECT max(typeof(k)), array_join(array_agg(val ORDER BY id), ',') FROM iceberg.dedup.variant_%s", strategy,
			)).Scan(&keyType, &winners))
			require.Equal(t, "variant", keyType)
			require.Equal(t, "latest,set", winners)
		})
	}
}

func writeDedupJSONL[T any](t *testing.T, rows []T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rows.jsonl")
	file, err := os.Create(path)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	encoder := json.NewEncoder(file)
	for _, row := range rows {
		require.NoError(t, encoder.Encode(row))
	}
	return "jsonl://" + path
}
