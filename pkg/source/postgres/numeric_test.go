package postgres

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func numericTypmod(precision, scale int) int32 {
	return int32(precision<<16|scale&0x7ff) + 4
}

func mustOverrides(t *testing.T, columns string) ColumnOverrides {
	t.Helper()
	overrides, err := ParseColumnOverrides(columns, "")
	require.NoError(t, err)
	return overrides
}

func TestQueryColumnUsesDeclaredNumericPrecision(t *testing.T) {
	const decimal, text, list = schema.TypeDecimal, schema.TypeString, schema.TypeArray
	tests := []struct {
		name      string
		oid       uint32
		typmod    int32
		columns   string
		want      schema.Column
		wantCheck schema.NumericCheck
	}{
		{name: "undeclared", oid: pgtype.NumericOID, typmod: -1, want: schema.Column{DataType: decimal, Precision: 38, Scale: 9}, wantCheck: schema.NumericChecked},
		{name: "numeric(20,12)", oid: pgtype.NumericOID, typmod: numericTypmod(20, 12), want: schema.Column{DataType: decimal, Precision: 20, Scale: 12}, wantCheck: schema.NumericChecked},
		{name: "numeric(38,0)", oid: pgtype.NumericOID, typmod: numericTypmod(38, 0), want: schema.Column{DataType: decimal, Precision: 38}, wantCheck: schema.NumericChecked},
		{name: "numeric(40,20)", oid: pgtype.NumericOID, typmod: numericTypmod(40, 20), want: schema.Column{DataType: decimal, Precision: 40, Scale: 20}, wantCheck: schema.NumericChecked},
		{name: "numeric(100,20)", oid: pgtype.NumericOID, typmod: numericTypmod(100, 20), want: schema.Column{DataType: text}, wantCheck: schema.NumericChecked},
		{name: "numeric(5,-2)", oid: pgtype.NumericOID, typmod: numericTypmod(5, -2), want: schema.Column{DataType: decimal, Precision: 7}, wantCheck: schema.NumericChecked},
		{name: "numeric(3,5)", oid: pgtype.NumericOID, typmod: numericTypmod(3, 5), want: schema.Column{DataType: decimal, Precision: 5, Scale: 5}, wantCheck: schema.NumericChecked},
		{name: "undeclared array", oid: pgtype.NumericArrayOID, typmod: -1, want: schema.Column{DataType: list, ArrayType: decimal, Precision: 38, Scale: 9}, wantCheck: schema.NumericChecked},
		{name: "numeric(20,12)[]", oid: pgtype.NumericArrayOID, typmod: numericTypmod(20, 12), want: schema.Column{DataType: list, ArrayType: decimal, Precision: 20, Scale: 12}, wantCheck: schema.NumericChecked},
		{name: "numeric(100,20)[]", oid: pgtype.NumericArrayOID, typmod: numericTypmod(100, 20), want: schema.Column{DataType: list, ArrayType: text}, wantCheck: schema.NumericChecked},
		{name: "override string", oid: pgtype.NumericOID, typmod: -1, columns: "V:string", want: schema.Column{DataType: text}, wantCheck: schema.NumericOverridden},
		{name: "override varchar", oid: pgtype.NumericOID, typmod: -1, columns: "v:varchar(40)", want: schema.Column{DataType: text, MaxLength: 40}, wantCheck: schema.NumericOverridden},
		{name: "override decimal", oid: pgtype.NumericOID, typmod: numericTypmod(20, 12), columns: "v:decimal(38,18)", want: schema.Column{DataType: decimal, Precision: 38, Scale: 18}, wantCheck: schema.NumericOverridden},
		{name: "override float", oid: pgtype.NumericOID, typmod: -1, columns: "v:double", want: schema.Column{DataType: schema.TypeFloat64, Precision: 38, Scale: 9}, wantCheck: schema.NumericOverridden},
		{name: "override integer casts later", oid: pgtype.NumericOID, typmod: -1, columns: "v:bigint", want: schema.Column{DataType: decimal, Precision: 38, Scale: 9}, wantCheck: schema.NumericChecked},
		{name: "override array string", oid: pgtype.NumericArrayOID, typmod: -1, columns: "v:string", want: schema.Column{DataType: list, ArrayType: text}, wantCheck: schema.NumericOverridden},
		{name: "rename only", oid: pgtype.NumericOID, typmod: -1, columns: "w::v", want: schema.Column{DataType: decimal, Precision: 38, Scale: 9}, wantCheck: schema.NumericChecked},
		{name: "varchar(10) is untouched", oid: pgtype.VarcharOID, typmod: 14, columns: "v:decimal(38,18)", want: schema.Column{DataType: text}},
		{name: "integer is untouched", oid: pgtype.Int4OID, typmod: -1, columns: "v:string", want: schema.Column{DataType: schema.TypeInt32}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mustOverrides(t, tt.columns).queryColumn(pgtype.NewMap(), pgconn.FieldDescription{Name: "v", DataTypeOID: tt.oid, TypeModifier: tt.typmod})
			tt.want.Name, tt.want.Nullable, tt.want.NumericCheck = "v", true, tt.wantCheck
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestTableNumericColumns(t *testing.T) {
	ptr := func(v int) *int { return &v }
	tests := []struct {
		name             string
		precision, scale *int
		typmod           int32
		columns          string
		array            bool
		want             schema.Column
	}{
		{name: "undeclared", typmod: -1, want: schema.Column{DataType: schema.TypeDecimal, Precision: 38, Scale: 9, NumericCheck: schema.NumericChecked}},
		{name: "declared stays as it was", precision: ptr(20), scale: ptr(12), typmod: numericTypmod(20, 12), want: schema.Column{DataType: schema.TypeDecimal, Precision: 20, Scale: 12}},
		{name: "declared with override is read as declared", precision: ptr(20), scale: ptr(12), typmod: numericTypmod(20, 12), columns: "v:string", want: schema.Column{DataType: schema.TypeDecimal, Precision: 20, Scale: 12, NumericCheck: schema.NumericCastChecked}},
		{name: "domain without typmod", precision: ptr(20), scale: ptr(12), typmod: -1, want: schema.Column{DataType: schema.TypeDecimal, Precision: 20, Scale: 12}},
		{name: "scale above precision stays as it was", precision: ptr(3), scale: ptr(5), typmod: numericTypmod(3, 5), want: schema.Column{DataType: schema.TypeDecimal, Precision: 3, Scale: 5}},
		{name: "negative scale", precision: ptr(5), scale: ptr(2046), typmod: numericTypmod(5, -2), want: schema.Column{DataType: schema.TypeDecimal, Precision: 7, NumericCheck: schema.NumericChecked}},
		{name: "wide", precision: ptr(100), scale: ptr(20), typmod: numericTypmod(100, 20), want: schema.Column{DataType: schema.TypeString, NumericCheck: schema.NumericChecked}},
		{name: "undeclared with override", typmod: -1, columns: "v:decimal(38,18)", want: schema.Column{DataType: schema.TypeDecimal, Precision: 38, Scale: 18, NumericCheck: schema.NumericOverridden}},
		{name: "undeclared array", typmod: -1, array: true, want: schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 38, Scale: 9, NumericCheck: schema.NumericChecked}},
		{name: "declared array", typmod: numericTypmod(20, 12), array: true, want: schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 20, Scale: 12}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			col := schema.Column{Name: "v", DataType: schema.TypeDecimal}
			if tt.array {
				col = schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal}
			}
			SetNumericSchema(&col, tt.precision, tt.scale, tt.typmod)
			mustOverrides(t, tt.columns).ApplyTable(&col)
			tt.want.Name = "v"
			assert.Equal(t, tt.want, col)
		})
	}
}

func readNumeric(t *testing.T, field pgconn.FieldDescription, col schema.Column, loss *numericguard.Loss, values ...[]byte) ([]string, error) {
	t.Helper()
	rows := &rawTestRows{fields: []pgconn.FieldDescription{field}}
	for _, v := range values {
		rows.rows = append(rows.rows, [][]byte{v})
	}
	record, _, err := rowsToArrowRecordBatch(rows, buildArrowSchema([]schema.Column{col}), []schema.Column{col}, 100, 0, loss)
	if err != nil {
		return nil, err
	}
	defer record.Release()
	got := make([]string, record.NumRows())
	for i := range got {
		got[i] = record.Column(0).ValueStr(i)
	}
	return got, nil
}

func TestCheckedNumericRead(t *testing.T) {
	stdout, stderr, mode := output.Current()
	var out bytes.Buffer
	output.Init(&out, &out, output.ModeText)
	t.Cleanup(func() { output.Init(stdout, stderr, mode) })

	overrides := mustOverrides(t, "s:string,d:decimal(38,18),f:double,sa:string")
	column := func(name string, oid uint32) (pgconn.FieldDescription, schema.Column) {
		field := pgconn.FieldDescription{Name: name, DataTypeOID: oid, TypeModifier: -1, Format: pgx.TextFormatCode}
		return field, overrides.queryColumn(pgtype.NewMap(), field)
	}

	t.Run("rounds half away from zero and warns once", func(t *testing.T) {
		out.Reset()
		loss := numericguard.NewLoss()
		field, col := column("v", pgtype.NumericOID)
		got, err := readNumeric(t, field, col, loss, []byte("0.1234567895"), []byte("-0.1234567895"), []byte("1.500000000000"), nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"0.12345679", "-0.12345679", "1.5", "(null)"}, got)
		loss.Report()
		assert.Equal(t, 1, strings.Count(out.String(), "Warning:"))
		assert.Contains(t, out.String(), `column "v": 2 values were cut to 9 decimals`)
		assert.Contains(t, out.String(), `--columns "v:string"`)
	})

	t.Run("no warning for trailing zeros", func(t *testing.T) {
		out.Reset()
		loss := numericguard.NewLoss()
		field, col := column("v", pgtype.NumericOID)
		_, err := readNumeric(t, field, col, loss, []byte("1.500000000000"))
		require.NoError(t, err)
		loss.Report()
		assert.Empty(t, out.String())
	})

	t.Run("binary fallback matches text", func(t *testing.T) {
		field, col := column("v", pgtype.NumericOID)
		field.Format = pgx.BinaryFormatCode
		got, err := readNumeric(t, field, col, nil, binaryNumeric(0, 0, 12, 1, 2345, 6789, 5000))
		require.NoError(t, err)
		assert.Equal(t, []string{"1.234567895"}, got)
	})

	for _, value := range []string{"NaN", "Infinity", "-Infinity", strings.Repeat("9", 30)} {
		t.Run("fails on "+value, func(t *testing.T) {
			field, col := column("v", pgtype.NumericOID)
			_, err := readNumeric(t, field, col, nil, []byte(value))
			require.ErrorContains(t, err, `column "v"`)
			require.ErrorContains(t, err, `--columns "v:string"`)

			field, col = column("a", pgtype.NumericArrayOID)
			_, err = readNumeric(t, field, col, nil, []byte("{1,"+value+"}"))
			require.ErrorContains(t, err, `column "a"`)
			require.ErrorContains(t, err, `--columns "a:string"`)

			field, col = column("s", pgtype.NumericOID)
			got, err := readNumeric(t, field, col, nil, []byte(value))
			require.NoError(t, err)
			assert.Equal(t, []string{value}, got)
		})
	}

	t.Run("overrides keep exact values", func(t *testing.T) {
		field, col := column("d", pgtype.NumericOID)
		got, err := readNumeric(t, field, col, nil, []byte("0.123456789012345678"))
		require.NoError(t, err)
		assert.Equal(t, []string{"0.123456789012345678"}, got)

		_, err = readNumeric(t, field, col, nil, []byte(strings.Repeat("1", 29)))
		require.ErrorContains(t, err, "29 digits before the decimal point exceeds DECIMAL(38,18)")

		field, col = column("sa", pgtype.NumericArrayOID)
		got, err = readNumeric(t, field, col, nil, []byte("{0.1234567890123,NULL}"))
		require.NoError(t, err)
		assert.Equal(t, []string{`["0.1234567890123",null]`}, got)
	})

	t.Run("float override", func(t *testing.T) {
		field, col := column("f", pgtype.NumericOID)
		builder := array.NewFloat64Builder(memory.DefaultAllocator)
		defer builder.Release()
		appendValue := newPostgresRawAppender(builder, field, col, pgtype.NewMap(), nil)
		require.NoError(t, appendValue([]byte("0.1234567890123")))
		require.NoError(t, appendValue([]byte("NaN")))
		require.ErrorContains(t, appendValue([]byte(strings.Repeat("9", 400))), `column "f"`)
		values := builder.NewFloat64Array()
		defer values.Release()
		assert.Equal(t, 0.1234567890123, values.Value(0))
		assert.True(t, math.IsNaN(values.Value(1)))
	})
}
