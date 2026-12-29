package notion

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestNotionByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := []map[string]interface{}{}
		for i := 0; i < 50; i++ {
			rows = append(rows, map[string]interface{}{"id": i, "name": wide})
		}
		payload := map[string]interface{}{
			"results":  rows,
			"has_more": false,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		s := &NotionSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
		results, err := s.read(context.Background(), "db1", source.ReadOptions{MaxBatchBytes: max})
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

func newNotionServer(t *testing.T) *NotionSource {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/broken/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results":     []map[string]any{{"id": "page"}},
			"has_more":    true,
			"next_cursor": "next",
		})
	}))
	t.Cleanup(srv.Close)
	return &NotionSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
}

func TestQueryDatabaseStopsWhenNobodyReads(t *testing.T) {
	s := newNotionServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	results := make(chan source.RecordBatchResult, 1)
	done := make(chan error, 1)
	go func() { done <- s.queryDatabase(ctx, "db", source.ReadOptions{}, results) }()

	deadline := time.Now().Add(5 * time.Second)
	for len(results) < cap(results) {
		if time.Now().After(deadline) {
			t.Fatal("no batch was sent")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the second page reach the full channel
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queryDatabase is still blocked after ctx was cancelled")
	}
	(<-results).Batch.Release()
}

func TestReadAllReportsAFailedDatabase(t *testing.T) {
	s := newNotionServer(t)

	// The error used to race with the cancellation it caused, so try often.
	for range 50 {
		results, err := s.readAll(context.Background(), []notionDatabase{
			{id: "endless", name: "endless"},
			{id: "broken", name: "broken"},
		}, source.ReadOptions{})
		if err != nil {
			t.Fatal(err)
		}

		var got error
		for res := range results {
			if res.Batch != nil {
				res.Batch.Release()
			}
			if res.Err != nil {
				got = res.Err
			}
		}
		if got == nil || !strings.Contains(got.Error(), "failed to read database broken") {
			t.Fatalf("err = %v, want the failure of the broken database", got)
		}
	}
}
