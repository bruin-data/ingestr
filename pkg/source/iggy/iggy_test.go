package iggy

import (
	"net/url"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func TestPayload(t *testing.T) {
	for _, tc := range []struct{ input, expected, kind string }{
		{`{"n":12345678901234567890}`, `{"n":12345678901234567890}`, "json"},
		{"hello\nworld", `"hello\nworld"`, "text"},
		{"\xff", `"/w=="`, "base64"},
		{"null", "null", "json"},
	} {
		value, kind := encodePayload([]byte(tc.input))
		require.Equal(t, tc.expected, value)
		require.Equal(t, tc.kind, kind)
	}
}

func TestTLSOptions(t *testing.T) {
	for _, tc := range []struct {
		query   string
		options int
		valid   bool
	}{
		{"", 0, true},
		{"tls=false", 0, true},
		{"tls=true", 1, true},
		{"tls=true&tls_domain=iggy.internal&tls_ca_file=/ca.pem", 1, true},
		{"tls=yes", 0, false},
		{"tls_ca_file=/ca.pem", 0, false},
		{"tls=false&tls_domain=iggy.internal", 0, false},
	} {
		query, err := url.ParseQuery(tc.query)
		require.NoError(t, err)
		options, err := tlsOptions(query)
		require.Equal(t, tc.valid, err == nil, tc.query)
		require.Len(t, options, tc.options, tc.query)
	}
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
