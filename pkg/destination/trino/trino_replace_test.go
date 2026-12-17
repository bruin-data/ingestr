package trino

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func TestReplacementInsertColumns_MatchesTargetByName(t *testing.T) {
	t.Parallel()

	colsRows := func(cols ...[2]string) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"})
		for _, c := range cols {
			rows.AddRow(c[0], c[1], "YES")
		}
		return rows
	}
	targetCols := `FROM "iceberg".information_schema.columns\s+WHERE lower\(table_schema\) = lower\('analytics'\) AND lower\(table_name\) = lower\('people'\)`
	stagingCols := `FROM "iceberg".information_schema.columns\s+WHERE lower\(table_schema\) = lower\('_bruin_staging'\) AND lower\(table_name\) = lower\('people_stg'\)`
	replacement := &schema.TableSchema{Columns: []schema.Column{
		{Name: "last_name", DataType: schema.TypeString},
		{Name: "first_name", DataType: schema.TypeString},
	}}

	for _, tc := range []struct {
		name    string
		target  [][2]string
		staging [][2]string
		want    []string
		wantErr string
	}{
		{
			name:    "reordered replacement columns keep their names",
			target:  [][2]string{{"First_Name", "varchar"}, {"last_name", "varchar"}},
			staging: [][2]string{{"last_name", "varchar"}, {"first_name", "varchar"}},
			want:    []string{"last_name", "First_Name"},
		},
		{
			name:    "extra target column is refused",
			target:  [][2]string{{"first_name", "varchar"}, {"last_name", "varchar"}, {"age", "bigint"}},
			staging: [][2]string{{"last_name", "varchar"}, {"first_name", "varchar"}},
			wantErr: "3 target columns, 2 replacement columns",
		},
		{
			name:    "renamed column is refused",
			target:  [][2]string{{"first_name", "varchar"}, {"surname", "varchar"}},
			staging: [][2]string{{"last_name", "varchar"}, {"first_name", "varchar"}},
			wantErr: `column "last_name" is missing from the target`,
		},
		{
			name:    "changed column type is refused",
			target:  [][2]string{{"first_name", "varchar"}, {"last_name", "bigint"}},
			staging: [][2]string{{"last_name", "varchar"}, {"first_name", "varchar"}},
			wantErr: `column "last_name" is bigint in the target and varchar in the replacement`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

			mock.ExpectQuery(targetCols).WillReturnRows(colsRows(tc.target...))
			mock.ExpectQuery(stagingCols).WillReturnRows(colsRows(tc.staging...))

			got, err := d.replacementInsertColumns(t.Context(), "iceberg", "analytics", "people", "iceberg", "_bruin_staging", "people_stg", replacement)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMapTrinoTypeToColumn_PreservesStringLengths(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		dataType string
		want     schema.Column
	}{
		{"varchar(12)", schema.Column{DataType: schema.TypeString, MaxLength: 12}},
		{"varchar", schema.Column{DataType: schema.TypeString}},
		{"char(5)", schema.Column{DataType: schema.TypeString, MaxLength: 5}},
		{"char", schema.Column{DataType: schema.TypeString, MaxLength: 1}},
		{"array(varchar(7))", schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeString, MaxLength: 7}},
		{"array(char(3))", schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeString, MaxLength: 3}},
		{"array(varchar)", schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeString}},
	} {
		require.Equal(t, tc.want, mapTrinoTypeToColumn(tc.dataType), tc.dataType)
	}
}
