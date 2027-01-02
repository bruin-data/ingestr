package pipedrive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		want    string
		wantErr bool
	}{
		{
			name: "valid URI",
			uri:  "pipedrive://?api_token=abc123",
			want: "abc123",
		},
		{
			name:    "wrong scheme",
			uri:     "hubspot://?api_token=abc123",
			wantErr: true,
		},
		{
			name:    "missing api_token",
			uri:     "pipedrive://?foo=bar",
			wantErr: true,
		},
		{
			name:    "empty URI",
			uri:     "pipedrive://",
			wantErr: true,
		},
		{
			name:    "empty query",
			uri:     "pipedrive://?",
			wantErr: true,
		},
		{
			name: "api_token with special chars",
			uri:  "pipedrive://?api_token=abc-123_def",
			want: "abc-123_def",
		},
		{
			name:    "empty api_token value",
			uri:     "pipedrive://?api_token=",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseURI() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("parseURI() = %v, want %v", got, tt.want)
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

	invalidTables := []string{"", "unknown", "DEALS", "Persons", "PIPELINES", "Stages", "deal_participants", "deal_flow"}
	for _, table := range invalidTables {
		if isValidTable(table) {
			t.Errorf("isValidTable(%q) = true, want false", table)
		}
	}
}

func TestParsePipedriveTime(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:  "standard pipedrive format",
			input: "2026-03-19 10:30:00",
		},
		{
			name:  "RFC3339 format",
			input: "2026-03-19T10:30:00Z",
		},
		{
			name:    "invalid format",
			input:   "not-a-date",
			wantErr: true,
		},
		{
			name:    "empty string",
			input:   "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parsePipedriveTime(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("parsePipedriveTime(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
		})
	}
}

func TestJsonUseNumber(t *testing.T) {
	t.Run("large integer preserved", func(t *testing.T) {
		data := []byte(`{"id": 9007199254740993}`)
		var result map[string]any
		if err := jsonUseNumber(data, &result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		id, ok := result["id"].(json.Number)
		if !ok {
			t.Fatal("id is not json.Number")
		}
		if id.String() != "9007199254740993" {
			t.Errorf("id = %v, want 9007199254740993", id)
		}
	})

	t.Run("float preserved", func(t *testing.T) {
		data := []byte(`{"value": 99.99}`)
		var result map[string]any
		if err := jsonUseNumber(data, &result); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		val, ok := result["value"].(json.Number)
		if !ok {
			t.Fatal("value is not json.Number")
		}
		if val.String() != "99.99" {
			t.Errorf("value = %v, want 99.99", val)
		}
	})

	t.Run("invalid JSON returns error", func(t *testing.T) {
		data := []byte(`{invalid}`)
		var result map[string]any
		if err := jsonUseNumber(data, &result); err == nil {
			t.Error("expected error for invalid JSON")
		}
	})
}

func TestPipedriveByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := []map[string]interface{}{}
		for i := 0; i < 50; i++ {
			data = append(data, map[string]interface{}{"id": i, "name": wide})
		}
		// nil additional_data terminates pagination after this single page.
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"success": true, "data": data, "additional_data": nil})
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		s := &PipedriveSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
		results, err := s.read(context.Background(), "activity_types", source.ReadOptions{MaxBatchBytes: max})
		if err != nil {
			t.Fatal(err)
		}
		var b, rw int64
		for res := range results {
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			b++
			rw += res.Batch.NumRows()
			res.Batch.Release()
		}
		return b, rw
	}

	offB, offR := run(0)
	onB, onR := run(4096)
	if offB != 1 {
		t.Fatalf("cap-off batches=%d want 1", offB)
	}
	if onB <= 1 {
		t.Fatalf("cap-on batches=%d want >1", onB)
	}
	if offR != onR || offR != 50 {
		t.Fatalf("row mismatch off=%d on=%d", offR, onR)
	}
}

func TestReadConnectionErrorRedactsAPIToken(t *testing.T) {
	const apiToken = "secret-token/with+symbols="
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	s := NewPipedriveSource()
	if err := s.Connect(context.Background(), "pipedrive://?"+url.Values{"api_token": {apiToken}}.Encode()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close(context.Background()) }()
	s.client.Resty().SetBaseURL(deadURL).SetRetryCount(0)

	results, err := s.read(context.Background(), "activity_types", source.ReadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var readErr error
	for res := range results {
		if res.Err != nil {
			readErr = res.Err
		} else {
			res.Batch.Release()
		}
	}
	if readErr == nil {
		t.Fatal("expected connection error, got none")
	}
	if strings.Contains(readErr.Error(), apiToken) || strings.Contains(readErr.Error(), url.QueryEscape(apiToken)) {
		t.Fatalf("error leaks api_token: %v", readErr)
	}
}
