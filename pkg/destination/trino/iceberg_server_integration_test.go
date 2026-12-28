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

	"github.com/bruin-data/ingestr/internal/testutil/trinotest"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

var sharedTrino struct {
	once      sync.Once
	container testcontainers.Container
	network   *testcontainers.DockerNetwork
	address   string
	err       error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if sharedTrino.container != nil {
		_ = sharedTrino.container.Terminate(context.Background(), testcontainers.StopTimeout(0))
	}
	if sharedTrino.network != nil {
		_ = sharedTrino.network.Remove(context.Background())
	}
	os.Exit(code)
}

// SharedTrino returns the non-UTC server's address and Docker network.
func SharedTrino(t *testing.T) (string, string) {
	t.Helper()
	sharedTrino.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		sharedTrino.network, sharedTrino.err = network.New(ctx)
		if sharedTrino.err != nil {
			return
		}
		sharedTrino.container, sharedTrino.address, sharedTrino.err = runTrinoServer(ctx, sharedTrino.network.Name)
	})
	require.NoError(t, sharedTrino.err)
	return sharedTrino.address, sharedTrino.network.Name
}

// Each test owns its schema. Only tests with a dedicated catalog own the staging schema too.
func SharedIcebergAddress(t *testing.T, catalog, schemaName string) string {
	t.Helper()
	address, _ := SharedTrino(t)
	t.Cleanup(func() {
		db, err := sql.Open("trino", "http://test@"+address)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		names := []string{schemaName}
		if catalog != "iceberg" {
			names = append(names, "_bruin_staging")
		}
		for _, name := range names {
			_, err := db.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+quoteIdentifier(catalog)+"."+quoteIdentifier(name)+" CASCADE")
			require.NoError(t, err)
		}
	})
	return address
}

func runTrinoServer(ctx context.Context, networkName string) (testcontainers.Container, string, error) {
	// Separate warehouses keep concurrent CDC runs from seeing each other's journals and leases.
	files := []testcontainers.ContainerFile{{
		Reader:            strings.NewReader(trinotest.Config + "catalog.management=dynamic\n"),
		ContainerFilePath: "/etc/trino/config.properties",
		FileMode:          0o644,
	}}
	for _, catalog := range []string{"iceberg", "cdc", "pgcdc", "atomicbatch", "restart"} {
		files = append(files, testcontainers.ContainerFile{
			Reader: strings.NewReader(`connector.name=iceberg
iceberg.catalog.type=TESTING_FILE_METASTORE
iceberg.max-partitions-per-writer=8
iceberg.extended-statistics.collect-on-write=false
iceberg.compression-codec=NONE
hive.metastore.catalog.dir=local:///` + catalog + `
fs.local.enabled=true
local.location=/tmp/warehouse
`),
			ContainerFilePath: "/etc/trino/catalog/" + catalog + ".properties",
			FileMode:          0o644,
		})
	}
	server, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			Cmd:          trinotest.Command("iceberg", "postgresql"),
			Env:          map[string]string{"TZ": "America/New_York", "JAVA_TOOL_OPTIONS": trinotest.JavaOptions},
			ExposedPorts: []string{"8080/tcp"},
			Networks:     []string{networkName},
			Files:        files,
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Tmpfs = map[string]string{"/tmp/warehouse": "size=512m"}
			},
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
