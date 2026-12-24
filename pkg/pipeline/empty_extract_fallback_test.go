package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"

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

	got, err := p.emptyExtractFallbackSchema(t.Context(), fallbackTable(sourceSchema, nil), config.StrategyReplace)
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
		got, err := p.emptyExtractFallbackSchema(t.Context(), table, config.StrategyReplace)
		require.NoError(t, err, name)
		require.Nil(t, got, name)
	}
}

func TestEmptyExtractFallbackSchemaReadsQuerySchemaForReplace(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 1)
	querySchema := &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}}
	p := &Pipeline{config: &config.IngestConfig{IntervalStart: &start, IntervalEnd: &end}}

	for _, tt := range []struct {
		name     string
		strategy config.IncrementalStrategy
		readErr  error
		want     []string
	}{
		{name: "replace", strategy: config.StrategyReplace, want: []string{"id"}},
		{name: "replace without a readable schema", strategy: config.StrategyReplace, readErr: errors.New("syntax error")},
		{name: "append", strategy: config.StrategyAppend},
		{name: "merge", strategy: config.StrategyMerge},
		{name: "delete+insert", strategy: config.StrategyDeleteInsert},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reads []source.ReadOptions
			table := fallbackTable(nil, errors.New("schema is not available for custom queries"))
			table.ReadSchemaFn = func(_ context.Context, opts source.ReadOptions) (*schema.TableSchema, error) {
				reads = append(reads, opts)
				if tt.readErr != nil {
					return nil, tt.readErr
				}
				return querySchema, nil
			}

			got, err := p.emptyExtractFallbackSchema(t.Context(), table, tt.strategy)
			require.NoError(t, err)
			if tt.strategy != config.StrategyReplace {
				require.Empty(t, reads, "only a replace needs the query's columns")
			} else {
				require.Len(t, reads, 1)
				require.Equal(t, &start, reads[0].IntervalStart)
				require.Equal(t, &end, reads[0].IntervalEnd)
			}
			if tt.want == nil {
				require.Nil(t, got)
				return
			}
			require.Equal(t, tt.want, got.ColumnNames())
		})
	}
}
