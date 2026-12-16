package pipeline

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	internalregistry "github.com/bruin-data/ingestr/internal/registry"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// connHoldingSource mirrors the Postgres source: each read holds a pooled
// connection until its producer goroutine exits, and Close waits for every
// connection to come back.
type connHoldingSource struct {
	table *connHoldingTable
}

func (s *connHoldingSource) Schemes() []string                     { return []string{"connholding"} }
func (s *connHoldingSource) Connect(context.Context, string) error { return nil }
func (s *connHoldingSource) HandlesIncrementality() bool           { return false }
func (s *connHoldingSource) Close(context.Context) error           { s.table.conns.Wait(); return nil }

func (s *connHoldingSource) GetTable(context.Context, source.TableRequest) (source.SourceTable, error) {
	return s.table, nil
}

type connHoldingTable struct {
	tableSchema *schema.TableSchema
	batches     int
	rowsPer     int
	alloc       *memory.CheckedAllocator
	conns       sync.WaitGroup
	// onBatch, when set, runs before each batch is sent.
	onBatch func(int)
}

func (t *connHoldingTable) Name() string                         { return t.tableSchema.Name }
func (t *connHoldingTable) PrimaryKeys() []string                { return t.tableSchema.PrimaryKeys }
func (t *connHoldingTable) IncrementalKey() string               { return "" }
func (t *connHoldingTable) Strategy() config.IncrementalStrategy { return "" }
func (t *connHoldingTable) HasKnownSchema() bool                 { return true }
func (t *connHoldingTable) GetSchema(context.Context) (*schema.TableSchema, error) {
	return t.tableSchema, nil
}

func (t *connHoldingTable) Read(ctx context.Context, _ source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)
	arrowSchema := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: true},
	}, nil)
	t.conns.Add(1)
	go func() {
		defer t.conns.Done()
		defer close(results)
		for b := range t.batches {
			if t.onBatch != nil {
				t.onBatch(b)
			}
			builder := array.NewRecordBuilder(t.alloc, arrowSchema)
			for i := range t.rowsPer {
				builder.Field(0).(*array.Int64Builder).Append(int64(b*t.rowsPer + i + 1))
				builder.Field(1).(*array.StringBuilder).Append("row")
			}
			batch := builder.NewRecordBatch()
			builder.Release()
			if !source.SendResult(ctx, results, source.RecordBatchResult{Batch: batch}) {
				return
			}
		}
	}()
	return results, nil
}

// Appending rows that already exist in a primary-keyed destination fails on
// the first batch. The destination returns without reading the rest of the
// stream; the run must still return the error instead of hanging in the
// source's Close while the producer waits to send.
func TestRunReturnsWriteErrorWhenDestinationStopsReading(t *testing.T) {
	destPath := filepath.Join(t.TempDir(), "dest.db")
	db, err := sql.Open("sqlite", destPath)
	require.NoError(t, err)
	_, err = db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items VALUES (1, 'row');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	alloc := memory.NewCheckedAllocator(memory.NewGoAllocator())
	table := &connHoldingTable{
		tableSchema: &schema.TableSchema{
			Name: "items",
			Columns: []schema.Column{
				{Name: "id", DataType: schema.TypeInt64},
				{Name: "name", DataType: schema.TypeString, Nullable: true},
			},
			PrimaryKeys: []string{"id"},
		},
		batches: 500,
		rowsPer: 10,
		alloc:   alloc,
	}
	internalregistry.RegisterSource([]string{"connholding"}, func() any { return &connHoldingSource{table: table} })

	cfg := &config.IngestConfig{
		SourceURI:                   "connholding://source",
		SourceTable:                 "items",
		DestURI:                     "sqlite:///" + destPath,
		DestTable:                   "items",
		IncrementalStrategy:         config.StrategyAppend,
		IncrementalStrategyExplicit: true,
		NoLoadTimestamp:             true,
		NoRunID:                     true,
	}

	done := make(chan error, 1)
	go func() { done <- New(cfg).Run(context.Background()) }()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "UNIQUE constraint failed")
	case <-time.After(30 * time.Second):
		t.Fatal("pipeline hung after the destination write failed")
	}
	require.Eventually(t, func() bool { return alloc.CurrentAlloc() == 0 }, 5*time.Second, 10*time.Millisecond,
		"batches still in flight when the write failed must be released")
}

// A reader cancelled mid-stream closes its channel without an error. A
// destination that ignores ctx (CSV) then sees a cleanly ended stream, so the
// run itself must report the cancellation instead of an incomplete success.
func TestRunReportsCancellationWhenReaderStopsQuietly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	table := &connHoldingTable{
		tableSchema: &schema.TableSchema{
			Name: "items",
			Columns: []schema.Column{
				{Name: "id", DataType: schema.TypeInt64},
				{Name: "name", DataType: schema.TypeString, Nullable: true},
			},
		},
		batches: 500,
		rowsPer: 10,
		alloc:   memory.NewCheckedAllocator(memory.NewGoAllocator()),
		onBatch: func(b int) {
			if b == 3 {
				cancel()
			}
		},
	}
	internalregistry.RegisterSource([]string{"connholding"}, func() any { return &connHoldingSource{table: table} })

	cfg := &config.IngestConfig{
		SourceURI:                   "connholding://source",
		SourceTable:                 "items",
		DestURI:                     "csv://" + filepath.Join(t.TempDir(), "out.csv"),
		DestTable:                   "items",
		IncrementalStrategy:         config.StrategyAppend,
		IncrementalStrategyExplicit: true,
		NoLoadTimestamp:             true,
		NoRunID:                     true,
	}
	require.ErrorIs(t, New(cfg).Run(ctx), context.Canceled)
}
