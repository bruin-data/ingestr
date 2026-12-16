//go:build integration

package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestStagingWriteParallelDoesNotLeakAsyncCommit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "postgres:16-alpine",
			Env: map[string]string{
				"POSTGRES_USER": "testuser", "POSTGRES_PASSWORD": "testpass", "POSTGRES_DB": "testdb",
			},
			ExposedPorts: []string{"5432/tcp"},
			WaitingFor: wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	require.NoError(t, err)
	defer func() { _ = container.Terminate(context.Background()) }()
	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)

	dest := NewPostgresDestination()
	require.NoError(t, dest.Connect(ctx, fmt.Sprintf("postgres://testuser:testpass@%s:%s/testdb?sslmode=disable", host, port.Port())))
	defer func() { _ = dest.Close(context.Background()) }()

	tableSchema := &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}}
	require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: "public.events_staging", Schema: tableSchema, DropFirst: true}))

	const batches, rowsPerBatch = 20, 1000
	records := make(chan source.RecordBatchResult, batches)
	for b := range batches {
		builder := array.NewInt64Builder(memory.DefaultAllocator)
		for i := range rowsPerBatch {
			builder.Append(int64(b*rowsPerBatch + i))
		}
		column := builder.NewArray()
		builder.Release()
		records <- source.RecordBatchResult{Batch: array.NewRecordBatch(
			arrow.NewSchema([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int64}}, nil),
			[]arrow.Array{column}, rowsPerBatch,
		)}
		column.Release()
	}
	close(records)

	require.NoError(t, dest.WriteParallel(ctx, records, destination.WriteOptions{
		Table: "public.events_staging", Schema: tableSchema, Parallelism: 4, StagingTable: true,
	}))

	var count, distinct int
	require.NoError(t, dest.pool.QueryRow(ctx, `SELECT COUNT(*), COUNT(DISTINCT id) FROM public.events_staging`).Scan(&count, &distinct))
	require.Equal(t, batches*rowsPerBatch, count)
	require.Equal(t, batches*rowsPerBatch, distinct)

	conns := dest.pool.AcquireAllIdle(ctx)
	require.NotEmpty(t, conns)
	for _, conn := range conns {
		var setting string
		require.NoError(t, conn.QueryRow(ctx, `SHOW synchronous_commit`).Scan(&setting))
		require.Equal(t, "on", setting)
		conn.Release()
	}
}
