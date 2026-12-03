package oracle

import (
	"database/sql"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "github.com/sijms/go-ora/v2"
)

func dumpHex(b []byte) string {
	p := make([]string, len(b))
	for i, x := range b {
		p[i] = strconv.FormatInt(int64(x), 16)
	}
	return strings.Join(p, ",")
}

// TestEncodersMatchOracleDump compares the direct-path encoders with the bytes a
// live server stores for random values. Set INGESTR_ORACLE_DUMP_URI to a go-ora
// connection string to run it.
func TestEncodersMatchOracleDump(t *testing.T) {
	uri := os.Getenv("INGESTR_ORACLE_DUMP_URI")
	if uri == "" {
		t.Skip("INGESTR_ORACLE_DUMP_URI not set")
	}
	db, err := sql.Open("oracle", uri)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	_, _ = db.Exec("DROP TABLE INGESTR_ENCODER_DUMP PURGE")
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE INGESTR_ENCODER_DUMP PURGE") })
	if _, err := db.Exec("CREATE TABLE INGESTR_ENCODER_DUMP (TS TIMESTAMP(6), TZ TIMESTAMP(6) WITH TIME ZONE, DT DATE)"); err != nil {
		t.Fatal(err)
	}
	check := func(expr string, got []byte) {
		var d string
		q := "SELECT DUMP(" + expr + ",16) FROM DUAL"
		col := ""
		switch {
		case strings.HasPrefix(expr, "FROM_TZ"):
			col = "TZ"
		case strings.HasPrefix(expr, "CAST(TO_TIMESTAMP"):
			col = "TS"
		case strings.HasPrefix(expr, "TO_DATE"):
			col = "DT"
		}
		if col != "" {
			_, _ = db.Exec("DELETE FROM INGESTR_ENCODER_DUMP")
			if _, err := db.Exec("INSERT INTO INGESTR_ENCODER_DUMP (" + col + ") VALUES (" + expr + ")"); err != nil {
				t.Fatal(err)
			}
			q = "SELECT DUMP(" + col + ",16) FROM INGESTR_ENCODER_DUMP"
		}
		if err := db.QueryRow(q).Scan(&d); err != nil {
			t.Fatalf("%s: %v", expr, err)
		}
		if !strings.HasSuffix(d, ": "+dumpHex(got)) {
			t.Errorf("%s: oracle %s, ours %s", expr, d, dumpHex(got))
		}
	}
	for i := 0; i < 400; i++ {
		scale := r.Intn(12)
		ndig := 1 + r.Intn(38)
		var sb strings.Builder
		for j := 0; j < ndig; j++ {
			sb.WriteByte(byte('0' + r.Intn(10)))
		}
		if r.Intn(3) == 0 {
			sb.WriteString(strings.Repeat("0", r.Intn(6)))
		}
		digits := sb.String()
		if len(digits) > 38 {
			digits = digits[:38]
		}
		neg := r.Intn(2) == 0
		lit := digits
		if scale > 0 {
			for len(lit) <= scale {
				lit = "0" + lit
			}
			lit = lit[:len(lit)-scale] + "." + lit[len(lit)-scale:]
		}
		if neg {
			lit = "-" + lit
		}
		got, ok := encodeOracleNumber(nil, neg, []byte(digits), scale)
		if !ok {
			t.Errorf("not ok %s", lit)
			continue
		}
		check("TO_NUMBER('"+lit+"')", got)
	}
	for _, v := range []int64{0, 1, -1, 7, 100, -100, math.MaxInt64, math.MinInt64 + 1, 1000000, 32767, -32768} {
		neg := v < 0
		s := strconv.FormatInt(v, 10)
		got, _ := encodeOracleNumber(nil, neg, []byte(strings.TrimPrefix(s, "-")), 0)
		check(s, got)
	}
	for i := 0; i < 200; i++ {
		f := r.NormFloat64() * math.Pow(10, float64(r.Intn(40)-20))
		check(fmt.Sprintf("TO_BINARY_DOUBLE('%s')", strconv.FormatFloat(f, 'e', -1, 64)), encodeOracleBinaryDouble(nil, f))
		f32 := float32(f)
		check(fmt.Sprintf("TO_BINARY_FLOAT('%s')", strconv.FormatFloat(float64(f32), 'e', -1, 32)), encodeOracleBinaryFloat(nil, f32))
	}
	check("TO_BINARY_DOUBLE(0)", encodeOracleBinaryDouble(nil, math.Copysign(0, -1)))
	check("BINARY_DOUBLE_NAN", encodeOracleBinaryDouble(nil, math.NaN()))
	check("BINARY_DOUBLE_INFINITY", encodeOracleBinaryDouble(nil, math.Inf(1)))
	check("-BINARY_DOUBLE_INFINITY", encodeOracleBinaryDouble(nil, math.Inf(-1)))
	check("BINARY_FLOAT_NAN", encodeOracleBinaryFloat(nil, float32(math.NaN())))
	for i := 0; i < 100; i++ {
		ts := time.Unix(r.Int63n(253402300799+62135596800)-62135596800, 0).UTC()
		if r.Intn(2) == 0 {
			ts = ts.Add(time.Duration(r.Intn(1000000)) * time.Microsecond)
		}
		lit := ts.Format("2006-01-02 15:04:05.000000")
		check("CAST(TO_TIMESTAMP('"+lit+"','YYYY-MM-DD HH24:MI:SS.FF6') AS TIMESTAMP(6))", encodeOracleTimestamp(nil, ts))
		check("FROM_TZ(CAST(TO_TIMESTAMP('"+lit+"','YYYY-MM-DD HH24:MI:SS.FF6') AS TIMESTAMP(6)),'UTC')", encodeOracleTimestampUTC(nil, ts))
		check("TO_DATE('"+ts.Format("2006-01-02 15:04:05")+"','YYYY-MM-DD HH24:MI:SS')", appendOracleDateTime(nil, ts))
	}
}
