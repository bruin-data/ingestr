package oracle

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/converters"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeBinaryFloatsMatchDriverWithoutMutating(t *testing.T) {
	for _, v := range []float64{0, math.Copysign(0, -1), 1.5, -2.25, math.MaxFloat64, math.SmallestNonzeroFloat64, math.Inf(1), math.Inf(-1)} {
		raw := converters.EncodeFloat64(v)
		if v == 0 {
			raw = []byte{0x80, 0, 0, 0, 0, 0, 0, 0}
		}
		before := bytes.Clone(raw)
		got, err := decodeBinaryDouble(raw)
		require.NoError(t, err)
		assert.Equal(t, before, raw, "input must not change")
		assert.Equal(t, math.Float64bits(converters.ConvertBinaryDouble(bytes.Clone(raw))), math.Float64bits(got), "%v", v)
	}
	nan := []byte{0xff, 0xf8, 0, 0, 0, 0, 0, 0}
	got, err := decodeBinaryDouble(nan)
	require.NoError(t, err)
	assert.True(t, math.IsNaN(got))

	for _, v := range []float32{1.5, -3, math.MaxFloat32, float32(math.Inf(-1))} {
		raw := converters.EncodeFloat32(v)
		before := bytes.Clone(raw)
		got, err := decodeBinaryFloat(raw)
		require.NoError(t, err)
		assert.Equal(t, before, raw)
		assert.Equal(t, converters.ConvertBinaryFloat(bytes.Clone(raw)), got)
	}
	_, err = decodeBinaryDouble([]byte{1, 2})
	assert.Error(t, err)
}

// appendRawValue must store what the regular path stores for the value the
// driver would have decoded.
func TestAppendRawValueMatchesDriverValues(t *testing.T) {
	ts := time.Date(2021, 11, 7, 1, 30, 0, 123456000, time.UTC)
	cases := []struct {
		name   string
		typ    goora.TNSType
		dt     arrow.DataType
		raw    []byte
		driver any
	}{
		{"utf8 text", goora.NCHAR, arrow.BinaryTypes.String, []byte("héllo 😀"), "héllo 😀"},
		{"text into int column", goora.CHAR, arrow.PrimitiveTypes.Int64, []byte("42"), "42"},
		{"number decimal", goora.NUMBER, &arrow.Decimal128Type{Precision: 18, Scale: 4}, []byte{0xc3, 0x02, 0x18, 0x2e, 0x44, 0x5a}, "12345.6789"},
		{"number int", goora.NUMBER, arrow.PrimitiveTypes.Int64, []byte{0x3e, 0x64, 0x66}, "-1"},
		{"binary double", goora.IBDouble, arrow.PrimitiveTypes.Float64, converters.EncodeFloat64(2.5), 2.5},
		{"binary float", goora.IBFloat, arrow.PrimitiveTypes.Float64, converters.EncodeFloat32(1.25), float32(1.25)},
		{"raw", goora.RAW, arrow.BinaryTypes.Binary, []byte{0xde, 0xad}, []byte{0xde, 0xad}},
		{"timestamp tz", goora.TimeStampTZ_DTY, &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}, append(converters.EncodeTimeStamp(ts, false, false), 0xd0, 0x04), ts},
		{"date", goora.DATE, arrow.FixedWidthTypes.Date32, converters.EncodeDate(ts), time.Date(2021, 11, 7, 1, 30, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fast := array.NewBuilder(memory.NewGoAllocator(), tc.dt)
			slow := array.NewBuilder(memory.NewGoAllocator(), tc.dt)
			defer fast.Release()
			defer slow.Release()
			require.NoError(t, appendRawValue(fast, tc.typ, tc.raw))
			require.NoError(t, appendRawValue(fast, tc.typ, nil))
			arrowconv.AppendValue(slow, tc.driver)
			slow.AppendNull()
			a, b := fast.NewArray(), slow.NewArray()
			defer a.Release()
			defer b.Release()
			assert.True(t, array.Equal(a, b), "raw %v vs driver %v", a, b)
		})
	}
}

type fakeRawRows struct {
	rows [][][]byte
	err  error
}

func (f *fakeRawRows) NextRaw(dest [][]byte) error {
	if len(f.rows) == 0 {
		if f.err != nil {
			return f.err
		}
		return io.EOF
	}
	copy(dest, f.rows[0])
	f.rows = f.rows[1:]
	return nil
}

func TestRawRowPipeKeepsOrderAndReportsErrors(t *testing.T) {
	var rows [][][]byte
	for i := range 3000 {
		rows = append(rows, [][]byte{{byte(i)}, {byte(i >> 8)}})
	}
	src := &fakeRawRows{rows: rows}
	pipe := newRawRowPipe(t.Context(), src, 2)
	defer pipe.Close()
	got := make([][]byte, 2)
	for i := range 3000 {
		require.NoError(t, pipe.NextRaw(got))
		require.Equal(t, []byte{byte(i)}, got[0])
		require.Equal(t, []byte{byte(i >> 8)}, got[1])
	}
	require.ErrorIs(t, pipe.NextRaw(got), io.EOF)

	failing := newRawRowPipe(t.Context(), &fakeRawRows{rows: rows[:5], err: errors.New("boom")}, 2)
	defer failing.Close()
	var err error
	for err == nil {
		err = failing.NextRaw(got)
	}
	require.ErrorContains(t, err, "boom")

	ctx, cancel := context.WithCancel(t.Context())
	blocked := newRawRowPipe(ctx, &fakeRawRows{rows: rows}, 2)
	cancel()
	blocked.Close()
}
