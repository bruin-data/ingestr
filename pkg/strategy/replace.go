package strategy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/destination/multitable"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
)

// replaceShouldDedup reports whether deduplicated replace applies for the
// destination: it can merge and isn't ClickHouse (which deduplicates natively
// via its table engine). ClickHouse still normalises CDC hard-delete
// replaces, since its engine keeps a delete's tombstone as the live row.
func replaceShouldDedup(dest destination.Destination, primaryKeys []string, hardDelete bool) bool {
	return len(primaryKeys) > 0 &&
		dest.SupportsMergeStrategy() &&
		(dest.GetScheme() != "clickhouse" || hardDelete)
}

func supportsDirectReplaceDeduplication(dest destination.Destination) bool {
	deduplicator, ok := dest.(destination.DirectReplaceDeduplicator)
	return ok && deduplicator.SupportsDirectReplaceDeduplication()
}

func replaceShouldDeferStagingPrimaryKey(job *IngestionJob) bool {
	provider, ok := job.Destination.(destination.ReplaceStagingPrimaryKeyDeferrer)
	return ok && provider.DeferReplaceStagingPrimaryKey() && effectivePrimaryKeysGuaranteedUnique(job)
}

func replaceWriteParallelism(job *IngestionJob, deferredPrimaryKey bool) int {
	parallelism := job.Config.EffectiveDestinationParallelism()
	if !deferredPrimaryKey || job.Config.DestinationParallelism > 0 || job.Config.ExtractParallelism != config.DefaultExtractParallelism {
		return parallelism
	}

	provider, ok := job.Destination.(destination.ReplaceStagingPrimaryKeyDeferrer)
	if !ok {
		return parallelism
	}
	if preferred := provider.DeferredReplaceStagingParallelism(); preferred > 0 {
		return preferred
	}
	return parallelism
}

func effectivePrimaryKeysGuaranteedUnique(job *IngestionJob) bool {
	return sourcePrimaryKeysGuaranteedUnique(job) &&
		!primaryKeyValuesMayChange(job)
}

func sourcePrimaryKeysGuaranteedUnique(job *IngestionJob) bool {
	provider, ok := job.Table.(source.PrimaryKeyUniquenessProvider)
	if !ok || !provider.PrimaryKeysUnique() || job.SourceSchema == nil {
		return false
	}
	if !slices.Equal(job.Table.PrimaryKeys(), job.SourceSchema.PrimaryKeys) {
		return false
	}

	return slices.Equal(mappedSourcePrimaryKeys(job), job.Config.PrimaryKeys) &&
		!nonPrimaryKeyMapsToDestinationPrimaryKey(job)
}

func mappedSourcePrimaryKeys(job *IngestionJob) []string {
	primaryKeys := append([]string(nil), job.SourceSchema.PrimaryKeys...)
	if job.ColumnRenamer == nil || !job.ColumnRenamer.HasRenames() {
		return primaryKeys
	}

	mapping := job.ColumnRenamer.Mapping()
	for i, pk := range primaryKeys {
		if mapped, ok := mapping[pk]; ok {
			primaryKeys[i] = mapped
		}
	}
	return primaryKeys
}

func nonPrimaryKeyMapsToDestinationPrimaryKey(job *IngestionJob) bool {
	sourcePrimaryKeys := make(map[string]bool, len(job.SourceSchema.PrimaryKeys))
	for _, pk := range job.SourceSchema.PrimaryKeys {
		sourcePrimaryKeys[pk] = true
	}
	destinationPrimaryKeys := make(map[string]bool, len(job.Config.PrimaryKeys))
	for _, pk := range job.Config.PrimaryKeys {
		destinationPrimaryKeys[pk] = true
	}

	var mapping map[string]string
	if job.ColumnRenamer != nil && job.ColumnRenamer.HasRenames() {
		mapping = job.ColumnRenamer.Mapping()
	}

	for _, col := range job.SourceSchema.Columns {
		if sourcePrimaryKeys[col.Name] {
			continue
		}
		name := col.Name
		if mapped, ok := mapping[name]; ok {
			name = mapped
		}
		if destinationPrimaryKeys[name] {
			return true
		}
	}
	return false
}

func primaryKeyValuesMayChange(job *IngestionJob) bool {
	if len(job.Config.PrimaryKeys) == 0 {
		return false
	}
	if (job.TypeCaster != nil || job.WhitespaceTrimmer != nil) && transformersMayChangePrimaryKeys(job) {
		return true
	}
	if job.ColumnMasker != nil && intersects(job.Config.PrimaryKeys, job.ColumnMasker.MaskedColumns()) {
		return true
	}

	mode, err := schemaevolution.ParseContractMode(job.Config.SchemaContract)
	if err == nil && mode == schemaevolution.ContractDiscardValue && schemaChangesTouchPrimaryKeys(job.SchemaComparison, job.Config.PrimaryKeys) {
		return true
	}
	return false
}

// transformersMayChangePrimaryKeys reports whether the type caster or the
// whitespace trimmer can change the value of a column feeding a destination
// primary key. The caster runs before renaming, so its target fields carry
// source column names. Batches from a schema-less source need not match
// SourceSchema, so their key values are never assumed to survive.
func transformersMayChangePrimaryKeys(job *IngestionJob) bool {
	if job.SourceSchema == nil || job.Table == nil || !job.Table.HasKnownSchema() {
		return true
	}
	var target *arrow.Schema
	if job.TypeCaster != nil {
		if target = job.TypeCaster.OutputSchema(nil); target == nil {
			return true
		}
	}

	var mapping map[string]string
	if job.ColumnRenamer != nil && job.ColumnRenamer.HasRenames() {
		mapping = job.ColumnRenamer.Mapping()
	}
	sourcePrimaryKeys := make(map[string]bool, len(job.SourceSchema.PrimaryKeys))
	for _, pk := range job.SourceSchema.PrimaryKeys {
		sourcePrimaryKeys[pk] = true
	}
	destinationPrimaryKeys := make(map[string]bool, len(job.Config.PrimaryKeys))
	for _, pk := range job.Config.PrimaryKeys {
		destinationPrimaryKeys[pk] = true
	}
	resolved := make(map[string]bool, len(job.Config.PrimaryKeys))

	for _, col := range job.SourceSchema.Columns {
		destName := col.Name
		if mapped, ok := mapping[col.Name]; ok {
			destName = mapped
		}
		if !destinationPrimaryKeys[destName] && !sourcePrimaryKeys[col.Name] {
			continue
		}
		resolved[destName] = true

		keyType := schema.DataTypeToArrowType(col)
		if target != nil {
			indices := target.FieldIndices(col.Name)
			if len(indices) != 1 || !arrow.TypeEqual(target.Field(indices[0]).Type, keyType) {
				return true
			}
			writeCol, ok := lookupColumn(job.Schema, destName)
			if !ok || !arrow.TypeEqual(schema.DataTypeToArrowType(writeCol), keyType) {
				return true
			}
		}
		if job.WhitespaceTrimmer != nil && job.WhitespaceTrimmer.Trims(keyType) {
			return true
		}
	}
	for pk := range destinationPrimaryKeys {
		if !resolved[pk] {
			return true
		}
	}
	return false
}

func lookupColumn(tableSchema *schema.TableSchema, name string) (schema.Column, bool) {
	if tableSchema == nil {
		return schema.Column{}, false
	}
	for _, col := range tableSchema.Columns {
		if col.Name == name {
			return col, true
		}
	}
	return schema.Column{}, false
}

func schemaChangesTouchPrimaryKeys(comparison *schemaevolution.SchemaComparison, primaryKeys []string) bool {
	if comparison == nil || !comparison.HasChanges {
		return false
	}

	pkSet := make(map[string]bool, len(primaryKeys))
	for _, pk := range primaryKeys {
		pkSet[pk] = true
	}
	for _, change := range comparison.Changes {
		if pkSet[change.ColumnName] {
			return true
		}
	}
	return false
}

func intersects(left, right []string) bool {
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	set := make(map[string]bool, len(left))
	for _, v := range left {
		set[v] = true
	}
	for _, v := range right {
		if set[v] {
			return true
		}
	}
	return false
}

// deduplicateStaging collapses duplicate primary keys from rawTable into a
// normalised table in the target's schema, drops rawTable, and returns the
// normalised table to swap into the target. Callers swap the returned table with
// nil primary keys, since it already carries the PK and lives in the target's
// schema (so the swap is a same-schema atomic rename rather than a second
// recreate+copy). Staging tables are cleaned up on error.
func deduplicateStaging(ctx context.Context, dest destination.Destination, rawTable, targetTable, stagingDataset, incrementalKey string, tableSchema *schema.TableSchema, primaryKeys []string, partitionBy string, clusterBy []string, runID string, hardDelete bool) (string, error) {
	normalised := GenerateNormalisedStagingTableName(targetTable, stagingDataset, runID, destination.IdentifierLimit(dest))
	hardDelete = hardDelete && hasCDCColumns(tableSchema)
	normalisedSchema := tableSchema
	var cdcKeys []string
	if hardDelete {
		normalisedSchema = destination.DestinationTableSchema(tableSchema)
		cdcKeys = primaryKeys
	}
	if err := dest.PrepareTable(ctx, destination.PrepareOptions{
		Table:        normalised,
		TargetTable:  targetTable,
		Schema:       normalisedSchema,
		DropFirst:    true,
		PrimaryKeys:  primaryKeys,
		CDCMode:      hardDelete,
		CDCKeys:      cdcKeys,
		PartitionBy:  partitionBy,
		ClusterBy:    clusterBy,
		ExpiresAfter: destination.ManagedStagingTTL,
	}); err != nil {
		if dropErr := dest.DropTable(ctx, rawTable); dropErr != nil {
			config.Debug("[REPLACE] Warning: failed to drop staging table: %v", dropErr)
		}
		return "", fmt.Errorf("failed to prepare normalised staging table: %w", err)
	}
	mergeOpts := destination.MergeOptions{
		StagingTable:   rawTable,
		TargetTable:    normalised,
		PrimaryKeys:    primaryKeys,
		TargetEmpty:    true,
		Columns:        tableSchema.ColumnNames(),
		IncrementalKey: incrementalKey,
		Schema:         tableSchema,
	}
	if hardDelete {
		mergeOpts = mergeStagingOptions(dest, rawTable, normalised, primaryKeys, tableSchema, incrementalKey, "", "", true)
	}
	if err := dest.MergeTable(ctx, mergeOpts); err != nil {
		for _, t := range []string{rawTable, normalised} {
			if dropErr := dest.DropTable(ctx, t); dropErr != nil {
				config.Debug("[REPLACE] Warning: failed to drop staging table: %v", dropErr)
			}
		}
		return "", fmt.Errorf("failed to deduplicate staging table: %w", err)
	}
	if dropErr := dest.DropTable(ctx, rawTable); dropErr != nil {
		config.Debug("[REPLACE] Warning: failed to drop raw staging table: %v", dropErr)
	}
	return normalised, nil
}

type ReplaceStrategy struct{}

func bindCDCReplaceTarget(ctx context.Context, manager *CDCStateManager, dest destination.Destination, sourceTable, destTable string) (string, error) {
	if manager == nil {
		return "", nil
	}
	capable, ok := dest.(destination.CDCConditionalSwapCapable)
	if !ok || !capable.SupportsCDCConditionalSwap() {
		if dest.GetScheme() == "mysql" {
			return "", fmt.Errorf("MySQL CDC full refresh requires atomic target-incarnation fencing for swaps")
		}
		return "", nil
	}
	if _, ok := dest.(destination.CDCConditionalSwapPlanner); !ok {
		return "", fmt.Errorf("destination scheme %q cannot plan a conditionally fenced CDC swap", dest.GetScheme())
	}
	if provider, ok := dest.(destination.CDCTargetIncarnationProvider); ok {
		_, exists, err := provider.CDCTargetIncarnation(ctx, destTable)
		if err != nil {
			return "", err
		}
		if !exists {
			// Nothing to fence: the target does not exist yet (only the
			// MySQL-CDC pipeline pre-creates targets) and the swap creates it.
			return "", nil
		}
	}
	if err := manager.BindDestinationIncarnation(ctx, sourceTable, destTable); err != nil {
		return "", err
	}
	return manager.BoundDestinationIncarnation(sourceTable)
}

func prepareCDCConditionalSwap(ctx context.Context, dest destination.Destination, targetTable, stagingTable, expectedTarget string) (destination.SwapOptions, error) {
	opts := destination.SwapOptions{StagingTable: stagingTable, TargetTable: targetTable}
	if expectedTarget == "" {
		return opts, nil
	}
	planner, ok := dest.(destination.CDCConditionalSwapPlanner)
	if !ok {
		return destination.SwapOptions{}, fmt.Errorf("destination scheme %q cannot plan a conditionally fenced CDC swap", dest.GetScheme())
	}
	stagingIncarnation, resultIncarnation, err := planner.CDCConditionalSwapIncarnations(ctx, targetTable, stagingTable)
	if err != nil {
		return destination.SwapOptions{}, err
	}
	opts.CDCExpectedIncarnation = expectedTarget
	opts.CDCExpectedStagingIncarnation = stagingIncarnation
	opts.CDCExpectedResultIncarnation = resultIncarnation
	return opts, nil
}

func replaceStagingTableName(dest destination.Destination, targetTable, stagingDataset, runID string) string {
	policy := defaultReplaceStagingPolicy()
	if provider, ok := dest.(destination.ReplaceStagingPolicyProvider); ok {
		policy = provider.ReplaceStagingPolicy()
	}
	return GenerateReplaceStagingTableName(targetTable, "staging", stagingDataset, policy, runID, destination.IdentifierLimit(dest))
}

func (s *ReplaceStrategy) Name() config.IncrementalStrategy {
	return config.StrategyReplace
}

func (s *ReplaceStrategy) Validate(cfg *config.IngestConfig) error {
	if cfg.ReverseETLDestination {
		return validateReverseETLReject(cfg)
	}
	return nil
}

func (s *ReplaceStrategy) RequiresPrimaryKey() bool {
	return false
}

func (s *ReplaceStrategy) RequiresIncrementalKey() bool {
	return false
}

func (s *ReplaceStrategy) Execute(ctx context.Context, job *IngestionJob) error {
	if destination.IsReverseETL(job.Destination) {
		return executeReverseETL(ctx, job, config.StrategyReplace)
	}
	// Check if destination supports atomic swap (staging pattern)
	// File-based destinations like CSV, Parquet, and Blobstore write directly to target
	useStaging := job.Destination.SupportsAtomicSwap()

	targetTable := job.Config.DestTable
	writeTable := targetTable
	if useStaging {
		writeTable = replaceStagingTableName(job.Destination, targetTable, job.Config.StagingDataset, job.Config.RunID)
		output.Statusf("[STRATEGY] %s | Using staging table: %s\n", time.Now().Format("15:04:05"), writeTable)
	} else {
		config.Debug("[STRATEGY] Direct write to target (no staging): %s", writeTable)
	}

	hardDelete := job.Config.HardDeletesCDC() && hasCDCColumns(job.Schema) && len(job.Config.PrimaryKeys) > 0
	shouldDedup := (hardDelete || !effectivePrimaryKeysGuaranteedUnique(job)) &&
		replaceShouldDedup(job.Destination, job.Config.PrimaryKeys, hardDelete)
	stagedDedup := useStaging && shouldDedup
	directDedup := !useStaging && shouldDedup && supportsDirectReplaceDeduplication(job.Destination)
	deferStagingPrimaryKey := useStaging && !hardDelete && replaceShouldDeferStagingPrimaryKey(job)

	// Staged dedup loads into a PK-free table so duplicate keys can land.
	stagingPrimaryKeys := job.Config.PrimaryKeys
	deferredPrimaryKeys := []string(nil)
	if deferStagingPrimaryKey {
		deferredPrimaryKeys = job.Config.PrimaryKeys
		stagingPrimaryKeys = nil
	} else if stagedDedup {
		stagingPrimaryKeys = nil
	}

	prepareOpts := destination.PrepareOptions{
		Table:               writeTable,
		TargetTable:         targetTable,
		Schema:              job.Schema,
		DropFirst:           true,
		PrimaryKeys:         stagingPrimaryKeys,
		DeferredPrimaryKeys: deferredPrimaryKeys,
		PartitionBy:         job.Config.PartitionBy,
		ClusterBy:           job.Config.ClusterBy,
	}
	if useStaging {
		prepareOpts.ExpiresAfter = destination.ManagedStagingTTL
	}
	if hardDelete {
		prepareOpts.CDCMode = true
		prepareOpts.CDCKeys = job.Config.PrimaryKeys
	}

	if err := job.Destination.PrepareTable(ctx, prepareOpts); err != nil {
		return fmt.Errorf("failed to prepare table: %w", err)
	}
	expectedTargetIncarnation, err := bindCDCReplaceTarget(ctx, job.CDCStateManager, job.Destination, job.Config.SourceTable, targetTable)
	if err != nil {
		return fmt.Errorf("failed to bind CDC destination before replace: %w", err)
	}

	parallelism := job.Config.ExtractParallelism
	if parallelism <= 0 {
		parallelism = 4
	}

	readOpts := source.ReadOptions{
		IncrementalKey:                  sourceIncrementalKeyForRead(job),
		IntervalStart:                   job.Config.IntervalStart,
		IntervalEnd:                     job.Config.IntervalEnd,
		ExtractPartitionBy:              job.Config.ExtractPartitionBy,
		ExtractPartitionInterval:        job.Config.ExtractPartitionInterval,
		ExtractPartitionNumericInterval: job.Config.ExtractPartitionNumericInterval,
		ExtractPartitionAuto:            job.Config.ExtractPartitionAuto,
		PageSize:                        job.Config.PageSize,
		MaxBatchBytes:                   job.Config.MaxBatchBytes,
		Limit:                           job.Config.SQLLimit,
		ExcludeColumns:                  job.Config.SQLExcludeColumns,
		Parallelism:                     parallelism,
		Schema:                          job.SourceSchema,
		CDCSlotSuffix:                   job.Config.CDCSlotSuffix,
		CDCLegacySlotSuffix:             job.Config.CDCLegacySlotSuffix,
		FullRefresh:                     job.Config.FullRefresh,
		CDCManagedState:                 job.CDCStateManager != nil,
	}

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	records, err := job.GetRecords(readCtx, readOpts)
	if err != nil {
		return fmt.Errorf("failed to get records: %w", err)
	}

	// Wrap channel with progress tracker if provided
	if job.Tracker != nil {
		records = job.Tracker.Wrap(records)
	}

	writeOpts := destination.WriteOptions{
		Table:            writeTable,
		Schema:           job.Schema,
		Parallelism:      replaceWriteParallelism(job, deferStagingPrimaryKey),
		StagingTable:     useStaging,
		StagingBucket:    job.Config.StagingBucket,
		LoaderFileSize:   job.Config.LoaderFileSize,
		LoaderFileFormat: job.Config.LoaderFileFormat,
		PreStaged:        job.PreStaged,
	}
	if directDedup {
		writeOpts.PrimaryKeys = job.Config.PrimaryKeys
		writeOpts.DeduplicatePrimaryKeys = true
		writeOpts.IncrementalKey = job.Config.IncrementalKey
	}
	if useStaging {
		if atomicWriter, ok := job.Destination.(destination.AtomicCommitWriter); ok && atomicWriter.SupportsAtomicCommitWrites() {
			writeOpts.AtomicCommit = true
		}
	}

	var countedRows atomic.Int64
	if !writeOpts.AtomicCommit && writeOpts.PreStaged == nil {
		records = wrapWithRowCount(records, &countedRows)
	}

	// A CDC full refresh can carry source TRUNCATE controls from its catch-up.
	// With staging they clear the staging table between ordered segments; a
	// direct write would have to truncate the live target, so it fails instead.
	var writeErr error
	switch {
	case !hasCDCColumns(job.Schema) || writeOpts.PreStaged != nil:
		writeErr = job.Destination.WriteParallel(ctx, records, writeOpts)
	case useStaging:
		_, writeErr = destination.WriteWithTruncateBoundariesAfterCancel(ctx, job.Destination, records, writeOpts, cancelRead)
	default:
		records = rejectSourceTruncates(records, writeTable)
		writeErr = job.Destination.WriteParallel(ctx, records, writeOpts)
	}
	if err := writeErr; err != nil {
		cancelRead()
		source.DrainResults(records, streamAbortDrainTimeout)
		if useStaging {
			if dropErr := job.Destination.DropTable(ctx, writeTable); dropErr != nil {
				config.Debug("[REPLACE] Warning: failed to drop staging table: %v", dropErr)
			}
		}
		return fmt.Errorf("failed to write data: %w", err)
	}

	if !useStaging {
		if err := finalizeReplace(ctx, job.Destination, writeTable); err != nil {
			return err
		}
	}

	// Only swap tables if using staging pattern
	if useStaging {
		if !writeOpts.AtomicCommit {
			if verifier, ok := job.Destination.(destination.ExactRowCountWaiter); ok {
				expectedRows := countedRows.Load()
				if writeOpts.PreStaged != nil {
					expectedRows = writeOpts.PreStaged.RowCount()
				}
				if expectedRows > 0 {
					if err := verifier.WaitForExactRowCount(ctx, writeTable, expectedRows); err != nil {
						if dropErr := job.Destination.DropTable(ctx, writeTable); dropErr != nil {
							config.Debug("[REPLACE] Warning: failed to drop staging table: %v", dropErr)
						}
						return fmt.Errorf("failed to verify staging table row count: %w", err)
					}
				}
			}
		}
		swapTable := writeTable
		swapPrimaryKeys := job.Config.PrimaryKeys
		if stagedDedup {
			normalised, err := deduplicateStaging(ctx, job.Destination, writeTable, targetTable,
				job.Config.StagingDataset, job.Config.IncrementalKey, job.Schema,
				job.Config.PrimaryKeys, job.Config.PartitionBy, job.Config.ClusterBy, job.Config.RunID, hardDelete)
			if err != nil {
				return err
			}
			swapTable = normalised
			swapPrimaryKeys = nil
		}

		swapOpts, err := prepareCDCConditionalSwap(ctx, job.Destination, targetTable, swapTable, expectedTargetIncarnation)
		if err != nil {
			return err
		}
		swapOpts.PrimaryKeys = swapPrimaryKeys
		swapOpts.IncrementalKey = job.Config.IncrementalKey
		swapOpts.Schema = job.Schema
		if hardDelete {
			swapOpts.Schema = destination.DestinationTableSchema(job.Schema)
		}
		if err := job.Destination.SwapTable(ctx, swapOpts); err != nil {
			if !errors.Is(err, destination.ErrStagingRetained) {
				if dropErr := job.Destination.DropTable(ctx, swapTable); dropErr != nil {
					config.Debug("[REPLACE] Warning: failed to drop staging table: %v", dropErr)
				}
			}
			return fmt.Errorf("failed to swap tables: %w", err)
		}
		if expectedTargetIncarnation != "" {
			if err := job.CDCStateManager.CompleteConditionalSwap(ctx, job.Config.SourceTable, targetTable, expectedTargetIncarnation, swapOpts.CDCExpectedResultIncarnation); err != nil {
				return fmt.Errorf("failed to bind CDC destination after replace: %w", err)
			}
		}
	}

	return nil
}

func finalizeReplace(ctx context.Context, dest destination.Destination, table string) error {
	finalizer, ok := dest.(destination.ReplaceFinalizer)
	if !ok {
		return nil
	}
	// Another runner may hold the connector now; leave the previous data to it.
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if err := finalizer.FinalizeReplace(ctx, table); err != nil {
		return fmt.Errorf("failed to finalize replace of %s: %w", table, err)
	}
	return nil
}

func wrapWithRowCount(records <-chan source.RecordBatchResult, totalRows *atomic.Int64) <-chan source.RecordBatchResult {
	out := make(chan source.RecordBatchResult, cap(records))
	go func() {
		defer close(out)
		for result := range records {
			switch {
			case result.Err != nil:
			case result.Truncate:
				totalRows.Store(0)
			case result.Batch != nil:
				totalRows.Add(result.Batch.NumRows())
			}
			out <- result
		}
	}()
	return out
}

func releaseRecordBatch(result source.RecordBatchResult) {
	if result.Batch != nil {
		result.Batch.Release()
	}
}

// rejectSourceTruncates turns a source TRUNCATE control into a write error
// and drains the rest of the stream, for writes that land on the live target.
func rejectSourceTruncates(records <-chan source.RecordBatchResult, table string) <-chan source.RecordBatchResult {
	out := make(chan source.RecordBatchResult, cap(records))
	go func() {
		defer close(out)
		for result := range records {
			if !result.Truncate {
				out <- result
				continue
			}
			releaseRecordBatch(result)
			out <- source.RecordBatchResult{Err: fmt.Errorf("source TRUNCATE during a direct (non-staged) replace of %s cannot be applied without truncating the live target; rerun the full refresh", table)}
			for rest := range records {
				releaseRecordBatch(rest)
			}
			return
		}
	}()
	return out
}

// ExecuteMultiTable implements multi-table replace strategy for CDC sources.
func (s *ReplaceStrategy) ExecuteMultiTable(ctx context.Context, job *MultiTableIngestionJob) error {
	if len(job.Tables) == 0 {
		return nil
	}

	atomicWriter, supportsInPlace := job.Destination.(destination.AtomicTruncateInsertStagingWriter)
	useInPlace := job.Destination.GetScheme() == "postgres" && supportsInPlace
	useStaging := useInPlace || job.Destination.SupportsAtomicSwap()
	directDedup := !useStaging && supportsDirectReplaceDeduplication(job.Destination)
	config.Debug("[STRATEGY] Multi-table replace with %d tables, staging=%v", len(job.Tables), useStaging)

	stagingTables := make(map[string]string)
	tableConfigs := make(map[string]destination.TableWriteConfig)
	expectedTargetIncarnations := make(map[string]string)
	var mu sync.Mutex

	var wg sync.WaitGroup
	errChan := make(chan error, len(job.Tables))

	for _, tableInfo := range job.Tables {
		wg.Add(1)
		go func(ti source.SourceTableInfo) {
			defer wg.Done()

			destTable := job.GetDestTableName(ti.Name)
			writeTable := destTable
			if useStaging {
				writeTable = replaceStagingTableName(job.Destination, destTable, job.Config.StagingDataset, job.Config.RunID)
			}

			hardDelete := job.Config.HardDeletesCDC() && hasCDCColumns(ti.Schema) && len(ti.PrimaryKeys) > 0
			dedup := directDedup && replaceShouldDedup(job.Destination, ti.PrimaryKeys, hardDelete)
			prepareOpts := destination.PrepareOptions{Table: writeTable, TargetTable: destTable, Schema: ti.Schema, DropFirst: true}
			if hardDelete {
				prepareOpts.CDCMode = true
				prepareOpts.CDCKeys = ti.PrimaryKeys
			}
			if dedup {
				prepareOpts.PrimaryKeys = ti.PrimaryKeys
			}
			// As in single-table replace, ClickHouse staging without staged dedup
			// carries the keys so its engine collapses versions by them.
			if useStaging && job.Destination.GetScheme() == "clickhouse" && !replaceShouldDedup(job.Destination, ti.PrimaryKeys, hardDelete) {
				prepareOpts.PrimaryKeys = ti.PrimaryKeys
			}
			if useStaging {
				prepareOpts.ExpiresAfter = destination.ManagedStagingTTL
			}

			if err := job.Destination.PrepareTable(ctx, prepareOpts); err != nil {
				errChan <- fmt.Errorf("failed to prepare table %s: %w", ti.Name, err)
				return
			}
			if useInPlace {
				if err := job.Destination.PrepareTable(ctx, destination.PrepareOptions{
					Table: destTable, Schema: destination.DestinationTableSchema(ti.Schema),
					PrimaryKeys: ti.PrimaryKeys, PrimaryKeysOnlyOnCreate: true,
					CDCMode: prepareOpts.CDCMode, CDCKeys: prepareOpts.CDCKeys,
				}); err != nil {
					errChan <- fmt.Errorf("failed to prepare destination table %s: %w", ti.Name, err)
					return
				}
			}
			expectedTarget, err := bindCDCReplaceTarget(ctx, job.CDCStateManager, job.Destination, ti.Name, destTable)
			if err != nil {
				errChan <- fmt.Errorf("failed to bind CDC destination table %s before replace: %w", ti.Name, err)
				return
			}

			mu.Lock()
			stagingTables[ti.Name] = writeTable
			expectedTargetIncarnations[ti.Name] = expectedTarget
			tableConfig := destination.TableWriteConfig{DestTable: writeTable, Schema: ti.Schema}
			if dedup {
				tableConfig.PrimaryKeys = ti.PrimaryKeys
				tableConfig.DeduplicatePrimaryKeys = true
				tableConfig.IncrementalKey = ti.Schema.IncrementalKey
			}
			tableConfigs[ti.Name] = tableConfig
			mu.Unlock()
		}(tableInfo)
	}

	wg.Wait()
	close(errChan)

	for err := range errChan {
		return err
	}

	parallelism := job.Config.ExtractParallelism
	if parallelism <= 0 {
		parallelism = 4
	}

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	records, err := job.ReadAll(readCtx, source.MultiTableReadOptions{
		ReadOptions: source.ReadOptions{
			Parallelism:         parallelism,
			PageSize:            job.Config.PageSize,
			MaxBatchBytes:       job.Config.MaxBatchBytes,
			Limit:               job.Config.SQLLimit,
			CDCSlotSuffix:       job.Config.CDCSlotSuffix,
			CDCLegacySlotSuffix: job.Config.CDCLegacySlotSuffix,
			FullRefresh:         job.Config.FullRefresh,
			CDCManagedState:     job.CDCStateManager != nil,
		},
		CDCResumeLSNs: job.CDCResumeLSNs,
	})
	if err != nil {
		return fmt.Errorf("failed to read from multi-table source: %w", err)
	}

	if job.Tracker != nil {
		records = job.Tracker.Wrap(records)
	}

	if err := multitable.Write(ctx, job.Destination, records, destination.MultiTableWriteOptions{
		TableConfigs:     tableConfigs,
		Parallelism:      job.Config.EffectiveDestinationParallelism(),
		StagingTable:     useStaging,
		StagingBucket:    job.Config.StagingBucket,
		LoaderFileSize:   job.Config.LoaderFileSize,
		LoaderFileFormat: job.Config.LoaderFileFormat,
		CancelSource:     cancelRead,
	}); err != nil {
		for _, stagingTable := range stagingTables {
			if dropErr := job.Destination.DropTable(ctx, stagingTable); dropErr != nil {
				config.Debug("[REPLACE] Warning: failed to drop staging table %s: %v", stagingTable, dropErr)
			}
		}
		return fmt.Errorf("failed to write multi-table data: %w", err)
	}

	if !useStaging {
		// Finalize every table even if one fails, so a failure leaves at most that table
		// with previous files next to the new ones.
		var errs []error
		for _, tableInfo := range job.Tables {
			if err := finalizeReplace(ctx, job.Destination, tableConfigs[tableInfo.Name].DestTable); err != nil {
				errs = append(errs, fmt.Errorf("table %s: %w", tableInfo.Name, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			return err
		}
	}

	if useInPlace {
		return finalizeMultiTableInPlaceReplace(ctx, job, atomicWriter, stagingTables, expectedTargetIncarnations)
	}

	if useStaging {
		for _, tableInfo := range job.Tables {
			destTable := job.GetDestTableName(tableInfo.Name)
			stagingTable := stagingTables[tableInfo.Name]
			swapTable := stagingTable
			swapPrimaryKeys := tableInfo.PrimaryKeys
			hardDelete := job.Config.HardDeletesCDC() && hasCDCColumns(tableInfo.Schema) && len(tableInfo.PrimaryKeys) > 0
			if replaceShouldDedup(job.Destination, tableInfo.PrimaryKeys, hardDelete) {
				normalised, err := deduplicateStaging(ctx, job.Destination, stagingTable, destTable,
					job.Config.StagingDataset, tableInfo.Schema.IncrementalKey, tableInfo.Schema, tableInfo.PrimaryKeys, "", nil, job.Config.RunID, job.Config.HardDeletesCDC())
				if err != nil {
					return fmt.Errorf("failed to deduplicate table %s: %w", tableInfo.Name, err)
				}
				swapTable = normalised
				swapPrimaryKeys = nil
			}

			expectedTarget := expectedTargetIncarnations[tableInfo.Name]
			swapOpts, err := prepareCDCConditionalSwap(ctx, job.Destination, destTable, swapTable, expectedTarget)
			if err != nil {
				return fmt.Errorf("failed to plan conditional swap for table %s: %w", tableInfo.Name, err)
			}
			swapOpts.PrimaryKeys = swapPrimaryKeys
			swapOpts.Schema = tableInfo.Schema
			if hardDelete {
				swapOpts.Schema = destination.DestinationTableSchema(tableInfo.Schema)
			}
			if err := job.Destination.SwapTable(ctx, swapOpts); err != nil {
				return fmt.Errorf("failed to swap table %s: %w", tableInfo.Name, err)
			}
			if expectedTarget != "" {
				if err := job.CDCStateManager.CompleteConditionalSwap(ctx, tableInfo.Name, destTable, expectedTarget, swapOpts.CDCExpectedResultIncarnation); err != nil {
					return fmt.Errorf("failed to bind CDC destination table %s after replace: %w", tableInfo.Name, err)
				}
			}
		}
	}

	return nil
}

// finalizeMultiTableInPlaceReplace replaces each target from its staging table
// in one transaction per table, keeping the target relation so dependent views
// and grants survive. Staging tables of tables not yet finalized are dropped if
// a table fails.
func finalizeMultiTableInPlaceReplace(ctx context.Context, job *MultiTableIngestionJob, writer destination.AtomicTruncateInsertStagingWriter, stagingTables, expectedTargetIncarnations map[string]string) error {
	pending := make(map[string]string, len(stagingTables))
	for name, table := range stagingTables {
		pending[name] = table
	}
	defer func() {
		if job.Config.KeepStaging || len(pending) == 0 {
			return
		}
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancelCleanup()
		for _, stagingTable := range pending {
			if err := job.Destination.DropTable(cleanupCtx, stagingTable); err != nil {
				config.Debug("[REPLACE] Warning: failed to drop staging table %s: %v", stagingTable, err)
			}
		}
	}()

	for _, tableInfo := range job.Tables {
		destTable := job.GetDestTableName(tableInfo.Name)
		stagingTable := stagingTables[tableInfo.Name]
		expectedTarget := expectedTargetIncarnations[tableInfo.Name]
		if _, err := applyEvolutionPlanIfIncarnation(ctx, job.Destination, job.EvolutionPlans[tableInfo.Name], expectedTarget); err != nil {
			return fmt.Errorf("failed to evolve table %s before in-place replace: %w", tableInfo.Name, err)
		}

		columns := tableInfo.Schema.ColumnNames()
		stagingPrimaryKeysUnique := false
		// CDC staging can hold several changes per key, so pick the latest one
		// by LSN through the CDC merge rather than DISTINCT ON alone.
		if hasCDCColumns(tableInfo.Schema) && len(tableInfo.PrimaryKeys) > 0 {
			normalised, err := deduplicateStaging(ctx, job.Destination, stagingTable, destTable,
				job.Config.StagingDataset, tableInfo.Schema.IncrementalKey, tableInfo.Schema, tableInfo.PrimaryKeys, "", nil, job.Config.RunID, job.Config.HardDeletesCDC())
			if err != nil {
				delete(pending, tableInfo.Name)
				return fmt.Errorf("failed to deduplicate table %s: %w", tableInfo.Name, err)
			}
			stagingTable = normalised
			pending[tableInfo.Name] = normalised
			stagingPrimaryKeysUnique = true
			columns = destination.DestinationTableSchema(tableInfo.Schema).ColumnNames()
		}

		if err := writer.TruncateInsertFromStaging(ctx, destination.TruncateInsertFromStagingOptions{
			StagingTable:             stagingTable,
			TargetTable:              destTable,
			PrimaryKeys:              tableInfo.PrimaryKeys,
			StagingPrimaryKeysUnique: stagingPrimaryKeysUnique,
			Columns:                  columns,
			IncrementalKey:           tableInfo.Schema.IncrementalKey,
			CDCExpectedIncarnation:   expectedTarget,
			ReplacePrimaryKey:        true,
		}); err != nil {
			return fmt.Errorf("failed to replace table %s in place: %w", tableInfo.Name, err)
		}
		delete(pending, tableInfo.Name)
		if !job.Config.KeepStaging {
			if err := job.Destination.DropTable(ctx, stagingTable); err != nil {
				config.Debug("[REPLACE] Warning: failed to drop staging table %s: %v", stagingTable, err)
			}
		}
	}
	return nil
}
