package trino

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLeaseTrino runs the statements of the lock in memory. Like Iceberg, it lets a statement that changes a
// table commit only if nothing else has changed the table since the statement read it. A statement keeps
// running when its client gives up.
type fakeLeaseTrino struct {
	mu     sync.Mutex
	tables map[string]*fakeLeaseTable
	log    []string
	// delay is how long a statement takes. It reads its tables after the first half.
	delay func(statement string) time.Duration
	// lose makes Trino execute the statement, but the client gets an error.
	lose func(statement string) bool
}

type fakeLeaseTable struct {
	version int
	rows    []fakeLeaseRow
}

type fakeLeaseRow struct {
	owner     string
	heartbeat time.Time
}

func newFakeLeaseTrino() *fakeLeaseTrino {
	return &fakeLeaseTrino{tables: map[string]*fakeLeaseTable{}}
}

// connect returns a destination of one run. Its coordinator's clock is ahead by skew.
func (f *fakeLeaseTrino) connect(t *testing.T, skew time.Duration) *TrinoDestination {
	t.Helper()
	db := sql.OpenDB(fakeLeaseConnector{f, skew})
	t.Cleanup(func() { _ = db.Close() })
	return &TrinoDestination{db: db, catalog: "iceberg", schema: "analytics"}
}

func (f *fakeLeaseTrino) setDelay(delay func(statement string) time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = delay
}

func (f *fakeLeaseTrino) setLose(lose func(statement string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lose = lose
}

func (f *fakeLeaseTrino) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, statement := range f.log {
		if strings.HasPrefix(statement, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeLeaseTrino) rows(name string) []fakeLeaseRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	if table := f.tables[name]; table != nil {
		return append([]fakeLeaseRow(nil), table.rows...)
	}
	return nil
}

// put replaces a table, or drops it if there are no rows.
func (f *fakeLeaseTrino) put(name string, rows ...fakeLeaseRow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(rows) == 0 {
		delete(f.tables, name)
		return
	}
	f.tables[name] = &fakeLeaseTable{rows: rows}
}

var (
	fakeLeaseName     = `("\w+"\."\w+"\."\w+")`
	fakeLeaseTime     = `CURRENT_TIMESTAMP (\+|-) INTERVAL '(-?\d+)' (SECOND|DAY)`
	fakeLeaseCreate   = regexp.MustCompile(`^CREATE TABLE ` + fakeLeaseName + ` AS SELECT CAST\('(\w+)' AS VARCHAR\) AS "owner", ` + fakeLeaseTime)
	fakeLeaseOwner    = regexp.MustCompile(`^SELECT MAX\("owner"\) FROM ` + fakeLeaseName)
	fakeLeaseStatus   = regexp.MustCompile(`^SELECT MAX_BY\("owner", "heartbeat"\), .* FROM ` + fakeLeaseName)
	fakeLeaseTakeover = regexp.MustCompile(`(?s)^MERGE INTO ` + fakeLeaseName + `.*CURRENT_TIMESTAMP\) > (\d+)\).*"owner" = '(\w+)', "heartbeat" = ` + fakeLeaseTime)
	fakeLeaseUpdate   = regexp.MustCompile(`^UPDATE ` + fakeLeaseName + ` SET (?:"owner" = '(\w+)', )?"heartbeat" = ` + fakeLeaseTime + ` WHERE "owner" = '(\w+)'`)
)

func fakeLeaseInstant(now time.Time, sign, amount, unit string) time.Time {
	n, _ := strconv.Atoi(amount)
	d := time.Duration(n) * time.Second
	if unit == "DAY" {
		d = time.Duration(n) * 24 * time.Hour
	}
	if sign == "-" {
		d = -d
	}
	return now.Add(d)
}

type fakeLeaseResult struct {
	changed int64
	row     []driver.Value
	err     error
}

func (f *fakeLeaseTrino) run(statement string, skew time.Duration) fakeLeaseResult {
	now := time.Now().Add(skew)
	f.mu.Lock()
	delayOf := f.delay
	f.mu.Unlock()
	var delay time.Duration
	if delayOf != nil {
		delay = delayOf(statement)
	}
	time.Sleep(delay / 2)
	f.mu.Lock()
	f.log = append(f.log, statement)
	f.mu.Unlock()

	missing := fakeLeaseResult{err: errors.New("Table does not exist")}
	// change runs the statement on a copy of the rows and commits it after the second half.
	change := func(name string, apply func([]fakeLeaseRow) ([]fakeLeaseRow, int64)) fakeLeaseResult {
		f.mu.Lock()
		table := f.tables[name]
		if table == nil {
			f.mu.Unlock()
			return missing
		}
		version := table.version
		rows, changed := apply(append([]fakeLeaseRow(nil), table.rows...))
		f.mu.Unlock()
		time.Sleep(delay / 2)
		f.mu.Lock()
		defer f.mu.Unlock()
		if changed == 0 {
			return fakeLeaseResult{}
		}
		if f.tables[name] != table || table.version != version {
			return fakeLeaseResult{err: errors.New("Failed to commit the transaction during write: Found conflicting files")}
		}
		table.rows = rows
		table.version++
		return fakeLeaseResult{changed: changed}
	}
	if m := fakeLeaseUpdate.FindStringSubmatch(statement); m != nil {
		return change(m[1], func(rows []fakeLeaseRow) ([]fakeLeaseRow, int64) {
			var changed int64
			for i := range rows {
				if rows[i].owner == m[6] {
					rows[i].heartbeat = fakeLeaseInstant(now, m[3], m[4], m[5])
					if m[2] != "" {
						rows[i].owner = m[2]
					}
					changed++
				}
			}
			return rows, changed
		})
	}
	if m := fakeLeaseTakeover.FindStringSubmatch(statement); m != nil {
		return change(m[1], func(rows []fakeLeaseRow) ([]fakeLeaseRow, int64) {
			grace, _ := strconv.Atoi(m[2])
			_, last := newestLeaseRow(rows)
			if len(rows) == 0 || now.Sub(last).Milliseconds() <= int64(grace) {
				return rows, 0
			}
			return []fakeLeaseRow{{m[3], fakeLeaseInstant(now, m[4], m[5], m[6])}}, int64(len(rows))
		})
	}

	time.Sleep(delay / 2)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasPrefix(statement, "CREATE SCHEMA"):
		return fakeLeaseResult{}
	case fakeLeaseCreate.MatchString(statement):
		m := fakeLeaseCreate.FindStringSubmatch(statement)
		if f.tables[m[1]] != nil {
			return fakeLeaseResult{err: errors.New("Table already exists")}
		}
		f.tables[m[1]] = &fakeLeaseTable{rows: []fakeLeaseRow{{m[2], fakeLeaseInstant(now, m[3], m[4], m[5])}}}
		return fakeLeaseResult{changed: 1}
	case fakeLeaseOwner.MatchString(statement):
		table := f.tables[fakeLeaseOwner.FindStringSubmatch(statement)[1]]
		if table == nil {
			return missing
		}
		owner := ""
		for _, row := range table.rows {
			owner = max(owner, row.owner)
		}
		return fakeLeaseResult{row: []driver.Value{owner}}
	case fakeLeaseStatus.MatchString(statement):
		table := f.tables[fakeLeaseStatus.FindStringSubmatch(statement)[1]]
		if table == nil {
			return missing
		}
		owner, last := newestLeaseRow(table.rows)
		return fakeLeaseResult{row: []driver.Value{owner, now.Sub(last).Milliseconds()}}
	case regexp.MustCompile(`^ALTER TABLE \S+ (SET PROPERTIES|EXECUTE) `).MatchString(statement):
		return fakeLeaseResult{}
	}
	return fakeLeaseResult{err: fmt.Errorf("unexpected statement: %s", statement)}
}

func newestLeaseRow(rows []fakeLeaseRow) (string, time.Time) {
	var newest fakeLeaseRow
	for i, row := range rows {
		if i == 0 || row.heartbeat.After(newest.heartbeat) {
			newest = row
		}
	}
	return newest.owner, newest.heartbeat
}

type fakeLeaseConnector struct {
	f    *fakeLeaseTrino
	skew time.Duration
}

func (c fakeLeaseConnector) Connect(context.Context) (driver.Conn, error) {
	return fakeLeaseConn(c), nil
}
func (c fakeLeaseConnector) Driver() driver.Driver { return nil }

type fakeLeaseConn fakeLeaseConnector

func (c fakeLeaseConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c fakeLeaseConn) Close() error                        { return nil }
func (c fakeLeaseConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c fakeLeaseConn) statement(ctx context.Context, query string) fakeLeaseResult {
	finished := make(chan fakeLeaseResult, 1)
	go func() { finished <- c.f.run(query, c.skew) }()
	select {
	case result := <-finished:
		c.f.mu.Lock()
		lose := c.f.lose
		c.f.mu.Unlock()
		if lose != nil && lose(query) {
			return fakeLeaseResult{err: errors.New("EOF")}
		}
		return result
	case <-ctx.Done():
		return fakeLeaseResult{err: ctx.Err()}
	}
}

func (c fakeLeaseConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	result := c.statement(ctx, query)
	return driver.RowsAffected(result.changed), result.err
}

func (c fakeLeaseConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	result := c.statement(ctx, query)
	if result.err != nil {
		return nil, result.err
	}
	return &fakeLeaseRows{row: result.row}, nil
}

type fakeLeaseRows struct {
	row  []driver.Value
	read bool
}

func (r *fakeLeaseRows) Columns() []string { return make([]string, len(r.row)) }
func (r *fakeLeaseRows) Close() error      { return nil }
func (r *fakeLeaseRows) Next(dest []driver.Value) error {
	if r.read {
		return io.EOF
	}
	r.read = true
	copy(dest, r.row)
	return nil
}
