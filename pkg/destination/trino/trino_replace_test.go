package trino

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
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

func TestWriteBatch_FencesAppendsToExpectedIncarnation(t *testing.T) {
	t.Parallel()

	marker := "a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1"
	inc := trinoTableIncarnation("iceberg", "analytics", "events", marker)
	records := func() <-chan source.RecordBatchResult {
		b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
			{Name: "id", Type: arrow.PrimitiveTypes.Int64},
			{Name: "_cdc_lsn", Type: arrow.BinaryTypes.String},
		}, nil))
		defer b.Release()
		b.Field(0).(*array.Int64Builder).AppendValues([]int64{1, 2}, nil)
		b.Field(1).(*array.StringBuilder).AppendValues([]string{"a", "b"}, nil)
		ch := make(chan source.RecordBatchResult, 1)
		ch <- source.RecordBatchResult{Batch: b.NewRecordBatch()}
		close(ch)
		return ch
	}
	guardedInsert := `(?s)INSERT INTO "iceberg"."analytics"."events" \("id", "_cdc_lsn"\)\s+SELECT c0, c1\s+FROM UNNEST\(.*\) AS __ingestr_rows \(c0, c1\)\s+WHERE CASE WHEN EXISTS \(SELECT 1 FROM system.metadata.table_comments .*'` + trinoIncarnationCommentPrefix + marker + `'\) AND \(CASE WHEN .*"events\$refs" WHERE name = 'main' AND snapshot_id = 501.* THEN TRUE ELSE CAST\(concat\('` + trinoCDCIncarnationGuardSentinel
	expectSnapshot := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."events\$refs"`).
			WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(501)))
	}

	t.Run("bound target receives guarded inserts", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("app-tok")}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "events", "app-tok")
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectSnapshot(mock)
		mock.ExpectExec(guardedInsert).WillReturnResult(sqlmock.NewResult(0, 2))
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectTargetLockRelease(mock, "iceberg", "analytics", "events", "app-tok")

		require.NoError(t, d.WriteParallel(t.Context(), records(), destination.WriteOptions{Table: "analytics.events", CDCExpectedIncarnation: inc}))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("replaced target is refused before any insert", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("app-tok2")}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "events", "app-tok2")
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+"b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2b2")
		expectTargetLockRelease(mock, "iceberg", "analytics", "events", "app-tok2")

		err = d.WriteParallel(t.Context(), records(), destination.WriteOptions{Table: "analytics.events", CDCExpectedIncarnation: inc})
		require.ErrorContains(t, err, "physical incarnation changed")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("replacement after the check aborts the guarded insert", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("app-tok3")}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "events", "app-tok3")
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectSnapshot(mock)
		mock.ExpectExec(guardedInsert).WillReturnError(errors.New("Cannot cast '" + trinoCDCIncarnationGuardSentinel + ":x' to BOOLEAN"))
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+"c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3c3")
		expectTargetLockRelease(mock, "iceberg", "analytics", "events", "app-tok3")

		err = d.WriteParallel(t.Context(), records(), destination.WriteOptions{Table: "analytics.events", CDCExpectedIncarnation: inc})
		require.ErrorContains(t, err, "physical incarnation changed")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("successor commit after the snapshot read aborts the stale append", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("app-tok4")}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "events", "app-tok4")
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectSnapshot(mock)
		mock.ExpectExec(guardedInsert).WillReturnError(errors.New("Cannot cast '" + trinoCDCIncarnationGuardSentinel + ":x' to BOOLEAN"))
		expectIncarnationLookup(mock, "iceberg", "analytics", "events", true, trinoIncarnationCommentPrefix+marker)
		expectTargetLockRelease(mock, "iceberg", "analytics", "events", "app-tok4")

		err = d.WriteParallel(t.Context(), records(), destination.WriteOptions{Table: "analytics.events", CDCExpectedIncarnation: inc})
		require.ErrorContains(t, err, "snapshot changed concurrently before append")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestIsTrinoCommitConflict_RecognizesIcebergValidationConflicts(t *testing.T) {
	t.Parallel()

	conflict := errors.New(`trino: query failed (200 OK): "EXTERNAL: Failed to commit the transaction during write: Found conflicting files that can contain records matching (ref(name="owner_token") < "committed")"`)
	require.True(t, isTrinoCommitConflict(conflict))
	require.True(t, isDefinitelyUnappliedTrinoPublishError(conflict))
	require.True(t, isTrinoCommitConflict(errors.New("Failed to commit the transaction during write: Found new conflicting delete files that can apply to records matching true: [a.parquet]")))
	require.True(t, isTrinoCommitConflict(errors.New("Failed to commit the transaction during write: Found conflicting deleted files that can contain records matching true: [a.parquet]")))
	require.False(t, isTrinoCommitConflict(errors.New("Error reading response: connection reset by peer")))
}

func TestPrepareTableWhenAnotherRunCreatesItAtTheSameTime(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

	mock.ExpectExec(`CREATE SCHEMA IF NOT EXISTS`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS`).WillReturnError(errors.New("USER_ERROR: Table analytics.orders already exists"))
	mock.ExpectExec(`CREATE TABLE IF NOT EXISTS`).WillReturnResult(sqlmock.NewResult(0, 0))

	require.NoError(t, d.PrepareTable(t.Context(), destination.PrepareOptions{
		Table:  "analytics.orders",
		Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
	}))
	require.NoError(t, mock.ExpectationsWereMet())
}
