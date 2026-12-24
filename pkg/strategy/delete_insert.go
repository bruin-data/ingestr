package strategy

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/compute"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

type DeleteInsertStrategy struct{}

func (s *DeleteInsertStrategy) Name() config.IncrementalStrategy {
	return config.StrategyDeleteInsert
}

func (s *DeleteInsertStrategy) Validate(cfg *config.IngestConfig) error {
	if cfg.IncrementalKey == "" {
		return fmt.Errorf("delete+insert strategy requires an incremental_key")
	}
	return nil
}

func (s *DeleteInsertStrategy) RequiresPrimaryKey() bool {
	return false
}

func (s *DeleteInsertStrategy) RequiresIncrementalKey() bool {
	return true
}

func (s *DeleteInsertStrategy) Execute(ctx context.Context, job *IngestionJob) error {
	if hasCDCColumns(job.Schema) {
		return fmt.Errorf("delete+insert strategy is not supported for CDC records; use merge or replace")
	}
	if !job.Destination.SupportsDeleteInsertStrategy() {
		return fmt.Errorf("destination %s does not support delete+insert strategy", job.Destination.GetScheme())
	}

	stagingTable := managedStagingTableName(job.Destination, job.Config.DestTable, "di", job.Config.StagingDataset, job.Config.RunID)
	output.Statusf("[DELETE+INSERT] %s | Using staging table: %s\n", time.Now().Format("15:04:05"), stagingTable)

	if err := job.Destination.PrepareTable(ctx, destination.PrepareOptions{
		Table:       job.Config.DestTable,
		Schema:      destination.DestinationTableSchema(job.Schema),
		DropFirst:   false,
		PrimaryKeys: job.Config.PrimaryKeys,
		PartitionBy: job.Config.PartitionBy,
		ClusterBy:   job.Config.ClusterBy,
	}); err != nil {
		return fmt.Errorf("failed to prepare destination table: %w", err)
	}

	if err := job.Destination.PrepareTable(ctx, destination.PrepareOptions{
		Table:        stagingTable,
		Schema:       job.Schema,
		DropFirst:    true,
		PrimaryKeys:  nil,
		PartitionBy:  job.Config.PartitionBy,
		ClusterBy:    job.Config.ClusterBy,
		ExpiresAfter: destination.ManagedStagingTTL,
	}); err != nil {
		return fmt.Errorf("failed to prepare staging table: %w", err)
	}

	parallelism := job.Config.ExtractParallelism
	if parallelism <= 0 {
		parallelism = 4
	}

	sourceIncrementalKey := sourceIncrementalKeyForRead(job)
	destinationIncrementalKey, incrementalKeyType := resolveSchemaColumn(job.Schema, job.Config.IncrementalKey)
	// When the reconciled type came back degraded (e.g. SQLite stores DATE as TEXT, so the
	// key type flips to string on re-runs), recover the real temporal type from the source
	// schema so date-only bound conversion still fires.
	if job.SourceSchema != nil && (incrementalKeyType == schema.TypeString || incrementalKeyType == schema.TypeUnknown) {
		if _, srcType := resolveSchemaColumn(job.SourceSchema, job.Config.IncrementalKey); srcType == schema.TypeDate || srcType == schema.TypeTimestamp || srcType == schema.TypeTimestampTZ {
			incrementalKeyType = srcType
		}
	}

	if provider, ok := job.Destination.(destination.DeleteInsertIntervalProvider); ok {
		start, end, err := provider.DeleteInsertInterval(ctx, job.Config.DestTable, incrementalKeyType, job.Config.IntervalStart, job.Config.IntervalEnd)
		if err != nil {
			return fmt.Errorf("failed to determine the interval: %w", err)
		}
		cfg := *job.Config
		cfg.IntervalStart, cfg.IntervalEnd = start, end
		job.Config = &cfg
	}

	readOpts := source.ReadOptions{
		IncrementalKey:                  sourceIncrementalKey,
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
		FullRefresh:                     job.Config.FullRefresh,
	}

	filter := &intervalFilter{
		ctx: ctx, key: destinationIncrementalKey, start: job.Config.IntervalStart, end: job.Config.IntervalEnd,
		wholeDays: incrementalKeyType == schema.TypeDate,
	}
	if ut, ok := job.Table.(source.IntervalUnfilteredTable); ok && ut.ReadsIgnoreInterval() &&
		(filter.start != nil || filter.end != nil) {
		job.RowFilter = filter
	}

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	records, err := job.GetRecords(readCtx, readOpts)
	if err != nil {
		return fmt.Errorf("failed to get records: %w", err)
	}

	intervalTracker := NewIntervalTracker(destinationIncrementalKey)
	records = intervalTracker.Wrap(records)

	if job.Tracker != nil {
		records = job.Tracker.Wrap(records)
	}

	if err := job.Destination.WriteParallel(ctx, records, destination.WriteOptions{
		Table:            stagingTable,
		Schema:           job.Schema,
		Parallelism:      job.Config.EffectiveDestinationParallelism(),
		StagingTable:     true,
		StagingBucket:    job.Config.StagingBucket,
		LoaderFileSize:   job.Config.LoaderFileSize,
		LoaderFileFormat: job.Config.LoaderFileFormat,
	}); err != nil {
		cancelRead()
		source.DrainResults(records, streamAbortDrainTimeout)
		return fmt.Errorf("failed to write to staging: %w", err)
	}
	if n := filter.dropped.Load(); n > 0 {
		output.Warnf("Warning: skipped %d rows whose %q is outside --interval-start/--interval-end\n", n, destinationIncrementalKey)
	}

	intervalStart := resolveIntervalBound(job.Config.IntervalStart, intervalTracker.Min)
	intervalEnd := resolveIntervalBound(job.Config.IntervalEnd, intervalTracker.Max)

	if intervalStart == nil || intervalEnd == nil {
		if intervalTracker.Rows > 0 {
			return fmt.Errorf("delete+insert could not derive an interval from incremental key %q (type %s) for %d rows: use a date, timestamp, numeric, or string key with non-null values, or pass --interval-start and --interval-end",
				destinationIncrementalKey, incrementalKeyType, intervalTracker.Rows)
		}
		config.Debug("[DELETE+INSERT] No rows read, skipping delete+insert")
		if !job.Config.KeepStaging {
			if err := job.Destination.DropTable(ctx, stagingTable); err != nil {
				config.Debug("[DELETE+INSERT] Warning: failed to drop staging table: %v", err)
			}
		}
		return nil
	}

	config.Debug("[DELETE+INSERT] Interval: %v to %v", intervalStart, intervalEnd)
	config.Debug("[DELETE+INSERT] Executing delete+insert operation")

	// When the incremental key is DATE, convert timestamp interval bounds to date-only.
	// This prevents type mismatches (e.g., TIMESTAMP vs DATE) in the DELETE query.
	if incrementalKeyType == schema.TypeDate {
		intervalStart = toDateOnly(intervalStart)
		intervalEnd = toDateOnly(intervalEnd)
	}

	if err := job.ApplyEvolution(ctx); err != nil {
		return fmt.Errorf("failed to apply schema evolution: %w", err)
	}

	if err := job.Destination.DeleteInsertTable(ctx, destination.DeleteInsertOptions{
		StagingTable:         stagingTable,
		TargetTable:          job.Config.DestTable,
		IncrementalKey:       destinationIncrementalKey,
		IncrementalKeyType:   incrementalKeyType,
		IntervalStart:        intervalStart,
		IntervalEnd:          intervalEnd,
		Columns:              job.Schema.ColumnNames(),
		PrimaryKeys:          job.Config.PrimaryKeys,
		IncrementalPredicate: job.Config.IncrementalPredicate,
	}); err != nil {
		return fmt.Errorf("failed to delete+insert data: %w", err)
	}

	if !job.Config.KeepStaging {
		if err := job.Destination.DropTable(ctx, stagingTable); err != nil {
			config.Debug("[DELETE+INSERT] Warning: failed to drop staging table: %v", err)
		}
	}

	return nil
}

func resolveSchemaColumn(tableSchema *schema.TableSchema, columnName string) (string, schema.DataType) {
	if tableSchema == nil {
		return columnName, schema.TypeUnknown
	}
	for _, col := range tableSchema.Columns {
		if col.Name == columnName {
			return col.Name, col.DataType
		}
	}
	for _, col := range tableSchema.Columns {
		if strings.EqualFold(col.Name, columnName) {
			return col.Name, col.DataType
		}
	}
	return columnName, schema.TypeUnknown
}

func resolveIntervalBound(userProvided interface{}, autoDetected interface{}) interface{} {
	if !isNilInterface(userProvided) {
		return userProvided
	}
	return autoDetected
}

func isNilInterface(v interface{}) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return rv.IsNil()
	default:
		return false
	}
}

// intervalFilter drops rows whose key is outside [start, end], for tables whose reads ignore the
// interval. Otherwise rows outside the delete window are inserted on every run without being deleted.
type intervalFilter struct {
	ctx        context.Context
	key        string
	start, end *time.Time
	wholeDays  bool
	dropped    atomic.Int64
}

func (f *intervalFilter) Transform(batch arrow.RecordBatch) (arrow.RecordBatch, error) {
	filtered, n, err := filterBatchToInterval(f.ctx, batch, f.key, f.start, f.end, f.wholeDays)
	if err != nil {
		return nil, fmt.Errorf("failed to filter rows to the interval: %w", err)
	}
	f.dropped.Add(n)
	return filtered, nil
}

func (f *intervalFilter) OutputSchema(inputSchema *arrow.Schema) *arrow.Schema {
	return inputSchema
}

func filterBatchToInterval(ctx context.Context, batch arrow.RecordBatch, key string, start, end *time.Time, wholeDays bool) (arrow.RecordBatch, int64, error) {
	idx := -1
	for i := 0; i < int(batch.NumCols()); i++ {
		if batch.ColumnName(i) == key {
			idx = i
			break
		}
	}
	if idx < 0 {
		batch.Retain()
		return batch, 0, nil
	}
	col := batch.Column(idx)
	inInterval := intervalMatcher(col, start, end, wholeDays)
	if inInterval == nil {
		batch.Retain()
		return batch, 0, nil
	}

	mask := array.NewBooleanBuilder(memory.DefaultAllocator)
	defer mask.Release()
	var dropped int64
	for i := 0; i < col.Len(); i++ {
		keep := col.IsNull(i) || inInterval(i)
		if !keep {
			dropped++
		}
		mask.Append(keep)
	}
	if dropped == 0 {
		batch.Retain()
		return batch, 0, nil
	}
	maskArr := mask.NewArray()
	defer maskArr.Release()
	filtered, err := compute.FilterRecordBatch(ctx, batch, maskArr, compute.DefaultFilterOptions())
	if err != nil {
		return nil, 0, err
	}
	return filtered, dropped, nil
}

// intervalMatcher mirrors the DELETE bounds, which follow the written key type: DATE keys compare
// whole days (see toDateOnly), others compare exactly. It returns nil for non-temporal columns.
func intervalMatcher(col arrow.Array, start, end *time.Time, wholeDays bool) func(int) bool {
	var value func(int) time.Time
	switch arr := col.(type) {
	case *array.Timestamp:
		unit := arr.DataType().(*arrow.TimestampType).Unit
		value = func(i int) time.Time { return arr.Value(i).ToTime(unit) }
	case *array.Date32:
		value = func(i int) time.Time { return arr.Value(i).ToTime() }
	case *array.Date64:
		value = func(i int) time.Time { return arr.Value(i).ToTime() }
	default:
		return nil
	}
	day := func(t time.Time) time.Time {
		y, m, d := t.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	if wholeDays {
		inner := value
		value = func(i int) time.Time { return day(inner(i)) }
		if start != nil {
			s := day(*start)
			start = &s
		}
		if end != nil {
			e := day(*end)
			end = &e
		}
	}
	return func(i int) bool {
		t := value(i)
		return (start == nil || !t.Before(*start)) && (end == nil || !t.After(*end))
	}
}

// toDateOnly converts a time.Time interval bound to a date-only string (YYYY-MM-DD)
// so that DATE columns can be compared correctly without timestamp precision issues.
func toDateOnly(v interface{}) interface{} {
	switch val := v.(type) {
	case time.Time:
		return val.Format("2006-01-02")
	case *time.Time:
		if val == nil {
			return nil
		}
		return val.Format("2006-01-02")
	default:
		return v
	}
}
