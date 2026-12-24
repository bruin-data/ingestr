//go:build integration

package trino_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/apache/arrow-go/v18/parquet"
	"github.com/apache/arrow-go/v18/parquet/pqarrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	_ "github.com/bruin-data/ingestr/pkg/source/parquet"
	"github.com/stretchr/testify/require"
)

// wideningTable loads typed rows into one Trino table and reads them back as text.
type wideningTable struct {
	db       *sql.DB
	destURI  string
	name     string // schema.table
	fqn      string
	strategy config.IncrementalStrategy
	contract string
}

func (w wideningTable) load(t *testing.T, ctx context.Context, rows string, fields ...arrow.Field) error {
	t.Helper()
	if fields[0].Name != "id" {
		fields = append([]arrow.Field{{Name: "id", Type: arrow.PrimitiveTypes.Int32}}, fields...)
	}
	for i := range fields {
		fields[i].Nullable = true
	}
	arrowSchema := arrow.NewSchema(fields, nil)
	record, _, err := array.RecordFromJSON(memory.DefaultAllocator, arrowSchema, strings.NewReader(rows))
	require.NoError(t, err)
	defer record.Release()

	path := filepath.Join(t.TempDir(), "rows.parquet")
	file, err := os.Create(path)
	require.NoError(t, err)
	writer, err := pqarrow.NewFileWriter(arrowSchema, file, parquet.NewWriterProperties(), pqarrow.NewArrowWriterProperties(pqarrow.WithStoreSchema()))
	require.NoError(t, err)
	require.NoError(t, writer.Write(record))
	require.NoError(t, writer.Close())

	cfg := &config.IngestConfig{
		SourceURI:           "parquet://" + path,
		SourceTable:         "rows",
		DestURI:             w.destURI,
		DestTable:           w.name,
		IncrementalStrategy: w.strategy,
		SchemaContract:      w.contract,
		NoLoadTimestamp:     true,
		NoRunID:             true,
	}
	if w.strategy != config.StrategyAppend {
		cfg.PrimaryKeys = []string{"id"}
	}
	if w.strategy == config.StrategyDeleteInsert {
		cfg.IncrementalKey = "id"
	}
	return pipeline.New(cfg).Run(ctx)
}

func (w wideningTable) texts(t *testing.T, ctx context.Context, statement string) []string {
	t.Helper()
	rows, err := w.db.QueryContext(ctx, statement)
	require.NoError(t, err, statement)
	defer func() { _ = rows.Close() }()
	got := []string{}
	for rows.Next() {
		var value sql.NullString
		require.NoError(t, rows.Scan(&value))
		got = append(got, value.String)
	}
	require.NoError(t, rows.Err())
	return got
}

func (w wideningTable) typeOf(t *testing.T, ctx context.Context, column string) string {
	t.Helper()
	catalog, _, _ := strings.Cut(w.fqn, ".")
	schemaName, table, _ := strings.Cut(w.name, ".")
	return strings.Join(w.texts(t, ctx, fmt.Sprintf(
		"SELECT data_type FROM %s.information_schema.columns WHERE table_schema = '%s' AND table_name = '%s' AND column_name = '%s'",
		catalog, schemaName, table, column,
	)), ",")
}

// values lists the distinct rows, so appending the same rows twice doesn't change it.
func (w wideningTable) values(t *testing.T, ctx context.Context, column string) []string {
	t.Helper()
	where := ""
	if w.strategy == config.StrategySCD2 {
		where = " WHERE _scd_is_current"
	}
	return w.texts(t, ctx, fmt.Sprintf(
		"SELECT DISTINCT CAST(id AS VARCHAR) || ' ' || coalesce(json_format(CAST(%s AS JSON)), 'null') FROM %s%s ORDER BY 1", column, w.fqn, where))
}

func decimalType(precision, scale int32) arrow.DataType {
	return &arrow.Decimal128Type{Precision: precision, Scale: scale}
}

type wideningCase struct {
	name      string
	from, to  arrow.DataType
	old, new  string // JSON values of row 1 and row 2
	trinoType string // empty if the column can't be changed
	storedOld string // the old value in the new type, if it is written differently
}

func (c wideningCase) want(strategy config.IncrementalStrategy) []string {
	old := c.old
	if c.storedOld != "" {
		old = c.storedOld
	}
	want := []string{"1 " + strings.Trim(old, `"`), "2 " + strings.Trim(c.new, `"`)}
	if strategy == config.StrategySCD2 {
		return want[1:] // row 1 is gone from the source
	}
	return want
}

func testColumnWidening(t *testing.T, ctx context.Context, table wideningTable, cases []wideningCase) {
	t.Run("one column at a time", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s to %s", tc.from, tc.to), func(t *testing.T) {
				table := table
				table.name += "_" + tc.name
				table.fqn += "_" + tc.name
				require.NoError(t, table.load(t, ctx, fmt.Sprintf(`[{"id":1,"v":%s}]`, tc.old), arrow.Field{Name: "v", Type: tc.from}))
				before := table.typeOf(t, ctx, "v")
				oldRows := table.values(t, ctx, "v")

				for range 2 {
					err := table.load(t, ctx, fmt.Sprintf(`[{"id":2,"v":%s,"added":7}]`, tc.new),
						arrow.Field{Name: "v", Type: tc.to}, arrow.Field{Name: "added", Type: arrow.PrimitiveTypes.Int32})
					if tc.trinoType == "" {
						require.ErrorContains(t, err, `cannot change column "v" of Trino table`)
						require.ErrorContains(t, err, "from "+before+" to ")
						require.ErrorContains(t, err, "--full-refresh")
						require.Equal(t, before, table.typeOf(t, ctx, "v"))
						require.Empty(t, table.typeOf(t, ctx, "added"))
						require.Equal(t, oldRows, table.values(t, ctx, "v"))
						continue
					}
					require.NoError(t, err)
					require.Equal(t, tc.trinoType, table.typeOf(t, ctx, "v"))
					require.Equal(t, tc.want(table.strategy), table.values(t, ctx, "v"))
				}
			})
		}
	})

	t.Run("a narrower source keeps the type", func(t *testing.T) {
		table := table
		table.name += "_narrow"
		table.fqn += "_narrow"
		require.NoError(t, table.load(t, ctx, `[{"id":1,"v":9223372036854775807}]`, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int64}))
		require.NoError(t, table.load(t, ctx, `[{"id":2,"v":5}]`, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int32}))
		require.Equal(t, "bigint", table.typeOf(t, ctx, "v"))
		require.Equal(t, wideningCase{old: "9223372036854775807", new: "5"}.want(table.strategy), table.values(t, ctx, "v"))
	})
}

var (
	smallToInt    = wideningCase{name: "small_int", from: arrow.PrimitiveTypes.Int16, to: arrow.PrimitiveTypes.Int32, old: "-32768", new: "2147483647", trinoType: "integer"}
	intToBig      = wideningCase{name: "int_big", from: arrow.PrimitiveTypes.Int32, to: arrow.PrimitiveTypes.Int64, old: "-2147483648", new: "9223372036854775807", trinoType: "bigint"}
	intToDecimal  = wideningCase{name: "int_dec", from: arrow.PrimitiveTypes.Int32, to: decimalType(12, 2), old: "2147483647", new: `"-9999999999.99"`, trinoType: "decimal(12,2)", storedOld: "2147483647.00"}
	bigToDouble   = wideningCase{name: "big_double", from: arrow.PrimitiveTypes.Int64, to: arrow.PrimitiveTypes.Float64, old: "9007199254740993", new: "0.5"}
	realToDouble  = wideningCase{name: "real_double", from: arrow.PrimitiveTypes.Float32, to: arrow.PrimitiveTypes.Float64, old: "0.5", new: "0.1", trinoType: "double"}
	morePrecision = wideningCase{name: "dec_prec", from: decimalType(5, 2), to: decimalType(38, 2), old: `"-999.99"`, new: `"999999999999999999999999999999999999.99"`, trinoType: "decimal(38,2)"}
	moreScale     = wideningCase{name: "dec_scale", from: decimalType(5, 2), to: decimalType(5, 3), old: `"999.99"`, new: `"99.999"`, trinoType: "decimal(6,3)", storedOld: "999.990"}
	over38Digits  = wideningCase{name: "dec_over", from: decimalType(38, 2), to: decimalType(38, 10), old: `"1.50"`, new: `"1.2345678901"`}
	intArrays     = wideningCase{name: "arr", from: arrow.ListOf(arrow.PrimitiveTypes.Int32), to: arrow.ListOf(arrow.PrimitiveTypes.Int64), old: "[1,2147483647]", new: "[9223372036854775807]", trinoType: "array(bigint)"}
	intToText     = wideningCase{name: "int_text", from: arrow.PrimitiveTypes.Int32, to: arrow.BinaryTypes.String, old: "1", new: `"abc"`}
)

func refused(cases ...wideningCase) []wideningCase {
	for i := range cases {
		cases[i].trinoType = ""
	}
	return cases
}

func TestTrinoWidensIcebergColumns(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino column widening integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	destURI, db := openIcebergSchema(t, ctx, "wide")

	cases := append([]wideningCase{intToBig, realToDouble, morePrecision, intArrays, over38Digits, bigToDouble}, refused(intToDecimal, moreScale)...)
	for _, strategy := range []config.IncrementalStrategy{config.StrategyAppend, config.StrategyMerge, config.StrategySCD2} {
		t.Run(string(strategy), func(t *testing.T) {
			t.Parallel()
			table := wideningTable{db: db, destURI: destURI, name: "wide." + string(strategy), fqn: "iceberg.wide." + string(strategy), strategy: strategy}
			testColumnWidening(t, ctx, table, cases)
		})
	}

	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	bigID := arrow.Field{Name: "id", Type: arrow.PrimitiveTypes.Int64}
	bigV := arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int64}

	t.Run("partition column", func(t *testing.T) {
		t.Parallel()
		exec(t, "CREATE TABLE iceberg.wide.parts (id integer, v integer) WITH (partitioning = ARRAY['v', 'bucket(id, 4)'])")
		exec(t, "INSERT INTO iceberg.wide.parts VALUES (1, 10), (2, 20)")
		table := wideningTable{db: db, destURI: destURI, name: "wide.parts", fqn: "iceberg.wide.parts", strategy: config.StrategyMerge}
		for range 2 {
			require.NoError(t, table.load(t, ctx, `[{"id":2,"v":9223372036854775807},{"id":3,"v":10}]`, bigV))
			require.Equal(t, []string{"1 10", "2 9223372036854775807", "3 10"}, table.values(t, ctx, "v"))
		}
	})

	t.Run("primary key", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: destURI, name: "wide.keyed", fqn: "iceberg.wide.keyed", strategy: config.StrategyMerge}
		exec(t, "CREATE TABLE iceberg.wide.keyed AS SELECT 1 AS id, 'old' AS v")
		for range 2 {
			require.NoError(t, table.load(t, ctx, `[{"id":1,"v":"new"},{"id":9223372036854775807,"v":"big"}]`, bigID, arrow.Field{Name: "v", Type: arrow.BinaryTypes.String}))
			require.Equal(t, []string{`1 "new"`, `9223372036854775807 "big"`}, table.values(t, ctx, "v"))
		}
	})

	t.Run("schema contract", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			contract, wantType, wantErr string
			want                        []string
		}{
			{"freeze", "integer", "schema contract violation", []string{"1 1"}},
			{"discard_value", "integer", "", []string{"1 1", "2 null"}},
			{"discard_row", "bigint", "", []string{"1 1"}},
		} {
			name := "contract_" + tc.contract
			exec(t, "CREATE TABLE iceberg.wide."+name+" AS SELECT 1 AS id, 1 AS v")
			table := wideningTable{db: db, destURI: destURI, name: "wide." + name, fqn: "iceberg.wide." + name, strategy: config.StrategyMerge, contract: tc.contract}
			err := table.load(t, ctx, `[{"id":2,"v":5000000000}]`, bigV)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr, tc.contract)
			} else {
				require.NoError(t, err, tc.contract)
			}
			require.Equal(t, tc.wantType, table.typeOf(t, ctx, "v"), tc.contract)
			require.Equal(t, tc.want, table.values(t, ctx, "v"), tc.contract)
		}
	})

	t.Run("discard_row must not remove target rows", func(t *testing.T) {
		t.Parallel()
		smallV := arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int32}
		for strategy, wantErr := range map[config.IncrementalStrategy]string{
			config.StrategySCD2:         "scd2 would close the current versions",
			config.StrategyDeleteInsert: "delete+insert would delete these rows",
		} {
			name := "discard_" + strings.ReplaceAll(string(strategy), "+", "_")
			table := wideningTable{db: db, destURI: destURI, name: "wide." + name, fqn: "iceberg.wide." + name, strategy: config.StrategySCD2}
			require.NoError(t, table.load(t, ctx, `[{"id":1,"v":1},{"id":2,"v":2}]`, smallV))

			table.strategy, table.contract = strategy, "discard_row"
			err := table.load(t, ctx, `[{"id":1,"v":1},{"id":2,"v":5000000000}]`, bigV)
			require.ErrorContains(t, err, `cannot change column "v"`)
			require.ErrorContains(t, err, wantErr)
			require.Equal(t, "integer", table.typeOf(t, ctx, "v"))

			if strategy == config.StrategySCD2 {
				note := arrow.Field{Name: "note", Type: arrow.BinaryTypes.String, Nullable: true}
				err := table.load(t, ctx, `[{"id":1,"v":1,"note":"new"},{"id":2,"v":2,"note":null}]`, smallV, note)
				require.ErrorContains(t, err, `cannot add column "note"`)
				require.ErrorContains(t, err, wantErr)
				require.Empty(t, table.typeOf(t, ctx, "note"))
			}

			table.strategy, table.contract = config.StrategySCD2, ""
			require.Equal(t, []string{"1 1", "2 2"}, table.values(t, ctx, "v"))
			require.NoError(t, table.load(t, ctx, `[{"id":1,"v":1},{"id":2,"v":5000000000}]`, bigV))
			require.Equal(t, []string{"1 1", "2 5000000000"}, table.values(t, ctx, "v"))
		}
	})

	t.Run("two loads at once", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: destURI, name: "wide.both", fqn: "iceberg.wide.both", strategy: config.StrategyAppend}
		for _, err := range loadWiderTwiceAtOnce(t, ctx, table) {
			// The catalog can still reject inserts that are committed at the same time.
			if err != nil {
				require.NotContains(t, err.Error(), "cannot change column")
			}
		}
		require.Equal(t, "bigint", table.typeOf(t, ctx, "v"))
	})
}

func loadWiderTwiceAtOnce(t *testing.T, ctx context.Context, table wideningTable) []error {
	t.Helper()
	require.NoError(t, table.load(t, ctx, `[{"id":0,"v":0}]`, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int32}))
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			errs[i] = table.load(t, ctx, fmt.Sprintf(`[{"id":%d,"v":5000000000}]`, i+1), arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int64})
		})
	}
	wg.Wait()
	return errs
}

func TestTrinoWidensColumnsWithoutIceberg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino column widening integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	address, db, _ := startTrinoPostgresContainer(t, ctx)

	for catalog, cases := range map[string][]wideningCase{
		"pg":     {smallToInt, intToBig, intToDecimal, realToDouble, morePrecision, moreScale, over38Digits, bigToDouble, intToText},
		"memory": refused(intToBig, realToDouble, morePrecision, intArrays, over38Digits),
	} {
		t.Run(catalog, func(t *testing.T) {
			t.Parallel()
			table := wideningTable{
				db: db, destURI: fmt.Sprintf("trino://test@%s/%s/default", address, catalog),
				name: "wide.t", fqn: catalog + ".wide.t", strategy: config.StrategyAppend,
			}
			testColumnWidening(t, ctx, table, cases)
		})
	}

	t.Run("two loads at once", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{
			db: db, destURI: fmt.Sprintf("trino://test@%s/pg/default", address),
			name: "wide_both.t", fqn: "pg.wide_both.t", strategy: config.StrategyAppend,
		}
		require.Equal(t, []error{nil, nil}, loadWiderTwiceAtOnce(t, ctx, table))
		require.Equal(t, "bigint", table.typeOf(t, ctx, "v"))
		require.Equal(t, []string{"0 0", "1 5000000000", "2 5000000000"}, table.values(t, ctx, "v"))
	})

	t.Run("varchar length", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{
			db: db, destURI: fmt.Sprintf("trino://test@%s/pg/default", address),
			name: "wide_names.t", fqn: "pg.wide_names.t", strategy: config.StrategyAppend,
		}
		for _, statement := range []string{
			"CREATE SCHEMA pg.wide_names",
			"CREATE TABLE pg.wide_names.t (id integer, v varchar(5))",
			"INSERT INTO pg.wide_names.t VALUES (1, 'abcde')",
		} {
			_, err := db.ExecContext(ctx, statement)
			require.NoError(t, err, statement)
		}
		long := strings.Repeat("ü", 300)
		require.NoError(t, table.load(t, ctx, `[{"id":2,"v":"`+long+`"}]`, arrow.Field{Name: "v", Type: arrow.BinaryTypes.String}))
		require.Equal(t, "varchar", table.typeOf(t, ctx, "v"))
		require.Equal(t, []string{`1 "abcde"`, `2 "` + long + `"`}, table.values(t, ctx, "v"))
	})
}
