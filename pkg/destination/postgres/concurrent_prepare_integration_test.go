//go:build integration

package postgres

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	_ "github.com/bruin-data/ingestr/internal/testutil/quiettc"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Concurrent runs prepare the shared CDC registry with CREATE TABLE IF NOT
// EXISTS, which PostgreSQL does not make race-safe: the loser fails on the
// catalog's unique indexes instead of seeing the winner's table.
func TestPrepareTableToleratesConcurrentCreators(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	uri := fmt.Sprintf("postgres://testuser:testpass@%s:%s/testdb?sslmode=disable", host, port.Port())

	tableSchema := &schema.TableSchema{Columns: []schema.Column{
		{Name: "destination_table", DataType: schema.TypeString},
		{Name: "connector_id", DataType: schema.TypeString},
	}}
	const creators = 8
	dests := make([]*PostgresDestination, creators)
	for i := range dests {
		dests[i] = NewPostgresDestination()
		require.NoError(t, dests[i].Connect(ctx, uri))
		defer func(d *PostgresDestination) { _ = d.Close(context.Background()) }(dests[i])
	}

	for round := range 20 {
		table := fmt.Sprintf("_bruin_staging.cdc_targets_%d", round)
		start := make(chan struct{})
		errs := make(chan error, creators)
		var wg sync.WaitGroup
		for _, d := range dests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- d.PrepareTable(ctx, destination.PrepareOptions{
					Table: table, Schema: tableSchema, PrimaryKeys: []string{"destination_table"},
				})
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err, "round %d", round)
		}
	}
}
