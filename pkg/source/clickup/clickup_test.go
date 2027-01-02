package clickup

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestClickUpByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teams := []map[string]interface{}{}
		for i := 0; i < 50; i++ {
			teams = append(teams, map[string]interface{}{"id": i, "name": wide})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"teams": teams})
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		s := &ClickUpSource{client: ingestrhttp.New(ingestrhttp.WithBaseURL(srv.URL))}
		results, err := s.read(context.Background(), "teams", source.ReadOptions{MaxBatchBytes: max})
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

func TestParseClickUpURI(t *testing.T) {
	tests := []struct {
		uri, want, wantErr string
	}{
		{uri: "clickup://?api_token=pk_token", want: "pk_token"},
		{uri: "clickup://?api_key=pk_key", want: "pk_key"},
		{uri: "clickup://?api_key=pk_key&api_token=pk_token", want: "pk_token"},
		{uri: "clickup://?api_token=pk_a%2Bb%26c", want: "pk_a+b&c"},
		{uri: "clickup://", wantErr: "api_token is required"},
		{uri: "clickup://?other=x", wantErr: "api_token is required"},
	}
	for _, tt := range tests {
		got, err := parseClickUpURI(tt.uri)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%s: want error %q, got %v", tt.uri, tt.wantErr, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%s: got %q, %v; want %q", tt.uri, got, err, tt.want)
		}
	}
}

func TestChildRequestErrors(t *testing.T) {
	responses := map[string]string{
		"/team":            `{"teams":[{"id":"t1"}]}`,
		"/team/t1/space":   `{"spaces":[{"id":"s1"}]}`,
		"/space/s1/list":   `{"lists":[{"id":"l1"}]}`,
		"/space/s1/folder": `{"folders":[{"id":"f1"}]}`,
		"/folder/f1/list":  `{"lists":[{"id":"l2"}]}`,
		"/list/l1/task":    `{"tasks":[{"id":"a"}]}`,
		"/list/l2/task":    `{"tasks":[{"id":"b"}]}`,
	}

	read := func(t *testing.T, table, path string, status int, body string) (int64, error) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == path {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(responses[r.URL.Path]))
		}))
		defer srv.Close()

		s := &ClickUpSource{client: ingestrhttp.New(ingestrhttp.WithBaseURL(srv.URL), ingestrhttp.WithRetry(0, 0, 0))}
		results, err := s.read(context.Background(), table, source.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		var rows int64
		var readErr error
		for res := range results {
			if res.Err != nil {
				readErr = res.Err
				continue
			}
			rows += res.Batch.NumRows()
			res.Batch.Release()
		}
		return rows, readErr
	}

	paths := []struct {
		table, path string
		rowsIfSkip  int64
	}{
		{"lists", "/team/t1/space", 0},
		{"lists", "/space/s1/list", 1},
		{"lists", "/space/s1/folder", 1},
		{"lists", "/folder/f1/list", 1},
		{"tasks", "/team/t1/space", 0},
		{"tasks", "/space/s1/list", 1},
		{"tasks", "/space/s1/folder", 1},
		{"tasks", "/folder/f1/list", 1},
		{"tasks", "/list/l1/task", 1},
	}
	answers := []struct {
		name   string
		status int
		body   string
		skip   bool
	}{
		{"invalid token", 401, `{"err":"Token invalid","ECODE":"OAUTH_025"}`, false},
		{"401 without code", 401, ``, false},
		{"rate limit", 429, `{"err":"Rate limit reached","ECODE":"APP_002"}`, false},
		{"server error", 500, `{"err":"Internal Server Error"}`, false},
		{"invalid JSON", 200, `<html>`, false},
		{"team not authorized", 401, `{"err":"Team not authorized","ECODE":"OAUTH_027"}`, true},
		{"forbidden", 403, `{}`, true},
		{"not found", 404, `{}`, true},
	}
	for _, p := range paths {
		for _, a := range answers {
			t.Run(p.table+p.path+"/"+a.name, func(t *testing.T) {
				rows, err := read(t, p.table, p.path, a.status, a.body)
				if !a.skip {
					if err == nil {
						t.Fatalf("status %d: want error, got nil and %d rows", a.status, rows)
					}
					return
				}
				if err != nil || rows != p.rowsIfSkip {
					t.Fatalf("status %d: got %d rows, err %v; want %d rows", a.status, rows, err, p.rowsIfSkip)
				}
			})
		}
	}
}
