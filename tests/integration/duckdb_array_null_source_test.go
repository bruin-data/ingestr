//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type duckDBArrayColumn struct {
	name     string
	source   string
	destType string
	want     string
}

// loadDuckDBArrays loads one row holding the columns' source expressions from
// DuckDB into destURI.
func loadDuckDBArrays(t *testing.T, columns []duckDBArrayColumn, query bool, destURI string) {
	t.Helper()
	loadDuckDBArraysTo(t, columns, query, destURI, "main.dest")
}

func loadDuckDBArraysTo(t *testing.T, columns []duckDBArrayColumn, query bool, destURI, destTable string) {
	t.Helper()
	srcPath := filepath.Join(t.TempDir(), "src.duckdb")
	exprs := make([]string, len(columns))
	for i, c := range columns {
		exprs[i] = c.source + " AS " + c.name
	}
	src := openDuckDBForTest(t, srcPath)
	execDuckDB(t, src, "CREATE TABLE src AS SELECT "+strings.Join(exprs, ", "))
	require.NoError(t, src.Close())

	table := "main.src"
	if query {
		table = "query:SELECT * FROM main.src"
	}
	require.NoError(t, pipeline.New(&config.IngestConfig{
		SourceURI:           "duckdb:///" + srcPath,
		SourceTable:         table,
		DestURI:             destURI,
		DestTable:           destTable,
		IncrementalStrategy: "replace",
	}).Run(context.Background()))
}

// checkDuckDBArrays compares each column of from with its want expression inside
// DuckDB, where NULL elements differ from zero values.
func checkDuckDBArrays(t *testing.T, db *sql.DB, from string, columns []duckDBArrayColumn) {
	t.Helper()
	for _, c := range columns {
		var destType string
		var text sql.NullString
		var equal bool
		require.NoError(t, db.QueryRow(fmt.Sprintf(
			"SELECT typeof(%[1]s), %[1]s::VARCHAR, %[1]s IS NOT DISTINCT FROM (%[2]s)::%[3]s FROM %[4]s", c.name, c.want, c.destType, from,
		)).Scan(&destType, &text, &equal), c.name)
		assert.Equal(t, c.destType, destType, c.name)
		assert.True(t, equal, "%s: want %s, got %q (null: %t)", c.name, c.want, text.String, !text.Valid)
	}
}

// nestedElementText is how an element of an inner array loads: JSON strings
// lose their quotes, other JSON values keep their text.
func nestedElementText(jsonValue string) string {
	var s string
	if json.Unmarshal([]byte(jsonValue), &s) == nil {
		jsonValue = s
	}
	return strings.ReplaceAll(jsonValue, "'", "''")
}

func TestDuckDBSourceArrayNulls(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	tests := []struct {
		elem, destElem string
		a, b           string
		// jsonA and jsonB are the values inside JSON text.
		jsonA, jsonB string
	}{
		{"BOOLEAN", "BOOLEAN", "true", "false", "true", "false"},
		{"TINYINT", "SMALLINT", "-128", "0", "-128", "0"},
		{"SMALLINT", "SMALLINT", "-32768", "0", "-32768", "0"},
		{"INTEGER", "INTEGER", "-2147483648", "0", "-2147483648", "0"},
		{"BIGINT", "BIGINT", "-9223372036854775808", "0", "-9223372036854775808", "0"},
		{"UTINYINT", "SMALLINT", "255", "0", "255", "0"},
		{"USMALLINT", "INTEGER", "65535", "0", "65535", "0"},
		{"UINTEGER", "BIGINT", "4294967295", "0", "4294967295", "0"},
		{"UBIGINT", "DECIMAL(20,0)", "18446744073709551615", "0", "18446744073709551615", "0"},
		{"HUGEINT", "DECIMAL(38,0)", "-99999999999999999999999999999999999999", "0", "-99999999999999999999999999999999999999", "0"},
		{"FLOAT", "FLOAT", "-0.1", "0", "-0.1", "0"},
		{"DOUBLE", "DOUBLE", "1e300", "0.1", "1e+300", "0.1"},
		{"DECIMAL(4,1)", "DECIMAL(4,1)", "-999.9", "0", "-999.9", "0.0"},
		{"DECIMAL(9,3)", "DECIMAL(9,3)", "123456.789", "0", "123456.789", "0.000"},
		{"DECIMAL(18,6)", "DECIMAL(18,6)", "123456789012.345678", "0", "123456789012.345678", "0.000000"},
		{"DECIMAL(38,10)", "DECIMAL(38,10)", "1234567890123456789012345678.0123456789", "0", "1234567890123456789012345678.0123456789", "0.0000000000"},
		{"VARCHAR", "VARCHAR", `'a"b, <c>'`, "''", `"a\"b, <c>"`, `""`},
		{"BLOB", "BLOB", `'\x00\xFFab'`, "''", `"AP9hYg=="`, `""`},
		{"DATE", "DATE", "'1969-12-31'", "'1970-01-01'", `"1969-12-31T00:00:00Z"`, `"1970-01-01T00:00:00Z"`},
		{"TIME", "TIME", "'23:59:59.123456'", "'00:00:00'", `"1970-01-01T23:59:59.123456Z"`, `"1970-01-01T00:00:00Z"`},
		{"TIMESTAMP", "TIMESTAMP", "'1969-12-31 23:59:59.123456'", "'1970-01-01 00:00:00'", `"1969-12-31T23:59:59.123456Z"`, `"1970-01-01T00:00:00Z"`},
		{"TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITH TIME ZONE", "'1969-12-31 23:59:59.123456+02'", "'1970-01-01 00:00:00+00'", `"1969-12-31T21:59:59.123456Z"`, `"1970-01-01T00:00:00Z"`},
		{"UUID", "UUID", "'6b8bd1c8-1c5f-4b0f-8a0e-0123456789ab'", "'00000000-0000-0000-0000-000000000000'", `"6b8bd1c8-1c5f-4b0f-8a0e-0123456789ab"`, `"00000000-0000-0000-0000-000000000000"`},
		{"JSON", "JSON", `'{"a": [1, null]}'`, "'null'", `"{\"a\": [1, null]}"`, `"null"`},
		{"ENUM('x', 'y')", "VARCHAR", "'y'", "'x'", `"y"`, `"x"`},
	}
	for _, tt := range tests {
		a, b := "("+tt.a+")::"+tt.elem, "("+tt.b+")::"+tt.elem
		list := func(elems ...string) string { return "[" + strings.Join(elems, ", ") + "]::" + tt.elem + "[]" }
		jsonText := func(elems ...string) string { return "'[" + strings.Join(elems, ",") + "]'" }
		shapes := []struct {
			name         string
			source, text string
		}{
			{"first_null", list("NULL", a, b), jsonText("null", tt.jsonA, tt.jsonB)},
			{"middle_null", list(a, "NULL", b), jsonText(tt.jsonA, "null", tt.jsonB)},
			{"last_null", list(a, b, "NULL"), jsonText(tt.jsonA, tt.jsonB, "null")},
			{"only_null", list("NULL"), jsonText("null")},
			{"no_null", list(a, b), jsonText(tt.jsonA, tt.jsonB)},
			{"empty_list", list(), jsonText()},
			{"null_list", "NULL::" + tt.elem + "[]", "NULL"},
		}

		t.Run(tt.elem, func(t *testing.T) {
			t.Run("table", func(t *testing.T) {
				t.Parallel()
				var columns []duckDBArrayColumn
				for _, s := range shapes {
					columns = append(columns, duckDBArrayColumn{s.name, s.source, tt.destElem + "[]", s.source})
				}
				columns = append(columns,
					duckDBArrayColumn{
						"nested_list", fmt.Sprintf("[[%s, NULL], NULL, [], [%s]]", a, b), "VARCHAR[][]",
						fmt.Sprintf("[['%s', NULL], NULL, [], ['%s']]", nestedElementText(tt.jsonA), nestedElementText(tt.jsonB)),
					},
					duckDBArrayColumn{"fixed_null", fmt.Sprintf("[%s, NULL, %s]::%s[3]", a, b, tt.elem), "VARCHAR", jsonText(tt.jsonA, "null", tt.jsonB)},
					duckDBArrayColumn{"fixed_full", fmt.Sprintf("[%s, %s]::%s[2]", a, b, tt.elem), "VARCHAR", jsonText(tt.jsonA, tt.jsonB)},
				)
				destPath := filepath.Join(t.TempDir(), "dest.duckdb")
				loadDuckDBArrays(t, columns, false, "duckdb:///"+destPath)
				dest := openDuckDBForTest(t, destPath)
				defer func() { _ = dest.Close() }()
				checkDuckDBArrays(t, dest, "main.dest", columns)
			})

			t.Run("query", func(t *testing.T) {
				t.Parallel()
				var columns []duckDBArrayColumn
				for _, s := range shapes {
					columns = append(columns, duckDBArrayColumn{s.name, s.source, "VARCHAR", s.text})
				}
				columns = append(columns,
					duckDBArrayColumn{
						"nested_list", fmt.Sprintf("[[%s, NULL], NULL, [], [%s]]", a, b), "VARCHAR",
						jsonText("["+tt.jsonA+",null]", "null", "[]", "["+tt.jsonB+"]"),
					},
					duckDBArrayColumn{"fixed_null", fmt.Sprintf("[%s, NULL, %s]::%s[3]", a, b, tt.elem), "VARCHAR", jsonText(tt.jsonA, "null", tt.jsonB)},
					duckDBArrayColumn{"map_null", fmt.Sprintf("MAP {'k': %s, 'z': NULL}", a), "VARCHAR", "'{\"k\":" + tt.jsonA + ",\"z\":null}'"},
					duckDBArrayColumn{"struct_list", fmt.Sprintf("{'a': [%s, NULL]}", a), "VARCHAR", "'{\"a\":[" + tt.jsonA + ",null]}'"},
					duckDBArrayColumn{"list_struct", fmt.Sprintf("[{'a': %s}, NULL, {'a': NULL}]", a), "VARCHAR", jsonText("{\"a\":"+tt.jsonA+"}", "null", "{\"a\":null}")},
				)
				destPath := filepath.Join(t.TempDir(), "dest.duckdb")
				loadDuckDBArrays(t, columns, true, "duckdb:///"+destPath)
				dest := openDuckDBForTest(t, destPath)
				defer func() { _ = dest.Close() }()
				checkDuckDBArrays(t, dest, "main.dest", columns)
			})
		})
	}
}

func TestDuckDBSourceArrayEdgeValuesAsText(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	columns := []duckDBArrayColumn{
		{"nan_key", "MAP(['NaN'::DOUBLE, 1.0::DOUBLE], [7, NULL])", "VARCHAR", `'{"1":null,"NaN":7}'`},
		{"floats", "['NaN'::DOUBLE, 'infinity'::DOUBLE, NULL]", "VARCHAR", `'["NaN","+Inf",null]'`},
		{"late_date", "[DATE '10000-01-01', NULL]", "VARCHAR", `'["10000-01-01T00:00:00Z",null]'`},
		{"infinite_timestamp", "['infinity'::TIMESTAMP]", "VARCHAR", `'["294247-01-10T04:00:54.775807Z"]'`},
	}
	destPath := filepath.Join(t.TempDir(), "dest.duckdb")
	loadDuckDBArrays(t, columns, true, "duckdb:///"+destPath)
	dest := openDuckDBForTest(t, destPath)
	defer func() { _ = dest.Close() }()
	checkDuckDBArrays(t, dest, "main.dest", columns)
}

func TestDuckDBSourceArrayNullsToFileDestinations(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	columns := []duckDBArrayColumn{
		{"ints", "[1, NULL, 3]", "INTEGER[]", "[1, NULL, 3]"},
		{"strings", "['a', NULL, '']", "VARCHAR[]", "['a', NULL, '']"},
		{"only_null", "[NULL]::INTEGER[]", "INTEGER[]", "[NULL]"},
		{"no_null", "[1, 0]", "INTEGER[]", "[1, 0]"},
		{"empty_list", "[]::INTEGER[]", "INTEGER[]", "[]"},
		{"null_list", "NULL::INTEGER[]", "INTEGER[]", "NULL"},
	}
	wantJSON := map[string]any{
		"ints": `[1,null,3]`, "strings": `["a",null,""]`, "only_null": `[null]`,
		"no_null": `[1,0]`, "empty_list": `[]`, "null_list": nil,
	}

	t.Run("sqlite", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "dest.db")
		loadDuckDBArrays(t, columns, false, "sqlite:///"+path)
		db, err := sql.Open("sqlite3", path)
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		for _, c := range columns {
			var got sql.NullString
			require.NoError(t, db.QueryRow("SELECT CAST("+c.name+" AS TEXT) FROM dest").Scan(&got))
			if wantJSON[c.name] == nil {
				assert.False(t, got.Valid, c.name)
				continue
			}
			assert.Equal(t, wantJSON[c.name], got.String, c.name)
		}
	})

	t.Run("jsonl", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "dest.jsonl")
		loadDuckDBArrays(t, columns, false, "jsonl://"+path)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var row map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &row))
		for _, c := range columns {
			want, ok := wantJSON[c.name].(string)
			if !ok {
				want = "null"
			}
			require.Contains(t, row, c.name)
			assert.JSONEq(t, want, string(row[c.name]), c.name)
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
