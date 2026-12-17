package mysql

import (
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	vreplication "vitess.io/vitess/go/mysql/replication"
	"vitess.io/vitess/go/sqltypes"
	"vitess.io/vitess/go/vt/grpcclient"
	binlogdatapb "vitess.io/vitess/go/vt/proto/binlogdata"
	querypb "vitess.io/vitess/go/vt/proto/query"
	topodatapb "vitess.io/vitess/go/vt/proto/topodata"
	vtgatepb "vitess.io/vitess/go/vt/proto/vtgate"
	vtgateservicepb "vitess.io/vitess/go/vt/proto/vtgateservice"
)

// VitessCDCSource captures changes from a Vitess keyspace using the VStream gRPC
// API exposed by vtgate. Vitess does not expose a standard MySQL binary log, so
// the binlog-based MySQLCDCSource cannot be used; VStream provides a consistent
// copy (snapshot) phase followed by a streaming phase, with position tracked by
// a VGTID (a set of per-shard GTIDs).
//
// It emits the same Arrow batches and CDC metadata columns (_cdc_lsn,
// _cdc_deleted, _cdc_synced_at) as the other CDC sources, reusing the in-package
// change-buffer and batching helpers. Two connections are used: a MySQL
// connection over vtgate's wire protocol for schema/PK discovery, and a vtgate
// gRPC connection for change capture.
type VitessCDCSource struct {
	db         *sql.DB
	keyspace   string
	destSchema string
	selection  *source.TableSelection
	grpcTarget string
	grpcCreds  credentials.TransportCredentials
}

func NewVitessCDCSource() *VitessCDCSource {
	return &VitessCDCSource{}
}

func (s *VitessCDCSource) Schemes() []string {
	return []string{"vitess+cdc"}
}

func (s *VitessCDCSource) Connect(ctx context.Context, uri string) error {
	cfg, normalizedURI, connInfo, err := parseMySQLCDCURI(uri)
	if err != nil {
		return fmt.Errorf("failed to parse Vitess CDC URI: %w", err)
	}
	if connInfo.Database == "" {
		return fmt.Errorf("source URI must include a keyspace for Vitess CDC")
	}

	grpcTarget, err := vitessGRPCTarget(uri, connInfo.Host)
	if err != nil {
		return err
	}

	grpcCreds, err := vitessGRPCTLSCredentials(uri)
	if err != nil {
		return err
	}

	dsn, database, err := uriToDSN(normalizedURI)
	if err != nil {
		return fmt.Errorf("failed to parse MySQL URI: %w", err)
	}

	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return fmt.Errorf("failed to open MySQL connection: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("failed to ping Vitess (vtgate): %w", err)
	}

	s.db = db
	s.keyspace = database
	s.destSchema = cfg.DestSchema
	s.grpcTarget = grpcTarget
	s.grpcCreds = grpcCreds
	return nil
}

func (s *VitessCDCSource) Close(ctx context.Context) error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *VitessCDCSource) HandlesIncrementality() bool {
	return true
}

func (s *VitessCDCSource) SupportsStreaming() bool {
	return true
}

func (s *VitessCDCSource) DefaultStreamingStrategy() config.IncrementalStrategy {
	return config.StrategyMerge
}

func (s *VitessCDCSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("table name is required")
	}

	fullSchema, err := getMySQLSchema(ctx, s.db, s.keyspace, req.Name)
	if err != nil {
		return nil, err
	}
	if err := validateMySQLCDCTableSupported(ctx, s.db, s.keyspace, req.Name); err != nil {
		return nil, err
	}
	tableSchema := addMySQLCDCColumns(fullSchema)

	pks := req.PrimaryKeys
	if len(pks) == 0 {
		pks = tableSchema.PrimaryKeys
	}
	if len(pks) == 0 {
		return nil, fmt.Errorf("table %s has no primary key; provide --primary-key or add a primary key to the source table", req.Name)
	}
	tableSchema.PrimaryKeys = pks

	strategy := config.StrategyMerge
	if req.Strategy != "" && req.Strategy != config.StrategyReplace {
		strategy = req.Strategy
	}

	return &VitessCDCTable{
		source:      s,
		tableName:   req.Name,
		tableSchema: tableSchema,
		primaryKeys: pks,
		strategy:    strategy,
	}, nil
}

func (s *VitessCDCSource) IsMultiTable() bool {
	return true
}

func (s *VitessCDCSource) GetTables(ctx context.Context) ([]source.SourceTableInfo, error) {
	return s.getTables(ctx)
}

// vitessTableSelectionOptions describes how this source names its tables. Names
// are bare, so an optional keyspace prefix is stripped.
var vitessTableSelectionOptions = source.TableSelectionOptions{
	Subject:      "Vitess CDC table",
	Scope:        "the keyspace's tables",
	Canonicalize: bareTableName,
}

// SelectTables restricts this source to the named tables.
func (s *VitessCDCSource) SelectTables(names []string) error {
	selection, err := source.NewTableSelection(names, vitessTableSelectionOptions)
	if err != nil {
		return err
	}
	s.selection = selection
	return nil
}

func (s *VitessCDCSource) getTables(ctx context.Context) ([]source.SourceTableInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT TABLE_NAME
		FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_SCHEMA = ?
		  AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY TABLE_NAME
	`, s.keyspace)
	if err != nil {
		return nil, fmt.Errorf("failed to query Vitess tables: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var inventory []string
	for rows.Next() {
		var tableName string
		if err := rows.Scan(&tableName); err != nil {
			return nil, fmt.Errorf("failed to scan Vitess table: %w", err)
		}
		inventory = append(inventory, tableName)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Resolve before the per-table schema and support checks: an unselected
	// table costs nothing, and a keyless table outside the selection no longer
	// blocks the whole keyspace.
	selected, err := s.selection.Resolve(inventory)
	if err != nil {
		return nil, err
	}

	tables := make([]source.SourceTableInfo, 0, len(selected))
	for _, tableName := range inventory {
		if _, ok := selected[tableName]; !ok {
			continue
		}

		fullSchema, err := getMySQLSchema(ctx, s.db, s.keyspace, tableName)
		if err != nil {
			return nil, fmt.Errorf("failed to get schema for %s: %w", tableName, err)
		}
		if err := validateMySQLCDCTableSupported(ctx, s.db, s.keyspace, tableName); err != nil {
			return nil, err
		}
		tableSchema := addMySQLCDCColumns(fullSchema)
		if len(tableSchema.PrimaryKeys) == 0 {
			return nil, fmt.Errorf("table %s has no primary key; multi-table Vitess CDC requires source primary keys", tableName)
		}

		tables = append(tables, source.SourceTableInfo{
			Name:        tableName,
			Schema:      tableSchema,
			PrimaryKeys: tableSchema.PrimaryKeys,
			DestSchema:  s.destSchema,
		})
	}
	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, table.Name)
	}
	if err := s.selection.Validate(names, nil); err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, fmt.Errorf("no Vitess tables found in keyspace %s", s.keyspace)
	}
	return tables, nil
}

func (s *VitessCDCSource) ReadAll(ctx context.Context, opts source.MultiTableReadOptions) (<-chan source.RecordBatchResult, error) {
	all, err := s.getTables(ctx)
	if err != nil {
		return nil, err
	}

	targets := make([]vitessCDCTarget, 0, len(all))
	resumeByBare := make(map[string]string, len(all))
	for _, info := range all {
		_, bare := parseMySQLTableName(s.keyspace, info.Name)
		targets = append(targets, vitessCDCTarget{bareName: bare, resultName: info.Name, schema: info.Schema})
		if lsn := strings.TrimSpace(opts.CDCResumeLSNs[info.Name]); lsn != "" {
			resumeByBare[bare] = lsn
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("no Vitess tables selected")
	}

	results := make(chan source.RecordBatchResult, 16)
	go func() {
		defer close(results)
		if err := s.runVStream(ctx, targets, resumeByBare, opts.ReadOptions, results); err != nil {
			if opts.Streaming {
				_ = emitMySQLCDCResult(ctx, results, source.RecordBatchResult{Err: err})
				return
			}
			results <- source.RecordBatchResult{Err: err}
		}
	}()
	return results, nil
}

// VitessCDCTable is the single-table SourceTable for Vitess CDC.
type VitessCDCTable struct {
	source      *VitessCDCSource
	tableName   string
	tableSchema *schema.TableSchema
	primaryKeys []string
	strategy    config.IncrementalStrategy
}

func (t *VitessCDCTable) Name() string                         { return t.tableName }
func (t *VitessCDCTable) PrimaryKeys() []string                { return t.primaryKeys }
func (t *VitessCDCTable) IncrementalKey() string               { return "" }
func (t *VitessCDCTable) Strategy() config.IncrementalStrategy { return t.strategy }
func (t *VitessCDCTable) HasKnownSchema() bool                 { return true }

func (t *VitessCDCTable) GetSchema(ctx context.Context) (*schema.TableSchema, error) {
	return t.tableSchema, nil
}

func (t *VitessCDCTable) Read(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	outputSchema := t.tableSchema
	if opts.Schema != nil {
		outputSchema = opts.Schema
	}

	results := make(chan source.RecordBatchResult, 8)
	go func() {
		defer close(results)
		_, bare := parseMySQLTableName(t.source.keyspace, t.tableName)
		target := vitessCDCTarget{bareName: bare, resultName: "", schema: outputSchema}
		resumeByBare := map[string]string{}
		if lsn := strings.TrimSpace(opts.CDCResumeLSN); lsn != "" {
			resumeByBare[bare] = lsn
		}
		if err := t.source.runVStream(ctx, []vitessCDCTarget{target}, resumeByBare, opts, results); err != nil {
			if opts.Streaming {
				_ = emitMySQLCDCResult(ctx, results, source.RecordBatchResult{Err: err})
				return
			}
			results <- source.RecordBatchResult{Err: err}
		}
	}()
	return results, nil
}

type vitessCDCTarget struct {
	bareName   string              // table name as it appears in VStream events
	resultName string              // RecordBatchResult.TableName tag ("" for single-table)
	schema     *schema.TableSchema // output schema including CDC metadata columns
}

type vitessFieldInfo struct {
	fields    []*querypb.Field
	idxByName map[string]int
}

type vitessTxnRow struct {
	bareName string
	values   []interface{}
	deleted  bool
}

// vitessPeekTimeout bounds the short-lived "current position" VStream used to
// establish the batch-capture stop boundary.
const vitessPeekTimeout = 30 * time.Second

// runVStream captures all selected tables in batch mode. A single VStream has a
// single start position, so tables with a stored resume cursor and tables
// without one cannot share a stream. Targets are therefore partitioned: tables
// without a cursor (new tables) get a fresh stream with a consistent copy phase,
// and tables with cursors resume from the oldest stored VGTID (re-delivery to
// tables whose cursor is newer is idempotent via merge). Discarding the stored
// cursors and re-copying everything instead would silently miss deletes that
// happened since those cursors were written.
func (s *VitessCDCSource) runVStream(ctx context.Context, targets []vitessCDCTarget, resumeByBare map[string]string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	if len(targets) == 0 {
		return nil
	}

	plan, err := planVitessStart(targets, resumeByBare)
	if err != nil {
		return err
	}

	shards, err := s.listShards(ctx)
	if err != nil {
		return err
	}
	if len(shards) == 0 {
		return fmt.Errorf("no shards found for keyspace %s", s.keyspace)
	}

	// vtgateconn.Dial is unusable for TLS: its registered gRPC dialer appends an
	// insecure transport credential that overrides whatever we pass, so a TLS-only
	// vtgate (e.g. PlanetScale) is unreachable through it. Dial the vtgate service
	// directly with the resolved credentials. grpcclient.DialContext is reused so
	// the connection keeps Vitess's tuned defaults (16MB max message size,
	// keepalive), which matter for large copy-phase VStream messages.
	cc, err := grpcclient.DialContext(ctx, s.grpcTarget, grpcclient.FailFast(false), grpc.WithTransportCredentials(s.grpcCreds))
	if err != nil {
		return fmt.Errorf("failed to connect to vtgate gRPC at %s: %w", s.grpcTarget, err)
	}
	defer func() { _ = cc.Close() }()

	if opts.Streaming && len(plan.fresh) > 0 && len(plan.resume) > 0 {
		return fmt.Errorf("vitess CDC streaming cannot start with a mix of new tables and resumed tables; " +
			"run once without --stream to establish cursors for the new tables, or use --full-refresh to rebuild all selected tables")
	}

	if len(plan.fresh) > 0 && len(plan.resume) > 0 {
		names := make([]string, 0, len(plan.fresh))
		for _, t := range plan.fresh {
			names = append(names, t.bareName)
		}
		output.Warnf("[WARNING] tables without a stored CDC cursor will be copied fresh: %s; previously synced tables resume from their cursors\n", strings.Join(names, ", "))
	}

	ordinal := plan.ordinal
	if len(plan.fresh) > 0 {
		if err := s.streamVGroup(ctx, cc, plan.fresh, freshVitessVGtid(s.keyspace, shards), false, &ordinal, shards, opts, results, !opts.Streaming); err != nil {
			return err
		}
	}
	if len(plan.resume) > 0 {
		if err := s.streamVGroup(ctx, cc, plan.resume, plan.resumeVGtid, true, &ordinal, shards, opts, results, !opts.Streaming); err != nil {
			return err
		}
	}
	return nil
}

// streamVGroup opens one VStream for a group of tables sharing a start position.
// With stopAtBoundary, the current per-shard positions are captured up front
// and the stream ends once copy has completed and every shard has reached them.
func (s *VitessCDCSource) streamVGroup(ctx context.Context, cc *grpc.ClientConn, targets []vitessCDCTarget, startVGtid *binlogdatapb.VGtid, fromResume bool, ordinal *uint64, shards []string, opts source.ReadOptions, results chan<- source.RecordBatchResult, stopAtBoundary bool) error {
	schemaByTable := make(map[string]*schema.TableSchema, len(targets))
	resultByTable := make(map[string]string, len(targets))
	rules := make([]*binlogdatapb.Rule, 0, len(targets))
	for _, t := range targets {
		schemaByTable[t.bareName] = t.schema
		resultByTable[t.bareName] = t.resultName
		rules = append(rules, &binlogdatapb.Rule{Match: t.bareName, Filter: "select * from " + t.bareName})
	}

	stopByShard := map[string]string{}
	if stopAtBoundary {
		var err error
		stopByShard, err = s.peekVitessPositions(ctx, cc, rules, shards)
		if err != nil {
			return err
		}
	}
	copyPending := vitessPendingCopyShards(startVGtid, fromResume, shards)
	config.Debug("[SOURCE] Vitess CDC: group tables=%d fromResume=%v stop=%v copyPending=%d", len(targets), fromResume, stopByShard, len(copyPending))

	// A resumed group with no interrupted copy that already sits at or beyond the
	// stop boundary has nothing to stream; skip it rather than wait out an idle
	// heartbeat interval.
	if stopAtBoundary && fromResume && len(copyPending) == 0 && vitessCaughtUp(startVGtid, stopByShard, s.keyspace) {
		config.Debug("[SOURCE] Vitess CDC: resume group already caught up; skipping")
		return nil
	}

	cancelStream := func() {}
	defer func() { cancelStream() }()
	var recvCh <-chan vitessVStreamReceiveResult
	openStream := func(from *binlogdatapb.VGtid) error {
		cancelStream()
		var streamCtx context.Context
		streamCtx, cancelStream = context.WithCancel(ctx)
		reader, err := vtgateservicepb.NewVitessClient(cc).VStream(streamCtx, &vtgatepb.VStreamRequest{
			TabletType: topodatapb.TabletType_PRIMARY,
			Vgtid:      from,
			Filter:     &binlogdatapb.Filter{Rules: rules},
			Flags:      &vtgatepb.VStreamFlags{HeartbeatInterval: 1, StopOnReshard: false},
		})
		if err != nil {
			return fmt.Errorf("failed to start Vitess VStream: %w", err)
		}
		recvCh = receiveVitessVStream(streamCtx, reader)
		return nil
	}
	if err := openStream(startVGtid); err != nil {
		return err
	}
	shardSeen := vitessShardClock(shards, time.Now())
	var lastStallCheck time.Time

	batchSize := mysqlCDCStreamBatchSize(opts)
	buffers := make(map[string]*mysqlCDCChangeBuffer, len(targets))
	fieldsByTable := make(map[string]*vitessFieldInfo)
	latestVGtid := startVGtid
	var txnRows []vitessTxnRow
	idleHeartbeat := false

	flushTxn := func(sendCtx context.Context) error {
		if len(txnRows) == 0 {
			return nil
		}
		if latestVGtid == nil {
			return fmt.Errorf("vstream delivered %d rows before any VGTID; cannot assign resume positions", len(txnRows))
		}
		payload, err := encodeVitessVGtid(latestVGtid)
		if err != nil {
			return err
		}
		for i, r := range txnRows {
			change := mysqlCDCChange{
				values:  r.values,
				lsn:     formatVitessLSN(*ordinal, i, payload),
				deleted: r.deleted,
			}
			if err := appendMySQLCDCBufferedChangesWithTokenContext(sendCtx, buffers, r.bareName, schemaByTable[r.bareName], resultByTable[r.bareName], []mysqlCDCChange{change}, batchSize, results, nil); err != nil {
				return err
			}
		}
		(*ordinal)++
		txnRows = txnRows[:0]
		return nil
	}
	flushBuffers := func(sendCtx context.Context) error {
		return flushMySQLCDCChangeBuffersWithTokenContext(sendCtx, buffers, results, nil)
	}
	committedSendContext := func() (context.Context, context.CancelFunc) {
		if opts.Streaming && ctx.Err() != nil {
			return detachedMySQLCDCStreamDrainContext(ctx)
		}
		return ctx, func() {}
	}
	flushCommittedTxn := func() error {
		sendCtx, cancel := committedSendContext()
		defer cancel()
		return flushTxn(sendCtx)
	}
	flushCommittedBuffers := func() error {
		sendCtx, cancel := committedSendContext()
		defer cancel()
		return flushBuffers(sendCtx)
	}
	drainCommittedBuffers := func() error {
		if !opts.Streaming {
			return nil
		}
		return flushCommittedBuffers()
	}
	var flushTicks <-chan time.Time
	if opts.Streaming {
		flushTicker := time.NewTicker(mysqlCDCStreamingFlushInterval(opts))
		defer flushTicker.Stop()
		flushTicks = flushTicker.C
	}

	for {
		var resp *vtgatepb.VStreamResponse
		select {
		case <-ctx.Done():
			if err := drainCommittedBuffers(); err != nil {
				return err
			}
			return ctx.Err()
		case <-flushTicks:
			if err := flushCommittedBuffers(); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		case received := <-recvCh:
			resp = received.resp
			if received.err != nil {
				if ctx.Err() != nil {
					if err := drainCommittedBuffers(); err != nil {
						return err
					}
					return ctx.Err()
				}
				if errors.Is(received.err, io.EOF) {
					if ferr := flushTxn(ctx); ferr != nil {
						return ferr
					}
					if ferr := flushBuffers(ctx); ferr != nil {
						return ferr
					}
					if opts.Streaming {
						return fmt.Errorf("vitess VStream ended unexpectedly")
					}
					return nil
				}
				return fmt.Errorf("vstream receive failed: %w", received.err)
			}
		}

		for _, ev := range resp.Events {
			if ev.Shard != "" {
				shardSeen[ev.Shard] = time.Now()
			}
			switch ev.Type {
			case binlogdatapb.VEventType_FIELD:
				fe := ev.FieldEvent
				if fe == nil {
					continue
				}
				info := &vitessFieldInfo{fields: fe.Fields, idxByName: make(map[string]int, len(fe.Fields))}
				for i, f := range fe.Fields {
					info.idxByName[strings.ToLower(f.Name)] = i
				}
				fieldsByTable[s.bareTableName(fe.TableName)] = info

			case binlogdatapb.VEventType_ROW:
				re := ev.RowEvent
				if re == nil {
					continue
				}
				// VStream reports keyspace-qualified table names (e.g. "vtdb.items");
				// our keys are bare table names.
				bare := s.bareTableName(re.TableName)
				outSchema := schemaByTable[bare]
				info := fieldsByTable[bare]
				if outSchema == nil || info == nil {
					continue
				}
				rows, derr := vitessDecodeRowChanges(bare, re, outSchema, info)
				if derr != nil {
					return derr
				}
				txnRows = append(txnRows, rows...)

			case binlogdatapb.VEventType_VGTID:
				if ev.Vgtid != nil {
					latestVGtid = ev.Vgtid
				}
				// The copy phase delimits row batches with VGTID (from LASTPK)
				// events and sends no COMMIT, so flush here to bound memory and
				// capture copy rows. During streaming txnRows is already empty
				// at this point (the prior COMMIT flushed it), so this is a no-op.
				if err := flushCommittedTxn(); err != nil {
					return err
				}

			case binlogdatapb.VEventType_COMMIT:
				if err := flushCommittedTxn(); err != nil {
					return err
				}

			case binlogdatapb.VEventType_COPY_COMPLETED:
				// vtgate emits one COPY_COMPLETED per shard (Keyspace/Shard set)
				// and a final keyspace-level event with both empty once every
				// shard finished. Stopping on the first per-shard event would end
				// the run while other shards are still copying.
				if ev.Keyspace == "" && ev.Shard == "" {
					copyPending = map[string]bool{}
				} else {
					delete(copyPending, ev.Shard)
				}

			case binlogdatapb.VEventType_HEARTBEAT:
				if ev.Vgtid != nil {
					latestVGtid = ev.Vgtid
				}
				idleHeartbeat = true
			}
		}

		// Stop at a transaction boundary once the copy phase has completed on
		// every shard and the stream has caught up to the stop boundary. Under
		// sustained write traffic the position check is what terminates the run
		// (heartbeats are suppressed while events flow). The heartbeat is the
		// fallback for streams that never surface a comparable position (e.g. a
		// fresh copy of an empty table on an idle keyspace emits no VGTID):
		// vtgate sends it only when nothing was delivered for a full interval,
		// which after a completed copy means the stream is fully caught up —
		// unless a shard is still short of its boundary, which a healthy shard
		// never is while idle.
		now := time.Now()
		checkStall := now.Sub(lastStallCheck) >= time.Second
		var behind []string
		if stopAtBoundary && (idleHeartbeat || checkStall) {
			behind = vitessShardsBehind(latestVGtid, stopByShard, s.keyspace)
		}
		if stopAtBoundary && len(copyPending) == 0 && len(txnRows) == 0 &&
			((idleHeartbeat && len(behind) == 0) || vitessCaughtUp(latestVGtid, stopByShard, s.keyspace)) {
			config.Debug("[SOURCE] Vitess CDC: caught up to stop boundary; finishing batch")
			return flushBuffers(ctx)
		}

		// A shard owing a copy or short of the stop boundary sends events
		// continuously: copy rows, and a GTID/COMMIT for every transaction it
		// replays, related or not. A silent one has stalled. That happens when
		// its stream fails with a binlog error such as errno 1236: vtgate then
		// excludes the shard's tablet for the lifetime of the VStream and, with
		// no other candidate, waits in its tablet picker forever without
		// surfacing an error. Responses keep arriving at least every heartbeat
		// interval, so the check runs here. Reopening the stream from the latest
		// position gets a fresh tablet picker; the VGTID carries each shard's
		// position and copy progress, so the stream resumes where it stopped.
		if !checkStall || len(txnRows) > 0 {
			idleHeartbeat = false
			continue
		}
		lastStallCheck = now
		waiting := maps.Clone(copyPending)
		for _, shard := range behind {
			waiting[shard] = true
		}
		if stalled := vitessStalledShards(shardSeen, waiting, now, vitessStallTimeout); len(stalled) > 0 {
			restartFrom := latestVGtid
			if restartFrom == nil {
				restartFrom = startVGtid
			}
			copyPending = vitessPendingCopyAfterRestart(copyPending, restartFrom)
			config.Debug("[SOURCE] Vitess CDC: stream stalled on shards %v; reopening VStream with copy pending on %v", stalled, copyPending)
			if err := openStream(restartFrom); err != nil {
				return err
			}
			shardSeen = vitessShardClock(shards, time.Now())
		}
		idleHeartbeat = false
	}
}

// vitessStallTimeout is how long a shard the stream is waiting on may go
// without delivering any event before the VStream is reopened.
var vitessStallTimeout = 15 * time.Second

func vitessShardClock(shards []string, now time.Time) map[string]time.Time {
	seen := make(map[string]time.Time, len(shards))
	for _, shard := range shards {
		seen[shard] = now
	}
	return seen
}

func vitessStalledShards(seen map[string]time.Time, waiting map[string]bool, now time.Time, timeout time.Duration) []string {
	var stalled []string
	for shard := range waiting {
		if now.Sub(seen[shard]) >= timeout {
			stalled = append(stalled, shard)
		}
	}
	slices.Sort(stalled)
	return stalled
}

// vitessPendingCopyAfterRestart narrows the shards still owing a copy to those
// whose restart position will make VStream copy again: a shard that has not
// started (empty GTID) or is mid-copy (TablePKs). A shard whose copy finished
// just before the restart would otherwise wait for a COPY_COMPLETED that the
// new stream never sends.
func vitessPendingCopyAfterRestart(pending map[string]bool, from *binlogdatapb.VGtid) map[string]bool {
	out := make(map[string]bool, len(pending))
	for _, sg := range from.GetShardGtids() {
		if pending[sg.GetShard()] && (sg.GetGtid() == "" || len(sg.GetTablePKs()) > 0) {
			out[sg.GetShard()] = true
		}
	}
	return out
}

type vitessVStreamReceiver interface {
	Recv() (*vtgatepb.VStreamResponse, error)
}

type vitessVStreamReceiveResult struct {
	resp *vtgatepb.VStreamResponse
	err  error
}

func receiveVitessVStream(ctx context.Context, reader vitessVStreamReceiver) <-chan vitessVStreamReceiveResult {
	results := make(chan vitessVStreamReceiveResult, 1)
	go func() {
		for {
			resp, err := reader.Recv()
			select {
			case results <- vitessVStreamReceiveResult{resp: resp, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return results
}

// vitessStartPlan partitions targets by resume-cursor availability and carries
// the resume start position and the seed for the LSN ordinal.
type vitessStartPlan struct {
	fresh       []vitessCDCTarget
	resume      []vitessCDCTarget
	resumeVGtid *binlogdatapb.VGtid // oldest stored VGTID among resume targets
	ordinal     uint64              // max stored ordinal + 1 (0 when nothing resumes)
}

// planVitessStart validates stored cursors and splits targets into a fresh-copy
// group and a resume group. VStream's VGTID is cumulative (every commit carries
// the latest GTID for all shards), so resuming the resume group from the oldest
// stored VGTID handles both unsharded and sharded keyspaces with one cursor;
// merge makes re-delivery to tables with newer cursors idempotent.
func planVitessStart(targets []vitessCDCTarget, resumeByBare map[string]string) (vitessStartPlan, error) {
	var plan vitessStartPlan
	var minOrdinal uint64 = math.MaxUint64
	var maxOrdinal uint64

	for _, t := range targets {
		lsn := strings.TrimSpace(resumeByBare[t.bareName])
		if lsn == "" {
			plan.fresh = append(plan.fresh, t)
			continue
		}
		ord, payload, ok := parseVitessLSN(lsn)
		if !ok {
			return plan, fmt.Errorf("resume position %q for %s is invalid; run with --full-refresh to rebuild the destination safely", lsn, t.bareName)
		}
		vgtid, err := decodeVitessVGtid(payload)
		if err != nil {
			return plan, fmt.Errorf("resume position for %s is invalid: %w; run with --full-refresh to rebuild the destination safely", t.bareName, err)
		}
		plan.resume = append(plan.resume, t)
		if ord < minOrdinal {
			minOrdinal = ord
			plan.resumeVGtid = vgtid
		}
		if ord > maxOrdinal {
			maxOrdinal = ord
		}
	}
	if len(plan.resume) > 0 {
		plan.ordinal = maxOrdinal + 1
	}
	return plan, nil
}

// freshVitessVGtid builds the start position for a fresh run: empty Gtid
// triggers VStream's consistent copy phase. Shards are listed explicitly (one
// ShardGtid each) rather than relying on the empty-Shard "all shards" expansion,
// which vtcombo resolves unreliably. An unsharded keyspace has a single shard
// named "-".
func freshVitessVGtid(keyspace string, shards []string) *binlogdatapb.VGtid {
	shardGtids := make([]*binlogdatapb.ShardGtid, 0, len(shards))
	for _, sh := range shards {
		shardGtids = append(shardGtids, &binlogdatapb.ShardGtid{Keyspace: keyspace, Shard: sh, Gtid: ""})
	}
	return &binlogdatapb.VGtid{ShardGtids: shardGtids}
}

// vitessPendingCopyShards reports which shards still owe a copy phase. A fresh
// run copies on every shard. A resumed run normally has none — unless the stored
// VGTID carries TablePKs, i.e. the previous run was interrupted mid-copy, in
// which case VStream continues that shard's copy and the run must not stop until
// it completes.
func vitessPendingCopyShards(start *binlogdatapb.VGtid, fromResume bool, shards []string) map[string]bool {
	pending := make(map[string]bool, len(shards))
	if !fromResume {
		for _, sh := range shards {
			pending[sh] = true
		}
		return pending
	}
	for _, sg := range start.GetShardGtids() {
		if len(sg.GetTablePKs()) > 0 {
			pending[sg.GetShard()] = true
		}
	}
	return pending
}

// gtidAtLeast reports whether position pos is at or beyond stop, comparing as
// Vitess GTID sets and falling back to string equality when unparseable. Shared
// by the Vitess VStream and PlanetScale psdbconnect stop-boundary checks.
func gtidAtLeast(pos, stop string) bool {
	if pos == "" || stop == "" {
		return false
	}
	if pos == stop {
		return true
	}
	posSet, err := vreplication.DecodePosition(pos)
	if err != nil {
		return false
	}
	stopSet, err := vreplication.DecodePosition(stop)
	if err != nil {
		return false
	}
	return posSet.AtLeast(stopSet)
}

// vitessCaughtUp reports whether the latest VGTID has reached or passed the stop
// boundary on every shard.
func vitessCaughtUp(latest *binlogdatapb.VGtid, stopByShard map[string]string, keyspace string) bool {
	if latest == nil || len(stopByShard) == 0 {
		return false
	}
	posByShard := make(map[string]string, len(latest.GetShardGtids()))
	for _, sg := range latest.GetShardGtids() {
		if sg.GetKeyspace() == keyspace {
			posByShard[sg.GetShard()] = sg.GetGtid()
		}
	}
	for shard, stop := range stopByShard {
		if !gtidAtLeast(posByShard[shard], stop) {
			return false
		}
	}
	return true
}

// vitessShardsBehind lists shards whose latest position is comparable to the
// stop boundary but does not yet contain it. Shards without a parseable
// position are not reported: they are what the idle-heartbeat stop is for.
func vitessShardsBehind(latest *binlogdatapb.VGtid, stopByShard map[string]string, keyspace string) []string {
	posByShard := make(map[string]string, len(latest.GetShardGtids()))
	for _, sg := range latest.GetShardGtids() {
		if sg.GetKeyspace() == keyspace {
			posByShard[sg.GetShard()] = sg.GetGtid()
		}
	}
	var behind []string
	for shard, stop := range stopByShard {
		pos, err := vreplication.DecodePosition(posByShard[shard])
		if err != nil || pos.IsZero() {
			continue
		}
		stopPos, err := vreplication.DecodePosition(stop)
		if err != nil || stopPos.IsZero() {
			continue
		}
		if !pos.AtLeast(stopPos) {
			behind = append(behind, shard)
		}
	}
	slices.Sort(behind)
	return behind
}

// peekVitessPositions opens a short-lived VStream at the special "current"
// position and reads events until every shard's GTID is resolved, returning the
// per-shard stop boundary for batch capture.
func (s *VitessCDCSource) peekVitessPositions(ctx context.Context, cc *grpc.ClientConn, rules []*binlogdatapb.Rule, shards []string) (map[string]string, error) {
	pctx, cancel := context.WithTimeout(ctx, vitessPeekTimeout)
	defer cancel()

	shardGtids := make([]*binlogdatapb.ShardGtid, 0, len(shards))
	for _, sh := range shards {
		shardGtids = append(shardGtids, &binlogdatapb.ShardGtid{Keyspace: s.keyspace, Shard: sh, Gtid: "current"})
	}
	reader, err := vtgateservicepb.NewVitessClient(cc).VStream(pctx, &vtgatepb.VStreamRequest{
		TabletType: topodatapb.TabletType_PRIMARY,
		Vgtid:      &binlogdatapb.VGtid{ShardGtids: shardGtids},
		Filter:     &binlogdatapb.Filter{Rules: rules},
		Flags:      &vtgatepb.VStreamFlags{HeartbeatInterval: 1},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to read current Vitess position: %w", err)
	}

	for {
		resp, err := reader.Recv()
		if err != nil {
			return nil, fmt.Errorf("failed to read current Vitess position: %w", err)
		}
		for _, ev := range resp.Events {
			if ev.Vgtid == nil {
				continue
			}
			out := make(map[string]string, len(shards))
			for _, sg := range ev.Vgtid.GetShardGtids() {
				if sg.GetKeyspace() != s.keyspace {
					continue
				}
				if g := sg.GetGtid(); g != "" && g != "current" {
					out[sg.GetShard()] = g
				}
			}
			if len(out) >= len(shards) {
				return out, nil
			}
		}
	}
}

// listShards returns the shard names of the keyspace (e.g. ["-"] when unsharded,
// ["-80", "80-"] when sharded) via vtgate's SHOW VITESS_SHARDS.
func (s *VitessCDCSource) listShards(ctx context.Context) ([]string, error) {
	return listVitessShards(ctx, s.db, s.keyspace)
}

// listVitessShards reports the shard names of a keyspace via vtgate's SHOW
// VITESS_SHARDS. It is shared by the Vitess VStream and PlanetScale psdbconnect
// CDC sources, which both speak the MySQL wire protocol to a vtgate.
func listVitessShards(ctx context.Context, db *sql.DB, keyspace string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SHOW VITESS_SHARDS")
	if err != nil {
		return nil, fmt.Errorf("failed to list Vitess shards: %w", err)
	}
	defer func() { _ = rows.Close() }()

	prefix := keyspace + "/"
	var shards []string
	for rows.Next() {
		var entry string
		if err := rows.Scan(&entry); err != nil {
			return nil, fmt.Errorf("failed to scan Vitess shard: %w", err)
		}
		entry = strings.TrimSpace(entry)
		if name, ok := strings.CutPrefix(entry, prefix); ok {
			shards = append(shards, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return shards, nil
}

func vitessDecodeRowChanges(bareName string, re *binlogdatapb.RowEvent, outSchema *schema.TableSchema, info *vitessFieldInfo) ([]vitessTxnRow, error) {
	sourceCols := sourceColumnsWithoutMySQLCDC(outSchema)
	pkIdx := vitessPKFieldIndexes(outSchema.PrimaryKeys, info.idxByName)

	out := make([]vitessTxnRow, 0, len(re.RowChanges))
	for _, rc := range re.RowChanges {
		before, after := rc.Before, rc.After
		switch {
		case after != nil && before == nil: // INSERT (also copy-phase rows)
			vals, err := vitessRowValues(info.fields, after, sourceCols, info.idxByName)
			if err != nil {
				return nil, err
			}
			out = append(out, vitessTxnRow{bareName: bareName, values: vals, deleted: false})

		case after == nil && before != nil: // DELETE
			vals, err := vitessRowValues(info.fields, before, sourceCols, info.idxByName)
			if err != nil {
				return nil, err
			}
			out = append(out, vitessTxnRow{bareName: bareName, values: vals, deleted: true})

		case after != nil && before != nil: // UPDATE
			if vitessPKChanged(info.fields, before, after, pkIdx) {
				vals, err := vitessRowValues(info.fields, before, sourceCols, info.idxByName)
				if err != nil {
					return nil, err
				}
				out = append(out, vitessTxnRow{bareName: bareName, values: vals, deleted: true})
			}
			vals, err := vitessRowValues(info.fields, after, sourceCols, info.idxByName)
			if err != nil {
				return nil, err
			}
			out = append(out, vitessTxnRow{bareName: bareName, values: vals, deleted: false})
		}
	}
	return out, nil
}

// bareTableName strips the leading "keyspace." that VStream prefixes onto event
// table names, yielding the bare table name used as our internal map key.
func (s *VitessCDCSource) bareTableName(name string) string {
	if after, ok := strings.CutPrefix(name, s.keyspace+"."); ok {
		return after
	}
	return name
}

// vitessRowValues decodes a VStream row into source-column-ordered Go values,
// mirroring convertMySQLCDCValue: binary columns keep their raw bytes, everything
// else becomes a string that arrowconv coerces into the target Arrow type.
func vitessRowValues(fields []*querypb.Field, row *querypb.Row, sourceCols []schema.Column, idxByName map[string]int) ([]interface{}, error) {
	vals := sqltypes.MakeRowTrusted(fields, row)
	out := make([]interface{}, len(sourceCols))
	for i, col := range sourceCols {
		idx, ok := idxByName[strings.ToLower(col.Name)]
		if !ok {
			return nil, fmt.Errorf("VStream field for column %q not found in table schema", col.Name)
		}
		if idx < 0 || idx >= len(vals) {
			out[i] = nil
			continue
		}
		v := vals[idx]
		if v.IsNull() {
			out[i] = nil
			continue
		}
		if col.DataType == schema.TypeBinary {
			raw := v.Raw()
			cp := make([]byte, len(raw))
			copy(cp, raw)
			out[i] = cp
			continue
		}
		out[i] = v.ToString()
	}
	return out, nil
}

func vitessPKFieldIndexes(primaryKeys []string, idxByName map[string]int) []int {
	out := make([]int, 0, len(primaryKeys))
	for _, pk := range primaryKeys {
		if idx, ok := idxByName[strings.ToLower(pk)]; ok {
			out = append(out, idx)
		}
	}
	return out
}

func vitessPKChanged(fields []*querypb.Field, before, after *querypb.Row, pkIdx []int) bool {
	b := sqltypes.MakeRowTrusted(fields, before)
	a := sqltypes.MakeRowTrusted(fields, after)
	for _, idx := range pkIdx {
		if idx < 0 || idx >= len(b) || idx >= len(a) {
			continue
		}
		if b[idx].ToString() != a[idx].ToString() {
			return true
		}
	}
	return false
}

func vitessGRPCTarget(rawURI string, defaultHost string) (string, error) {
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", err
	}
	q := u.Query()
	port := strings.TrimSpace(q.Get("grpc_port"))
	if port == "" {
		return "", fmt.Errorf("CDC over Vitess requires the vtgate gRPC port; add ?grpc_port=<port> to the source URI (it differs from the MySQL protocol port)")
	}
	host := strings.TrimSpace(q.Get("grpc_host"))
	if host == "" {
		host = defaultHost
	}
	if host == "" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port), nil
}

// vitessGRPCTLSCredentials resolves the transport credentials for the VStream
// gRPC connection. grpc_tls, when set, takes precedence; otherwise the gRPC side
// inherits the MySQL-protocol tls parameter so a single tls=true secures both
// connections. true and skip-verify enable TLS (skip-verify skips certificate
// verification); false or an unset value leave the gRPC connection plaintext. A
// tls value that only makes sense to the MySQL driver (preferred, or a custom
// registered TLS config name) cannot be mapped to a gRPC transport, so it is an
// error unless grpc_tls says explicitly what the gRPC side should do — silently
// falling back to plaintext would betray a user who asked for TLS.
func vitessGRPCTLSCredentials(rawURI string) (credentials.TransportCredentials, error) {
	u, err := url.Parse(rawURI)
	if err != nil {
		return nil, err
	}
	q := u.Query()

	mode := strings.TrimSpace(strings.ToLower(q.Get("grpc_tls")))
	inherited := false
	if mode == "" {
		mode = strings.TrimSpace(strings.ToLower(q.Get("tls")))
		inherited = mode != ""
	}

	switch mode {
	case "true", "skip-verify":
		cfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if mode == "skip-verify" {
			cfg.InsecureSkipVerify = true
		}
		return credentials.NewTLS(cfg), nil
	case "", "false":
		return insecure.NewCredentials(), nil
	default:
		if inherited {
			return nil, fmt.Errorf("cannot infer gRPC transport security from tls=%q; set grpc_tls=true, grpc_tls=skip-verify, or grpc_tls=false explicitly on the source URI", mode)
		}
		return nil, fmt.Errorf("invalid grpc_tls=%q; use true, skip-verify, or false", mode)
	}
}

var vitessLSNRegex = regexp.MustCompile(`^(\d{20}):(\d{6}):(.+)$`)

func formatVitessLSN(ordinal uint64, rowSeq int, payload string) string {
	return fmt.Sprintf("%020d:%06d:%s", ordinal, rowSeq, payload)
}

func parseVitessLSN(stored string) (uint64, string, bool) {
	m := vitessLSNRegex.FindStringSubmatch(strings.TrimSpace(stored))
	if len(m) != 4 {
		return 0, "", false
	}
	ord, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, "", false
	}
	return ord, m[3], true
}

func encodeVitessVGtid(v *binlogdatapb.VGtid) (string, error) {
	raw, err := proto.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("failed to encode VGTID: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeVitessVGtid(payload string) (*binlogdatapb.VGtid, error) {
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, fmt.Errorf("invalid VGTID payload: %w", err)
	}
	v := &binlogdatapb.VGtid{}
	if err := proto.Unmarshal(raw, v); err != nil {
		return nil, fmt.Errorf("invalid VGTID payload: %w", err)
	}
	return v, nil
}

var (
	_ source.Source           = (*VitessCDCSource)(nil)
	_ source.StreamingSource  = (*VitessCDCSource)(nil)
	_ source.MultiTableSource = (*VitessCDCSource)(nil)
	_ source.TableSelector    = (*VitessCDCSource)(nil)
	_ source.SourceTable      = (*VitessCDCTable)(nil)
)
