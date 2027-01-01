package source

import "fmt"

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
