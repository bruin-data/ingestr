package trino

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/klauspost/compress/zstd"
	"github.com/trinodb/trino-go-client/trino"
)

const (
	// defaultMaxQueryLength is the default of Trino's query.max-length.
	defaultMaxQueryLength = 1_000_000

	preparedInsertName      = "ingestr_insert"
	preparedStatementHeader = "X-Trino-Prepared-Statement"
	insertRowSeparator      = ","
)

var queryLengthLimitRe = regexp.MustCompile(`maximum length \((\d+)\)`)

// queryLengthLimit is the longest statement the server is known, or by default assumed, to accept.
func (d *TrinoDestination) queryLengthLimit() int {
	if learned := d.maxQueryLength.Load(); learned > 0 {
		return int(learned)
	}
	return defaultMaxQueryLength
}

func (d *TrinoDestination) lowerQueryLengthLimit(limit int64) {
	for {
		learned := d.maxQueryLength.Load()
		if learned > 0 && learned <= limit || d.maxQueryLength.CompareAndSwap(learned, limit) {
			return
		}
	}
}

// fitRows returns how many of the leading rows go into one statement of up to limit characters, of
// which fixedLength are not rows. It is at least 1, because a row can't be split.
func fitRows(limit, fixedLength int, rows []insertRow) int {
	length := fixedLength
	for i, row := range rows {
		length += row.length
		if i > 0 && length > limit {
			return i
		}
		length += len(insertRowSeparator)
	}
	return len(rows)
}

// insertRow is a row as a JSON array.
type insertRow struct {
	json         string
	length       int
	widestColumn int
	widestValue  string // part of json
}

// renderInsertRow uses buf as scratch space and returns it for the next row.
func renderInsertRow(record arrow.RecordBatch, rowIdx int, buf []byte) (insertRow, []byte) {
	var row insertRow
	widestStart, widestEnd := 0, 0
	buf = append(buf[:0], '[')
	for i, column := range record.Columns() {
		if i > 0 {
			buf = append(buf, ',')
		}
		start := len(buf)
		buf = appendJSONValue(buf, column, rowIdx)
		if len(buf)-start > widestEnd-widestStart {
			row.widestColumn, widestStart, widestEnd = i, start, len(buf)
		}
	}
	buf = append(buf, ']')
	row.json = string(buf)
	row.length = queryTextLength(row.json)
	row.widestValue = row.json[widestStart:widestEnd]
	return row, buf
}

// queryTextLength measures text the way Trino checks query.max-length: in UTF-16 code units.
func queryTextLength(text string) int {
	length := 0
	for _, r := range text {
		length++
		if r > 0xFFFF {
			length++
		}
	}
	return length
}

// insertStatement is the text of an INSERT around its rows. The rows are one JSON string that Trino
// unpacks, not a VALUES list: Trino keeps every statement it ran for at least query.min-expire-age, and
// the syntax tree of a VALUES list takes several times more of its memory than a string does.
type insertStatement struct {
	table       string
	columns     []string
	prefix      string
	suffix      string
	fixedLength int // of prefix and suffix
}

func newInsertStatement(table string, arrowSchema *arrow.Schema, uuidColumns map[string]bool, dialect *Dialect) insertStatement {
	stmt := insertStatement{table: table}
	var refs, values, wireTypes []string
	for i, field := range arrowSchema.Fields() {
		wireType, decode := insertColumnType(field.Type, dialect.jsonType, uuidColumns[strings.ToLower(field.Name)])
		ref := fmt.Sprintf("c%d", i)
		stmt.columns = append(stmt.columns, field.Name)
		refs = append(refs, ref)
		values = append(values, fmt.Sprintf(dialect.hive.name(decode), ref))
		wireTypes = append(wireTypes, ref+" "+wireType)
	}
	stmt.prefix = fmt.Sprintf("INSERT INTO %s (%s)\nSELECT %s\nFROM UNNEST(CAST(json_parse('[", table, strings.Join(quoteColumns(stmt.columns), ", "), strings.Join(values, ", "))
	stmt.suffix = fmt.Sprintf("]') AS ARRAY(ROW(%s)))) AS __ingestr_rows (%s)", strings.Join(wireTypes, ", "), strings.Join(refs, ", "))
	stmt.fixedLength = queryTextLength(stmt.prefix) + queryTextLength(stmt.suffix)
	return stmt
}

// guarded returns the statement with a guard: it appends rows only while guardPred holds, and otherwise
// aborts with the incarnation guard sentinel instead of writing into a replaced table.
func (s insertStatement) guarded(guardPred string) insertStatement {
	s.suffix += fmt.Sprintf("\nWHERE CASE WHEN %s THEN TRUE ELSE %s END", guardPred, trinoInlineGuardAbortExpr())
	s.fixedLength = queryTextLength(s.prefix) + queryTextLength(s.suffix)
	return s
}

func (s insertStatement) sql(rows []insertRow) string {
	var b strings.Builder
	size := len(s.prefix) + len(s.suffix)
	for _, row := range rows {
		size += len(row.json) + len(insertRowSeparator)
	}
	b.Grow(size)
	b.WriteString(s.prefix)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(insertRowSeparator)
		}
		b.WriteString(row.json)
	}
	b.WriteString(s.suffix)
	return b.String()
}

// insertRows inserts as many of the leading rows as fit in one statement and returns how many that
// were. It returns 0 without an error when the server's limit turned out to be lower: nothing was
// written, and calling it again sends a shorter statement. On an error the count is the rows tried.
func (d *TrinoDestination) insertRows(ctx context.Context, stmt insertStatement, rows []insertRow) (int, error) {
	n := fitRows(d.queryLengthLimit(), stmt.fixedLength, rows)
	insertSQL := stmt.sql(rows[:n])
	_, err := d.db.ExecContext(ctx, insertSQL)
	if err == nil {
		return n, nil
	}

	length := queryTextLength(insertSQL)
	limit, tooLong := rejectedQueryLimit(err, length)
	switch {
	case n > 1 && isTooManyPartitions(err):
		return n, err // the writer sends fewer rows
	case !tooLong:
		if ctx.Err() == nil { // otherwise another INSERT failed first, and its query is the one to show
			config.LogFailedQuery(abbreviateInsert(insertSQL), err)
		}
		return n, err
	case n > 1:
		config.Debug("[TRINO] INSERT of %d characters rejected, splitting at the server's limit of %d", length, limit)
		d.lowerQueryLengthLimit(int64(limit))
		return 0, nil
	default:
		return n, d.insertOversizedRow(ctx, stmt, rows[0], insertSQL, length, limit)
	}
}

// isTooManyPartitions reports whether an INSERT failed because its rows belong to more partitions than
// the connector writes at once. Writers check this before anything is committed, so no row was added.
func isTooManyPartitions(err error) bool {
	var trinoErr *trino.ErrTrino
	return errors.As(err, &trinoErr) && strings.HasSuffix(trinoErr.ErrorName, "_TOO_MANY_OPEN_PARTITIONS")
}

func abbreviateInsert(insertSQL string) string {
	const maxLength = 4000
	if len(insertSQL) <= maxLength {
		return insertSQL
	}
	return strings.ToValidUTF8(insertSQL[:maxLength], "") + fmt.Sprintf("... (%d bytes in total)", len(insertSQL))
}

// rejectedQueryLimit reports whether Trino refused a statement of the given length for being too long,
// and the limit to stay under. Trino checks this before it creates the query, so nothing has run.
func rejectedQueryLimit(err error, length int) (limit int, tooLong bool) {
	var trinoErr *trino.ErrTrino
	if !errors.As(err, &trinoErr) || trinoErr.ErrorName != "QUERY_TEXT_TOO_LARGE" {
		return 0, false
	}
	if m := queryLengthLimitRe.FindStringSubmatch(trinoErr.Message); m != nil {
		if limit, err := strconv.Atoi(m[1]); err == nil && limit > 0 && limit < length {
			return limit, true
		}
	}
	return length / 2, true
}

// insertOversizedRow sends an INSERT that is over query.max-length as a prepared statement. That text
// travels compressed in a request header, which has its own limit (2 MB by default).
func (d *TrinoDestination) insertOversizedRow(ctx context.Context, stmt insertStatement, row insertRow, insertSQL string, length, limit int) error {
	encoded, err := encodePreparedStatement(insertSQL)
	if err != nil {
		return err
	}
	_, err = d.db.ExecContext(ctx, "EXECUTE "+preparedInsertName, sql.Named(preparedStatementHeader, preparedInsertName+"="+encoded))
	if !isHeaderTooLarge(err) {
		return err
	}
	return fmt.Errorf(
		"a row is too large for Trino table %s: its INSERT has %d characters and the server's limit is %d (query.max-length), and sending it as a compressed prepared statement of %d bytes failed too (http-server.max-request-header-size); its largest value is in column %q with %d characters; raise query.max-length on the Trino server to load it: %w",
		stmt.table, length, limit, len(encoded), stmt.columns[row.widestColumn], queryTextLength(row.widestValue), err,
	)
}

// isHeaderTooLarge reports whether a request was refused for its header size, so it never became a query.
// After any other failed request, such as a broken connection, Trino may still have run the statement.
func isHeaderTooLarge(err error) bool {
	var failed *trino.ErrQueryFailed
	if !errors.As(err, &failed) {
		return false
	}
	return failed.StatusCode == http.StatusRequestHeaderFieldsTooLarge ||
		// The HTTP/2 client checks the server's limit before it sends anything.
		strings.Contains(err.Error(), "request header list larger than peer's advertised limit")
}

// encodePreparedStatement encodes a statement in the compressed form Trino decodes from this header.
func encodePreparedStatement(statement string) (string, error) {
	// Without entropy-coding all literals the encoder stores text like base64 uncompressed.
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithAllLitEntropyCompression(true))
	if err != nil {
		return "", fmt.Errorf("failed to compress Trino prepared statement: %w", err)
	}
	defer func() { _ = encoder.Close() }()
	compressed := encoder.EncodeAll([]byte(statement), nil)
	return url.QueryEscape("$zstd:" + base64.RawURLEncoding.EncodeToString(compressed)), nil
}
