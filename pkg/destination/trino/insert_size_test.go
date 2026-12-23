package trino

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSplitsInsertsOverQueryMaxLength(t *testing.T) {
	const numRows = 100

	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema(
		[]arrow.Field{{Name: "body", Type: arrow.BinaryTypes.String}}, nil))
	defer builder.Release()
	for range numRows {
		builder.Field(0).(*array.StringBuilder).Append(strings.Repeat("x", 30_000))
	}

	var queries []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, actual string) error {
		queries = append(queries, actual)
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	for range numRows {
		mock.ExpectExec("insert").WillReturnResult(sqlmock.NewResult(0, 1))
	}

	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
	close(records)

	d := &TrinoDestination{db: db}
	require.NoError(t, d.Write(context.Background(), records, destination.WriteOptions{Table: "iceberg.analytics.docs"}))

	rows := 0
	for _, q := range queries {
		if !strings.HasPrefix(q, "INSERT") {
			continue
		}
		assert.LessOrEqual(t, len(q), 1_000_000)
		rows += strings.Count(q, "('x")
	}
	assert.Equal(t, numRows, rows)
}
