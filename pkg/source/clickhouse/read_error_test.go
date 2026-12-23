package clickhouse

import (
	"errors"
	"testing"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/bruin-data/ingestr/pkg/schema"
)

type failingRows struct {
	values []int64
	index  int
	err    error
	done   bool
}

func (r *failingRows) Next() bool {
	if r.index >= len(r.values) {
		r.done = true
		return false
	}
	r.index++
	return true
}

func (r *failingRows) Scan(dest ...any) error {
	*dest[0].(*int64) = r.values[r.index-1]
	return nil
}

func (r *failingRows) ScanStruct(any) error { return errors.New("not implemented") }

func (r *failingRows) ColumnTypes() []driver.ColumnType { return nil }

func (r *failingRows) Totals(...any) error { return nil }

func (r *failingRows) Columns() []string { return []string{"id"} }

func (r *failingRows) Close() error { return nil }

func (r *failingRows) Err() error {
	if r.done {
		return r.err
	}
	return nil
}

func (r *failingRows) HasData() bool { return false }

func TestRowsToArrowRecordBatchReturnsErrorAfterFullBatch(t *testing.T) {
	readErr := errors.New("read failed")
	columns := []schema.Column{{Name: "id", DataType: schema.TypeInt64}}
	rawTypes := []string{"Int64"}
	rows := &failingRows{values: []int64{1, 2}, err: readErr}
	arrowSchema := buildArrowSchema(columns)

	record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, rawTypes, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	record.Release()
	if count != 2 {
		t.Fatalf("first batch row count = %d, want 2", count)
	}

	record, count, err = rowsToArrowRecordBatch(rows, arrowSchema, columns, rawTypes, 2, 0)
	if !errors.Is(err, readErr) {
		t.Fatalf("second batch error = %v, want %v", err, readErr)
	}
	if record != nil || count != 0 {
		t.Fatalf("second batch = %v, %d rows, want nil, 0", record, count)
	}
}
