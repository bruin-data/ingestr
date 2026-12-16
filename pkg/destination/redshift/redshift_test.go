package redshift

import (
	"math/big"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/decimal128"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"
)

func TestNewRedshiftDestinationUsesFixedSchemaResolution(t *testing.T) {
	require.Equal(t, "public", NewRedshiftDestination().DefaultSchema)
}

func TestRedshiftRejectsDeleteInsertPredicate(t *testing.T) {
	require.False(t, NewRedshiftDestination().SupportsDeleteInsertPredicate())
	require.True(t, NewRedshiftDestination().SupportsIncrementalPredicate())
}

func TestBuildMergeSQL(t *testing.T) {
	dest := NewRedshiftDestination()
	t.Run("composite key and quoted columns", func(t *testing.T) {
		got := dest.buildMergeSQL("stage.events", "warehouse.events", []string{"tenant", "id"}, []string{"tenant", "id", `event"name`})
		want := `MERGE INTO "warehouse"."events" AS target
USING (SELECT "tenant", "id", "event""name" FROM (SELECT "tenant", "id", "event""name", ROW_NUMBER() OVER (PARTITION BY "tenant", "id" ORDER BY (SELECT NULL)) AS __bruin_dedup_rn FROM "stage"."events") AS _numbered WHERE __bruin_dedup_rn = 1) AS source
ON target."tenant" = source."tenant" AND target."id" = source."id"
WHEN MATCHED THEN
  UPDATE SET "event""name" = source."event""name"
WHEN NOT MATCHED THEN
  INSERT ("tenant", "id", "event""name")
  VALUES (source."tenant", source."id", source."event""name")`
		require.Equal(t, want, got)
	})
	t.Run("key only omits update", func(t *testing.T) {
		got := dest.buildMergeSQL("stage", "events", []string{"id"}, []string{"id"})
		want := `MERGE INTO "events" AS target
USING (SELECT "id" FROM (SELECT "id", ROW_NUMBER() OVER (PARTITION BY "id" ORDER BY (SELECT NULL)) AS __bruin_dedup_rn FROM "stage") AS _numbered WHERE __bruin_dedup_rn = 1) AS source
ON target."id" = source."id"
WHEN NOT MATCHED THEN
  INSERT ("id")
  VALUES (source."id")`
		require.Equal(t, want, got)
	})
}

func TestValidateManagedCDCStateSupported(t *testing.T) {
	dest := NewRedshiftDestination()

	require.NoError(t, dest.ValidateManagedCDCState())
	require.True(t, dest.RequiresSerializedCDCRuns())
	require.True(t, dest.SupportsCDCConditionalMerge())
	require.True(t, dest.SupportsCDCConditionalSwap())
	require.True(t, dest.SupportsCDCHardDelete())
	require.True(t, dest.SupportsCDCMerge())
	require.True(t, dest.SupportsCDCUnchangedCols())
}

func TestBuildPredicateMergeStatements(t *testing.T) {
	statements := buildPredicateMergeStatements(
		"stage.events",
		"public.events",
		[]string{"id"},
		[]string{"id", "event_date"},
		`target."event_date" >= CURRENT_DATE - 7`,
	)

	require.Len(t, statements, 2)
	require.Contains(t, statements[0], `INSERT INTO "public"."events" ("id", "event_date") SELECT source."id", source."event_date" FROM`)
	require.Contains(t, statements[0], `NOT EXISTS (SELECT 1 FROM "public"."events" AS target WHERE target."id" = source."id" AND (target."event_date" >= CURRENT_DATE - 7))`)
	require.Contains(t, statements[1], `UPDATE "public"."events" AS target SET "event_date" = source."event_date" FROM`)
	require.Contains(t, statements[1], `WHERE target."id" = source."id" AND (target."event_date" >= CURRENT_DATE - 7)`)
	for _, stmt := range statements {
		require.NotContains(t, stmt, "MERGE INTO")
	}
}

func TestBuildPredicateMergeStatementsCDC(t *testing.T) {
	statements := buildPredicateMergeStatements(
		"stage.events",
		"public.events",
		[]string{"id"},
		[]string{"id", "event_date", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"},
		`target."event_date" >= CURRENT_DATE - 7`,
	)

	require.Len(t, statements, 3)
	require.Contains(t, statements[0], `source."_cdc_deleted" = false AND NOT EXISTS`)
	require.Contains(t, statements[1], `UPDATE`)
	require.Contains(t, statements[1], `source."_cdc_deleted" = false`)
	require.Contains(t, statements[2], `SET "_cdc_deleted" = true, "_cdc_lsn" = source."_cdc_lsn", "_cdc_synced_at" = source."_cdc_synced_at"`)
	require.Contains(t, statements[2], `source."_cdc_deleted" = true`)
	for _, stmt := range statements {
		require.Contains(t, stmt, `(target."event_date" >= CURRENT_DATE - 7)`)
	}
}

type testRecord struct {
	cols  []arrow.Array
	names []string
	rows  int
}

func (r *testRecord) NumRows() int64 { return int64(r.rows) }
func (r *testRecord) NumCols() int64 { return int64(len(r.cols)) }
func (r *testRecord) Column(i int) arrow.Array {
	return r.cols[i]
}
func (r *testRecord) ColumnName(i int) string { return r.names[i] }

func TestBuildInsert_UsesPlaceholders_NotEscapingValues(t *testing.T) {
	t.Parallel()

	mem := memory.NewGoAllocator()

	sb := array.NewStringBuilder(mem)
	defer sb.Release()
	sb.AppendValues([]string{
		"a,b",
		`quote"inside`,
		"line1\nline2",
	}, nil)
	strArr := sb.NewArray()
	defer strArr.Release()

	ib := array.NewInt32Builder(mem)
	defer ib.Release()
	ib.AppendValues([]int32{10, 20, 30}, nil)
	intArr := ib.NewArray()
	defer intArr.Release()

	rec := &testRecord{
		cols:  []arrow.Array{strArr, intArr},
		names: []string{"text_col", "int_col"},
		rows:  3,
	}

	sql, args := buildInsert("public.t", []string{rec.ColumnName(0), rec.ColumnName(1)}, rec, 0, 3)

	if want := `INSERT INTO "public"."t" ("text_col", "int_col") VALUES ($1, $2), ($3, $4), ($5, $6)`; sql != want {
		t.Fatalf("sql = %q, want %q", sql, want)
	}

	if len(args) != 6 {
		t.Fatalf("len(args) = %d, want 6", len(args))
	}

	// Values must never be interpolated into the SQL string (commas/quotes/newlines are safe via args).
	for _, s := range []string{"a,b", `quote"inside`, "line1\nline2"} {
		if strings.Contains(sql, s) {
			t.Fatalf("sql contains raw value %q: %q", s, sql)
		}
	}

	if args[0] != "a,b" || args[2] != `quote"inside` || args[4] != "line1\nline2" {
		t.Fatalf("string args not in expected order: %#v", args)
	}
	if args[1] != int32(10) || args[3] != int32(20) || args[5] != int32(30) {
		t.Fatalf("int args not in expected order: %#v", args)
	}
}

func TestBuildInsert_SupportsWindowedRows(t *testing.T) {
	t.Parallel()

	mem := memory.NewGoAllocator()

	sb := array.NewStringBuilder(mem)
	defer sb.Release()
	sb.AppendValues([]string{"r0", "r1", "r2"}, nil)
	strArr := sb.NewArray()
	defer strArr.Release()

	rec := &testRecord{
		cols:  []arrow.Array{strArr},
		names: []string{"c"},
		rows:  3,
	}

	sql, args := buildInsert("t", []string{"c"}, rec, 1, 3)
	if want := `INSERT INTO "t" ("c") VALUES ($1), ($2)`; sql != want {
		t.Fatalf("sql = %q, want %q", sql, want)
	}
	if len(args) != 2 || args[0] != "r1" || args[1] != "r2" {
		t.Fatalf("args = %#v, want [r1 r2]", args)
	}
}

func TestBuildInsertBindsExactDecimalsAndStructuredValues(t *testing.T) {
	mem := memory.NewGoAllocator()

	decType := &arrow.Decimal128Type{Precision: 20, Scale: 0}
	db := array.NewDecimal128Builder(mem, decType)
	defer db.Release()
	db.Append(decimal128.FromI64(9007199254740993))
	decArr := db.NewArray()
	defer decArr.Release()

	lb := array.NewListBuilder(mem, arrow.PrimitiveTypes.Int64)
	defer lb.Release()
	vb := lb.ValueBuilder().(*array.Int64Builder)
	lb.Append(true)
	vb.AppendValues([]int64{1, 2, 3}, nil)
	listArr := lb.NewArray()
	defer listArr.Release()

	jb := array.NewExtensionBuilder(mem, schema.JSONArrowType)
	defer jb.Release()
	jb.StorageBuilder().(*array.StringBuilder).Append(`{"amount":42}`)
	jsonArr := jb.NewArray()
	defer jsonArr.Release()

	rec := &testRecord{
		cols:  []arrow.Array{decArr, listArr, jsonArr},
		names: []string{"amount", "tags", "doc"},
		rows:  1,
	}
	isSuper := func(c string) bool { return c == "tags" || c == "doc" }
	sql, args := buildInsertSQL(`"public"."t"`, rec.names, rec, 0, 1, isSuper)
	require.Equal(t, `INSERT INTO "public"."t" ("amount", "tags", "doc") VALUES ($1, JSON_PARSE($2), JSON_PARSE($3))`, sql)

	num, ok := args[0].(pgtype.Numeric)
	require.True(t, ok)
	require.Equal(t, "9007199254740993", num.Int.String())
	require.Equal(t, int32(0), num.Exp)
	require.Equal(t, "[1,2,3]", args[1])
	require.Equal(t, `{"amount":42}`, args[2])

	sql, _ = buildInsertSQL(`"public"."t"`, rec.names, rec, 0, 1, nil)
	require.Equal(t, `INSERT INTO "public"."t" ("amount", "tags", "doc") VALUES ($1, $2, $3)`, sql)
}

func TestBuildInsertQuotesColumnNames(t *testing.T) {
	mem := memory.NewGoAllocator()
	sb := array.NewStringBuilder(mem)
	defer sb.Release()
	sb.Append("x")
	arr := sb.NewArray()
	defer arr.Release()
	rec := &testRecord{cols: []arrow.Array{arr}, names: []string{`a"b`}, rows: 1}
	sql, _ := buildInsertSQL(`"t"`, rec.names, rec, 0, 1, nil)
	require.Equal(t, `INSERT INTO "t" ("a""b") VALUES ($1)`, sql)
}

func TestRowsPerInsertRespectsRedshiftParameterLimit(t *testing.T) {
	for _, cols := range []int{1, 40, 100, 33, 40000} {
		require.LessOrEqual(t, rowsPerInsertFor(cols)*cols, max(redshiftMaxParams, cols))
		require.GreaterOrEqual(t, rowsPerInsertFor(cols), 1)
	}
	require.Equal(t, 819, rowsPerInsertFor(40))
}

func TestDecimalTextHandlesAnyScale(t *testing.T) {
	require.Equal(t, "12.34", decimalText(big.NewInt(1234), 2))
	require.Equal(t, "-0.05", decimalText(big.NewInt(-5), 2))
	require.Equal(t, "0."+strings.Repeat("0", 39)+"1", decimalText(big.NewInt(1), 40))
	require.Equal(t, "1200", decimalText(big.NewInt(12), -2))
	require.Equal(t, "0", decimalText(big.NewInt(0), -2))
	require.Equal(t, "7", decimalText(big.NewInt(7), 0))

	mem := memory.NewGoAllocator()
	lb := array.NewListBuilder(mem, &arrow.Decimal128Type{Precision: 2, Scale: 40})
	defer lb.Release()
	lb.Append(true)
	lb.ValueBuilder().(*array.Decimal128Builder).Append(decimal128.FromI64(1))
	arr := lb.NewArray()
	defer arr.Release()
	require.NotPanics(t, func() { _ = redshiftArgValue(arr, 0) })
	require.Equal(t, "[0."+strings.Repeat("0", 39)+"1]", redshiftArgValue(arr, 0))
}
