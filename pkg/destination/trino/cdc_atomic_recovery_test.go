package trino

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

var trinoTestJournalCols = []string{
	"batch_id", "step_ord", "owner_token",
	"target_table", "target_catalog", "target_schema", "target_name",
	"expected_incarnation", "target_marker",
	"has_refs", "has_pre_snapshot", "pre_snapshot_id",
	"backup_name", "backup_marker", "shadow_name",
}

func trinoRecoveryTestEntry(marker string) trinoAtomicJournalEntry {
	return trinoAtomicJournalEntry{
		batchID:             "b-rec",
		stepOrd:             0,
		ownerToken:          "own",
		targetTable:         "analytics.t1",
		targetCatalog:       "iceberg",
		targetSchema:        "analytics",
		targetName:          "t1",
		expectedIncarnation: trinoTableIncarnation("iceberg", "analytics", "t1", marker),
		targetMarker:        marker,
		hasRefs:             true,
		hasPreSnapshot:      true,
		preSnapshotID:       101,
		backupName:          "__ingestr_cdc_bak_1_brec_0",
		backupMarker:        "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd",
		shadowName:          "__ingestr_cdc_shd_1_brec_0",
	}
}

func expectTrinoSwapColumns(mock sqlmock.Sqlmock, catalog string) {
	mock.ExpectQuery(`FROM "` + catalog + `".information_schema.columns`).
		WillReturnRows(sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).
			AddRow("id", "bigint", "YES").AddRow("_cdc_lsn", "varchar", "YES"))
}

func TestRestoreAtomicTargetEntry_SnapshotLineage(t *testing.T) {
	t.Parallel()

	marker := "abababababababababababababababab"

	t.Run("refuses to roll back over a commit made after the batch's publish", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
			WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(120)))
		expectSnapshotLineage(mock, "iceberg", "analytics", "t1", 120, 110, "append")
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectQuery(`EXCEPT ALL`).
			WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(5), int64(4), int64(1), int64(0)))

		err = d.restoreAtomicTargetEntry(t.Context(), "iceberg", trinoRecoveryTestEntry(marker), false)
		require.ErrorContains(t, err, "refusing to roll back")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("treats a target already equal to its backup as restored", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
			WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(130)))
		expectSnapshotLineage(mock, "iceberg", "analytics", "t1", 130, 120, "overwrite")
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectQuery(`EXCEPT ALL`).
			WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(4), int64(4), int64(0), int64(0)))

		require.NoError(t, d.restoreAtomicTargetEntry(t.Context(), "iceberg", trinoRecoveryTestEntry(marker), false))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("rolls back through data-preserving replace commits on top of the publish", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
			WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(120)))
		expectSnapshotLineage(mock, "iceberg", "analytics", "t1", 120, 110, "replace")
		expectPublishLineage(mock, "iceberg", "analytics", "t1", 110, 101)
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."t1" AS t`).WillReturnResult(sqlmock.NewResult(0, 2))

		require.NoError(t, d.restoreAtomicTargetEntry(t.Context(), "iceberg", trinoRecoveryTestEntry(marker), false))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestAcquireCDCTargetLocks_SettlesPendingAtomicBatches(t *testing.T) {
	t.Parallel()

	marker := "efefefefefefefefefefefefefefefef"
	inc := trinoTableIncarnation("iceberg", "analytics", "t1", marker)
	pendingSQL := regexp.QuoteMeta(`SELECT "batch_id", "target_catalog", "target_schema", "target_name"`)

	t.Run("expired batch journaling the locked target is recovered before the caller writes", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{
			db:                    db,
			catalog:               "iceberg",
			schema:                "analytics",
			atomicRecoveryEnabled: true,
			newLeaseToken:         deterministicTokenGen("settle-tok"),
			newRecoveryToken:      deterministicTokenGen("settle-rtok"),
		}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "t1", "settle-tok")
		mock.ExpectQuery(pendingSQL).
			WillReturnRows(sqlmock.NewRows([]string{"batch_id", "target_catalog", "target_schema", "target_name", "expired"}).
				AddRow("crashed", "iceberg", "analytics", "t1", true))
		journalRows := func(owner string) *sqlmock.Rows {
			return sqlmock.NewRows(trinoTestJournalCols).
				AddRow("crashed", int64(0), owner, "analytics.t1", "iceberg", "analytics", "t1", inc, marker, true, true, int64(101), "__ingestr_cdc_bak_1_crashed_0", marker, "__ingestr_cdc_shd_1_crashed_0").
				AddRow("crashed", int64(-1), owner, "", "", "", "", "", "", false, false, int64(0), "", "", "")
		}
		mock.ExpectQuery(`FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"\s+WHERE "batch_id" = 'crashed'\s+ORDER BY`).WillReturnRows(journalRows("own"))
		expectRecoveryClaim(mock).
			WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectQuery(`FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"\s+WHERE "batch_id" = 'crashed'\s+ORDER BY`).WillReturnRows(journalRows("settle-rtok"))
		expectPublishSettled(mock)
		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
			WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(109)))
		expectPublishLineage(mock, "iceberg", "analytics", "t1", 109, 101)
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."t1" AS t`).WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectExec(`DELETE FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" WHERE "batch_id" = 'crashed'`).WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectExec(regexp.QuoteMeta(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_bak_1_crashed_0"`)).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(regexp.QuoteMeta(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_shd_1_crashed_0"`)).WillReturnResult(sqlmock.NewResult(0, 0))

		release, verify, err := d.acquireCDCTargetLocks(context.WithValue(t.Context(), atomicRecoveryCtxKey{}, true), "analytics.t1")
		require.NoError(t, err)
		require.NoError(t, verify())
		expectTargetLockRelease(mock, "iceberg", "analytics", "t1", "settle-tok")
		require.NoError(t, release())
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("live batch journaling the locked target is waited out", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{
			db:                    db,
			catalog:               "iceberg",
			schema:                "analytics",
			atomicRecoveryEnabled: true,
			atomicJournalTTL:      150 * time.Millisecond,
			newLeaseToken:         deterministicTokenGen("wait-tok"),
		}

		expectTargetLockAcquire(mock, "iceberg", "analytics", "t1", "wait-tok")
		mock.ExpectQuery(pendingSQL).
			WillReturnRows(sqlmock.NewRows([]string{"batch_id", "target_catalog", "target_schema", "target_name", "expired"}).
				AddRow("live", "iceberg", "analytics", "t1", false).
				AddRow("other", "iceberg", "analytics", "t9", true))
		mock.ExpectQuery(pendingSQL).
			WillReturnRows(sqlmock.NewRows([]string{"batch_id", "target_catalog", "target_schema", "target_name", "expired"}))

		release, _, err := d.acquireCDCTargetLocks(t.Context(), "analytics.t1")
		require.NoError(t, err)
		expectTargetLockRelease(mock, "iceberg", "analytics", "t1", "wait-tok")
		require.NoError(t, release())
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestTrimAtomicBatchJournal(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
	journal := `"iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"`

	d.trimAtomicBatchJournal(t.Context(), "iceberg", journal, "2f00000000000000")
	require.NoError(t, mock.ExpectationsWereMet())

	// Each step is optional: without the first one, the others still run.
	mock.ExpectExec("ALTER TABLE " + journal + " SET PROPERTIES delete_after_commit_enabled").WillReturnError(errors.New("not supported"))
	mock.ExpectExec("ALTER TABLE " + journal + " EXECUTE optimize").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("ALTER TABLE " + journal + " EXECUTE expire_snapshots.retention_threshold => '900s'").
		WithArgs(sql.Named("X-Trino-Session", "iceberg.expire_snapshots_min_retention=0s")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	d.trimAtomicBatchJournal(t.Context(), "iceberg", journal, "1f00000000000000")
	require.NoError(t, mock.ExpectationsWereMet())
}

type revocableLease struct{ done chan struct{} }

func (l *revocableLease) Done() <-chan struct{} { return l.done }
func (l *revocableLease) Err() error            { return source.ErrConnectorLeaseLost }
func (l *revocableLease) Release() error        { return nil }

func TestMergeCDCTablesAtomically_CommitPointAmbiguity(t *testing.T) {
	t.Parallel()

	m1 := "c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1"
	m2 := "c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2"
	inc1 := trinoTableIncarnation("iceberg", "analytics", "t1", m1)
	inc2 := trinoTableIncarnation("iceberg", "analytics", "t2", m2)
	firstTable, secondTable := "t1", "t2"
	if strings.Compare(destination.CDCTargetKey("iceberg", "analytics", "t1"), destination.CDCTargetKey("iceberg", "analytics", "t2")) > 0 {
		firstTable, secondTable = "t2", "t1"
	}

	expectPreparedBatch := func(mock sqlmock.Sqlmock, tokA, tokB string) {
		expectTargetLockAcquire(mock, "iceberg", "analytics", firstTable, tokA)
		expectTargetLockAcquire(mock, "iceberg", "analytics", secondTable, tokB)
		mock.ExpectExec(`CREATE SCHEMA IF NOT EXISTS "iceberg"."_bruin_staging"`).WillReturnResult(sqlmock.NewResult(0, 0))
		expectAtomicJournalSetup(mock, "iceberg")
		for _, tbl := range []struct {
			name, marker string
			snapID       int64
		}{{"t1", m1, 101}, {"t2", m2, 202}} {
			expectIncarnationLookup(mock, "iceberg", "analytics", tbl.name, true, trinoIncarnationCommentPrefix+tbl.marker)
			expectTrinoSwapColumns(mock, "iceberg")
			mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."` + tbl.name + `\$refs"`).
				WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(tbl.snapID))
			mock.ExpectExec(`CREATE TABLE "iceberg"."_bruin_staging"."__ingestr_cdc_bak_`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(`CREATE TABLE "iceberg"."_bruin_staging"."__ingestr_cdc_shd_`).WillReturnResult(sqlmock.NewResult(0, 1))
			expectIncarnationLookup(mock, "iceberg", "analytics", tbl.name, true, trinoIncarnationCommentPrefix+tbl.marker)
			mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."` + tbl.name + `\$refs"`).
				WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(tbl.snapID))
		}
		expectStagedNullKeyCheck(mock)
		mock.ExpectExec(`MERGE INTO "iceberg"."_bruin_staging"."__ingestr_cdc_shd_`).WillReturnResult(sqlmock.NewResult(0, 1))
		expectStagedNullKeyCheck(mock)
		mock.ExpectExec(`MERGE INTO "iceberg"."_bruin_staging"."__ingestr_cdc_shd_`).WillReturnResult(sqlmock.NewResult(0, 1))
		for _, tbl := range []struct {
			name, marker string
			snapID       int64
		}{{"t1", m1, 101}, {"t2", m2, 202}} {
			expectIncarnationLookup(mock, "iceberg", "analytics", tbl.name, true, trinoIncarnationCommentPrefix+tbl.marker)
			mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."` + tbl.name + `\$refs"`).
				WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(tbl.snapID))
		}
	}
	expectPublishedBatch := func(mock sqlmock.Sqlmock, tokA, tokB string) {
		expectPreparedBatch(mock, tokA, tokB)
		for _, tbl := range []struct{ name, marker string }{{"t1", m1}, {"t2", m2}} {
			mock.ExpectExec(`INSERT INTO "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec(`(?s)MERGE INTO "iceberg"."analytics"."` + tbl.name + `" AS t.*EXISTS \(SELECT 1 FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" WHERE "batch_id" = '[0-9a-f]+' AND "step_ord" = BIGINT '-1' AND "owner_token" = '[0-9a-f]+'\)`).
				WillReturnResult(sqlmock.NewResult(0, 2))
			expectIncarnationLookup(mock, "iceberg", "analytics", tbl.name, true, trinoIncarnationCommentPrefix+tbl.marker)
			expectIncarnationLookup(mock, "iceberg", "analytics", tbl.name, true, trinoIncarnationCommentPrefix+tbl.marker)
		}
	}

	merges := []destination.CDCAtomicTableMerge{
		{Options: destination.MergeOptions{TargetTable: "analytics.t1", StagingTable: "_bruin_staging.t1_stg", PrimaryKeys: []string{"id"}, Columns: []string{"id", destination.CDCLSNColumn}, CDCExpectedIncarnation: inc1}},
		{Options: destination.MergeOptions{TargetTable: "analytics.t2", StagingTable: "_bruin_staging.t2_stg", PrimaryKeys: []string{"id"}, Columns: []string{"id", destination.CDCLSNColumn}, CDCExpectedIncarnation: inc2}},
	}

	t.Run("a lock lost while the journal is written stops the batch before it publishes", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		lease := &revocableLease{done: make(chan struct{})}
		d := &TrinoDestination{
			db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("late-a", "late-b"),
			beforeAtomicPublishStep: func(int, string) error {
				close(lease.done)
				return nil
			},
		}

		expectPreparedBatch(mock, "late-a", "late-b")
		mock.ExpectExec(`INSERT INTO "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`DELETE FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"`).WillReturnResult(sqlmock.NewResult(0, 2))
		for range 2 {
			mock.ExpectExec(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_shd_`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_bak_`).WillReturnResult(sqlmock.NewResult(0, 0))
		}
		expectTargetLockRelease(mock, "iceberg", "analytics", secondTable, "late-b")
		expectTargetLockRelease(mock, "iceberg", "analytics", firstTable, "late-a")

		ctx := source.WithConnectorLeaseGuard(t.Context(), source.NewConnectorLeaseGuard(lease))
		require.ErrorIs(t, d.MergeCDCTablesAtomically(ctx, merges), source.ErrConnectorLeaseLost)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("journal DELETE that committed despite a lost response is treated as committed", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("amb-a", "amb-b")}

		expectPublishedBatch(mock, "amb-a", "amb-b")
		expectJournalCommit(mock).WillReturnError(errors.New("Error reading response: connection reset by peer"))
		expectJournalCommit(mock).WillReturnResult(sqlmock.NewResult(0, 3))
		mock.ExpectExec(`DELETE FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" WHERE .*"owner_token" = 'committed'`).
			WillReturnResult(sqlmock.NewResult(0, 3))
		for range 2 {
			mock.ExpectExec(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_shd_`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(`DROP TABLE IF EXISTS "iceberg"."_bruin_staging"."__ingestr_cdc_bak_`).WillReturnResult(sqlmock.NewResult(0, 0))
		}
		expectTargetLockRelease(mock, "iceberg", "analytics", secondTable, "amb-b")
		expectTargetLockRelease(mock, "iceberg", "analytics", firstTable, "amb-a")

		require.NoError(t, d.MergeCDCTablesAtomically(t.Context(), merges))
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("unknown commit outcome keeps backups and journal for recovery instead of rolling back", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("unk-a", "unk-b")}

		expectPublishedBatch(mock, "unk-a", "unk-b")
		expectJournalCommit(mock).WillReturnError(errors.New("Error reading response: connection reset by peer"))
		expectJournalCommit(mock).WillReturnError(errors.New("Error reading response: connection reset by peer"))
		expectTargetLockRelease(mock, "iceberg", "analytics", secondTable, "unk-b")
		expectTargetLockRelease(mock, "iceberg", "analytics", firstTable, "unk-a")

		err = d.MergeCDCTablesAtomically(t.Context(), merges)
		require.ErrorContains(t, err, "commit outcome is unknown")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("commit compare-and-set that finds the batch claimed by recovery keeps everything for the recoverer", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newLeaseToken: deterministicTokenGen("tko-a", "tko-b")}

		expectPublishedBatch(mock, "tko-a", "tko-b")
		expectJournalCommit(mock).WillReturnResult(sqlmock.NewResult(0, 0))
		expectTargetLockRelease(mock, "iceberg", "analytics", secondTable, "tko-b")
		expectTargetLockRelease(mock, "iceberg", "analytics", firstTable, "tko-a")

		err = d.MergeCDCTablesAtomically(t.Context(), merges)
		require.ErrorContains(t, err, "taken over by crash recovery")
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func expectPublishLineage(mock sqlmock.Sqlmock, catalog, schemaName, table string, snapshotID, parentID int64) {
	expectSnapshotLineage(mock, catalog, schemaName, table, snapshotID, parentID, "overwrite")
	expectTrinoSwapColumns(mock, catalog)
	mock.ExpectQuery(regexp.QuoteMeta(`FROM "`+catalog+`"."`+schemaName+`"."`+table+`" FOR VERSION AS OF `) + strconv.FormatInt(snapshotID, 10) + ` EXCEPT ALL`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(2), int64(2), int64(0), int64(0)))
}

func expectNoSnapshotRefs(mock sqlmock.Sqlmock, catalog, schemaName, table string) {
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT snapshot_id FROM "` + catalog + `"."` + schemaName + `"."` + table + `$refs"`)).
		WillReturnError(errors.New("TABLE_NOT_FOUND: Table '" + table + "$refs' does not exist"))
}

func expectPublishSettled(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`SELECT COUNT\(\*\) FROM system.runtime.queries`).
		WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(int64(0)))
}

func expectRecoveryClaim(mock sqlmock.Sqlmock) *sqlmock.ExpectedExec {
	return mock.ExpectExec(`UPDATE "[a-z]+"."_bruin_staging"."__ingestr_cdc_batch_journal" SET "owner_token" = '[0-9a-z-]+', "expires_at_ms"`)
}

func expectJournalCommit(mock sqlmock.Sqlmock) *sqlmock.ExpectedExec {
	return mock.ExpectExec(`UPDATE "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" SET "owner_token" = 'committed', "expires_at_ms" = BIGINT '0'`)
}

func TestTrinoIncarnationMarker_RequiresExactComment(t *testing.T) {
	t.Parallel()

	marker := "0123456789abcdef0123456789abcdef"
	require.Equal(t, marker, trinoIncarnationMarker(trinoIncarnationCommentPrefix+marker))
	require.Empty(t, trinoIncarnationMarker(trinoIncarnationCommentPrefix+marker+" "))
	require.Empty(t, trinoIncarnationMarker(" "+trinoIncarnationCommentPrefix+marker))
	require.Empty(t, trinoIncarnationMarker(trinoIncarnationCommentPrefix+marker+"\n"))
}

func TestClaimMarkerTable_LivesInTargetCatalog(t *testing.T) {
	t.Parallel()

	d := &TrinoDestination{catalog: "cat_a", schema: "analytics"}
	target := destination.CDCTargetKey("shared", "sales", "orders")

	catalog, schemaName, name, err := d.claimMarkerTable("_bruin_staging._ingestr_cdc_claims", "shared.sales.orders", target)
	require.NoError(t, err)
	require.Equal(t, "shared", catalog)
	require.Equal(t, "_bruin_staging", schemaName)
	require.Equal(t, "cdc_claim_"+destination.CDCTargetKeyDigest(target), name)

	other := &TrinoDestination{catalog: "cat_b", schema: "analytics"}
	catalogB, schemaB, nameB, err := other.claimMarkerTable("_bruin_staging._ingestr_cdc_claims", "shared.sales.orders", target)
	require.NoError(t, err)
	require.Equal(t, []string{catalog, schemaName, name}, []string{catalogB, schemaB, nameB})
}

func TestRestoreAtomicTargetEntry_RejectsUnrelatedChildOfPreSnapshot(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
	marker := "a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0a0"

	expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
	mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
		WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(105)))
	expectSnapshotLineage(mock, "iceberg", "analytics", "t1", 105, 101, "append")
	expectTrinoSwapColumns(mock, "iceberg")
	mock.ExpectQuery(regexp.QuoteMeta(`FROM "iceberg"."analytics"."t1" FOR VERSION AS OF 105 EXCEPT ALL`)).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(3), int64(2), int64(1), int64(0)))
	expectTrinoSwapColumns(mock, "iceberg")
	expectTrinoSwapColumns(mock, "iceberg")
	mock.ExpectQuery(`EXCEPT ALL`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(3), int64(2), int64(1), int64(0)))

	err = d.restoreAtomicTargetEntry(t.Context(), "iceberg", trinoRecoveryTestEntry(marker), false)
	require.ErrorContains(t, err, "refusing to roll back")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestIsDefinitelyUnappliedTrinoPublishError(t *testing.T) {
	t.Parallel()

	require.True(t, isDefinitelyUnappliedTrinoPublishError(errors.New("INVALID_CAST_ARGUMENT: Cannot cast 'INGESTR_CDC_INCARNATION_CHANGED:1' to BOOLEAN")))
	require.True(t, isDefinitelyUnappliedTrinoPublishError(errors.New("ICEBERG_COMMIT_ERROR: Failed to commit")))
	require.True(t, isDefinitelyUnappliedTrinoPublishError(errors.New("TABLE_NOT_FOUND: Table 'x' does not exist")))
	require.False(t, isDefinitelyUnappliedTrinoPublishError(errors.New("trino: query failed (410 Gone): \"\"")))
	require.False(t, isDefinitelyUnappliedTrinoPublishError(context.Canceled))
	require.False(t, isDefinitelyUnappliedTrinoPublishError(errors.New("GENERIC_INTERNAL_ERROR: something odd")))
}

func TestCheckGuardedCDCIncarnation_RequiresTableCommentMarker(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
	marker := "b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0"
	inc := trinoTableIncarnation("iceberg", "analytics", "t1", marker)

	for range 2 {
		expectIncarnationLookupWithComments(mock, "iceberg", "analytics", "t1", true, "", trinoIncarnationCommentPrefix+marker)
	}
	require.ErrorContains(t, d.checkCDCIncarnation(t.Context(), "analytics.t1", inc), "physical incarnation changed", "a column marker alone does not identify the incarnation")
	require.ErrorContains(t, d.checkGuardedCDCIncarnation(t.Context(), "analytics.t1", inc, marker), "physical incarnation changed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestMaybeRecoverInterruptedAtomicBatches_ToleratesAccessDenied(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", atomicRecoveryEnabled: true}

	mock.ExpectQuery(`SELECT DISTINCT "batch_id" FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"`).
		WillReturnError(errors.New("Access Denied: Cannot select from table iceberg._bruin_staging.__ingestr_cdc_batch_journal"))

	_, err = d.maybeRecoverInterruptedAtomicBatches(t.Context(), "analytics.t1")
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRecoverExpiredAtomicBatch_RefusesPartialClaim(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics", newRecoveryToken: deterministicTokenGen("part-rtok")}

	marker := "abababababababababababababababab"
	inc := trinoTableIncarnation("iceberg", "analytics", "t1", marker)
	journalSQL := `FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal"\s+WHERE "batch_id" = 'partial'\s+ORDER BY`
	rows := func(stepOwner, placeholderOwner string) *sqlmock.Rows {
		return sqlmock.NewRows(trinoTestJournalCols).
			AddRow("partial", int64(0), stepOwner, "analytics.t1", "iceberg", "analytics", "t1", inc, marker, true, true, int64(101), "__ingestr_cdc_bak_1_partial_0", marker, "__ingestr_cdc_shd_1_partial_0").
			AddRow("partial", int64(-1), placeholderOwner, "", "", "", "", "", "", false, false, int64(0), "", "", "")
	}
	mock.ExpectQuery(journalSQL).WillReturnRows(rows("own", "own"))
	mock.ExpectExec(`UPDATE "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" SET "owner_token" = 'part-rtok'.*AND \(SELECT MAX\("expires_at_ms"\) FROM "iceberg"."_bruin_staging"."__ingestr_cdc_batch_journal" WHERE "batch_id" = 'partial'`).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(journalSQL).WillReturnRows(rows("own", "part-rtok"))

	heldKeys := map[string]struct{}{destination.CDCTargetKey("iceberg", "analytics", "t1"): {}}
	journalFQN := qualifyTrinoTable("iceberg", trinoCDCLeaseSchema, trinoCDCBatchJournalTable)
	err = d.recoverSingleExpiredAtomicBatchHolding(t.Context(), "iceberg", journalFQN, "partial", heldKeys, heldKeys)
	require.ErrorContains(t, err, "only partially claimed")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRestoreAtomicTargetEntry_WithoutSnapshotRefsRequiresShadowMatch(t *testing.T) {
	t.Parallel()

	marker := "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	entry := trinoAtomicJournalEntry{
		batchID: "norefs", stepOrd: 0, ownerToken: "own",
		targetTable: "analytics.t1", targetCatalog: "iceberg", targetSchema: "analytics", targetName: "t1",
		expectedIncarnation: trinoTableIncarnation("iceberg", "analytics", "t1", marker), targetMarker: marker,
		backupName: "__ingestr_cdc_bak_1_norefs_0", backupMarker: marker, shadowName: "__ingestr_cdc_shd_1_norefs_0",
	}
	compareSQL := func(from string) string {
		return regexp.QuoteMeta(`(SELECT COUNT(*) FROM ` + from + `)`)
	}

	t.Run("target diverged from the shadow is refused", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectQuery(compareSQL(`"iceberg"."analytics"."t1"`)).
			WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(3), int64(2), int64(1), int64(0)))
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectQuery(compareSQL(`"iceberg"."analytics"."t1"`)).
			WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(3), int64(1), int64(2), int64(0)))

		err = d.restoreAtomicTargetEntry(t.Context(), "iceberg", entry, false)
		require.ErrorContains(t, err, "refusing to roll back")
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("target holding exactly the shadow rows is restored", func(t *testing.T) {
		t.Parallel()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

		expectIncarnationLookup(mock, "iceberg", "analytics", "t1", true, trinoIncarnationCommentPrefix+marker)
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectQuery(compareSQL(`"iceberg"."analytics"."t1"`)).
			WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d"}).AddRow(int64(2), int64(2), int64(0), int64(0)))
		expectTrinoSwapColumns(mock, "iceberg")
		expectTrinoSwapColumns(mock, "iceberg")
		mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."t1" AS t`).WillReturnResult(sqlmock.NewResult(0, 2))

		require.NoError(t, d.restoreAtomicTargetEntry(t.Context(), "iceberg", entry, false))
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestRestoreAtomicTargetEntry_HiddenTargetIsNotTreatedAsDropped(t *testing.T) {
	t.Parallel()

	marker := "dededededededededededededededede"
	entry := trinoAtomicJournalEntry{
		batchID: "hidden", stepOrd: 0, ownerToken: "own",
		targetTable: "analytics.t1", targetCatalog: "iceberg", targetSchema: "analytics", targetName: "t1",
		expectedIncarnation: trinoTableIncarnation("iceberg", "analytics", "t1", marker), targetMarker: marker,
		hasRefs: true, hasPreSnapshot: true, preSnapshotID: 101,
		backupName: "__ingestr_cdc_bak_1_hidden_0", backupMarker: marker, shadowName: "__ingestr_cdc_shd_1_hidden_0",
	}
	probeSQL := regexp.QuoteMeta(`SELECT 1 FROM "iceberg"."analytics"."t1" WHERE FALSE`)

	for _, tc := range []struct {
		name    string
		probe   func(*sqlmock.ExpectedQuery)
		wantErr string
	}{
		{"target visible to queries but not to metadata is refused", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(sqlmock.NewRows([]string{"one"}))
		}, "not visible in information_schema"},
		{"probe failure is surfaced", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnError(errors.New("Access Denied: Cannot select from table analytics.t1"))
		}, "confirm Trino CDC atomic batch target"},
		{"truly dropped target is skipped", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnError(errors.New("TABLE_NOT_FOUND: Table 'iceberg.analytics.t1' does not exist"))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

			mock.ExpectQuery(`FROM "iceberg".information_schema.tables`).WillReturnError(sql.ErrNoRows)
			tc.probe(mock.ExpectQuery(probeSQL))

			err = d.restoreAtomicTargetEntry(t.Context(), "iceberg", entry, false)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestRestoreAtomicTargetEntry_HiddenLSNColumnStillRestores(t *testing.T) {
	t.Parallel()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}

	marker := "f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1f1"
	entry := trinoAtomicJournalEntry{
		batchID: "hiddencol", stepOrd: 0, ownerToken: "own",
		targetTable: "analytics.t1", targetCatalog: "iceberg", targetSchema: "analytics", targetName: "t1",
		expectedIncarnation: trinoTableIncarnation("iceberg", "analytics", "t1", marker), targetMarker: marker,
		hasRefs: true, hasPreSnapshot: true, preSnapshotID: 101,
		backupName: "__ingestr_cdc_bak_1_hiddencol_0", backupMarker: marker, shadowName: "__ingestr_cdc_shd_1_hiddencol_0",
	}

	expectIncarnationLookup(mock, "iceberg", "analytics", "t1", false, trinoIncarnationCommentPrefix+marker)
	mock.ExpectQuery(`SELECT snapshot_id FROM "iceberg"."analytics"."t1\$refs"`).
		WillReturnRows(sqlmock.NewRows([]string{"snapshot_id"}).AddRow(int64(109)))
	expectPublishLineage(mock, "iceberg", "analytics", "t1", 109, 101)
	expectTrinoSwapColumns(mock, "iceberg")
	expectTrinoSwapColumns(mock, "iceberg")
	mock.ExpectExec(`MERGE INTO "iceberg"."analytics"."t1" AS t`).WillReturnResult(sqlmock.NewResult(0, 2))

	require.NoError(t, d.restoreAtomicTargetEntry(t.Context(), "iceberg", entry, false))
	require.NoError(t, mock.ExpectationsWereMet())
}
