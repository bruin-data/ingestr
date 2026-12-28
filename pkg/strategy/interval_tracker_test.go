package strategy

import (
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// TestIntervalTracker_TimestampUnitsGiveSameTime pins that the tracker reads a timestamp key with
// the column's own unit. delete+insert derives its DELETE window from these bounds, so a misread
// unit (a timestamp[ms] value from 2023-11-14 read as 1970-01-20) deletes nothing and the staged
// rows are inserted again.
func TestIntervalTracker_TimestampUnitsGiveSameTime(t *testing.T) {
	wantMin := time.Date(2023, 11, 14, 22, 13, 20, 0, time.UTC)
	wantMax := wantMin.Add(24 * time.Hour)

	cases := []struct {
		name string
		unit arrow.TimeUnit
		raw  func(time.Time) int64
	}{
		{"second", arrow.Second, func(v time.Time) int64 { return v.Unix() }},
		{"millisecond", arrow.Millisecond, func(v time.Time) int64 { return v.UnixMilli() }},
		{"microsecond", arrow.Microsecond, func(v time.Time) int64 { return v.UnixMicro() }},
		{"nanosecond", arrow.Nanosecond, func(v time.Time) int64 { return v.UnixNano() }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := memory.NewCheckedAllocator(memory.NewGoAllocator())
			t.Cleanup(func() { pool.AssertSize(t, 0) })

			dt := &arrow.TimestampType{Unit: tc.unit}
			fields := []arrow.Field{{Name: "ts", Type: dt, Nullable: true}}
			sch := arrow.NewSchema(fields, nil)

			b := array.NewTimestampBuilder(pool, dt)
			defer b.Release()
			b.Append(arrow.Timestamp(tc.raw(wantMax)))
			b.AppendNull()
			b.Append(arrow.Timestamp(tc.raw(wantMin)))
			arr := b.NewArray()
			defer arr.Release()

			rec := array.NewRecordBatch(sch, []arrow.Array{arr}, int64(arr.Len()))

			tk := NewIntervalTracker("ts")
			for res := range tk.Wrap(mustClosedRecords(source.RecordBatchResult{Batch: rec})) {
				if res.Batch != nil {
					res.Batch.Release()
				}
			}

			gotMin, ok := tk.Min.(time.Time)
			require.True(t, ok, "Min = %T, want time.Time", tk.Min)
			gotMax, ok := tk.Max.(time.Time)
			require.True(t, ok, "Max = %T, want time.Time", tk.Max)
			require.True(t, gotMin.Equal(wantMin), "Min = %v, want %v", gotMin, wantMin)
			require.True(t, gotMax.Equal(wantMax), "Max = %v, want %v", gotMax, wantMax)
		})
	}
}
