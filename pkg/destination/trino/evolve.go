package trino

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
)

func (d *TrinoDestination) NormalizeSchemaEvolutionSourceColumn(source, dest schema.Column) schema.Column {
	if d.targetIsHive.Load() {
		source = hiveSourceColumn(source, dest)
	}
	if d.jsonType.normalized() != jsonTypeVariant {
		if source.DataType == schema.TypeJSON && dest.DataType == schema.TypeString {
			source.DataType = schema.TypeString
			source.MaxLength = 0
			return source
		}
		if source.DataType == schema.TypeArray && source.ArrayType == schema.TypeJSON &&
			dest.DataType == schema.TypeArray && dest.ArrayType == schema.TypeString {
			source.ArrayType = schema.TypeString
			source.MaxLength = 0
			return source
		}
	}

	if source.DataType == schema.TypeInterval && dest.DataType == schema.TypeString {
		source.DataType = schema.TypeString
		source.MaxLength = 0
		return source
	}
	if source.DataType == schema.TypeArray && source.ArrayType == schema.TypeInterval &&
		dest.DataType == schema.TypeArray && dest.ArrayType == schema.TypeString {
		source.ArrayType = schema.TypeString
		source.MaxLength = 0
		return source
	}

	if source.DataType == schema.TypeDecimal && source.Precision <= 0 && dest.DataType == schema.TypeDecimal {
		source.Precision = 38
		source.Scale = 9
		return source
	}
	if source.DataType == schema.TypeArray && source.ArrayType == schema.TypeDecimal &&
		source.Precision <= 0 && dest.DataType == schema.TypeArray && dest.ArrayType == schema.TypeDecimal {
		source.Precision = 38
		source.Scale = 9
		return source
	}

	return source
}

// CheckSchemaEvolution fails before any row is read when the table can't take the changes.
func (d *TrinoDestination) CheckSchemaEvolution(ctx context.Context, load schemaevolution.SchemaEvolutionLoad) error {
	ctx, err := d.withHiveTypes(ctx, load.Table)
	if err != nil {
		return err
	}
	plan, err := d.planSchemaEvolution(ctx, load.Table, load.Comparison)
	if err != nil {
		return err
	}
	if load.Contract != schemaevolution.ContractDiscardRow {
		return nil
	}

	var effect string
	switch {
	case load.CDC:
		effect = "changes from the CDC source would be lost for good"
	case load.Strategy == config.StrategySCD2:
		effect = "scd2 would close the current versions of these rows as if they were deleted from the source, or miss their changes with an incremental key"
	case load.Strategy == config.StrategyDeleteInsert:
		effect = "delete+insert would delete these rows from the target without inserting them again"
	default:
		return nil
	}
	if len(plan.typeChanges) > 0 {
		change := plan.typeChanges[0]
		return fmt.Errorf(
			"cannot change column %q of Trino table %s from %s to %s with --schema-contract discard_row: it drops every row that has a value in this column, and %s; run the load once with --schema-contract evolve, which changes the type and keeps the rows, or use another contract mode",
			change.column.Name, plan.table.fqn(), change.from, change.to, effect,
		)
	}
	if load.Strategy != config.StrategySCD2 {
		return nil
	}
	contract := schemaevolution.SchemaContract{Mode: load.Contract}
	for _, violation := range schemaevolution.ApplyContract(contract, load.Comparison).Violations {
		if violation.ChangeType == schemaevolution.ChangeAddColumn {
			return fmt.Errorf(
				"cannot add column %q to Trino table %s with --schema-contract discard_row: it drops every row that has a value in this column, and %s; run the load once with --schema-contract evolve, which adds the column and keeps the rows, or use another contract mode",
				violation.ColumnName, plan.table.fqn(), effect,
			)
		}
	}
	return nil
}

// ApplySchemaEvolution widens columns before it adds any, because connectors refuse many type changes.
func (d *TrinoDestination) ApplySchemaEvolution(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison) ([]string, error) {
	return d.applySchemaEvolution(ctx, table, comparison, func() error { return nil })
}

// ApplySchemaEvolutionIfIncarnation changes the table only while it is the one the CDC run is bound to.
// Trino has no conditional DDL, so the table is checked right before every statement.
func (d *TrinoDestination) ApplySchemaEvolutionIfIncarnation(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison, expectedIncarnation string) ([]string, string, error) {
	if expectedIncarnation == "" {
		return nil, "", fmt.Errorf("cannot conditionally evolve Trino CDC target %q without an expected incarnation", table)
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return nil, "", err
	}
	ctx, err := d.maybeRecoverInterruptedAtomicBatches(ctx, table)
	if err != nil {
		return nil, "", err
	}
	releaseLocks, verifyLocks, err := d.acquireCDCTargetLocks(ctx, table)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = releaseLocks() }()

	check := func() error {
		if _, _, err := d.ensureCheckedCDCIncarnation(ctx, table, expectedIncarnation); err != nil {
			return err
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		return verifyLocks()
	}
	if err := check(); err != nil {
		return nil, "", err
	}
	warnings, err := d.applySchemaEvolution(ctx, table, comparison, check)
	if err != nil {
		return warnings, "", err
	}
	if err := check(); err != nil {
		return warnings, "", err
	}
	return warnings, expectedIncarnation, nil
}

// applySchemaEvolution calls check right before every statement that changes the table.
func (d *TrinoDestination) applySchemaEvolution(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison, check func() error) ([]string, error) {
	ctx, err := d.withHiveTypes(ctx, table)
	if err != nil {
		return nil, err
	}
	plan, err := d.planSchemaEvolution(ctx, table, comparison)
	if err != nil {
		return nil, err
	}
	for _, change := range plan.widen {
		if err := d.widenColumn(ctx, plan.table, change, check); err != nil {
			return nil, err
		}
	}
	return destination.ApplyEvolution(ctx, &checkedTrino{d, check}, &Dialect{jsonType: d.jsonType, hive: hiveTypesFrom(ctx)}, plan.table.fqn(), plan.rest)
}

type checkedTrino struct {
	*TrinoDestination
	check func() error
}

func (d *checkedTrino) Exec(ctx context.Context, sql string, args ...any) error {
	if err := d.check(); err != nil {
		return err
	}
	return d.TrinoDestination.Exec(ctx, sql, args...)
}

// SupportsColumnTypeChanges reports whether this destination can change a column's type.
func (d *TrinoDestination) SupportsColumnTypeChanges() bool {
	return (&Dialect{}).SupportsAlterType()
}

var errTrinoTypeNotWider = errors.New("ingestr only widens integers, reals, decimals and varchars on Trino, and only if every value stays exact")

type trinoTypeChange struct {
	column   schema.Column
	from, to string
}

func (c trinoTypeChange) failed(table trinoTable, err error) error {
	return fmt.Errorf(
		"cannot change column %q of Trino table %s from %s to %s: %w; if a retry does not help, recreate the table with a type that fits the new values, or reload it from the source with --full-refresh, which replaces all its rows",
		c.column.Name, table.fqn(), c.from, c.to, err,
	)
}

type trinoEvolutionPlan struct {
	table       trinoTable
	typeChanges []trinoTypeChange // all of them, also if another load has already made the change
	widen       []trinoTypeChange
	rest        *schemaevolution.SchemaComparison
}

func (d *TrinoDestination) planSchemaEvolution(ctx context.Context, table string, comparison *schemaevolution.SchemaComparison) (trinoEvolutionPlan, error) {
	catalog, schemaName, tableName, err := d.resolveTableName(table)
	if err != nil {
		return trinoEvolutionPlan{}, err
	}
	plan := trinoEvolutionPlan{table: trinoTable{catalog, schemaName, tableName}, rest: &schemaevolution.SchemaComparison{}}
	if comparison == nil {
		return plan, nil
	}

	dialect := &Dialect{jsonType: d.jsonType, hive: hiveTypesFrom(ctx)}
	var typeChanges []schemaevolution.SchemaChange
	for _, change := range comparison.Changes {
		if change.Type != schemaevolution.ChangeWidenType && change.Type != schemaevolution.ChangeOverrideType {
			plan.rest.Changes = append(plan.rest.Changes, change)
		} else if change.OldColumn == nil || dialect.TypeName(*change.OldColumn) != dialect.TypeName(change.NewColumn) {
			typeChanges = append(typeChanges, change)
		}
	}
	plan.rest.HasChanges = len(plan.rest.Changes) > 0
	if _, _, err := destination.RenderEvolution(dialect, plan.table.fqn(), plan.rest); err != nil {
		return trinoEvolutionPlan{}, err
	}
	if len(typeChanges) == 0 {
		return plan, nil
	}

	types, err := d.columnTypes(ctx, plan.table)
	if err != nil {
		return trinoEvolutionPlan{}, err
	}
	for _, typeChange := range typeChanges {
		change := trinoTypeChange{column: typeChange.NewColumn, to: strings.ToLower(dialect.TypeName(typeChange.NewColumn))}
		change.column.Name = typeChange.ColumnName
		change.from = types[strings.ToLower(typeChange.ColumnName)]
		plan.typeChanges = append(plan.typeChanges, change)

		switch relation := relateTrinoTypes(change.from, change.to); {
		case relation == trinoSwapTypeEqual || relation == trinoSwapTypeTargetSubsumesStage:
			continue
		case relation == trinoSwapTypeIncompatible:
			return trinoEvolutionPlan{}, change.failed(plan.table, errTrinoTypeNotWider)
		case strings.Contains(change.to, "decimal(") && change.column.Precision > trinoMaxDecimalPrecision:
			return trinoEvolutionPlan{}, change.failed(plan.table, fmt.Errorf("keeping every digit of the old and the new values takes more than Trino's maximum of %d", trinoMaxDecimalPrecision))
		}
		plan.widen = append(plan.widen, change)
	}
	return plan, nil
}

// widenColumn reads the type right before and after it changes it, because PostgreSQL also narrows columns:
// two loads that need different types could undo each other's change and round values. If another load's
// change to the table makes the statement fail, it is tried again.
func (d *TrinoDestination) widenColumn(ctx context.Context, table trinoTable, change trinoTypeChange, check func() error) error {
	ddl := (&Dialect{jsonType: d.jsonType, hive: hiveTypesFrom(ctx)}).AlterColumnTypeSQL(table.fqn(), change.column.Name, change.column)
	var before map[string]string
	var alterErr error
	for {
		types, err := d.columnTypes(ctx, table)
		if err != nil {
			return change.failed(table, errors.Join(alterErr, err))
		}
		change.from = types[strings.ToLower(change.column.Name)]
		relation := relateTrinoTypes(change.from, change.to)
		switch {
		case relation == trinoSwapTypeEqual || relation == trinoSwapTypeTargetSubsumesStage:
			return nil
		case relation == trinoSwapTypeIncompatible:
			return change.failed(table, errTrinoTypeNotWider)
		case maps.Equal(types, before):
			if alterErr == nil {
				alterErr = errors.New("the statement succeeded, but the column still has the old type")
			}
			config.LogFailedQuery(ddl, alterErr)
			return change.failed(table, alterErr)
		}

		if err := check(); err != nil {
			return err
		}
		config.Debug("[TRINO] Changing column type: %s", ddl)
		_, alterErr = d.db.ExecContext(ctx, ddl)
		before = types
	}
}

func (d *TrinoDestination) columnTypes(ctx context.Context, table trinoTable) (map[string]string, error) {
	specs, err := d.readTrinoSwapColumnSpecs(ctx, table.catalog, table.schemaName, table.name)
	if err != nil {
		return nil, err
	}
	types := make(map[string]string, len(specs))
	for _, spec := range specs {
		types[strings.ToLower(spec.name)] = spec.dataType
	}
	return types, nil
}

// relateTrinoTypes adds the changes from integers to decimals and doubles to classifyTrinoSwapType.
func relateTrinoTypes(target, wanted string) trinoSwapTypeRelation {
	switch {
	case trinoTypeHoldsInteger(wanted, target):
		return trinoSwapTypeStageWidensTarget
	case trinoTypeHoldsInteger(target, wanted):
		return trinoSwapTypeTargetSubsumesStage
	default:
		return classifyTrinoSwapType(target, wanted)
	}
}

// trinoTypeHoldsInteger reports whether a decimal or double type stores every value of an integer type exactly.
func trinoTypeHoldsInteger(dataType, integerType string) bool {
	digits, ok := map[string]int{"tinyint": 3, "smallint": 5, "integer": 10, "bigint": 19}[integerType]
	if !ok {
		return false
	}
	if dataType == "double" {
		return integerType != "bigint"
	}
	precision, scale, ok := parseTrinoDecimalSpec(splitTrinoTypeParams(dataType))
	return ok && precision-scale >= digits
}
