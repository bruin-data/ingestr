package trino

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
	"github.com/trinodb/trino-go-client/trino"
)

// fakeConnector describes what a Trino connector without CREATE OR REPLACE TABLE rejects.
type fakeConnector struct {
	noRename            bool
	noCrossSchemaRename bool
	deleteError         string // error name for a DELETE in a transaction
	insertError         string // error name for an INSERT after it
}

var fakeConnectors = map[string]fakeConnector{
	"postgresql":       {noCrossSchemaRename: true, deleteError: "AUTOCOMMIT_WRITE_CONFLICT"},
	"memory":           {deleteError: "NOT_SUPPORTED"},
	"hive":             {insertError: "NOT_SUPPORTED"},
	"hive partitioned": {},
	"no rename":        {noRename: true, insertError: "NOT_SUPPORTED"},
}

type fakeTable struct{ columns, rows string }

// fakeTrino runs the swap's statements against tables held in memory and can fail any of them.
type fakeTrino struct {
	mu        sync.Mutex
	connector fakeConnector
	tables    map[string]fakeTable
	committed map[string]fakeTable // the tables to return to on ROLLBACK
	pinned    string               // rows of a table that can't be dropped, like one used by a view

	statements []string
	failAt     int  // 1-based statement to fail, 0 for none
	lost       bool // apply the failing statement, then lose the response
	down       bool // fail every later statement too
}

const (
	fakeTarget  = `"cat"."public"."people"`
	fakeStaging = `"cat"."_bruin_staging"."people_stg"`
	fakeNew     = `"cat"."public"."people__ingestr_new"`
	fakeBackup  = `"cat"."public"."people__ingestr_backup"`
)

var (
	fakeTablesRe  = regexp.MustCompile(`^SELECT table_name FROM ("\w+")\.information_schema\.tables WHERE table_schema = '(\w+)' AND table_name IN \((.*)\)$`)
	fakeColumnsRe = regexp.MustCompile(`^SELECT column_name, .* FROM ("\w+")\.information_schema\.columns WHERE lower\(table_schema\) = lower\('(\w+)'\) AND lower\(table_name\) = lower\('(\w+)'\)`)
	fakeDropRe    = regexp.MustCompile(`^DROP TABLE IF EXISTS (\S+)$`)
	fakeRenameRe  = regexp.MustCompile(`^ALTER TABLE (\S+) RENAME TO (\S+)$`)
	fakeCopyRe    = regexp.MustCompile(`^CREATE TABLE (\S+) AS SELECT \* FROM (\S+)$`)
	fakeInsertRe  = regexp.MustCompile(`^INSERT INTO (\S+) \(.*\) SELECT .* FROM (\S+)$`)
)

func (f *fakeTrino) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The client only reads rows from a follow-up page.
	if r.Method == http.MethodGet {
		page, _ := url.QueryUnescape(r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, page)
		return
	}
	body, _ := io.ReadAll(r.Body)
	statement := strings.Join(strings.Fields(string(body)), " ")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statements = append(f.statements, statement)

	n := len(f.statements)
	fails := f.failAt > 0 && (n == f.failAt || f.down && n > f.failAt)
	var rows []string
	errorName := "GENERIC_INTERNAL_ERROR"
	if !fails || f.lost && n == f.failAt {
		rows, errorName = f.run(w, statement)
	}
	if fails && f.lost {
		http.Error(w, "response lost", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	response := map[string]any{"id": "q", "stats": map[string]any{"state": "FINISHED"}}
	switch {
	case errorName != "":
		message := "rejected: " + statement
		if strings.HasPrefix(statement, "CREATE OR REPLACE ") {
			message = "This connector does not support replacing tables"
		}
		response["error"] = map[string]any{"message": message, "errorName": errorName, "errorType": "USER_ERROR"}
	case strings.HasPrefix(statement, "SELECT "):
		var columns []map[string]any
		for _, name := range []string{"a", "b", "c"}[:1+2*strings.Count(statement, "is_nullable")] {
			columns = append(columns, map[string]any{"name": name, "type": "varchar", "typeSignature": map[string]any{"rawType": "varchar", "arguments": []any{map[string]any{"kind": "LONG", "value": 2147483647}}}})
		}
		data := [][]string{}
		for _, row := range rows {
			data = append(data, strings.Split(row, "|"))
		}
		response["columns"], response["data"] = columns, data
		page, _ := json.Marshal(response)
		response = map[string]any{"id": "q", "nextUri": "http://" + r.Host + "/page?" + url.QueryEscape(string(page)), "stats": map[string]any{"state": "RUNNING"}}
	}
	_ = json.NewEncoder(w).Encode(response)
}

func (f *fakeTrino) run(w http.ResponseWriter, statement string) (rows []string, errorName string) {
	if m := fakeTablesRe.FindStringSubmatch(statement); m != nil {
		for name := range strings.SplitSeq(m[3], ", ") {
			name = strings.Trim(name, "'")
			if _, ok := f.tables[qualifyTrinoTable(strings.Trim(m[1], `"`), m[2], name)]; ok {
				rows = append(rows, name)
			}
		}
		return rows, ""
	}
	if m := fakeColumnsRe.FindStringSubmatch(statement); m != nil {
		if table, ok := f.tables[qualifyTrinoTable(strings.Trim(m[1], `"`), m[2], m[3])]; ok {
			for column := range strings.SplitSeq(table.columns, ",") {
				rows = append(rows, column+"|bigint|YES")
			}
		}
		return rows, ""
	}
	if m := fakeDropRe.FindStringSubmatch(statement); m != nil {
		if table, ok := f.tables[m[1]]; ok && f.pinned != "" && table.rows == f.pinned {
			return nil, "JDBC_ERROR"
		}
		delete(f.tables, m[1])
		return nil, ""
	}
	if m := fakeRenameRe.FindStringSubmatch(statement); m != nil {
		from, exists := f.tables[m[1]]
		_, taken := f.tables[m[2]]
		switch {
		case !exists:
			return nil, "TABLE_NOT_FOUND"
		case taken:
			return nil, "TABLE_ALREADY_EXISTS"
		case f.connector.noRename, f.connector.noCrossSchemaRename && strings.Split(m[1], ".")[1] != strings.Split(m[2], ".")[1]:
			return nil, "NOT_SUPPORTED"
		}
		delete(f.tables, m[1])
		f.tables[m[2]] = from
		return nil, ""
	}
	if m := fakeCopyRe.FindStringSubmatch(statement); m != nil {
		from, exists := f.tables[m[2]]
		if !exists {
			return nil, "TABLE_NOT_FOUND"
		}
		if _, taken := f.tables[m[1]]; taken {
			return nil, "TABLE_ALREADY_EXISTS"
		}
		f.tables[m[1]] = from
		return nil, ""
	}
	if m := fakeInsertRe.FindStringSubmatch(statement); m != nil {
		if f.connector.insertError != "" {
			return nil, f.connector.insertError
		}
		target := f.tables[m[1]]
		target.rows += f.tables[m[2]].rows
		f.tables[m[1]] = target
		return nil, ""
	}
	switch {
	case strings.HasPrefix(statement, "CREATE SCHEMA IF NOT EXISTS "):
	case strings.HasPrefix(statement, "CREATE OR REPLACE TABLE "):
		return nil, "NOT_SUPPORTED"
	case strings.HasPrefix(statement, "START TRANSACTION"):
		f.committed = maps.Clone(f.tables)
		w.Header().Set(startedTransactionIDHeader, "tx-1")
	case statement == "COMMIT":
		w.Header().Set(clearTransactionIDHeader, "true")
	case statement == "ROLLBACK":
		f.tables = f.committed
		w.Header().Set(clearTransactionIDHeader, "true")
	case strings.HasPrefix(statement, "DELETE FROM "):
		if f.connector.deleteError != "" {
			return nil, f.connector.deleteError
		}
		table := f.tables[strings.TrimPrefix(statement, "DELETE FROM ")]
		table.rows = ""
		f.tables[strings.TrimPrefix(statement, "DELETE FROM ")] = table
	default:
		return nil, "SYNTAX_ERROR"
	}
	return nil, ""
}

func connectFakeTrino(t *testing.T, f *fakeTrino) *TrinoDestination {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(t.Context(), fmt.Sprintf("trino://user@%s/cat/public", strings.TrimPrefix(server.URL, "http://"))))
	t.Cleanup(func() { _ = dest.Close(t.Context()) })
	dest.atomicRecoveryEnabled = false
	return dest
}

// replaceWithFake does what the replace strategy does around the swap: it stages the rows, swaps, and
// drops the staging table if the swap failed.
func replaceWithFake(t *testing.T, f *fakeTrino, dest *TrinoDestination, columns string) error {
	t.Helper()
	f.mu.Lock()
	f.tables[fakeStaging] = fakeTable{columns: columns, rows: "new"}
	f.statements = nil
	f.mu.Unlock()

	replacement := &schema.TableSchema{}
	for column := range strings.SplitSeq(columns, ",") {
		replacement.Columns = append(replacement.Columns, schema.Column{Name: column, DataType: schema.TypeInt64})
	}
	err := dest.SwapTable(t.Context(), destination.SwapOptions{StagingTable: "_bruin_staging.people_stg", TargetTable: "public.people", Schema: replacement})
	if err != nil {
		_ = dest.DropTable(t.Context(), "_bruin_staging.people_stg")
	}
	return err
}

func TestReplaceWithoutCreateOrReplaceKeepsACompleteTable(t *testing.T) {
	t.Parallel()

	for connectorName, connector := range fakeConnectors {
		for _, tc := range []struct {
			name, columns string
			tables        map[string]fakeTable
		}{
			{"same columns", "id", map[string]fakeTable{fakeTarget: {"id", "old"}}},
			{"changed columns", "id,extra", map[string]fakeTable{fakeTarget: {"id", "old"}}},
			{"missing target", "id", nil},
			{"leftovers of a finished swap", "id", map[string]fakeTable{fakeTarget: {"id", "old"}, fakeNew: {"id", "stale"}, fakeBackup: {"id", "older"}}},
			{"interrupted swap", "id", map[string]fakeTable{fakeNew: {"id", "stale"}, fakeBackup: {"id", "old"}}},
		} {
			t.Run(connectorName+"/"+tc.name, func(t *testing.T) {
				t.Parallel()
				f := &fakeTrino{connector: connector}
				dest := connectFakeTrino(t, f)
				reset := func() {
					f.tables = maps.Clone(tc.tables)
					if f.tables == nil {
						f.tables = map[string]fakeTable{}
					}
					f.failAt, f.lost, f.down = 0, false, false
				}
				requireReplaced := func(err error) {
					t.Helper()
					require.NoError(t, err)
					require.Equal(t, map[string]fakeTable{fakeTarget: {tc.columns, "new"}}, f.tables)
				}

				reset()
				requireReplaced(replaceWithFake(t, f, dest, tc.columns))
				statements := len(f.statements)

				_, startsWithTarget := tc.tables[fakeTarget]
				hadOld := slices.ContainsFunc(slices.Collect(maps.Values(tc.tables)), func(table fakeTable) bool { return table.rows == "old" })
				for failAt := 1; failAt <= statements; failAt++ {
					for _, fault := range []struct{ lost, down bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
						reset()
						f.failAt, f.lost, f.down = failAt, fault.lost, fault.down
						err := replaceWithFake(t, f, dest, tc.columns)
						at := fmt.Sprintf("statement %d (%s) lost=%t down=%t: %v\ntables: %v", failAt, f.statements[failAt-1], fault.lost, fault.down, err, f.tables)

						target, exists := f.tables[fakeTarget]
						switch {
						case err == nil:
							require.Equal(t, "new", target.rows, at)
						case exists && f.committed == nil:
							require.Contains(t, []string{"old", "new"}, target.rows, at)
						case !exists && hadOld:
							require.Equal(t, "old", f.tables[fakeBackup].rows, at)
							if startsWithTarget {
								require.ErrorContains(t, err, fakeBackup, at)
								require.ErrorContains(t, err, fakeNew, at)
							}
						}

						// A later incremental load must find the previous rows, and a plain retry must work.
						f.failAt = 0
						if f.committed != nil {
							f.tables, f.committed = f.committed, nil
						}
						if !exists && hadOld {
							found, err := dest.GetTableSchema(t.Context(), "public.people")
							require.NoError(t, err, at)
							require.NotNil(t, found, at)
							require.Equal(t, "old", f.tables[fakeTarget].rows, at)
						}
						err = replaceWithFake(t, f, dest, tc.columns)
						f.committed = nil
						requireReplaced(err)
					}
				}
			})
		}
	}
}

func TestReplaceRestoresTableThatCannotBeDropped(t *testing.T) {
	t.Parallel()

	f := &fakeTrino{connector: fakeConnectors["postgresql"], pinned: "old", tables: map[string]fakeTable{fakeTarget: {"id", "old"}}}
	dest := connectFakeTrino(t, f)
	for range 2 {
		err := replaceWithFake(t, f, dest, "id")
		require.ErrorContains(t, err, "the previous table could not be dropped")
		require.ErrorContains(t, err, "it was restored and the new rows are kept in "+fakeNew)
		require.Equal(t, map[string]fakeTable{fakeTarget: {"id", "old"}, fakeNew: {"id", "new"}}, f.tables)
	}
	f.pinned = ""
	require.NoError(t, replaceWithFake(t, f, dest, "id"))
	require.Equal(t, map[string]fakeTable{fakeTarget: {"id", "new"}}, f.tables)
}

// An append or merge creates a target that GetTableSchema reports as missing, so a backup it could not
// check for or restore must be an error.
func TestGetTableSchemaNeverHidesABackup(t *testing.T) {
	t.Parallel()

	for _, connector := range []string{"postgresql", "no rename"} {
		for _, lost := range []bool{false, true} {
			for failAt := 1; ; failAt++ {
				f := &fakeTrino{connector: fakeConnectors[connector], failAt: failAt, lost: lost, tables: map[string]fakeTable{fakeBackup: {"id", "old"}}}
				dest := connectFakeTrino(t, f)
				f.statements = nil
				found, err := dest.GetTableSchema(t.Context(), "public.people")
				if err == nil {
					require.NotNil(t, found, "%s, statement %d of %q", connector, failAt, f.statements)
					require.Equal(t, fakeTable{"id", "old"}, f.tables[fakeTarget])
				}
				if failAt > len(f.statements) {
					require.NoError(t, err)
					break
				}
			}
		}
	}
}

func TestSwapTableNamesFitAndDiffer(t *testing.T) {
	t.Parallel()

	require.Equal(t, `"cat"."s"."my ""table""__ingestr_backup"`, trinoTable{"cat", "s", `My "Table"`}.swapBackup().fqn())
	long := strings.Repeat("ü", 40)
	seen := map[string]bool{}
	for _, name := range []string{long, long + "a", long + "b"} {
		for _, table := range []trinoTable{trinoTable{"cat", "s", name}.swapNew(), trinoTable{"cat", "s", name}.swapBackup()} {
			require.LessOrEqual(t, len(table.name), 63)
			require.False(t, seen[table.name], table.name)
			seen[table.name] = true
		}
	}
}

func TestIsTrinoOperationUnsupported(t *testing.T) {
	t.Parallel()

	require.True(t, isTrinoOperationUnsupported(&trino.ErrQueryFailed{Reason: &trino.ErrTrino{ErrorName: "NOT_SUPPORTED", Message: "Table rename is not yet supported by Glue service"}}))
	require.True(t, isTrinoOperationUnsupported(&trino.ErrQueryFailed{Reason: &trino.ErrTrino{ErrorName: "AUTOCOMMIT_WRITE_CONFLICT", Message: "Catalog only supports writes using autocommit: pg"}}))
	require.True(t, isTrinoOperationUnsupported(errors.New("failed to start Trino transaction: server did not return a transaction ID")))
	require.False(t, isTrinoOperationUnsupported(&trino.ErrQueryFailed{Reason: &trino.ErrTrino{ErrorName: "HIVE_METASTORE_ERROR", Message: "does not support this right now"}}))
	require.False(t, isTrinoOperationUnsupported(errors.New("Error reading response: connection reset by peer")))
}
