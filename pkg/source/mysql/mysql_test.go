package mysql

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestBufferedReadConnPreservesBytes(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})

	want := bytes.Repeat([]byte("mysql-row-packet"), 10_000)
	go func() {
		for offset := 0; offset < len(want); {
			end := min(offset+997, len(want))
			_, _ = server.Write(want[offset:end])
			offset = end
		}
		_ = server.Close()
	}()

	conn := &bufferedReadConn{
		Conn:   client,
		reader: bufio.NewReaderSize(client, mysqlReadBufferSize),
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("buffered connection returned %d bytes, want %d", len(got), len(want))
	}
}

func TestReplaceGCRestoreReleasesPreviousLease(t *testing.T) {
	source := NewMySQLSource()
	firstCalls := 0
	secondCalls := 0

	source.replaceGCRestore(func() { firstCalls++ })
	source.replaceGCRestore(func() { secondCalls++ })
	if firstCalls != 1 || secondCalls != 0 {
		t.Fatalf("replacing restore called first %d times and second %d times", firstCalls, secondCalls)
	}

	source.replaceGCRestore(nil)
	source.replaceGCRestore(nil)
	if firstCalls != 1 || secondCalls != 1 {
		t.Fatalf("clearing restore called first %d times and second %d times", firstCalls, secondCalls)
	}
}

func TestGetTableMarksDetectedPrimaryKeysUnique(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectQuery(`(?s)FROM INFORMATION_SCHEMA\.COLUMNS`).
		WithArgs("bench", "events").
		WillReturnRows(sqlmock.NewRows([]string{
			"COLUMN_NAME",
			"COLUMN_TYPE",
			"IS_NULLABLE",
			"NUMERIC_PRECISION",
			"NUMERIC_SCALE",
			"CHARACTER_MAXIMUM_LENGTH",
		}).AddRow("id", "int", "NO", 10, 0, nil))
	mock.ExpectQuery(`(?s)FROM INFORMATION_SCHEMA\.KEY_COLUMN_USAGE`).
		WithArgs("bench", "events").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("id"))

	table, err := (&MySQLSource{db: db, database: "bench"}).GetTable(t.Context(), source.TableRequest{Name: "events"})
	if err != nil {
		t.Fatal(err)
	}
	if !table.(source.PrimaryKeyUniquenessProvider).PrimaryKeysUnique() {
		t.Fatal("auto-detected MySQL primary key should be unique")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIsVitessServer(t *testing.T) {
	cases := []struct {
		version string
		want    bool
	}{
		{"5.7.9-vitess-14.0.0", true},
		{"8.0.11-Vitess", true},
		{"8.0.34", false},
		{"5.7.40-log", false},
		{"10.6.12-MariaDB", false},
	}

	for _, tc := range cases {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("failed to create sqlmock: %v", err)
		}
		mock.ExpectQuery("SELECT @@version").
			WillReturnRows(sqlmock.NewRows([]string{"@@version"}).AddRow(tc.version))

		got, err := isVitessServer(context.Background(), db)
		if err != nil {
			t.Fatalf("version %q: unexpected error: %v", tc.version, err)
		}
		if got != tc.want {
			t.Errorf("version %q: got %v, want %v", tc.version, got, tc.want)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("version %q: unmet expectations: %v", tc.version, err)
		}
		_ = db.Close()
	}
}

func TestMapMySQLToDataTypeUnsignedWidening(t *testing.T) {
	cases := []struct {
		columnType    string
		want          schema.DataType
		wantPrecision int
	}{
		{"tinyint", schema.TypeInt16, 0},
		{"tinyint unsigned", schema.TypeInt16, 0},
		{"smallint", schema.TypeInt16, 0},
		{"smallint unsigned", schema.TypeInt32, 0},
		{"smallint(5) unsigned", schema.TypeInt32, 0},
		{"mediumint unsigned", schema.TypeInt32, 0},
		{"int", schema.TypeInt32, 0},
		{"int unsigned", schema.TypeInt64, 0},
		{"int(10) unsigned", schema.TypeInt64, 0},
		{"int unsigned zerofill", schema.TypeInt64, 0},
		{"UNSIGNED INT", schema.TypeInt64, 0},
		{"bigint", schema.TypeInt64, 0},
		{"bigint unsigned", schema.TypeDecimal, 20},
		{"bigint(20) unsigned", schema.TypeDecimal, 20},
		{"UNSIGNED BIGINT", schema.TypeDecimal, 20},
	}

	for _, tc := range cases {
		dt, precision, scale, _ := MapMySQLToDataType(tc.columnType)
		if dt != tc.want {
			t.Errorf("MapMySQLToDataType(%q) = %v, want %v", tc.columnType, dt, tc.want)
		}
		if precision != tc.wantPrecision {
			t.Errorf("MapMySQLToDataType(%q) precision = %d, want %d", tc.columnType, precision, tc.wantPrecision)
		}
		if scale != 0 {
			t.Errorf("MapMySQLToDataType(%q) scale = %d, want 0", tc.columnType, scale)
		}
	}
}

func TestMapMySQLToDataTypeIgnoresTypeNamesInsideMembers(t *testing.T) {
	cases := []struct {
		columnType    string
		want          schema.DataType
		wantPrecision int
		wantScale     int
	}{
		{"enum('decimal(6,2)','other')", schema.TypeString, 0, 0},
		{"set('numeric(10)','x')", schema.TypeString, 0, 0},
		{"decimal(6,2)", schema.TypeDecimal, 6, 2},
		{"decimal(10,2) unsigned", schema.TypeDecimal, 10, 2},
		{"NUMERIC(12)", schema.TypeDecimal, 12, 0},
	}
	for _, tc := range cases {
		dt, precision, scale, _ := MapMySQLToDataType(tc.columnType)
		if dt != tc.want || precision != tc.wantPrecision || scale != tc.wantScale {
			t.Errorf("MapMySQLToDataType(%q) = %v(%d,%d), want %v(%d,%d)", tc.columnType, dt, precision, scale, tc.want, tc.wantPrecision, tc.wantScale)
		}
	}
}

func TestParseMySQLEnumSetMembers(t *testing.T) {
	cases := []struct {
		columnType string
		want       []string
		wantSet    bool
	}{
		// COLUMN_TYPE renderings captured from MySQL 8.4.
		{`enum('','a''b','back\\slash','comma,v','ünï','Trail','x)y')`, []string{"", "a'b", `back\slash`, "comma,v", "ünï", "Trail", "x)y"}, false},
		{"enum('nl\\nx','tab\tx','q\"x','bs\\\\','pct%_','z\\0z')", []string{"nl\nx", "tab\tx", `q"x`, `bs\`, "pct%_", "z\x00z"}, false},
		{"set('red','gr''een','blue')", []string{"red", "gr'een", "blue"}, true},
		{"SET('a')", []string{"a"}, true},
		{"enum('')", []string{""}, false},
	}
	for _, tc := range cases {
		got, isSet, ok := parseMySQLEnumSetMembers(tc.columnType)
		if !ok || isSet != tc.wantSet || !slices.Equal(got, tc.want) {
			t.Errorf("parseMySQLEnumSetMembers(%q) = %q, set=%v, ok=%v; want %q, set=%v", tc.columnType, got, isSet, ok, tc.want, tc.wantSet)
		}
	}

	for _, columnType := range []string{"varchar(10)", "bit(3)", "enum", "enum('a'", "enum('a)", "enum('a',)", "enum(a)", "enum('a' 'b')"} {
		if got, _, ok := parseMySQLEnumSetMembers(columnType); ok {
			t.Errorf("parseMySQLEnumSetMembers(%q) = %q, want rejection", columnType, got)
		}
	}
}

func TestGetMySQLSchemaCarriesBinlogDecodingMetadata(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectQuery("(?s)SELECT\\s+COLUMN_NAME,\\s+COLUMN_TYPE.*INFORMATION_SCHEMA\\.COLUMNS").
		WithArgs("app", "items").
		WillReturnRows(sqlmock.NewRows([]string{
			"COLUMN_NAME", "COLUMN_TYPE", "IS_NULLABLE", "NUMERIC_PRECISION", "NUMERIC_SCALE", "CHARACTER_MAXIMUM_LENGTH",
		}).
			AddRow("id", "int", "NO", int64(10), int64(0), nil).
			AddRow("status", "enum('','it''s')", "YES", nil, nil, int64(4)).
			AddRow("tags", "set('red','blue')", "YES", nil, nil, int64(8)).
			AddRow("flags", "bit(9)", "YES", int64(9), nil, nil).
			AddRow("location", "point", "YES", nil, nil, nil).
			AddRow("shape", "geomcollection", "YES", nil, nil, nil))
	mock.ExpectQuery("INFORMATION_SCHEMA\\.KEY_COLUMN_USAGE").
		WithArgs("app", "items").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).AddRow("id"))

	got, err := getMySQLSchema(context.Background(), db, "app", "items")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]schema.Column{}
	for _, col := range got.Columns {
		byName[col.Name] = col
	}
	if col := byName["status"]; col.DataType != schema.TypeString || !slices.Equal(col.EnumValues, []string{"", "it's"}) || col.SetValues != nil {
		t.Errorf("status column = %+v", col)
	}
	if col := byName["tags"]; col.DataType != schema.TypeString || !slices.Equal(col.SetValues, []string{"red", "blue"}) || col.EnumValues != nil {
		t.Errorf("tags column = %+v", col)
	}
	if col := byName["flags"]; col.DataType != schema.TypeBinary || col.Precision != 9 {
		t.Errorf("flags column = %+v", col)
	}
	for _, name := range []string{"location", "shape"} {
		if col := byName[name]; col.DataType != schema.TypeString || !col.Spatial {
			t.Errorf("%s column = %+v", name, col)
		}
	}
	if col := byName["id"]; col.Spatial || col.EnumValues != nil || col.SetValues != nil {
		t.Errorf("id column = %+v", col)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestBuildSelectQueryPreservesColumnCasing(t *testing.T) {
	columns := []schema.Column{
		{Name: "RowPointer"},
		{Name: "NoteExistsFlag"},
		{Name: "CreatedBy"},
	}

	query := buildSelectQuery("testdb.notes", columns, source.ReadOptions{})

	for _, name := range []string{"`RowPointer`", "`NoteExistsFlag`", "`CreatedBy`"} {
		if !strings.Contains(query, name) {
			t.Errorf("query %q missing original column %q", query, name)
		}
	}
	for _, name := range []string{"row_pointer", "note_exists_flag", "created_by"} {
		if strings.Contains(query, name) {
			t.Errorf("query %q must not contain renamed column %q", query, name)
		}
	}
}

func TestBuildSelectQueryAddsExtractPartitionPredicate(t *testing.T) {
	intervalStart := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	intervalEnd := time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)
	windowStart := time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC)
	windowEnd := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)

	query := buildSelectQuery("shop.orders", []schema.Column{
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

	want := "SELECT `id`, `created_at` FROM `shop`.`orders` WHERE `updated_at` >= '2026-01-01 00:00:00' AND `updated_at` <= '2026-01-31 00:00:00' AND `created_at` >= '2026-01-08 00:00:00' AND `created_at` < '2026-01-15 00:00:00'"
	if query != want {
		t.Fatalf("query = %q, want %q", query, want)
	}
}

func TestQueryRowsUsesPreparedStatement(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectPrepare("SELECT 1").
		WillBeClosed().
		ExpectQuery().
		WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1))

	rows, closeStmt, err := queryRows(t.Context(), db, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	var got int
	if !rows.Next() {
		t.Fatal("prepared query returned no rows")
	}
	if err := rows.Scan(&got); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	closeStmt()
	if got != 1 {
		t.Fatalf("prepared query value = %d, want 1", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestQueryRowsFallsBackWhenPrepareIsUnsupported(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectPrepare("SELECT 1").WillReturnError(errors.New("prepare unsupported"))
	mock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(1))

	rows, closeStmt, err := queryRows(t.Context(), db, "SELECT 1")
	if err != nil {
		t.Fatal(err)
	}
	defer closeStmt()
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		t.Fatal("fallback query returned no rows")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMariaDBJSONValidColumn(t *testing.T) {
	cases := []struct {
		clause string
		column string
		ok     bool
	}{
		{"json_valid(`json_val`)", "json_val", true},
		{"JSON_VALID(`payload`)", "payload", true},
		{" json_valid(`j`) ", "j", true},
		{"json_valid(`a`) and length(`a`) > 0", "", false},
		{"length(`json_val`) > 0", "", false},
		{"json_valid(json_val)", "", false},
	}
	for _, tc := range cases {
		column, ok := mariadbJSONValidColumn(tc.clause)
		if ok != tc.ok || column != tc.column {
			t.Fatalf("mariadbJSONValidColumn(%q) = %q, %v; want %q, %v", tc.clause, column, ok, tc.column, tc.ok)
		}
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

func TestRowsToArrowRecordBatchRejectsOutOfRangeTime(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows([]string{"id", "elapsed"}).
		AddRow(int64(1), []byte("10:00:00")).AddRow(int64(2), []byte("838:59:59")))

	rows, err := db.QueryContext(t.Context(), "SELECT id, elapsed FROM t")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()

	columns := []schema.Column{
		{Name: "id", DataType: schema.TypeInt64},
		{Name: "elapsed", DataType: schema.TypeTime, Nullable: true},
	}
	record, _, err := rowsToArrowRecordBatch(rows, buildArrowSchema(columns), columns, 10, 0)
	if err == nil {
		record.Release()
		t.Fatal("expected an error for TIME 838:59:59, got none")
	}
	if !strings.Contains(err.Error(), "elapsed") {
		t.Fatalf("error %q does not name the column", err)
	}
}
