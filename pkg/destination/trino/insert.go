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
	maxRowsPerInsert = 100
	// defaultMaxQueryLength is the default of Trino's query.max-length.
	defaultMaxQueryLength = 1_000_000

	preparedInsertName      = "ingestr_insert"
	preparedStatementHeader = "X-Trino-Prepared-Statement"
	insertRowSeparator      = ", "
)

var queryLengthLimitRe = regexp.MustCompile(`maximum length \((\d+)\)`)

// insertLimits bounds a single INSERT ... VALUES statement.
type insertLimits struct {
	rows        int
	queryLength int
}

// full reports that rows already fill a statement, so rendering more of them is pointless.
func (l insertLimits) full(rows []insertRow, rowsLength int) bool {
	return len(rows) >= l.rows || rowsLength > l.queryLength
}

// fit returns how many of the leading rows go into one statement whose text is fixedLength long
// without them. It is at least 1, because a row can't be split.
func (l insertLimits) fit(fixedLength int, rows []insertRow) int {
	length := fixedLength
	for i, row := range rows {
		length += row.length
		if i > 0 && (i == l.rows || length > l.queryLength) {
			return i
		}
		length += len(insertRowSeparator)
	}
	return len(rows)
}

func (d *TrinoDestination) insertLimits() insertLimits {
	limits := insertLimits{rows: maxRowsPerInsert, queryLength: defaultMaxQueryLength}
	if learned := d.maxQueryLength.Load(); learned > 0 {
		limits.queryLength = int(learned)
	}
	return limits
}

type insertRow struct {
	sql          string
	length       int
	widestColumn int
	widestLength int
}

func renderInsertRow(record arrow.RecordBatch, rowIdx int, uuidColumns []bool, jsonType jsonTypeMode) insertRow {
	var row insertRow
	values := make([]string, record.NumCols())
	for i := range values {
		values[i] = formatValueForSQL(record.Column(i), rowIdx, jsonType, uuidColumns[i])
		if length := queryTextLength(values[i]); length > row.widestLength {
			row.widestColumn, row.widestLength = i, length
		}
	}
	row.sql = "(" + strings.Join(values, ", ") + ")"
	row.length = queryTextLength(row.sql)
	return row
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

// insertStatement is the text of an INSERT around its VALUES rows.
type insertStatement struct {
	table   string
	columns []string
	prefix  string
	suffix  string
}

// newInsertStatement appends rows only while guardPred holds, if there is one; otherwise the statement
// aborts with the incarnation guard sentinel instead of writing into a replaced table.
func newInsertStatement(table string, columns []string, guardPred string) insertStatement {
	colList := strings.Join(quoteColumns(columns), ", ")
	stmt := insertStatement{table: table, columns: columns}
	if guardPred == "" {
		stmt.prefix = fmt.Sprintf("INSERT INTO %s (%s) VALUES ", table, colList)
		return stmt
	}
	stmt.prefix = fmt.Sprintf("INSERT INTO %s (%s)\nSELECT %s FROM (VALUES ", table, colList, colList)
	stmt.suffix = fmt.Sprintf(") AS __ingestr_rows (%s)\nWHERE CASE WHEN %s THEN TRUE ELSE %s END", colList, guardPred, trinoInlineGuardAbortExpr())
	return stmt
}

func (s insertStatement) sql(rows []insertRow) string {
	var b strings.Builder
	b.WriteString(s.prefix)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(insertRowSeparator)
		}
		b.WriteString(row.sql)
	}
	b.WriteString(s.suffix)
	return b.String()
}

// insertRows inserts as many of the leading rows as fit in one statement and returns how many that
// were. It returns 0 without an error when the server's limit turned out to be lower: nothing was
// written, and calling it again sends a shorter statement. On an error the count is the rows tried.
func (d *TrinoDestination) insertRows(ctx context.Context, stmt insertStatement, rows []insertRow) (int, error) {
	n := d.insertLimits().fit(queryTextLength(stmt.prefix)+queryTextLength(stmt.suffix), rows)
	insertSQL := stmt.sql(rows[:n])
	_, err := d.db.ExecContext(ctx, insertSQL)
	if err == nil {
		return n, nil
	}

	length := queryTextLength(insertSQL)
	limit, tooLong := rejectedQueryLimit(err, length)
	switch {
	case !tooLong:
		config.LogFailedQuery(insertSQL, err)
		return n, err
	case n > 1:
		config.Debug("[TRINO] INSERT of %d characters rejected, splitting at the server's limit of %d", length, limit)
		d.maxQueryLength.Store(int64(limit))
		return 0, nil
	default:
		return n, d.insertOversizedRow(ctx, stmt, rows[0], insertSQL, length, limit)
	}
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
		stmt.table, length, limit, len(encoded), stmt.columns[row.widestColumn], row.widestLength, err,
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
