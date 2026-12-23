package athena

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func TestMapAthenaToDataType_Primitives(t *testing.T) {
	dt, p, s, at := MapAthenaToDataType("bigint")
	require.Equal(t, schema.TypeInt64, dt)
	require.Equal(t, 0, p)
	require.Equal(t, 0, s)
	require.Equal(t, schema.TypeUnknown, at)

	dt, _, _, _ = MapAthenaToDataType("timestamp with time zone")
	require.Equal(t, schema.TypeTimestampTZ, dt)

	dt, _, _, _ = MapAthenaToDataType("timestamp(6)")
	require.Equal(t, schema.TypeTimestamp, dt)

	dt, _, _, _ = MapAthenaToDataType("timestamp(3) with time zone")
	require.Equal(t, schema.TypeTimestampTZ, dt)

	dt, _, _, _ = MapAthenaToDataType("time(3)")
	require.Equal(t, schema.TypeTime, dt)
}

func TestMapAthenaToDataType_Decimal(t *testing.T) {
	dt, p, s, at := MapAthenaToDataType("decimal(12, 5)")
	require.Equal(t, schema.TypeDecimal, dt)
	require.Equal(t, 12, p)
	require.Equal(t, 5, s)
	require.Equal(t, schema.TypeUnknown, at)
}

func TestMapAthenaToDataType_Array(t *testing.T) {
	dt, p, s, at := MapAthenaToDataType("array<varchar>")
	require.Equal(t, schema.TypeArray, dt)
	require.Equal(t, 0, p)
	require.Equal(t, 0, s)
	require.Equal(t, schema.TypeString, at)
}

func TestMapAthenaToDataType_ArrayWithParentheses(t *testing.T) {
	dt, _, _, at := MapAthenaToDataType("array(varchar)")
	require.Equal(t, schema.TypeArray, dt)
	require.Equal(t, schema.TypeString, at)

	dt, p, s, at := MapAthenaToDataType("array(decimal(12, 5))")
	require.Equal(t, schema.TypeArray, dt)
	require.Equal(t, 12, p)
	require.Equal(t, 5, s)
	require.Equal(t, schema.TypeDecimal, at)

	dt, _, _, at = MapAthenaToDataType("array(array(integer))")
	require.Equal(t, schema.TypeArray, dt)
	require.Equal(t, schema.TypeArray, at)
}
