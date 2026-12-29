// Package numericguard converts exact decimal text and Arrow decimals to a
// fixed DECIMAL(p,s) without hiding losses: extra decimals are rounded half
// away from zero and reported, and values that cannot be stored are errors.
package numericguard

import (
	"errors"
	"fmt"
	"math/big"
	"math/bits"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/decimal256"
)

const maxDecimal128Digits = 38

var uint64Powers = func() (powers [20]uint64) {
	powers[0] = 1
	for i := 1; i < len(powers); i++ {
		powers[i] = powers[i-1] * 10
	}
	return powers
}()

// ValueError reports a value that a type cannot hold.
type ValueError struct{ Reason string }

func (e *ValueError) Error() string { return e.Reason }

func overflowError(integerDigits, precision, scale int) error {
	if integerDigits > precision-scale {
		return &ValueError{Reason: fmt.Sprintf("a value with %d digits before the decimal point exceeds DECIMAL(%d,%d), which holds %d", integerDigits, precision, scale, precision-scale)}
	}
	return &ValueError{Reason: fmt.Sprintf("a value exceeds DECIMAL(%d,%d) after rounding", precision, scale)}
}

// IsValueError reports whether err comes from a value a type cannot hold.
func IsValueError(err error) bool {
	var valueErr *ValueError
	return errors.As(err, &valueErr)
}

// NotRepresentable is the error for a special value, such as NaN.
func NotRepresentable(value, target string) error {
	return &ValueError{Reason: fmt.Sprintf("%s cannot be stored as %s", value, target)}
}

// ColumnError adds the column and the --columns setting that avoids the error.
func ColumnError(column string, err error) error {
	if !IsValueError(err) {
		return fmt.Errorf("column %q: %w", column, err)
	}
	return fmt.Errorf("column %q: %w; load the column as text with --columns %q", column, err, column+":string")
}

// Special returns the canonical name of a non-finite PostgreSQL numeric.
func Special[T string | []byte](text T) (string, bool) {
	switch string(text) {
	case "NaN", "nan":
		return "NaN", true
	case "Infinity", "infinity", "inf":
		return "Infinity", true
	case "-Infinity", "-infinity", "-inf":
		return "-Infinity", true
	}
	return "", false
}

// decimalText is a plain decimal split into its digits.
type decimalText[T string | []byte] struct {
	negative          bool
	integer, fraction T
}

func split[T string | []byte](text T) (d decimalText[T], ok bool) {
	rest := text
	if len(rest) > 0 && (rest[0] == '-' || rest[0] == '+') {
		d.negative = rest[0] == '-'
		rest = rest[1:]
	}
	point := -1
	for i := range len(rest) {
		c := rest[i]
		if c == '.' && point < 0 {
			point = i
			continue
		}
		if c < '0' || c > '9' {
			return d, false
		}
	}
	d.integer = rest
	if point >= 0 {
		d.integer, d.fraction = rest[:point], rest[point+1:]
	}
	if len(d.integer)+len(d.fraction) == 0 {
		return d, false
	}
	for len(d.integer) > 0 && d.integer[0] == '0' {
		d.integer = d.integer[1:]
	}
	return d, true
}

func (d decimalText[T]) digit(i, scale int) uint64 {
	if i < len(d.integer) {
		return uint64(d.integer[i] - '0')
	}
	if i -= len(d.integer); i < min(scale, len(d.fraction)) {
		return uint64(d.fraction[i] - '0')
	}
	return 0
}

// lost reports whether digits beyond scale are dropped and whether dropping
// them rounds the magnitude up.
func (d decimalText[T]) lost(scale int) (rounded, up bool) {
	if len(d.fraction) <= scale {
		return false, false
	}
	for i := scale; i < len(d.fraction); i++ {
		if d.fraction[i] != '0' {
			return true, d.fraction[scale] >= '5'
		}
	}
	return false, false
}

func parse[T string | []byte](text T, precision, scale int) (decimalText[T], error) {
	d, ok := split(text)
	if !ok {
		if special, isSpecial := Special(text); isSpecial {
			return d, NotRepresentable(special, fmt.Sprintf("DECIMAL(%d,%d)", precision, scale))
		}
		return d, errors.New("invalid decimal text")
	}
	if len(d.integer) > max(precision-scale, 0) {
		return d, overflowError(len(d.integer), precision, scale)
	}
	return d, nil
}

// Parse128 converts plain decimal text to a DECIMAL(precision,scale) with at
// most 38 digits. rounded reports that nonzero decimals were dropped.
func Parse128[T string | []byte](text T, precision, scale int) (num decimal128.Num, rounded bool, err error) {
	d, err := parse(text, precision, scale)
	if err != nil {
		return num, false, err
	}
	total := len(d.integer) + scale
	head := min(total, 19)
	var first, second uint64
	for i := range head {
		first = first*10 + d.digit(i, scale)
	}
	for i := head; i < total; i++ {
		second = second*10 + d.digit(i, scale)
	}
	high, low := bits.Mul64(first, uint64Powers[total-head])
	low, carry := bits.Add64(low, second, 0)
	high += carry

	rounded, up := d.lost(scale)
	if up {
		low, carry = bits.Add64(low, 1, 0)
		high += carry
	}
	num = decimal128.New(int64(high), low)
	if up && !num.FitsInPrecision(int32(precision)) {
		return decimal128.Num{}, false, overflowError(len(d.integer), precision, scale)
	}
	if d.negative {
		num = num.Negate()
	}
	return num, rounded, nil
}

// ParseBig is Parse128 for any precision.
func ParseBig[T string | []byte](text T, precision, scale int) (*big.Int, bool, error) {
	d, err := parse(text, precision, scale)
	if err != nil {
		return nil, false, err
	}
	digits := make([]byte, len(d.integer)+scale)
	for i := range digits {
		digits[i] = '0' + byte(d.digit(i, scale))
	}
	num := new(big.Int)
	if len(digits) > 0 {
		num.SetString(string(digits), 10)
	}
	rounded, up := d.lost(scale)
	if up {
		num.Add(num, big.NewInt(1))
		if num.Cmp(powerOfTen(precision)) >= 0 {
			return nil, false, overflowError(len(d.integer), precision, scale)
		}
	}
	if d.negative {
		num.Neg(num)
	}
	return num, rounded, nil
}

// Check reports whether decimal text loses digits in a DECIMAL(precision,scale)
// column, or the error that keeps it from being stored there.
func Check(text string, precision, scale int) (rounded bool, err error) {
	if precision <= maxDecimal128Digits {
		_, rounded, err = Parse128(text, precision, scale)
	} else {
		_, rounded, err = ParseBig(text, precision, scale)
	}
	return rounded, err
}

// AppendText appends decimal text to a Decimal128 or Decimal256 builder.
func AppendText[T string | []byte](builder array.Builder, text T, precision, scale int) (rounded bool, err error) {
	switch b := builder.(type) {
	case *array.Decimal128Builder:
		num, rounded, err := Parse128(text, precision, scale)
		if err != nil {
			return false, err
		}
		b.Append(num)
		return rounded, nil
	case *array.Decimal256Builder:
		num, rounded, err := ParseBig(text, precision, scale)
		if err != nil {
			return false, err
		}
		b.Append(decimal256.FromBigInt(num))
		return rounded, nil
	}
	return false, fmt.Errorf("cannot append a decimal to a %s column", builder.Type())
}

func powerOfTen(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}
