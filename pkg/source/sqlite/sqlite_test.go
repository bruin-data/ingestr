package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSQLitePath(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      string
		wantErr   bool
		errSubstr string
	}{
		{
			name: "absolute path",
			uri:  "sqlite:///Users/test/data.db",
			want: "/Users/test/data.db",
		},
		{
			name: "relative path",
			uri:  "sqlite://data.db",
			want: "data.db",
		},
		{
			name: "relative with dot",
			uri:  "sqlite://./data.db",
			want: "./data.db",
		},
		{
			name: "single slash filename treated as relative",
			uri:  "sqlite:///data.db",
			want: "./data.db",
		},
		{
			name:      "empty path",
			uri:       "sqlite://",
			wantErr:   true,
			errSubstr: "empty file path",
		},
		{
			name:      "wrong scheme",
			uri:       "postgres://localhost/db",
			wantErr:   true,
			errSubstr: "invalid sqlite URI",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSQLitePath(tt.uri)
			if tt.wantErr {
				require.Error(t, err)
				if tt.errSubstr != "" {
					assert.Contains(t, err.Error(), tt.errSubstr)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMapSQLiteToDataType(t *testing.T) {
	tests := []struct {
		name      string
		sqlType   string
		wantType  schema.DataType
		wantPrec  int
		wantScale int
	}{
		{"BOOLEAN", "BOOLEAN", schema.TypeBoolean, 0, 0},
		{"BOOL", "BOOL", schema.TypeBoolean, 0, 0},
		{"TINYINT", "TINYINT", schema.TypeInt64, 0, 0},
		{"SMALLINT", "SMALLINT", schema.TypeInt64, 0, 0},
		{"INT2", "INT2", schema.TypeInt64, 0, 0},
		{"MEDIUMINT", "MEDIUMINT", schema.TypeInt64, 0, 0},
		{"INT", "INT", schema.TypeInt64, 0, 0},
		{"INTEGER", "INTEGER", schema.TypeInt64, 0, 0},
		{"INT4", "INT4", schema.TypeInt64, 0, 0},
		{"BIGINT", "BIGINT", schema.TypeInt64, 0, 0},
		{"INT8", "INT8", schema.TypeInt64, 0, 0},
		{"REAL", "REAL", schema.TypeFloat64, 0, 0},
		{"DOUBLE", "DOUBLE", schema.TypeFloat64, 0, 0},
		{"DOUBLE PRECISION", "DOUBLE PRECISION", schema.TypeFloat64, 0, 0},
		{"FLOAT", "FLOAT", schema.TypeFloat64, 0, 0},
		{"DECIMAL bare", "DECIMAL", schema.TypeDecimal, 38, 9},
		{"DECIMAL(10,2)", "DECIMAL(10,2)", schema.TypeDecimal, 10, 2},
		{"NUMERIC bare", "NUMERIC", schema.TypeDecimal, 38, 9},
		{"NUMERIC(20,5)", "NUMERIC(20,5)", schema.TypeDecimal, 20, 5},
		{"TEXT", "TEXT", schema.TypeString, 0, 0},
		{"VARCHAR(50)", "VARCHAR(50)", schema.TypeString, 0, 0},
		{"CHARACTER", "CHARACTER", schema.TypeString, 0, 0},
		{"CHAR(10)", "CHAR(10)", schema.TypeString, 0, 0},
		{"CLOB", "CLOB", schema.TypeString, 0, 0},
		{"NVARCHAR(100)", "NVARCHAR(100)", schema.TypeString, 0, 0},
		{"NCHAR(10)", "NCHAR(10)", schema.TypeString, 0, 0},
		{"BLOB", "BLOB", schema.TypeBinary, 0, 0},
		{"DATE", "DATE", schema.TypeDate, 0, 0},
		{"TIME", "TIME", schema.TypeTime, 0, 0},
		{"DATETIME", "DATETIME", schema.TypeTimestampTZ, 0, 0},
		{"TIMESTAMP", "TIMESTAMP", schema.TypeTimestamp, 0, 0},
		{"JSON", "JSON", schema.TypeJSON, 0, 0},
		{"UUID", "UUID", schema.TypeUUID, 0, 0},
		{"empty type defaults to string", "", schema.TypeString, 0, 0},
		{"unknown type defaults to string", "GEOMETRY", schema.TypeString, 0, 0},
		{"case insensitive", "integer", schema.TypeInt64, 0, 0},
		{"whitespace trimmed", "  TEXT  ", schema.TypeString, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dt, prec, scale := MapSQLiteToDataType(tt.sqlType)
			assert.Equal(t, tt.wantType, dt, "data type mismatch")
			assert.Equal(t, tt.wantPrec, prec, "precision mismatch")
			assert.Equal(t, tt.wantScale, scale, "scale mismatch")
		})
	}
}

func TestBuildSelectQueryAddsExtractPartitionPredicate(t *testing.T) {
	intervalStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	intervalEnd := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	windowStart := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	windowEnd := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)

	query := buildSelectQuery("orders", []schema.Column{
		{Name: "id"},
		{Name: "created_at"},
	}, source.ReadOptions{
		IncrementalKey:        "updated_at",
		IntervalStart:         &intervalStart,
		IntervalEnd:           &intervalEnd,
		ExtractPartitionBy:    "created_at",
		ExtractPartitionStart: &windowStart,
		ExtractPartitionEnd:   &windowEnd,
	})

	want := "SELECT \"id\", \"created_at\" FROM \"orders\" WHERE \"updated_at\" >= '2026-01-01 00:00:00' AND \"updated_at\" <= '2026-01-31 00:00:00' AND \"created_at\" >= '2026-01-08 00:00:00' AND \"created_at\" < '2026-01-15 00:00:00'"
	if query != want {
		t.Fatalf("query = %q, want %q", query, want)
	}
}

func TestReadIntervalOnDateColumn(t *testing.T) {
	ctx := context.Background()
	src := NewSQLiteSource()
	uri := "sqlite:///" + filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, src.Connect(ctx, uri))
	t.Cleanup(func() { require.NoError(t, src.Close(ctx)) })

	_, err := src.db.ExecContext(ctx, `
		CREATE TABLE orders (id INTEGER, day DATE);
		INSERT INTO orders VALUES
			(1, '2024-01-01'),
			(2, '2024-01-02'),
			(3, '2024-01-03'),
			(4, '2024-01-03 00:00:00'),
			(5, '2024-01-03 12:00:00'),
			(6, '2024-01-04');
	`)
	require.NoError(t, err)

	table, err := src.GetTable(ctx, source.TableRequest{Name: "orders", IncrementalKey: "day"})
	require.NoError(t, err)

	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		opts source.ReadOptions
	}{
		{name: "incremental key only"},
		{name: "partitioned by the incremental key", opts: source.ReadOptions{ExtractPartitionBy: "day", ExtractPartitionInterval: 24 * time.Hour}},
		{name: "partitioned by another column", opts: source.ReadOptions{ExtractPartitionBy: "id", ExtractPartitionNumericInterval: 2}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := tt.opts
			opts.IncrementalKey = "day"
			opts.IntervalStart = &start
			opts.IntervalEnd = &end
			records, err := table.Read(ctx, opts)
			require.NoError(t, err)

			var ids []int64
			for result := range records {
				require.NoError(t, result.Err)
				ids = append(ids, result.Batch.Column(0).(*array.Int64).Int64Values()...)
				result.Batch.Release()
			}
			assert.ElementsMatch(t, []int64{2, 3, 4, 5}, ids)
		})
	}
}

func TestCustomQueryExtractPartitioning(t *testing.T) {
	ctx := context.Background()
	src := NewSQLiteSource()
	uri := "sqlite:///" + filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, src.Connect(ctx, uri))
	t.Cleanup(func() { require.NoError(t, src.Close(ctx)) })

	_, err := src.db.ExecContext(ctx, `
		CREATE TABLE events (id INTEGER, created_at TIMESTAMP);
		INSERT INTO events VALUES
			(1, '2026-01-01 00:00:00'),
			(2, '2026-01-01 12:00:00'),
			(3, '2026-01-02 00:00:00'),
			(4, '2026-01-03 00:00:00');
	`)
	require.NoError(t, err)

	table, err := src.GetTable(ctx, source.TableRequest{
		Name:           "query:SELECT id, created_at AS partition_ts FROM events;",
		IncrementalKey: "partition_ts",
	})
	require.NoError(t, err)

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC)
	opts := source.ReadOptions{
		IncrementalKey:           "partition_ts",
		IntervalStart:            &start,
		IntervalEnd:              &end,
		ExtractPartitionBy:       "partition_ts",
		ExtractPartitionInterval: 24 * time.Hour,
		Parallelism:              2,
	}
	provider, ok := table.(source.ReadSchemaProvider)
	require.True(t, ok)
	opts.Schema, err = provider.GetReadSchema(ctx, opts)
	require.NoError(t, err)
	_, err = source.ValidateExtractPartitionColumn(opts.Schema, opts.ExtractPartitionBy)
	require.NoError(t, err)

	records, err := table.Read(ctx, opts)
	require.NoError(t, err)
	rowCount := int64(0)
	for result := range records {
		require.NoError(t, result.Err)
		rowCount += result.Batch.NumRows()
		result.Batch.Release()
	}
	assert.Equal(t, int64(4), rowCount)
}

func TestCustomQueryExtractPartitioningOnDateColumn(t *testing.T) {
	ctx := context.Background()
	src := NewSQLiteSource()
	uri := "sqlite:///" + filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, src.Connect(ctx, uri))
	t.Cleanup(func() { require.NoError(t, src.Close(ctx)) })

	_, err := src.db.ExecContext(ctx, `
		CREATE TABLE orders (id INTEGER, day DATE);
		INSERT INTO orders VALUES
			(1, '2024-01-01'),
			(2, '2024-01-02'),
			(3, '2024-01-03'),
			(4, '2024-01-03 00:00:00'),
			(5, '2024-01-03 12:00:00'),
			(6, '2024-01-04');
	`)
	require.NoError(t, err)

	table, err := src.GetTable(ctx, source.TableRequest{
		Name:           "query:SELECT id, day FROM orders",
		IncrementalKey: "day",
	})
	require.NoError(t, err)

	start := time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 3, 0, 0, 0, 0, time.UTC)
	opts := source.ReadOptions{
		IncrementalKey:           "day",
		IntervalStart:            &start,
		IntervalEnd:              &end,
		ExtractPartitionBy:       "day",
		ExtractPartitionInterval: 24 * time.Hour,
	}
	opts.Schema, err = table.(source.ReadSchemaProvider).GetReadSchema(ctx, opts)
	require.NoError(t, err)

	records, err := table.Read(ctx, opts)
	require.NoError(t, err)
	var ids []int64
	for result := range records {
		require.NoError(t, result.Err)
		ids = append(ids, result.Batch.Column(0).(*array.Int64).Int64Values()...)
		result.Batch.Release()
	}
	assert.ElementsMatch(t, []int64{2, 3, 4, 5}, ids)
}

func TestReadRespectsMaxBatchBytes(t *testing.T) {
	ctx := context.Background()
	src := NewSQLiteSource()
	uri := "sqlite:///" + filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, src.Connect(ctx, uri))
	t.Cleanup(func() { require.NoError(t, src.Close(ctx)) })

	_, err := src.db.ExecContext(ctx, `CREATE TABLE wide (id INTEGER, blob TEXT);`)
	require.NoError(t, err)

	const rowCount = 20
	payload := strings.Repeat("x", 1024) // ~1 KiB per row
	for i := 0; i < rowCount; i++ {
		_, err := src.db.ExecContext(ctx, `INSERT INTO wide VALUES (?, ?);`, i, payload)
		require.NoError(t, err)
	}

	read := func(maxBatchBytes int64) (batches int, total int64) {
		table, err := src.GetTable(ctx, source.TableRequest{Name: "wide"})
		require.NoError(t, err)
		records, err := table.Read(ctx, source.ReadOptions{MaxBatchBytes: maxBatchBytes})
		require.NoError(t, err)
		for result := range records {
			require.NoError(t, result.Err)
			batches++
			total += result.Batch.NumRows()
			result.Batch.Release()
		}
		return batches, total
	}

	// No cap: one page holds all 20 rows in a single batch.
	uncappedBatches, uncappedTotal := read(0)
	assert.Equal(t, int64(rowCount), uncappedTotal)
	assert.Equal(t, 1, uncappedBatches)

	// ~4 KiB cap over ~1 KiB rows forces the reader to flush several batches,
	// while still delivering every row exactly once.
	cappedBatches, cappedTotal := read(4096)
	assert.Equal(t, int64(rowCount), cappedTotal)
	assert.Greater(t, cappedBatches, 1, "byte cap should split the read into multiple batches")
}

func TestReadKeepsDecimalsWithoutDeclaredPrecision(t *testing.T) {
	ctx := context.Background()
	src := NewSQLiteSource()
	uri := "sqlite:///" + filepath.Join(t.TempDir(), "source.db")
	require.NoError(t, src.Connect(ctx, uri))
	t.Cleanup(func() { require.NoError(t, src.Close(ctx)) })

	_, err := src.db.ExecContext(ctx, `
		CREATE TABLE prices (amount DECIMAL, rate NUMERIC);
		INSERT INTO prices VALUES (1.25, -3.75), (10, 0.5);
	`)
	require.NoError(t, err)

	for _, name := range []string{"prices", "query:SELECT amount, rate FROM prices"} {
		t.Run(name, func(t *testing.T) {
			table, err := src.GetTable(ctx, source.TableRequest{Name: name})
			require.NoError(t, err)
			records, err := table.Read(ctx, source.ReadOptions{})
			require.NoError(t, err)

			var got [][]string
			for result := range records {
				require.NoError(t, result.Err)
				for row := range int(result.Batch.NumRows()) {
					got = append(got, []string{result.Batch.Column(0).ValueStr(row), result.Batch.Column(1).ValueStr(row)})
				}
				result.Batch.Release()
			}
			assert.Equal(t, [][]string{{"1.25", "-3.75"}, {"10", "0.5"}}, got)
		})
	}
}

func TestExtractTableName(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"users", "users"},
		{"main.users", "users"},
		{"schema.table", "table"},
		{"a.b.c", "c"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, extractTableName(tt.input))
		})
	}
}

func TestQuoteIdentifier(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"users", `"users"`},
		{`already "quoted"`, `"already ""quoted"""`},
		{`"fully_quoted"`, `"fully_quoted"`},
		{"has space", `"has space"`},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.want, quoteIdentifier(tt.input))
		})
	}
}

func TestRowsToArrowRecordBatchReturnsErrorAfterFullBatch(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	readErr := errors.New("read failed")
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id"}).
		AddRow(int64(1)).AddRow(int64(2)).AddRow(int64(3)).RowError(2, readErr))

	rows, err := db.QueryContext(t.Context(), "SELECT id FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	columns := []schema.Column{{Name: "id", DataType: schema.TypeInt64, Nullable: true}}
	arrowSchema := buildArrowSchema(columns)
	record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	record.Release()
	if count != 2 {
		t.Fatalf("first batch row count = %d, want 2", count)
	}

	record, count, err = rowsToArrowRecordBatch(rows, arrowSchema, columns, 2, 0)
	if !errors.Is(err, readErr) {
		t.Fatalf("second batch error = %v, want %v", err, readErr)
	}
	if record != nil || count != 0 {
		t.Fatalf("second batch = %v, %d rows, want nil, 0", record, count)
	}
}
