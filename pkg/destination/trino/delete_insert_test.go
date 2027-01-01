package trino

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
	"github.com/trinodb/trino-go-client/trino"
)

const (
	explainEventsMerge = `EXPLAIN MERGE INTO "lake"."prod"."events" AS t USING (SELECT 1) AS s ON t."day" IS NOT NULL WHEN MATCHED THEN DELETE WHEN NOT MATCHED THEN INSERT ("day") VALUES (NULL)`
	eventsConnector    = `SELECT connector_name FROM system.metadata.catalogs WHERE catalog_name = 'lake'`
	eventsMerge        = `MERGE INTO "lake"."prod"."events" AS t
USING (
  SELECT 0 AS "__ingestr_deletes_", "id", "day", "__ingestr_deletes" FROM (%s) AS _staged
  UNION ALL
  SELECT 1, NULL, NULL, NULL
) AS s
ON t."day" >= %s AND t."day" <= %s AND IF(t."day" IS NULL, 0, 1) = s."__ingestr_deletes_"
WHEN MATCHED THEN DELETE
WHEN NOT MATCHED AND s."__ingestr_deletes_" = 0 THEN INSERT ("id", "day", "__ingestr_deletes") VALUES (s."id", s."day", s."__ingestr_deletes")`
)

func newEventsMock(t *testing.T) (*TrinoDestination, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		switch expected {
		case "columns":
			return sqlmock.QueryMatcherRegexp.Match("information_schema.columns", actual)
		case "create":
			return sqlmock.QueryMatcherRegexp.Match("^CREATE TABLE", actual)
		}
		return sqlmock.QueryMatcherEqual.Match(expected, actual)
	})))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return &TrinoDestination{db: db, catalog: "lake", schema: "prod", hiveCatalogs: map[string]*hiveTypes{"lake": nil}}, mock
}

func expectEventsColumns(mock sqlmock.Sqlmock, keyType string) {
	mock.ExpectQuery("columns").WillReturnRows(sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}).
		AddRow("id", "bigint", "YES").AddRow("day", keyType, "YES"))
}

func expectEventsConnector(mock sqlmock.Sqlmock, name string) {
	mock.ExpectQuery(eventsConnector).WillReturnRows(sqlmock.NewRows([]string{"connector_name"}).AddRow(name))
}

func TestDeleteInsertMergeSQL(t *testing.T) {
	const staged = `"lake"."stage"."events"`
	for _, tt := range []struct {
		name        string
		primaryKeys []string
		wantStaged  string
	}{
		{"keeps duplicates without a primary key", nil, `SELECT "id", "day", "__ingestr_deletes" FROM ` + staged},
		{"keeps the latest row per primary key", []string{"id"}, `SELECT "id", "day", "__ingestr_deletes" FROM (SELECT "id", "day", "__ingestr_deletes", ROW_NUMBER() OVER (PARTITION BY "id" ORDER BY "day" DESC) AS __bruin_dedup_rn FROM ` + staged + `) AS _numbered WHERE __bruin_dedup_rn = 1`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, mock := newEventsMock(t)
			expectEventsColumns(mock, "date")
			expectEventsConnector(mock, "iceberg")
			mock.ExpectExec(explainEventsMerge).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(fmt.Sprintf(eventsMerge, tt.wantStaged, "DATE '2024-01-01'", "DATE '2024-01-31'")).WillReturnResult(sqlmock.NewResult(0, 2))
			require.NoError(t, d.DeleteInsertTable(t.Context(), destination.DeleteInsertOptions{
				StagingTable: "stage.events", TargetTable: "prod.events", IncrementalKey: "day",
				IntervalStart: "2024-01-01", IntervalEnd: "2024-01-31",
				Columns: []string{"id", "day", "__ingestr_deletes"}, PrimaryKeys: tt.primaryKeys,
			}))
		})
	}
}

func TestDeleteInsertDecimalBoundsComeFromStaging(t *testing.T) {
	d, mock := newEventsMock(t)
	expectEventsColumns(mock, "decimal(38,9)")
	mock.ExpectQuery(`SELECT CAST(min("day") AS VARCHAR), CAST(max("day") AS VARCHAR) FROM "lake"."stage"."events"`).
		WillReturnRows(sqlmock.NewRows([]string{"min", "max"}).AddRow("-0.100000000", "12345678901234567890123456789.123456789"))
	lower, upper, err := d.intervalBounds(t.Context(), destination.DeleteInsertOptions{
		StagingTable: "stage.events", TargetTable: "prod.events", IncrementalKey: "day",
		IntervalStart: -0.1, IntervalEnd: 12345678901234567890123456789.123456789,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"DECIMAL '-0.100000000'", "DECIMAL '12345678901234567890123456789.123456789'"}, []string{lower, upper})
}

func TestIntervalBoundLiteral(t *testing.T) {
	kolkata := time.FixedZone("IST", 5*3600+1800)
	at := time.Date(2024, 3, 10, 1, 2, 3, 456789000, kolkata)
	for _, tt := range []struct {
		bound     any
		trinoType string
		want      string
	}{
		{at, "timestamp(6)", "TIMESTAMP '2024-03-09 19:32:03.456789'"},
		{&at, "timestamp(3)", "TIMESTAMP '2024-03-09 19:32:03.456789'"},
		{at, "timestamp(6) with time zone", "TIMESTAMP '2024-03-09 19:32:03.456789 UTC'"},
		{time.Date(2024, 3, 10, 0, 0, 0, 0, time.UTC), "date", "DATE '2024-03-10'"},
		{"2024-03-10", "date", "DATE '2024-03-10'"},
		{"2024-03-10", "timestamp(6)", "TIMESTAMP '2024-03-10 00:00:00'"},
		{int64(math.MinInt64), "bigint", "BIGINT '-9223372036854775808'"},
		{int64(5), "decimal(10,2)", "BIGINT '5'"},
		{0.1, "double", "DOUBLE '0.1'"},
		{1e300, "double", "DOUBLE '1e+300'"},
		{math.Inf(-1), "real", "DOUBLE '-Infinity'"},
		{"it's", "varchar", "'it''s'"},
		{"ğ", "varchar", "'ğ'"},
		{"6b1f0e4c-0000-0000-0000-000000000001", "uuid", "UUID '6b1f0e4c-0000-0000-0000-000000000001'"},
	} {
		got, err := intervalBoundLiteral(tt.bound, tt.trinoType)
		require.NoError(t, err)
		require.Equal(t, tt.want, got)
	}
	for _, tt := range []struct {
		bound     any
		trinoType string
	}{
		{at, "bigint"}, {at, "varchar"}, {int64(1), "varchar"}, {"x", "timestamp(6)"}, {nil, "date"}, {(*time.Time)(nil), "date"},
	} {
		_, err := intervalBoundLiteral(tt.bound, tt.trinoType)
		require.ErrorContains(t, err, "can't be compared with a column of type "+tt.trinoType)
	}
}

func TestCheckDeleteInsertTableConnectors(t *testing.T) {
	unsupported := &trino.ErrTrino{ErrorName: "NOT_SUPPORTED", Message: "no"}
	// Only a table that gets this far without a refusal starts a transaction, which this destination can't.
	const triesTransaction = "trino transaction tracking is not configured"
	for _, tt := range []struct {
		name       string
		connector  string
		hive       bool
		properties error
		explains   bool
		explain    error
		wantErr    string
	}{
		{connector: "iceberg", explains: true},
		{name: "unplannable ", connector: "iceberg", explains: true, explain: unsupported, wantErr: "failed to plan a MERGE"},
		{connector: "hive", hive: true, explains: true, explain: unsupported, wantErr: triesTransaction},
		{connector: "postgresql", wantErr: "the postgresql connector does not support replacing rows in one commit"},
		{connector: "memory", wantErr: "the memory connector does not support replacing rows in one commit"},
		{name: "hidden name", explains: true},
		{name: "hidden name of a database", properties: &trino.ErrTrino{ErrorName: "TABLE_NOT_FOUND"}, wantErr: "the connector does not support replacing rows in one commit"},
		{name: "hidden name and properties", properties: &trino.ErrTrino{ErrorName: "PERMISSION_DENIED"}, wantErr: "or this user can't read its name in system.metadata.catalogs"},
		{name: "hidden name and properties of Hive", hive: true, properties: &trino.ErrTrino{ErrorName: "PERMISSION_DENIED"}, wantErr: triesTransaction},
	} {
		t.Run(tt.name+tt.connector, func(t *testing.T) {
			d, mock := newEventsMock(t)
			if tt.hive {
				d.hiveCatalogs["lake"] = hiveMicros
			}
			expectEventsConnector(mock, tt.connector)
			if tt.connector == "" {
				mock.ExpectExec(`EXPLAIN SELECT 1 FROM "lake"."prod"."events$properties"`).WillReturnResult(sqlmock.NewResult(0, 0)).WillReturnError(tt.properties)
			}
			if tt.explains {
				mock.ExpectExec(explainEventsMerge).WillReturnResult(sqlmock.NewResult(0, 0)).WillReturnError(tt.explain)
			}
			err := d.checkDeleteInsertTable(t.Context(), "prod.events", "day")
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckDeleteInsertDropsItsTable(t *testing.T) {
	const drop = `DROP TABLE IF EXISTS "lake"."stage"."events"`
	for _, tt := range []struct {
		name      string
		createErr error
		cancel    bool
		wantErr   string
	}{
		{name: "table is refused", wantErr: "nothing was changed"},
		{name: "answer to CREATE is lost", createErr: errors.New("connection reset"), wantErr: "connection reset"},
		{name: "canceled during CREATE", cancel: true, wantErr: "failed to create table"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, mock := newEventsMock(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			mock.ExpectQuery("columns").WillReturnRows(sqlmock.NewRows([]string{"column_name", "data_type", "is_nullable"}))
			mock.ExpectQuery(`SELECT 1 FROM "lake"."prod"."events__ingestr_backup" WHERE false`).WillReturnError(errors.New("table does not exist"))
			mock.ExpectExec(`CREATE SCHEMA IF NOT EXISTS "lake"."stage"`).WillReturnResult(sqlmock.NewResult(0, 0))
			mock.ExpectExec(drop).WillReturnResult(sqlmock.NewResult(0, 0))
			create := mock.ExpectExec("create").WillReturnResult(sqlmock.NewResult(0, 0))
			switch {
			case tt.cancel:
				create.WillDelayFor(time.Minute)
				time.AfterFunc(20*time.Millisecond, cancel)
			case tt.createErr != nil:
				create.WillReturnError(tt.createErr)
			default:
				expectEventsConnector(mock, "postgresql")
			}
			mock.ExpectExec(drop).WillReturnResult(sqlmock.NewResult(0, 0))

			err := d.CheckDeleteInsert(ctx, destination.DeleteInsertCheckOptions{
				StagingTable: "stage.events", TargetTable: "prod.events", IncrementalKey: "id",
				Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
			})
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestDeleteInsertScopeCondition(t *testing.T) {
	d, mock := newEventsMock(t)
	mock.ExpectQuery(`SELECT DISTINCT CAST("app_token" AS VARCHAR) FROM "lake"."stage"."events" WHERE "app_token" IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"app_token"}).AddRow("a").AddRow("b"))
	mock.ExpectQuery(`SELECT DISTINCT CAST("app" AS VARCHAR), CAST("store" AS VARCHAR) FROM "lake"."stage"."events" WHERE "app" IS NOT NULL AND "store" IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"app", "store"}).AddRow("Cat's Game", "ios"))
	opts := destination.DeleteInsertOptions{StagingTable: "stage.events", Scope: &source.DeleteScope{Columns: []string{"app_token"}, FallbackColumns: []string{"app", "store"}}}
	got, err := d.scopeCondition(t.Context(), opts)
	require.NoError(t, err)
	require.Equal(t, `((t."app_token" = 'a') OR (t."app_token" = 'b')) OR (t."app_token" IS NULL AND ((t."app" = 'Cat''s Game' AND t."store" = 'ios')))`, got)

	mock.ExpectQuery(`SELECT DISTINCT CAST("app_token" AS VARCHAR) FROM "lake"."stage"."events" WHERE "app_token" IS NOT NULL`).
		WillReturnRows(sqlmock.NewRows([]string{"app_token"}))
	got, err = d.scopeCondition(t.Context(), destination.DeleteInsertOptions{StagingTable: "stage.events", Scope: &source.DeleteScope{Columns: []string{"app_token"}}})
	require.NoError(t, err)
	require.Equal(t, "FALSE", got)
}
