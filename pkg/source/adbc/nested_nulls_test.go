package adbc

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-adbc/go/adbc"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeDriver struct {
	adbc.Driver
	column arrow.Array
}

func (d fakeDriver) NewDatabase(map[string]string) (adbc.Database, error) {
	return fakeDatabase{column: d.column}, nil
}

type fakeDatabase struct {
	adbc.Database
	column arrow.Array
}

func (d fakeDatabase) Open(context.Context) (adbc.Connection, error) {
	return fakeConnection{column: d.column}, nil
}

func (fakeDatabase) Close() error { return nil }

type fakeConnection struct {
	adbc.Connection
	column arrow.Array
}

func (c fakeConnection) NewStatement() (adbc.Statement, error) {
	return fakeStatement{column: c.column}, nil
}

func (fakeConnection) Close() error { return nil }

type fakeStatement struct {
	adbc.Statement
	column arrow.Array
}

func (fakeStatement) SetSqlQuery(string) error { return nil }

func (fakeStatement) Close() error { return nil }

func (s fakeStatement) ExecuteQuery(context.Context) (array.RecordReader, int64, error) {
	schema := arrow.NewSchema([]arrow.Field{{Name: "v", Type: s.column.DataType(), Nullable: true}}, nil)
	batch := array.NewRecordBatch(schema, []arrow.Array{s.column}, int64(s.column.Len()))
	defer batch.Release()
	reader, err := array.NewRecordReader(schema, []arrow.RecordBatch{batch})
	return reader, -1, err
}

// queryColumn returns rows holding column, read through the wrapped driver and
// the real sqldriver.
func queryColumn(t *testing.T, column arrow.Array) *sql.Rows {
	t.Helper()
	connector, err := newNullSafeDriver(fakeDriver{column: column}).OpenConnector("driver=fake")
	require.NoError(t, err)
	db := sql.OpenDB(connector)
	t.Cleanup(func() { _ = db.Close() })
	rows, err := db.QueryContext(t.Context(), "SELECT v")
	require.NoError(t, err)
	return rows
}

func arrayFromJSON(t *testing.T, mem memory.Allocator, dt arrow.DataType, data string) arrow.Array {
	t.Helper()
	arr, _, err := array.FromJSON(mem, dt, strings.NewReader(data))
	require.NoError(t, err)
	return arr
}

func TestRowsToArrowBatchKeepsNestedNulls(t *testing.T) {
	t.Parallel()

	i32, str := arrow.PrimitiveTypes.Int32, arrow.BinaryTypes.String
	enum := &arrow.DictionaryType{IndexType: arrow.PrimitiveTypes.Uint8, ValueType: str}
	dec := &arrow.Decimal128Type{Precision: 38, Scale: 10}
	structA := arrow.StructOf(arrow.Field{Name: "a", Type: i32, Nullable: true})
	const ints = `[[null,1,3],[1,null,3],[1,3,null],[null],[null,null],[1,3],[],null,[0]]`

	tests := []struct {
		name   string
		source arrow.DataType
		target arrow.DataType
		data   string
		want   string
	}{
		{name: "int32 list", source: arrow.ListOf(i32), data: ints},
		{name: "large list", source: arrow.LargeListOf(i32), target: arrow.ListOf(i32), data: ints},
		{name: "list without nulls", source: arrow.ListOf(i32), data: `[[1,2],[],[0],null]`},
		{name: "uint8 list", source: arrow.ListOf(arrow.PrimitiveTypes.Uint8), target: arrow.ListOf(arrow.PrimitiveTypes.Int16), data: ints},
		{name: "uint8 list without nulls", source: arrow.ListOf(arrow.PrimitiveTypes.Uint8), target: arrow.ListOf(arrow.PrimitiveTypes.Int16), data: `[[1,255],[],[0],null]`},
		{name: "boolean list", source: arrow.ListOf(arrow.FixedWidthTypes.Boolean), data: `[[true,null,false],[null],[false],null,[]]`},
		{name: "double list", source: arrow.ListOf(arrow.PrimitiveTypes.Float64), data: `[[1.5,null,0],[null],[0],null,[]]`},
		{name: "string list", source: arrow.ListOf(str), data: `[["a",null,""],[null],[""],null,[]]`},
		{name: "binary list", source: arrow.ListOf(arrow.BinaryTypes.Binary), data: `[["AP9hYg==",null,""],[null],[""],null,[]]`},
		{name: "enum list", source: arrow.ListOf(enum), target: arrow.ListOf(str), data: `[["y",null,"x"],[null],["x"],null,[]]`},
		{name: "decimal list", source: arrow.ListOf(&arrow.Decimal128Type{Precision: 38, Scale: 10}), data: `[["1234567890123456789012345678.0123456789",null,"0"],[null],["-0.1"],null,[]]`},
		{name: "date list", source: arrow.ListOf(arrow.FixedWidthTypes.Date32), data: `[["1969-12-31",null,"2024-02-29"],[null],["1970-01-01"],null,[]]`},
		{name: "timestamp list", source: arrow.ListOf(&arrow.TimestampType{Unit: arrow.Microsecond}), data: `[["1969-12-31 23:59:59.123456",null],[null],["1970-01-01 00:00:00"],null,[]]`},
		{name: "nested list", source: arrow.ListOf(arrow.ListOf(i32)), data: `[[[1,null],null,[],[2]],[[1],[2,3]],[null],[[null]],null,[]]`},
		{name: "null inner list only", source: arrow.ListOf(arrow.ListOf(i32)), data: `[[[1,2],null],[[]],null]`},

		{
			name: "list as text", source: arrow.ListOf(i32), target: str, data: ints,
			want: `["[null,1,3]","[1,null,3]","[1,3,null]","[null]","[null,null]","[1,3]","[]",null,"[0]"]`,
		},
		{
			name: "list without nulls as text", source: arrow.ListOf(i32), target: str,
			data: `[[1,2],[],null]`, want: `["[1,2]","[]",null]`,
		},
		{
			name: "uint8 list as text", source: arrow.ListOf(arrow.PrimitiveTypes.Uint8), target: str,
			data: `[[1,null,255],[1,2],[],null]`, want: `["[1,null,255]","[1,2]","[]",null]`,
		},
		{
			name: "string list as text", source: arrow.ListOf(str), target: str,
			data: `[["a b",null,"","<\"&"],[]]`, want: `["[\"a b\",null,\"\",\"<\\\"&\"]","[]"]`,
		},
		{
			name: "nested list as text", source: arrow.ListOf(arrow.ListOf(i32)), target: str,
			data: `[[[1,null],null,[]],[[1,2],[3]]]`, want: `["[[1,null],null,[]]","[[1,2],[3]]"]`,
		},
		{
			name: "fixed-size list as text", source: arrow.FixedSizeListOf(3, i32), target: str,
			data: `[[1,null,3],[1,2,3],null,[null,null,null]]`, want: `["[1,null,3]","[1,2,3]",null,"[null,null,null]"]`,
		},
		{
			name: "list of fixed-size lists", source: arrow.ListOf(arrow.FixedSizeListOf(2, i32)), target: arrow.ListOf(str),
			data: `[[[1,null],null],[[1,2]],null]`, want: `[["[1,null]",null],["[1,2]"],null]`,
		},
		{
			name: "map as text", source: arrow.MapOf(str, i32), target: str,
			data: `[[{"key":"k","value":1},{"key":"z","value":null}],[{"key":"k","value":0}],[],null]`,
			want: `["{\"k\":1,\"z\":null}","{\"k\":0}","{}",null]`,
		},
		{
			name: "map with NaN key as text", source: arrow.MapOf(arrow.PrimitiveTypes.Float64, i32), target: str,
			data: `[[{"key":"NaN","value":7},{"key":1,"value":null}]]`, want: `["{\"1\":null,\"NaN\":7}"]`,
		},
		{
			name: "map of lists as text", source: arrow.MapOf(str, arrow.ListOf(i32)), target: str,
			data: `[[{"key":"k","value":[1,null]},{"key":"z","value":null}]]`, want: `["{\"k\":[1,null],\"z\":null}"]`,
		},
		{
			name: "list of structs as text", source: arrow.ListOf(structA), target: str,
			data: `[[{"a":1},null,{"a":null}],[{"a":0}]]`, want: `["[{\"a\":1},null,{\"a\":null}]","[{\"a\":0}]"]`,
		},
		{
			name: "list in struct as text", target: str,
			source: arrow.StructOf(arrow.Field{Name: "a", Type: arrow.ListOf(i32), Nullable: true}),
			data:   `[{"a":[1,null]},{"a":null},{"a":[0]},null]`, want: `["{\"a\":[1,null]}","{\"a\":null}","{\"a\":[0]}",null]`,
		},
		{
			name: "decimal list as text", source: arrow.ListOf(dec), target: str,
			data: `[["-1.5",null,"0"],["1234567890123456789012345678.0123456789"],[],null]`,
			want: `["[-1.5000000000,null,0.0000000000]","[1234567890123456789012345678.0123456789]","[]",null]`,
		},
		{
			name: "decimal256 list as text", source: arrow.ListOf(&arrow.Decimal256Type{Precision: 40, Scale: 2}), target: str,
			data: `[["1.5",null]]`, want: `["[1.50,null]"]`,
		},
		{
			name: "decimal256 list", source: arrow.ListOf(&arrow.Decimal256Type{Precision: 40, Scale: 2}),
			data: `[["1.5",null],["-2.25"],[],null]`,
		},
		{
			name: "fixed-size decimal list as text", source: arrow.FixedSizeListOf(2, dec), target: str,
			data: `[["1.5","2"],null]`, want: `["[1.5000000000,2.0000000000]",null]`,
		},
		{
			name: "nested decimal list", source: arrow.ListOf(arrow.ListOf(dec)), target: arrow.ListOf(arrow.ListOf(str)),
			data: `[[["1.5",null],null,[]],null]`, want: `[[["1.5000000000",null],null,[]],null]`,
		},
		{
			name: "map of decimals as text", source: arrow.MapOf(dec, dec), target: str,
			data: `[[{"key":"1.5","value":"-2"}],[{"key":"0","value":null}]]`,
			want: `["{\"1.5000000000\":-2.0000000000}","{\"0.0000000000\":null}"]`,
		},
		{
			name: "map with decimal keys as text", source: arrow.MapOf(dec, i32), target: str,
			data: `[[{"key":"1.5","value":1}]]`, want: `["{\"1.5000000000\":1}"]`,
		},
		{
			name: "struct of decimals as text", target: str,
			source: arrow.StructOf(arrow.Field{Name: "a", Type: dec, Nullable: true}, arrow.Field{Name: "b", Type: arrow.ListOf(dec), Nullable: true}),
			data:   `[{"a":"1.5","b":["2",null]},{"a":null,"b":null},null]`,
			want:   `["{\"a\":1.5000000000,\"b\":[2.0000000000,null]}","{\"a\":null,\"b\":null}",null]`,
		},
		{
			name: "NaN and infinity in structs and maps as text", target: str,
			source: arrow.StructOf(
				arrow.Field{Name: "a", Type: arrow.PrimitiveTypes.Float64, Nullable: true},
				arrow.Field{Name: "m", Type: arrow.MapOf(str, arrow.PrimitiveTypes.Float32), Nullable: true},
			),
			data: `[{"a":"NaN","m":[{"key":"k","value":"-Inf"}]},{"a":1.5,"m":null}]`,
			want: `["{\"a\":\"NaN\",\"m\":{\"k\":\"-Inf\"}}","{\"a\":1.5,\"m\":null}"]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.target == nil {
				tt.target = tt.source
			}
			if tt.want == "" {
				tt.want = tt.data
			}
			mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
			defer mem.AssertSize(t, 0)
			column := arrayFromJSON(t, mem, tt.source, tt.data)
			defer column.Release()
			want := arrayFromJSON(t, memory.DefaultAllocator, tt.target, tt.want)
			defer want.Release()

			for start := range column.Len() {
				for end := start + 1; end <= column.Len(); end++ {
					sliced := array.NewSlice(column, int64(start), int64(end))
					rows := queryColumn(t, sliced)
					sliced.Release()
					target := arrow.NewSchema([]arrow.Field{{Name: "v", Type: tt.target, Nullable: true}}, nil)
					batch, _, err := RowsToArrowBatch(rows, target, 0, 0)
					require.NoError(t, err)
					require.NoError(t, rows.Close())

					wantSlice := array.NewSlice(want, int64(start), int64(end))
					assert.True(t, array.Equal(wantSlice, batch.Column(0)), "rows %d to %d: want %v, got %v", start, end, wantSlice, batch.Column(0))
					wantSlice.Release()
					batch.Release()
				}
			}
		})
	}
}

func TestNullSafeDriverLeavesOtherValuesAlone(t *testing.T) {
	t.Parallel()

	scan := func(dt arrow.DataType, data string) (any, string) {
		column := arrayFromJSON(t, memory.DefaultAllocator, dt, data)
		defer column.Release()
		rows := queryColumn(t, column)
		defer func() { _ = rows.Close() }()
		types, err := rows.ColumnTypes()
		require.NoError(t, err)
		var value any
		require.True(t, rows.Next())
		require.NoError(t, rows.Scan(&value))
		require.NoError(t, rows.Err())
		return value, types[0].DatabaseTypeName()
	}
	list := arrow.ListOf(arrow.PrimitiveTypes.Int32)

	value, _ := scan(list, `[[1,2]]`)
	assert.Equal(t, []int32{1, 2}, value)
	value, _ = scan(arrow.BinaryTypes.String, `["a"]`)
	assert.Equal(t, "a", value)
	value, _ = scan(&arrow.Decimal128Type{Precision: 9, Scale: 3}, `["1.5"]`)
	assert.Equal(t, decimal128.FromI64(1500), value)

	_, typeName := scan(list, `[[1,null]]`)
	assert.Equal(t, list.String(), typeName, "type mapping depends on the driver's type names")
}

func TestHasNullsWithUnknownNullCount(t *testing.T) {
	t.Parallel()

	source := arrayFromJSON(t, memory.DefaultAllocator, arrow.PrimitiveTypes.Int32, `[null,1,2]`)
	defer source.Release()
	unknown := func(validity *memory.Buffer, length, offset int) arrow.Array {
		buffers := []*memory.Buffer{validity, source.Data().Buffers()[1]}
		return array.MakeFromData(array.NewData(source.DataType(), length, buffers, nil, array.UnknownNullCount, offset))
	}
	validity := source.Data().Buffers()[0]
	assert.True(t, hasNulls(unknown(validity, 3, 0)))
	assert.False(t, hasNulls(unknown(validity, 2, 1)))
	assert.False(t, hasNulls(unknown(nil, 3, 0)))
}

func TestColumnValueKeepsValuesJSONRejects(t *testing.T) {
	t.Parallel()

	text := func(v any) string {
		b := array.NewStringBuilder(memory.DefaultAllocator)
		defer b.Release()
		arrowconv.AppendValue(b, columnValue(v, arrow.BinaryTypes.String, false))
		arr := b.NewStringArray()
		defer arr.Release()
		require.False(t, arr.IsNull(0))
		return arr.Value(0)
	}
	assert.Equal(t, `["NaN","+Inf",1.5]`, text([]float64{math.NaN(), math.Inf(1), 1.5}))
	assert.Equal(t, `["10000-01-01T00:00:00Z","-0043-03-15T00:00:00Z","2024-02-29T01:02:03Z"]`, text([]time.Time{
		time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(-43, 3, 15, 0, 0, 0, 0, time.UTC),
		time.Date(2024, 2, 29, 1, 2, 3, 0, time.UTC),
	}))
}

func TestUnionKeepsNullsAndDecimalScale(t *testing.T) {
	t.Parallel()

	mem := memory.NewCheckedAllocator(memory.NewGoAllocator())
	defer mem.AssertSize(t, 0)
	codes := arrayFromJSON(t, mem, arrow.PrimitiveTypes.Int8, `[0,1,1,2,2,0]`)
	defer codes.Release()
	children := []arrow.Array{
		arrayFromJSON(t, mem, &arrow.Decimal128Type{Precision: 9, Scale: 3}, `["1.5",null,null,null,null,"-0.001"]`),
		arrayFromJSON(t, mem, arrow.PrimitiveTypes.Int32, `[null,7,null,null,null,null]`),
		arrayFromJSON(t, mem, arrow.ListOf(arrow.PrimitiveTypes.Int32), `[null,null,null,[1,null],null,null]`),
	}
	union, err := array.NewSparseUnionFromArrays(codes, children)
	require.NoError(t, err)
	defer union.Release()
	for _, child := range children {
		child.Release()
	}

	rows := queryColumn(t, union)
	target := arrow.NewSchema([]arrow.Field{{Name: "v", Type: arrow.BinaryTypes.String, Nullable: true}}, nil)
	batch, _, err := RowsToArrowBatch(rows, target, 0, 0)
	require.NoError(t, err)
	defer batch.Release()
	require.NoError(t, rows.Close())
	want := arrayFromJSON(t, memory.DefaultAllocator, arrow.BinaryTypes.String, `["1.500","7",null,"[1,null]",null,"-0.001"]`)
	defer want.Release()
	assert.True(t, array.Equal(want, batch.Column(0)), "want %v, got %v", want, batch.Column(0))
}

type optionConnection struct {
	adbc.Connection
	options map[string]string
}

func (c optionConnection) SetOption(key, value string) error {
	c.options[key] = value
	return nil
}

func TestTrackedConnectionForwardsOptions(t *testing.T) {
	t.Parallel()

	options := map[string]string{}
	require.NoError(t, trackedConnection{optionConnection{options: options}}.SetOption("k", "v"))
	assert.Equal(t, map[string]string{"k": "v"}, options)

	var adbcErr adbc.Error
	require.ErrorAs(t, trackedConnection{fakeConnection{}}.SetOption("k", "v"), &adbcErr)
	assert.Equal(t, adbc.StatusNotImplemented, adbcErr.Code)
}
