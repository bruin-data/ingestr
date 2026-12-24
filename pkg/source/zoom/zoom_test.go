package zoom

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestZoomByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		users := []map[string]interface{}{}
		if r.URL.Query().Get("next_page_token") == "" {
			for i := 0; i < 50; i++ {
				users = append(users, map[string]interface{}{"id": i, "name": wide})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"users":           users,
			"next_page_token": "",
		})
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		s := &ZoomSource{
			client: ingestrhttp.New(ingestrhttp.WithBaseURL(srv.URL)),
		}
		results, err := s.read(context.Background(), "users", source.ReadOptions{MaxBatchBytes: max})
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

func TestZoomFailedParticipants(t *testing.T) {
	tests := []struct {
		status  int
		wantErr bool
	}{
		{status: http.StatusBadRequest, wantErr: false},
		{status: http.StatusNotFound, wantErr: false},
		{status: http.StatusUnauthorized, wantErr: true},
		{status: http.StatusTooManyRequests, wantErr: true},
		{status: http.StatusInternalServerError, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(http.StatusText(tt.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/users":
					_, _ = fmt.Fprint(w, `{"users":[{"id":"user"}]}`)
				case "/report/users/user/meetings":
					_, _ = fmt.Fprint(w, `{"meetings":[{"id":1},{"id":2},{"id":3}]}`)
				case "/report/meetings/2/participants":
					w.WriteHeader(tt.status)
				default:
					_, _ = fmt.Fprint(w, `{"participants":[{"id":"participant"}]}`)
				}
			}))
			defer srv.Close()

			s := &ZoomSource{client: ingestrhttp.New(ingestrhttp.WithBaseURL(srv.URL), ingestrhttp.WithDisableRetry())}
			start := time.Now().Add(-48 * time.Hour)
			results, err := s.read(context.Background(), "participants", source.ReadOptions{IntervalStart: &start})
			if err != nil {
				t.Fatal(err)
			}

			var rows int64
			for res := range results {
				if res.Err != nil {
					err = res.Err
					continue
				}
				rows += res.Batch.NumRows()
				res.Batch.Release()
			}

			if tt.wantErr {
				if err == nil || !strings.Contains(err.Error(), "report/meetings/2/participants") {
					t.Fatalf("err = %v with %d rows, want an error that names the meeting", err, rows)
				}
				return
			}
			if err != nil || rows != 2 {
				t.Fatalf("err = %v with %d rows, want the participants of the 2 other meetings", err, rows)
			}
		})
	}
}
