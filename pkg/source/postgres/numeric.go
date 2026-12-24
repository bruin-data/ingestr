package postgres

import (
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal256"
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

// ApplyTable applies --columns to the numeric columns of a table's schema.
// Columns with an ordinary declared precision keep their declared type, which
// extract partitioning relies on; ApplyRead changes how they are read.
func (o ColumnOverrides) ApplyTable(col *schema.Column) {
	// Declarations too wide for a decimal are text by now but still checked.
	if !isNumericColumn(*col) && col.NumericCheck == schema.NumericUnchecked {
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

// ApplyRead makes declared columns with a text or float override arrive in that
// type, because DECIMAL has no NaN. Other overrides read the declared type,
// which is exact, and cast it later.
func (o ColumnOverrides) ApplyRead(col *schema.Column) {
	if col.NumericCheck != schema.NumericCastChecked {
		return
	}
	override, ok := o.get(col.Name)
	if !ok {
		return
	}
	switch override.DataType {
	case schema.TypeString:
	case schema.TypeFloat32, schema.TypeFloat64:
		if col.DataType == schema.TypeArray {
			return
		}
	default:
		return
	}
	precision, scale := col.Precision, col.Scale
	applyNumericOverride(col, override)
	col.Precision, col.Scale = precision, scale
	col.NumericCheck = schema.NumericOverriddenDeclared
}

// ApplyCDC applies --columns to a CDC column. Multi-table loads create the
// target from this schema, so decimal overrides must already be in it. A key
// is never rounded here, because distinct keys could become equal.
func (o ColumnOverrides) ApplyCDC(col *schema.Column, isKey bool) {
	o.ApplyTable(col)
	override, ok := o.get(col.Name)
	if ok && col.NumericCheck == schema.NumericCastChecked && override.DataType == schema.TypeDecimal &&
		override.Precision > 0 && (!isKey || override.Scale >= col.Scale) {
		applyNumericOverride(col, override)
		return
	}
	o.ApplyRead(col)
}

func applyNumericOverride(col *schema.Column, override schemaevolution.ColumnOverride) {
	switch override.DataType {
	case schema.TypeString:
		setNumericText(col, override.MaxLength)
	case schema.TypeDecimal:
		if col.DataType == schema.TypeArray {
			col.ArrayType = schema.TypeDecimal
		}
		if col.Precision == 0 {
			col.Precision, col.Scale = defaultNumericPrecision, defaultNumericScale
		}
		*col = override.ApplyToColumn(*col)
	case schema.TypeFloat32, schema.TypeFloat64:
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
		if column.NumericCheck == schema.NumericOverriddenDeclared {
			return appendDeclaredNumeric(builder, string(text), column)
		}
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

// declaredDecimal is a finite value of a declared numeric(p,s) column.
type declaredDecimal interface {
	ToBigFloat(scale int32) *big.Float
	ToFloat32(scale int32) float32
	ToFloat64(scale int32) float64
}

func parseDeclared(text string, precision, scale int) (declaredDecimal, bool) {
	switch {
	case precision <= maxDecimal128Precision && scale <= maxDecimal128Precision:
		num, _, err := numericguard.Parse128(text, precision, scale)
		return num, err == nil
	case scale <= maxDecimal256Precision:
		num, _, err := numericguard.ParseBig(text, min(precision, maxDecimal256Precision), scale)
		if err != nil {
			return nil, false
		}
		return decimal256.FromBigInt(num), true
	}
	return nil, false
}

// DeclaredNumericText renders a value as Arrow's cast from DECIMAL(p,s) to text
// does, without trailing zeros. Values that type cannot hold keep their text.
func DeclaredNumericText(text string, precision, scale int) string {
	num, ok := parseDeclared(text, precision, scale)
	if !ok {
		return text
	}
	return num.ToBigFloat(int32(scale)).Text('g', min(precision, maxDecimal256Precision))
}

// DeclaredNumericFloat converts a value as Arrow's cast from DECIMAL(p,s) does.
func DeclaredNumericFloat(text string, precision, scale, bits int) (float64, error) {
	num, ok := parseDeclared(text, precision, scale)
	if !ok {
		return strconv.ParseFloat(text, bits)
	}
	if bits == 32 {
		return float64(num.ToFloat32(int32(scale))), nil
	}
	return num.ToFloat64(int32(scale)), nil
}

func appendDeclaredNumeric(builder array.Builder, text string, column schema.Column) error {
	switch b := builder.(type) {
	case *array.StringBuilder:
		b.Append(DeclaredNumericText(text, column.Precision, column.Scale))
	case *array.Float32Builder:
		value, err := DeclaredNumericFloat(text, column.Precision, column.Scale, 32)
		if err != nil {
			return numericguard.ColumnError(column.Name, floatError(err, "float32"))
		}
		b.Append(float32(value))
	case *array.Float64Builder:
		value, err := DeclaredNumericFloat(text, column.Precision, column.Scale, 64)
		if err != nil {
			return numericguard.ColumnError(column.Name, floatError(err, "float64"))
		}
		b.Append(value)
	default:
		return fmt.Errorf("column %q: cannot append a numeric to a %s column", column.Name, builder.Type())
	}
	return nil
}

// CheckFinite fails on a decoded NaN or infinity, alone or in an array, which
// a decimal column would otherwise store as NULL.
func CheckFinite(value any, column schema.Column) error {
	switch v := value.(type) {
	case []any:
		for _, element := range v {
			if err := CheckFinite(element, column); err != nil {
				return err
			}
		}
	case pgtype.Numeric:
		if !v.Valid || !v.NaN && v.InfinityModifier == pgtype.Finite {
			return nil
		}
		text, err := NumericText(v)
		if err != nil {
			return err
		}
		return SpecialNumericError(text, column)
	}
	return nil
}

// SpecialNumericError is the error for a NaN or infinity in a decimal column,
// and nil for any other text.
func SpecialNumericError(text string, column schema.Column) error {
	special, ok := numericguard.Special(text)
	if !ok {
		return nil
	}
	return numericguard.ColumnError(column.Name, numericguard.NotRepresentable(special, fmt.Sprintf("DECIMAL(%d,%d)", column.Precision, column.Scale)))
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
