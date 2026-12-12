package postgres

import (
	"context"
	"fmt"
	"io"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pgx/v5/pgtype"
)

type postgresRecordCopyStream struct {
	ctx            context.Context
	records        <-chan source.RecordBatchResult
	tableSchema    *schema.TableSchema
	typeMap        *pgtype.Map
	oids           []uint32
	recordSchema   *arrow.Schema
	current        *arrowCopyReader
	currentRecord  arrow.RecordBatch
	pending        *source.RecordBatchResult
	headerOffset   int
	trailerOffset  int
	inputExhausted bool
	batches        int
	byteBudget     int64
	encodedBytes   int64
}

// postgresCopyStreamByteBudget bounds the bytes sent per COPY statement.
// A COPY that dirties more than PostgreSQL's 16MB bulk-write ring makes its
// backend flush WAL and data pages itself before reusing buffers; short COPYs
// leave that to the WAL writer and checkpointer. On a 298M-row load, 1-2MB was
// ~25% faster than 4MB and ~40% faster than 8MB or unbounded streams.
var postgresCopyStreamByteBudget int64 = 2 << 20

func newPostgresRecordCopyStream(ctx context.Context, records <-chan source.RecordBatchResult, first arrow.RecordBatch, tableSchema *schema.TableSchema, typeMap *pgtype.Map, oids []uint32) (*postgresRecordCopyStream, error) {
	stream := &postgresRecordCopyStream{
		ctx:          ctx,
		records:      records,
		tableSchema:  tableSchema,
		typeMap:      typeMap,
		oids:         oids,
		recordSchema: first.Schema(),
		byteBudget:   postgresCopyStreamByteBudget,
	}
	if err := stream.setRecord(first); err != nil {
		return nil, err
	}
	return stream, nil
}

func recordSupportsDirectPostgresCopy(record arrow.RecordBatch, oids []uint32) bool {
	if len(oids) != int(record.NumCols()) {
		return false
	}
	for column := 0; column < int(record.NumCols()); column++ {
		if _, ok := directArrowCopyColumn(record.Column(column), oids[column]); !ok {
			return false
		}
	}
	return true
}

func (s *postgresRecordCopyStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if s.headerOffset < len(postgresBinaryCopyHeader) {
		n := copy(p, postgresBinaryCopyHeader[s.headerOffset:])
		s.headerOffset += n
		return n, nil
	}

	for {
		if s.current != nil {
			n, err := s.current.Read(p)
			s.encodedBytes += int64(n)
			if err == nil {
				return n, nil
			}
			if err != io.EOF {
				return n, err
			}
			s.releaseCurrent()
		}

		if s.byteBudget > 0 && s.encodedBytes >= s.byteBudget {
			s.inputExhausted = true
		}
		if !s.inputExhausted {
			if err := s.nextRecord(); err != nil {
				return 0, err
			}
			if s.current != nil {
				continue
			}
		}

		if s.trailerOffset < 2 {
			trailer := [...]byte{0xff, 0xff}
			n := copy(p, trailer[s.trailerOffset:])
			s.trailerOffset += n
			return n, nil
		}
		return 0, io.EOF
	}
}

func (s *postgresRecordCopyStream) Close() {
	s.releaseCurrent()
}

func (s *postgresRecordCopyStream) Pending() *source.RecordBatchResult {
	return s.pending
}

func (s *postgresRecordCopyStream) Batches() int {
	return s.batches
}

func (s *postgresRecordCopyStream) nextRecord() error {
	for {
		var result source.RecordBatchResult
		var ok bool
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case result, ok = <-s.records:
		}
		if !ok {
			s.inputExhausted = true
			return nil
		}
		if result.Err != nil {
			s.pending = &result
			s.inputExhausted = true
			return nil
		}
		if result.Batch == nil {
			continue
		}
		if result.Batch.NumRows() == 0 {
			result.Batch.Release()
			continue
		}
		if !result.Batch.Schema().Equal(s.recordSchema) {
			s.pending = &result
			s.inputExhausted = true
			return nil
		}
		return s.setRecord(result.Batch)
	}
}

func (s *postgresRecordCopyStream) setRecord(record arrow.RecordBatch) error {
	record = s.splitToBudget(record)
	if record == nil {
		return nil
	}
	reader, ok := newArrowCopyReaderWithBoundaries(record, s.tableSchema, s.typeMap, s.oids, false, false)
	if !ok {
		record.Release()
		return fmt.Errorf("record schema no longer supports direct PostgreSQL COPY")
	}
	s.current = reader
	s.currentRecord = record
	s.batches++
	return nil
}

func (s *postgresRecordCopyStream) releaseCurrent() {
	if s.currentRecord != nil {
		s.currentRecord.Release()
		s.currentRecord = nil
	}
	s.current = nil
}

// splitToBudget returns the leading rows of record that fit in the remaining
// byte budget and defers the rest to the next COPY. The first record of a
// stream always contributes at least one row.
func (s *postgresRecordCopyStream) splitToBudget(record arrow.RecordBatch) arrow.RecordBatch {
	if s.byteBudget <= 0 {
		return record
	}
	rows := record.NumRows()
	estimate := estimateCopyBytes(record)
	remaining := s.byteBudget - s.encodedBytes
	if estimate <= remaining || rows <= 1 && s.batches == 0 {
		return record
	}
	fit := int64(float64(rows) * float64(max(remaining, 0)) / float64(estimate))
	if fit < 1 {
		if s.batches > 0 {
			s.pending = &source.RecordBatchResult{Batch: record}
			s.inputExhausted = true
			return nil
		}
		fit = 1
	}
	head := record.NewSlice(0, fit)
	s.pending = &source.RecordBatchResult{Batch: record.NewSlice(fit, rows)}
	s.inputExhausted = true
	record.Release()
	return head
}

func estimateCopyBytes(record arrow.RecordBatch) int64 {
	size := record.NumRows() * (2 + 4*record.NumCols())
	for _, column := range record.Columns() {
		size += estimateCopyColumnBytes(column)
	}
	return size
}

func estimateCopyColumnBytes(column arrow.Array) int64 {
	n := column.Len()
	if n == 0 {
		return 0
	}
	switch arr := column.(type) {
	case *array.String:
		return offsetSpan(arr.ValueOffsets())
	case *array.Binary:
		return offsetSpan(arr.ValueOffsets())
	case *array.LargeString:
		return offsetSpan(arr.ValueOffsets())
	case *array.LargeBinary:
		return offsetSpan(arr.ValueOffsets())
	}
	if fixed, ok := column.DataType().(arrow.FixedWidthDataType); ok {
		return int64(n) * int64(max(fixed.BitWidth()/8, 1))
	}
	var size int64
	for _, buffer := range column.Data().Buffers() {
		if buffer != nil {
			size += int64(buffer.Len())
		}
	}
	return size
}

func offsetSpan[T int32 | int64](offsets []T) int64 {
	return int64(offsets[len(offsets)-1] - offsets[0])
}
