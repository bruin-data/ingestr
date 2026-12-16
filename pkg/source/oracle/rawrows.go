package oracle

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/converters"
)

// With RAW_COLUMNS the driver keeps fetched values as wire bytes; these
// decode them straight into Arrow builders. Every value goes either into a
// typed fast path or, failing that, into arrowconv as the same Go value the
// driver would have produced, so results match the regular path.

func appendRawValue(b array.Builder, typ goora.TNSType, raw []byte) error {
	if raw == nil {
		b.AppendNull()
		return nil
	}
	switch typ {
	case goora.NCHAR, goora.CHAR:
		if sb, ok := b.(*array.StringBuilder); ok {
			sb.BinaryBuilder.Append(raw)
			return nil
		}
		arrowconv.AppendValue(b, string(raw))
	case goora.NUMBER:
		return appendOracleNumber(b, raw)
	case goora.IBDouble:
		v, err := decodeBinaryDouble(raw)
		if err != nil {
			return err
		}
		if fb, ok := b.(*array.Float64Builder); ok {
			fb.Append(v)
			return nil
		}
		arrowconv.AppendValue(b, v)
	case goora.IBFloat:
		v, err := decodeBinaryFloat(raw)
		if err != nil {
			return err
		}
		arrowconv.AppendValue(b, v)
	case goora.RAW:
		arrowconv.AppendValue(b, raw)
	case goora.DATE, goora.TIMESTAMP, goora.TIMESTAMPTZ, goora.TimeStampDTY, goora.TimeStampTZ_DTY:
		t, err := converters.DecodeDate(raw)
		if err != nil {
			return err
		}
		if tb, ok := b.(*array.TimestampBuilder); ok {
			tb.Append(arrow.Timestamp(t.UnixMicro()))
			return nil
		}
		arrowconv.AppendValue(b, t)
	default:
		return fmt.Errorf("unsupported raw column type %v", typ)
	}
	return nil
}

// rawRowPipe fetches raw rows on its own goroutine so the next fetch round
// trip overlaps with appending the previous rows to Arrow builders. Each fetch
// gets a new driver buffer, so handed-over values stay valid.
type rawRowPipe struct {
	columns int
	chunks  chan [][]byte
	done    chan struct{}
	cancel  context.CancelFunc
	err     error
	current [][]byte
	next    int
}

const rawPipeChunkRows = 1024

func newRawRowPipe(ctx context.Context, ds rawRowSource, columns int) *rawRowPipe {
	ctx, cancel := context.WithCancel(ctx)
	p := &rawRowPipe{columns: columns, chunks: make(chan [][]byte, 8), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(p.done)
		defer close(p.chunks)
		row := make([][]byte, columns)
		chunk := make([][]byte, 0, rawPipeChunkRows*columns)
		for {
			err := ds.NextRaw(row)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				p.err = fmt.Errorf("error iterating rows: %w", err)
				return
			}
			chunk = append(chunk, row...)
			if len(chunk) == cap(chunk) {
				select {
				case p.chunks <- chunk:
				case <-ctx.Done():
					p.err = ctx.Err()
					return
				}
				chunk = make([][]byte, 0, rawPipeChunkRows*columns)
			}
		}
		if len(chunk) > 0 {
			select {
			case p.chunks <- chunk:
			case <-ctx.Done():
				p.err = ctx.Err()
			}
		}
	}()
	return p
}

func (p *rawRowPipe) NextRaw(dest [][]byte) error {
	for p.next >= len(p.current) {
		chunk, ok := <-p.chunks
		if !ok {
			<-p.done
			if p.err != nil {
				return p.err
			}
			return io.EOF
		}
		p.current, p.next = chunk, 0
	}
	copy(dest, p.current[p.next:p.next+p.columns])
	p.next += p.columns
	return nil
}

func (p *rawRowPipe) Close() {
	p.cancel()
	for range p.chunks {
	}
	<-p.done
}

type rawRowSource interface {
	NextRaw(dest [][]byte) error
}

// The driver's converters flip bits in place; raw values can be shared between
// rows (Oracle sends a repeated value once), so decode without mutating.
func decodeBinaryDouble(raw []byte) (float64, error) {
	if len(raw) != 8 {
		return 0, fmt.Errorf("invalid BINARY_DOUBLE length %d", len(raw))
	}
	bits := binary.BigEndian.Uint64(raw)
	if bits&(1<<63) != 0 {
		bits &^= 1 << 63
	} else {
		bits = ^bits
	}
	return math.Float64frombits(bits), nil
}

func decodeBinaryFloat(raw []byte) (float32, error) {
	if len(raw) != 4 {
		return 0, fmt.Errorf("invalid BINARY_FLOAT length %d", len(raw))
	}
	bits := binary.BigEndian.Uint32(raw)
	if bits&(1<<31) != 0 {
		bits &^= 1 << 31
	} else {
		bits = ^bits
	}
	return math.Float32frombits(bits), nil
}

func rawRowsToArrowRecordBatch(ds rawRowSource, types []goora.TNSType, values [][]byte, arrowSchema *arrow.Schema, columns []schema.Column, batchSize int, maxBatchBytes int64) (arrow.RecordBatch, int64, error) {
	mem := memory.NewGoAllocator()
	builders := make([]array.Builder, len(columns))
	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
	}
	release := func() {
		for _, b := range builders {
			b.Release()
		}
	}

	var rowCount, accBytes int64
	for {
		if err := ds.NextRaw(values); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			release()
			return nil, 0, fmt.Errorf("error iterating rows: %w", err)
		}
		for i, raw := range values {
			if err := appendRawValue(builders[i], types[i], raw); err != nil {
				release()
				return nil, 0, fmt.Errorf("failed to decode column %s: %w", columns[i].Name, err)
			}
			accBytes += int64(len(raw))
		}
		rowCount++
		if batchSize > 0 && rowCount >= int64(batchSize) {
			break
		}
		if maxBatchBytes > 0 && accBytes >= maxBatchBytes {
			break
		}
	}
	if rowCount == 0 {
		release()
		return nil, 0, nil
	}
	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
	}
	release()
	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)
	for _, arr := range arrays {
		arr.Release()
	}
	return record, rowCount, nil
}
