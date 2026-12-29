package quickbooks

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name      string
		uri       string
		want      quickbooksCredentials
		wantErr   bool
		errSubstr string
	}{
		{
			name: "valid URI with refresh token",
			uri:  "quickbooks://?company_id=123&client_id=cid&client_secret=csec&refresh_token=rt123",
			want: quickbooksCredentials{
				companyID:    "123",
				clientID:     "cid",
				clientSecret: "csec",
				refreshToken: "rt123",
				environment:  "production",
			},
		},
		{
			name: "valid URI with access token",
			uri:  "quickbooks://?company_id=123&client_id=cid&client_secret=csec&access_token=at123",
			want: quickbooksCredentials{
				companyID:    "123",
				clientID:     "cid",
				clientSecret: "csec",
				accessToken:  "at123",
				environment:  "production",
			},
		},
		{
			name: "sandbox environment",
			uri:  "quickbooks://?company_id=123&client_id=cid&client_secret=csec&refresh_token=rt&environment=sandbox",
			want: quickbooksCredentials{
				companyID:    "123",
				clientID:     "cid",
				clientSecret: "csec",
				refreshToken: "rt",
				environment:  "sandbox",
			},
		},
		{
			name: "with minor version",
			uri:  "quickbooks://?company_id=123&client_id=cid&client_secret=csec&refresh_token=rt&minor_version=65",
			want: quickbooksCredentials{
				companyID:    "123",
				clientID:     "cid",
				clientSecret: "csec",
				refreshToken: "rt",
				environment:  "production",
				minorVersion: "65",
			},
		},
		{
			name:      "missing company_id",
			uri:       "quickbooks://?client_id=cid&client_secret=csec&refresh_token=rt",
			wantErr:   true,
			errSubstr: "company_id is required",
		},
		{
			name:      "missing client_id",
			uri:       "quickbooks://?company_id=123&client_secret=csec&refresh_token=rt",
			wantErr:   true,
			errSubstr: "client_id is required",
		},
		{
			name:      "missing client_secret",
			uri:       "quickbooks://?company_id=123&client_id=cid&refresh_token=rt",
			wantErr:   true,
			errSubstr: "client_secret is required",
		},
		{
			name:      "missing both tokens",
			uri:       "quickbooks://?company_id=123&client_id=cid&client_secret=csec",
			wantErr:   true,
			errSubstr: "either refresh_token or access_token is required",
		},
		{
			name:      "wrong scheme",
			uri:       "http://?company_id=123&client_id=cid&client_secret=csec&refresh_token=rt",
			wantErr:   true,
			errSubstr: "must start with quickbooks://",
		},
		{
			name:      "invalid environment",
			uri:       "quickbooks://?company_id=123&client_id=cid&client_secret=csec&refresh_token=rt&environment=staging",
			wantErr:   true,
			errSubstr: "environment must be 'production' or 'sandbox'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if tt.wantErr {
				require.Error(t, err)
				if tt.errSubstr != "" {
					assert.Contains(t, err.Error(), tt.errSubstr)
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want.companyID, got.companyID)
			assert.Equal(t, tt.want.clientID, got.clientID)
			assert.Equal(t, tt.want.clientSecret, got.clientSecret)
			assert.Equal(t, tt.want.refreshToken, got.refreshToken)
			assert.Equal(t, tt.want.accessToken, got.accessToken)
			assert.Equal(t, tt.want.environment, got.environment)
			assert.Equal(t, tt.want.minorVersion, got.minorVersion)
		})
	}
}

func TestIsValidTable(t *testing.T) {
	for _, table := range supportedTables {
		assert.True(t, isValidTable(table), "expected %s to be valid", table)
	}

	assert.False(t, isValidTable("nonexistent"))
	assert.False(t, isValidTable(""))
	assert.False(t, isValidTable("Customers"))
	assert.False(t, isValidTable("INVOICES"))
}

func TestReadQueriesMappedObject(t *testing.T) {
	// Object names are spelled out here rather than read from tableMapping so a
	// wrong mapping fails instead of being asserted against itself.
	wantObjects := map[string]string{
		"customers":       "Customer",
		"invoices":        "Invoice",
		"accounts":        "Account",
		"vendors":         "Vendor",
		"payments":        "Payment",
		"purchases":       "Purchase",
		"bills":           "Bill",
		"credit_memos":    "CreditMemo",
		"sales_receipts":  "SalesReceipt",
		"refund_receipts": "RefundReceipt",
		"journal_entries": "JournalEntry",
		"deposits":        "Deposit",
		"bill_payments":   "BillPayment",
		"items":           "Item",
	}
	require.ElementsMatch(t, supportedTables, slices.Collect(maps.Keys(wantObjects)))

	for _, table := range supportedTables {
		t.Run(table, func(t *testing.T) {
			object := wantObjects[table]
			require.Equal(t, object, tableMapping[table], "%s maps to the wrong QuickBooks object", table)

			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.Query().Get("query")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"QueryResponse": map[string]any{
						object: []map[string]any{{"Id": "1", "MetaData": map[string]any{"LastUpdatedTime": "2025-06-15T10:30:00-08:00"}}},
					},
				})
			}))
			defer srv.Close()

			s := &QuickBooksSource{companyID: "1", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
			results, err := s.read(context.Background(), table, source.ReadOptions{})
			require.NoError(t, err)

			var rows int64
			for res := range results {
				require.NoError(t, res.Err)
				rows += res.Batch.NumRows()
				res.Batch.Release()
			}

			assert.Equal(t, int64(1), rows)
			assert.Contains(t, gotQuery, "SELECT * FROM "+object+" ")
		})
	}
}

// fakeQuickBooks answers the query endpoint the way Intuit documents it: rows
// are filtered on MetaData.LastUpdatedTime, then cut to STARTPOSITION/MAXRESULTS.
func fakeQuickBooks(t *testing.T, company map[string][]map[string]any, queries *[]string) *QuickBooksSource {
	t.Helper()
	queryRe := regexp.MustCompile(`^SELECT \* FROM (\w+)(?: WHERE (.+))? ORDERBY MetaData\.LastUpdatedTime ASC STARTPOSITION (\d+) MAXRESULTS (\d+)$`)
	condRe := regexp.MustCompile(`^MetaData\.LastUpdatedTime (>=|<) '([^']+)'$`)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("query")
		*queries = append(*queries, query)
		m := queryRe.FindStringSubmatch(query)
		if m == nil {
			http.Error(w, "unparseable query: "+query, http.StatusBadRequest)
			return
		}

		var matched []map[string]any
		for _, row := range company[m[1]] {
			updated, _ := time.Parse(time.RFC3339, row["MetaData"].(map[string]any)["LastUpdatedTime"].(string))
			keep := true
			for _, cond := range strings.Split(m[2], " AND ") {
				if cond == "" {
					continue
				}
				c := condRe.FindStringSubmatch(cond)
				if c == nil {
					http.Error(w, "unparseable condition: "+cond, http.StatusBadRequest)
					return
				}
				bound, err := time.Parse(time.RFC3339, c[2])
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				keep = keep && updated.Before(bound) == (c[1] == "<")
			}
			if keep {
				matched = append(matched, row)
			}
		}

		start, _ := strconv.Atoi(m[3])
		limit, _ := strconv.Atoi(m[4])
		from := min(start-1, len(matched))
		page := matched[from:min(from+limit, len(matched))]
		response := map[string]any{}
		if len(page) > 0 {
			response[m[1]] = page
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"QueryResponse": response})
	}))
	t.Cleanup(srv.Close)

	return &QuickBooksSource{companyID: "1", client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
}

func readTable(t *testing.T, s *QuickBooksSource, name string, opts source.ReadOptions) []map[string]any {
	t.Helper()
	table, err := s.GetTable(context.Background(), source.TableRequest{Name: name})
	require.NoError(t, err)
	assert.Equal(t, []string{"id"}, table.PrimaryKeys())
	assert.Equal(t, "lastupdatedtime", table.IncrementalKey())
	assert.Equal(t, config.StrategyMerge, table.Strategy())

	results, err := table.Read(context.Background(), opts)
	require.NoError(t, err)
	var rows []map[string]any
	for res := range results {
		require.NoError(t, res.Err)
		raw, err := res.Batch.MarshalJSON()
		require.NoError(t, err)
		var batch []map[string]any
		require.NoError(t, json.Unmarshal(raw, &batch))
		// Columns without a known type hold each value as JSON text.
		for _, row := range batch {
			for col, v := range row {
				if text, ok := v.(string); ok {
					var decoded any
					require.NoError(t, json.Unmarshal([]byte(text), &decoded), "column %s", col)
					row[col] = decoded
				}
			}
		}
		rows = append(rows, batch...)
		res.Batch.Release()
	}
	return rows
}

func quickBooksRow(id, updated string, total float64) map[string]any {
	return map[string]any{"Id": id, "TotalAmt": total, "MetaData": map[string]any{"LastUpdatedTime": updated}}
}

func TestReadRevenueTables(t *testing.T) {
	for table, object := range map[string]string{
		"credit_memos":    "CreditMemo",
		"sales_receipts":  "SalesReceipt",
		"refund_receipts": "RefundReceipt",
		"journal_entries": "JournalEntry",
		"deposits":        "Deposit",
		"bill_payments":   "BillPayment",
		"items":           "Item",
	} {
		t.Run(table+" pagination", func(t *testing.T) {
			var rows []map[string]any
			for i := 1; i <= 1001; i++ {
				rows = append(rows, quickBooksRow(strconv.Itoa(i), "2025-06-15T10:30:00-08:00", 1))
			}
			var queries []string
			s := fakeQuickBooks(t, map[string][]map[string]any{object: rows}, &queries)

			ids := map[any]bool{}
			for _, row := range readTable(t, s, table, source.ReadOptions{}) {
				ids[row["id"]] = true
			}

			assert.Len(t, ids, 1001)
			assert.True(t, ids["1001"], "the row on the second page is missing")
			require.Len(t, queries, 2)
			assert.Contains(t, queries[1], "STARTPOSITION 1001 ")
		})

		t.Run(table+" incremental", func(t *testing.T) {
			// The window is June in UTC. Row 2 is 2025-06-01T00:00:00Z and row 4 is
			// 2025-07-01T00:00:00Z, both written with the offset QuickBooks returns.
			var queries []string
			s := fakeQuickBooks(t, map[string][]map[string]any{object: {
				quickBooksRow("1", "2025-05-31T16:59:59-07:00", 1),
				quickBooksRow("2", "2025-05-31T17:00:00-07:00", 1),
				quickBooksRow("3", "2025-06-15T10:30:00-07:00", 1),
				quickBooksRow("4", "2025-06-30T17:00:00-07:00", 1),
			}}, &queries)
			start := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
			end := time.Date(2025, 7, 1, 0, 0, 0, 0, time.UTC)

			var ids []any
			for _, row := range readTable(t, s, table, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end}) {
				ids = append(ids, row["id"])
				assert.NotNil(t, row["lastupdatedtime"])
			}

			assert.Equal(t, []any{"2", "3"}, ids)
		})
	}
}

func TestNetRevenueFromRevenueTables(t *testing.T) {
	const updated = "2025-06-15T10:30:00-07:00"
	var queries []string
	s := fakeQuickBooks(t, map[string][]map[string]any{
		"Invoice":       {quickBooksRow("1", updated, 6000), quickBooksRow("2", updated, 4000)},
		"SalesReceipt":  {quickBooksRow("3", updated, 3000)},
		"CreditMemo":    {quickBooksRow("4", updated, 1500)},
		"RefundReceipt": {quickBooksRow("5", updated, 500)},
	}, &queries)

	sum := func(table string) float64 {
		var total float64
		for _, row := range readTable(t, s, table, source.ReadOptions{}) {
			total += row["TotalAmt"].(float64)
		}
		return total
	}

	// 10,000 + 3,000 - 1,500 - 500
	assert.InDelta(t, 11000, sum("invoices")+sum("sales_receipts")-sum("credit_memos")-sum("refund_receipts"), 0.001)
}

func TestBuildQuery(t *testing.T) {
	t.Run("no filters", func(t *testing.T) {
		q := buildQuery("Customer", 1, source.ReadOptions{})
		assert.Equal(t, "SELECT * FROM Customer ORDERBY MetaData.LastUpdatedTime ASC STARTPOSITION 1 MAXRESULTS 1000", q)
	})

	t.Run("with interval start", func(t *testing.T) {
		start := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		q := buildQuery("Invoice", 1, source.ReadOptions{IntervalStart: &start})
		assert.Contains(t, q, "WHERE MetaData.LastUpdatedTime >= '2025-06-01T00:00:00+00:00'")
		assert.Contains(t, q, "ORDERBY MetaData.LastUpdatedTime ASC")
	})

	t.Run("with both intervals", func(t *testing.T) {
		start := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2025, 12, 31, 23, 59, 59, 0, time.UTC)
		q := buildQuery("Account", 1, source.ReadOptions{IntervalStart: &start, IntervalEnd: &end})
		assert.Contains(t, q, "MetaData.LastUpdatedTime >= '2025-01-01T00:00:00+00:00'")
		assert.Contains(t, q, "MetaData.LastUpdatedTime < '2025-12-31T23:59:59+00:00'")
		assert.Contains(t, q, " AND ")
	})

	t.Run("custom start position", func(t *testing.T) {
		q := buildQuery("Vendor", 1001, source.ReadOptions{})
		assert.Contains(t, q, "STARTPOSITION 1001 MAXRESULTS 1000")
	})
}

func TestNormalizeItem(t *testing.T) {
	t.Run("extracts lastupdatedtime and renames Id", func(t *testing.T) {
		item := map[string]any{
			"Id":   "42",
			"Name": "Test Customer",
			"MetaData": map[string]any{
				"CreateTime":      "2025-01-01T00:00:00-08:00",
				"LastUpdatedTime": "2025-06-15T10:30:00-08:00",
			},
		}

		result := normalizeItem(item)
		assert.Equal(t, "42", result["id"])
		assert.Equal(t, "2025-06-15T10:30:00-08:00", result["lastupdatedtime"])
		assert.Nil(t, result["Id"])
		assert.NotNil(t, result["MetaData"])
	})

	t.Run("handles missing MetaData", func(t *testing.T) {
		item := map[string]any{
			"Id":   "1",
			"Name": "No MetaData",
		}

		result := normalizeItem(item)
		assert.Equal(t, "1", result["id"])
		assert.Nil(t, result["lastupdatedtime"])
	})

	t.Run("handles missing Id", func(t *testing.T) {
		item := map[string]any{
			"Name": "No Id",
			"MetaData": map[string]any{
				"LastUpdatedTime": "2025-01-01T00:00:00-08:00",
			},
		}

		result := normalizeItem(item)
		assert.Nil(t, result["id"])
		assert.Equal(t, "2025-01-01T00:00:00-08:00", result["lastupdatedtime"])
	})
}

func TestJsonUseNumber(t *testing.T) {
	t.Run("preserves large integers", func(t *testing.T) {
		data := []byte(`{"id": 2033513821949367296, "name": "test"}`)
		var result map[string]any
		err := jsonUseNumber(data, &result)
		require.NoError(t, err)

		id, ok := result["id"].(json.Number)
		require.True(t, ok, "id should be json.Number, got %T", result["id"])
		assert.Equal(t, "2033513821949367296", id.String())

		i, err := id.Int64()
		require.NoError(t, err)
		assert.Equal(t, int64(2033513821949367296), i)
	})

	t.Run("preserves floats", func(t *testing.T) {
		data := []byte(`{"amount": 1234.56}`)
		var result map[string]any
		err := jsonUseNumber(data, &result)
		require.NoError(t, err)

		amount, ok := result["amount"].(json.Number)
		require.True(t, ok)
		f, err := amount.Float64()
		require.NoError(t, err)
		assert.InDelta(t, 1234.56, f, 0.001)
	})

	t.Run("invalid json returns error", func(t *testing.T) {
		data := []byte(`{invalid}`)
		var result map[string]any
		err := jsonUseNumber(data, &result)
		require.Error(t, err)
	})
}

func TestQuickBooksByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		rows := []map[string]interface{}{}
		if calls == 1 {
			for i := 0; i < 50; i++ {
				rows = append(rows, map[string]interface{}{"Id": i, "name": wide})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"QueryResponse": map[string]interface{}{"Customer": rows},
		})
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		calls = 0
		s := &QuickBooksSource{
			companyID: "1",
			client:    httpclient.New(httpclient.WithBaseURL(srv.URL)),
		}
		results, err := s.read(context.Background(), "customers", source.ReadOptions{MaxBatchBytes: max})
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
