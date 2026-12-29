package trino

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/bruin-data/ingestr/pkg/destination"
)

type recordedTrinoRequest struct {
	method        string
	path          string
	transactionID string
	timeZone      string
	body          string
}

func TestDeleteInsertTransactional(t *testing.T) {
	tests := []struct {
		name          string
		failInsert    bool
		cancelInsert  bool
		keyType       string
		intervalStart interface{}
		intervalEnd   interface{}
		primaryKeys   []string
		wantDelete    string
		wantSelect    string
	}{
		{name: "commit"},
		{name: "rollback after insert failure", failInsert: true},
		{name: "rollback after cancellation", cancelInsert: true},
		{
			name: "without primary keys", primaryKeys: []string{},
			wantSelect: `SELECT "id", "updated_at", "value" FROM "hive"."stage"."events"`,
		},
		{
			name: "composite primary keys", primaryKeys: []string{"id", "value"},
			wantSelect: `SELECT "id", "updated_at", "value" FROM (SELECT "id", "updated_at", "value", ROW_NUMBER() OVER (PARTITION BY "id", "value" ORDER BY "updated_at" DESC) AS __bruin_dedup_rn FROM "hive"."stage"."events") AS _numbered WHERE __bruin_dedup_rn = 1`,
		},
		{
			name:          "date incremental key",
			keyType:       "date",
			intervalStart: "2024-01-01",
			intervalEnd:   "2024-01-02",
			wantDelete:    `DELETE FROM "hive"."prod"."events" WHERE "updated_at" >= DATE '2024-01-01' AND "updated_at" <= DATE '2024-01-02'`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callCtx := t.Context()
			cancelQuery := func() {}
			if tt.cancelInsert {
				callCtx, cancelQuery = context.WithCancel(callCtx)
			}
			defer cancelQuery()

			var (
				mu       sync.Mutex
				requests []recordedTrinoRequest
				server   *httptest.Server
			)
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				keyType := tt.keyType
				if keyType == "" {
					keyType = "bigint"
				}
				varchar := func(name string) string {
					return fmt.Sprintf(`{"name":%q,"type":"varchar","typeSignature":{"rawType":"varchar","arguments":[]}}`, name)
				}
				switch {
				case strings.Contains(string(body), "information_schema.columns"):
					_, _ = fmt.Fprintf(w, `{"id":"columns","nextUri":%q,"stats":{"state":"QUEUED"}}`, server.URL+"/columns")
					return
				case r.URL.Path == "/columns":
					_, _ = fmt.Fprintf(w, `{"id":"columns","stats":{"state":"FINISHED"},"columns":[%s,%s,%s],"data":[["updated_at",%q,"YES"]]}`,
						varchar("column_name"), varchar("data_type"), varchar("is_nullable"), keyType)
					return
				case strings.Contains(string(body), "system.metadata.catalogs"):
					_, _ = fmt.Fprintf(w, `{"id":"connector","nextUri":%q,"stats":{"state":"QUEUED"}}`, server.URL+"/connector")
					return
				case r.URL.Path == "/connector":
					_, _ = fmt.Fprintf(w, `{"id":"connector","stats":{"state":"FINISHED"},"columns":[%s],"data":[["hive"]]}`, varchar("connector_name"))
					return
				case strings.HasPrefix(string(body), "EXPLAIN MERGE"):
					_, _ = io.WriteString(w, `{"id":"explain","stats":{"state":"FAILED"},"error":{"message":"Modifying Hive table rows is only supported for transactional tables","errorName":"NOT_SUPPORTED","errorType":"USER_ERROR"}}`)
					return
				}
				mu.Lock()
				requestIndex := len(requests)
				requests = append(requests, recordedTrinoRequest{
					method:        r.Method,
					path:          r.URL.Path,
					transactionID: r.Header.Get(transactionIDHeader),
					timeZone:      r.Header.Get(timeZoneHeader),
					body:          string(body),
				})
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch requestIndex {
				case 0:
					_, _ = fmt.Fprintf(w, `{"id":"start","nextUri":%q,"stats":{"state":"QUEUED"}}`, server.URL+"/start/1")
				case 1:
					w.Header().Set(startedTransactionIDHeader, "tx-123")
					_, _ = io.WriteString(w, `{"id":"start","stats":{"state":"FINISHED"},"updateType":"START TRANSACTION"}`)
				case 2:
					_, _ = io.WriteString(w, `{"id":"delete","stats":{"state":"FINISHED"},"updateType":"DELETE","updateCount":2}`)
				case 3:
					if tt.cancelInsert {
						cancelQuery()
						<-r.Context().Done()
						return
					}
					if tt.failInsert {
						_, _ = io.WriteString(w, `{"id":"insert","stats":{"state":"FAILED"},"error":{"message":"insert failed","errorName":"GENERIC_INTERNAL_ERROR","errorType":"INTERNAL_ERROR"}}`)
						return
					}
					_, _ = io.WriteString(w, `{"id":"insert","stats":{"state":"FINISHED"},"updateType":"INSERT","updateCount":2}`)
				case 4:
					if tt.failInsert || tt.cancelInsert {
						w.Header().Set(clearTransactionIDHeader, "true")
						_, _ = io.WriteString(w, `{"id":"rollback","stats":{"state":"FINISHED"},"updateType":"ROLLBACK"}`)
						return
					}
					_, _ = fmt.Fprintf(w, `{"id":"commit","nextUri":%q,"stats":{"state":"RUNNING"}}`, server.URL+"/commit/1")
				case 5:
					w.Header().Set(clearTransactionIDHeader, "true")
					_, _ = io.WriteString(w, `{"id":"commit","stats":{"state":"FINISHED"},"updateType":"COMMIT"}`)
				default:
					http.Error(w, "unexpected request", http.StatusInternalServerError)
				}
			}))
			defer server.Close()

			serverURL, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			dest := NewTrinoDestination()
			uri := fmt.Sprintf("trino://user@%s/hive/default?explicitPrepare=false&http_headers=%s", serverURL.Host, url.QueryEscape(`{"X-Trino-Time-Zone":"Asia/Tokyo"}`))
			if err := dest.Connect(t.Context(), uri); err != nil {
				t.Fatalf("Connect() error = %v", err)
			}
			defer func() { _ = dest.Close(t.Context()) }()
			dest.hiveCatalogs = map[string]*hiveTypes{"hive": nil}
			if !dest.SupportsDeleteInsertStrategy() {
				t.Fatal("SupportsDeleteInsertStrategy() = false, want true")
			}

			intervalStart, intervalEnd := interface{}(10), interface{}(20)
			if tt.intervalStart != nil {
				intervalStart, intervalEnd = tt.intervalStart, tt.intervalEnd
			}
			primaryKeys := tt.primaryKeys
			if primaryKeys == nil {
				primaryKeys = []string{"id"}
			}
			err = dest.DeleteInsertTable(callCtx, destination.DeleteInsertOptions{
				StagingTable:   "stage.events",
				TargetTable:    "prod.events",
				IncrementalKey: "updated_at",
				IntervalStart:  intervalStart,
				IntervalEnd:    intervalEnd,
				Columns:        []string{"id", "updated_at", "value"},
				PrimaryKeys:    primaryKeys,
			})
			if tt.cancelInsert {
				if err == nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("DeleteInsertTable() error = %v, want context cancellation", err)
				}
			} else if tt.failInsert {
				if err == nil || !strings.Contains(err.Error(), "failed to insert records") {
					t.Fatalf("DeleteInsertTable() error = %v, want insert failure", err)
				}
			} else if err != nil {
				t.Fatalf("DeleteInsertTable() error = %v", err)
			}

			mu.Lock()
			got := append([]recordedTrinoRequest(nil), requests...)
			mu.Unlock()
			wantCount := 6
			if tt.failInsert || tt.cancelInsert {
				wantCount = 5
			}
			if len(got) != wantCount {
				t.Fatalf("request count = %d, want %d: %+v", len(got), wantCount, got)
			}
			for i, request := range got {
				wantTransactionID := "tx-123"
				if i < 2 {
					wantTransactionID = noTransactionID
				}
				if request.transactionID != wantTransactionID {
					t.Errorf("request %d transaction ID = %q, want %q", i, request.transactionID, wantTransactionID)
				}
			}
			for i, request := range got {
				if request.timeZone != "UTC" {
					t.Errorf("request %d time zone = %q, want UTC", i, request.timeZone)
				}
			}
			if got[0].method != http.MethodPost || got[0].body != "START TRANSACTION READ WRITE" {
				t.Errorf("start request = %+v", got[0])
			}
			if got[1].method != http.MethodGet || got[1].path != "/start/1" {
				t.Errorf("start follow-up request = %+v", got[1])
			}
			wantDelete := tt.wantDelete
			if wantDelete == "" {
				wantDelete = `DELETE FROM "hive"."prod"."events" WHERE "updated_at" >= BIGINT '10' AND "updated_at" <= BIGINT '20'`
			}
			if got[2].body != wantDelete {
				t.Errorf("delete request body = %q, want %q", got[2].body, wantDelete)
			}
			wantSelect := tt.wantSelect
			if wantSelect == "" {
				wantSelect = `SELECT "id", "updated_at", "value" FROM (SELECT "id", "updated_at", "value", ROW_NUMBER() OVER (PARTITION BY "id" ORDER BY "updated_at" DESC) AS __bruin_dedup_rn FROM "hive"."stage"."events") AS _numbered WHERE __bruin_dedup_rn = 1`
			}
			wantInsert := `INSERT INTO "hive"."prod"."events" ("id", "updated_at", "value") ` + wantSelect
			if got[3].body != wantInsert {
				t.Errorf("insert request body = %q, want %q", got[3].body, wantInsert)
			}
			wantFinish := "COMMIT"
			if tt.failInsert || tt.cancelInsert {
				wantFinish = "ROLLBACK"
			}
			if got[4].body != wantFinish {
				t.Errorf("finish request body = %q, want %q", got[4].body, wantFinish)
			}
		})
	}
}
