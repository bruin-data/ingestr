package numericguard

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/decimal256"
	"github.com/apache/arrow-go/v18/arrow/memory"
)

// Caster casts decimals of selected columns to narrower or wider decimals,
// recording rounding in Loss and failing on overflow.
type Caster struct {
	Loss *Loss
	// Checked selects the columns the caster handles.
	Checked func(column string) bool
}

// Cast converts arr to target. handled is false when the pair of types or the
// column is not the caster's business and the regular cast applies.
func (c *Caster) Cast(column string, arr arrow.Array, target arrow.DataType) (result arrow.Array, handled bool, err error) {
	if c == nil || c.Checked == nil || !c.Checked(column) {
		return nil, false, nil
	}
	if list, ok := target.(*arrow.ListType); ok {
		source, ok := arr.(*array.List)
		if !ok || !castable(source.ListValues(), list.Elem()) {
			return nil, false, nil
		}
		values, err := c.cast(column, source.ListValues(), list.Elem(), true)
		if err != nil {
			return nil, true, err
		}
		defer values.Release()
		data := array.NewData(target, source.Len(), source.Data().Buffers(), []arrow.ArrayData{values.Data()}, source.NullN(), source.Data().Offset())
		defer data.Release()
		return array.NewListData(data), true, nil
	}
	if !castable(arr, target) {
		return nil, false, nil
	}
	result, err = c.cast(column, arr, target, false)
	return result, true, err
}

func castable(arr arrow.Array, target arrow.DataType) bool {
	if _, ok := target.(arrow.DecimalType); !ok {
		return false
	}
	switch arr.(type) {
	case *array.Decimal128, *array.Decimal256, *array.String:
		return true
	}
	return false
}

func (c *Caster) cast(column string, arr arrow.Array, target arrow.DataType, isArray bool) (arrow.Array, error) {
	decimal := target.(arrow.DecimalType)
	precision, scale := int(decimal.GetPrecision()), int(decimal.GetScale())
	builder := array.NewBuilder(memory.DefaultAllocator, target)
	defer builder.Release()
	builder.Reserve(arr.Len())

	appendValue := appender(arr, builder, precision, scale)
	var count int64
	for i := range arr.Len() {
		if arr.IsNull(i) {
			builder.AppendNull()
			continue
		}
		rounded, err := appendValue(i)
		if err != nil {
			return nil, fmt.Errorf("%w; load it into a wider or text column, or rebuild the table with --full-refresh", err)
		}
		if rounded {
			count++
		}
	}
	c.Loss.Add("", column, precision, scale, isArray, count)
	return builder.NewArray(), nil
}

// expandExponent turns 1.5e-12, which Arrow's decimal to text cast emits for
// small and large values, into plain decimal text. Other text is unchanged.
func expandExponent(text string) string {
	mantissa, exponentText, ok := strings.Cut(strings.ToLower(text), "e")
	if !ok {
		return text
	}
	exponent, err := strconv.Atoi(exponentText)
	d, valid := split(mantissa)
	if err != nil || !valid || exponent < -1000 || exponent > 1000 {
		return text
	}
	digits, point := d.integer+d.fraction, len(d.integer)+exponent
	if point < 0 {
		digits, point = strings.Repeat("0", -point)+digits, 0
	}
	if point > len(digits) {
		digits += strings.Repeat("0", point-len(digits))
	}
	sign := ""
	if d.negative {
		sign = "-"
	}
	return sign + digits[:point] + "." + digits[point:]
}

func appender(arr arrow.Array, builder array.Builder, precision, scale int) func(int) (bool, error) {
	switch a := arr.(type) {
	case *array.String:
		return func(i int) (bool, error) { return AppendText(builder, expandExponent(a.Value(i)), precision, scale) }
	case *array.Decimal128:
		sourceScale := int(a.DataType().(*arrow.Decimal128Type).Scale)
		if b, ok := builder.(*array.Decimal128Builder); ok && sourceScale >= 0 && scale >= 0 {
			return func(i int) (bool, error) {
				num, rounded, ok := rescale128(a.Value(i), sourceScale, precision, scale)
				if !ok {
					return AppendText(builder, a.Value(i).ToString(int32(sourceScale)), precision, scale)
				}
				b.Append(num)
				return rounded, nil
			}
		}
		return func(i int) (bool, error) {
			return AppendText(builder, a.Value(i).ToString(int32(sourceScale)), precision, scale)
		}
	case *array.Decimal256:
		sourceScale := a.DataType().(*arrow.Decimal256Type).Scale
		return func(i int) (bool, error) {
			return AppendText(builder, decimal256Text(a.Value(i), sourceScale), precision, scale)
		}
	}
	return func(int) (bool, error) {
		return false, fmt.Errorf("cannot cast %s to %s", arr.DataType(), builder.Type())
	}
}

func decimal256Text(num decimal256.Num, scale int32) string { return num.ToString(scale) }

// rescale128 returns ok=false when the result does not fit the precision.
func rescale128(num decimal128.Num, from, precision, to int) (result decimal128.Num, rounded, ok bool) {
	if to >= from {
		shift := to - from
		if num.Sign() == 0 {
			return num, false, true
		}
		if shift > maxDecimal128Digits || precision-shift <= 0 || !num.FitsInPrecision(int32(precision-shift)) {
			return result, false, false
		}
		return num.Mul(decimal128.GetScaleMultiplier(shift)), false, true
	}
	shift := from - to
	if shift > maxDecimal128Digits {
		return result, false, false
	}
	divisor := decimal128.GetScaleMultiplier(shift)
	quotient, remainder := num.Div(divisor)
	if remainder.Sign() != 0 {
		rounded = true
		remainder = remainder.Abs()
		if !remainder.Less(divisor.Sub(remainder)) {
			quotient = quotient.Add(decimal128.FromI64(int64(num.Sign())))
		}
	}
	if !quotient.FitsInPrecision(int32(precision)) {
		return result, false, false
	}
	return quotient, rounded, true
}
