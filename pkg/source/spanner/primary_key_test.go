package spanner

import (
	"errors"
	"testing"

	"cloud.google.com/go/spanner"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/iterator"
)

// keyRows returns one row per name, then err. A nil name is a NULL.
type keyRows struct {
	names []any
	err   error
}

func (r *keyRows) Next() (*spanner.Row, error) {
	if len(r.names) == 0 {
		return nil, r.err
	}
	name := r.names[0]
	r.names = r.names[1:]
	if name == nil {
		name = spanner.NullString{}
	}
	return spanner.NewRow([]string{"COLUMN_NAME"}, []any{name})
}

func TestReadPrimaryKeys(t *testing.T) {
	errLookup := errors.New("lookup failed")
	tests := []struct {
		name    string
		rows    *keyRows
		wantKey []string
		wantErr string
	}{
		{"composite key", &keyRows{[]any{"id", "tenant"}, iterator.Done}, []string{"id", "tenant"}, ""},
		{"no key", &keyRows{nil, iterator.Done}, nil, ""},
		{"query fails", &keyRows{nil, errLookup}, nil, errLookup.Error()},
		{"read fails after the first column", &keyRows{[]any{"id"}, errLookup}, nil, errLookup.Error()},
		{"second column cannot be scanned", &keyRows{[]any{"id", nil}, iterator.Done}, nil, "failed to read primary key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readPrimaryKeys(tt.rows)
			require.Equal(t, tt.wantKey, got)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
