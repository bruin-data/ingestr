package databricks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	dbsql "github.com/databricks/databricks-sdk-go/service/sql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergeTableWithUserCDCDeletedColumnUsesPlainMerge(t *testing.T) {
	var merges []string
	dest, _ := newTestDatabricksDestination(t, func(stmt string, _ dbsql.ExecuteStatementRequest) (dbsql.StatementResponse, error) {
		if strings.HasPrefix(stmt, "MERGE INTO ") {
			merges = append(merges, stmt)
		}
		return dbsql.StatementResponse{}, nil
	})

	require.NoError(t, dest.MergeTable(context.Background(), destination.MergeOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
		Columns:      []string{"id", "value", "_cdc_deleted"},
		PrimaryKeys:  []string{"id"},
	}))
	require.Len(t, merges, 1)
	assert.NotContains(t, merges[0], "_cdc_lsn")
	assert.NotContains(t, merges[0], "_cdc_synced_at")
	assert.Contains(t, merges[0], "target.`_cdc_deleted` = source.`_cdc_deleted`")

	assert.True(t, isCDCMergeColumns([]string{"id", "_CDC_LSN", "_cdc_deleted", "_cdc_synced_at"}))
	assert.False(t, isCDCMergeColumns([]string{"id", "_cdc_lsn", "_cdc_synced_at"}))
}

func TestSwapTableRollbackNeverHandsAConcurrentReplacementToStagingCleanup(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	oldRef := quoteTableParts("main", "analytics", swapOldTableName("main", "analytics", "orders"))
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	published := false
	replaced := false
	uc.onStmt = func(stmt string, state *mockUCState) error {
		if strings.HasPrefix(stmt, "ALTER TABLE "+stagingRef+" RENAME TO "+liveOrdersRef) {
			published = true
			return nil
		}
		if published && !replaced {
			replaced = true
			state.tables[liveOrdersRef] = mockUCTable{id: "uuid-concurrent", rows: 77}
		}
		return nil
	}
	dest, _ := newTestDatabricksDestination(t, uc.handle)

	err := dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:                   "analytics.orders",
		StagingTable:                  "ingestr_staging.stg_orders",
		CDCExpectedIncarnation:        destination.CDCTargetKey("main", "analytics", "orders", "uuid-orig"),
		CDCExpectedStagingIncarnation: destination.CDCTargetKey("main", "ingestr_staging", "stg_orders", "uuid-stg"),
		CDCExpectedResultIncarnation:  destination.CDCTargetKey("main", "analytics", "orders", "uuid-stg"),
	})
	require.ErrorContains(t, err, "physical incarnation changed after swap")
	require.True(t, replaced)

	_, inStaging := uc.getTable(stagingRef)
	assert.False(t, inStaging, "the concurrent table must not be parked where the strategy drops staging")

	uc.mu.Lock()
	defer uc.mu.Unlock()
	var concurrentRef string
	for ref, tbl := range uc.tables {
		if tbl.id == "uuid-concurrent" {
			concurrentRef = ref
		}
	}
	require.NotEmpty(t, concurrentRef, "concurrent replacement must be preserved")
	assert.Contains(t, concurrentRef, "__ingestr_swap_orphan_orders_")
	assert.Equal(t, "uuid-orig", uc.tables[liveOrdersRef].id)
	_, oldLeft := uc.tables[oldRef]
	assert.False(t, oldLeft)
}

func TestSwapTableKeepsBackupParkedByAnotherSwap(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	oldRef := quoteTableParts("main", "analytics", swapOldTableName("main", "analytics", "orders"))
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	published := false
	uc.onStmt = func(stmt string, state *mockUCState) error {
		if strings.HasPrefix(stmt, "ALTER TABLE "+stagingRef+" RENAME TO "+liveOrdersRef) {
			published = true
			return nil
		}
		if published && strings.HasPrefix(stmt, "ALTER TABLE "+oldRef+" RENAME TO ") && strings.Contains(stmt, "__ingestr_swap_drop_orders_") {
			// Another process's swap moved our backup aside and parked its own
			// displaced table under the same deterministic name.
			state.tables[oldRef] = mockUCTable{id: "uuid-other-backup", rows: 5}
		}
		return nil
	}
	dest, stmts := newTestDatabricksDestination(t, uc.handle)

	require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
	}))
	backup, ok := uc.getTable(oldRef)
	require.True(t, ok, "another swap's backup must not be dropped")
	assert.Equal(t, "uuid-other-backup", backup.id)
	for _, stmt := range *stmts {
		assert.False(t, strings.HasPrefix(stmt, "DROP TABLE"), "no backup may be dropped: %s", stmt)
	}

	uc2 := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	dest2, _ := newTestDatabricksDestination(t, uc2.handle)
	require.NoError(t, dest2.SwapTable(ctx, destination.SwapOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
	}))
	_, ok = uc2.getTable(oldRef)
	assert.False(t, ok, "own backup is still dropped after a clean swap")
	uc2.mu.Lock()
	for ref, tbl := range uc2.tables {
		assert.NotEqual(t, "uuid-orig", tbl.id, "displaced table must be dropped, found at %s", ref)
	}
	uc2.mu.Unlock()
}

func TestSwapBackupLeftByFailedCleanupIsNotResurrected(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	oldRef := quoteTableParts("main", "analytics", swapOldTableName("main", "analytics", "orders"))
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	published := false
	uc.onStmt = func(stmt string, _ *mockUCState) error {
		if strings.HasPrefix(stmt, "ALTER TABLE "+stagingRef+" RENAME TO "+liveOrdersRef) {
			published = true
		}
		if published && strings.HasPrefix(stmt, "DROP TABLE IF EXISTS ") && strings.Contains(stmt, "__ingestr_swap_drop_orders_") {
			return errors.New("transient warehouse error")
		}
		return nil
	}
	dest, _ := newTestDatabricksDestination(t, uc.handle)
	require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
	}))
	_, ok := uc.getTable(oldRef)
	require.False(t, ok, "a failed drop must not leave the superseded table in the recovery slot")

	uc.mu.Lock()
	delete(uc.tables, liveOrdersRef)
	uc.mu.Unlock()
	_, exists, err := dest.CDCTargetIncarnation(ctx, "analytics.orders")
	require.NoError(t, err)
	assert.False(t, exists, "an intentionally dropped target must stay dropped")
}

func TestPlainMergeSkipsStagingOnlyCDCColumns(t *testing.T) {
	dest := &DatabricksDestination{catalog: "main", schemaName: "analytics"}
	sql := dest.buildNonCDCMergeSQL(destination.MergeOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
		Columns:      []string{"id", "value", destination.CDCUnchangedColsColumn},
		PrimaryKeys:  []string{"id"},
	})
	assert.NotContains(t, sql, destination.CDCUnchangedColsColumn)
	assert.Contains(t, sql, "target.`value` = source.`value`")
}

func TestLateClaimIsKeptWhenTargetAppearsOrLeaseIsLost(t *testing.T) {
	ctx := context.Background()
	uc := newMockUCState(nil)
	dest, _ := newTestDatabricksDestination(t, uc.handle)

	assert.True(t, dest.claimCleanupSafe(ctx, "analytics.orders"))

	uc.setTable(liveOrdersRef, mockUCTable{id: "uuid-successor", rows: 1})
	assert.False(t, dest.claimCleanupSafe(ctx, "analytics.orders"), "a successor's live target keeps the claim")

	uc.mu.Lock()
	delete(uc.tables, liveOrdersRef)
	uc.mu.Unlock()
	lost := &lostLease{done: make(chan struct{})}
	close(lost.done)
	leaseCtx := source.WithConnectorLeaseGuard(ctx, source.NewConnectorLeaseGuard(lost))
	assert.False(t, dest.claimCleanupSafe(leaseCtx, "analytics.orders"), "a run that lost its lease keeps the claim")
}

type lostLease struct{ done chan struct{} }

func (l *lostLease) Done() <-chan struct{} { return l.done }
func (l *lostLease) Err() error            { return source.ErrConnectorLeaseLost }
func (l *lostLease) Release() error        { return nil }

func TestFencedWritesRequireLiveRunLease(t *testing.T) {
	ctx := context.Background()
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef:                           {id: "uuid-orig", rows: 10},
		"`main`.`ingestr_staging`.`stg_orders`": {id: "uuid-stg", rows: 3},
	})
	dest, stmts := newTestDatabricksDestination(t, uc.handle)

	leaseIface, err := dest.AcquireManagedCDCRunLease(ctx, "conn-guard")
	require.NoError(t, err)
	lease := leaseIface.(*databricksCDCRunLease)
	t.Cleanup(func() { _ = lease.Release() })

	expected := destination.CDCTargetKey("main", "analytics", "orders", "uuid-orig")
	mergeOpts := destination.MergeOptions{
		TargetTable:            "analytics.orders",
		StagingTable:           "ingestr_staging.stg_orders",
		Columns:                []string{"id", "value", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"},
		PrimaryKeys:            []string{"id"},
		CDCExpectedIncarnation: expected,
	}
	require.NoError(t, dest.MergeTable(ctx, mergeOpts))
	tbl, _ := uc.getTable(liveOrdersRef)
	require.Equal(t, 20, tbl.rows)

	var atomic string
	for _, stmt := range *stmts {
		if strings.HasPrefix(stmt, "BEGIN ATOMIC\n") {
			atomic = stmt
		}
	}
	assert.Equal(t, 2, strings.Count(atomic, cdcLeaseGuardMarker))
	assert.Contains(t, atomic, sqlString(lease.comment))

	// A concurrent contender displaced this lease and created its own before
	// the monitor noticed: fenced DML must refuse to commit.
	leaseRef := lease.ref()
	uc.setTable(leaseRef, mockUCTable{id: "uuid-new-lease", comment: cdcLeaseCommentHead + "other-run"})

	err = dest.MergeTable(ctx, mergeOpts)
	require.ErrorIs(t, err, source.ErrConnectorLeaseLost)
	err = dest.TruncateCDCTableIfIncarnation(ctx, "analytics.orders", expected)
	require.ErrorIs(t, err, source.ErrConnectorLeaseLost)
	tbl, _ = uc.getTable(liveOrdersRef)
	assert.Equal(t, 20, tbl.rows, "no fenced write may commit after the lease was displaced")
}

func TestSwapTableParksStagingReplacedBeforePublication(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-other-stg", rows: 4},
	})
	dest, _ := newTestDatabricksDestination(t, uc.handle)

	err := dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:                   "analytics.orders",
		StagingTable:                  "ingestr_staging.stg_orders",
		CDCExpectedIncarnation:        destination.CDCTargetKey("main", "analytics", "orders", "uuid-orig"),
		CDCExpectedStagingIncarnation: destination.CDCTargetKey("main", "ingestr_staging", "stg_orders", "uuid-stg"),
		CDCExpectedResultIncarnation:  destination.CDCTargetKey("main", "analytics", "orders", "uuid-stg"),
	})
	require.ErrorContains(t, err, "staging")
	require.NoError(t, dest.DropTable(ctx, "ingestr_staging.stg_orders"))

	uc.mu.Lock()
	defer uc.mu.Unlock()
	var parked string
	for ref, tbl := range uc.tables {
		if tbl.id == "uuid-other-stg" {
			parked = ref
		}
	}
	assert.Contains(t, parked, "__ingestr_swap_orphan_stg_orders_", "the replacement staging table must survive the caller's cleanup drop")
	assert.Equal(t, "uuid-orig", uc.tables[liveOrdersRef].id)
}

func TestSwapBackupReleaseRetriesTransientRenameFailure(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	oldRef := quoteTableParts("main", "analytics", swapOldTableName("main", "analytics", "orders"))
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	failures := 0
	uc.onStmt = func(stmt string, _ *mockUCState) error {
		if strings.HasPrefix(stmt, "ALTER TABLE "+oldRef+" RENAME TO ") && failures < 1 {
			failures++
			return errors.New("transient warehouse error")
		}
		return nil
	}
	dest, _ := newTestDatabricksDestination(t, uc.handle)
	require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "ingestr_staging.stg_orders",
	}))
	assert.Equal(t, 1, failures)
	_, ok := uc.getTable(oldRef)
	assert.False(t, ok, "a transient release failure is retried so the superseded table leaves the recovery slot")
}

func TestDescribeParsingKeepsHashPrefixedColumns(t *testing.T) {
	ctx := context.Background()
	dest, _ := newTestDatabricksDestination(t, func(stmt string, _ dbsql.ExecuteStatementRequest) (dbsql.StatementResponse, error) {
		if strings.HasPrefix(stmt, "DESCRIBE TABLE ") {
			return makeQueryResponse([]string{"col_name", "data_type", "comment"}, [][]string{
				{"#tag", "string", ""},
				{"# status", "string", ""},
				{"id", "bigint", ""},
				{"_cdc_lsn", "string", ""},
				{"", "", ""},
				{"# Partition Information", "", ""},
				{"# col_name", "data_type", "comment"},
				{"id", "bigint", ""},
			}), nil
		}
		return dbsql.StatementResponse{}, nil
	})

	sch, err := dest.GetTableSchema(ctx, "analytics.orders")
	require.NoError(t, err)
	require.NotNil(t, sch)
	assert.Equal(t, []string{"#tag", "# status", "id", "_cdc_lsn"}, sch.ColumnNames())

	cols, err := dest.describeColumns(ctx, liveOrdersRef)
	require.NoError(t, err)
	require.Len(t, cols, 4)
	assert.Equal(t, "#tag", cols[0].name)

	assert.True(t, isDescribeSectionRow("# Detailed Table Information", ""))
	assert.True(t, isDescribeSectionRow("# col_name", "data_type"))
	assert.False(t, isDescribeSectionRow("#tag", "string"))
	assert.False(t, isDescribeSectionRow("# status", "string"))
}

func TestSwapTableFencedOutRunDoesNotRollBackSuccessor(t *testing.T) {
	ctx := context.Background()
	stagingRef := "`main`.`ingestr_staging`.`stg_orders`"
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef: {id: "uuid-orig", rows: 10},
		stagingRef:    {id: "uuid-stg", rows: 50},
	})
	lease := &lostLease{done: make(chan struct{})}
	published := false
	uc.onStmt = func(stmt string, state *mockUCState) error {
		if strings.HasPrefix(stmt, "ALTER TABLE "+stagingRef+" RENAME TO "+liveOrdersRef) {
			published = true
			return nil
		}
		if published && strings.HasPrefix(stmt, "DESCRIBE DETAIL "+liveOrdersRef) && state.tables[liveOrdersRef].id == "uuid-stg" {
			// This run stalls past its lease; a successor replaces the target.
			state.tables[liveOrdersRef] = mockUCTable{id: "uuid-successor", rows: 99}
			select {
			case <-lease.done:
			default:
				close(lease.done)
			}
		}
		return nil
	}
	dest, _ := newTestDatabricksDestination(t, uc.handle)
	leaseCtx := source.WithConnectorLeaseGuard(ctx, source.NewConnectorLeaseGuard(lease))

	err := dest.SwapTable(leaseCtx, destination.SwapOptions{
		TargetTable:                   "analytics.orders",
		StagingTable:                  "ingestr_staging.stg_orders",
		CDCExpectedIncarnation:        destination.CDCTargetKey("main", "analytics", "orders", "uuid-orig"),
		CDCExpectedStagingIncarnation: destination.CDCTargetKey("main", "ingestr_staging", "stg_orders", "uuid-stg"),
		CDCExpectedResultIncarnation:  destination.CDCTargetKey("main", "analytics", "orders", "uuid-stg"),
	})
	require.ErrorIs(t, err, source.ErrConnectorLeaseLost)
	tbl, ok := uc.getTable(liveOrdersRef)
	require.True(t, ok)
	assert.Equal(t, "uuid-successor", tbl.id, "the successor's committed target must stay live")
}

func TestListStagingTablesOnlyInManagedStagingSchema(t *testing.T) {
	ctx := context.Background()
	dest, stmts := newTestDatabricksDestination(t, func(stmt string, _ dbsql.ExecuteStatementRequest) (dbsql.StatementResponse, error) {
		if strings.HasPrefix(stmt, "SHOW TABLES IN ") {
			return makeQueryResponse([]string{"database", "tableName", "isTemporary"}, [][]string{
				{"analytics", "orders_merge_2025", "false"},
			}), nil
		}
		return dbsql.StatementResponse{}, nil
	})

	tables, err := dest.ListStagingTables(ctx, "analytics", "orders_merge_")
	require.NoError(t, err)
	assert.Empty(t, tables, "a user staging dataset may be a production schema")
	assert.Empty(t, *stmts)

	tables, err = dest.ListStagingTables(ctx, "main.ingestr_staging", "orders_merge_")
	require.NoError(t, err)
	assert.Equal(t, []string{"orders_merge_2025"}, tables)
}

func TestFormatValueKeepsWallClockTimestampBounds(t *testing.T) {
	dest := &DatabricksDestination{}
	loc := time.FixedZone("UTC+3", 3*60*60)
	start := time.Date(2026, 1, 10, 10, 0, 0, 0, loc)
	assert.Equal(t, "TIMESTAMP '2026-01-10 10:00:00.000000'", dest.formatValue(start))
	assert.Equal(t, "TIMESTAMP '2026-01-10 10:00:00.000000'", dest.formatValue(&start))
}

func TestClaimAndPrepareEmptyCDCTargetRejectsReplacementAfterCreate(t *testing.T) {
	ctx := context.Background()
	lateRef := "`main`.`analytics`.`late_orders`"
	claim := destination.CDCTargetClaim{DestinationTable: "analytics.late_orders", ConnectorID: "conn-late", SourceTable: "public.orders"}
	prep := destination.PrepareOptions{
		Table:  "analytics.late_orders",
		Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
	}

	uc := newMockUCState(nil)
	created := false
	replaced := false
	uc.onStmt = func(stmt string, state *mockUCState) error {
		if strings.HasPrefix(stmt, "CREATE TABLE "+lateRef) {
			created = true
			return nil
		}
		if created && !replaced && stmt == "DESCRIBE DETAIL "+lateRef {
			replaced = true
			state.tables[lateRef] = mockUCTable{id: "uuid-outside", rows: 5}
		}
		return nil
	}
	dest, _ := newTestDatabricksDestination(t, uc.handle)
	_, err := dest.ClaimAndPrepareEmptyCDCTarget(ctx, "ingestr_staging.cdc_targets", claim, prep)
	require.ErrorContains(t, err, "already contains rows")
	tbl, _ := uc.getTable(lateRef)
	assert.Equal(t, 5, tbl.rows)

	clean := newMockUCState(nil)
	dest2, _ := newTestDatabricksDestination(t, clean.handle)
	inc, err := dest2.ClaimAndPrepareEmptyCDCTarget(ctx, "ingestr_staging.cdc_targets", claim, prep)
	require.NoError(t, err)
	assert.NotEmpty(t, inc)
}

func TestCDCMergeMatchesNullableKeysNullSafely(t *testing.T) {
	dest := &DatabricksDestination{catalog: "main", schemaName: "analytics"}
	for _, hard := range []bool{false, true} {
		sql := dest.buildCDCMergeSQL(destination.MergeOptions{
			TargetTable:   "analytics.orders",
			StagingTable:  "ingestr_staging.stg_orders",
			Columns:       []string{"tenant", "id", "value", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"},
			PrimaryKeys:   []string{"tenant", "id"},
			CDCHardDelete: hard,
		})
		assert.Contains(t, sql, "\nON target.`tenant` <=> source.`tenant` AND target.`id` <=> source.`id`\n")
	}
}

func TestManagedCDCAppendTruncateBoundaryIsFenced(t *testing.T) {
	ctx := context.Background()
	expected := destination.CDCTargetKey("main", "analytics", "orders", "uuid-orig")
	truncateOnly := func() <-chan source.RecordBatchResult {
		ch := make(chan source.RecordBatchResult, 1)
		ch <- source.RecordBatchResult{Truncate: true}
		close(ch)
		return ch
	}
	opts := destination.WriteOptions{
		Table:                  "analytics.orders",
		Schema:                 &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
		CDCExpectedIncarnation: expected,
	}

	uc := newMockUCState(map[string]mockUCTable{liveOrdersRef: {id: "uuid-orig", rows: 10}})
	dest, stmts := newTestDatabricksDestination(t, uc.handle)
	require.True(t, destination.SupportsCDCConditionalTruncate(dest))
	truncated, err := destination.WriteWithTruncateBoundaries(ctx, dest, truncateOnly(), opts)
	require.NoError(t, err)
	assert.True(t, truncated)
	tbl, _ := uc.getTable(liveOrdersRef)
	assert.Equal(t, 0, tbl.rows)
	for _, stmt := range *stmts {
		assert.False(t, strings.HasPrefix(stmt, "TRUNCATE TABLE"), "the source TRUNCATE must go through the fenced path: %s", stmt)
	}

	replaced := newMockUCState(map[string]mockUCTable{liveOrdersRef: {id: "uuid-replacement", rows: 7}})
	dest2, _ := newTestDatabricksDestination(t, replaced.handle)
	_, err = destination.WriteWithTruncateBoundaries(ctx, dest2, truncateOnly(), opts)
	require.Error(t, err)
	tbl, _ = replaced.getTable(liveOrdersRef)
	assert.Equal(t, 7, tbl.rows, "a replaced target must not be truncated by a stale append")
}

func TestSwapTableCopiesCrossCatalogStagingForOrdinaryReplace(t *testing.T) {
	ctx := context.Background()
	otherStagingRef := "`other_cat`.`scratch`.`stg_orders`"
	uc := newMockUCState(map[string]mockUCTable{
		liveOrdersRef:   {id: "uuid-orig", rows: 10},
		otherStagingRef: {id: "uuid-stg", rows: 50},
	})
	dest, stmts := newTestDatabricksDestination(t, uc.handle)

	require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{
		TargetTable:  "analytics.orders",
		StagingTable: "other_cat.scratch.stg_orders",
	}))
	for _, stmt := range *stmts {
		assert.False(t, strings.HasPrefix(stmt, "ALTER TABLE "+otherStagingRef+" RENAME TO "), "cross-catalog rename is unsupported: %s", stmt)
	}
	tbl, ok := uc.getTable(liveOrdersRef)
	require.True(t, ok)
	assert.NotEqual(t, "uuid-orig", tbl.id, "the target must be replaced by the copied staging table")
	assert.Contains(t, strings.Join(*stmts, "\n"), "CREATE TABLE `main`.`analytics`.`orders_swap_")
	_, ok = uc.getTable(otherStagingRef)
	assert.False(t, ok, "the original staging table is dropped once its copy is published")
}
