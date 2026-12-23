package trino

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/trinodb/trino-go-client/trino"
)

// The swap keeps its tables next to the target. The backup has a fixed name, so the next run can find
// what an interrupted one left: a backup without a target is always the complete previous table. The new
// table's name is unique to the run, so that runs at the same time can't drop or publish each other's rows.
const (
	trinoSwapNewSuffix    = "__ingestr_new"
	trinoSwapBackupSuffix = "__ingestr_backup"

	// PostgreSQL allows 63 characters.
	trinoSwapNameMaxLen = 60

	// The creation time in milliseconds and a random part, both in base 36.
	trinoSwapNewIDLen     = 12
	trinoSwapNewTimeLen   = 8
	trinoSwapNewRetention = destination.ManagedStagingTTL
)

type trinoTable struct {
	catalog, schemaName, name string
}

func (t trinoTable) fqn() string {
	return qualifyTrinoTable(t.catalog, t.schemaName, t.name)
}

func (t trinoTable) sibling(suffix string, maxLen int) trinoTable {
	name := strings.ToLower(t.name) + suffix
	return trinoTable{t.catalog, t.schemaName, destination.ShortenIdentifier(name, name, maxLen)}
}

func (t trinoTable) swapBackup() trinoTable {
	return t.sibling(trinoSwapBackupSuffix, trinoSwapNameMaxLen)
}

func (t trinoTable) swapNewPrefix() string {
	return t.sibling(trinoSwapNewSuffix, trinoSwapNameMaxLen-trinoSwapNewIDLen-1).name + "_"
}

func (t trinoTable) swapNew(now time.Time) trinoTable {
	id := strconv.FormatInt(now.UnixMilli(), 36)
	for len(id) < trinoSwapNewIDLen {
		id += strconv.FormatInt(rand.Int64N(36), 36)
	}
	return trinoTable{t.catalog, t.schemaName, t.swapNewPrefix() + id}
}

func (t trinoTable) isOldSwapNew(name string, now time.Time) bool {
	id, ok := strings.CutPrefix(name, t.swapNewPrefix())
	if !ok || len(id) != trinoSwapNewIDLen {
		return false
	}
	createdAt, err := strconv.ParseInt(id[:trinoSwapNewTimeLen], 36, 64)
	return err == nil && now.Sub(time.UnixMilli(createdAt)) > trinoSwapNewRetention
}

// replaceTableByRename replaces target with staging on catalogs that can't do it in one statement.
// Staging first becomes a complete table in the target's schema, the target is renamed to a backup,
// the new table takes its name, and only then is the backup dropped. Readers can briefly see no table,
// but at every point the previous table or the new rows are complete under a known name.
func (d *TrinoDestination) replaceTableByRename(ctx context.Context, target, staging trinoTable) error {
	next, previous := target.swapNew(time.Now()), target.swapBackup()
	fail := func(err error) error {
		return fmt.Errorf("failed to replace table %s: %w", target.fqn(), err)
	}

	// Once the new rows or the target have moved, a cancelled load must still finish the swap or undo it.
	swapCtx, release := source.WithoutCancelWithConnectorLease(ctx)
	defer release()
	abandon := func(err error) error {
		if d.dropSwapTable(swapCtx, next) != nil {
			err = fmt.Errorf("%w; the new rows may still be in %s", err, next.fqn())
		}
		return fail(err)
	}

	copied, err := d.placeTable(ctx, staging, next)
	if err != nil {
		return fail(err)
	}
	if copied {
		_ = d.dropSwapTable(swapCtx, staging)
	}
	found, err := d.existingTables(swapCtx, target, previous)
	if err != nil {
		return fail(fmt.Errorf("%w; the new rows are kept in %s", err, next.fqn()))
	}
	if found[target] {
		if found[previous] {
			if err := d.dropSwapTable(ctx, previous); err != nil {
				return abandon(fmt.Errorf("could not drop %s, the backup left by an earlier run: %w", previous.fqn(), err))
			}
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return abandon(err)
		}
		if err := ctx.Err(); err != nil {
			return abandon(err)
		}
		if err := d.moveTargetToBackup(swapCtx, target, previous); err != nil {
			if stillThere, lookupErr := d.existingTables(swapCtx, target); lookupErr != nil || !stillThere[target] {
				return fail(fmt.Errorf("%w; the previous table is in %s or %s and the new rows are kept in %s", err, target.fqn(), previous.fqn(), next.fqn()))
			}
			return abandon(err)
		}
		found[previous] = true
	}

	copied, err = d.placeTable(swapCtx, next, target)
	if err != nil {
		if err := d.settleTarget(swapCtx, target, next, previous, err); err != nil {
			return fail(err)
		}
	}
	if copied {
		_ = d.dropSwapTable(swapCtx, next)
	}
	defer d.dropOldSwapTables(swapCtx, target)
	if !found[previous] {
		return nil
	}
	dropErr := d.dropSwapTable(swapCtx, previous)
	if dropErr == nil {
		return nil
	}

	// The connector refused, for example because a PostgreSQL view uses the previous table. Put that table
	// back under its name so its dependents keep working. The new rows stay too, in case the drop did damage.
	dropErr = fmt.Errorf("the previous table could not be dropped: %w", dropErr)
	if err := d.renameTable(swapCtx, target, next); err != nil {
		return fail(fmt.Errorf("%w; the new rows are in place and the previous table may still be in %s", dropErr, previous.fqn()))
	}
	if err := d.renameTable(swapCtx, previous, target); err != nil {
		if err := d.settleTarget(swapCtx, target, next, previous, dropErr); err != nil {
			return fail(err)
		}
		if err := d.dropSwapTable(swapCtx, previous); err != nil {
			return fail(fmt.Errorf("%w; the new rows are in place and the previous table may still be in %s", dropErr, previous.fqn()))
		}
		return nil
	}
	return fail(fmt.Errorf("%w; it was restored and the new rows are kept in %s", dropErr, next.fqn()))
}

func (d *TrinoDestination) moveTargetToBackup(ctx context.Context, target, previous trinoTable) error {
	copied, err := d.placeTable(ctx, target, previous)
	if err != nil || !copied {
		return err
	}
	// The copy stays if this fails, because Trino may still drop the target later. The next replace removes it.
	return d.dropSwapTable(ctx, target)
}

// dropOldSwapTables removes new tables that failed or killed runs left behind. It must only run once the
// target is complete, and it leaves recent ones alone because another run may be using them.
func (d *TrinoDestination) dropOldSwapTables(ctx context.Context, target trinoTable) {
	rows, err := d.db.QueryContext(ctx, fmt.Sprintf(
		"SELECT table_name FROM %s.information_schema.tables WHERE table_schema = %s AND starts_with(table_name, %s)",
		quoteIdentifier(target.catalog), escapeString(strings.ToLower(target.schemaName)), escapeString(target.swapNewPrefix()),
	))
	if err != nil {
		config.Debug("[TRINO] Could not look for old tables of %s: %v", target.fqn(), err)
		return
	}
	defer func() { _ = rows.Close() }()
	var old []trinoTable
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return
		}
		if target.isOldSwapNew(name, time.Now()) {
			old = append(old, trinoTable{target.catalog, target.schemaName, name})
		}
	}
	if err := rows.Err(); err != nil {
		config.Debug("[TRINO] Could not look for old tables of %s: %v", target.fqn(), err)
	}
	for _, table := range old {
		_ = d.dropSwapTable(ctx, table)
	}
}

// settleTarget runs when the target's name was left empty by a failed step. It returns nil if the new
// rows made it there after all, and otherwise restores the previous table. Whatever it can't put in
// place is kept and named in the error.
func (d *TrinoDestination) settleTarget(ctx context.Context, target, next, previous trinoTable, cause error) error {
	for _, from := range []trinoTable{next, previous} {
		found, err := d.existingTables(ctx, target, next, previous)
		if err != nil {
			return fmt.Errorf("%w; the result could not be checked: the new rows are in %s or %s and the previous table, if there was one, is in %s", cause, target.fqn(), next.fqn(), previous.fqn())
		}
		if found[target] {
			break
		}
		if !found[from] {
			continue
		}
		copied, err := d.placeTable(ctx, from, target)
		if err != nil {
			continue
		}
		if copied {
			_ = d.dropSwapTable(ctx, from)
		}
		if from == next {
			return nil
		}
		_ = d.dropSwapTable(ctx, next)
		return fmt.Errorf("%w; the previous table was restored", cause)
	}

	found, err := d.existingTables(ctx, target, next, previous)
	if err == nil && found[target] && !found[next] {
		return nil
	}
	if err != nil || found[next] {
		cause = fmt.Errorf("%w; the new rows are kept in %s", cause, next.fqn())
	}
	if err != nil || found[previous] {
		cause = fmt.Errorf("%w; the previous table is kept in %s", cause, previous.fqn())
	}
	return cause
}

// restoreInterruptedReplace puts the previous table back if a replace was killed while the target's
// name was empty. Without it, an incremental load would start over with an empty table. The caller has
// found no target.
func (d *TrinoDestination) restoreInterruptedReplace(ctx context.Context, target trinoTable) (bool, error) {
	previous := target.swapBackup()
	found, err := d.probeTable(ctx, previous)
	if err != nil {
		return false, fmt.Errorf("could not check whether an interrupted replace left a backup of %s in %s: %w", target.fqn(), previous.fqn(), err)
	}
	if !found {
		return false, nil
	}
	copied, err := d.placeTable(ctx, previous, target)
	if err != nil {
		if found, probeErr := d.probeTable(ctx, target); probeErr == nil && found {
			return true, nil
		}
		return false, fmt.Errorf("an interrupted replace left table %s in its backup %s, which could not be restored: %w", target.fqn(), previous.fqn(), err)
	}
	if copied {
		_ = d.dropSwapTable(ctx, previous)
	}
	output.Statusf("[TRINO] Restored %s from the backup left by an interrupted replace\n", target.fqn())
	return true, nil
}

// probeTable reads no rows from the table. Unlike information_schema, which hides tables or can itself be
// denied, this returns an error for a table that exists but that the user may not read.
func (d *TrinoDestination) probeTable(ctx context.Context, table trinoTable) (bool, error) {
	rows, err := d.db.QueryContext(ctx, "SELECT 1 FROM "+table.fqn()+" WHERE false")
	if err == nil {
		defer func() { _ = rows.Close() }()
		for rows.Next() {
		}
		err = rows.Err()
	}
	if isTrinoMissingObject(err) {
		return false, nil
	}
	return err == nil, err
}

// placeTable makes from's rows available as to. It renames where the connector can, and otherwise
// copies and reports copied, leaving from for the caller to drop.
func (d *TrinoDestination) placeTable(ctx context.Context, from, to trinoTable) (copied bool, err error) {
	if from.catalog == to.catalog {
		err := d.renameTable(ctx, from, to)
		if err == nil || !isTrinoOperationUnsupported(err) {
			return false, err
		}
		config.Debug("[TRINO] Copying %s to %s instead of renaming it: %v", from.fqn(), to.fqn(), err)
	}
	copySQL := buildCreateTableFromStagingSQL(to.fqn(), from.fqn(), "*", jsonTypeVarchar, "", "")
	if _, err := d.db.ExecContext(ctx, copySQL); err != nil {
		config.LogFailedQuery(copySQL, err)
		if !isTrinoAlreadyExists(err) {
			cleanupCtx, release := source.WithoutCancelWithConnectorLease(ctx)
			defer release()
			_ = d.dropSwapTable(cleanupCtx, to)
		}
		return false, fmt.Errorf("failed to copy %s to %s: %w", from.fqn(), to.fqn(), err)
	}
	return true, nil
}

// renameTable checks the outcome of a failed rename, since Trino can apply it and the response still get lost.
func (d *TrinoDestination) renameTable(ctx context.Context, from, to trinoTable) error {
	renameSQL := fmt.Sprintf("ALTER TABLE %s RENAME TO %s", from.fqn(), to.fqn())
	_, err := d.db.ExecContext(ctx, renameSQL)
	if err == nil {
		return nil
	}
	if !isTrinoOperationUnsupported(err) {
		config.LogFailedQuery(renameSQL, err)
		if found, lookupErr := d.existingTables(ctx, from, to); lookupErr == nil && !found[from] && found[to] {
			return nil
		}
	}
	return fmt.Errorf("failed to rename %s to %s: %w", from.fqn(), to.fqn(), err)
}

func (d *TrinoDestination) dropSwapTable(ctx context.Context, table trinoTable) error {
	dropSQL := "DROP TABLE IF EXISTS " + table.fqn()
	_, err := d.db.ExecContext(ctx, dropSQL)
	if err == nil {
		return nil
	}
	if found, lookupErr := d.existingTables(ctx, table); lookupErr == nil && !found[table] {
		return nil
	}
	config.LogFailedQuery(dropSQL, err)
	return err
}

// existingTables reports which of the tables exist. They must share a catalog and schema.
func (d *TrinoDestination) existingTables(ctx context.Context, tables ...trinoTable) (map[trinoTable]bool, error) {
	names := make([]string, len(tables))
	for i, table := range tables {
		names[i] = escapeString(strings.ToLower(table.name))
	}
	query := fmt.Sprintf(
		"SELECT table_name FROM %s.information_schema.tables WHERE table_schema = %s AND table_name IN (%s)",
		quoteIdentifier(tables[0].catalog),
		escapeString(strings.ToLower(tables[0].schemaName)),
		strings.Join(names, ", "),
	)
	found := make(map[trinoTable]bool, len(tables))
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		if isTrinoMissingObject(err) {
			return found, nil
		}
		return nil, fmt.Errorf("failed to look up tables in %s.%s: %w", tables[0].catalog, tables[0].schemaName, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to read table names in %s.%s: %w", tables[0].catalog, tables[0].schemaName, err)
		}
		for _, table := range tables {
			if strings.EqualFold(table.name, name) {
				found[table] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read table names in %s.%s: %w", tables[0].catalog, tables[0].schemaName, err)
	}
	return found, nil
}

// isTrinoOperationUnsupported reports that the connector rejected a statement it can never run, so
// nothing was applied.
func isTrinoOperationUnsupported(err error) bool {
	if err == nil {
		return false
	}
	var trinoErr *trino.ErrTrino
	if errors.As(err, &trinoErr) {
		return trinoErr.ErrorName == "NOT_SUPPORTED" || trinoErr.ErrorName == "AUTOCOMMIT_WRITE_CONFLICT"
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not support") ||
		strings.Contains(msg, "not_supported") ||
		strings.Contains(msg, "did not return a transaction id")
}
