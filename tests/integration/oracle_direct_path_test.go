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

// TestOracleDirectPathManyConcurrentTables writes more staging tables at once
// than the connection pool holds, with every input kept open until all writers
// have taken a batch, as the multi-table router does.
func TestOracleDirectPathManyConcurrentTables(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	suffix := uniqueSuffix()

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	const tables = 12
	names := make([]string, tables)
	inputs := make([]chan source.RecordBatchResult, tables)
	for i := range names {
		names[i] = fmt.Sprintf("DP_MANY_%d_%s", i, suffix)
		table := names[i]
		t.Cleanup(func() { _ = dest.Exec(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: table, Schema: oracleDirectPathSchema, DropFirst: true}))
		inputs[i] = make(chan source.RecordBatchResult)
	}

	errs := make(chan error, tables)
	for i := range names {
		go func() {
			errs <- dest.WriteParallel(ctx, inputs[i], destination.WriteOptions{Table: names[i], Schema: oracleDirectPathSchema, StagingTable: true, Parallelism: 4})
		}()
	}
	const batches = 12
	for b := range batches {
		for i := range inputs {
			record := oracleDirectPathRecord(t, b*10, 10, func(int) string { return "x" })
			select {
			case inputs[i] <- source.RecordBatchResult{Batch: record}:
			case <-ctx.Done():
				record.Release()
				t.Fatalf("writer for %s stopped taking batches: %v", names[i], ctx.Err())
			}
		}
	}
	for i := range inputs {
		close(inputs[i])
	}
	for range names {
		require.NoError(t, <-errs)
	}
	for _, table := range names {
		var rows int
		require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&rows))
		require.Equal(t, batches*10, rows)
	}
}

// TestOracleDirectPathInsertsUnencodableBatches covers a staging table whose
// batches have no direct-path encoding, so every batch takes the INSERT path.
func TestOracleDirectPathInsertsUnencodableBatches(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	table := "DP_TIME_" + uniqueSuffix()

	dest := oracledest.NewOracleDestination()
	require.NoError(t, dest.Connect(ctx, oracleDest.uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { _ = dest.Exec(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })

	tableSchema := &schema.TableSchema{Columns: []schema.Column{
		{Name: "id", DataType: schema.TypeInt64},
		{Name: "at", DataType: schema.TypeTime, Nullable: true},
	}}
	require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: table, Schema: tableSchema, DropFirst: true}))
	fields := make([]arrow.Field, len(tableSchema.Columns))
	for i, col := range tableSchema.Columns {
		fields[i] = arrow.Field{Name: col.Name, Type: schema.DataTypeToArrowType(col), Nullable: col.Nullable}
	}
	arrowSchema := arrow.NewSchema(fields, nil)

	const batches, rows = 8, 25
	ch := make(chan source.RecordBatchResult, batches)
	for b := range batches {
		builder := array.NewRecordBuilder(memory.NewGoAllocator(), arrowSchema)
		for r := range rows {
			builder.Field(0).(*array.Int64Builder).Append(int64(b*rows + r))
			builder.Field(1).AppendNull()
		}
		ch <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
		builder.Release()
	}
	close(ch)
	require.NoError(t, dest.WriteParallel(ctx, ch, destination.WriteOptions{Table: table, Schema: tableSchema, StagingTable: true, Parallelism: 4}))

	var count, distinct int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT ID) FROM "+table).Scan(&count, &distinct))
	require.Equal(t, batches*rows, count)
	require.Equal(t, batches*rows, distinct)
}

// TestOracleInsertNaiveTimestampsIntoZonedColumns: go-ora sets each session's
// TIME_ZONE to the client's offset at login, so naive values bound as plain
// TIMESTAMPs would be read as client-local time by zoned columns. Not parallel:
// it swaps time.Local while the destination connects.
func TestOracleInsertNaiveTimestampsIntoZonedColumns(t *testing.T) {
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	ctx := t.Context()
	table := "DP_NAIVE_TZ_" + uniqueSuffix()

	newYork, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	local := time.Local
	time.Local = newYork
	dest := oracledest.NewOracleDestination()
	err = dest.Connect(ctx, oracleDest.uri)
	time.Local = local
	require.NoError(t, err)
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	t.Cleanup(func() { _ = dest.Exec(context.Background(), fmt.Sprintf("DROP TABLE %s PURGE", table)) })

	require.NoError(t, dest.Exec(ctx, fmt.Sprintf(`CREATE TABLE %s (ID NUMBER(10), TS TIMESTAMP(6), TSTZ TIMESTAMP(6) WITH TIME ZONE,
		LTZ TIMESTAMP(6) WITH LOCAL TIME ZONE, D DATE, DTZ TIMESTAMP(6) WITH TIME ZONE)`, table)))

	at := time.Date(2024, 1, 2, 3, 4, 5, 6000, time.UTC)
	day := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	naive := &arrow.TimestampType{Unit: arrow.Microsecond}
	arrowSchema := arrow.NewSchema([]arrow.Field{
		{Name: "ID", Type: arrow.PrimitiveTypes.Int64},
		{Name: "TS", Type: naive},
		{Name: "TSTZ", Type: naive},
		{Name: "LTZ", Type: naive},
		{Name: "D", Type: arrow.FixedWidthTypes.Date32},
		{Name: "DTZ", Type: arrow.FixedWidthTypes.Date32},
	}, nil)
	builder := array.NewRecordBuilder(memory.NewGoAllocator(), arrowSchema)
	builder.Field(0).(*array.Int64Builder).Append(1)
	for c := 1; c <= 3; c++ {
		builder.Field(c).(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
	}
	builder.Field(4).(*array.Date32Builder).Append(arrow.Date32FromTime(day))
	builder.Field(5).(*array.Date32Builder).Append(arrow.Date32FromTime(day))
	ch := make(chan source.RecordBatchResult, 1)
	ch <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
	builder.Release()
	close(ch)
	require.NoError(t, dest.WriteParallel(ctx, ch, destination.WriteOptions{Table: table, Parallelism: 1}))

	var ts, tstz, ltz, d, dtz string
	require.NoError(t, db.QueryRowContext(ctx, fmt.Sprintf(`SELECT TO_CHAR(TS, 'YYYY-MM-DD HH24:MI:SS.FF6'),
		TO_CHAR(SYS_EXTRACT_UTC(TSTZ), 'YYYY-MM-DD HH24:MI:SS.FF6'), TO_CHAR(SYS_EXTRACT_UTC(LTZ), 'YYYY-MM-DD HH24:MI:SS.FF6'),
		TO_CHAR(D, 'YYYY-MM-DD HH24:MI:SS'), TO_CHAR(SYS_EXTRACT_UTC(DTZ), 'YYYY-MM-DD HH24:MI:SS') FROM %s`, table)).Scan(&ts, &tstz, &ltz, &d, &dtz))
	require.Equal(t, "2024-01-02 03:04:05.000006", ts)
	require.Equal(t, "2024-01-02 03:04:05.000006", tstz)
	require.Equal(t, "2024-01-02 03:04:05.000006", ltz)
	require.Equal(t, "2024-01-02 00:00:00", d)
	require.Equal(t, "2024-01-02 00:00:00", dtz)
}
