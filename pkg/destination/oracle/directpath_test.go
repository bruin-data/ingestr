package oracle

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Expected bytes are Oracle's own DUMP output for stored values.
func TestEncodeOracleCanonicalBytes(t *testing.T) {
	number := func(negative bool, digits string, scale int) []byte {
		b, ok := encodeOracleNumber(nil, negative, []byte(digits), scale)
		require.True(t, ok)
		return b
	}
	assert.Equal(t, []byte{0x80}, number(false, "0", 0))
	assert.Equal(t, []byte{0x80}, number(true, "0000", 4))
	assert.Equal(t, []byte{0xc1, 0x02}, number(false, "1", 0))
	assert.Equal(t, []byte{0x3e, 0x64, 0x66}, number(true, "1", 0))
	assert.Equal(t, []byte{0xc2, 0x02}, number(false, "1000000", 4))
	assert.Equal(t, []byte{0x3e, 0x64, 0x33, 0x66}, number(true, "15000", 4))
	assert.Equal(t, []byte{0xc3, 0x02, 0x18, 0x2e, 0x44, 0x5a}, number(false, "123456789", 4))
	assert.Equal(t, []byte{0x40, 0x64, 0x66}, number(true, "1", 4))
	assert.Equal(t, []byte{0xc0, 0x0b}, number(false, "1", 1))
	assert.Equal(t, []byte{0xbf, 0x0b}, number(false, "10", 4))

	assert.Equal(t, []byte{0x80, 0, 0, 0, 0, 0, 0, 0}, encodeOracleBinaryDouble(nil, 0))
	assert.Equal(t, []byte{0x80, 0, 0, 0, 0, 0, 0, 0}, encodeOracleBinaryDouble(nil, math.Copysign(0, -1)))
	assert.Equal(t, []byte{0xff, 0xf8, 0, 0, 0, 0, 0, 0}, encodeOracleBinaryDouble(nil, math.NaN()))
	assert.Equal(t, []byte{0xff, 0xf0, 0, 0, 0, 0, 0, 0}, encodeOracleBinaryDouble(nil, math.Inf(1)))
	assert.Equal(t, []byte{0x00, 0x0f, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}, encodeOracleBinaryDouble(nil, math.Inf(-1)))

	midnight := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, []byte{0x78, 0x78, 1, 1, 1, 1, 1}, encodeOracleTimestamp(nil, midnight))
	assert.Equal(t, []byte{0x78, 0x78, 1, 1, 1, 1, 1, 0x1d, 0xcd, 0x65, 0}, encodeOracleTimestamp(nil, midnight.Add(500*time.Millisecond)))
	assert.Equal(t, []byte{0x78, 0x78, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0xd0, 0x04}, encodeOracleTimestampUTC(nil, midnight))
	assert.Equal(t, []byte{0x78, 0x78, 1, 1, 1, 1, 1, 0, 0, 0, 0, 0xd0, 0x04},
		encodeOracleTimestampUTC(nil, midnight.In(time.FixedZone("x", 3*3600))))
}

func TestEncodeOracleNumberRejectsOutOfRange(t *testing.T) {
	_, ok := encodeOracleNumber(nil, false, []byte("1"), 131)
	assert.False(t, ok)
	_, ok = encodeOracleNumber(nil, false, []byte("12345678901234567890123456789012345678901"), 0)
	assert.False(t, ok)
}

func directPathTestColumns() []directPathColumn {
	return []directPathColumn{
		{name: "ID", dataType: "NUMBER", precision: 10, scale: 0, hasScale: true},
		{name: "NAME", dataType: "VARCHAR2", nullable: true, byteLen: 12, charLen: 3, charUsed: true},
		{name: "AMOUNT", dataType: "NUMBER", nullable: true, precision: 6, scale: 2, hasScale: true},
		{name: "RATIO", dataType: "BINARY_DOUBLE", nullable: true, byteLen: 8},
		{name: "AT", dataType: "TIMESTAMP(6) WITH TIME ZONE", nullable: true, byteLen: 13, scale: 6, hasScale: true},
	}
}

func directPathTestRecord(t *testing.T, ids []int64, names []string, amounts []int64) arrow.RecordBatch {
	t.Helper()
	sc := arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "name", Type: arrow.BinaryTypes.String, Nullable: true},
		{Name: "amount", Type: &arrow.Decimal128Type{Precision: 6, Scale: 2}, Nullable: true},
		{Name: "ratio", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
		{Name: "at", Type: &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}, Nullable: true},
	}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), sc)
	defer b.Release()
	for i, id := range ids {
		b.Field(0).(*array.Int64Builder).Append(id)
		if names[i] == "<null>" {
			b.Field(1).AppendNull()
		} else {
			b.Field(1).(*array.StringBuilder).Append(names[i])
		}
		b.Field(2).(*array.Decimal128Builder).Append(decimal128.FromI64(amounts[i]))
		b.Field(3).(*array.Float64Builder).Append(float64(id) / 3)
		b.Field(4).(*array.TimestampBuilder).Append(arrow.Timestamp(id))
	}
	return b.NewRecordBatch()
}

func TestDirectPathBatchEncoding(t *testing.T) {
	record := directPathTestRecord(t, []int64{1, 2, 3}, []string{"ééé", "", "<null>"}, []int64{-99, 999999, 0})
	defer record.Release()
	plan := planDirectPath(directPathTestColumns(), record.Schema())
	require.NotNil(t, plan)
	assert.Equal(t, []string{"ID", "NAME", "AMOUNT", "RATIO", "AT"}, plan.names)

	stream, _, ok := encodeDirectPathBatch(plan, record)
	require.True(t, ok)
	rows := parseDirectPathStream(t, stream)
	require.Len(t, rows, 3)
	require.Len(t, rows[0], 5)
	assert.Equal(t, []byte("ééé"), rows[0][1])
	assert.Nil(t, rows[1][1], "empty strings load as NULL")
	assert.Nil(t, rows[2][1])
	assert.Equal(t, []byte{0x3f, 0x02, 0x66}, rows[0][2], "-0.99")
}

func parseDirectPathStream(t *testing.T, stream []byte) [][][]byte {
	t.Helper()
	var rows [][][]byte
	for len(stream) > 0 {
		require.Equal(t, byte(0x3C), stream[0])
		rowLen := int(binary.BigEndian.Uint16(stream[1:3]))
		row, cols := stream[4:rowLen], int(stream[3])
		var values [][]byte
		for range cols {
			switch row[0] {
			case 0xFF:
				values, row = append(values, nil), row[1:]
			case 0xFE:
				n := int(binary.BigEndian.Uint16(row[1:3]))
				values, row = append(values, row[3:3+n]), row[3+n:]
			default:
				n := int(row[0])
				values, row = append(values, row[1:1+n]), row[1+n:]
			}
		}
		require.Empty(t, row)
		rows = append(rows, values)
		stream = stream[rowLen:]
	}
	return rows
}

func TestDirectPathLongValueFraming(t *testing.T) {
	columns := []directPathColumn{{name: "BODY", dataType: "VARCHAR2", nullable: true, byteLen: 4000}}
	sc := arrow.NewSchema([]arrow.Field{{Name: "body", Type: arrow.BinaryTypes.String, Nullable: true}}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), sc)
	defer b.Release()
	long := strings.Repeat("x", 300)
	b.Field(0).(*array.StringBuilder).AppendValues([]string{long, "short"}, nil)
	record := b.NewRecordBatch()
	defer record.Release()

	plan := planDirectPath(columns, sc)
	require.NotNil(t, plan)
	stream, _, ok := encodeDirectPathBatch(plan, record)
	require.True(t, ok)
	assert.Equal(t, []byte{0x3C, 0x01, 0x33, 0x01, 0xFE, 0x01, 0x2C}, stream[:7])
	rows := parseDirectPathStream(t, stream)
	assert.Equal(t, [][][]byte{{[]byte(long)}, {[]byte("short")}}, rows)
}

func TestBulkCopyStreamFieldsPresent(t *testing.T) {
	assert.True(t, directPathSupported, "go-ora BulkCopy no longer has the stream fields the direct-path writer appends to")
}

func TestDirectPathBatchFallsBackOnValuesInsertWouldReject(t *testing.T) {
	plan := func(record arrow.RecordBatch) *directPathPlan {
		p := planDirectPath(directPathTestColumns(), record.Schema())
		require.NotNil(t, p)
		return p
	}
	for name, record := range map[string]arrow.RecordBatch{
		"too many characters": directPathTestRecord(t, []int64{1}, []string{"abcd"}, []int64{0}),
		"too many bytes":      directPathTestRecord(t, []int64{1}, []string{"😀😀😀😀"}, []int64{0}),
		"invalid utf-8":       directPathTestRecord(t, []int64{1}, []string{"\xff"}, []int64{0}),
		"integer too wide":    directPathTestRecord(t, []int64{12345678901}, []string{"a"}, []int64{0}),
		"decimal too wide":    directPathTestRecord(t, []int64{1}, []string{"a"}, []int64{100000000}),
	} {
		t.Run(name, func(t *testing.T) {
			defer record.Release()
			_, _, ok := encodeDirectPathBatch(plan(record), record)
			assert.False(t, ok)
		})
	}

	columns := directPathTestColumns()
	columns[1].nullable = false
	record := directPathTestRecord(t, []int64{1}, []string{""}, []int64{0})
	defer record.Release()
	p := planDirectPath(columns, record.Schema())
	require.NotNil(t, p)
	_, _, ok := encodeDirectPathBatch(p, record)
	assert.False(t, ok, "empty string is NULL in a NOT NULL column")
}

func TestDirectPathTableRejectsLOBsBeforeAcquiringLoader(t *testing.T) {
	for _, typ := range []string{"CLOB", "NCLOB", "BLOB", "VARCHAR2", "RAW"} {
		t.Run(typ, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			dest := &OracleDestination{db: db, currentUser: "APP"}
			dest.markCreatedTable("stage")
			mock.ExpectQuery("FROM NLS_DATABASE_PARAMETERS").
				WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow("AL32UTF8"))
			mock.ExpectQuery("FROM ALL_INDEXES").WithArgs("APP", "STAGE").
				WillReturnRows(sqlmock.NewRows([]string{"blockers"}).AddRow(0))
			mock.ExpectQuery("FROM ALL_TAB_COLUMNS").WithArgs("APP", "STAGE").
				WillReturnRows(sqlmock.NewRows([]string{"name", "type", "nullable", "bytes", "chars", "unit", "precision", "scale", "default"}).
					AddRow("ID", "NUMBER", "N", 22, nil, nil, 10, 0, 0).
					AddRow("BODY", typ, "Y", 100, 100, "B", nil, nil, 0))

			_, _, _, ok, err := dest.directPathTable(t.Context(), "stage")
			require.NoError(t, err)
			assert.Equal(t, typ == "VARCHAR2" || typ == "RAW", ok)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestPlanDirectPathRejectsInexactColumns(t *testing.T) {
	record := directPathTestRecord(t, []int64{1}, []string{"a"}, []int64{0})
	defer record.Release()

	for name, mutate := range map[string]func([]directPathColumn){
		"clob":                 func(c []directPathColumn) { c[1].dataType = "CLOB" },
		"decimal scale shrink": func(c []directPathColumn) { c[2].scale = 1 },
		"timestamp precision":  func(c []directPathColumn) { c[4].dataType, c[4].scale = "TIMESTAMP(3) WITH TIME ZONE", 3 },
		"zone mismatch":        func(c []directPathColumn) { c[4].dataType = "TIMESTAMP(6)" },
		"nvarchar":             func(c []directPathColumn) { c[1].dataType = "NVARCHAR2" },
	} {
		t.Run(name, func(t *testing.T) {
			columns := directPathTestColumns()
			mutate(columns)
			assert.Nil(t, planDirectPath(columns, record.Schema()))
		})
	}
	assert.Nil(t, planDirectPath(directPathTestColumns()[:4], record.Schema()), "column count mismatch")
}
