package hostaway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

func mustParseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		want    string
		wantErr bool
	}{
		{
			name: "valid URI",
			uri:  "hostaway://?api_key=test-token-123",
			want: "test-token-123",
		},
		{
			name:    "missing api_key",
			uri:     "hostaway://?other=value",
			wantErr: true,
		},
		{
			name:    "wrong scheme",
			uri:     "http://example.com?api_key=test",
			wantErr: true,
		},
		{
			name:    "empty URI",
			uri:     "hostaway://",
			wantErr: true,
		},
		{
			name:    "just question mark",
			uri:     "hostaway://?",
			wantErr: true,
		},
		{
			name: "api_key with special characters",
			uri:  "hostaway://?api_key=dummy.key-with_special.chars",
			want: "dummy.key-with_special.chars",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.wantErr {
				if err == nil {
					t.Errorf("parseURI(%q) expected error, got nil", tt.uri)
				}
				return
			}
			if err != nil {
				t.Errorf("parseURI(%q) unexpected error: %v", tt.uri, err)
				return
			}
			if got != tt.want {
				t.Errorf("parseURI(%q) = %q, want %q", tt.uri, got, tt.want)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, table := range supportedTables {
		if !isValidTable(table) {
			t.Errorf("isValidTable(%q) = false, want true", table)
		}
	}

	invalid := []string{"", "unknown", "LISTINGS", "Listings", "listing"}
	for _, table := range invalid {
		if isValidTable(table) {
			t.Errorf("isValidTable(%q) = true, want false", table)
		}
	}
}

func TestExtractResult(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantLen int
		wantErr bool
		wantNil bool
	}{
		{
			name:    "array result",
			input:   `{"status":"success","result":[{"id":1,"name":"test"},{"id":2,"name":"test2"}]}`,
			wantLen: 2,
		},
		{
			name:    "single object result",
			input:   `{"status":"success","result":{"id":1,"name":"test"}}`,
			wantLen: 1,
		},
		{
			name:    "empty array result",
			input:   `{"status":"success","result":[]}`,
			wantLen: 0,
		},
		{
			name:    "null result",
			input:   `{"status":"success","result":null}`,
			wantNil: true,
		},
		{
			name:    "missing result field",
			input:   `{"status":"success"}`,
			wantErr: true,
		},
		{
			name:    "invalid JSON",
			input:   `{invalid`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := extractResult([]byte(tt.input))
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}
			if tt.wantNil {
				if got != nil {
					t.Errorf("expected nil, got %v", got)
				}
				return
			}
			if len(got) != tt.wantLen {
				t.Errorf("got %d items, want %d", len(got), tt.wantLen)
			}
		})
	}
}

func TestReadPaginatedEndpointPreservesPageBatchesWithByteCap(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
		require.NoError(t, err)

		count := maxPageSize
		if offset > 0 {
			count = 1
		}
		items := make([]map[string]any, count)
		for i := range items {
			items[i] = map[string]any{"id": offset + i}
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"result": items}))
	}))
	defer server.Close()

	s := &HostawaySource{client: httpclient.New(httpclient.WithBaseURL(server.URL))}
	defer func() { require.NoError(t, s.client.Close()) }()

	results := make(chan source.RecordBatchResult, 2)
	err := s.readPaginatedEndpoint(context.Background(), "/reservations", "reservations", source.ReadOptions{MaxBatchBytes: 1 << 20}, results)
	require.NoError(t, err)
	close(results)

	var batchRows []int64
	for result := range results {
		require.NoError(t, result.Err)
		batchRows = append(batchRows, result.Batch.NumRows())
		result.Batch.Release()
	}
	require.Equal(t, []int64{maxPageSize, 1}, batchRows)
}

func TestJsonUseNumber(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:  "large integer preserved",
			input: `{"id": 9007199254740993}`,
		},
		{
			name:  "float preserved",
			input: `{"price": 99.99}`,
		},
		{
			name:    "invalid JSON",
			input:   `{invalid`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result map[string]any
			err := jsonUseNumber([]byte(tt.input), &result)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			for _, v := range result {
				if _, ok := v.(json.Number); !ok {
					t.Errorf("expected json.Number, got %T", v)
				}
			}
		})
	}
}

func TestFilterByInterval(t *testing.T) {
	t.Run("no interval returns all", func(t *testing.T) {
		item := map[string]any{"updatedOn": "2025-01-15T10:00:00Z"}
		if !filterByInterval(item, "updatedOn", nil, nil) {
			t.Error("expected true with no interval")
		}
	})

	t.Run("missing field with no interval", func(t *testing.T) {
		item := map[string]any{"other": "value"}
		if !filterByInterval(item, "updatedOn", nil, nil) {
			t.Error("expected true when field missing and no interval")
		}
	})

	t.Run("missing field with interval", func(t *testing.T) {
		item := map[string]any{"other": "value"}
		start := mustParseTime("2025-01-01T00:00:00Z")
		if filterByInterval(item, "updatedOn", &start, nil) {
			t.Error("expected false when field missing with interval")
		}
	})

	t.Run("within range", func(t *testing.T) {
		item := map[string]any{"updatedOn": "2025-01-15T10:00:00Z"}
		start := mustParseTime("2025-01-01T00:00:00Z")
		end := mustParseTime("2025-02-01T00:00:00Z")
		if !filterByInterval(item, "updatedOn", &start, &end) {
			t.Error("expected true for item within range")
		}
	})

	t.Run("before range", func(t *testing.T) {
		item := map[string]any{"updatedOn": "2024-12-01T10:00:00Z"}
		start := mustParseTime("2025-01-01T00:00:00Z")
		if filterByInterval(item, "updatedOn", &start, nil) {
			t.Error("expected false for item before range")
		}
	})

	t.Run("after range", func(t *testing.T) {
		item := map[string]any{"updatedOn": "2025-03-01T10:00:00Z"}
		end := mustParseTime("2025-02-01T00:00:00Z")
		if filterByInterval(item, "updatedOn", nil, &end) {
			t.Error("expected false for item after range")
		}
	})

	t.Run("non-RFC3339 format", func(t *testing.T) {
		item := map[string]any{"updatedOn": "2025-01-15 10:00:00"}
		start := mustParseTime("2025-01-01T00:00:00Z")
		end := mustParseTime("2025-02-01T00:00:00Z")
		if !filterByInterval(item, "updatedOn", &start, &end) {
			t.Error("expected true for non-RFC3339 format within range")
		}
	})

	t.Run("null field with end-only interval excluded", func(t *testing.T) {
		item := map[string]any{"id": "123", "updatedOn": nil}
		end := mustParseTime("2025-02-01T00:00:00Z")
		if filterByInterval(item, "updatedOn", nil, &end) {
			t.Error("expected false when field is null with end interval")
		}
	})

	t.Run("empty string field with interval excluded", func(t *testing.T) {
		item := map[string]any{"id": "456", "updatedOn": ""}
		start := mustParseTime("2025-01-01T00:00:00Z")
		if filterByInterval(item, "updatedOn", &start, nil) {
			t.Error("expected false when field is empty string with interval")
		}
	})
}

func TestFetchPerResourceParallelErrors(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{name: "400 skipped", status: http.StatusBadRequest, wantErr: false},
		{name: "403 skipped", status: http.StatusForbidden, wantErr: false},
		{name: "404 skipped", status: http.StatusNotFound, wantErr: false},
		{name: "401 fails", status: http.StatusUnauthorized, wantErr: true},
		{name: "429 fails", status: http.StatusTooManyRequests, wantErr: true},
		{name: "500 fails", status: http.StatusInternalServerError, wantErr: true},
		{name: "invalid json fails", status: http.StatusOK, body: "{invalid", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/listings/2/feeSettings" {
					w.WriteHeader(tt.status)
					if tt.body != "" {
						_, _ = fmt.Fprint(w, tt.body)
					}
					return
				}
				_, _ = fmt.Fprint(w, `{"status":"success","result":[{"id":1}]}`)
			}))
			defer srv.Close()

			s := &HostawaySource{client: httpclient.New(httpclient.WithBaseURL(srv.URL), httpclient.WithDisableRetry())}
			defer func() { require.NoError(t, s.client.Close()) }()

			ids := []json.Number{"1", "2", "3"}
			results := make(chan source.RecordBatchResult, 10)
			done := make(chan int64, 1)
			go func() {
				var rows int64
				for res := range results {
					if res.Batch != nil {
						rows += res.Batch.NumRows()
						res.Batch.Release()
					}
				}
				done <- rows
			}()

			err := s.fetchPerResourceParallel(context.Background(), ids, "/listings/%s/feeSettings", "listing_fee_settings", source.ReadOptions{}, results)
			close(results)
			rows := <-done

			if tt.wantErr {
				require.Error(t, err)
				require.True(t, strings.Contains(err.Error(), "/listings/2/feeSettings"), "expected error to mention endpoint, got: %v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(2), rows)
		})
	}
}
