package source

import (
	"context"
	"time"
)

// SendResult delivers r on out unless ctx is done first, in which case r's
// batch is released and false is returned. Producers use it so that a consumer
// that stops reading (for example after a destination write error) cannot
// leave them blocked on the send while holding connections or batches.
func SendResult(ctx context.Context, out chan<- RecordBatchResult, r RecordBatchResult) bool {
	if ctx.Err() == nil {
		select {
		case out <- r:
			return true
		case <-ctx.Done():
		}
	}
	if r.Batch != nil {
		r.Batch.Release()
	}
	return false
}

// DrainResults releases every batch left on ch until it is closed or timeout
// elapses, and reports whether ch was closed. A consumer that stops early
// cancels the read and then drains, so producers blocked on a send can exit.
func DrainResults(ch <-chan RecordBatchResult, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case res, ok := <-ch:
			if !ok {
				return true
			}
			if res.Batch != nil {
				res.Batch.Release()
			}
		case <-timer.C:
			return false
		}
	}
}
