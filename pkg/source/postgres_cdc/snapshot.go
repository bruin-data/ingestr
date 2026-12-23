package postgres_cdc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Snapshot struct {
	source       *PostgresCDCSource
	tableName    string
	tableSchema  *schema.TableSchema
	cdcConfig    CDCConfig
	slotName     string
	typeMap      *pgtype.Map
	readBudget   *snapshotReadBudget
	progressKeys []string
	progress     source.CDCSnapshotProgress
	resuming     bool
	// batchDataHint holds each column's data bytes in recent batches, so a
	// reader can size its next batch's buffers instead of doubling them. Only
	// a reader's own copy of the snapshot sets it.
	batchDataHint []int
	loss          *numericguard.Loss
}

func NewSnapshot(src *PostgresCDCSource, tableName string, tableSchema *schema.TableSchema, cdcConfig CDCConfig, slotSuffix string) (*Snapshot, error) {
	slotName := cdcConfig.SlotName
	if slotName == "" {
		slotName = generateSlotName(tableName, cdcConfig.Publication, slotSuffix)
	}

	return &Snapshot{
		source:      src,
		loss:        src.loss,
		tableName:   tableName,
		tableSchema: tableSchema,
		cdcConfig:   cdcConfig,
		slotName:    slotName,
	}, nil
}

// generateSlotName creates a stable, deterministic slot name based on table, publication, and an optional suffix.
func generateSlotName(tableName, publication, suffix string) string {
	normalizedTable := strings.ReplaceAll(tableName, ".", "_")
	name := fmt.Sprintf("ingestr_%s_%s", normalizedTable, publication)
	if suffix != "" {
		name = fmt.Sprintf("%s_%s", name, suffix)
	}
	return truncateSlotName(name)
}

func generateLegacySlotName(tableName, publication, suffix string) string {
	normalizedTable := strings.ReplaceAll(tableName, ".", "_")
	name := fmt.Sprintf("ingestr_%s_%s", normalizedTable, publication)
	if suffix != "" {
		name = fmt.Sprintf("%s_%s", name, suffix)
	}
	return truncateLegacySlotName(name)
}

func legacySlotNameUnambiguous(slotName, suffix string) bool {
	return suffix != "" && strings.HasSuffix(slotName, "_"+suffix)
}

func truncateLegacySlotName(name string) string {
	if len(name) > 63 {
		return name[:63]
	}
	return name
}

// truncateSlotName enforces PostgreSQL's 63-character limit while preserving
// uniqueness from the full name, including its connector-specific suffix.
func truncateSlotName(name string) string {
	if len(name) <= 63 {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	hashSuffix := fmt.Sprintf("_%x", sum[:10])
	return name[:63-len(hashSuffix)] + hashSuffix
}

// Execute runs the snapshot and returns the LSN and slot name for the replicator to use
func (s *Snapshot) Execute(ctx context.Context, results chan<- source.RecordBatchResult, opts source.ReadOptions) (pglogrepl.LSN, string, error) {
	if err := s.source.requireSnapshotAllowed(); err != nil {
		return 0, "", err
	}
	// Check if slot already exists (from a previous failed run)
	existingLSN, exists, err := checkSlotExists(ctx, s.source.queryPool, s.slotName)
	if err != nil {
		return 0, "", fmt.Errorf("failed to check existing slot: %w", err)
	}

	if exists {
		// Slot exists from previous run - drop it and recreate to get fresh snapshot
		config.Debug("[CDC] Dropping existing slot %s to get fresh snapshot", s.slotName)
		if err := s.dropSlot(ctx); err != nil {
			return 0, "", fmt.Errorf("failed to drop existing slot: %w", err)
		}
		config.Debug("[CDC] Previous slot LSN was: %s", existingLSN)
	}

	config.Debug("[CDC] Creating persistent replication slot: %s", s.slotName)

	// Create a persistent slot whose exported snapshot SET TRANSACTION SNAPSHOT can use
	result, err := s.source.createLogicalSlot(ctx, s.source.replConn, s.slotName, false)
	if err != nil {
		return 0, "", fmt.Errorf("failed to create replication slot: %w", err)
	}

	snapshotLSN, err := pglogrepl.ParseLSN(result.ConsistentPoint)
	if err != nil {
		return 0, "", fmt.Errorf("failed to parse LSN: %w", err)
	}

	config.Debug("[CDC] Persistent replication slot created: %s, LSN: %s, Snapshot: %s",
		s.slotName, result.ConsistentPoint, result.SnapshotName)

	// Use the snapshot for consistent read
	if err := s.readWithSnapshot(ctx, result.SnapshotName, snapshotLSN, results, opts); err != nil {
		return 0, "", fmt.Errorf("failed to read with snapshot: %w", err)
	}

	return snapshotLSN, s.slotName, nil
}

// checkSlotExists checks if a replication slot exists and returns its confirmed flush LSN.
func checkSlotExists(ctx context.Context, pool *pgxpool.Pool, slotName string) (string, bool, error) {
	var confirmedLSN *string
	err := pool.QueryRow(ctx, `
		SELECT confirmed_flush_lsn::text
		FROM pg_replication_slots
		WHERE slot_name = $1
	`, slotName).Scan(&confirmedLSN)
	if err != nil {
		if err.Error() == "no rows in result set" {
			return "", false, nil
		}
		return "", false, err
	}

	if confirmedLSN == nil {
		return "", true, nil
	}
	return *confirmedLSN, true, nil
}

func resolveResumeSlot(ctx context.Context, pool *pgxpool.Pool, currentSlot, legacySlot string) (string, bool, bool, error) {
	if _, exists, err := checkSlotExists(ctx, pool, currentSlot); err != nil {
		return "", false, false, fmt.Errorf("failed to check replication slot %s: %w", currentSlot, err)
	} else if exists {
		return currentSlot, true, false, nil
	}
	if legacySlot == "" || legacySlot == currentSlot {
		return currentSlot, false, false, nil
	}

	var active bool
	err := pool.QueryRow(ctx, `
		SELECT active
		FROM pg_replication_slots
		WHERE slot_name = $1 AND slot_type = 'logical'
	`, legacySlot).Scan(&active)
	if errors.Is(err, pgx.ErrNoRows) {
		return currentSlot, false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("failed to inspect legacy replication slot %s: %w", legacySlot, err)
	}
	if active {
		return "", false, false, fmt.Errorf("legacy replication slot %s is active; stop the older connector before upgrading", legacySlot)
	}
	config.Debug("[CDC] Resuming with legacy automatic replication slot %s", legacySlot)
	return legacySlot, true, true, nil
}

// waitReplicationSlotReleased waits for PostgreSQL to mark a slot inactive
// after the previous replication connection was closed. Claiming a still-active
// slot makes StartReplication fail. This is best-effort with a bounded wait; if
// the slot stays active, the subsequent StartReplication returns the real error.
func waitReplicationSlotReleased(ctx context.Context, pool *pgxpool.Pool, slotName string) {
	deadline := time.Now().Add(10 * time.Second)
	for {
		var active bool
		err := pool.QueryRow(ctx, "SELECT active FROM pg_replication_slots WHERE slot_name = $1", slotName).Scan(&active)
		if err != nil || !active {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// dropSlot drops the replication slot
func (s *Snapshot) dropSlot(ctx context.Context) error {
	_, err := s.source.queryPool.Exec(ctx, "SELECT pg_drop_replication_slot($1)", s.slotName)
	return err
}

func (s *Snapshot) readWithSnapshot(ctx context.Context, snapshotName string, lsn pglogrepl.LSN, results chan<- source.RecordBatchResult, opts source.ReadOptions) error {
	if len(s.progressKeys) > 0 {
		return s.readProgressSnapshot(ctx, snapshotName, lsn, results, opts)
	}
	return s.ReadWithSnapshot(ctx, snapshotName, lsn, results, opts, nil, nil)
}

// ReadWithSnapshot reads (after, upper] from an existing exported snapshot.
// Nil bounds scan the whole table. The caller keeps the exporting connection
// idle and open until this returns, and owns completion and WAL orchestration.
func (s *Snapshot) ReadWithSnapshot(ctx context.Context, snapshotName string, lsn pglogrepl.LSN, results chan<- source.RecordBatchResult, opts source.ReadOptions, after, upper []string) error {
	if err := s.source.requireSnapshotAllowed(); err != nil {
		return err
	}
	if opts.CDCSnapshotReplace && (after != nil || upper != nil) {
		return fmt.Errorf("a bounded snapshot cannot replace the whole table")
	}
	reader := *s
	reader.progressKeys = resumableSnapshotKeys(source.SourceTableInfo{Schema: s.tableSchema, PrimaryKeys: s.tableSchema.PrimaryKeys})
	return reader.readBoundedSnapshot(ctx, boundedSnapshotOptions{
		name: snapshotName, boundary: lsn, after: after, upper: upper, read: opts, budget: s.readBudget,
		normalSnapshot: after == nil && upper == nil,
		started: func() error {
			if opts.CDCSnapshotReplace {
				return sendResult(ctx, results, source.RecordBatchResult{Truncate: true, CDCSnapshotPosition: FormatLSN(lsn)})
			}
			return nil
		},
	}, results)
}

// rowsToBatch converts up to batchSize rows. The last keyColumns values of
// each row are the text-cast keys of a key-ordered snapshot; lastKey returns
// those of the final row converted.
func (s *Snapshot) rowsToBatch(rows pgx.Rows, arrowSchema *arrow.Schema, columns []schema.Column, keyColumns, batchSize int, maxBatchBytes int64, lsn string, syncedAt time.Time) (arrow.RecordBatch, int64, []string, error) {
	mem := memory.NewGoAllocator()

	// Create builders for all columns including CDC columns
	builders := make([]array.Builder, len(s.tableSchema.Columns))
	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
		if s.batchDataHint != nil {
			if batchSize > 0 {
				builders[i].Reserve(batchSize)
			}
			if hint := s.batchDataHint[i]; hint > 0 {
				reserveBuilderData(builders[i], hint+hint/16)
			}
		}
	}
	defer func() {
		for _, builder := range builders {
			builder.Release()
		}
	}()

	var rowCount int64
	var accBytes int64
	var lastKey []string
	typeMap := s.typeMap
	if typeMap == nil {
		typeMap = pgtype.NewMap()
	}
	for rows.Next() {
		raw, fields := rows.RawValues(), rows.FieldDescriptions()
		if len(raw) != len(columns)+keyColumns || len(fields) != len(columns)+keyColumns {
			return nil, 0, nil, fmt.Errorf("snapshot returned %d columns, expected %d", len(raw), len(columns)+keyColumns)
		}

		// Append source column values
		for i, buf := range raw[:len(columns)] {
			if columns[i].DataType == schema.TypeJSON && (fields[i].DataTypeOID == pgtype.JSONOID || fields[i].DataTypeOID == pgtype.JSONBOID) {
				if buf == nil {
					builders[i].AppendNull()
				} else {
					if fields[i].DataTypeOID == pgtype.JSONBOID && fields[i].Format == pgx.BinaryFormatCode {
						if len(buf) < 2 || buf[0] != 1 {
							return nil, 0, nil, fmt.Errorf("invalid binary JSONB in snapshot column %q", columns[i].Name)
						}
						buf = buf[1:]
					}
					// PostgreSQL validates the JSON; Arrow copies it before pgx can
					// reuse the row buffer, without decoding or re-encoding it.
					storage := builders[i].(*array.ExtensionBuilder).StorageBuilder().(*array.StringBuilder)
					storage.BinaryBuilder.Append(buf)
				}
				if maxBatchBytes > 0 {
					accBytes += int64(len(buf)) + 8
				}
				continue
			}
			val, err := snapshotValue(typeMap, fields[i], buf, columns[i])
			var converted any
			if err == nil {
				converted, err = convertValue(val, columns[i])
			}
			if err != nil {
				return nil, 0, nil, fmt.Errorf("failed to convert snapshot column %q: %w", columns[i].Name, err)
			}
			recordNumericLoss(s.loss, s.tableName, columns[i], converted)
			arrowconv.AppendValue(builders[i], converted)
			if maxBatchBytes > 0 {
				accBytes += arrowconv.ValueBytes(converted) + 8
			}
		}

		builders[len(columns)].(*array.StringBuilder).Append(lsn)
		builders[len(columns)+1].(*array.BooleanBuilder).Append(false)
		builders[len(columns)+2].(*array.TimestampBuilder).Append(arrow.Timestamp(syncedAt.UnixMicro()))
		builders[len(columns)+3].(*array.StringBuilder).Append("[]")
		// Include offsets, validity and CDC metadata in the byte budget, even
		// when every source value is NULL.
		accBytes += int64(len(lsn) + 2 + 8 + 1 + 8 + 4)

		if keyColumns > 0 {
			lastKey = make([]string, keyColumns)
			for i, buf := range raw[len(columns):] {
				if buf == nil {
					return nil, 0, nil, fmt.Errorf("snapshot key column %d is NULL", i)
				}
				lastKey[i] = string(buf)
			}
		}

		rowCount++

		if batchSize > 0 && rowCount >= int64(batchSize) {
			break
		}
		if maxBatchBytes > 0 && accBytes >= maxBatchBytes {
			break
		}
	}

	if rowCount == 0 {
		if err := rows.Err(); err != nil {
			return nil, 0, nil, fmt.Errorf("error iterating rows: %w", err)
		}
		return nil, 0, nil, nil
	}

	if err := rows.Err(); err != nil {
		return nil, 0, nil, fmt.Errorf("error iterating rows: %w", err)
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		if s.batchDataHint != nil {
			if n := builderDataLen(b); n > 0 {
				s.batchDataHint[i] = max(n, s.batchDataHint[i]*7/8)
			}
		}
		arrays[i] = b.NewArray()
	}

	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)

	for _, arr := range arrays {
		arr.Release()
	}

	return record, rowCount, lastKey, nil
}

// String-like columns and all arrays are read as PostgreSQL text and decoded
// like pgoutput WAL values: pgx decodes types such as time, interval, bit,
// ranges, and geometry into Go structs, leaves array elements (numeric, uuid)
// in forms the Arrow builders reject, and its text parsers reject values
// PostgreSQL emits (non-default IntervalStyle, years past 9999). Date and
// timestamp arrays stay binary, where pgx handles years past 9999.
func snapshotTextColumn(col schema.Column) bool {
	if postgres.IsCheckedNumeric(col) {
		return true
	}
	switch col.DataType {
	case schema.TypeString, schema.TypeInterval, schema.TypeTime:
		return true
	case schema.TypeArray:
		return col.ArrayType != schema.TypeDate && col.ArrayType != schema.TypeTimestamp && col.ArrayType != schema.TypeTimestampTZ
	}
	return false
}

// snapshotValue decodes one column like pgx's Rows.Values, except that
// text-format string-like columns keep PostgreSQL's text representation.
func snapshotValue(typeMap *pgtype.Map, field pgconn.FieldDescription, buf []byte, col schema.Column) (any, error) {
	if buf == nil {
		return nil, nil
	}
	if field.Format == pgtype.TextFormatCode && snapshotTextColumn(col) {
		return convertTextValueWithDelim(string(buf), col, typeMap, postgres.ArrayDelimiter(field.DataTypeOID))
	}
	return postgres.DecodePostgresValue(typeMap, field, buf)
}

func convertValue(val interface{}, col schema.Column) (interface{}, error) {
	if val == nil {
		return nil, nil
	}
	switch v := val.(type) {
	case []any:
		if col.DataType != schema.TypeArray {
			return val, nil
		}
		elemCol := arrayElementColumn(col)
		out := make([]any, len(v))
		for i, e := range v {
			converted, err := convertValue(e, elemCol)
			if err != nil {
				return nil, fmt.Errorf("array element %d: %w", i, err)
			}
			out[i] = converted
		}
		return out, nil
	case pgtype.Numeric:
		if !v.Valid {
			return nil, nil
		}
		if v.NaN {
			return nil, fmt.Errorf("PostgreSQL numeric NaN is not representable as %s", col.DataType)
		}
		if v.InfinityModifier != pgtype.Finite {
			return nil, fmt.Errorf("PostgreSQL numeric %s is not representable as %s", v.InfinityModifier, col.DataType)
		}
		if v.Int == nil {
			return nil, fmt.Errorf("PostgreSQL numeric has no finite coefficient")
		}
		scaled := numericToBigInt(v, col.Scale)
		limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimalPrecision(col))), nil)
		if new(big.Int).Abs(scaled).Cmp(limit) >= 0 {
			return nil, fmt.Errorf("PostgreSQL numeric exceeds DECIMAL(%d,%d)", decimalPrecision(col), col.Scale)
		}
		return scaled, nil
	case pgtype.InfinityModifier:
		return nil, fmt.Errorf("PostgreSQL %s is not representable as %s", v, col.DataType)
	case [16]byte:
		// pgx decodes uuid to [16]byte; the Arrow layer stores UUIDs as their
		// canonical string form (matching the WAL decode paths).
		if col.DataType == schema.TypeUUID {
			return formatUUID(v[:]), nil
		}
		return val, nil
	default:
		return val, nil
	}
}

func numericToBigInt(num pgtype.Numeric, targetScale int) *big.Int {
	result := new(big.Int).Set(num.Int)

	currentExp := int(num.Exp)
	targetExp := -targetScale

	diff := currentExp - targetExp
	if diff > 0 {
		multiplier := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(diff)), nil)
		result.Mul(result, multiplier)
	} else if diff < 0 {
		// Round half away from zero, like decimal128.FromString on the WAL path.
		divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-diff)), nil)
		remainder := new(big.Int)
		result.QuoRem(result, divisor, remainder)
		if new(big.Int).Mul(remainder.Abs(remainder), big.NewInt(2)).Cmp(divisor) >= 0 {
			result.Add(result, big.NewInt(int64(num.Int.Sign())))
		}
	}

	return result
}

// snapshotKeyTypes returns the declared types of a table's key columns, used
// to cast resume keys back from their text form.
func snapshotKeyTypes(ctx context.Context, tx pgx.Tx, table string, keys []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT a.attname, format_type(a.atttypid, a.atttypmod)
		FROM pg_attribute a WHERE a.attrelid = $1::regclass AND a.attname = ANY($2) AND a.attnum > 0 AND NOT a.attisdropped`,
		quoteTableName(table), keys)
	if err != nil {
		return nil, fmt.Errorf("failed to read key column types of %s: %w", table, err)
	}
	defer rows.Close()
	byName := make(map[string]string, len(keys))
	for rows.Next() {
		var name, typ string
		if err := rows.Scan(&name, &typ); err != nil {
			return nil, err
		}
		byName[name] = typ
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	types := make([]string, len(keys))
	for i, key := range keys {
		typ, ok := byName[key]
		if !ok {
			return nil, fmt.Errorf("key column %q of %s not found", key, table)
		}
		types[i] = typ
	}
	return types, nil
}

// keyedSnapshotQuery reads a table in key order, appending each key cast to
// text. With resumeAfter it starts after that key, compared as a row in the
// key columns' own types so the order matches ORDER BY. Keys are qualified by
// a table alias: the text casts would otherwise make the names ambiguous.
func keyedSnapshotQuery(columns []string, table string, keys, keyTypes, resumeAfter []string) (string, []any) {
	return boundedSnapshotQuery(columns, table, keys, keyTypes, resumeAfter, nil)
}

func variableWidthBuilder(builder array.Builder) *array.BinaryBuilder {
	if extension, ok := builder.(*array.ExtensionBuilder); ok {
		builder = extension.StorageBuilder()
	}
	switch b := builder.(type) {
	case *array.StringBuilder:
		return b.BinaryBuilder
	case *array.BinaryBuilder:
		return b
	}
	return nil
}

func reserveBuilderData(builder array.Builder, n int) {
	if b := variableWidthBuilder(builder); b != nil {
		b.ReserveData(n)
	}
}

func builderDataLen(builder array.Builder) int {
	if b := variableWidthBuilder(builder); b != nil {
		return b.DataLen()
	}
	return 0
}
