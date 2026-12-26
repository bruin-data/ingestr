//go:build integration

package trino

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/strategy"
	"github.com/stretchr/testify/require"
)

type hiveTypesRow struct{ id, at, uuid, clock string }

var hiveTypesRows = []hiveTypesRow{
	{"1", "2024-03-10 02:30:00.123456", "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "00:00:00.000000"}, // skipped by New York's clocks
	{"2", "2024-11-03 05:30:00.000001", "00000000-0000-0000-0000-000000000000", "23:59:59.999999"},
	{"3", "1960-02-29 11:34:56.654321", "ffffffff-ffff-ffff-ffff-ffffffffffff", "24:00:00.000000"},
	{"4", "9999-12-31 23:59:59.999999", "80000000-0000-0000-0000-000000000001", "12:34:56.000001"},
	{"5", "NULL", "NULL", "NULL"},
}

func hiveTypesBatch(t *testing.T, rows []hiveTypesRow) arrow.RecordBatch {
	t.Helper()
	timestampTZ, clock, text := arrow.FixedWidthTypes.Timestamp_us, arrow.FixedWidthTypes.Time64us, arrow.BinaryTypes.String
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64},
		{Name: "at", Type: timestampTZ, Nullable: true},
		{Name: "u", Type: text, Nullable: true},
		{Name: "t", Type: clock, Nullable: true},
		{Name: "ats", Type: arrow.ListOf(timestampTZ), Nullable: true},
		{Name: "us", Type: arrow.ListOf(text), Nullable: true},
		{Name: "ts", Type: arrow.ListOf(clock), Nullable: true},
		{Name: "_ingestr_loaded_at", Type: timestampTZ, Nullable: true},
	}, nil))
	defer builder.Release()
	loadedAt := arrow.Timestamp(time.Now().UnixMicro())
	for _, row := range rows {
		require.NoError(t, builder.Field(0).AppendValueFromString(row.id))
		builder.Field(7).(*array.TimestampBuilder).Append(loadedAt)
		if row.at == "NULL" {
			for i := 1; i <= 6; i++ {
				builder.Field(i).AppendNull()
			}
			continue
		}
		at, err := time.Parse("2006-01-02 15:04:05.000000", row.at)
		require.NoError(t, err)
		var hours, minutes, seconds, micros int64
		_, err = fmt.Sscanf(row.clock, "%d:%d:%d.%d", &hours, &minutes, &seconds, &micros)
		require.NoError(t, err)
		clockValue := arrow.Time64(((hours*60+minutes)*60+seconds)*1_000_000 + micros)

		builder.Field(1).(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
		builder.Field(2).(*array.StringBuilder).Append(row.uuid)
		builder.Field(3).(*array.Time64Builder).Append(clockValue)
		for i := 4; i <= 6; i++ {
			builder.Field(i).(*array.ListBuilder).Append(true)
		}
		builder.Field(4).(*array.ListBuilder).ValueBuilder().(*array.TimestampBuilder).Append(arrow.Timestamp(at.UnixMicro()))
		builder.Field(5).(*array.ListBuilder).ValueBuilder().(*array.StringBuilder).Append(row.uuid)
		builder.Field(6).(*array.ListBuilder).ValueBuilder().(*array.Time64Builder).Append(clockValue)
	}
	return builder.NewRecordBatch()
}

// testHiveTypes loads the types Hive lacks into the catalogs hive, which stores milliseconds by default, and hive_ns.
func testHiveTypes(ctx context.Context, t *testing.T, dest *TrinoDestination) {
	t.Helper()
	tableSchema := &schema.TableSchema{Columns: []schema.Column{
		{Name: "id", DataType: schema.TypeInt64},
		{Name: "at", DataType: schema.TypeTimestampTZ, Nullable: true},
		{Name: "u", DataType: schema.TypeUUID, Nullable: true},
		{Name: "t", DataType: schema.TypeTime, Nullable: true},
		{Name: "ats", DataType: schema.TypeArray, ArrayType: schema.TypeTimestampTZ, Nullable: true},
		{Name: "us", DataType: schema.TypeArray, ArrayType: schema.TypeUUID, Nullable: true},
		{Name: "ts", DataType: schema.TypeArray, ArrayType: schema.TypeTime, Nullable: true},
		{Name: "_ingestr_loaded_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	}}
	run := func(t *testing.T, s strategy.WriteStrategy, cfg config.IngestConfig, rows []hiveTypesRow) error {
		t.Helper()
		// A fresh destination, like the next run of ingestr, that must not see a type change.
		next := &TrinoDestination{db: dest.db, catalog: dest.catalog, schema: dest.schema, transactions: dest.transactions}
		found, err := next.GetTableSchema(ctx, cfg.DestTable)
		require.NoError(t, err)
		if found != nil {
			comparison, err := schemaevolution.Compare(tableSchema, found, &schemaevolution.CompareOptions{NormalizeSourceColumn: next.NormalizeSchemaEvolutionSourceColumn})
			require.NoError(t, err)
			for _, change := range comparison.Changes {
				require.Equal(t, schemaevolution.ChangeRemoveColumn, change.Type, change.ColumnName) // the _scd_ columns
			}
		}
		cfg.NoRunID = true
		return s.Execute(ctx, &strategy.IngestionJob{
			Config: &cfg, Destination: next, Schema: tableSchema, SourceSchema: tableSchema,
			Table: &source.DynamicSourceTable{
				TableName: "events", KnownSchema: true,
				SchemaFn: func(context.Context) (*schema.TableSchema, error) { return tableSchema, nil },
				ReadFn: func(_ context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
					var read []hiveTypesRow
					for _, row := range rows {
						at, _ := time.Parse("2006-01-02 15:04:05.000000", row.at)
						if (opts.IntervalStart == nil || !at.Before(*opts.IntervalStart)) && (opts.IntervalEnd == nil || !at.After(*opts.IntervalEnd)) {
							read = append(read, row)
						}
					}
					records := make(chan source.RecordBatchResult, 1)
					records <- source.RecordBatchResult{Batch: hiveTypesBatch(t, read)}
					close(records)
					return records, nil
				},
			},
		})
	}
	load := func(t *testing.T, s strategy.WriteStrategy, cfg config.IngestConfig, rows []hiveTypesRow) {
		t.Helper()
		require.NoError(t, run(t, s, cfg, rows))
	}
	query := func(t *testing.T, precision, sql string) []string {
		t.Helper()
		catalogs := []*hiveTypes{{catalog: "hive", timestampPrecision: hiveMicroseconds, setInSession: precision == "us"}}
		rows, err := dest.db.QueryContext(context.WithValue(ctx, hiveContextKey{}, catalogs), sql)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var row string
			require.NoError(t, rows.Scan(&row))
			got = append(got, row)
		}
		require.NoError(t, rows.Err())
		return got
	}

	const columns = "(id BIGINT, at TIMESTAMP(3), u VARCHAR, t VARCHAR, ats ARRAY(TIMESTAMP(3)), us ARRAY(VARCHAR), ts ARRAY(VARCHAR), _ingestr_loaded_at TIMESTAMP(3)%s) WITH (%s)"
	const acid = "format = 'ORC', transactional = true"
	for _, tt := range []struct {
		name, table, create string
		strategy            strategy.WriteStrategy
		cfg                 config.IngestConfig
		where               string
	}{
		{name: "append", table: "hive.ingestr_it.types_append", strategy: &strategy.AppendStrategy{}, where: "1 = 1"},
		{name: "append in nanoseconds", table: "hive_ns.ingestr_it.types_append_ns", strategy: &strategy.AppendStrategy{}, where: "1 = 1"},
		{name: "replace", table: "hive.ingestr_it.types_replace", strategy: &strategy.ReplaceStrategy{}, cfg: config.IngestConfig{PrimaryKeys: []string{"at", "u", "t"}}, where: "1 = 1"},
		{name: "merge", table: "hive.ingestr_it.types_merge", create: fmt.Sprintf(columns, "", acid), strategy: &strategy.MergeStrategy{}, cfg: config.IngestConfig{PrimaryKeys: []string{"at", "u", "t"}}, where: "1 = 1"},
		{
			name: "scd2", table: "hive.ingestr_it.types_scd2", strategy: &strategy.SCD2Strategy{}, cfg: config.IngestConfig{PrimaryKeys: []string{"id"}}, where: "_scd_is_current",
			create: fmt.Sprintf(columns, ", _scd_valid_from TIMESTAMP(3), _scd_valid_to TIMESTAMP(3), _scd_is_current BOOLEAN", acid),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.create != "" {
				require.NoError(t, dest.Exec(ctx, "CREATE TABLE "+tt.table+" "+tt.create))
			}
			tt.cfg.DestTable = tt.table
			var want []string
			for _, row := range hiveTypesRows {
				at := row.at
				if strings.HasPrefix(tt.table, "hive_ns") && at != "NULL" {
					at += "000"
				}
				want = append(want, strings.Join([]string{row.id, at, row.uuid, row.clock, at, row.uuid, row.clock}, " "))
			}
			for range 2 {
				load(t, tt.strategy, tt.cfg, hiveTypesRows)
				got := query(t, "us", "SELECT DISTINCT concat_ws(' ', CAST(id AS VARCHAR), coalesce(CAST(at AS VARCHAR), 'NULL'), coalesce(u, 'NULL'), coalesce(t, 'NULL'), "+
					"coalesce(CAST(ats[1] AS VARCHAR), 'NULL'), coalesce(us[1], 'NULL'), coalesce(ts[1], 'NULL')) FROM "+tt.table+" WHERE "+tt.where+" ORDER BY 1")
				require.Equal(t, want, got)
			}
			copies := 1
			if strings.HasPrefix(tt.name, "append") {
				copies = 2
			}
			require.Equal(t, []string{fmt.Sprintf("%d %d", copies*len(want), copies*len(want))},
				query(t, "us", "SELECT concat_ws(' ', CAST(count(*) AS VARCHAR), CAST(count(_ingestr_loaded_at) AS VARCHAR)) FROM "+tt.table+" WHERE "+tt.where))
			if tt.name != "scd2" {
				return
			}
			changed := append([]hiveTypesRow{}, hiveTypesRows[:4]...) // 5 was deleted in the source
			changed[0].uuid = hiveTypesRows[1].uuid
			load(t, tt.strategy, tt.cfg, changed)
			require.Equal(t, []string{"1 false true", "1 true open", "2 true open", "3 true open", "4 true open", "5 false true"},
				query(t, "us", "SELECT concat_ws(' ', CAST(id AS VARCHAR), CAST(_scd_is_current AS VARCHAR), coalesce(CAST(_scd_valid_to = (SELECT max(_scd_valid_from) FROM "+tt.table+") AS VARCHAR), 'open')) FROM "+tt.table+" ORDER BY 1"))
		})
	}

	t.Run("delete+insert on a timestamp partition", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, dest.Exec(ctx, "CREATE TABLE hive.ingestr_it.types_di (id BIGINT, u VARCHAR, t VARCHAR, ats ARRAY(TIMESTAMP(3)), us ARRAY(VARCHAR), ts ARRAY(VARCHAR), _ingestr_loaded_at TIMESTAMP(3), at TIMESTAMP(3)) WITH (format = 'ORC', partitioned_by = ARRAY['at'])"))
		row := func(id, at string) hiveTypesRow {
			return hiveTypesRow{id, "2024-03-10 " + at, hiveTypesRows[0].uuid, "01:00:00.000000"}
		}
		rows := []hiveTypesRow{row("1", "02:29:59.999000"), row("2", "02:30:00.000000"), row("3", "03:00:00.999000"), row("4", "03:00:01.000000")}
		stored := []string{"1 2024-03-10 02:29:59.999", "2 2024-03-10 02:30:00.000", "3 2024-03-10 03:00:00.999", "4 2024-03-10 03:00:01.000"}
		start, end := time.Date(2024, 3, 10, 2, 30, 0, 0, time.UTC), time.Date(2024, 3, 10, 3, 0, 0, 999_999_000, time.UTC)
		const read = "SELECT CAST(id AS VARCHAR) || ' ' || CAST(at AS VARCHAR) FROM hive.ingestr_it.types_di ORDER BY 1"
		cfg := config.IngestConfig{DestTable: "hive.ingestr_it.types_di", IncrementalKey: "at"}
		load(t, &strategy.DeleteInsertStrategy{}, cfg, rows)
		require.Equal(t, stored, query(t, "ms", read))
		cfg.IntervalStart, cfg.IntervalEnd = &start, &end
		load(t, &strategy.DeleteInsertStrategy{}, cfg, rows)
		require.Equal(t, stored, query(t, "ms", read))
		load(t, &strategy.DeleteInsertStrategy{}, cfg, append(rows[:2:2], rows[3])) // 3 was deleted in the source
		stored = append(stored[:2:2], stored[3])
		require.Equal(t, stored, query(t, "ms", read))

		// Hive only has milliseconds in partitions, so this key would become equal to the one of row 2.
		for _, s := range []strategy.WriteStrategy{&strategy.DeleteInsertStrategy{}, &strategy.AppendStrategy{}, &strategy.ReplaceStrategy{}} {
			err := run(t, s, cfg, []hiveTypesRow{row("5", "02:30:00.000400")})
			require.ErrorContains(t, err, `key column "at" has timestamps with microseconds`)
		}
		cfg.PrimaryKeys = []string{"id"} // makes replace remove duplicates first
		err := run(t, &strategy.ReplaceStrategy{}, cfg, []hiveTypesRow{row("5", "02:30:00.000400")})
		require.ErrorContains(t, err, `key column "at" has timestamps with microseconds`)
		require.Equal(t, stored, query(t, "ms", read))
	})
}
