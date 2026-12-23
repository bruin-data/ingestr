package postgres_cdc

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	checkedNumeric      = schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: 38, Scale: 9, NumericCheck: schema.NumericChecked}
	checkedNumericArray = schema.Column{Name: "v", DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 38, Scale: 9, NumericCheck: schema.NumericChecked}
	textNumeric         = schema.Column{Name: "v", DataType: schema.TypeString, NumericCheck: schema.NumericOverridden}
)

func numericBinary(t *testing.T, text string) []byte {
	t.Helper()
	var n pgtype.Numeric
	require.NoError(t, n.Scan(text))
	data, err := pgtype.NewMap().Encode(pgtype.NumericOID, pgtype.BinaryFormatCode, n, nil)
	require.NoError(t, err)
	return data
}

func TestCheckedNumericRejectsUnstorableValues(t *testing.T) {
	m := pgtype.NewMap()
	for _, value := range []string{"NaN", "Infinity", "-Infinity", strings.Repeat("9", 30)} {
		t.Run(value, func(t *testing.T) {
			_, err := convertTextValueWithDelim(value, checkedNumeric, m, ',')
			require.ErrorContains(t, err, `column "v"`)
			require.ErrorContains(t, err, `--columns "v:string"`)
			_, err = convertBinaryValue(numericBinary(t, value), checkedNumeric, oidNumeric, m)
			require.ErrorContains(t, err, `--columns "v:string"`)
			_, err = convertTextValueWithDelim("{1,"+value+"}", checkedNumericArray, m, ',')
			require.ErrorContains(t, err, `column "v"`)
			_, err = snapshotValue(m, pgconn.FieldDescription{DataTypeOID: pgtype.NumericOID, Format: pgtype.TextFormatCode}, []byte(value), checkedNumeric)
			require.ErrorContains(t, err, `--columns "v:string"`)

			got, err := convertTextValueWithDelim(value, textNumeric, m, ',')
			require.NoError(t, err)
			assert.Equal(t, value, got)
			got, err = convertBinaryValue(numericBinary(t, value), textNumeric, oidNumeric, m)
			require.NoError(t, err)
			assert.Equal(t, value, got)
		})
	}
}

func TestDecoderWarnsOnceWhenRoundingNumeric(t *testing.T) {
	stdout, stderr, mode := output.Current()
	var out bytes.Buffer
	output.Init(&out, &out, output.ModeText)
	t.Cleanup(func() { output.Init(stdout, stderr, mode) })

	d := NewDecoder(&schema.TableSchema{
		Name: "t", Schema: "public", PrimaryKeys: []string{"id"},
		Columns: append([]schema.Column{{Name: "id", DataType: schema.TypeInt32}, checkedNumeric}, cdcMetaColumns()...),
	}, "public", "t")
	d.loss = numericguard.NewStreamLoss()
	type column = struct {
		name string
		oid  uint32
	}
	decode := func(msg []byte) error {
		_, err := d.Decode(msg, 100)
		return err
	}
	require.NoError(t, decode(pgoRelationMsgCols(1, "public", "t", column{"id", 23}, column{"v", 1700})))
	require.NoError(t, decode(pgoBeginMsg(100)))
	require.NoError(t, decode(pgoInsertValuesMsg(1, "1", "1.500000000000")))
	assert.Empty(t, out.String())
	require.NoError(t, decode(pgoInsertValuesMsg(1, "2", "0.1234567890123")))
	require.NoError(t, decode(pgoInsertValuesMsg(1, "3", "0.1234567890123")))
	assert.Equal(t, 1, strings.Count(out.String(), "Warning:"), out.String())
	assert.Contains(t, out.String(), `table "public.t", column "v"`)

	require.ErrorContains(t, decode(pgoInsertValuesMsg(1, "4", "NaN")), "NaN cannot be stored as DECIMAL(38,9)")
}

func TestRelationMatchesNumericColumns(t *testing.T) {
	typmod := func(precision, scale int) int32 { return int32(precision<<16|scale&0x7ff) + 4 }
	negative := schema.Column{Name: "v", DataType: schema.TypeDecimal}
	precision, scale := 5, 2046
	postgres.SetNumericSchema(&negative, &precision, &scale, -1)

	tests := []struct {
		name string
		mod  int32
		col  schema.Column
		want bool
	}{
		{name: "undeclared", mod: -1, col: checkedNumeric, want: true},
		{name: "declared after connect", mod: typmod(10, 2), col: checkedNumeric, want: false},
		{name: "overridden to text", mod: -1, col: textNumeric, want: true},
		{name: "negative scale", mod: typmod(5, -2), col: negative, want: true},
		{name: "declared", mod: typmod(10, 2), col: schema.Column{DataType: schema.TypeDecimal, Precision: 10, Scale: 2}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, known := typmodMatchesColumn(RelationColumn{DataType: 1700, TypeMod: tt.mod}, tt.col)
			assert.True(t, known)
			assert.Equal(t, tt.want, got)
			got, known = oidMatchesColumn(1700, tt.col)
			assert.True(t, known)
			assert.True(t, got)
		})
	}

	got, known := oidMatchesColumn(pgtype.Int4OID, textNumeric)
	assert.True(t, known)
	assert.False(t, got)
	array := schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeString, NumericCheck: schema.NumericOverridden}
	got, _ = oidMatchesColumn(pgtype.NumericArrayOID, array)
	assert.True(t, got)
}

func TestBinaryArrayKeepsNumericCheck(t *testing.T) {
	element := numericBinary(t, "NaN")
	var data []byte
	for _, v := range []uint32{1, 0, 1700, 1, 1, uint32(len(element))} {
		data = binary.BigEndian.AppendUint32(data, v)
	}
	_, err := convertBinaryArray(append(data, element...), checkedNumericArray, pgtype.NewMap())
	require.ErrorContains(t, err, `--columns "v:string"`)
}
