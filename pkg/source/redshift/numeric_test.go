package redshift

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestRedshiftAppliesColumnOverridesToQueries(t *testing.T) {
	src := NewRedshiftSource()
	overrider, ok := any(src).(source.ColumnOverrider)
	require.True(t, ok, "query: reads must honour --columns")
	require.NoError(t, overrider.SetColumnOverrides("amount:string", ""))
	require.False(t, overrider.ChecksQueryDecimal("amount"))
	require.Error(t, overrider.SetColumnOverrides("amount:nope", ""))
}
