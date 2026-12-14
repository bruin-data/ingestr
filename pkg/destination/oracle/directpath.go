package oracle

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	goora "github.com/sijms/go-ora/v2"
)

// Direct-path loads (go-ora BulkCopy) write formatted blocks above the high-water
// mark without undo, which is several times cheaper on the server than array
// INSERTs. The server trusts the stream: it neither converts nor validates
// values, so this path only runs for staging tables created by this run, with no
// indexes, on AL32UTF8 databases, and every value is checked against its column
// before a batch is sent. A batch that fails any check is written with the
// regular INSERT path, which reports the same errors it always has.

const directPathMaxRowBytes = 60000

type directPathColumn struct {
	name      string
	dataType  string
	nullable  bool
	byteLen   int
	charLen   int
	charUsed  bool
	precision int
	scale     int
	hasScale  bool
}

type directPathEncoder func(dst []byte, arr arrow.Array, row int) ([]byte, bool)

type directPathPlan struct {
	columns  []directPathColumn
	names    []string
	arrow    *arrow.Schema
	encoders []directPathEncoder
}

// directPathBatch carries the record until it is loaded; stream is nil when the
// batch must be inserted.
type directPathBatch struct {
	record  arrow.RecordBatch
	columns []string
	stream  []byte
}

func (d *OracleDestination) markCreatedTable(table string) {
	d.createdMu.Lock()
	defer d.createdMu.Unlock()
	if d.createdTables == nil {
		d.createdTables = map[string]bool{}
	}
	schemaName, tableName := d.effectiveSchemaTable(table)
	d.createdTables[schemaName+"."+tableName] = true
}

func (d *OracleDestination) createdByThisRun(schemaName, tableName string) bool {
	d.createdMu.Lock()
	defer d.createdMu.Unlock()
	return d.createdTables[schemaName+"."+tableName]
}

// tryAcquireDirectPathSlot caps concurrent direct-path loads: each holds a pooled
// connection until its input ends, and multi-table writes run one per table, so
// an uncapped number would starve the pool and stall every table.
func (d *OracleDestination) tryAcquireDirectPathSlot(table string) bool {
	select {
	case d.directPathSlots <- struct{}{}:
		return true
	default:
		config.Debug("[ORACLE] Direct-path load slots in use; %s uses INSERT", table)
		return false
	}
}

func (d *OracleDestination) databaseIsAL32UTF8(ctx context.Context) bool {
	d.charsetOnce.Do(func() {
		var charset string
		err := d.db.QueryRowContext(ctx, "SELECT VALUE FROM NLS_DATABASE_PARAMETERS WHERE PARAMETER = 'NLS_CHARACTERSET'").Scan(&charset)
		d.charsetAL32UTF8 = err == nil && charset == "AL32UTF8"
		config.Debug("[ORACLE] Database character set %q (direct path %v)", charset, d.charsetAL32UTF8)
	})
	return d.charsetAL32UTF8
}

// directPathTable returns the dictionary columns of a staging table this run
// created, or false when the table must be loaded with INSERTs.
func (d *OracleDestination) directPathTable(ctx context.Context, table string) (string, string, []directPathColumn, bool, error) {
	schemaName, tableName := d.effectiveSchemaTable(table)
	if !directPathSupported || !d.createdByThisRun(schemaName, tableName) || !d.databaseIsAL32UTF8(ctx) {
		return "", "", nil, false, nil
	}

	var blockers int
	err := d.db.QueryRowContext(ctx, `
		SELECT (SELECT COUNT(*) FROM ALL_INDEXES i WHERE i.TABLE_OWNER = :1 AND i.TABLE_NAME = :2
		          AND NOT EXISTS (SELECT 1 FROM ALL_CONSTRAINTS c WHERE c.OWNER = i.TABLE_OWNER
		            AND c.TABLE_NAME = i.TABLE_NAME AND c.CONSTRAINT_TYPE = 'P' AND c.INDEX_NAME = i.INDEX_NAME))
		     + (SELECT COUNT(*) FROM ALL_TRIGGERS WHERE TABLE_OWNER = :1 AND TABLE_NAME = :2)
		     + (SELECT COUNT(*) FROM ALL_CONSTRAINTS WHERE OWNER = :1 AND TABLE_NAME = :2 AND CONSTRAINT_TYPE NOT IN ('C', 'P'))
		     + (SELECT COUNT(*) FROM ALL_TABLES WHERE OWNER = :1 AND TABLE_NAME = :2
		          AND (PARTITIONED <> 'NO' OR IOT_TYPE IS NOT NULL OR TEMPORARY <> 'N' OR CLUSTER_NAME IS NOT NULL))
		FROM DUAL`, schemaName, tableName).Scan(&blockers)
	if err != nil {
		return "", "", nil, false, fmt.Errorf("failed to inspect %s for direct-path load: %w", table, err)
	}
	if blockers > 0 {
		return "", "", nil, false, nil
	}

	rows, err := d.db.QueryContext(ctx, `
		SELECT COLUMN_NAME, DATA_TYPE, NULLABLE, DATA_LENGTH, CHAR_LENGTH, CHAR_USED, DATA_PRECISION, DATA_SCALE,
		       CASE WHEN DATA_DEFAULT IS NULL THEN 0 ELSE 1 END
		FROM ALL_TAB_COLUMNS
		WHERE OWNER = :1 AND TABLE_NAME = :2
		ORDER BY COLUMN_ID`, schemaName, tableName)
	if err != nil {
		return "", "", nil, false, fmt.Errorf("failed to read columns of %s: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	var columns []directPathColumn
	var lobColumns []string
	for rows.Next() {
		var (
			col              directPathColumn
			nullable         string
			charUsed         sql.NullString
			precision, scale sql.NullInt64
			byteLen, charLen sql.NullInt64
			hasDefault       int
		)
		if err := rows.Scan(&col.name, &col.dataType, &nullable, &byteLen, &charLen, &charUsed, &precision, &scale, &hasDefault); err != nil {
			return "", "", nil, false, fmt.Errorf("failed to scan columns of %s: %w", table, err)
		}
		if hasDefault != 0 {
			return "", "", nil, false, nil
		}
		switch col.dataType {
		case "CLOB", "NCLOB", "BLOB":
			lobColumns = append(lobColumns, col.name+" "+col.dataType)
		}
		col.nullable = nullable == "Y"
		col.byteLen = int(byteLen.Int64)
		col.charLen = int(charLen.Int64)
		col.charUsed = charUsed.String == "C"
		col.precision = int(precision.Int64)
		col.scale = int(scale.Int64)
		col.hasScale = scale.Valid
		columns = append(columns, col)
	}
	if err := rows.Err(); err != nil {
		return "", "", nil, false, err
	}
	// No batch can use direct path with LOBs. Avoid holding an idle loader
	// connection while the INSERT workers compete for the rest of the pool.
	if len(lobColumns) > 0 {
		config.Debug("[ORACLE] Using INSERT for %s because direct path does not support %s", table, strings.Join(lobColumns, ", "))
		return "", "", nil, false, nil
	}
	return schemaName, tableName, columns, true, nil
}

// planDirectPath matches the record's fields to the table's columns and picks an
// encoder for each; it returns nil when any column has no exact encoding.
func planDirectPath(columns []directPathColumn, sc *arrow.Schema) *directPathPlan {
	if len(columns) == 0 || len(columns) > 255 || sc.NumFields() != len(columns) {
		return nil
	}
	byName := make(map[string]int, len(columns))
	for i, col := range columns {
		byName[col.name] = i
	}
	plan := &directPathPlan{
		columns:  make([]directPathColumn, sc.NumFields()),
		names:    make([]string, sc.NumFields()),
		arrow:    sc,
		encoders: make([]directPathEncoder, sc.NumFields()),
	}
	rowBytes := 0
	for i, field := range sc.Fields() {
		idx, ok := byName[canonicalIdentifier(field.Name)]
		if !ok {
			idx, ok = byName[field.Name]
		}
		if !ok {
			return nil
		}
		col := columns[idx]
		delete(byName, col.name)
		enc := directPathEncoderFor(col, field.Type)
		if enc == nil {
			return nil
		}
		plan.columns[i] = col
		plan.names[i] = col.name
		plan.encoders[i] = enc
		rowBytes += col.byteLen + 3
	}
	if rowBytes > directPathMaxRowBytes {
		return nil
	}
	return plan
}

func directPathEncoderFor(col directPathColumn, dt arrow.DataType) directPathEncoder {
	switch col.dataType {
	case "NUMBER":
		return numberEncoder(col, underlyingType(dt))
	case "BINARY_DOUBLE":
		switch underlyingType(dt).ID() {
		case arrow.FLOAT64:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return encodeOracleBinaryDouble(dst, arr.(*array.Float64).Value(row)), true
			}
		case arrow.FLOAT32:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return encodeOracleBinaryDouble(dst, float64(arr.(*array.Float32).Value(row))), true
			}
		}
	case "BINARY_FLOAT":
		if underlyingType(dt).ID() == arrow.FLOAT32 {
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return encodeOracleBinaryFloat(dst, arr.(*array.Float32).Value(row)), true
			}
		}
	case "VARCHAR2":
		switch underlyingType(dt).ID() {
		case arrow.STRING:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return appendVarchar2(dst, arr.(*array.String).Value(row), col)
			}
		case arrow.LARGE_STRING:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return appendVarchar2(dst, arr.(*array.LargeString).Value(row), col)
			}
		}
	case "RAW":
		if underlyingType(dt).ID() == arrow.BINARY {
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				v := arr.(*array.Binary).Value(row)
				if len(v) > col.byteLen {
					return dst, false
				}
				return append(dst, v...), true
			}
		}
	case "DATE":
		switch underlyingType(dt).ID() {
		case arrow.DATE32:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				return appendOracleDate(dst, arr.(*array.Date32).Value(row).ToTime())
			}
		case arrow.DATE64:
			return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
				t := arr.(*array.Date64).Value(row).ToTime()
				if !t.Equal(t.Truncate(24 * time.Hour)) {
					return dst, false
				}
				return appendOracleDate(dst, t)
			}
		}
	default:
		if ts, ok := underlyingType(dt).(*arrow.TimestampType); ok {
			return timestampEncoder(col, ts)
		}
	}
	return nil
}

func appendVarchar2(dst []byte, v string, col directPathColumn) ([]byte, bool) {
	if len(v) > col.byteLen || !utf8.ValidString(v) {
		return dst, false
	}
	if col.charUsed && len(v) > col.charLen && utf8.RuneCountInString(v) > col.charLen {
		return dst, false
	}
	return append(dst, v...), true
}

func appendOracleDate(dst []byte, t time.Time) ([]byte, bool) {
	if !oracleDateTimeInRange(t) {
		return dst, false
	}
	return appendOracleDateTime(dst, t), true
}

func timestampEncoder(col directPathColumn, ts *arrow.TimestampType) directPathEncoder {
	var digits int
	switch ts.Unit {
	case arrow.Second:
		digits = 0
	case arrow.Millisecond:
		digits = 3
	case arrow.Microsecond:
		digits = 6
	default:
		digits = 9
	}
	zoned := strings.HasSuffix(col.dataType, ") WITH TIME ZONE")
	if !strings.HasPrefix(col.dataType, "TIMESTAMP(") || col.scale < digits ||
		(zoned != (ts.TimeZone != "")) || (!zoned && col.dataType != fmt.Sprintf("TIMESTAMP(%d)", col.scale)) ||
		(zoned && col.dataType != fmt.Sprintf("TIMESTAMP(%d) WITH TIME ZONE", col.scale)) {
		return nil
	}
	unit := ts.Unit
	return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
		t := arr.(*array.Timestamp).Value(row).ToTime(unit)
		if !oracleDateTimeInRange(t) {
			return dst, false
		}
		if zoned {
			return encodeOracleTimestampUTC(dst, t), true
		}
		return encodeOracleTimestamp(dst, t), true
	}
}

func numberEncoder(col directPathColumn, dt arrow.DataType) directPathEncoder {
	colScale := 0
	if col.hasScale {
		colScale = col.scale
	}
	if colScale < 0 {
		return nil
	}
	// maxIntDigits bounds the digits left of the decimal point; 0 means unbounded.
	maxIntDigits := 0
	if col.precision > 0 {
		maxIntDigits = col.precision - colScale
		if maxIntDigits <= 0 {
			return nil
		}
	}
	appendDigits := func(dst []byte, negative bool, digits []byte, scale int) ([]byte, bool) {
		significant := digits
		for len(significant) > 0 && significant[0] == '0' {
			significant = significant[1:]
		}
		if maxIntDigits > 0 && len(significant)-scale > maxIntDigits {
			return dst, false
		}
		return encodeOracleNumber(dst, negative, significant, scale)
	}
	appendInt := func(dst []byte, v int64) ([]byte, bool) {
		var buf [24]byte
		digits := strconv.AppendInt(buf[:0], v, 10)
		negative := v < 0
		if negative {
			digits = digits[1:]
		}
		return appendDigits(dst, negative, digits, 0)
	}
	appendUint := func(dst []byte, v uint64) ([]byte, bool) {
		var buf [24]byte
		return appendDigits(dst, false, strconv.AppendUint(buf[:0], v, 10), 0)
	}

	switch dt := dt.(type) {
	case *arrow.BooleanType:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			if arr.(*array.Boolean).Value(row) {
				return appendInt(dst, 1)
			}
			return appendInt(dst, 0)
		}
	case *arrow.Int8Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendInt(dst, int64(arr.(*array.Int8).Value(row)))
		}
	case *arrow.Int16Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendInt(dst, int64(arr.(*array.Int16).Value(row)))
		}
	case *arrow.Int32Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendInt(dst, int64(arr.(*array.Int32).Value(row)))
		}
	case *arrow.Int64Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendInt(dst, arr.(*array.Int64).Value(row))
		}
	case *arrow.Uint8Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendUint(dst, uint64(arr.(*array.Uint8).Value(row)))
		}
	case *arrow.Uint16Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendUint(dst, uint64(arr.(*array.Uint16).Value(row)))
		}
	case *arrow.Uint32Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendUint(dst, uint64(arr.(*array.Uint32).Value(row)))
		}
	case *arrow.Uint64Type:
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			return appendUint(dst, arr.(*array.Uint64).Value(row))
		}
	case *arrow.Decimal128Type:
		if int(dt.Scale) > colScale || dt.Scale < 0 {
			return nil
		}
		scale := int(dt.Scale)
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			v := arr.(*array.Decimal128).Value(row)
			negative := v.Sign() < 0
			if negative {
				if v = v.Negate(); v.Sign() < 0 {
					return dst, false
				}
			}
			var digits []byte
			if v.HighBits() == 0 {
				var buf [24]byte
				digits = strconv.AppendUint(buf[:0], v.LowBits(), 10)
			} else {
				digits = []byte(v.BigInt().String())
			}
			return appendDigits(dst, negative, digits, scale)
		}
	case *arrow.Decimal256Type:
		if int(dt.Scale) > colScale || dt.Scale < 0 {
			return nil
		}
		scale := int(dt.Scale)
		return func(dst []byte, arr arrow.Array, row int) ([]byte, bool) {
			n := arr.(*array.Decimal256).Value(row).BigInt()
			negative := n.Sign() < 0
			digits := []byte(new(big.Int).Abs(n).String())
			return appendDigits(dst, negative, digits, scale)
		}
	}
	return nil
}

// encodeDirectPathBatch renders a record as direct-path stream rows, framed as
// go-ora's BulkCopy.AddRow does: 0x3C, the row length as a big-endian uint16,
// the column count, then each value as 0xFF for NULL or its length (one byte,
// or 0xFE and a big-endian uint16 above 0xFA) followed by its bytes. It returns
// false and the offending column when a value cannot be stored exactly, so the
// batch takes the INSERT path.
func encodeDirectPathBatch(plan *directPathPlan, record arrow.RecordBatch) ([]byte, string, bool) {
	numRows := int(record.NumRows())
	numCols := len(plan.encoders)
	cols := make([]arrow.Array, numCols)
	for i := range cols {
		col := record.Column(i)
		if ext, ok := col.(array.ExtensionArray); ok {
			col = ext.Storage()
		}
		cols[i] = col
	}

	out := make([]byte, 0, numRows*(4+numCols*10))
	var value []byte
	for row := 0; row < numRows; row++ {
		rowStart := len(out)
		out = append(out, 0x3C, 0, 0, byte(numCols))
		for c, arr := range cols {
			if !arr.IsNull(row) {
				var ok bool
				value, ok = plan.encoders[c](value[:0], arr, row)
				if !ok {
					return nil, plan.names[c], false
				}
			}
			// Oracle stores empty strings and RAWs as NULL.
			if arr.IsNull(row) || len(value) == 0 {
				if !plan.columns[c].nullable {
					return nil, plan.names[c], false
				}
				out = append(out, 0xFF)
				continue
			}
			if len(value) > 0xFA {
				out = append(out, 0xFE)
				out = binary.BigEndian.AppendUint16(out, uint16(len(value)))
			} else {
				out = append(out, byte(len(value)))
			}
			out = append(out, value...)
		}
		rowLen := len(out) - rowStart
		if rowLen > 0xFFFF {
			return nil, "", false
		}
		binary.BigEndian.PutUint16(out[rowStart+1:], uint16(rowLen))
	}
	return out, "", true
}

// bulkCopyStream exposes BulkCopy's pending stream buffer so pre-encoded rows
// can be appended without AddRow's per-value reflection. go-ora's AddRow writes
// the same framing into this field; directPathSupported reports whether the
// pinned go-ora version still has it.
func bulkCopyStream(bulk *goora.BulkCopy) *bytes.Buffer {
	return (*bytes.Buffer)(unsafe.Add(unsafe.Pointer(bulk), bulkCopyStreamOffset))
}

var bulkCopyStreamOffset, directPathSupported = func() (uintptr, bool) {
	field, ok := reflect.TypeFor[goora.BulkCopy]().FieldByName("data")
	columns, hasColumns := reflect.TypeFor[goora.BulkCopy]().FieldByName("columns")
	return field.Offset, ok && field.Type == reflect.TypeFor[bytes.Buffer]() && hasColumns && columns.Type.Kind() == reflect.Slice
}()

// bulkCopyColumnCount is the column count the server returned when the load
// was prepared; every streamed row must carry exactly that many values.
func bulkCopyColumnCount(bulk *goora.BulkCopy) int {
	return reflect.ValueOf(bulk).Elem().FieldByName("columns").Len()
}

func (d *OracleDestination) writeDirectPath(ctx context.Context, records <-chan source.RecordBatchResult, table string, workers int, schemaName, tableName string, columns []directPathColumn) (int64, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		planMu sync.Mutex
		plan   *directPathPlan
	)
	planFor := func(sc *arrow.Schema) *directPathPlan {
		planMu.Lock()
		defer planMu.Unlock()
		if plan == nil || !plan.arrow.Equal(sc) {
			plan = planDirectPath(columns, sc)
			if plan == nil {
				config.Debug("[ORACLE] Direct path unavailable for %s schema %s; using INSERT", table, sc)
				plan = &directPathPlan{arrow: sc}
			}
		}
		if plan.encoders == nil {
			return nil
		}
		return plan
	}

	encoded := make(chan directPathBatch, workers)
	errs := make(chan error, workers+1)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				var result source.RecordBatchResult
				select {
				case <-ctx.Done():
					return
				case r, ok := <-records:
					if !ok {
						return
					}
					result = r
				}
				if result.Err != nil {
					if result.Batch != nil {
						result.Batch.Release()
					}
					errs <- result.Err
					cancel()
					return
				}
				if result.Batch == nil {
					continue
				}
				batch := directPathBatch{record: result.Batch}
				if p := planFor(result.Batch.Schema()); p != nil {
					if stream, column, ok := encodeDirectPathBatch(p, result.Batch); ok {
						batch.columns, batch.stream = p.names, stream
					} else {
						config.Debug("[ORACLE] Batch of %d rows needs INSERT: a %s value has no exact direct-path encoding", result.Batch.NumRows(), column)
					}
				}
				select {
				case encoded <- batch:
				case <-ctx.Done():
					batch.record.Release()
					return
				}
			}
		}()
	}
	go func() {
		wg.Wait()
		close(encoded)
	}()

	total, loadErr := d.loadDirectPath(ctx, encoded, table, workers, schemaName, tableName)
	if loadErr != nil {
		cancel()
	}
	for batch := range encoded {
		batch.record.Release()
	}
	close(errs)
	for err := range errs {
		if err != nil {
			return total, err
		}
	}
	if loadErr != nil {
		return total, loadErr
	}
	return total, ctx.Err()
}

// checkDirectPathIndexes fails the load when its primary key index is not VALID:
// direct-path loads do not reject duplicate keys, they mark the index UNUSABLE.
func checkDirectPathIndexes(ctx context.Context, conn *sql.Conn, schemaName, tableName string) error {
	var unusable int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM ALL_INDEXES WHERE TABLE_OWNER = :1 AND TABLE_NAME = :2 AND STATUS <> 'VALID'",
		schemaName, tableName).Scan(&unusable); err != nil {
		return fmt.Errorf("failed to check indexes after direct-path load: %w", err)
	}
	if unusable > 0 {
		return fmt.Errorf("direct-path load into %s.%s left its primary key index unusable: the data has duplicate primary key values", schemaName, tableName)
	}
	return nil
}

func (d *OracleDestination) loadDirectPath(ctx context.Context, batches <-chan directPathBatch, table string, workers int, schemaName, tableName string) (int64, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get connection for direct-path load: %w", err)
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithCancel(ctx)
	// Batches without a direct-path encoding are inserted by up to workers
	// goroutines on other pooled connections, never while a direct-path load
	// holds the table.
	var (
		insertWG  sync.WaitGroup
		insertSem = make(chan struct{}, max(workers, 1))
		insertMu  sync.Mutex
		insertErr error
	)
	defer func() {
		cancel()
		insertWG.Wait()
	}()
	waitInserts := func() error {
		insertWG.Wait()
		insertMu.Lock()
		defer insertMu.Unlock()
		return insertErr
	}
	insert := func(record arrow.RecordBatch, batchNum int) error {
		select {
		case insertSem <- struct{}{}:
		case <-ctx.Done():
			record.Release()
			if err := waitInserts(); err != nil {
				return err
			}
			return ctx.Err()
		}
		insertWG.Add(1)
		go func() {
			defer insertWG.Done()
			defer func() { <-insertSem }()
			defer record.Release()
			start := time.Now()
			if _, err := d.writeRecordBatch(ctx, record, table); err != nil {
				insertMu.Lock()
				if insertErr == nil {
					insertErr = fmt.Errorf("failed to write batch %d: %w", batchNum, err)
				}
				insertMu.Unlock()
				cancel()
				return
			}
			config.Debug("[ORACLE] Batch %d: %d rows via INSERT in %v", batchNum, record.NumRows(), time.Since(start))
		}()
		return nil
	}

	var (
		total    int64
		batchNum int
		streamed bool
	)
	err = conn.Raw(func(driverConn any) error {
		oraConn, ok := driverConn.(*goora.Connection)
		if !ok {
			return fmt.Errorf("unexpected Oracle driver connection %T", driverConn)
		}
		var (
			bulk        *goora.BulkCopy
			bulkColumns []string
			disabled    bool
		)
		fail := func(err error) error {
			if bulk != nil {
				_ = bulk.Abort()
			}
			// The session's direct-path state is unknown after a failure; drop the connection.
			return errors.Join(err, driver.ErrBadConn)
		}
		finish := func() error {
			if bulk == nil {
				return nil
			}
			start := time.Now()
			err := bulk.Commit()
			bulk = nil
			streamed = true
			config.Debug("[ORACLE] Direct-path load committed in %v", time.Since(start))
			return err
		}
		// load reports whether the batch's record was handed to an insert worker.
		load := func(batch directPathBatch) (bool, error) {
			if bulk != nil && !slices.Equal(bulkColumns, batch.columns) {
				if err := finish(); err != nil {
					return false, fail(fmt.Errorf("failed to finish direct-path load: %w", err))
				}
			}
			if bulk == nil && !disabled && batch.stream != nil {
				if err := waitInserts(); err != nil {
					return false, fail(err)
				}
				bulk = goora.NewBulkCopy(oraConn, tableName)
				bulk.SchemaName = schemaName
				bulk.ColumnNames = batch.columns
				bulkColumns = batch.columns
				if err := bulk.StartStream(); err != nil {
					// Nothing was streamed yet, so the rest of the load can use INSERT.
					config.Debug("[ORACLE] Direct-path load into %s unavailable, using INSERT: %v", table, err)
					bulk, disabled = nil, true
				} else if n := bulkCopyColumnCount(bulk); n != len(batch.columns) {
					return false, fail(fmt.Errorf("direct-path load into %s prepared %d columns, expected %d", table, n, len(batch.columns)))
				}
			}
			if bulk == nil || batch.stream == nil {
				if err := insert(batch.record, batchNum); err != nil {
					return true, fail(err)
				}
				return true, nil
			}
			bulkCopyStream(bulk).Write(batch.stream)
			if err := bulk.EndStream(); err != nil {
				return false, fail(fmt.Errorf("failed to stream batch %d into %s: %w", batchNum, table, err))
			}
			return false, nil
		}
		for batch := range batches {
			if ctx.Err() != nil {
				batch.record.Release()
				if err := waitInserts(); err != nil {
					return fail(err)
				}
				return fail(ctx.Err())
			}
			batchNum++
			start := time.Now()
			if batch.stream == nil {
				if err := finish(); err != nil {
					batch.record.Release()
					return fail(fmt.Errorf("failed to finish direct-path load: %w", err))
				}
			}
			rows := batch.record.NumRows()
			handedOff, err := load(batch)
			if !handedOff {
				batch.record.Release()
			}
			if err != nil {
				return err
			}
			total += rows
			if !handedOff {
				config.Debug("[ORACLE] Batch %d: %d rows via direct path in %v (total: %d)", batchNum, rows, time.Since(start), total)
			}
		}
		if err := finish(); err != nil {
			return fail(fmt.Errorf("failed to finish direct-path load into %s: %w", table, err))
		}
		if err := waitInserts(); err != nil {
			return fail(err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if streamed {
		if err := checkDirectPathIndexes(ctx, conn, schemaName, tableName); err != nil {
			return 0, err
		}
	}
	return total, nil
}
