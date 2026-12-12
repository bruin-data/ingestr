package postgres_cdc

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pglogrepl"
	"github.com/stretchr/testify/require"
)

type chunkIdentityTestStore struct {
	*chunkTestStore
	identities map[string]source.CDCChunkTableIdentity
}

var _ source.CDCChunkTableIdentityProvider = (*chunkIdentityTestStore)(nil)

func (s *chunkIdentityTestStore) TableIdentities(context.Context) (map[string]source.CDCChunkTableIdentity, error) {
	return s.identities, nil
}

func makeChunkTestTable(name, incarnation, fingerprint string, cols ...schema.Column) source.SourceTableInfo {
	if len(cols) == 0 {
		cols = []schema.Column{{Name: "id", DataType: schema.TypeInt64}}
	}
	return source.SourceTableInfo{
		Name:              name,
		Incarnation:       incarnation,
		SchemaFingerprint: fingerprint,
		PrimaryKeys:       []string{"id"},
		Schema: addCDCColumns(&schema.TableSchema{
			Name:        name,
			PrimaryKeys: []string{"id"},
			Columns:     cols,
		}),
	}
}

func completedMultiTableChunkState(identity string) *chunkBootstrapState {
	return &chunkBootstrapState{
		Version:          1,
		Epoch:            "epoch-1",
		Identity:         identity,
		Slot:             "slot",
		Mode:             "inmemory",
		Execution:        "serial",
		SnapshotComplete: true,
		Applied:          100,
		Tables: map[string]*chunkTableState{
			"public.anchor": {
				Boundary:          FormatLSN(100),
				Done:              true,
				Incarnation:       "1001",
				SchemaFingerprint: "fp-anchor-v1",
				PrimaryKeys:       []string{"id"},
				DestTable:         "raw.anchor",
				DestIdentity:      "dest-anchor-v1",
			},
			"public.items": {
				Boundary:          FormatLSN(100),
				Done:              true,
				Incarnation:       "1002",
				SchemaFingerprint: "fp-items-v1",
				PrimaryKeys:       []string{"id"},
				DestTable:         "raw.items",
				DestIdentity:      "dest-items-v1",
			},
		},
	}
}

func defaultTableIdentities() map[string]source.CDCChunkTableIdentity {
	return map[string]source.CDCChunkTableIdentity{
		"public.anchor": {
			DestTable:            "raw.anchor",
			PhysicalIdentity:     "dest-anchor-v1",
			PreEvolutionIdentity: "dest-anchor-v1",
		},
		"public.items": {
			DestTable:            "raw.items",
			PhysicalIdentity:     "dest-items-v1",
			PreEvolutionIdentity: "dest-items-v1",
		},
	}
}

func TestReconcileChunkStateSchemaChangeRoutesOnlyChangedTable(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2",
			schema.Column{Name: "id", DataType: schema.TypeInt64},
			schema.Column{Name: "note", DataType: schema.TypeString},
		),
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, defaultTableIdentities())
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)
	require.True(t, state.Tables["public.anchor"].Done)
	require.Equal(t, "old-identity", state.Identity, "identity must not update until resnapshot commits")
}

func TestReconcileChunkStateOIDChangeRoutesToResnapshot(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "2002", "fp-items-v1"),
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, defaultTableIdentities())
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)
}

func TestReconcileChunkStateUnstartedTableSchemaChangeRoutesToResnapshot(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	state.Execution = "parallel"
	state.SnapshotComplete = false
	state.Tables["public.items"].Done = false
	state.Tables["public.items"].Initialized = false
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "parallel", nil, defaultTableIdentities())
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)
}

func TestReconcileChunkStateFailsClosedOnDestinationReplacement(t *testing.T) {
	for _, tc := range []struct {
		name          string
		itemsSchemaFP string
		modifyTI      func(map[string]source.CDCChunkTableIdentity)
		wantErr       string
	}{
		{
			name:          "external replacement without source change",
			itemsSchemaFP: "fp-items-v1",
			modifyTI: func(m map[string]source.CDCChunkTableIdentity) {
				ti := m["public.items"]
				ti.PhysicalIdentity = "dest-items-replaced"
				ti.PreEvolutionIdentity = "dest-items-replaced"
				m["public.items"] = ti
			},
			wantErr: "was replaced",
		},
		{
			name:          "external replacement even when source schema also changed",
			itemsSchemaFP: "fp-items-v2",
			modifyTI: func(m map[string]source.CDCChunkTableIdentity) {
				ti := m["public.items"]
				ti.PhysicalIdentity = "dest-items-after-evolve"
				ti.PreEvolutionIdentity = "dest-items-replaced-externally"
				m["public.items"] = ti
			},
			wantErr: "was replaced",
		},
		{
			name:          "destination table name changed",
			itemsSchemaFP: "fp-items-v2",
			modifyTI: func(m map[string]source.CDCChunkTableIdentity) {
				ti := m["public.items"]
				ti.DestTable = "raw.items_renamed"
				m["public.items"] = ti
			},
			wantErr: "destination table for public.items changed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := completedMultiTableChunkState("old-identity")
			tables := []source.SourceTableInfo{
				makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
				makeChunkTestTable("public.items", "1002", tc.itemsSchemaFP),
			}
			identities := defaultTableIdentities()
			tc.modifyTI(identities)

			_, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorContains(t, err, "--full-refresh")
		})
	}
}

func TestReconcileChunkStateAllowsStartupEvolutionRecreation(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
	}
	identities := defaultTableIdentities()
	identities["public.items"] = source.CDCChunkTableIdentity{
		DestTable:            "raw.items",
		PhysicalIdentity:     "dest-items-v2-evolved",
		PreEvolutionIdentity: "dest-items-v1",
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)
}

func TestReconcileChunkStateFailsClosedOnPrimaryKeyChange(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	changed := makeChunkTestTable("public.items", "1002", "fp-items-v2")
	changed.PrimaryKeys = []string{"tenant_id", "id"}
	changed.Schema.PrimaryKeys = []string{"tenant_id", "id"}
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		changed,
	}

	_, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, defaultTableIdentities())
	require.ErrorContains(t, err, "primary keys for public.items changed")
	require.ErrorContains(t, err, "--full-refresh")
}

func TestReconcileChunkStateSimultaneousTableSelectionAndSchemaChange(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	state.Tables["public.gone"] = &chunkTableState{
		Boundary: FormatLSN(100), Done: true,
		Incarnation: "1003", SchemaFingerprint: "fp-gone-v1",
		PrimaryKeys: []string{"id"}, DestTable: "raw.gone", DestIdentity: "dest-gone-v1",
	}

	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
		makeChunkTestTable("public.orders", "1004", "fp-orders-v1"),
	}
	identities := defaultTableIdentities()
	identities["public.orders"] = source.CDCChunkTableIdentity{
		DestTable:            "raw.orders",
		PhysicalIdentity:     "dest-orders-v1",
		PreEvolutionIdentity: "dest-orders-v1",
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
	require.NoError(t, err)
	require.NotContains(t, state.Tables, "public.gone")
	require.True(t, state.Tables["public.anchor"].Done)
	require.False(t, state.Tables["public.orders"].Done)
	require.Equal(t, "1004", state.Tables["public.orders"].Incarnation)
	require.Equal(t, "dest-orders-v1", state.Tables["public.orders"].DestIdentity)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)

	// Simultaneous table addition + external destination replacement on a
	// retained table must still fail closed.
	state2 := completedMultiTableChunkState("old-identity")
	badIdentities := defaultTableIdentities()
	badIdentities["public.orders"] = identities["public.orders"]
	bad := badIdentities["public.anchor"]
	bad.PhysicalIdentity = "dest-anchor-replaced"
	bad.PreEvolutionIdentity = "dest-anchor-replaced"
	badIdentities["public.anchor"] = bad
	_, err = reconcileChunkState(state2, tables, "new-identity", "serial", nil, badIdentities)
	require.ErrorContains(t, err, "destination table for public.anchor was replaced")
	require.ErrorContains(t, err, "--full-refresh")
}

func TestReconcileChunkStateLegacyCheckpointResnapshotAndFailClosed(t *testing.T) {
	legacyState := func() *chunkBootstrapState {
		return &chunkBootstrapState{
			Version: 1, Epoch: "epoch-legacy", Identity: "old-identity",
			Slot: "slot", Mode: "inmemory", Execution: "serial",
			SnapshotComplete: true, Applied: 100,
			Tables: map[string]*chunkTableState{
				"public.anchor": {Boundary: FormatLSN(100), Done: true},
				"public.items":  {Boundary: FormatLSN(100), Done: true},
			},
		}
	}

	// Legacy schema fingerprints in cdc_state are 18-char prefixes.
	anchorFP := "111111111111111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	itemsOldFP := "222222222222222222bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	itemsNewFP := "333333333333333333cccccccccccccccccccccccccccccccccccccccccccccc"
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", anchorFP),
		makeChunkTestTable("public.items", "2002", itemsNewFP),
	}

	t.Run("resnapshots changed table using last certified state", func(t *testing.T) {
		state := legacyState()
		identities := map[string]source.CDCChunkTableIdentity{
			"public.anchor": {
				DestTable:             "raw.anchor",
				PhysicalIdentity:      "dest-anchor-v1",
				PreEvolutionIdentity:  "dest-anchor-v1",
				LastCertifiedDest:     "raw.anchor",
				LastCertifiedPhysical: "dest-anchor-v1",
				LastCertifiedSource:   "1001",
				LastCertifiedSchema:   anchorFP[:18],
			},
			"public.items": {
				DestTable:             "raw.items",
				PhysicalIdentity:      "dest-items-v1",
				PreEvolutionIdentity:  "dest-items-v1",
				LastCertifiedDest:     "raw.items",
				LastCertifiedPhysical: "dest-items-v1",
				LastCertifiedSource:   "1002",
				LastCertifiedSchema:   itemsOldFP[:18],
			},
		}

		reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
		require.NoError(t, err)
		require.Len(t, reconciled.resnapshot, 1)
		require.Equal(t, "public.items", reconciled.resnapshot[0].Name)
		// Unchanged legacy table metadata is backfilled.
		require.Equal(t, "1001", state.Tables["public.anchor"].Incarnation)
		require.Equal(t, anchorFP, state.Tables["public.anchor"].SchemaFingerprint)
		require.Equal(t, "dest-anchor-v1", state.Tables["public.anchor"].DestIdentity)
		require.Equal(t, []string{"id"}, state.Tables["public.anchor"].PrimaryKeys)
	})

	t.Run("fails closed when legacy destination was replaced", func(t *testing.T) {
		state := legacyState()
		identities := map[string]source.CDCChunkTableIdentity{
			"public.anchor": {
				DestTable:             "raw.anchor",
				PhysicalIdentity:      "dest-anchor-v1",
				PreEvolutionIdentity:  "dest-anchor-v1",
				LastCertifiedDest:     "raw.anchor",
				LastCertifiedPhysical: "dest-anchor-v1",
				LastCertifiedSource:   "1001",
				LastCertifiedSchema:   anchorFP[:18],
			},
			"public.items": {
				DestTable:             "raw.items",
				PhysicalIdentity:      "dest-items-replaced",
				PreEvolutionIdentity:  "dest-items-replaced",
				LastCertifiedDest:     "raw.items",
				LastCertifiedPhysical: "dest-items-v1",
				LastCertifiedSource:   "1002",
				LastCertifiedSchema:   itemsOldFP[:18],
			},
		}

		_, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
		require.ErrorContains(t, err, "was replaced")
		require.ErrorContains(t, err, "--full-refresh")
	})

	t.Run("fails closed when unfinished legacy table lacks identity proof alongside changed table", func(t *testing.T) {
		state := &chunkBootstrapState{
			Version: 1, Epoch: "epoch-legacy-unfinished", Identity: "old-identity",
			Slot: "slot", Mode: "inmemory", Execution: "parallel",
			Applied: 100,
			Tables: map[string]*chunkTableState{
				"public.anchor": {Boundary: FormatLSN(100), Done: true},
				"public.items":  {Boundary: FormatLSN(100), Done: false, Initialized: true, After: []string{"500"}},
			},
		}
		// Table A (public.anchor) changed schema and has a completed certificate,
		// while unfinished legacy table B (public.items) has no DestIdentity and no
		// completed certificate (its destination was externally replaced).
		identities := map[string]source.CDCChunkTableIdentity{
			"public.anchor": {
				DestTable:             "raw.anchor",
				PhysicalIdentity:      "dest-anchor-v1",
				PreEvolutionIdentity:  "dest-anchor-v1",
				LastCertifiedDest:     "raw.anchor",
				LastCertifiedPhysical: "dest-anchor-v1",
				LastCertifiedSource:   "1001",
				LastCertifiedSchema:   anchorFP[:18],
			},
			"public.items": {
				DestTable:            "raw.items",
				PhysicalIdentity:     "dest-items-empty-replacement",
				PreEvolutionIdentity: "dest-items-empty-replacement",
			},
		}
		changedTables := []source.SourceTableInfo{
			makeChunkTestTable("public.anchor", "1001", itemsNewFP),
			makeChunkTestTable("public.items", "1002", itemsOldFP),
		}

		_, err := reconcileChunkState(state, changedTables, "new-identity", "parallel", nil, identities)
		require.ErrorContains(t, err, "lacks per-table identity proof for public.items")
		require.ErrorContains(t, err, "--full-refresh")
	})

	t.Run("fails closed when legacy proof omits source OID or schema", func(t *testing.T) {
		cases := []struct {
			name    string
			mutate  func(ti *source.CDCChunkTableIdentity)
			wantErr string
		}{
			{
				name:    "missing LastCertifiedSource",
				mutate:  func(ti *source.CDCChunkTableIdentity) { ti.LastCertifiedSource = "" },
				wantErr: "lacks per-table identity proof for public.anchor",
			},
			{
				name:    "missing LastCertifiedSchema",
				mutate:  func(ti *source.CDCChunkTableIdentity) { ti.LastCertifiedSchema = "" },
				wantErr: "lacks per-table identity proof for public.anchor",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				state := legacyState()
				anchorTI := source.CDCChunkTableIdentity{
					DestTable:             "raw.anchor",
					PhysicalIdentity:      "dest-anchor-v1",
					PreEvolutionIdentity:  "dest-anchor-v1",
					LastCertifiedDest:     "raw.anchor",
					LastCertifiedPhysical: "dest-anchor-v1",
					LastCertifiedSource:   "1001",
					LastCertifiedSchema:   anchorFP[:18],
				}
				tc.mutate(&anchorTI)
				identities := map[string]source.CDCChunkTableIdentity{
					"public.anchor": anchorTI,
					"public.items": {
						DestTable:             "raw.items",
						PhysicalIdentity:      "dest-items-v1",
						PreEvolutionIdentity:  "dest-items-v1",
						LastCertifiedDest:     "raw.items",
						LastCertifiedPhysical: "dest-items-v1",
						LastCertifiedSource:   "1002",
						LastCertifiedSchema:   itemsOldFP[:18],
					},
				}
				_, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, "--full-refresh")
			})
		}
	})

	t.Run("fails closed when checkpoint Identity is empty", func(t *testing.T) {
		state := completedMultiTableChunkState("")
		tablesUnchanged := []source.SourceTableInfo{
			makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
			makeChunkTestTable("public.items", "1002", "fp-items-v1"),
		}
		_, err := reconcileChunkState(state, tablesUnchanged, "new-identity", "serial", nil, defaultTableIdentities())
		require.ErrorContains(t, err, "source or destination changed")
	})

	t.Run("fails closed when legacy checkpoint has no identity provider", func(t *testing.T) {
		state := legacyState()
		_, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, nil)
		require.ErrorContains(t, err, "source or destination changed")
		require.ErrorContains(t, err, "--full-refresh")
	})
}

func TestReconcileChunkStateAllowsStaleEvolutionIntentAfterCheckpointUpdated(t *testing.T) {
	// If a crash happened right after checkpointResnapshot saved DestIdentity=v2
	// and before the durable evolution-intent key was deleted, TableIdentities
	// may still report PreEvolutionIdentity=v1 alongside PhysicalIdentity=v2.
	// The updated checkpoint already matches PhysicalIdentity=v2 and must resume
	// cleanly without resnapshotting or failing closed.
	state := completedMultiTableChunkState("new-identity")
	state.Tables["public.items"].DestIdentity = "dest-items-v2-evolved"
	state.Tables["public.items"].SchemaFingerprint = "fp-items-v2"

	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
	}
	identities := defaultTableIdentities()
	identities["public.items"] = source.CDCChunkTableIdentity{
		DestTable:            "raw.items",
		PhysicalIdentity:     "dest-items-v2-evolved",
		PreEvolutionIdentity: "dest-items-v1",
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "serial", nil, identities)
	require.NoError(t, err)
	require.Empty(t, reconciled.resnapshot)
}

func buildItemsTestBatch(t *testing.T, tableSchema *schema.TableSchema, ids []int64, notes []string, boundary pglogrepl.LSN) arrow.RecordBatch {
	t.Helper()
	arrowSchema := buildArrowSchema(tableSchema.Columns)
	b := array.NewRecordBuilder(memory.DefaultAllocator, arrowSchema)
	defer b.Release()
	lsn := FormatLSN(boundary)
	for i := range ids {
		b.Field(0).(*array.Int64Builder).Append(ids[i])
		b.Field(1).(*array.StringBuilder).Append(notes[i])
		b.Field(2).(*array.StringBuilder).Append(lsn)
		b.Field(3).(*array.BooleanBuilder).Append(false)
		b.Field(4).(*array.TimestampBuilder).Append(arrow.Timestamp(1000))
		b.Field(5).(*array.StringBuilder).Append("")
	}
	return b.NewRecordBatch()
}

type resnapshotRecordedEvents struct {
	markers []source.RecordBatchResult
	batches []struct {
		table string
		rows  int64
	}
	flushedTokens []source.CDCStateCommitToken
}

func startResnapshotConsumer(ctx context.Context, results <-chan source.RecordBatchResult) (*resnapshotRecordedEvents, <-chan error) {
	rec := &resnapshotRecordedEvents{}
	done := make(chan error, 1)
	go func() {
		for res := range results {
			if res.Truncate {
				rec.markers = append(rec.markers, res)
			}
			if res.Batch != nil {
				rec.batches = append(rec.batches, struct {
					table string
					rows  int64
				}{table: res.TableName, rows: res.Batch.NumRows()})
				res.Batch.Release()
			}
			if res.CDCFlush {
				tok, ok := res.CommitToken.(source.CDCStateCommitToken)
				if !ok {
					done <- nil
					return
				}
				rec.flushedTokens = append(rec.flushedTokens, tok)
				commit := tok.SourceCommitToken.(*chunkedCommit)
				if err := commit.persist(ctx); err != nil {
					done <- err
					return
				}
				commit.ack.Do(func() { close(commit.done) })
			}
		}
		done <- nil
	}()
	return rec, done
}

func TestChunkResnapshotSerialChunkedAndCrashResume(t *testing.T) {
	ctx := t.Context()
	store := &chunkIdentityTestStore{
		chunkTestStore: newChunkTestStore(),
		identities:     defaultTableIdentities(),
	}
	store.identity = "new-identity"
	store.values[source.CDCChunkEvolutionIntentKey] = []byte(`{"version":1,"tables":{"public.items":{"dest_table":"raw.items","pre_identity":"dest-items-v1","post_identity":"dest-items-v1"}}}`)

	initial := completedMultiTableChunkState("old-identity")
	initial.Tables["public.anchor"].Initialized = true
	initial.Tables["public.items"].Initialized = true
	initialBytes, err := json.Marshal(initial)
	require.NoError(t, err)
	store.values[chunkStateKey] = initialBytes

	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "2002", "fp-items-v2",
			schema.Column{Name: "id", DataType: schema.TypeInt64},
			schema.Column{Name: "note", DataType: schema.TypeString},
		),
	}
	schemas := map[string]*schema.TableSchema{
		"public.anchor": tables[0].Schema,
		"public.items":  tables[1].Schema,
	}

	// Run 1: detects schema/OID change on public.items, initializes chunked
	// resnapshot, copies Chunk 1 of 2, and crashes before Chunk 2.
	reconciled, err := reconcileChunkState(initial, tables, store.identity, "serial", nil, store.identities)
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)

	results1 := make(chan source.RecordBatchResult, 16)
	rec1, done1 := startResnapshotConsumer(ctx, results1)
	reader1 := &chunkReader{
		tables:           tables,
		options:          &source.CDCChunkedSnapshotOptions{Store: store, WALStaging: "inmemory", Execution: "serial", ChunkSize: 2, ChunkTimeout: 5 * time.Second, WALBufferBytes: 1 << 20},
		state:            initial,
		accum:            newBatchAccumulator(100, schemas),
		results:          results1,
		multi:            true,
		targetIdentity:   store.identity,
		tableIdentities:  store.identities,
		resnapshotTables: reconciled.resnapshot,
		floorLSNFn:       func(context.Context) (pglogrepl.LSN, error) { return 140, nil },
	}
	reader1.accum.durable = func() pglogrepl.LSN { return reader1.state.Applied }
	defer func() { _ = reader1.accum.toast.close() }()

	var run1ReadCalls int
	reader1.readChunkFn = func(_ context.Context, table source.SourceTableInfo, _ string, after, upper []string, size, _ int, _ int64, _ time.Duration, consume func(arrow.RecordBatch) error) (snapshotChunk, error) {
		run1ReadCalls++
		require.Equal(t, "public.items", table.Name)
		require.Empty(t, after)
		require.Empty(t, upper)
		require.Equal(t, 2, size)
		batch := buildItemsTestBatch(t, table.Schema, []int64{1, 2}, []string{"a", "b"}, 145)
		defer batch.Release()
		require.NoError(t, consume(batch))
		return snapshotChunk{LastKey: []string{"2"}, UpperKey: []string{"4"}, Boundary: 145, Done: false, Rows: 2}, nil
	}

	require.NoError(t, reader1.prepareResnapshot(ctx, true))
	require.False(t, reader1.state.SnapshotComplete)
	require.True(t, reader1.state.Tables["public.anchor"].Done)
	require.False(t, reader1.state.Tables["public.anchor"].Initialized, "untouched completed tables must have Initialized cleared when re-entering serial copy")
	require.False(t, reader1.state.Tables["public.items"].Done)
	require.Equal(t, FormatLSN(140), reader1.state.Tables["public.items"].Boundary)
	require.Equal(t, FormatLSN(140), reader1.state.Tables["public.items"].ReplayFrom)

	require.NoError(t, reader1.emitInitializationMarkers(ctx, true))
	require.NoError(t, reader1.checkpointResnapshotStart(ctx))
	require.NoError(t, reader1.copySerialChunk(ctx, tables[1]))
	close(results1)
	require.NoError(t, <-done1)

	require.Equal(t, 1, run1ReadCalls)
	require.Len(t, rec1.markers, 1, "only the changed table must be truncated")
	require.Equal(t, "public.items", rec1.markers[0].TableName)
	require.False(t, rec1.markers[0].CDCSnapshotResumed)
	rawIntent, err := store.Load(ctx, source.CDCChunkEvolutionIntentKey)
	require.NoError(t, err)
	require.Nil(t, rawIntent, "evolution intent must be cleared once resnapshot start checkpoint commits")

	midState, err := loadChunkState(ctx, store)
	require.NoError(t, err)
	require.Equal(t, "new-identity", midState.Identity)
	require.False(t, midState.SnapshotComplete)
	require.Equal(t, pglogrepl.LSN(100), midState.Applied)
	require.False(t, midState.Tables["public.items"].Done)
	require.True(t, midState.Tables["public.items"].Initialized)
	require.Equal(t, []string{"2"}, midState.Tables["public.items"].After)
	require.Equal(t, []string{"4"}, midState.Tables["public.items"].Upper)
	require.Equal(t, FormatLSN(140), midState.Tables["public.items"].ReplayFrom)
	require.True(t, midState.Tables["public.anchor"].Done)
	require.False(t, midState.Tables["public.anchor"].Initialized)

	// Run 2 (crash recovery after Chunk 1): must NOT resnapshot from scratch or
	// re-truncate public.items; must resume from After=["2"] and preserve ReplayFrom.
	reconciled2, err := reconcileChunkState(midState, tables, store.identity, "serial", nil, store.identities)
	require.NoError(t, err)
	require.Empty(t, reconciled2.resnapshot)
	require.Equal(t, map[string]string{"public.items": FormatLSN(140)}, midState.replayPositions())
	require.Equal(t, map[string]pglogrepl.LSN{"public.items": 140}, midState.staleRelationsBefore())

	results2 := make(chan source.RecordBatchResult, 16)
	rec2, done2 := startResnapshotConsumer(ctx, results2)
	reader2 := &chunkReader{
		tables:          tables,
		options:         &source.CDCChunkedSnapshotOptions{Store: store, WALStaging: "inmemory", Execution: "serial", ChunkSize: 2, ChunkTimeout: 5 * time.Second, WALBufferBytes: 1 << 20},
		state:           midState,
		accum:           newBatchAccumulator(100, schemas),
		results:         results2,
		multi:           true,
		targetIdentity:  store.identity,
		tableIdentities: store.identities,
	}
	reader2.accum.durable = func() pglogrepl.LSN { return reader2.state.Applied }
	defer func() { _ = reader2.accum.toast.close() }()

	var run2ReadCalls int
	reader2.readChunkFn = func(_ context.Context, table source.SourceTableInfo, _ string, after, upper []string, size, _ int, _ int64, _ time.Duration, consume func(arrow.RecordBatch) error) (snapshotChunk, error) {
		run2ReadCalls++
		require.Equal(t, "public.items", table.Name)
		require.Equal(t, []string{"2"}, after, "resumed chunk read must continue from saved cursor")
		require.Equal(t, []string{"4"}, upper)
		require.Equal(t, 2, size)
		batch := buildItemsTestBatch(t, table.Schema, []int64{3, 4}, []string{"c", "d"}, 148)
		defer batch.Release()
		require.NoError(t, consume(batch))
		return snapshotChunk{LastKey: []string{"4"}, UpperKey: []string{"4"}, Boundary: 148, Done: true, Rows: 2}, nil
	}

	require.NoError(t, reader2.emitInitializationMarkers(ctx, true))
	require.NoError(t, reader2.copySerialChunk(ctx, tables[1]))
	require.True(t, reader2.state.Tables["public.items"].Done)
	require.False(t, reader2.state.SnapshotComplete)

	// Replay WAL during serial catch-up:
	// - pre-DDL TRUNCATE on public.items at LSN 120 (< 140) is skipped
	// - untouched public.anchor TRUNCATE + INSERT at LSN 120 are allowed & applied
	// - post-floor INSERT on public.items at LSN 150 (>= 140) is applied
	require.NoError(t, reader2.apply(ctx, []DecodedChanges{
		{TableName: "public.items", LSN: 120, Changes: []Change{{Operation: "TRUNCATE", LSN: 120}}},
		{TableName: "public.anchor", LSN: 120, Changes: []Change{{Operation: "TRUNCATE", LSN: 120}, {Operation: "INSERT", LSN: 120, Values: []any{int64(99)}}}},
		{TableName: "public.items", LSN: 150, Changes: []Change{{Operation: "INSERT", LSN: 150, Values: []any{int64(5), "after-ddl"}}}},
	}))

	// Final serial catch-up certification certifies ONLY public.items.
	snapshots := make(map[string]string)
	for name, tbl := range reader2.state.Tables {
		if tbl.Initialized {
			snapshots[name] = tbl.Boundary
		}
	}
	reader2.state.SnapshotComplete = true
	require.NoError(t, reader2.checkpoint(ctx, 160, snapshots))
	close(results2)
	require.NoError(t, <-done2)

	require.Equal(t, 1, run2ReadCalls)
	require.Len(t, rec2.markers, 2)
	require.Equal(t, "public.items", rec2.markers[0].TableName)
	require.True(t, rec2.markers[0].CDCSnapshotResumed, "resumed resnapshot must NOT re-truncate already-copied chunks")
	require.False(t, rec2.markers[0].CDCWALTruncate)
	require.Equal(t, FormatLSN(140), rec2.markers[0].CDCSnapshotPosition)
	require.Equal(t, "new-identity", rec2.markers[0].CDCChunkedSnapshotIdentity)
	require.Equal(t, "public.anchor", rec2.markers[1].TableName)
	require.True(t, rec2.markers[1].CDCWALTruncate, "normal WAL truncate on untouched table must be preserved")

	var certifiedToken *source.CDCStateCommitToken
	for i := range rec2.flushedTokens {
		if len(rec2.flushedTokens[i].SnapshotPositions) > 0 {
			certifiedToken = &rec2.flushedTokens[i]
			break
		}
	}
	require.NotNil(t, certifiedToken, "serial completion must certify resnapshotted table in CDC_STATE")
	require.Equal(t, map[string]string{"public.items": FormatLSN(140)}, certifiedToken.SnapshotPositions)
	require.Equal(t, map[string]string{"public.items": "2002"}, certifiedToken.SnapshotIncarnations)
	require.Equal(t, map[string]string{"public.items": "fp-items-v2"}, certifiedToken.SnapshotSchemas)

	finalState, err := loadChunkState(ctx, store)
	require.NoError(t, err)
	require.True(t, finalState.SnapshotComplete)
	require.Equal(t, pglogrepl.LSN(160), finalState.Applied)
	require.Empty(t, finalState.Tables["public.items"].ReplayFrom)
}

func TestChunkResnapshotParallelJournalPreservationAndResume(t *testing.T) {
	ctx := t.Context()
	store := &chunkIdentityTestStore{
		chunkTestStore: newChunkTestStore(),
		identities:     defaultTableIdentities(),
	}
	store.identity = "new-identity"

	initial := completedMultiTableChunkState("old-identity")
	initial.Mode = "destination"
	initial.Execution = "parallel"
	initial.SnapshotComplete = false
	initialBytes, err := json.Marshal(initial)
	require.NoError(t, err)
	store.values[chunkStateKey] = initialBytes

	// Stage a pre-DDL WAL journal page that has not been replayed yet;
	// checkpointResnapshotStart must NOT prune or advance Consumed past it.
	journal := &chunkJournal{store: store, epoch: initial.Epoch}
	require.NoError(t, journal.load(ctx, 0))
	require.NoError(t, journal.append(ctx, []DecodedChanges{
		{
			TableName: "public.items",
			LSN:       120,
			Changes:   []Change{{Operation: "TRUNCATE", LSN: 120}},
		},
		{
			TableName: "public.anchor",
			LSN:       120,
			Changes:   []Change{{Operation: "INSERT", LSN: 120, Values: []any{int64(1)}}},
		},
	}, 120))

	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "2002", "fp-items-v2",
			schema.Column{Name: "id", DataType: schema.TypeInt64},
			schema.Column{Name: "note", DataType: schema.TypeString},
		),
	}
	schemas := map[string]*schema.TableSchema{
		"public.anchor": tables[0].Schema,
		"public.items":  tables[1].Schema,
	}

	reconciled, err := reconcileChunkState(initial, tables, store.identity, "parallel", nil, store.identities)
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)

	results := make(chan source.RecordBatchResult, 16)
	rec, consumerDone := startResnapshotConsumer(ctx, results)
	reader := &chunkReader{
		tables:           tables,
		options:          &source.CDCChunkedSnapshotOptions{Store: store, WALStaging: "destination", Execution: "parallel", ChunkSize: 2, ChunkTimeout: 5 * time.Second, WALBufferBytes: 1 << 20},
		state:            initial,
		journal:          journal,
		accum:            newBatchAccumulator(100, schemas),
		results:          results,
		multi:            true,
		targetIdentity:   store.identity,
		tableIdentities:  store.identities,
		resnapshotTables: reconciled.resnapshot,
		floorLSNFn:       func(context.Context) (pglogrepl.LSN, error) { return 140, nil },
	}
	reader.accum.durable = func() pglogrepl.LSN { return reader.state.Applied }
	defer func() { _ = reader.accum.toast.close() }()

	reader.readChunkFn = func(_ context.Context, table source.SourceTableInfo, _ string, after, _ []string, _ int, _ int, _ int64, _ time.Duration, consume func(arrow.RecordBatch) error) (snapshotChunk, error) {
		if len(after) == 0 {
			batch := buildItemsTestBatch(t, table.Schema, []int64{1, 2}, []string{"a", "b"}, 145)
			defer batch.Release()
			require.NoError(t, consume(batch))
			return snapshotChunk{LastKey: []string{"2"}, UpperKey: []string{"4"}, Boundary: 145, Done: false, Rows: 2}, nil
		}
		batch := buildItemsTestBatch(t, table.Schema, []int64{3, 4}, []string{"c", "d"}, 165)
		defer batch.Release()
		require.NoError(t, consume(batch))
		return snapshotChunk{LastKey: []string{"4"}, UpperKey: []string{"4"}, Boundary: 165, Done: true, Rows: 2}, nil
	}

	require.NoError(t, reader.prepareResnapshot(ctx, false))
	require.NoError(t, reader.emitInitializationMarkers(ctx, false))
	require.NoError(t, reader.checkpointResnapshotStart(ctx))

	// Verify durable checkpoint right after resnapshot initialization:
	// Consumed must remain 0 so unplayed WAL journal pages are preserved.
	startState, err := loadChunkState(ctx, store)
	require.NoError(t, err)
	require.Equal(t, "new-identity", startState.Identity)
	require.Equal(t, pglogrepl.LSN(100), startState.Applied)
	require.Equal(t, uint64(0), startState.Consumed, "unplayed journal pages must not be pruned during resnapshot start checkpoint")
	require.Equal(t, FormatLSN(140), startState.Tables["public.items"].ReplayFrom)
	require.False(t, startState.Tables["public.items"].Done)
	require.True(t, startState.Tables["public.items"].Initialized)

	// Chunk 1: read chunk, drain staged journal + post-floor WAL, checkpoint at LSN 160.
	prefetch1 := reader.startChunkRead(ctx, tables[1], reader.state.Applied)
	read1 := <-prefetch1.completed
	prefetch1.cancel()
	require.NoError(t, read1.err)
	require.NoError(t, reader.emitChunk(ctx, tables[1], prefetch1, read1, &source.CDCChunkTiming{}, false))
	require.NoError(t, closeChunkSpool(read1.spool))

	// Replay the staged journal: pre-DDL TRUNCATE on public.items at LSN 120 (< 140)
	// must be skipped, while public.anchor INSERT at LSN 120 must be applied.
	require.NoError(t, reader.drainCaptured(ctx))
	// Apply post-floor WAL on public.items at LSN 150 (>= 140).
	require.NoError(t, reader.apply(ctx, []DecodedChanges{
		{
			TableName: "public.items",
			LSN:       150,
			Changes:   []Change{{Operation: "INSERT", LSN: 150, Values: []any{int64(5), "after-ddl"}}},
		},
	}))
	reader.state.Tables["public.items"].Upper = read1.chunk.UpperKey
	reader.state.Tables["public.items"].After = read1.chunk.LastKey
	reader.state.Tables["public.items"].Done = read1.chunk.Done
	require.NoError(t, reader.checkpoint(ctx, 160, nil))

	midState, err := loadChunkState(ctx, store)
	require.NoError(t, err)
	require.Equal(t, pglogrepl.LSN(160), midState.Applied)
	require.Equal(t, uint64(1), midState.Consumed)
	require.Empty(t, midState.Tables["public.items"].ReplayFrom, "ReplayFrom must prune once Applied advances past floor")
	require.Equal(t, []string{"2"}, midState.Tables["public.items"].After)
	require.False(t, midState.Tables["public.items"].Done)
	require.True(t, midState.Tables["public.items"].Initialized)

	// Simulate crash after Chunk 1 and restart: must NOT resnapshot or re-truncate.
	recoveryReconciled, err := reconcileChunkState(midState.clone(), tables, store.identity, "parallel", nil, store.identities)
	require.NoError(t, err)
	require.Empty(t, recoveryReconciled.resnapshot)

	reader.state = midState
	require.NoError(t, reader.emitInitializationMarkers(ctx, false))

	// Chunk 2: finishes public.items and certifies it in CDC_STATE.
	prefetch2 := reader.startChunkRead(ctx, tables[1], reader.state.Applied)
	read2 := <-prefetch2.completed
	prefetch2.cancel()
	require.NoError(t, read2.err)
	require.NoError(t, reader.emitChunk(ctx, tables[1], prefetch2, read2, &source.CDCChunkTiming{}, false))
	require.NoError(t, closeChunkSpool(read2.spool))
	reader.state.Tables["public.items"].Upper = read2.chunk.UpperKey
	reader.state.Tables["public.items"].After = read2.chunk.LastKey
	reader.state.Tables["public.items"].Done = read2.chunk.Done
	require.NoError(t, reader.checkpoint(ctx, 170, map[string]string{"public.items": reader.state.Tables["public.items"].Boundary}))
	close(results)
	require.NoError(t, <-consumerDone)

	require.Len(t, rec.markers, 2)
	require.Equal(t, "public.items", rec.markers[0].TableName)
	require.False(t, rec.markers[0].CDCSnapshotResumed)
	require.Equal(t, "public.items", rec.markers[1].TableName)
	require.True(t, rec.markers[1].CDCSnapshotResumed, "restart after Chunk 1 must resume without re-truncating")

	var certified *source.CDCStateCommitToken
	for i := range rec.flushedTokens {
		if len(rec.flushedTokens[i].SnapshotPositions) > 0 {
			certified = &rec.flushedTokens[i]
			break
		}
	}
	require.NotNil(t, certified)
	require.Equal(t, map[string]string{"public.items": FormatLSN(140)}, certified.SnapshotPositions)
	require.Equal(t, map[string]string{"public.items": "2002"}, certified.SnapshotIncarnations)
	require.Equal(t, map[string]string{"public.items": "fp-items-v2"}, certified.SnapshotSchemas)

	var anchorRows, itemsRows int64
	for _, b := range rec.batches {
		switch b.table {
		case "public.anchor":
			anchorRows += b.rows
		case "public.items":
			itemsRows += b.rows
		}
	}
	require.Equal(t, int64(1), anchorRows, "untouched table WAL must be preserved")
	require.Equal(t, int64(5), itemsRows, "chunk 1 (2) + post-floor WAL (1) + chunk 2 (2)")

	finalState, err := loadChunkState(ctx, store)
	require.NoError(t, err)
	require.Equal(t, pglogrepl.LSN(170), finalState.Applied)
	require.True(t, finalState.Tables["public.items"].Done)
	require.Empty(t, finalState.Tables["public.items"].ReplayFrom)

	// Next run with identical tables and schemas must resume cleanly without resnapshotting.
	nextRun, err := reconcileChunkState(finalState.clone(), tables, store.identity, "parallel", nil, store.identities)
	require.NoError(t, err)
	require.Empty(t, nextRun.resnapshot)
}

func TestChunkResnapshotCheckChangesAndCaptureFiltering(t *testing.T) {
	state := completedMultiTableChunkState("new-identity")
	state.Execution = "parallel"
	state.SnapshotComplete = false
	state.Tables["public.items"].Done = false
	state.Tables["public.items"].Initialized = true
	state.Tables["public.items"].ReplayFrom = FormatLSN(140)

	r := &chunkReader{
		state:   state,
		options: &source.CDCChunkedSnapshotOptions{WALBufferBytes: 1 << 20},
	}

	// Pre-DDL TRUNCATE on resnapshotting table (< ReplayFrom) must be filtered out before checkChanges.
	require.NoError(t, r.capture(t.Context(), []DecodedChanges{
		{TableName: "public.items", LSN: 120, Changes: []Change{{Operation: "TRUNCATE", LSN: 120}}},
	}))
	require.Empty(t, r.pending)

	// TRUNCATE on untouched already-Done table must NOT fail while another table resnapshots.
	require.NoError(t, r.capture(t.Context(), []DecodedChanges{
		{TableName: "public.anchor", LSN: 125, Changes: []Change{{Operation: "TRUNCATE", LSN: 125}}},
	}))
	require.Len(t, r.pending, 1)

	// Post-floor TRUNCATE on resnapshotting table (>= ReplayFrom) must still fail closed.
	err := r.capture(t.Context(), []DecodedChanges{
		{TableName: "public.items", LSN: 150, Changes: []Change{{Operation: "TRUNCATE", LSN: 150}}},
	})
	require.ErrorContains(t, err, "truncated during bootstrap")
}

func TestChunkResnapshotResumesOtherUnfinishedTableWithTargetIdentity(t *testing.T) {
	state := completedMultiTableChunkState("old-identity")
	state.Execution = "parallel"
	state.SnapshotComplete = false
	state.Tables["public.orders"] = &chunkTableState{
		Boundary:          FormatLSN(100),
		Initialized:       true,
		Done:              false,
		After:             []string{"500"},
		Incarnation:       "1003",
		SchemaFingerprint: "fp-orders-v1",
		PrimaryKeys:       []string{"id"},
		DestTable:         "raw.orders",
		DestIdentity:      "dest-orders-v1",
	}
	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
		makeChunkTestTable("public.orders", "1003", "fp-orders-v1"),
	}
	identities := defaultTableIdentities()
	identities["public.orders"] = source.CDCChunkTableIdentity{
		DestTable:            "raw.orders",
		PhysicalIdentity:     "dest-orders-v1",
		PreEvolutionIdentity: "dest-orders-v1",
	}

	reconciled, err := reconcileChunkState(state, tables, "new-identity", "parallel", nil, identities)
	require.NoError(t, err)
	require.Len(t, reconciled.resnapshot, 1)
	require.Equal(t, "public.items", reconciled.resnapshot[0].Name)

	results := make(chan source.RecordBatchResult, 8)
	r := &chunkReader{
		tables:           tables,
		state:            state,
		results:          results,
		multi:            true,
		targetIdentity:   "new-identity",
		tableIdentities:  identities,
		resnapshotTables: reconciled.resnapshot,
		floorLSNFn:       func(context.Context) (pglogrepl.LSN, error) { return 140, nil },
	}
	require.NoError(t, r.prepareResnapshot(t.Context(), false))
	require.NoError(t, r.emitInitializationMarkers(t.Context(), false))
	close(results)

	var markers []source.RecordBatchResult
	for res := range results {
		markers = append(markers, res)
	}
	require.Len(t, markers, 2)
	require.Equal(t, "public.items", markers[0].TableName)
	require.False(t, markers[0].CDCSnapshotResumed)
	require.Equal(t, "public.orders", markers[1].TableName)
	require.True(t, markers[1].CDCSnapshotResumed)
	require.Equal(t, "new-identity", markers[1].CDCChunkedSnapshotIdentity, "other unfinished tables must resume with reconciled target identity")
}

func TestChunkStartReadEnforcesResnapshotFloorBoundary(t *testing.T) {
	table := makeChunkTestTable("public.items", "2002", "fp-items-v2",
		schema.Column{Name: "id", DataType: schema.TypeInt64},
		schema.Column{Name: "note", DataType: schema.TypeString},
	)
	state := completedMultiTableChunkState("new-identity")
	state.Applied = 100
	state.Tables["public.items"].Done = false
	state.Tables["public.items"].Initialized = true
	state.Tables["public.items"].Boundary = FormatLSN(140)
	state.Tables["public.items"].ReplayFrom = FormatLSN(140)

	r := &chunkReader{
		tables:  []source.SourceTableInfo{table},
		options: &source.CDCChunkedSnapshotOptions{ChunkSize: 10, ChunkTimeout: 5 * time.Second},
		state:   state,
		readChunkFn: func(context.Context, source.SourceTableInfo, string, []string, []string, int, int, int64, time.Duration, func(arrow.RecordBatch) error) (snapshotChunk, error) {
			return snapshotChunk{Boundary: 130, Done: true}, nil
		},
	}

	prefetch := r.startChunkRead(t.Context(), table, state.Applied)
	read := <-prefetch.completed
	prefetch.cancel()
	require.ErrorContains(t, read.err, "precedes applied WAL")
}

func TestChunkInitializeFailsClosedOnSlotOrModeChangeEvenWithSchemaChange(t *testing.T) {
	store := &chunkIdentityTestStore{
		chunkTestStore: newChunkTestStore(),
		identities:     defaultTableIdentities(),
	}
	store.identity = "new-identity"
	saved := completedMultiTableChunkState("old-identity")
	data, err := json.Marshal(saved)
	require.NoError(t, err)
	store.values[chunkStateKey] = data

	reader := &chunkReader{
		tables: []source.SourceTableInfo{
			makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
			makeChunkTestTable("public.items", "1002", "fp-items-v2"),
		},
		options: &source.CDCChunkedSnapshotOptions{
			Store:      store,
			WALStaging: "inmemory",
			Execution:  "serial",
		},
	}

	_, _, err = reader.initialize(t.Context(), "other-slot", nil)
	require.ErrorContains(t, err, "slot, execution, or WAL staging mode changed")
	require.ErrorContains(t, err, "--full-refresh")
}

func TestChunkCheckpointClearsOrphanedEvolutionIntent(t *testing.T) {
	ctx := t.Context()
	identities := defaultTableIdentities()
	identities["public.items"] = source.CDCChunkTableIdentity{
		DestTable:            "raw.items",
		PhysicalIdentity:     "dest-items-v2",
		PreEvolutionIdentity: "dest-items-v1",
	}
	store := &chunkIdentityTestStore{
		chunkTestStore: newChunkTestStore(),
		identities:     identities,
	}
	store.identity = "new-identity"
	store.values[source.CDCChunkEvolutionIntentKey] = []byte(`{"version":1,"tables":{"public.items":{"dest_table":"raw.items","pre_identity":"dest-items-v1","post_identity":"dest-items-v2"}}}`)

	tables := []source.SourceTableInfo{
		makeChunkTestTable("public.anchor", "1001", "fp-anchor-v1"),
		makeChunkTestTable("public.items", "1002", "fp-items-v2"),
	}
	state := completedMultiTableChunkState("new-identity")
	state.Tables["public.items"].DestIdentity = "dest-items-v2"
	state.Tables["public.items"].SchemaFingerprint = "fp-items-v2"

	results := make(chan source.RecordBatchResult, 4)
	schemas := map[string]*schema.TableSchema{
		"public.anchor": tables[0].Schema,
		"public.items":  tables[1].Schema,
	}
	reader := &chunkReader{
		tables:          tables,
		options:         &source.CDCChunkedSnapshotOptions{Store: store, WALStaging: "inmemory", Execution: "serial", ChunkSize: 100, WALBufferBytes: 1 << 20},
		state:           state,
		accum:           newBatchAccumulator(100, schemas),
		results:         results,
		multi:           true,
		targetIdentity:  store.identity,
		tableIdentities: identities,
	}
	reader.accum.durable = func() pglogrepl.LSN { return reader.state.Applied }
	defer func() { _ = reader.accum.toast.close() }()

	done := make(chan error, 1)
	go func() {
		for res := range results {
			if res.CDCFlush {
				tok := res.CommitToken.(source.CDCStateCommitToken)
				commit := tok.SourceCommitToken.(*chunkedCommit)
				if err := commit.persist(ctx); err != nil {
					done <- err
					return
				}
				commit.ack.Do(func() { close(commit.done) })
			}
		}
		done <- nil
	}()

	require.NoError(t, reader.checkpoint(ctx, 120, nil))
	close(results)
	require.NoError(t, <-done)

	raw, err := store.Load(ctx, source.CDCChunkEvolutionIntentKey)
	require.NoError(t, err)
	require.Nil(t, raw, "ordinary checkpoint must clear orphaned evolution intent when no resnapshot is pending")
	require.True(t, reader.evolutionIntentCleared)

	// Also verify clearing orphaned evolution intent when tableIdentities no
	// longer lists any evolving table (e.g., after table removal or --full-refresh).
	store.values[source.CDCChunkEvolutionIntentKey] = []byte(`{"version":1,"tables":{"public.removed":{"dest_table":"raw.removed","pre_identity":"v1","post_identity":"v2"}}}`)
	reader.tableIdentities = defaultTableIdentities()
	reader.evolutionIntentCleared = false
	reader.clearEvolutionIntent(ctx)
	raw, err = store.Load(ctx, source.CDCChunkEvolutionIntentKey)
	require.NoError(t, err)
	require.Nil(t, raw, "clearEvolutionIntent must delete orphaned intent even when evolved table is absent from tableIdentities")
	require.True(t, reader.evolutionIntentCleared)
}
