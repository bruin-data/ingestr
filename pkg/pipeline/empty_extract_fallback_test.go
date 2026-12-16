package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func fallbackTable(fallback *schema.TableSchema, err error) *source.DynamicSourceTable {
	return &source.DynamicSourceTable{
		TableName: "items",
		SchemaFn: func(context.Context) (*schema.TableSchema, error) {
			return fallback, err
		},
	}
}

func TestEmptyExtractFallbackSchemaAppliesColumnOverrides(t *testing.T) {
	sourceSchema := &schema.TableSchema{
		Name: "items",
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, IsPrimaryKey: true},
			{Name: "itemGroup", DataType: schema.TypeString, Nullable: true},
		},
		PrimaryKeys: []string{"id"},
	}
	p := &Pipeline{config: &config.IngestConfig{
		Columns:      "item_group:varchar(40),extra_note:varchar(10)",
		SchemaNaming: "snake_case",
	}}

	got, err := p.emptyExtractFallbackSchema(t.Context(), fallbackTable(sourceSchema, nil))
	require.NoError(t, err)
	require.Equal(t, []string{"id", "itemGroup", "extra_note"}, got.ColumnNames())
	require.Equal(t, 40, got.Columns[1].MaxLength, "type override applies to a fallback column")
	require.Equal(t, 10, got.Columns[2].MaxLength, "override-only column is appended")
	require.Len(t, sourceSchema.Columns, 2, "the source's own schema is not modified")
	require.Zero(t, sourceSchema.Columns[1].MaxLength)
}

func TestEmptyExtractFallbackSchemaWithoutSourceSchema(t *testing.T) {
	p := &Pipeline{config: &config.IngestConfig{Columns: "extra_note:varchar(10)"}}

	for name, table := range map[string]*source.DynamicSourceTable{
		"error":      fallbackTable(nil, errors.New("schema inference is required")),
		"nil":        fallbackTable(nil, nil),
		"no columns": fallbackTable(&schema.TableSchema{Name: "items"}, nil),
	} {
		got, err := p.emptyExtractFallbackSchema(t.Context(), table)
		require.NoError(t, err, name)
		require.Nil(t, got, name)
	}
}
