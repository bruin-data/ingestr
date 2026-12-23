// Package pktest checks how a SQL source handles a failing primary-key lookup.
package pktest

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

// Run calls getSchema for a table with the columns "id" and "tenant". column
// returns the row of the source's column query for a name, key the row of its
// primary-key query. A nil name must be passed on as NULL, or answered with nil
// by a source that skips NULL.
func Run(t *testing.T, column func(name string) []driver.Value, key func(name any) []driver.Value, getSchema func(db *sql.DB) (*schema.TableSchema, error)) {
	t.Helper()
	const scanFails = "second column cannot be scanned"
	errLookup := errors.New("lookup failed")
	keyRows := func(names ...any) *sqlmock.Rows {
		rows := sqlmock.NewRows(make([]string, len(key("id"))))
		for _, name := range names {
			rows.AddRow(key(name)...)
		}
		return rows
	}

	tests := []struct {
		name    string
		expect  func(query *sqlmock.ExpectedQuery)
		wantKey []string
		wantErr string
	}{
		{"composite key", func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(keyRows("id", "tenant")) }, []string{"id", "tenant"}, ""},
		{"no key", func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(keyRows()) }, nil, ""},
		{"query fails", func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errLookup) }, nil, errLookup.Error()},
		{"read fails after the first column", func(q *sqlmock.ExpectedQuery) {
			q.WillReturnRows(keyRows("id", "tenant").RowError(1, errLookup))
		}, nil, errLookup.Error()},
		{scanFails, func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(keyRows("id", nil)) }, nil, "failed to read primary key"},
	}
	for _, tt := range tests {
		if tt.name == scanFails && key(nil) == nil {
			continue
		}
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			columns := sqlmock.NewRows(make([]string, len(column("id"))))
			mock.ExpectQuery(".*").WillReturnRows(columns.AddRow(column("id")...).AddRow(column("tenant")...))
			tt.expect(mock.ExpectQuery(".*"))

			got, err := getSchema(db)
			require.NoError(t, mock.ExpectationsWereMet())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Len(t, got.Columns, 2)
			require.Equal(t, tt.wantKey, got.PrimaryKeys)
		})
	}
}
