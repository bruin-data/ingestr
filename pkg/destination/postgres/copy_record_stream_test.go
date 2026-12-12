package postgres

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pgx/v5/pgtype"
)

type releaseCountingRecord struct {
	arrow.RecordBatch
	releases atomic.Int32
}

func (r *releaseCountingRecord) Release() {
	r.releases.Add(1)
	r.RecordBatch.Release()
}

func TestPostgresRecordCopyStreamMatchesSingleRecordEncoding(t *testing.T) {
	first := int32Record(t, 1, 2)
	second := int32Record(t, 3, 4)
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: second}
	close(records)

	stream, err := newPostgresRecordCopyStream(t.Context(), records, first, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID})
	if err != nil {
		t.Fatal(err)
	}
	actual, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()

	combined := int32Record(t, 1, 2, 3, 4)
	defer combined.Release()
	reader, ok := newArrowCopyReader(combined, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID})
	if !ok {
		t.Fatal("combined record did not support direct PostgreSQL COPY")
	}
	expected, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(actual, expected) {
		t.Fatalf("streamed COPY bytes differ from single-record encoding\nactual:   %x\nexpected: %x", actual, expected)
	}
	if stream.Batches() != 2 {
		t.Fatalf("Batches() = %d, want 2", stream.Batches())
	}
}

func TestPostgresRecordCopyStreamReleasesConsumedRecords(t *testing.T) {
	first := &releaseCountingRecord{RecordBatch: int32Record(t, 1)}
	second := &releaseCountingRecord{RecordBatch: int32Record(t, 2)}
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: second}
	close(records)

	stream, err := newPostgresRecordCopyStream(t.Context(), records, first, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		t.Fatal(err)
	}
	stream.Close()

	if got := first.releases.Load(); got != 1 {
		t.Fatalf("first record releases = %d, want 1", got)
	}
	if got := second.releases.Load(); got != 1 {
		t.Fatalf("second record releases = %d, want 1", got)
	}
}

func TestPostgresRecordCopyStreamDefersSourceErrorUntilCopyBoundary(t *testing.T) {
	first := int32Record(t, 1)
	sourceErr := errors.New("source failed")
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Err: sourceErr}
	close(records)

	stream, err := newPostgresRecordCopyStream(t.Context(), records, first, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		t.Fatal(err)
	}
	stream.Close()

	pending := stream.Pending()
	if pending == nil || !errors.Is(pending.Err, sourceErr) {
		t.Fatalf("Pending() = %#v, want source error", pending)
	}
}

func int32Record(t *testing.T, values ...int32) arrow.RecordBatch {
	t.Helper()
	builder := array.NewInt32Builder(memory.DefaultAllocator)
	builder.AppendValues(values, nil)
	column := builder.NewArray()
	builder.Release()
	record := array.NewRecordBatch(
		arrow.NewSchema([]arrow.Field{{Name: "value", Type: arrow.PrimitiveTypes.Int32}}, nil),
		[]arrow.Array{column},
		int64(len(values)),
	)
	column.Release()
	return record
}

func int32TableSchema() *schema.TableSchema {
	return &schema.TableSchema{Columns: []schema.Column{{Name: "value", DataType: schema.TypeInt32}}}
}

func TestPostgresRecordCopyStreamSplitsRecordsAtByteBudget(t *testing.T) {
	original := postgresCopyStreamByteBudget
	postgresCopyStreamByteBudget = 10 * 8
	t.Cleanup(func() { postgresCopyStreamByteBudget = original })

	values := make([]int32, 25)
	for i := range values {
		values[i] = int32(i)
	}
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: int32Record(t, 100, 101)}
	close(records)

	var streamed []byte
	var copies, rows int
	next := int32Record(t, values...)
	for next != nil {
		stream, err := newPostgresRecordCopyStream(t.Context(), records, next, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID})
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := io.ReadAll(stream)
		if err != nil {
			t.Fatal(err)
		}
		stream.Close()
		copies++
		if int64(len(encoded)) > postgresCopyStreamByteBudget+int64(len(postgresBinaryCopyHeader))+2 {
			t.Fatalf("COPY %d encoded %d bytes, budget %d", copies, len(encoded), postgresCopyStreamByteBudget)
		}
		body := encoded[len(postgresBinaryCopyHeader) : len(encoded)-2]
		rows += len(body) / 10
		streamed = append(streamed, body...)

		next = nil
		if pending := stream.Pending(); pending != nil {
			next = pending.Batch
		} else if result, ok := <-records; ok {
			next = result.Batch
		}
	}

	all := int32Record(t, append(values, 100, 101)...)
	defer all.Release()
	reader, ok := newArrowCopyReaderWithBoundaries(all, int32TableSchema(), pgtype.NewMap(), []uint32{pgtype.Int4OID}, false, false)
	if !ok {
		t.Fatal("record did not support direct PostgreSQL COPY")
	}
	expected, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(streamed, expected) {
		t.Fatalf("split COPY bytes differ from single-record encoding")
	}
	if rows != 27 || copies != 4 {
		t.Fatalf("rows = %d, copies = %d; want 27 rows over 4 COPYs", rows, copies)
	}
}

func TestPostgresRecordCopyStreamBudgetsSkewedStringRows(t *testing.T) {
	original := postgresCopyStreamByteBudget
	postgresCopyStreamByteBudget = 200
	t.Cleanup(func() { postgresCopyStreamByteBudget = original })

	values := make([]string, 0, 60)
	for range 6 {
		values = append(values, strings.Repeat("x", 80))
	}
	for range 54 {
		values = append(values, "y")
	}
	builder := array.NewStringBuilder(memory.DefaultAllocator)
	builder.AppendValues(values, nil)
	column := builder.NewArray()
	builder.Release()
	record := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{{Name: "value", Type: arrow.BinaryTypes.String}}, nil), []arrow.Array{column}, int64(len(values)))
	column.Release()
	tableSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "value", DataType: schema.TypeString}}}
	oids := []uint32{pgtype.TextOID}

	records := make(chan source.RecordBatchResult)
	close(records)
	var copies int
	for next := record; next != nil; {
		stream, err := newPostgresRecordCopyStream(t.Context(), records, next, tableSchema, pgtype.NewMap(), oids)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := io.ReadAll(stream)
		if err != nil {
			t.Fatal(err)
		}
		stream.Close()
		copies++
		if body := len(encoded) - len(postgresBinaryCopyHeader) - 2; int64(body) > postgresCopyStreamByteBudget {
			t.Fatalf("COPY %d sent %d bytes, budget %d", copies, body, postgresCopyStreamByteBudget)
		}
		next = nil
		if pending := stream.Pending(); pending != nil {
			next = pending.Batch
		}
	}
	if copies < 4 {
		t.Fatalf("copies = %d, want the wide rows spread over several COPYs", copies)
	}
}
