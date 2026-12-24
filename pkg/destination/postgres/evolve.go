package postgres

import (
	"context"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
)

// NormalizeSchemaEvolutionSourceColumn leaves an existing numeric column without a
// precision as it is. It holds any decimal or integer, and a declared precision
// would round the rows already stored in it.
func (d *PostgresDestination) NormalizeSchemaEvolutionSourceColumn(source, dest schema.Column) schema.Column {
	if dest.DataType != schema.TypeDecimal || dest.Precision > 0 {
		return source
	}
	// Staging needs room for 38 integer digits. If the scale leaves less, let the
	// comparison fail, because larger values could be stored as NULL.
	if source.DataType == schema.TypeDecimal {
		if _, _, err := schemaevolution.MergeDecimalPrecisionChecked(source, schema.Column{Precision: 38}); err != nil {
			return source
		}
	}
	switch source.DataType {
	case schema.TypeDecimal, schema.TypeInt8, schema.TypeInt16, schema.TypeInt32, schema.TypeInt64:
		source.DataType, source.Precision, source.Scale = dest.DataType, 0, 0
	}
	return source
}

// ApplySchemaEvolution renders the abstract schema-change plan into this
// destination's DDL using the local dialect and applies each statement.
func (d *PostgresDestination) ApplySchemaEvolution(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison) ([]string, error) {
	warnings, err := destination.ApplyEvolution(ctx, d, &Dialect{}, table, comparison)
	if err == nil && comparison != nil && comparison.HasChanges {
		// CopyFrom obtains binary encoder OIDs from a cached SELECT description.
		// DDL can change those OIDs without changing the SELECT text.
		d.pool.Reset()
	}
	return warnings, err
}

// SupportsColumnTypeChanges reports whether this destination can change a column's type.
func (d *PostgresDestination) SupportsColumnTypeChanges() bool {
	return (&Dialect{}).SupportsAlterType()
}
