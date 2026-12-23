package postgres_cdc

import (
	"fmt"

	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pgx/v5/pgtype"
)

// SetColumnOverrides implements source.ColumnOverrider.
func (s *PostgresCDCSource) SetColumnOverrides(columns, schemaNaming string) error {
	overrides, err := postgres.ParseColumnOverrides(columns, schemaNaming)
	if err != nil {
		return err
	}
	s.overrides = overrides
	return nil
}

// ChecksQueryDecimal implements source.ColumnOverrider. CDC has no custom queries.
func (s *PostgresCDCSource) ChecksQueryDecimal(string) bool { return false }

// checkNumericText validates decimal text for a checked column. The text itself
// is kept: the Arrow builder rounds it half away from zero.
func checkNumericText(text string, col schema.Column) error {
	if _, err := numericguard.Check(text, decimalPrecision(col), col.Scale); err != nil {
		return numericguard.ColumnError(col.Name, err)
	}
	return nil
}

// convertDeclaredNumeric converts a value of a declared numeric(p,s) column
// that --columns turned into text or a float. CDC types numeric[] without its
// declaration, so arrays never get here.
func convertDeclaredNumeric(text string, col schema.Column) (any, error) {
	switch col.DataType {
	case schema.TypeFloat32:
		value, err := postgres.DeclaredNumericFloat(text, col.Precision, col.Scale, 32)
		return float32(value), err
	case schema.TypeFloat64:
		return postgres.DeclaredNumericFloat(text, col.Precision, col.Scale, 64)
	}
	return postgres.DeclaredNumericText(text, col.Precision, col.Scale), nil
}

func arrayElementColumn(col schema.Column) schema.Column {
	return schema.Column{Name: col.Name, DataType: col.ArrayType, Precision: col.Precision, Scale: col.Scale, NumericCheck: col.NumericCheck}
}

func binaryNumericText(data []byte, typeMap *pgtype.Map) (string, error) {
	var n pgtype.Numeric
	if err := typeMap.Scan(oidNumeric, pgtype.BinaryFormatCode, data, &n); err != nil {
		return "", fmt.Errorf("binary numeric: %w", err)
	}
	return postgres.NumericText(n)
}

// recordNumericLoss warns about a converted value whose decimals will be rounded.
func recordNumericLoss(loss *numericguard.Loss, table string, col schema.Column, value any) {
	if loss == nil || !postgres.IsCheckedNumeric(col) {
		return
	}
	schemaName, tableName := parseTableName(table)
	table = schemaName + "." + tableName
	switch v := value.(type) {
	case string:
		if col.DataType != schema.TypeDecimal {
			return
		}
		if rounded, err := numericguard.Check(v, decimalPrecision(col), col.Scale); err == nil && rounded {
			loss.Add(table, col.Name, decimalPrecision(col), col.Scale, false, 1)
		}
	case []any:
		if col.ArrayType != schema.TypeDecimal {
			return
		}
		for _, element := range v {
			text, ok := element.(string)
			if !ok {
				continue
			}
			if rounded, err := numericguard.Check(text, decimalPrecision(col), col.Scale); err == nil && rounded {
				loss.Add(table, col.Name, decimalPrecision(col), col.Scale, true, 1)
				return
			}
		}
	}
}
