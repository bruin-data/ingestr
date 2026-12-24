package trino

import (
	"context"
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
	"time"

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
	deleted   bool                 // the open transaction has changed the target
	pinned    string               // rows of a table that can't be dropped, like one used by a view

	statements []string
	failAt     int  // 1-based statement to fail, 0 for none
	failures   int  // how many statements in a row fail from there
	lost       bool // apply the first failing statement, then lose the response

	published []string                     // rows moved or copied to the target
	before    func(user, statement string) // runs before each statement
}

const (
	fakeTarget  = `"cat"."public"."people"`
	fakeStaging = `"cat"."_bruin_staging"."people_stg"`
	fakeOldNew  = `"cat"."public"."people__ingestr_new_00000001aaaa"`
	fakeBackup  = `"cat"."public"."people__ingestr_backup"`
)

var (
	fakeTablesRe  = regexp.MustCompile(`^SELECT table_name FROM ("\w+")\.information_schema\.tables WHERE table_schema = '(\w+)' AND table_name IN \((.*)\)$`)
	fakePrefixRe  = regexp.MustCompile(`^SELECT table_name FROM ("\w+")\.information_schema\.tables WHERE table_schema = '(\w+)' AND starts_with\(table_name, '(\w+)'\)$`)
	fakeProbeRe   = regexp.MustCompile(`^SELECT 1 FROM (\S+) WHERE false$`)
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
	if f.before != nil {
		f.before(r.Header.Get("X-Trino-User"), statement)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statements = append(f.statements, statement)

	n := len(f.statements)
	fails := f.failAt > 0 && n >= f.failAt && n < f.failAt+f.failures
	var rows []string
	errorName := "GENERIC_INTERNAL_ERROR"
	if !fails || f.lost && n == f.failAt {
		rows, errorName = f.run(w, statement)
	} else if statement == "COMMIT" && n == f.failAt {
		// Hive can publish some partitions before a commit fails.
		f.tables[fakeTarget] = fakeTable{f.tables[fakeTarget].columns, "mixed"}
		f.committed = nil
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
		if errorName == "TABLE_NOT_FOUND" {
			message = "Table does not exist: " + statement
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
	if m := fakePrefixRe.FindStringSubmatch(statement); m != nil {
		for table := range f.tables {
			name := strings.Trim(strings.TrimPrefix(table, m[1]+"."+quoteIdentifier(m[2])+"."), `"`)
			if strings.HasPrefix(name, m[3]) {
				rows = append(rows, name)
			}
		}
		return rows, ""
	}
	if m := fakeProbeRe.FindStringSubmatch(statement); m != nil {
		if _, ok := f.tables[m[1]]; !ok {
			return nil, "TABLE_NOT_FOUND"
		}
		return nil, ""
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
		if m[2] == fakeTarget {
			f.published = append(f.published, from.rows)
		}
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
		f.committed, f.deleted = maps.Clone(f.tables), false
		w.Header().Set(startedTransactionIDHeader, "tx-1")
	case statement == "COMMIT":
		f.committed = nil
		w.Header().Set(clearTransactionIDHeader, "true")
	case statement == "ROLLBACK":
		if f.deleted {
			f.tables = f.committed
		}
		f.committed = nil
		w.Header().Set(clearTransactionIDHeader, "true")
	case strings.HasPrefix(statement, "DELETE FROM "):
		if f.connector.deleteError != "" {
			return nil, f.connector.deleteError
		}
		table := f.tables[strings.TrimPrefix(statement, "DELETE FROM ")]
		table.rows = ""
		f.deleted = true
		f.tables[strings.TrimPrefix(statement, "DELETE FROM ")] = table
	default:
		return nil, "SYNTAX_ERROR"
	}
	return nil, ""
}

// newTables returns the working tables that runs left next to the target.
func (f *fakeTrino) newTables() map[string]fakeTable {
	found := map[string]fakeTable{}
	for name, table := range f.tables {
		if strings.HasPrefix(name, `"cat"."public"."people__ingestr_new_`) {
			found[name] = table
		}
	}
	return found
}

func connectFakeTrino(t *testing.T, f *fakeTrino) *TrinoDestination {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(t.Context(), fmt.Sprintf("trino://user@%s/cat/public", strings.TrimPrefix(server.URL, "http://"))))
	t.Cleanup(func() { _ = dest.Close(t.Context()) })
	dest.atomicRecoveryEnabled = false
	dest.hiveCatalogs = map[string]*hiveTypes{"cat": nil}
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
	if err != nil && !errors.Is(err, destination.ErrStagingRetained) {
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
			{"leftovers of a finished swap", "id", map[string]fakeTable{fakeTarget: {"id", "old"}, fakeOldNew: {"id", "stale"}, fakeBackup: {"id", "older"}}},
			{"interrupted swap", "id", map[string]fakeTable{fakeOldNew: {"id", "stale"}, fakeBackup: {"id", "old"}}},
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
					f.failAt, f.lost, f.committed = 0, false, nil
				}
				requireReplaced := func(err error) {
					t.Helper()
					require.NoError(t, err)
					require.Equal(t, fakeTable{tc.columns, "new"}, f.tables[fakeTarget])
					for name := range f.tables {
						// Recent tables of failed runs stay for a day.
						if _, recent := f.newTables()[name]; !recent || name == fakeOldNew {
							require.Contains(t, []string{fakeTarget, fakeStaging}, name)
						}
					}
				}

				reset()
				requireReplaced(replaceWithFake(t, f, dest, tc.columns))
				statements := len(f.statements)

				_, startsWithTarget := tc.tables[fakeTarget]
				hadOld := slices.ContainsFunc(slices.Collect(maps.Values(tc.tables)), func(table fakeTable) bool { return table.rows == "old" })
				for failAt := 1; failAt <= statements; failAt++ {
					for i := range 10 {
						lost, failures := i%2 == 1, []int{1, 2, 3, 4, 1000}[i/2]
						reset()
						f.failAt, f.lost, f.failures = failAt, lost, failures
						err := replaceWithFake(t, f, dest, tc.columns)
						at := fmt.Sprintf("statement %d (%s) lost=%t failures=%d: %v\ntables: %v", failAt, f.statements[failAt-1], lost, failures, err, f.tables)

						target, exists := f.tables[fakeTarget]
						switch {
						case err == nil:
							require.Equal(t, "new", target.rows, at)
						case exists && f.committed == nil && target.rows != "mixed":
							require.Contains(t, []string{"old", "new"}, target.rows, at)
						case exists && f.committed == nil:
							kept := f.newTables()
							kept[fakeStaging] = f.tables[fakeStaging]
							delete(kept, fakeOldNew)
							require.True(t, slices.ContainsFunc(slices.Collect(maps.Keys(kept)), func(name string) bool {
								return kept[name].rows == "new" && strings.Contains(err.Error(), name)
							}), at)
						case !exists && hadOld:
							require.Equal(t, "old", f.tables[fakeBackup].rows, at)
							if startsWithTarget {
								require.ErrorContains(t, err, fakeBackup, at)
								require.ErrorContains(t, err, "people__ingestr_new_", at)
							}
						}

						// A later incremental load must find the previous rows, and a plain retry must work.
						f.failAt = 0
						if f.committed != nil {
							f.tables, f.committed = f.committed, nil
						}
						delete(f.tables, fakeStaging)
						if !exists && hadOld {
							found, err := dest.GetTableSchema(t.Context(), "public.people")
							require.NoError(t, err, at)
							require.NotNil(t, found, at)
							require.Equal(t, "old", f.tables[fakeTarget].rows, at)
						}
						requireReplaced(replaceWithFake(t, f, dest, tc.columns))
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
	f.tables[fakeOldNew] = fakeTable{"id", "stale"}
	for run := 1; run <= 2; run++ {
		err := replaceWithFake(t, f, dest, "id")
		require.ErrorContains(t, err, "the previous table could not be dropped")
		require.ErrorContains(t, err, `it was restored and the new rows are kept in "cat"."public"."people__ingestr_new_`)
		require.Equal(t, fakeTable{"id", "old"}, f.tables[fakeTarget])
		require.Len(t, f.newTables(), run)
		require.NotContains(t, f.tables, fakeOldNew)
	}
	f.pinned = ""
	require.NoError(t, replaceWithFake(t, f, dest, "id"))
	require.Equal(t, fakeTable{"id", "new"}, f.tables[fakeTarget])
	require.NotContains(t, f.tables, fakeBackup)
}

// The first replace of a table must keep its rows when it can't tell whether the target exists.
func TestReplaceKeepsNewRowsWhenTargetIsUnknown(t *testing.T) {
	t.Parallel()

	for name, connector := range fakeConnectors {
		f := &fakeTrino{connector: connector, tables: map[string]fakeTable{}, failures: 1}
		dest := connectFakeTrino(t, f)
		placed := false
		f.before = func(_, statement string) {
			placed = placed || strings.HasPrefix(statement, "ALTER TABLE ") || strings.HasPrefix(statement, "CREATE TABLE ")
			if placed && f.failAt == 0 && fakeTablesRe.MatchString(statement) {
				f.failAt = len(f.statements) + 1
			}
		}
		err := replaceWithFake(t, f, dest, "id")
		kept := slices.Collect(maps.Keys(f.newTables()))
		require.Len(t, kept, 1, name)
		require.Equal(t, "new", f.tables[kept[0]].rows, name)
		require.ErrorContains(t, err, "the new rows are kept in "+kept[0], name)
	}
}

// A cancelled load must not leave its working table behind without saying so.
func TestReplaceCancelledAfterPlacingNewRows(t *testing.T) {
	t.Parallel()

	for _, tables := range []map[string]fakeTable{{}, {fakeTarget: {"id,extra", "old"}}} {
		f := &fakeTrino{connector: fakeConnectors["postgresql"], tables: maps.Clone(tables)}
		f.tables[fakeStaging] = fakeTable{"id", "new"}
		dest := connectFakeTrino(t, f)
		ctx, cancel := context.WithCancel(t.Context())
		placed := false
		f.before = func(_, statement string) {
			if placed && fakeTablesRe.MatchString(statement) {
				cancel()
			}
			placed = placed || strings.HasPrefix(statement, "CREATE TABLE ")
		}
		err := dest.SwapTable(ctx, destination.SwapOptions{
			StagingTable: "_bruin_staging.people_stg", TargetTable: "public.people",
			Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
		})
		if len(tables) == 0 {
			require.NoError(t, err)
			require.Equal(t, map[string]fakeTable{fakeTarget: {"id", "new"}}, f.tables)
			continue
		}
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, tables, f.tables)
	}
}

// Two runs replace the same table at once. Run a pauses before its i-th statement until run b reaches its
// j-th, and b waits there until a is done.
func TestReplaceAtTheSameTime(t *testing.T) {
	t.Parallel()

	for _, connector := range []string{"postgresql", "memory"} {
		for _, tables := range []map[string]fakeTable{{}, {fakeTarget: {"id", "old"}}, {fakeBackup: {"id", "old"}}, {fakeTarget: {"id", "old"}, fakeBackup: {"id", "older"}}} {
			for i := 1; i <= 16; i++ {
				for j := 1; j <= 16; j++ {
					f := &fakeTrino{connector: fakeConnectors[connector], tables: maps.Clone(tables)}
					var mu sync.Mutex
					counts := map[string]int{}
					bArrived, aDone := make(chan struct{}), make(chan struct{})
					arrive := sync.OnceFunc(func() { close(bArrived) })
					run := func(user string) error {
						dest := NewTrinoDestination()
						server := httptest.NewServer(f)
						defer server.Close()
						if err := dest.Connect(t.Context(), fmt.Sprintf("trino://%s@%s/cat/public", user, strings.TrimPrefix(server.URL, "http://"))); err != nil {
							return err
						}
						defer func() { _ = dest.Close(t.Context()) }()
						dest.atomicRecoveryEnabled = false
						dest.hiveCatalogs = map[string]*hiveTypes{"cat": nil}
						return dest.SwapTable(t.Context(), destination.SwapOptions{
							StagingTable: "_bruin_staging.stg_" + user, TargetTable: "public.people",
							Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
						})
					}
					for _, user := range []string{"a", "b"} {
						f.tables[`"cat"."_bruin_staging"."stg_`+user+`"`] = fakeTable{"id", "new " + user}
					}
					f.before = func(user, statement string) {
						if statement == "SELECT 1" {
							return
						}
						mu.Lock()
						counts[user]++
						n := counts[user]
						mu.Unlock()
						if user == "a" && n == i {
							<-bArrived
						}
						if user == "b" && n == j {
							arrive()
							<-aDone
						}
					}
					var errB error
					var wg sync.WaitGroup
					wg.Go(func() { errB = run("b"); arrive() })
					errs := map[string]error{"a": run("a")}
					close(aDone)
					wg.Wait()
					errs["b"] = errB

					at := fmt.Sprintf("%s %v i=%d j=%d: a=%v b=%v\ntables: %v\n%s", connector, tables, i, j, errs["a"], errs["b"], f.tables, strings.Join(f.statements, "\n"))
					target := f.tables[fakeTarget].rows
					require.Contains(t, []string{"new a", "new b", "old"}, target, at)
					for user, err := range errs {
						if err == nil {
							require.Contains(t, f.published, "new "+user, at)
						}
					}
				}
			}
		}
	}
}

// An append or merge creates a target that GetTableSchema reports as missing, so a backup it could not
// check for or restore must be an error.
func TestGetTableSchemaNeverHidesABackup(t *testing.T) {
	t.Parallel()

	for _, connector := range []string{"postgresql", "no rename"} {
		for _, lost := range []bool{false, true} {
			for failAt := 1; ; failAt++ {
				f := &fakeTrino{connector: fakeConnectors[connector], failAt: failAt, failures: 1, lost: lost, tables: map[string]fakeTable{fakeBackup: {"id", "old"}}}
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
		for _, table := range []trinoTable{trinoTable{"cat", "s", name}.swapNew(time.Now()), trinoTable{"cat", "s", name}.swapBackup()} {
			require.LessOrEqual(t, len(table.name), 63)
			require.False(t, seen[table.name], table.name)
			seen[table.name] = true
		}
	}
}

func TestIsOldSwapNew(t *testing.T) {
	t.Parallel()

	now := time.Now()
	target := trinoTable{"cat", "s", "People"}
	created := target.swapNew(now).name
	require.NotEqual(t, created, target.swapNew(now).name)
	require.False(t, target.isOldSwapNew(created, now.Add(23*time.Hour)))
	require.True(t, target.isOldSwapNew(created, now.Add(25*time.Hour)))
	for _, name := range []string{"people", "people__ingestr_new", "people__ingestr_new_mine", "people2" + strings.TrimPrefix(created, "people"), created + "0"} {
		require.False(t, target.isOldSwapNew(name, now.Add(25*time.Hour)), name)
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
