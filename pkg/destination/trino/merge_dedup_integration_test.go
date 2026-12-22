//go:build integration

package trino_test

import (
	"context"
	"database/sql"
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

type dedupRow struct {
	Tenant int64  `json:"tenant"`
	ID     int64  `json:"id"`
	Ver    *int64 `json:"ver"`
	Val    string `json:"val"`
}

type dedupKey struct{ tenant, id int64 }

func (r dedupRow) String() string {
	ver := "NULL"
	if r.Ver != nil {
		ver = fmt.Sprint(*r.Ver)
	}
	return fmt.Sprintf("%d|%d|%s|%s", r.Tenant, r.ID, ver, r.Val)
}

// dedupBatch lists, per id, the incremental key of each duplicate in arrival
// order. Rows are emitted round by round so one key's duplicates land in
// different INSERT statements (100 rows each).
func dedupBatch(label string, tenants []int64, versions map[int64][]any) []dedupRow {
	const filler = 40
	var rows []dedupRow
	for round := range 5 {
		for _, tenant := range tenants {
			for id := int64(1); id <= int64(len(versions)); id++ {
				if round >= len(versions[id]) {
					continue
				}
				row := dedupRow{Tenant: tenant, ID: id, Val: fmt.Sprintf("%s-t%d-id%d-r%d", label, tenant, id, round)}
				if v, ok := versions[id][round].(int); ok {
					ver := int64(v) + tenant*1000
					row.Ver = &ver
				}
				rows = append(rows, row)
			}
			for i := range int64(filler) {
				ver := int64(round)
				rows = append(rows, dedupRow{Tenant: tenant, ID: 1000*tenant + i, Ver: &ver, Val: fmt.Sprintf("%s-filler-r%d", label, round)})
			}
		}
	}
	return rows
}

// acceptedWinners returns the rows that may survive for each key: those with the
// greatest incremental key, NULL being lowest, or any duplicate without one.
func acceptedWinners(rows []dedupRow, key func(dedupRow) dedupKey, ordered bool) map[dedupKey][]string {
	best := map[dedupKey]*int64{}
	accepted := map[dedupKey][]string{}
	for _, row := range rows {
		k := key(row)
		if _, seen := accepted[k]; seen && ordered {
			current := best[k]
			switch {
			case row.Ver == nil && current != nil, row.Ver != nil && current != nil && *row.Ver < *current:
				continue
			case row.Ver != nil && (current == nil || *row.Ver > *current):
				accepted[k] = nil
			}
		}
		best[k] = row.Ver
		accepted[k] = append(accepted[k], row.String())
	}
	return accepted
}

func TestTrinoMergeAndReplaceDuplicateKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino duplicate key integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()
	destURI, trinoDB := startTrinoIcebergContainer(t, ctx, "dedup")

	first := map[int64][]any{
		1: {50, 40, 30, 20, 10},     // newest first
		2: {10, 20, 30, 40, 50},     // newest last
		3: {10, 20, 50, 40, 30},     // newest in the middle
		4: {10, 50, 20, 50, 30},     // tie on the newest
		5: {nil, 10, 20, nil, -5},   // NULLs around non-NULLs
		6: {nil, nil},               // only NULLs
		7: {-30, nil, -10, nil, -2}, // negative values beat NULL
		8: {10},                     // no duplicate
	}
	second := map[int64][]any{
		1: {60, 70, 65},
		2: {80, 60},
		3: {5, 6, 4}, // older than the row already in the target
		4: {nil, nil},
		5: {nil, 90},
		6: {1, nil, 2},
		7: {60, 60, nil},
	}

	for _, strategy := range []config.IncrementalStrategy{config.StrategyMerge, config.StrategyReplace} {
		for _, composite := range []bool{false, true} {
			for _, incrementalKey := range []string{"ver", ""} {
				name := fmt.Sprintf("%s_composite_%t_ordered_%t", strategy, composite, incrementalKey != "")
				t.Run(name, func(t *testing.T) {
					primaryKeys, tenants := []string{"id"}, []int64{1}
					key := func(r dedupRow) dedupKey { return dedupKey{id: r.ID} }
					if composite {
						primaryKeys, tenants = []string{"tenant", "id"}, []int64{1, 2}
						key = func(r dedupRow) dedupKey { return dedupKey{tenant: r.Tenant, id: r.ID} }
					}
					batch1, batch2 := dedupBatch("a", tenants, first), dedupBatch("b", tenants, second)

					want := map[dedupKey][]string{}
					for i, batch := range [][]dedupRow{batch1, batch1, batch2, batch2} {
						if strategy == config.StrategyReplace {
							clear(want)
						}
						for k, rows := range acceptedWinners(batch, key, incrementalKey != "") {
							want[k] = rows
						}
						require.NoError(t, pipeline.New(&config.IngestConfig{
							SourceURI:           writeDedupJSONL(t, batch),
							SourceTable:         "rows",
							DestURI:             destURI,
							DestTable:           "dedup." + name,
							IncrementalStrategy: strategy,
							IncrementalKey:      incrementalKey,
							PrimaryKeys:         primaryKeys,
						}).Run(ctx))

						got := readDedupRows(t, ctx, trinoDB, name)
						require.Len(t, got, len(want), "run %d", i+1)
						for _, row := range got {
							require.Contains(t, want[key(row)], row.String(), "run %d", i+1)
						}
					}
				})
			}
		}
	}
}

func TestTrinoMergeVariantIncrementalKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino variant key integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	destURI, trinoDB := startTrinoIcebergContainer(t, ctx, "dedup")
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

func readDedupRows(t *testing.T, ctx context.Context, db *sql.DB, table string) []dedupRow {
	t.Helper()
	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT tenant, id, ver, val FROM iceberg.dedup.%s ORDER BY tenant, id", table))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []dedupRow
	for rows.Next() {
		var row dedupRow
		require.NoError(t, rows.Scan(&row.Tenant, &row.ID, &row.Ver, &row.Val))
		got = append(got, row)
	}
	require.NoError(t, rows.Err())
	return got
}
