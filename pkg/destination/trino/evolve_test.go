package trino

import (
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/naming"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/stretchr/testify/require"
)

func TestRelateTrinoTypes(t *testing.T) {
	t.Parallel()

	const (
		same       = trinoSwapTypeEqual
		widens     = trinoSwapTypeStageWidensTarget
		fits       = trinoSwapTypeTargetSubsumesStage
		impossible = trinoSwapTypeIncompatible
	)
	for _, tc := range []struct {
		target, wanted string
		want, reverse  trinoSwapTypeRelation
	}{
		{"tinyint", "smallint", widens, fits},
		{"smallint", "integer", widens, fits},
		{"integer", "bigint", widens, fits},
		{"bigint", "bigint", same, same},
		{"integer", "decimal(12,2)", widens, fits},
		{"integer", "decimal(11,2)", impossible, impossible},
		{"bigint", "decimal(19,0)", widens, fits},
		{"bigint", "decimal(18,0)", impossible, impossible},
		{"integer", "double", widens, fits},
		{"bigint", "double", impossible, impossible},
		{"integer", "real", impossible, impossible},
		{"real", "double", widens, fits},
		{"decimal(5,2)", "decimal(12,2)", widens, fits},
		{"decimal(5,2)", "decimal(7,4)", widens, fits},
		{"decimal(5,2)", "decimal(5,3)", impossible, impossible},
		{"decimal(5,2)", "decimal(6,3)", widens, fits},
		{"decimal(38,2)", "decimal(38,10)", impossible, impossible},
		{"decimal(12,4)", "decimal(14,2)", impossible, impossible},
		{"varchar(5)", "varchar(10)", widens, fits},
		{"varchar(5)", "varchar", widens, fits},
		{"array(integer)", "array(bigint)", widens, fits},
		{"array(decimal(5,2))", "array(decimal(12,2))", widens, fits},
		{"integer", "varchar", impossible, impossible},
		{"date", "timestamp(6)", impossible, impossible},
		{"timestamp(6)", "timestamp(6) with time zone", impossible, impossible},
	} {
		require.Equal(t, tc.want, relateTrinoTypes(tc.target, tc.wanted), "%s to %s", tc.target, tc.wanted)
		require.Equal(t, tc.reverse, relateTrinoTypes(tc.wanted, tc.target), "%s to %s", tc.wanted, tc.target)
	}
}

func TestApplySchemaEvolutionWidensColumns(t *testing.T) {
	t.Parallel()

	typeChange := func(name string, from, to schema.Column) schemaevolution.SchemaChange {
		from.Name, to.Name = name, name
		return schemaevolution.SchemaChange{Type: schemaevolution.ChangeWidenType, ColumnName: name, OldColumn: &from, NewColumn: to}
	}
	added := schemaevolution.SchemaChange{Type: schemaevolution.ChangeAddColumn, ColumnName: "note", NewColumn: schema.Column{Name: "note", DataType: schema.TypeString}}
	integer, bigint := schema.Column{DataType: schema.TypeInt32}, schema.Column{DataType: schema.TypeInt64}
	decimal := func(precision, scale int) schema.Column {
		return schema.Column{DataType: schema.TypeDecimal, Precision: precision, Scale: scale}
	}

	expectTypes := func(mock sqlmock.Sqlmock, types ...string) {
		rows := sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"})
		for i := 0; i < len(types); i += 2 {
			rows.AddRow(types[i], types[i+1], "YES")
		}
		mock.ExpectQuery(`FROM "lake".information_schema.columns`).WillReturnRows(rows)
	}
	expectDDL := func(mock sqlmock.Sqlmock, clause string) *sqlmock.ExpectedExec {
		return mock.ExpectExec("^" + regexp.QuoteMeta(`ALTER TABLE "lake"."shop"."orders" `+clause) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
	}

	for _, tc := range []struct {
		name    string
		changes []schemaevolution.SchemaChange
		expect  func(mock sqlmock.Sqlmock)
		// checkFails is set for changes that are refused before the load starts.
		checkFails bool
		wantErr    []string
	}{
		{
			name:    "types are changed before columns are added",
			changes: []schemaevolution.SchemaChange{added, typeChange("Qty", integer, bigint), typeChange("price", decimal(5, 2), decimal(12, 2))},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "qty", "integer", "price", "decimal(5,2)")
				expectTypes(mock, "qty", "integer", "price", "decimal(5,2)")
				expectDDL(mock, `ALTER COLUMN "Qty" SET DATA TYPE BIGINT`)
				expectTypes(mock, "qty", "bigint", "price", "decimal(5,2)")
				expectTypes(mock, "qty", "bigint", "price", "decimal(5,2)")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(12,2)`)
				expectTypes(mock, "qty", "bigint", "price", "decimal(12,2)")
				expectDDL(mock, `ADD COLUMN "note" VARCHAR`)
			},
		},
		{
			name:    "a source that reports a precision for integers",
			changes: []schemaevolution.SchemaChange{typeChange("qty", integer, schema.Column{DataType: schema.TypeInt64, Precision: 64})},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "qty", "integer")
				expectTypes(mock, "qty", "integer")
				expectDDL(mock, `ALTER COLUMN "qty" SET DATA TYPE BIGINT`)
				expectTypes(mock, "qty", "bigint")
			},
		},
		{
			name:    "a column that is wide enough by now is not narrowed",
			changes: []schemaevolution.SchemaChange{typeChange("price", decimal(10, 2), decimal(12, 4)), typeChange("cost", decimal(5, 2), decimal(12, 2))},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "price", "decimal(14,6)", "cost", "decimal(5,2)")
				expectTypes(mock, "price", "decimal(14,6)", "cost", "decimal(20,2)")
			},
		},
		{
			name:    "a concurrent load made the change first",
			changes: []schemaevolution.SchemaChange{typeChange("qty", integer, bigint)},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "qty", "integer")
				expectTypes(mock, "qty", "integer")
				expectDDL(mock, `ALTER COLUMN "qty" SET DATA TYPE BIGINT`).WillReturnError(errors.New("commit conflict"))
				expectTypes(mock, "qty", "bigint")
			},
		},
		{
			name:    "a concurrent load changes the type and adds a column",
			changes: []schemaevolution.SchemaChange{typeChange("price", decimal(5, 2), decimal(20, 2))},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "price", "decimal(5,2)")
				expectTypes(mock, "price", "decimal(5,2)")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(20,2)`).WillReturnError(errors.New("commit conflict"))
				expectTypes(mock, "price", "decimal(12,2)")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(20,2)`).WillReturnError(errors.New("commit conflict"))
				expectTypes(mock, "price", "decimal(12,2)", "note", "varchar")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(20,2)`)
				expectTypes(mock, "price", "decimal(20,2)", "note", "varchar")
			},
		},
		{
			name:    "a concurrent load narrows the column right after",
			changes: []schemaevolution.SchemaChange{typeChange("price", decimal(5, 2), decimal(20, 2))},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "price", "decimal(5,2)")
				expectTypes(mock, "price", "decimal(5,2)")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(20,2)`)
				expectTypes(mock, "price", "decimal(12,2)")
				expectDDL(mock, `ALTER COLUMN "price" SET DATA TYPE DECIMAL(20,2)`)
				expectTypes(mock, "price", "decimal(20,2)")
			},
		},
		{
			name:    "a concurrent change that a retry would undo",
			changes: []schemaevolution.SchemaChange{typeChange("price", decimal(5, 2), decimal(12, 2))},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "price", "decimal(5,2)")
				expectTypes(mock, "price", "decimal(9,4)")
			},
			wantErr: []string{"from decimal(9,4) to decimal(12,2): ingestr only widens"},
		},
		{
			name:    "the connector refuses",
			changes: []schemaevolution.SchemaChange{added, typeChange("qty", integer, bigint)},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "qty", "integer")
				expectTypes(mock, "qty", "integer")
				expectDDL(mock, `ALTER COLUMN "qty" SET DATA TYPE BIGINT`).WillReturnError(errors.New("does not support setting column types"))
				expectTypes(mock, "qty", "integer")
			},
			wantErr: []string{`cannot change column "qty" of Trino table "lake"."shop"."orders" from integer to bigint: does not support setting column types`, "--full-refresh"},
		},
		{
			name:    "the connector ignores the change",
			changes: []schemaevolution.SchemaChange{typeChange("qty", integer, bigint)},
			expect: func(mock sqlmock.Sqlmock) {
				expectTypes(mock, "qty", "integer")
				expectTypes(mock, "qty", "integer")
				expectDDL(mock, `ALTER COLUMN "qty" SET DATA TYPE BIGINT`)
				expectTypes(mock, "qty", "integer")
			},
			wantErr: []string{"from integer to bigint", "still has the old type"},
		},
		{
			name:       "a change that loses digits runs nothing",
			changes:    []schemaevolution.SchemaChange{typeChange("qty", integer, bigint), typeChange("ref", bigint, schema.Column{DataType: schema.TypeFloat64})},
			expect:     func(mock sqlmock.Sqlmock) { expectTypes(mock, "qty", "integer", "ref", "bigint") },
			checkFails: true,
			wantErr:    []string{`column "ref"`, "from bigint to double", "--full-refresh"},
		},
		{
			name:       "more digits than Trino has",
			changes:    []schemaevolution.SchemaChange{typeChange("price", decimal(38, 2), decimal(46, 10))},
			expect:     func(mock sqlmock.Sqlmock) { expectTypes(mock, "price", "decimal(38,2)") },
			checkFails: true,
			wantErr:    []string{"from decimal(38,2) to decimal(46,10)", "maximum of 38"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			dest := &TrinoDestination{db: db, catalog: "lake", schema: "default"}
			comparison := &schemaevolution.SchemaComparison{HasChanges: true, Changes: tc.changes}

			if tc.checkFails {
				tc.expect(mock)
				require.Error(t, dest.CheckSchemaEvolution(t.Context(), schemaevolution.SchemaEvolutionLoad{Table: "shop.orders", Comparison: comparison}))
			}
			tc.expect(mock)
			_, err = dest.ApplySchemaEvolution(t.Context(), "shop.orders", comparison)
			if len(tc.wantErr) == 0 {
				require.NoError(t, err)
			}
			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDiscardRowKeepsTargetRows(t *testing.T) {
	t.Parallel()

	widened := schemaevolution.SchemaChange{
		Type: schemaevolution.ChangeWidenType, ColumnName: "qty",
		OldColumn: &schema.Column{Name: "qty", DataType: schema.TypeInt32}, NewColumn: schema.Column{Name: "qty", DataType: schema.TypeInt64},
	}
	overridden := widened
	overridden.Type = schemaevolution.ChangeOverrideType
	added := schemaevolution.SchemaChange{Type: schemaevolution.ChangeAddColumn, ColumnName: "note", NewColumn: schema.Column{Name: "note", DataType: schema.TypeString}}
	ownColumn := schemaevolution.SchemaChange{
		Type: schemaevolution.ChangeAddColumn, ColumnName: naming.IngestrRunIDColumn, NewColumn: schema.Column{Name: naming.IngestrRunIDColumn, DataType: schema.TypeString},
	}

	for _, tc := range []struct {
		name     string
		change   schemaevolution.SchemaChange
		contract schemaevolution.ContractMode
		strategy config.IncrementalStrategy
		cdc      bool
		wantErr  string
	}{
		{"scd2", widened, schemaevolution.ContractDiscardRow, config.StrategySCD2, false, "scd2 would close the current versions"},
		{"scd2 with --columns", overridden, schemaevolution.ContractDiscardRow, config.StrategySCD2, false, "scd2 would close the current versions"},
		{"delete+insert", widened, schemaevolution.ContractDiscardRow, config.StrategyDeleteInsert, false, "delete+insert would delete these rows"},
		{"cdc merge", widened, schemaevolution.ContractDiscardRow, config.StrategyMerge, true, "changes from the CDC source would be lost"},
		{"cdc append", widened, schemaevolution.ContractDiscardRow, config.StrategyAppend, true, "changes from the CDC source would be lost"},
		{"merge", widened, schemaevolution.ContractDiscardRow, config.StrategyMerge, false, ""},
		{"append", widened, schemaevolution.ContractDiscardRow, config.StrategyAppend, false, ""},
		{"scd2 without discard_row", widened, schemaevolution.ContractEvolve, config.StrategySCD2, false, ""},
		{"scd2 with an added column", added, schemaevolution.ContractDiscardRow, config.StrategySCD2, false, "scd2 would close the current versions"},
		{"scd2 with an added column and evolve", added, schemaevolution.ContractEvolve, config.StrategySCD2, false, ""},
		{"scd2 with an added column of ingestr", ownColumn, schemaevolution.ContractDiscardRow, config.StrategySCD2, false, ""},
		{"merge with an added column", added, schemaevolution.ContractDiscardRow, config.StrategyMerge, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			if tc.change.Type != schemaevolution.ChangeAddColumn {
				mock.ExpectQuery(`FROM "lake".information_schema.columns`).WillReturnRows(
					sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).AddRow("qty", "integer", "YES"))
			}

			dest := &TrinoDestination{db: db, catalog: "lake", schema: "default"}
			err = dest.CheckSchemaEvolution(t.Context(), schemaevolution.SchemaEvolutionLoad{
				Table: "shop.orders", Contract: tc.contract, Strategy: tc.strategy, CDC: tc.cdc,
				Comparison: &schemaevolution.SchemaComparison{HasChanges: true, Changes: []schemaevolution.SchemaChange{tc.change}},
			})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				want := `cannot change column "qty" of Trino table "lake"."shop"."orders" from integer to bigint`
				if tc.change.Type == schemaevolution.ChangeAddColumn {
					want = `cannot add column "note" to Trino table "lake"."shop"."orders"`
				}
				require.ErrorContains(t, err, want)
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, "--schema-contract evolve")
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// Trimming the scale to fit 38 digits, as schema evolution does for other destinations, would cut values silently.
func TestDecimalScaleIsNotTrimmed(t *testing.T) {
	t.Parallel()
	_, limits := any(NewTrinoDestination()).(interface{ MaxDecimalPrecision() int })
	require.False(t, limits)
}

func TestSchemaEvolutionStopsWhenTableWasReplaced(t *testing.T) {
	t.Parallel()

	replaced := errors.New("replaced")
	added := schemaevolution.SchemaChange{Type: schemaevolution.ChangeAddColumn, ColumnName: "note", NewColumn: schema.Column{Name: "note", DataType: schema.TypeString}}
	widened := schemaevolution.SchemaChange{
		Type: schemaevolution.ChangeWidenType, ColumnName: "v",
		OldColumn: &schema.Column{Name: "v", DataType: schema.TypeInt32}, NewColumn: schema.Column{Name: "v", DataType: schema.TypeInt64},
	}
	for name, change := range map[string]schemaevolution.SchemaChange{"wider column": widened, "added column": added} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			if change.Type == schemaevolution.ChangeWidenType {
				for range 2 {
					mock.ExpectQuery(`FROM "lake".information_schema.columns`).WillReturnRows(
						sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).AddRow("v", "integer", "YES"))
				}
			}
			d := &TrinoDestination{db: db, catalog: "lake", schema: "shop"}
			comparison := &schemaevolution.SchemaComparison{HasChanges: true, Changes: []schemaevolution.SchemaChange{change}}
			_, err = d.applySchemaEvolution(t.Context(), "shop.orders", comparison, func() error { return replaced })
			require.ErrorIs(t, err, replaced)
			require.NoError(t, mock.ExpectationsWereMet()) // sqlmock also fails on any ALTER
		})
	}
}
