package athena

import (
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildSelectQuery_IncrementalLiteralMatchesColumnType(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 2, 12, 0, 0, 500000000, time.UTC)

	tests := []struct {
		name string
		dt   schema.DataType
		want string
	}{
		{"timestamp", schema.TypeTimestamp, `WHERE "k" >= TIMESTAMP '2026-10-01 00:00:00.000000' AND "k" <= TIMESTAMP '2026-10-02 12:00:00.500000'`},
		{"timestamptz", schema.TypeTimestampTZ, `WHERE "k" >= TIMESTAMP '2026-10-01 00:00:00.000000 UTC' AND "k" <= TIMESTAMP '2026-10-02 12:00:00.500000 UTC'`},
		{"date", schema.TypeDate, `WHERE "k" >= DATE '2026-10-01' AND "k" <= DATE '2026-10-02'`},
		{"string", schema.TypeString, `WHERE "k" >= '2026-10-01 00:00:00' AND "k" <= '2026-10-02 12:00:00'`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cols := []schema.Column{{Name: "k", DataType: tt.dt}}
			q := buildSelectQuery("db", "tbl", cols, nil, tt.dt, source.ReadOptions{IncrementalKey: "k", IntervalStart: &start, IntervalEnd: &end})
			assert.Contains(t, q, tt.want)
		})
	}
}

func TestIncrementalKeyType(t *testing.T) {
	cols := []schema.Column{{Name: "id", DataType: schema.TypeInt64}, {Name: "Received_At", DataType: schema.TypeTimestamp}}
	assert.Equal(t, schema.TypeTimestamp, incrementalKeyType(cols, "received_at"))
	assert.Equal(t, schema.TypeString, incrementalKeyType(cols, "missing"))
}

func TestAppendFromString(t *testing.T) {
	text := func(s string) *string { return &s }

	tests := []struct {
		athenaType string
		value      *string
		want       string // JSON
	}{
		{"varchar", text("null"), `["null"]`},
		{"varchar", text("NULL"), `["NULL"]`},
		{"varchar", text(""), `[""]`},
		{"varchar", text(" a "), `[" a "]`},
		{"varchar", nil, `[null]`},
		{"json", text(`{"a":1}`), `["{\"a\":1}"]`},
		{"json", nil, `[null]`},
		{"integer", text(" 7 "), `[7]`},
		{"integer", text(""), `[null]`},
		{"array(varchar)", text(`["a","null",null,""," sp ","x, y","q\"u","C:\\tmp","[b"]`), `[["a","null",null,""," sp ","x, y","q\"u","C:\\tmp","[b"]]`},
		{"array(varchar)", text(`[]`), `[[]]`},
		{"array(integer)", text(`[1,null,3]`), `[[1,null,3]]`},
		{"array(json)", text(`["hello","123",123,{"a":1},null]`), `[["\"hello\"","\"123\"","123","{\"a\":1}",null]]`},
		{"array(decimal(22,2))", text(`[12345678901234567890.12]`), `[["12345678901234567890.12"]]`},
		{"array(varbinary)", text(`["0x00FF"]`), `[["AP8="]]`},
		{"array(array(integer))", text(`[[1,2],[3]]`), `[[["1","2"],["3"]]]`},
		{"array(row(x integer, y varchar))", text(`[{"x":1,"y":"a"}]`), `[["{\"x\":1,\"y\":\"a\"}"]]`},
	}

	for _, tt := range tests {
		name := "NULL"
		if tt.value != nil {
			name = *tt.value
		}
		t.Run(tt.athenaType+" "+name, func(t *testing.T) {
			dt, precision, scale, arrayType := MapAthenaToDataType(tt.athenaType)
			col := schema.Column{DataType: dt, Precision: precision, Scale: scale, ArrayType: arrayType}
			builder := array.NewBuilder(memory.DefaultAllocator, schema.DataTypeToArrowType(col))
			defer builder.Release()

			require.NoError(t, appendFromString(builder, tt.value, col))
			arr := builder.NewArray()
			defer arr.Release()
			if ext, ok := arr.(array.ExtensionArray); ok {
				arr = ext.Storage()
			}
			got, err := arr.MarshalJSON()
			require.NoError(t, err)
			assert.JSONEq(t, tt.want, string(got))
		})
	}
}

func TestArraySelectExpr(t *testing.T) {
	tests := []struct {
		athenaType string
		want       string // empty when the column must be read as text
	}{
		{"array(varchar(6))", `json_format(CAST("c" AS JSON)) AS "c"`},
		{"array(decimal(22,2))", `json_format(CAST("c" AS JSON)) AS "c"`},
		{"array(timestamp(3))", `json_format(CAST("c" AS JSON)) AS "c"`},
		{"array(row(x integer, y varchar))", `json_format(CAST("c" AS JSON)) AS "c"`},
		{"array(varbinary)", `json_format(CAST(transform("c", x -> '0x' || to_hex(x)) AS JSON)) AS "c"`},
		{"array(char(3))", `json_format(CAST(CAST("c" AS array(varchar)) AS JSON)) AS "c"`},
		{"array(timestamp(6) with time zone)", `json_format(CAST(CAST("c" AS array(varchar)) AS JSON)) AS "c"`},
		{"array(uuid)", `json_format(CAST(CAST("c" AS array(varchar)) AS JSON)) AS "c"`},
		{"array(row(time integer, uuid varchar))", `json_format(CAST("c" AS JSON)) AS "c"`},
		{"array(row(b varbinary))", ""},
		{"array(row(time integer, mixed case varbinary))", ""},
		{"array(row(x time(3), y integer))", ""},
		{"array(time with time zone)", `json_format(CAST(CAST("c" AS array(varchar)) AS JSON)) AS "c"`},
		{"array(array(varbinary))", ""},
		{"array<array<binary>>", ""},
		{"varchar", ""},
	}
	for _, tt := range tests {
		t.Run(tt.athenaType, func(t *testing.T) {
			got, ok := arraySelectExpr("c", tt.athenaType)
			assert.Equal(t, tt.want != "", ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWrapArrayColumns(t *testing.T) {
	names := []string{"id", "tags", "weird, name", "blobs"}
	fullTypes := map[string]string{
		"tags":        "array(integer)",
		"weird, name": "array(row(x integer, y varchar))",
		"blobs":       "array(row(b varbinary))",
	}
	q, arrayTypes := wrapArrayColumns("SELECT * FROM t", names, fullTypes)
	assert.Equal(t, `SELECT "id", json_format(CAST("tags" AS JSON)) AS "tags", `+
		`json_format(CAST("weird, name" AS JSON)) AS "weird, name", "blobs" FROM (SELECT * FROM t) AS t("id", "tags", "weird, name", "blobs")`, q)
	assert.Equal(t, map[string]string{"tags": "array(integer)", "weird, name": "array(row(x integer, y varchar))"}, arrayTypes)

	q, arrayTypes = wrapArrayColumns("SELECT * FROM t", []string{"blobs"}, map[string]string{"blobs": "array(row(b varbinary))"})
	assert.Equal(t, "SELECT * FROM t", q)
	assert.Nil(t, arrayTypes)
}

func TestParseTimestamp_TimeZone(t *testing.T) {
	tests := []struct {
		in   string
		want string // UTC
	}{
		{"2024-01-02 03:04:05.123456 UTC", "2024-01-02T03:04:05.123456Z"},
		{"2024-01-02 03:04:05.123 Europe/Istanbul", "2024-01-02T00:04:05.123Z"},
		{"2024-07-01 12:00:00 America/New_York", "2024-07-01T16:00:00Z"},
		{"2024-01-02 03:04:05 +03:00", "2024-01-02T00:04:05Z"},
		{"2024-01-02 03:04:05 -05:30", "2024-01-02T08:34:05Z"},
		{"2024-01-02 03:04:05.5", "2024-01-02T03:04:05.5Z"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseTimestamp(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got.UTC().Format(time.RFC3339Nano))
		})
	}

	_, err := parseTimestamp("2024-01-02 03:04:05 Not/AZone")
	assert.Error(t, err)
}
