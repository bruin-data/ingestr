package oracle

import (
	"errors"
	"strconv"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
)

// In raw column mode NUMBER values arrive as their internal bytes instead of
// decimal strings that would be parsed back. These helpers decode Oracle's
// NUMBER format.

var errInvalidOracleNumber = errors.New("invalid Oracle NUMBER bytes")

// oracleNumberDigits returns the sign, the base-100 digits and the base-100
// exponent of the most significant digit: value = 0.d1d2d3... * 100^(exp+1).
func oracleNumberDigits(b []byte) (negative bool, digits []byte, exp int, err error) {
	if len(b) == 0 {
		return false, nil, 0, errInvalidOracleNumber
	}
	if b[0] == 0x80 && len(b) == 1 {
		return false, nil, 0, nil
	}
	if b[0]&0x80 != 0 {
		exp = int(b[0]&0x7F) - 65
		digits = make([]byte, len(b)-1)
		for i, d := range b[1:] {
			if d < 1 || d > 100 {
				return false, nil, 0, errInvalidOracleNumber
			}
			digits[i] = d - 1
		}
		return false, digits, exp, nil
	}
	exp = int(^b[0]&0x7F) - 65
	body := b[1:]
	if len(body) > 0 && body[len(body)-1] == 102 {
		body = body[:len(body)-1]
	}
	digits = make([]byte, len(body))
	for i, d := range body {
		if d < 2 || d > 101 {
			return false, nil, 0, errInvalidOracleNumber
		}
		digits[i] = 101 - d
	}
	return true, digits, exp, nil
}

// oracleNumberString renders a NUMBER the way go-ora's Number.String does:
// plain notation, no exponent, no insignificant zeros.
func oracleNumberString(b []byte) (string, error) {
	negative, digits, exp, err := oracleNumberDigits(b)
	if err != nil {
		return "", err
	}
	if len(digits) == 0 {
		return "0", nil
	}
	dec := make([]byte, 0, len(digits)*2)
	for _, d := range digits {
		dec = append(dec, '0'+d/10, '0'+d%10)
	}
	// point is the position of the decimal point within dec.
	point := 2 * (exp + 1)
	for len(dec) > 0 && dec[0] == '0' {
		dec = dec[1:]
		point--
	}
	for len(dec) > 0 && dec[len(dec)-1] == '0' && len(dec) > point {
		dec = dec[:len(dec)-1]
	}
	var out []byte
	if negative {
		out = append(out, '-')
	}
	switch {
	case point <= 0:
		out = append(out, '0', '.')
		for range -point {
			out = append(out, '0')
		}
		out = append(out, dec...)
	case point >= len(dec):
		out = append(out, dec...)
		for range point - len(dec) {
			out = append(out, '0')
		}
	default:
		out = append(out, dec[:point]...)
		out = append(out, '.')
		out = append(out, dec[point:]...)
	}
	return string(out), nil
}

// appendOracleNumber appends NUMBER bytes to an Int64 or Decimal128 builder
// directly when the value fits exactly, otherwise through the string form the
// driver would have produced.
func appendOracleNumber(b array.Builder, raw []byte) error {
	negative, digits, exp, err := oracleNumberDigits(raw)
	if err != nil {
		return err
	}
	if len(digits) <= 9 {
		var mantissa int64
		for _, d := range digits {
			mantissa = mantissa*100 + int64(d)
		}
		// value = mantissa * 10^pow10
		pow10 := 2 * (exp + 1 - len(digits))
		if negative {
			mantissa = -mantissa
		}
		switch builder := b.(type) {
		case *array.Int64Builder:
			if pow10 >= 0 && pow10 <= 18 {
				if v, ok := mulPow10(mantissa, pow10); ok {
					builder.Append(v)
					return nil
				}
			} else if pow10 < 0 && mantissa == 0 {
				builder.Append(0)
				return nil
			}
		case *array.Decimal128Builder:
			dt := builder.Type().(*arrow.Decimal128Type)
			shift := pow10 + int(dt.Scale)
			if shift >= 0 && shift <= 18 {
				if v, ok := mulPow10(mantissa, shift); ok && decimalDigits(v) <= int(dt.Precision) {
					builder.Append(decimal128.FromI64(v))
					return nil
				}
			}
		}
	}
	s, err := oracleNumberString(raw)
	if err != nil {
		return err
	}
	arrowconv.AppendValue(b, s)
	return nil
}

func mulPow10(v int64, n int) (int64, bool) {
	for range n {
		if v > 922337203685477580 || v < -922337203685477580 {
			return 0, false
		}
		v *= 10
	}
	return v, true
}

func decimalDigits(v int64) int {
	if v < 0 {
		v = -v
	}
	return len(strconv.FormatInt(v, 10))
}
