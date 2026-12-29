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
	return w.texts(t, ctx, fmt.Sprintf(
		"SELECT DISTINCT CAST(id AS VARCHAR) || ' ' || coalesce(json_format(CAST(%s AS JSON)), 'null') FROM %s ORDER BY 1", column, w.fqn))
}

func decimalType(precision, scale int32) arrow.DataType {
	return &arrow.Decimal128Type{Precision: precision, Scale: scale}
}

func TestTrinoWidensIcebergColumns(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("skipping Trino column widening integration test in short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	destURI, db := openIcebergSchema(t, ctx, "wide")

	exec := func(t *testing.T, statement string) {
		t.Helper()
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	bigID := arrow.Field{Name: "id", Type: arrow.PrimitiveTypes.Int64}
	bigV := arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int64}

	t.Run("multiple columns", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: destURI, name: "wide.types", fqn: "iceberg.wide.types", strategy: config.StrategyAppend}
		exec(t, `CREATE TABLE iceberg.wide.types AS SELECT 1 AS id, REAL '0.5' AS r, DECIMAL '-999.99' AS d, ARRAY[1, 2147483647] AS a, BIGINT '9223372036854775807' AS v`)
		require.NoError(t, table.load(t, ctx, `[{"id":2,"r":0.1,"d":"999999999999999999999999999999999999.99","a":[9223372036854775807],"v":5}]`,
			arrow.Field{Name: "r", Type: arrow.PrimitiveTypes.Float64}, arrow.Field{Name: "d", Type: decimalType(38, 2)},
			arrow.Field{Name: "a", Type: arrow.ListOf(arrow.PrimitiveTypes.Int64)}, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int32}))
		require.Equal(t, "double", table.typeOf(t, ctx, "r"))
		require.Equal(t, []string{"0.5|-999.99|[1,2147483647]|9223372036854775807", "0.1|999999999999999999999999999999999999.99|[9223372036854775807]|5"},
			table.texts(t, ctx, `SELECT concat_ws('|', json_format(CAST(r AS JSON)), CAST(d AS VARCHAR), json_format(CAST(a AS JSON)), CAST(v AS VARCHAR)) FROM iceberg.wide.types ORDER BY id`))
	})

	t.Run("Iceberg refuses a decimal scale change before adding columns", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: destURI, name: "wide.scale", fqn: "iceberg.wide.scale", strategy: config.StrategyAppend}
		exec(t, `CREATE TABLE iceberg.wide.scale AS SELECT 1 AS id, DECIMAL '999.99' AS v`)
		err := table.load(t, ctx, `[{"id":2,"v":"99.999","added":7}]`, arrow.Field{Name: "v", Type: decimalType(5, 3)}, arrow.Field{Name: "added", Type: arrow.PrimitiveTypes.Int32})
		require.ErrorContains(t, err, `cannot change column "v"`)
		require.Empty(t, table.typeOf(t, ctx, "added"))
		require.Equal(t, []string{"1 999.99"}, table.values(t, ctx, "v"))
	})

	t.Run("partition column and primary key", func(t *testing.T) {
		t.Parallel()
		exec(t, "CREATE TABLE iceberg.wide.parts (id integer, v integer) WITH (partitioning = ARRAY['v', 'bucket(id, 4)'])")
		exec(t, "INSERT INTO iceberg.wide.parts VALUES (1, 10), (2, 20)")
		table := wideningTable{db: db, destURI: destURI, name: "wide.parts", fqn: "iceberg.wide.parts", strategy: config.StrategyMerge}
		require.NoError(t, table.load(t, ctx, `[{"id":2,"v":9223372036854775807},{"id":9223372036854775807,"v":10}]`, bigID, bigV))
		require.Equal(t, []string{"1 10", "2 9223372036854775807", "9223372036854775807 10"}, table.values(t, ctx, "v"))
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

func testTrinoWidensColumnsWithoutIceberg(t *testing.T, ctx context.Context, address string, db *sql.DB) {
	t.Run("PostgreSQL widens decimal precision and scale", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: "trino://test@" + address + "/pg/default", name: "wide.t", fqn: "pg.wide.t", strategy: config.StrategyAppend}
		require.NoError(t, table.load(t, ctx, `[{"id":1,"v":"999.99"}]`, arrow.Field{Name: "v", Type: decimalType(5, 2)}))
		require.NoError(t, table.load(t, ctx, `[{"id":2,"v":"99.999"}]`, arrow.Field{Name: "v", Type: decimalType(5, 3)}))
		require.Equal(t, "decimal(6,3)", table.typeOf(t, ctx, "v"))
		require.Equal(t, []string{"1 999.990", "2 99.999"}, table.values(t, ctx, "v"))
	})

	t.Run("memory refuses type changes", func(t *testing.T) {
		t.Parallel()
		table := wideningTable{db: db, destURI: "trino://test@" + address + "/memory/default", name: "wide.t", fqn: "memory.wide.t", strategy: config.StrategyAppend}
		require.NoError(t, table.load(t, ctx, `[{"id":1,"v":1}]`, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int32}))
		err := table.load(t, ctx, `[{"id":2,"v":5000000000}]`, arrow.Field{Name: "v", Type: arrow.PrimitiveTypes.Int64})
		require.ErrorContains(t, err, `cannot change column "v"`)
		require.Equal(t, []string{"1 1"}, table.values(t, ctx, "v"))
	})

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
