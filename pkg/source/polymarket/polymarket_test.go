package polymarket

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	pm "github.com/bruin-data/ingestr/pkg/source/predictionmarkets"
)

func TestDataAPITables(t *testing.T) {
	const (
		event = `{"proxy_wallet":"0xabc","side":"BUY","token_id":"123","condition_id":"0xdef","size":2.5,"price":0.4,"timestamp":1798640892,` +
			`"title":"Question?","slug":"question","event_slug":"event","outcome":"Yes","outcome_index":0,"name":"n","pseudonym":"p","type":"TRADE","transaction_hash":"0x1"}`
		position = `{"proxy_wallet":"0xabc","token_id":"123","condition_id":"0xdef","current_size":2.5,"total_size":9,"avg_price":0.4,"current_value":2,` +
			`"unrealized_pnl":1,"percent_pnl":100,"realized_pnl":-3,"total_pnl":-2,"title":"Question?","slug":"question","outcome":"Yes"}`
	)

	tests := []struct {
		table   string
		params  url.Values
		request string
		row     string
		want    map[string]interface{}
	}{
		{
			table:   "trades",
			params:  url.Values{"market": {"0xdef"}, "takerOnly": {"false"}},
			request: "/v2/trades?condition=0xdef&limit=100&start=1&takerOnly=false",
			row:     event,
			want:    map[string]interface{}{"asset": "123", "conditionId": "0xdef", "size": 2.5, "transactionHash": "0x1"},
		},
		{
			table:   "positions",
			params:  url.Values{"user": {"0xabc"}, "market": {"0xdef"}},
			request: "/v2/positions?condition=0xdef&limit=100&user=0xabc",
			row:     position,
			want:    map[string]interface{}{"asset": "123", "size": 2.5, "cashPnl": 1.0},
		},
		{
			table:   "closed_positions",
			params:  url.Values{"user": {"0xabc"}},
			request: "/v2/positions?limit=100&status=CLOSED&user=0xabc",
			row:     position,
			want:    map[string]interface{}{"asset": "123", "realizedPnl": -3.0},
		},
		{
			table:   "activity",
			params:  url.Values{"user": {"0xabc"}, "type": {"TRADE"}},
			request: "/v2/activity?limit=100&start=1&type=TRADE&user=0xabc",
			row:     event,
			want:    map[string]interface{}{"asset": "123", "type": "TRADE", "transactionHash": "0x1"},
		},
		{
			table:   "price_history",
			params:  url.Values{"market": {"123"}, "interval": {"1d"}, "bucket_seconds": {"3600"}},
			request: "/v2/prices-history?bucket_seconds=3600&interval=1d&token_id=123",
			row:     `{"timestamp":1798640892,"price":0.4,"resolution_seconds":3600}`,
			want:    map[string]interface{}{"t": 1798640892.0, "p": 0.4},
		},
	}

	for _, tt := range tests {
		t.Run(tt.table, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				query := r.URL.Query()
				next := `"page2"`
				if query.Get("cursor") == "page2" {
					next = "null"
				}
				query.Del("cursor")
				if got := r.URL.Path + "?" + query.Encode(); got != tt.request {
					http.Error(w, "unexpected request "+got, http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprintf(w, `{"data":[%s],"pagination":{"next_cursor":%s}}`, tt.row, next)
			}))
			defer server.Close()

			api := &pm.JSONAPISource{
				Params:  tt.params,
				Clients: map[string]*ingestrhttp.Client{dataURL: pm.NewClient(server.URL, 0, 0)},
			}
			defer func() { _ = api.Close(context.Background()) }()

			spec := tables()[tt.table]
			rows, err := api.FetchRows(context.Background(), spec, source.ReadOptions{})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(rows) != 2 {
				t.Fatalf("got %d rows, want 2", len(rows))
			}
			for _, col := range spec.Columns {
				if rows[1][col.Name] == nil {
					t.Errorf("column %s is empty", col.Name)
				}
			}
			for name, want := range tt.want {
				if got := rows[1][name]; got != want {
					t.Errorf("%s = %v, want %v", name, got, want)
				}
			}
		})
	}
}

func TestFidelityIsSentInSeconds(t *testing.T) {
	s := NewSource()
	if err := s.Connect(context.Background(), "polymarket://?market=123&fidelity=60"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer func() { _ = s.Close(context.Background()) }()

	if got := s.api.Params.Get("bucket_seconds"); got != "3600" {
		t.Errorf("bucket_seconds = %q, want 3600", got)
	}
	if err := NewSource().Connect(context.Background(), "polymarket://?fidelity=1h"); err == nil {
		t.Error("expected an error for a fidelity that is not a number")
	}
}
