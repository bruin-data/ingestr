package trino

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func expectStagedNullKeyCheck(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT count_if\(.* IS NULL\) > 0 FROM`).WillReturnRows(sqlmock.NewRows([]string{"has_null"}).AddRow(false))
}

func TestMergeExpectedSQL(t *testing.T) {
	const nullSafeID = `IF(t."key""id" IS NULL, ARRAY[], ARRAY[t."key""id"]) = IF(s."key""id" IS NULL, ARRAY[], ARRAY[s."key""id"])`
	for _, tt := range []struct {
		name   string
		idNull bool
		wantID string
	}{
		{"no staged NULL keys", false, `t."key""id" = s."key""id"`},
		{"staged NULL in one key", true, nullSafeID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
			mock.ExpectQuery(`SELECT count_if("tenant" IS NULL) > 0, count_if("key""id" IS NULL) > 0 FROM "landing"."raw"."stage"`).
				WillReturnRows(sqlmock.NewRows([]string{"tenant", "id"}).AddRow(false, tt.idNull))
			mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."order" AS t
USING (SELECT "tenant", "key""id", "value" FROM (SELECT "tenant", "key""id", "value", ROW_NUMBER() OVER (PARTITION BY "tenant", "key""id") AS __bruin_dedup_rn FROM "landing"."raw"."stage") AS _numbered WHERE __bruin_dedup_rn = 1) AS s
ON t."tenant" = s."tenant" AND ` + tt.wantID + ` AND (t."value" > 10 OR t."value" IS NULL)
WHEN MATCHED THEN UPDATE SET "tenant" = s."tenant", "key""id" = s."key""id", "value" = s."value"
WHEN NOT MATCHED THEN INSERT ("tenant", "key""id", "value") VALUES (s."tenant", s."key""id", s."value")`).WillReturnResult(sqlmock.NewResult(0, 2))
			require.NoError(t, d.MergeTable(t.Context(), destination.MergeOptions{
				TargetTable: "order", StagingTable: "landing.raw.stage",
				Columns: []string{"tenant", `key"id`, "value"}, PrimaryKeys: []string{"tenant", `key"id`},
				IncrementalPredicate: `t."value" > 10 OR t."value" IS NULL`,
			}))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMergeKeyCondition(t *testing.T) {
	array := func(col string) string {
		return fmt.Sprintf("IF(t.%[1]s IS NULL, ARRAY[], ARRAY[t.%[1]s]) = IF(s.%[1]s IS NULL, ARRAY[], ARRAY[s.%[1]s])", col)
	}
	for _, tt := range []struct {
		name      string
		keys      []string
		nullable  []bool
		predicate string
		want      string
	}{
		{"no NULLs", []string{"a", "b"}, []bool{false, false}, "", `t."a" = s."a" AND t."b" = s."b"`},
		{"no NULLs with a predicate", []string{"a"}, []bool{false}, "t.d > 1", `t."a" = s."a" AND (t.d > 1)`},
		{"single key", []string{"a"}, []bool{true}, "", array(`"a"`) + ` AND t."a" IS NOT DISTINCT FROM s."a"`},
		{"single key with a predicate", []string{"a"}, []bool{true}, "t.d >= s.d", array(`"a"`) + ` AND (t.d >= s.d)`},
		{"one of two keys", []string{"a", "b"}, []bool{true, false}, "", array(`"a"`) + ` AND t."b" = s."b"`},
		{"both keys", []string{"a", "b"}, []bool{true, true}, "", array(`"a"`) + ` AND t."a" IS NOT DISTINCT FROM s."a" AND ` + array(`"b"`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeKeyCondition(tt.keys, tt.nullable, tt.predicate)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestMergeDedupOrder(t *testing.T) {
	for _, tt := range []struct {
		name, incrementalKey string
		keyType              schema.DataType
		jsonType             jsonTypeMode
		wantOrder            string
	}{
		{"no incremental key", "", schema.TypeInt64, jsonTypeVarchar, ""},
		{"incremental key", `updated"at`, schema.TypeInt64, jsonTypeVariant, ` ORDER BY "updated""at" DESC NULLS LAST`},
		{"incremental key in another case", `UPDATED"AT`, schema.TypeInt64, jsonTypeVarchar, ` ORDER BY "UPDATED""AT" DESC NULLS LAST`},
		{"incremental key is not a staged column", "missing", schema.TypeInt64, jsonTypeVarchar, ""},
		{"varchar json key", `updated"at`, schema.TypeJSON, jsonTypeVarchar, ` ORDER BY "updated""at" DESC NULLS LAST`},
		{"variant json key", `updated"at`, schema.TypeJSON, jsonTypeVariant, ` ORDER BY json_format(CAST("updated""at" AS JSON)) DESC NULLS LAST`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", jsonType: tt.jsonType}
			mock.ExpectQuery(`SELECT count_if("id" IS NULL) > 0 FROM "iceberg"."analytics"."stage"`).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(false))
			mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."orders" AS t
USING (SELECT "id", "updated""at" FROM (SELECT "id", "updated""at", ROW_NUMBER() OVER (PARTITION BY "id"` + tt.wantOrder + `) AS __bruin_dedup_rn FROM "iceberg"."analytics"."stage") AS _numbered WHERE __bruin_dedup_rn = 1) AS s
ON t."id" = s."id"
WHEN MATCHED THEN UPDATE SET "id" = s."id", "updated""at" = s."updated""at"
WHEN NOT MATCHED THEN INSERT ("id", "updated""at") VALUES (s."id", s."updated""at")`).WillReturnResult(sqlmock.NewResult(0, 1))
			require.NoError(t, d.MergeTable(t.Context(), destination.MergeOptions{
				TargetTable: "orders", StagingTable: "stage", PrimaryKeys: []string{"id"},
				Columns: []string{"id", `updated"at`}, IncrementalKey: tt.incrementalKey,
				Schema: &schema.TableSchema{Columns: []schema.Column{
					{Name: "id", DataType: schema.TypeInt64}, {Name: `updated"at`, DataType: tt.keyType},
				}},
			}))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestMergeIntoEmptyTargetInserts(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "memory", schema: "shop"}
	mock.ExpectExec(`INSERT INTO "memory"."shop"."orders_normalised" ("tenant", "key""id", "__BRUIN_DEDUP_RN", "ver")
SELECT "tenant", "key""id", "__BRUIN_DEDUP_RN", "ver" FROM (SELECT "tenant", "key""id", "__BRUIN_DEDUP_RN", "ver", ROW_NUMBER() OVER (PARTITION BY "tenant", "key""id" ORDER BY "ver" DESC NULLS LAST) AS __bruin_dedup_rn_1 FROM "landing"."raw"."stage") AS _numbered WHERE __bruin_dedup_rn_1 = 1`).WillReturnResult(sqlmock.NewResult(0, 2))
	require.NoError(t, d.MergeTable(t.Context(), destination.MergeOptions{
		TargetTable: "orders_normalised", StagingTable: "landing.raw.stage", TargetEmpty: true,
		Columns: []string{"tenant", `key"id`, "__BRUIN_DEDUP_RN", "ver"}, PrimaryKeys: []string{"tenant", `key"id`}, IncrementalKey: "ver",
	}))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMergeWithoutTargetPrimaryKeyExplainsFix(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "pg", schema: "shop"}
	expectStagedNullKeyCheck(mock)
	refused := errors.New("The connector can not perform merge on the target table without primary keys")
	mock.ExpectExec("MERGE INTO").WillReturnError(refused)
	err = d.MergeTable(t.Context(), destination.MergeOptions{
		TargetTable: "orders", StagingTable: "stage", Columns: []string{"id", "val"}, PrimaryKeys: []string{"id"},
	})
	require.ErrorIs(t, err, refused)
	require.ErrorContains(t, err, `add a primary key on ("id") to "pg"."shop"."orders"`)
}

func TestSCD2ChangeConditions(t *testing.T) {
	require.Equal(t, "false", buildSCD2ChangeDetectionSubquery(`"target"`, `"stage"`, []string{"id"}, nil))
	require.NoError(t, sqlmock.QueryMatcherEqual.Match(`EXISTS (
SELECT 1 FROM "stage" AS source
WHERE source."id" = "target"."id"
AND ("target"."first" IS DISTINCT FROM source."first" OR "target"."second" IS DISTINCT FROM source."second")
)`, buildSCD2ChangeDetectionSubquery(`"target"`, `"stage"`, []string{"id"}, []string{"first", "second"})))
}

func TestSCD2ExpectedSQL(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		name := "snapshot"
		if incremental {
			name = "incremental"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
			mock.ExpectExec(`UPDATE "iceberg"."analytics"."order" SET
"_scd_valid_to" = ( SELECT source."_scd_valid_from" FROM "landing"."raw"."stage" AS source
WHERE source."tenant" = "iceberg"."analytics"."order"."tenant" AND source."key""id" = "iceberg"."analytics"."order"."key""id" ),
"_scd_is_current" = false
WHERE "_scd_is_current" = true AND (EXISTS (
SELECT 1 FROM "landing"."raw"."stage" AS source
WHERE source."tenant" = "iceberg"."analytics"."order"."tenant" AND source."key""id" = "iceberg"."analytics"."order"."key""id"
AND ("iceberg"."analytics"."order"."value" IS DISTINCT FROM source."value") ))`).WillReturnResult(sqlmock.NewResult(0, 1))
			if !incremental {
				mock.ExpectExec(`UPDATE "iceberg"."analytics"."order" SET
"_scd_valid_to" = TIMESTAMP '2026-02-03 04:05:06.123456 UTC', "_scd_is_current" = false
WHERE "_scd_is_current" = true AND NOT EXISTS (
SELECT 1 FROM "landing"."raw"."stage" AS source
WHERE source."tenant" = "iceberg"."analytics"."order"."tenant" AND source."key""id" = "iceberg"."analytics"."order"."key""id" )`).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			mock.ExpectExec(`INSERT INTO "iceberg"."analytics"."order" ("tenant", "key""id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current")
SELECT "tenant", "key""id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current" FROM "landing"."raw"."stage" AS __ingestr_source
WHERE NOT EXISTS ( SELECT 1 FROM "iceberg"."analytics"."order" AS target
WHERE target."tenant" = __ingestr_source."tenant" AND target."key""id" = __ingestr_source."key""id" AND target."_scd_is_current" = true )`).WillReturnResult(sqlmock.NewResult(0, 2))
			opts := destination.SCD2Options{
				TargetTable: "order", StagingTable: "landing.raw.stage",
				Columns:     []string{"tenant", `key"id`, "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
				PrimaryKeys: []string{"tenant", `key"id`}, Timestamp: time.Date(2026, 2, 3, 9, 35, 6, 123456000, time.FixedZone("", 19800)),
			}
			if incremental {
				opts.IncrementalKey = "value"
			}
			require.NoError(t, d.SCD2Table(t.Context(), opts))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
