package numericguard

import (
	"bytes"
	"fmt"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func captureOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	stdout, stderr, mode := output.Current()
	var buf bytes.Buffer
	output.Init(&buf, &buf, output.ModeText)
	t.Cleanup(func() { output.Init(stdout, stderr, mode) })
	return &buf
}

func TestParse128(t *testing.T) {
	tests := []struct {
		text             string
		precision, scale int
		want             string
		rounded          bool
		wantErr          string
	}{
		{text: "0.1234567890123", precision: 38, scale: 9, want: "123456789", rounded: true},
		{text: "-0.1234567890123", precision: 38, scale: 9, want: "-123456789", rounded: true},
		{text: "1.9999999999", precision: 38, scale: 9, want: "2000000000", rounded: true},
		{text: "-1.9999999999", precision: 38, scale: 9, want: "-2000000000", rounded: true},
		{text: "0.0000000005", precision: 38, scale: 9, want: "1", rounded: true},
		{text: "-0.0000000005", precision: 38, scale: 9, want: "-1", rounded: true},
		{text: "0.000000000000000000001", precision: 38, scale: 9, want: "0", rounded: true},
		{text: "1.500000000000", precision: 38, scale: 9, want: "1500000000"},
		{text: "0", precision: 38, scale: 9, want: "0"},
		{text: "000012.5", precision: 5, scale: 2, want: "1250"},
		{text: "12345678901234567890123456789", precision: 38, scale: 9, want: "12345678901234567890123456789000000000"},
		{text: "99999999999999999999999999999.999999999", precision: 38, scale: 9, want: strings.Repeat("9", 38)},
		{text: strings.Repeat("9", 38), precision: 38, scale: 0, want: strings.Repeat("9", 38)},
		{text: "-" + strings.Repeat("9", 38), precision: 38, scale: 0, want: "-" + strings.Repeat("9", 38)},
		{text: "0.00123", precision: 5, scale: 5, want: "123"},
		{text: "123456789012345678901234567890", precision: 38, scale: 9, wantErr: "30 digits before the decimal point exceeds DECIMAL(38,9), which holds 29"},
		{text: "99999999999999999999999999999.9999999999", precision: 38, scale: 9, wantErr: "exceeds DECIMAL(38,9) after rounding"},
		{text: "9.995", precision: 3, scale: 2, wantErr: "exceeds DECIMAL(3,2) after rounding"},
		{text: "NaN", precision: 38, scale: 9, wantErr: "NaN cannot be stored as DECIMAL(38,9)"},
		{text: "Infinity", precision: 38, scale: 9, wantErr: "Infinity cannot be stored as DECIMAL(38,9)"},
		{text: "-Infinity", precision: 38, scale: 9, wantErr: "-Infinity cannot be stored as DECIMAL(38,9)"},
		{text: "", precision: 38, scale: 9, wantErr: "invalid decimal text"},
		{text: ".", precision: 38, scale: 9, wantErr: "invalid decimal text"},
		{text: "1.2.3", precision: 38, scale: 9, wantErr: "invalid decimal text"},
		{text: "1e5", precision: 38, scale: 9, wantErr: "invalid decimal text"},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			num, rounded, err := Parse128(tt.text, tt.precision, tt.scale)
			wide, wideRounded, wideErr := ParseBig([]byte(tt.text), tt.precision, tt.scale)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.ErrorContains(t, wideErr, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, wideErr)
			assert.Equal(t, tt.want, num.BigInt().String())
			assert.Equal(t, tt.want, wide.String())
			assert.Equal(t, tt.rounded, rounded)
			assert.Equal(t, tt.rounded, wideRounded)
		})
	}
}

// The reader, CDC and the casts must agree with the rounding the Arrow layer
// already applies to decimal text.
func TestParse128MatchesArrowRounding(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	limit := powerOfTen(38)
	for range 20_000 {
		digits := make([]byte, 1+rng.Intn(45))
		for i := range digits {
			digits[i] = '0' + byte(rng.Intn(10))
		}
		text := string(digits)
		if point := rng.Intn(len(digits) + 1); point < len(digits) {
			text = text[:point] + "." + text[point:]
		}
		if rng.Intn(2) == 0 {
			text = "-" + text
		}
		scale := rng.Intn(39)
		want, ok := arrowconv.ScaledDecimal(text, int32(scale))
		require.True(t, ok, text)
		num, rounded, err := Parse128(text, 38, scale)
		if new(big.Int).Abs(want).Cmp(limit) >= 0 {
			require.Error(t, err, "%s at scale %d", text, scale)
			continue
		}
		require.NoError(t, err, "%s at scale %d", text, scale)
		require.Equal(t, want.String(), num.BigInt().String(), "%s at scale %d", text, scale)
		exact, _ := new(big.Rat).SetString(text)
		stored := new(big.Rat).SetFrac(num.BigInt(), powerOfTen(scale))
		require.Equal(t, exact.Cmp(stored) != 0, rounded, "%s at scale %d", text, scale)
	}
}

func decimalArray(t *testing.T, precision, scale int32, values ...string) arrow.Array {
	t.Helper()
	b := array.NewDecimal128Builder(memory.DefaultAllocator, &arrow.Decimal128Type{Precision: precision, Scale: scale})
	defer b.Release()
	for _, v := range values {
		if v == "" {
			b.AppendNull()
			continue
		}
		num, err := decimal128.FromString(v, precision, scale)
		require.NoError(t, err)
		b.Append(num)
	}
	return b.NewArray()
}

func TestCasterReportsRoundingOncePerColumn(t *testing.T) {
	out := captureOutput(t)
	loss := NewDestinationLoss(false)
	caster := &Caster{Loss: loss, Checked: func(c string) bool { return c == "v" }}
	target := &arrow.Decimal128Type{Precision: 38, Scale: 9}

	for range 2 {
		arr := decimalArray(t, 20, 12, "1.123456789500", "-1.123456789500", "2.5", "")
		got, handled, err := caster.Cast("v", arr, target)
		require.NoError(t, err)
		require.True(t, handled)
		assert.Equal(t, "1.12345679", got.ValueStr(0))
		assert.Equal(t, "-1.12345679", got.ValueStr(1))
		assert.Equal(t, "2.5", got.ValueStr(2))
		assert.True(t, got.IsNull(3))
		got.Release()
		arr.Release()
	}
	loss.Report()
	assert.Equal(t, 1, strings.Count(out.String(), "Warning:"))
	assert.Contains(t, out.String(), `column "v": 4 values were cut to 9 decimals (rounded) because the destination column is DECIMAL(38,9)`)

	out.Reset()
	loss.Report()
	assert.Empty(t, out.String())
}

func TestCasterLeavesOtherColumnsAndTypesAlone(t *testing.T) {
	arr := decimalArray(t, 20, 12, "1.5")
	defer arr.Release()
	target := &arrow.Decimal128Type{Precision: 38, Scale: 9}

	var none *Caster
	_, handled, err := none.Cast("v", arr, target)
	require.NoError(t, err)
	assert.False(t, handled)

	caster := &Caster{Loss: NewDestinationLoss(false), Checked: func(c string) bool { return c == "v" }}
	_, handled, _ = caster.Cast("other", arr, target)
	assert.False(t, handled)
	_, handled, _ = caster.Cast("v", arr, arrow.PrimitiveTypes.Int64)
	assert.False(t, handled)
}

func TestCasterRejectsOverflowInsteadOfPanicking(t *testing.T) {
	caster := &Caster{Loss: NewDestinationLoss(false), Checked: func(string) bool { return true }}
	arr := decimalArray(t, 38, 0, strings.Repeat("9", 38))
	defer arr.Release()
	_, handled, err := caster.Cast("v", arr, &arrow.Decimal128Type{Precision: 38, Scale: 18})
	assert.True(t, handled)
	require.ErrorContains(t, err, "38 digits before the decimal point exceeds DECIMAL(38,18)")
}

func TestCasterArraysAndText(t *testing.T) {
	out := captureOutput(t)
	loss := NewDestinationLoss(false)
	caster := &Caster{Loss: loss, Checked: func(string) bool { return true }}

	b := array.NewListBuilder(memory.DefaultAllocator, &arrow.Decimal128Type{Precision: 20, Scale: 12})
	defer b.Release()
	values := b.ValueBuilder().(*array.Decimal128Builder)
	b.Append(true)
	require.NoError(t, values.AppendValueFromString("9"))
	b.AppendNull()
	b.Append(true)
	require.NoError(t, values.AppendValueFromString("1.123456789500"))
	values.AppendNull()
	full := b.NewArray()
	defer full.Release()
	sliced := array.NewSlice(full, 1, 3)
	defer sliced.Release()

	got, handled, err := caster.Cast("a", sliced, arrow.ListOf(&arrow.Decimal128Type{Precision: 38, Scale: 9}))
	require.NoError(t, err)
	require.True(t, handled)
	defer got.Release()
	assert.True(t, got.IsNull(0))
	assert.Equal(t, `["1.12345679",null]`, strings.ReplaceAll(got.ValueStr(1), " ", ""))

	text := array.NewStringBuilder(memory.DefaultAllocator)
	defer text.Release()
	text.Append("0.12345678901234567890")
	strs := text.NewArray()
	defer strs.Release()
	cast, handled, err := caster.Cast("s", strs, &arrow.Decimal128Type{Precision: 38, Scale: 18})
	require.NoError(t, err)
	require.True(t, handled)
	defer cast.Release()
	assert.Equal(t, "0.123456789012345679", cast.ValueStr(0))

	loss.Report()
	assert.Contains(t, out.String(), `column "a": 1 value was cut`)
	assert.Contains(t, out.String(), `column "s": 1 value was cut to 18 decimals`)
}

func TestRescale128MatchesText(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for range 20_000 {
		num := decimal128.New(rng.Int63n(1<<rng.Intn(62)+1), rng.Uint64())
		if rng.Intn(2) == 0 {
			num = num.Negate()
		}
		if !num.FitsInPrecision(38) {
			continue
		}
		from, to, precision := rng.Intn(39), rng.Intn(39), 38
		text := num.ToString(int32(from))
		want, wantRounded, err := Parse128(text, precision, to)
		got, rounded, ok := rescale128(num, from, precision, to)
		require.Equal(t, err == nil, ok, "%s to scale %d", text, to)
		if ok {
			require.Equal(t, want, got, "%s to scale %d", text, to)
			require.Equal(t, wantRounded, rounded, "%s to scale %d", text, to)
		}
	}
}

func TestStreamLossWarnsImmediatelyAndOnce(t *testing.T) {
	out := captureOutput(t)
	loss := NewStreamLoss()
	for range 3 {
		loss.Add("public.t", "v", 38, 9, false, 1)
	}
	loss.Add("public.u", "v", 38, 9, false, 1)
	loss.Report()
	assert.Equal(t, 2, strings.Count(out.String(), "Warning:"), out.String())
	wider, text := strings.Index(out.String(), `--columns "v:decimal(38,18)"`), strings.Index(out.String(), `--columns "v:string"`)
	assert.Positive(t, wider)
	assert.Greater(t, text, wider, "a wider decimal is suggested before text")
	assert.Contains(t, out.String(), `table "public.t", column "v"`)
	assert.Contains(t, out.String(), `--columns "v:string"`)

	out.Reset()
	loss.Add("public.t", "w", 38, 18, false, 1)
	assert.NotContains(t, out.String(), "decimal(38,18)", "the column already has that type")
	assert.Contains(t, out.String(), `--columns "w:string"`)
}

func BenchmarkParse128(b *testing.B) {
	for _, text := range []string{"19.95", "0.1428571428571429", "12345678901234567890.123456789"} {
		b.Run(fmt.Sprint(len(text)), func(b *testing.B) {
			raw := []byte(text)
			for b.Loop() {
				if _, _, err := Parse128(raw, 38, 9); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestExpandExponent(t *testing.T) {
	for text, want := range map[string]string{
		"1e-12": ".000000000001", "-1.5e-05": "-.000015", "1.25e+03": "1250.", "1.25e+01": "12.5",
		"12.5": "12.5", "NaN": "NaN", "1e99999": "1e99999", "Infinity": "Infinity", "value": "value",
	} {
		assert.Equal(t, want, expandExponent(text), text)
	}
	num, rounded, err := Parse128(expandExponent("1e-12"), 20, 12)
	require.NoError(t, err)
	assert.False(t, rounded)
	assert.Equal(t, decimal128.FromI64(1), num)
}
