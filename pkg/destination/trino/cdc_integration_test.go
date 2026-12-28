//go:build integration

package trino

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	_ "github.com/bruin-data/ingestr/internal/testutil/quiettc"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func connectIcebergForCDC(t *testing.T, ctx context.Context, catalog, defaultSchema string) (*TrinoDestination, string) {
	t.Helper()

	uri := fmt.Sprintf("trino://test@%s/%s/%s", SharedIcebergAddress(t, catalog, defaultSchema), catalog, defaultSchema)
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })

	require.NoError(t, dest.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+quoteIdentifier(catalog)+"."+quoteIdentifier(defaultSchema)))
	return dest, uri
}

func TestTrinoCDCIntegration(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino CDC integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	t.Cleanup(cancel)

	dest, uri := connectIcebergForCDC(t, ctx, "cdc", "cdc_it")

	t.Run("managed CDC state", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, dest.ValidateManagedCDCState())
		require.Equal(t, "cdc", dest.ManagedCDCStateCatalog())
		require.True(t, dest.RequiresSerializedCDCRuns())
		require.Equal(t, 1000, dest.CDCStatePruneBatchSize())

		stateTable := "_bruin_staging._ingestr_cdc_state"
		stateSchema := &schema.TableSchema{Columns: []schema.Column{
			{Name: "event_id", DataType: schema.TypeString, MaxLength: 128},
			{Name: "state_version", DataType: schema.TypeString, MaxLength: 16},
			{Name: "connector_id", DataType: schema.TypeString, MaxLength: 64},
			{Name: "source_table", DataType: schema.TypeString, MaxLength: 1000},
			{Name: "destination_table", DataType: schema.TypeString, MaxLength: 1000},
			{Name: "state_kind", DataType: schema.TypeString, MaxLength: 32},
			{Name: "state_generation", DataType: schema.TypeInt64},
			{Name: "state_status", DataType: schema.TypeString, MaxLength: 32},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: "recorded_at", DataType: schema.TypeTimestampTZ},
		}}
		require.NoError(t, dest.PrepareCDCStateTable(ctx, stateTable, stateSchema))
		require.NoError(t, dest.EnsureCDCStatePositionColumn(ctx, stateTable))

		// Empty state & fence before any inserts.
		entries, err := dest.LoadCDCState(ctx, stateTable, "conn-1")
		require.NoError(t, err)
		require.Empty(t, entries)
		fence, err := dest.LoadCDCStateFence(ctx, stateTable, "conn-1")
		require.NoError(t, err)
		require.Zero(t, fence.Generation)
		require.Empty(t, fence.RunEventIDs)

		// Insert duplicate events, multiple generations, and a second connector.
		insertStateSQL := `INSERT INTO "cdc"."_bruin_staging"."_ingestr_cdc_state"
			("event_id", "state_version", "connector_id", "source_table", "destination_table", "state_kind", "state_generation", "state_status", "_cdc_lsn", "recorded_at")
			VALUES
			('ev-r1', '2', 'conn-1', 'public.orders', 'cdc_it.orders', 'run', 1, 'started', '00000001/00000010', CURRENT_TIMESTAMP),
			('ev-r2b', '2', 'conn-1', 'public.orders', 'cdc_it.orders', 'run', 2, 'started', '00000001/00000020', CURRENT_TIMESTAMP),
			('ev-r2a', '2', 'conn-1', 'public.orders', 'cdc_it.orders', 'run', 2, 'started', '00000001/00000020', CURRENT_TIMESTAMP),
			('ev-r2a', '2', 'conn-1', 'public.orders', 'cdc_it.orders', 'run', 2, 'started', '00000001/00000020', CURRENT_TIMESTAMP),
			('ev-cp', '2', 'conn-1', 'public.orders', 'cdc_it.orders', 'checkpoint', 2, 'completed', '00000001/00000050', CURRENT_TIMESTAMP),
			('ev-other', '2', 'conn-2', 'public.users', 'cdc_it.users', 'run', 9, 'started', '00000009/00000099', CURRENT_TIMESTAMP)`
		require.NoError(t, dest.Exec(ctx, insertStateSQL))

		entries, err = dest.LoadCDCState(ctx, stateTable, "conn-1")
		require.NoError(t, err)
		require.Len(t, entries, 4)

		fence, err = dest.LoadCDCStateFence(ctx, stateTable, "conn-1")
		require.NoError(t, err)
		require.Equal(t, int64(2), fence.Generation)
		require.Equal(t, []string{"ev-r2a", "ev-r2b"}, fence.RunEventIDs)

		// Delete events for conn-1 without affecting conn-2 or remaining conn-1 rows.
		require.NoError(t, dest.DeleteCDCStateEvents(ctx, stateTable, "conn-1", []string{"ev-r1", "ev-r2a"}))
		entries, err = dest.LoadCDCState(ctx, stateTable, "conn-1")
		require.NoError(t, err)
		require.Len(t, entries, 2)
		otherEntries, err := dest.LoadCDCState(ctx, stateTable, "conn-2")
		require.NoError(t, err)
		require.Len(t, otherEntries, 1)
	})

	t.Run("concurrent target claims", func(t *testing.T) {
		t.Parallel()
		claimTable := "_bruin_staging._ingestr_cdc_targets"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{
			Table: claimTable,
			Schema: &schema.TableSchema{Columns: []schema.Column{
				{Name: "destination_table", DataType: schema.TypeString, MaxLength: 2048},
				{Name: "connector_id", DataType: schema.TypeString, MaxLength: 64},
				{Name: "claimed_at", DataType: schema.TypeTimestampTZ},
			}},
		}))

		// Concurrent ClaimCDCTarget: exactly 1 connector wins, idempotent for winner, rejected for others.
		results := make([]error, 2)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func() {
				defer wg.Done()
				results[i] = dest.ClaimCDCTarget(ctx, claimTable, destination.CDCTargetClaim{
					DestinationTable: "cdc_it.raced_target",
					ConnectorID:      fmt.Sprintf("conn-%d", i),
					SourceTable:      "public.orders",
				})
			}()
		}
		wg.Wait()
		winners := 0
		for i, claimErr := range results {
			if claimErr == nil {
				winners++
				require.NoError(t, dest.ClaimCDCTarget(ctx, claimTable, destination.CDCTargetClaim{
					DestinationTable: "cdc_it.raced_target",
					ConnectorID:      fmt.Sprintf("conn-%d", i),
					SourceTable:      "public.orders",
				}))
			} else {
				require.ErrorContains(t, claimErr, "already claimed")
			}
		}
		require.Equal(t, 1, winners)
	})

	t.Run("run lease heartbeat, trimming, and concurrent takeover", func(t *testing.T) {
		t.Parallel()
		// Heartbeats renew the lock, and trimming keeps its table small.
		renewed, err := dest.acquireManagedCDCRunLeaseWithTimings(
			ctx, "trino-short-lease-conn", trinoCDCLeaseTTL, 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond,
		)
		require.NoError(t, err)
		held := renewed.(*trinoCDCRunLease)
		first := held.renewed.Load()
		require.Eventually(t, func() bool { return held.renewed.Load() != first }, 30*time.Second, 50*time.Millisecond)
		require.NoError(t, renewed.Err())
		require.NoError(t, renewed.Release())

		// Stop heartbeats before compacting so the file count is stable.
		held.trim(ctx, trinoCDCLeaseStatement)
		require.True(t, held.propertySet.Load(), "the metadata files of the lock table must be bounded")
		var files int
		require.NoError(t, dest.db.QueryRowContext(ctx, fmt.Sprintf(
			`SELECT COUNT(*) FROM cdc."_bruin_staging"."%s$files"`, held.name)).Scan(&files))
		require.Less(t, files, 10)

		// Two runs that find an expired lock at the same time: only one gets it. The table has the many rows
		// that older versions leave behind.
		stale := held.fqn()
		require.NoError(t, dest.Exec(ctx, "DROP TABLE "+stale))
		require.NoError(t, dest.Exec(ctx, fmt.Sprintf(
			`CREATE TABLE %s AS SELECT CAST('dead-owner' AS VARCHAR) AS "owner", CURRENT_TIMESTAMP - n * INTERVAL '1' MINUTE AS "heartbeat" FROM UNNEST(SEQUENCE(1, 5)) AS s(n)`,
			stale,
		)))
		var contenders sync.WaitGroup
		var mu sync.Mutex
		var winners []*trinoCDCRunLease
		for range 3 {
			contenders.Go(func() {
				won, err := dest.acquireManagedCDCRunLeaseWithTimings(
					ctx, "trino-short-lease-conn", trinoCDCLeaseTTL, trinoCDCLeaseHeartbeat, trinoCDCLeaseRetry, trinoCDCLockNoWait,
				)
				if err == nil {
					mu.Lock()
					winners = append(winners, won.(*trinoCDCRunLease))
					mu.Unlock()
				}
			})
		}
		contenders.Wait()
		require.Len(t, winners, 1)
		var rows int
		require.NoError(t, dest.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+stale).Scan(&rows))
		require.Equal(t, 1, rows)
		require.NoError(t, winners[0].Release())
	})

	t.Run("CDC MergeTable soft delete, hard delete, _cdc_unchanged_cols, and predicates", func(t *testing.T) {
		t.Parallel()
		cols := []schema.Column{
			{Name: "tenant", DataType: schema.TypeInt64},
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "payload", DataType: schema.TypeString},
			{Name: "RankCol", DataType: schema.TypeString},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
		}
		stageCols := append(slicesClone(cols), schema.Column{Name: destination.CDCUnchangedColsColumn, DataType: schema.TypeString})

		target := "cdc_it.merge_soft_target"
		stage := "_bruin_staging.merge_soft_stage"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: target, Schema: &schema.TableSchema{Columns: cols}}))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: stage, Schema: &schema.TableSchema{Columns: stageCols}}))
		inc, exists, err := dest.EnsureCDCTargetIncarnation(ctx, target)
		require.NoError(t, err)
		require.True(t, exists)

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."merge_soft_target" VALUES
			(1, 1, 'current', 'r0', '030', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 2, 'deleted', 'r0', '030', true, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 3, 'legacy', 'r0', NULL, false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 4, 'keep', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 5, 'old', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 6, 'clear', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 7, 'old', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 8, 'before', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 9, 'original', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC')`))

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."_bruin_staging"."merge_soft_stage" VALUES
			(1, 1, 'stale', 'rx', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 1, NULL, NULL, '025', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 2, 'resurrect', 'r1', '040', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 3, 'first', 'r1', '010', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 4, NULL, NULL, '010', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 5, 'new', 'r2', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 5, NULL, 'r3', '030', false, TIMESTAMP '2026-01-03 00:00:00.000000 UTC', '["PAYLOAD"]'),
			(1, 6, NULL, 'r2', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 6, NULL, 'r3', '030', false, TIMESTAMP '2026-01-03 00:00:00.000000 UTC', '["payload"]'),
			(1, 7, 'updated-then-deleted', 'r2', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 7, NULL, NULL, '030', true, TIMESTAMP '2026-01-03 00:00:00.000000 UTC', '[]'),
			(1, 8, 'same-lsn-update', 'r2', '010', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 8, NULL, NULL, '010', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 9, 'same-lsn-replay', 'r2', '010', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(2, 1, 'new-row', 'r1', '010', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(2, 2, NULL, NULL, '010', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]')`))

		mergeOpts := destination.MergeOptions{
			TargetTable:            target,
			StagingTable:           stage,
			PrimaryKeys:            []string{"tenant", "id"},
			Columns:                []string{"tenant", "id", "payload", "RankCol", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn, destination.CDCUnchangedColsColumn},
			CDCExpectedIncarnation: inc,
		}
		require.NoError(t, dest.MergeTable(ctx, mergeOpts))

		got := readMergeRows(t, ctx, dest.db, `"cdc"."cdc_it"."merge_soft_target"`)
		require.Equal(t, []string{
			"1/1:current:r0:030:false",
			"1/2:resurrect:r1:040:false",
			"1/3:first:r1:010:false",
			"1/4:keep:r0:010:true",
			"1/5:new:r3:030:false",
			"1/6:<null>:r3:030:false",
			"1/7:updated-then-deleted:r2:030:true",
			"1/8:same-lsn-update:r2:010:true",
			"1/9:original:r0:010:false",
			"2/1:new-row:r1:010:false",
			"2/2:<null>:<null>:010:true",
		}, got)

		// Hard delete mode with _cdc_unchanged_cols and IncrementalPredicate.
		hardTarget := "cdc_it.merge_hard_target"
		hardStage := "_bruin_staging.merge_hard_stage"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: hardTarget, Schema: &schema.TableSchema{Columns: cols}}))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: hardStage, Schema: &schema.TableSchema{Columns: stageCols}}))
		hardInc, _, err := dest.EnsureCDCTargetIncarnation(ctx, hardTarget)
		require.NoError(t, err)

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."merge_hard_target" VALUES
			(1, 1, 'keep-me', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 2, 'delete-me', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(1, 3, 'stale-delete-survivor', 'r0', '050', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC'),
			(2, 1, 'outside-pred', 'r0', '010', false, TIMESTAMP '2026-01-01 00:00:00.000000 UTC')`))

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."_bruin_staging"."merge_hard_stage" VALUES
			(1, 1, NULL, 'r2', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '["payload"]'),
			(1, 2, NULL, NULL, '010', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 3, NULL, NULL, '040', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 4, 'inserted', 'r1', '020', false, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(1, 5, 'never-inserted', 'r1', '020', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]'),
			(2, 1, NULL, NULL, '090', true, TIMESTAMP '2026-01-02 00:00:00.000000 UTC', '[]')`))

		require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
			TargetTable:            hardTarget,
			StagingTable:           hardStage,
			PrimaryKeys:            []string{"tenant", "id"},
			Columns:                []string{"tenant", "id", "payload", "RankCol", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn, destination.CDCUnchangedColsColumn},
			IncrementalPredicate:   `t."tenant" = 1`,
			CDCHardDelete:          true,
			CDCExpectedIncarnation: hardInc,
		}))

		gotHard := readMergeRows(t, ctx, dest.db, `"cdc"."cdc_it"."merge_hard_target"`)
		require.Equal(t, []string{
			"1/1:keep-me:r2:020:false",
			"1/3:stale-delete-survivor:r0:050:false",
			"1/4:inserted:r1:020:false",
			"2/1:outside-pred:r0:010:false",
		}, gotHard)
	})

	t.Run("TruncateCDCTableIfIncarnation and conditional SwapTable", func(t *testing.T) {
		t.Parallel()
		dest := NewTrinoDestination()
		require.NoError(t, dest.Connect(ctx, uri))
		defer func() { _ = dest.Close(ctx) }()
		_, hasAtomicMulti := any(dest).(destination.CDCMultiTableAtomicMerger)
		require.True(t, hasAtomicMulti)

		cols := []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "val", DataType: schema.TypeString},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
		}

		// Conditional truncate preserves incarnation comment.
		truncTarget := "cdc_it.trunc_target"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: truncTarget, Schema: &schema.TableSchema{Columns: cols}}))
		truncInc, exists, err := dest.EnsureCDCTargetIncarnation(ctx, truncTarget)
		require.NoError(t, err)
		require.True(t, exists)
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."trunc_target" VALUES (1, 'v1', '010', false, CURRENT_TIMESTAMP)`))

		require.ErrorContains(t, dest.TruncateCDCTableIfIncarnation(ctx, truncTarget, truncInc+"-bad"), "physical incarnation changed")
		require.NoError(t, dest.TruncateCDCTableIfIncarnation(ctx, truncTarget, truncInc))

		var count int
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "cdc"."cdc_it"."trunc_target"`).Scan(&count))
		require.Zero(t, count)
		afterTruncInc, _, err := dest.CDCTargetIncarnation(ctx, truncTarget)
		require.NoError(t, err)
		require.Equal(t, truncInc, afterTruncInc)

		// Conditional SwapTable across schemas (_bruin_staging -> cdc_it) preserves target incarnation in place.
		swapTarget := "cdc_it.swap_target"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: swapTarget, Schema: &schema.TableSchema{Columns: cols}}))
		oldTargetInc, _, err := dest.EnsureCDCTargetIncarnation(ctx, swapTarget)
		require.NoError(t, err)
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."swap_target" VALUES (1, 'stale', '001', false, CURRENT_TIMESTAMP)`))

		var swappedID int64
		var swappedVal string
		// Conditional SwapTable with an added column in staging evolves target additively and swaps atomically.
		evolvedCols := append(slicesClone(cols), schema.Column{Name: "tier", DataType: schema.TypeString}, schema.Column{Name: destination.CDCUnchangedColsColumn, DataType: schema.TypeString})
		evolvedStage := "_bruin_staging.swap_stage_evolved"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: evolvedStage, Schema: &schema.TableSchema{Columns: evolvedCols}, DropFirst: true}))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."_bruin_staging"."swap_stage_evolved" VALUES (99, 'evolved', '020', false, CURRENT_TIMESTAMP, 'gold', '[]')`))

		evolvedStgInc, evolvedResInc, err := dest.CDCConditionalSwapIncarnations(ctx, swapTarget, evolvedStage)
		require.NoError(t, err)
		require.Equal(t, oldTargetInc, evolvedResInc)
		// Readers must see either the old or new row throughout the swap.
		stopReader := make(chan struct{})
		readerErrCh := make(chan error, 1)
		go func() {
			defer close(readerErrCh)
			for {
				select {
				case <-stopReader:
					return
				default:
				}
				var count int
				if err := dest.db.QueryRowContext(ctx, `SELECT count(*) FROM cdc.cdc_it.swap_target`).Scan(&count); err != nil {
					readerErrCh <- err
					return
				}
				if count != 1 {
					readerErrCh <- fmt.Errorf("expected 1 visible row during swap, got %d", count)
					return
				}
			}
		}()
		swapErr := dest.SwapTable(ctx, destination.SwapOptions{
			TargetTable:                   swapTarget,
			StagingTable:                  evolvedStage,
			CDCExpectedIncarnation:        oldTargetInc,
			CDCExpectedStagingIncarnation: evolvedStgInc,
			CDCExpectedResultIncarnation:  evolvedResInc,
			Schema:                        &schema.TableSchema{Columns: evolvedCols},
		})
		close(stopReader)
		require.NoError(t, <-readerErrCh)
		require.NoError(t, swapErr)
		swapped, err := dest.GetTableSchema(ctx, swapTarget)
		require.NoError(t, err)
		require.False(t, destination.HasCDCUnchangedColsColumn(swapped.ColumnNames()))
		var swappedTier string
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT id, val, tier FROM "cdc"."cdc_it"."swap_target"`).Scan(&swappedID, &swappedVal, &swappedTier))
		require.Equal(t, int64(99), swappedID)
		require.Equal(t, "evolved", swappedVal)
		require.Equal(t, "gold", swappedTier)

		// Empty staging must not create a bogus NULL row.
		emptyAbsentTarget := "cdc_it.absent_empty_ok_target"
		emptyAbsentStage := "_bruin_staging.absent_empty_ok_stage"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: emptyAbsentStage, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		emptyStgInc, emptyResInc, err := dest.CDCConditionalSwapIncarnations(ctx, emptyAbsentTarget, emptyAbsentStage)
		require.NoError(t, err)
		require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{
			TargetTable:                   emptyAbsentTarget,
			StagingTable:                  emptyAbsentStage,
			CDCExpectedStagingIncarnation: emptyStgInc,
			CDCExpectedResultIncarnation:  emptyResInc,
			Schema:                        &schema.TableSchema{Columns: cols},
		}))
		var emptyTargetCount int
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "cdc"."cdc_it"."absent_empty_ok_target"`).Scan(&emptyTargetCount))
		require.Zero(t, emptyTargetCount)
	})

	t.Run("schema evolution leaves a replaced target alone", func(t *testing.T) {
		t.Parallel()
		const table = "cdc_it.evolve_target"
		column := func(dataType schema.DataType) schema.Column {
			return schema.Column{Name: "v", DataType: dataType, Nullable: true}
		}
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: table, DropFirst: true, Schema: &schema.TableSchema{Columns: []schema.Column{
			column(schema.TypeInt32), {Name: destination.CDCLSNColumn, DataType: schema.TypeString},
		}}}))
		incarnation, _, err := dest.EnsureCDCTargetIncarnation(ctx, table)
		require.NoError(t, err)
		requireColumns := func(want string) {
			t.Helper()
			var got string
			require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT array_join(array_agg(column_name || ' ' || data_type ORDER BY ordinal_position), ', ') FROM cdc.information_schema.columns WHERE table_schema = 'cdc_it' AND table_name = 'evolve_target'`).Scan(&got))
			require.Equal(t, want, got)
		}
		old := column(schema.TypeInt32)
		comparison := &schemaevolution.SchemaComparison{HasChanges: true, Changes: []schemaevolution.SchemaChange{
			{Type: schemaevolution.ChangeWidenType, ColumnName: "v", OldColumn: &old, NewColumn: column(schema.TypeInt64)},
			{Type: schemaevolution.ChangeAddColumn, ColumnName: "note", NewColumn: schema.Column{Name: "note", DataType: schema.TypeString, Nullable: true}},
		}}

		_, result, err := dest.ApplySchemaEvolutionIfIncarnation(ctx, table, comparison, incarnation)
		require.NoError(t, err)
		require.Equal(t, incarnation, result)
		requireColumns("v bigint, _cdc_lsn varchar, note varchar")
		require.NoError(t, dest.checkCDCIncarnation(ctx, table, incarnation))

		require.NoError(t, dest.Exec(ctx, `CREATE OR REPLACE TABLE cdc.cdc_it.evolve_target (v INTEGER, "_cdc_lsn" VARCHAR)`))
		_, _, err = dest.ApplySchemaEvolutionIfIncarnation(ctx, table, comparison, incarnation)
		require.ErrorContains(t, err, "physical incarnation changed")
		requireColumns("v integer, _cdc_lsn varchar")
	})

	t.Run("outside replacement protection for swap/merge/truncate, and JSON freeze resume", func(t *testing.T) {
		t.Parallel()
		dest := NewTrinoDestination()
		require.NoError(t, dest.Connect(ctx, uri))
		defer func() { _ = dest.Close(ctx) }()
		cols := []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "val", DataType: schema.TypeString},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
		}
		colNames := []string{"id", "val", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn}

		// A successor commit that lands after the final lease check must not be taken as the swap's baseline.
		succTarget := "cdc_it.successor_swap_target"
		succStage := "_bruin_staging.successor_swap_stage"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: succTarget, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: succStage, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		succInc, _, err := dest.EnsureCDCTargetIncarnation(ctx, succTarget)
		require.NoError(t, err)
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."successor_swap_target" VALUES (1, 'old-row', '001', false, CURRENT_TIMESTAMP)`))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."_bruin_staging"."successor_swap_stage" VALUES (2, 'stale-refresh', '010', false, CURRENT_TIMESTAMP)`))
		succStgInc, succResInc, err := dest.CDCConditionalSwapIncarnations(ctx, succTarget, succStage)
		require.NoError(t, err)
		dest.afterSwapPrecheck = func() {
			_ = dest.Exec(ctx, `INSERT INTO "cdc"."cdc_it"."successor_swap_target" VALUES (3, 'successor-commit', '090', false, CURRENT_TIMESTAMP)`)
		}
		err = dest.SwapTable(ctx, destination.SwapOptions{
			TargetTable:                   succTarget,
			StagingTable:                  succStage,
			CDCExpectedIncarnation:        succInc,
			CDCExpectedStagingIncarnation: succStgInc,
			CDCExpectedResultIncarnation:  succResInc,
			Schema:                        &schema.TableSchema{Columns: cols},
		})
		dest.afterSwapPrecheck = nil
		require.Error(t, err)
		var succCount, succRows int
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE id = 3) FROM "cdc"."cdc_it"."successor_swap_target"`).Scan(&succCount, &succRows))
		require.Equal(t, 2, succCount)
		require.Equal(t, 1, succRows, "the successor's commit must survive a stale conditional swap")

		// A commit after the precheck must block the fenced append.
		appendTarget := "cdc_it.fenced_append_target"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: appendTarget, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		appendInc, _, err := dest.EnsureCDCTargetIncarnation(ctx, appendTarget)
		require.NoError(t, err)
		appendRecords := func(id int64) <-chan source.RecordBatchResult {
			b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
				{Name: "id", Type: arrow.PrimitiveTypes.Int64},
				{Name: "val", Type: arrow.BinaryTypes.String, Nullable: true},
				{Name: destination.CDCLSNColumn, Type: arrow.BinaryTypes.String},
			}, nil))
			defer b.Release()
			b.Field(0).(*array.Int64Builder).Append(id)
			b.Field(1).(*array.StringBuilder).AppendNull()
			b.Field(2).(*array.StringBuilder).Append("070")
			ch := make(chan source.RecordBatchResult, 1)
			ch <- source.RecordBatchResult{Batch: b.NewRecordBatch()}
			close(ch)
			return ch
		}
		require.NoError(t, dest.WriteParallel(ctx, appendRecords(41), destination.WriteOptions{Table: appendTarget, CDCExpectedIncarnation: appendInc}))
		var appendCount int
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "cdc"."cdc_it"."fenced_append_target" WHERE id = 41`).Scan(&appendCount))
		require.Equal(t, 1, appendCount)
		dest.beforeGuardedAppend = func() {
			_ = dest.Exec(ctx, `DELETE FROM "cdc"."cdc_it"."fenced_append_target"`)
		}
		err = dest.WriteParallel(ctx, appendRecords(43), destination.WriteOptions{Table: appendTarget, CDCExpectedIncarnation: appendInc})
		dest.beforeGuardedAppend = nil
		require.ErrorContains(t, err, "snapshot changed concurrently before append")
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "cdc"."cdc_it"."fenced_append_target"`).Scan(&appendCount))
		require.Zero(t, appendCount, "a stale writer must not append on top of a successor's commit")

		// Inline SQL incarnation predicate leaves an externally replaced table completely untouched on truncate & merge.
		guardTarget := "cdc_it.guard_target"
		guardStage := "_bruin_staging.guard_stage"
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: guardTarget, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: guardStage, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		oldGuardInc, _, err := dest.EnsureCDCTargetIncarnation(ctx, guardTarget)
		require.NoError(t, err)
		metaBefore, oldMarker, err := dest.ensureCheckedCDCIncarnation(ctx, guardTarget, oldGuardInc)
		require.NoError(t, err)
		stalePred := trinoIncarnationExistsPredicate(metaBefore.catalog, metaBefore.schemaName, metaBefore.tableName, oldMarker)

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "cdc"."_bruin_staging"."guard_stage" VALUES (1, 'intruder-update', '999', false, CURRENT_TIMESTAMP), (2, 'intruder-insert', '999', false, CURRENT_TIMESTAMP)`))
		// External process replaces guard_target with a brand-new table carrying row (1, 'replacement-safe').
		require.NoError(t, dest.Exec(ctx, `CREATE OR REPLACE TABLE "cdc"."cdc_it"."guard_target" AS SELECT CAST(1 AS BIGINT) AS id, CAST('replacement-safe' AS VARCHAR) AS val, CAST('050' AS VARCHAR) AS "_cdc_lsn", false AS "_cdc_deleted", CURRENT_TIMESTAMP AS "_cdc_synced_at"`))

		require.NoError(t, dest.truncateCDCTableIfIncarnationLocked(ctx, guardTarget, metaBefore.fqn, stalePred, nil))
		require.NoError(t, dest.mergeCDCLocked(ctx, destination.MergeOptions{
			TargetTable:            guardTarget,
			StagingTable:           guardStage,
			PrimaryKeys:            []string{"id"},
			Columns:                colNames,
			CDCExpectedIncarnation: oldGuardInc,
		}, stalePred, nil))
		require.ErrorContains(t, dest.checkCDCIncarnation(ctx, guardTarget, oldGuardInc), "physical incarnation changed")

		var replacementCount int
		var replacementVal string
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(val) FROM "cdc"."cdc_it"."guard_target"`).Scan(&replacementCount, &replacementVal))
		require.Equal(t, 1, replacementCount)
		require.Equal(t, "replacement-safe", replacementVal)

		// JSON, JSON array, interval, and unconstrained decimal survive GetTableSchema + ContractFreeze resume.
		jsonResumeTable := "cdc_it.json_resume_target"
		sourceResumeSchema := &schema.TableSchema{
			Columns: []schema.Column{
				{Name: "id", DataType: schema.TypeInt64, Nullable: true},
				{Name: "payload", DataType: schema.TypeJSON, Nullable: true},
				{Name: "payloads", DataType: schema.TypeArray, ArrayType: schema.TypeJSON, Nullable: true},
				{Name: "span", DataType: schema.TypeInterval, Nullable: true},
				{Name: "amt", DataType: schema.TypeDecimal, Nullable: true},
				{Name: "label", DataType: schema.TypeString, Nullable: true},
			},
		}
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{
			Table:     jsonResumeTable,
			Schema:    sourceResumeSchema,
			DropFirst: true,
		}))
		inspectedSchema, err := dest.GetTableSchema(ctx, jsonResumeTable)
		require.NoError(t, err)
		require.NotNil(t, inspectedSchema)

		cmp, err := schemaevolution.Compare(sourceResumeSchema, inspectedSchema, &schemaevolution.CompareOptions{
			NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		})
		require.NoError(t, err)
		require.False(t, cmp.HasChanges)
		contractRes := schemaevolution.ApplyContract(schemaevolution.SchemaContract{Mode: schemaevolution.ContractFreeze}, cmp)
		require.False(t, contractRes.HasViolations())
	})

	t.Run("atomic publish rolls back on conflict", func(t *testing.T) {
		t.Parallel()
		dest, _ := connectIcebergForCDC(t, ctx, "atomicbatch", "cdc_it")
		cols := []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "val", DataType: schema.TypeString},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
		}
		colNames := []string{"id", "val", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn}

		t1 := "cdc_it.atomic_t1"
		t2 := "cdc_it.atomic_t2"
		s1 := "_bruin_staging.atomic_s1"
		s2 := "_bruin_staging.atomic_s2"

		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: t1, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: t2, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		inc1, _, err := dest.EnsureCDCTargetIncarnation(ctx, t1)
		require.NoError(t, err)
		inc2, _, err := dest.EnsureCDCTargetIncarnation(ctx, t2)
		require.NoError(t, err)

		require.NoError(t, dest.Exec(ctx, `INSERT INTO "atomicbatch"."cdc_it"."atomic_t1" VALUES (1, 'old1', '010', false, CURRENT_TIMESTAMP)`))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "atomicbatch"."cdc_it"."atomic_t2" VALUES (10, 'base10', '010', false, CURRENT_TIMESTAMP)`))

		var cnt1, journalRemaining int
		var val1 string
		// External INSERT into t2 right before t2's publishSQL advances t2$refs snapshot_id ->
		// t2's inline snapshot guard aborts publish, t1 rolls back cleanly, and t2's external INSERT row is NEVER wiped!
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: s1, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "atomicbatch"."_bruin_staging"."atomic_s1" VALUES (66, 'must-rollback-on-ext-insert', '045', false, CURRENT_TIMESTAMP)`))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: s2, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "atomicbatch"."_bruin_staging"."atomic_s2" VALUES (12, 'must-not-commit-t2', '030', false, CURRENT_TIMESTAMP)`))

		dest.beforeAtomicPublishStep = func(step int, _ string) error {
			if step == 1 {
				var publishedVal string
				if qErr := dest.db.QueryRowContext(ctx, `SELECT MAX(val) FROM "atomicbatch"."cdc_it"."atomic_t1"`).Scan(&publishedVal); qErr != nil {
					return qErr
				}
				if publishedVal != "must-rollback-on-ext-insert" {
					return fmt.Errorf("expected t1 to have published 'must-rollback-on-ext-insert' before step 1, got %q", publishedVal)
				}
				return dest.Exec(ctx, `INSERT INTO "atomicbatch"."cdc_it"."atomic_t2" VALUES (777, 'external-concurrent-insert', '095', false, CURRENT_TIMESTAMP)`)
			}
			return nil
		}
		err = dest.MergeCDCTablesAtomically(ctx, []destination.CDCAtomicTableMerge{
			{
				Truncate: true,
				Options: destination.MergeOptions{
					TargetTable:            t1,
					StagingTable:           s1,
					PrimaryKeys:            []string{"id"},
					Columns:                colNames,
					CDCExpectedIncarnation: inc1,
				},
			},
			{
				Options: destination.MergeOptions{
					TargetTable:            t2,
					StagingTable:           s2,
					PrimaryKeys:            []string{"id"},
					Columns:                colNames,
					CDCExpectedIncarnation: inc2,
				},
			},
		})
		dest.beforeAtomicPublishStep = nil
		require.ErrorContains(t, err, "physical incarnation changed")

		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(val) FROM "atomicbatch"."cdc_it"."atomic_t1"`).Scan(&cnt1, &val1))
		require.Equal(t, 1, cnt1)
		require.Equal(t, "old1", val1)

		var extCount, uncommittedCount int
		require.NoError(t, dest.db.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FILTER (WHERE id = 777 AND val = 'external-concurrent-insert'), COUNT(*) FILTER (WHERE id = 12) FROM "atomicbatch"."cdc_it"."atomic_t2"`,
		).Scan(&extCount, &uncommittedCount))
		require.Equal(t, 1, extCount, "external concurrent INSERT into t2 must not be wiped by atomic rollback")
		require.Zero(t, uncommittedCount, "t2's staged CDC row must not have published after snapshot conflict")
		require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "atomicbatch"."_bruin_staging"."__ingestr_cdc_batch_journal"`).Scan(&journalRemaining))
		require.Zero(t, journalRemaining)
	})

	t.Run("restarted writer recovers a journaled target first and recovery never rolls back over newer commits", func(t *testing.T) {
		t.Parallel()
		dest, uri := connectIcebergForCDC(t, ctx, "restart", "cdc_it")
		cols := []schema.Column{
			{Name: "id", DataType: schema.TypeInt64},
			{Name: "val", DataType: schema.TypeString},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString},
			{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean},
			{Name: destination.CDCSyncedAtColumn, DataType: schema.TypeTimestampTZ},
		}
		colNames := []string{"id", "val", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn}
		target := "cdc_it.restart_t1"
		targetFQN := `"restart"."cdc_it"."restart_t1"`
		stage := "_bruin_staging.restart_s1"
		journalFQN := qualifyTrinoTable("restart", trinoCDCLeaseSchema, trinoCDCBatchJournalTable)

		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: target, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		inc, _, err := dest.EnsureCDCTargetIncarnation(ctx, target)
		require.NoError(t, err)
		require.NoError(t, dest.Exec(ctx, `INSERT INTO `+targetFQN+` VALUES (1, 'base', '010', false, CURRENT_TIMESTAMP)`))
		require.NoError(t, dest.ensureSchemaExists(ctx, "restart", trinoCDCLeaseSchema))
		require.NoError(t, dest.ensureAtomicBatchJournalTable(ctx, journalFQN))

		simulateCrashedPublish := func(batchID string, dirtyID int, dirtyVal string) {
			_, marker, err := dest.ensureCheckedCDCIncarnation(ctx, target, inc)
			require.NoError(t, err)
			_, hasPre, preID, err := dest.readTrinoMainSnapshotRef(ctx, "restart", "cdc_it", "restart_t1")
			require.NoError(t, err)
			bakMarker, err := generateTrinoIncarnationMarker()
			require.NoError(t, err)
			bakName := formatTrinoAtomicStagingTableName("bak", time.Now().UnixMilli(), batchID, 0)
			require.NoError(t, dest.Exec(ctx, buildCreateTableFromStagingSQL(
				qualifyTrinoTable("restart", trinoCDCLeaseSchema, bakName),
				targetFQN,
				strings.Join(quoteColumns(colNames), ", "),
				dest.jsonType,
				trinoIncarnationCommentPrefix+bakMarker,
				"",
			)))
			require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`INSERT INTO %s VALUES (%d, '%s', '020', false, CURRENT_TIMESTAMP)`, targetFQN, dirtyID, dirtyVal)))
			shdName := formatTrinoAtomicStagingTableName("shd", time.Now().UnixMilli(), batchID, 0)
			require.NoError(t, dest.Exec(ctx, buildCreateTableFromStagingSQL(
				qualifyTrinoTable("restart", trinoCDCLeaseSchema, shdName),
				targetFQN,
				strings.Join(quoteColumns(colNames), ", "),
				dest.jsonType,
				trinoIncarnationCommentPrefix+bakMarker,
				"",
			)))
			require.NoError(t, dest.insertAtomicBatchJournalRows(ctx, journalFQN, batchID, "crashed-owner", 0, []*trinoAtomicTargetPlan{{
				index: 0, table: target, catalog: "restart", schemaName: "cdc_it", tableName: "restart_t1",
				expectedIncarnation: inc, targetMarker: marker,
				hasRefs: true, hasPreSnapshot: hasPre, preSnapshotID: preID,
				backupName: bakName, backupMarker: bakMarker,
				shadowName: shdName,
			}}))
		}
		readIDs := func() []string {
			rows, err := dest.db.QueryContext(ctx, `SELECT CAST(id AS VARCHAR) || ':' || val FROM `+targetFQN+` ORDER BY id`)
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			var out []string
			for rows.Next() {
				var v string
				require.NoError(t, rows.Scan(&v))
				out = append(out, v)
			}
			require.NoError(t, rows.Err())
			return out
		}
		journalRows := func(batchID string) int {
			var n int
			require.NoError(t, dest.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+journalFQN+` WHERE batch_id = '`+batchID+`'`).Scan(&n))
			return n
		}

		// The live-journal wait is covered by TestAcquireCDCTargetLocks_SettlesPendingAtomicBatches.
		// Start at expiry and verify that recovery precedes the new writer's merge.
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: stage, Schema: &schema.TableSchema{Columns: cols}, DropFirst: true}))
		require.NoError(t, dest.Exec(ctx, `INSERT INTO "restart"."_bruin_staging"."restart_s1" VALUES (3, 'after-restart', '030', false, CURRENT_TIMESTAMP)`))
		simulateCrashedPublish("restartb", 2, "crashed-partial")

		restarted := NewTrinoDestination()
		require.NoError(t, restarted.Connect(ctx, uri))
		defer func() { _ = restarted.Close(ctx) }()
		require.NoError(t, restarted.MergeTable(ctx, destination.MergeOptions{
			TargetTable:            target,
			StagingTable:           stage,
			PrimaryKeys:            []string{"id"},
			Columns:                colNames,
			CDCExpectedIncarnation: inc,
		}))
		require.Equal(t, []string{"1:base", "3:after-restart"}, readIDs())
		require.Zero(t, journalRows("restartb"))

		// Recovery must refuse to restore the pre-image when another commit landed on top of the
		// crashed batch's publish, instead of silently discarding that commit.
		simulateCrashedPublish("foreignb", 4, "crashed-again")
		require.NoError(t, dest.Exec(ctx, `INSERT INTO `+targetFQN+` VALUES (5, 'foreign-newer', '040', false, CURRENT_TIMESTAMP)`))
		_, _, err = restarted.CDCTargetIncarnation(ctx, target)
		require.ErrorContains(t, err, "refusing to roll back")
		require.Equal(t, []string{"1:base", "3:after-restart", "4:crashed-again", "5:foreign-newer"}, readIDs())
		require.Equal(t, 1, journalRows("foreignb"))
	})
}

func readMergeRows(t *testing.T, ctx context.Context, db *sql.DB, fqn string) []string {
	t.Helper()

	rows, err := db.QueryContext(ctx, fmt.Sprintf(
		`SELECT tenant, id, COALESCE(payload, '<null>'), COALESCE("RankCol", '<null>'), COALESCE(_cdc_lsn, '<null>'), _cdc_deleted FROM %s ORDER BY tenant, id`,
		fqn,
	))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var out []string
	for rows.Next() {
		var tenant, id int64
		var payload, rank, lsn string
		var deleted bool
		require.NoError(t, rows.Scan(&tenant, &id, &payload, &rank, &lsn, &deleted))
		out = append(out, fmt.Sprintf("%d/%d:%s:%s:%s:%t", tenant, id, payload, rank, lsn, deleted))
	}
	require.NoError(t, rows.Err())
	return out
}

func slicesClone[T any](in []T) []T {
	out := make([]T, len(in))
	copy(out, in)
	return out
}
