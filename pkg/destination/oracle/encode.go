package oracle

import (
	"encoding/binary"
	"math"
	"time"
)

// Direct-path loads store these bytes verbatim, so every encoder must produce
// Oracle's canonical on-disk form: index keys and comparisons are byte-wise.

// encodeOracleNumber encodes sign, the decimal digits of the unscaled value and
// its scale (value = digits * 10^-scale) as a canonical Oracle NUMBER. Digits
// must be ASCII '0'-'9'; at most 40 significant digits fit.
func encodeOracleNumber(dst []byte, negative bool, digits []byte, scale int) ([]byte, bool) {
	for len(digits) > 0 && digits[0] == '0' {
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return append(dst, 0x80), true
	}
	// point is the position of the decimal point relative to the first digit;
	// align it to an even offset so digits pair into base-100 bytes.
	point := len(digits) - scale
	lead := 0
	if point%2 != 0 {
		lead = 1
		point++
	}
	total := lead + len(digits)
	pairs := (total + 1) / 2
	digit := func(i int) byte {
		i -= lead
		if i < 0 || i >= len(digits) {
			return 0
		}
		return digits[i] - '0'
	}
	first, last := -1, -1
	for p := 0; p < pairs; p++ {
		if digit(2*p)*10+digit(2*p+1) != 0 {
			if first < 0 {
				first = p
			}
			last = p
		}
	}
	if last-first+1 > 20 {
		return dst, false
	}
	exponent := point/2 - 1 - first
	if exponent < -65 || exponent > 62 {
		return dst, false
	}
	expByte := byte(193 + exponent)
	if negative {
		expByte = ^expByte
	}
	dst = append(dst, expByte)
	for p := first; p <= last; p++ {
		v := digit(2*p)*10 + digit(2*p+1)
		if negative {
			dst = append(dst, 101-v)
		} else {
			dst = append(dst, v+1)
		}
	}
	if negative && last-first+1 < 20 {
		dst = append(dst, 102)
	}
	return dst, true
}

func encodeOracleBinaryDouble(dst []byte, v float64) []byte {
	if v == 0 {
		v = 0
	}
	bits := math.Float64bits(v)
	if math.IsNaN(v) {
		bits = 0x7FF8000000000000
	}
	if bits>>63 == 0 {
		bits |= 1 << 63
	} else {
		bits = ^bits
	}
	return binary.BigEndian.AppendUint64(dst, bits)
}

func encodeOracleBinaryFloat(dst []byte, v float32) []byte {
	if v == 0 {
		v = 0
	}
	bits := math.Float32bits(v)
	if math.IsNaN(float64(v)) {
		bits = 0x7FC00000
	}
	if bits>>31 == 0 {
		bits |= 1 << 31
	} else {
		bits = ^bits
	}
	return binary.BigEndian.AppendUint32(dst, bits)
}

func oracleDateTimeInRange(t time.Time) bool {
	year := t.Year()
	return year >= 1 && year <= 9999
}

func appendOracleDateTime(dst []byte, t time.Time) []byte {
	year := t.Year()
	return append(dst,
		byte(year/100+100), byte(year%100+100),
		byte(t.Month()), byte(t.Day()),
		byte(t.Hour()+1), byte(t.Minute()+1), byte(t.Second()+1))
}

// encodeOracleTimestamp stores the 7-byte DATE part plus nanoseconds; Oracle
// drops a zero fraction, so canonical zero-fraction timestamps are 7 bytes.
func encodeOracleTimestamp(dst []byte, t time.Time) []byte {
	dst = appendOracleDateTime(dst, t)
	if nanos := t.Nanosecond(); nanos != 0 {
		dst = binary.BigEndian.AppendUint32(dst, uint32(nanos))
	}
	return dst
}

// oracleUTCRegion is the region code Oracle stores for TIMESTAMP WITH TIME
// ZONE values in the UTC region, as written by FROM_TZ(ts, 'UTC').
var oracleUTCRegion = [2]byte{0xD0, 0x04}

// encodeOracleTimestampUTC stores the instant in UTC with the UTC region;
// TIMESTAMP WITH TIME ZONE always keeps the 4-byte fraction.
func encodeOracleTimestampUTC(dst []byte, t time.Time) []byte {
	t = t.UTC()
	dst = appendOracleDateTime(dst, t)
	dst = binary.BigEndian.AppendUint32(dst, uint32(t.Nanosecond()))
	return append(dst, oracleUTCRegion[0], oracleUTCRegion[1])
}
