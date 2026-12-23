package postgres

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	defaultNumericPrecision = 38
	defaultNumericScale     = 9
	maxDecimal128Precision  = 38
)

// ColumnOverrides holds the --columns settings a source applies while reading.
type ColumnOverrides struct {
	overrides    schemaevolution.ColumnOverrides
	schemaNaming string
}

func ParseColumnOverrides(columns, schemaNaming string) (ColumnOverrides, error) {
	overrides, err := schemaevolution.ParseColumnOverrides(columns)
	if err != nil {
		return ColumnOverrides{}, fmt.Errorf("failed to parse column overrides: %w", err)
	}
	return ColumnOverrides{overrides: overrides, schemaNaming: schemaNaming}, nil
}

func (o ColumnOverrides) get(column string) (schemaevolution.ColumnOverride, bool) {
	override, ok := o.overrides.GetForColumn(column, o.schemaNaming)
	return override, ok && override.DataType != schema.TypeUnknown
}

func isNumericColumn(col schema.Column) bool {
	return col.DataType == schema.TypeDecimal || (col.DataType == schema.TypeArray && col.ArrayType == schema.TypeDecimal)
}

// setNumericType gives a numeric or numeric[] column the type for its declared
// precision and scale. Precision 0 means none was declared. Declarations that
// ordinary decimals cannot hold are checked while reading.
func setNumericType(col *schema.Column, precision, scale int) {
	switch {
	case precision <= 0:
		precision, scale = defaultNumericPrecision, defaultNumericScale
		col.NumericCheck = schema.NumericChecked
	case scale < 0:
		precision, scale = precision-scale, 0
		col.NumericCheck = schema.NumericChecked
	case precision > maxDecimal128Precision:
		col.NumericCheck = schema.NumericChecked
	}
	col.Precision, col.Scale = precision, scale
	// Decimals wider than Decimal256 can hold (76 digits) would overflow the
	// Arrow builder and panic; carry them as exact text instead.
	if precision > maxDecimal256Precision {
		setNumericText(col, 0)
	}
}

func setNumericText(col *schema.Column, maxLength int) {
	if col.DataType == schema.TypeArray {
		col.ArrayType = schema.TypeString
	} else {
		col.DataType = schema.TypeString
		col.MaxLength = maxLength
	}
	col.Precision, col.Scale = 0, 0
}

// ApplyTable applies --columns to the numeric columns of a table read. Columns
// with an ordinary declared precision are read as declared, which is exact, and
// only have their later cast to the requested type checked.
func (o ColumnOverrides) ApplyTable(col *schema.Column) {
	if !isNumericColumn(*col) {
		return
	}
	override, ok := o.get(col.Name)
	if !ok {
		return
	}
	if col.NumericCheck == schema.NumericUnchecked {
		col.NumericCheck = schema.NumericCastChecked
		return
	}
	applyNumericOverride(col, override)
}

func applyNumericOverride(col *schema.Column, override schemaevolution.ColumnOverride) {
	switch override.DataType {
	case schema.TypeString:
		setNumericText(col, override.MaxLength)
	case schema.TypeDecimal, schema.TypeFloat32, schema.TypeFloat64:
		if col.DataType == schema.TypeArray {
			return
		}
		*col = override.ApplyToColumn(*col)
	default:
		return
	}
	col.NumericCheck = schema.NumericOverridden
}

// queryColumn types one column of a custom query from its field description.
func (o ColumnOverrides) queryColumn(typeMap *pgtype.Map, field pgconn.FieldDescription) schema.Column {
	pgTypeName := "text"
	if t, ok := typeMap.TypeForOID(field.DataTypeOID); ok {
		pgTypeName = t.Name
	}
	dataType, precision, scale, arrayType := MapPostgresToDataType(pgTypeName)
	col := schema.Column{
		Name:      field.Name,
		DataType:  dataType,
		Nullable:  true,
		Precision: precision,
		Scale:     scale,
		ArrayType: arrayType,
	}
	if !isNumericColumn(col) {
		return col
	}
	declaredPrecision, declaredScale := NumericTypmodPrecisionScale(field.TypeModifier)
	if declaredPrecision > 0 {
		// numeric(3,5) holds 0.00123; destinations need precision >= scale.
		declaredPrecision = max(declaredPrecision, declaredScale)
	}
	setNumericType(&col, declaredPrecision, declaredScale)
	col.NumericCheck = schema.NumericChecked
	if override, ok := o.get(col.Name); ok {
		applyNumericOverride(&col, override)
	}
	return col
}

// SetNumericSchema types a table's numeric column from information_schema and
// pg_attribute. information_schema reports a negative scale modulo 2048 and
// nothing for arrays; atttypmod is absent for domains.
func SetNumericSchema(col *schema.Column, precision, scale *int, typmod int32) {
	if !isNumericColumn(*col) {
		return
	}
	declaredPrecision, declaredScale := NumericTypmodPrecisionScale(typmod)
	if precision != nil && scale != nil {
		declaredPrecision, declaredScale = *precision, *scale
		if declaredScale >= 1024 {
			declaredScale -= 2048
		}
	}
	setNumericType(col, declaredPrecision, declaredScale)
}

// IsCheckedNumeric reports whether the column is read as text and converted by
// the checked rules.
func IsCheckedNumeric(col schema.Column) bool {
	return col.NumericCheck >= schema.NumericChecked
}

// NumericText returns the exact text of a decoded numeric.
func NumericText(value pgtype.Numeric) (string, error) {
	text, err := value.Value()
	if err != nil {
		return "", err
	}
	str, ok := text.(string)
	if !ok {
		return "", errors.New("numeric has no text form")
	}
	return str, nil
}

// checkedNumericAppender returns an appender for a numeric or numeric[] column
// that reports rounding in loss and fails on values the column cannot hold.
func checkedNumericAppender(builder array.Builder, field pgconn.FieldDescription, column schema.Column, typeMap *pgtype.Map, loss *numericguard.Loss) postgresRawAppender {
	isArray := column.DataType == schema.TypeArray
	rounded := loss.Counter("", column.Name, column.Precision, column.Scale, isArray)
	appendScalar := func(builder array.Builder, text []byte) error {
		wasRounded, err := appendNumericText(builder, text, column.Precision, column.Scale)
		if err != nil {
			return numericguard.ColumnError(column.Name, err)
		}
		if wasRounded {
			rounded.Add(1)
		}
		return nil
	}
	if isArray {
		list := builder.(*array.ListBuilder)
		return func(src []byte) error {
			elements, err := numericArrayElements(typeMap, field, src)
			if err != nil {
				return fmt.Errorf("column %q: %w", column.Name, err)
			}
			list.Append(true)
			for _, element := range elements {
				if element.IsNull {
					list.ValueBuilder().AppendNull()
				} else if err := appendScalar(list.ValueBuilder(), []byte(element.Value)); err != nil {
					return err
				}
			}
			return nil
		}
	}
	return func(src []byte) error {
		if field.Format != pgtype.TextFormatCode {
			value, err := DecodePostgresValue(typeMap, field, src)
			if err != nil {
				return err
			}
			numeric, ok := value.(pgtype.Numeric)
			if !ok {
				return fmt.Errorf("column %q: unexpected numeric value %T", column.Name, value)
			}
			text, err := NumericText(numeric)
			if err != nil {
				return fmt.Errorf("column %q: %w", column.Name, err)
			}
			src = []byte(text)
		}
		return appendScalar(builder, src)
	}
}

func appendNumericText(builder array.Builder, text []byte, precision, scale int) (bool, error) {
	switch b := builder.(type) {
	case *array.StringBuilder:
		b.BinaryBuilder.Append(text)
		return false, nil
	case *array.Float32Builder:
		value, err := strconv.ParseFloat(string(text), 32)
		if err != nil {
			return false, floatError(err, "float32")
		}
		b.Append(float32(value))
		return false, nil
	case *array.Float64Builder:
		value, err := strconv.ParseFloat(string(text), 64)
		if err != nil {
			return false, floatError(err, "float64")
		}
		b.Append(value)
		return false, nil
	}
	return numericguard.AppendText(builder, text, precision, scale)
}

func floatError(err error, target string) error {
	if errors.Is(err, strconv.ErrRange) {
		return numericguard.NotRepresentable("a value beyond the largest finite number", target)
	}
	return err
}

func numericArrayElements(typeMap *pgtype.Map, field pgconn.FieldDescription, src []byte) ([]ArrayElement, error) {
	if field.Format == pgtype.TextFormatCode {
		elements, ok := ParseArrayLiteral(string(src))
		if !ok {
			return nil, errors.New("invalid PostgreSQL array literal")
		}
		return elements, nil
	}
	value, err := DecodePostgresValue(typeMap, field, src)
	if err != nil {
		return nil, err
	}
	values, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("unexpected numeric array value %T", value)
	}
	elements := make([]ArrayElement, len(values))
	for i, value := range values {
		if value == nil {
			elements[i].IsNull = true
			continue
		}
		numeric, ok := value.(pgtype.Numeric)
		if !ok {
			return nil, fmt.Errorf("unexpected numeric array element %T", value)
		}
		if elements[i].Value, err = NumericText(numeric); err != nil {
			return nil, err
		}
	}
	return elements, nil
}
