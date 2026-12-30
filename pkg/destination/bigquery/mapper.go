package bigquery

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/schema"
)

// bigQueryMaxPKColumns is BigQuery's hard limit on PRIMARY KEY column count.
const bigQueryMaxPKColumns = 16

// bigQueryMaxClusteringColumns is BigQuery's hard limit on clustering column count.
const bigQueryMaxClusteringColumns = 4

// clusterableFieldTypes lists the BigQuery types allowed as clustering columns;
// notably FLOAT, BYTES, TIME and JSON are not.
var clusterableFieldTypes = map[bigquery.FieldType]bool{
	bigquery.StringFieldType:     true,
	bigquery.IntegerFieldType:    true,
	bigquery.NumericFieldType:    true,
	bigquery.BigNumericFieldType: true,
	bigquery.DateFieldType:       true,
	bigquery.DateTimeFieldType:   true,
	bigquery.TimestampFieldType:  true,
	bigquery.BooleanFieldType:    true,
	bigquery.GeographyFieldType:  true,
	bigquery.RangeFieldType:      true,
}

// defaultClusteringFromPrimaryKeys picks up to 4 clusterable primary key columns
// so MERGE joins on the PK can prune clustered blocks instead of scanning the table.
func defaultClusteringFromPrimaryKeys(bqSchema bigquery.Schema, primaryKeys []string) []string {
	fieldsByName := make(map[string]*bigquery.FieldSchema, len(bqSchema))
	for _, f := range bqSchema {
		fieldsByName[strings.ToLower(f.Name)] = f
	}

	var fields []string
	for _, pk := range primaryKeys {
		f, ok := fieldsByName[strings.ToLower(pk)]
		if !ok || f.Repeated || !clusterableFieldTypes[f.Type] {
			continue
		}
		fields = append(fields, f.Name)
		if len(fields) == bigQueryMaxClusteringColumns {
			break
		}
	}
	return fields
}

// MapDataTypeToBigQuery maps internal DataType to BigQuery FieldType.
func MapDataTypeToBigQuery(col schema.Column) bigquery.FieldType {
	switch col.DataType {
	case schema.TypeBoolean:
		return bigquery.BooleanFieldType

	case schema.TypeInt8, schema.TypeInt16, schema.TypeInt32, schema.TypeInt64:
		return bigquery.IntegerFieldType

	case schema.TypeFloat32, schema.TypeFloat64:
		return bigquery.FloatFieldType

	case schema.TypeDecimal:
		// BigQuery has NUMERIC (38,9) and BIGNUMERIC (76,38)
		if col.Precision > 38 {
			return bigquery.BigNumericFieldType
		}
		return bigquery.NumericFieldType

	case schema.TypeString, schema.TypeUUID:
		return bigquery.StringFieldType

	case schema.TypeBinary:
		return bigquery.BytesFieldType

	case schema.TypeDate:
		return bigquery.DateFieldType

	case schema.TypeTime:
		return bigquery.TimeFieldType

	case schema.TypeTimestamp:
		return bigquery.TimestampFieldType

	case schema.TypeTimestampTZ:
		// TIMESTAMP in BigQuery (always UTC)
		return bigquery.TimestampFieldType

	case schema.TypeJSON:
		return bigquery.JSONFieldType

	case schema.TypeArray:
		// Array types handled separately - this is just the marker
		return bigquery.StringFieldType

	default:
		// Default to STRING for unknown types
		return bigquery.StringFieldType
	}
}

func BuildBigQuerySchema(tableSchema *schema.TableSchema) bigquery.Schema {
	fields := make([]*bigquery.FieldSchema, 0, len(tableSchema.Columns))

	for _, col := range tableSchema.Columns {
		field := &bigquery.FieldSchema{
			Name:     col.Name,
			Type:     MapDataTypeToBigQuery(col),
			Required: !col.Nullable,
		}

		applyBigQueryDecimalPrecisionScale(field, col)

		if (col.DataType == schema.TypeString || col.DataType == schema.TypeBinary) && col.MaxLength > 0 {
			field.MaxLength = int64(col.MaxLength)
		}

		if col.DataType == schema.TypeArray && col.ArrayType != schema.TypeUnknown {
			elemField := schema.Column{
				DataType:  col.ArrayType,
				Precision: col.Precision,
				Scale:     col.Scale,
			}
			field.Type = MapDataTypeToBigQuery(elemField)
			field.Repeated = true
		}

		fields = append(fields, field)
	}

	return fields
}

// bigQueryPartitioning converts a partition_by value into BigQuery time or integer-range partitioning.
// A bare column keeps the type unset, which BigQuery treats as DAY.
func bigQueryPartitioning(partitionBy string) (*bigquery.TimePartitioning, *bigquery.RangePartitioning, error) {
	spec, err := schema.ParseBigQueryPartitionBy(partitionBy)
	if err != nil {
		return nil, nil, err
	}
	if spec.Range != nil {
		return nil, &bigquery.RangePartitioning{
			Field: spec.Column,
			Range: &bigquery.RangePartitioningRange{Start: spec.Range.Start, End: spec.Range.End, Interval: spec.Range.Interval},
		}, nil
	}
	return &bigquery.TimePartitioning{Field: spec.Column, Type: bigquery.TimePartitioningType(spec.Granularity)}, nil, nil
}

// validatePartitionColumnType rejects a partition_by column that BigQuery cannot partition on.
func validatePartitionColumnType(table, partitionBy string, tableSchema *schema.TableSchema) error {
	if partitionBy == "" || tableSchema == nil {
		return nil
	}
	tp, rp, err := bigQueryPartitioning(partitionBy)
	if err != nil {
		return err
	}
	column, want := "", ""
	allowed := []bigquery.FieldType{bigquery.DateFieldType, bigquery.TimestampFieldType, bigquery.DateTimeFieldType}
	if rp != nil {
		column, want = rp.Field, "an integer"
		allowed = []bigquery.FieldType{bigquery.IntegerFieldType}
	} else {
		column, want = tp.Field, "a date or timestamp"
	}
	fieldType, ok := partitionFieldType(BuildBigQuerySchema(tableSchema), column)
	if !ok {
		return fmt.Errorf("cannot partition %s by %q: the load has no such column", table, column)
	}
	if !slices.Contains(allowed, fieldType) {
		return fmt.Errorf("cannot partition %s by %q: the column is %s, but partition_by needs %s column; load it as that type with --columns (enforce_schema: true in a Bruin asset), or remove partition_by", table, column, fieldType, want)
	}
	return nil
}

func BuildTableMetadata(tableSchema *schema.TableSchema, primaryKeys []string, location string, partitionBy string, clusterBy []string, expiresAfter time.Duration) *bigquery.TableMetadata {
	metadata := &bigquery.TableMetadata{
		Schema: BuildBigQuerySchema(tableSchema),
	}

	if location != "" {
		metadata.Location = location
	}

	if len(primaryKeys) > 0 {
		// BigQuery rejects PRIMARY KEY constraints with more than 16 columns.
		// The constraint is NOT ENFORCED (informational only), and MERGE SQL
		// keys on the in-memory PK list independently, so skipping it here is safe.
		if len(primaryKeys) > bigQueryMaxPKColumns {
			output.Warnf("[WARNING] BigQuery supports at most %d primary key columns; "+
				"creating table without PRIMARY KEY constraint (got %d cols)\n",
				bigQueryMaxPKColumns, len(primaryKeys))
		} else {
			metadata.TableConstraints = &bigquery.TableConstraints{
				PrimaryKey: &bigquery.PrimaryKey{
					Columns: primaryKeys,
				},
			}
		}
	}

	if partitionBy != "" {
		metadata.TimePartitioning, metadata.RangePartitioning, _ = bigQueryPartitioning(partitionBy)
	}

	if len(clusterBy) == 0 {
		clusterBy = defaultClusteringFromPrimaryKeys(metadata.Schema, primaryKeys)
	}
	if len(clusterBy) > 0 {
		metadata.Clustering = &bigquery.Clustering{
			Fields: clusterBy,
		}
	}

	if expiresAfter > 0 {
		metadata.ExpirationTime = time.Now().UTC().Add(expiresAfter)
	}

	return metadata
}

// ParseTableName splits a BigQuery table name into its project, dataset and
// table. It accepts dataset.table or project.dataset.table; project is "" when
// omitted.
func ParseTableName(tableName string) (project, dataset, table string, err error) {
	parts := splitTableName(tableName)

	switch len(parts) {
	case 2:
		return "", parts[0], parts[1], nil
	case 3:
		return parts[0], parts[1], parts[2], nil
	default:
		if len(parts) <= 1 {
			return "", "", "", fmt.Errorf("BigQuery table name must include dataset (format: [project.]dataset.table), got: %s", tableName)
		}
		return "", "", "", fmt.Errorf("invalid BigQuery table name format: %s (expected: [project.]dataset.table)", tableName)
	}
}

// splitTableName splits a table name by periods
func splitTableName(name string) []string {
	result := []string{}
	current := ""
	inBacktick := false

	for _, r := range name {
		if r == '`' {
			inBacktick = !inBacktick
			continue
		}
		if r == '.' && !inBacktick {
			if current != "" {
				result = append(result, current)
				current = ""
			}
			continue
		}
		current += string(r)
	}

	if current != "" {
		result = append(result, current)
	}

	return result
}

// makeNonPKColumnsNullable returns a copy of the schema where all non-primary-key
// columns are marked as nullable. CDC deletes only contain key column values, so
// staging rows and delete-only target tombstones have NULL non-key columns.
func makeNonPKColumnsNullable(s *schema.TableSchema, primaryKeys []string) *schema.TableSchema {
	keyColumns := make(map[string]struct{}, len(primaryKeys))
	for _, key := range primaryKeys {
		keyColumns[strings.ToLower(key)] = struct{}{}
	}
	cp := *s
	cp.Columns = make([]schema.Column, len(s.Columns))
	for i, col := range s.Columns {
		cp.Columns[i] = col
		if _, isKey := keyColumns[strings.ToLower(col.Name)]; !isKey {
			cp.Columns[i].Nullable = true
		}
	}
	return &cp
}
