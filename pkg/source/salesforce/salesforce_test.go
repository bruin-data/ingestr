package salesforce

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
)

func TestDescribeFailureIncludesSalesforceError(t *testing.T) {
	sfError := `[{"message":"This session is not valid for use with the REST API","errorCode":"INVALID_SESSION_ID"}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/services/data/v59.0/sobjects/Opportunity/describe" || r.Header.Get("Authorization") != "Bearer access-token" {
			t.Errorf("unexpected request %s with Authorization %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(sfError))
	}))
	defer server.Close()

	src := NewSalesforceSource()
	if err := src.Connect(context.Background(), "salesforce://?access_token=access-token&domain="+server.URL); err != nil {
		t.Fatalf("Connect returned error: %v", err)
	}
	defer func() { _ = src.Close(context.Background()) }()

	err := src.getRecords(context.Background(), "Opportunity", nil, "", source.ReadOptions{}, make(chan source.RecordBatchResult, 1))
	if err == nil || !strings.Contains(err.Error(), "status 401") || !strings.Contains(err.Error(), "INVALID_SESSION_ID") {
		t.Fatalf("error = %v, want it to include the 401 status and Salesforce's INVALID_SESSION_ID body", err)
	}
}

func TestConnectWithAccessTokenAuth(t *testing.T) {
	src := NewSalesforceSource()

	if err := src.Connect(context.Background(), "salesforce://?access_token=access-token&domain=https://company.my.salesforce.com"); err != nil {
		t.Fatalf("Connect returned error: %v", err)
	}
	defer func() { _ = src.Close(context.Background()) }()

	if got := src.sessionID; got != "access-token" {
		t.Fatalf("sessionID = %q, want %q", got, "access-token")
	}
	if got := src.instanceURL; got != "https://company.my.salesforce.com" {
		t.Fatalf("instanceURL = %q, want %q", got, "https://company.my.salesforce.com")
	}
}

type fakeRecord struct {
	id       string
	amount   float64
	stamp    time.Time
	deleted  bool
	archived bool
}

// fakeOrg follows the documented difference between the two operations: query
// hides deleted and archived records, queryAll returns both.
type fakeOrg struct {
	t           *testing.T
	records     []*fakeRecord
	bulkEnabled bool
	noIsDeleted bool
	operations  []string
	soql        string
}

func (o *fakeOrg) run(operation, soql string) []map[string]any {
	o.operations = append(o.operations, operation)
	rows := []map[string]any{}
	for _, r := range o.records {
		if operation == "query" && (r.deleted || r.archived) {
			continue
		}
		if strings.Contains(soql, "IsDeleted = true") && !r.deleted {
			continue
		}
		if _, cond, ok := strings.Cut(soql, "SystemModstamp > "); ok {
			after, err := time.Parse(time.RFC3339, strings.Fields(cond)[0])
			if err != nil {
				o.t.Errorf("bad timestamp in %q: %v", soql, err)
			}
			if !r.stamp.After(after) {
				continue
			}
		}
		rows = append(rows, map[string]any{"Id": r.id, "Amount": r.amount, "IsDeleted": r.deleted, "SystemModstamp": r.stamp.Format(time.RFC3339)})
	}
	return rows
}

func (o *fakeOrg) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	body, _ := io.ReadAll(r.Body)
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/describe"):
		fields := []map[string]any{
			{"name": "Id", "type": "id", "filterable": true},
			{"name": "Amount", "type": "currency", "filterable": true},
			{"name": "SystemModstamp", "type": "datetime", "filterable": true},
		}
		if !o.noIsDeleted {
			fields = append(fields, map[string]any{"name": "IsDeleted", "type": "boolean", "filterable": true})
		}
		reply(map[string]any{"fields": fields})
	case path == "/services/data/v59.0/query", path == "/services/data/v59.0/queryAll":
		reply(map[string]any{"done": true, "records": o.run(path[strings.LastIndex(path, "/")+1:], r.URL.Query().Get("q"))})
	case strings.HasSuffix(path, "/job"):
		if !o.bulkEnabled {
			w.WriteHeader(http.StatusBadRequest)
			reply(map[string]any{"exceptionCode": "FeatureNotEnabled"})
			return
		}
		var job map[string]string
		_ = json.Unmarshal(body, &job)
		reply(map[string]any{"id": job["operation"]})
	case strings.HasSuffix(path, "/batch"):
		o.soql = string(body)
		reply(map[string]any{"id": "B1"})
	case strings.HasSuffix(path, "/batch/B1"):
		reply(map[string]any{"state": "Completed"})
	case strings.HasSuffix(path, "/result"):
		reply([]string{"R1"})
	case strings.HasSuffix(path, "/result/R1"):
		reply(o.run(strings.Split(path, "/")[5], o.soql))
	case strings.Contains(path, "/job/"):
		reply(map[string]any{})
	default:
		o.t.Errorf("unexpected request %s %s", r.Method, path)
	}
}

// load reads a table and merges the rows on Id, the way the destination does.
func (o *fakeOrg) load(table string, start *time.Time, warehouse map[string]map[string]any) {
	o.t.Helper()
	server := httptest.NewServer(o)
	defer server.Close()
	src := NewSalesforceSource()
	if err := src.Connect(context.Background(), "salesforce://?access_token=access-token&domain="+server.URL); err != nil {
		o.t.Fatal(err)
	}
	defer func() { _ = src.Close(context.Background()) }()
	src.httpClient = httpclient.New()

	tbl, err := src.GetTable(context.Background(), source.TableRequest{Name: table})
	if err != nil {
		o.t.Fatal(err)
	}
	results, err := tbl.Read(context.Background(), source.ReadOptions{IntervalStart: start})
	if err != nil {
		o.t.Fatal(err)
	}
	for res := range results {
		if res.Err != nil {
			o.t.Fatal(res.Err)
		}
		raw, err := res.Batch.MarshalJSON()
		if err != nil {
			o.t.Fatal(err)
		}
		var rows []map[string]any
		if err := json.Unmarshal(raw, &rows); err != nil {
			o.t.Fatal(err)
		}
		for _, row := range rows {
			// Columns without a known type hold each value as JSON text.
			for col, v := range row {
				if text, ok := v.(string); ok {
					var decoded any
					if json.Unmarshal([]byte(text), &decoded) == nil {
						row[col] = decoded
					}
				}
			}
			warehouse[row["Id"].(string)] = row
		}
		res.Batch.Release()
	}
}

func day(n int) time.Time { return time.Date(2026, 12, n, 9, 0, 0, 0, time.UTC) }

func TestDeletedRecordsAreMarkedInMergeTables(t *testing.T) {
	for _, tt := range []struct {
		name        string
		bulkEnabled bool
		deletedAt   time.Time
	}{
		{"bulk, delete moves SystemModstamp", true, day(5)},
		{"bulk, delete leaves SystemModstamp", true, day(1)},
		{"rest, delete moves SystemModstamp", false, day(5)},
		{"rest, delete leaves SystemModstamp", false, day(1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			org := &fakeOrg{t: t, bulkEnabled: tt.bulkEnabled, records: []*fakeRecord{
				{id: "A", amount: 50000, stamp: day(1)},
				{id: "B", amount: 50000, stamp: day(1)},
				{id: "C", amount: 20000, stamp: day(1)},
				{id: "archived", amount: 7, stamp: day(3), archived: true},
			}}
			warehouse := map[string]map[string]any{}
			org.load("opportunity", nil, warehouse)

			org.records[1].deleted, org.records[1].stamp = true, tt.deletedAt
			start := day(2)
			org.load("opportunity", &start, warehouse)

			if got := slices.Sorted(maps.Keys(warehouse)); !slices.Equal(got, []string{"A", "B", "C"}) {
				t.Fatalf("loaded %v, want A, B and C without the archived record", got)
			}
			if warehouse["B"]["IsDeleted"] != true {
				t.Errorf("deleted record B has IsDeleted = %v, want true", warehouse["B"]["IsDeleted"])
			}
			pipeline := 0.0
			for _, row := range warehouse {
				if row["IsDeleted"] == false {
					pipeline += row["Amount"].(float64)
				}
			}
			if pipeline != 70000 { // A 50,000 + C 20,000
				t.Errorf("open pipeline = %v, want 70000", pipeline)
			}
		})
	}
}

func TestDeletedRecordsStayOutOfReplaceTables(t *testing.T) {
	for _, bulkEnabled := range []bool{true, false} {
		org := &fakeOrg{t: t, bulkEnabled: bulkEnabled, records: []*fakeRecord{
			{id: "live", stamp: day(1)},
			{id: "deleted", stamp: day(1), deleted: true},
		}}
		warehouse := map[string]map[string]any{}
		org.load("opportunity_split", nil, warehouse)

		if got := slices.Sorted(maps.Keys(warehouse)); !slices.Equal(got, []string{"live"}) {
			t.Errorf("bulk=%v: loaded %v, want only the live record", bulkEnabled, got)
		}
		if !slices.Equal(org.operations, []string{"query"}) {
			t.Errorf("bulk=%v: operations = %v, want only query", bulkEnabled, org.operations)
		}
	}
}

func TestObjectsWithoutIsDeletedAreReadOnce(t *testing.T) {
	org := &fakeOrg{t: t, bulkEnabled: true, noIsDeleted: true, records: []*fakeRecord{{id: "live", stamp: day(1)}}}
	org.load("opportunity", nil, map[string]map[string]any{})
	if !slices.Equal(org.operations, []string{"query"}) {
		t.Errorf("operations = %v, want only query", org.operations)
	}
}
