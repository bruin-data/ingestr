package trino

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/trinodb/trino-go-client/trino"
)

// singleCommitMergeConnectors apply a MERGE in one commit and don't enforce keys. The connectors for
// databases insert before they delete, so a row that replaces one with the same primary key fails.
var singleCommitMergeConnectors = []string{"iceberg", "delta_lake", "hive", "lakehouse"}

// CheckDeleteInsert fails before the load changes anything if the target can't take a delete+insert.
// A target that doesn't exist yet is judged by a table created the same way under the staging name.
func (d *TrinoDestination) CheckDeleteInsert(ctx context.Context, opts destination.DeleteInsertCheckOptions) (err error) {
	if d.db == nil {
		return errors.New("trino destination is not connected")
	}
	existing, err := d.GetTableSchema(ctx, opts.TargetTable)
	if err != nil {
		return err
	}
	probe, key := opts.TargetTable, opts.IncrementalKey
	if existing != nil && len(existing.Columns) > 0 && !slices.ContainsFunc(existing.Columns, func(col schema.Column) bool { return strings.EqualFold(col.Name, key) }) {
		key = existing.Columns[0].Name // the load is about to add the key
	}
	if existing == nil {
		probe = opts.StagingTable
		defer func() {
			// Also if creating it failed: Trino may have created it without us getting the answer.
			if err != nil {
				dropCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				_ = d.DropTable(dropCtx, probe)
			}
		}()
		if err := d.PrepareTable(ctx, destination.PrepareOptions{Table: probe, Schema: opts.Schema, DropFirst: true}); err != nil {
			return fmt.Errorf("failed to prepare staging table: %w", err)
		}
	}

	check := d.checkDeleteInsertTable
	if opts.Scope != nil {
		check = d.checkIntervalMerge // Hive's transactional DELETE only drops whole partitions
	}
	if err := check(ctx, probe, key); err != nil {
		return fmt.Errorf("cannot run delete+insert on Trino table %s, nothing was changed: %w", opts.TargetTable, err)
	}
	return nil
}

func (d *TrinoDestination) checkDeleteInsertTable(ctx context.Context, table, key string) error {
	mergeErr := d.checkIntervalMerge(ctx, table, key)
	if mergeErr == nil || !isTrinoOperationUnsupported(mergeErr) {
		return mergeErr
	}
	unsupported := fmt.Errorf("the table must support MERGE in one commit (Iceberg, Delta Lake, transactional Hive tables) or be a Hive table partitioned by the incremental key: %w", mergeErr)
	// Only Hive can delete and insert in one transaction.
	catalog, _, _ := d.parseTableName(table)
	if hive, err := d.hiveCatalogTypes(ctx, strings.ToLower(catalog)); err != nil {
		return err
	} else if hive == nil {
		return unsupported
	}

	tx, err := d.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer rollbackTrinoTransaction(ctx, tx)
	// The bounds aren't known yet. Like an interval, this selects whole partitions only if the key is a
	// partition column.
	err = tx.Exec(ctx, fmt.Sprintf("EXPLAIN DELETE FROM %s WHERE %s IS NOT NULL", qualifyTrinoTable(d.parseTableName(table)), quoteIdentifier(key)))
	if isTrinoOperationUnsupported(err) {
		return unsupported
	}
	return err
}

// checkIntervalMerge returns an error that isTrinoOperationUnsupported recognizes if the table can't
// swap an interval with one MERGE.
func (d *TrinoDestination) checkIntervalMerge(ctx context.Context, table, incrementalKey string) error {
	catalog, schemaName, tableName := d.parseTableName(table)
	if name := d.connectorName(ctx, catalog); name == "" {
		if err := d.checkPropertiesTable(ctx, table); err != nil {
			return err
		}
	} else if !slices.Contains(singleCommitMergeConnectors, name) {
		return fmt.Errorf("the %s connector does not support replacing rows in one commit", name)
	}
	key := quoteIdentifier(incrementalKey)
	query := fmt.Sprintf(
		"EXPLAIN MERGE INTO %s AS t USING (SELECT 1) AS s ON t.%s IS NOT NULL WHEN MATCHED THEN DELETE WHEN NOT MATCHED THEN INSERT (%s) VALUES (NULL)",
		qualifyTrinoTable(catalog, schemaName, tableName), key, key,
	)
	if _, err := d.db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("failed to plan a MERGE: %w", err)
	}
	return nil
}

// checkPropertiesTable recognizes singleCommitMergeConnectors if the user isn't allowed to see the
// connector's name: they have a $properties table for every table, and the connectors for databases don't.
func (d *TrinoDestination) checkPropertiesTable(ctx context.Context, table string) error {
	catalog, schemaName, tableName := d.parseTableName(table)
	_, err := d.db.ExecContext(ctx, "EXPLAIN SELECT 1 FROM "+qualifyTrinoTable(catalog, schemaName, tableName+"$properties"))
	var trinoErr *trino.ErrTrino
	if errors.As(err, &trinoErr) && (trinoErr.ErrorName == "TABLE_NOT_FOUND" || trinoErr.ErrorName == "PERMISSION_DENIED") {
		return fmt.Errorf("the connector does not support replacing rows in one commit, or this user can't read its name in system.metadata.catalogs: %v", err)
	}
	return err
}

func (d *TrinoDestination) DeleteInsertTable(ctx context.Context, opts destination.DeleteInsertOptions) error {
	if d.db == nil {
		return errors.New("trino destination is not connected")
	}
	ctx, err := d.withHiveTypes(ctx, opts.TargetTable, opts.StagingTable)
	if err != nil {
		return err
	}
	stagingFQN, targetFQN := qualifyTrinoTable(d.parseTableName(opts.StagingTable)), qualifyTrinoTable(d.parseTableName(opts.TargetTable))
	if err := d.rejectRoundedKeys(ctx, stagingFQN, targetFQN, append([]string{opts.IncrementalKey}, opts.PrimaryKeys...)...); err != nil {
		return err
	}
	lower, upper, err := d.intervalBounds(ctx, opts)
	if err != nil {
		return err
	}
	err = d.checkIntervalMerge(ctx, opts.TargetTable, opts.IncrementalKey)
	if err == nil {
		scope, err := d.scopeCondition(ctx, opts)
		if err != nil {
			return err
		}
		return d.deleteInsertByMerge(ctx, opts, lower, upper, scope)
	}
	if opts.Scope != nil || !isTrinoOperationUnsupported(err) {
		return err
	}
	return d.deleteInsertInTransaction(ctx, opts, lower, upper)
}

func (d *TrinoDestination) deleteInsertByMerge(ctx context.Context, opts destination.DeleteInsertOptions, lower, upper, scope string) error {
	start := time.Now()
	mergeSQL := buildIntervalMergeSQL(qualifyTrinoTable(d.parseTableName(opts.TargetTable)), d.stagedRowsSQL(opts), opts, lower, upper, scope)
	config.Debug("[TRINO DELETE+INSERT] Executing MERGE: %s", mergeSQL)
	if _, err := d.db.ExecContext(ctx, mergeSQL); err != nil {
		config.LogFailedQuery(mergeSQL, err)
		return fmt.Errorf("failed to replace the interval with MERGE: %w", err)
	}
	config.Debug("[TRINO DELETE+INSERT] MERGE completed in %v", time.Since(start))
	return nil
}

// buildIntervalMergeSQL deletes the target's rows in the interval and inserts the staged rows. The
// source is the staged rows plus one marker row. Only the marker matches target rows, so no target row
// matches twice and every staged row is inserted. Comparing the marker to an expression over the target,
// not to a constant, gives the join an equality to hash on; otherwise Trino compares every pair of rows.
func buildIntervalMergeSQL(targetFQN, stagedRows string, opts destination.DeleteInsertOptions, lower, upper, scope string) string {
	marker := uniqueTrinoAlias("__ingestr_deletes", opts.Columns)
	key := "t." + quoteIdentifier(opts.IncrementalKey)
	columns := quoteColumns(opts.Columns)
	values := make([]string, len(columns))
	for i, column := range columns {
		values[i] = "s." + column
	}
	return fmt.Sprintf(
		`MERGE INTO %s AS t
USING (
  SELECT 0 AS %s, %s FROM (%s) AS _staged
  UNION ALL
  SELECT 1%s
) AS s
ON %s AND IF(%s IS NULL, 0, 1) = s.%s
WHEN MATCHED THEN DELETE
WHEN NOT MATCHED AND s.%s = 0 THEN INSERT (%s) VALUES (%s)`,
		targetFQN,
		marker, strings.Join(columns, ", "), stagedRows,
		strings.Repeat(", NULL", len(columns)),
		destination.MergeJoinCondition(fmt.Sprintf("%s >= %s AND %s <= %s", key, lower, key, upper), scope), key, marker,
		marker, strings.Join(columns, ", "), strings.Join(values, ", "),
	)
}

// scopeCondition returns opts.Scope as a condition on the target t. It lists the
// staged values, because Trino does not plan subqueries in a MERGE condition.
func (d *TrinoDestination) scopeCondition(ctx context.Context, opts destination.DeleteInsertOptions) (string, error) {
	if opts.Scope == nil {
		return "", nil
	}
	scope, err := d.stagedValuesCondition(ctx, opts.StagingTable, opts.Scope.Columns)
	if err != nil || len(opts.Scope.FallbackColumns) == 0 {
		return scope, err
	}
	fallback, err := d.stagedValuesCondition(ctx, opts.StagingTable, opts.Scope.FallbackColumns)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("(%s) OR (t.%s IS NULL AND (%s))", scope, quoteIdentifier(opts.Scope.Columns[0]), fallback), nil
}

func (d *TrinoDestination) stagedValuesCondition(ctx context.Context, stagingTable string, columns []string) (string, error) {
	selected, notNull := make([]string, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		selected[i] = fmt.Sprintf("CAST(%s AS VARCHAR)", quoteIdentifier(column))
		notNull[i] = quoteIdentifier(column) + " IS NOT NULL"
	}
	query := fmt.Sprintf("SELECT DISTINCT %s FROM %s WHERE %s", strings.Join(selected, ", "),
		qualifyTrinoTable(d.parseTableName(stagingTable)), strings.Join(notNull, " AND "))
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		config.LogFailedQuery(query, err)
		return "", fmt.Errorf("failed to read the delete scope from the staged rows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var matches []string
	for rows.Next() {
		values, dest := make([]string, len(columns)), make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return "", fmt.Errorf("failed to read the delete scope from the staged rows: %w", err)
		}
		equal := make([]string, len(columns))
		for i, column := range columns {
			equal[i] = fmt.Sprintf("t.%s = '%s'", quoteIdentifier(column), strings.ReplaceAll(values[i], "'", "''"))
		}
		matches = append(matches, "("+strings.Join(equal, " AND ")+")")
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("failed to read the delete scope from the staged rows: %w", err)
	}
	if len(matches) == 0 {
		return "FALSE", nil
	}
	return strings.Join(matches, " OR "), nil
}

func (d *TrinoDestination) stagedRowsSQL(opts destination.DeleteInsertOptions) string {
	return destination.DedupStagingSelect(
		strings.Join(quoteColumns(opts.Columns), ", "),
		strings.Join(quoteColumns(opts.PrimaryKeys), ", "),
		qualifyTrinoTable(d.parseTableName(opts.StagingTable)),
		quoteIdentifier(opts.IncrementalKey),
	)
}

func (d *TrinoDestination) deleteInsertInTransaction(ctx context.Context, opts destination.DeleteInsertOptions, lower, upper string) error {
	targetFQN := qualifyTrinoTable(d.parseTableName(opts.TargetTable))
	key := quoteIdentifier(opts.IncrementalKey)

	tx, err := d.BeginTransaction(ctx)
	if err != nil {
		return err
	}
	defer rollbackTrinoTransaction(ctx, tx)

	deleteSQL := destination.IntervalDeleteSQL(targetFQN, "t", key, lower, upper, "")
	config.Debug("[TRINO DELETE+INSERT] Executing DELETE: %s", deleteSQL)
	if err := tx.Exec(ctx, deleteSQL); err != nil {
		return fmt.Errorf("failed to delete records: %w", err)
	}

	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) %s", targetFQN, strings.Join(quoteColumns(opts.Columns), ", "), d.stagedRowsSQL(opts))
	config.Debug("[TRINO DELETE+INSERT] Executing INSERT: %s", insertSQL)
	if err := tx.Exec(ctx, insertSQL); err != nil {
		return fmt.Errorf("failed to insert records: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

func rollbackTrinoTransaction(ctx context.Context, tx destination.Transaction) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_ = tx.Rollback(rollbackCtx)
}

// intervalBounds returns the interval as literals of the target column's type. Comparing a column
// without a time zone to a time with one would depend on the session's zone, which the server can force.
func (d *TrinoDestination) intervalBounds(ctx context.Context, opts destination.DeleteInsertOptions) (lower, upper string, err error) {
	catalog, schemaName, tableName := d.parseTableName(opts.TargetTable)
	specs, err := d.readTrinoSwapColumnSpecs(ctx, catalog, schemaName, tableName)
	if err != nil {
		return "", "", err
	}
	i := slices.IndexFunc(specs, func(spec trinoSwapColumnSpec) bool { return strings.EqualFold(spec.name, opts.IncrementalKey) })
	if i < 0 {
		return "", "", fmt.Errorf("incremental key %q is not a column of Trino table %s", opts.IncrementalKey, opts.TargetTable)
	}
	keyType := specs[i].dataType

	start, end := opts.IntervalStart, opts.IntervalEnd
	if mapTrinoTypeToColumn(keyType).DataType == schema.TypeDecimal {
		if start, end, err = d.exactDecimalBounds(ctx, opts); err != nil {
			return "", "", err
		}
	}
	if lower, err = intervalBoundLiteral(start, keyType); err != nil {
		return "", "", fmt.Errorf("invalid interval start for incremental key %q: %w", opts.IncrementalKey, err)
	}
	if upper, err = intervalBoundLiteral(end, keyType); err != nil {
		return "", "", fmt.Errorf("invalid interval end for incremental key %q: %w", opts.IncrementalKey, err)
	}
	return lower, upper, nil
}

type trinoDecimal string

// exactDecimalBounds replaces bounds that the strategy derived from staged decimals, because it keeps
// them as floats, which can round the largest value down and leave its old rows in the target.
func (d *TrinoDestination) exactDecimalBounds(ctx context.Context, opts destination.DeleteInsertOptions) (start, end any, err error) {
	start, end = opts.IntervalStart, opts.IntervalEnd
	_, floatStart := start.(float64)
	_, floatEnd := end.(float64)
	if !floatStart && !floatEnd {
		return start, end, nil
	}
	key := quoteIdentifier(opts.IncrementalKey)
	query := fmt.Sprintf("SELECT CAST(min(%s) AS VARCHAR), CAST(max(%s) AS VARCHAR) FROM %s", key, key, qualifyTrinoTable(d.parseTableName(opts.StagingTable)))
	var lowest, highest string
	if err := d.db.QueryRowContext(ctx, query).Scan(&lowest, &highest); err != nil {
		config.LogFailedQuery(query, err)
		return nil, nil, fmt.Errorf("failed to read the interval from the staged rows: %w", err)
	}
	if floatStart {
		start = trinoDecimal(lowest)
	}
	if floatEnd {
		end = trinoDecimal(highest)
	}
	return start, end, nil
}

func intervalBoundLiteral(bound any, trinoType string) (string, error) {
	keyType := mapTrinoTypeToColumn(trinoType).DataType
	mismatch := fmt.Errorf("%v (%T) can't be compared with a column of type %s", bound, bound, trinoType)

	switch v := bound.(type) {
	case *time.Time:
		if v == nil {
			return "", mismatch
		}
		return intervalBoundLiteral(*v, trinoType)
	case time.Time:
		switch keyType {
		case schema.TypeDate:
			return v.Format("DATE '2006-01-02'"), nil
		case schema.TypeTimestamp:
			return v.UTC().Format("TIMESTAMP '2006-01-02 15:04:05.999999999'"), nil
		case schema.TypeTimestampTZ:
			return v.UTC().Format("TIMESTAMP '2006-01-02 15:04:05.999999999 UTC'"), nil
		}
	case int:
		return intervalBoundLiteral(int64(v), trinoType)
	case int64:
		switch keyType {
		case schema.TypeInt8, schema.TypeInt16, schema.TypeInt32, schema.TypeInt64, schema.TypeDecimal, schema.TypeFloat32, schema.TypeFloat64:
			return fmt.Sprintf("BIGINT '%d'", v), nil
		}
	case float64:
		if keyType == schema.TypeFloat32 || keyType == schema.TypeFloat64 {
			return fmt.Sprintf("DOUBLE '%s'", strings.ReplaceAll(strconv.FormatFloat(v, 'g', -1, 64), "Inf", "Infinity")), nil
		}
	case trinoDecimal:
		return fmt.Sprintf("DECIMAL '%s'", v), nil
	case string:
		switch keyType {
		case schema.TypeDate, schema.TypeTimestamp, schema.TypeTimestampTZ:
			// The strategy passes the bounds of a date key as text.
			day, err := time.Parse(time.DateOnly, v)
			if err != nil {
				return "", mismatch
			}
			return intervalBoundLiteral(day, trinoType)
		case schema.TypeUUID:
			return "UUID " + escapeString(v), nil
		case schema.TypeString:
			return escapeString(v), nil
		}
	}
	return "", mismatch
}
