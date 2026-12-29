package postgres

import (
	"bytes"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/databuffer"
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
		{name: "override array decimal", oid: pgtype.NumericArrayOID, typmod: -1, columns: "v:decimal(38,18)", want: schema.Column{DataType: list, ArrayType: decimal, Precision: 38, Scale: 18}, wantCheck: schema.NumericOverridden},
		{name: "override wide decimal", oid: pgtype.NumericOID, typmod: numericTypmod(100, 2), columns: "v:decimal(38,18)", want: schema.Column{DataType: decimal, Precision: 38, Scale: 18}, wantCheck: schema.NumericOverridden},
		{name: "override wide array decimal", oid: pgtype.NumericArrayOID, typmod: numericTypmod(100, 2), columns: "v:decimal(38,18)", want: schema.Column{DataType: list, ArrayType: decimal, Precision: 38, Scale: 18}, wantCheck: schema.NumericOverridden},
		{name: "override wide array without a precision", oid: pgtype.NumericArrayOID, typmod: numericTypmod(100, 2), columns: "v:decimal", want: schema.Column{DataType: list, ArrayType: decimal, Precision: 38, Scale: 9}, wantCheck: schema.NumericOverridden},
		{name: "override declared without a precision", oid: pgtype.NumericOID, typmod: numericTypmod(20, 12), columns: "v:decimal", want: schema.Column{DataType: decimal, Precision: 20, Scale: 12}, wantCheck: schema.NumericOverridden},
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
		{name: "wide with decimal override", precision: ptr(100), scale: ptr(20), typmod: numericTypmod(100, 20), columns: "v:decimal(38,18)", want: schema.Column{DataType: schema.TypeDecimal, Precision: 38, Scale: 18, NumericCheck: schema.NumericOverridden}},
		{name: "wide array with decimal override", typmod: numericTypmod(100, 20), columns: "v:decimal(38,18)", array: true, want: schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 38, Scale: 18, NumericCheck: schema.NumericOverridden}},
		{name: "wide with decimal override without a precision", precision: ptr(100), scale: ptr(20), typmod: numericTypmod(100, 20), columns: "v:decimal", want: schema.Column{DataType: schema.TypeDecimal, Precision: 38, Scale: 9, NumericCheck: schema.NumericOverridden}},
		{name: "wide array with integer override", typmod: numericTypmod(100, 20), columns: "v:bigint", array: true, want: schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeString, NumericCheck: schema.NumericChecked}},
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

func TestCDCDecimalOverrides(t *testing.T) {
	tests := []struct {
		name             string
		precision, scale int
		columns          string
		key              bool
		want             schema.Column
	}{
		{"wider", 20, 12, "v:decimal(38,18)", false, schema.Column{Precision: 38, Scale: 18, NumericCheck: schema.NumericOverridden}},
		{"narrower", 20, 12, "v:decimal(12,4)", false, schema.Column{Precision: 12, Scale: 4, NumericCheck: schema.NumericOverridden}},
		{"wider key", 20, 12, "v:decimal(38,18)", true, schema.Column{Precision: 38, Scale: 18, NumericCheck: schema.NumericOverridden}},
		{"key that would be rounded", 10, 2, "v:decimal(10,1)", true, schema.Column{Precision: 10, Scale: 2, NumericCheck: schema.NumericCastChecked}},
		{"without a precision", 10, 2, "v:decimal", false, schema.Column{Precision: 10, Scale: 2, NumericCheck: schema.NumericCastChecked}},
		{"scale above 38 without a precision", 3, 40, "v:decimal", false, schema.Column{Precision: 3, Scale: 40, NumericCheck: schema.NumericCastChecked}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			col := schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: tt.precision, Scale: tt.scale}
			mustOverrides(t, tt.columns).ApplyCDC(&col, tt.key)
			tt.want.Name, tt.want.DataType = "v", schema.TypeDecimal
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

func TestDeclaredNumericRejectsNaN(t *testing.T) {
	typeMap := pgtype.NewMap()
	nan := pgtype.Numeric{NaN: true, Valid: true}
	encode := func(oid uint32, value any) []byte {
		data, err := typeMap.Encode(oid, pgtype.BinaryFormatCode, value, nil)
		require.NoError(t, err)
		return data
	}
	for _, precision := range []int{10, 30, 60} {
		col := schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: precision, Scale: 2}
		want := fmt.Sprintf(`column "v": NaN cannot be stored as DECIMAL(%d,2); load the column as text with --columns "v:string"`, precision)
		field := pgconn.FieldDescription{Name: "v", DataTypeOID: pgtype.NumericOID, Format: pgx.BinaryFormatCode}
		_, err := readNumeric(t, field, col, nil, encode(pgtype.NumericOID, nan))
		require.ErrorContains(t, err, want)
		field.Format = pgx.TextFormatCode
		_, err = readNumeric(t, field, col, nil, []byte("NaN"))
		require.ErrorContains(t, err, want)

		array := schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: precision, Scale: 2}
		field = pgconn.FieldDescription{Name: "v", DataTypeOID: pgtype.NumericArrayOID, Format: pgx.BinaryFormatCode}
		_, err = readNumeric(t, field, array, nil, encode(pgtype.NumericArrayOID, []pgtype.Numeric{{Int: big.NewInt(1), Valid: true}, nan}))
		require.ErrorContains(t, err, want)
		got, err := readNumeric(t, field, array, nil, encode(pgtype.NumericArrayOID, []pgtype.Numeric{{Int: big.NewInt(1), Valid: true}, {}}))
		require.NoError(t, err)
		assert.Equal(t, []string{`["1",null]`}, got)
	}
}

func TestDeclaredNumericOverrideReadsNaN(t *testing.T) {
	read := func(columns string, array bool) schema.Column {
		col := schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: 20, Scale: 12}
		if array {
			col.DataType, col.ArrayType = schema.TypeArray, schema.TypeDecimal
		}
		overrides := mustOverrides(t, columns)
		overrides.ApplyTable(&col)
		overrides.ApplyRead(&col)
		return col
	}
	field := pgconn.FieldDescription{Name: "v", DataTypeOID: pgtype.NumericOID, Format: pgx.TextFormatCode}
	got, err := readNumeric(t, field, read("v:string", false), nil, []byte("NaN"), []byte("19.900000000000"), nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"NaN", "19.9", "(null)"}, got)
	got, err = readNumeric(t, field, read("v:double", false), nil, []byte("NaN"), []byte("19.900000000000"))
	require.NoError(t, err)
	assert.Equal(t, []string{"NaN", "19.9"}, got)

	assert.Equal(t, schema.TypeDecimal, read("v:decimal(38,18)", false).DataType)
	assert.Equal(t, schema.TypeDecimal, read("v:bigint", false).DataType)

	field.DataTypeOID = pgtype.NumericArrayOID
	got, err = readNumeric(t, field, read("v:string", true), nil, []byte("{NaN,19.900000000000,NULL}"))
	require.NoError(t, err)
	assert.Equal(t, []string{`["NaN","19.9",null]`}, got)
}

// A declared column's finite values must look the same whether they are read
// as decimals and cast later or read as text because of --columns.
func TestDeclaredNumericMatchesLaterCast(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for _, typ := range []arrow.DecimalType{
		&arrow.Decimal128Type{Precision: 10, Scale: 2}, &arrow.Decimal128Type{Precision: 18, Scale: 0},
		&arrow.Decimal128Type{Precision: 20, Scale: 12}, &arrow.Decimal128Type{Precision: 3, Scale: 5},
		&arrow.Decimal128Type{Precision: 38, Scale: 18}, &arrow.Decimal256Type{Precision: 60, Scale: 20},
	} {
		precision, scale := int(typ.GetPrecision()), int(typ.GetScale())
		builder := array.NewBuilder(memory.DefaultAllocator, typ)
		texts := make([]string, 2000)
		for i := range texts {
			digits := make([]byte, 1+rng.Intn(precision))
			for j := range digits {
				digits[j] = byte('0' + rng.Intn(10))
			}
			coefficient, _ := new(big.Int).SetString(string(digits), 10)
			if rng.Intn(2) == 0 {
				coefficient.Neg(coefficient)
			}
			value, err := pgtype.Numeric{Int: coefficient, Exp: int32(-scale), Valid: true}.Value()
			require.NoError(t, err)
			texts[i] = value.(string)
			_, err = numericguard.AppendText(builder, texts[i], precision, scale)
			require.NoError(t, err)
		}
		decimals := builder.NewArray()
		builder.Release()
		record := array.NewRecordBatch(arrow.NewSchema([]arrow.Field{{Name: "v", Type: typ}}, nil), []arrow.Array{decimals}, int64(len(texts)))
		for _, target := range []arrow.DataType{arrow.BinaryTypes.String, arrow.PrimitiveTypes.Float32, arrow.PrimitiveTypes.Float64} {
			casted, err := databuffer.CastRecordToSchema(record, arrow.NewSchema([]arrow.Field{{Name: "v", Type: target}}, nil), false)
			require.NoError(t, err)
			direct := array.NewBuilder(memory.DefaultAllocator, target)
			for _, text := range texts {
				require.NoError(t, appendDeclaredNumeric(direct, text, schema.Column{Name: "v", Precision: precision, Scale: scale}))
			}
			got := direct.NewArray()
			direct.Release()
			for i := range texts {
				require.Equal(t, casted.Column(0).ValueStr(i), got.ValueStr(i), "%s as %s to %s", texts[i], typ, target)
			}
			got.Release()
			casted.Release()
		}
		record.Release()
		decimals.Release()
	}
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
