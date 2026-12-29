package trino

import (
	"errors"
	"fmt"
	"strings"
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
			opts := destination.MergeOptions{
				TargetTable: "orders", StagingTable: "stage", PrimaryKeys: []string{"id"},
				Columns: []string{"id", `updated"at`}, IncrementalKey: tt.incrementalKey,
				Schema: &schema.TableSchema{Columns: []schema.Column{
					{Name: "id", DataType: schema.TypeInt64}, {Name: `updated"at`, DataType: tt.keyType},
				}},
			}
			winners := `SELECT "id", "updated""at" FROM (SELECT "id", "updated""at", ROW_NUMBER() OVER (PARTITION BY "id"` + tt.wantOrder + `) AS __bruin_dedup_rn FROM "iceberg"."analytics"."stage") AS _numbered WHERE __bruin_dedup_rn = 1`
			mock.ExpectQuery(`SELECT count_if("id" IS NULL) > 0 FROM "iceberg"."analytics"."stage"`).
				WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(false))
			mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."orders" AS t
USING (` + winners + `) AS s
ON t."id" = s."id"
WHEN MATCHED THEN UPDATE SET "id" = s."id", "updated""at" = s."updated""at"
WHEN NOT MATCHED THEN INSERT ("id", "updated""at") VALUES (s."id", s."updated""at")`).WillReturnResult(sqlmock.NewResult(0, 1))
			require.NoError(t, d.MergeTable(t.Context(), opts))

			// Replace deduplicates into an empty table, including on connectors without MERGE.
			opts.TargetEmpty = true
			mock.ExpectExec(`INSERT INTO "iceberg"."analytics"."orders" ("id", "updated""at") ` + winners).WillReturnResult(sqlmock.NewResult(0, 1))
			require.NoError(t, d.MergeTable(t.Context(), opts))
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

func TestSCD2ExpectedSQL(t *testing.T) {
	const (
		// The first key column has NULLs.
		keyMatch = `IF(L1 = L1, ARRAY[L1], ARRAY[]) = IF(R.k1 = R.k1, ARRAY[R.k1], ARRAY[]) AND (L1 IS NULL) = (R.k1 IS NULL) AND L2 = R.k2`
		rows     = `WITH new_rows AS (
    SELECT s."tenant" AS k1, s."key""id" AS k2, STAGED_DATA AS data, STAGED_LOAD AS load, s."_scd_valid_from" AS started_at
    FROM "landing"."raw"."stage" AS s
  ), old_rows AS (
    SELECT t."tenant" AS k1, t."key""id" AS k2, TARGET_DATA AS data
    FROM "iceberg"."analytics"."order" AS tSTAGED_KEYS
    WHERE t."_scd_is_current" = true
  )`
		repeated = `, repeated AS (
    SELECT k1, k2, true AS found
    FROM (SELECT k1, k2, true AS staged FROM new_rows UNION ALL SELECT k1, k2, false FROM old_rows)
    GROUP BY k1, k2
    HAVING count_if(staged) > 1 OR count_if(NOT staged) > 1
  )`
		changes = `
    SELECT k1, k2, staged, data, load, started_at
    FROM (
      SELECT *, row_number() OVER (PARTITION BY k1, k2, staged) AS rn
      FROM (
        SELECT IF(p.staged, n.k1, o.k1) AS k1, IF(p.staged, n.k2, o.k2) AS k2, p.staged, n.data, n.load, n.started_at
        FROM new_rows AS n
        FULL JOIN old_rows AS o ON PAIR_MATCH
        CROSS JOIN (VALUES true, false) AS p(staged)
        WHERE n.data IS DISTINCT FROM o.data AND IF(p.staged, n.data, o.data) IS NOT NULL
      )
    )
    WHERE rn = 1`
		repeatedChanges = `
    SELECT c.*
    FROM (` + changes + `
    ) AS c
    LEFT JOIN repeated AS r ON REPEATED_MATCH
    WHERE r.found IS NULL
    UNION ALL
    SELECT k1, k2, staged, IF(staged, data, IF(ambiguous, NULL, new_data)), load, new_started_at
    FROM (
      SELECT *,
        bool_or(staged AND differs) OVER (PARTITION BY k1, k2) AS ambiguous,
        bool_or(NOT staged AND NOT differs) OVER (PARTITION BY k1, k2) AS unchanged,
        bool_or(NOT staged AND differs) OVER (PARTITION BY k1, k2) AS outdated,
        row_number() OVER (PARTITION BY k1, k2, staged) AS rn
      FROM (
        SELECT *, data IS DISTINCT FROM new_data AS differs
        FROM (
          SELECT *, arbitrary(IF(staged, data)) OVER (PARTITION BY k1, k2) AS new_data, max(started_at) OVER (PARTITION BY k1, k2) AS new_started_at
          FROM (
            SELECT c.*
            FROM (
              SELECT k1, k2, true AS staged, data, load, started_at FROM new_rows
              UNION ALL
              SELECT k1, k2, false, data, NULL, NULL FROM old_rows
            ) AS c
            JOIN repeated AS r ON REPEATED_MATCH
          )
        )
      )
    )
    WHERE IF(staged, ambiguous OR NOT unchanged, rn = 1 AND (ambiguous OR outdated))`
		merge = `MERGE INTO "iceberg"."analytics"."order" AS t
USING (
  ROWS, changes AS (CHANGES
  )
  SELECT k1, k2, staged, data, load, STARTED_AT AS started_at FROM changes
) AS s
ON NOT s.staged AND t."_scd_is_current" = true AND TARGET_MATCH
WHEN MATCHED AND TARGET_DATA IS DISTINCT FROM s.data THEN
  UPDATE SET "_scd_valid_to" = s.started_at, "_scd_is_current" = false
WHEN NOT MATCHED AND s.staged THEN
  INSERT ("tenant", "key""id", "value", "note", "_ingestr_run_id", "_scd_valid_from", "_scd_valid_to", "_scd_is_current")
  VALUES (s.k1, s.k2, s.data[1], s.data[2], s.load[1], s.started_at, NULL, true)`
	)
	targetMatch := strings.NewReplacer("L1", `t."tenant"`, "L2", `t."key""id"`, "R.", "s.").Replace(keyMatch)
	pairMatch := strings.NewReplacer("L1", "n.k1", "L2", "n.k2", "R.", "o.").Replace(keyMatch)
	repeatedMatch := strings.NewReplacer("L1", "c.k1", "L2", "c.k2", "R.", "r.").Replace(keyMatch)

	for _, tt := range []struct {
		name, incrementalKey  string
		repeatedKeys          bool
		targetRows            string
		stagedKeys, startedAt string
		mergeRows, changes    string
	}{
		{"snapshot", "", false, ` UNION ALL SELECT t."tenant" AS k1, t."key""id" AS k2 FROM "iceberg"."analytics"."order" AS t WHERE t."_scd_is_current" = true`, "", "coalesce(started_at, TIMESTAMP '2026-02-03 04:05:06.123456 UTC')", rows, changes},
		{"incremental with repeated keys", "value", true, "", " JOIN (SELECT DISTINCT k1, k2 FROM new_rows) AS s ON " + targetMatch, "started_at", rows + repeated, repeatedChanges},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
			mock.ExpectQuery(`SELECT count_if(NOT coalesce(k1 = k1, false)) > 0, count_if(NOT coalesce(k2 = k2, false)) > 0 FROM (SELECT s."tenant" AS k1, s."key""id" AS k2 FROM "landing"."raw"."stage" AS s` + tt.targetRows + ")").
				WillReturnRows(sqlmock.NewRows([]string{"k1", "k2"}).AddRow(true, false))
			wantCheck := strings.NewReplacer("STAGED_DATA", "ROW(true)", "STAGED_LOAD", "ROW(true)", "TARGET_DATA", "ROW(true)", "STAGED_KEYS", tt.stagedKeys).Replace(rows + repeated)
			mock.ExpectQuery(wantCheck + "\nSELECT EXISTS (SELECT 1 FROM repeated)").WillReturnRows(sqlmock.NewRows([]string{"found"}).AddRow(tt.repeatedKeys))
			wantMerge := strings.NewReplacer("ROWS", tt.mergeRows, "CHANGES", tt.changes, "STARTED_AT", tt.startedAt, "TARGET_MATCH", targetMatch).Replace(merge)
			wantMerge = strings.NewReplacer("STAGED_DATA", `ROW(s."value", s."note")`, "STAGED_LOAD", `ROW(s."_ingestr_run_id")`, "TARGET_DATA", `ROW(t."value", t."note")`,
				"STAGED_KEYS", tt.stagedKeys, "PAIR_MATCH", pairMatch, "REPEATED_MATCH", repeatedMatch).Replace(wantMerge)
			mock.ExpectExec(wantMerge).WillReturnResult(sqlmock.NewResult(0, 1))
			require.NoError(t, d.SCD2Table(t.Context(), destination.SCD2Options{
				TargetTable: "order", StagingTable: "landing.raw.stage",
				Columns:     []string{"tenant", `key"id`, "value", "note", "_ingestr_run_id", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
				PrimaryKeys: []string{"tenant", `key"id`}, IncrementalKey: tt.incrementalKey,
				Timestamp: time.Date(2026, 2, 3, 9, 35, 6, 123456000, time.FixedZone("", 19800)),
			}))
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
