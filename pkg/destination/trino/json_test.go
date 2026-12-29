package trino

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/stretchr/testify/require"
)

func TestJSONTypeMapping(t *testing.T) {
	t.Parallel()

	jsonColumn := schema.Column{Name: "payload", DataType: schema.TypeJSON}
	jsonArrayColumn := schema.Column{Name: "payloads", DataType: schema.TypeArray, ArrayType: schema.TypeJSON}

	require.Equal(t, "VARCHAR", MapDataTypeToTrino(jsonColumn))
	require.Equal(t, "ARRAY(VARCHAR)", MapDataTypeToTrino(jsonArrayColumn))
	require.Equal(t, "VARIANT", mapDataTypeToTrino(jsonColumn, jsonTypeVariant))
	require.Equal(t, "ARRAY(VARIANT)", mapDataTypeToTrino(jsonArrayColumn, jsonTypeVariant))
	require.Equal(t, "VARIANT", (&Dialect{jsonType: jsonTypeVariant}).TypeName(jsonColumn))
}

func TestBuildCreateTableSQLJSONTypes(t *testing.T) {
	t.Parallel()

	columns := []schema.Column{
		{Name: "id", DataType: schema.TypeInt64},
		{Name: "payload", DataType: schema.TypeJSON},
	}

	varcharSQL := buildCreateTableSQL("iceberg", "events", "records", columns, &Dialect{})
	require.Contains(t, varcharSQL, `"payload" VARCHAR`)
	require.NotContains(t, varcharSQL, "format_version")

	variantSQL := buildCreateTableSQL("iceberg", "events", "records", columns, &Dialect{jsonType: jsonTypeVariant})
	require.Contains(t, variantSQL, `"payload" VARIANT`)
	require.Contains(t, variantSQL, "WITH (format_version = 3)")
}

func TestInsertJSONValue(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)

	builder := schema.NewJSONBuilder(mem)
	builder.Append(`{"owner":"O'Reilly"}`)
	builder.AppendNull()
	values := builder.NewArray()
	builder.Release()
	defer values.Release()

	require.Equal(t, []string{`"{\"owner\":\"O''Reilly\"}"`, "null"}, jsonValues(values))
	for mode, want := range map[jsonTypeMode]string{jsonTypeVarchar: "%s", jsonTypeVariant: "CAST(json_parse(%s) AS VARIANT)"} {
		wireType, decode := insertColumnType(values.DataType(), mode, false)
		require.Equal(t, "VARCHAR", wireType)
		require.Equal(t, want, decode)
	}
}

func TestInsertJSONArrayAsVariant(t *testing.T) {
	mem := memory.NewCheckedAllocator(memory.DefaultAllocator)
	defer mem.AssertSize(t, 0)

	builder := array.NewListBuilder(mem, schema.JSONArrowType)
	extensionBuilder := builder.ValueBuilder().(*array.ExtensionBuilder)
	storageBuilder := extensionBuilder.Builder.(*array.StringBuilder)
	builder.Append(true)
	storageBuilder.Append(`{"id":1}`)
	values := builder.NewArray()
	builder.Release()
	defer values.Release()

	require.Equal(t, []string{`["{\"id\":1}"]`}, jsonValues(values))
	wireType, decode := insertColumnType(values.DataType(), jsonTypeVariant, false)
	require.Equal(t, "ARRAY(VARCHAR)", wireType)
	require.Equal(t, "transform(%s, e0 -> CAST(json_parse(e0) AS VARIANT))", decode)
}

func TestValidateExistingVariantTable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		version     string
		columnType  string
		wantErrText string
	}{
		{name: "version 3 with variant column", version: "3", columnType: "variant"},
		{name: "version 3 with varchar column", version: "3", columnType: "varchar", wantErrText: "requires existing JSON column iceberg.events.records.payload to use VARIANT; found varchar"},
		{name: "version 2", version: "2", wantErrText: "uses format version 2"},
		{name: "invalid version", version: "unknown", wantErrText: `invalid format version "unknown"`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })

			dest := &TrinoDestination{db: db, jsonType: jsonTypeVariant}
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT 1 FROM "iceberg".information_schema.tables WHERE table_schema = 'events' AND table_name = 'records'`)).
				WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(1))
			mock.ExpectQuery(regexp.QuoteMeta(`SELECT value FROM "iceberg"."events"."records$properties" WHERE key = 'format-version'`)).
				WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(tt.version))
			if tt.version == "3" {
				mock.ExpectQuery(regexp.QuoteMeta(`SELECT column_name, data_type FROM "iceberg".information_schema.columns WHERE table_schema = 'events' AND table_name = 'records'`)).
					WillReturnRows(sqlmock.NewRows([]string{"column_name", "data_type"}).AddRow("payload", tt.columnType))
			}

			err = dest.validateExistingVariantTable(t.Context(), "iceberg", "events", "records", []schema.Column{{Name: "payload", DataType: schema.TypeJSON}})
			if tt.wantErrText == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErrText)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestValidateExistingVariantTableAllowsMissingTable(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	dest := &TrinoDestination{db: db, jsonType: jsonTypeVariant}
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT 1 FROM "iceberg".information_schema.tables WHERE table_schema = 'events' AND table_name = 'records'`)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}))

	require.NoError(t, dest.validateExistingVariantTable(t.Context(), "iceberg", "events", "records", []schema.Column{{Name: "payload", DataType: schema.TypeJSON}}))
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestNormalizeSchemaEvolutionSourceColumn(t *testing.T) {
	t.Parallel()

	t.Run("default json_type=varchar allows unchanged JSON, JSON array, interval, and unconstrained decimal on freeze resume", func(t *testing.T) {
		t.Parallel()
		dest := NewTrinoDestination()

		sourceSchema := &schema.TableSchema{
			Columns: []schema.Column{
				{Name: "id", DataType: schema.TypeInt64},
				{Name: "payload", DataType: schema.TypeJSON, Nullable: true},
				{Name: "payload_list", DataType: schema.TypeArray, ArrayType: schema.TypeJSON, Nullable: true},
				{Name: "duration", DataType: schema.TypeInterval, Nullable: true},
				{Name: "durations", DataType: schema.TypeArray, ArrayType: schema.TypeInterval, Nullable: true},
				{Name: "amount", DataType: schema.TypeDecimal, Nullable: true},
				{Name: "note", DataType: schema.TypeString, Nullable: true},
			},
		}
		destSchema := &schema.TableSchema{
			Columns: []schema.Column{
				{Name: "id", DataType: schema.TypeInt64, Nullable: true},
				mapTrinoTypeToColumn("varchar"),
				mapTrinoTypeToColumn("array(varchar)"),
				mapTrinoTypeToColumn("varchar"),
				mapTrinoTypeToColumn("array(varchar)"),
				mapTrinoTypeToColumn("decimal(38, 9)"),
				mapTrinoTypeToColumn("varchar"),
			},
		}
		for i := range destSchema.Columns {
			destSchema.Columns[i].Name = sourceSchema.Columns[i].Name
			destSchema.Columns[i].Nullable = true
		}

		// Plain VARCHAR columns remain TypeString in GetTableSchema.
		require.Equal(t, schema.TypeString, destSchema.Columns[6].DataType)

		cmp, err := schemaevolution.Compare(sourceSchema, destSchema, &schemaevolution.CompareOptions{
			NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		})
		require.NoError(t, err)
		require.False(t, cmp.HasChanges)
		res := schemaevolution.ApplyContract(schemaevolution.SchemaContract{Mode: schemaevolution.ContractFreeze}, cmp)
		require.False(t, res.HasViolations())
	})

	t.Run("narrow bounded varchar destination still triggers widening against JSON source", func(t *testing.T) {
		t.Parallel()
		dest := NewTrinoDestination()

		sourceSchema := &schema.TableSchema{
			Columns: []schema.Column{{Name: "payload", DataType: schema.TypeJSON, Nullable: true}},
		}
		narrowCol := mapTrinoTypeToColumn("varchar(16)")
		narrowCol.Name = "payload"
		narrowCol.Nullable = true
		destSchema := &schema.TableSchema{Columns: []schema.Column{narrowCol}}

		cmp, err := schemaevolution.Compare(sourceSchema, destSchema, &schemaevolution.CompareOptions{
			NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		})
		require.NoError(t, err)
		require.True(t, cmp.HasChanges)
	})

	t.Run("json_type=variant keeps TypeJSON distinct from VARCHAR destination", func(t *testing.T) {
		t.Parallel()
		dest := &TrinoDestination{jsonType: jsonTypeVariant}

		sourceSchema := &schema.TableSchema{
			Columns: []schema.Column{{Name: "payload", DataType: schema.TypeJSON, Nullable: true}},
		}
		varcharCol := mapTrinoTypeToColumn("varchar")
		varcharCol.Name = "payload"
		varcharCol.Nullable = true
		destSchema := &schema.TableSchema{Columns: []schema.Column{varcharCol}}

		cmp, err := schemaevolution.Compare(sourceSchema, destSchema, &schemaevolution.CompareOptions{
			NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		})
		require.NoError(t, err)
		require.True(t, cmp.HasChanges)

		variantCol := mapTrinoTypeToColumn("variant")
		variantCol.Name = "payload"
		variantCol.Nullable = true
		cmpVariant, err := schemaevolution.Compare(sourceSchema, &schema.TableSchema{Columns: []schema.Column{variantCol}}, &schemaevolution.CompareOptions{
			NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		})
		require.NoError(t, err)
		require.False(t, cmpVariant.HasChanges)
	})
}
