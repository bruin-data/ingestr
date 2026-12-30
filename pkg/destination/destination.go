package destination

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const ManagedStagingTTL = 24 * time.Hour

type PrepareOptions struct {
	Table                  string
	TargetTable            string // Final destination table when Table is a staging table; used to resolve the target's location.
	Schema                 *schema.TableSchema
	DropFirst              bool
	PrimaryKeys            []string
	DeferredPrimaryKeys    []string // PK columns whose constraint is created after loading.
	PartitionBy            string   // Destination partition specification.
	ClusterBy              []string // Destination clustering or sort columns.
	CDCMode                bool     // If true, make non-PK columns nullable for CDC delete handling.
	CDCKeys                []string // CDC keys kept non-nullable without declaring a table constraint.
	RequirePrimaryKeyMatch bool     // Require the physical target PK to match PrimaryKeys for CDC merge safety.
	ExpiresAfter           time.Duration
	PreserveExistingLayout bool // Leave an existing table's properties, partition spec, and sort order unchanged.
	TableProperties        map[string]string
	OwnershipToken         string
	// Strategy names the write behavior so reverse-ETL destinations can validate the
	// dest-table up front and SQL destinations can skip key constraints on append.
	Strategy string
}

type WriteOptions struct {
	Table       string
	Schema      *schema.TableSchema
	PrimaryKeys []string
	Parallelism int
	// CDCSnapshot guarantees complete snapshot row images with unique keys,
	// without WAL changes, tombstones, or unchanged TOAST markers. Only set
	// for a CDCSnapshotWriter.
	CDCSnapshot bool
	// CDCSnapshotProgress persists a cumulative snapshot cursor only after all
	// preceding rows are committed and query-visible. It must not acknowledge WAL.
	CDCSnapshotProgress func(context.Context, source.CDCStateCommitToken) error
	// CDCSnapshotCommitted reports original Arrow rows and payload bytes from
	// complete pages after they are committed, query-visible, and any covered
	// progress is persisted. Each page is counted once, in its final commit
	// window if it spans windows. Calls are serialized and finish before
	// WriteParallel returns.
	CDCSnapshotCommitted func(context.Context, int64, uint64) error

	// Reverse-ETL fields. Strategy names the write behavior (merge/update/
	// delete/append/replace) so an API destination can pick the right endpoint;
	// RejectMode and WriteNulls carry the RETL write policies. Ignored by SQL
	// destinations. Strings to keep this package free of an internal/config
	// dependency.
	Strategy         string
	RejectMode       string
	WriteNulls       bool
	AtomicCommit     bool
	StagingTable     bool
	StagingBucket    string
	LoaderFileSize   int
	LoaderFileFormat string
	// CommitToken identifies the exact payload in this write. Destinations that
	// support durable token commits use it to make exact replays idempotent.
	CommitToken source.DurableID
	// CDCResumeLSN is the source position made durable by this write. It must
	// become visible atomically with the data commit.
	CDCResumeLSN string
	// SkipCDCResume prevents destinations from inferring a resume cursor from
	// CDC columns. It is used for durable snapshot chunks that are individually
	// idempotent but cannot safely advance the source checkpoint yet.
	SkipCDCResume bool
	// CDCExpectedIncarnation fences a managed CDC write to the physical target
	// that was bound before the source read began.
	CDCExpectedIncarnation string
	// DeduplicatePrimaryKeys requests one output row per configured primary
	// key. IncrementalKey selects the greatest value; arrival order breaks ties.
	DeduplicatePrimaryKeys bool
	IncrementalKey         string
	// AtomicSnapshotAttemptID identifies the logical snapshot attempt. It must
	// remain stable across retries of that attempt.
	AtomicSnapshotAttemptID string

	// PreStaged holds load files written during extract by a PreStager
	// destination. When set, the destination loads these files instead of
	// consuming the records channel (which will be empty).
	PreStaged PreStagedData
}

type Transaction interface {
	Exec(ctx context.Context, sql string, args ...interface{}) error
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// MergeOptions contains parameters for merge operations.
type MergeOptions struct {
	StagingTable string
	TargetTable  string
	PrimaryKeys  []string
	// StagingPrimaryKeysUnique allows destinations to skip per-key staging
	// deduplication when the caller guarantees the effective keys are unique.
	StagingPrimaryKeysUnique bool
	Columns                  []string
	IncrementalKey           string
	IncrementalPredicate     string
	Schema                   *schema.TableSchema
	CommitToken              source.DurableID
	CDCResumeLSN             string
	SkipCDCResume            bool
	// CDCExpectedIncarnation fences a managed CDC merge to the physical target
	// that was bound before the source read began.
	CDCExpectedIncarnation string
	// CDCHardDelete removes rows whose latest change is a delete instead of
	// keeping them as _cdc_deleted tombstones. Only set for destinations that
	// implement CDCHardDeleteCapable.
	CDCHardDelete bool
	// CDCSnapshot guarantees full snapshot row images without WAL or unchanged
	// TOAST markers. The optional range contains every staged key.
	CDCSnapshot      bool
	CDCSnapshotRange *CDCSnapshotRange
	// CDCRunCertified reports that this run durably certified the table's
	// managed CDC state. A later run then replays from that certificate, so a
	// merge interrupted between statements is repaired by keyed replay and
	// may span several statements.
	CDCRunCertified bool
	Parallelism     int
	// TargetEmpty reports that the caller just created the target, so
	// destinations may insert the deduplicated rows without matching.
	TargetEmpty bool
}

// CDCSnapshotRange describes (After, Last] in PrimaryKeys order.
type CDCSnapshotRange struct {
	After []string
	Last  []string
}

type CDCAtomicTableMerge struct {
	Options  MergeOptions
	Truncate bool
}

type CDCMultiTableAtomicMerger interface {
	MergeCDCTablesAtomically(ctx context.Context, merges []CDCAtomicTableMerge) error
}

// TruncateInsertFromStagingOptions configures an atomic replacement from a
// populated staging table into an existing target table.
type TruncateInsertFromStagingOptions struct {
	StagingTable             string
	TargetTable              string
	PrimaryKeys              []string
	StagingPrimaryKeysUnique bool
	Columns                  []string
	IncrementalKey           string
}

// InsertFromStagingOptions configures a keyless insert from a populated
// staging table into an empty destination table.
type InsertFromStagingOptions struct {
	StagingTable string
	TargetTable  string
	Columns      []string
}

// DeleteInsertOptions contains parameters for delete+insert operations.
type DeleteInsertOptions struct {
	StagingTable       string
	TargetTable        string
	IncrementalKey     string
	IncrementalKeyType schema.DataType
	IntervalStart      interface{}
	IntervalEnd        interface{}
	Columns            []string
	PrimaryKeys        []string
	// IncrementalPredicate narrows the DELETE to target rows that also match
	// it; the target is aliased like the merge target (t or target).
	IncrementalPredicate string
	// Scope narrows the DELETE to the entities present in the staging table.
	Scope *source.DeleteScope
}

// ErrStagingRetained marks a SwapTable error after which the staging table may hold the only complete
// copy of the new rows. The error names the table, and the caller must not drop it.
var ErrStagingRetained = errors.New("staging table retained")

type SwapOptions struct {
	StagingTable                  string
	TargetTable                   string
	PrimaryKeys                   []string
	IncrementalKey                string
	Schema                        *schema.TableSchema
	CDCExpectedIncarnation        string
	CDCExpectedStagingIncarnation string
	CDCExpectedResultIncarnation  string
}

// SCD2Options contains parameters for SCD2 (Slowly Changing Dimensions Type 2) operations.
type SCD2Options struct {
	StagingTable   string
	TargetTable    string
	PrimaryKeys    []string
	Columns        []string  // All original columns (excluding SCD columns)
	IncrementalKey string    // Optional: for optimization (skip soft-delete if set)
	Timestamp      time.Time // Single timestamp for the entire operation (used for _scd_valid_from and _scd_valid_to)
	Schema         *schema.TableSchema
}

type Destination interface {
	Schemes() []string
	Connect(ctx context.Context, uri string) error
	Close(ctx context.Context) error
	PrepareTable(ctx context.Context, opts PrepareOptions) error
	Write(ctx context.Context, records <-chan source.RecordBatchResult, opts WriteOptions) error
	WriteParallel(ctx context.Context, records <-chan source.RecordBatchResult, opts WriteOptions) error
	SwapTable(ctx context.Context, opts SwapOptions) error
	MergeTable(ctx context.Context, opts MergeOptions) error
	DeleteInsertTable(ctx context.Context, opts DeleteInsertOptions) error
	SCD2Table(ctx context.Context, opts SCD2Options) error
	DropTable(ctx context.Context, table string) error
	Exec(ctx context.Context, sql string, args ...interface{}) error
	BeginTransaction(ctx context.Context) (Transaction, error)

	// GetTableSchema returns the current schema of a table, or nil if table doesn't exist.
	GetTableSchema(ctx context.Context, table string) (*schema.TableSchema, error)

	// GetScheme returns the primary URI scheme for this destination (for dialect lookup).
	GetScheme() string

	// Strategy support methods
	SupportsReplaceStrategy() bool
	SupportsAppendStrategy() bool
	SupportsMergeStrategy() bool
	SupportsDeleteInsertStrategy() bool
	SupportsSCD2Strategy() bool

	// SupportsAtomicSwap returns true if the destination supports atomic table swaps.
	// If false, the replace strategy will skip staging and write directly to the target.
	SupportsAtomicSwap() bool
}

// ReverseETLDestination marks a destination that writes into an external API
// rather than a SQL store. Implementing it enables the reverse-ETL write
// policies (WriteOptions.RejectMode, WriteOptions.WriteNulls), rename-only
// --columns, and the update/delete strategies. SQL destinations don't
// implement it, so those features fail fast there.
type ReverseETLDestination interface {
	Destination
	IsReverseETL()
}

// IsReverseETL reports whether a destination is a reverse-ETL target.
func IsReverseETL(d Destination) bool {
	_, ok := d.(ReverseETLDestination)
	return ok
}

// VerbatimColumnsDestination is implemented by a reverse-ETL destination whose
// mixed-case field names (Salesforce FirstName) break under snake_case naming.
type VerbatimColumnsDestination interface {
	Destination
	RequiresVerbatimColumns()
}

// RequiresVerbatimColumns reports whether source column names must reach the
// destination unnormalized.
func RequiresVerbatimColumns(d Destination) bool {
	_, ok := d.(VerbatimColumnsDestination)
	return ok
}

// ExplicitStrategyDestination is implemented by a destination whose default
// write strategy would be destructive (e.g. HubSpot's replace mirrors and
// archives records not in the source). Such a destination must not inherit the
// framework's default strategy silently; the run requires an explicit
// --incremental-strategy. Destinations with a safe default do not implement it.
type ExplicitStrategyDestination interface {
	RequiresExplicitStrategy()
}

// RequiresExplicitStrategy reports whether the destination demands an explicit
// --incremental-strategy rather than inheriting the framework default.
func RequiresExplicitStrategy(d Destination) bool {
	_, ok := d.(ExplicitStrategyDestination)
	return ok
}

// FixedStrategyDestination is implemented by destinations whose tables each
// accept a single strategy; FixedStrategy returns it, or "" when the table has none.
type FixedStrategyDestination interface {
	FixedStrategy(table string) string
}

// IncrementalPredicateSupport is implemented by destinations whose MergeTable
// honors MergeOptions.IncrementalPredicate; others silently ignore it, so the
// pipeline rejects the flag for them.
type IncrementalPredicateSupport interface {
	SupportsIncrementalPredicate() bool
}

// DeleteInsertChecker is implemented by destinations that support delete+insert
// for some tables only. The strategy calls it before it changes anything.
type DeleteInsertChecker interface {
	CheckDeleteInsert(ctx context.Context, opts DeleteInsertCheckOptions) error
}

// DeleteInsertCheckOptions describes a planned delete+insert. TargetTable may
// not exist yet. StagingTable is free to use, the strategy recreates it.
type DeleteInsertCheckOptions struct {
	StagingTable   string
	TargetTable    string
	IncrementalKey string
	Schema         *schema.TableSchema
	Scope          *source.DeleteScope
}

// DeleteInsertScopeSupport is implemented by destinations whose
// DeleteInsertTable honors DeleteInsertOptions.Scope. The others would delete
// rows outside the scope, so scoped tables are merged there.
type DeleteInsertScopeSupport interface {
	SupportsDeleteInsertScope() bool
}

func SupportsDeleteInsertScope(d Destination) bool {
	sup, ok := d.(DeleteInsertScopeSupport)
	return ok && d.SupportsDeleteInsertStrategy() && sup.SupportsDeleteInsertScope()
}

// DeleteInsertPredicateSupport is implemented by destinations whose
// DeleteInsertTable honors DeleteInsertOptions.IncrementalPredicate.
type DeleteInsertPredicateSupport interface {
	SupportsDeleteInsertPredicate() bool
}

func SupportsDeleteInsertPredicate(d Destination) bool {
	sup, ok := d.(DeleteInsertPredicateSupport)
	return ok && sup.SupportsDeleteInsertPredicate()
}

// IntervalDeleteSQL builds the delete+insert DELETE for dialects that accept
// `DELETE FROM table AS alias`. The alias is only introduced with a predicate,
// so the unfiltered statement stays unchanged.
func IntervalDeleteSQL(quotedTable, alias, quotedKey, lower, upper, predicate string) string {
	if strings.TrimSpace(predicate) == "" {
		return fmt.Sprintf("DELETE FROM %s WHERE %s >= %s AND %s <= %s", quotedTable, quotedKey, lower, quotedKey, upper)
	}
	return fmt.Sprintf("DELETE FROM %s AS %s WHERE %s", quotedTable, alias, IntervalDeleteCondition(alias, quotedKey, lower, upper, predicate))
}

// IntervalDeleteCondition is the WHERE clause of IntervalDeleteSQL, for
// dialects that need a different DELETE head to alias the target.
func IntervalDeleteCondition(alias, quotedKey, lower, upper, predicate string) string {
	if strings.TrimSpace(predicate) == "" {
		return fmt.Sprintf("%s >= %s AND %s <= %s", quotedKey, lower, quotedKey, upper)
	}
	return MergeJoinCondition(fmt.Sprintf("%s.%s >= %s AND %s.%s <= %s", alias, quotedKey, lower, alias, quotedKey, upper), predicate)
}

// DeletePredicate combines Scope and IncrementalPredicate into one condition on
// the target, which is empty if neither is set. alias is empty for dialects
// that can't alias the target. Set rowValues for dialects that accept
// (a, b) IN (SELECT a, b ...); the others need an alias. castLOB is the format of
// a cast to a comparable string, for dialects that may store strings as LOBs.
func (o DeleteInsertOptions) DeletePredicate(alias, quotedStaging string, quote func(string) string, rowValues bool, castLOB string) string {
	if o.Scope == nil {
		return o.IncrementalPredicate
	}
	target := func(column string) string {
		if alias == "" {
			return quote(column)
		}
		return alias + "." + quote(column)
	}
	staged := func(columns []string) string {
		left, right, equal := make([]string, len(columns)), make([]string, len(columns)), make([]string, len(columns))
		for i, column := range columns {
			// Qualified, or a column missing from staging would resolve to the target's and match every row.
			left[i], right[i] = target(column), "ingestr_staged."+quote(column)
			if castLOB != "" {
				left[i], right[i] = fmt.Sprintf(castLOB, left[i]), fmt.Sprintf(castLOB, right[i])
			}
			equal[i] = right[i] + " = " + left[i]
		}
		switch {
		case len(columns) == 1:
			return fmt.Sprintf("%s IN (SELECT %s FROM %s ingestr_staged)", left[0], right[0], quotedStaging)
		case rowValues:
			return fmt.Sprintf("(%s) IN (SELECT %s FROM %s ingestr_staged)", strings.Join(left, ", "), strings.Join(right, ", "), quotedStaging)
		default:
			return fmt.Sprintf("EXISTS (SELECT 1 FROM %s ingestr_staged WHERE %s)", quotedStaging, strings.Join(equal, " AND "))
		}
	}
	scope := staged(o.Scope.Columns)
	if len(o.Scope.FallbackColumns) > 0 {
		scope = fmt.Sprintf("(%s OR (%s IS NULL AND %s))", scope, target(o.Scope.Columns[0]), staged(o.Scope.FallbackColumns))
	}
	return MergeJoinCondition(scope, o.IncrementalPredicate)
}

func MergeJoinCondition(condition, incrementalPredicate string) string {
	predicate := strings.TrimSpace(incrementalPredicate)
	if predicate == "" {
		return condition
	}
	return condition + " AND (" + predicate + ")"
}

// SchemaEvolutionColumnNormalizer lets a destination compare logical source
// types using the canonical types it can recover from its physical schema.
type SchemaEvolutionColumnNormalizer interface {
	NormalizeSchemaEvolutionColumn(schema.Column) schema.Column
}

// SchemaEvolutionSourceColumnNormalizer resolves unspecified source metadata
// against an existing destination column before comparing their types.
type SchemaEvolutionSourceColumnNormalizer interface {
	NormalizeSchemaEvolutionSourceColumn(source, dest schema.Column) schema.Column
}

// GeneratedColumnsProvider lists columns the destination computes itself, so
// schema evolution neither adds nor writes them.
type GeneratedColumnsProvider interface {
	GeneratedColumns(ctx context.Context, table string) ([]string, error)
}

// WithoutGeneratedColumns drops source columns that the destination table generates.
func WithoutGeneratedColumns(ctx context.Context, dest Destination, table string, s *schema.TableSchema) (*schema.TableSchema, error) {
	provider, ok := dest.(GeneratedColumnsProvider)
	if !ok || s == nil {
		return s, nil
	}
	names, err := provider.GeneratedColumns(ctx, table)
	if err != nil || len(names) == 0 {
		return s, err
	}
	filtered := *s
	filtered.Columns = slices.DeleteFunc(slices.Clone(s.Columns), func(c schema.Column) bool {
		return slices.Contains(names, c.Name)
	})
	return &filtered, nil
}

// DecimalPrecisionLimiter reports the widest decimal precision a destination can store,
// so schema evolution trims extra scale instead of widening past it.
type DecimalPrecisionLimiter interface {
	MaxDecimalPrecision() int
}

// CheckDecimalPrecision fails before table creation when a decimal column is wider than
// the destination stores, naming the column and the --columns setting that loads it.
func CheckDecimalPrecision(tableSchema *schema.TableSchema, maxPrecision int, destinationName string) error {
	for _, col := range tableSchema.Columns {
		isDecimal := col.DataType == schema.TypeDecimal || (col.DataType == schema.TypeArray && col.ArrayType == schema.TypeDecimal)
		if !isDecimal || col.Precision <= maxPrecision {
			continue
		}
		prefix := fmt.Sprintf("column %q is DECIMAL(%d,%d), but %s stores at most %d digits", col.Name, col.Precision, col.Scale, destinationName, maxPrecision)
		// A decimal override replaces the whole list for most sources, so arrays only get the string fix.
		if col.DataType == schema.TypeArray {
			return fmt.Errorf("%s; use --columns \"%s:string\" to load it", prefix, col.Name)
		}
		return fmt.Errorf("%s; use --columns \"%s:decimal(%d,%d)\" to load it with fewer digits, or --columns \"%s:string\" to keep every digit",
			prefix, col.Name, maxPrecision, min(col.Scale, 9), col.Name)
	}
	return nil
}

// TableWriteConfig contains per-table write configuration for multi-table writes.
type TableWriteConfig struct {
	DestTable              string
	Schema                 *schema.TableSchema
	PrimaryKeys            []string
	DeduplicatePrimaryKeys bool
	IncrementalKey         string
	SkipCDCResume          bool
	CDCExpectedIncarnation string
}

// MultiTableWriteOptions configures multi-table write behavior.
type MultiTableWriteOptions struct {
	TableConfigs     map[string]TableWriteConfig // source table name → config
	Parallelism      int                         // concurrent writers per table
	StagingTable     bool
	StagingBucket    string
	LoaderFileSize   int
	LoaderFileFormat string
	// CancelSource stops the producer when a per-table writer fails. The writer
	// drains records after invoking it so producer-owned resources can unwind.
	CancelSource context.CancelFunc
	// TableWriter overrides the destination's per-table write path. Its boolean
	// result reports whether it applied at least one source truncate boundary.
	TableWriter func(context.Context, string, <-chan source.RecordBatchResult, WriteOptions) (bool, error)
}

// CDCResumeProvider is an optional interface that destinations can implement
// to support CDC resume functionality. If implemented, the pipeline will query
// the destination for its latest durable CDC position.
type CDCResumeProvider interface {
	// GetMaxCDCLSN returns the latest durable CDC cursor, or an empty string if
	// no CDC data or checkpoint has committed.
	GetMaxCDCLSN(ctx context.Context, table string) (string, error)
}

const CDCStateStatusComplete = "complete"

// CDCStateEntry is one append-only event from the shared destination CDC state
// table. Consumers reduce entries by source table, state kind, and generation.
type CDCStateEntry struct {
	EventID          string
	SourceTable      string
	DestinationTable string
	StateKind        string
	Generation       int64
	Status           string
	Position         string
	RecordedAt       time.Time
}

// CDCStateTablePreparer allows an append-only state log to use a native layout
// without requiring the logical event identity to fit a physical primary key.
type CDCStateTablePreparer interface {
	PrepareCDCStateTable(ctx context.Context, table string, tableSchema *schema.TableSchema) error
}

// CDCStateReader loads all state events for one logical connector from the
// destination's shared managed-state table.
type CDCStateReader interface {
	LoadCDCState(ctx context.Context, table, connectorID string) ([]CDCStateEntry, error)
}

// CDCStateFence identifies every run sentinel at a connector's latest run
// generation. Multiple event IDs mean ownership of that generation conflicts.
type CDCStateFence struct {
	Generation  int64
	RunEventIDs []string
}

// CDCStateFenceReader loads only the latest-generation run sentinels needed to
// fence checkpoint writes, without scanning snapshot or checkpoint events.
type CDCStateFenceReader interface {
	LoadCDCStateFence(ctx context.Context, table, connectorID string) (CDCStateFence, error)
}

// CDCStateWriter persists CDC state using destination-specific durability
// guarantees that may be stronger than ordinary data writes.
type CDCStateWriter interface {
	WriteCDCState(ctx context.Context, records <-chan source.RecordBatchResult, opts WriteOptions) error
}

// CDCStatePositionMigrator widens state tables created by older releases whose
// position column was bounded too narrowly for every supported CDC cursor.
type CDCStatePositionMigrator interface {
	EnsureCDCStatePositionColumn(ctx context.Context, table string) error
}

type CDCTargetClaim struct {
	DestinationTable string
	ConnectorID      string
	SourceTable      string
}

func (c CDCTargetClaim) OwnerID() (string, error) {
	if c.ConnectorID == "" || c.SourceTable == "" {
		return "", fmt.Errorf("CDC target claim requires non-empty connector and source table identifiers")
	}
	return CDCTargetOwnerID(c.ConnectorID, c.SourceTable), nil
}

func CDCTargetOwnerID(connectorID, sourceTable string) string {
	sum := sha256.Sum256([]byte(connectorID + "\x00" + sourceTable))
	return hex.EncodeToString(sum[:])
}

// CDCTargetKey encodes identifier components without collisions between dots
// inside quoted identifiers and qualification separators.
func CDCTargetKey(components ...string) string {
	var key strings.Builder
	for _, component := range components {
		encoded := hex.EncodeToString([]byte(component))
		key.WriteString(strconv.Itoa(len(encoded)))
		key.WriteByte(':')
		key.WriteString(encoded)
	}
	return key.String()
}

func CDCTargetKeyDigest(components ...string) string {
	sum := sha256.Sum256([]byte(CDCTargetKey(components...)))
	return hex.EncodeToString(sum[:])
}

// CDCTargetClaimer durably assigns one canonical destination table to one CDC
// connector. Claims are permanent, idempotent for the current owner, and must
// atomically reject a different connector even across concurrent processes.
type CDCTargetClaimer interface {
	ClaimCDCTarget(ctx context.Context, claimTable string, claim CDCTargetClaim) error
}

// CDCLateTargetClaimPreparer atomically reserves an absent CDC target and
// creates it empty. If the target already exists or the reservation conflicts,
// neither the target nor its claim may be changed.
type CDCLateTargetClaimPreparer interface {
	ClaimAndPrepareEmptyCDCTarget(ctx context.Context, claimTable string, claim CDCTargetClaim, opts PrepareOptions) (incarnation string, err error)
}

// CDCConditionalTruncater empties a CDC target only when its current physical
// identity is exactly the expected incarnation. The comparison and truncate
// must be protected by one destination-level transaction or lock.
type CDCConditionalTruncater interface {
	TruncateCDCTableIfIncarnation(ctx context.Context, table, expectedIncarnation string) error
}

// CDCConditionalMergeCapable advertises that MergeTable enforces
// MergeOptions.CDCExpectedIncarnation in the same transaction as target DML.
type CDCConditionalMergeCapable interface {
	SupportsCDCConditionalMerge() bool
}

// ManagedCDCRunLeaser serializes all target mutations for one managed CDC
// connector and reports loss through the standard connector lease guard.
type ManagedCDCRunLeaser interface {
	AcquireManagedCDCRunLease(ctx context.Context, connectorID string) (source.ConnectorLease, error)
}

// SerializedCDCRunsRequired is implemented by destinations whose primary-key
// constraints do not prevent concurrent CDC merges from inserting the same
// previously absent key.
type SerializedCDCRunsRequired interface {
	RequiresSerializedCDCRuns() bool
}

// CDCConditionalSwapCapable advertises that SwapTable enforces both expected
// target and staging incarnations in the same atomic operation that replaces
// the target.
type CDCConditionalSwapCapable interface {
	SupportsCDCConditionalSwap() bool
}

// CDCConditionalSwapPlanner derives the physical staging incarnation checked
// by SwapTable and the incarnation that same physical table will have under
// the target name after the atomic rename.
type CDCConditionalSwapPlanner interface {
	CDCConditionalSwapIncarnations(ctx context.Context, targetTable, stagingTable string) (stagingIncarnation, resultIncarnation string, err error)
}

// CDCTargetIncarnationInitializer establishes destination-specific physical
// identity metadata after a target claim succeeds. It must not be called while
// validating an unclaimed target.
type CDCTargetIncarnationInitializer interface {
	EnsureCDCTargetIncarnation(ctx context.Context, table string) (incarnation string, exists bool, err error)
}

// CDCTargetIdentityProvider resolves a configured target to the destination's
// canonical physical namespace. Managed CDC uses it to distinguish unqualified
// targets that resolve differently under different connection identities.
type CDCTargetIdentityProvider interface {
	CanonicalCDCTarget(ctx context.Context, table string) (string, error)
}

// CDCTargetIncarnationProvider returns an opaque identity for the current
// physical table. The identity must change when the table is dropped,
// recreated, or otherwise replaced outside the CDC run.
type CDCTargetIncarnationProvider interface {
	CDCTargetIncarnation(ctx context.Context, table string) (incarnation string, exists bool, err error)
}

// ManagedCDCStateValidator checks destination-specific durability requirements
// before a managed CDC run acquires a lease or mutates destination state.
type ManagedCDCStateValidator interface {
	ValidateManagedCDCState() error
}

// ManagedCDCTargetValidator checks requirements that depend on the resolved
// destination table, such as a database-scoped SQL compatibility level.
type ManagedCDCTargetValidator interface {
	ValidateManagedCDCTarget(ctx context.Context, table string) error
}

// CDCStatePruner removes superseded events belonging to one connector. State
// managers append replacement events before pruning, so cleanup is retryable
// and never participates in the durability decision for a checkpoint.
type CDCStatePruner interface {
	DeleteCDCStateEvents(ctx context.Context, table, connectorID string, eventIDs []string) error
}

// CDCStatePruneBatchSizer advertises how many exact event IDs a destination
// can accept in one state-pruning phase. Implementations may chunk internally.
type CDCStatePruneBatchSizer interface {
	CDCStatePruneBatchSize() int
}

// DurableCommitTokenWriter is an optional interface for destinations that can
// durably record a source flush token without changing table rows. Streaming
// uses it when a source position advances during an otherwise empty flush.
type DurableCommitTokenWriter interface {
	CommitWriteToken(ctx context.Context, table string, commitToken source.DurableID, cdcResumeLSN string) error
}

// IdempotentCommitTokenWriter is implemented by destinations whose row-write
// path atomically records WriteOptions.CommitToken and skips the rows when the
// same token is retried. Keyless CDC streaming requires this because it has no
// row identity with which to deduplicate a replayed transaction.
type IdempotentCommitTokenWriter interface {
	SupportsIdempotentCommitTokenWrites() bool
}

// AtomicSnapshotOptions describes a streamed source snapshot whose pages must
// remain hidden until its final durable source position is available.
type AtomicSnapshotOptions struct {
	Table         string
	Schema        *schema.TableSchema
	TargetSchema  *schema.TableSchema
	PrimaryKeys   []string
	PartitionBy   string
	ClusterBy     []string
	Parallelism   int
	CommitToken   source.DurableID
	CDCResumeLSN  string
	SkipCDCResume bool
	// CDCExpectedIncarnation fences publication to the physical target that was
	// bound before the source snapshot began.
	CDCExpectedIncarnation string
	// AttemptID must be non-empty and stable across every retry of one logical
	// snapshot. A new logical snapshot must use a new value.
	AttemptID string
}

// AtomicSnapshotPublisher is implemented by destinations that can durably
// stage snapshot pages and publish the completed snapshot in one table commit.
// It does not provide atomic publication across multiple destination tables.
// Streaming falls back to its historical truncate-and-page behavior when this
// interface is not implemented. Begin, write, and publish must be idempotent for
// one AttemptID. Once publication becomes durable, retrying publish for that
// AttemptID must report success without duplicating rows or replacing a newer
// attempt, including when the original success response was lost.
type AtomicSnapshotPublisher interface {
	BeginAtomicSnapshot(ctx context.Context, opts AtomicSnapshotOptions) error
	EvolveAtomicSnapshot(ctx context.Context, opts AtomicSnapshotOptions) error
	WriteAtomicSnapshot(ctx context.Context, records <-chan source.RecordBatchResult, opts WriteOptions) error
	PublishAtomicSnapshot(ctx context.Context, opts AtomicSnapshotOptions) error
}

// AtomicSnapshotAborter reclaims an owned snapshot stage only when the caller
// knows publication was never attempted. It is separate from
// AtomicSnapshotPublisher so existing publishers remain compatible.
type AtomicSnapshotAborter interface {
	AbortAtomicSnapshot(ctx context.Context, opts AtomicSnapshotOptions) error
}

type OwnedTableDropper interface {
	DropTableIfOwned(ctx context.Context, table, ownershipToken string) error
}

// ConnectionChecker is an optional end-to-end connection check. Unlike
// Connect, it verifies that the destination can create, write, read, and clean
// up data using the configured credentials and storage.
type ConnectionChecker interface {
	CheckConnection(ctx context.Context) error
}

// CDCMergeAware is an optional interface that destinations can implement
// to indicate they handle CDC deletes during merge operations.
type CDCMergeAware interface {
	SupportsCDCMerge() bool
}

// CDCHardDeleteCapable advertises that the CDC merge honors
// MergeOptions.CDCHardDelete, and CDCRetireOptions.HardDelete when the
// destination also soft-replaces snapshots.
type CDCHardDeleteCapable interface {
	SupportsCDCHardDelete() bool
}

func SupportsCDCHardDelete(dest Destination) bool {
	capable, ok := dest.(CDCHardDeleteCapable)
	return ok && capable.SupportsCDCHardDelete()
}

// AtomicCommitWriter is an optional interface for destinations that can make a
// write atomically visible after the write phase completes.
type AtomicCommitWriter interface {
	SupportsAtomicCommitWrites() bool
}

// DirectReplaceDeduplicator is implemented by destinations that can collapse
// duplicate primary keys as part of a direct replace write. Destinations must
// not opt in unless the deduplication and data replacement commit atomically.
type DirectReplaceDeduplicator interface {
	SupportsDirectReplaceDeduplication() bool
}

// MultiTableNamer is an optional interface for destinations that need full
// control over multi-table destination naming (e.g. BigQuery, which keys off the
// connection dataset). Destinations without it use DefaultMultiTableName.
type MultiTableNamer interface {
	DestTableName(destSchema, sourceTable string) string
}

// DefaultMultiTableName builds the destination table name for a multi-table
// source table on destinations that don't implement MultiTableNamer.
//
// When a destination schema is configured, all tables are funneled into it and
// any source-schema qualifier is flattened into the table name
// ("dbo.orders" -> "<destSchema>.dbo_orders"), yielding an unambiguous two-part
// name. Without a destination schema the source name is mirrored verbatim
// ("dbo.orders" -> "dbo.orders"), recreating the source's schema layout on the
// destination. Flattening matters because a name like "<destSchema>.dbo.orders"
// is otherwise indistinguishable from a catalog.schema.table reference.
func DefaultMultiTableName(destSchema, sourceTable string) string {
	if destSchema == "" {
		return sourceTable
	}
	return destSchema + "." + strings.ReplaceAll(sourceTable, ".", "_")
}

// ReplaceFinalizer is an optional interface for destinations that write a replace
// directly into the target and complete it, such as by removing the previous data,
// only once the strategy knows every row was written.
type ReplaceFinalizer interface {
	FinalizeReplace(ctx context.Context, table string) error
}

// ExactRowCountWaiter is an optional interface for destinations that can
// verify when a table has become query-consistent at an exact row count.
type ExactRowCountWaiter interface {
	WaitForExactRowCount(ctx context.Context, table string, expectedRows int64) error
}

// StagingTableLister lists the tables in a staging schema whose names start
// with prefix, so the strategy can drop staging tables a crashed run left
// behind.
type StagingTableLister interface {
	ListStagingTables(ctx context.Context, schema, prefix string) ([]string, error)
}

// TruncateCapable is an optional interface for destinations that can empty a
// table in place without dropping it. In-place replace implementations use it
// so dependent objects (views, grants, foreign keys) survive the reload.
type TruncateCapable interface {
	TruncateTable(ctx context.Context, table string) error
}

// CDCTruncateCapable empties a CDC target without replacing its physical table
// identity. Native TRUNCATE implementations may otherwise use drop/create.
type CDCTruncateCapable interface {
	TruncateCDCTable(ctx context.Context, table string) error
}

// AtomicTruncateInsertWriter replaces all table rows in one destination
// commit. Strategies prefer it over a separate truncate followed by writes so
// readers never observe an empty or partially reloaded target.
type AtomicTruncateInsertWriter interface {
	TruncateInsertRecords(ctx context.Context, records <-chan source.RecordBatchResult, opts WriteOptions) error
}

// AtomicTruncateInsertStagingWriter replaces all target rows from a populated
// staging table in one destination transaction.
type AtomicTruncateInsertStagingWriter interface {
	TruncateInsertFromStaging(ctx context.Context, opts TruncateInsertFromStagingOptions) error
}

// StagingTableInserter copies rows from a staging table into an empty target.
// In-place replace implementations use this for keyless loads after the complete
// source result has landed in staging.
type StagingTableInserter interface {
	InsertFromStaging(ctx context.Context, opts InsertFromStagingOptions) error
}

// PreparedStagingTableWrite executes a staging write that was validated before
// the target table was truncated.
type PreparedStagingTableWrite interface {
	Execute(ctx context.Context) error
}

// StagingTableInsertPreparer validates and prepares a staging insert before a
// non-atomic in-place replacement starts.
type StagingTableInsertPreparer interface {
	PrepareInsertFromStaging(ctx context.Context, opts InsertFromStagingOptions) (PreparedStagingTableWrite, error)
}

// StagingTableMergePreparer validates and prepares a staging merge before a
// non-atomic in-place replacement starts.
type StagingTableMergePreparer interface {
	PrepareMergeTable(ctx context.Context, opts MergeOptions) (PreparedStagingTableWrite, error)
}

// AtomicTruncateInsertSchemaEvolver marks an atomic in-place replacement writer that
// commits supported schema evolution and the replacement rows together.
type AtomicTruncateInsertSchemaEvolver interface {
	EvolvesTruncateInsertSchemaAtomically() bool
}

// ConcurrentFlusher is an optional interface for destinations whose
// write+merge cycles for *different* tables can safely run concurrently
// (connection-pool backed databases, where each cycle uses its own
// connections and transactions). The streaming flush loop uses it to merge
// multiple tables in parallel instead of sequentially. Destinations without
// it — or returning a value < 2 — are flushed one table at a time.
type ConcurrentFlusher interface {
	MaxConcurrentFlushes() int
}

// DirectMergeWriter atomically merges record batches into a target without a
// remote staging-table write/read round trip.
type DirectMergeWriter interface {
	MergeRecords(ctx context.Context, records <-chan source.RecordBatchResult, writeOpts WriteOptions, mergeOpts MergeOptions) error
}

// ReplaceStagingPlacement declares the default schema placement for replace
// staging tables.
type ReplaceStagingPlacement string

const (
	// ReplaceStagingManagedSchema stages in a destination-managed schema such as
	// _bruin_staging.
	ReplaceStagingManagedSchema ReplaceStagingPlacement = "managed_schema"
	// ReplaceStagingTargetSchema stages in the target table's schema by default.
	ReplaceStagingTargetSchema ReplaceStagingPlacement = "target_schema"
)

// ReplaceStagingPolicy declares how replace should choose staging table names
// for a destination.
type ReplaceStagingPolicy struct {
	DefaultPlacement     ReplaceStagingPlacement
	DefaultManagedSchema string
	DefaultTargetSchema  string
}

// ReplaceStagingPolicyProvider lets a destination declare where replace
// staging tables should live while keeping strategy orchestration generic.
type ReplaceStagingPolicyProvider interface {
	ReplaceStagingPolicy() ReplaceStagingPolicy
}

// PageSizeProvider lets a destination replace the default page size (rows per
// source batch) when the user did not set one.
type PageSizeProvider interface {
	DefaultPageSize() int
}

// ReplaceStagingPrimaryKeyDeferrer lets a destination bulk-load a known-unique
// replace staging table before creating its primary key during the swap.
type ReplaceStagingPrimaryKeyDeferrer interface {
	DeferReplaceStagingPrimaryKey() bool
	DeferredReplaceStagingParallelism() int
}

// ManagedStagingPolicyProvider lets a destination declare where strategy-owned
// staging tables should live when the user did not configure a staging dataset.
type ManagedStagingPolicyProvider interface {
	ManagedStagingPolicy() ReplaceStagingPolicy
}

// ManagedCDCStateCatalogProvider supplies the connected catalog/project when
// a CDC state table has no target anchor from which to derive one.
type ManagedCDCStateCatalogProvider interface {
	ManagedCDCStateCatalog() string
}
