//go:build integration

package integration

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/registry"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/duckdb"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

type slowDuckDBDestination struct {
	*duckdb.DuckDBDestination
}

func (s *slowDuckDBDestination) Schemes() []string { return []string{"slowduckdb"} }

func (s *slowDuckDBDestination) GetScheme() string { return "duckdb" }

func (s *slowDuckDBDestination) Connect(ctx context.Context, uri string) error {
	return s.DuckDBDestination.Connect(ctx, strings.TrimPrefix(uri, "slow"))
}

// Delay once after reading through the WAL barrier, before FinalizeBatch can
// acknowledge it. Staging and checkpoint writes don't need separate delays.
func (s *slowDuckDBDestination) MergeCDCTablesAtomically(ctx context.Context, merges []destination.CDCAtomicTableMerge) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return s.DuckDBDestination.MergeCDCTablesAtomically(ctx, merges)
	}
}

func init() {
	registry.Default.RegisterDestination([]string{"slowduckdb"}, func() interface{} {
		return &slowDuckDBDestination{DuckDBDestination: duckdb.NewDuckDBDestination()}
	})
}

// setupPostgresCDCContainerWithTimeout is a variant of setupPostgresCDCContainer
// that lets the test override wal_sender_timeout, which is what triggers the
// regression scenario (destination-write phase outlasting the timeout).
func setupPostgresCDCContainerWithTimeout(t *testing.T, ctx context.Context, walSenderTimeout string) (testcontainers.Container, string) {
	requireDocker(t)
	t.Helper()
	req := testcontainers.ContainerRequest{
		Image: "postgres:16-alpine",
		Env: map[string]string{
			"POSTGRES_USER":     "testuser",
			"POSTGRES_PASSWORD": "testpass",
			"POSTGRES_DB":       "testdb",
		},
		ExposedPorts: []string{"5432/tcp"},
		Cmd: []string{
			"postgres",
			"-c", "wal_level=logical",
			"-c", "max_replication_slots=4",
			"-c", "max_wal_senders=4",
			"-c", "wal_sender_timeout=" + walSenderTimeout,
		},
		WaitingFor: wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).
			WithStartupTimeout(60 * time.Second),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	require.NoError(t, err)

	host, err := container.Host(ctx)
	require.NoError(t, err)
	port, err := container.MappedPort(ctx, "5432")
	require.NoError(t, err)
	connString := fmt.Sprintf("postgres://testuser:testpass@%s:%s/testdb?sslmode=disable", host, port.Port())
	return container, connString
}

// TestPostgresCDC_BatchRunAdvancesSlotWithSlowWrites is a regression test for
// the silent-slot-freeze bug fixed by postgres_cdc.Source.startKeepalive.
//
// Without the fix, a destination-write phase that outlasts wal_sender_timeout
// causes the server to kill the walsender mid-write. The later
// FinalizeBatch's SendStandbyStatusUpdate then succeeds at the TCP layer but
// the slot's confirmed_flush_lsn never advances; the CLI exits 0 and lag
// grows across "successful" runs.
//
// This test forces that scenario deterministically: wal_sender_timeout=8s on
// the source, and slowduckdb with delay=10s on the destination. The
// destination phase outlasts the source's timeout; without the keepalive
// goroutine, assertBatchRunsAdvanceSlot fails on the first resume run
// because confirmed_flush_lsn stays frozen at the snapshot LSN. The timeout
// is chosen well above keepaliveInterval (5s) so the keepalive's
// send-then-tick cadence comfortably refreshes the walsender.
func TestPostgresCDC_BatchRunAdvancesSlotWithSlowWrites(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	ctx := context.Background()

	sourceContainer, sourceConnString := setupPostgresCDCContainerWithTimeout(t, ctx, "8s")
	defer func() { _ = sourceContainer.Terminate(ctx) }()
	setupCDCSource(t, ctx, sourceConnString)

	destURI := "slowduckdb://" + t.TempDir() + "/test.duckdb"
	cdcSourceURI := "postgres+cdc://" + sourceConnString[len("postgres://"):] + "&publication=test_pub&mode=batch"

	assertBatchRunsAdvanceSlot(t, ctx, sourceConnString, func() *config.IngestConfig {
		return &config.IngestConfig{
			SourceURI:           cdcSourceURI,
			DestURI:             destURI,
			IncrementalStrategy: "merge",
		}
	})
}
