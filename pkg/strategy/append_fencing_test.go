package strategy

import (
	"context"
	"fmt"
	"testing"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// fencedAppendDestination honors WriteOptions.CDCExpectedIncarnation the way
// a fencing destination does, and records unconditional truncates.
type fencedAppendDestination struct {
	*cdcStateDestination
	writeIncarnations []string
	rows              int64
}

func (d *fencedAppendDestination) currentIncarnation(table string) string {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	if current := d.incarnations[table]; current != "" {
		return current
	}
	return "incarnation:" + table
}

func (d *fencedAppendDestination) replaceTarget(table string) {
	d.stateMu.Lock()
	d.incarnations[table] = "replaced-by-another-writer"
	d.stateMu.Unlock()
}

func (d *fencedAppendDestination) TruncateTable(_ context.Context, table string) error {
	d.mu.Lock()
	d.truncateCalls = append(d.truncateCalls, table)
	d.mu.Unlock()
	return nil
}

func (d *fencedAppendDestination) WriteParallel(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	d.mu.Lock()
	d.writeIncarnations = append(d.writeIncarnations, opts.CDCExpectedIncarnation)
	d.mu.Unlock()
	if opts.CDCExpectedIncarnation != "" && opts.CDCExpectedIncarnation != d.currentIncarnation(opts.Table) {
		for result := range records {
			releaseRecordBatch(result)
		}
		return fmt.Errorf("destination table %q physical incarnation changed", opts.Table)
	}
	for result := range records {
		if result.Err != nil {
			return result.Err
		}
		if result.Batch != nil {
			d.mu.Lock()
			d.rows += result.Batch.NumRows()
			d.mu.Unlock()
			result.Batch.Release()
		}
	}
	return nil
}

// unconditionalTruncateAppendDestination truncates only unconditionally, like
// destinations without CDCConditionalTruncater.
type unconditionalTruncateAppendDestination struct {
	*truncateCapableDestination
	writeIncarnations []string
}

func (d *unconditionalTruncateAppendDestination) WriteParallel(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	d.mu.Lock()
	d.writeIncarnations = append(d.writeIncarnations, opts.CDCExpectedIncarnation)
	d.mu.Unlock()
	return d.truncateCapableDestination.WriteParallel(ctx, records, opts)
}

// beforeReadSource runs a hook when the strategy starts reading, after the
// destination has been prepared and bound.
type beforeReadSource struct {
	*fakeSourceTable
	beforeRead func()
}

func (s *beforeReadSource) Read(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	s.beforeRead()
	return s.fakeSourceTable.Read(ctx, opts)
}

func managedCDCAppendJob(t *testing.T, dest destination.Destination, state *cdcStateDestination) (*IngestionJob, *fakeSourceTable) {
	t.Helper()
	job, src, _ := minimalJob()
	job.Schema.Columns = append(job.Schema.Columns, schema.Column{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean})
	job.SourceSchema = job.Schema
	manager, err := NewCDCStateManager(state, "append-fencing", job.Config.DestTable, "")
	require.NoError(t, err)
	require.NoError(t, manager.RegisterTableIncarnation(t.Context(), job.Config.SourceTable, job.Config.DestTable, "100"))
	require.NoError(t, manager.BeginRun(t.Context(), false))
	job.Destination = dest
	job.CDCStateManager = manager
	return job, src
}

// replacingRecords replaces the target after the first batch is consumed,
// then delivers a source TRUNCATE and another batch.
func replacingRecords(t *testing.T, dest *fencedAppendDestination, table string) <-chan source.RecordBatchResult {
	t.Helper()
	first := intStringRecordBatch(t, "id", []int64{1}, "name", []string{"a"})
	second := intStringRecordBatch(t, "id", []int64{2}, "name", []string{"b"})
	ch := make(chan source.RecordBatchResult)
	go func() {
		defer close(ch)
		ch <- source.RecordBatchResult{Batch: first}
		dest.replaceTarget(table)
		ch <- source.RecordBatchResult{Truncate: true, CDCWALTruncate: true}
		ch <- source.RecordBatchResult{Batch: second}
	}()
	return ch
}

func TestAppendStrategyFencesManagedCDCTruncateAndWrite(t *testing.T) {
	dest := &fencedAppendDestination{cdcStateDestination: newCDCStateDestination()}
	job, src := managedCDCAppendJob(t, dest, dest.cdcStateDestination)
	src.readCh = replacingRecords(t, dest, job.Config.DestTable)

	err := (&AppendStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "physical incarnation changed")
	require.Empty(t, dest.truncateCalls, "a stale run must not truncate a replaced target")
	require.Equal(t, []string{"incarnation:" + job.Config.DestTable}, dest.writeIncarnations)
}

func TestAppendStrategyRefusesManagedCDCWriteIntoReplacedTarget(t *testing.T) {
	dest := &fencedAppendDestination{cdcStateDestination: newCDCStateDestination()}
	job, src := managedCDCAppendJob(t, dest, dest.cdcStateDestination)
	src.readCh = mustClosedRecords(source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{1}, "name", []string{"a"})})
	job.Table = &beforeReadSource{fakeSourceTable: src, beforeRead: func() { dest.replaceTarget(job.Config.DestTable) }}

	err := (&AppendStrategy{}).Execute(t.Context(), job)
	require.ErrorContains(t, err, "physical incarnation changed")
	require.Zero(t, dest.rows, "no rows may land in a replaced target")
}

func TestAppendStrategyManagedCDCWithoutConditionalTruncateKeepsOldPath(t *testing.T) {
	state := newCDCStateDestination()
	dest := &unconditionalTruncateAppendDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: state.fakeDestination}}
	require.False(t, destination.SupportsCDCConditionalTruncate(dest))
	job, src := managedCDCAppendJob(t, dest, state)
	src.readCh = truncatingRecords(t)

	require.NoError(t, (&AppendStrategy{}).Execute(t.Context(), job))
	require.Equal(t, []string{job.Config.DestTable}, state.truncateCalls)
	require.Len(t, dest.writeIncarnations, 2)
	for _, got := range dest.writeIncarnations {
		require.Empty(t, got)
	}
}

func TestAppendStrategyCDCWithoutManagedStateKeepsOldPath(t *testing.T) {
	dest := &fencedAppendDestination{cdcStateDestination: newCDCStateDestination()}
	job, src, _ := minimalJob()
	job.Schema.Columns = append(job.Schema.Columns, schema.Column{Name: destination.CDCDeletedColumn, DataType: schema.TypeBoolean})
	job.SourceSchema = job.Schema
	job.Destination = dest
	src.readCh = truncatingRecords(t)

	require.NoError(t, (&AppendStrategy{}).Execute(t.Context(), job))
	require.Equal(t, []string{job.Config.DestTable}, dest.truncateCalls)
	require.Len(t, dest.writeIncarnations, 2)
	for _, got := range dest.writeIncarnations {
		require.Empty(t, got)
	}
}

func TestAppendStrategyNonCDCKeepsOldPath(t *testing.T) {
	dest := &fencedAppendDestination{cdcStateDestination: newCDCStateDestination()}
	job, src, _ := minimalJob()
	job.Destination = dest
	src.readCh = mustClosedRecords(source.RecordBatchResult{Batch: intStringRecordBatch(t, "id", []int64{1}, "name", []string{"a"})})

	require.NoError(t, (&AppendStrategy{}).Execute(t.Context(), job))
	require.Empty(t, dest.truncateCalls)
	require.Equal(t, []string{""}, dest.writeIncarnations)
}
