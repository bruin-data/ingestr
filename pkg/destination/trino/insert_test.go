package trino

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
	"github.com/trinodb/trino-go-client/trino"
)

// limitedTrino accepts INSERTs the way Trino does: up to queryLimit UTF-16 units in the body, or up to
// headerLimit bytes as a compressed prepared statement.
type limitedTrino struct {
	mu          sync.Mutex
	queryLimit  int
	headerLimit int
	hideLimit   bool   // leave the limit out of the error message
	insertError string // error name for every accepted INSERT
	dropAnswer  bool   // break the connection after a prepared INSERT was applied

	inserts  []string // accepted
	prepared int      // of those, sent as a prepared statement
	rejected int
}

func (f *limitedTrino) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	statement := string(body)
	response := map[string]any{"id": "q", "stats": map[string]any{"state": "FINISHED"}}
	fail := func(name, message string) {
		response["error"] = map[string]any{"message": message, "errorName": name, "errorType": "USER_ERROR"}
	}

	if name, ok := strings.CutPrefix(statement, "EXECUTE "); ok {
		header := r.Header.Get("X-Trino-Prepared-Statement")
		if len(header) > f.headerLimit {
			http.Error(w, "Request Header Fields Too Large", http.StatusRequestHeaderFieldsTooLarge)
			return
		}
		encoded, _ := url.QueryUnescape(strings.TrimPrefix(header, name+"="))
		compressed, _ := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(encoded, "$zstd:"))
		decoder, _ := zstd.NewReader(nil)
		defer decoder.Close()
		text, _ := decoder.DecodeAll(compressed, nil)
		statement = string(text)
		f.prepared++
	} else if length := len(utf16.Encode([]rune(statement))); length > f.queryLimit {
		f.rejected++
		message := fmt.Sprintf("Query text length (%d) exceeds the maximum length (%d)", length, f.queryLimit)
		if f.hideLimit {
			message = "too long"
		}
		fail("QUERY_TEXT_TOO_LARGE", message)
		_ = json.NewEncoder(w).Encode(response)
		return
	}
	f.inserts = append(f.inserts, statement)
	if f.dropAnswer && f.prepared > 0 {
		panic(http.ErrAbortHandler)
	}
	if f.insertError != "" {
		fail(f.insertError, "insert failed")
	}
	_ = json.NewEncoder(w).Encode(response)
}

var insertedIDRe = regexp.MustCompile(`\(CAST\((\d+) AS BIGINT\), `)

func (f *limitedTrino) rowsPerInsert() (perInsert []int, ids []string) {
	for _, statement := range f.inserts {
		matches := insertedIDRe.FindAllStringSubmatch(statement, -1)
		perInsert = append(perInsert, len(matches))
		for _, m := range matches {
			ids = append(ids, m[1])
		}
	}
	return perInsert, ids
}

func writeTexts(t *testing.T, server *limitedTrino, texts ...string) error {
	t.Helper()
	httpServer := httptest.NewServer(server)
	defer httpServer.Close() // waits for the handlers, so callers can read what the server recorded
	db, err := sql.Open("trino", strings.Replace(httpServer.URL, "http://", "http://test@", 1))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	d := &TrinoDestination{db: db, catalog: "cat", schema: "sch"}

	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
		{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "v", Type: arrow.BinaryTypes.String},
	}, nil))
	defer builder.Release()
	for i, text := range texts {
		builder.Field(0).(*array.Int64Builder).Append(int64(i))
		builder.Field(1).(*array.StringBuilder).Append(text)
	}
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: builder.NewRecordBatch()}
	close(records)
	return d.Write(t.Context(), records, destination.WriteOptions{Table: "tbl"})
}

func repeated(n int, text string) []string {
	texts := make([]string, n)
	for i := range texts {
		texts[i] = text
	}
	return texts
}

func TestWriteSplitsInserts(t *testing.T) {
	t.Parallel()

	const oneEmptyRow = len(`INSERT INTO "cat"."sch"."tbl" ("id", "v") VALUES (CAST(0 AS BIGINT), '')`)
	const nextEmptyRow = len(`, (CAST(1 AS BIGINT), '')`)
	at := func(limit int) string { return strings.Repeat("x", limit-oneEmptyRow) }
	big := strings.Repeat("x", defaultMaxQueryLength-1000)
	over := strings.Repeat("x", defaultMaxQueryLength+1000)
	with := func(texts []string, at int, text string) []string {
		texts[at] = text
		return texts
	}

	for _, tt := range []struct {
		name         string
		limit        int
		hideLimit    bool
		texts        []string
		want         []int
		wantPrepared int
		wantRejected int
	}{
		{name: "narrow rows fill by row count", texts: repeated(250, "x"), want: []int{100, 100, 50}},
		{name: "long rows", texts: repeated(100, strings.Repeat("x", 11*1024)), want: []int{88, 12}},
		{name: "two rows just under", texts: []string{strings.Repeat("a", 500_000), strings.Repeat("b", 500_000-oneEmptyRow-nextEmptyRow-1)}, want: []int{2}},
		{name: "two rows at the limit", texts: []string{strings.Repeat("a", 500_000), strings.Repeat("b", 500_000-oneEmptyRow-nextEmptyRow)}, want: []int{2}},
		{name: "two rows just over", texts: []string{strings.Repeat("a", 500_000), strings.Repeat("b", 500_000-oneEmptyRow-nextEmptyRow+1)}, want: []int{1, 1}},
		{name: "one row at the limit", texts: []string{at(defaultMaxQueryLength), "x"}, want: []int{1, 1}},
		{name: "one row just over", texts: []string{at(defaultMaxQueryLength) + "x", "x"}, want: []int{1, 1}, wantPrepared: 1, wantRejected: 1},
		{name: "huge row first", texts: with(repeated(120, "x"), 0, big), want: []int{35, 85}},
		{name: "huge row in the middle", texts: with(repeated(120, "x"), 60, big), want: []int{60, 35, 25}},
		{name: "huge row last", texts: with(repeated(120, "x"), 119, big), want: []int{100, 20}},
		{name: "row over the limit in the middle", texts: with(repeated(120, "x"), 60, over), want: []int{60, 1, 59}, wantPrepared: 1, wantRejected: 1},
		{name: "quotes double when escaped", texts: repeated(4, strings.Repeat("'", 200_000)), want: []int{2, 2}},
		{name: "backslashes do not", texts: repeated(4, strings.Repeat(`\`, 200_000)), want: []int{4}},
		{name: "three-byte characters count once", texts: repeated(4, strings.Repeat("漢", 200_000)), want: []int{4}},
		{name: "emoji count twice", texts: repeated(4, strings.Repeat("😀", 200_000)), want: []int{2, 2}},
		{name: "lower server limit", limit: 1000, texts: repeated(120, strings.Repeat("x", 100)), want: []int{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 1}, wantRejected: 1},
		{name: "lower server limit not reported", limit: 1000, hideLimit: true, texts: repeated(10, strings.Repeat("x", 100)), want: []int{4, 4, 2}, wantRejected: 1},
		{name: "higher server limit", limit: 3_000_000, texts: []string{over, "x"}, want: []int{1, 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := &limitedTrino{queryLimit: defaultMaxQueryLength, headerLimit: 100_000, hideLimit: tt.hideLimit}
			if tt.limit > 0 {
				server.queryLimit = tt.limit
			}
			require.NoError(t, writeTexts(t, server, tt.texts...))

			perInsert, ids := server.rowsPerInsert()
			require.Equal(t, tt.want, perInsert)
			require.Equal(t, tt.wantPrepared, server.prepared)
			require.Equal(t, tt.wantRejected, server.rejected)
			for i, id := range ids {
				require.Equal(t, fmt.Sprint(i), id)
			}
			require.Len(t, ids, len(tt.texts))
			sent := strings.Join(server.inserts, "")
			for _, text := range tt.texts {
				require.Contains(t, sent, escapeString(text))
			}
		})
	}
}

func TestWriteRowTooLargeForServer(t *testing.T) {
	t.Parallel()

	server := &limitedTrino{queryLimit: 1000, headerLimit: 10}
	err := writeTexts(t, server, "a", strings.Repeat("x", 2000), "b")
	require.ErrorContains(t, err, `table "cat"."sch"."tbl"`)
	require.ErrorContains(t, err, "INSERT has 2072 characters")
	require.ErrorContains(t, err, "limit is 1000 (query.max-length)")
	require.ErrorContains(t, err, `column "v" with 2002 characters`)
	require.ErrorContains(t, err, "431")
	_, ids := server.rowsPerInsert()
	require.Equal(t, []string{"0"}, ids)
}

func TestWriteDoesNotResendOtherFailures(t *testing.T) {
	t.Parallel()

	for name, text := range map[string]string{"plain": "x", "prepared": strings.Repeat("x", 2000)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := &limitedTrino{queryLimit: 1000, headerLimit: 100_000, insertError: "GENERIC_INTERNAL_ERROR"}
			err := writeTexts(t, server, text)
			require.ErrorContains(t, err, "insert failed")
			require.NotContains(t, err.Error(), "query.max-length")
			require.Len(t, server.inserts, 1)
		})
	}
}

func TestWriteOversizedRowWithUnknownOutcome(t *testing.T) {
	t.Parallel()

	server := &limitedTrino{queryLimit: 1000, headerLimit: 100_000, dropAnswer: true}
	err := writeTexts(t, server, strings.Repeat("x", 2000))
	require.ErrorIs(t, err, io.EOF)
	require.NotContains(t, err.Error(), "too large")
	require.NotContains(t, err.Error(), "query.max-length")
	require.Len(t, server.inserts, 1)
}

func TestIsHeaderTooLarge(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "success"},
		{name: "431", err: &trino.ErrQueryFailed{StatusCode: http.StatusRequestHeaderFieldsTooLarge}, want: true},
		{name: "HTTP/2 client limit", err: &trino.ErrQueryFailed{Reason: errors.New("http2: request header list larger than peer's advertised limit")}, want: true},
		{name: "server error", err: &trino.ErrQueryFailed{StatusCode: http.StatusInternalServerError}},
		{name: "broken connection", err: &trino.ErrQueryFailed{Reason: io.ErrUnexpectedEOF}},
		{name: "canceled", err: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, isHeaderTooLarge(tt.err))
		})
	}
}

func TestQueryTextLength(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"", "abc", "é漢", "😀x👩‍👩", "a\xffb", "\xf0\x9f"} {
		require.Equal(t, len(utf16.Encode([]rune(text))), queryTextLength(text), "%q", text)
	}
}

func TestGuardedInsertStatement(t *testing.T) {
	t.Parallel()

	stmt := newInsertStatement(`"c"."s"."t"`, []string{"id", `a"b`}, "guard_holds")
	require.Equal(t,
		`INSERT INTO "c"."s"."t" ("id", "a""b")`+"\n"+
			`SELECT "id", "a""b" FROM (VALUES (1, 2), (3, 4)) AS __ingestr_rows ("id", "a""b")`+"\n"+
			`WHERE CASE WHEN guard_holds THEN TRUE ELSE `+trinoInlineGuardAbortExpr()+` END`,
		stmt.sql([]insertRow{{sql: "(1, 2)"}, {sql: "(3, 4)"}}))
}
