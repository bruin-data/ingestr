package cratedb

import (
	"errors"
	"math/big"
	"testing"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
)

func TestSchemes(t *testing.T) {
	t.Parallel()
	s := NewCrateDBSource()
	assert.Equal(t, []string{"cratedb"}, s.Schemes())
}

func TestHandlesIncrementality(t *testing.T) {
	t.Parallel()
	s := NewCrateDBSource()
	assert.False(t, s.HandlesIncrementality())
}

func TestParseTableName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input          string
		expectedSchema string
		expectedTable  string
	}{
		{"my_table", "doc", "my_table"},
		{"my_schema.my_table", "my_schema", "my_table"},
		{"doc.users", "doc", "users"},
	}

	for _, tt := range tests {
		s, tbl := parseTableName(tt.input)
		assert.Equal(t, tt.expectedSchema, s)
		assert.Equal(t, tt.expectedTable, tbl)
	}
}

func TestQuoteTableName(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `"doc"."users"`, quoteTableName("users"))
	assert.Equal(t, `"my_schema"."my_table"`, quoteTableName("my_schema.my_table"))
}

func TestFilterColumns(t *testing.T) {
	t.Parallel()
	cols := []schema.Column{
		{Name: "id"},
		{Name: "name"},
		{Name: "email"},
	}
	result := filterColumns(cols, []string{"id"})
	assert.Len(t, result, 2)
	assert.Equal(t, "name", result[0].Name)
	assert.Equal(t, "email", result[1].Name)
}

func TestFilterColumnsNoExclude(t *testing.T) {
	t.Parallel()
	cols := []schema.Column{{Name: "id"}, {Name: "name"}}
	result := filterColumns(cols, nil)
	assert.Len(t, result, 2)
}

func TestBuildSelectQuery(t *testing.T) {
	t.Parallel()
	cols := []schema.Column{
		{Name: "id", DataType: schema.TypeInt64},
		{Name: "name", DataType: schema.TypeString},
	}

	query := buildSelectQuery("doc.users", cols, source.ReadOptions{})
	assert.Equal(t, `SELECT "id", "name" FROM "doc"."users"`, query)
}

func TestBuildSelectQueryWithLimit(t *testing.T) {
	t.Parallel()
	cols := []schema.Column{{Name: "id", DataType: schema.TypeInt64}}

	query := buildSelectQuery("users", cols, source.ReadOptions{Limit: 10})
	assert.Equal(t, `SELECT "id" FROM "doc"."users" LIMIT 10`, query)
}

func TestMapCrateDBToDataType(t *testing.T) {
	t.Parallel()
	tests := []struct {
		input             string
		expectedType      schema.DataType
		expectedPrec      int
		expectedScale     int
		expectedArrayType schema.DataType
	}{
		{"boolean", schema.TypeBoolean, 0, 0, schema.TypeUnknown},
		{"smallint", schema.TypeInt16, 0, 0, schema.TypeUnknown},
		{"short", schema.TypeInt16, 0, 0, schema.TypeUnknown},
		{"integer", schema.TypeInt32, 0, 0, schema.TypeUnknown},
		{"int", schema.TypeInt32, 0, 0, schema.TypeUnknown},
		{"bigint", schema.TypeInt64, 0, 0, schema.TypeUnknown},
		{"long", schema.TypeInt64, 0, 0, schema.TypeUnknown},
		{"real", schema.TypeFloat32, 0, 0, schema.TypeUnknown},
		{"float", schema.TypeFloat32, 0, 0, schema.TypeUnknown},
		{"double precision", schema.TypeFloat64, 0, 0, schema.TypeUnknown},
		{"double", schema.TypeFloat64, 0, 0, schema.TypeUnknown},
		{"numeric", schema.TypeDecimal, 38, 9, schema.TypeUnknown},
		{"numeric(10,2)", schema.TypeDecimal, 10, 2, schema.TypeUnknown},
		{"text", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"string", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"varchar(255)", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"character varying", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"timestamp without time zone", schema.TypeTimestamp, 0, 0, schema.TypeUnknown},
		{"timestamp with time zone", schema.TypeTimestampTZ, 0, 0, schema.TypeUnknown},
		{"object", schema.TypeJSON, 0, 0, schema.TypeUnknown},
		{"object(dynamic)", schema.TypeJSON, 0, 0, schema.TypeUnknown},
		{"object_array", schema.TypeJSON, 0, 0, schema.TypeUnknown},
		{"text_array", schema.TypeArray, 0, 0, schema.TypeString},
		{"integer_array", schema.TypeArray, 0, 0, schema.TypeInt32},
		{"bigint_array", schema.TypeArray, 0, 0, schema.TypeInt64},
		{"boolean_array", schema.TypeArray, 0, 0, schema.TypeBoolean},
		{"array(bigint)", schema.TypeArray, 0, 0, schema.TypeInt64},
		{"array(text)", schema.TypeArray, 0, 0, schema.TypeString},
		{"array(numeric(5,2))", schema.TypeArray, 5, 2, schema.TypeDecimal},
		{"ip", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"geo_point", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"geo_shape", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"bit", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"bit(8)", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"float_vector", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"float_vector(128)", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"regproc", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"regclass", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"oid", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"oidvector", schema.TypeString, 0, 0, schema.TypeUnknown},
		{"unknown_type", schema.TypeString, 0, 0, schema.TypeUnknown},
	}

	for _, tt := range tests {
		dt, prec, scale, arrayType := MapCrateDBToDataType(tt.input)
		assert.Equal(t, tt.expectedType, dt, "type mismatch for %q", tt.input)
		assert.Equal(t, tt.expectedPrec, prec, "precision mismatch for %q", tt.input)
		assert.Equal(t, tt.expectedScale, scale, "scale mismatch for %q", tt.input)
		assert.Equal(t, tt.expectedArrayType, arrayType, "arrayType mismatch for %q", tt.input)
	}
}

func TestConnectRejectsRemoteWithoutPassword(t *testing.T) {
	t.Parallel()
	s := NewCrateDBSource()
	err := s.Connect(t.Context(), "cratedb://crate@some-cloud-host.cratedb.net:5432/?sslmode=require")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "password is required for non-local CrateDB connections")
}

func TestConnectAllowsLocalhostWithoutPassword(t *testing.T) {
	t.Parallel()
	s := NewCrateDBSource()
	err := s.Connect(t.Context(), "cratedb://crate@localhost:5432/?sslmode=disable")
	if err != nil {
		assert.NotContains(t, err.Error(), "password is required")
	}
}

func TestGetTableRequiresName(t *testing.T) {
	t.Parallel()
	s := NewCrateDBSource()
	_, err := s.GetTable(t.Context(), source.TableRequest{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "table name is required")
}

var _ source.Source = (*CrateDBSource)(nil)

func TestConvertValueKeepsNumericsAndNullElements(t *testing.T) {
	n := pgtype.Numeric{Int: big.NewInt(125), Exp: -2, Valid: true}
	if got := convertValue(n); got != "1.25" {
		t.Fatalf("scalar numeric = %#v, want \"1.25\"", got)
	}
	if got := convertValue(pgtype.Numeric{InfinityModifier: pgtype.Infinity, Valid: true}); got != nil {
		t.Fatalf("infinite numeric = %#v, want nil", got)
	}
	got, ok := convertValue([]interface{}{n, nil, int32(3)}).([]interface{})
	if !ok || len(got) != 3 || got[0] != "1.25" || got[1] != nil || got[2] != int32(3) {
		t.Fatalf("array = %#v, want [\"1.25\" nil 3]", got)
	}
}

type failingRows struct {
	values [][]any
	index  int
	err    error
	done   bool
}

func (r *failingRows) Close() {}

func (r *failingRows) Err() error {
	if r.done {
		return r.err
	}
	return nil
}

func (r *failingRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }

func (r *failingRows) FieldDescriptions() []pgconn.FieldDescription { return nil }

func (r *failingRows) Next() bool {
	if r.index >= len(r.values) {
		r.done = true
		return false
	}
	r.index++
	return true
}

func (r *failingRows) Scan(...any) error { return errors.New("not implemented") }

func (r *failingRows) Values() ([]any, error) { return r.values[r.index-1], nil }

func (r *failingRows) RawValues() [][]byte { return nil }

func (r *failingRows) Conn() *pgx.Conn { return nil }

func TestRowsToArrowRecordBatchReturnsErrorAfterFullBatch(t *testing.T) {
	readErr := errors.New("read failed")
	columns := []schema.Column{{Name: "id", DataType: schema.TypeInt64, Nullable: true}}
	rows := &failingRows{values: [][]any{{int64(1)}, {int64(2)}}, err: readErr}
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
