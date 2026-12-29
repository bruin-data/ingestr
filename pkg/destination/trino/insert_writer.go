package trino

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"golang.org/x/sync/errgroup"
)

const (
	// defaultRowsPerInsert applies when the caller sets no --loader-file-size.
	defaultRowsPerInsert = 25_000
	// insertGuardReserve leaves room for the guard, which is only known when the INSERT is sent.
	insertGuardReserve = 2_000
)

// insertWriter collects the rows of one table into INSERTs that are as large as the server allows,
// across record batches, and sends up to a fixed number of them at a time.
type insertWriter struct {
	d             *TrinoDestination
	table         string
	uuidColumns   map[string]bool
	rowsPerInsert atomic.Int64 // lowered when rows span too many partitions
	reserve       int
	guard         func(ctx context.Context) (string, error) // condition for the next INSERT, if set
	slots         chan struct{}                             // shared by all tables, if set

	inserts *errgroup.Group
	ctx     context.Context // done as soon as an INSERT fails

	stmt    insertStatement
	pending []insertRow
	length  int   // of pending, with separators
	handed  int64 // rows handed to INSERTs
}

func (d *TrinoDestination) newInsertWriter(ctx context.Context, catalog, table string, uuidColumns map[string]bool, opts destination.WriteOptions) *insertWriter {
	w := &insertWriter{d: d, table: table, uuidColumns: uuidColumns}
	if opts.LoaderFileSize > 0 {
		w.rowsPerInsert.Store(int64(opts.LoaderFileSize))
	} else {
		w.rowsPerInsert.Store(defaultRowsPerInsert)
	}
	if opts.Parallelism > 1 {
		d.insertSlotsOnce.Do(func() { d.insertSlots = make(chan struct{}, opts.Parallelism) })
		w.slots = d.insertSlots
	}
	w.inserts, w.ctx = errgroup.WithContext(ctx)
	w.inserts.SetLimit(d.insertParallelism(ctx, catalog, opts))
	return w
}

// insertParallelism returns how many INSERTs may run at once into one table. Only a staging table gets
// more than one: a failed load leaves no more than the leading rows in any other table. Iceberg and
// Hive reject concurrent commits to one table, so the connector has to be known to allow them.
func (d *TrinoDestination) insertParallelism(ctx context.Context, catalog string, opts destination.WriteOptions) int {
	if !opts.StagingTable || opts.CDCExpectedIncarnation != "" || opts.Parallelism <= 1 {
		return 1
	}
	switch d.connectorName(ctx, catalog) {
	case "memory", "postgresql":
		return opts.Parallelism
	default:
		return 1
	}
}

// connectorName returns "" when the user isn't allowed to see it.
func (d *TrinoDestination) connectorName(ctx context.Context, catalog string) string {
	if name, ok := d.connectorNames.Load(catalog); ok {
		return name.(string)
	}
	var name string
	query := "SELECT connector_name FROM system.metadata.catalogs WHERE catalog_name = " + escapeString(catalog)
	if err := d.db.QueryRowContext(ctx, query).Scan(&name); err != nil {
		config.Debug("[TRINO] Could not read the connector of catalog %s, inserting sequentially: %v", catalog, err)
	}
	d.connectorNames.Store(catalog, name)
	return name
}

// write returns the number of rows written, after the last INSERT has ended.
func (w *insertWriter) write(records <-chan source.RecordBatchResult) (int64, error) {
	readErr := w.read(records)
	if err := w.inserts.Wait(); err != nil {
		return 0, err
	}
	return w.handed, readErr
}

func (w *insertWriter) read(records <-chan source.RecordBatchResult) error {
	var current *arrow.Schema
	for {
		select {
		case <-w.ctx.Done():
			return w.ctx.Err()
		case result, ok := <-records:
			if !ok {
				w.flush()
				return w.ctx.Err()
			}
			if result.Err != nil {
				return result.Err
			}
			if result.Batch == nil {
				continue
			}
			if batchSchema := result.Batch.Schema(); current == nil || !current.Equal(batchSchema) {
				w.flush()
				current = batchSchema
				w.stmt = newInsertStatement(w.table, current, w.uuidColumns, &Dialect{jsonType: w.d.jsonType, hive: hiveTypesFrom(w.ctx)})
			}
			if err := w.d.noteRoundedKeys(w.ctx, w.table, result.Batch); err != nil {
				result.Batch.Release()
				return err
			}
			w.addBatch(result.Batch)
			result.Batch.Release()
		}
	}
}

func (w *insertWriter) addBatch(record arrow.RecordBatch) {
	config.Debug("[TRINO] Received %d rows, %d cols", record.NumRows(), record.NumCols())
	var buf []byte
	for i := 0; i < int(record.NumRows()) && w.ctx.Err() == nil; i++ {
		var row insertRow
		row, buf = renderInsertRow(record, i, buf)
		limit := w.d.queryLengthLimit() - w.stmt.fixedLength - w.reserve
		if len(w.pending) >= int(w.rowsPerInsert.Load()) || w.length+row.length > limit {
			w.flush()
		}
		w.pending = append(w.pending, row)
		w.length += row.length + len(insertRowSeparator)
	}
}

// flush hands the pending rows to an INSERT, and first waits for one to end if too many are running.
func (w *insertWriter) flush() {
	if len(w.pending) == 0 {
		return
	}
	stmt, rows, first := w.stmt, w.pending, w.handed+1
	w.handed += int64(len(rows))
	w.pending, w.length = nil, 0
	w.inserts.Go(func() error {
		for len(rows) > 0 {
			sent, err := w.insert(stmt, rows)
			if err != nil {
				return fmt.Errorf("failed to insert rows %d-%d: %w", first, first+int64(max(sent, 1))-1, err)
			}
			rows = rows[sent:]
			first += int64(sent)
		}
		return nil
	})
}

func (w *insertWriter) insert(stmt insertStatement, rows []insertRow) (int, error) {
	if w.slots != nil {
		select {
		case w.slots <- struct{}{}:
			defer func() { <-w.slots }()
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		}
	}
	if w.guard != nil {
		predicate, err := w.guard(w.ctx)
		if err != nil {
			return 0, err
		}
		stmt = stmt.guarded(predicate)
	}
	rows = rows[:min(len(rows), int(w.rowsPerInsert.Load()))]
	sent, err := w.d.insertRows(w.ctx, stmt, rows)
	if sent > 1 && isTooManyPartitions(err) {
		config.Debug("[TRINO] INSERT of %d rows has too many partitions, halving it: %v", sent, err)
		w.lowerRowsPerInsert(int64(sent / 2))
		return 0, nil
	}
	return sent, err
}

func (w *insertWriter) lowerRowsPerInsert(limit int64) {
	for {
		current := w.rowsPerInsert.Load()
		if current <= limit || w.rowsPerInsert.CompareAndSwap(current, limit) {
			return
		}
	}
}
