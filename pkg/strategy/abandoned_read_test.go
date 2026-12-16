package strategy

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/pkg/progress"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/transformer"
	"github.com/stretchr/testify/require"
)

// blockingSendSourceTable sends every batch with a plain channel send, like a
// producer that never watches its context. It only finishes once something
// reads the whole stream.
type blockingSendSourceTable struct {
	*fakeSourceTable
	batches  []arrow.RecordBatch
	releases atomic.Int64
	done     chan struct{}
}

func (s *blockingSendSourceTable) Read(context.Context, source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	records := make(chan source.RecordBatchResult, 8)
	go func() {
		defer close(s.done)
		defer close(records)
		for _, batch := range s.batches {
			records <- source.RecordBatchResult{Batch: &releaseCountingRecordBatch{RecordBatch: batch, releases: &s.releases}}
		}
	}()
	return records, nil
}

type noopProgressDisplay struct{}

func (noopProgressDisplay) Start(context.Context, *progress.MetricsCollector) {}
func (noopProgressDisplay) Stop(progress.Metrics, error)                      {}

func TestStrategiesReleaseAbandonedReadAfterWriteFailure(t *testing.T) {
	const batches = 200
	cases := []struct {
		name     string
		strategy WriteStrategy
		setup    func(*IngestionJob, *fakeDestination)
	}{
		{name: "append", strategy: &AppendStrategy{}},
		{name: "replace", strategy: &ReplaceStrategy{}},
		{name: "merge", strategy: &MergeStrategy{}},
		{name: "delete+insert", strategy: &DeleteInsertStrategy{}},
		{name: "scd2", strategy: &SCD2Strategy{}},
		{
			name:     "in-place replace",
			strategy: &inPlaceReplaceStrategy{},
			setup: func(job *IngestionJob, dest *fakeDestination) {
				job.Destination = &stagingInsertDestination{truncateCapableDestination: &truncateCapableDestination{fakeDestination: dest}}
				job.Config.PrimaryKeys = nil
				job.Schema.PrimaryKeys = nil
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job, baseSource, dest := minimalJob()
			job.Config.IncrementalStrategy = tc.strategy.Name()
			dest.writeErr = errors.New("ORA-00001: unique constraint violated")
			dest.writeAbortAfter = 2
			if tc.setup != nil {
				tc.setup(job, dest)
			}
			src := &blockingSendSourceTable{fakeSourceTable: baseSource, done: make(chan struct{})}
			for i := range batches {
				src.batches = append(src.batches, intStringRecordBatch(t, "id", []int64{int64(i)}, "name", []string{" n "}))
			}
			job.Table = src
			job.WhitespaceTrimmer = transformer.NewWhitespaceTrimmer()
			tracker, err := progress.NewTracker(noopProgressDisplay{})
			require.NoError(t, err)
			tracker.Start(t.Context())
			t.Cleanup(func() { tracker.Stop(nil) })
			job.Tracker = tracker

			result := make(chan error, 1)
			go func() { result <- tc.strategy.Execute(context.Background(), job) }()

			select {
			case err := <-result:
				require.ErrorContains(t, err, "ORA-00001")
			case <-time.After(10 * time.Second):
				t.Fatal("Execute did not return after the destination write failed")
			}
			select {
			case <-src.done:
			case <-time.After(10 * time.Second):
				t.Fatal("source producer is still blocked on a send after the destination write failed")
			}
			require.Eventually(t, func() bool { return src.releases.Load() == batches }, 5*time.Second, 10*time.Millisecond,
				"every source batch must be released")
		})
	}
}
