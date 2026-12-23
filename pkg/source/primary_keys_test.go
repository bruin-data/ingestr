package source

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

type keyRows struct {
	names   []string
	scanErr error
	err     error
}

func (r *keyRows) Next() bool { return len(r.names) > 0 }
func (r *keyRows) Err() error { return r.err }
func (r *keyRows) Scan(dest ...any) error {
	*dest[0].(*string), r.names = r.names[0], r.names[1:]
	return r.scanErr
}

func TestReadPrimaryKeys(t *testing.T) {
	errRead := errors.New("connection lost")

	keys, err := ReadPrimaryKeys(&keyRows{names: []string{"id", "tenant"}})
	require.NoError(t, err)
	require.Equal(t, []string{"id", "tenant"}, keys)

	keys, err = ReadPrimaryKeys(&keyRows{})
	require.NoError(t, err)
	require.Empty(t, keys)

	for _, rows := range []*keyRows{{names: []string{"id"}, err: errRead}, {names: []string{"id"}, scanErr: errRead}} {
		keys, err = ReadPrimaryKeys(rows)
		require.ErrorIs(t, err, errRead)
		require.Nil(t, keys)
	}
}
