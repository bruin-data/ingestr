package trino

import (
	"math"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func TestFormatValueForSQLLiterals(t *testing.T) {
	t.Parallel()

	const id = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"
	tests := []struct {
		name   string
		dt     arrow.DataType
		json   string
		isUUID bool
		want   []string
	}{
		{
			name: "decimal", dt: &arrow.Decimal128Type{Precision: 12, Scale: 2}, json: `["10.50", null]`,
			want: []string{"DECIMAL '10.50'", "CAST(NULL AS DECIMAL(12,2))"},
		},
		{
			name: "decimal beyond Trino precision", dt: &arrow.Decimal256Type{Precision: 50, Scale: 2}, json: `["10.50", null]`,
			want: []string{"DECIMAL '10.50'", "CAST(NULL AS DECIMAL(38,2))"},
		},
		{
			name: "int array", dt: arrow.ListOf(arrow.PrimitiveTypes.Int32), json: `[[1, null], [], null]`,
			want: []string{"ARRAY[CAST(1 AS BIGINT), CAST(NULL AS BIGINT)]", "ARRAY[]", "CAST(NULL AS ARRAY(BIGINT))"},
		},
		{
			name: "decimal array", dt: arrow.ListOf(&arrow.Decimal128Type{Precision: 10, Scale: 2}), json: `[["1.50", null], null]`,
			want: []string{"ARRAY[DECIMAL '1.50', CAST(NULL AS DECIMAL(10,2))]", "CAST(NULL AS ARRAY(DECIMAL(10,2)))"},
		},
		{
			name: "string", dt: arrow.BinaryTypes.String, json: `["` + id + `", null]`,
			want: []string{"'" + id + "'", "CAST(NULL AS VARCHAR)"},
		},
		{
			name: "uuid", dt: arrow.BinaryTypes.String, json: `["` + id + `", null]`, isUUID: true,
			want: []string{"UUID '" + id + "'", "CAST(NULL AS UUID)"},
		},
		{
			name: "uuid array", dt: arrow.ListOf(arrow.BinaryTypes.String), json: `[["` + id + `", null], null]`, isUUID: true,
			want: []string{"ARRAY[UUID '" + id + "', CAST(NULL AS UUID)]", "CAST(NULL AS ARRAY(UUID))"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			arr, _, err := array.FromJSON(memory.DefaultAllocator, tt.dt, strings.NewReader(tt.json))
			require.NoError(t, err)
			defer arr.Release()

			got := make([]string, arr.Len())
			for i := range got {
				got[i] = formatValueForSQL(arr, i, jsonTypeVarchar, tt.isUUID)
			}
			require.Equal(t, tt.want, got)
		})
	}
}

func TestFormatValueForSQLFloats(t *testing.T) {
	t.Parallel()

	want := []string{"0.1", "1e+21", "nan()", "infinity()", "-infinity()", "CAST(NULL AS DOUBLE)"}

	b64 := array.NewFloat64Builder(memory.DefaultAllocator)
	defer b64.Release()
	b64.AppendValues([]float64{0.1, 1e21, math.NaN(), math.Inf(1), math.Inf(-1)}, nil)
	b64.AppendNull()
	arr64 := b64.NewArray()
	defer arr64.Release()

	b32 := array.NewFloat32Builder(memory.DefaultAllocator)
	defer b32.Release()
	b32.AppendValues([]float32{0.1, 1e21, float32(math.NaN()), float32(math.Inf(1)), float32(math.Inf(-1))}, nil)
	b32.AppendNull()
	arr32 := b32.NewArray()
	defer arr32.Release()

	for i := range want {
		require.Equal(t, want[i], formatValueForSQL(arr64, i, jsonTypeVarchar, false))
		require.Equal(t, want[i], formatValueForSQL(arr32, i, jsonTypeVarchar, false))
	}
}

func TestUUIDTargetColumns(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dest := &TrinoDestination{db: db}

	got, err := dest.uuidTargetColumns(t.Context(), "iceberg", "demo", "t", &schema.TableSchema{
		Columns: []schema.Column{{Name: "name", DataType: schema.TypeString}},
	})
	require.NoError(t, err)
	require.Empty(t, got)

	mock.ExpectQuery("information_schema.columns").WillReturnRows(
		sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).
			AddRow("ref", "uuid", "YES").
			AddRow("refs", "array(uuid)", "YES").
			AddRow("legacy", "varchar", "YES"),
	)
	got, err = dest.uuidTargetColumns(t.Context(), "iceberg", "demo", "t", &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "Ref", DataType: schema.TypeUUID},
			{Name: "refs", DataType: schema.TypeArray, ArrayType: schema.TypeUUID},
			{Name: "legacy", DataType: schema.TypeUUID},
		},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"ref": true, "refs": true}, got)
	require.NoError(t, mock.ExpectationsWereMet())
}
