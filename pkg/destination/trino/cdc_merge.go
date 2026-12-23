package trino

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
)

func (d *TrinoDestination) SupportsCDCMerge() bool            { return true }
func (d *TrinoDestination) SupportsCDCHardDelete() bool       { return true }
func (d *TrinoDestination) SupportsCDCUnchangedCols() bool    { return true }
func (d *TrinoDestination) SupportsCDCConditionalMerge() bool { return true }

func (d *TrinoDestination) mergeCDC(ctx context.Context, opts destination.MergeOptions) error {
	if d.db == nil {
		return errors.New("trino destination is not connected")
	}
	if len(opts.PrimaryKeys) == 0 {
		return errors.New("trino CDC merge requires primary keys")
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if opts.CDCExpectedIncarnation == "" {
		return d.mergeCDCLocked(ctx, opts, "", nil)
	}

	releaseLocks, verifyLocks, err := d.acquireCDCTargetLocks(ctx, opts.TargetTable)
	if err != nil {
		return err
	}
	defer func() { _ = releaseLocks() }()

	meta, marker, err := d.ensureCheckedCDCIncarnation(ctx, opts.TargetTable, opts.CDCExpectedIncarnation)
	if err != nil {
		return err
	}
	incarnationPred := trinoIncarnationExistsPredicate(meta.catalog, meta.schemaName, meta.tableName, marker)
	snapGuard, err := d.trinoSnapshotAbortGuard(ctx, meta)
	if err != nil {
		return err
	}
	if snapGuard != "" {
		incarnationPred += " AND " + snapGuard
	}
	if err := d.mergeCDCLocked(ctx, opts, incarnationPred, verifyLocks); err != nil {
		if strings.Contains(err.Error(), trinoCDCIncarnationGuardSentinel) {
			return fmt.Errorf("trino CDC target %q snapshot changed concurrently before merge: %w", opts.TargetTable, err)
		}
		return err
	}
	return d.checkGuardedCDCIncarnation(ctx, opts.TargetTable, opts.CDCExpectedIncarnation, marker)
}

func (d *TrinoDestination) mergeCDCLocked(
	ctx context.Context,
	opts destination.MergeOptions,
	incarnationPred string,
	verifyLocks func() error,
) error {
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if verifyLocks != nil {
		if err := verifyLocks(); err != nil {
			return err
		}
	}

	startMerge := time.Now()
	stagingFQN := qualifyTrinoTable(d.parseTableName(opts.StagingTable))
	nullKeys, err := d.stagedNullKeys(ctx, stagingFQN, opts.PrimaryKeys)
	if err != nil {
		return err
	}
	var unchangedCols map[string]bool
	if destination.HasCDCUnchangedColsColumn(opts.Columns) {
		if unchangedCols, err = d.stagedUnchangedColumns(ctx, stagingFQN); err != nil {
			return err
		}
	}
	mergeSQL := d.buildCDCMergeSQL(opts, nullKeys, unchangedCols, incarnationPred)
	config.Debug("[TRINO CDC MERGE] Executing: %s", mergeSQL)

	if _, err := d.db.ExecContext(ctx, mergeSQL); err != nil {
		config.LogFailedQuery(mergeSQL, err)
		return fmt.Errorf("failed to execute Trino CDC merge: %w", err)
	}
	if verifyLocks != nil {
		if err := verifyLocks(); err != nil {
			return err
		}
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}

	config.Debug("[TRINO CDC MERGE] Completed in %v", time.Since(startMerge))
	return nil
}

// stagedUnchangedColumns returns the lower-cased names of the columns that at least one staged change left
// out because their value did not change.
func (d *TrinoDestination) stagedUnchangedColumns(ctx context.Context, stagingFQN string) (map[string]bool, error) {
	query := fmt.Sprintf(
		"SELECT DISTINCT u.name FROM %s AS s CROSS JOIN UNNEST(%s) AS u(name) WHERE u.name IS NOT NULL",
		stagingFQN, unchangedColumnsArray("s"),
	)
	names := make(map[string]bool)
	err := func() error {
		rows, err := d.db.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return err
			}
			names[name] = true
		}
		return rows.Err()
	}()
	if err != nil {
		config.LogFailedQuery(query, err)
		return nil, fmt.Errorf("failed to read the unchanged columns of staged changes: %w", err)
	}
	return names, nil
}

// unchangedColumnsArray is NULL when the column does not hold a JSON array.
func unchangedColumnsArray(table string) string {
	return fmt.Sprintf(
		"TRY(CAST(json_parse(lower(COALESCE(NULLIF(%s.%s, ''), '[]'))) AS ARRAY(VARCHAR)))",
		table, quoteIdentifier(destination.CDCUnchangedColsColumn),
	)
}

// buildCDCMergeSQL applies the staged changes to the target. nullKeys and unchangedCols are the results of
// stagedNullKeys and stagedUnchangedColumns.
func (d *TrinoDestination) buildCDCMergeSQL(opts destination.MergeOptions, nullKeys []bool, unchangedCols map[string]bool, incarnationPred string) string {
	targetFQN := qualifyTrinoTable(d.parseTableName(opts.TargetTable))
	destColumns := destination.DestinationColumns(opts.Columns)

	pkMap := make(map[string]bool, len(opts.PrimaryKeys))
	onConditions := make([]string, len(opts.PrimaryKeys))
	for i, pk := range opts.PrimaryKeys {
		pkMap[strings.ToLower(pk)] = true
		onConditions[i] = mergeKeyCondition(quoteIdentifier(pk), nullKeys[i])
	}
	onCondition := strings.Join(onConditions, " AND ")

	hasActiveCol := uniqueTrinoAlias("__ingestr_has_active", opts.Columns)
	activeLSNCol := uniqueTrinoAlias("__ingestr_active_lsn", opts.Columns)
	materializedCols := make(map[string]string, len(unchangedCols))
	var updateSets, dataCols []string
	insertCols := make([]string, len(destColumns))
	insertVals := make([]string, len(destColumns))
	for i, col := range destColumns {
		q := quoteIdentifier(col)
		insertCols[i] = q
		insertVals[i] = "s." + q
		if pkMap[strings.ToLower(col)] {
			continue
		}
		if !destination.IsCDCColumn(col) {
			dataCols = append(dataCols, col)
			if unchangedCols[strings.ToLower(col)] {
				materialized := uniqueTrinoAlias(fmt.Sprintf("__ingestr_mat_%d", i), opts.Columns)
				materializedCols[col] = materialized
				updateSets = append(updateSets, fmt.Sprintf("%s = CASE WHEN s.%s THEN s.%s ELSE t.%s END", q, materialized, q, q))
				continue
			}
		}
		updateSets = append(updateSets, fmt.Sprintf("%s = s.%s", q, q))
	}

	lsnCol := quoteIdentifier(destination.CDCLSNColumn)
	deletedCol := quoteIdentifier(destination.CDCDeletedColumn)
	syncedAtCol := quoteIdentifier(destination.CDCSyncedAtColumn)
	whenMatched := "WHEN MATCHED AND "
	if pred := strings.TrimSpace(opts.IncrementalPredicate); pred != "" {
		whenMatched += "(" + pred + ") AND "
	}

	stagingFQN := qualifyTrinoTable(d.parseTableName(opts.StagingTable))
	var latestChanges string
	if opts.CDCHardDelete && len(materializedCols) == 0 {
		latestChanges = buildCDCLatestChangeSource(stagingFQN, opts.PrimaryKeys, opts.Columns, incarnationPred)
	} else {
		latestChanges = buildCDCMergeSource(
			stagingFQN, targetFQN, onCondition,
			opts.PrimaryKeys, opts.Columns, dataCols, materializedCols, hasActiveCol, activeLSNCol, incarnationPred,
		)
	}

	var sqlBuilder strings.Builder
	fmt.Fprintf(&sqlBuilder, "MERGE INTO %s AS t\nUSING %s AS s\nON %s\n", targetFQN, latestChanges, onCondition)

	if opts.CDCHardDelete {
		fmt.Fprintf(
			&sqlBuilder, "%ss.%s = true AND (t.%s IS NULL OR s.%s >= t.%s) THEN\n  DELETE\n",
			whenMatched, deletedCol, lsnCol, lsnCol, lsnCol,
		)
		fmt.Fprintf(
			&sqlBuilder, "%ss.%s = false AND (t.%s IS NULL OR s.%s > t.%s) THEN\n  UPDATE SET %s\n",
			whenMatched, deletedCol, lsnCol, lsnCol, lsnCol, strings.Join(updateSets, ", "),
		)
		fmt.Fprintf(
			&sqlBuilder, "WHEN NOT MATCHED AND s.%s = false THEN\n  INSERT (%s) VALUES (%s)",
			deletedCol, strings.Join(insertCols, ", "), strings.Join(insertVals, ", "),
		)
		return sqlBuilder.String()
	}

	newerLSN := fmt.Sprintf(
		`(t.%s IS NULL OR s.%s > t.%s OR (s.%s = t.%s AND s.%s = true AND COALESCE(t.%s, false) = false))`,
		lsnCol, lsnCol, lsnCol, lsnCol, lsnCol, deletedCol, deletedCol,
	)
	hasFreshRowData := fmt.Sprintf(
		`(s.%s = false OR (s.%s AND (t.%s IS NULL OR s.%s >= t.%s)))`,
		deletedCol, hasActiveCol, lsnCol, activeLSNCol, lsnCol,
	)
	fmt.Fprintf(&sqlBuilder, "%s%s AND %s THEN\n  UPDATE SET %s\n", whenMatched, newerLSN, hasFreshRowData, strings.Join(updateSets, ", "))
	fmt.Fprintf(
		&sqlBuilder, "%s%s AND s.%s = true THEN\n  UPDATE SET %s = true, %s = s.%s, %s = s.%s\n",
		whenMatched, newerLSN, deletedCol, deletedCol, lsnCol, lsnCol, syncedAtCol, syncedAtCol,
	)
	fmt.Fprintf(&sqlBuilder, "WHEN NOT MATCHED THEN\n  INSERT (%s) VALUES (%s)", strings.Join(insertCols, ", "), strings.Join(insertVals, ", "))
	return sqlBuilder.String()
}

// buildCDCLatestChangeSource returns the latest change of each key. It is enough when deleted rows are removed
// and every change has all its columns, and it is cheaper than the aggregation in buildCDCMergeSource.
func buildCDCLatestChangeSource(stagingFQN string, primaryKeys, allColumns []string, incarnationPred string) string {
	rnCol := uniqueTrinoAlias("__ingestr_cdc_rn", allColumns)
	columns := strings.Join(quoteColumns(allColumns), ", ")
	where := rnCol + " = 1"
	if incarnationPred != "" {
		where += " AND " + incarnationPred
	}
	return fmt.Sprintf(
		"(SELECT %s FROM (SELECT %s, ROW_NUMBER() OVER (PARTITION BY %s ORDER BY %s) AS %s FROM %s) AS _numbered WHERE %s)",
		columns, columns, strings.Join(quoteColumns(primaryKeys), ", "),
		destination.CDCLatestOverallOrderBy(quoteIdentifier), rnCol, stagingFQN, where,
	)
}

// buildCDCMergeSource returns one row per key, with the CDC columns of its latest change and the data of its
// latest change that is not a delete. The columns in materializedCols take the latest value that a change
// has for them, and a flag tells whether there is one.
//
// All of this is one aggregation: Trino limits the stages of a query, so they must not grow with the number
// of columns. The flags are computed here because Trino fails to compile a MERGE with a longer expression
// for each of several hundred columns.
func buildCDCMergeSource(
	stagingFQN, targetFQN, onCondition string,
	primaryKeys, allColumns, dataCols []string,
	materializedCols map[string]string,
	hasActiveCol, activeLSNCol, incarnationPred string,
) string {
	lsnCol := quoteIdentifier(destination.CDCLSNColumn)
	deletedCol := quoteIdentifier(destination.CDCDeletedColumn)
	syncedAtCol := quoteIdentifier(destination.CDCSyncedAtColumn)
	latest := uniqueTrinoAlias("__ingestr_la", allColumns)
	active := uniqueTrinoAlias("__ingestr_act", allColumns)
	unchangedArr := uniqueTrinoAlias("__ingestr_unchanged_arr", allColumns)
	pkList := strings.Join(quoteColumns(primaryKeys), ", ")
	// max_by ignores rows whose order is NULL.
	lsnOrder := fmt.Sprintf("COALESCE(%s, '')", lsnCol)

	selectCols := append(
		quoteColumns(primaryKeys),
		fmt.Sprintf("%s[1] AS %s", latest, lsnCol),
		fmt.Sprintf("%s[2] AS %s", latest, deletedCol),
		fmt.Sprintf("%s[3] AS %s", latest, syncedAtCol),
		fmt.Sprintf("%s[1] IS NOT NULL AS %s", active, hasActiveCol),
		fmt.Sprintf("%s[1] AS %s", active, activeLSNCol),
	)
	activeCols := []string{lsnCol}
	var columnAggregates []string
	for i, col := range dataCols {
		q := quoteIdentifier(col)
		materialized, ok := materializedCols[col]
		if !ok {
			activeCols = append(activeCols, q)
			selectCols = append(selectCols, fmt.Sprintf("%s[%d] AS %s", active, len(activeCols), q))
			continue
		}
		value := uniqueTrinoAlias(fmt.Sprintf("__ingestr_v_%d", i), allColumns)
		columnAggregates = append(columnAggregates, fmt.Sprintf(
			"max_by(ROW(%s), %s) FILTER (WHERE %s = false AND NOT COALESCE(contains(%s, %s), false)) AS %s",
			q, lsnOrder, deletedCol, unchangedArr, escapeString(strings.ToLower(col)), value,
		))
		selectCols = append(selectCols, fmt.Sprintf("%s[1] AS %s, %s IS NOT NULL AS %s", value, q, value, materialized))
	}

	changes := stagingFQN
	if len(materializedCols) > 0 {
		// A change older than the target must not provide the value of a column that a newer one left out.
		stagedCols := slices.Concat(primaryKeys, dataCols, []string{destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn})
		for i, col := range stagedCols {
			stagedCols[i] = "s." + quoteIdentifier(col)
		}
		changes = fmt.Sprintf(
			"(SELECT %s, %s AS %s FROM %s AS s LEFT JOIN %s AS t ON %s WHERE t.%s IS NULL OR s.%s >= t.%s) AS _changes",
			strings.Join(stagedCols, ", "), unchangedColumnsArray("s"), unchangedArr, stagingFQN, targetFQN, onCondition, lsnCol, lsnCol, lsnCol,
		)
	}
	aggregates := append([]string{
		fmt.Sprintf("max_by(ROW(%s, %s, %s), ROW(%s, COALESCE(%s, false))) AS %s", lsnCol, deletedCol, syncedAtCol, lsnOrder, deletedCol, latest),
		fmt.Sprintf("max_by(ROW(%s), %s) FILTER (WHERE %s = false) AS %s", strings.Join(activeCols, ", "), lsnOrder, deletedCol, active),
	}, columnAggregates...)

	where := ""
	if incarnationPred != "" {
		where = " WHERE " + incarnationPred
	}
	return fmt.Sprintf(
		"(SELECT %s FROM (SELECT %s, %s FROM %s GROUP BY %s) AS _latest%s)",
		strings.Join(selectCols, ", "), pkList, strings.Join(aggregates, ", "), changes, pkList, where,
	)
}

func uniqueTrinoAlias(base string, columns []string) string {
	for slices.ContainsFunc(columns, func(col string) bool { return strings.EqualFold(base, col) }) {
		base += "_"
	}
	return quoteIdentifier(base)
}
