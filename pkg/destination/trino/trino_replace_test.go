package trino

import (
	"errors"
	"regexp"
	"slices"
	"strings"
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

func TestWriteBatch_KeepsInsertsBelowTrinoQueryLimit(t *testing.T) {
	t.Parallel()

	const trinoDefaultQueryMaxLength = 1_000_000
	wide := strings.Repeat("x", 20_000)

	for _, tc := range []struct {
		name  string
		rows  []string
		sizes []int
	}{
		{name: "narrow rows keep the row limit", rows: slices.Repeat([]string{"a"}, 250), sizes: []int{100, 100, 50}},
		{name: "wide rows are split", rows: slices.Repeat([]string{wide}, 100), sizes: []int{25, 37, 38}},
		{name: "one oversized row is sent alone", rows: []string{"a", strings.Repeat("x", maxInsertSQLLength), "b"}, sizes: []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var sizes []int
			var written []string
			value := regexp.MustCompile(`\('([^']*)'\)`)
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, actual string) error {
				rows := value.FindAllStringSubmatch(actual, -1)
				if len(rows) > 1 && len(actual) > trinoDefaultQueryMaxLength {
					return errors.New("QUERY_TEXT_TOO_LARGE")
				}
				sizes = append(sizes, len(rows))
				for _, row := range rows {
					written = append(written, row[1])
				}
				return nil
			})))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			for range tc.sizes {
				mock.ExpectExec("").WillReturnResult(sqlmock.NewResult(0, 0))
			}

			b := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{{Name: "v", Type: arrow.BinaryTypes.String}}, nil))
			defer b.Release()
			b.Field(0).(*array.StringBuilder).AppendValues(tc.rows, nil)
			records := make(chan source.RecordBatchResult, 1)
			records <- source.RecordBatchResult{Batch: b.NewRecordBatch()}
			close(records)

			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
			require.NoError(t, d.Write(t.Context(), records, destination.WriteOptions{Table: "analytics.events"}))
			require.Equal(t, tc.sizes, sizes)
			require.Equal(t, tc.rows, written)
			require.NoError(t, mock.ExpectationsWereMet())
		})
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
	guardedInsert := `(?s)INSERT INTO "iceberg"."analytics"."events" \("id", "_cdc_lsn"\)\s+SELECT "id", "_cdc_lsn" FROM \(VALUES .*\) AS __ingestr_rows \("id", "_cdc_lsn"\)\s+WHERE CASE WHEN EXISTS \(SELECT 1 FROM system.metadata.table_comments .*'` + trinoIncarnationCommentPrefix + marker + `'\) AND \(CASE WHEN .*"events\$refs" WHERE name = 'main' AND snapshot_id = 501.* THEN TRUE ELSE CAST\(concat\('` + trinoCDCIncarnationGuardSentinel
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

func TestSwapTableWithoutReplaceSupport_FallsBackToDropAndRename(t *testing.T) {
	t.Parallel()

	sameCols := func() *sqlmock.Rows {
		return sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).AddRow("id", "bigint", "YES")
	}
	replacement := &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}}
	exists := `SELECT 1 FROM "memory".information_schema.tables`
	drop := regexp.QuoteMeta(`DROP TABLE IF EXISTS "memory"."default"."tgt"`)
	rename := regexp.QuoteMeta(`ALTER TABLE "memory"."_bruin_staging"."stg" RENAME TO "memory"."default"."tgt"`)

	t.Run("schema mismatch replaces by drop and rename", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "memory", schema: "default"}

		mock.ExpectQuery(exists).WillReturnRows(sqlmock.NewRows([]string{"one"}).AddRow(1))
		mock.ExpectQuery(`information_schema.columns`).WillReturnRows(sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).AddRow("id", "bigint", "YES").AddRow("old", "varchar", "YES"))
		mock.ExpectQuery(`information_schema.columns`).WillReturnRows(sameCols())
		mock.ExpectExec(drop).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(rename).WillReturnResult(sqlmock.NewResult(0, 0))

		require.NoError(t, d.swapTableWithoutReplaceSupport(t.Context(), "memory", "default", "tgt", "memory", "_bruin_staging", "stg", replacement))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	require.True(t, isTrinoOperationUnsupported(errors.New("NOT_SUPPORTED: This connector does not support modifying table rows")))
	require.False(t, isTrinoOperationUnsupported(errors.New("Error reading response: connection reset by peer")))
}

func TestIsTrinoCommitConflict_RecognizesIcebergValidationConflicts(t *testing.T) {
	t.Parallel()

	conflict := errors.New(`trino: query failed (200 OK): "EXTERNAL: Failed to commit the transaction during write: Found conflicting files that can contain records matching (ref(name="owner_token") < "committed")"`)
	require.True(t, isTrinoCommitConflict(conflict))
	require.True(t, isDefinitelyUnappliedTrinoPublishError(conflict))
	require.False(t, isTrinoCommitConflict(errors.New("Error reading response: connection reset by peer")))
}
