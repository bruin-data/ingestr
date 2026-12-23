package source

import (
	"fmt"

	"github.com/bruin-data/ingestr/internal/output"
)

// ReadPrimaryKeys reads the result of a primary-key lookup, one column name per
// row. A key that was only partly read is an error: loads would match rows on
// too few columns.
func ReadPrimaryKeys(rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
},
) ([]string, error) {
	var primaryKeys []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to read primary key: %w", err)
		}
		primaryKeys = append(primaryKeys, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read primary key: %w", err)
	}
	return primaryKeys, nil
}

// WarnPrimaryKeyLookup reports a primary-key lookup that could not run, for
// example without permission to read the metadata. The load goes on without a key.
func WarnPrimaryKeyLookup(table string, err error) {
	output.Warnf("Warning: could not look up the primary key of %q, continuing without one; pass --primary-key if the load needs it: %v\n", table, err)
}
