package postgres

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/stretchr/testify/require"
)

func TestSchemaEvolutionKeepsUnboundedNumeric(t *testing.T) {
	decimal := func(precision, scale int) schema.Column {
		return schema.Column{Name: "v", DataType: schema.TypeDecimal, Precision: precision, Scale: scale, Nullable: true}
	}
	integer := schema.Column{Name: "v", DataType: schema.TypeInt64, Nullable: true}
	for name, tt := range map[string]struct {
		source, dest schema.Column
		columns      string
		want         []string
		wantErr      string
	}{
		"decimal":            {source: decimal(10, 2), dest: decimal(0, 0)},
		"wide decimal":       {source: decimal(76, 38), dest: decimal(0, 0)},
		"integer":            {source: integer, dest: decimal(0, 0)},
		"override":           {source: decimal(10, 2), dest: decimal(0, 0), columns: "v:decimal(38,9)"},
		"scale too high":     {source: decimal(76, 60), dest: decimal(0, 0), wantErr: "decimal widening requires precision 98"},
		"bounded is widened": {source: decimal(20, 4), dest: decimal(10, 2), want: []string{`ALTER TABLE "s"."t" ALTER COLUMN "v" TYPE NUMERIC(20,4) USING "v"::NUMERIC(20,4)`}},
	} {
		t.Run(name, func(t *testing.T) {
			overrides, err := schemaevolution.ParseColumnOverrides(tt.columns)
			require.NoError(t, err)
			comparison, err := schemaevolution.Compare(
				&schema.TableSchema{Columns: []schema.Column{tt.source}},
				&schema.TableSchema{Columns: []schema.Column{tt.dest}},
				&schemaevolution.CompareOptions{
					Overrides:             overrides,
					NormalizeSourceColumn: NewPostgresDestination().NormalizeSchemaEvolutionSourceColumn,
				},
			)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			statements, _, err := destination.RenderEvolution(&Dialect{}, "s.t", comparison)
			require.NoError(t, err)
			require.Equal(t, tt.want, statements)
		})
	}
}
