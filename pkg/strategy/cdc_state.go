package strategy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pglogrepl"
)

const (
	cdcStateVersion           = "2"
	cdcStateTableName         = "cdc_state"
	cdcTargetTableName        = "cdc_targets"
	cdcStateKindCheckpoint    = "checkpoint"
	cdcStateKindSnapshot      = "snapshot"
	cdcStateKindDestination   = "destination"
	cdcStateKindRun           = "run"
	cdcStateKindNeverSnapshot = "never_snapshot"
	// cdcStateKindSnapshotProgress records how far a key-ordered snapshot got.
	// Its position is JSON (cdcSnapshotProgressState), which the position
	// decoders reject, so only the snapshot-progress code reads or prunes it.
	cdcStateKindSnapshotProgress = "snapshot_progress"
	cdcStateStatusInProgress     = "in_progress"
	cdcStateStatusResuming       = "resuming"
	zeroCDCPosition              = "00000000/00000000"
	cdcStatePruneThreshold       = 100
	cdcStatePruneBatchSize       = 900
	cdcStateMaxPruneBatchSize    = 10000
	cdcStateWriteBatchSize       = 1000
	cdcStateInvalidationMax      = 8
	cdcManagementConnectorID     = "__ingestr_cdc_management__"
	cdcManagementSourceTable     = "__ingestr_cdc_management__"
)

var cdcStateSchema = &schema.TableSchema{Columns: []schema.Column{
	{Name: "event_id", DataType: schema.TypeString, MaxLength: 128, Nullable: false},
	{Name: "state_version", DataType: schema.TypeString, MaxLength: 16, Nullable: false},
	{Name: "connector_id", DataType: schema.TypeString, MaxLength: 64, Nullable: false},
	{Name: "source_table", DataType: schema.TypeString, MaxLength: 1000, Nullable: false},
	{Name: "destination_table", DataType: schema.TypeString, MaxLength: 1000, Nullable: false},
	{Name: "state_kind", DataType: schema.TypeString, MaxLength: 32, Nullable: false},
	{Name: "state_generation", DataType: schema.TypeInt64, Nullable: false},
	{Name: "state_status", DataType: schema.TypeString, MaxLength: 32, Nullable: false},
	{Name: "_cdc_lsn", DataType: schema.TypeString, Nullable: false},
	{Name: "recorded_at", DataType: schema.TypeTimestampTZ, Nullable: false},
}}

var cdcTargetSchema = &schema.TableSchema{Columns: []schema.Column{
	{Name: "destination_table", DataType: schema.TypeString, MaxLength: 2048, Nullable: false},
	{Name: "connector_id", DataType: schema.TypeString, MaxLength: 64, Nullable: false},
	{Name: "claimed_at", DataType: schema.TypeTimestampTZ, Nullable: false},
}}

type cdcStateKey struct {
	runID       string
	sourceTable string
	kind        string
}

type reducedCDCState struct {
	generation        int64
	position          string
	destTable         string
	complete          bool
	resuming          bool
	incarnation       string
	schemaFingerprint string
	snapshotEpoch     uint64
}

type cdcStateWriteEvent struct {
	entry      destination.CDCStateEntry
	recordedAt time.Time
}

// CDCStateManager stores every connector and source-table marker in one shared
// destination table. Generations invalidate older completions, while run IDs
// prevent concurrent processes from completing each other's generation.
type CDCStateManager struct {
	dest               destination.Destination
	reader             destination.CDCStateReader
	fenceReader        destination.CDCStateFenceReader
	pruner             destination.CDCStatePruner
	targetClaimer      destination.CDCTargetClaimer
	incarnation        destination.CDCTargetIncarnationProvider
	initializer        destination.CDCTargetIncarnationInitializer
	pruneBatchSize     int
	refresh            *cdcRefresh
	connectorID        string
	stateTable         string
	targetTable        string
	chunkTableIdentity string

	mu                       sync.Mutex
	prepared                 bool
	targetPrepared           bool
	loaded                   bool
	started                  bool
	neverSnapshot            bool
	generation               int64
	runID                    string
	runEventID               string
	runs                     map[string]struct{}
	states                   map[cdcStateKey]reducedCDCState
	destTables               map[string]string
	knownComplete            map[string]string
	keyedResumes             map[string]bool
	currentIncarnations      map[string]string
	currentSchemas           map[string]string
	knownIncarnations        map[string]string
	knownSchemas             map[string]string
	knownDestinations        map[string]string
	preEvolutionDestinations map[string]cdcEvolutionTableLog
	boundDestinations        map[string]string
	boundRawDestinations     map[string]string
	lateTargetModes          map[string]lateTargetMode
	lateTargetRaw            map[string]string
	snapshotEpochs           map[string]uint64
	progressSequence         int64
	progressGeneration       int64
	entries                  []destination.CDCStateEntry
	generations              []int64
	generationRuns           map[int64]map[string]struct{}
	generationStates         map[int64]map[cdcStateKey]reducedCDCState
	cleanupDue               bool
}

type lateTargetMode uint8

const (
	lateTargetNone lateTargetMode = iota
	lateTargetCreatedEmpty
	lateTargetConditionalReplace
)

func NewCDCStateManager(dest destination.Destination, connectorID, _ string, stagingDataset string) (*CDCStateManager, error) {
	manager, err := newCDCStateManager(dest, connectorID, managedCDCStateTableName(dest, cdcStateTableName, stagingDataset))
	if err != nil {
		return nil, err
	}
	claimer, ok := dest.(destination.CDCTargetClaimer)
	if !ok {
		return nil, fmt.Errorf("destination scheme %q cannot atomically claim managed CDC targets", dest.GetScheme())
	}
	manager.targetClaimer = claimer
	manager.targetTable = managedCDCStateTableName(dest, cdcTargetTableName, stagingDataset)
	return manager, nil
}

func newCDCStateManager(dest destination.Destination, connectorID, stateTable string) (*CDCStateManager, error) {
	reader, ok := dest.(destination.CDCStateReader)
	if !ok {
		return nil, fmt.Errorf("destination scheme %q does not support destination-managed CDC state", dest.GetScheme())
	}
	fenceReader, ok := dest.(destination.CDCStateFenceReader)
	if !ok {
		return nil, fmt.Errorf("destination scheme %q does not support destination-managed CDC state fencing", dest.GetScheme())
	}
	pruner, ok := dest.(destination.CDCStatePruner)
	if !ok {
		return nil, fmt.Errorf("destination scheme %q does not support destination-managed CDC state pruning", dest.GetScheme())
	}
	if connectorID == "" {
		return nil, fmt.Errorf("CDC state connector ID is empty")
	}
	pruneBatchSize := cdcStatePruneBatchSize
	if sizer, ok := dest.(destination.CDCStatePruneBatchSizer); ok {
		if advertised := sizer.CDCStatePruneBatchSize(); advertised > 0 {
			pruneBatchSize = min(advertised, cdcStateMaxPruneBatchSize)
		}
	}
	return &CDCStateManager{
		dest:                     dest,
		reader:                   reader,
		fenceReader:              fenceReader,
		pruner:                   pruner,
		incarnation:              destinationIncarnationProvider(dest),
		initializer:              destinationIncarnationInitializer(dest),
		pruneBatchSize:           pruneBatchSize,
		connectorID:              connectorID,
		stateTable:               stateTable,
		runs:                     make(map[string]struct{}),
		states:                   make(map[cdcStateKey]reducedCDCState),
		destTables:               make(map[string]string),
		knownComplete:            make(map[string]string),
		keyedResumes:             make(map[string]bool),
		currentIncarnations:      make(map[string]string),
		currentSchemas:           make(map[string]string),
		knownIncarnations:        make(map[string]string),
		knownSchemas:             make(map[string]string),
		knownDestinations:        make(map[string]string),
		preEvolutionDestinations: make(map[string]cdcEvolutionTableLog),
		boundDestinations:        make(map[string]string),
		boundRawDestinations:     make(map[string]string),
		lateTargetModes:          make(map[string]lateTargetMode),
		lateTargetRaw:            make(map[string]string),
		snapshotEpochs:           make(map[string]uint64),
	}, nil
}

func destinationIncarnationProvider(dest destination.Destination) destination.CDCTargetIncarnationProvider {
	provider, _ := dest.(destination.CDCTargetIncarnationProvider)
	return provider
}

func destinationIncarnationInitializer(dest destination.Destination) destination.CDCTargetIncarnationInitializer {
	initializer, _ := dest.(destination.CDCTargetIncarnationInitializer)
	return initializer
}

func (m *CDCStateManager) RegisterTable(ctx context.Context, sourceTable, destTable string) error {
	return m.RegisterTableIncarnation(ctx, sourceTable, destTable, "")
}

func (m *CDCStateManager) RegisterTableIncarnation(ctx context.Context, sourceTable, destTable, incarnation string) error {
	return m.RegisterTableState(ctx, sourceTable, destTable, incarnation, "")
}

func (m *CDCStateManager) RegisterTableState(ctx context.Context, sourceTable, destTable, incarnation, schemaFingerprint string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.registerTable(ctx, sourceTable, destTable, incarnation, schemaFingerprint); err != nil {
		return err
	}
	return nil
}

// InvalidateSnapshot durably starts a new replacement snapshot epoch. Once
// this returns, an older completed epoch can no longer make the table
// resumable, even if the process crashes during truncate or backfill.
func (m *CDCStateManager) InvalidateSnapshot(ctx context.Context, sourceTable, destTable, incarnation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.invalidateSnapshot(ctx, sourceTable, destTable, incarnation, false, true)
}

// ResumeSnapshot starts a replacement snapshot epoch that continues an
// interrupted snapshot, keeping its progress so rows it already made durable
// remain counted if this run is interrupted too.
func (m *CDCStateManager) ResumeSnapshot(ctx context.Context, sourceTable, destTable, incarnation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.started || m.generation == 0 {
		return fmt.Errorf("CDC state run has not started")
	}
	entry, progress, ok := m.latestSnapshotProgress(sourceTable)
	_, valid := decodeCDCSnapshotProgress(entry)
	if !ok || !valid || entry.Status != cdcStateStatusInProgress || entry.DestinationTable != destTable || progress.Destination == "" {
		return fmt.Errorf("CDC snapshot of %s has no resumable progress for destination table %q", sourceTable, destTable)
	}
	raw, current, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if !exists || current != progress.Destination {
		return fmt.Errorf("CDC destination table %q changed before resuming its snapshot", destTable)
	}
	m.boundDestinations[sourceTable] = progress.Destination
	m.boundRawDestinations[sourceTable] = raw
	return m.invalidateSnapshot(ctx, sourceTable, destTable, incarnation, false, false)
}

// InvalidateBatchSnapshot prevents resume while a batch replacement is
// applied. Keep the accepted snapshot and target binding so a successful WAL
// truncate can be certified by a checkpoint-only commit token.
func (m *CDCStateManager) InvalidateBatchSnapshot(ctx context.Context, sourceTable, destTable string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.invalidateSnapshot(ctx, sourceTable, destTable, "", true, true)
}

// invalidateSnapshot starts a new snapshot epoch. Unless resetProgress is
// false, it also durably discards snapshot progress in the same write, before
// the caller empties or replaces the target, so a later run can never resume
// after rows that no longer exist.
func (m *CDCStateManager) invalidateSnapshot(ctx context.Context, sourceTable, destTable, incarnation string, preserveSnapshot, resetProgress bool) error {
	if err := m.claimTarget(ctx, sourceTable, destTable); err != nil {
		return err
	}
	if err := m.registerTable(ctx, sourceTable, destTable, incarnation, ""); err != nil {
		return err
	}
	if incarnation == "" {
		incarnation = m.currentIncarnations[sourceTable]
	}
	if !m.started || m.generation == 0 {
		return fmt.Errorf("CDC state run has not started")
	}
	epoch := m.snapshotEpochs[sourceTable] + 1
	position := encodeCDCStatePositionWithSchema(zeroCDCPosition, incarnation, m.currentSchemas[sourceTable], epoch)
	events := []cdcStateWriteEvent{m.newStateWriteEvent(sourceTable, destTable, cdcStateKindSnapshot, m.generation, cdcStateStatusInProgress, position)}
	if resetProgress {
		reset, ok, err := m.snapshotProgressReset(sourceTable, destTable)
		if err != nil {
			return err
		}
		if ok {
			events = append(events, reset)
		}
	}
	if err := m.writeStateEvents(ctx, events); err != nil {
		return fmt.Errorf("failed to invalidate CDC snapshot for %s: %w", sourceTable, err)
	}
	m.snapshotEpochs[sourceTable] = epoch
	delete(m.keyedResumes, sourceTable)
	if preserveSnapshot {
		return nil
	}
	delete(m.knownComplete, sourceTable)
	delete(m.knownIncarnations, sourceTable)
	delete(m.knownSchemas, sourceTable)
	delete(m.knownDestinations, sourceTable)
	if resetProgress {
		delete(m.boundDestinations, sourceTable)
		delete(m.boundRawDestinations, sourceTable)
	}
	return nil
}

// BindDestinationIncarnation pins a snapshot to the physical target that will
// receive it. Persist revalidates the pin before certifying the snapshot.
func (m *CDCStateManager) BindDestinationIncarnation(ctx context.Context, sourceTable, destTable string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.registerTable(ctx, sourceTable, destTable, "", ""); err != nil {
		return err
	}
	if m.initializer != nil {
		if _, exists, err := m.initializer.EnsureCDCTargetIncarnation(ctx, destTable); err != nil {
			return fmt.Errorf("failed to initialize CDC destination table %q incarnation: %w", destTable, err)
		} else if !exists {
			return fmt.Errorf("CDC destination table %q disappeared before snapshot write", destTable)
		}
	}
	raw, current, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("CDC destination table %q disappeared before snapshot write", destTable)
	}
	if known := m.knownDestinations[sourceTable]; known != "" && current != known {
		return fmt.Errorf("CDC destination table %q was replaced after its completed snapshot", destTable)
	}
	if bound := m.boundDestinations[sourceTable]; bound != "" && current != bound {
		return fmt.Errorf("CDC destination table %q was replaced during its snapshot", destTable)
	}
	m.boundDestinations[sourceTable] = current
	m.boundRawDestinations[sourceTable] = raw
	return nil
}

func (m *CDCStateManager) BoundDestinationIncarnation(sourceTable string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	incarnation := m.boundRawDestinations[sourceTable]
	if incarnation == "" {
		return "", fmt.Errorf("CDC destination for source table %q has not been bound", sourceTable)
	}
	return incarnation, nil
}

func (m *CDCStateManager) CompleteConditionalSwap(ctx context.Context, sourceTable, destTable, previousIncarnation, resultIncarnation string) error {
	return m.completeDestinationMutation(ctx, sourceTable, destTable, previousIncarnation, resultIncarnation, "conditional swap")
}

func (m *CDCStateManager) CompleteSchemaEvolution(ctx context.Context, sourceTable, destTable, previousIncarnation, resultIncarnation string) error {
	return m.completeDestinationMutation(ctx, sourceTable, destTable, previousIncarnation, resultIncarnation, "schema evolution")
}

func (m *CDCStateManager) completeDestinationMutation(ctx context.Context, sourceTable, destTable, previousIncarnation, resultIncarnation, operation string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if previousIncarnation == "" || resultIncarnation == "" {
		return fmt.Errorf("CDC %s for %q has an empty physical incarnation", operation, destTable)
	}
	if bound := m.boundRawDestinations[sourceTable]; bound != previousIncarnation {
		return fmt.Errorf("CDC destination table %q changed before its %s", destTable, operation)
	}
	raw, digest, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if !exists || raw != resultIncarnation {
		return fmt.Errorf("CDC destination table %q was replaced during its %s", destTable, operation)
	}
	m.boundRawDestinations[sourceTable] = raw
	m.boundDestinations[sourceTable] = digest
	return nil
}

func (m *CDCStateManager) SourceTableForDestination(destTable string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	sourceTable := ""
	for candidate, destinationTable := range m.destTables {
		if destinationTable != destTable {
			continue
		}
		if sourceTable != "" && sourceTable != candidate {
			return "", fmt.Errorf("multiple managed CDC source tables map to destination %q", destTable)
		}
		sourceTable = candidate
	}
	if sourceTable == "" {
		return "", fmt.Errorf("cannot resolve managed CDC source table for destination %q", destTable)
	}
	return sourceTable, nil
}

// ClaimTarget reserves a destination table for one logical source table before
// any target or staging table is prepared.
func (m *CDCStateManager) ClaimTarget(ctx context.Context, sourceTable, destTable string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.claimTarget(ctx, sourceTable, destTable)
}

func (m *CDCStateManager) ClaimAndPrepareTarget(ctx context.Context, sourceTable, destTable string, opts destination.PrepareOptions) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.validateTarget(ctx, destTable); err != nil {
		return err
	}
	if err := m.prepareTargetTable(ctx); err != nil {
		return err
	}
	rawIncarnation, incarnation, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if exists {
		if rawIncarnation == "" {
			return fmt.Errorf("CDC destination table %q has no provable physical incarnation", destTable)
		}
		if err := m.claimTarget(ctx, sourceTable, destTable); err != nil {
			return err
		}
		m.boundRawDestinations[sourceTable] = rawIncarnation
		m.boundDestinations[sourceTable] = incarnation
		return nil
	}
	preparer, ok := m.dest.(destination.CDCLateTargetClaimPreparer)
	if !ok {
		return fmt.Errorf("destination scheme %q cannot atomically claim and create an empty managed CDC target", m.dest.GetScheme())
	}
	opts.Table = destTable
	created, err := preparer.ClaimAndPrepareEmptyCDCTarget(ctx, m.targetTable, destination.CDCTargetClaim{
		DestinationTable: destTable,
		ConnectorID:      m.connectorID,
		SourceTable:      sourceTable,
	}, opts)
	if err != nil {
		return fmt.Errorf("failed to atomically claim and create CDC destination table %q: %w", destTable, err)
	}
	if created == "" {
		return fmt.Errorf("destination scheme %q created CDC destination table %q without a provable physical incarnation", m.dest.GetScheme(), destTable)
	}
	currentRaw, currentDigest, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if !exists || currentRaw != created {
		return fmt.Errorf("CDC destination table %q was replaced while it was being claimed", destTable)
	}
	m.boundRawDestinations[sourceTable] = currentRaw
	m.boundDestinations[sourceTable] = currentDigest
	return nil
}

// ClaimLateDiscoveredTarget validates a target that was not part of the
// startup table set before permanently reserving it. An existing target may
// only be reused when this connector has previously completed a snapshot that
// still matches both the source metadata and the physical destination table.
func (m *CDCStateManager) ClaimLateDiscoveredTarget(
	ctx context.Context,
	sourceTable, destTable, incarnation, schemaFingerprint string,
	allowReplacement bool,
	targetOptions destination.PrepareOptions,
) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.load(ctx); err != nil {
		return err
	}
	if !m.started || !m.targetPrepared {
		return fmt.Errorf("CDC state run has not started")
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}

	rawDestinationIncarnation, destinationIncarnation, exists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		return err
	}
	if err := m.validateTarget(ctx, destTable); err != nil {
		return err
	}
	if !exists {
		preparer, ok := m.dest.(destination.CDCLateTargetClaimPreparer)
		if !ok {
			return fmt.Errorf("destination scheme %q cannot atomically claim and create an empty late-discovered CDC target", m.dest.GetScheme())
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		targetOptions.Table = destTable
		createdIncarnation, err := preparer.ClaimAndPrepareEmptyCDCTarget(ctx, m.targetTable, destination.CDCTargetClaim{
			DestinationTable: destTable,
			ConnectorID:      m.connectorID,
			SourceTable:      sourceTable,
		}, targetOptions)
		if err != nil {
			return fmt.Errorf("failed to atomically claim and create CDC destination table %q: %w", destTable, err)
		}
		if createdIncarnation == "" {
			return fmt.Errorf("destination scheme %q created CDC destination table %q without a provable physical incarnation", m.dest.GetScheme(), destTable)
		}
		m.lateTargetModes[sourceTable] = lateTargetCreatedEmpty
		m.lateTargetRaw[sourceTable] = createdIncarnation
		m.boundDestinations[sourceTable] = cdcDestinationIncarnationDigest(createdIncarnation)
		m.boundRawDestinations[sourceTable] = createdIncarnation
		return nil
	}
	if !allowReplacement {
		if incarnation == "" || compactSchemaFingerprint(schemaFingerprint) == "" {
			return fmt.Errorf("destination table %q already exists, but newly discovered source table %q has no complete incarnation and schema proof", destTable, sourceTable)
		}
		if rawDestinationIncarnation == "" || !m.hasCompletedTargetAuthorization(
			sourceTable,
			destTable,
			incarnation,
			schemaFingerprint,
			destinationIncarnation,
		) {
			return fmt.Errorf("destination table %q already exists, but no matching completed CDC state authorizes replacing it for newly discovered source table %q; rerun with --full-refresh or restore the completed CDC state", destTable, sourceTable)
		}
		if _, ok := m.dest.(destination.CDCConditionalTruncater); !ok {
			return fmt.Errorf("destination scheme %q cannot conditionally truncate an authorized late-discovered CDC target", m.dest.GetScheme())
		}
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if err := m.claimTarget(ctx, sourceTable, destTable); err != nil {
		return err
	}
	if !allowReplacement {
		m.lateTargetModes[sourceTable] = lateTargetConditionalReplace
		m.lateTargetRaw[sourceTable] = rawDestinationIncarnation
		m.boundDestinations[sourceTable] = destinationIncarnation
		m.boundRawDestinations[sourceTable] = rawDestinationIncarnation
	}
	return nil
}

func (m *CDCStateManager) destinationIncarnationForTable(ctx context.Context, destTable string) (raw, digest string, exists bool, err error) {
	if m.incarnation != nil {
		incarnation, exists, err := m.incarnation.CDCTargetIncarnation(ctx, destTable)
		if err != nil {
			return "", "", false, fmt.Errorf("failed to verify CDC destination table %q incarnation: %w", destTable, err)
		}
		if !exists {
			return "", "", false, nil
		}
		if incarnation == "" {
			return "", "", true, nil
		}
		return incarnation, cdcDestinationIncarnationDigest(incarnation), true, nil
	}

	tableSchema, err := m.dest.GetTableSchema(ctx, destTable)
	if err != nil {
		return "", "", false, fmt.Errorf("failed to verify CDC destination table %q: %w", destTable, err)
	}
	if tableSchema == nil {
		return "", "", false, nil
	}
	return "", "", true, nil
}

// ApplyStartupEvolution runs startup schema evolution for a chunked CDC table
// while validating its pre-evolution physical destination identity and
// recording any evolution-induced table recreation in the chunk store so a
// crash before checkpointResnapshotStart still recovers on restart.
func (m *CDCStateManager) ApplyStartupEvolution(ctx context.Context, sourceTable, destTable string, apply func() error) error {
	m.mu.Lock()
	_, preDigest, preExists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	effectivePre := preDigest
	if preExists && preDigest != "" {
		if prev, ok := m.preEvolutionDestinations[sourceTable]; ok && prev.DestTable == destTable && prev.PostIdentity == preDigest && prev.PreIdentity != "" {
			effectivePre = prev.PreIdentity
		} else {
			store := &cdcChunkStore{manager: m, table: m.chunkTableName()}
			intent, err := store.loadEvolutionIntentLocked(ctx)
			if err != nil {
				m.mu.Unlock()
				return err
			}
			if intent != nil {
				if prev, ok := intent.Tables[sourceTable]; ok && prev.DestTable == destTable && prev.PostIdentity == preDigest && prev.PreIdentity != "" {
					effectivePre = prev.PreIdentity
				}
			}
		}

		expectedDest := m.knownDestinations[sourceTable]
		if expectedDest == "" {
			if certDest, certPhysical, _, _, ok := m.lastCompletedTableState(sourceTable); ok && certPhysical != "" {
				if certDest != "" && certDest != destTable {
					m.mu.Unlock()
					return fmt.Errorf("CDC destination table %q does not match previously certified table %q", destTable, certDest)
				}
				expectedDest = certPhysical
			}
		}
		if expectedDest != "" && effectivePre != expectedDest {
			m.mu.Unlock()
			return fmt.Errorf("CDC destination table %q was replaced after its completed snapshot", destTable)
		}
	}
	m.mu.Unlock()

	if err := apply(); err != nil {
		return err
	}

	if !preExists || preDigest == "" {
		return nil
	}

	m.mu.Lock()
	_, postDigest, postExists, err := m.destinationIncarnationForTable(ctx, destTable)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	if !postExists || postDigest == "" {
		m.mu.Unlock()
		return fmt.Errorf("CDC destination table %q disappeared during schema evolution", destTable)
	}
	if postDigest == preDigest {
		m.mu.Unlock()
		return nil
	}
	if m.preEvolutionDestinations == nil {
		m.preEvolutionDestinations = make(map[string]cdcEvolutionTableLog)
	}
	m.preEvolutionDestinations[sourceTable] = cdcEvolutionTableLog{
		DestTable:    destTable,
		PreIdentity:  effectivePre,
		PostIdentity: postDigest,
	}
	delete(m.knownComplete, sourceTable)
	delete(m.knownDestinations, sourceTable)
	delete(m.knownIncarnations, sourceTable)
	delete(m.knownSchemas, sourceTable)
	delete(m.keyedResumes, sourceTable)
	m.mu.Unlock()

	return m.recordEvolutionIntent(ctx, sourceTable, destTable, effectivePre, postDigest)
}

// lastCompletedTableState returns the newest certified snapshot and destination
// state for sourceTable from any generation prior to the current run.
// Caller holds m.mu.
func (m *CDCStateManager) lastCompletedTableState(sourceTable string) (destTable, physical, sourceIncarnation, schemaFingerprint string, ok bool) {
	for _, generation := range m.generationsDescending() {
		if m.started && generation >= m.generation {
			continue
		}
		if m.refresh != nil && generation < m.refresh.Generation {
			break
		}
		runs, states := m.reducedGeneration(generation)
		if len(runs) != 1 {
			return "", "", "", "", false
		}
		runID := onlyCDCStateRun(runs)
		snapshot := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
		destState := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindDestination}]
		if !snapshot.complete || !destState.complete {
			// Skip interrupted generations that never invalidated or replaced
			// the table's previous certified snapshot (BeginRun writes an
			// uninvalidated epoch-0 marker before any destination mutation).
			if snapshot.snapshotEpoch == 0 && !snapshot.complete && !destState.complete {
				continue
			}
			return "", "", "", "", false
		}
		if snapshot.destTable != destState.destTable ||
			snapshot.snapshotEpoch != destState.snapshotEpoch ||
			compareCDCPositions(snapshot.position, destState.position) != 0 {
			return "", "", "", "", false
		}
		return snapshot.destTable, destState.incarnation, snapshot.incarnation, snapshot.schemaFingerprint, true
	}
	return "", "", "", "", false
}

func (m *CDCStateManager) hasCompletedTargetAuthorization(
	sourceTable, destTable, incarnation, schemaFingerprint, destinationIncarnation string,
) bool {
	type runState struct {
		snapshot    reducedCDCState
		destination reducedCDCState
	}

	runsByGeneration := make(map[int64]map[string]*runState)
	for _, entry := range m.entries {
		runID, ok := cdcStateRunID(entry.EventID, m.connectorID)
		if !ok {
			continue
		}
		runs := runsByGeneration[entry.Generation]
		if runs == nil {
			runs = make(map[string]*runState)
			runsByGeneration[entry.Generation] = runs
		}
		state := runs[runID]
		if state == nil {
			state = &runState{}
			runs[runID] = state
		}
		if entry.SourceTable != sourceTable || entry.DestinationTable != destTable {
			continue
		}
		position, stateIncarnation, epoch, valid := decodeCDCStateEntry(entry)
		if !valid {
			continue
		}
		switch entry.StateKind {
		case cdcStateKindSnapshot:
			state.snapshot = reduceCDCStateEntry(state.snapshot, entry, position, stateIncarnation, epoch)
		case cdcStateKindDestination:
			state.destination = reduceCDCStateEntry(state.destination, entry, position, stateIncarnation, epoch)
		}
	}

	for _, runs := range runsByGeneration {
		if len(runs) != 1 {
			continue
		}
		var state *runState
		for _, candidate := range runs {
			state = candidate
		}
		if !state.snapshot.complete || !state.destination.complete {
			continue
		}
		if state.snapshot.destTable != destTable || state.destination.destTable != destTable ||
			state.snapshot.snapshotEpoch != state.destination.snapshotEpoch ||
			compareCDCPositions(state.snapshot.position, state.destination.position) != 0 {
			continue
		}
		if incarnation != "" && state.snapshot.incarnation != incarnation {
			continue
		}
		if currentSchema := compactSchemaFingerprint(schemaFingerprint); currentSchema != "" && state.snapshot.schemaFingerprint != currentSchema {
			continue
		}
		if destinationIncarnation == "" || state.destination.incarnation != destinationIncarnation {
			continue
		}
		return true
	}
	return false
}

func (m *CDCStateManager) claimTarget(ctx context.Context, sourceTable, destTable string) error {
	if err := m.validateTarget(ctx, destTable); err != nil {
		return err
	}
	if m.targetClaimer != nil {
		if err := m.prepareTargetTable(ctx); err != nil {
			return err
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		if err := m.targetClaimer.ClaimCDCTarget(ctx, m.targetTable, destination.CDCTargetClaim{
			DestinationTable: destTable,
			ConnectorID:      m.connectorID,
			SourceTable:      sourceTable,
		}); err != nil {
			return fmt.Errorf("failed to claim CDC destination table %q: %w", destTable, err)
		}
		if m.initializer != nil {
			if _, _, err := m.initializer.EnsureCDCTargetIncarnation(ctx, destTable); err != nil {
				return fmt.Errorf("failed to initialize CDC destination table %q incarnation: %w", destTable, err)
			}
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (m *CDCStateManager) validateTarget(ctx context.Context, destTable string) error {
	if err := m.validateChunkTableTarget(ctx, destTable); err != nil {
		return err
	}
	if validator, ok := m.dest.(destination.ManagedCDCTargetValidator); ok {
		if err := validator.ValidateManagedCDCTarget(ctx, destTable); err != nil {
			return fmt.Errorf("CDC destination table %q failed managed-state validation: %w", destTable, err)
		}
	}
	return nil
}

// ApplyLateSnapshotBoundary handles the first replacement boundary for a
// late-discovered table. A target created empty by the atomic claim protocol
// needs no truncate; an existing target is truncated only by an incarnation
// compare-and-swap operation supplied by the destination.
func (m *CDCStateManager) ApplyLateSnapshotBoundary(ctx context.Context, sourceTable, destTable string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	mode := m.lateTargetModes[sourceTable]
	if mode == lateTargetNone {
		return false, nil
	}
	if err := m.registerTable(ctx, sourceTable, destTable, "", ""); err != nil {
		return true, err
	}
	expectedRaw := m.lateTargetRaw[sourceTable]
	current, exists, err := m.currentDestinationIncarnation(ctx, sourceTable)
	if err != nil {
		return true, err
	}
	expectedDigest := cdcDestinationIncarnationDigest(expectedRaw)
	if !exists || current != expectedDigest {
		return true, fmt.Errorf("CDC destination table %q was replaced after its late-target claim", destTable)
	}

	if mode == lateTargetConditionalReplace {
		truncater, ok := m.dest.(destination.CDCConditionalTruncater)
		if !ok {
			return true, fmt.Errorf("destination scheme %q cannot conditionally truncate late-discovered CDC targets", m.dest.GetScheme())
		}
		if err := truncater.TruncateCDCTableIfIncarnation(ctx, destTable, expectedRaw); err != nil {
			return true, fmt.Errorf("failed to conditionally truncate CDC destination table %q: %w", destTable, err)
		}
	}
	m.boundDestinations[sourceTable] = expectedDigest
	m.boundRawDestinations[sourceTable] = expectedRaw
	delete(m.lateTargetModes, sourceTable)
	delete(m.lateTargetRaw, sourceTable)
	return true, nil
}

func (m *CDCStateManager) HasPendingLateSnapshotBoundary(sourceTable string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lateTargetModes[sourceTable] != lateTargetNone
}

func (m *CDCStateManager) registerTable(ctx context.Context, sourceTable, destTable, incarnation, schemaFingerprint string) error {
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if _, exists := m.destTables[sourceTable]; exists {
		m.destTables[sourceTable] = destTable
		if incarnation != "" || m.currentIncarnations[sourceTable] == "" {
			m.currentIncarnations[sourceTable] = incarnation
		}
		if schemaFingerprint != "" || m.currentSchemas[sourceTable] == "" {
			m.currentSchemas[sourceTable] = schemaFingerprint
		}
		return nil
	}
	m.destTables[sourceTable] = destTable
	m.currentIncarnations[sourceTable] = incarnation
	m.currentSchemas[sourceTable] = schemaFingerprint
	if m.started {
		if err := m.prepareTable(ctx); err != nil {
			return err
		}
		return m.writeState(ctx, sourceTable, destTable, cdcStateKindSnapshot, m.generation, cdcStateStatusInProgress, zeroCDCPosition)
	}
	return nil
}

func (m *CDCStateManager) prepareTargetTable(ctx context.Context) error {
	if m.targetPrepared {
		return nil
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if err := m.dest.PrepareTable(ctx, destination.PrepareOptions{
		Table: m.targetTable, Schema: cdcTargetSchema, DropFirst: false, PrimaryKeys: []string{"destination_table"},
	}); err != nil {
		return fmt.Errorf("failed to prepare shared CDC target registry %s: %w", m.targetTable, err)
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	managementClaim := destination.CDCTargetClaim{
		ConnectorID: cdcManagementConnectorID,
		SourceTable: cdcManagementSourceTable,
	}
	for _, table := range []string{m.stateTable, m.targetTable, m.chunkTableName()} {
		managementClaim.DestinationTable = table
		if err := m.targetClaimer.ClaimCDCTarget(ctx, m.targetTable, managementClaim); err != nil {
			return fmt.Errorf("failed to reserve managed CDC table %q: %w", table, err)
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
	}
	m.targetPrepared = true
	return nil
}

// RegisterTableForRead records the source-to-destination mapping without
// creating the state table, for paths that only need to consult state (such
// as invalidating a missing source table) without starting a run.
func (m *CDCStateManager) RegisterTableForRead(sourceTable, destTable string) {
	m.RegisterTableForReadIncarnation(sourceTable, destTable, "")
}

func (m *CDCStateManager) RegisterTableForReadIncarnation(sourceTable, destTable, incarnation string) {
	m.RegisterTableForReadState(sourceTable, destTable, incarnation, "")
}

func (m *CDCStateManager) RegisterTableForReadState(sourceTable, destTable, incarnation, schemaFingerprint string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.destTables[sourceTable] = destTable
	m.currentIncarnations[sourceTable] = incarnation
	m.currentSchemas[sourceTable] = schemaFingerprint
}

type cdcResumeOutcome uint8

const (
	// cdcResumeUnproven means the generation never certified the table, so an
	// older generation may still describe what the destination holds.
	cdcResumeUnproven cdcResumeOutcome = iota
	// cdcResumeRejected means the generation certified the table but the
	// certificate no longer matches the source or the target. Older
	// generations are staler still, so none of them can be trusted either.
	cdcResumeRejected
	cdcResumeAccepted
)

// cdcResumeCertificate is what a generation proves about a source table.
// Evaluating a generation never mutates the manager; acceptResumeCertificate
// commits the one the caller decided to trust.
type cdcResumeCertificate struct {
	position          string
	snapshotPosition  string
	incarnation       string
	schemaFingerprint string
	destIncarnation   string
}

// ResumePosition requires a complete marker for the latest generation of the
// source table. The later complete connector checkpoint is then safe to use.
func (m *CDCStateManager) ResumePosition(ctx context.Context, sourceTable string) (string, error) {
	return m.resumePosition(ctx, sourceTable, false)
}

// ResumePositionForKeyedMerge also accepts the newest complete generation when
// every intervening run durably recorded a keyed resume and never invalidated
// that snapshot. Only callers running the merge strategy with primary keys may
// use it; everything else must use ResumePosition.
func (m *CDCStateManager) ResumePositionForKeyedMerge(ctx context.Context, sourceTable string) (string, error) {
	return m.resumePosition(ctx, sourceTable, true)
}

func (m *CDCStateManager) resumePosition(ctx context.Context, sourceTable string, allowInterruptedLatest bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	delete(m.keyedResumes, sourceTable)
	if _, ok := m.destTables[sourceTable]; !ok {
		return "", fmt.Errorf("CDC state is not registered for source table %q", sourceTable)
	}
	if err := m.load(ctx); err != nil {
		return "", err
	}

	if len(m.runs) != 1 || (m.refresh != nil && m.generation < m.refresh.Generation) {
		return "", nil
	}
	certificate, outcome, err := m.evaluateGeneration(ctx, sourceTable, m.runs, m.states)
	if err != nil {
		return "", err
	}
	if outcome == cdcResumeAccepted {
		m.keyedResumes[sourceTable] = allowInterruptedLatest
		return m.acceptResumeCertificate(sourceTable, certificate), nil
	}
	if outcome == cdcResumeRejected || !allowInterruptedLatest {
		return "", nil
	}
	position, err := m.resumeFromCompletedGeneration(ctx, sourceTable)
	if err == nil && position != "" {
		m.keyedResumes[sourceTable] = true
	}
	return position, err
}

// CertifiedInRun reports whether this run durably recorded the snapshot and
// destination state that evaluateGeneration accepts for sourceTable, so a
// later run resumes from this generation however far the destination got.
func (m *CDCStateManager) CertifiedInRun(sourceTable string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.incarnation == nil || (m.refresh != nil && !m.refresh.complete) {
		return false
	}
	snapshot := m.states[cdcStateKey{runID: m.runID, sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
	destinationState := m.states[cdcStateKey{runID: m.runID, sourceTable: sourceTable, kind: cdcStateKindDestination}]
	return snapshot.complete && snapshot.generation == m.generation &&
		destinationState.complete && destinationState.generation == m.generation &&
		destinationState.snapshotEpoch == snapshot.snapshotEpoch &&
		compareCDCPositions(destinationState.position, snapshot.position) == 0
}

func (m *CDCStateManager) evaluateGeneration(
	ctx context.Context,
	sourceTable string,
	runs map[string]struct{},
	states map[cdcStateKey]reducedCDCState,
) (cdcResumeCertificate, cdcResumeOutcome, error) {
	runID := onlyCDCStateRun(runs)
	snapshot := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
	if !snapshot.complete {
		return cdcResumeCertificate{}, cdcResumeUnproven, nil
	}
	if snapshot.destTable != m.destTables[sourceTable] {
		return cdcResumeCertificate{}, cdcResumeRejected, fmt.Errorf("CDC state ID %q maps source table %q to destination %q, not %q", m.connectorID, sourceTable, snapshot.destTable, m.destTables[sourceTable])
	}
	if current := m.currentIncarnations[sourceTable]; current != "" && snapshot.incarnation != current {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}
	if current := compactSchemaFingerprint(m.currentSchemas[sourceTable]); current != "" && snapshot.schemaFingerprint != current {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}
	if m.incarnation == nil {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}
	destinationState := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindDestination}]
	if !destinationState.complete || destinationState.destTable != m.destTables[sourceTable] ||
		destinationState.snapshotEpoch != snapshot.snapshotEpoch || compareCDCPositions(destinationState.position, snapshot.position) != 0 {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}
	currentDestination, exists, err := m.currentDestinationIncarnation(ctx, sourceTable)
	if err != nil {
		return cdcResumeCertificate{}, cdcResumeRejected, err
	}
	if !exists || currentDestination != destinationState.incarnation {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}
	destSchema, err := m.dest.GetTableSchema(ctx, m.destTables[sourceTable])
	if err != nil {
		return cdcResumeCertificate{}, cdcResumeRejected, fmt.Errorf("failed to verify CDC destination table %q: %w", m.destTables[sourceTable], err)
	}
	if destSchema == nil {
		return cdcResumeCertificate{}, cdcResumeRejected, nil
	}

	certificate := cdcResumeCertificate{
		position:          snapshot.position,
		snapshotPosition:  snapshot.position,
		incarnation:       snapshot.incarnation,
		schemaFingerprint: snapshot.schemaFingerprint,
		destIncarnation:   destinationState.incarnation,
	}
	checkpoint := states[cdcStateKey{runID: runID, kind: cdcStateKindCheckpoint}]
	if checkpoint.complete && compareCDCPositions(checkpoint.position, snapshot.position) > 0 {
		certificate.position = checkpoint.position
	}
	return certificate, cdcResumeAccepted, nil
}

func (m *CDCStateManager) acceptResumeCertificate(sourceTable string, certificate cdcResumeCertificate) string {
	m.knownComplete[sourceTable] = certificate.snapshotPosition
	m.knownIncarnations[sourceTable] = certificate.incarnation
	m.knownSchemas[sourceTable] = certificate.schemaFingerprint
	m.knownDestinations[sourceTable] = certificate.destIncarnation
	return certificate.position
}

// resumeFromCompletedGeneration looks past generations whose run was killed
// before it certified anything. Every skipped run must prove it resumed a keyed
// merge without starting a replacement snapshot; a destination cursor alone
// cannot distinguish a certified snapshot from a partial reload.
func (m *CDCStateManager) resumeFromCompletedGeneration(ctx context.Context, sourceTable string) (string, error) {
	// A table the interrupted run never marked was not part of it. Its changes
	// were never decoded, so no older certificate can account for them.
	latest, tracked := m.states[cdcStateKey{runID: onlyCDCStateRun(m.runs), sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
	if !tracked || !latest.resuming || latest.snapshotEpoch > 0 {
		return "", nil
	}
	// Without snapshots, keyed replay can safely repeat partially committed
	// merges, including a baseline whose untouched rows still have NULL LSNs.
	var destinationPosition string
	if !m.neverSnapshot {
		var proven bool
		var err error
		destinationPosition, proven, err = m.destinationCDCPosition(ctx, sourceTable)
		if err != nil || !proven {
			return "", err
		}
	}
	for _, generation := range m.generationsDescending() {
		if generation >= m.generation {
			continue
		}
		if m.refresh != nil && generation < m.refresh.Generation {
			break
		}
		runs, states := m.reducedGeneration(generation)
		if len(runs) != 1 {
			return "", nil
		}
		snapshot, tracked := states[cdcStateKey{runID: onlyCDCStateRun(runs), sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
		if !tracked {
			return "", nil
		}
		certificate, outcome, err := m.evaluateGeneration(ctx, sourceTable, runs, states)
		if err != nil {
			return "", err
		}
		switch outcome {
		case cdcResumeAccepted:
			// The interrupted run merged changes this certificate cannot
			// account for, so the target it describes is gone.
			if !m.neverSnapshot && compareCDCPositions(destinationPosition, certificate.position) > 0 {
				return "", nil
			}
			return m.acceptResumeCertificate(sourceTable, certificate), nil
		case cdcResumeRejected:
			return "", nil
		case cdcResumeUnproven:
			// This generation was interrupted too. Keep looking, unless it had
			// already started replacing the table's snapshot.
			if !snapshot.resuming || snapshot.snapshotEpoch > 0 {
				return "", nil
			}
		}
	}
	return "", nil
}

// destinationCDCPosition reports the newest CDC position the destination table
// actually holds. An empty target, an unreadable cursor, or a destination that
// cannot report one is not evidence about what an interrupted run left behind.
func (m *CDCStateManager) destinationCDCPosition(ctx context.Context, sourceTable string) (string, bool, error) {
	provider, ok := m.dest.(destination.CDCResumeProvider)
	if !ok {
		return "", false, nil
	}
	destTable := m.destTables[sourceTable]
	position, err := provider.GetMaxCDCLSN(ctx, destTable)
	if err != nil {
		return "", false, fmt.Errorf("failed to inspect CDC cursor for destination table %q: %w", destTable, err)
	}
	if !cdcStatePositionValid(position) {
		return "", false, nil
	}
	return position, true, nil
}

func (m *CDCStateManager) currentDestinationIncarnation(ctx context.Context, sourceTable string) (string, bool, error) {
	if m.incarnation == nil {
		return "", false, nil
	}
	incarnation, exists, err := m.incarnation.CDCTargetIncarnation(ctx, m.destTables[sourceTable])
	if err != nil {
		return "", false, fmt.Errorf("failed to verify CDC destination table %q incarnation: %w", m.destTables[sourceTable], err)
	}
	if !exists {
		return "", false, nil
	}
	return cdcDestinationIncarnationDigest(incarnation), true, nil
}

// HasCDCState checks whether a connector has entered destination-managed state,
// including runs whose snapshot has not completed. It does not create metadata.
func HasCDCState(ctx context.Context, dest destination.Destination, connectorID, stagingDataset string) (bool, error) {
	reader, ok := dest.(destination.CDCStateReader)
	if !ok {
		return false, nil
	}
	entries, err := reader.LoadCDCState(ctx, managedCDCStateTableName(dest, cdcStateTableName, stagingDataset), connectorID)
	if err != nil {
		return false, fmt.Errorf("failed to detect destination-managed CDC state: %w", err)
	}
	return len(entries) > 0, nil
}

// StateEmpty reports whether this connector has no state events at all. Once
// state exists, an empty resume position can mean a crashed or conflicting run
// and must force a snapshot instead of trusting a potentially partial
// destination table.
func (m *CDCStateManager) StateEmpty(ctx context.Context) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.load(ctx); err != nil {
		return false, err
	}
	return len(m.entries) == 0, nil
}

// ResolveSnapshotMode makes the no-snapshot policy sticky across generations.
func (m *CDCStateManager) ResolveSnapshotMode(ctx context.Context, requested string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.load(ctx); err != nil {
		return "", err
	}
	if m.neverSnapshot && requested == "auto" {
		return "", fmt.Errorf("this CDC connector has a durable never-snapshot policy; automatic snapshots cannot be enabled")
	}
	m.neverSnapshot = m.neverSnapshot || requested == "never"
	if m.neverSnapshot {
		return "never", nil
	}
	return "auto", nil
}

// AdoptBaseline certifies an explicitly supplied external snapshot boundary.
// The caller has validated and prepared the existing keyed targets, without
// replacing their data. No WAL may be acknowledged before this succeeds.
func (m *CDCStateManager) AdoptBaseline(ctx context.Context, positions map[string]string) error {
	if err := m.Persist(ctx, source.CDCStateCommitToken{SnapshotPositions: positions}); err != nil {
		return err
	}
	for table := range positions {
		if position, err := m.ResumePositionForKeyedMerge(ctx, table); err != nil {
			return err
		} else if position == "" {
			return fmt.Errorf("failed to certify external CDC baseline for %s", table)
		}
	}
	return nil
}

// BeginRun starts a new CDC state generation for registered tables.
func (m *CDCStateManager) BeginRun(ctx context.Context, fullRefresh bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.prepareTable(ctx); err != nil {
		return err
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if err := m.load(ctx); err != nil {
		return err
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	if fullRefresh && m.neverSnapshot {
		return fmt.Errorf("full refresh is prohibited by this CDC connector's never-snapshot policy")
	}
	if fullRefresh {
		m.knownComplete = make(map[string]string)
		m.keyedResumes = make(map[string]bool)
		m.knownIncarnations = make(map[string]string)
		m.knownDestinations = make(map[string]string)
	}
	m.snapshotEpochs = make(map[string]uint64)
	m.generation++
	runID, err := newCDCStateRunID()
	if err != nil {
		return err
	}
	m.runID = runID
	m.runs = map[string]struct{}{runID: {}}
	m.states = make(map[cdcStateKey]reducedCDCState)
	runEvent := m.newStateWriteEvent("", "", cdcStateKindRun, m.generation, cdcStateStatusInProgress, zeroCDCPosition)
	if m.refresh != nil {
		runEvent.entry.DestinationTable = "refresh:" + m.refresh.writer.connectorID
	}
	m.runEventID = runEvent.entry.EventID
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	runEvents := []cdcStateWriteEvent{runEvent}
	if m.neverSnapshot {
		runEvents = append(runEvents, m.newStateWriteEvent("", "", cdcStateKindNeverSnapshot, m.generation, destination.CDCStateStatusComplete, zeroCDCPosition))
	}
	if err := m.writeStateEvents(ctx, runEvents); err != nil {
		return err
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	m.started = true

	tables := make([]string, 0, len(m.destTables))
	for table := range m.destTables {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	events := make([]cdcStateWriteEvent, 0, len(tables))
	for _, sourceTable := range tables {
		status := cdcStateStatusInProgress
		if m.keyedResumes[sourceTable] && m.knownComplete[sourceTable] != "" {
			status = cdcStateStatusResuming
		}
		events = append(events, m.newStateWriteEvent(sourceTable, m.destTables[sourceTable], cdcStateKindSnapshot, m.generation, status, zeroCDCPosition))
	}
	if err := m.writeStateEvents(ctx, events); err != nil {
		return err
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	m.pruneSuperseded(ctx)
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	return nil
}

func (m *CDCStateManager) Persist(ctx context.Context, token source.CDCStateCommitToken) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.started || m.generation == 0 {
		return fmt.Errorf("CDC state run has not started")
	}
	if token.Position != "" && !cdcStatePositionValid(token.Position) {
		return fmt.Errorf("invalid CDC checkpoint position %q", token.Position)
	}
	for table, position := range token.SnapshotPositions {
		if !cdcStatePositionValid(position) {
			return fmt.Errorf("invalid CDC snapshot position %q for %s", position, table)
		}
	}
	for table := range token.SnapshotIncarnations {
		if _, ok := token.SnapshotPositions[table]; !ok {
			return fmt.Errorf("CDC snapshot incarnation provided without a snapshot position for %s", table)
		}
	}
	for table := range token.SnapshotSchemas {
		if _, ok := token.SnapshotPositions[table]; !ok {
			return fmt.Errorf("CDC snapshot schema provided without a snapshot position for %s", table)
		}
	}
	fence, err := m.fenceReader.LoadCDCStateFence(ctx, m.stateTable, m.connectorID)
	if err != nil {
		return fmt.Errorf("failed to load CDC state ownership fence: %w", err)
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	logicalRunEventIDs := uniqueCDCStateEventIDs(fence.RunEventIDs)
	if fence.Generation != m.generation || len(logicalRunEventIDs) != 1 || logicalRunEventIDs[0] != m.runEventID {
		ownershipErr := fmt.Errorf("CDC state run %s lost exclusive ownership of generation %d", m.runID, m.generation)
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		return m.invalidateAfterFenceLoss(ctx, fence, ownershipErr)
	}

	positions := make(map[string]string, len(token.SnapshotPositions)+len(m.knownComplete))
	for table, position := range token.SnapshotPositions {
		positions[table] = position
	}
	for table, position := range m.knownComplete {
		if _, snapshotted := positions[table]; snapshotted {
			continue
		}
		if token.Position != "" && compareCDCPositions(token.Position, position) > 0 {
			position = token.Position
		}
		positions[table] = position
	}

	tables := make([]string, 0, len(positions))
	for table := range positions {
		tables = append(tables, table)
	}
	sort.Strings(tables)
	capturedDestinations := make(map[string]string, len(tables))
	if m.incarnation != nil {
		for sourceTable, known := range m.knownDestinations {
			if _, freshSnapshot := token.SnapshotPositions[sourceTable]; freshSnapshot {
				continue
			}
			current, exists, err := m.currentDestinationIncarnation(ctx, sourceTable)
			if err != nil {
				return err
			}
			if !exists || current != known {
				return fmt.Errorf("CDC destination table %q was replaced after its completed snapshot", m.destTables[sourceTable])
			}
			capturedDestinations[sourceTable] = current
		}
		for _, sourceTable := range tables {
			current, exists, err := m.currentDestinationIncarnation(ctx, sourceTable)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("CDC destination table %q disappeared before state persistence", m.destTables[sourceTable])
			}
			_, freshSnapshot := token.SnapshotPositions[sourceTable]
			if bound := m.boundDestinations[sourceTable]; freshSnapshot && bound != "" && current != bound {
				return fmt.Errorf("CDC destination table %q was replaced during its snapshot", m.destTables[sourceTable])
			}
			if known := m.knownDestinations[sourceTable]; known != "" && !freshSnapshot && current != known {
				return fmt.Errorf("CDC destination table %q was replaced after its completed snapshot", m.destTables[sourceTable])
			}
			capturedDestinations[sourceTable] = current
		}
	}

	events := make([]cdcStateWriteEvent, 0, len(tables)*2+1)
	if token.Position != "" {
		events = append(events, m.newStateWriteEvent("", "", cdcStateKindCheckpoint, m.generation, destination.CDCStateStatusComplete, token.Position))
	}
	for _, sourceTable := range tables {
		destTable, ok := m.destTables[sourceTable]
		if !ok {
			return fmt.Errorf("CDC state is not registered for source table %q", sourceTable)
		}
		position := positions[sourceTable]
		incarnation := token.SnapshotIncarnations[sourceTable]
		if incarnation == "" {
			incarnation = m.knownIncarnations[sourceTable]
		}
		if incarnation == "" {
			incarnation = m.currentIncarnations[sourceTable]
		}
		if current := m.currentIncarnations[sourceTable]; current != "" && incarnation != current {
			return fmt.Errorf("CDC snapshot for %s has source incarnation %q, want %q", sourceTable, incarnation, current)
		}
		schemaFingerprint := token.SnapshotSchemas[sourceTable]
		if schemaFingerprint == "" {
			schemaFingerprint = m.knownSchemas[sourceTable]
		}
		if schemaFingerprint == "" {
			schemaFingerprint = m.currentSchemas[sourceTable]
		}
		schemaFingerprint = compactSchemaFingerprint(schemaFingerprint)
		if current := compactSchemaFingerprint(m.currentSchemas[sourceTable]); current != "" && schemaFingerprint != current {
			return fmt.Errorf("CDC snapshot for %s has source schema fingerprint %q, want %q", sourceTable, schemaFingerprint, current)
		}
		position = encodeCDCStatePositionWithSchema(position, incarnation, schemaFingerprint, m.snapshotEpochs[sourceTable])
		events = append(events, m.newStateWriteEvent(sourceTable, destTable, cdcStateKindSnapshot, m.generation, destination.CDCStateStatusComplete, position))
		if _, completed := token.SnapshotPositions[sourceTable]; completed {
			reset, ok, err := m.snapshotProgressReset(sourceTable, destTable)
			if err != nil {
				return err
			}
			if ok {
				events = append(events, reset)
			}
		}
		if destinationIncarnation := capturedDestinations[sourceTable]; destinationIncarnation != "" {
			destinationPosition := encodeCDCDestinationState(positions[sourceTable], destinationIncarnation, m.snapshotEpochs[sourceTable])
			events = append(events, m.newStateWriteEvent(sourceTable, destTable, cdcStateKindDestination, m.generation, destination.CDCStateStatusComplete, destinationPosition))
		}
	}
	progressEvents, err := m.snapshotProgressEvents(token)
	if err != nil {
		return err
	}
	events = append(events, progressEvents...)
	if err := m.writeStateEvents(ctx, events); err != nil {
		return err
	}
	config.Debug("[CDC STATE] Persisted generation %d checkpoint %q for %d tables", m.generation, token.Position, len(tables))
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	for sourceTable, expected := range capturedDestinations {
		current, exists, err := m.currentDestinationIncarnation(ctx, sourceTable)
		if err != nil {
			return err
		}
		if !exists || current != expected {
			return fmt.Errorf("CDC destination table %q changed while its state was being persisted", m.destTables[sourceTable])
		}
		m.knownDestinations[sourceTable] = expected
		if _, freshSnapshot := token.SnapshotPositions[sourceTable]; freshSnapshot {
			delete(m.boundDestinations, sourceTable)
			delete(m.boundRawDestinations, sourceTable)
		}
	}
	if err := m.completeRefresh(ctx); err != nil {
		return err
	}
	m.pruneSuperseded(ctx)
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	return nil
}

func (m *CDCStateManager) prepareTable(ctx context.Context) error {
	if m.prepared {
		return nil
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	prepare := func() error {
		if preparer, ok := m.dest.(destination.CDCStateTablePreparer); ok {
			return preparer.PrepareCDCStateTable(ctx, m.stateTable, cdcStateSchema)
		}
		return m.dest.PrepareTable(ctx, destination.PrepareOptions{
			Table: m.stateTable, Schema: cdcStateSchema, DropFirst: false, PrimaryKeys: []string{"connector_id", "event_id"},
		})
	}
	migrator, hasMigrator := m.dest.(destination.CDCStatePositionMigrator)
	if err := prepare(); err != nil {
		// A state table created by an older release carries a bounded position
		// column that some destinations (BigQuery) refuse to reconcile against
		// the now-unbounded schema; widen it and retry once.
		if !hasMigrator {
			return fmt.Errorf("failed to prepare shared CDC state table %s: %w", m.stateTable, err)
		}
		if migrateErr := migrator.EnsureCDCStatePositionColumn(ctx, m.stateTable); migrateErr != nil {
			return fmt.Errorf("failed to prepare shared CDC state table %s: %w", m.stateTable,
				errors.Join(err, fmt.Errorf("automatic position-column migration failed: %w", migrateErr)))
		}
		if err := prepare(); err != nil {
			return fmt.Errorf("failed to prepare shared CDC state table %s: %w", m.stateTable, err)
		}
	} else if hasMigrator {
		if err := migrator.EnsureCDCStatePositionColumn(ctx, m.stateTable); err != nil {
			return fmt.Errorf("failed to widen shared CDC state position column in %s: %w", m.stateTable, err)
		}
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	m.prepared = true
	return nil
}

func (m *CDCStateManager) load(ctx context.Context) error {
	if m.loaded {
		return nil
	}
	entries, err := m.reader.LoadCDCState(ctx, m.stateTable, m.connectorID)
	if err != nil {
		return fmt.Errorf("failed to load shared CDC state: %w", err)
	}
	m.entries = append(m.entries[:0], entries...)
	m.invalidateGenerationIndex()
	for _, entry := range entries {
		if entry.StateKind == cdcStateKindNeverSnapshot || entry.StateKind == cdcStateKindBaseline {
			m.neverSnapshot = true
		}
		if entry.Generation > m.generation {
			m.generation = entry.Generation
		}
	}
	for _, entry := range entries {
		if entry.Generation != m.generation {
			continue
		}
		runID, ok := cdcStateRunID(entry.EventID, m.connectorID)
		if !ok {
			continue
		}
		m.runs[runID] = struct{}{}
		key := cdcStateKey{runID: runID, sourceTable: entry.SourceTable, kind: entry.StateKind}
		state := m.states[key]
		if entry.Generation > state.generation {
			state = reducedCDCState{generation: entry.Generation}
		}
		if entry.Generation == state.generation {
			position, incarnation, epoch, valid := decodeCDCStateEntry(entry)
			if !valid {
				m.states[key] = state
				continue
			}
			state = reduceCDCStateEntry(state, entry, position, incarnation, epoch)
		}
		m.states[key] = state
	}
	m.loaded = true
	return nil
}

func newCDCStateRunID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("failed to generate CDC state run ID: %w", err)
	}
	return hex.EncodeToString(raw), nil
}

func onlyCDCStateRun(runs map[string]struct{}) string {
	for runID := range runs {
		return runID
	}
	return ""
}

func cdcStateRunID(eventID, connectorID string) (string, bool) {
	remainder := strings.TrimPrefix(eventID, connectorID+"-")
	separator := strings.IndexByte(remainder, '-')
	if remainder == eventID || separator != 32 {
		return "", false
	}
	runID := remainder[:separator]
	if _, err := hex.DecodeString(runID); err != nil {
		return "", false
	}
	return runID, true
}

func (m *CDCStateManager) newStateWriteEvent(sourceTable, destTable, kind string, generation int64, status, position string) cdcStateWriteEvent {
	return m.newStateWriteEventForRun(m.runID, sourceTable, destTable, kind, generation, status, position)
}

func (m *CDCStateManager) newStateWriteEventForRun(runID, sourceTable, destTable, kind string, generation int64, status, position string) cdcStateWriteEvent {
	now := time.Now().UTC()
	eventSeed := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d\x00%s\x00%s\x00%d", m.connectorID, runID, sourceTable, kind, generation, status, position, now.UnixNano())
	eventID := fmt.Sprintf("%s-%s-%x", m.connectorID, runID, sha256.Sum256([]byte(eventSeed)))
	return cdcStateWriteEvent{
		entry: destination.CDCStateEntry{
			EventID: eventID, SourceTable: sourceTable, DestinationTable: destTable,
			StateKind: kind, Generation: generation, Status: status, Position: position,
		},
		recordedAt: now,
	}
}

func (m *CDCStateManager) writeState(ctx context.Context, sourceTable, destTable, kind string, generation int64, status, position string) error {
	return m.writeStateEvents(ctx, []cdcStateWriteEvent{m.newStateWriteEvent(sourceTable, destTable, kind, generation, status, position)})
}

func (m *CDCStateManager) writeStateEvents(ctx context.Context, events []cdcStateWriteEvent) error {
	for start := 0; start < len(events); start += cdcStateWriteBatchSize {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		end := min(start+cdcStateWriteBatchSize, len(events))
		batchEvents := events[start:end]
		if err := m.writeStateBatch(ctx, batchEvents); err != nil {
			return err
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return err
		}
		for _, event := range batchEvents {
			m.applyWrittenState(event.entry)
		}
	}
	return nil
}

func (m *CDCStateManager) writeStateBatch(ctx context.Context, events []cdcStateWriteEvent) error {
	if len(events) == 0 {
		return nil
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}

	builder := array.NewRecordBuilder(memory.DefaultAllocator, cdcStateSchema.ToArrowSchema())
	defer builder.Release()
	for _, event := range events {
		entry := event.entry
		builder.Field(0).(*array.StringBuilder).Append(entry.EventID)
		builder.Field(1).(*array.StringBuilder).Append(cdcStateVersion)
		builder.Field(2).(*array.StringBuilder).Append(m.connectorID)
		builder.Field(3).(*array.StringBuilder).Append(entry.SourceTable)
		builder.Field(4).(*array.StringBuilder).Append(entry.DestinationTable)
		builder.Field(5).(*array.StringBuilder).Append(entry.StateKind)
		builder.Field(6).(*array.Int64Builder).Append(entry.Generation)
		builder.Field(7).(*array.StringBuilder).Append(entry.Status)
		builder.Field(8).(*array.StringBuilder).Append(entry.Position)
		builder.Field(9).(*array.TimestampBuilder).Append(arrow.Timestamp(event.recordedAt.UnixMicro()))
	}

	record := builder.NewRecordBatch()
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: record}
	close(records)
	writeOpts := destination.WriteOptions{Table: m.stateTable, Schema: cdcStateSchema, Parallelism: 1}
	var err error
	if writer, ok := m.dest.(destination.CDCStateWriter); ok {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			record.Release()
			return err
		}
		err = writer.WriteCDCState(ctx, records, writeOpts)
	} else {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			record.Release()
			return err
		}
		err = m.dest.WriteParallel(ctx, records, writeOpts)
	}
	if err != nil {
		return fmt.Errorf("failed to persist CDC state batch of %d events: %w", len(events), err)
	}
	if err := source.ConnectorLeaseLoss(ctx); err != nil {
		return err
	}
	return nil
}

func (m *CDCStateManager) applyWrittenState(entry destination.CDCStateEntry) {
	runID, ok := cdcStateRunID(entry.EventID, m.connectorID)
	if !ok {
		runID = m.runID
	}
	m.runs[runID] = struct{}{}
	key := cdcStateKey{runID: runID, sourceTable: entry.SourceTable, kind: entry.StateKind}
	state := m.states[key]
	if entry.Generation > state.generation {
		state = reducedCDCState{generation: entry.Generation}
	}
	if entry.Generation == state.generation {
		position, incarnation, epoch, valid := decodeCDCStateEntry(entry)
		if valid {
			state = reduceCDCStateEntry(state, entry, position, incarnation, epoch)
		}
	}
	m.states[key] = state
	m.entries = append(m.entries, entry)
	m.invalidateGenerationIndex()
	if entry.StateKind == cdcStateKindSnapshot && entry.Status == destination.CDCStateStatusComplete {
		delete(m.knownComplete, entry.SourceTable)
	}
}

func reduceCDCStateEntry(state reducedCDCState, entry destination.CDCStateEntry, position, incarnation string, epoch uint64) reducedCDCState {
	_, _, schemaFingerprint, _ := decodeCDCStatePositionWithSchema(entry.Position)
	if entry.StateKind == cdcStateKindSnapshot || entry.StateKind == cdcStateKindDestination {
		if epoch < state.snapshotEpoch {
			return state
		}
		if epoch > state.snapshotEpoch {
			state.complete = false
			state.resuming = false
			state.position = ""
			state.incarnation = incarnation
			state.schemaFingerprint = schemaFingerprint
			state.destTable = entry.DestinationTable
			state.snapshotEpoch = epoch
		}
	}
	if entry.StateKind == cdcStateKindSnapshot && entry.Status == cdcStateStatusResuming && epoch == 0 {
		state.resuming = true
	}
	if entry.Status != destination.CDCStateStatusComplete {
		return state
	}
	state.complete = true
	state.destTable = entry.DestinationTable
	if state.position == "" || compareCDCPositions(position, state.position) > 0 ||
		(entry.StateKind == cdcStateKindDestination && compareCDCPositions(position, state.position) == 0) {
		state.position = position
		state.incarnation = incarnation
		state.schemaFingerprint = schemaFingerprint
	}
	return state
}

func (m *CDCStateManager) invalidateAfterFenceLoss(ctx context.Context, observed destination.CDCStateFence, ownershipErr error) error {
	floor := max(m.generation, observed.Generation)
	for attempt := 0; attempt < cdcStateInvalidationMax; attempt++ {
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return errors.Join(ownershipErr, err)
		}
		runID, err := newCDCStateRunID()
		if err != nil {
			return errors.Join(ownershipErr, fmt.Errorf("failed to create CDC recovery invalidation: %w", err))
		}
		generation := floor + 1
		event := m.newStateWriteEventForRun(runID, "", "", cdcStateKindRun, generation, cdcStateStatusInProgress, zeroCDCPosition)
		if err := m.writeStateBatch(ctx, []cdcStateWriteEvent{event}); err != nil {
			return errors.Join(ownershipErr, fmt.Errorf("failed to persist CDC recovery invalidation at generation %d: %w", generation, err))
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return errors.Join(ownershipErr, err)
		}
		m.applyWrittenState(event.entry)

		fence, err := m.fenceReader.LoadCDCStateFence(ctx, m.stateTable, m.connectorID)
		if err != nil {
			return errors.Join(ownershipErr, fmt.Errorf("failed to verify CDC recovery invalidation at generation %d: %w", generation, err))
		}
		if err := source.ConnectorLeaseLoss(ctx); err != nil {
			return errors.Join(ownershipErr, err)
		}
		logicalIDs := uniqueCDCStateEventIDs(fence.RunEventIDs)
		if fence.Generation == generation {
			if len(logicalIDs) > 1 || (len(logicalIDs) == 1 && logicalIDs[0] == event.entry.EventID) {
				return fmt.Errorf("%w; invalidated destination CDC state at generation %d", ownershipErr, generation)
			}
		}
		floor = max(generation, fence.Generation)
		if err := ctx.Err(); err != nil {
			return errors.Join(ownershipErr, fmt.Errorf("CDC recovery invalidation was superseded through generation %d: %w", floor, err))
		}
	}
	return errors.Join(ownershipErr, fmt.Errorf("CDC recovery invalidation could not become the latest fence after %d attempts (last generation %d)", cdcStateInvalidationMax, floor))
}

func uniqueCDCStateEventIDs(eventIDs []string) []string {
	seen := make(map[string]struct{}, len(eventIDs))
	unique := make([]string, 0, len(eventIDs))
	for _, eventID := range eventIDs {
		if _, ok := seen[eventID]; ok {
			continue
		}
		seen[eventID] = struct{}{}
		unique = append(unique, eventID)
	}
	sort.Strings(unique)
	return unique
}

func (m *CDCStateManager) pruneSuperseded(ctx context.Context) {
	if source.ConnectorLeaseLoss(ctx) != nil {
		return
	}
	stale := m.supersededEventIDs()
	if len(stale) == 0 {
		m.cleanupDue = false
		return
	}
	if !m.cleanupDue && len(stale) < cdcStatePruneThreshold {
		return
	}

	deleted := make(map[string]struct{}, len(stale))
	for len(stale) > 0 {
		if source.ConnectorLeaseLoss(ctx) != nil {
			break
		}
		if err := ctx.Err(); err != nil {
			config.Debug("[CDC STATE] Stopped pruning superseded events: %v", err)
			break
		}
		batchSize := min(len(stale), m.pruneBatchSize)
		pruneBatch := stale[:batchSize]
		if source.ConnectorLeaseLoss(ctx) != nil {
			break
		}
		if err := m.pruner.DeleteCDCStateEvents(ctx, m.stateTable, m.connectorID, pruneBatch); err != nil {
			config.Debug("[CDC STATE] Failed to prune %d superseded events: %v", len(pruneBatch), err)
			break
		}
		if source.ConnectorLeaseLoss(ctx) != nil {
			break
		}
		for _, eventID := range pruneBatch {
			deleted[eventID] = struct{}{}
		}
		stale = stale[batchSize:]
	}
	if len(deleted) > 0 {
		kept := m.entries[:0]
		for _, entry := range m.entries {
			if _, ok := deleted[entry.EventID]; !ok {
				kept = append(kept, entry)
			}
		}
		m.entries = kept
		m.invalidateGenerationIndex()
	}
	m.cleanupDue = len(stale) > 0
}

func (m *CDCStateManager) supersededEventIDs() []string {
	// A conflicting run is evidence that the generation cannot safely resume.
	// Preserve every event until a later uncontested run supersedes it.
	if len(m.runs) != 1 {
		return nil
	}
	if _, ok := m.runs[m.runID]; !ok {
		return nil
	}

	retained := m.retainedResumeGenerations()
	keep := make(map[cdcStateKey]destination.CDCStateEntry)
	for _, entry := range m.entries {
		if !cdcStateEntryPositionValid(entry) {
			continue
		}
		if _, ok := retained[entry.Generation]; ok {
			continue
		}
		runID, ok := cdcStateRunID(entry.EventID, m.connectorID)
		if !ok || entry.Generation != m.generation || runID != m.runID {
			continue
		}
		key := cdcStateKey{runID: runID, sourceTable: entry.SourceTable, kind: entry.StateKind}
		current, exists := keep[key]
		if !exists || preferCDCStateEntry(entry, current) {
			keep[key] = entry
		}
	}

	keepIDs := make(map[string]struct{}, len(keep))
	for _, entry := range keep {
		keepIDs[entry.EventID] = struct{}{}
	}
	stale := make([]string, 0, len(m.entries)-len(keepIDs))
	for _, entry := range m.entries {
		// Keep policy evidence even if a failed run only persisted its run marker.
		if entry.StateKind == cdcStateKindNeverSnapshot {
			key := cdcStateKey{runID: m.runID, kind: cdcStateKindNeverSnapshot}
			if _, exists := keep[key]; !exists {
				continue
			}
		}
		if _, ok := retained[entry.Generation]; ok {
			continue
		}
		if _, ok := keepIDs[entry.EventID]; !ok && entry.EventID != "" && cdcStateEntryPositionValid(entry) {
			stale = append(stale, entry.EventID)
		}
	}
	return append(stale, m.supersededSnapshotProgress()...)
}

// retainedResumeGenerations names the generations that still hold the newest
// certificate for a table this generation has not certified yet. Pruning them
// would leave a run that is killed before Persist with nothing to resume from.
func (m *CDCStateManager) retainedResumeGenerations() map[int64]struct{} {
	retained := make(map[int64]struct{})
	pending := make(map[string]string, len(m.destTables))
	for sourceTable, destTable := range m.destTables {
		if !generationCertifies(m.runs, m.states, sourceTable, destTable) {
			pending[sourceTable] = destTable
		}
	}
	if len(pending) == 0 {
		return retained
	}
	for _, generation := range m.generationsDescending() {
		if generation >= m.generation {
			continue
		}
		runs, states := m.reducedGeneration(generation)
		for sourceTable, destTable := range pending {
			if generationCertifies(runs, states, sourceTable, destTable) {
				retained[generation] = struct{}{}
				delete(pending, sourceTable)
			}
		}
		if len(pending) == 0 {
			break
		}
	}
	return retained
}

// generationCertifies reports whether a generation completed both halves of the
// proof for a table: the snapshot it wrote and the target it wrote it to.
func generationCertifies(
	runs map[string]struct{},
	states map[cdcStateKey]reducedCDCState,
	sourceTable, destTable string,
) bool {
	if len(runs) != 1 {
		return false
	}
	runID := onlyCDCStateRun(runs)
	snapshot := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindSnapshot}]
	destinationState := states[cdcStateKey{runID: runID, sourceTable: sourceTable, kind: cdcStateKindDestination}]
	return snapshot.complete && destinationState.complete &&
		snapshot.destTable == destTable && destinationState.destTable == destTable &&
		snapshot.snapshotEpoch == destinationState.snapshotEpoch &&
		compareCDCPositions(snapshot.position, destinationState.position) == 0
}

func (m *CDCStateManager) invalidateGenerationIndex() {
	m.generations = nil
	m.generationRuns = nil
	m.generationStates = nil
}

func (m *CDCStateManager) generationsDescending() []int64 {
	if m.generations != nil {
		return m.generations
	}
	seen := make(map[int64]struct{}, len(m.entries))
	generations := make([]int64, 0, len(m.entries))
	for _, entry := range m.entries {
		if _, ok := seen[entry.Generation]; ok {
			continue
		}
		seen[entry.Generation] = struct{}{}
		generations = append(generations, entry.Generation)
	}
	sort.Slice(generations, func(i, j int) bool {
		return generations[i] > generations[j]
	})
	m.generations = generations
	return m.generations
}

// reducedGeneration reduces one generation the way load reduces the newest one.
// Results are memoised because resume walks it once per registered table.
func (m *CDCStateManager) reducedGeneration(generation int64) (map[string]struct{}, map[cdcStateKey]reducedCDCState) {
	if runs, ok := m.generationRuns[generation]; ok {
		return runs, m.generationStates[generation]
	}
	runs := make(map[string]struct{})
	states := make(map[cdcStateKey]reducedCDCState)
	for _, entry := range m.entries {
		if entry.Generation != generation {
			continue
		}
		runID, ok := cdcStateRunID(entry.EventID, m.connectorID)
		if !ok {
			continue
		}
		runs[runID] = struct{}{}
		key := cdcStateKey{runID: runID, sourceTable: entry.SourceTable, kind: entry.StateKind}
		state := states[key]
		if entry.Generation > state.generation {
			state = reducedCDCState{generation: entry.Generation}
		}
		if position, incarnation, epoch, valid := decodeCDCStateEntry(entry); valid {
			state = reduceCDCStateEntry(state, entry, position, incarnation, epoch)
		}
		states[key] = state
	}
	if m.generationRuns == nil {
		m.generationRuns = make(map[int64]map[string]struct{})
		m.generationStates = make(map[int64]map[cdcStateKey]reducedCDCState)
	}
	m.generationRuns[generation] = runs
	m.generationStates[generation] = states
	return runs, states
}

func preferCDCStateEntry(candidate, current destination.CDCStateEntry) bool {
	if candidate.StateKind == current.StateKind &&
		(candidate.StateKind == cdcStateKindSnapshot || candidate.StateKind == cdcStateKindDestination) {
		_, _, candidateEpoch, _ := decodeCDCStateEntry(candidate)
		_, _, currentEpoch, _ := decodeCDCStateEntry(current)
		if candidateEpoch != currentEpoch {
			return candidateEpoch > currentEpoch
		}
	}
	if candidate.Status != current.Status {
		return candidate.Status == destination.CDCStateStatusComplete
	}
	if candidate.Position != current.Position {
		candidatePosition, _, _, candidateValid := decodeCDCStateEntry(candidate)
		currentPosition, _, _, currentValid := decodeCDCStateEntry(current)
		if candidateValid && currentValid {
			if compared := compareCDCPositions(candidatePosition, currentPosition); compared != 0 {
				return compared > 0
			}
		}
	}
	return candidate.EventID > current.EventID
}

func cdcStatePositionValid(position string) bool {
	position, _, _ = decodeCDCStatePosition(position)
	if _, err := pglogrepl.ParseLSN(position); err == nil {
		return true
	}
	return mysqlCDCStatePositionRE.MatchString(position) || mssqlCDCStatePositionRE.MatchString(position) || mssqlCTStatePositionRE.MatchString(position)
}

func cdcStateEntryPositionValid(entry destination.CDCStateEntry) bool {
	_, _, _, valid := decodeCDCStateEntry(entry)
	return valid
}

func decodeCDCStateEntry(entry destination.CDCStateEntry) (position, incarnation string, epoch uint64, valid bool) {
	if entry.StateKind == cdcStateKindDestination {
		position, incarnation, epoch, valid = decodeCDCDestinationState(entry.Position)
		return position, incarnation, epoch, valid
	}
	position, incarnation, epoch = decodeCDCStatePosition(entry.Position)
	return position, incarnation, epoch, cdcStatePositionValid(entry.Position)
}

func compareCDCPositions(left, right string) int {
	left, _, _ = decodeCDCStatePosition(left)
	right, _, _ = decodeCDCStatePosition(right)
	leftLSN, leftErr := pglogrepl.ParseLSN(left)
	rightLSN, rightErr := pglogrepl.ParseLSN(right)
	if leftErr != nil || rightErr != nil {
		if mysqlCDCStatePositionRE.MatchString(left) && mysqlCDCStatePositionRE.MatchString(right) {
			return strings.Compare(left, right)
		}
		// SQL Server CDC positions and Change Tracking versions are
		// fixed-width, so lexicographic order preserves position order.
		if (mssqlCDCStatePositionRE.MatchString(left) && mssqlCDCStatePositionRE.MatchString(right)) ||
			(mssqlCTStatePositionRE.MatchString(left) && mssqlCTStatePositionRE.MatchString(right)) {
			return strings.Compare(left, right)
		}
		return 0
	}
	switch {
	case leftLSN < rightLSN:
		return -1
	case leftLSN > rightLSN:
		return 1
	default:
		return 0
	}
}

var mysqlCDCStatePositionRE = regexp.MustCompile(`^\d{20}:[^:]+:\d{20}:\d{20}(?::l1:[A-Za-z0-9_-]+:[A-Za-z0-9_-]*)?$`)

var mssqlCTStatePositionRE = regexp.MustCompile(`^[0-9]{20}$`)

// mssqlCDCStatePositionRE matches SQL Server CDC stored positions:
// start LSN and seqval as fixed-width uppercase hex plus a two-digit
// operation/completeness byte (see pkg/source/mssql_cdc formatStoredLSN).
var mssqlCDCStatePositionRE = regexp.MustCompile(`^[0-9A-F]{20}:[0-9A-F]{20}:\d{2}$`)

const (
	cdcStateIncarnationSeparator   = ";incarnation="
	cdcStateSchemaSeparator        = ";schema="
	cdcStateSnapshotEpochSeparator = ";epoch="
	cdcStateCompactIncarnation     = ";i="
	cdcStateCompactSchema          = ";s="
	cdcStateCompactEpoch           = ";e="
)

func encodeCDCStatePositionWithSchema(position, incarnation, schemaFingerprint string, snapshotEpoch uint64) string {
	if schemaFingerprint != "" {
		if oid, err := strconv.ParseUint(incarnation, 10, 64); err == nil {
			incarnation = strconv.FormatUint(oid, 36)
		}
		position += cdcStateCompactIncarnation + incarnation
		position += cdcStateCompactSchema + compactSchemaFingerprint(schemaFingerprint)
		if snapshotEpoch != 0 {
			position += cdcStateCompactEpoch + strconv.FormatUint(snapshotEpoch, 36)
		}
		return position
	}
	if incarnation != "" {
		position += cdcStateIncarnationSeparator + incarnation
	}
	if schemaFingerprint != "" {
		position += cdcStateSchemaSeparator + schemaFingerprint
	}
	if snapshotEpoch != 0 {
		position += cdcStateSnapshotEpochSeparator + strconv.FormatUint(snapshotEpoch, 16)
	}
	return position
}

func decodeCDCStatePosition(position string) (string, string, uint64) {
	lsn, incarnation, _, epoch := decodeCDCStatePositionWithSchema(position)
	return lsn, incarnation, epoch
}

func decodeCDCStatePositionWithSchema(position string) (string, string, string, uint64) {
	if strings.Contains(position, cdcStateCompactSchema) {
		withoutEpoch, encodedEpoch, hasEpoch := strings.Cut(position, cdcStateCompactEpoch)
		var epoch uint64
		if hasEpoch {
			parsed, err := strconv.ParseUint(encodedEpoch, 36, 64)
			if err != nil {
				return position, "", "", 0
			}
			epoch = parsed
		}
		withoutSchema, schemaFingerprint, hasSchema := strings.Cut(withoutEpoch, cdcStateCompactSchema)
		lsn, incarnation, hasIncarnation := strings.Cut(withoutSchema, cdcStateCompactIncarnation)
		if !hasSchema || !hasIncarnation {
			return position, "", "", 0
		}
		if oid, err := strconv.ParseUint(incarnation, 36, 64); err == nil {
			incarnation = strconv.FormatUint(oid, 10)
		}
		return lsn, incarnation, schemaFingerprint, epoch
	}
	withoutEpoch, encodedEpoch, hasEpoch := strings.Cut(position, cdcStateSnapshotEpochSeparator)
	var epoch uint64
	if hasEpoch {
		parsed, err := strconv.ParseUint(encodedEpoch, 16, 64)
		if err != nil {
			return position, "", "", 0
		}
		epoch = parsed
	}
	withoutSchema, schemaFingerprint, _ := strings.Cut(withoutEpoch, cdcStateSchemaSeparator)
	lsn, incarnation, _ := strings.Cut(withoutSchema, cdcStateIncarnationSeparator)
	return lsn, incarnation, schemaFingerprint, epoch
}

func compactSchemaFingerprint(fingerprint string) string {
	const encodedLength = 18
	if len(fingerprint) <= encodedLength {
		return fingerprint
	}
	return fingerprint[:encodedLength]
}

func cdcDestinationIncarnationDigest(incarnation string) string {
	sum := sha256.Sum256([]byte(incarnation))
	return hex.EncodeToString(sum[:10])
}

func encodeCDCDestinationState(position, incarnation string, snapshotEpoch uint64) string {
	return strconv.FormatUint(snapshotEpoch, 16) + ":" + incarnation + ":" + position
}

func decodeCDCDestinationState(encoded string) (position, incarnation string, snapshotEpoch uint64, valid bool) {
	parts := strings.SplitN(encoded, ":", 3)
	if len(parts) != 3 || len(parts[1]) != 20 {
		return "", "", 0, false
	}
	epoch, err := strconv.ParseUint(parts[0], 16, 64)
	if err != nil {
		return "", "", 0, false
	}
	if _, err := hex.DecodeString(parts[1]); err != nil {
		return "", "", 0, false
	}
	if !cdcStatePositionValid(parts[2]) {
		return "", "", 0, false
	}
	return parts[2], parts[1], epoch, true
}
