package postgres_cdc

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pgx/v5/pgtype"
)

// SchemaChangedError reports mid-stream DDL on a target table that the current
// stream cannot represent: a column added after the stream started, or a
// column type change. Streaming readers catch it and rebuild the stream around
// the refreshed schema; batch runs surface it and heal on restart.
type SchemaChangedError struct {
	Table      string
	Column     string
	Reason     string
	Mismatches []SchemaMismatch
}

type SchemaMismatch struct {
	Column string
	Reason string
}

// TableReincarnatedError reports that a relation with the configured table
// name now has a different PostgreSQL OID. No row from the replacement table
// may be decoded until the destination has been replaced from a fresh snapshot.
type TableReincarnatedError struct {
	Table    string
	Previous string
	Current  string
}

func (e *TableReincarnatedError) Error() string {
	return fmt.Sprintf("table %s was dropped and recreated (incarnation %s -> %s)", e.Table, e.Previous, e.Current)
}

func (e *SchemaChangedError) Error() string {
	if len(e.Mismatches) > 1 {
		return fmt.Sprintf("table %s: %d columns changed; restart the pipeline to pick up the new schema", e.Table, len(e.Mismatches))
	}
	return fmt.Sprintf("table %s: column %q %s; restart the pipeline to pick up the new schema", e.Table, e.Column, e.Reason)
}

func newSchemaChangedError(table string, mismatches []SchemaMismatch) *SchemaChangedError {
	first := mismatches[0]
	return &SchemaChangedError{Table: table, Column: first.Column, Reason: first.Reason, Mismatches: mismatches}
}

func (e *SchemaChangedError) Columns() []string {
	if len(e.Mismatches) == 0 {
		return []string{e.Column}
	}
	columns := make([]string, 0, len(e.Mismatches))
	seen := make(map[string]struct{}, len(e.Mismatches))
	for _, mismatch := range e.Mismatches {
		if _, ok := seen[mismatch.Column]; ok {
			continue
		}
		seen[mismatch.Column] = struct{}{}
		columns = append(columns, mismatch.Column)
	}
	return columns
}

type RelationInfo struct {
	RelationID      uint32
	ReplicaIdentity byte
	Namespace       string
	Name            string
	Columns         []RelationColumn
	// SchemaIndex maps each relation column to its index in the connect-time
	// schema's source columns, resolved by name (-1 when the schema has no such
	// column). Nil means no mapping was built and tuples decode positionally.
	SchemaIndex []int
	// Stale marks historical pre-DDL relation metadata replayed after the table
	// was resnapshotted at a newer shape. StaleErr carries the suppressed error
	// for non-historical pre-snapshot relations so a post-snapshot tuple reusing
	// this cached relation fails loudly instead of silently dropping rows.
	Stale    bool
	StaleErr error
	// MissingFromRelation marks schema columns with no value in this relation.
	MissingFromRelation []bool
	loss                *numericguard.Loss
}

type RelationColumn struct {
	Flags    uint8
	Name     string
	DataType uint32
	TypeMod  int32
}

func (r *RelationInfo) hasColumn(name string) bool {
	for _, c := range r.Columns {
		if c.Name == name {
			return true
		}
	}
	return false
}

func (r *RelationInfo) column(name string) (RelationColumn, bool) {
	for _, c := range r.Columns {
		if c.Name == name {
			return c, true
		}
	}
	return RelationColumn{}, false
}

func parseRelationMessage(data []byte) (*RelationInfo, error) {
	if len(data) < 4 {
		return nil, fmt.Errorf("relation message too short")
	}

	relID := binary.BigEndian.Uint32(data[:4])
	data = data[4:]

	namespace, n := readString(data)
	data = data[n:]

	name, n := readString(data)
	data = data[n:]

	// Replica identity determines which old-tuple columns can identify a row.
	if len(data) < 1 {
		return nil, fmt.Errorf("relation message missing replica identity")
	}
	identity := data[0]
	data = data[1:]

	if len(data) < 2 {
		return nil, fmt.Errorf("relation message missing column count")
	}
	numCols := binary.BigEndian.Uint16(data[:2])
	data = data[2:]

	columns := make([]RelationColumn, numCols)
	for i := uint16(0); i < numCols; i++ {
		if len(data) < 1 {
			return nil, fmt.Errorf("relation message column flags truncated")
		}
		flags := data[0]
		data = data[1:]

		colName, n := readString(data)
		data = data[n:]

		if len(data) < 4 {
			return nil, fmt.Errorf("relation message column type truncated")
		}
		dataType := binary.BigEndian.Uint32(data[:4])
		data = data[4:]

		if len(data) < 4 {
			return nil, fmt.Errorf("relation message column typemod truncated")
		}
		typeMod := int32(binary.BigEndian.Uint32(data[:4]))
		data = data[4:]

		columns[i] = RelationColumn{
			Flags:    flags,
			Name:     colName,
			DataType: dataType,
			TypeMod:  typeMod,
		}
	}

	return &RelationInfo{
		RelationID:      relID,
		ReplicaIdentity: identity,
		Namespace:       namespace,
		Name:            name,
		Columns:         columns,
	}, nil
}

// mapRelationToSchema resolves each Relation-message column to its position in
// the connect-time schema by name and stores the mapping in rel.SchemaIndex.
// pgoutput resends a Relation message whenever a table's shape changes, so
// decoding through this mapping keeps values in the right columns even when the
// relation's column ordinals no longer line up with the schema (e.g. WAL
// replayed across a DROP COLUMN that happened while the pipeline was down).
//
// Mid-stream DDL the fixed destination schema cannot represent fails loudly
// instead of silently dropping or corrupting values: a column added after the
// stream started would have its values discarded, and a column type change
// would make the connect-time text conversion silently produce NULLs.
// Restarting the pipeline re-fetches the schema and replays from the last
// checkpoint, so the failed transaction's data is recovered. prev is the last
// Relation message seen for this relation (nil on the first one). A caller may
// allow a first-message column only after a live catalog refresh proves that
// column has already been dropped and the message is replayed pre-DDL WAL.
func mapRelationToSchema(rel, prev *RelationInfo, tableSchema *schema.TableSchema, tableName string, allowedUnknown ...map[string]struct{}) error {
	nSource := sourceColumnCount(tableSchema)
	schemaIdx := make(map[string]int, nSource)
	for i := 0; i < nSource; i++ {
		schemaIdx[tableSchema.Columns[i].Name] = i
	}

	rel.SchemaIndex = make([]int, len(rel.Columns))
	mapped := make([]bool, nSource)
	var mismatches []SchemaMismatch
	addMismatch := func(column, reason string) {
		mismatches = append(mismatches, SchemaMismatch{Column: column, Reason: reason})
	}
	for i, col := range rel.Columns {
		idx, ok := schemaIdx[col.Name]
		if !ok {
			if len(allowedUnknown) > 0 {
				if _, allowed := allowedUnknown[0][col.Name]; allowed {
					rel.SchemaIndex[i] = -1
					continue
				}
			}
			if prev != nil && !prev.hasColumn(col.Name) {
				addMismatch(col.Name, "was added mid-stream and is not part of the destination schema")
				continue
			}
			addMismatch(col.Name, "is present in the first replication relation but not the captured schema")
			continue
		}
		matches, known := oidMatchesColumn(col.DataType, tableSchema.Columns[idx])
		if prev == nil && known && !matches {
			if len(allowedUnknown) > 0 {
				if _, allowed := allowedUnknown[0][col.Name]; allowed {
					rel.Stale = true
					rel.SchemaIndex[i] = idx
					mapped[idx] = true
					continue
				}
			}
			addMismatch(col.Name, fmt.Sprintf("has historical type OID %d that does not match the live captured schema", col.DataType))
			rel.SchemaIndex[i] = idx
			mapped[idx] = true
			continue
		}
		typmodMatches, typmodKnown := typmodMatchesColumn(col, tableSchema.Columns[idx])
		if prev == nil && typmodKnown && !typmodMatches {
			if len(allowedUnknown) > 0 {
				if _, allowed := allowedUnknown[0][col.Name]; allowed {
					rel.Stale = true
					rel.SchemaIndex[i] = idx
					mapped[idx] = true
					continue
				}
			}
			addMismatch(col.Name, fmt.Sprintf("has historical type modifier %d that does not match the live captured schema", col.TypeMod))
			rel.SchemaIndex[i] = idx
			mapped[idx] = true
			continue
		}
		if prev != nil {
			if prevCol, ok := prev.column(col.Name); ok && prevCol.DataType != col.DataType {
				// A transition whose new type agrees with the connect-time schema
				// is a replay across a type change the restart already picked up;
				// it must pass or the error would recur on every restart.
				newMatches, newKnown := oidMatchesColumn(col.DataType, tableSchema.Columns[idx])
				_, prevKnown := oidMatchesColumn(prevCol.DataType, tableSchema.Columns[idx])
				// varchar(n) -> text keeps the internal type but lifts the
				// length bound the destination column was sized for.
				typmodMatches, relevant := typmodMatchesColumn(col, tableSchema.Columns[idx])
				if newKnown && !newMatches || !newKnown && prevKnown || relevant && !typmodMatches {
					addMismatch(col.Name, fmt.Sprintf("changed type mid-stream (OID %d -> %d)", prevCol.DataType, col.DataType))
				}
				if !newKnown && !prevKnown {
					config.Debug("[CDC] Table %s: column %q custom/unknown type transition (OID %d -> %d) cannot be verified; keeping schema mapping", tableName, col.Name, prevCol.DataType, col.DataType)
				} else {
					config.Debug("[CDC] Table %s: column %q type transition (OID %d -> %d) matches the connect-time schema", tableName, col.Name, prevCol.DataType, col.DataType)
				}
			}
			if prevCol, ok := prev.column(col.Name); ok && prevCol.DataType == col.DataType && prevCol.TypeMod != col.TypeMod {
				newMatches, relevant := typmodMatchesColumn(col, tableSchema.Columns[idx])
				if relevant && !newMatches {
					addMismatch(col.Name, fmt.Sprintf("changed type modifier mid-stream (%d -> %d)", prevCol.TypeMod, col.TypeMod))
				}
			}
		}
		rel.SchemaIndex[i] = idx
		mapped[idx] = true
	}
	rel.MissingFromRelation = make([]bool, nSource)
	for i := 0; i < nSource; i++ {
		rel.MissingFromRelation[i] = !mapped[i]
	}
	if len(mismatches) > 0 {
		return newSchemaChangedError(tableName, mismatches)
	}

	if len(allowedUnknown) > 0 {
		reconcileAllowedRelationColumns(rel, tableSchema, schemaIdx, allowedUnknown[0])
	}

	for i := 0; i < nSource; i++ {
		if !mapped[i] {
			config.Debug("[CDC] Table %s: column %q is missing from the replicated relation; its values will be NULL", tableName, tableSchema.Columns[i].Name)
		}
	}

	if !rel.Stale && rel.ReplicaIdentity != 0 && rel.ReplicaIdentity != 'f' {
		var identityKeys []string
		for _, col := range rel.Columns {
			if col.Flags&1 != 0 {
				identityKeys = append(identityKeys, col.Name)
			}
		}
		if len(tableSchema.PrimaryKeys) > 0 && !sameKeyColumns(tableSchema.PrimaryKeys, identityKeys) {
			return fmt.Errorf("replica identity keys %v for %s do not match merge keys %v; restart with --full-refresh using the current replica identity, or configure REPLICA IDENTITY FULL", identityKeys, tableName, tableSchema.PrimaryKeys)
		}
	}

	return nil
}

func reconcileAllowedRelationColumns(rel *RelationInfo, tableSchema *schema.TableSchema, schemaIdx map[string]int, allowed map[string]struct{}) {
	if len(allowed) == 0 {
		return
	}

	currentShape := true
	for name := range allowed {
		idx, expected := schemaIdx[name]
		relCol, present := rel.column(name)
		if !expected {
			if present {
				currentShape = false
			}
			continue
		}
		if !present {
			currentShape = false
			rel.Stale = true
			continue
		}

		if matches, known := oidMatchesColumn(relCol.DataType, tableSchema.Columns[idx]); known && !matches {
			currentShape = false
			rel.Stale = true
			continue
		}
		if matches, known := typmodMatchesColumn(relCol, tableSchema.Columns[idx]); known && !matches {
			currentShape = false
			rel.Stale = true
		}
	}

	if currentShape && !rel.Stale {
		clear(allowed)
	}
}

func typmodMatchesColumn(rel RelationColumn, col schema.Column) (bool, bool) {
	switch rel.DataType {
	case oidNumeric:
		if col.NumericCheck == schema.NumericOverridden {
			return true, true
		}
		if rel.TypeMod == -1 {
			if col.NumericCheck == schema.NumericOverriddenDeclared {
				return false, true
			}
			return col.DataType == schema.TypeDecimal && col.Precision == 38 && col.Scale == 9, true
		}
		mod := rel.TypeMod - 4
		precision := int((mod >> 16) & 0xffff)
		scale := int(mod & 0x7ff)
		if scale&0x400 != 0 {
			scale |= ^0x7ff
		}
		if scale < 0 {
			precision, scale = precision-scale, 0
		}
		isNumeric := col.DataType == schema.TypeDecimal || col.NumericCheck == schema.NumericOverriddenDeclared
		return isNumeric && col.Precision == precision && col.Scale == scale, true
	case 1042, 1043: // bpchar, varchar
		length := 0
		if rel.TypeMod >= 4 {
			length = int(rel.TypeMod - 4)
		}
		return col.DataType == schema.TypeString && col.MaxLength == length, true
	case 25: // text
		return col.DataType == schema.TypeString && col.MaxLength == 0, true
	default:
		return true, false
	}
}

// oidMatchesColumn reports whether a relation column's pg type OID maps to the
// same internal data type as the connect-time schema column, and whether the OID
// was known to pgtype's built-in map. Unknown OIDs are custom/domain/enum types;
// when both sides of a transition are unknown, the decoder cannot verify a type
// mismatch and must not rebuild forever on the same WAL records.
func oidMatchesColumn(oid uint32, col schema.Column) (bool, bool) {
	t, ok := pgtype.NewMap().TypeForOID(oid)
	if !ok {
		return false, false
	}
	if col.NumericCheck >= schema.NumericOverridden {
		switch oid {
		case pgtype.NumericOID:
			return col.DataType != schema.TypeArray, true
		case pgtype.NumericArrayOID:
			return col.DataType == schema.TypeArray, true
		}
		return false, true
	}
	dt, _, _, arrayType := postgres.MapPostgresToDataType(t.Name)
	return dt == col.DataType && arrayType == col.ArrayType, true
}

// parseTupleData decodes a pgoutput TupleData block into a slice indexed by the
// connect-time schema's source columns, routing each wire value through the
// relation's name-resolved SchemaIndex rather than its ordinal position. Values
// for relation columns with no schema counterpart are discarded; schema columns
// absent from the relation stay nil (NULL).
func parseTupleData(data []byte, rel *RelationInfo, tableSchema *schema.TableSchema, typeMap *pgtype.Map) ([]interface{}, error) {
	return parseTuple(data, rel, tableSchema, typeMap, nil)
}

// parseTuple is parseTupleData that hands values a numeric column cannot store
// to reject, when set, and leaves them nil.
func parseTuple(data []byte, rel *RelationInfo, tableSchema *schema.TableSchema, typeMap *pgtype.Map, reject func(schemaIdx int, err error)) ([]interface{}, error) {
	if len(data) < 2 {
		return nil, fmt.Errorf("tuple data too short")
	}

	numCols := binary.BigEndian.Uint16(data[:2])
	data = data[2:]

	values := make([]interface{}, sourceColumnCount(tableSchema))

	for i := uint16(0); i < numCols; i++ {
		if len(data) < 1 {
			return nil, fmt.Errorf("tuple data truncated at column %d", i)
		}

		colType := data[0]
		data = data[1:]

		schemaIdx := int(i)
		if rel.SchemaIndex != nil {
			schemaIdx = -1
			if int(i) < len(rel.SchemaIndex) {
				schemaIdx = rel.SchemaIndex[i]
			}
		}
		if schemaIdx >= len(values) {
			schemaIdx = -1
		}

		switch colType {
		case tupleDataNull:
			// values[schemaIdx] is already nil
		case tupleDataUnchanged:
			if schemaIdx >= 0 {
				values[schemaIdx] = tupleUnchangedMarker
			}
		case tupleDataText:
			if len(data) < 4 {
				return nil, fmt.Errorf("text length truncated")
			}
			length := binary.BigEndian.Uint32(data[:4])
			data = data[4:]

			if len(data) < int(length) {
				return nil, fmt.Errorf("text data truncated")
			}
			textVal := string(data[:length])
			data = data[length:]

			if schemaIdx >= 0 {
				col := tableSchema.Columns[schemaIdx]
				delim := byte(',')
				if int(i) < len(rel.Columns) {
					delim = postgres.ArrayDelimiter(rel.Columns[i].DataType)
				}
				value, err := convertTextValueWithDelim(textVal, col, typeMap, delim)
				if err != nil {
					if reject != nil && numericguard.IsValueError(err) {
						reject(schemaIdx, err)
						continue
					}
					return nil, fmt.Errorf("failed to decode text value for column %q: %w", col.Name, err)
				}
				values[schemaIdx] = value
				recordNumericLoss(rel.loss, rel.Namespace+"."+rel.Name, col, value)
			}
		case tupleDataBinary:
			if len(data) < 4 {
				return nil, fmt.Errorf("binary length truncated")
			}
			length := binary.BigEndian.Uint32(data[:4])
			data = data[4:]

			if len(data) < int(length) {
				return nil, fmt.Errorf("binary data truncated")
			}
			if schemaIdx >= 0 {
				if int(i) < len(rel.Columns) {
					v, err := convertBinaryValue(data[:length], tableSchema.Columns[schemaIdx], rel.Columns[i].DataType, typeMap)
					if err != nil {
						if reject == nil || !numericguard.IsValueError(err) {
							return nil, err
						}
						reject(schemaIdx, err)
					}
					values[schemaIdx] = v
					recordNumericLoss(rel.loss, rel.Namespace+"."+rel.Name, tableSchema.Columns[schemaIdx], v)
				} else {
					values[schemaIdx] = append([]byte(nil), data[:length]...)
				}
			}
			data = data[length:]
		default:
			return nil, fmt.Errorf("unknown tuple data type: %c", colType)
		}
	}

	return values, nil
}

// oldTuple is the old row image of an UPDATE. Most updates of keyed tables
// never load it, so a value that cannot be stored only matters if it is used.
type oldTuple struct {
	values   []interface{}
	rejected map[int]error
}

func parseOldTuple(data []byte, rel *RelationInfo, tableSchema *schema.TableSchema, typeMap *pgtype.Map) (oldTuple, error) {
	old := oldTuple{}
	var err error
	old.values, err = parseTuple(data, rel, tableSchema, typeMap, func(schemaIdx int, err error) {
		if old.rejected == nil {
			old.rejected = make(map[int]error)
		}
		old.rejected[schemaIdx] = err
	})
	return old, err
}

// check fails when the update to newValues emits a value that was rejected:
// as a key, in the delete of a changed key or of a keyless row, or in place of
// a column the new image leaves out.
func (t oldTuple) check(newValues []interface{}, tableSchema *schema.TableSchema) error {
	if len(t.rejected) == 0 {
		return nil
	}
	pkIndices := pkColumnIndices(tableSchema.Columns, tableSchema.PrimaryKeys)
	change := Change{Operation: "UPDATE", Values: newValues, OldValues: t.values}
	emitted := updateNeedsExpansion(change, pkIndices, len(pkIndices) == 0)
	for idx, err := range t.rejected {
		if emitted || slices.Contains(pkIndices, idx) || isTupleUnchanged(newValues[idx]) {
			return fmt.Errorf("failed to parse old tuple: %w", err)
		}
	}
	return nil
}

func markMissingRelationColumnsUnchanged(values []interface{}, rel *RelationInfo) {
	if rel == nil || len(rel.SchemaIndex) == 0 {
		return
	}
	mapped := make([]bool, len(values))
	for _, schemaIndex := range rel.SchemaIndex {
		if schemaIndex >= 0 && schemaIndex < len(mapped) {
			mapped[schemaIndex] = true
		}
	}
	for i := range values {
		if !mapped[i] {
			values[i] = tupleUnchangedMarker
			if i < len(rel.MissingFromRelation) && rel.MissingFromRelation[i] {
				values[i] = tupleRelationMissingMarker
			}
		}
	}
}
