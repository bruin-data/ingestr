package strategy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/tablename"
	"github.com/stretchr/testify/require"
)

type atomicTruncateInsertDestination struct {
	*truncateCapableDestination
	finalizeCalls []destination.TruncateInsertFromStagingOptions
	finalizeErr   error
}

type stagingInsertDestination struct {
	*truncateCapableDestination
	insertCalls []destination.InsertFromStagingOptions
	insertErr   error
}

type preparedStagingInsertDestination struct {
	*stagingInsertDestination
	prepareErr error
}

type preparedStagingInsert struct {
	destination *preparedStagingInsertDestination
}

func (i *preparedStagingInsert) Execute(_ context.Context) error {
	i.destination.mu.Lock()
	i.destination.calls = append(i.destination.calls, "PreparedInsertFromStaging")
	i.destination.mu.Unlock()
	return nil
}

func (d *preparedStagingInsertDestination) PrepareInsertFromStaging(_ context.Context, _ destination.InsertFromStagingOptions) (destination.PreparedStagingTableWrite, error) {
	d.mu.Lock()
	d.calls = append(d.calls, "PrepareInsertFromStaging")
	d.mu.Unlock()
	if d.prepareErr != nil {
		return nil, d.prepareErr
	}
	return &preparedStagingInsert{destination: d}, nil
}

type preparedStagingMergeDestination struct {
	*truncateCapableDestination
	prepareErr error
}

type preparedStagingMerge struct {
	destination *preparedStagingMergeDestination
}

func (m *preparedStagingMerge) Execute(_ context.Context) error {
	m.destination.mu.Lock()
	m.destination.calls = append(m.destination.calls, "PreparedMergeFromStaging")
	m.destination.mu.Unlock()
	return nil
}

func (d *preparedStagingMergeDestination) PrepareMergeTable(_ context.Context, _ destination.MergeOptions) (destination.PreparedStagingTableWrite, error) {
	d.mu.Lock()
	d.calls = append(d.calls, "PrepareMergeTable")
	d.mu.Unlock()
	if d.prepareErr != nil {
		return nil, d.prepareErr
	}
	return &preparedStagingMerge{destination: d}, nil
}

func (d *stagingInsertDestination) InsertFromStaging(_ context.Context, opts destination.InsertFromStagingOptions) error {
	d.mu.Lock()
	d.calls = append(d.calls, "InsertFromStaging")
	d.insertCalls = append(d.insertCalls, opts)
	d.mu.Unlock()
	return d.insertErr
}

func (d *atomicTruncateInsertDestination) TruncateInsertFromStaging(_ context.Context, opts destination.TruncateInsertFromStagingOptions) error {
	d.finalizeCalls = append(d.finalizeCalls, opts)
	return d.finalizeErr
}

func (d *atomicTruncateInsertDestination) SupportsMergeStrategy() bool {
	return false
}

func TestInPlaceReplaceStrategyUsesReplaceName(t *testing.T) {
	require.Equal(t, config.StrategyReplace, NewInPlaceReplaceStrategy().Name())
}

func TestTruncateInsertIsNotRegistered(t *testing.T) {
	_, err := Get(config.IncrementalStrategy("truncate+insert"))
	require.ErrorContains(t, err, "unknown strategy")
}

func TestInPlaceReplaceStrategy_Execute_PassesFullRefreshToRead(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &stagingInsertDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: dest}}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.FullRefresh = true
	job.Config.CDCSlotSuffix = "current-destination-slot"
	job.Config.CDCLegacySlotSuffix = "legacy-destination-slot"
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	src.readCh = mustClosedRecords()

	strat := &inPlaceReplaceStrategy{}
	if err := strat.Execute(context.Background(), job); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	src.mu.Lock()
	defer src.mu.Unlock()
	if !src.readOpts.FullRefresh {
		t.Fatalf("ReadOptions.FullRefresh = false, want true")
	}
	if src.readOpts.CDCSlotSuffix != job.Config.CDCSlotSuffix {
		t.Fatalf("ReadOptions.CDCSlotSuffix = %q, want leased slot suffix %q", src.readOpts.CDCSlotSuffix, job.Config.CDCSlotSuffix)
	}
	if src.readOpts.CDCLegacySlotSuffix != job.Config.CDCLegacySlotSuffix {
		t.Fatalf("full-refresh legacy slot suffix = %q, want %q",
			src.readOpts.CDCLegacySlotSuffix, job.Config.CDCLegacySlotSuffix)
	}
	if src.readOpts.CDCResumeLSN != "" {
		t.Fatalf("full refresh unexpectedly supplied resume LSN %q, which could select a previous or legacy slot", src.readOpts.CDCResumeLSN)
	}
	require.Len(t, dest.writeCalls, 1)
	require.True(t, dest.writeCalls[0].StagingTable)
	require.NotEqual(t, job.Config.DestTable, dest.writeCalls[0].Table)
	require.Equal(t, []string{job.Config.DestTable}, dest.truncateCalls)
}

func TestInPlaceReplaceStrategy_Execute_KeylessFinalizesFromStaging(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	stagingDest := &stagingInsertDestination{truncateCapableDestination: truncateDest}
	job.Destination = stagingDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.writeCalls, 1)
	require.True(t, dest.writeCalls[0].StagingTable)
	require.Len(t, stagingDest.insertCalls, 1)
	require.Equal(t, dest.writeCalls[0].Table, stagingDest.insertCalls[0].StagingTable)
	require.Equal(t, job.Config.DestTable, stagingDest.insertCalls[0].TargetTable)
	require.Empty(t, dest.mergeCalls)
	require.Equal(t, []string{
		"PrepareTable",
		"PrepareTable",
		"WriteParallel",
		"TruncateTable",
		"InsertFromStaging",
		"DropTable",
	}, dest.calls)
}

func TestInPlaceReplaceStrategy_Execute_MissingTargetSwapsStaging(t *testing.T) {
	job, src, dest := minimalJob()
	dest.tableSchemas = map[string]*schema.TableSchema{}
	stagingDest := &stagingInsertDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: dest}}
	job.Destination = stagingDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.primaryKeysUnique = true
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.writeCalls, 1)
	require.Equal(t, []string{"id"}, dest.prepareCalls[0].PrimaryKeys)
	require.Len(t, dest.swapCalls, 1)
	require.Equal(t, dest.writeCalls[0].Table, dest.swapCalls[0][0])
	require.Equal(t, job.Config.DestTable, dest.swapCalls[0][1])
	require.True(t, strings.HasPrefix(dest.writeCalls[0].Table, "ds."), "staging %q must live in the target schema", dest.writeCalls[0].Table)
	require.Empty(t, dest.truncateCalls)
	require.Empty(t, stagingDest.insertCalls)
	require.Empty(t, dest.mergeCalls)
	require.Empty(t, job.Config.StagingDataset)
}

func TestInPlaceReplaceStrategy_Execute_MissingTargetKeepsQuotedSchema(t *testing.T) {
	job, src, dest := minimalJob()
	dest.tableSchemas = map[string]*schema.TableSchema{}
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.DestTable = `"sales.eu".items`
	src.primaryKeysUnique = true
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.swapCalls, 1)
	staging := dest.swapCalls[0][0]
	require.Equal(t, []string{"sales.eu", strings.TrimPrefix(staging, `"sales.eu".`)}, tablename.Split(staging))
}

func TestInPlaceReplaceStrategy_Execute_MissingTargetWithUncertainKeysCopiesFromStaging(t *testing.T) {
	job, src, dest := minimalJob()
	dest.tableSchemas = map[string]*schema.TableSchema{}
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.IncrementalKey = "missing_column"
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Empty(t, dest.swapCalls)
	require.Equal(t, []string{job.Config.DestTable}, dest.truncateCalls)
	require.Len(t, dest.mergeCalls, 1)
	require.Empty(t, dest.mergeCalls[0].IncrementalKey)
}

func TestInPlaceReplaceStrategy_Execute_KeylessRequiresStagingInsert(t *testing.T) {
	job, _, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil

	err := (&inPlaceReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "does not support keyless in-place replace from staging")
	require.Empty(t, dest.prepareCalls)
	require.Empty(t, dest.writeCalls)
	require.Empty(t, dest.truncateCalls)
}

func TestInPlaceReplaceStrategy_Execute_KeylessWriteFailureLeavesTargetUntouched(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	stagingDest := &stagingInsertDestination{truncateCapableDestination: truncateDest}
	job.Destination = stagingDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	dest.writeErr = errors.New("write failed")
	src.readCh = mustClosedRecords()

	err := (&inPlaceReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "failed to write to staging")
	require.Len(t, dest.writeCalls, 1)
	require.True(t, dest.writeCalls[0].StagingTable)
	require.Empty(t, dest.truncateCalls)
	require.Empty(t, stagingDest.insertCalls)
}

func TestInPlaceReplaceStrategy_Execute_KeylessPreparationFailureLeavesTargetUntouched(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	stagingDest := &stagingInsertDestination{truncateCapableDestination: truncateDest}
	preparedDest := &preparedStagingInsertDestination{
		stagingInsertDestination: stagingDest,
		prepareErr:               errors.New("metadata unavailable"),
	}
	job.Destination = preparedDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	src.readCh = mustClosedRecords()

	err := (&inPlaceReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "failed to prepare insert from staging: metadata unavailable")
	require.Empty(t, dest.truncateCalls)
	require.Empty(t, stagingDest.insertCalls)
	require.Contains(t, dest.calls, "PrepareInsertFromStaging")
}

func TestInPlaceReplaceStrategy_Execute_KeylessPreparedInsertIsBuiltBeforeTruncate(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	stagingDest := &stagingInsertDestination{truncateCapableDestination: truncateDest}
	job.Destination = &preparedStagingInsertDestination{stagingInsertDestination: stagingDest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Empty(t, stagingDest.insertCalls)
	require.Equal(t, []string{
		"PrepareTable",
		"PrepareTable",
		"WriteParallel",
		"PrepareInsertFromStaging",
		"TruncateTable",
		"PreparedInsertFromStaging",
		"DropTable",
	}, dest.calls)
}

func TestInPlaceReplaceStrategy_Execute_KeyedPreparationFailureLeavesTargetUntouched(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &preparedStagingMergeDestination{
		truncateCapableDestination: &truncateCapableDestination{fakeDestination: dest},
		prepareErr:                 errors.New("metadata unavailable"),
	}
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.readCh = mustClosedRecords()

	err := (&inPlaceReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "failed to prepare merge from staging: metadata unavailable")
	require.Empty(t, dest.truncateCalls)
	require.Empty(t, dest.mergeCalls)
	require.Contains(t, dest.calls, "PrepareMergeTable")
}

func TestInPlaceReplaceStrategy_Execute_KeyedPreparedMergeIsBuiltBeforeTruncate(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &preparedStagingMergeDestination{
		truncateCapableDestination: &truncateCapableDestination{fakeDestination: dest},
	}
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Empty(t, dest.mergeCalls)
	require.Equal(t, []string{
		"PrepareTable",
		"PrepareTable",
		"WriteParallel",
		"PrepareMergeTable",
		"TruncateTable",
		"PreparedMergeFromStaging",
		"DropTable",
	}, dest.calls)
}

func TestInPlaceReplaceStrategy_ExecuteWithStaging_FullRefreshUsesLeasedSlotSuffix(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.FullRefresh = true
	job.Config.CDCSlotSuffix = "current-destination-slot"
	job.Config.CDCLegacySlotSuffix = "legacy-destination-slot"
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.True(t, src.readOpts.FullRefresh)
	require.Equal(t, job.Config.CDCSlotSuffix, src.readOpts.CDCSlotSuffix)
	require.Equal(t, job.Config.CDCLegacySlotSuffix, src.readOpts.CDCLegacySlotSuffix)
	require.Empty(t, src.readOpts.CDCResumeLSN, "full refresh must not select a previous or legacy slot")
}

func TestInPlaceReplaceStrategy_Execute_SkipsOrderingKeyMissingFromStagingSchema(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.IncrementalKey = "updated_at"
	src.readCh = mustClosedRecords()

	strat := &inPlaceReplaceStrategy{}
	if err := strat.Execute(context.Background(), job); err != nil {
		t.Fatalf("Execute returned error: %v", err)
	}

	if len(dest.mergeCalls) != 1 {
		t.Fatalf("expected 1 MergeTable call, got %d", len(dest.mergeCalls))
	}
	if dest.mergeCalls[0].IncrementalKey != "" {
		t.Fatalf("MergeOptions.IncrementalKey = %q, want empty for missing staging column", dest.mergeCalls[0].IncrementalKey)
	}
}

func TestInPlaceReplaceStrategy_Execute_SkipsDedupForUniqueSourcePrimaryKeys(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.primaryKeysUnique = true
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.mergeCalls, 1)
	require.True(t, dest.mergeCalls[0].StagingPrimaryKeysUnique)
}

func TestInPlaceReplaceStrategy_Execute_DedupsUncertainSourcePrimaryKeys(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.mergeCalls, 1)
	require.False(t, dest.mergeCalls[0].StagingPrimaryKeysUnique)
}

func TestInPlaceReplaceStrategy_Execute_PrefersAtomicStagingFinalizer(t *testing.T) {
	for _, primaryKeysUnique := range []bool{false, true} {
		t.Run(fmt.Sprintf("unique=%t", primaryKeysUnique), func(t *testing.T) {
			job, src, dest := minimalJob()
			truncateDest := &truncateCapableDestination{fakeDestination: dest}
			atomicDest := &atomicTruncateInsertDestination{truncateCapableDestination: truncateDest}
			job.Destination = atomicDest
			job.Config.IncrementalStrategy = config.StrategyReplace
			src.primaryKeysUnique = primaryKeysUnique
			src.readCh = mustClosedRecords()

			require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
			require.Len(t, atomicDest.finalizeCalls, 1)
			require.Equal(t, primaryKeysUnique, atomicDest.finalizeCalls[0].StagingPrimaryKeysUnique)
			require.Empty(t, dest.truncateCalls)
			require.Empty(t, dest.mergeCalls)
		})
	}
}

func TestInPlaceReplaceStrategy_Execute_PartitionedExtractWithoutKeysUsesAtomicStaging(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	atomicDest := &atomicTruncateInsertDestination{truncateCapableDestination: truncateDest}
	job.Destination = atomicDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	job.SourceSchema.PrimaryKeys = nil
	job.Config.ExtractPartitionBy = "created_at"
	job.Config.ExtractPartitionInterval = 24 * time.Hour
	src.primaryKeys = nil
	src.readCh = mustClosedRecords()

	require.NoError(t, (&inPlaceReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, dest.prepareCalls, 2)
	require.Equal(t, job.Config.DestTable, dest.prepareCalls[0].Table)
	require.True(t, dest.prepareCalls[1].DropFirst)
	require.True(t, dest.writeCalls[0].StagingTable)
	require.Len(t, atomicDest.finalizeCalls, 1)
	require.Empty(t, atomicDest.finalizeCalls[0].PrimaryKeys)
	require.Empty(t, dest.truncateCalls)
	require.Equal(t, job.Config.ExtractPartitionBy, src.readOpts.ExtractPartitionBy)
	require.Equal(t, job.Config.ExtractPartitionInterval, src.readOpts.ExtractPartitionInterval)
}

func TestInPlaceReplaceStrategy_Execute_PartitionedExtractFinalizeFailureDoesNotTruncateDirectly(t *testing.T) {
	job, src, dest := minimalJob()
	truncateDest := &truncateCapableDestination{fakeDestination: dest}
	atomicDest := &atomicTruncateInsertDestination{
		truncateCapableDestination: truncateDest,
		finalizeErr:                errors.New("finalize failed"),
	}
	job.Destination = atomicDest
	job.Config.IncrementalStrategy = config.StrategyReplace
	job.Config.PrimaryKeys = nil
	job.Schema.PrimaryKeys = nil
	job.SourceSchema.PrimaryKeys = nil
	job.Config.ExtractPartitionBy = "created_at"
	job.Config.ExtractPartitionInterval = 24 * time.Hour
	src.primaryKeys = nil
	src.readCh = mustClosedRecords()

	err := (&inPlaceReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "failed to atomically insert from staging")
	require.Empty(t, dest.truncateCalls)
}

func TestInPlaceReplaceStrategy_Execute_ReadFailsBeforeTruncateWithPrimaryKeys(t *testing.T) {
	job, src, dest := minimalJob()
	job.Destination = &truncateCapableDestination{fakeDestination: dest}
	job.Config.IncrementalStrategy = config.StrategyReplace
	src.primaryKeysUnique = true
	src.readErr = errors.New("read failed")

	strat := &inPlaceReplaceStrategy{}
	err := strat.Execute(context.Background(), job)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "failed to get records") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(dest.truncateCalls) != 0 {
		t.Fatalf("expected no truncate before source read succeeds, got %v", dest.truncateCalls)
	}
	if len(dest.writeCalls) != 0 {
		t.Fatalf("expected no write when source read setup fails, got %d", len(dest.writeCalls))
	}
}
