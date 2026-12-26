package trino

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
)

func (d *TrinoDestination) SCD2Table(ctx context.Context, opts destination.SCD2Options) error {
	start := time.Now()
	ctx, err := d.withHiveTypes(ctx, opts.TargetTable, opts.StagingTable)
	if err != nil {
		return err
	}
	if err := d.rejectRoundedKeys(ctx, qualifyTrinoTable(d.parseTableName(opts.StagingTable)), qualifyTrinoTable(d.parseTableName(opts.TargetTable)), opts.PrimaryKeys...); err != nil {
		return err
	}

	nullKeys, err := d.scd2NullKeys(ctx, opts)
	if err != nil {
		return err
	}
	repeatedSQL := d.buildSCD2RepeatedKeysSQL(opts, nullKeys)
	var repeatedKeys bool
	if err := d.db.QueryRowContext(ctx, repeatedSQL).Scan(&repeatedKeys); err != nil {
		config.LogFailedQuery(repeatedSQL, err)
		return fmt.Errorf("failed to look for repeated keys: %w", err)
	}

	mergeSQL := d.buildSCD2MergeSQL(opts, nullKeys, repeatedKeys)
	config.Debug("[TRINO SCD2] Executing: %s", mergeSQL)
	if _, err := d.db.ExecContext(ctx, mergeSQL); err != nil {
		config.LogFailedQuery(mergeSQL, err)
		return fmt.Errorf("failed to merge new versions: %w", err)
	}
	config.Debug("[TRINO SCD2] SCD2 merge completed in %v", time.Since(start))
	return nil
}

// scd2NullKeys reports, for each primary key, whether a row that the MERGE compares has a NULL or a NaN in it.
func (d *TrinoDestination) scd2NullKeys(ctx context.Context, opts destination.SCD2Options) ([]bool, error) {
	keys := scd2KeyNames(opts.PrimaryKeys)
	counts := make([]string, len(keys))
	hasNull := make([]bool, len(keys))
	dest := make([]any, len(keys))
	for i, key := range keys {
		counts[i] = fmt.Sprintf("count_if(NOT coalesce(%[1]s = %[1]s, false)) > 0", key)
		dest[i] = &hasNull[i]
	}
	rows := "SELECT " + scd2SelectKeys("s", opts.PrimaryKeys) + " FROM " + qualifyTrinoTable(d.parseTableName(opts.StagingTable)) + " AS s"
	if opts.IncrementalKey == "" {
		rows += " UNION ALL SELECT " + scd2SelectKeys("t", opts.PrimaryKeys) + " FROM " + qualifyTrinoTable(d.parseTableName(opts.TargetTable)) + ` AS t WHERE t."_scd_is_current" = true`
	}
	query := "SELECT " + strings.Join(counts, ", ") + " FROM (" + rows + ")"
	if err := d.db.QueryRowContext(ctx, query).Scan(dest...); err != nil {
		config.LogFailedQuery(query, err)
		return nil, fmt.Errorf("failed to check primary keys for NULLs: %w", err)
	}
	return hasNull, nil
}

// buildSCD2RepeatedKeysSQL checks whether a key has several staged rows or several current versions.
// It is a query of its own because it doubles the work of the MERGE there. The staged rows can't change until the
// MERGE runs, and only another load that adds several versions of a key at that moment could change the target.
func (d *TrinoDestination) buildSCD2RepeatedKeysSQL(opts destination.SCD2Options, nullKeys []bool) string {
	return "WITH " + d.scd2Rows(opts, nil, nil, nullKeys, true) + "\nSELECT EXISTS (SELECT 1 FROM repeated)"
}

// buildSCD2MergeSQL closes old versions and inserts new ones in one statement, so that no reader sees one
// without the other and a failure leaves the table as it was.
//
// The source of the MERGE has the rows to insert and one more row for every key that has a version to close.
// One join finds both and keeps only one side in memory. Keys with several staged rows or current versions
// need all their rows at once, so they take a second path, which is left out if there are none. If the staged
// rows of a key differ from each other (ambiguous), all its current versions are closed and all its staged
// rows are inserted, as in the other SQL destinations.
//
// The data columns travel as one ROW: it keeps the text short for wide tables, and none of the names used
// here can clash with a column.
func (d *TrinoDestination) buildSCD2MergeSQL(opts destination.SCD2Options, nullKeys []bool, repeatedKeys bool) string {
	primaryKeys := quoteColumns(opts.PrimaryKeys)
	dataCols, loadCols := scd2Columns(opts)
	keys := scd2KeyNames(opts.PrimaryKeys)
	keyList := strings.Join(keys, ", ")

	var pairKeys, insertVals []string
	for _, key := range keys {
		pairKeys = append(pairKeys, fmt.Sprintf("IF(p.staged, n.%[1]s, o.%[1]s) AS %[1]s", key))
		insertVals = append(insertVals, "s."+key)
	}
	insertCols := append(primaryKeys[:len(primaryKeys):len(primaryKeys)], slices.Concat(dataCols, loadCols)...)
	for i := range dataCols {
		insertVals = append(insertVals, fmt.Sprintf("s.data[%d]", i+1))
	}
	for i := range loadCols {
		insertVals = append(insertVals, fmt.Sprintf("s.load[%d]", i+1))
	}
	startedAt := "started_at"
	if opts.IncrementalKey == "" {
		startedAt = fmt.Sprintf("coalesce(started_at, TIMESTAMP '%s')", opts.Timestamp.UTC().Format("2006-01-02 15:04:05.000000 UTC"))
	}

	// row_number changes nothing here, because each key has at most one row of each kind. Without a step between
	// the FULL JOIN and the MERGE, Trino 478 gives some rows the same internal ID and then fails with "One MERGE
	// target table row matched more than one source row".
	changes := `
    SELECT ` + keyList + `, staged, data, load, started_at
    FROM (
      SELECT *, row_number() OVER (PARTITION BY ` + keyList + `, staged) AS rn
      FROM (
        SELECT ` + strings.Join(pairKeys, ", ") + `, p.staged, n.data, n.load, n.started_at
        FROM new_rows AS n
        FULL JOIN old_rows AS o ON ` + scd2KeyMatch("n", keys, "o", keys, nullKeys) + `
        CROSS JOIN (VALUES true, false) AS p(staged)
        WHERE n.data IS DISTINCT FROM o.data AND IF(p.staged, n.data, o.data) IS NOT NULL
      )
    )
    WHERE rn = 1`
	if repeatedKeys {
		isRepeated := scd2KeyMatch("c", keys, "r", keys, nullKeys)
		perKey := "OVER (PARTITION BY " + keyList + ")"
		changes = `
    SELECT c.*
    FROM (` + changes + `
    ) AS c
    LEFT JOIN repeated AS r ON ` + isRepeated + `
    WHERE r.found IS NULL
    UNION ALL
    SELECT ` + keyList + `, staged, IF(staged, data, IF(ambiguous, NULL, new_data)), load, new_started_at
    FROM (
      SELECT *,
        bool_or(staged AND differs) ` + perKey + ` AS ambiguous,
        bool_or(NOT staged AND NOT differs) ` + perKey + ` AS unchanged,
        bool_or(NOT staged AND differs) ` + perKey + ` AS outdated,
        row_number() OVER (PARTITION BY ` + keyList + `, staged) AS rn
      FROM (
        SELECT *, data IS DISTINCT FROM new_data AS differs
        FROM (
          SELECT *, arbitrary(IF(staged, data)) ` + perKey + ` AS new_data, max(started_at) ` + perKey + ` AS new_started_at
          FROM (
            SELECT c.*
            FROM (
              SELECT ` + keyList + `, true AS staged, data, load, started_at FROM new_rows
              UNION ALL
              SELECT ` + keyList + `, false, data, NULL, NULL FROM old_rows
            ) AS c
            JOIN repeated AS r ON ` + isRepeated + `
          )
        )
      )
    )
    WHERE IF(staged, ambiguous OR NOT unchanged, rn = 1 AND (ambiguous OR outdated))`
	}

	return `MERGE INTO ` + qualifyTrinoTable(d.parseTableName(opts.TargetTable)) + ` AS t
USING (
  WITH ` + d.scd2Rows(opts, dataCols, loadCols, nullKeys, repeatedKeys) + `, changes AS (` + changes + `
  )
  SELECT ` + keyList + `, staged, data, load, ` + startedAt + ` AS started_at FROM changes
) AS s
ON NOT s.staged AND t."_scd_is_current" = true AND ` + scd2KeyMatch("t", primaryKeys, "s", keys, nullKeys) + `
WHEN MATCHED AND ` + scd2Row("t", dataCols) + ` IS DISTINCT FROM s.data THEN
  UPDATE SET "_scd_valid_to" = s.started_at, "_scd_is_current" = false
WHEN NOT MATCHED AND s.staged THEN
  INSERT (` + strings.Join(insertCols, ", ") + `, "_scd_valid_from", "_scd_valid_to", "_scd_is_current")
  VALUES (` + strings.Join(insertVals, ", ") + `, s.started_at, NULL, true)`
}

// scd2Rows defines the staged rows, the current versions and, if asked, the keys that have several of either.
func (d *TrinoDestination) scd2Rows(opts destination.SCD2Options, dataCols, loadCols []string, nullKeys []bool, repeated bool) string {
	primaryKeys := quoteColumns(opts.PrimaryKeys)
	keys := scd2KeyNames(opts.PrimaryKeys)
	keyList := strings.Join(keys, ", ")
	currentVersions := qualifyTrinoTable(d.parseTableName(opts.TargetTable)) + " AS t"
	if opts.IncrementalKey != "" {
		currentVersions += " JOIN (SELECT DISTINCT " + keyList + " FROM new_rows) AS s ON " + scd2KeyMatch("t", primaryKeys, "s", keys, nullKeys)
	}
	rows := `new_rows AS (
    SELECT ` + scd2SelectKeys("s", opts.PrimaryKeys) + `, ` + scd2Row("s", dataCols) + ` AS data, ` + scd2Row("s", loadCols) + ` AS load, s."_scd_valid_from" AS started_at
    FROM ` + qualifyTrinoTable(d.parseTableName(opts.StagingTable)) + ` AS s
  ), old_rows AS (
    SELECT ` + scd2SelectKeys("t", opts.PrimaryKeys) + `, ` + scd2Row("t", dataCols) + ` AS data
    FROM ` + currentVersions + `
    WHERE t."_scd_is_current" = true
  )`
	if repeated {
		rows += `, repeated AS (
    SELECT ` + keyList + `, true AS found
    FROM (SELECT ` + keyList + `, true AS staged FROM new_rows UNION ALL SELECT ` + keyList + `, false FROM old_rows)
    GROUP BY ` + keyList + `
    HAVING count_if(staged) > 1 OR count_if(NOT staged) > 1
  )`
	}
	return rows
}

// scd2Columns returns the columns that make a new version when they change, and the ones that ingestr fills in
// for every load, which don't.
func scd2Columns(opts destination.SCD2Options) (dataCols, loadCols []string) {
	dataCols = filterSCD2Columns(opts.Columns, destination.SCD2NonDataColumns(opts.PrimaryKeys))
	loadCols = filterSCD2Columns(opts.Columns, slices.Concat(opts.PrimaryKeys, dataCols, destination.SCD2MetadataColumns()))
	return quoteColumns(dataCols), quoteColumns(loadCols)
}

func scd2KeyNames(primaryKeys []string) []string {
	names := make([]string, len(primaryKeys))
	for i := range primaryKeys {
		names[i] = fmt.Sprintf("k%d", i+1)
	}
	return names
}

func scd2SelectKeys(alias string, primaryKeys []string) string {
	selected := make([]string, len(primaryKeys))
	for i, key := range scd2KeyNames(primaryKeys) {
		selected[i] = alias + "." + quoteIdentifier(primaryKeys[i]) + " AS " + key
	}
	return strings.Join(selected, ", ")
}

func scd2Row(alias string, columns []string) string {
	if len(columns) == 0 {
		return "ROW(true)"
	}
	return "ROW(" + alias + "." + strings.Join(columns, ", "+alias+".") + ")"
}

// scd2KeyMatch compares keys, with NULL equal to NULL and NaN equal to NaN if the column has any. "=" is not
// true for either, so the arrays treat both as missing and the second part tells them apart. It consists of
// equalities because Trino needs them for a hash join and a FULL JOIN. IS NOT DISTINCT FROM would lose rows:
// Trino 483 skips the NULLs of one side if the other side has only NULLs.
func scd2KeyMatch(left string, leftKeys []string, right string, rightKeys []string, nullKeys []bool) string {
	conditions := make([]string, len(leftKeys))
	for i := range leftKeys {
		format := "%[1]s = %[2]s"
		if nullKeys[i] {
			format = "IF(%[1]s = %[1]s, ARRAY[%[1]s], ARRAY[]) = IF(%[2]s = %[2]s, ARRAY[%[2]s], ARRAY[]) AND (%[1]s IS NULL) = (%[2]s IS NULL)"
		}
		conditions[i] = fmt.Sprintf(format, left+"."+leftKeys[i], right+"."+rightKeys[i])
	}
	return strings.Join(conditions, " AND ")
}
