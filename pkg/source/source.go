package source

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
)

var ErrConnectorLeaseLost = errors.New("connector lease lost")

type connectorLeaseGuardKey struct{}

// ConnectorLeaseGuard keeps connector ownership observable independently of
// context cancellation. This matters during graceful shutdown, where the run
// context is already cancelled but a detached final flush is still allowed.
type ConnectorLeaseGuard struct {
	lease ConnectorLease
}

func NewConnectorLeaseGuard(lease ConnectorLease) *ConnectorLeaseGuard {
	return &ConnectorLeaseGuard{lease: lease}
}

func (g *ConnectorLeaseGuard) Done() <-chan struct{} {
	if g == nil || g.lease == nil {
		return nil
	}
	return g.lease.Done()
}

func (g *ConnectorLeaseGuard) Err() error {
	if g == nil || g.lease == nil {
		return nil
	}
	select {
	case <-g.lease.Done():
		cause := g.lease.Err()
		if cause == nil {
			cause = errors.New("connector lease was lost")
		}
		if errors.Is(cause, ErrConnectorLeaseLost) {
			return cause
		}
		return errors.Join(ErrConnectorLeaseLost, cause)
	default:
		return nil
	}
}

func WithConnectorLeaseGuard(ctx context.Context, guard *ConnectorLeaseGuard) context.Context {
	return context.WithValue(ctx, connectorLeaseGuardKey{}, guard)
}

func ConnectorLeaseGuardFromContext(ctx context.Context) *ConnectorLeaseGuard {
	guard, _ := ctx.Value(connectorLeaseGuardKey{}).(*ConnectorLeaseGuard)
	return guard
}

func ConnectorLeaseLoss(ctx context.Context) error {
	if guard := ConnectorLeaseGuardFromContext(ctx); guard != nil {
		if err := guard.Err(); err != nil {
			return err
		}
	}
	if cause := context.Cause(ctx); errors.Is(cause, ErrConnectorLeaseLost) {
		return cause
	}
	return nil
}

// WithoutCancelWithConnectorLease detaches ordinary cancellation while
// retaining values and connector fencing. The returned context is cancelled
// immediately if ownership is lost.
func WithoutCancelWithConnectorLease(ctx context.Context) (context.Context, context.CancelFunc) {
	detached := context.WithoutCancel(ctx)
	guard := ConnectorLeaseGuardFromContext(ctx)
	if guard == nil {
		return context.WithCancel(detached)
	}
	guarded, cancel := context.WithCancelCause(detached)
	go func() {
		select {
		case <-guard.Done():
			cancel(guard.Err())
		case <-guarded.Done():
		}
	}()
	return guarded, func() {
		cancel(context.Canceled)
	}
}

type ReadOptions struct {
	IncrementalKey                  string
	IncrementalKeyDataType          schema.DataType
	IntervalStart                   *time.Time
	IntervalEnd                     *time.Time
	ExtractPartitionBy              string
	ExtractPartitionInterval        time.Duration
	ExtractPartitionNumericInterval int64
	ExtractPartitionAuto            bool
	ExtractPartitionStart           *time.Time
	ExtractPartitionEnd             *time.Time
	ExtractPartitionNumericStart    *int64
	ExtractPartitionNumericEnd      *int64
	ExtractPartitionEndInclusive    bool
	ExtractPartitionIsNull          bool
	ExtractPartitionKind            ExtractPartitionKind
	ExtractPartitionDataType        schema.DataType
	RecordBatchBufferSize           int
	PageSize                        int
	MaxBatchBytes                   int64 // Flush a batch once accumulated bytes reach this; 0 = unlimited
	Limit                           int
	ExcludeColumns                  []string
	Parallelism                     int
	Schema                          *schema.TableSchema // Optional: if provided, Read will skip GetSchema call
	ExtractPartitionSchema          *schema.TableSchema // Optional: source metadata used to plan extract partitions
	CDCResumeLSN                    string              // Optional: for CDC sources, resume from this LSN (skip snapshot)
	CDCResumeIncarnation            string              // Source table incarnation that authorized CDCResumeLSN
	CDCResumeSchemaFingerprint      string              // Source schema fingerprint that authorized CDCResumeLSN
	CDCSlotSuffix                   string              // Optional: suffix for auto-generated replication slot names (dest-aware)
	CDCLegacySlotSuffix             string              // Optional: prior auto-slot suffix used only for upgrade resume
	CDCManagedState                 bool                // Consumer persists CDCStateCommitTokens independently of destination rows
	CDCChunkedSnapshot              *CDCChunkedSnapshotOptions
	CDCSnapshotSpool                *CDCSnapshotSpoolOptions
	CDCSnapshotReplace              bool                 // Consumer can apply a full-snapshot replacement boundary
	CDCSnapshotProgress             bool                 // Consumer checkpoints committed snapshot ranges during a finite run
	CDCSnapshotResume               *CDCSnapshotProgress // Durable range progress for a single-table snapshot
	CDCStableDataBatches            bool                 // Consumer requires source-stable CDC data-write identities
	FullRefresh                     bool
	Columns                         string // Optional: column definitions for schema-less sources (e.g., "id:bigint,name:text")
	Streaming                       bool   // Continuous mode: never exit on caught-up/idle; attach cumulative CommitTokens
	FlushInterval                   time.Duration
	FlushRecords                    int
}

func RecordBatchBufferSize(opts ReadOptions, defaultSize int) int {
	if opts.RecordBatchBufferSize > 0 {
		return opts.RecordBatchBufferSize
	}
	if defaultSize < 0 {
		return 0
	}
	return defaultSize
}

// DurableID is an exact, replay-stable payload or checkpoint identity. The
// empty value means that the result has no durable identity.
type DurableID string

type RecordBatchResult struct {
	// Chunk markers enclose page-sized snapshot batches. Only the following
	// CDCFlush commits the chunk together with its captured WAL.
	CDCSnapshotChunk    *CDCSnapshotChunk
	CDCSnapshotChunkEnd *CDCSnapshotChunk
	CDCChunkTiming      *CDCChunkTiming
	CDCFlush            bool // Flush preceding data and acknowledge its commit token before reading further.
	// CDCStageWithoutMerge writes Batch into the CDC staging table and releases
	// it. The next CDCFlush merges those rows and acknowledges the slot. A
	// finite chunked run uses this for WAL once it is no longer copying a
	// snapshot, so that catch-up follows batch mode.
	CDCStageWithoutMerge bool
	// CDCSnapshot identifies full snapshot row images without WAL changes,
	// deletes, or unchanged TOAST values. It applies only to Batch.
	CDCSnapshot bool
	// CDCSnapshotRangeEnd flushes buffered snapshot requests without requiring
	// a transaction commit or acknowledging source progress.
	CDCSnapshotRangeEnd bool
	Batch               arrow.RecordBatch
	Err                 error
	TableName           string // Source table name for multi-table sources (empty for single-table)
	Truncate            bool   // Empty the destination table before applying subsequent results
	// CDCWALTruncate distinguishes a replicated source TRUNCATE from the
	// destination reset emitted before a replacement snapshot.
	CDCWALTruncate bool
	// CDCSnapshotPosition, set on a snapshot replacement marker, is the source
	// position stamped on every row up to the completion token whose
	// SnapshotPositions names the table. It is greater than any position
	// previously emitted for that table.
	CDCSnapshotPosition string
	// CDCSnapshotResumed marks a replacement marker that continues a snapshot
	// an earlier run started at CDCSnapshotPosition: rows it already made
	// durable stay in place, the snapshot resumes after them stamped with a
	// newer position, and the completion token still names
	// CDCSnapshotPosition.
	CDCSnapshotResumed       bool
	CDCSnapshotSpoolIdentity string
	// CDCChunkedSnapshotIdentity carries the persisted source and physical
	// destination identity on a resumed chunked snapshot marker.
	CDCChunkedSnapshotIdentity string

	// CommitToken is an opaque, cumulative position marker for streaming mode.
	// Committing a token via StreamCommitter acknowledges everything emitted up
	// to and including the batch that carried it. Nil means no feedback needed.
	CommitToken any

	// DurableCommitID identifies the exact data payload carried by this result.
	// It must be stable when that payload is replayed across processes and
	// reconnects. Cumulative watermarks and connection-local acknowledgement
	// handles must leave it empty.
	DurableCommitID DurableID

	// DurableCommitPosition is the resumable source position made durable by
	// DurableCommitID. It is separate because a payload identity may include a
	// kind/table prefix that is not a valid source cursor.
	DurableCommitPosition string

	// DurableCheckpointID and DurableCheckpointPosition identify a global
	// source low-watermark that is safe to persist for tables without rows in
	// the current flush. They may differ from this batch's payload identity.
	// DurableCheckpointTable limits the checkpoint to one source table; an
	// empty value means the checkpoint is safe for every table in the stream.
	DurableCheckpointID       DurableID
	DurableCheckpointPosition string
	DurableCheckpointTable    string

	// SnapshotReset marks the start of a fresh snapshot attempt for TableName.
	// Consumers must empty the destination table before accepting subsequent
	// snapshot rows so an interrupted older attempt cannot contaminate it.
	SnapshotReset bool

	// TableInfo announces a table that appeared after the read started (e.g. a
	// table created on the source mid-stream). Consumers that prepared their
	// per-table state upfront use it to provision the destination before any
	// batches for the table arrive. Batch may be nil on an announcement.
	TableInfo *SourceTableInfo

	// SnapshotInvalidation announces that an existing destination table is
	// about to be replaced by a new snapshot. Consumers must durably invalidate
	// the prior snapshot marker before processing subsequent results.
	SnapshotInvalidation *CDCSnapshotInvalidation
}

type CDCSnapshotInvalidation struct {
	TableName         string
	Incarnation       string
	SchemaFingerprint string
}

// CDCStateCommitToken carries destination-managed CDC state alongside the
// source's native acknowledgement token. Position is the latest globally safe
// source position. DataBatchID is an optional source-stable identity for the
// exact data batch carried by the result. SnapshotPositions marks source tables
// whose full snapshot is included in all preceding results; the matching
// incarnation and schema maps bind those snapshots to the exact source table
// shape.
type CDCStateCommitToken struct {
	SourceCommitToken    any
	Position             string
	DataBatchID          DurableID
	SnapshotPositions    map[string]string
	SnapshotIncarnations map[string]string
	SnapshotSchemas      map[string]string
	// SnapshotProgress contains complete immutable progress vectors covering
	// all preceding results for each table. A single source coordinator emits
	// cumulative vectors; consumers may retain only the latest per table.
	SnapshotProgress map[string]CDCSnapshotProgress
}

// CDCSnapshotRangeProgress covers (After, Upper] in the source key ordering.
// Nil bounds are open. Key is the last covered key, or nil before any rows.
// Complete includes exhausted empty ranges; it does not complete the table.
// Key values are serialized text, compared only in the source's native types.
type CDCSnapshotRangeProgress struct {
	ID       string   `json:"id"`
	After    []string `json:"a,omitempty"`
	Upper    []string `json:"u,omitempty"`
	Key      []string `json:"k,omitempty"`
	Complete bool     `json:"c,omitempty"`
}

func (r *CDCSnapshotRangeProgress) UnmarshalJSON(data []byte) error {
	var encoded struct {
		ID       string          `json:"id"`
		After    json.RawMessage `json:"a"`
		Upper    json.RawMessage `json:"u"`
		Key      json.RawMessage `json:"k"`
		Complete bool            `json:"c"`
	}
	if err := json.Unmarshal(data, &encoded); err != nil {
		return err
	}
	decoded := CDCSnapshotRangeProgress{ID: encoded.ID, Complete: encoded.Complete}
	for _, tuple := range []struct {
		encoded json.RawMessage
		decoded *[]string
	}{{encoded.After, &decoded.After}, {encoded.Upper, &decoded.Upper}, {encoded.Key, &decoded.Key}} {
		if len(tuple.encoded) == 0 {
			continue
		}
		value, err := decodeCDCSnapshotKey(tuple.encoded)
		if err != nil {
			return fmt.Errorf("invalid snapshot range key: %w", err)
		}
		*tuple.decoded = value
	}
	*r = decoded
	return nil
}

func decodeCDCSnapshotKey(encoded []byte) ([]string, error) {
	var values []*string
	if err := json.Unmarshal(encoded, &values); err != nil {
		return nil, err
	}
	if values == nil {
		return nil, nil
	}
	key := make([]string, len(values))
	for i, value := range values {
		if value == nil {
			return nil, fmt.Errorf("snapshot keys cannot contain null")
		}
		key[i] = *value
	}
	return key, nil
}

// CDCSnapshotProgress locates a resumable snapshot attempt. Boundary is the
// original replacement and WAL repair boundary; resumed reads may stamp rows
// with a newer position. Attempt and range boundaries stay fixed across runs.
// Incarnation and SchemaFingerprint identify the source table shape. Key is
// the legacy JSON key array, used only when converting single-cursor progress.
type CDCSnapshotProgress struct {
	Boundary          string
	Key               string
	Incarnation       string
	SchemaFingerprint string
	Attempt           string
	Ranges            []CDCSnapshotRangeProgress
}

// Clone gives a progress handoff independent ownership of all key slices.
func (p CDCSnapshotProgress) Clone() CDCSnapshotProgress {
	p.Ranges = slices.Clone(p.Ranges)
	for i := range p.Ranges {
		p.Ranges[i].After = slices.Clone(p.Ranges[i].After)
		p.Ranges[i].Upper = slices.Clone(p.Ranges[i].Upper)
		p.Ranges[i].Key = slices.Clone(p.Ranges[i].Key)
	}
	return p
}

// NormalizeLegacy converts a single durable cursor into a stable full-table
// range. It never repartitions the completed prefix or changes its boundary.
func (p CDCSnapshotProgress) NormalizeLegacy() (CDCSnapshotProgress, error) {
	if len(p.Ranges) > 0 {
		return p.Clone(), nil
	}
	key, err := decodeCDCSnapshotKey([]byte(p.Key))
	if p.Attempt != "" || err != nil || len(key) == 0 {
		return CDCSnapshotProgress{}, fmt.Errorf("invalid legacy snapshot progress key %q", p.Key)
	}
	identity, _ := json.Marshal([]string{p.Boundary, p.Incarnation, p.SchemaFingerprint})
	p.Attempt = fmt.Sprintf("legacy-%x", sha256.Sum256(identity))
	p.Ranges = []CDCSnapshotRangeProgress{{ID: "0", Key: key}}
	return p, nil
}

// CDCStateProvider exposes the state produced by a completed batch CDC read.
// The pipeline persists it only after the destination write succeeds.
type CDCStateProvider interface {
	CDCState() CDCStateCommitToken
}

// CDCNoSnapshotSource validates retained WAL at each table's resume boundary
// and disables every initial, recovery, and backfill snapshot for the run.
type CDCNoSnapshotSource interface {
	ConfigureNoSnapshot(ctx context.Context, positions map[string]string) error
}

// TableIncarnationProvider exposes an opaque source-native identity that
// changes when a same-name table is dropped and recreated.
type TableIncarnationProvider interface {
	TableIncarnation(ctx context.Context, table string) (string, error)
}

// TableSchemaFingerprintProvider exposes a source-native schema identity used
// to invalidate snapshot state after offline DDL that keeps the table identity.
type TableSchemaFingerprintProvider interface {
	TableSchemaFingerprint(ctx context.Context, table string) (string, error)
}

// ConnectorLease fences one logical connector across processes for the full
// ingestion run. Release must be safe to call more than once.
type ConnectorLease interface {
	Done() <-chan struct{}
	Err() error
	Release() error
}

type ConnectorIdentity struct {
	Database  string
	Connector string
}

// ConnectorIdentityProvider exposes the effective source identity after the
// driver has resolved environment, service-file, and connection defaults.
type ConnectorIdentityProvider interface {
	ConnectorIdentity(ctx context.Context) (ConnectorIdentity, error)
}

type ConnectorPreflightOptions struct {
	Streaming bool
}

// ConnectorPreflightValidator performs non-mutating compatibility checks after
// the source connection resolves server capabilities and before the pipeline
// connects to or mutates a destination.
type ConnectorPreflightValidator interface {
	ValidateConnectorPreflight(ctx context.Context, opts ConnectorPreflightOptions) error
}

type ConnectorLeaseOptions struct {
	ConnectorID      string
	SlotSuffix       string
	LegacySlotSuffix string
	SourceTable      string
}

// ConnectorLeaser is implemented by sources that can serialize connector runs
// using a source-side lock independent of destination transaction semantics.
type ConnectorLeaser interface {
	AcquireConnectorLease(ctx context.Context, opts ConnectorLeaseOptions) (ConnectorLease, error)
}

type ConnectorPreparer interface {
	PrepareConnector(ctx context.Context) error
}

// TableExistenceChecker distinguishes a confirmed missing source table from a
// transient schema lookup failure before managed state is invalidated.
type TableExistenceChecker interface {
	TableExists(ctx context.Context, table string) (bool, error)
}

// CustomQueryLimiter marks a source that applies --sql-limit to custom queries;
// for every other source the pipeline ignores the limit and warns.
type CustomQueryLimiter interface {
	LimitsCustomQueries()
}

// TableRequest contains user-provided configuration for table instantiation.
// The source uses this to resolve final values for the SourceTable.
type TableRequest struct {
	Name           string                     // Required: table name (e.g., "orders" or "public.users")
	IncrementalKey string                     // User-specified incremental key (validated by source)
	PrimaryKeys    []string                   // User-specified PKs (used only if source doesn't define them)
	Strategy       config.IncrementalStrategy // User-specified strategy (used only if source doesn't define it)
	Streaming      bool                       // Table will be read in streaming mode (--stream)
	StrategySet    bool                       // Whether strategy was explicitly supplied by the caller
	FullRefresh    bool                       // Whether the run ignores incremental state and fully refreshes the destination
}

// Source represents a data source that can provide tables.
// Sources handle connection management and return SourceTable instances.
type Source interface {
	Schemes() []string
	Connect(ctx context.Context, uri string) error
	Close(ctx context.Context) error
	GetTable(ctx context.Context, req TableRequest) (SourceTable, error)
	HandlesIncrementality() bool
}

// SourceTable represents a specific table within a source.
// It contains resolved configuration (PKs, strategy, incremental key) and provides
// schema and data reading capabilities.
type SourceTable interface {
	Name() string
	PrimaryKeys() []string
	IncrementalKey() string
	Strategy() config.IncrementalStrategy
	HasKnownSchema() bool
	GetSchema(ctx context.Context) (*schema.TableSchema, error)
	Read(ctx context.Context, opts ReadOptions) (<-chan RecordBatchResult, error)
}

// ReadSchemaProvider resolves the source schema for a specific read. It is
// used by sources whose query schema depends on read-time parameters.
type ReadSchemaProvider interface {
	SupportsReadSchema() bool
	GetReadSchema(ctx context.Context, opts ReadOptions) (*schema.TableSchema, error)
}

type PrimaryKeyUniquenessProvider interface {
	PrimaryKeysUnique() bool
}

// SnapshotResetEmitter identifies sources whose record stream can begin a
// fresh snapshot with SnapshotReset control records.
type SnapshotResetEmitter interface {
	EmitsSnapshotResets() bool
}

// IntervalIgnoringTable is implemented by tables that ignore --interval-start/--interval-end.
type IntervalIgnoringTable interface {
	IgnoresInterval() bool
}

// IntervalUnfilteredTable is implemented by tables whose reads are never filtered by the interval.
// For delete+insert with a non-temporal key, the pipeline drops the interval so the delete uses the data's range.
type IntervalUnfilteredTable interface {
	ReadsIgnoreInterval() bool
}

// EmptyTable is implemented by tables that can tell before a read that they have no rows.
// Such a load must not change the columns of an existing destination table.
type EmptyTable interface {
	IsEmpty() bool
}

// PartitionedTable is an optional interface that a SourceTable can implement
// to declare a partition key for the destination table.
type PartitionedTable interface {
	PartitionBy() string
}

type ExtractPartitioningProvider interface {
	SupportsExtractPartitioning() bool
}

// SourceTableInfo contains metadata about a table in a multi-table source.
type SourceTableInfo struct {
	Name              string
	Schema            *schema.TableSchema
	PrimaryKeys       []string
	DestSchema        string
	Incarnation       string
	SchemaFingerprint string
}

// MultiTableReadOptions extends ReadOptions for multi-table reads.
type MultiTableReadOptions struct {
	ReadOptions
	KnownTables                 []string          // Tables already prepared by the pipeline before ReadAll
	CDCResumeLSNs               map[string]string // Per-table CDC resume LSNs: table name → max LSN already processed
	CDCResumeIncarnations       map[string]string
	CDCResumeSchemaFingerprints map[string]string
	// CDCSnapshotResumes lists tables whose interrupted snapshot can resume.
	CDCSnapshotResumes map[string]CDCSnapshotProgress
}

// StreamingSource is an optional capability for sources that support
// continuous ingestion via the --stream flag.
type StreamingSource interface {
	SupportsStreaming() bool

	// DefaultStreamingStrategy is the write strategy used in streaming mode
	// when the user doesn't specify one (merge for CDC, append for brokers).
	DefaultStreamingStrategy() config.IncrementalStrategy
}

// StreamCommitter is an optional capability for streaming sources that need
// durability feedback. After each successful flush the pipeline calls
// CommitStream with the CommitToken of the last flushed batch; tokens are
// cumulative, so committing a token acknowledges everything emitted up to it.
type StreamCommitter interface {
	CommitStream(ctx context.Context, token any) error
}

// CDCBatchFinalizer is an optional capability for CDC sources that perform a
// final bookkeeping step after a successful batch run (e.g. confirming the
// replication slot's flush position). The pipeline calls FinalizeBatch only
// after the destination write is durable, so the source may safely confirm the
// position it streamed up to.
type CDCBatchFinalizer interface {
	FinalizeBatch(ctx context.Context) error
}

// CDCLegacySlotFinalizer removes an obsolete automatic replication slot after
// a successful managed-state cutover. The pipeline calls it only after the
// destination write, state persistence, and batch finalization are durable.
type CDCLegacySlotFinalizer interface {
	FinalizeLegacySlot(ctx context.Context) error
}

// LagReporter is an optional capability for streaming sources that can report
// how far the durable destination position trails the source's latest change.
// Implementations must answer from lock-free atomics: the metrics layer polls
// this on every scrape, concurrently with the replication loop.
type LagReporter interface {
	// ReplicationLag returns a point-in-time snapshot. ok is false when lag is
	// not yet meaningful (not streaming, or no server position observed).
	ReplicationLag() (LagSnapshot, bool)
}

// LagSnapshot is a self-consistent lag reading. BytesBehind and SecondsBehind
// are nil when the engine cannot express that dimension: Postgres exposes no
// per-LSN timestamp, and MongoDB/SQL Server logs have no comparable byte offset.
type LagSnapshot struct {
	Source          string
	BytesBehind     *uint64
	SecondsBehind   *float64
	ServerPosition  string
	DurablePosition string
	CaughtUp        bool
	UpdatedAt       time.Time
}

// MultiTableSource represents a source that emits data from multiple tables.
// This is used for CDC sources that capture changes across multiple tables.
type MultiTableSource interface {
	Source

	// IsMultiTable returns true if this source emits multiple tables.
	IsMultiTable() bool

	// GetTables returns all tables this source will emit, with their schemas.
	GetTables(ctx context.Context) ([]SourceTableInfo, error)

	// ReadAll starts reading from all tables concurrently.
	// Returns a single channel with batches from all tables, tagged with TableName.
	ReadAll(ctx context.Context, opts MultiTableReadOptions) (<-chan RecordBatchResult, error)
}
