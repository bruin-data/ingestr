package oracle

import (
	"context"
	"database/sql"
	"fmt"
)

// go-ora decodes rows on the goroutine that calls rows.Next, which is the
// critical path of a single-cursor read. rowPipe runs Next/Scan on its own
// goroutine and hands scanned values over in chunks, so building Arrow arrays
// overlaps with decoding the next rows.

const rowPipeChunkRows = 512

type rowChunk struct {
	values []any
	rows   int
}

type rowPipe struct {
	columns int
	chunks  chan rowChunk
	free    chan []any
	cancel  context.CancelFunc
	done    chan struct{}
	err     error

	current rowChunk
	next    int
}

func newRowPipe(ctx context.Context, rows *sql.Rows, columns int) *rowPipe {
	ctx, cancel := context.WithCancel(ctx)
	p := &rowPipe{
		columns: columns,
		chunks:  make(chan rowChunk, 4),
		free:    make(chan []any, 6),
		cancel:  cancel,
		done:    make(chan struct{}),
	}
	go p.scan(ctx, rows)
	return p
}

func (p *rowPipe) scan(ctx context.Context, rows *sql.Rows) {
	defer close(p.done)
	defer close(p.chunks)

	scanDest := make([]any, p.columns)
	targets := make([]any, p.columns)
	for i := range scanDest {
		scanDest[i] = &targets[i]
	}
	var chunk rowChunk
	send := func() bool {
		select {
		case p.chunks <- chunk:
			chunk = rowChunk{}
			return true
		case <-ctx.Done():
			p.err = ctx.Err()
			return false
		}
	}
	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			p.err = fmt.Errorf("failed to scan row: %w", err)
			return
		}
		if chunk.values == nil {
			select {
			case chunk.values = <-p.free:
			default:
				chunk.values = make([]any, rowPipeChunkRows*p.columns)
			}
		}
		copy(chunk.values[chunk.rows*p.columns:], targets)
		chunk.rows++
		if chunk.rows == rowPipeChunkRows && !send() {
			return
		}
	}
	if err := rows.Err(); err != nil {
		p.err = fmt.Errorf("error iterating rows: %w", err)
		return
	}
	if chunk.rows > 0 {
		send()
	}
}

// Next returns the next row's values, valid until the following call.
func (p *rowPipe) Next() ([]any, bool) {
	for p.next >= p.current.rows {
		if p.current.values != nil {
			clear(p.current.values)
			select {
			case p.free <- p.current.values:
			default:
			}
		}
		chunk, ok := <-p.chunks
		if !ok {
			p.current = rowChunk{}
			return nil, false
		}
		p.current, p.next = chunk, 0
	}
	row := p.current.values[p.next*p.columns : (p.next+1)*p.columns]
	p.next++
	return row, true
}

// Err reports a scan error once Next has returned false.
func (p *rowPipe) Err() error {
	<-p.done
	return p.err
}

// Close stops the scanner and waits for it, so rows can be closed safely.
func (p *rowPipe) Close() {
	p.cancel()
	for range p.chunks {
	}
	<-p.done
}
