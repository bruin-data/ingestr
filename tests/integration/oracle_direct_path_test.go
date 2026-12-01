//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	oracledest "github.com/bruin-data/ingestr/pkg/destination/oracle"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	_ "github.com/sijms/go-ora/v2"
	"github.com/stretchr/testify/require"
)

var oracleDirectPathSchema = &schema.TableSchema{Columns: []schema.Column{
	{Name: "id", DataType: schema.TypeInt64},
	{Name: "small", DataType: schema.TypeInt16, Nullable: true},
	{Name: "flag", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "amount", DataType: schema.TypeDecimal, Precision: 38, Scale: 9, Nullable: true},
	{Name: "ratio", DataType: schema.TypeFloat64, Nullable: true},
	{Name: "ratio32", DataType: schema.TypeFloat32, Nullable: true},
	{Name: "label", DataType: schema.TypeString, MaxLength: 4, Nullable: true},
	{Name: "body", DataType: schema.TypeString, MaxLength: 4000, Nullable: true},
	{Name: "raw", DataType: schema.TypeBinary, MaxLength: 16, Nullable: true},
	{Name: "day", DataType: schema.TypeDate, Nullable: true},
	{Name: "at", DataType: schema.TypeTimestamp, Nullable: true},
	{Name: "at_tz", DataType: schema.TypeTimestampTZ, Nullable: true},
}}

// oracleDirectPathRecord builds edge values the INSERT path stores faithfully;
// it mangles NaN, infinities and extreme doubles, so those are tested separately.
func oracleDirectPathRecord(t *testing.T, firstID, rows int, label func(int) string, floats ...float64) arrow.RecordBatch {
	t.Helper()
	fields := make([]arrow.Field, len(oracleDirectPathSchema.Columns))
	for i, col := range oracleDirectPathSchema.Columns {
		fields[i] = arrow.Field{Name: col.Name, Type: schema.DataTypeToArrowType(col), Nullable: col.Nullable}
	}
	b := array.NewRecordBuilder(memory.NewGoAllocator(), arrow.NewSchema(fields, nil))
	defer b.Release()

	if len(floats) == 0 {
		floats = []float64{0, math.Copysign(0, -1), 1.0 / 3, -2.5, 1e10, 123.456}
	}
	decimals := []string{"0", "-0.000000001", "0.1", "1", "-1", "100", "12345678901234567890123456789.123456789", "-99999999999999999999999999999.999999999", "0.000001"}
	times := []time.Time{
		time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(9999, 12, 31, 23, 59, 59, 999990000, time.UTC),
		time.Date(2020, 2, 29, 12, 0, 0, 0, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 59, 1000, time.UTC),
	}
	for i := 0; i < rows; i++ {
		null := i%11 == 5
		b.Field(0).(*array.Int64Builder).Append(int64(firstID + i))
		for c := 1; c < len(fields); c++ {
			if null {
				b.Field(c).AppendNull()
			}
		}
		if null {
			continue
		}
		b.Field(1).(*array.Int16Builder).Append(int16(i%65536 - 32768))
		b.Field(2).(*array.BooleanBuilder).Append(i%2 == 0)
		d, err := decimal128.FromString(decimals[i%len(decimals)], 38, 9)
		require.NoError(t, err)
		b.Field(3).(*array.Decimal128Builder).Append(d)
		b.Field(4).(*array.Float64Builder).Append(floats[i%len(floats)])
		b.Field(5).(*array.Float32Builder).Append(float32(floats[i%len(floats)]))
		b.Field(6).(*array.StringBuilder).Append(label(i))
		b.Field(7).(*array.StringBuilder).Append(strings.Repeat("ß", i%2000))
		b.Field(8).(*array.BinaryBuilder).Append([]byte(fmt.Sprintf("r%04d", i%1000))[:i%5])
		ts := times[i%len(times)].Add(time.Duration(i%3) * time.Microsecond)
		b.Field(9).(*array.Date32Builder).Append(arrow.Date32FromTime(ts))
		b.Field(10).(*array.TimestampBuilder).Append(arrow.Timestamp(ts.UnixMicro()))
		b.Field(11).(*array.TimestampBuilder).Append(arrow.Timestamp(ts.UnixMicro()))
	}
	return b.NewRecordBatch()
}

func writeOracleDirectPathTable(ctx context.Context, dest *oracledest.OracleDestination, table string, staging bool, records ...arrow.RecordBatch) error {
	if err := dest.PrepareTable(ctx, destination.PrepareOptions{Table: table, Schema: oracleDirectPathSchema, DropFirst: true}); err != nil {
		return err
	}
	ch := make(chan source.RecordBatchResult, len(records))
	for _, record := range records {
		record.Retain()
		ch <- source.RecordBatchResult{Batch: record}
	}
	close(ch)
	return dest.WriteParallel(ctx, ch, destination.WriteOptions{Table: table, Schema: oracleDirectPathSchema, StagingTable: staging, Parallelism: 3})
}

// TestOracleDirectPathMatchesInsertBytes loads the same edge values through the
// direct-path staging writer and the INSERT writer and requires byte-identical
// storage, since direct-path rows bypass the server's conversions.
func TestOracleDirectPathMatchesInsertBytes(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	suffix := uniqueSuffix()
	direct, inserted := "DP_DIRECT_"+suffix, "DP_INSERT_"+suffix

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() {
		for _, table := range []string{direct, inserted} {
			_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table))
		}
	})

	labels := []string{"", "a", "ab c", "éé€😀", " ", "x"}
	label := func(i int) string { return labels[i%len(labels)] }
	first, second := oracleDirectPathRecord(t, -1500, 3000, label), oracleDirectPathRecord(t, 1500, 1500, label)
	defer first.Release()
	defer second.Release()

	require.NoError(t, writeOracleDirectPathTable(ctx, dest, direct, true, first, second))
	require.NoError(t, writeOracleDirectPathTable(ctx, dest, inserted, false, first, second))

	var directRows, insertedRows int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+direct).Scan(&directRows))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+inserted).Scan(&insertedRows))
	require.Equal(t, 4500, directRows)
	require.Equal(t, 4500, insertedRows)

	for _, col := range []string{"SMALL", "FLAG", "AMOUNT", "RATIO", "RATIO32", "LABEL", "BODY", "RAW", "DAY", "AT", "AT_TZ"} {
		var mismatches int
		query := fmt.Sprintf(`SELECT COUNT(*) FROM %s d JOIN %s i ON d.ID = i.ID
			WHERE DECODE(DUMP(d."%s"), DUMP(i."%s"), 0, 1) = 1`, direct, inserted, col, col)
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&mismatches))
		require.Zerof(t, mismatches, "column %s differs between direct-path and INSERT loads", col)
	}

	require.NoError(t, dest.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD PRIMARY KEY (ID)", direct)))
	var indexed, scanned int
	require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf("SELECT /*+ INDEX(t) */ COUNT(*) FROM %s t WHERE ID BETWEEN -10 AND 10", direct)).Scan(&indexed))
	require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf("SELECT /*+ FULL(t) */ COUNT(*) FROM %s t WHERE ID BETWEEN -10 AND 10", direct)).Scan(&scanned))
	require.Equal(t, 21, indexed)
	require.Equal(t, scanned, indexed)
}

// TestOracleDirectPathFallsBackToInsertErrors keeps INSERT's error for a value the
// column cannot hold instead of streaming it into the table.
func TestOracleDirectPathFallsBackToInsertErrors(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	table := "DP_REJECT_" + uniqueSuffix()

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	t.Cleanup(func() { _ = dest.Exec(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })

	good := oracleDirectPathRecord(t, 0, 100, func(int) string { return "ok" })
	bad := oracleDirectPathRecord(t, 100, 100, func(i int) string {
		if i == 42 {
			return "too long"
		}
		return "ok"
	})
	defer good.Release()
	defer bad.Release()

	err := writeOracleDirectPathTable(ctx, dest, table, true, good, bad)
	require.ErrorContains(t, err, "ORA-12899")
}

func TestOracleDirectPathStoresSpecialDoubles(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	table := "DP_DOUBLE_" + uniqueSuffix()

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })

	expected := []string{"BINARY_DOUBLE_NAN", "BINARY_DOUBLE_INFINITY", "-BINARY_DOUBLE_INFINITY", "TO_BINARY_DOUBLE('-1E300')", "TO_BINARY_DOUBLE('4.9406564584124654E-324')", "TO_BINARY_DOUBLE(0)"}
	record := oracleDirectPathRecord(t, 0, len(expected), func(int) string { return "x" },
		math.NaN(), math.Inf(1), math.Inf(-1), -1e300, 5e-324, math.Copysign(0, -1))
	defer record.Release()
	require.NoError(t, writeOracleDirectPathTable(ctx, dest, table, true, record))

	for i, literal := range expected {
		if i%11 == 5 {
			continue
		}
		var same int
		query := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE ID = %d AND DUMP("RATIO") = DUMP(%s)`, table, i, literal)
		require.NoError(t, db.QueryRowContext(ctx, query).Scan(&same))
		require.Equalf(t, 1, same, "row %d should store %s", i, literal)
	}
}

// TestOracleDirectPathRejectsDuplicatePrimaryKeys: direct-path loads do not
// enforce unique keys, they leave the index UNUSABLE, which must fail the load.
func TestOracleDirectPathRejectsDuplicatePrimaryKeys(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	table := "DP_DUPKEY_" + uniqueSuffix()

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	t.Cleanup(func() { _ = dest.Exec(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })

	require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: table, Schema: oracleDirectPathSchema, PrimaryKeys: []string{"id"}, DropFirst: true}))
	first := oracleDirectPathRecord(t, 0, 100, func(int) string { return "a" })
	overlapping := oracleDirectPathRecord(t, 50, 100, func(int) string { return "b" })
	defer first.Release()
	defer overlapping.Release()

	ch := make(chan source.RecordBatchResult, 2)
	ch <- source.RecordBatchResult{Batch: first}
	ch <- source.RecordBatchResult{Batch: overlapping}
	first.Retain()
	overlapping.Retain()
	close(ch)
	err := dest.WriteParallel(ctx, ch, destination.WriteOptions{Table: table, Schema: oracleDirectPathSchema, StagingTable: true, Parallelism: 2})
	require.ErrorContains(t, err, "duplicate primary key")
}
