package trino

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func jsonValues(arr arrow.Array) []string {
	got := make([]string, arr.Len())
	for i := range got {
		got[i] = string(appendJSONValue(nil, arr, i))
	}
	return got
}

func TestInsertValues(t *testing.T) {
	t.Parallel()

	const id = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	tests := []struct {
		name     string
		dt       arrow.DataType
		json     string
		isUUID   bool
		wireType string
		decode   string
		want     []string
	}{
		{
			name: "bigint", dt: arrow.PrimitiveTypes.Int64, json: `[-9223372036854775808, 9223372036854775807, null]`,
			wireType: "BIGINT", decode: "%s", want: []string{"-9223372036854775808", "9223372036854775807", "null"},
		},
		{
			name: "boolean", dt: arrow.FixedWidthTypes.Boolean, json: `[true, false, null]`,
			wireType: "BOOLEAN", decode: "%s", want: []string{"true", "false", "null"},
		},
		{
			name: "decimal", dt: &arrow.Decimal128Type{Precision: 12, Scale: 2}, json: `["10.50", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS DECIMAL(12,2))", want: []string{`"10.50"`, "null"},
		},
		{
			name: "decimal beyond Trino precision", dt: &arrow.Decimal256Type{Precision: 50, Scale: 2}, json: `["10.50", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS DECIMAL(38,2))", want: []string{`"10.50"`, "null"},
		},
		{
			name: "binary", dt: arrow.BinaryTypes.Binary, json: `["AP8Q", "", null]`,
			wireType: "VARCHAR", decode: "from_base64(%s)", want: []string{`"AP8Q"`, `""`, "null"},
		},
		{
			name: "date", dt: arrow.FixedWidthTypes.Date32, json: `["2024-02-29", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS DATE)", want: []string{`"2024-02-29"`, "null"},
		},
		{
			name: "time", dt: arrow.FixedWidthTypes.Time64us, json: `["23:59:59.999999", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS TIME(6))", want: []string{`"23:59:59.999999"`, "null"},
		},
		{
			name: "timestamp", dt: &arrow.TimestampType{Unit: arrow.Microsecond}, json: `["1969-12-31 23:59:59.999999", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS TIMESTAMP(6))", want: []string{`"1969-12-31 23:59:59.999999"`, "null"},
		},
		{
			name: "timestamp with time zone", dt: arrow.FixedWidthTypes.Timestamp_us, json: `["2024-01-02 03:04:05.123456Z", null]`,
			wireType: "VARCHAR", decode: "CAST(%s AS TIMESTAMP(6) WITH TIME ZONE)", want: []string{`"2024-01-02 03:04:05.123456 UTC"`, "null"},
		},
		{
			name: "int array", dt: arrow.ListOf(arrow.PrimitiveTypes.Int32), json: `[[1, null], [], null]`,
			wireType: "ARRAY(BIGINT)", decode: "%s", want: []string{"[1,null]", "[]", "null"},
		},
		{
			name: "decimal array", dt: arrow.ListOf(&arrow.Decimal128Type{Precision: 10, Scale: 2}), json: `[["1.50", null], null]`,
			wireType: "ARRAY(VARCHAR)", decode: "transform(%s, e0 -> CAST(e0 AS DECIMAL(10,2)))", want: []string{`["1.50",null]`, "null"},
		},
		{
			name: "nested date array", dt: arrow.ListOf(arrow.ListOf(arrow.FixedWidthTypes.Date32)), json: `[[["2024-02-29"], null]]`,
			wireType: "ARRAY(ARRAY(VARCHAR))", decode: "transform(%s, e0 -> transform(e0, e1 -> CAST(e1 AS DATE)))", want: []string{`[["2024-02-29"],null]`},
		},
		{
			name: "string", dt: arrow.BinaryTypes.String, json: `["` + id + `", null]`,
			wireType: "VARCHAR", decode: "%s", want: []string{`"` + id + `"`, "null"},
		},
		{
			name: "uuid", dt: arrow.BinaryTypes.String, json: `["` + id + `", null]`, isUUID: true,
			wireType: "VARCHAR", decode: "CAST(%s AS UUID)", want: []string{`"` + id + `"`, "null"},
		},
		{
			name: "uuid array", dt: arrow.ListOf(arrow.BinaryTypes.String), json: `[["` + id + `", null], null]`, isUUID: true,
			wireType: "ARRAY(VARCHAR)", decode: "transform(%s, e0 -> CAST(e0 AS UUID))", want: []string{`["` + id + `",null]`, "null"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			arr, _, err := array.FromJSON(memory.DefaultAllocator, tt.dt, strings.NewReader(tt.json))
			require.NoError(t, err)
			defer arr.Release()

			wireType, decode := insertColumnType(tt.dt, jsonTypeVarchar, tt.isUUID)
			require.Equal(t, tt.wireType, wireType)
			require.Equal(t, tt.decode, decode)
			require.Equal(t, tt.want, jsonValues(arr))
		})
	}
}

func TestInsertValuesFloats(t *testing.T) {
	t.Parallel()

	want := []string{`"0.1"`, `"1e+21"`, `"-0"`, `"NaN"`, `"Infinity"`, `"-Infinity"`, "null"}

	b64 := array.NewFloat64Builder(memory.DefaultAllocator)
	defer b64.Release()
	b64.AppendValues([]float64{0.1, 1e21, math.Copysign(0, -1), math.NaN(), math.Inf(1), math.Inf(-1)}, nil)
	b64.AppendNull()
	arr64 := b64.NewArray()
	defer arr64.Release()

	b32 := array.NewFloat32Builder(memory.DefaultAllocator)
	defer b32.Release()
	b32.AppendValues([]float32{0.1, 1e21, float32(math.Copysign(0, -1)), float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1))}, nil)
	b32.AppendNull()
	arr32 := b32.NewArray()
	defer arr32.Release()

	for _, arr := range []arrow.Array{arr64, arr32} {
		wireType, decode := insertColumnType(arr.DataType(), jsonTypeVarchar, false)
		require.Equal(t, "VARCHAR", wireType)
		require.Equal(t, "CAST(%s AS DOUBLE)", decode)
		require.Equal(t, want, jsonValues(arr))
	}
}

func TestInsertValuesStrings(t *testing.T) {
	t.Parallel()

	var controls strings.Builder
	for c := range 0x20 {
		controls.WriteByte(byte(c))
	}
	for _, text := range []string{
		"", "plain", `it's "quoted" \ and \u0041`, "''", "é漢😀", "<a&b>\u2028", "\x7f", controls.String(), `'`, `\`, `"`, "a'",
	} {
		sql := string(appendJSONString(nil, text))
		require.NotContains(t, strings.ReplaceAll(sql, "''", ""), "'", "%q", text)
		var got string
		require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(sql, "''", "'")), &got), "%q", text)
		require.Equal(t, text, got)
	}
}

func TestUUIDTargetColumns(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dest := &TrinoDestination{db: db}

	got, err := dest.uuidTargetColumns(t.Context(), "iceberg", "demo", "t", &schema.TableSchema{
		Columns: []schema.Column{{Name: "name", DataType: schema.TypeString}},
	})
	require.NoError(t, err)
	require.Empty(t, got)

	mock.ExpectQuery("information_schema.columns").WillReturnRows(
		sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).
			AddRow("ref", "uuid", "YES").
			AddRow("refs", "array(uuid)", "YES").
			AddRow("legacy", "varchar", "YES"),
	)
	got, err = dest.uuidTargetColumns(t.Context(), "iceberg", "demo", "t", &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "Ref", DataType: schema.TypeUUID},
			{Name: "refs", DataType: schema.TypeArray, ArrayType: schema.TypeUUID},
			{Name: "legacy", DataType: schema.TypeUUID},
		},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"ref": true, "refs": true}, got)
	require.NoError(t, mock.ExpectationsWereMet())
}
