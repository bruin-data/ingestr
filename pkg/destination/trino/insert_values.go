package trino

import (
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
)

const (
	trinoVarchar = "VARCHAR"
	trinoBigint  = "BIGINT"
	trinoBoolean = "BOOLEAN"
)

// insertColumnType says how values of an Arrow type travel in an INSERT. appendJSONValue writes them as
// JSON that Trino reads as jsonType, and decode is a format string that turns that into the SQL type.
func insertColumnType(dt arrow.DataType, jsonType jsonTypeMode, isUUID bool) (wireType, decode string) {
	return insertColumnTypeAt(dt, jsonType, isUUID, 0)
}

func insertColumnTypeAt(dt arrow.DataType, jsonType jsonTypeMode, isUUID bool, depth int) (wireType, decode string) {
	castTo := func(sqlType string) (string, string) {
		return trinoVarchar, "CAST(%s AS " + sqlType + ")"
	}

	switch t := dt.(type) {
	case *arrow.ListType:
		wireType, decode = insertColumnTypeAt(t.Elem(), jsonType, isUUID, depth+1)
		if decode != "%s" {
			element := fmt.Sprintf("e%d", depth)
			decode = "transform(%s, " + element + " -> " + fmt.Sprintf(decode, element) + ")"
		}
		return "ARRAY(" + wireType + ")", decode
	case arrow.DecimalType:
		return castTo(fmt.Sprintf("DECIMAL(%d,%d)", min(t.GetPrecision(), trinoMaxDecimalPrecision), t.GetScale()))
	case *arrow.TimestampType:
		if t.TimeZone != "" {
			return castTo("TIMESTAMP(6) WITH TIME ZONE")
		}
		return castTo("TIMESTAMP(6)")
	case arrow.ExtensionType:
		if t.ExtensionName() != schema.JSONExtensionName {
			return insertColumnTypeAt(t.StorageType(), jsonType, isUUID, depth)
		}
		if jsonType.normalized() == jsonTypeVariant {
			return trinoVarchar, "CAST(json_parse(%s) AS VARIANT)"
		}
		return trinoVarchar, "%s"
	}

	switch dt.ID() {
	case arrow.INT8, arrow.INT16, arrow.INT32, arrow.INT64, arrow.UINT8, arrow.UINT16, arrow.UINT32, arrow.UINT64:
		return trinoBigint, "%s"
	case arrow.BOOL:
		return trinoBoolean, "%s"
	case arrow.FLOAT32, arrow.FLOAT64:
		return castTo("DOUBLE")
	case arrow.DATE32, arrow.DATE64:
		return castTo("DATE")
	case arrow.TIME64:
		return castTo("TIME(6)")
	case arrow.BINARY:
		return trinoVarchar, "from_base64(%s)"
	default:
		if isUUID {
			return castTo("UUID")
		}
		return trinoVarchar, "%s"
	}
}

// appendJSONValue appends a value as JSON, ready to stand inside a quoted SQL string. Everything but
// integers and booleans is a JSON string, because Trino may round JSON numbers with a fraction.
func appendJSONValue(b []byte, arr arrow.Array, idx int) []byte {
	if arr.IsNull(idx) {
		return append(b, "null"...)
	}

	switch a := arr.(type) {
	case *array.Boolean:
		return strconv.AppendBool(b, a.Value(idx))
	case *array.Int8:
		return strconv.AppendInt(b, int64(a.Value(idx)), 10)
	case *array.Int16:
		return strconv.AppendInt(b, int64(a.Value(idx)), 10)
	case *array.Int32:
		return strconv.AppendInt(b, int64(a.Value(idx)), 10)
	case *array.Int64:
		return strconv.AppendInt(b, a.Value(idx), 10)
	case *array.Uint8:
		return strconv.AppendUint(b, uint64(a.Value(idx)), 10)
	case *array.Uint16:
		return strconv.AppendUint(b, uint64(a.Value(idx)), 10)
	case *array.Uint32:
		return strconv.AppendUint(b, uint64(a.Value(idx)), 10)
	case *array.Uint64:
		return strconv.AppendUint(b, a.Value(idx), 10)
	case *array.Float32:
		return appendJSONFloat(b, float64(a.Value(idx)), 32)
	case *array.Float64:
		return appendJSONFloat(b, a.Value(idx), 64)
	case *array.String:
		return appendJSONString(b, a.Value(idx))
	case *array.LargeString:
		return appendJSONString(b, a.Value(idx))
	case *array.Binary:
		b = append(b, '"')
		b = base64.StdEncoding.AppendEncode(b, a.Value(idx))
		return append(b, '"')
	case *array.Date32:
		return a.Value(idx).ToTime().AppendFormat(b, `"2006-01-02"`)
	case *array.Date64:
		return a.Value(idx).ToTime().AppendFormat(b, `"2006-01-02"`)
	case *array.Time64:
		micros := int64(a.Value(idx))
		t := time.Duration(micros) * time.Microsecond
		return fmt.Appendf(b, `"%02d:%02d:%02d.%06d"`, int(t.Hours()), int(t.Minutes())%60, int(t.Seconds())%60, micros%1_000_000)
	case *array.Timestamp:
		t := a.Value(idx).ToTime(arrow.Microsecond)
		if a.DataType().(*arrow.TimestampType).TimeZone != "" {
			return t.UTC().AppendFormat(b, `"2006-01-02 15:04:05.000000 UTC"`)
		}
		return t.AppendFormat(b, `"2006-01-02 15:04:05.000000"`)
	case *array.Decimal128:
		return appendJSONString(b, a.Value(idx).ToString(a.DataType().(*arrow.Decimal128Type).Scale))
	case *array.Decimal256:
		return appendJSONString(b, a.Value(idx).ToString(a.DataType().(*arrow.Decimal256Type).Scale))
	case array.ExtensionArray:
		return appendJSONValue(b, a.Storage(), idx)
	case *array.List:
		start, end := a.ValueOffsets(idx)
		values := a.ListValues()
		b = append(b, '[')
		for i := int(start); i < int(end); i++ {
			if i > int(start) {
				b = append(b, ',')
			}
			b = appendJSONValue(b, values, i)
		}
		return append(b, ']')
	default:
		return appendJSONString(b, fmt.Sprintf("%v", arr))
	}
}

func appendJSONFloat(b []byte, v float64, bitSize int) []byte {
	b = append(b, '"')
	switch {
	case math.IsNaN(v):
		b = append(b, "NaN"...)
	case math.IsInf(v, 1):
		b = append(b, "Infinity"...)
	case math.IsInf(v, -1):
		b = append(b, "-Infinity"...)
	default:
		b = strconv.AppendFloat(b, v, 'g', -1, bitSize)
	}
	return append(b, '"')
}

// appendJSONString also doubles single quotes, because the JSON ends up in a SQL string literal.
func appendJSONString(b []byte, s string) []byte {
	b = append(b, '"')
	done := 0
	for i := range len(s) {
		c := s[i]
		if c >= ' ' && c != '"' && c != '\\' && c != '\'' {
			continue
		}
		b = append(b, s[done:i]...)
		switch c {
		case '\'':
			b = append(b, "''"...)
		case '"', '\\':
			b = append(b, '\\', c)
		default:
			b = fmt.Appendf(b, `\u%04x`, c)
		}
		done = i + 1
	}
	b = append(b, s[done:]...)
	return append(b, '"')
}
