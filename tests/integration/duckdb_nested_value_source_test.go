//go:build integration

package integration

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDuckDBSourceNestedValues(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	const (
		dec38   = "1234567890123456789012345678.0123456789"
		minHuge = "-170141183460469231731687303715884105728"
		maxHuge = "170141183460469231731687303715884105727"
	)
	huge := fmt.Sprintf("['%s'::HUGEINT, NULL, '%s'::HUGEINT]", minHuge, maxHuge)
	hugeText := fmt.Sprintf("[%s,null,%s]", minHuge, maxHuge)

	tests := []struct {
		name  string
		query bool
		cols  []duckDBArrayColumn
	}{
		{"decimals/table", false, []duckDBArrayColumn{
			{"struct", "{'a': 1.5::DECIMAL(9,3), 'b': NULL::DECIMAL(9,3), 'c': [" + dec38 + "::DECIMAL(38,10), NULL]}", "VARCHAR", `'{"a":1.5,"b":null,"c":[` + dec38 + `,null]}'`},
			{"map", "MAP {-1.5::DECIMAL(9,3): " + dec38 + "::DECIMAL(38,10)}", "VARCHAR", `'{"-1.500":` + dec38 + `}'`},
			{"struct_list", "[{'a': 1.5::DECIMAL(9,3)}, NULL, {'a': NULL}]", "VARCHAR[]", `['{"a":1.5}', NULL, '{"a":null}']`},
			{"fraction_struct_list", "[{'a': '-0.5'::DECIMAL(18,18)}]", "VARCHAR[]", `['{"a":-0.500000000000000000}']`},
			{"deep_list", "[[[1.5::DECIMAL(9,3), NULL], NULL, []], NULL]", "VARCHAR[][]", `[['[1.500,null]', NULL, '[]'], NULL]`},
			{"fixed_list", "[[1.5, NULL], NULL]::DECIMAL(9,3)[2][]", "VARCHAR[]", `['[1.500,null]', NULL]`},
			{"list_fixed", "[[1.5, NULL], []]::DECIMAL(9,3)[][2]", "VARCHAR", `'[[1.500,null],[]]'`},
			{"huge_nested", "[" + huge + "]", "VARCHAR[][]", fmt.Sprintf("[['%s', NULL, '%s']]", minHuge, maxHuge)},
			{"huge_fixed", huge + "::HUGEINT[3]", "VARCHAR", "'" + hugeText + "'"},
		}},
		{"decimals/query", true, []duckDBArrayColumn{
			{"struct", "{'a': 1.5::DECIMAL(9,3), 'b': NULL::DECIMAL(9,3), 'c': [" + dec38 + "::DECIMAL(38,10), NULL]}", "VARCHAR", `'{"a":1.500,"b":null,"c":[` + dec38 + `,null]}'`},
			{"map", "MAP {-1.5::DECIMAL(9,3): " + dec38 + "::DECIMAL(38,10)}", "VARCHAR", `'{"-1.500":` + dec38 + `}'`},
			{"fraction", "['-0.5'::DECIMAL(18,18)]", "VARCHAR", `'[-0.500000000000000000]'`},
			{"deep_list", "[[[1.5::DECIMAL(9,3), NULL], NULL, []], NULL]", "VARCHAR", `'[[[1.500,null],null,[]],null]'`},
			{"huge", huge, "VARCHAR", "'" + hugeText + "'"},
			{"plain", dec38 + "::DECIMAL(38,10)", "DECIMAL(38,10)", dec38},
		}},
		{"timestamps/table", false, []duckDBArrayColumn{
			{"ns", "['2024-01-01 01:02:03.123456789', NULL]::TIMESTAMP_NS[2]", "VARCHAR", `'["2024-01-01T01:02:03.123456789Z",null]'`},
			{"tz", "['2024-01-01 01:02:03+02']::TIMESTAMPTZ[1]", "VARCHAR", `'["2023-12-31T23:02:03Z"]'`},
			{"fixed_list", "[['2024-01-01'], NULL]::TIMESTAMP[1][]", "VARCHAR[]", `['["2024-01-01T00:00:00Z"]', NULL]`},
		}},
		{"names/table", false, []duckDBArrayColumn{
			{"enum_value", "'x'::ENUM('decimal(9,3)', 'x')", "VARCHAR", "'x'"},
			{"enum_list", "['x', NULL]::ENUM('decimal(9,3)', 'x')[]", "VARCHAR[]", "['x', NULL]"},
			{"field_name", "{'a decimal(9,3)': 1, 'timestamp': 2}", "VARCHAR", `'{"a decimal(9,3)":1,"timestamp":2}'`},
			{"union_decimal", "1.5::DECIMAL(9,3)::UNION(num DECIMAL(9,3), str VARCHAR)", "VARCHAR", "'1.500'"},
			{"union_text", "'x'::UNION(num DECIMAL(9,3), str VARCHAR)", "VARCHAR", "'x'"},
		}},
		{"rejected by JSON/table", false, []duckDBArrayColumn{
			{"struct_list", "[{'a': 'NaN', 'b': 'NaN'}, {'a': '-infinity', 'b': NULL}, {'a': 'infinity', 'b': NULL}]::STRUCT(a DOUBLE, b VARCHAR)[]", "VARCHAR[]", `['{"a":"NaN","b":"NaN"}', '{"a":"-Inf","b":null}', '{"a":"+Inf","b":null}']`},
			{"deep_list", "[[['NaN'::DOUBLE, 1.5]]]", "VARCHAR[][]", `[['["NaN",1.5]']]`},
			{"fixed_struct", "[{'a': '-0.5'}]::STRUCT(a DECIMAL(18,18))[1]", "VARCHAR", `'[{"a":-0.500000000000000000}]'`},
			{"fixed_map", "[MAP {'k': 0.5}]::MAP(VARCHAR, DECIMAL(18,18))[1]", "VARCHAR", `'[{"k":0.500000000000000000}]'`},
			{"struct", "{'a': '-0.5'::DECIMAL(18,18), 'b': 'NaN'::DOUBLE, 'c': 'NaN .5'}", "VARCHAR", `'{"a":-0.500000000000000000,"b":"NaN","c":"NaN .5"}'`},
			{"map", "MAP {'k': '-infinity'::DOUBLE}", "VARCHAR", `'{"k":"-Inf"}'`},
			{"text", "'-.5 NaN Infinity'", "VARCHAR", "'-.5 NaN Infinity'"},
			{"duration", "INTERVAL '-0.5 seconds'", "INTERVAL", "'-00:00:00.5'"},
		}},
		{"rejected by JSON/query", true, []duckDBArrayColumn{
			{"floats", "{'a': 'NaN'::DOUBLE, 'b': 'infinity'::DOUBLE, 'c': '-infinity'::FLOAT, 'd': 1.5::DOUBLE}", "VARCHAR", `'{"a":"NaN","b":"+Inf","c":"-Inf","d":1.5}'`},
			{"map", "MAP {'a': 'NaN'::DOUBLE, 'b': NULL}", "VARCHAR", `'{"a":"NaN","b":null}'`},
			{"dates", "{'a': DATE '10000-01-01', 'b': DATE '0044-03-15 (BC)', 'c': DATE '2024-01-01'}", "VARCHAR", `'{"a":"10000-01-01T00:00:00Z","b":"-0043-03-15T00:00:00Z","c":"2024-01-01T00:00:00Z"}'`},
			{"nested", "[{'a': {'b': ['NaN'::DOUBLE, NULL]}}, NULL]", "VARCHAR", `'[{"a":{"b":["NaN",null]}},null]'`},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			destPath := filepath.Join(t.TempDir(), "dest.duckdb")
			loadDuckDBArrays(t, tt.cols, tt.query, "duckdb:///"+destPath)
			dest := openDuckDBForTest(t, destPath)
			defer func() { _ = dest.Close() }()
			checkDuckDBArrays(t, dest, "main.dest", tt.cols)
		})
	}
}

func TestDuckDBSourceNestedValuesToOtherDestinations(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	columns := []duckDBArrayColumn{
		{"decimals", "[1.5, NULL]::DECIMAL(9,3)[2]", "VARCHAR", "'[1.500,null]'"},
		{"timestamps", "['2024-01-01']::TIMESTAMP[1]", "VARCHAR", `'["2024-01-01T00:00:00Z"]'`},
		{"decimal_struct", "{'a': 1234567890123456789012345678.0123456789::DECIMAL(38,10)}", "VARCHAR", `'{"a":1234567890123456789012345678.0123456789}'`},
		{"list_fixed", "[['NaN', NULL]]::DOUBLE[][1]", "VARCHAR", `'[["NaN",null]]'`},
	}
	want := map[string]string{
		"decimals": "[1.500,null]", "timestamps": `["2024-01-01T00:00:00Z"]`,
		"decimal_struct": `{"a":1234567890123456789012345678.0123456789}`, "list_fixed": `[["NaN",null]]`,
	}

	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		uri := sharedPostgresURI(t, "dest")
		loadDuckDBArraysTo(t, columns, false, uri, "public.duckdb_nested_values")
		conn, err := pgx.Connect(t.Context(), uri)
		require.NoError(t, err)
		defer func() { _ = conn.Close(t.Context()) }()
		for _, c := range columns {
			var got string
			require.NoError(t, conn.QueryRow(t.Context(), "SELECT "+c.name+"::text FROM public.duckdb_nested_values").Scan(&got), c.name)
			assert.Equal(t, want[c.name], got, c.name)
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "dest.db")
		loadDuckDBArrays(t, columns, false, "sqlite:///"+path)
		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		for _, c := range columns {
			var got string
			require.NoError(t, db.QueryRow("SELECT "+c.name+" FROM dest").Scan(&got), c.name)
			assert.Equal(t, want[c.name], got, c.name)
		}
	})

	t.Run("jsonl", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "dest.jsonl")
		loadDuckDBArrays(t, columns, false, "jsonl://"+path)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var row map[string]any
		require.NoError(t, json.Unmarshal(data, &row))
		for _, c := range columns {
			assert.Equal(t, want[c.name], row[c.name], c.name)
		}
	})

	t.Run("parquet", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "dest.parquet")
		loadDuckDBArrays(t, columns, false, "parquet://"+path)
		db := openDuckDBForTest(t, filepath.Join(t.TempDir(), "read.duckdb"))
		defer func() { _ = db.Close() }()
		checkDuckDBArrays(t, db, fmt.Sprintf("read_parquet('%s')", path), columns)
	})
}
