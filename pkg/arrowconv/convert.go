package arrowconv

import (
	"bytes"
	"encoding"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/decimal256"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/araddon/dateparse"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/shopspring/decimal"
)

// ItemsToArrowRecordWithSchema builds an Arrow RecordBatch from items and a given schema,
// excluding any columns specified in excludeColumns. Additional fields are included as unknown
// without per-item type inference.
func ItemsToArrowRecordWithSchema(items []map[string]interface{}, cols []schema.Column, excludeColumns []string) (arrow.RecordBatch, error) {
	excludeMap := make(map[string]bool)
	for _, col := range excludeColumns {
		excludeMap[strings.ToLower(col)] = true
	}

	fieldOrder := make([]string, 0, len(cols))
	fieldTypes := make(map[string]arrow.DataType)
	fieldNullable := make(map[string]bool)
	baseColumns := make(map[string]bool)

	for _, col := range cols {
		if excludeMap[strings.ToLower(col.Name)] {
			continue
		}
		fieldOrder = append(fieldOrder, col.Name)
		fieldTypes[col.Name] = schema.DataTypeToArrowType(col)
		fieldNullable[col.Name] = col.Nullable
		baseColumns[col.Name] = true
	}

	for _, item := range items {
		keys := make([]string, 0, len(item))
		for key := range item {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		for _, key := range keys {
			if excludeMap[strings.ToLower(key)] {
				continue
			}
			if baseColumns[key] {
				continue
			}
			if _, ok := fieldTypes[key]; ok {
				continue
			}
			fieldOrder = append(fieldOrder, key)
			fieldTypes[key] = schema.UnknownArrowType
			fieldNullable[key] = true
		}
	}

	if len(fieldOrder) == 0 {
		emptySchema := arrow.NewSchema([]arrow.Field{}, nil)
		return array.NewRecordBatch(emptySchema, []arrow.Array{}, 0), nil
	}

	fields := make([]arrow.Field, len(fieldOrder))
	for i, name := range fieldOrder {
		fields[i] = arrow.Field{
			Name:     name,
			Type:     fieldTypes[name],
			Nullable: fieldNullable[name],
		}
	}

	arrowSchema := arrow.NewSchema(fields, nil)

	mem := memory.NewGoAllocator()
	builders := make([]array.Builder, len(fieldOrder))
	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
	}

	for _, item := range items {
		for i, name := range fieldOrder {
			val, exists := item[name]
			if !exists || val == nil {
				builders[i].AppendNull()
				continue
			}
			AppendValue(builders[i], val)
		}
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
	}

	record := array.NewRecordBatch(arrowSchema, arrays, int64(len(items)))

	for _, arr := range arrays {
		arr.Release()
	}

	return record, nil
}

func IsJSONType(dt arrow.DataType) bool {
	if dt.ID() != arrow.EXTENSION {
		return false
	}
	ext, ok := dt.(arrow.ExtensionType)
	if !ok {
		return false
	}
	return ext.ExtensionName() == schema.JSONExtensionName
}

func IsNumeric(dt arrow.DataType) bool {
	switch dt.ID() {
	case arrow.INT8, arrow.INT16, arrow.INT32, arrow.INT64,
		arrow.UINT8, arrow.UINT16, arrow.UINT32, arrow.UINT64,
		arrow.FLOAT16, arrow.FLOAT32, arrow.FLOAT64:
		return true
	default:
		return false
	}
}

func IsFloat(dt arrow.DataType) bool {
	switch dt.ID() {
	case arrow.FLOAT16, arrow.FLOAT32, arrow.FLOAT64:
		return true
	default:
		return false
	}
}

// appendInt8/appendInt16/appendInt32 narrow an int64 into a fixed-width
// builder, appending a null instead of silently truncating out-of-range values.
func appendInt8(b *array.Int8Builder, i int64) {
	if i >= math.MinInt8 && i <= math.MaxInt8 {
		b.Append(int8(i))
	} else {
		b.AppendNull()
	}
}

func appendInt16(b *array.Int16Builder, i int64) {
	if i >= math.MinInt16 && i <= math.MaxInt16 {
		b.Append(int16(i))
	} else {
		b.AppendNull()
	}
}

func appendInt32(b *array.Int32Builder, i int64) {
	if i >= math.MinInt32 && i <= math.MaxInt32 {
		b.Append(int32(i))
	} else {
		b.AppendNull()
	}
}

// Decimal is an exact decimal that keeps its scale, which decimal128.Num and
// decimal256.Num leave out, so that it can be written as JSON or text.
type Decimal[N interface{ ToString(scale int32) string }] struct {
	Num   N
	Scale int32
}

func (d Decimal[N]) String() string {
	return d.Num.ToString(d.Scale)
}

func (d Decimal[N]) MarshalJSON() ([]byte, error) {
	return []byte(d.String()), nil
}

func AppendValue(builder array.Builder, val interface{}) {
	if val == nil {
		builder.AppendNull()
		return
	}

	switch b := builder.(type) {
	case *array.BooleanBuilder:
		switch v := val.(type) {
		case bool:
			b.Append(v)
		case float64:
			b.Append(v != 0)
		case int64:
			b.Append(v != 0)
		case int:
			b.Append(v != 0)
		case uint8:
			b.Append(v != 0)
		case string:
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "1", "t", "true", "yes", "y", "on":
				b.Append(true)
			case "0", "f", "false", "no", "n", "off", "":
				b.Append(false)
			default:
				b.AppendNull()
			}
		case json.Number:
			if i, err := v.Int64(); err == nil {
				b.Append(i != 0)
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Int8Builder:
		switch v := val.(type) {
		case int8:
			b.Append(v)
		case int16:
			appendInt8(b, int64(v))
		case int32:
			appendInt8(b, int64(v))
		case int64:
			appendInt8(b, v)
		case int:
			appendInt8(b, int64(v))
		case float64:
			if v >= math.MinInt8 && v <= math.MaxInt8 {
				b.Append(int8(v))
			} else {
				b.AppendNull()
			}
		case uint8:
			appendInt8(b, int64(v))
		case string:
			if i, err := strconv.ParseInt(v, 10, 8); err == nil {
				b.Append(int8(i))
			} else {
				b.AppendNull()
			}
		case json.Number:
			if i, err := v.Int64(); err == nil {
				appendInt8(b, i)
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Int16Builder:
		switch v := val.(type) {
		case int16:
			b.Append(v)
		case int32:
			appendInt16(b, int64(v))
		case int64:
			appendInt16(b, v)
		case int:
			appendInt16(b, int64(v))
		case float64:
			if v >= math.MinInt16 && v <= math.MaxInt16 {
				b.Append(int16(v))
			} else {
				b.AppendNull()
			}
		case uint8:
			b.Append(int16(v))
		case uint16:
			appendInt16(b, int64(v))
		case int8:
			b.Append(int16(v))
		case string:
			if i, err := strconv.ParseInt(v, 10, 16); err == nil {
				b.Append(int16(i))
			} else {
				b.AppendNull()
			}
		case json.Number:
			if i, err := v.Int64(); err == nil {
				appendInt16(b, i)
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Int32Builder:
		switch v := val.(type) {
		case int32:
			b.Append(v)
		case int:
			appendInt32(b, int64(v))
		case int64:
			appendInt32(b, v)
		case int8:
			b.Append(int32(v))
		case int16:
			b.Append(int32(v))
		case uint8:
			b.Append(int32(v))
		case uint16:
			b.Append(int32(v))
		case uint32:
			appendInt32(b, int64(v))
		case float64:
			if v >= math.MinInt32 && v <= math.MaxInt32 {
				b.Append(int32(v))
			} else {
				b.AppendNull()
			}
		case string:
			if i, err := strconv.ParseInt(v, 10, 32); err == nil {
				b.Append(int32(i))
			} else {
				b.AppendNull()
			}
		case json.Number:
			if i, err := v.Int64(); err == nil {
				appendInt32(b, i)
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Int64Builder:
		switch v := val.(type) {
		case float64:
			b.Append(int64(v))
		case int64:
			b.Append(v)
		case int:
			b.Append(int64(v))
		case int32:
			b.Append(int64(v))
		case int16:
			b.Append(int64(v))
		case int8:
			b.Append(int64(v))
		case uint8:
			b.Append(int64(v))
		case uint16:
			b.Append(int64(v))
		case uint32:
			b.Append(int64(v))
		case uint64:
			if v <= math.MaxInt64 {
				b.Append(int64(v))
			} else {
				b.AppendNull()
			}
		case string:
			if i, err := strconv.ParseInt(v, 10, 64); err == nil {
				b.Append(i)
			} else if f, err := strconv.ParseFloat(v, 64); err == nil {
				b.Append(int64(f))
			} else {
				b.AppendNull()
			}
		case json.Number:
			if i, err := v.Int64(); err == nil {
				b.Append(i)
			} else {
				b.AppendNull()
			}
		case []interface{}:
			if len(v) == 1 {
				AppendValue(b, v[0])
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Float32Builder:
		switch v := val.(type) {
		case float32:
			b.Append(v)
		case float64:
			b.Append(float32(v))
		case int:
			b.Append(float32(v))
		case int32:
			b.Append(float32(v))
		case int64:
			b.Append(float32(v))
		case string:
			if f, err := strconv.ParseFloat(v, 32); err == nil {
				b.Append(float32(f))
			} else {
				b.AppendNull()
			}
		case json.Number:
			if f, err := v.Float64(); err == nil {
				b.Append(float32(f))
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Float64Builder:
		switch v := val.(type) {
		case float64:
			b.Append(v)
		case int64:
			b.Append(float64(v))
		case int:
			b.Append(float64(v))
		case int32:
			b.Append(float64(v))
		case float32:
			b.Append(float64(v))
		case string:
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				b.Append(f)
			} else {
				b.AppendNull()
			}
		case json.Number:
			if f, err := v.Float64(); err == nil {
				b.Append(f)
			} else {
				b.AppendNull()
			}
		case []interface{}:
			if len(v) == 1 {
				AppendValue(b, v[0])
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.StringBuilder:
		switch v := val.(type) {
		case string:
			b.Append(v)
		case []byte:
			b.Append(string(v))
		case map[string]interface{}:
			jsonBytes, err := marshalJSON(v)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(string(jsonBytes))
			}
		case []interface{}:
			jsonBytes, err := marshalJSON(v)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(string(jsonBytes))
			}
		case float64:
			b.Append(strconv.FormatFloat(v, 'f', -1, 64))
		case bool:
			if v {
				b.Append("True")
			} else {
				b.Append("False")
			}
		default:
			b.Append(fmt.Sprintf("%v", v))
		}

	case *array.BinaryBuilder:
		switch v := val.(type) {
		case []byte:
			b.Append(v)
		case string:
			b.Append([]byte(v))
		default:
			b.AppendNull()
		}

	case *array.ExtensionBuilder:
		extType, ok := b.Type().(arrow.ExtensionType)
		if !ok {
			b.AppendNull()
			return
		}
		sb, ok := b.StorageBuilder().(*array.StringBuilder)
		if !ok {
			b.AppendNull()
			return
		}
		switch extType.ExtensionName() {
		case schema.JSONExtensionName:
			AppendJSONStringValue(sb, val)
		case schema.UnknownExtensionName:
			AppendUnknownValue(sb, val)
		default:
			b.AppendNull()
		}

	case *array.Date32Builder:
		switch v := val.(type) {
		case time.Time:
			b.Append(arrow.Date32FromTime(v))
		case *time.Time:
			if v != nil {
				b.Append(arrow.Date32FromTime(*v))
			} else {
				b.AppendNull()
			}
		case string:
			if t, err := time.Parse("2006-01-02", v); err == nil {
				b.Append(arrow.Date32FromTime(t))
			} else if t, err := dateparse.ParseAny(v); err == nil {
				b.Append(arrow.Date32FromTime(t))
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.TimestampBuilder:
		switch v := val.(type) {
		case time.Time:
			b.Append(arrow.Timestamp(v.UnixMicro()))
		case *time.Time:
			if v != nil {
				b.Append(arrow.Timestamp(v.UnixMicro()))
			} else {
				b.AppendNull()
			}
		case float64:
			b.Append(arrow.Timestamp(unixFloatToMicroseconds(v)))
		case int64:
			b.Append(arrow.Timestamp(UnixToMicroseconds(v)))
		case int:
			b.Append(arrow.Timestamp(UnixToMicroseconds(int64(v))))
		case json.Number:
			if i, err := v.Int64(); err == nil {
				b.Append(arrow.Timestamp(UnixToMicroseconds(i)))
			} else if f, err := v.Float64(); err == nil {
				b.Append(arrow.Timestamp(unixFloatToMicroseconds(f)))
			} else {
				b.AppendNull()
			}
		case string:
			if t, err := dateparse.ParseAny(v); err == nil {
				b.Append(arrow.Timestamp(t.UnixMicro()))
			} else if usec, ok := epochStringToMicroseconds(v); ok {
				b.Append(arrow.Timestamp(usec))
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Time64Builder:
		switch v := val.(type) {
		case time.Time:
			micros := int64(v.Hour())*3600000000 + int64(v.Minute())*60000000 + int64(v.Second())*1000000 + int64(v.Nanosecond())/1000
			b.Append(arrow.Time64(micros))
		case *time.Time:
			if v != nil {
				micros := int64(v.Hour())*3600000000 + int64(v.Minute())*60000000 + int64(v.Second())*1000000 + int64(v.Nanosecond())/1000
				b.Append(arrow.Time64(micros))
			} else {
				b.AppendNull()
			}
		case string:
			if t, err := time.Parse("15:04:05", v); err == nil {
				micros := int64(t.Hour())*3600000000 + int64(t.Minute())*60000000 + int64(t.Second())*1000000
				b.Append(arrow.Time64(micros))
			} else if t, err := time.Parse("15:04:05.999999", v); err == nil {
				micros := int64(t.Hour())*3600000000 + int64(t.Minute())*60000000 + int64(t.Second())*1000000 + int64(t.Nanosecond())/1000
				b.Append(arrow.Time64(micros))
			} else if t, err := dateparse.ParseAny(v); err == nil {
				micros := int64(t.Hour())*3600000000 + int64(t.Minute())*60000000 + int64(t.Second())*1000000 + int64(t.Nanosecond())/1000
				b.Append(arrow.Time64(micros))
			} else {
				b.AppendNull()
			}
		default:
			b.AppendNull()
		}

	case *array.Decimal128Builder:
		dt, ok := builder.Type().(*arrow.Decimal128Type)
		if !ok {
			b.AppendNull()
			return
		}
		switch v := val.(type) {
		case decimal128.Num:
			b.Append(v)
		case Decimal[decimal128.Num]:
			if v.Scale == dt.Scale {
				b.Append(v.Num)
			} else {
				AppendValue(b, v.String())
			}
		case decimal.Decimal:
			num, err := decimal128.FromString(v.String(), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case string:
			v = strings.TrimSpace(v)
			if v == "" {
				b.AppendNull()
			} else if num, ok := parseDecimal128Fast(v, dt.Precision, dt.Scale); ok {
				b.Append(num)
			} else {
				// decimal128.FromString rounds through a binary float and
				// misrounds exact halves; scale exactly instead.
				if bi, ok := ScaledDecimal(v, dt.Scale); ok {
					appendBigIntDecimal128(b, bi)
				} else {
					b.AppendNull()
				}
			}
		case float64:
			str := strconv.FormatFloat(v, 'f', -1, 64)
			num, err := decimal128.FromString(str, dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case int64:
			num, err := decimal128.FromString(strconv.FormatInt(v, 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case int:
			num, err := decimal128.FromString(strconv.FormatInt(int64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case int8:
			num, err := decimal128.FromString(strconv.FormatInt(int64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case int16:
			num, err := decimal128.FromString(strconv.FormatInt(int64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case int32:
			num, err := decimal128.FromString(strconv.FormatInt(int64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case uint8:
			num, err := decimal128.FromString(strconv.FormatUint(uint64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case uint16:
			num, err := decimal128.FromString(strconv.FormatUint(uint64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case uint32:
			num, err := decimal128.FromString(strconv.FormatUint(uint64(v), 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case uint64:
			num, err := decimal128.FromString(strconv.FormatUint(v, 10), dt.Precision, dt.Scale)
			if err != nil {
				b.AppendNull()
			} else {
				b.Append(num)
			}
		case []byte:
			if num, ok := ParseDecimal128BytesFast(v, dt.Precision, dt.Scale); ok {
				b.Append(num)
			} else {
				AppendValue(b, string(v))
			}
		case *big.Int:
			appendBigIntDecimal128(b, v)
		case json.Number:
			AppendValue(b, string(v))
		default:
			b.AppendNull()
		}

	case *array.Decimal256Builder:
		dt, ok := builder.Type().(*arrow.Decimal256Type)
		if !ok {
			b.AppendNull()
			return
		}
		appendDecimal256 := func(s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				b.AppendNull()
				return
			}
			if bi, ok := ScaledDecimal(s, dt.Scale); ok && bi.BitLen() <= 255 {
				b.Append(decimal256.FromBigInt(bi))
			} else {
				b.AppendNull()
			}
		}
		switch v := val.(type) {
		case decimal256.Num:
			b.Append(v)
		case decimal128.Num:
			b.Append(decimal256.FromBigInt(v.BigInt()))
		case Decimal[decimal128.Num]:
			appendDecimal256(v.String())
		case Decimal[decimal256.Num]:
			if v.Scale == dt.Scale {
				b.Append(v.Num)
			} else {
				appendDecimal256(v.String())
			}
		case decimal.Decimal:
			appendDecimal256(v.String())
		case string:
			appendDecimal256(v)
		case []byte:
			appendDecimal256(string(v))
		case json.Number:
			appendDecimal256(string(v))
		case float64:
			appendDecimal256(strconv.FormatFloat(v, 'f', -1, 64))
		case int64:
			appendDecimal256(strconv.FormatInt(v, 10))
		case int:
			appendDecimal256(strconv.FormatInt(int64(v), 10))
		case int8:
			appendDecimal256(strconv.FormatInt(int64(v), 10))
		case int16:
			appendDecimal256(strconv.FormatInt(int64(v), 10))
		case int32:
			appendDecimal256(strconv.FormatInt(int64(v), 10))
		case uint8:
			appendDecimal256(strconv.FormatUint(uint64(v), 10))
		case uint16:
			appendDecimal256(strconv.FormatUint(uint64(v), 10))
		case uint32:
			appendDecimal256(strconv.FormatUint(uint64(v), 10))
		case uint64:
			appendDecimal256(strconv.FormatUint(v, 10))
		case *big.Int:
			b.Append(decimal256.FromBigInt(v))
		default:
			b.AppendNull()
		}

	case *array.ListBuilder:
		appendListValue(b, val)

	default:
		builder.AppendNull()
	}
}

var pow10 = [19]int64{
	1, 10, 100, 1000, 10000, 100000, 1000000, 10000000, 100000000,
	1000000000, 10000000000, 100000000000, 1000000000000, 10000000000000,
	100000000000000, 1000000000000000, 10000000000000000, 100000000000000000,
	1000000000000000000,
}

// parseDecimal128Fast parses plain decimal strings ([+-]digits[.digits]) whose
// unscaled value fits in an int64 and whose fractional digits do not exceed
// the target scale. Anything else (exponents, rounding, huge values) reports
// false so the caller can use decimal128.FromString.
func parseDecimal128Fast(s string, precision, scale int32) (decimal128.Num, bool) {
	return parseDecimal128Text(s, precision, scale)
}

// ParseDecimal128BytesFast parses a plain decimal byte slice without converting
// it to a string. It returns false for inputs that require the general parser.
func ParseDecimal128BytesFast(s []byte, precision, scale int32) (decimal128.Num, bool) {
	return parseDecimal128Text(s, precision, scale)
}

func parseDecimal128Text[T ~string | ~[]byte](s T, precision, scale int32) (decimal128.Num, bool) {
	if scale < 0 || int(scale) >= len(pow10) {
		return decimal128.Num{}, false
	}

	i := 0
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}

	var v int64
	nDigits := 0
	hasDigit := false
	seenDot := false
	fracDigits := int32(0)
	for ; i < len(s); i++ {
		c := s[i]
		if c == '.' {
			if seenDot {
				return decimal128.Num{}, false
			}
			seenDot = true
			continue
		}
		if c < '0' || c > '9' {
			return decimal128.Num{}, false
		}
		hasDigit = true
		if seenDot {
			if fracDigits == scale {
				return decimal128.Num{}, false
			}
			fracDigits++
		}
		if v == 0 && c == '0' {
			continue
		}
		if nDigits == 18 {
			return decimal128.Num{}, false
		}
		v = v*10 + int64(c-'0')
		nDigits++
	}
	if !hasDigit {
		return decimal128.Num{}, false
	}

	for pad := scale - fracDigits; pad > 0; pad-- {
		if v != 0 {
			if nDigits == 18 {
				return decimal128.Num{}, false
			}
			nDigits++
		}
		v *= 10
	}

	if int(precision) < len(pow10) && v >= pow10[precision] {
		return decimal128.Num{}, false
	}
	if neg {
		v = -v
	}
	return decimal128.FromI64(v), true
}

func appendListValue(b *array.ListBuilder, val interface{}) {
	if s, ok := val.(string); ok {
		values, ok := parseJSONStringArray(s)
		if !ok {
			b.AppendNull()
			return
		}
		val = values
	}

	rv := reflect.ValueOf(val)
	if rv.Kind() != reflect.Slice {
		b.AppendNull()
		return
	}

	b.Append(true)
	vb := b.ValueBuilder()
	for i := 0; i < rv.Len(); i++ {
		elem, ok := listElementValue(rv.Index(i))
		if !ok {
			vb.AppendNull()
			continue
		}
		if eb, ok := vb.(*array.ExtensionBuilder); ok && eb.Type().(arrow.ExtensionType).ExtensionName() == schema.UnknownExtensionName {
			appendUnknownListElement(eb.StorageBuilder().(*array.StringBuilder), elem)
			continue
		}
		AppendValue(vb, elem)
	}
}

// appendUnknownListElement stores list elements of unknown type as text: values that
// encode to a JSON string (strings, timestamps) lose their quotes, others stay JSON.
func appendUnknownListElement(b *array.StringBuilder, val interface{}) {
	if s, ok := val.(string); ok {
		b.Append(s)
		return
	}
	jsonBytes, err := marshalJSON(val)
	if err != nil {
		b.Append(fmt.Sprintf("%v", val))
		return
	}
	var s string
	if len(jsonBytes) > 0 && jsonBytes[0] == '"' && json.Unmarshal(jsonBytes, &s) == nil {
		b.Append(s)
		return
	}
	b.Append(string(jsonBytes))
}

func parseJSONStringArray(s string) ([]interface{}, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, false
	}
	if s[0] != '[' {
		return nil, false
	}

	var values []interface{}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if err := dec.Decode(&values); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	return values, true
}

func listElementValue(v reflect.Value) (interface{}, bool) {
	if !v.IsValid() {
		return nil, false
	}
	if v.Kind() == reflect.Interface {
		if v.IsNil() {
			return nil, false
		}
		v = v.Elem()
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil, false
		}
		if v.Type() == reflect.TypeOf((*big.Int)(nil)) {
			return v.Interface(), true
		}
		v = v.Elem()
	}
	return v.Interface(), true
}

func AppendJSONStringValue(b *array.StringBuilder, val interface{}) {
	switch v := val.(type) {
	case string:
		b.Append(v)
	case map[string]interface{}:
		jsonBytes, err := marshalJSON(v)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(string(jsonBytes))
		}
	case []interface{}:
		jsonBytes, err := marshalJSON(v)
		if err != nil {
			b.AppendNull()
		} else {
			b.Append(string(jsonBytes))
		}
	case nil:
		b.Append("null")
	default:
		jsonBytes, err := marshalJSON(v)
		if err != nil {
			b.Append(fmt.Sprintf("%v", v))
		} else {
			b.Append(string(jsonBytes))
		}
	}
}

func AppendUnknownValue(b *array.StringBuilder, val interface{}) {
	if val == nil {
		b.AppendNull()
		return
	}

	jsonBytes, err := marshalJSON(val)
	if err != nil {
		b.Append(fmt.Sprintf("%v", val))
		return
	}
	b.Append(string(jsonBytes))
}

// UnixToMicroseconds converts a Unix timestamp to microseconds, detecting the unit from
// the magnitude. Each unit spans roughly 1973–5138 so pre-2001 epochs aren't read as seconds.
func UnixToMicroseconds(v int64) int64 {
	abs := v
	if abs < 0 {
		abs = -abs
	}
	switch {
	case abs >= 1e17 || abs < 0: // nanoseconds
		return time.Unix(0, v).UnixMicro()
	case abs >= 1e14: // microseconds
		return v
	case abs >= 1e11: // milliseconds
		return v * 1000
	default: // seconds
		return v * 1_000_000
	}
}

// unixFloatToMicroseconds is UnixToMicroseconds that keeps the fractional part
// (e.g. 1700000000.5 seconds); whole values take the integer path unchanged.
func unixFloatToMicroseconds(f float64) int64 {
	whole, frac := math.Modf(f)
	usec := UnixToMicroseconds(int64(whole))
	if frac == 0 || math.IsNaN(frac) {
		return usec
	}
	unit := int64(1_000_000) // microseconds per unit; exact because usec is whole*unit
	if whole != 0 {
		unit = usec / int64(whole)
	}
	return usec + int64(math.Round(frac*float64(unit)))
}

// epochStringToMicroseconds handles digit-only strings dateparse rejects (it only knows
// 10/13/16/19 digits), so pre-2001 epochs aren't lost.
func epochStringToMicroseconds(s string) (int64, bool) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || s[0] == '+' || v == math.MinInt64 {
		return 0, false
	}
	return UnixToMicroseconds(v), true
}

func marshalJSON(v interface{}) ([]byte, error) {
	b, err := encodeJSON(v)
	if err == nil {
		return b, nil
	}
	switch rv := reflect.ValueOf(v); rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array:
		return encodeJSON(jsonEncodable(rv))
	default:
		return nil, err
	}
}

func encodeJSON(v interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}

// jsonEncodable copies v with the values that encoding/json rejects replaced by
// their text: NaN and infinity, and times outside the years 0 to 9999.
func jsonEncodable(v reflect.Value) interface{} {
	if !v.IsValid() {
		return nil
	}
	switch val := v.Interface().(type) {
	case time.Time:
		if _, err := val.MarshalJSON(); err != nil {
			return val.Format(time.RFC3339Nano)
		}
		return val
	case *time.Time:
	case json.Marshaler, encoding.TextMarshaler:
		return val
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return jsonEncodable(v.Elem())
	case reflect.Float32, reflect.Float64:
		if f := v.Float(); math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Sprint(f)
		}
		return v.Interface()
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		out := make(map[string]interface{}, v.Len())
		for iter := v.MapRange(); iter.Next(); {
			out[jsonKey(iter.Key())] = jsonEncodable(iter.Value())
		}
		return out
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && (v.IsNil() || v.Type().Elem().Kind() == reflect.Uint8) {
			return v.Interface()
		}
		out := make([]interface{}, v.Len())
		for i := range out {
			out[i] = jsonEncodable(v.Index(i))
		}
		return out
	default:
		return v.Interface()
	}
}

// jsonKey names a map key as encoding/json does, or by its text where
// encoding/json rejects the key.
func jsonKey(key reflect.Value) string {
	if key.Kind() == reflect.String {
		return key.String()
	}
	if m, ok := key.Interface().(encoding.TextMarshaler); ok {
		if text, err := m.MarshalText(); err == nil {
			return string(text)
		}
	}
	return fmt.Sprint(key.Interface())
}

// RowBytes returns an approximate byte size of a decoded row: the sum of key
// and value content lengths. Sources use it to bound a batch by size (not just
// row count) without allocating. It ignores JSON structure (punctuation, number
// formatting), so it under-counts somewhat — acceptable because the byte limit
// is a soft bound, not an exact target.
func RowBytes(item map[string]interface{}) int64 {
	var n int64
	for k, v := range item {
		n += int64(len(k)) + valueLen(v)
	}
	return n
}

// ValueBytes returns the approximate content size of a decoded value using the
// same estimation as RowBytes.
func ValueBytes(v interface{}) int64 {
	return valueLen(v)
}

// CellsBytes is the []string analog of RowBytes for raw CSV cells: it sums each
// cell through valueLen so the per-value byte rule stays single-sourced.
func CellsBytes(cells []string) int64 {
	var n int64
	for _, cell := range cells {
		n += valueLen(cell)
	}
	return n
}

func valueLen(v interface{}) int64 {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		return int64(len(x))
	case []byte:
		return int64(len(x))
	case bool:
		return 1
	case []interface{}:
		var n int64
		for _, e := range x {
			n += valueLen(e)
		}
		return n
	case map[string]interface{}:
		var n int64
		for k, val := range x {
			n += int64(len(k)) + valueLen(val)
		}
		return n
	default:
		return 8
	}
}

// appendBigIntDecimal128 appends NULL for values decimal128 cannot hold;
// decimal128.FromBigInt panics on them.
func appendBigIntDecimal128(b *array.Decimal128Builder, v *big.Int) {
	if v == nil || v.BitLen() > 127 {
		b.AppendNull()
		return
	}
	b.Append(decimal128.FromBigInt(v))
}

// ScaledDecimal parses a decimal string exactly and returns it scaled by
// 10^scale, rounded half away from zero like decimal128.FromString.
func ScaledDecimal(value string, scale int32) (*big.Int, bool) {
	value = strings.TrimSpace(value)
	if strings.ContainsRune(value, '/') {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(value)
	if !ok {
		return nil, false
	}
	exp := int64(scale)
	if exp < 0 {
		exp = -exp
	}
	factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(exp), nil)
	if scale >= 0 {
		r.Mul(r, new(big.Rat).SetInt(factor))
	} else {
		r.Quo(r, new(big.Rat).SetInt(factor))
	}
	num, den := r.Num(), r.Denom()
	q, rem := new(big.Int).QuoRem(num, den, new(big.Int))
	if rem.Sign() != 0 && new(big.Int).Mul(new(big.Int).Abs(rem), big.NewInt(2)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(int64(num.Sign())))
	}
	return q, true
}
