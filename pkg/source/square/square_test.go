package square

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		wantErr bool
		want    squareCredentials
	}{
		{
			name: "access token defaults to production",
			uri:  "square://?access_token=EAAA123",
			want: squareCredentials{accessToken: "EAAA123", baseURL: productionBaseURL},
		},
		{
			name: "sandbox environment",
			uri:  "square://?access_token=EAAA123&environment=sandbox",
			want: squareCredentials{accessToken: "EAAA123", baseURL: sandboxBaseURL},
		},
		{
			name: "explicit production environment",
			uri:  "square://?access_token=EAAA123&environment=production",
			want: squareCredentials{accessToken: "EAAA123", baseURL: productionBaseURL},
		},
		{
			name:    "missing access token",
			uri:     "square://?environment=sandbox",
			wantErr: true,
		},
		{
			name:    "invalid environment",
			uri:     "square://?access_token=EAAA123&environment=staging",
			wantErr: true,
		},
		{
			name:    "wrong scheme",
			uri:     "stripe://?access_token=EAAA123",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSupportedTables(t *testing.T) {
	cases := map[string]struct {
		incrementalKey string
		strategy       config.IncrementalStrategy
	}{
		"payments":          {"updated_at", config.StrategyMerge},
		"refunds":           {"updated_at", config.StrategyMerge},
		"orders":            {"updated_at", config.StrategyMerge},
		"customers":         {"updated_at", config.StrategyMerge},
		"catalog_objects":   {"updated_at", config.StrategyMerge},
		"locations":         {"", config.StrategyReplace},
		"team_members":      {"updated_at", config.StrategyMerge},
		"team_member_wages": {"", config.StrategyReplace},
		"shifts":            {"", config.StrategyReplace},
		"inventory":         {"calculated_at", config.StrategyMerge},
		"bank_accounts":     {"", config.StrategyReplace},
		"cash_drawers":      {"", config.StrategyReplace},
		"loyalty":           {"", config.StrategyReplace},
	}

	for name, want := range cases {
		cfg, ok := supportedTables[name]
		if !ok {
			t.Fatalf("expected table %q to be supported", name)
		}
		if cfg.incrementalKey != want.incrementalKey {
			t.Errorf("%s incremental key = %q, want %q", name, cfg.incrementalKey, want.incrementalKey)
		}
		if cfg.strategy != want.strategy {
			t.Errorf("%s strategy = %q, want %q", name, cfg.strategy, want.strategy)
		}
	}
}

// TestAllTablesHaveReader guards against a table being registered without a
// reader, which would nil-panic when GetTable's ReadFn runs.
func TestAllTablesHaveReader(t *testing.T) {
	for name, cfg := range supportedTables {
		if cfg.read == nil {
			t.Errorf("table %q has no reader", name)
		}
	}
}

func TestIsValidTable(t *testing.T) {
	for name := range supportedTables {
		if !isValidTable(name) {
			t.Errorf("expected %q to be a valid table", name)
		}
	}
	for _, name := range []string{"", "Payments", "items", "unknown", "payment"} {
		if isValidTable(name) {
			t.Errorf("expected %q to be invalid", name)
		}
	}
}

func TestFilterItemsByInterval(t *testing.T) {
	mk := func(ts string) map[string]interface{} { return map[string]interface{}{"updated_at": ts, "id": ts} }
	items := []map[string]interface{}{
		mk("2026-06-29T07:34:05.815Z"),
		mk("2026-06-29T07:34:15.204Z"),
		mk("2026-06-29T08:00:00Z"),
		{"updated_at": "", "id": "no-ts"},    // unparseable → kept
		{"id": "missing-ts"},                 // missing → kept
		{"updated_at": "garbage", "id": "g"}, // garbage → kept
	}
	start := time.Date(2026, 6, 29, 7, 34, 10, 0, time.UTC)
	end := time.Date(2026, 6, 29, 7, 34, 30, 0, time.UTC)
	got := filterItemsByInterval(items, "updated_at", &start, &end)
	if len(got) != 4 {
		t.Fatalf("expected 4 items, got %d: %v", len(got), got)
	}
	if got[0]["id"] != "2026-06-29T07:34:15.204Z" {
		t.Errorf("first kept item = %v, want the 07:34:15 record", got[0]["id"])
	}
}

func TestInjectFieldIfMissing(t *testing.T) {
	items := []map[string]interface{}{
		{"id": "a"},                            // missing → injected
		{"id": "b", "location_id": "existing"}, // present → preserved
		{"id": "c", "location_id": ""},         // empty string IS present → preserved
	}
	injectFieldIfMissing(items, "location_id", "LOC1")

	if got := items[0]["location_id"]; got != "LOC1" {
		t.Errorf("row 0 location_id = %v, want LOC1", got)
	}
	if got := items[1]["location_id"]; got != "existing" {
		t.Errorf("row 1 location_id = %v, want existing (must not override)", got)
	}
	if got := items[2]["location_id"]; got != "" {
		t.Errorf("row 2 location_id = %v, want \"\" (empty string is present)", got)
	}
}

func TestParseTimestamp(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{"2026-06-29T07:34:15.204Z", true},
		{"2026-06-29T07:34:15Z", true},
		{"", false},
		{"not a date", false},
	}
	for _, c := range cases {
		_, ok := parseTimestamp(c.in)
		if ok != c.ok {
			t.Errorf("parseTimestamp(%q) ok=%v, want %v", c.in, ok, c.ok)
		}
	}
	if _, ok := parseTimestamp(42); ok {
		t.Error("parseTimestamp(42) should be false (non-string)")
	}
}

// TestJsonUseNumber verifies large integer IDs survive decoding without float64
// precision loss (Square IDs and amounts can exceed 2^53).
func TestJsonUseNumber(t *testing.T) {
	body := []byte(`{"payments":[{"id":"p1","amount":92233720368547758}],"cursor":""}`)
	items, _, err := decodeListResponse(body, "payments")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(items))
	}
	num, ok := items[0]["amount"].(json.Number)
	if !ok {
		t.Fatalf("amount = %T, want json.Number", items[0]["amount"])
	}
	if num.String() != "92233720368547758" {
		t.Errorf("amount = %s, want 92233720368547758", num.String())
	}

	if _, _, err := decodeListResponse([]byte(`{not json`), "payments"); err == nil {
		t.Error("expected error for invalid JSON, got nil")
	}
}

func TestDecodeListResponse(t *testing.T) {
	body := []byte(`{
		"payments": [
			{"id": "p1", "amount_money": {"amount": 100, "currency": "USD"}},
			{"id": "p2", "amount_money": {"amount": 250, "currency": "USD"}}
		],
		"cursor": "NEXT"
	}`)

	items, cursor, err := decodeListResponse(body, "payments")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cursor != "NEXT" {
		t.Errorf("cursor = %q, want NEXT", cursor)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if items[0]["id"] != "p1" {
		t.Errorf("first item id = %v, want p1", items[0]["id"])
	}
}

func TestDecodeListResponseEmpty(t *testing.T) {
	items, cursor, err := decodeListResponse([]byte(`{}`), "payments")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cursor != "" {
		t.Errorf("cursor = %q, want empty", cursor)
	}
	if len(items) != 0 {
		t.Errorf("expected 0 items, got %d", len(items))
	}
}

func TestSquareByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := make([]map[string]interface{}, 0, 50)
		for i := 0; i < 50; i++ {
			rows = append(rows, map[string]interface{}{"id": i, "name": wide})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"locations": rows})
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		s := &SquareSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
		results, err := s.read(context.Background(), "locations", source.ReadOptions{MaxBatchBytes: max})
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

// TestPaymentsAndRefundsReadRowsOlderThanOneYear runs against a server that applies
// Square's documented default for begin_time: one year ago, compared with created_at.
func TestPaymentsAndRefundsReadRowsOlderThanOneYear(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	rows := []struct {
		id               string
		created, updated time.Time
	}{
		{"old", now.AddDate(-3, 0, 0), now.AddDate(-3, 0, 0)},
		{"old-updated-recently", now.AddDate(-3, 0, 0), now.AddDate(0, 0, -2)},
		{"recent", now.AddDate(0, 0, -20), now.AddDate(0, 0, -20)},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound := func(name string, def time.Time) time.Time {
			raw := r.URL.Query().Get(name)
			if raw == "" {
				return def
			}
			ts, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				t.Errorf("%s = %q is not RFC 3339", name, raw)
			}
			return ts
		}
		createdFrom := bound("begin_time", now.AddDate(-1, 0, 0))
		updatedFrom := bound("updated_at_begin_time", time.Time{})
		updatedTo := bound("updated_at_end_time", now)

		items := []map[string]interface{}{}
		for _, row := range rows {
			if row.created.Before(createdFrom) || row.updated.Before(updatedFrom) || row.updated.After(updatedTo) {
				continue
			}
			items = append(items, map[string]interface{}{"id": row.id})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{strings.TrimPrefix(r.URL.Path, "/v2/"): items})
	}))
	defer srv.Close()

	weekAgo := now.AddDate(0, 0, -7)
	tests := []struct {
		name       string
		start, end *time.Time
		want       string
	}{
		{"no interval", nil, nil, "old,old-updated-recently,recent"},
		{"interval start", &weekAgo, nil, "old-updated-recently"},
		{"interval end", nil, &weekAgo, "old,recent"},
		{"interval start and end", &weekAgo, &now, "old-updated-recently"},
	}

	for _, table := range []string{"payments", "refunds"} {
		for _, tt := range tests {
			t.Run(table+"/"+tt.name, func(t *testing.T) {
				s := &SquareSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
				results, err := s.read(context.Background(), table, source.ReadOptions{IntervalStart: tt.start, IntervalEnd: tt.end})
				if err != nil {
					t.Fatal(err)
				}
				var ids []string
				for res := range results {
					if res.Err != nil {
						t.Fatal(res.Err)
					}
					col := res.Batch.Column(0).(array.ExtensionArray).Storage()
					for i := 0; i < col.Len(); i++ {
						ids = append(ids, strings.Trim(col.ValueStr(i), `"`))
					}
					res.Batch.Release()
				}
				if got := strings.Join(ids, ","); got != tt.want {
					t.Errorf("read %q, want %q", got, tt.want)
				}
			})
		}
	}
}
