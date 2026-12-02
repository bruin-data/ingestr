package omnigraph

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
)

const dateTimeLayout = "2006-01-02T15:04:05.000Z"

// Column maps a property to an ingestr column. Blob has no mapping.
func Column(p Property) (schema.Column, bool) {
	c := schema.Column{Name: p.Name, Nullable: p.Nullable}
	switch p.Type.Kind {
	case KString, KEnum:
		c.DataType = schema.TypeString
	case KBool:
		c.DataType = schema.TypeBoolean
	case KI32:
		c.DataType = schema.TypeInt32
	case KI64:
		c.DataType = schema.TypeInt64
	case KU32:
		c.DataType, c.Unsigned = schema.TypeInt64, true
	case KU64:
		c.DataType, c.Unsigned, c.Precision = schema.TypeDecimal, true, 20
	case KF32:
		c.DataType = schema.TypeFloat32
	case KF64:
		c.DataType = schema.TypeFloat64
	case KDate:
		c.DataType = schema.TypeDate
	case KDateTime:
		c.DataType = schema.TypeTimestampTZ
	case KVector:
		c.DataType, c.ArrayType = schema.TypeArray, schema.TypeFloat32
	case KList:
		el, ok := Column(Property{Type: *p.Type.Elem})
		if !ok {
			return c, false
		}
		c.DataType, c.ArrayType, c.Precision = schema.TypeArray, el.DataType, el.Precision
	default:
		return c, false
	}
	return c, true
}

// TableSchema is the ingestr view of a node or edge type: one column per
// property, and for an edge the endpoint columns _from and _to first. Blob
// properties are not part of an entity row and are left out.
func TableSchema(t *Type) *schema.TableSchema {
	ts := &schema.TableSchema{Name: t.Name}
	if t.IsEdge {
		ts.Columns = append(ts.Columns,
			schema.Column{Name: EdgeFrom, DataType: schema.TypeString},
			schema.Column{Name: EdgeTo, DataType: schema.TypeString})
	}
	for _, p := range t.Props {
		if c, ok := Column(p); ok {
			ts.Columns = append(ts.Columns, c)
		}
	}
	ts.PrimaryKeys = PrimaryKeys(t)
	for i := range ts.Columns {
		for _, k := range ts.PrimaryKeys {
			if ts.Columns[i].Name == k {
				ts.Columns[i].IsPrimaryKey = true
				ts.Columns[i].Nullable = false
			}
		}
	}
	return ts
}

// PrimaryKeys is the column list that identifies a row of the type.
func PrimaryKeys(t *Type) []string {
	if !t.Keyed() {
		return nil
	}
	var out []string
	for _, k := range t.Key {
		switch k {
		case "@src":
			out = append(out, EdgeFrom)
		case "@dst":
			out = append(out, EdgeTo)
		default:
			out = append(out, k)
		}
	}
	return out
}

// Encode converts one Arrow cell to the JSON value Omnigraph expects for the
// property type. A nil result means null.
func Encode(arr arrow.Array, i int, pt PropType) (any, error) {
	if arr.IsNull(i) {
		return nil, nil
	}
	switch pt.Kind {
	case KString, KEnum:
		return stringValue(arr, i)
	case KBool:
		if a, ok := arr.(*array.Boolean); ok {
			return a.Value(i), nil
		}
	case KI32, KI64, KU32, KU64:
		n, err := integerValue(arr, i)
		if err != nil {
			return nil, err
		}
		if err := checkRange(pt.Kind, n); err != nil {
			return nil, err
		}
		return json.Number(n.String()), nil
	case KF32, KF64:
		f, err := floatValue(arr, i)
		if err != nil {
			return nil, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("%v cannot be stored as JSON", f)
		}
		if pt.Kind == KF32 {
			return json.Number(strconv.FormatFloat(f, 'g', -1, 32)), nil
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	case KDate:
		t, err := timeValue(arr, i)
		if err != nil {
			return nil, err
		}
		return t.UTC().Format("2006-01-02"), nil
	case KDateTime:
		t, err := timeValue(arr, i)
		if err != nil {
			return nil, err
		}
		return t.UTC().Truncate(time.Millisecond).Format(dateTimeLayout), nil
	case KVector, KList:
		return listValue(arr, i, pt)
	case KBlob:
		return nil, fmt.Errorf("Blob properties are not supported by the ingestr connector")
	}
	return nil, fmt.Errorf("cannot write Arrow type %s to a %s property", arr.DataType(), pt)
}

func checkRange(k Kind, n *big.Int) error {
	lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
	var hiBig *big.Int
	switch k {
	case KI32:
		lo, hi = math.MinInt32, math.MaxInt32
	case KU32:
		lo, hi = 0, math.MaxUint32
	case KU64:
		lo = 0
		hiBig = new(big.Int).SetUint64(math.MaxUint64)
	}
	if hiBig == nil {
		hiBig = big.NewInt(hi)
	}
	if n.Cmp(big.NewInt(lo)) < 0 || n.Cmp(hiBig) > 0 {
		return fmt.Errorf("value %s is outside the range of %s", n, k)
	}
	return nil
}

func stringValue(arr arrow.Array, i int) (any, error) {
	switch a := arr.(type) {
	case *array.String:
		return a.Value(i), nil
	case *array.LargeString:
		return a.Value(i), nil
	case array.ExtensionArray:
		return stringValue(a.Storage(), i)
	}
	if n, err := integerValue(arr, i); err == nil {
		return n.String(), nil
	}
	if f, err := floatValue(arr, i); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64), nil
	}
	if a, ok := arr.(*array.Boolean); ok {
		return strconv.FormatBool(a.Value(i)), nil
	}
	if t, err := timeValue(arr, i); err == nil {
		return t.UTC().Format(time.RFC3339Nano), nil
	}
	return nil, fmt.Errorf("cannot convert Arrow type %s to a string property", arr.DataType())
}

func integerValue(arr arrow.Array, i int) (*big.Int, error) {
	switch a := arr.(type) {
	case *array.Int8:
		return big.NewInt(int64(a.Value(i))), nil
	case *array.Int16:
		return big.NewInt(int64(a.Value(i))), nil
	case *array.Int32:
		return big.NewInt(int64(a.Value(i))), nil
	case *array.Int64:
		return big.NewInt(a.Value(i)), nil
	case *array.Uint8:
		return new(big.Int).SetUint64(uint64(a.Value(i))), nil
	case *array.Uint16:
		return new(big.Int).SetUint64(uint64(a.Value(i))), nil
	case *array.Uint32:
		return new(big.Int).SetUint64(uint64(a.Value(i))), nil
	case *array.Uint64:
		return new(big.Int).SetUint64(a.Value(i)), nil
	case *array.Decimal128:
		dt := a.DataType().(*arrow.Decimal128Type)
		if dt.Scale != 0 {
			return nil, fmt.Errorf("decimal with scale %d is not an integer", dt.Scale)
		}
		return a.Value(i).BigInt(), nil
	case *array.String:
		n, ok := new(big.Int).SetString(strings.TrimSpace(a.Value(i)), 10)
		if !ok {
			return nil, fmt.Errorf("%q is not an integer", a.Value(i))
		}
		return n, nil
	}
	return nil, fmt.Errorf("Arrow type %s is not an integer", arr.DataType())
}

func floatValue(arr arrow.Array, i int) (float64, error) {
	switch a := arr.(type) {
	case *array.Float32:
		return float64(a.Value(i)), nil
	case *array.Float64:
		return a.Value(i), nil
	case *array.Decimal128:
		return a.Value(i).ToFloat64(a.DataType().(*arrow.Decimal128Type).Scale), nil
	case *array.String:
		return strconv.ParseFloat(strings.TrimSpace(a.Value(i)), 64)
	}
	if n, err := integerValue(arr, i); err == nil {
		f, _ := new(big.Float).SetInt(n).Float64()
		return f, nil
	}
	return 0, fmt.Errorf("Arrow type %s is not a number", arr.DataType())
}

func timeValue(arr arrow.Array, i int) (time.Time, error) {
	switch a := arr.(type) {
	case *array.Timestamp:
		return a.Value(i).ToTime(a.DataType().(*arrow.TimestampType).Unit), nil
	case *array.Date32:
		return a.Value(i).ToTime(), nil
	case *array.Date64:
		return a.Value(i).ToTime(), nil
	case *array.String:
		for _, l := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02"} {
			if t, err := time.Parse(l, a.Value(i)); err == nil {
				return t, nil
			}
		}
		return time.Time{}, fmt.Errorf("%q is not a timestamp", a.Value(i))
	}
	return time.Time{}, fmt.Errorf("Arrow type %s is not a date or timestamp", arr.DataType())
}

func listValue(arr arrow.Array, i int, pt PropType) (any, error) {
	if ext, ok := arr.(array.ExtensionArray); ok && ext.ExtensionType().ExtensionName() == schema.JSONExtensionName {
		return jsonList(ext.Storage(), i, pt)
	}
	var (
		values arrow.Array
		start  int
		end    int
	)
	switch a := arr.(type) {
	case *array.List:
		s, e := a.ValueOffsets(i)
		values, start, end = a.ListValues(), int(s), int(e)
	case *array.LargeList:
		s, e := a.ValueOffsets(i)
		values, start, end = a.ListValues(), int(s), int(e)
	case *array.FixedSizeList:
		n := int(a.DataType().(*arrow.FixedSizeListType).Len())
		values, start, end = a.ListValues(), i*n, (i+1)*n
	default:
		return nil, fmt.Errorf("Arrow type %s is not a list", arr.DataType())
	}
	elem := PropType{Kind: KF32}
	if pt.Kind == KList {
		elem = *pt.Elem
	}
	if pt.Kind == KVector && end-start != pt.Dim {
		return nil, fmt.Errorf("vector has %d values, the property is Vector(%d)", end-start, pt.Dim)
	}
	out := make([]any, 0, end-start)
	for j := start; j < end; j++ {
		v, err := Encode(values, j, elem)
		if err != nil {
			return nil, err
		}
		if v == nil {
			return nil, fmt.Errorf("lists cannot hold null elements")
		}
		out = append(out, v)
	}
	return out, nil
}

// Decode converts one JSON value of the given property type to the Go value
// the ingestr Arrow builders accept. A nil result means null.
func Decode(raw json.RawMessage, pt PropType) (any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	switch pt.Kind {
	case KString, KEnum:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return s, nil
	case KBool:
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		return b, nil
	case KI32, KI64, KU32:
		n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s is not an integer", raw)
		}
		return n, nil
	case KU64:
		n, ok := new(big.Int).SetString(strings.TrimSpace(string(raw)), 10)
		if !ok {
			return nil, fmt.Errorf("%s is not an integer", raw)
		}
		return n.String(), nil
	case KF32, KF64:
		f, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
		if err != nil {
			return nil, fmt.Errorf("%s is not a number", raw)
		}
		return f, nil
	case KDate:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			var n int64
			if json.Unmarshal(raw, &n) == nil {
				return time.Unix(n*86400, 0).UTC(), nil
			}
			return nil, err
		}
		return time.Parse("2006-01-02", s)
	case KDateTime:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999"} {
			if t, err := time.ParseInLocation(l, s, time.UTC); err == nil {
				return t, nil
			}
		}
		return nil, fmt.Errorf("%q is not a timestamp", s)
	case KVector, KList:
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, err
		}
		elem := PropType{Kind: KF32}
		if pt.Kind == KList {
			elem = *pt.Elem
		}
		out := make([]any, len(items))
		for i, it := range items {
			v, err := Decode(it, elem)
			if err != nil {
				return nil, err
			}
			out[i] = v
		}
		return out, nil
	}
	return nil, fmt.Errorf("unsupported property type %s", pt)
}

// FormatBound renders a time as an Omnigraph literal for the property type.
func FormatBound(t time.Time, k Kind) string {
	if k == KDate {
		return t.UTC().Format("2006-01-02")
	}
	return t.UTC().Truncate(time.Millisecond).Format(dateTimeLayout)
}

// jsonList reads a list written as a JSON array by a schema-less source.
func jsonList(arr arrow.Array, i int, pt PropType) (any, error) {
	text, err := stringValue(arr, i)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(text.(string)))
	dec.UseNumber()
	var items []any
	if err := dec.Decode(&items); err != nil {
		return nil, fmt.Errorf("value is not a JSON array: %w", err)
	}
	if pt.Kind == KVector && len(items) != pt.Dim {
		return nil, fmt.Errorf("vector has %d values, the property is Vector(%d)", len(items), pt.Dim)
	}
	elem := PropType{Kind: KF32}
	if pt.Kind == KList {
		elem = *pt.Elem
	}
	for _, it := range items {
		switch it.(type) {
		case json.Number:
			if elem.Kind == KString || elem.Kind == KBool || elem.Kind == KEnum {
				return nil, fmt.Errorf("list element %v is a number, the property is %s", it, pt)
			}
		case string:
			if elem.Kind != KString && elem.Kind != KEnum && elem.Kind != KDate && elem.Kind != KDateTime {
				return nil, fmt.Errorf("list element %v is a string, the property is %s", it, pt)
			}
		case bool:
			if elem.Kind != KBool {
				return nil, fmt.Errorf("list element %v is a bool, the property is %s", it, pt)
			}
		default:
			return nil, fmt.Errorf("lists cannot hold %T elements", it)
		}
	}
	return items, nil
}
