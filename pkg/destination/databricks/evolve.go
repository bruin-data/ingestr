package databricks

import (
	"context"
	"fmt"
	"strings"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
)

var (
	_ schemaevolution.SchemaEvolver                     = (*DatabricksDestination)(nil)
	_ destination.SchemaEvolutionSourceColumnNormalizer = (*DatabricksDestination)(nil)
	_ destination.Dialect                               = (*Dialect)(nil)
	_ destination.BatchColumnAdder                      = (*Dialect)(nil)
)

// Dialect renders Delta DDL for schema evolution. Delta can add columns as a
// metadata-only change that keeps the table's identity, but generic column
// type changes are not supported.
type Dialect struct {
	d *DatabricksDestination
}

func (dl *Dialect) Name() string { return "databricks" }

func (dl *Dialect) AddColumnSQL(table string, col schema.Column) string {
	return dl.BatchAddColumnsSQL(table, []schema.Column{col})
}

func (dl *Dialect) BatchAddColumnsSQL(table string, cols []schema.Column) string {
	if len(cols) == 0 {
		return ""
	}
	defs := make([]string, len(cols))
	for i, col := range cols {
		defs[i] = fmt.Sprintf("%s %s", quoteIdentifier(col.Name), MapDataTypeToDatabricks(col))
	}
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMNS (%s)", dl.d.quoteTableRef(table), strings.Join(defs, ", "))
}

func (dl *Dialect) AlterColumnTypeSQL(string, string, schema.Column) string { return "" }

func (dl *Dialect) SupportsAlterType() bool { return false }

func (dl *Dialect) TypeName(col schema.Column) string { return MapDataTypeToDatabricks(col) }

func (dl *Dialect) QuoteIdentifier(name string) string { return quoteIdentifier(name) }

func (d *DatabricksDestination) ApplySchemaEvolution(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison) ([]string, error) {
	return destination.ApplyEvolution(ctx, d, &Dialect{d: d}, table, comparison)
}

func (d *DatabricksDestination) SupportsColumnTypeChanges() bool { return false }

// NormalizeSchemaEvolutionSourceColumn compares a source column by the Delta
// type it is stored as (e.g. JSON, UUID and TIME are stored as STRING), so an
// unchanged column read back from DESCRIBE TABLE is not seen as a type change.
func (d *DatabricksDestination) NormalizeSchemaEvolutionSourceColumn(source, _ schema.Column) schema.Column {
	stored := MapDatabricksTypeToSchema(MapDataTypeToDatabricks(source))
	source.DataType = stored.DataType
	source.Precision = stored.Precision
	source.Scale = stored.Scale
	source.MaxLength = stored.MaxLength
	source.ArrayType = stored.ArrayType
	return source
}
