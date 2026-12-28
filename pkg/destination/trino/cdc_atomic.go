package trino

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	trinoCDCInternalTablePrefix       = "__ingestr_cdc_"
	trinoCDCBatchJournalTable         = "__ingestr_cdc_batch_journal"
	defaultTrinoAtomicJournalTTL      = trinoCDCLeaseTTL
	defaultTrinoAtomicJournalRenewIv  = 8 * time.Second
	minTrinoAtomicOrphanMaxAge        = 5 * time.Minute
	trinoAtomicJournalConflictRetries = 20
	trinoAtomicJournalTrimKeep        = 15 * time.Minute
	trinoAtomicJournalTrimTimeout     = time.Minute
	trinoAtomicJournalPlaceholderStep = -1
	trinoAtomicSnapshotAncestryLimit  = 64
	trinoAtomicCommittedOwner         = "committed"
	trinoAtomicPublishTagPrefix       = "ingestr_cdc_publish:"
	trinoAtomicPublishSettleTimeout   = 6 * time.Minute
	trinoAtomicPublishSettlePoll      = 500 * time.Millisecond
)

type atomicRecoveryCtxKey struct{}

type trinoAtomicTargetPlan struct {
	index               int
	canonicalKey        string
	table               string
	catalog             string
	schemaName          string
	tableName           string
	fqn                 string
	expectedIncarnation string
	targetMarker        string
	incarnationPred     string
	cols                []trinoSwapMergeCol
	colNames            []string
	hasRefs             bool
	hasPreSnapshot      bool
	preSnapshotID       int64
	backupName          string
	backupFQN           string
	backupMarker        string
	backupPred          string
	backupCreated       bool
	shadowName          string
	shadowFQN           string
	shadowMarker        string
	shadowPred          string
	shadowCreated       bool
}

type trinoAtomicJournalEntry struct {
	batchID             string
	stepOrd             int64
	ownerToken          string
	targetTable         string
	targetCatalog       string
	targetSchema        string
	targetName          string
	expectedIncarnation string
	targetMarker        string
	hasRefs             bool
	hasPreSnapshot      bool
	preSnapshotID       int64
	backupName          string
	backupMarker        string
	shadowName          string
}

type trinoAtomicJournalHeartbeat struct {
	d          *TrinoDestination
	journalFQN string
	batchID    string
	ownerToken string
	ttl        time.Duration
	renewIv    time.Duration
	renewed    atomic.Pointer[leaseInstant]
	ctx        context.Context
	cancel     context.CancelFunc
	stoppedCh  chan struct{}
}

func (d *TrinoDestination) maybeRecoverInterruptedAtomicBatches(ctx context.Context, tableHints ...string) (context.Context, error) {
	if !d.atomicRecoveryEnabled || d.db == nil {
		return ctx, nil
	}
	if ctx.Value(atomicRecoveryCtxKey{}) != nil {
		return ctx, nil
	}
	if err := ctx.Err(); err != nil {
		return ctx, err
	}

	catalogs := d.collectAtomicRecoveryCatalogs(tableHints...)
	if len(catalogs) == 0 {
		return ctx, nil
	}
	hintKeys := make(map[string]struct{}, len(tableHints))
	for _, hint := range tableHints {
		if strings.TrimSpace(hint) == "" {
			continue
		}
		if cat, sch, tbl, err := d.resolveTableName(hint); err == nil {
			hintKeys[destination.CDCTargetKey(strings.ToLower(cat), strings.ToLower(sch), strings.ToLower(tbl))] = struct{}{}
		}
	}

	subCtx := context.WithValue(ctx, atomicRecoveryCtxKey{}, true)
	for _, cat := range catalogs {
		if err := d.recoverInterruptedAtomicBatchesForCatalog(subCtx, cat, hintKeys); err != nil {
			// This opportunistic pass also runs for plain (non-CDC) loads, whose credentials may not
			// cover the CDC management tables; CDC writes settle their own targets under the target lock.
			if isTrinoAccessDenied(err) {
				config.Debug("[TRINO] Skipping CDC atomic recovery in catalog %s: %v", cat, err)
				continue
			}
			return ctx, err
		}
	}
	return subCtx, nil
}

func (d *TrinoDestination) collectAtomicRecoveryCatalogs(tableHints ...string) []string {
	var catalogs []string
	addCatalog := func(cat string) {
		cat = strings.TrimSpace(cat)
		if cat == "" {
			return
		}
		if slices.ContainsFunc(catalogs, func(existing string) bool {
			return strings.EqualFold(existing, cat)
		}) {
			return
		}
		catalogs = append(catalogs, cat)
	}

	addCatalog(d.catalog)
	for _, hint := range tableHints {
		if strings.TrimSpace(hint) == "" {
			continue
		}
		cat, _, _ := d.parseTableName(hint)
		addCatalog(cat)
	}
	return catalogs
}

func (d *TrinoDestination) MergeCDCTablesAtomically(ctx context.Context, merges []destination.CDCAtomicTableMerge) (retErr error) {
	if len(merges) == 0 {
		return nil
	}
	if d.db == nil {
		return errors.New("trino destination is not connected")
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}

	targetHints := make([]string, len(merges))
	for i, merge := range merges {
		targetHints[i] = merge.Options.TargetTable
	}
	var err error
	if ctx, err = d.maybeRecoverInterruptedAtomicBatches(ctx, targetHints...); err != nil {
		return err
	}

	for _, merge := range merges {
		if len(merge.Options.PrimaryKeys) == 0 {
			return fmt.Errorf("trino atomic CDC merge for %q requires primary keys", merge.Options.TargetTable)
		}
	}

	if len(merges) == 1 && !merges[0].Truncate {
		return d.MergeTable(ctx, merges[0].Options)
	}

	plans := make([]*trinoAtomicTargetPlan, 0, len(merges))
	planByKey := make(map[string]*trinoAtomicTargetPlan, len(merges))
	lockTables := make([]string, 0, len(merges))
	var batchCatalog string

	for _, merge := range merges {
		catalog, schemaName, tableName, resolveErr := d.resolveTableName(merge.Options.TargetTable)
		if resolveErr != nil {
			return resolveErr
		}
		if batchCatalog == "" {
			batchCatalog = catalog
		} else if !strings.EqualFold(catalog, batchCatalog) {
			return fmt.Errorf(
				"trino atomic CDC merge requires all target tables in the same catalog (%s vs %s)",
				batchCatalog,
				catalog,
			)
		}
		key := destination.CDCTargetKey(strings.ToLower(catalog), strings.ToLower(schemaName), strings.ToLower(tableName))
		if existing, exists := planByKey[key]; exists {
			if merge.Options.CDCExpectedIncarnation != "" {
				if existing.expectedIncarnation != "" && existing.expectedIncarnation != merge.Options.CDCExpectedIncarnation {
					return fmt.Errorf("trino atomic CDC merge has conflicting expected incarnations for %q", merge.Options.TargetTable)
				}
				existing.expectedIncarnation = merge.Options.CDCExpectedIncarnation
			}
			continue
		}
		plan := &trinoAtomicTargetPlan{
			index:               len(plans),
			canonicalKey:        key,
			table:               merge.Options.TargetTable,
			catalog:             catalog,
			schemaName:          schemaName,
			tableName:           tableName,
			fqn:                 qualifyTrinoTable(catalog, schemaName, tableName),
			expectedIncarnation: merge.Options.CDCExpectedIncarnation,
		}
		plans = append(plans, plan)
		planByKey[key] = plan
		lockTables = append(lockTables, merge.Options.TargetTable)
	}

	batchID, err := generateTrinoAtomicHex(8)
	if err != nil {
		return err
	}
	journalFQN := qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, trinoCDCBatchJournalTable)
	// Deferred first, so that it runs after the locks are released.
	defer func() {
		if retErr == nil {
			d.trimAtomicBatchJournal(ctx, batchCatalog, journalFQN, batchID)
		}
	}()

	releaseLocks, verifyLocks, err := d.acquireCDCTargetLocks(ctx, lockTables...)
	if err != nil {
		return err
	}
	defer func() { _ = releaseLocks() }()

	if err := d.ensureSchemaExists(ctx, batchCatalog, trinoCDCLeaseSchema); err != nil {
		return fmt.Errorf("ensure Trino CDC staging schema: %w", err)
	}

	ownerToken, err := generateTrinoAtomicHex(12)
	if err != nil {
		return err
	}
	createdAtMS := time.Now().UnixMilli()

	journalTTL := d.effectiveAtomicJournalTTL()
	journalRenewIv := d.effectiveAtomicJournalRenewIv(journalTTL)
	if err := d.ensureAtomicBatchJournalTable(ctx, journalFQN); err != nil {
		return err
	}
	// The placeholder row (step_ord -1) keeps this batch's bak_/shd_ tables referenced while they are
	// built, so the orphan sweep of a concurrent process cannot drop them during a long clone phase.
	placeholder := []*trinoAtomicTargetPlan{{index: trinoAtomicJournalPlaceholderStep}}
	journalSent := leaseNow()
	if err := d.insertAtomicBatchJournalRows(ctx, journalFQN, batchID, ownerToken, journalTTL.Milliseconds(), placeholder); err != nil {
		return err
	}
	journalWritten := true
	journaledSteps := make(map[int]bool, len(plans))
	hb := d.startAtomicJournalHeartbeat(journalFQN, batchID, ownerToken, journalTTL, journalRenewIv, journalSent)

	retainBackups := false
	defer func() {
		hb.stop()
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, p := range plans {
			if !retainBackups && p.shadowCreated {
				_, _ = d.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+p.shadowFQN)
			}
			if !retainBackups && p.backupCreated {
				_, _ = d.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+p.backupFQN)
			}
		}
		if journalWritten && !retainBackups {
			_ = d.deleteAtomicBatchJournalRows(cleanupCtx, journalFQN, batchID, ownerToken)
		}
	}()

	for _, plan := range plans {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		if err := verifyLocks(); err != nil {
			return err
		}

		if plan.expectedIncarnation != "" {
			meta, marker, incErr := d.ensureCheckedCDCIncarnation(ctx, plan.table, plan.expectedIncarnation)
			if incErr != nil {
				return incErr
			}
			plan.catalog = meta.catalog
			plan.schemaName = meta.schemaName
			plan.tableName = meta.tableName
			plan.fqn = meta.fqn
			plan.targetMarker = marker
			plan.incarnationPred = trinoIncarnationExistsPredicate(meta.catalog, meta.schemaName, meta.tableName, marker)
		} else {
			meta, exists, metaErr := d.trinoTargetMetadata(ctx, plan.table)
			if metaErr != nil {
				return metaErr
			}
			if !exists {
				return fmt.Errorf("trino atomic CDC target table %q does not exist", plan.table)
			}
			plan.catalog = meta.catalog
			plan.schemaName = meta.schemaName
			plan.tableName = meta.tableName
			plan.fqn = meta.fqn
			if marker := trinoIncarnationMarker(meta.tableComment); marker != "" {
				plan.targetMarker = marker
				plan.incarnationPred = trinoIncarnationExistsPredicate(meta.catalog, meta.schemaName, meta.tableName, marker)
			}
		}

		targetSpecs, colsErr := d.readTrinoSwapColumnSpecs(ctx, plan.catalog, plan.schemaName, plan.tableName)
		if colsErr != nil {
			return colsErr
		}
		if len(targetSpecs) == 0 {
			if plan.expectedIncarnation != "" {
				return fmt.Errorf("trino CDC target %q physical incarnation changed", plan.table)
			}
			return fmt.Errorf("trino atomic CDC target table %q does not exist", plan.table)
		}
		plan.cols = make([]trinoSwapMergeCol, len(targetSpecs))
		plan.colNames = make([]string, len(targetSpecs))
		for i, spec := range targetSpecs {
			plan.cols[i] = trinoSwapMergeCol{name: spec.name}
			plan.colNames[i] = spec.name
		}
		selectList := strings.Join(quoteColumns(plan.colNames), ", ")

		hasRefs, hasSnap, snapID, snapErr := d.readTrinoMainSnapshotRef(ctx, plan.catalog, plan.schemaName, plan.tableName)
		if snapErr != nil {
			return snapErr
		}
		plan.hasRefs = hasRefs
		plan.hasPreSnapshot = hasSnap
		plan.preSnapshotID = snapID

		backupMarker, markerErr := generateTrinoIncarnationMarker()
		if markerErr != nil {
			return markerErr
		}
		shadowMarker, markerErr := generateTrinoIncarnationMarker()
		if markerErr != nil {
			return markerErr
		}
		plan.backupName = formatTrinoAtomicStagingTableName("bak", createdAtMS, batchID, plan.index)
		plan.backupFQN = qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, plan.backupName)
		plan.backupMarker = backupMarker
		plan.backupPred = trinoIncarnationExistsPredicate(batchCatalog, trinoCDCLeaseSchema, plan.backupName, backupMarker)

		plan.shadowName = formatTrinoAtomicStagingTableName("shd", createdAtMS, batchID, plan.index)
		plan.shadowFQN = qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, plan.shadowName)
		plan.shadowMarker = shadowMarker
		plan.shadowPred = trinoIncarnationExistsPredicate(batchCatalog, trinoCDCLeaseSchema, plan.shadowName, shadowMarker)

		cloneGuards := make([]string, 0, 2)
		if plan.incarnationPred != "" {
			cloneGuards = append(cloneGuards, plan.incarnationPred)
		}
		if refPred := trinoSnapshotRefPredicate(plan.catalog, plan.schemaName, plan.tableName, plan.hasRefs, plan.hasPreSnapshot, plan.preSnapshotID); refPred != "" {
			cloneGuards = append(cloneGuards, refPred)
		}
		createBackupSQL := buildCreateTableFromStagingSQL(
			plan.backupFQN,
			plan.fqn,
			selectList,
			d.jsonType,
			trinoIncarnationCommentPrefix+plan.backupMarker,
			strings.Join(cloneGuards, " AND "),
		)
		plan.backupCreated = true
		if _, execErr := d.db.ExecContext(ctx, createBackupSQL); execErr != nil {
			config.LogFailedQuery(createBackupSQL, execErr)
			if plan.expectedIncarnation != "" {
				if incErr := d.checkCDCIncarnation(ctx, plan.table, plan.expectedIncarnation); incErr != nil {
					return incErr
				}
			}
			if strings.Contains(execErr.Error(), trinoCDCIncarnationGuardSentinel) {
				return fmt.Errorf("trino CDC target %q snapshot or physical incarnation changed: %w", plan.table, execErr)
			}
			return fmt.Errorf("create Trino CDC pre-image backup for %s: %w", plan.table, execErr)
		}

		createShadowSQL := buildCreateTableFromStagingSQL(
			plan.shadowFQN,
			plan.backupFQN,
			selectList,
			d.jsonType,
			trinoIncarnationCommentPrefix+plan.shadowMarker,
			plan.backupPred,
		)
		plan.shadowCreated = true
		if _, execErr := d.db.ExecContext(ctx, createShadowSQL); execErr != nil {
			config.LogFailedQuery(createShadowSQL, execErr)
			return fmt.Errorf("create Trino CDC shadow table for %s: %w", plan.table, execErr)
		}

		if err := d.verifyAtomicPlanUnchanged(ctx, plan); err != nil {
			return err
		}
	}

	for _, merge := range merges {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		if err := verifyLocks(); err != nil {
			return err
		}
		catalog, schemaName, tableName, _ := d.resolveTableName(merge.Options.TargetTable)
		key := destination.CDCTargetKey(strings.ToLower(catalog), strings.ToLower(schemaName), strings.ToLower(tableName))
		plan := planByKey[key]

		if merge.Truncate {
			if err := d.truncateCDCTableIfIncarnationLocked(ctx, plan.table, plan.shadowFQN, plan.shadowPred, verifyLocks); err != nil {
				return err
			}
		}

		shadowOpts := merge.Options
		shadowOpts.TargetTable = plan.shadowFQN
		shadowOpts.CDCExpectedIncarnation = ""
		if destination.HasCDCDeletedColumn(shadowOpts.Columns) {
			if err := d.mergeCDCLocked(ctx, shadowOpts, plan.shadowPred, verifyLocks); err != nil {
				return err
			}
		} else {
			if err := d.mergeTableLocked(ctx, shadowOpts, plan.shadowPred, verifyLocks); err != nil {
				return err
			}
		}
	}

	var batchErr error
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		batchErr = err
	} else if err := verifyLocks(); err != nil {
		batchErr = err
	} else if err := hb.verifyHealthy(); err != nil {
		batchErr = err
	}
	if batchErr == nil {
		for _, plan := range plans {
			if err := d.verifyAtomicPlanUnchanged(ctx, plan); err != nil {
				batchErr = err
				break
			}
		}
	}

	mutatedPlans := make([]*trinoAtomicTargetPlan, 0, len(plans))
	inFlightSteps := make(map[int]bool, len(plans))
	var unmutatedJournalSteps []int
	if batchErr == nil {
		for i, plan := range plans {
			if err := source.ConnectorLeaseLoss(ctx); err != nil {
				batchErr = err
				break
			}
			if err := verifyLocks(); err != nil {
				batchErr = err
				break
			}
			if err := hb.verifyHealthy(); err != nil {
				batchErr = err
				break
			}
			if d.beforeAtomicPublishStep != nil {
				if err := d.beforeAtomicPublishStep(i, plan.table); err != nil {
					batchErr = err
					break
				}
			}

			if err := d.insertAtomicBatchJournalRows(ctx, journalFQN, batchID, ownerToken, journalTTL.Milliseconds(), []*trinoAtomicTargetPlan{plan}); err != nil {
				batchErr = err
				break
			}
			journaledSteps[plan.index] = true
			// Writing the journal can take a while, so ownership is checked again right before the publish.
			if err := errors.Join(source.ConnectorLeaseLoss(ctx), verifyLocks(), hb.verifyHealthy()); err != nil {
				unmutatedJournalSteps = append(unmutatedJournalSteps, plan.index)
				batchErr = err
				break
			}

			publishGuards := make([]string, 0, 4)
			if plan.incarnationPred != "" {
				publishGuards = append(publishGuards, plan.incarnationPred)
			}
			publishGuards = append(publishGuards, plan.shadowPred, trinoAtomicBatchOwnedPredicate(journalFQN, batchID, ownerToken))
			if refPred := trinoSnapshotRefPredicate(plan.catalog, plan.schemaName, plan.tableName, plan.hasRefs, plan.hasPreSnapshot, plan.preSnapshotID); refPred != "" {
				publishGuards = append(publishGuards, refPred)
			}
			publishSQL := trinoAtomicPublishTag(batchID, plan.index) + buildConditionalSwapMergeSQL(
				plan.fqn,
				plan.shadowFQN,
				plan.cols,
				plan.colNames,
				strings.Join(publishGuards, " AND "),
			)
			if _, execErr := d.db.ExecContext(ctx, publishSQL); execErr != nil {
				config.LogFailedQuery(publishSQL, execErr)
				if !isDefinitelyUnappliedTrinoPublishError(execErr) {
					mutatedPlans = append(mutatedPlans, plan)
					inFlightSteps[plan.index] = true
				} else {
					unmutatedJournalSteps = append(unmutatedJournalSteps, plan.index)
				}
				if plan.expectedIncarnation != "" {
					if incErr := d.checkCDCIncarnation(ctx, plan.table, plan.expectedIncarnation); incErr != nil {
						batchErr = incErr
						break
					}
				}
				if strings.Contains(execErr.Error(), trinoCDCIncarnationGuardSentinel) {
					batchErr = fmt.Errorf("trino CDC target %q snapshot or physical incarnation changed: %w", plan.table, execErr)
					break
				}
				batchErr = fmt.Errorf("publish Trino atomic CDC target %s: %w", plan.table, execErr)
				break
			}
			mutatedPlans = append(mutatedPlans, plan)

			if plan.expectedIncarnation != "" {
				if err := d.checkGuardedCDCIncarnation(ctx, plan.table, plan.expectedIncarnation, plan.targetMarker); err != nil {
					batchErr = err
					break
				}
			}
			if err := verifyLocks(); err != nil {
				batchErr = err
				break
			}
			if err := source.ConnectorLeaseLoss(ctx); err != nil {
				batchErr = err
				break
			}
		}
	}

	hb.stop()

	if batchErr == nil {
		commitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		committed, commitErr := d.commitAtomicBatchJournal(commitCtx, journalFQN, batchID, ownerToken)
		if commitErr != nil {
			// The commit is idempotent, and re-running it also serializes against a first attempt
			// that may still be running server-side.
			cancel()
			commitCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			committed, commitErr = d.commitAtomicBatchJournal(commitCtx, journalFQN, batchID, ownerToken)
		}
		switch {
		case commitErr != nil:
			retainBackups = true
			cancel()
			return fmt.Errorf("trino CDC atomic batch %s commit outcome is unknown: %w", batchID, commitErr)
		case committed == 0:
			retainBackups = true
			cancel()
			return fmt.Errorf("trino CDC atomic batch %s was taken over by crash recovery before it committed", batchID)
		}
		journalWritten = false
		_ = d.deleteAtomicBatchJournalRows(commitCtx, journalFQN, batchID, trinoAtomicCommittedOwner)
		cancel()
	}

	if batchErr != nil {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()

		if lockErr := verifyLocks(); lockErr != nil && len(mutatedPlans) > 0 {
			// Another writer may already own the targets; restoring now could overwrite its commits.
			// Leave an expired journal so the next lock holder recovers the batch before writing.
			retainBackups = true
			d.persistAtomicRollbackJournal(cleanupCtx, journalFQN, batchID, ownerToken, mutatedPlans, journaledSteps, unmutatedJournalSteps)
			return errors.Join(batchErr, fmt.Errorf("trino CDC atomic rollback deferred to crash recovery: %w", lockErr))
		}

		var rbErrs []error
		for i := len(mutatedPlans) - 1; i >= 0; i-- {
			p := mutatedPlans[i]
			entry := trinoAtomicJournalEntry{
				batchID:             batchID,
				stepOrd:             int64(p.index),
				ownerToken:          ownerToken,
				targetTable:         p.table,
				targetCatalog:       p.catalog,
				targetSchema:        p.schemaName,
				targetName:          p.tableName,
				expectedIncarnation: p.expectedIncarnation,
				targetMarker:        p.targetMarker,
				hasRefs:             p.hasRefs,
				hasPreSnapshot:      p.hasPreSnapshot,
				preSnapshotID:       p.preSnapshotID,
				backupName:          p.backupName,
				backupMarker:        p.backupMarker,
				shadowName:          p.shadowName,
			}
			if rbErr := d.restoreAtomicTargetEntry(cleanupCtx, batchCatalog, entry, inFlightSteps[p.index]); rbErr != nil {
				rbErrs = append(rbErrs, rbErr)
			}
		}
		rollbackErr := errors.Join(rbErrs...)
		if rollbackErr == nil {
			if delErr := d.deleteAtomicBatchJournalRows(cleanupCtx, journalFQN, batchID, ownerToken); delErr != nil {
				retainBackups = true
				_ = d.expireAtomicBatchJournalRows(cleanupCtx, journalFQN, batchID, ownerToken)
				return errors.Join(batchErr, delErr)
			}
			journalWritten = false
			return batchErr
		}

		retainBackups = true
		d.persistAtomicRollbackJournal(cleanupCtx, journalFQN, batchID, ownerToken, mutatedPlans, journaledSteps, unmutatedJournalSteps)
		return errors.Join(batchErr, rollbackErr)
	}

	return nil
}

// persistAtomicRollbackJournal leaves an expired journal describing exactly the targets that may hold
// this batch's writes, so crash recovery (not this process) finishes the rollback.
func (d *TrinoDestination) persistAtomicRollbackJournal(
	ctx context.Context,
	journalFQN, batchID, ownerToken string,
	mutatedPlans []*trinoAtomicTargetPlan,
	journaledSteps map[int]bool,
	unmutatedSteps []int,
) {
	for _, stepOrd := range unmutatedSteps {
		_ = d.deleteAtomicBatchJournalStepRow(ctx, journalFQN, batchID, ownerToken, stepOrd)
	}
	var missing []*trinoAtomicTargetPlan
	for _, p := range mutatedPlans {
		if !journaledSteps[p.index] {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		_ = d.insertAtomicBatchJournalRows(ctx, journalFQN, batchID, ownerToken, 0, missing)
	}
	_ = d.expireAtomicBatchJournalRows(ctx, journalFQN, batchID, ownerToken)
}

// commitAtomicBatchJournal is the batch's commit point: a compare-and-set of the journal's owner token
// to the committed marker. Zero rewritten rows means crash recovery claimed the batch first.
func (d *TrinoDestination) commitAtomicBatchJournal(ctx context.Context, journalFQN, batchID, ownerToken string) (int64, error) {
	updateSQL := fmt.Sprintf(
		`UPDATE %s SET "owner_token" = %s, "expires_at_ms" = BIGINT '0' WHERE "batch_id" = %s AND "owner_token" IN (%s, %s)`,
		journalFQN,
		escapeString(trinoAtomicCommittedOwner),
		escapeString(batchID),
		escapeString(ownerToken),
		escapeString(trinoAtomicCommittedOwner),
	)
	return d.execTrinoJournalUpdateCounted(ctx, updateSQL, batchID)
}

// claimExpiredAtomicBatchJournal hands an expired, uncommitted batch to the recovering process by
// rewriting its owner token. Zero rewritten rows means the batch was renewed, committed, or claimed
// meanwhile; once claimed, the original owner's commit compare-and-set can no longer succeed.
func (d *TrinoDestination) claimExpiredAtomicBatchJournal(ctx context.Context, journalFQN, batchID, recoveryToken string) (int64, error) {
	updateSQL := fmt.Sprintf(
		`UPDATE %s SET "owner_token" = %s, "expires_at_ms" = CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT) + BIGINT '%d'
		WHERE "batch_id" = %[4]s AND "owner_token" <> %[5]s
		AND (SELECT MAX("expires_at_ms") FROM %[1]s WHERE "batch_id" = %[4]s AND "owner_token" <> %[5]s) <= CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT)`,
		journalFQN,
		escapeString(recoveryToken),
		d.effectiveAtomicJournalTTL().Milliseconds(),
		escapeString(batchID),
		escapeString(trinoAtomicCommittedOwner),
	)
	return d.execTrinoJournalUpdateCounted(ctx, updateSQL, batchID)
}

// trinoAtomicBatchOwnedPredicate holds while the batch's placeholder journal row still belongs to
// ownerToken. Recovery claims every row of a batch, so a publish issued after a claim aborts.
func trinoAtomicBatchOwnedPredicate(journalFQN, batchID, ownerToken string) string {
	return fmt.Sprintf(
		`EXISTS (SELECT 1 FROM %s WHERE "batch_id" = %s AND "step_ord" = BIGINT '%d' AND "owner_token" = %s)`,
		journalFQN,
		escapeString(batchID),
		trinoAtomicJournalPlaceholderStep,
		escapeString(ownerToken),
	)
}

func trinoAtomicPublishTag(batchID string, step int) string {
	return fmt.Sprintf("/* %s%s:%d: */\n", trinoAtomicPublishTagPrefix, batchID, step)
}

// awaitAtomicPublishSettled waits until no tagged publish MERGE of this batch step is still running on
// the coordinator, so a publish whose client lost the connection cannot commit after the rollback
// decision was made. The tag is assembled with concat() so this query never matches itself.
func (d *TrinoDestination) awaitAtomicPublishSettled(ctx context.Context, batchID string, step int64) error {
	query := fmt.Sprintf(
		`SELECT COUNT(*) FROM system.runtime.queries WHERE state NOT IN ('FINISHED', 'FAILED') AND strpos(query, concat(%s, %s, %s)) > 0`,
		escapeString(trinoAtomicPublishTagPrefix),
		escapeString(batchID),
		escapeString(fmt.Sprintf(":%d:", step)),
	)
	deadline := time.Now().Add(trinoAtomicPublishSettleTimeout)
	for {
		var running int64
		if err := d.db.QueryRowContext(ctx, query).Scan(&running); err != nil {
			config.LogFailedQuery(query, err)
			return fmt.Errorf("check for an in-flight Trino CDC publish of batch %s step %d: %w", batchID, step, err)
		}
		if running == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("trino CDC publish of batch %s step %d is still running", batchID, step)
		}
		if err := sleepWithContext(ctx, trinoAtomicPublishSettlePoll); err != nil {
			return err
		}
	}
}

func (d *TrinoDestination) execTrinoJournalUpdateCounted(ctx context.Context, updateSQL, batchID string) (int64, error) {
	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		res, err := d.db.ExecContext(ctx, updateSQL)
		if err == nil {
			n, rowsErr := res.RowsAffected()
			if rowsErr != nil {
				return 0, fmt.Errorf("read Trino CDC atomic batch journal %s update count: %w", batchID, rowsErr)
			}
			return n, nil
		}
		if isTrinoMissingObject(err) {
			return 0, nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(updateSQL, err)
			return 0, fmt.Errorf("update Trino CDC atomic batch journal %s: %w", batchID, err)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// isDefinitelyUnappliedTrinoPublishError reports errors that prove the publish MERGE did not commit.
// Anything else (transport failures, lost results, cancellations) may have committed, so the target is
// treated as mutated; restoring an untouched target is a no-op because its snapshot is unchanged.
func isDefinitelyUnappliedTrinoPublishError(err error) bool {
	if err == nil {
		return true
	}
	return strings.Contains(err.Error(), trinoCDCIncarnationGuardSentinel) ||
		isTrinoCommitConflict(err) ||
		isTrinoMissingObject(err)
}

func isTrinoAccessDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "access denied") || strings.Contains(msg, "permission denied")
}

func formatTrinoAtomicStagingTableName(kind string, createdAtMS int64, batchID string, index int) string {
	return fmt.Sprintf("%s%s_%d_%s_%d", trinoCDCInternalTablePrefix, kind, createdAtMS, batchID, index)
}

func parseTrinoAtomicStagingTableName(name string) (createdAtMS int64, batchID string, ok bool) {
	lower := strings.ToLower(strings.TrimSpace(name))
	var rest string
	switch {
	case strings.HasPrefix(lower, trinoCDCInternalTablePrefix+"bak_"):
		rest = lower[len(trinoCDCInternalTablePrefix+"bak_"):]
	case strings.HasPrefix(lower, trinoCDCInternalTablePrefix+"shd_"):
		rest = lower[len(trinoCDCInternalTablePrefix+"shd_"):]
	default:
		return 0, "", false
	}
	parts := strings.Split(rest, "_")
	if len(parts) != 3 || parts[1] == "" {
		return 0, "", false
	}
	ms, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || ms <= 0 {
		return 0, "", false
	}
	if _, err := strconv.Atoi(parts[2]); err != nil {
		return 0, "", false
	}
	return ms, parts[1], true
}

func (d *TrinoDestination) verifyAtomicPlanUnchanged(ctx context.Context, plan *trinoAtomicTargetPlan) error {
	if plan.expectedIncarnation != "" {
		if err := d.checkCDCIncarnation(ctx, plan.table, plan.expectedIncarnation); err != nil {
			return err
		}
	} else if plan.targetMarker != "" {
		meta, exists, err := d.trinoTargetMetadata(ctx, plan.table)
		if err != nil {
			return err
		}
		if !exists || trinoIncarnationMarker(meta.tableComment) != plan.targetMarker {
			return fmt.Errorf("trino CDC target %q physical incarnation changed", plan.table)
		}
	}
	if !plan.hasRefs {
		return nil
	}
	hasRefs, hasSnap, snapID, err := d.readTrinoMainSnapshotRef(ctx, plan.catalog, plan.schemaName, plan.tableName)
	if err != nil {
		return err
	}
	if !hasRefs || hasSnap != plan.hasPreSnapshot || (hasSnap && snapID != plan.preSnapshotID) {
		return fmt.Errorf("trino CDC target %q snapshot changed concurrently before atomic commit", plan.table)
	}
	return nil
}

func (d *TrinoDestination) readTrinoMainSnapshotRef(
	ctx context.Context,
	catalog, schemaName, tableName string,
) (hasRefs, hasSnapshot bool, snapshotID int64, err error) {
	refsFQN := qualifyTrinoTable(catalog, schemaName, tableName+"$refs")
	query := fmt.Sprintf("SELECT snapshot_id FROM %s WHERE name = 'main'", refsFQN)
	var id sql.NullInt64
	err = d.db.QueryRowContext(ctx, query).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return true, false, 0, nil
	}
	if err != nil {
		if isTrinoUnsupportedSnapshots(err) {
			return false, false, 0, nil
		}
		config.LogFailedQuery(query, err)
		return false, false, 0, fmt.Errorf("read Trino snapshot ref for %s.%s.%s: %w", catalog, schemaName, tableName, err)
	}
	if !id.Valid {
		return true, false, 0, nil
	}
	return true, true, id.Int64, nil
}

func isTrinoUnsupportedSnapshots(err error) bool {
	if isTrinoMissingObject(err) {
		return true
	}
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not supported") || strings.Contains(msg, "unsupported")
}

func trinoSnapshotRefPredicate(catalog, schemaName, tableName string, hasRefs, hasSnapshot bool, snapshotID int64) string {
	if !hasRefs {
		return ""
	}
	refsFQN := qualifyTrinoTable(catalog, schemaName, tableName+"$refs")
	if !hasSnapshot {
		return fmt.Sprintf("NOT EXISTS (SELECT 1 FROM %s WHERE name = 'main')", refsFQN)
	}
	return fmt.Sprintf("EXISTS (SELECT 1 FROM %s WHERE name = 'main' AND snapshot_id = %d)", refsFQN, snapshotID)
}

func (d *TrinoDestination) effectiveAtomicJournalTTL() time.Duration {
	if d.atomicJournalTTL > 0 {
		return d.atomicJournalTTL
	}
	return defaultTrinoAtomicJournalTTL
}

func (d *TrinoDestination) effectiveAtomicJournalRenewIv(ttl time.Duration) time.Duration {
	if d.atomicJournalRenewIv > 0 {
		return d.atomicJournalRenewIv
	}
	if third := ttl / 3; third > 0 && third < defaultTrinoAtomicJournalRenewIv {
		return third
	}
	return defaultTrinoAtomicJournalRenewIv
}

func (d *TrinoDestination) effectiveAtomicOrphanMaxAge() time.Duration {
	if d.atomicOrphanMaxAge > 0 {
		return d.atomicOrphanMaxAge
	}
	return max(2*d.effectiveAtomicJournalTTL(), minTrinoAtomicOrphanMaxAge)
}

func (d *TrinoDestination) ensureAtomicBatchJournalTable(ctx context.Context, journalFQN string) error {
	createSQL := fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s (
  "batch_id" VARCHAR,
  "step_ord" BIGINT,
  "owner_token" VARCHAR,
  "expires_at_ms" BIGINT,
  "target_table" VARCHAR,
  "target_catalog" VARCHAR,
  "target_schema" VARCHAR,
  "target_name" VARCHAR,
  "expected_incarnation" VARCHAR,
  "target_marker" VARCHAR,
  "has_refs" BOOLEAN,
  "has_pre_snapshot" BOOLEAN,
  "pre_snapshot_id" BIGINT,
  "backup_name" VARCHAR,
  "backup_marker" VARCHAR,
  "shadow_name" VARCHAR
)`,
		journalFQN,
	)
	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		_, err := d.db.ExecContext(ctx, createSQL)
		if err == nil || isTrinoAlreadyExists(err) {
			return nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(createSQL, err)
			return fmt.Errorf("ensure Trino CDC atomic batch journal: %w", err)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

func (d *TrinoDestination) insertAtomicBatchJournalRows(
	ctx context.Context,
	journalFQN, batchID, ownerToken string,
	ttlMillis int64,
	plans []*trinoAtomicTargetPlan,
) error {
	if len(plans) == 0 {
		return nil
	}
	expiresExpr := "BIGINT '0'"
	if ttlMillis > 0 {
		expiresExpr = fmt.Sprintf("CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT) + BIGINT '%d'", ttlMillis)
	}
	rows := make([]string, len(plans))
	stepOrds := make([]string, len(plans))
	for i, p := range plans {
		stepOrds[i] = fmt.Sprintf("BIGINT '%d'", p.index)
		rows[i] = fmt.Sprintf(
			"(CAST(%s AS VARCHAR), BIGINT '%d', CAST(%s AS VARCHAR), %s, CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), %s, %s, BIGINT '%d', CAST(%s AS VARCHAR), CAST(%s AS VARCHAR), CAST(%s AS VARCHAR))",
			escapeString(batchID),
			p.index,
			escapeString(ownerToken),
			expiresExpr,
			escapeString(p.table),
			escapeString(p.catalog),
			escapeString(p.schemaName),
			escapeString(p.tableName),
			escapeString(p.expectedIncarnation),
			escapeString(p.targetMarker),
			formatTrinoBoolLiteral(p.hasRefs),
			formatTrinoBoolLiteral(p.hasPreSnapshot),
			p.preSnapshotID,
			escapeString(p.backupName),
			escapeString(p.backupMarker),
			escapeString(p.shadowName),
		)
	}
	insertSQL := fmt.Sprintf(
		`INSERT INTO %s (
  "batch_id", "step_ord", "owner_token", "expires_at_ms",
  "target_table", "target_catalog", "target_schema", "target_name",
  "expected_incarnation", "target_marker", "has_refs", "has_pre_snapshot",
  "pre_snapshot_id", "backup_name", "backup_marker", "shadow_name"
) VALUES %s`,
		journalFQN,
		strings.Join(rows, ", "),
	)
	checkSQL := fmt.Sprintf(
		`SELECT COUNT(DISTINCT "step_ord") FROM %s WHERE "batch_id" = %s AND "step_ord" IN (%s)`,
		journalFQN,
		escapeString(batchID),
		strings.Join(stepOrds, ", "),
	)

	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		_, err := d.db.ExecContext(ctx, insertSQL)
		if err == nil {
			return nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(insertSQL, err)
			return fmt.Errorf("record Trino CDC atomic batch journal %s: %w", batchID, err)
		}
		var existing int64
		if scanErr := d.db.QueryRowContext(ctx, checkSQL).Scan(&existing); scanErr == nil && existing >= int64(len(plans)) {
			return nil
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

func (d *TrinoDestination) updateAtomicBatchJournalExpiry(
	ctx context.Context,
	journalFQN, batchID, ownerToken string,
	ttlMillis int64,
) error {
	expiresExpr := "BIGINT '0'"
	if ttlMillis > 0 {
		expiresExpr = fmt.Sprintf("CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT) + BIGINT '%d'", ttlMillis)
	}
	updateSQL := fmt.Sprintf(
		`UPDATE %s SET "expires_at_ms" = %s WHERE "batch_id" = %s AND "owner_token" = %s`,
		journalFQN,
		expiresExpr,
		escapeString(batchID),
		escapeString(ownerToken),
	)
	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		_, err := d.db.ExecContext(ctx, updateSQL)
		if err == nil {
			return nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(updateSQL, err)
			return fmt.Errorf("update Trino CDC atomic batch journal %s: %w", batchID, err)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

func (d *TrinoDestination) expireAtomicBatchJournalRows(ctx context.Context, journalFQN, batchID, ownerToken string) error {
	return d.updateAtomicBatchJournalExpiry(ctx, journalFQN, batchID, ownerToken, 0)
}

func (d *TrinoDestination) deleteAtomicBatchJournalStepRow(ctx context.Context, journalFQN, batchID, ownerToken string, stepOrd int) error {
	deleteSQL := fmt.Sprintf(
		`DELETE FROM %s WHERE "batch_id" = %s AND "owner_token" = %s AND "step_ord" = BIGINT '%d'`,
		journalFQN,
		escapeString(batchID),
		escapeString(ownerToken),
		stepOrd,
	)
	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		_, err := d.db.ExecContext(ctx, deleteSQL)
		if err == nil || isTrinoMissingObject(err) {
			return nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(deleteSQL, err)
			return fmt.Errorf("delete Trino CDC atomic batch journal step %s/%d: %w", batchID, stepOrd, err)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

func (d *TrinoDestination) deleteAtomicBatchJournalRows(ctx context.Context, journalFQN, batchID, ownerToken string) error {
	deleteSQL := fmt.Sprintf(`DELETE FROM %s WHERE "batch_id" = %s AND "owner_token" = %s`, journalFQN, escapeString(batchID), escapeString(ownerToken))
	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		_, err := d.db.ExecContext(ctx, deleteSQL)
		if err == nil || isTrinoMissingObject(err) {
			return nil
		}
		if !isTrinoCommitConflict(err) || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(deleteSQL, err)
			return fmt.Errorf("delete Trino CDC atomic batch journal %s: %w", batchID, err)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

// trimAtomicBatchJournal tidies up the journal after one in eight batches. Every load reads the journal, and each
// batch adds about ten small files to it.
func (d *TrinoDestination) trimAtomicBatchJournal(ctx context.Context, catalog, journalFQN, batchID string) {
	if batchID[0] != '0' && batchID[0] != '1' {
		return
	}
	_, _ = boundedCall(ctx, trinoAtomicJournalTrimTimeout, func(ctx context.Context) (struct{}, error) {
		d.trimBookkeepingTable(ctx, catalog, journalFQN, trinoAtomicJournalTrimKeep, true)
		return struct{}{}, nil
	})
}

func (d *TrinoDestination) startAtomicJournalHeartbeat(
	journalFQN, batchID, ownerToken string,
	ttl, renewIv time.Duration,
	written leaseInstant,
) *trinoAtomicJournalHeartbeat {
	hb := &trinoAtomicJournalHeartbeat{
		d:          d,
		journalFQN: journalFQN,
		batchID:    batchID,
		ownerToken: ownerToken,
		ttl:        ttl,
		renewIv:    renewIv,
		stoppedCh:  make(chan struct{}),
	}
	hb.ctx, hb.cancel = context.WithCancel(context.Background())
	hb.renewed.Store(&written)
	go hb.loop()
	return hb
}

func (hb *trinoAtomicJournalHeartbeat) loop() {
	defer close(hb.stoppedCh)
	ticker := time.NewTicker(hb.renewIv)
	defer ticker.Stop()

	for {
		select {
		case <-hb.ctx.Done():
			return
		case <-ticker.C:
		}
		sent := leaseNow()
		_, err := boundedCall(hb.ctx, min(hb.ttl/2, trinoCDCLeaseStatement), func(ctx context.Context) (struct{}, error) {
			return struct{}{}, hb.d.updateAtomicBatchJournalExpiry(ctx, hb.journalFQN, hb.batchID, hb.ownerToken, hb.ttl.Milliseconds())
		})
		if err == nil {
			hb.renewed.Store(&sent)
		} else {
			config.Debug("[TRINO] CDC batch journal heartbeat failed for %s: %v", hb.batchID, err)
		}
	}
}

// verifyHealthy applies the same limit as the lock: the batch gives up in the first half of the time after
// which another run may roll it back.
func (hb *trinoAtomicJournalHeartbeat) verifyHealthy() error {
	if since := hb.renewed.Load().until(leaseNow()); since > hb.ttl/2 {
		return fmt.Errorf("trino CDC atomic batch journal %s lease could not be renewed before expiry: Trino confirmed no heartbeat for %s; run the same command again to continue", hb.batchID, since.Round(time.Second))
	}
	return nil
}

func (hb *trinoAtomicJournalHeartbeat) stop() {
	hb.cancel()
	<-hb.stoppedCh
}

func (d *TrinoDestination) recoverInterruptedAtomicBatchesForCatalog(ctx context.Context, batchCatalog string, hintKeys map[string]struct{}) error {
	journalFQN := qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, trinoCDCBatchJournalTable)
	expiredSQL := fmt.Sprintf(
		`SELECT DISTINCT "batch_id" FROM %s WHERE "expires_at_ms" <= CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT)`,
		journalFQN,
	)
	rows, err := d.db.QueryContext(ctx, expiredSQL)
	if err != nil {
		// The journal is created before any backup or shadow table. Catalogs without
		// one don't need an information_schema scan on every ordinary load.
		if isTrinoMissingObject(err) {
			return nil
		}
		config.LogFailedQuery(expiredSQL, err)
		return fmt.Errorf("query expired Trino CDC atomic batches in %s: %w", batchCatalog, err)
	}
	var batchIDs []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan expired Trino CDC atomic batch ID: %w", scanErr)
		}
		batchIDs = append(batchIDs, id)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate expired Trino CDC atomic batches: %w", rowsErr)
	}
	_ = rows.Close()

	for _, batchID := range batchIDs {
		if err := d.recoverSingleExpiredAtomicBatch(ctx, batchCatalog, journalFQN, batchID, hintKeys); err != nil {
			// A stuck batch on another target must not fail this unrelated call; any write to that
			// target settles the batch strictly under its target lock.
			if d.atomicBatchTouchesTargets(ctx, journalFQN, batchID, hintKeys) {
				return err
			}
			config.Debug("[TRINO] Deferring recovery of CDC atomic batch %s in %s: %v", batchID, batchCatalog, err)
		}
	}

	return d.sweepStaleOrphanAtomicStagingTables(ctx, batchCatalog, journalFQN)
}

func (d *TrinoDestination) sweepStaleOrphanAtomicStagingTables(ctx context.Context, batchCatalog, journalFQN string) error {
	listSQL := fmt.Sprintf(
		`SELECT table_name FROM %s.information_schema.tables
		WHERE table_schema = %s
		  AND table_type = 'BASE TABLE'
		  AND (lower(table_name) LIKE '__ingestr_cdc_bak_%%' OR lower(table_name) LIKE '__ingestr_cdc_shd_%%')`,
		quoteIdentifier(batchCatalog),
		escapeString(trinoCDCLeaseSchema),
	)
	rows, err := d.db.QueryContext(ctx, listSQL)
	if err != nil {
		if isTrinoMissingObject(err) {
			return nil
		}
		config.LogFailedQuery(listSQL, err)
		return fmt.Errorf("list Trino CDC atomic staging tables in %s: %w", batchCatalog, err)
	}
	type staleCandidate struct {
		tableName string
		batchID   string
	}
	maxAge := d.effectiveAtomicOrphanMaxAge()
	nowMS := time.Now().UnixMilli()
	var candidates []staleCandidate
	for rows.Next() {
		var name string
		if scanErr := rows.Scan(&name); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan Trino CDC atomic staging table name: %w", scanErr)
		}
		createdAtMS, batchID, ok := parseTrinoAtomicStagingTableName(name)
		if !ok {
			continue
		}
		if nowMS-createdAtMS > maxAge.Milliseconds() {
			candidates = append(candidates, staleCandidate{tableName: name, batchID: batchID})
		}
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate Trino CDC atomic staging tables: %w", rowsErr)
	}
	_ = rows.Close()

	if len(candidates) == 0 {
		return nil
	}

	journalBatches := make(map[string]struct{})
	activeSQL := fmt.Sprintf(`SELECT DISTINCT lower("batch_id") FROM %s`, journalFQN)
	jRows, jErr := d.db.QueryContext(ctx, activeSQL)
	if jErr != nil {
		if !isTrinoMissingObject(jErr) {
			config.LogFailedQuery(activeSQL, jErr)
			return fmt.Errorf("read Trino CDC atomic journal batch IDs in %s: %w", batchCatalog, jErr)
		}
	} else {
		for jRows.Next() {
			var id string
			if scanErr := jRows.Scan(&id); scanErr != nil {
				_ = jRows.Close()
				return fmt.Errorf("scan Trino CDC atomic journal batch ID: %w", scanErr)
			}
			journalBatches[id] = struct{}{}
		}
		if rowsErr := jRows.Err(); rowsErr != nil {
			_ = jRows.Close()
			return fmt.Errorf("iterate Trino CDC atomic journal batch IDs: %w", rowsErr)
		}
		_ = jRows.Close()
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	for _, cand := range candidates {
		if _, referenced := journalBatches[cand.batchID]; referenced {
			continue
		}
		_, _ = d.db.ExecContext(cleanupCtx, "DROP TABLE IF EXISTS "+qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, cand.tableName))
	}
	return nil
}

type trinoPendingAtomicBatch struct {
	batchID string
	expired bool
}

// settlePendingAtomicBatchesForTargets runs with the target locks held. Expired batches journaling a
// locked target are recovered in place; batches whose journal is still live belong to an owner that has
// lost the target lock and must either roll back or expire, so the caller waits for that first.
func (d *TrinoDestination) settlePendingAtomicBatchesForTargets(
	ctx context.Context,
	specs []trinoTargetLockSpec,
	verifyLocks func() error,
) error {
	if !d.atomicRecoveryEnabled || d.db == nil || len(specs) == 0 {
		return nil
	}
	heldKeys := make(map[string]struct{}, len(specs))
	catalogs := make([]string, 0, 1)
	for _, spec := range specs {
		heldKeys[spec.canonicalKey] = struct{}{}
		if !slices.ContainsFunc(catalogs, func(c string) bool { return strings.EqualFold(c, spec.catalog) }) {
			catalogs = append(catalogs, spec.catalog)
		}
	}
	recoveryCtx := context.WithValue(ctx, atomicRecoveryCtxKey{}, true)
	start := time.Now()
	deadline := start.Add(d.effectiveAtomicJournalTTL() + 15*time.Second)
	noticed := false
	for {
		var live []string
		for _, cat := range catalogs {
			journalFQN := qualifyTrinoTable(cat, trinoCDCLeaseSchema, trinoCDCBatchJournalTable)
			pending, err := d.pendingAtomicBatchesForTargets(ctx, journalFQN, heldKeys)
			if err != nil {
				return err
			}
			for _, b := range pending {
				if !b.expired {
					live = append(live, b.batchID)
					continue
				}
				if err := d.recoverSingleExpiredAtomicBatchHolding(recoveryCtx, cat, journalFQN, b.batchID, heldKeys, heldKeys); err != nil {
					return err
				}
			}
		}
		if len(live) == 0 {
			return nil
		}
		if verifyLocks != nil {
			if err := verifyLocks(); err != nil {
				return err
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("trino CDC target is still journaled by in-flight atomic batch(es) %s", strings.Join(live, ", "))
		}
		if !noticed && time.Since(start) >= trinoCDCLeaseNotice {
			noticed = true
			output.Warnf(
				"Waiting for CDC batch %s, which another run did not finish. Its changes are rolled back once it expires, in at most %s, and this run continues\n",
				strings.Join(live, ", "), time.Until(deadline).Round(time.Second),
			)
		}
		if err := sleepWithContext(ctx, d.effectiveAtomicJournalRenewIv(d.effectiveAtomicJournalTTL())/4+50*time.Millisecond); err != nil {
			return err
		}
	}
}

func (d *TrinoDestination) pendingAtomicBatchesForTargets(
	ctx context.Context,
	journalFQN string,
	targetKeys map[string]struct{},
) ([]trinoPendingAtomicBatch, error) {
	query := fmt.Sprintf(
		`SELECT "batch_id", "target_catalog", "target_schema", "target_name",
		  "expires_at_ms" <= CAST(to_unixtime(CURRENT_TIMESTAMP) * 1000 AS BIGINT)
		FROM %s WHERE "step_ord" >= 0 AND "owner_token" <> %s`,
		journalFQN,
		escapeString(trinoAtomicCommittedOwner),
	)
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		if isTrinoMissingObject(err) {
			return nil, nil
		}
		config.LogFailedQuery(query, err)
		return nil, fmt.Errorf("read Trino CDC atomic journal %s: %w", journalFQN, err)
	}
	defer func() { _ = rows.Close() }()

	type batchState struct {
		matches bool
		expired bool
	}
	states := make(map[string]*batchState)
	var order []string
	for rows.Next() {
		var batchID, cat, sch, name string
		var expired bool
		if err := rows.Scan(&batchID, &cat, &sch, &name, &expired); err != nil {
			return nil, fmt.Errorf("scan Trino CDC atomic journal %s: %w", journalFQN, err)
		}
		st, ok := states[batchID]
		if !ok {
			st = &batchState{expired: true}
			states[batchID] = st
			order = append(order, batchID)
		}
		st.expired = st.expired && expired
		if _, match := targetKeys[destination.CDCTargetKey(strings.ToLower(cat), strings.ToLower(sch), strings.ToLower(name))]; match {
			st.matches = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Trino CDC atomic journal %s: %w", journalFQN, err)
	}
	var out []trinoPendingAtomicBatch
	for _, id := range order {
		if st := states[id]; st.matches {
			out = append(out, trinoPendingAtomicBatch{batchID: id, expired: st.expired})
		}
	}
	return out, nil
}

func (d *TrinoDestination) atomicBatchTouchesTargets(ctx context.Context, journalFQN, batchID string, targetKeys map[string]struct{}) bool {
	if len(targetKeys) == 0 {
		return false
	}
	entries, err := d.loadAtomicBatchJournalEntries(ctx, journalFQN, batchID)
	if err != nil {
		return true
	}
	for _, e := range entries {
		if e.stepOrd < 0 {
			continue
		}
		if _, ok := targetKeys[destination.CDCTargetKey(strings.ToLower(e.targetCatalog), strings.ToLower(e.targetSchema), strings.ToLower(e.targetName))]; ok {
			return true
		}
	}
	return false
}

func (d *TrinoDestination) recoverSingleExpiredAtomicBatch(ctx context.Context, batchCatalog, journalFQN, batchID string, wantedKeys map[string]struct{}) error {
	return d.recoverSingleExpiredAtomicBatchHolding(ctx, batchCatalog, journalFQN, batchID, nil, wantedKeys)
}

// recoverSingleExpiredAtomicBatchHolding recovers one expired batch; heldKeys are canonical target keys
// whose target locks the caller already holds, so they are not re-acquired. It only waits for the locks of a
// batch that involves one of wantedKeys: the owner of any other batch may be gone, and its lock not yet expired.
func (d *TrinoDestination) recoverSingleExpiredAtomicBatchHolding(
	ctx context.Context,
	batchCatalog, journalFQN, batchID string,
	heldKeys, wantedKeys map[string]struct{},
) error {
	entries, err := d.loadAtomicBatchJournalEntries(ctx, journalFQN, batchID)
	if err != nil || len(entries) == 0 {
		return err
	}
	if !slices.ContainsFunc(entries, func(e trinoAtomicJournalEntry) bool { return e.ownerToken != trinoAtomicCommittedOwner }) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := d.deleteAtomicBatchJournalRows(cleanupCtx, journalFQN, batchID, trinoAtomicCommittedOwner); err != nil {
			return err
		}
		d.dropAtomicBatchStagingTables(cleanupCtx, batchCatalog, entries)
		return nil
	}

	entriesBeforeClaim := entries
	lockTables := make([]string, 0, len(entries))
	lockPoll := trinoCDCLockNoWait
	for _, e := range entries {
		if e.stepOrd < 0 {
			continue
		}
		key := destination.CDCTargetKey(strings.ToLower(e.targetCatalog), strings.ToLower(e.targetSchema), strings.ToLower(e.targetName))
		if _, wanted := wantedKeys[key]; wanted {
			lockPoll = trinoCDCTargetLockPoll
		}
		if _, held := heldKeys[key]; held {
			continue
		}
		lockTables = append(lockTables, qualifyTrinoTable(e.targetCatalog, e.targetSchema, e.targetName))
	}
	if len(lockTables) > 0 {
		releaseLocks, _, err := d.acquireCDCTargetLockLeases(ctx, trinoCDCLeaseTTL, trinoCDCLeaseHeartbeat, trinoCDCLeaseRetry, lockPoll, lockTables...)
		if err != nil {
			return err
		}
		defer func() { _ = releaseLocks() }()
	}

	var recoveryToken string
	if d.newRecoveryToken != nil {
		recoveryToken, err = d.newRecoveryToken()
	} else {
		recoveryToken, err = generateTrinoAtomicHex(12)
	}
	if err != nil {
		return err
	}
	claimed, err := d.claimExpiredAtomicBatchJournal(ctx, journalFQN, batchID, recoveryToken)
	if err != nil {
		return fmt.Errorf("claim expired Trino CDC atomic batch %s: %w", batchID, err)
	}
	if claimed == 0 {
		return nil
	}

	entries, err = d.loadAtomicBatchJournalEntries(ctx, journalFQN, batchID)
	if err != nil || len(entries) == 0 {
		return err
	}
	lockedKeys := make(map[string]struct{}, len(heldKeys)+len(lockTables))
	for key := range heldKeys {
		lockedKeys[key] = struct{}{}
	}
	for _, e := range entriesBeforeClaim {
		lockedKeys[destination.CDCTargetKey(strings.ToLower(e.targetCatalog), strings.ToLower(e.targetSchema), strings.ToLower(e.targetName))] = struct{}{}
	}
	for _, e := range entries {
		if e.ownerToken != recoveryToken {
			return fmt.Errorf("trino CDC atomic batch %s was only partially claimed for recovery (step %d is owned by another process); retrying later", batchID, e.stepOrd)
		}
		if e.stepOrd < 0 {
			continue
		}
		if _, ok := lockedKeys[destination.CDCTargetKey(strings.ToLower(e.targetCatalog), strings.ToLower(e.targetSchema), strings.ToLower(e.targetName))]; !ok {
			return fmt.Errorf("trino CDC atomic batch %s gained step %d on an unlocked target during recovery; retrying later", batchID, e.stepOrd)
		}
	}

	for _, entry := range entries {
		if entry.stepOrd < 0 {
			continue
		}
		if err := d.restoreAtomicTargetEntry(ctx, batchCatalog, entry, true); err != nil {
			return err
		}
	}

	if err := d.deleteAtomicBatchJournalRows(ctx, journalFQN, batchID, recoveryToken); err != nil {
		return err
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	d.dropAtomicBatchStagingTables(cleanupCtx, batchCatalog, entries)
	return nil
}

func (d *TrinoDestination) dropAtomicBatchStagingTables(ctx context.Context, batchCatalog string, entries []trinoAtomicJournalEntry) {
	for _, entry := range entries {
		if entry.backupName != "" {
			_, _ = d.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.backupName))
		}
		if entry.shadowName != "" {
			_, _ = d.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.shadowName))
		}
	}
}

func (d *TrinoDestination) loadAtomicBatchJournalEntries(
	ctx context.Context,
	journalFQN, batchID string,
) ([]trinoAtomicJournalEntry, error) {
	query := fmt.Sprintf(
		`SELECT
  "batch_id", "step_ord", "owner_token",
  "target_table", "target_catalog", "target_schema", "target_name",
  "expected_incarnation", "target_marker",
  "has_refs", "has_pre_snapshot", "pre_snapshot_id",
  "backup_name", "backup_marker", "shadow_name"
FROM %s
WHERE "batch_id" = %s
ORDER BY "step_ord" DESC`,
		journalFQN,
		escapeString(batchID),
	)
	rows, err := d.db.QueryContext(ctx, query)
	if err != nil {
		if isTrinoMissingObject(err) {
			return nil, nil
		}
		config.LogFailedQuery(query, err)
		return nil, fmt.Errorf("read Trino CDC atomic batch journal %s: %w", batchID, err)
	}
	defer func() { _ = rows.Close() }()

	var entries []trinoAtomicJournalEntry
	for rows.Next() {
		var e trinoAtomicJournalEntry
		if err := rows.Scan(
			&e.batchID,
			&e.stepOrd,
			&e.ownerToken,
			&e.targetTable,
			&e.targetCatalog,
			&e.targetSchema,
			&e.targetName,
			&e.expectedIncarnation,
			&e.targetMarker,
			&e.hasRefs,
			&e.hasPreSnapshot,
			&e.preSnapshotID,
			&e.backupName,
			&e.backupMarker,
			&e.shadowName,
		); err != nil {
			return nil, fmt.Errorf("scan Trino CDC atomic batch journal %s: %w", batchID, err)
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (d *TrinoDestination) restoreAtomicTargetEntry(
	ctx context.Context,
	batchCatalog string,
	entry trinoAtomicJournalEntry,
	awaitPublish bool,
) error {
	ctx = context.WithValue(ctx, atomicRecoveryCtxKey{}, true)
	if awaitPublish {
		if err := d.awaitAtomicPublishSettled(ctx, entry.batchID, entry.stepOrd); err != nil {
			return err
		}
	}
	targetFQN := qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName)
	backupFQN := qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.backupName)
	backupPred := trinoIncarnationExistsPredicate(batchCatalog, trinoCDCLeaseSchema, entry.backupName, entry.backupMarker)

	for attempt := 0; attempt < trinoAtomicJournalConflictRetries; attempt++ {
		// Identity comes from the table comment alone: column-level access control can hide _cdc_lsn
		// from this session, and that must not read as a replaced target.
		meta, exists, metaErr := d.trinoTargetMetadata(ctx, targetFQN)
		if metaErr != nil {
			return metaErr
		}
		if !exists {
			return d.confirmTrinoTableAbsent(ctx, targetFQN)
		}
		tableMarker := trinoIncarnationMarker(meta.tableComment)
		if entry.expectedIncarnation != "" {
			if tableMarker == "" || trinoTableIncarnation(meta.catalog, meta.schemaName, meta.tableName, tableMarker) != entry.expectedIncarnation {
				return nil
			}
		} else if entry.targetMarker != "" && tableMarker != entry.targetMarker {
			return nil
		}

		var curHasSnap bool
		var curSnapID int64
		lineageChecked := false
		if entry.hasRefs {
			hasRefs, hasSnap, snapID, snapErr := d.readTrinoMainSnapshotRef(ctx, entry.targetCatalog, entry.targetSchema, entry.targetName)
			if snapErr != nil {
				return snapErr
			}
			if hasRefs && hasSnap == entry.hasPreSnapshot && (!hasSnap || snapID == entry.preSnapshotID) {
				return nil
			}
			curHasSnap = hasSnap
			curSnapID = snapID
			if hasRefs {
				lineageChecked = true
				ownPublish, ancErr := d.isAtomicBatchPublishSnapshot(ctx, batchCatalog, entry, hasSnap, snapID)
				if ancErr != nil {
					return ancErr
				}
				if !ownPublish {
					return d.refuseOrSkipForeignAdvancedRestore(ctx, batchCatalog, entry, snapID)
				}
			}
		}
		if !lineageChecked {
			// Without snapshot lineage only a target still holding exactly the batch's published rows
			// is provably the batch's own state.
			ownPublish, cmpErr := d.targetMatchesAtomicShadow(ctx, batchCatalog, entry, qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName))
			if cmpErr != nil {
				return cmpErr
			}
			if !ownPublish {
				return d.refuseOrSkipForeignAdvancedRestore(ctx, batchCatalog, entry, -1)
			}
		}

		targetSpecs, err := d.readTrinoSwapColumnSpecs(ctx, entry.targetCatalog, entry.targetSchema, entry.targetName)
		if err != nil {
			return err
		}
		if len(targetSpecs) == 0 {
			return nil
		}
		backupSpecs, err := d.readTrinoSwapColumnSpecs(ctx, batchCatalog, trinoCDCLeaseSchema, entry.backupName)
		if err != nil {
			return err
		}
		if len(backupSpecs) == 0 {
			return fmt.Errorf("trino CDC atomic rollback backup table %s is missing for %s", backupFQN, targetFQN)
		}

		targetByLower := make(map[string]trinoSwapColumnSpec, len(targetSpecs))
		allColNames := make([]string, 0, len(targetSpecs)+len(backupSpecs))
		for _, spec := range targetSpecs {
			targetByLower[strings.ToLower(spec.name)] = spec
			allColNames = append(allColNames, spec.name)
		}
		rbCols := make([]trinoSwapMergeCol, 0, len(backupSpecs))
		for _, bSpec := range backupSpecs {
			tSpec, ok := targetByLower[strings.ToLower(bSpec.name)]
			if !ok {
				allColNames = append(allColNames, bSpec.name)
				addDDL := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", targetFQN, quoteIdentifier(bSpec.name), bSpec.dataType)
				if _, ddlErr := d.db.ExecContext(ctx, addDDL); ddlErr != nil {
					return fmt.Errorf("align Trino CDC target %s column %q for rollback: %w", targetFQN, bSpec.name, ddlErr)
				}
				rbCols = append(rbCols, trinoSwapMergeCol{name: bSpec.name})
				continue
			}
			switch classifyTrinoSwapType(tSpec.dataType, bSpec.dataType) {
			case trinoSwapTypeTargetSubsumesStage:
				rbCols = append(rbCols, trinoSwapMergeCol{name: tSpec.name, castToType: tSpec.dataType})
			default:
				rbCols = append(rbCols, trinoSwapMergeCol{name: tSpec.name})
			}
		}

		guards := make([]string, 0, 3)
		if entry.targetMarker != "" {
			guards = append(guards, trinoIncarnationExistsPredicate(entry.targetCatalog, entry.targetSchema, entry.targetName, entry.targetMarker))
		}
		guards = append(guards, backupPred)
		if entry.hasRefs {
			guards = append(guards, trinoSnapshotRefPredicate(entry.targetCatalog, entry.targetSchema, entry.targetName, true, curHasSnap, curSnapID))
		}

		rbSQL := buildConditionalSwapMergeSQL(targetFQN, backupFQN, rbCols, allColNames, strings.Join(guards, " AND "))
		_, execErr := d.db.ExecContext(ctx, rbSQL)
		if execErr == nil {
			return nil
		}
		if entry.expectedIncarnation != "" {
			actualInc, exists, incErr := d.CDCTargetIncarnation(ctx, targetFQN)
			if incErr != nil {
				return incErr
			}
			if !exists || actualInc != entry.expectedIncarnation {
				return nil
			}
		} else if entry.targetMarker != "" {
			meta, exists, metaErr := d.trinoTargetMetadata(ctx, targetFQN)
			if metaErr != nil {
				return metaErr
			}
			if !exists || trinoIncarnationMarker(meta.tableComment) != entry.targetMarker {
				return nil
			}
		}
		retryable := isTrinoCommitConflict(execErr) || (entry.hasRefs && strings.Contains(execErr.Error(), trinoCDCIncarnationGuardSentinel))
		if !retryable || attempt == trinoAtomicJournalConflictRetries-1 {
			config.LogFailedQuery(rbSQL, execErr)
			return fmt.Errorf("restore Trino CDC target %s from backup %s: %w", targetFQN, backupFQN, execErr)
		}
		if err := sleepBeforeJournalRetry(ctx, attempt); err != nil {
			return err
		}
	}
	return nil
}

// isAtomicBatchPublishSnapshot reports whether the target's current snapshot is the batch's own
// publish commit (a direct child of the recorded pre-batch snapshot), optionally followed only by
// data-preserving "replace" commits such as compaction. Any other commit means someone wrote the
// target after the publish, and restoring the pre-image would silently discard that write.
func (d *TrinoDestination) isAtomicBatchPublishSnapshot(
	ctx context.Context,
	batchCatalog string,
	entry trinoAtomicJournalEntry,
	hasSnap bool,
	snapID int64,
) (bool, error) {
	if !hasSnap {
		return false, nil
	}
	snapshotsFQN := qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName+"$snapshots")
	id := snapID
	for range trinoAtomicSnapshotAncestryLimit {
		query := fmt.Sprintf(`SELECT parent_id, operation FROM %s WHERE snapshot_id = %d`, snapshotsFQN, id)
		var parent sql.NullInt64
		var operation sql.NullString
		if err := d.db.QueryRowContext(ctx, query).Scan(&parent, &operation); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			config.LogFailedQuery(query, err)
			return false, fmt.Errorf("read Trino snapshot lineage for %s: %w", snapshotsFQN, err)
		}
		if (entry.hasPreSnapshot && parent.Valid && parent.Int64 == entry.preSnapshotID) ||
			(!entry.hasPreSnapshot && !parent.Valid) {
			return d.snapshotMatchesAtomicShadow(ctx, batchCatalog, entry, id)
		}
		if !parent.Valid || !strings.EqualFold(operation.String, "replace") {
			return false, nil
		}
		id = parent.Int64
	}
	return false, nil
}

// refuseOrSkipForeignAdvancedRestore handles a target that was committed to after the batch's
// publish. If its rows already equal the pre-image backup (for example, a previous rollback attempt
// completed but could not clear the journal), there is nothing to restore; otherwise rolling back
// would destroy the newer commit, so recovery stops and asks for operator action.
// confirmTrinoTableAbsent distinguishes a dropped target from one this session merely cannot see in
// information_schema, so restore never treats a hidden target as gone and discards its backup.
func (d *TrinoDestination) confirmTrinoTableAbsent(ctx context.Context, fqn string) error {
	rows, err := d.db.QueryContext(ctx, "SELECT 1 FROM "+fqn+" WHERE FALSE")
	if err == nil {
		_ = rows.Close()
		return fmt.Errorf("trino CDC atomic batch target %s exists but is not visible in information_schema; refusing to discard its rollback backup", fqn)
	}
	if isTrinoMissingObject(err) {
		return nil
	}
	return fmt.Errorf("confirm Trino CDC atomic batch target %s is absent: %w", fqn, err)
}

func (d *TrinoDestination) refuseOrSkipForeignAdvancedRestore(
	ctx context.Context,
	batchCatalog string,
	entry trinoAtomicJournalEntry,
	snapID int64,
) error {
	targetFQN := qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName)
	backupFQN := qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.backupName)
	same, err := d.trinoTableRowsEqualBackup(ctx, batchCatalog, entry)
	if err == nil && same {
		return nil
	}
	state := "its current rows are not the batch's published rows"
	if snapID >= 0 {
		state = fmt.Sprintf("snapshot %d is not the batch's publish", snapID)
	}
	refuseErr := fmt.Errorf(
		"refusing to roll back Trino CDC target %s for interrupted atomic batch %s: %s, so restoring backup %s could discard another commit; reconcile the target manually, then delete the batch's rows from %s",
		targetFQN,
		entry.batchID,
		state,
		backupFQN,
		qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, trinoCDCBatchJournalTable),
	)
	if err != nil {
		return errors.Join(refuseErr, err)
	}
	return refuseErr
}

// snapshotMatchesAtomicShadow confirms a candidate publish snapshot holds exactly the batch's shadow
// rows, so an unrelated commit that merely shares the parent snapshot is never mistaken for it. Without
// a shadow to compare against, the snapshot is not proven to be the batch's.
func (d *TrinoDestination) snapshotMatchesAtomicShadow(ctx context.Context, batchCatalog string, entry trinoAtomicJournalEntry, snapshotID int64) (bool, error) {
	return d.targetMatchesAtomicShadow(
		ctx,
		batchCatalog,
		entry,
		fmt.Sprintf("%s FOR VERSION AS OF %d", qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName), snapshotID),
	)
}

func (d *TrinoDestination) targetMatchesAtomicShadow(ctx context.Context, batchCatalog string, entry trinoAtomicJournalEntry, targetFrom string) (bool, error) {
	if entry.shadowName == "" {
		return false, nil
	}
	shadowSpecs, err := d.readTrinoSwapColumnSpecs(ctx, batchCatalog, trinoCDCLeaseSchema, entry.shadowName)
	if err != nil {
		return false, err
	}
	if len(shadowSpecs) == 0 {
		return false, nil
	}
	cols := make([]string, len(shadowSpecs))
	for i, spec := range shadowSpecs {
		cols[i] = spec.name
	}
	same, err := d.trinoRowSetsEqual(
		ctx,
		targetFrom,
		qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.shadowName),
		cols,
	)
	if err != nil {
		return false, err
	}
	return same, nil
}

func (d *TrinoDestination) trinoTableRowsEqualBackup(ctx context.Context, batchCatalog string, entry trinoAtomicJournalEntry) (bool, error) {
	targetSpecs, err := d.readTrinoSwapColumnSpecs(ctx, entry.targetCatalog, entry.targetSchema, entry.targetName)
	if err != nil {
		return false, err
	}
	backupSpecs, err := d.readTrinoSwapColumnSpecs(ctx, batchCatalog, trinoCDCLeaseSchema, entry.backupName)
	if err != nil {
		return false, err
	}
	if len(backupSpecs) == 0 || len(targetSpecs) != len(backupSpecs) {
		return false, nil
	}
	targetCols := make(map[string]string, len(targetSpecs))
	for _, spec := range targetSpecs {
		targetCols[strings.ToLower(spec.name)] = spec.name
	}
	cols := make([]string, 0, len(backupSpecs))
	for _, spec := range backupSpecs {
		name, ok := targetCols[strings.ToLower(spec.name)]
		if !ok {
			return false, nil
		}
		cols = append(cols, name)
	}
	return d.trinoRowSetsEqual(
		ctx,
		qualifyTrinoTable(entry.targetCatalog, entry.targetSchema, entry.targetName),
		qualifyTrinoTable(batchCatalog, trinoCDCLeaseSchema, entry.backupName),
		cols,
	)
}

func (d *TrinoDestination) trinoRowSetsEqual(ctx context.Context, leftFrom, rightFrom string, cols []string) (bool, error) {
	colList := strings.Join(quoteColumns(cols), ", ")
	query := fmt.Sprintf(
		`SELECT
  (SELECT COUNT(*) FROM %[1]s),
  (SELECT COUNT(*) FROM %[2]s),
  (SELECT COUNT(*) FROM (SELECT %[3]s FROM %[1]s EXCEPT ALL SELECT %[3]s FROM %[2]s) AS __ingestr_diff_a),
  (SELECT COUNT(*) FROM (SELECT %[3]s FROM %[2]s EXCEPT ALL SELECT %[3]s FROM %[1]s) AS __ingestr_diff_b)`,
		leftFrom,
		rightFrom,
		colList,
	)
	var leftRows, rightRows, onlyLeft, onlyRight int64
	if err := d.db.QueryRowContext(ctx, query).Scan(&leftRows, &rightRows, &onlyLeft, &onlyRight); err != nil {
		config.LogFailedQuery(query, err)
		return false, fmt.Errorf("compare Trino rows of %s with %s: %w", leftFrom, rightFrom, err)
	}
	return leftRows == rightRows && onlyLeft == 0 && onlyRight == 0, nil
}

func generateTrinoAtomicHex(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate Trino CDC atomic token: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func formatTrinoBoolLiteral(v bool) string {
	if v {
		return "TRUE"
	}
	return "FALSE"
}

// sleepBeforeJournalRetry waits longer after each attempt. All batches of a catalog share the journal, and the
// random part keeps two of them from colliding again and again.
func sleepBeforeJournalRetry(ctx context.Context, attempt int) error {
	wait := min(time.Duration(attempt+1)*50*time.Millisecond, 500*time.Millisecond)
	return sleepWithContext(ctx, wait/2+mathrand.N(wait))
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
