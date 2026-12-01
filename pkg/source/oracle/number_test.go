package oracle

import (
	"database/sql"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	_ "github.com/sijms/go-ora/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOracleNumberString(t *testing.T) {
	for _, tc := range []struct {
		raw  []byte
		want string
	}{
		{[]byte{0x80}, "0"},
		{[]byte{0xc1, 0x02}, "1"},
		{[]byte{0x3e, 0x64, 0x66}, "-1"},
		{[]byte{0xc2, 0x02}, "100"},
		{[]byte{0x3e, 0x64, 0x33, 0x66}, "-1.5"},
		{[]byte{0xc3, 0x02, 0x18, 0x2e, 0x44, 0x5a}, "12345.6789"},
		{[]byte{0x40, 0x64, 0x66}, "-0.0001"},
		{[]byte{0xc0, 0x0b}, "0.1"},
		{[]byte{0xbf, 0x0b}, "0.001"},
	} {
		got, err := oracleNumberString(tc.raw)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}

func appendBoth(t *testing.T, dt arrow.DataType, raw []byte, text string) (string, string) {
	t.Helper()
	fast := array.NewBuilder(memory.NewGoAllocator(), dt)
	slow := array.NewBuilder(memory.NewGoAllocator(), dt)
	defer fast.Release()
	defer slow.Release()
	require.NoError(t, appendOracleNumber(fast, raw))
	arrowconv.AppendValue(slow, text)
	a, b := fast.NewArray(), slow.NewArray()
	defer a.Release()
	defer b.Release()
	return a.ValueStr(0), b.ValueStr(0)
}

// TestRawNumbersMatchDriverStrings compares the RAW NUMBER path with what the
// driver's own NUMBER strings produce, for random values from a live server.
// Set INGESTR_ORACLE_DUMP_URI to a go-ora connection string to run it.
func TestRawNumbersMatchDriverStrings(t *testing.T) {
	uri := os.Getenv("INGESTR_ORACLE_DUMP_URI")
	if uri == "" {
		t.Skip("INGESTR_ORACLE_DUMP_URI not set")
	}
	db, err := sql.Open("oracle", uri)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	r := rand.New(rand.NewSource(7))
	types := []arrow.DataType{
		arrow.PrimitiveTypes.Int64,
		&arrow.Decimal128Type{Precision: 38, Scale: 9},
		&arrow.Decimal128Type{Precision: 18, Scale: 4},
		&arrow.Decimal128Type{Precision: 10, Scale: 0},
	}
	for i := 0; i < 600; i++ {
		var sb strings.Builder
		if r.Intn(2) == 0 {
			sb.WriteByte('-')
		}
		intDigits := r.Intn(25)
		for j := 0; j < intDigits; j++ {
			sb.WriteByte(byte('0' + r.Intn(10)))
		}
		if intDigits == 0 {
			sb.WriteByte('0')
		}
		if frac := r.Intn(14); frac > 0 {
			sb.WriteByte('.')
			for j := 0; j < frac; j++ {
				sb.WriteByte(byte('0' + r.Intn(10)))
			}
		}
		literal := sb.String()
		var text string
		var raw []byte
		query := fmt.Sprintf("SELECT TO_NUMBER('%s'), UTL_RAW.CAST_FROM_NUMBER(TO_NUMBER('%s')) FROM DUAL", literal, literal)
		require.NoError(t, db.QueryRow(query).Scan(&text, &raw))

		got, err := oracleNumberString(raw)
		require.NoError(t, err)
		require.Equal(t, text, got, literal)
		for _, dt := range types {
			fast, slow := appendBoth(t, dt, raw, text)
			require.Equalf(t, slow, fast, "%s as %s", literal, dt)
		}
	}
}
