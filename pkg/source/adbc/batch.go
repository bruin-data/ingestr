package adbc

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
)

// CopyValue copies strings and byte slices that need to outlive the driver buffers.
func CopyValue(v interface{}) interface{} {
	switch val := v.(type) {
	case string:
		b := make([]byte, len(val))
		copy(b, val)
		return string(b)
	case []byte:
		if val == nil {
			return nil
		}
		cp := make([]byte, len(val))
		copy(cp, val)
		return cp
	default:
		return v
	}
}

// NormalizeNestedValue converts the tagged structs and typed maps the ADBC
// sqldriver returns for STRUCT/MAP columns into map[string]any / []any.
func NormalizeNestedValue(v interface{}) interface{} {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	if !isNestedType(rv.Type()) {
		return v
	}
	return nestedValue(rv)
}

func isNestedType(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Map:
		return true
	case reflect.Struct:
		return t.NumField() > 0 && t.Field(0).Tag.Get("arrow") != ""
	case reflect.Slice, reflect.Array:
		return isNestedType(t.Elem())
	default:
		return false
	}
}

func nestedValue(rv reflect.Value) interface{} {
	switch rv.Kind() {
	case reflect.Invalid:
		return nil
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return nestedValue(rv.Elem())
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		out := make(map[string]interface{}, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			out[fmt.Sprint(nestedValue(iter.Key()))] = nestedValue(iter.Value())
		}
		return out
	case reflect.Struct:
		if !isNestedType(rv.Type()) {
			return rv.Interface()
		}
		out := make(map[string]interface{}, rv.NumField())
		for i := range rv.NumField() {
			out[rv.Type().Field(i).Tag.Get("arrow")] = nestedValue(rv.Field(i))
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return rv.Interface()
		}
		out := make([]interface{}, rv.Len())
		for i := range out {
			out[i] = nestedValue(rv.Index(i))
		}
		return out
	default:
		return rv.Interface()
	}
}

// columnValue prepares a driver value for a builder of type dt. isJSON tells that
// the column was selected as JSON text.
func columnValue(v interface{}, dt arrow.DataType, isJSON bool) interface{} {
	switch val := v.(type) {
	case string:
		if isJSON || dt.ID() == arrow.LIST {
			return repairJSON(val)
		}
		return v
	case nil, bool, int8, int16, int32, int64, uint8, uint16, uint32, uint64, float32, float64, []byte, time.Time:
		return v
	}
	if isTextSequence(reflect.TypeOf(v), dt) {
		return nestedValue(reflect.ValueOf(v))
	}
	return NormalizeNestedValue(v)
}

// isTextSequence reports whether values of type t are arrays, or lists of
// arrays, that dt stores as text because it has no matching list type.
func isTextSequence(t reflect.Type, dt arrow.DataType) bool {
	for t.Kind() == reflect.Slice {
		list, ok := dt.(*arrow.ListType)
		if !ok {
			break
		}
		t, dt = t.Elem(), list.Elem()
	}
	if dt.ID() != arrow.STRING {
		return false
	}
	switch t.Kind() {
	case reflect.Array, reflect.Interface:
		return true
	case reflect.Slice:
		return t.Elem().Kind() != reflect.Uint8
	default:
		return false
	}
}

// repairJSON rewrites the tokens of DuckDB's to_json that JSON doesn't allow:
// NaN and infinity become strings, spelled as in other nested values, and a
// number like .5 gets its leading zero.
func repairJSON(s string) string {
	var out strings.Builder
	copied := 0
	replace := func(start, end int, text string) {
		out.WriteString(s[copied:start])
		out.WriteString(text)
		copied = end
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			for i++; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
		case c == '.' && (i == 0 || s[i-1] < '0' || s[i-1] > '9'):
			replace(i, i, "0")
		case c == 'N' && strings.HasPrefix(s[i:], "NaN"):
			replace(i, i+3, `"NaN"`)
			i += 2
		case c == 'I' && strings.HasPrefix(s[i:], "Infinity"):
			if i > 0 && s[i-1] == '-' {
				replace(i-1, i+8, `"-Inf"`)
			} else {
				replace(i, i+8, `"+Inf"`)
			}
			i += 7
		}
	}
	if copied == 0 && out.Len() == 0 {
		return s
	}
	out.WriteString(s[copied:])
	return out.String()
}

// CopyString creates a copy of a string to avoid buffer reuse issues.
func CopyString(s string) string {
	return string([]byte(s))
}

// RowsToArrowBatch converts up to batchSize SQL rows to Arrow, stopping when
// maxBatchBytes is reached. A zero limit disables the respective bound.
func RowsToArrowBatch(rows *sql.Rows, arrowSchema *arrow.Schema, batchSize int, maxBatchBytes int64) (arrow.RecordBatch, int64, error) {
	return rowsToArrowBatch(rows, arrowSchema, nil, batchSize, maxBatchBytes)
}

// rowsToArrowBatch is RowsToArrowBatch for rows where the columns in jsonColumns
// were selected as JSON text.
func rowsToArrowBatch(rows *sql.Rows, arrowSchema *arrow.Schema, jsonColumns map[string]bool, batchSize int, maxBatchBytes int64) (arrow.RecordBatch, int64, error) {
	mem := memory.NewGoAllocator()
	numFields := arrowSchema.NumFields()
	builders := make([]array.Builder, numFields)
	values := make([]any, numFields)
	scanDest := make([]any, numFields)

	isJSON := make([]bool, numFields)
	for i, field := range arrowSchema.Fields() {
		isJSON[i] = jsonColumns[field.Name]
		builders[i] = array.NewBuilder(mem, field.Type)
		scanDest[i] = &values[i]
	}

	var rowCount int64
	var accBytes int64
	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			for _, b := range builders {
				b.Release()
			}
			return nil, 0, fmt.Errorf("failed to scan row: %w", err)
		}

		for i, val := range values {
			if b, ok := val.([]byte); ok && b == nil {
				val = nil
			}
			// Builders copy variable-length data before the next rows.Next call.
			val = columnValue(val, arrowSchema.Field(i).Type, isJSON[i])
			arrowconv.AppendValue(builders[i], val)
			if maxBatchBytes > 0 {
				accBytes += arrowconv.ValueBytes(val)
			}
		}
		rowCount++

		if batchSize > 0 && rowCount >= int64(batchSize) {
			break
		}
		if maxBatchBytes > 0 && accBytes >= maxBatchBytes {
			break
		}
	}

	if err := rows.Err(); err != nil {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, fmt.Errorf("error iterating rows: %w", err)
	}

	if rowCount == 0 {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, nil
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
	}

	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)

	for _, arr := range arrays {
		arr.Release()
	}

	return record, rowCount, nil
}
