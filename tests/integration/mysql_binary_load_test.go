//go:build integration

package integration

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/mysql"
)

// MySQL decodes the input of LOAD DATA in the database's character set, so
// bytes that are not valid utf8mb4 used to fail the whole load. The shared
// container has local_infile off and loads with INSERT, so this starts its own.
func TestMySQLDestinationLoadsBinaryColumns(t *testing.T) {
	t.Parallel()
	container, err := mysql.Run(t.Context(), "mysql:8.0",
		mysql.WithDatabase(mysqlDB),
		mysql.WithUsername(mysqlUser),
		mysql.WithPassword(mysqlPassword),
		testcontainers.WithCmdArgs("--local-infile=1"),
	)
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)
	host, err := container.Host(t.Context())
	require.NoError(t, err)
	port, err := container.MappedPort(t.Context(), "3306")
	require.NoError(t, err)
	uri := fmt.Sprintf("mysql://%s:%s@%s:%s/%s", mysqlUser, mysqlPassword, host, port.Port(), mysqlDB)
	db, err := sql.Open("mysql", mysqlDSN(uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	allBytes := make([]byte, 256)
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	want := [][]byte{allBytes, {0xe2, '\t'}, {0xf0, '\\', 'x'}, {0xc3, '\n'}, {}, nil}

	path := filepath.Join(t.TempDir(), "source.db")
	source, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	_, err = source.ExecContext(t.Context(), "CREATE TABLE files (id INTEGER PRIMARY KEY, body BLOB)")
	require.NoError(t, err)
	for i, body := range want {
		_, err = source.ExecContext(t.Context(), "INSERT INTO files VALUES (?, ?)", i, body)
		require.NoError(t, err)
	}

	cfg := config.DefaultConfig()
	cfg.SourceURI = "sqlite:///" + path
	cfg.SourceTable = "files"
	cfg.DestURI = uri
	cfg.DestTable = "files"
	cfg.IncrementalStrategy = config.StrategyMerge
	cfg.PrimaryKeys = []string{"id"}
	cfg.Yes = true
	require.NoError(t, cfg.Validate())
	require.NoError(t, pipeline.New(cfg).Run(t.Context()))
	require.NoError(t, pipeline.New(cfg).Run(t.Context()))

	rows, err := db.QueryContext(t.Context(), "SELECT body FROM files ORDER BY id")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got [][]byte
	for rows.Next() {
		var body []byte
		require.NoError(t, rows.Scan(&body))
		got = append(got, body)
	}
	require.NoError(t, rows.Err())
	require.Equal(t, want, got)
}
