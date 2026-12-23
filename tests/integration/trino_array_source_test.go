//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

type trinoArrayCase struct {
	name       string
	elemType   string
	a, b       string // Trino expressions
	wantA      string // DuckDB expressions
	wantB      string
	memoryOnly bool // type not supported by the Iceberg connector
}

var trinoArrayCases = []trinoArrayCase{
	{name: "c_boolean", elemType: "BOOLEAN", a: "true", b: "false", wantA: "true", wantB: "false"},
	{name: "c_tinyint", elemType: "TINYINT", a: "0", b: "-128", wantA: "0", wantB: "-128", memoryOnly: true},
	{name: "c_smallint", elemType: "SMALLINT", a: "0", b: "-32768", wantA: "0", wantB: "-32768", memoryOnly: true},
	{name: "c_integer", elemType: "INTEGER", a: "0", b: "-3", wantA: "0", wantB: "-3"},
	{name: "c_bigint", elemType: "BIGINT", a: "9223372036854775807", b: "-9007199254740993", wantA: "9223372036854775807", wantB: "-9007199254740993"},
	{name: "c_real", elemType: "REAL", a: "REAL '1.5'", b: "REAL '0.1'", wantA: "1.5::DOUBLE", wantB: "0.1::DOUBLE"},
	{name: "c_double", elemType: "DOUBLE", a: "0e0", b: "1e100", wantA: "0::DOUBLE", wantB: "1e100"},
	{name: "c_special", elemType: "DOUBLE", a: "nan()", b: "-infinity()", wantA: "'nan'::DOUBLE", wantB: "'-inf'::DOUBLE"},
	{name: "c_decimal", elemType: "DECIMAL(38,18)", a: "DECIMAL '12345678901234567890.123456789012345678'", b: "DECIMAL '-0.000000000000000001'", wantA: "'12345678901234567890.123456789012345678'::DECIMAL(38,18)", wantB: "'-0.000000000000000001'::DECIMAL(38,18)"},
	{name: "c_varchar", elemType: "VARCHAR", a: "''", b: "'null'", wantA: "''", wantB: "'null'"},
	{name: "c_char", elemType: "CHAR(3)", a: "'a'", b: "'bcd'", wantA: "'a  '", wantB: "'bcd'", memoryOnly: true},
	{name: "c_varbinary", elemType: "VARBINARY", a: "X'00FF10'", b: "X''", wantA: `'\x00\xFF\x10'::BLOB`, wantB: "''::BLOB"},
	{name: "c_date", elemType: "DATE", a: "DATE '2026-03-08'", b: "DATE '1969-12-31'", wantA: "DATE '2026-03-08'", wantB: "DATE '1969-12-31'"},
	{name: "c_time", elemType: "TIME(6)", a: "TIME '12:34:56.123456'", b: "TIME '00:00:00'", wantA: "TIME '12:34:56.123456'", wantB: "TIME '00:00:00'"},
	{name: "c_timetz", elemType: "TIME(6) WITH TIME ZONE", a: "TIME '12:34:56.123456+02:00'", b: "TIME '01:00:00-05:30'", wantA: "TIME '12:34:56.123456'", wantB: "TIME '01:00:00'", memoryOnly: true},
	{name: "c_timestamp", elemType: "TIMESTAMP(6)", a: "TIMESTAMP '2026-03-08 02:30:00.123456'", b: "TIMESTAMP '1969-12-31 23:59:59.999999'", wantA: "TIMESTAMP '2026-03-08 02:30:00.123456'", wantB: "TIMESTAMP '1969-12-31 23:59:59.999999'"},
	{name: "c_timestamp12", elemType: "TIMESTAMP(12)", a: "TIMESTAMP '2026-03-08 02:30:00.123456789012'", b: "TIMESTAMP '1970-01-01 00:00:00'", wantA: "TIMESTAMP '2026-03-08 02:30:00.123456'", wantB: "TIMESTAMP '1970-01-01 00:00:00'", memoryOnly: true},
	{name: "c_timestamptz", elemType: "TIMESTAMP(6) WITH TIME ZONE", a: "TIMESTAMP '2026-07-01 12:00:00.123456 America/New_York'", b: "TIMESTAMP '2026-01-01 00:00:00 +05:30'", wantA: "TIMESTAMPTZ '2026-07-01 16:00:00.123456+00'", wantB: "TIMESTAMPTZ '2025-12-31 18:30:00+00'"},
	{name: "c_uuid", elemType: "UUID", a: "UUID '12151fd2-7586-11e9-8f9e-2a86e4085a59'", b: "UUID '00000000-0000-0000-0000-000000000000'", wantA: "'12151fd2-7586-11e9-8f9e-2a86e4085a59'", wantB: "'00000000-0000-0000-0000-000000000000'"},
	{name: "c_ipaddress", elemType: "IPADDRESS", a: "IPADDRESS '10.0.0.1'", b: "IPADDRESS '2001:db8::1'", wantA: "'10.0.0.1'", wantB: "'2001:db8::1'", memoryOnly: true},
	{name: "c_map", elemType: "MAP(VARCHAR, INTEGER)", a: "MAP(ARRAY['a', 'b'], ARRAY[1, NULL])", b: "MAP()", wantA: `'{"a":1,"b":null}'`, wantB: "'{}'"},
	{name: "c_row", elemType: "ROW(x INTEGER, y VARCHAR)", a: "ROW(1, NULL)", b: "ROW(NULL, 'b c')", wantA: "'[1,null]'", wantB: `'[null,"b c"]'`},
}

// arrayRows places NULL first, in the middle, last and alone, then covers an
// array without NULLs, an empty array and a NULL array.
func arrayRows(a, b string) []string {
	return []string{
		fmt.Sprintf("ARRAY[NULL, %s, %s]", a, b),
		fmt.Sprintf("ARRAY[%s, NULL, %s]", a, b),
		fmt.Sprintf("ARRAY[%s, %s, NULL]", a, b),
		"ARRAY[NULL]",
		fmt.Sprintf("ARRAY[%s, %s]", a, b),
		"ARRAY[]",
		"NULL",
	}
}

func TestTrinoSourceArrayNulls(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	trinoAddr := startTrinoForArrayTest(t, ctx)

	for _, catalog := range []string{"memory", "iceberg"} {
		t.Run(catalog, func(t *testing.T) {
			srcURI := fmt.Sprintf("trino://test@%s/%s/arrays", trinoAddr, catalog)
			src, err := sql.Open("trino", fmt.Sprintf("http://test@%s?catalog=%s&schema=arrays", trinoAddr, catalog))
			require.NoError(t, err)
			defer func() { _ = src.Close() }()
			execTrino := func(statement string) {
				t.Helper()
				_, err := src.ExecContext(ctx, statement)
				require.NoError(t, err, statement)
			}

			var cases []trinoArrayCase
			for _, c := range trinoArrayCases {
				if catalog == "memory" || !c.memoryOnly {
					cases = append(cases, c)
				}
			}
			columns := []string{"id INTEGER", "nested ARRAY(ARRAY(INTEGER))", "r ROW(x INTEGER, y VARCHAR)", "m MAP(VARCHAR, INTEGER)"}
			rowCount := len(arrayRows("", ""))
			values := make([][]string, rowCount)
			for i := range values {
				values[i] = []string{fmt.Sprint(i + 1), "ARRAY[ARRAY[1, NULL, 3], NULL, ARRAY[]]", "ROW(NULL, 'b c')", "MAP(ARRAY['a', 'b'], ARRAY[1, NULL])"}
			}
			for _, c := range cases {
				columns = append(columns, fmt.Sprintf("%s ARRAY(%s)", c.name, c.elemType))
				for i, expr := range arrayRows(c.a, c.b) {
					values[i] = append(values[i], fmt.Sprintf("CAST(%s AS ARRAY(%s))", expr, c.elemType))
				}
			}
			execTrino("CREATE SCHEMA " + catalog + ".arrays")
			execTrino("CREATE TABLE src (" + strings.Join(columns, ", ") + ")")
			for _, row := range values {
				execTrino("INSERT INTO src VALUES (" + strings.Join(row, ", ") + ")")
			}

			for mode, sourceTable := range map[string]string{"table": "arrays.src", "query": "query:SELECT * FROM src"} {
				t.Run(mode, func(t *testing.T) {
					destPath := filepath.Join(t.TempDir(), "dest.duckdb")
					require.NoError(t, pipeline.New(&config.IngestConfig{
						SourceURI: srcURI, SourceTable: sourceTable,
						DestURI: "duckdb:///" + destPath, DestTable: "main.dest",
						IncrementalStrategy: "replace",
					}).Run(ctx))

					dest := openDuckDBForTest(t, destPath)
					defer func() { _ = dest.Close() }()
					for _, c := range cases {
						for i, want := range arrayRows(c.wantA, c.wantB) {
							var match bool
							var got sql.NullString
							// Comparing as text tells NULL elements and zero values apart.
							query := fmt.Sprintf("SELECT %[1]s::VARCHAR IS NOT DISTINCT FROM (%[2]s)::VARCHAR, %[1]s::VARCHAR FROM main.dest WHERE id = %[3]d", c.name, want, i+1)
							require.NoError(t, dest.QueryRow(query).Scan(&match, &got), query)
							require.True(t, match, "%s row %d: got %q, want %s", c.name, i+1, got.String, want)
						}
					}

					var nested, r, m string
					require.NoError(t, dest.QueryRow("SELECT nested::VARCHAR, r, m FROM main.dest WHERE id = 1").Scan(&nested, &r, &m))
					wantNested := "[[1, NULL, 3], NULL, []]"
					if mode == "query" {
						wantNested = `[["1",null,"3"],null,[]]`
					}
					require.Equal(t, wantNested, nested)
					require.Equal(t, `[null,"b c"]`, r)
					require.JSONEq(t, `{"a":1,"b":null}`, m)
				})
			}
		})
	}
}

func startTrinoForArrayTest(t *testing.T, ctx context.Context) string {
	t.Helper()
	trinoContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			ExposedPorts: []string{"8080/tcp"},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.Memory = 2560 << 20
			},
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
	require.NoError(t, err)
	t.Cleanup(func() { _ = trinoContainer.Terminate(context.Background()) })
	host, err := trinoContainer.Host(ctx)
	require.NoError(t, err)
	port, err := trinoContainer.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	return fmt.Sprintf("%s:%s", host, port.Port())
}
