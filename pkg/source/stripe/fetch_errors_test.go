package stripe

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/source"
	stripego "github.com/stripe/stripe-go/v81"
)

// serveObjects starts a Stripe API with three charge events, three payment intents
// and their payment records. The object ch_2/pi_2 is answered with failStatus.
func serveObjects(t *testing.T, failStatus int) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		switch {
		case r.URL.Path == "/v1/events":
			_, _ = fmt.Fprint(w, `{"object":"list","url":"/v1/events","has_more":false,"data":[
				{"id":"evt_1","object":"event","data":{"object":{"id":"ch_1","object":"charge"}}},
				{"id":"evt_2","object":"event","data":{"object":{"id":"ch_2","object":"charge"}}},
				{"id":"evt_3","object":"event","data":{"object":{"id":"ch_3","object":"charge"}}}]}`)
		case r.URL.Path == "/v1/payment_intents":
			_, _ = fmt.Fprint(w, `{"object":"list","url":"/v1/payment_intents","has_more":false,"data":[
				{"id":"pi_1","object":"payment_intent"},
				{"id":"pi_2","object":"payment_intent"},
				{"id":"pi_3","object":"payment_intent"}]}`)
		case strings.HasSuffix(id, "_2"):
			w.WriteHeader(failStatus)
			_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"no object for you"}}`)
		default:
			_, _ = fmt.Fprintf(w, `{"id":%q}`, id)
		}
	}))
	useStripeServer(t, srv)
}

func useStripeServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	t.Cleanup(srv.Close)

	originalKey := stripego.Key
	originalBackend := stripego.GetBackend(stripego.APIBackend)
	stripego.Key = "sk_test_fetch_errors"
	stripego.SetBackend(stripego.APIBackend, stripego.GetBackendWithConfig(stripego.APIBackend, &stripego.BackendConfig{
		URL:               stripego.String(srv.URL),
		HTTPClient:        srv.Client(),
		MaxNetworkRetries: stripego.Int64(0),
	}))
	t.Cleanup(func() {
		stripego.SetBackend(stripego.APIBackend, originalBackend)
		stripego.Key = originalKey
	})
}

func TestFailedObjectFetch(t *testing.T) {
	start := time.Now().Add(-24 * time.Hour)
	reads := map[string]func(results chan<- source.RecordBatchResult) error{
		"events": func(results chan<- source.RecordBatchResult) error {
			return (&StripeSource{}).readTableFromEvents(context.Background(), "charge", "charge.*", source.ReadOptions{}, &start, nil, results)
		},
		"payment_record": func(results chan<- source.RecordBatchResult) error {
			return (&StripeSource{}).readPaymentRecords(context.Background(), source.ReadOptions{}, defaultBatchSize, &start, nil, results)
		},
	}
	tests := []struct {
		status  int
		wantErr bool
	}{
		{status: http.StatusNotFound, wantErr: false},
		{status: http.StatusUnauthorized, wantErr: true},
		{status: http.StatusTooManyRequests, wantErr: true},
		{status: http.StatusInternalServerError, wantErr: true},
	}

	for name, read := range reads {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s %d", name, tt.status), func(t *testing.T) {
				serveObjects(t, tt.status)

				results := make(chan source.RecordBatchResult, 8)
				err := read(results)
				close(results)

				var rows int64
				for res := range results {
					rows += res.Batch.NumRows()
					res.Batch.Release()
				}

				if tt.wantErr {
					if err == nil || !strings.Contains(err.Error(), "_2: ") {
						t.Fatalf("err = %v with %d rows, want an error that names the missing object", err, rows)
					}
					return
				}
				if err != nil || rows != 2 {
					t.Fatalf("err = %v with %d rows, want the 2 other objects", err, rows)
				}
			})
		}
	}
}
