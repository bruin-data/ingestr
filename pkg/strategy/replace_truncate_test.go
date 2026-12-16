package strategy

import (
	"errors"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

type directTruncateCapableDestination struct {
	*truncateCapableDestination
}

func (d *directTruncateCapableDestination) SupportsAtomicSwap() bool { return false }

type deferringTruncateCapableDestination struct {
	*truncateCapableDestination
}

func (d *deferringTruncateCapableDestination) DeferReplaceStagingPrimaryKey() bool { return true }
func (d *deferringTruncateCapableDestination) DeferredReplaceStagingParallelism() int {
	return 4
}

func truncatingRecords(t *testing.T) <-chan source.RecordBatchResult {
	t.Helper()
	return mustClosedRecords(
		source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{1, 2}, "name", []string{"a", "b"})},
		source.RecordBatchResult{Truncate: true, CDCWALTruncate: true},
		source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{3}, "name", []string{"c"})},
	)
}

func requireCallOrder(t *testing.T, calls []string, want ...string) {
	t.Helper()
	i := 0
	for _, c := range calls {
		if i < len(want) && c == want[i] {
			i++
		}
	}
	require.Equal(t, len(want), i, "calls %v must contain %v in order", calls, want)
}

func TestReplaceStrategyAppliesSourceTruncateToStaging(t *testing.T) {
	for _, behavior := range []config.CDCDeleteBehavior{config.CDCDeleteSoft, config.CDCDeleteHard} {
		t.Run(string(behavior), func(t *testing.T) {
			job, src, base := cdcReplaceJob()
			job.Config.CDCDeleteBehavior = behavior
			dest := &truncateCapableDestination{fakeDestination: base}
			job.Destination = dest
			src.readCh = truncatingRecords(t)

			require.NoError(t, (&ReplaceStrategy{}).Execute(t.Context(), job))

			staging := base.prepareCalls[0].Table
			require.NotEqual(t, job.Config.DestTable, staging)
			require.Equal(t, []string{staging}, base.truncateCalls, "the truncate must clear the staging table only")
			requireCallOrder(t, base.calls, "WriteParallel", "TruncateTable", "WriteParallel", "SwapTable")
			require.Len(t, base.waitCalls, 1)
			require.Equal(t, int64(1), base.waitCalls[0].ExpectedRows, "only rows after the truncate remain in staging")
		})
	}
}

func TestReplaceStrategyWithoutSourceTruncateIsUnchanged(t *testing.T) {
	for _, cdc := range []bool{false, true} {
		name := "non CDC"
		if cdc {
			name = "CDC"
		}
		t.Run(name, func(t *testing.T) {
			job, src, base := minimalJob()
			if cdc {
				job, src, base = cdcReplaceJob()
				job.Config.CDCDeleteBehavior = config.CDCDeleteSoft
			}
			dest := &truncateCapableDestination{fakeDestination: base}
			job.Destination = dest
			src.readCh = mustClosedRecords(
				source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{1, 2}, "name", []string{"a", "b"})},
				source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{3}, "name", []string{"c"})},
			)

			require.NoError(t, (&ReplaceStrategy{}).Execute(t.Context(), job))
			require.Len(t, base.writeCalls, 1)
			require.Empty(t, base.truncateCalls)
			require.Len(t, base.waitCalls, 1)
			require.Equal(t, int64(3), base.waitCalls[0].ExpectedRows)
		})
	}
}

func TestReplaceStrategyNonCDCStreamIgnoresTruncateControl(t *testing.T) {
	job, src, base := minimalJob()
	dest := &truncateCapableDestination{fakeDestination: base}
	job.Destination = dest
	src.readCh = truncatingRecords(t)

	require.NoError(t, (&ReplaceStrategy{}).Execute(t.Context(), job))
	require.Len(t, base.writeCalls, 1)
	require.Empty(t, base.truncateCalls)
}

func TestReplaceStrategyDeferredPrimaryKeyTruncatesStaging(t *testing.T) {
	job, src, base := cdcReplaceJob()
	job.Config.CDCDeleteBehavior = config.CDCDeleteSoft
	job.Config.ExtractParallelism = config.DefaultExtractParallelism
	src.primaryKeysUnique = true
	dest := &deferringTruncateCapableDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: base}}
	job.Destination = dest
	src.readCh = truncatingRecords(t)

	require.NoError(t, (&ReplaceStrategy{}).Execute(t.Context(), job))
	require.NotEmpty(t, base.prepareCalls[0].DeferredPrimaryKeys)
	staging := base.prepareCalls[0].Table
	require.Equal(t, []string{staging}, base.truncateCalls)
	require.NotContains(t, base.truncateCalls, job.Config.DestTable)
}

func TestReplaceStrategyDirectWriteRejectsSourceTruncate(t *testing.T) {
	job, src, base := cdcReplaceJob()
	job.Config.CDCDeleteBehavior = config.CDCDeleteSoft
	dest := &directTruncateCapableDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: base}}
	job.Destination = dest
	src.readCh = truncatingRecords(t)

	err := (&ReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "source TRUNCATE")
	require.Empty(t, base.truncateCalls, "a direct replace must never truncate the live target")
}

func TestReplaceStrategyDirectWriteFailureReleasesForwardedBatches(t *testing.T) {
	job, src, base := cdcReplaceJob()
	job.Config.CDCDeleteBehavior = config.CDCDeleteSoft
	base.writeErr = errors.New("open output file")
	base.writeAbortAfter = 1
	job.Destination = &directTruncateCapableDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: base}}
	results := make([]source.RecordBatchResult, 0, 8)
	for i := range int64(8) {
		results = append(results, source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{i}, "name", []string{"x"})})
	}
	src.readCh = mustClosedRecords(results...)

	err := (&ReplaceStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "open output file")
}
