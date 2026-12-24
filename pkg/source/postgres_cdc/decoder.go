package postgres_cdc

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgtype"
)

// pgoutput message types
const (
	msgTypeRelation = 'R'
	msgTypeBegin    = 'B'
	msgTypeCommit   = 'C'
	msgTypeInsert   = 'I'
	msgTypeUpdate   = 'U'
	msgTypeDelete   = 'D'
	msgTypeTruncate = 'T'
	msgTypeOrigin   = 'O'
	msgTypeType     = 'Y'

	// Protocol v2 streaming of large in-progress transactions.
	msgTypeStreamStart  = 'S'
	msgTypeStreamStop   = 'E'
	msgTypeStreamCommit = 'c'
	msgTypeStreamAbort  = 'A'
)

// Tuple data format
const (
	tupleDataNull      = 'n'
	tupleDataUnchanged = 'u'
	tupleDataText      = 't'
	tupleDataBinary    = 'b'
)

type Change struct {
	Operation string // "INSERT", "UPDATE", "DELETE", "TRUNCATE"
	LSN       pglogrepl.LSN
	Sequence  uint64 // 1-based order within the committing transaction
	Values    []interface{}
	OldValues []interface{} // For UPDATE/DELETE with replica identity
}

type Decoder struct {
	tableSchema      *schema.TableSchema
	generatedColumns []string
	targetSchema     string
	targetTable      string
	relations        map[uint32]*RelationInfo
	targetRelID      uint32
	expectedRelID    uint32
	pendingChanges   *changeSpool[Change]
	committed        *changeSpool[Change]
	currentTxLSN     pglogrepl.LSN
	typeMap          *pgtype.Map
	allowedUnknown   map[string]struct{}
	memoryBudget     *byteBudget
	loss             *numericguard.Loss
}

func NewDecoder(tableSchema *schema.TableSchema, schemaName, tableName string) *Decoder {
	budget := newByteBudget(defaultDecoderMemoryBytes)
	return &Decoder{
		tableSchema:    tableSchema,
		targetSchema:   schemaName,
		targetTable:    tableName,
		relations:      make(map[uint32]*RelationInfo),
		typeMap:        pgtype.NewMap(),
		pendingChanges: newChangeSpoolWithBudget[Change](defaultTransactionMemoryBytes, budget, nil),
		memoryBudget:   budget,
	}
}

// Decode decodes a WAL message and, on commit, returns the first bounded chunk
// of the transaction's decoded changes. Remaining chunks are drained before
// the replicator reads more WAL.
func (d *Decoder) Decode(data []byte, lsn pglogrepl.LSN) ([]Change, error) {
	if len(data) == 0 {
		return nil, nil
	}

	msgType := data[0]
	data = data[1:]

	switch msgType {
	case msgTypeRelation:
		return nil, d.handleRelation(data)
	case msgTypeBegin:
		return nil, d.handleBegin(data)
	case msgTypeCommit:
		return d.handleCommit()
	case msgTypeInsert:
		return nil, d.handleInsert(data)
	case msgTypeUpdate:
		return nil, d.handleUpdate(data)
	case msgTypeDelete:
		return nil, d.handleDelete(data)
	case msgTypeTruncate:
		return nil, d.handleTruncate(data)
	case msgTypeOrigin:
		return nil, nil
	case msgTypeType:
		return nil, nil
	default:
		config.Debug("[CDC] Unknown message type: %c", msgType)
		return nil, nil
	}
}

func logicalCommitLSN(data []byte) (pglogrepl.LSN, bool) {
	if len(data) == 0 {
		return 0, false
	}
	switch data[0] {
	case msgTypeCommit:
		if len(data) < 10 {
			return 0, false
		}
		return pglogrepl.LSN(binary.BigEndian.Uint64(data[2:10])), true
	case msgTypeStreamCommit:
		if len(data) < 14 {
			return 0, false
		}
		return pglogrepl.LSN(binary.BigEndian.Uint64(data[6:14])), true
	default:
		return 0, false
	}
}

func (d *Decoder) handleTruncate(data []byte) error {
	relationIDs, err := parseTruncateRelationIDs(data)
	if err != nil {
		return err
	}
	for _, relID := range relationIDs {
		if relID == d.targetRelID {
			return d.appendChange(Change{Operation: "TRUNCATE", LSN: d.currentTxLSN})
		}
	}
	return nil
}

func parseTruncateRelationIDs(data []byte) ([]uint32, error) {
	if len(data) < 5 {
		return nil, fmt.Errorf("truncate message too short")
	}
	count := binary.BigEndian.Uint32(data[:4])
	data = data[5:] // relation count followed by cascade/restart-identity flags
	if uint64(len(data)) < uint64(count)*4 {
		return nil, fmt.Errorf("truncate message contains %d relations but only %d bytes", count, len(data))
	}
	relationIDs := make([]uint32, int(count))
	for i := range relationIDs {
		relationIDs[i] = binary.BigEndian.Uint32(data[i*4 : i*4+4])
	}
	return relationIDs, nil
}

func (d *Decoder) handleRelation(data []byte) error {
	rel, err := parseRelationMessage(data)
	if err != nil {
		return err
	}
	rel.loss = d.loss

	isTarget := rel.Namespace == d.targetSchema && rel.Name == d.targetTable
	if isTarget {
		if d.expectedRelID != 0 && rel.RelationID != d.expectedRelID {
			return &TableReincarnatedError{
				Table:    d.targetSchema + "." + d.targetTable,
				Previous: strconv.FormatUint(uint64(d.expectedRelID), 10),
				Current:  strconv.FormatUint(uint64(rel.RelationID), 10),
			}
		}
		d.targetRelID = rel.RelationID
		config.Debug("[CDC] Found target relation: %s.%s (ID: %d)", rel.Namespace, rel.Name, rel.RelationID)
	} else if d.targetRelID != 0 && rel.RelationID == d.targetRelID {
		// Table renamed mid-stream; keep decoding it by relation ID.
		isTarget = true
	}
	if isTarget {
		prev := d.relations[rel.RelationID]
		if err := mapRelationToSchema(rel, prev, d.tableSchema, d.targetSchema+"."+d.targetTable, d.allowedUnknown); err != nil {
			// Do not store rel on error: a rebuilt stream must retry against the
			// last accepted relation so schema-change detection remains stable.
			return err
		}
		if err := validateGeneratedRelation(rel, d.generatedColumns); err != nil {
			return err
		}
	}

	d.relations[rel.RelationID] = rel
	return nil
}

func (d *Decoder) ExpectRelationID(relationID uint32) {
	d.expectedRelID = relationID
}

func (d *Decoder) AllowUnknownRelationColumns(columns map[string]struct{}) {
	d.allowedUnknown = columns
}

// handleBegin stamps the transaction with the commit ("final") LSN from the
// Begin payload; see MultiTableDecoder.handleBegin for why the Begin record's
// own WAL position must not be used.
func (d *Decoder) handleBegin(data []byte) error {
	if d.committed != nil && d.committed.Len() > 0 {
		return errors.New("received BEGIN before committed transaction was drained")
	}
	if err := d.pendingChanges.Close(); err != nil {
		return err
	}
	d.pendingChanges = newChangeSpoolWithBudget[Change](defaultTransactionMemoryBytes, d.memoryBudget, nil)
	if len(data) < 8 {
		return fmt.Errorf("begin message too short")
	}
	d.currentTxLSN = pglogrepl.LSN(binary.BigEndian.Uint64(data[:8]))
	return nil
}

func (d *Decoder) appendChange(change Change) error {
	change.Sequence = uint64(d.pendingChanges.Len()+1) * 2
	return d.pendingChanges.Append(change)
}

// CurrentTxLSN returns the LSN of the transaction currently being decoded. It
// remains valid after a COMMIT until the next BEGIN, so callers can read the
// LSN of the batch just returned by Decode.
func (d *Decoder) CurrentTxLSN() pglogrepl.LSN {
	return d.currentTxLSN
}

// InFlightTxLSN returns the LSN of a transaction whose changes have been
// decoded but not yet emitted (BEGIN seen, COMMIT not yet processed). The bool
// is false when no transaction is mid-flight.
func (d *Decoder) InFlightTxLSN() (pglogrepl.LSN, bool) {
	if d.pendingChanges == nil || d.pendingChanges.Len() == 0 {
		return 0, false
	}
	return d.currentTxLSN, true
}

// handleCommit hands the transaction's raw changes to the caller.
// Unchanged-TOAST fill and per-key compaction run once over the accumulator's
// whole flush window (batchAccumulator.flushTable), which subsumes the
// per-commit passes.
func (d *Decoder) handleCommit() ([]Change, error) {
	if d.pendingChanges == nil || d.pendingChanges.Len() == 0 {
		return nil, nil
	}
	if err := d.pendingChanges.Seal(); err != nil {
		return nil, err
	}
	d.committed = d.pendingChanges
	d.pendingChanges = newChangeSpoolWithBudget[Change](defaultTransactionMemoryBytes, d.memoryBudget, nil)
	return d.DrainCommitted(defaultCommittedDrainChanges)
}

func (d *Decoder) HasCommitted() bool {
	return d.committed != nil && d.committed.Len() > 0
}

func (d *Decoder) CommittedLowWater() (pglogrepl.LSN, bool) {
	return d.currentTxLSN, d.HasCommitted()
}

func (d *Decoder) DrainCommitted(limit int) ([]Change, error) {
	if !d.HasCommitted() {
		return nil, nil
	}
	changes, err := d.committed.Drain(limit)
	if err != nil {
		return nil, err
	}
	if d.committed.Len() == 0 {
		err = d.committed.Close()
		d.committed = nil
	}
	return changes, err
}

func (d *Decoder) Close() error {
	var err error
	if d.pendingChanges != nil {
		err = errors.Join(err, d.pendingChanges.Close())
	}
	if d.committed != nil {
		err = errors.Join(err, d.committed.Close())
	}
	return err
}

func (d *Decoder) handleInsert(data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("insert message too short")
	}

	relID := binary.BigEndian.Uint32(data[:4])
	data = data[4:]

	// Skip if not our target table
	if relID != d.targetRelID {
		return nil
	}

	rel := d.relations[relID]
	if rel == nil {
		return fmt.Errorf("unknown relation ID: %d", relID)
	}
	if rel.Stale {
		return nil
	}

	// Skip 'N' marker for new tuple
	if len(data) < 1 || data[0] != 'N' {
		return fmt.Errorf("expected 'N' marker in insert message")
	}
	data = data[1:]

	values, err := parseTupleData(data, rel, d.tableSchema, d.typeMap)
	if err != nil {
		return fmt.Errorf("failed to parse tuple data: %w", err)
	}

	return d.appendChange(Change{
		Operation: "INSERT",
		LSN:       d.currentTxLSN,
		Values:    values,
	})
}

func (d *Decoder) handleUpdate(data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("update message too short")
	}

	relID := binary.BigEndian.Uint32(data[:4])
	data = data[4:]

	if relID != d.targetRelID {
		return nil
	}

	rel := d.relations[relID]
	if rel == nil {
		return fmt.Errorf("unknown relation ID: %d", relID)
	}
	if rel.Stale {
		return nil
	}

	var old oldTuple

	// Check for key ('K') or old tuple ('O') marker
	if len(data) > 0 && (data[0] == 'K' || data[0] == 'O') {
		data = data[1:]
		var err error
		old, err = parseOldTuple(data, rel, d.tableSchema, d.typeMap)
		if err != nil {
			return fmt.Errorf("failed to parse old tuple: %w", err)
		}
		// Skip past the tuple data
		data = skipTupleData(data)
	}

	// New tuple marker
	if len(data) < 1 || data[0] != 'N' {
		return fmt.Errorf("expected 'N' marker in update message")
	}
	data = data[1:]

	values, err := parseTupleData(data, rel, d.tableSchema, d.typeMap)
	if err != nil {
		return fmt.Errorf("failed to parse new tuple: %w", err)
	}
	markMissingRelationColumnsUnchanged(values, rel)
	if err := old.check(values, d.tableSchema); err != nil {
		return err
	}

	return d.appendChange(Change{
		Operation: "UPDATE",
		LSN:       d.currentTxLSN,
		Values:    values,
		OldValues: old.values,
	})
}

func (d *Decoder) handleDelete(data []byte) error {
	if len(data) < 4 {
		return fmt.Errorf("delete message too short")
	}

	relID := binary.BigEndian.Uint32(data[:4])
	data = data[4:]

	if relID != d.targetRelID {
		return nil
	}

	rel := d.relations[relID]
	if rel == nil {
		return fmt.Errorf("unknown relation ID: %d", relID)
	}
	if rel.Stale {
		return nil
	}

	// Key ('K') or old tuple ('O') marker
	if len(data) < 1 || (data[0] != 'K' && data[0] != 'O') {
		return fmt.Errorf("expected 'K' or 'O' marker in delete message")
	}
	data = data[1:]

	values, err := parseTupleData(data, rel, d.tableSchema, d.typeMap)
	if err != nil {
		return fmt.Errorf("failed to parse tuple data: %w", err)
	}

	return d.appendChange(Change{
		Operation: "DELETE",
		LSN:       d.currentTxLSN,
		Values:    values,
	})
}

func readString(data []byte) (string, int) {
	for i, b := range data {
		if b == 0 {
			return string(data[:i]), i + 1
		}
	}
	return string(data), len(data)
}

func skipTupleData(data []byte) []byte {
	if len(data) < 2 {
		return data
	}

	numCols := binary.BigEndian.Uint16(data[:2])
	data = data[2:]

	for i := uint16(0); i < numCols; i++ {
		if len(data) < 1 {
			return data
		}

		colType := data[0]
		data = data[1:]

		switch colType {
		case tupleDataNull, tupleDataUnchanged:
			// No additional data
		case tupleDataText, tupleDataBinary:
			if len(data) < 4 {
				return data
			}
			length := binary.BigEndian.Uint32(data[:4])
			data = data[4:]
			if len(data) < int(length) {
				return data
			}
			data = data[length:]
		}
	}

	return data
}

func convertTextValue(text string, col schema.Column) (interface{}, error) {
	return convertTextValueWithMap(text, col, pgtype.NewMap())
}

func convertTextValueWithMap(text string, col schema.Column, typeMap *pgtype.Map) (interface{}, error) {
	return convertTextValueWithDelim(text, col, typeMap, ',')
}

// convertTextValueWithDelim decodes a text value whose array elements, if any,
// are separated by delim (see postgres.ArrayDelimiter).
func convertTextValueWithDelim(text string, col schema.Column, typeMap *pgtype.Map, delim byte) (interface{}, error) {
	if typeMap == nil {
		typeMap = pgtype.NewMap()
	}
	if col.NumericCheck == schema.NumericOverriddenDeclared {
		return convertDeclaredNumeric(text, col)
	}
	switch col.DataType {
	case schema.TypeBoolean:
		switch text {
		case "t", "true", "1":
			return true, nil
		case "f", "false", "0":
			return false, nil
		default:
			return nil, fmt.Errorf("invalid boolean %q", text)
		}
	case schema.TypeInt16:
		v, err := strconv.ParseInt(text, 10, 16)
		if err != nil {
			return nil, err
		}
		return int16(v), nil
	case schema.TypeInt32:
		v, err := strconv.ParseInt(text, 10, 32)
		if err != nil {
			return nil, err
		}
		return int32(v), nil
	case schema.TypeInt64:
		v, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, err
		}
		return v, nil
	case schema.TypeFloat32:
		v, err := strconv.ParseFloat(text, 32)
		if err != nil {
			return nil, err
		}
		return float32(v), nil
	case schema.TypeFloat64:
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return nil, err
		}
		return v, nil
	case schema.TypeTimestamp:
		return scanTextTime(typeMap, pgtype.TimestampOID, text)
	case schema.TypeTimestampTZ:
		return scanTextTime(typeMap, pgtype.TimestamptzOID, text)
	case schema.TypeDate:
		return scanTextTime(typeMap, pgtype.DateOID, text)
	case schema.TypeTime:
		formats := []string{
			"15:04:05.999999",
			"15:04:05",
		}
		for _, format := range formats {
			if t, err := time.Parse(format, text); err == nil {
				return t, nil
			}
		}
		// PostgreSQL accepts 24:00:00; match the binary decoder's wrap.
		if strings.HasPrefix(text, "24:00:00") && strings.TrimRight(text[len("24:00:00"):], ".0") == "" {
			return time.Date(0, time.January, 2, 0, 0, 0, 0, time.UTC), nil
		}
		return nil, fmt.Errorf("invalid PostgreSQL time %q", text)
	case schema.TypeDecimal:
		if postgres.IsCheckedNumeric(col) {
			if err := checkNumericText(text, col); err != nil {
				return nil, err
			}
			return text, nil
		}
		if err := checkDecimalRange(text, col); err != nil {
			return nil, err
		}
		return text, nil // Keep as string for decimal handling
	case schema.TypeBinary:
		// bytea arrives as a hex literal ("\x48...") in text mode; decode it so
		// the destination stores the raw bytes, matching the snapshot path and
		// binary-mode decoding.
		if strings.HasPrefix(text, `\x`) {
			if b, err := hex.DecodeString(text[2:]); err == nil {
				return b, nil
			} else {
				return nil, err
			}
		}
		return []byte(text), nil
	case schema.TypeArray:
		// Logical replication delivers arrays as Postgres array literals
		// ({a,b}), not JSON arrays, so parse the literal and convert each
		// element by the element type. Returning a []interface{} lets the list
		// builder populate the array; the snapshot path produces the same shape
		// via pgx, keeping streaming and snapshot consistent.
		elems, ok := postgres.ParseArrayLiteralDelim(text, delim)
		if !ok {
			return nil, fmt.Errorf("invalid PostgreSQL array literal %q", text)
		}
		elemCol := arrayElementColumn(col)
		out := make([]interface{}, len(elems))
		for i, e := range elems {
			if e.IsNull {
				out[i] = nil
				continue
			}
			value, err := convertTextValueWithMap(e.Value, elemCol, typeMap)
			if err != nil {
				return nil, fmt.Errorf("invalid array element %d: %w", i, err)
			}
			out[i] = value
		}
		return out, nil
	default:
		return text, nil
	}
}

// decimalPrecision mirrors schema.DataTypeToArrowType's decimal sizing.
func decimalPrecision(col schema.Column) int {
	if col.Precision <= 0 {
		return 38
	}
	return min(col.Precision, 76)
}

// checkDecimalRange rejects NaN, infinities and values that, rounded to the column's scale
// as the Arrow layer does, do not fit its DECIMAL(p,s).
func checkDecimalRange(text string, col schema.Column) error {
	scaled, ok := arrowconv.ScaledDecimal(text, int32(col.Scale))
	if !ok {
		col.Precision = decimalPrecision(col)
		return postgres.SpecialNumericError(text, col)
	}
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimalPrecision(col))), nil)
	if scaled.Abs(scaled).Cmp(limit) >= 0 {
		return fmt.Errorf("PostgreSQL numeric %s exceeds DECIMAL(%d,%d)", text, decimalPrecision(col), col.Scale)
	}
	return nil
}

var wideYear = regexp.MustCompile(`^(\d{5,})(-.*)$`)

// scanTextTime parses PostgreSQL date/timestamp text. pgx's text parser only
// accepts four-digit years, while PostgreSQL emits years past 9999 (which the
// binary decoder and snapshot accept); those are parsed with a stand-in year
// of the same leap-ness and shifted back.
func scanTextTime(typeMap *pgtype.Map, oid uint32, text string) (any, error) {
	var value time.Time
	err := typeMap.Scan(oid, pgtype.TextFormatCode, []byte(text), &value)
	if err == nil {
		return value, nil
	}
	match := wideYear.FindStringSubmatch(text)
	if match == nil {
		return nil, err
	}
	year, convErr := strconv.Atoi(match[1])
	if convErr != nil {
		return nil, err
	}
	standIn := 2001
	if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
		standIn = 2000
	}
	if scanErr := typeMap.Scan(oid, pgtype.TextFormatCode, []byte(strconv.Itoa(standIn)+match[2]), &value); scanErr != nil {
		return nil, err
	}
	return value.UTC().AddDate(year-standIn, 0, 0), nil
}
