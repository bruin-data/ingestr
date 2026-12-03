package oracle

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	_ "github.com/sijms/go-ora/v2"
	"github.com/stretchr/testify/require"
)

// TestTemporalSelectMatchesPlainColumns checks that the zoned select
// expressions decode to the same instants as the plain columns and
// SYS_EXTRACT_UTC did. Set INGESTR_ORACLE_DUMP_URI to run it.
func TestTemporalSelectMatchesPlainColumns(t *testing.T) {
	uri := os.Getenv("INGESTR_ORACLE_DUMP_URI")
	if uri == "" {
		t.Skip("INGESTR_ORACLE_DUMP_URI not set")
	}
	db, err := sql.Open("oracle", uri)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	const table = "INGESTR_TEMPORAL_SELECT"
	_, _ = db.Exec("DROP TABLE " + table + " PURGE")
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE " + table + " PURGE") })
	_, err = db.Exec("CREATE TABLE " + table + ` (ID NUMBER, D DATE, TS TIMESTAMP(9), TS0 TIMESTAMP(0),
		TZ TIMESTAMP(9) WITH TIME ZONE, LTZ TIMESTAMP(6) WITH LOCAL TIME ZONE)`)
	require.NoError(t, err)
	rows := []string{
		`1, DATE '2020-01-01', TIMESTAMP '2020-01-01 00:00:00.123456789', TIMESTAMP '2020-01-01 12:34:56', TIMESTAMP '2020-03-29 01:30:00.5 Europe/Istanbul', TIMESTAMP '2020-01-01 00:00:00 +00:00'`,
		`2, TO_DATE('0001-01-01 00:00:01','YYYY-MM-DD HH24:MI:SS'), TIMESTAMP '0001-01-01 00:00:00.000000001', TIMESTAMP '1969-12-31 23:59:59', TIMESTAMP '2021-03-28 03:30:00 Europe/Berlin', TIMESTAMP '1969-12-31 23:59:59.999999 -05:30'`,
		`3, TO_DATE('9999-12-31 23:59:59','YYYY-MM-DD HH24:MI:SS'), TIMESTAMP '9999-12-31 23:59:59.999999999', TIMESTAMP '9999-12-31 23:59:59', TIMESTAMP '2021-11-07 01:30:00 -05:00', TIMESTAMP '2021-11-07 01:30:00 America/New_York'`,
		`4, NULL, NULL, NULL, NULL, NULL`,
		`5, DATE '1582-10-15', TIMESTAMP '1900-02-28 23:00:00', TIMESTAMP '2000-02-29 00:00:00', TIMESTAMP '1900-01-01 00:00:00 +14:00', TIMESTAMP '2038-01-19 03:14:08 Asia/Kolkata'`,
	}
	for _, r := range rows {
		_, err = db.Exec("INSERT INTO " + table + " VALUES (" + r + ")")
		require.NoError(t, err)
	}

	read := func(selectList string) [][]any {
		res, err := db.Query(fmt.Sprintf("SELECT %s FROM %s ORDER BY ID", selectList, table))
		require.NoError(t, err)
		defer func() { _ = res.Close() }()
		var out [][]any
		for res.Next() {
			vals := make([]any, 5)
			ptrs := make([]any, 5)
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			require.NoError(t, res.Scan(ptrs...))
			out = append(out, vals)
		}
		require.NoError(t, res.Err())
		return out
	}
	plain := read(`D, TS, TS0, SYS_EXTRACT_UTC(TZ), SYS_EXTRACT_UTC(LTZ)`)
	zoned := read(`FROM_TZ(CAST(D AS TIMESTAMP(0)), '+00:00'), FROM_TZ(TS, '+00:00'), FROM_TZ(TS0, '+00:00'),
		FROM_TZ(SYS_EXTRACT_UTC(TZ), '+00:00'), FROM_TZ(SYS_EXTRACT_UTC(LTZ), '+00:00')`)
	require.Len(t, zoned, len(plain))
	for r := range plain {
		for c := range plain[r] {
			if plain[r][c] == nil {
				require.Nil(t, zoned[r][c], "row %d col %d", r, c)
				continue
			}
			p, z := plain[r][c].(time.Time), zoned[r][c].(time.Time)
			require.Truef(t, p.Equal(z), "row %d col %d: %v vs %v", r, c, p, z)
			require.Equal(t, p.UnixMicro(), z.UnixMicro())
			require.Equal(t, p.Location().String(), z.Location().String(), "row %d col %d", r, c)
		}
	}
}
