package iggy

import (
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestPayload(t *testing.T) {
	for _, tc := range []struct{ input, expected, kind string }{
		{`{"n":12345678901234567890}`, `{"n":12345678901234567890}`, "json"},
		{"hello\nworld", `"hello\nworld"`, "text"},
		{"\xff", `"/w=="`, "base64"},
		{"\x08\x01\x12\x00", `"CAESAA=="`, "base64"},
		{"null", "null", "json"},
	} {
		value, kind := encodePayload([]byte(tc.input))
		require.Equal(t, tc.expected, value)
		require.Equal(t, tc.kind, kind)
	}
}

func TestConnectTimeout(t *testing.T) {
	previous := connectTimeout
	connectTimeout = 100 * time.Millisecond
	defer func() { connectTimeout = previous }()

	err := (&Source{}).Connect(t.Context(), "iggy://user:password@127.0.0.1:1?stream=x")
	require.ErrorContains(t, err, "127.0.0.1:1")
}

func TestSource(t *testing.T) {
	s := &Source{}
	ctx := t.Context()
	for _, uri := range []string{"iggy://localhost:8090?stream=x", "iggy://user:password@host:8090", "iggy://user@host:8090?stream=x"} {
		require.Error(t, s.Connect(ctx, uri))
	}
	_, err := s.GetTable(ctx, source.TableRequest{})
	require.Error(t, err)
	for _, streaming := range []bool{false, true} {
		table, err := s.GetTable(ctx, source.TableRequest{Name: "orders", Streaming: streaming})
		require.NoError(t, err)
		schema, err := table.GetSchema(ctx)
		require.NoError(t, err)
		require.Len(t, schema.Columns, 3)
		if streaming {
			require.Equal(t, config.StrategyMerge, table.Strategy())
			require.Equal(t, []string{"msg_id"}, table.PrimaryKeys())
		} else {
			require.Equal(t, config.StrategyReplace, table.Strategy())
			require.Equal(t, "iggy_msg_id", schema.Columns[0].Name)
		}
	}
}
