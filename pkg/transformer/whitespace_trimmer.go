package transformer

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

type WhitespaceTrimmer struct{}

func NewWhitespaceTrimmer() *WhitespaceTrimmer {
	return &WhitespaceTrimmer{}
}

func (t *WhitespaceTrimmer) Transform(batch arrow.RecordBatch) (arrow.RecordBatch, error) {
	inputSchema := batch.Schema()
	if !hasStringFields(inputSchema) {
		batch.Retain()
		return batch, nil
	}

	numCols := int(batch.NumCols())
	cols := make([]arrow.Array, numCols)

	cleanup := func(upTo int) {
		for i := 0; i < upTo; i++ {
			if cols[i] != nil {
				cols[i].Release()
			}
		}
	}

	for i := 0; i < numCols; i++ {
		field := inputSchema.Field(i)
		col := batch.Column(i)
		if !isStringLikeType(field.Type) {
			cols[i] = col
			cols[i].Retain()
			continue
		}

		trimmed, err := trimColumn(col, field.Type)
		if err != nil {
			cleanup(i)
			return nil, fmt.Errorf("trim whitespace for column %q: %w", field.Name, err)
		}
		cols[i] = trimmed
	}

	newBatch := array.NewRecordBatch(inputSchema, cols, batch.NumRows())
	cleanup(numCols)
	return newBatch, nil
}

// Trims reports whether columns of the given type are trimmed.
func (t *WhitespaceTrimmer) Trims(dt arrow.DataType) bool {
	return isStringLikeType(dt)
}

func (t *WhitespaceTrimmer) OutputSchema(inputSchema *arrow.Schema) *arrow.Schema {
	return inputSchema
}

func hasStringFields(s *arrow.Schema) bool {
	for _, field := range s.Fields() {
		if isStringLikeType(field.Type) {
			return true
		}
	}
	return false
}

func isStringLikeType(dt arrow.DataType) bool {
	switch dt.ID() {
	case arrow.STRING, arrow.LARGE_STRING:
		return true
	case arrow.DICTIONARY:
		valueType := dt.(*arrow.DictionaryType).ValueType
		return valueType.ID() == arrow.STRING || valueType.ID() == arrow.LARGE_STRING
	default:
		return false
	}
}

func trimColumn(col arrow.Array, dt arrow.DataType) (arrow.Array, error) {
	if dictType, ok := dt.(*arrow.DictionaryType); ok {
		return trimDictionaryColumn(col, dictType)
	}
	return trimStringColumn(col, dt)
}

func trimStringColumn(col arrow.Array, dt arrow.DataType) (arrow.Array, error) {
	builder := array.NewBuilder(memory.DefaultAllocator, dt)
	defer builder.Release()
	builder.Reserve(col.Len())

	for i := 0; i < col.Len(); i++ {
		if col.IsNull(i) {
			builder.AppendNull()
			continue
		}
		if err := builder.AppendValueFromString(strings.TrimSpace(col.ValueStr(i))); err != nil {
			return nil, fmt.Errorf("row %d: %w", i, err)
		}
	}

	return builder.NewArray(), nil
}

func trimDictionaryColumn(col arrow.Array, dt *arrow.DictionaryType) (arrow.Array, error) {
	dict, ok := col.(*array.Dictionary)
	if !ok {
		return nil, fmt.Errorf("expected dictionary array, got %T", col)
	}

	valueBuilder := array.NewBuilder(memory.DefaultAllocator, dt.ValueType)
	defer valueBuilder.Release()
	valueBuilder.Reserve(dict.Dictionary().Len())
	indexBuilder := array.NewBuilder(memory.DefaultAllocator, dt.IndexType)
	defer indexBuilder.Release()
	indexBuilder.Reserve(col.Len())

	valueIndex := make(map[string]int)
	dictionaryValues := dict.Dictionary()
	oldToNewIndex := make([]int, dictionaryValues.Len())
	for i := range oldToNewIndex {
		oldToNewIndex[i] = -1
	}

	for i := 0; i < dictionaryValues.Len(); i++ {
		if dictionaryValues.IsNull(i) {
			continue
		}

		value := strings.TrimSpace(dictionaryValues.ValueStr(i))
		idx, ok := valueIndex[value]
		if !ok {
			idx = len(valueIndex)
			if err := valueBuilder.AppendValueFromString(value); err != nil {
				return nil, fmt.Errorf("dictionary value %q: %w", value, err)
			}
			valueIndex[value] = idx
		}
		oldToNewIndex[i] = idx
	}

	for i := 0; i < col.Len(); i++ {
		if col.IsNull(i) {
			indexBuilder.AppendNull()
			continue
		}

		dictionaryIndex := dict.GetValueIndex(i)
		if oldToNewIndex[dictionaryIndex] < 0 {
			indexBuilder.AppendNull()
			continue
		}
		if err := appendDictionaryIndex(indexBuilder, oldToNewIndex[dictionaryIndex]); err != nil {
			return nil, err
		}
	}

	indices := indexBuilder.NewArray()
	defer indices.Release()
	values := valueBuilder.NewArray()
	defer values.Release()

	return array.NewDictionaryArray(dt, indices, values), nil
}

func appendDictionaryIndex(builder array.Builder, idx int) error {
	switch b := builder.(type) {
	case *array.Int8Builder:
		if idx > math.MaxInt8 {
			return fmt.Errorf("dictionary index %d overflows int8", idx)
		}
		b.Append(int8(idx))
	case *array.Int16Builder:
		if idx > math.MaxInt16 {
			return fmt.Errorf("dictionary index %d overflows int16", idx)
		}
		b.Append(int16(idx))
	case *array.Int32Builder:
		if idx > math.MaxInt32 {
			return fmt.Errorf("dictionary index %d overflows int32", idx)
		}
		b.Append(int32(idx))
	case *array.Int64Builder:
		b.Append(int64(idx))
	default:
		if err := builder.AppendValueFromString(strconv.Itoa(idx)); err != nil {
			return fmt.Errorf("dictionary index %d: %w", idx, err)
		}
	}
	return nil
}
