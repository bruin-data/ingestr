package numericguard

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/bruin-data/ingestr/internal/output"
)

// Loss counts rounded values per column so each column is reported once.
// A nil *Loss ignores everything. It is safe for concurrent use.
type Loss struct {
	mu      sync.Mutex
	columns map[lossKey]*atomic.Int64
	// destination marks rounding forced by the destination column's type.
	destination bool
	// immediate reports a column when its first value is rounded, for runs
	// that may never end.
	immediate bool
}

type lossKey struct {
	table, column    string
	precision, scale int
	array            bool
}

// NewLoss counts rounding while reading a source. Report prints the result.
func NewLoss() *Loss { return &Loss{} }

// NewDestinationLoss counts rounding caused by the destination's column types.
// With immediate it warns on the first value, like NewStreamLoss.
func NewDestinationLoss(immediate bool) *Loss {
	return &Loss{destination: true, immediate: immediate}
}

// NewStreamLoss warns as soon as a column's first value is rounded.
func NewStreamLoss() *Loss { return &Loss{immediate: true} }

// Counter returns the counter of rounded values for a column.
func (l *Loss) Counter(table, column string, precision, scale int, array bool) *atomic.Int64 {
	if l == nil {
		return new(atomic.Int64)
	}
	key := lossKey{table: table, column: column, precision: precision, scale: scale, array: array}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.columns == nil {
		l.columns = make(map[lossKey]*atomic.Int64)
	}
	counter := l.columns[key]
	if counter == nil {
		counter = new(atomic.Int64)
		l.columns[key] = counter
	}
	return counter
}

// Add records n rounded values.
func (l *Loss) Add(table, column string, precision, scale int, array bool, n int64) {
	if l == nil || n == 0 {
		return
	}
	first := l.Counter(table, column, precision, scale, array).Add(n) == n
	if l.immediate && first {
		output.Warnf("%s", l.message(lossKey{table: table, column: column, precision: precision, scale: scale, array: array}, 0))
	}
}

// Report prints one warning per column with rounded values and resets the counts.
func (l *Loss) Report() {
	if l == nil || l.immediate {
		return
	}
	l.mu.Lock()
	columns := l.columns
	l.columns = nil
	l.mu.Unlock()

	keys := make([]lossKey, 0, len(columns))
	for key, count := range columns {
		if count.Load() > 0 {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b lossKey) int {
		return cmp.Or(cmp.Compare(a.table, b.table), cmp.Compare(a.column, b.column), cmp.Compare(a.scale, b.scale))
	})
	for _, key := range keys {
		output.Warnf("%s", l.message(key, columns[key].Load()))
	}
}

func (l *Loss) message(key lossKey, count int64) string {
	subject := fmt.Sprintf("column %q", key.column)
	if key.table != "" {
		subject = fmt.Sprintf("table %q, column %q", key.table, key.column)
	}
	values := fmt.Sprintf("%d values were", count)
	switch count {
	case 0:
		values = "values with more decimals are being"
	case 1:
		values = "1 value was"
	}
	if l.destination {
		return fmt.Sprintf("Warning: %s: %s cut to %d decimals (rounded) because the destination column is DECIMAL(%d,%d). To keep every decimal, widen the destination column or rebuild the table with --full-refresh.\n",
			subject, values, key.scale, key.precision, key.scale)
	}
	hint := fmt.Sprintf("To keep every value exactly, load it as text with --columns %q.", key.column+":string")
	if key.scale < 18 {
		hint = fmt.Sprintf("To keep more decimals, use a wider type such as --columns %q, which holds 20 digits before the decimal point and 18 after. If that is not enough, load it as text with --columns %q.",
			key.column+":decimal(38,18)", key.column+":string")
	}
	return fmt.Sprintf("Warning: %s: %s cut to %d decimals (rounded) to fit DECIMAL(%d,%d). %s\n",
		subject, values, key.scale, key.precision, key.scale, hint)
}
