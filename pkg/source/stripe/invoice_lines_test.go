package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/pkg/source"
)

const embeddedLines = 10

type invoiceServer struct {
	// lineCounts maps an invoice ID to its number of lines. Line n costs n cents.
	lineCounts map[string]int
	// lineRequests counts the requests to /v1/invoices/{id}/lines.
	lineRequests atomic.Int64
	// failRequest is the line request (1 is the first) that fail answers.
	failRequest int64
	fail        http.HandlerFunc
}

func lineID(invoiceID string, n int) string {
	return fmt.Sprintf("il_%s_%d", invoiceID, n)
}

func (f *invoiceServer) lineList(id string, from, limit int) string {
	total := f.lineCounts[id]
	to := min(from+limit, total)
	lines := make([]string, 0, limit)
	for n := from + 1; n <= to; n++ {
		lines = append(lines, fmt.Sprintf(`{"id":%q,"object":"line_item","amount":%d}`, lineID(id, n), n))
	}
	return fmt.Sprintf(`{"object":"list","data":[%s],"has_more":%t,"total_count":%d,"url":"/v1/invoices/%s/lines"}`,
		strings.Join(lines, ","), to < total, total, id)
}

func (f *invoiceServer) invoice(id string) string {
	return fmt.Sprintf(`{"id":%q,"object":"invoice","lines":%s}`, id, f.lineList(id, 0, embeddedLines))
}

func (f *invoiceServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/v1/")
	id, isLines := strings.CutSuffix(strings.TrimPrefix(path, "invoices/"), "/lines")

	switch {
	case path == "events" || path == "invoices":
		objects := make([]string, 0, len(f.lineCounts))
		for id := range f.lineCounts {
			if path == "events" {
				objects = append(objects, fmt.Sprintf(`{"id":"evt_%s","object":"event","data":{"object":{"id":%q,"object":"invoice"}}}`, id, id))
			} else {
				objects = append(objects, f.invoice(id))
			}
		}
		_, _ = fmt.Fprintf(w, `{"object":"list","has_more":false,"data":[%s]}`, strings.Join(objects, ","))
	case isLines:
		if n := f.lineRequests.Add(1); n == f.failRequest {
			f.fail(w, r)
			return
		}
		limit := 10
		if v := r.URL.Query().Get("limit"); v != "" {
			limit, _ = strconv.Atoi(v)
		}
		from := 0
		if cursor := r.URL.Query().Get("starting_after"); cursor != "" {
			for from = 1; lineID(id, from) != cursor; from++ {
				if from > f.lineCounts[id] {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"error":{"type":"invalid_request_error","message":"No such line item: %s"}}`, cursor)
					return
				}
			}
		}
		_, _ = fmt.Fprint(w, f.lineList(id, from, limit))
	default:
		_, _ = fmt.Fprint(w, f.invoice(id))
	}
}

var invoiceReads = map[string]func(ctx context.Context, results chan<- source.RecordBatchResult) error{
	"events": func(ctx context.Context, results chan<- source.RecordBatchResult) error {
		start := time.Now().Add(-24 * time.Hour)
		return (&StripeSource{}).readTableFromEvents(ctx, "invoice", "invoice.*", source.ReadOptions{}, &start, nil, results)
	},
	"list": func(ctx context.Context, results chan<- source.RecordBatchResult) error {
		return (&StripeSource{}).readInvoices(ctx, source.ReadOptions{}, defaultBatchSize, nil, nil, results)
	},
}

type invoiceLines struct {
	Data []struct {
		ID     string `json:"id"`
		Amount int    `json:"amount"`
	} `json:"data"`
	HasMore bool `json:"has_more"`
}

// readInvoiceLines returns the raw "lines" column of every loaded invoice by invoice ID.
func readInvoiceLines(t *testing.T, ctx context.Context, read func(context.Context, chan<- source.RecordBatchResult) error) (map[string]string, error) {
	t.Helper()

	results := make(chan source.RecordBatchResult, 8)
	err := read(ctx, results)
	close(results)

	rows := make(map[string]string)
	for res := range results {
		column := func(name string) *array.String {
			return res.Batch.Column(res.Batch.Schema().FieldIndices(name)[0]).(array.ExtensionArray).Storage().(*array.String)
		}
		for i := range int(res.Batch.NumRows()) {
			var id string
			if err := json.Unmarshal([]byte(column("id").Value(i)), &id); err != nil {
				t.Fatal(err)
			}
			rows[id] = column("lines").Value(i)
		}
		res.Batch.Release()
	}
	return rows, err
}

func TestInvoiceLinesAreComplete(t *testing.T) {
	tests := []struct {
		lines        int
		wantSum      int
		wantRequests int64
	}{
		{lines: 3, wantSum: 6, wantRequests: 0},
		{lines: 10, wantSum: 55, wantRequests: 0},
		{lines: 11, wantSum: 66, wantRequests: 1},
		{lines: 25, wantSum: 325, wantRequests: 1},
		{lines: 100, wantSum: 5050, wantRequests: 1},
		{lines: 101, wantSum: 5151, wantRequests: 1},
		{lines: 110, wantSum: 6105, wantRequests: 1},
		{lines: 111, wantSum: 6216, wantRequests: 2},
		{lines: 211, wantSum: 22366, wantRequests: 3},
	}

	for mode, read := range invoiceReads {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s %d", mode, tt.lines), func(t *testing.T) {
				fake := &invoiceServer{lineCounts: map[string]int{"in_1": tt.lines, "in_2": 2}}
				useStripeServer(t, httptest.NewServer(fake))

				rows, err := readInvoiceLines(t, context.Background(), read)
				if err != nil || len(rows) != 2 {
					t.Fatalf("err = %v with %d invoices, want 2 invoices", err, len(rows))
				}

				var got invoiceLines
				if err := json.Unmarshal([]byte(rows["in_1"]), &got); err != nil {
					t.Fatal(err)
				}
				sum := 0
				for i, line := range got.Data {
					sum += line.Amount
					if want := lineID("in_1", i+1); line.ID != want {
						t.Fatalf("line %d = %s, want %s", i+1, line.ID, want)
					}
				}
				if len(got.Data) != tt.lines || sum != tt.wantSum || got.HasMore {
					t.Fatalf("lines = %d, sum = %d, has_more = %t; want %d, %d, false", len(got.Data), sum, got.HasMore, tt.lines, tt.wantSum)
				}
				if n := fake.lineRequests.Load(); n != tt.wantRequests {
					t.Fatalf("line requests = %d, want %d", n, tt.wantRequests)
				}

				var short, served interface{}
				if err := json.Unmarshal([]byte(rows["in_2"]), &short); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(fake.lineList("in_2", 0, embeddedLines)), &served); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(short, served) {
					t.Fatalf("short invoice lines = %v, want them as served: %v", short, served)
				}
			})
		}
	}
}

func TestFailedInvoiceLinesFetch(t *testing.T) {
	for mode, read := range invoiceReads {
		for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
			t.Run(fmt.Sprintf("%s %d", mode, status), func(t *testing.T) {
				fake := &invoiceServer{
					lineCounts:  map[string]int{"in_1": 211},
					failRequest: 2,
					fail: func(w http.ResponseWriter, r *http.Request) {
						w.WriteHeader(status)
						_, _ = fmt.Fprint(w, `{"error":{"type":"api_error","message":"no lines for you"}}`)
					},
				}
				useStripeServer(t, httptest.NewServer(fake))

				rows, err := readInvoiceLines(t, context.Background(), read)
				if err == nil || !strings.Contains(err.Error(), "invoice in_1: ") {
					t.Fatalf("err = %v, want an error that names the invoice", err)
				}
				if len(rows) != 0 {
					t.Fatalf("loaded a partial invoice: %v", rows)
				}
			})
		}
	}
}

func TestInvoiceLinesFetchIsCancelled(t *testing.T) {
	for mode, read := range invoiceReads {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &invoiceServer{
				lineCounts:  map[string]int{"in_1": 11},
				failRequest: 1,
				fail: func(w http.ResponseWriter, r *http.Request) {
					cancel()
					<-r.Context().Done()
				},
			}
			useStripeServer(t, httptest.NewServer(fake))

			rows, err := readInvoiceLines(t, ctx, read)
			if !errors.Is(err, context.Canceled) || len(rows) != 0 {
				t.Fatalf("err = %v with %d invoices, want context.Canceled and none", err, len(rows))
			}
		})
	}
}
