package trino

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func TestConvertSliceKeepsNullsAndValues(t *testing.T) {
	const microsPerSecond = 1_000_000
	// Inputs are the values the driver returns for array elements.
	tests := []struct {
		trinoType string
		in        [2]interface{}
		want      [2]interface{}
	}{
		{"boolean", [2]interface{}{true, false}, [2]interface{}{true, false}},
		{"tinyint", [2]interface{}{json.Number("0"), json.Number("-128")}, [2]interface{}{int64(0), int64(-128)}},
		{"bigint", [2]interface{}{json.Number("9223372036854775807"), json.Number("-9007199254740993")}, [2]interface{}{int64(math.MaxInt64), int64(-9007199254740993)}},
		{"real", [2]interface{}{json.Number("0.1"), json.Number("0.0")}, [2]interface{}{0.1, 0.0}},
		{"double", [2]interface{}{json.Number("1.5"), json.Number("1.0E100")}, [2]interface{}{1.5, 1e100}},
		{"double", [2]interface{}{"Infinity", "-Infinity"}, [2]interface{}{math.Inf(1), math.Inf(-1)}},
		{"decimal(38,18)", [2]interface{}{"12345678901234567890.123456789012345678", "-0.000000000000000001"}, [2]interface{}{"12345678901234567890.123456789012345678", "-1e-18"}},
		{"varchar", [2]interface{}{"", "null"}, [2]interface{}{"", "null"}},
		{"char(3)", [2]interface{}{"a  ", "bcd"}, [2]interface{}{"a  ", "bcd"}},
		{"varbinary", [2]interface{}{"AP8Q", ""}, [2]interface{}{[]byte{0x00, 0xff, 0x10}, []byte{}}},
		{"date", [2]interface{}{"1970-01-02", "1969-12-31"}, [2]interface{}{arrow.Date32(1), arrow.Date32(-1)}},
		{"time(6)", [2]interface{}{"00:00:01.000002", "00:01:00"}, [2]interface{}{arrow.Time64(microsPerSecond + 2), arrow.Time64(60 * microsPerSecond)}},
		{"time(12) with time zone", [2]interface{}{"00:00:01.000002999999+02:00", "00:01:00-05:30"}, [2]interface{}{arrow.Time64(microsPerSecond + 2), arrow.Time64(60 * microsPerSecond)}},
		{"timestamp(12)", [2]interface{}{"1970-01-01 00:00:01.000002999999", "1969-12-31 23:59:59.999999"}, [2]interface{}{arrow.Timestamp(microsPerSecond + 2), arrow.Timestamp(-1)}},
		{"timestamp(6) with time zone", [2]interface{}{"1970-01-01 00:00:00.000001 UTC", "1970-01-01 05:30:00 +05:30"}, [2]interface{}{arrow.Timestamp(1), arrow.Timestamp(0)}},
		{"timestamp(0) with time zone", [2]interface{}{"1970-01-01 01:00:00 Europe/Berlin", "1969-12-31 19:00:00 America/New_York"}, [2]interface{}{arrow.Timestamp(0), arrow.Timestamp(0)}},
		{"uuid", [2]interface{}{"12151fd2-7586-11e9-8f9e-2a86e4085a59", "00000000-0000-0000-0000-000000000000"}, [2]interface{}{"12151fd2-7586-11e9-8f9e-2a86e4085a59", "00000000-0000-0000-0000-000000000000"}},
		{"json", [2]interface{}{`{"a":[1,null]}`, "null"}, [2]interface{}{`{"a":[1,null]}`, "null"}},
		{"ipaddress", [2]interface{}{"10.0.0.1", "2001:db8::1"}, [2]interface{}{"10.0.0.1", "2001:db8::1"}},
		{"interval day to second", [2]interface{}{"1 00:00:00.000", "0 00:00:02.000"}, [2]interface{}{"1 00:00:00.000", "0 00:00:02.000"}},
		{"map(varchar, integer)", [2]interface{}{map[string]interface{}{"a": json.Number("1"), "b": nil}, map[string]interface{}{}}, [2]interface{}{`{"a":1,"b":null}`, "{}"}},
		{"row(x integer, y varchar)", [2]interface{}{[]interface{}{json.Number("1"), nil}, []interface{}{nil, "b c"}}, [2]interface{}{"[1,null]", `[null,"b c"]`}},
	}

	for _, tt := range tests {
		t.Run(tt.trinoType, func(t *testing.T) {
			a, b := tt.in[0], tt.in[1]
			wantA, wantB := tt.want[0], tt.want[1]
			cases := []struct{ in, want []interface{} }{
				{[]interface{}{nil, a, b}, []interface{}{nil, wantA, wantB}},
				{[]interface{}{a, nil, b}, []interface{}{wantA, nil, wantB}},
				{[]interface{}{a, b, nil}, []interface{}{wantA, wantB, nil}},
				{[]interface{}{nil}, []interface{}{nil}},
				{[]interface{}{a, b}, []interface{}{wantA, wantB}},
				{[]interface{}{}, []interface{}{}},
			}
			col := columnOf("array(" + tt.trinoType + ")")
			for _, c := range cases {
				converted, err := convertSlice(c.in, col.ArrayType)
				require.NoError(t, err)
				list := buildArray(t, col, converted).(*array.List)
				require.True(t, list.IsValid(0))
				require.Equal(t, c.want, elements(list.ListValues()))
			}
		})
	}
}

func TestConvertSliceNaN(t *testing.T) {
	col := columnOf("array(double)")
	converted, err := convertSlice([]interface{}{"NaN", nil}, col.ArrayType)
	require.NoError(t, err)
	values := buildArray(t, col, converted).(*array.List).ListValues().(*array.Float64)
	require.True(t, math.IsNaN(values.Value(0)))
	require.True(t, values.IsNull(1))
}

func TestConvertSliceRejectsUnreadableElements(t *testing.T) {
	for elemType, value := range map[schema.DataType]string{
		schema.TypeBinary:      "not base64!",
		schema.TypeDate:        "+10000-01-01",
		schema.TypeTimestamp:   "+10000-01-01 00:00:00",
		schema.TypeTimestampTZ: "2026-01-01 00:00:00 No/Such_Zone",
	} {
		_, err := convertSlice([]interface{}{nil, value}, elemType)
		require.ErrorContains(t, err, value)
	}
}

func TestConvertValueNestedNulls(t *testing.T) {
	one, three := json.Number("1"), json.Number("3")
	tests := []struct {
		trinoType string
		in        interface{}
		want      string
	}{
		{"array(array(integer))", []interface{}{[]interface{}{one, nil, three}, nil, []interface{}{}}, `[["1",null,"3"],null,[]]`},
		{"map(varchar, integer)", map[string]interface{}{"a": one, "b": nil}, `"{\"a\":1,\"b\":null}"`},
		{"row(x integer, y varchar, z array(integer))", []interface{}{one, nil, []interface{}{nil, three}}, `"[1,null,[null,3]]"`},
	}
	for _, tt := range tests {
		t.Run(tt.trinoType, func(t *testing.T) {
			col := columnOf(tt.trinoType)
			converted, err := convertValue(tt.in, col)
			require.NoError(t, err)
			got, err := json.Marshal(buildArray(t, col, converted))
			require.NoError(t, err)
			require.JSONEq(t, "["+tt.want+"]", string(got))
		})
	}
}

func columnOf(trinoType string) schema.Column {
	dataType, precision, scale, arrayType := MapTrinoToDataType(trinoType)
	return schema.Column{Name: "c", DataType: dataType, Precision: precision, Scale: scale, ArrayType: arrayType}
}

func buildArray(t *testing.T, col schema.Column, val interface{}) arrow.Array {
	t.Helper()
	builder := array.NewBuilder(memory.NewGoAllocator(), schema.DataTypeToArrowType(col))
	defer builder.Release()
	arrowconv.AppendValue(builder, val)
	return builder.NewArray()
}

func elements(arr arrow.Array) []interface{} {
	if ext, ok := arr.(array.ExtensionArray); ok {
		arr = ext.Storage()
	}
	out := make([]interface{}, arr.Len())
	for i := range out {
		if arr.IsNull(i) {
			continue
		}
		switch a := arr.(type) {
		case *array.Boolean:
			out[i] = a.Value(i)
		case *array.Int64:
			out[i] = a.Value(i)
		case *array.Float64:
			out[i] = a.Value(i)
		case *array.Binary:
			out[i] = a.Value(i)
		case *array.Date32:
			out[i] = a.Value(i)
		case *array.Time64:
			out[i] = a.Value(i)
		case *array.Timestamp:
			out[i] = a.Value(i)
		default:
			out[i] = arr.ValueStr(i)
		}
	}
	return out
}
