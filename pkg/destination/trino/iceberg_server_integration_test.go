//go:build integration

package trino

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// TrinoJavaOptions limits the heap. Trino otherwise takes up to 80% of the machine's memory, which it
// shares with the databases of the other tests.
const TrinoJavaOptions = "-Xmx2g"

var sharedIceberg struct {
	once      sync.Once
	container testcontainers.Container
	address   string
	err       error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedIceberg.container != nil {
		_ = sharedIceberg.container.Terminate(context.Background())
	}
	os.Exit(code)
}

// SharedIcebergAddress returns the host and port of a Trino server in UTC with an Iceberg catalog named
// iceberg. All tests of the package use the same server, because starting one takes longer than most
// tests. The test's schema and the staging schema are dropped when the test ends.
func SharedIcebergAddress(t *testing.T, schemaName string) string {
	t.Helper()
	sharedIceberg.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sharedIceberg.container, sharedIceberg.address, sharedIceberg.err = runIcebergServer(ctx, "UTC")
	})
	require.NoError(t, sharedIceberg.err)
	t.Cleanup(func() {
		db, err := sql.Open("trino", "http://test@"+sharedIceberg.address)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		for _, name := range []string{schemaName, "_bruin_staging"} {
			_, err := db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS iceberg."+quoteIdentifier(name)+" CASCADE")
			require.NoError(t, err)
		}
	})
	return sharedIceberg.address
}

// StartIcebergServer starts a server like the shared one, but in the given time zone.
func StartIcebergServer(t *testing.T, ctx context.Context, zone string) string {
	t.Helper()
	server, address, err := runIcebergServer(ctx, zone)
	testcontainers.CleanupContainer(t, server)
	require.NoError(t, err)
	return address
}

func runIcebergServer(ctx context.Context, zone string) (testcontainers.Container, string, error) {
	server, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			Env:          map[string]string{"TZ": zone, "JAVA_TOOL_OPTIONS": TrinoJavaOptions},
			ExposedPorts: []string{"8080/tcp"},
			// The catalog is kept in files. Trino's requests to a catalog server in another container
			// occasionally fail because the HTTP connection was closed.
			Files: []testcontainers.ContainerFile{{
				Reader: strings.NewReader(`connector.name=iceberg
iceberg.catalog.type=TESTING_FILE_METASTORE
hive.metastore.catalog.dir=local:///warehouse
fs.local.enabled=true
local.location=/tmp
`),
				ContainerFilePath: "/etc/trino/catalog/iceberg.properties",
				FileMode:          0o644,
			}},
			WaitingFor: wait.ForLog("======== SERVER STARTED ========").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if err != nil {
		return server, "", err
	}
	address, err := server.PortEndpoint(ctx, "8080/tcp", "")
	return server, address, err
}
