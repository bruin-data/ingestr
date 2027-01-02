package unirate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConnect(t *testing.T) {
	s := New()
	require.Error(t, s.Connect(context.Background(), "frankfurter://"))
	err := s.Connect(context.Background(), "unirate://")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api_key")
	require.NoError(t, s.Connect(context.Background(), "unirate://?api_key=abc"))
	require.NoError(t, s.Close(context.Background()))
}

func TestParseTableName(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantTable string
		wantBase  string
		wantErr   bool
	}{
		{name: "currencies", in: "currencies", wantTable: "currencies"},
		{name: "vat", in: "vat_rates", wantTable: "vat_rates"},
		{name: "rates default base", in: "exchange_rates", wantTable: "exchange_rates", wantBase: "USD"},
		{name: "rates with base", in: "exchange_rates:EUR", wantTable: "exchange_rates", wantBase: "EUR"},
		{name: "base is uppercased", in: "exchange_rates: gbp ", wantTable: "exchange_rates", wantBase: "GBP"},
		{name: "crypto base", in: "exchange_rates:USDT", wantTable: "exchange_rates", wantBase: "USDT"},
		{name: "empty base", in: "exchange_rates:", wantErr: true},
		{name: "base with query characters", in: "exchange_rates:USD&to=EUR", wantErr: true},
		{name: "param on currencies", in: "currencies:USD", wantErr: true},
		{name: "unknown table", in: "historical_rates", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table, base, err := parseTableName(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantTable, table)
			assert.Equal(t, tt.wantBase, base)
		})
	}
}

func newTestSource(t *testing.T, handler http.HandlerFunc) *Source {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	s := New()
	s.now = func() time.Time { return time.Date(2026, 12, 24, 23, 30, 0, 0, time.FixedZone("x", -5*3600)) }
	s.client = ingestrhttp.New(
		ingestrhttp.WithBaseURL(server.URL+"/"),
		ingestrhttp.WithAuth(ingestrhttp.NewAPIKeyAuth("api_key", "test-key", false)),
		ingestrhttp.WithDisableRetry(),
	)
	t.Cleanup(func() { _ = s.client.Close() })
	return s
}

type readResult struct {
	rows   int64
	values map[string][]string
}

func readAll(t *testing.T, s *Source, table string) (readResult, error) {
	t.Helper()
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: table})
	require.NoError(t, err)

	results, err := tbl.Read(context.Background(), source.ReadOptions{})
	require.NoError(t, err)

	out := readResult{values: map[string][]string{}}
	var readErr error
	for res := range results {
		if res.Err != nil {
			readErr = res.Err
			continue
		}
		out.rows += res.Batch.NumRows()
		for i, f := range res.Batch.Schema().Fields() {
			col := res.Batch.Column(i)
			for r := 0; r < col.Len(); r++ {
				out.values[f.Name] = append(out.values[f.Name], col.ValueStr(r))
			}
		}
		res.Batch.Release()
	}
	return out, readErr
}

func TestReadExchangeRates(t *testing.T) {
	var gotPath, gotFrom, gotKey string
	s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotFrom = r.URL.Query().Get("from")
		gotKey = r.URL.Query().Get("api_key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"amount":1.0,"base":"EUR","rates":{"USD":1.17,"GBP":"0.87","BTC":0.0000112,"BAD":null}}`))
	})

	res, err := readAll(t, s, "exchange_rates:eur")
	require.NoError(t, err)
	assert.Equal(t, "/api/rates", gotPath)
	assert.Equal(t, "EUR", gotFrom)
	assert.Equal(t, "test-key", gotKey)
	assert.Equal(t, int64(3), res.rows, "rates that are not numbers are skipped")
	assert.Equal(t, []string{"BTC", "GBP", "USD"}, res.values["quote"])
	assert.Equal(t, []string{"EUR", "EUR", "EUR"}, res.values["base"])
	assert.Equal(t, "2026-12-25", res.values["date"][0], "date is the UTC run date")
	assert.Equal(t, "0.87", res.values["rate"][1], "string rates are parsed")
}

func TestReadExchangeRates_DefaultBase(t *testing.T) {
	var gotFrom string
	s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		gotFrom = r.URL.Query().Get("from")
		_, _ = w.Write([]byte(`{"base":"USD","rates":{"EUR":0.85}}`))
	})
	res, err := readAll(t, s, "exchange_rates")
	require.NoError(t, err)
	assert.Equal(t, "USD", gotFrom)
	assert.Equal(t, int64(1), res.rows)
}

func TestReadExchangeRates_Empty(t *testing.T) {
	s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"base":"USD","rates":{}}`))
	})
	_, err := readAll(t, s, "exchange_rates")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no rates")
}

func TestReadCurrencies(t *testing.T) {
	var gotPath string
	s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"currencies":["USD","EUR","BTC","EUR",""]}`))
	})
	res, err := readAll(t, s, "currencies")
	require.NoError(t, err)
	assert.Equal(t, "/api/currencies", gotPath)
	assert.Equal(t, []string{"BTC", "EUR", "USD"}, res.values["code"], "sorted, deduplicated, empty codes dropped")
}

func TestReadVATRates(t *testing.T) {
	var gotPath string
	s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"date":"2026-01-22","vat_rates":{
			"FI":{"country_code":"FI","country_name":"Finland","vat_rate":25.5},
			"DE":{"country_code":"DE","country_name":"Germany","vat_rate":19.0},
			"XX":{"country_code":"XX","country_name":"Broken","vat_rate":null}
		}}`))
	})
	res, err := readAll(t, s, "vat_rates")
	require.NoError(t, err)
	assert.Equal(t, "/api/vat/rates", gotPath)
	assert.Equal(t, int64(2), res.rows)
	assert.Equal(t, []string{"DE", "FI"}, res.values["country_code"])
	assert.Equal(t, []string{"19", "25.5"}, res.values["vat_rate"])
	assert.Equal(t, "2026-01-22", res.values["date"][0])
}

func TestAPIErrors(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"error":"Invalid API key"}`, "rejected the API key"},
		{403, `{"error":"Pro subscription required"}`, "Pro subscription required"},
		{429, `{"error":"Too many requests"}`, "rate limit"},
		{500, `<html>oops</html>`, "status 500"},
	}
	for _, c := range cases {
		s := newTestSource(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		_, err := readAll(t, s, "currencies")
		require.Error(t, err)
		assert.Contains(t, err.Error(), c.want)
		assert.NotContains(t, err.Error(), "test-key", "the API key never appears in errors")
	}
}

func TestReadConnectionErrorRedactsAPIKey(t *testing.T) {
	const apiKey = "secret-key/with+symbols="
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	deadURL := srv.URL
	srv.Close()

	s := New()
	require.NoError(t, s.Connect(context.Background(), "unirate://?"+url.Values{"api_key": {apiKey}}.Encode()))
	defer func() { _ = s.Close(context.Background()) }()
	s.client.Resty().SetBaseURL(deadURL + "/").SetRetryCount(0)

	_, err := readAll(t, s, "currencies")
	require.ErrorContains(t, err, "unirate request to api/currencies failed")
	assert.NotContains(t, err.Error(), apiKey)
	assert.NotContains(t, err.Error(), url.QueryEscape(apiKey))
}

func TestGetTable_Strategies(t *testing.T) {
	s := New()

	cur, err := s.GetTable(context.Background(), source.TableRequest{Name: "currencies"})
	require.NoError(t, err)
	assert.Equal(t, []string{"code"}, cur.PrimaryKeys())
	assert.Equal(t, config.StrategyReplace, cur.Strategy())

	rates, err := s.GetTable(context.Background(), source.TableRequest{Name: "exchange_rates:EUR"})
	require.NoError(t, err)
	assert.Equal(t, []string{"date", "base", "quote"}, rates.PrimaryKeys())
	assert.Equal(t, config.StrategyDeleteInsert, rates.Strategy())
	assert.Equal(t, "date", rates.IncrementalKey())

	vat, err := s.GetTable(context.Background(), source.TableRequest{Name: "vat_rates"})
	require.NoError(t, err)
	assert.Equal(t, config.StrategyReplace, vat.Strategy())
}
