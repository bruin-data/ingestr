package concur

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name     string
		uri      string
		wantBase string
		wantErr  string
	}{
		{name: "refresh credentials default to US", uri: "concur://?client_id=c&client_secret=s&refresh_token=r", wantBase: "https://us.api.concursolutions.com"},
		{name: "access token only", uri: "concur://?access_token=a", wantBase: "https://us.api.concursolutions.com"},
		{name: "geolocation", uri: "concur://?access_token=a&geolocation=emea", wantBase: "https://emea.api.concursolutions.com"},
		{name: "global landing zone", uri: "concur://?access_token=a&geolocation=glz", wantBase: "https://glz.api.concursolutions.com"},
		{name: "implementation geolocation", uri: "concur://?access_token=a&geolocation=us-impl", wantBase: "https://us-impl.api.concursolutions.com"},
		{name: "base_url overrides geolocation and trims slash", uri: "concur://?access_token=a&geolocation=emea&base_url=http://127.0.0.1:8090/", wantBase: "http://127.0.0.1:8090"},
		{name: "sapconcur alias", uri: "sapconcur://?access_token=a", wantBase: "https://us.api.concursolutions.com"},
		{name: "wrong scheme", uri: "sap-concur://?access_token=a", wantErr: "must start with concur://"},
		{name: "no credentials", uri: "concur://", wantErr: "requires either access_token"},
		{name: "missing refresh token", uri: "concur://?client_id=c&client_secret=s", wantErr: "requires either access_token"},
		{name: "unknown geolocation", uri: "concur://?access_token=a&geolocation=eu", wantErr: "must be one of us, us2, emea"},
		{name: "geolocation is case sensitive", uri: "concur://?access_token=a&geolocation=EMEA", wantErr: "invalid geolocation"},
		{name: "full URL is not a geolocation", uri: "concur://?access_token=a&geolocation=https://emea.api.concursolutions.com", wantErr: "invalid geolocation"},
		{name: "relative base_url", uri: "concur://?access_token=a&base_url=us.api.concursolutions.com", wantErr: "invalid base_url"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseURI(tt.uri)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("parseURI() error = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseURI() error = %v", err)
			}
			if cfg.baseURL != tt.wantBase {
				t.Errorf("baseURL = %q, want %q", cfg.baseURL, tt.wantBase)
			}
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for name := range tables {
		if !isValidTable(name) {
			t.Errorf("isValidTable(%q) = false", name)
		}
	}
	for _, name := range []string{"", "purchase_requests", "Invoices"} {
		if isValidTable(name) {
			t.Errorf("isValidTable(%q) = true", name)
		}
	}
}

type mockConcur struct {
	mu       sync.Mutex
	requests map[string][]string
}

func (m *mockConcur) record(path, query string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests[path] = append(m.requests[path], query)
}

func (m *mockConcur) count(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests[path])
}

// newMockConcur serves the token endpoint on one host and the APIs on another, so the source
// must switch to the geolocation the token response names.
func newMockConcur(t *testing.T) (*mockConcur, string) {
	t.Helper()
	m := &mockConcur{requests: map[string][]string{}}

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		m.record(r.URL.Path, r.URL.RawQuery)
		q := r.URL.Query()
		var body any
		switch {
		case r.URL.Path == digestsPath && q.Get("offset") == "":
			body = map[string]any{
				"Items":    []any{digest("inv1"), digest("inv2")},
				"NextPage": "https://www.concursolutions.com" + digestsPath + "?offset=PAGE2&limit=1000",
			}
		case r.URL.Path == digestsPath && q.Get("offset") == "PAGE2":
			body = map[string]any{"Items": []any{digest("inv3")}, "NextPage": ""}
		case r.URL.Path == invoicePath+"inv1":
			body = map[string]any{
				"PurchaseOrderNumber": "PO1",
				"LineItems": map[string]any{"LineItem": []any{map[string]any{
					"PurchaseOrderNumber":          "PO2",
					"MatchedPurchaseOrderReceipts": []any{map[string]any{"GoodsReceiptNumber": "GR1"}},
				}}},
			}
		case r.URL.Path == invoicePath+"inv2":
			body = map[string]any{"ID": "inv2", "PurchaseOrderNumber": "PO1"}
		case r.URL.Path == poPath+"PO1":
			body = map[string]any{"ID": "po-1", "PurchaseOrderNumber": "PO1", "Status": "Closed"}
		case r.URL.Path == receiptsPath && q.Get("goodsReceiptNumber") != "":
			w.WriteHeader(http.StatusBadRequest)
			return
		case r.URL.Path == receiptsPath && q.Get("purchaseOrderNumber") == "PO2":
			body = map[string]any{"Items": []any{
				map[string]any{"PurchaseOrderNumber": "PO2", "LineItemExternalID": "L1", "GoodsReceiptNumber": "GR1"},
				map[string]any{"PurchaseOrderNumber": "PO2", "LineItemExternalID": "L2", "GoodsReceiptNumber": "GR2"},
			}}
		case r.URL.Path == localizedPath:
			body = map[string]any{"LocalizationData": []any{map[string]any{"Code": "C1", "LangCode": q.Get("langCode"), "LocalizedValue": "v"}}}
		case r.URL.Path == paymentsPath:
			n := 1
			if q.Get("page") == "1" {
				n = paymentsPageSize
			}
			items := make([]any, n)
			for i := range items {
				items[i] = map[string]any{"requestId": q.Get("page") + "-" + strconv.Itoa(i)}
			}
			body = map[string]any{"paymentsList": items}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(api.Close)

	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tokenPath || r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt" || r.FormValue("client_secret") != "cs" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"bad refresh token"}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"access_token":"tok","expires_in":"3600","refresh_token":"rt","geolocation":%q}`, api.URL)
	}))
	t.Cleanup(auth.Close)

	return m, auth.URL
}

func digest(id string) map[string]any {
	return map[string]any{"ID": "d-" + id, "PaymentRequestId": id, "LastModifiedDate": "2024-01-15T10:00:00", "IsDeleted": false}
}

func connect(t *testing.T, geo string, extra string) *ConcurSource {
	t.Helper()
	s := NewConcurSource()
	if err := s.Connect(context.Background(), "concur://?client_id=c&client_secret=cs&refresh_token=rt&base_url="+geo+extra); err != nil {
		t.Fatalf("Connect() error = %v", err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

func readAll(t *testing.T, s *ConcurSource, table string, opts source.ReadOptions) []map[string]any {
	t.Helper()
	results, err := s.read(context.Background(), table, opts)
	if err != nil {
		t.Fatalf("read(%s) error = %v", table, err)
	}
	var rows []map[string]any
	for res := range results {
		if res.Err != nil {
			t.Fatalf("read(%s) error = %v", table, res.Err)
		}
		data, err := res.Batch.MarshalJSON()
		res.Batch.Release()
		if err != nil {
			t.Fatalf("marshal batch: %v", err)
		}
		var batch []map[string]any
		if err := json.Unmarshal(data, &batch); err != nil {
			t.Fatalf("unmarshal batch: %v", err)
		}
		rows = append(rows, batch...)
	}
	// Uninferred columns arrive JSON-encoded; decode them so tests compare plain values.
	for _, row := range rows {
		for k, v := range row {
			if raw, ok := v.(string); ok {
				var decoded any
				if json.Unmarshal([]byte(raw), &decoded) == nil {
					row[k] = decoded
				}
			}
		}
	}
	return rows
}

func TestConnectRejectsBadRefreshToken(t *testing.T) {
	_, geo := newMockConcur(t)
	err := NewConcurSource().Connect(context.Background(), "concur://?client_id=c&client_secret=cs&refresh_token=wrong&base_url="+geo)
	if err == nil || !strings.Contains(err.Error(), "bad refresh token") {
		t.Fatalf("Connect() error = %v, want the token endpoint's error description", err)
	}
}

func TestTables(t *testing.T) {
	m, geo := newMockConcur(t)
	s := connect(t, geo, "&lang=de")

	start := time.Date(2024, 1, 10, 6, 0, 0, 0, time.UTC)
	end := time.Date(2024, 1, 20, 6, 0, 0, 0, time.UTC)
	window := source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}

	digests := readAll(t, s, "invoice_digests", window)
	if len(digests) != 3 {
		t.Fatalf("invoice_digests rows = %d, want 3 across both pages", len(digests))
	}
	first := m.requests[digestsPath][0]
	if !strings.Contains(first, "lastModifiedDateAfter=2024-01-09") || !strings.Contains(first, "lastModifiedDateBefore=2024-01-21") {
		t.Errorf("digest query = %q, want the window widened by a day on each side", first)
	}

	invoices := readAll(t, s, "invoices", window)
	if len(invoices) != 2 {
		t.Fatalf("invoices rows = %d, want 2 (inv3 returns 404 and is skipped)", len(invoices))
	}
	for _, inv := range invoices {
		if inv["ID"] != "inv1" && inv["ID"] != "inv2" {
			t.Errorf("invoice ID = %v, want the payment request ID", inv["ID"])
		}
		if inv["LastModifiedDate"] == nil {
			t.Errorf("invoice %v has no LastModifiedDate copied from its digest", inv["ID"])
		}
	}

	before := m.count(digestsPath)
	pos := readAll(t, s, "purchase_orders", window)
	for _, q := range m.requests[digestsPath][before:] {
		if strings.Contains(q, "lastModifiedDate") {
			t.Errorf("purchase_orders digest query = %q, want no date filter so changed POs are always re-fetched", q)
		}
	}
	if len(pos) != 1 || pos[0]["ID"] != "po-1" {
		t.Fatalf("purchase_orders = %v, want only PO1 (PO2 returns 404)", pos)
	}
	if n := m.count(poPath + "PO1"); n != 1 {
		t.Errorf("PO1 fetched %d times, want 1 even though two invoices reference it", n)
	}

	receipts := readAll(t, s, "purchase_order_receipts", window)
	if len(receipts) != 2 {
		t.Fatalf("purchase_order_receipts = %v, want both receipts on PO2, including GR2 that no invoice matches", receipts)
	}
	if n := m.count(receiptsPath); n != 2 {
		t.Errorf("receipts requested %d times, want once per distinct PO (PO1, PO2)", n)
	}

	localized := readAll(t, s, "localized_data", source.ReadOptions{})
	if len(localized) != len(localizedTypes) {
		t.Fatalf("localized_data rows = %d, want one per type", len(localized))
	}
	if localized[0]["Type"] != localizedTypes[0] || localized[0]["LangCode"] != "de" {
		t.Errorf("localized row = %v, want Type set and lang passed through", localized[0])
	}

	payments := readAll(t, s, "invoice_payments", window)
	if len(payments) != paymentsPageSize+1 {
		t.Fatalf("invoice_payments rows = %d, want %d across two pages", len(payments), paymentsPageSize+1)
	}
	pq := m.requests[paymentsPath][0]
	if !strings.Contains(pq, "payStatusFromDate=2024-01-10") || !strings.Contains(pq, "payStatusToDate=2024-01-20") {
		t.Errorf("payments query = %q, want the window as pay status dates", pq)
	}
}

func TestEmptyExtractSchema(t *testing.T) {
	for name, tc := range tables {
		got, err := emptyExtractSchema(name, tc)
		if tc.strategy != config.StrategyReplace {
			if err == nil {
				t.Errorf("%s: got a fallback schema for a merge table, want inference", name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v, want a fallback so an empty replace clears the table", name, err)
		}
		for _, pk := range tc.primaryKeys {
			i := slices.IndexFunc(got.Columns, func(c schema.Column) bool { return c.Name == pk })
			if i < 0 || !got.Columns[i].IsPrimaryKey {
				t.Errorf("%s: primary key %s missing from fallback columns", name, pk)
			}
		}
	}
}
