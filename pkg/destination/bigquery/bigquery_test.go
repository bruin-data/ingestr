package bigquery

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	duckdbdest "github.com/bruin-data/ingestr/pkg/destination/duckdb"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
	_ "github.com/bruin-data/ingestr/pkg/source/adbc"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
)

func duckdbCompatible(sql string) string {
	return strings.ReplaceAll(sql, "`", `"`)
}

func connectTestDuckDBDest(t *testing.T, ctx context.Context) (*duckdbdest.DuckDBDestination, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.duckdb")

	dest := duckdbdest.NewDuckDBDestination()
	if err := dest.Connect(ctx, fmt.Sprintf("duckdb:///%s", path)); err != nil {
		t.Skipf("DuckDB unavailable: %v", err)
	}
	// No t.Cleanup for dest.Close — caller must close before opening sql.DB.

	return dest, path
}

func openTestDuckDBQuery(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("adbc_generic", fmt.Sprintf("driver=duckdb;path=%s", path))
	if err != nil {
		t.Skipf("DuckDB sql driver unavailable: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type stubStorageArrowAppender struct {
	tablePath          string
	parallelism        int
	batchCount         int
	appendErr          error
	pendingTablePath   string
	pendingParallelism int
	pendingBatchCount  int
	pendingAppendErr   error
}

func (s *stubStorageArrowAppender) AppendArrowStreamFromSource(_ context.Context, tablePath string, records <-chan source.RecordBatchResult, parallelism int) error {
	s.tablePath = tablePath
	s.parallelism = parallelism
	if s.appendErr != nil {
		return s.appendErr
	}
	for range records {
		s.batchCount++
	}
	return nil
}

func (s *stubStorageArrowAppender) AppendArrowPendingStreamsFromSource(_ context.Context, tablePath string, records <-chan source.RecordBatchResult, parallelism int) error {
	s.pendingTablePath = tablePath
	s.pendingParallelism = parallelism
	if s.pendingAppendErr != nil {
		return s.pendingAppendErr
	}
	for range records {
		s.pendingBatchCount++
	}
	return nil
}

func (s *stubStorageArrowAppender) Close() error {
	return nil
}

func TestNewBigQueryDestination(t *testing.T) {
	dest := NewBigQueryDestination()
	if dest == nil {
		t.Fatal("NewBigQueryDestination returned nil")
	}
}

func TestManagedCDCStateCatalogUsesConnectedProject(t *testing.T) {
	dest := &BigQueryDestination{projectID: "project-a"}
	if got := dest.ManagedCDCStateCatalog(); got != "project-a" {
		t.Fatalf("ManagedCDCStateCatalog() = %q, want project-a", got)
	}
}

func TestWriteCDCStateUsesInsertAllWithEventID(t *testing.T) {
	var insertCalls atomic.Int32
	var jobCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/insertAll") {
			insertCalls.Add(1)
			var request struct {
				Rows []struct {
					InsertID string                 `json:"insertId"`
					JSON     map[string]interface{} `json:"json"`
				} `json:"rows"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if len(request.Rows) != 1 || request.Rows[0].InsertID != "event-1" || request.Rows[0].JSON["connector_id"] != "connector-1" {
				t.Errorf("unexpected insertAll request: %#v", request)
			}
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if strings.Contains(r.URL.Path, "/jobs") {
			jobCalls.Add(1)
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", datasetID: "test-dataset"}

	arrowSchema := arrow.NewSchema([]arrow.Field{
		{Name: "event_id", Type: arrow.BinaryTypes.String},
		{Name: "state_version", Type: arrow.BinaryTypes.String},
		{Name: "connector_id", Type: arrow.BinaryTypes.String},
		{Name: "source_table", Type: arrow.BinaryTypes.String},
		{Name: "destination_table", Type: arrow.BinaryTypes.String},
		{Name: "state_kind", Type: arrow.BinaryTypes.String},
		{Name: "state_generation", Type: arrow.PrimitiveTypes.Int64},
		{Name: "state_status", Type: arrow.BinaryTypes.String},
		{Name: "_cdc_lsn", Type: arrow.BinaryTypes.String},
		{Name: "recorded_at", Type: &arrow.TimestampType{Unit: arrow.Microsecond, TimeZone: "UTC"}},
	}, nil)
	builder := array.NewRecordBuilder(memory.DefaultAllocator, arrowSchema)
	defer builder.Release()
	for index, value := range []string{"event-1", "v2", "connector-1", "public.orders", "raw.orders", "run"} {
		builder.Field(index).(*array.StringBuilder).Append(value)
	}
	builder.Field(6).(*array.Int64Builder).Append(1)
	builder.Field(7).(*array.StringBuilder).Append("in_progress")
	builder.Field(8).(*array.StringBuilder).Append("00000000/00000000")
	builder.Field(9).(*array.TimestampBuilder).Append(arrow.Timestamp(time.Now().UnixMicro()))
	record := builder.NewRecordBatch()
	records := make(chan source.RecordBatchResult, 1)
	records <- source.RecordBatchResult{Batch: record}
	close(records)

	if err := dest.WriteCDCState(t.Context(), records, destination.WriteOptions{Table: "test-project.test-dataset.cdc_state"}); err != nil {
		t.Fatal(err)
	}
	if insertCalls.Load() != 1 || jobCalls.Load() != 0 {
		t.Fatalf("insertAll calls=%d job calls=%d", insertCalls.Load(), jobCalls.Load())
	}
}

func TestClaimCDCTargetUsesTransactionalInsertOrAssert(t *testing.T) {
	var jobID string
	var submittedSQL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/target_ds"):
			_, _ = w.Write([]byte(`{"datasetReference":{"projectId":"test-project","datasetId":"target_ds"},"isCaseInsensitive":false}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			var req struct {
				JobReference struct {
					JobID string `json:"jobId"`
				} `json:"jobReference"`
				Configuration struct {
					Query struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			jobID = req.JobReference.JobID
			submittedSQL = req.Configuration.Query.Query
			writeBigQueryTestJob(w, jobID, submittedSQL)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"):
			writeBigQueryTestQueryResults(w, jobID)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
			writeBigQueryTestJob(w, jobID, submittedSQL)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", datasetID: "target_ds", location: "US"}

	claim := destination.CDCTargetClaim{DestinationTable: "target_ds.events", ConnectorID: "connector-a", SourceTable: "public.events"}
	if err := dest.ClaimCDCTarget(t.Context(), "test-project._bruin_staging.cdc_targets", claim); err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"BEGIN TRANSACTION", "FROM (SELECT 1 AS singleton)", "WHERE NOT EXISTS", "ASSERT", "COMMIT TRANSACTION"} {
		if !strings.Contains(submittedSQL, fragment) {
			t.Fatalf("claim SQL missing %q:\n%s", fragment, submittedSQL)
		}
	}
}

func TestCanonicalCDCTargetHonorsDatasetCaseSensitivity(t *testing.T) {
	var metadataCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metadataCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		caseInsensitive := strings.Contains(r.URL.Path, "/datasets/insensitive")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"datasetReference":  map[string]string{"projectId": "test-project", "datasetId": "dataset"},
			"isCaseInsensitive": caseInsensitive,
		})
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client}

	got, err := dest.canonicalCDCTarget(t.Context(), "test-project", "insensitive", "Orders")
	if err != nil || got != destination.CDCTargetKey("test-project", "insensitive", "orders") {
		t.Fatalf("case-insensitive target = %q, %v", got, err)
	}
	got, err = dest.canonicalCDCTarget(t.Context(), "test-project", "sensitive", "Orders")
	if err != nil || got != destination.CDCTargetKey("test-project", "sensitive", "Orders") {
		t.Fatalf("case-sensitive target = %q, %v", got, err)
	}
	if _, err := dest.canonicalCDCTarget(t.Context(), "test-project", "insensitive", "Other"); err != nil {
		t.Fatal(err)
	}
	if metadataCalls.Load() != 2 {
		t.Fatalf("metadata calls = %d, want one per dataset", metadataCalls.Load())
	}
}

func TestCanonicalCDCTargetAllowsMissingFirstLoadDataset(t *testing.T) {
	var metadataCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metadataCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not found: Dataset test-project:new_dataset","status":"NOT_FOUND"}}`))
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client}

	got, err := dest.canonicalCDCTarget(t.Context(), "test-project", "new_dataset", "Orders")
	require.NoError(t, err)
	require.Equal(t, destination.CDCTargetKey("test-project", "new_dataset", "Orders"), got)
	got, err = dest.canonicalCDCTarget(t.Context(), "test-project", "new_dataset", "Other")
	require.NoError(t, err)
	require.Equal(t, destination.CDCTargetKey("test-project", "new_dataset", "Other"), got)
	require.EqualValues(t, 1, metadataCalls.Load(), "missing dataset case behavior should be cached for the first run")
}

func TestCanonicalCDCTargetDoesNotMaskDatasetMetadataErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"permission denied","status":"PERMISSION_DENIED"}}`))
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client}

	_, err = dest.canonicalCDCTarget(t.Context(), "test-project", "forbidden", "Orders")
	require.ErrorContains(t, err, "failed to read BigQuery dataset metadata")
}

func TestBigQueryTableIncarnationIsStableUntilRecreation(t *testing.T) {
	created := time.Unix(1_700_000_000, 123_000_000)
	first := bigQueryTableIncarnation("project", "dataset", "events", created)
	if got := bigQueryTableIncarnation("project", "dataset", "events", created); got != first {
		t.Fatalf("stable table creation identity changed: %q != %q", got, first)
	}
	if got := bigQueryTableIncarnation("project", "dataset", "events", created.Add(time.Millisecond)); got == first {
		t.Fatal("recreated table retained the prior incarnation")
	}
}

func TestRunQueryJobWithRetryRecoversDuplicateJobInsert(t *testing.T) {
	ctx := context.Background()
	const sql = "SELECT 1"

	var insertCalls int
	var jobGetCalls int
	var queryResultsCalls int
	var gotJobID string
	var gotSQL string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/projects/test-project/jobs"):
			insertCalls++
			var req struct {
				JobReference struct {
					ProjectID string `json:"projectId"`
					JobID     string `json:"jobId"`
					Location  string `json:"location"`
				} `json:"jobReference"`
				Configuration struct {
					Query struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotJobID = req.JobReference.JobID
			gotSQL = req.Configuration.Query.Query

			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    http.StatusConflict,
					"message": fmt.Sprintf("Already Exists: Job test-project:US.%s", gotJobID),
					"status":  "ALREADY_EXISTS",
					"errors": []map[string]string{
						{
							"domain":  "global",
							"message": fmt.Sprintf("Already Exists: Job test-project:US.%s", gotJobID),
							"reason":  "duplicate",
						},
					},
				},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/jobs/"):
			jobGetCalls++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{
					"projectId": "test-project",
					"jobId":     gotJobID,
					"location":  "US",
				},
				"configuration": map[string]interface{}{
					"query": map[string]interface{}{
						"query":        gotSQL,
						"useLegacySql": false,
					},
				},
				"status": map[string]string{
					"state": "DONE",
				},
				"statistics": map[string]interface{}{
					"query": map[string]string{
						"statementType": "SELECT",
					},
				},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/queries/"):
			queryResultsCalls++
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{
					"projectId": "test-project",
					"jobId":     gotJobID,
					"location":  "US",
				},
				"jobComplete": true,
				"totalRows":   "0",
				"schema": map[string]interface{}{
					"fields": []interface{}{},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:    client,
		projectID: "test-project",
		location:  "US",
	}

	job, err := dest.runQueryJobWithRetryAttempts(ctx, sql, "MERGE", 1)
	if err != nil {
		t.Fatalf("runQueryJobWithRetryAttempts() error = %v", err)
	}
	if job == nil {
		t.Fatal("runQueryJobWithRetryAttempts() returned nil job")
	}
	if job.ID() != gotJobID {
		t.Fatalf("job.ID() = %q, want %q", job.ID(), gotJobID)
	}
	if !strings.HasPrefix(gotJobID, "ingestr_") {
		t.Fatalf("job ID = %q, want ingestr_ prefix", gotJobID)
	}
	if !strings.Contains(gotSQL, sql) {
		t.Fatalf("submitted SQL = %q, want it to contain %q", gotSQL, sql)
	}
	if insertCalls != 1 {
		t.Fatalf("insertCalls = %d, want 1", insertCalls)
	}
	if jobGetCalls == 0 {
		t.Fatal("expected duplicate recovery to fetch the existing job")
	}
	if queryResultsCalls != 1 {
		t.Fatalf("queryResultsCalls = %d, want 1", queryResultsCalls)
	}
}

func TestRunQueryJobWithRetryUsesRemainingAttemptsAfterDuplicateRecoveryFailure(t *testing.T) {
	ctx := context.Background()
	const sql = "SELECT 1"

	var insertCalls int
	var jobGetCalls int
	var queryResultsCalls int
	var gotJobID string
	var gotSQL string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/projects/test-project/jobs"):
			insertCalls++
			var req struct {
				JobReference struct {
					JobID string `json:"jobId"`
				} `json:"jobReference"`
				Configuration struct {
					Query struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotJobID = req.JobReference.JobID
			gotSQL = req.Configuration.Query.Query

			if insertCalls == 1 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{
						"code":    http.StatusConflict,
						"message": fmt.Sprintf("Already Exists: Job test-project:US.%s", gotJobID),
						"errors": []map[string]string{
							{
								"domain":  "global",
								"message": fmt.Sprintf("Already Exists: Job test-project:US.%s", gotJobID),
								"reason":  "duplicate",
							},
						},
					},
				})
				return
			}

			writeBigQueryTestJob(w, gotJobID, gotSQL)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/jobs/"):
			jobGetCalls++
			if jobGetCalls == 1 {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{
						"code":    http.StatusNotFound,
						"message": "Not found: Job",
					},
				})
				return
			}
			writeBigQueryTestJob(w, gotJobID, gotSQL)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/queries/"):
			queryResultsCalls++
			writeBigQueryTestQueryResults(w, gotJobID)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:    client,
		projectID: "test-project",
		location:  "US",
	}

	job, err := dest.runQueryJobWithRetryAttempts(ctx, sql, "MERGE", 2)
	if err != nil {
		t.Fatalf("runQueryJobWithRetryAttempts() error = %v", err)
	}
	if job == nil {
		t.Fatal("runQueryJobWithRetryAttempts() returned nil job")
	}
	if insertCalls != 2 {
		t.Fatalf("insertCalls = %d, want 2", insertCalls)
	}
	if jobGetCalls != 2 {
		t.Fatalf("jobGetCalls = %d, want 2", jobGetCalls)
	}
	if queryResultsCalls != 1 {
		t.Fatalf("queryResultsCalls = %d, want 1", queryResultsCalls)
	}
}

func TestRecoverDuplicateQueryJobReportsSQLMismatch(t *testing.T) {
	ctx := context.Background()
	const expectedSQL = "SELECT 1"
	const existingSQL = "SELECT 2"
	const jobID = "ingestr_test"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/jobs/") {
			writeBigQueryTestJob(w, jobID, existingSQL)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:    client,
		projectID: "test-project",
		location:  "US",
	}

	_, err = dest.recoverDuplicateQueryJob(ctx, jobID, expectedSQL)
	if err == nil {
		t.Fatal("recoverDuplicateQueryJob() error = nil, want mismatch")
	}
	if !strings.Contains(err.Error(), `existing="SELECT 2"`) || !strings.Contains(err.Error(), `expected="SELECT 1"`) {
		t.Fatalf("recoverDuplicateQueryJob() error = %q, want existing and expected SQL snippets", err)
	}
}

func TestRecoverDuplicateQueryJobAllowsDifferentAnnotation(t *testing.T) {
	ctx := context.Background()
	const expectedSQL = "-- @bruin.config: {\"request_id\":\"expected\"}\nSELECT 1"
	const existingSQL = "-- @bruin.config: {\"request_id\":\"existing\"}\nSELECT 1"
	const jobID = "ingestr_test"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/projects/test-project/jobs/") {
			writeBigQueryTestJob(w, jobID, existingSQL)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:    client,
		projectID: "test-project",
		location:  "US",
	}

	job, err := dest.recoverDuplicateQueryJob(ctx, jobID, expectedSQL)
	if err != nil {
		t.Fatalf("recoverDuplicateQueryJob() error = %v", err)
	}
	if job == nil {
		t.Fatal("recoverDuplicateQueryJob() returned nil job")
	}
}

func writeBigQueryTestJob(w http.ResponseWriter, jobID, sql string) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"jobReference": map[string]string{
			"projectId": "test-project",
			"jobId":     jobID,
			"location":  "US",
		},
		"configuration": map[string]interface{}{
			"query": map[string]interface{}{
				"query":        sql,
				"useLegacySql": false,
			},
		},
		"status": map[string]string{
			"state": "DONE",
		},
		"statistics": map[string]interface{}{
			"query": map[string]string{
				"statementType": "SELECT",
			},
		},
	})
}

func writeBigQueryTestQueryResults(w http.ResponseWriter, jobID string) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"jobReference": map[string]string{
			"projectId": "test-project",
			"jobId":     jobID,
			"location":  "US",
		},
		"jobComplete": true,
		"totalRows":   "0",
		"schema": map[string]interface{}{
			"fields": []interface{}{},
		},
	})
}

func TestIsBigQueryDuplicateJobError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "googleapi duplicate job",
			err: &googleapi.Error{
				Code:    http.StatusConflict,
				Message: "Already Exists: Job test:US.job",
				Errors: []googleapi.ErrorItem{
					{Reason: "duplicate", Message: "Already Exists: Job test:US.job"},
				},
			},
			want: true,
		},
		{
			name: "string duplicate job",
			err:  errors.New("googleapi: Error 409: Already Exists: Job bruin-internal-dwh:US.w61mnz2N9xQMtY2nzHLeEotitcQ, duplicate"),
			want: true,
		},
		{
			name: "table already exists is not duplicate job",
			err: &googleapi.Error{
				Code:    http.StatusConflict,
				Message: "Already Exists: Table test.dataset.table",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isBigQueryDuplicateJobError(tt.err); got != tt.want {
				t.Fatalf("isBigQueryDuplicateJobError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPrepareTableAcceptsConcurrentCreateWinner(t *testing.T) {
	ctx := context.Background()
	var createCalls int
	var metadataGets int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tables/"):
			metadataGets++
			if metadataGets <= 2 {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found: Table test-project:test-dataset.events"},
				})
				return
			}
			writeBigQueryTableMetadata(w, "INTEGER")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tables"):
			createCalls++
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code": http.StatusConflict, "message": "Already Exists: Table test-project:test-dataset.events",
					"errors": []map[string]string{{"reason": "duplicate", "message": "Already Exists"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:        client,
		projectID:     "test-project",
		knownDatasets: map[string]bool{"test-project.test-dataset": true},
	}
	err = dest.PrepareTable(ctx, destination.PrepareOptions{
		Table:  "test-dataset.events",
		Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
	})
	if err != nil {
		t.Fatalf("PrepareTable() error = %v", err)
	}
	if createCalls != 1 {
		t.Fatalf("createCalls = %d, want 1", createCalls)
	}
	if metadataGets < 3 {
		t.Fatalf("metadataGets = %d, want delayed visibility retry", metadataGets)
	}
}

func TestPrepareTableRejectsIncompatibleConcurrentCreateWinner(t *testing.T) {
	ctx := context.Background()
	metadataGets := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tables/"):
			metadataGets++
			if metadataGets == 1 {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found"},
				})
				return
			}
			// The winner created `id` as STRING while we want INTEGER, and no
			// ALTER is planned to reconcile it.
			writeBigQueryTableMetadata(w, "STRING")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tables"):
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code": http.StatusConflict, "message": "Already Exists",
					"errors": []map[string]string{{"reason": "duplicate", "message": "Already Exists"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", knownDatasets: map[string]bool{"test-project.test-dataset": true}}

	err = dest.PrepareTable(ctx, destination.PrepareOptions{
		Table:  "test-dataset.events",
		Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
	})
	if err == nil || !strings.Contains(err.Error(), "incompatible column") {
		t.Fatalf("PrepareTable() error = %v, want incompatible winner error", err)
	}
}

func TestPrepareTableDropFirst(t *testing.T) {
	tests := []struct {
		name            string
		existingType    string
		createForbidden bool
		deleteStatus    int
		wantRecreate    bool
		wantErr         string
	}{
		{name: "new table needs no query job"},
		{name: "create failure reaches writer", createForbidden: true, wantErr: "failed to create table"},
		{name: "compatible table is reused", existingType: "INTEGER"},
		{name: "incompatible table is recreated", existingType: "STRING", deleteStatus: http.StatusNoContent, wantRecreate: true},
		{name: "delete error reaches writer", existingType: "STRING", deleteStatus: http.StatusForbidden, wantErr: "failed to drop table"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var deleteCalls, createCalls atomic.Int32
			var jobID, sql string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
					var req struct {
						JobReference  struct{ JobID string } `json:"jobReference"`
						Configuration struct {
							Query struct{ Query string } `json:"query"`
						} `json:"configuration"`
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					jobID, sql = req.JobReference.JobID, req.Configuration.Query.Query
					writeBigQueryTestJob(w, jobID, sql)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"):
					writeBigQueryTestQueryResults(w, jobID)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
					writeBigQueryTestJob(w, jobID, sql)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tables/"):
					writeBigQueryTableMetadata(w, tt.existingType)
				case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/tables/"):
					deleteCalls.Add(1)
					w.WriteHeader(tt.deleteStatus)
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tables"):
					if createCalls.Add(1) == 1 {
						if tt.createForbidden {
							w.WriteHeader(http.StatusForbidden)
							return
						}
						if tt.existingType != "" {
							w.WriteHeader(http.StatusConflict)
							_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Already Exists: Table test-project:test-dataset.events","errors":[{"reason":"duplicate"}]}}`))
							return
						}
					}
					writeBigQueryTableMetadata(w, "INTEGER")
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US", knownDatasets: map[string]bool{"test-project.test-dataset": true}}

			require.NoError(t, dest.PrepareTable(t.Context(), destination.PrepareOptions{
				Table:     "test-dataset.events",
				Schema:    &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
				DropFirst: true,
			}))
			_, _, _, tableKey, err := dest.resolveTable("test-dataset.events")
			require.NoError(t, err)
			errCh := dest.takePendingTableErr(tableKey)
			require.NotNil(t, errCh)
			err = <-errCh

			if tt.existingType == "" {
				require.Empty(t, sql)
				require.Zero(t, deleteCalls.Load())
			} else {
				require.Contains(t, sql, "TRUNCATE TABLE")
			}
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Equal(t, int32(1), createCalls.Load())
				return
			}
			require.NoError(t, err)
			want := int32(0)
			if tt.wantRecreate {
				want = 1
			}
			require.Equal(t, want, deleteCalls.Load())
			require.Equal(t, 1+want, createCalls.Load())
		})
	}
}

func TestPrepareTablePartitionColumnType(t *testing.T) {
	tests := []struct {
		name          string
		columnType    schema.DataType
		partitionBy   string
		dropFirst     bool
		targetTable   string
		wantPartition string
		wantErr       string
	}{
		{name: "new target with date column", columnType: schema.TypeDate, partitionBy: "day", wantPartition: "timePartitioning"},
		{name: "new target with text column", columnType: schema.TypeString, partitionBy: "day", wantErr: "cannot partition test-dataset.events by \"day\": the column is STRING"},
		{name: "new target with integer column and time partitioning", columnType: schema.TypeInt64, partitionBy: "day", wantErr: "needs a date or timestamp column"},
		{name: "new target with integer range", columnType: schema.TypeInt64, partitionBy: "RANGE_BUCKET(day, GENERATE_ARRAY(0, 10, 1))", wantPartition: "rangePartitioning"},
		{name: "new target without the column", columnType: schema.TypeDate, partitionBy: "other", wantErr: "no such column"},
		{name: "merge staging with date column", columnType: schema.TypeDate, partitionBy: "day", dropFirst: true, wantPartition: "timePartitioning"},
		{name: "merge staging for a target with a text column", columnType: schema.TypeString, partitionBy: "day", dropFirst: true},
		{name: "swapped staging names the target", columnType: schema.TypeString, partitionBy: "day", dropFirst: true, targetTable: "test-dataset.final", wantErr: "cannot partition test-dataset.final by"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			created := make(chan map[string]any, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/tables") {
					var body map[string]any
					_ = json.NewDecoder(r.Body).Decode(&body)
					created <- body
					writeBigQueryTableMetadata(w, "DATE")
					return
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Not found"}}`))
			}))
			defer server.Close()
			client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US", knownDatasets: map[string]bool{"test-project.test-dataset": true}}

			err = dest.PrepareTable(t.Context(), destination.PrepareOptions{
				Table:       "test-dataset.events",
				TargetTable: tt.targetTable,
				Schema:      &schema.TableSchema{Columns: []schema.Column{{Name: "day", DataType: tt.columnType}}},
				DropFirst:   tt.dropFirst,
				PartitionBy: tt.partitionBy,
			})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Empty(t, created)
				return
			}
			require.NoError(t, err)
			body := <-created
			for _, key := range []string{"timePartitioning", "rangePartitioning"} {
				if key == tt.wantPartition {
					require.Contains(t, body, key)
				} else {
					require.NotContains(t, body, key)
				}
			}
		})
	}
}

func TestValidateBigQuerySchemaCompatibilityParameterizedTypes(t *testing.T) {
	tests := []struct {
		name     string
		existing *bigquery.FieldSchema
		desired  schema.Column
		wantErr  string
	}{
		{
			name: "string narrower", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.StringFieldType, MaxLength: 32},
			desired: schema.Column{Name: "value", DataType: schema.TypeString, MaxLength: 128}, wantErr: "narrower than required 128",
		},
		{
			name: "bounded string cannot satisfy unbounded", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.StringFieldType, MaxLength: 32},
			desired: schema.Column{Name: "value", DataType: schema.TypeString}, wantErr: "want unbounded",
		},
		{
			name: "bytes narrower", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.BytesFieldType, MaxLength: 32},
			desired: schema.Column{Name: "value", DataType: schema.TypeBinary, MaxLength: 128}, wantErr: "narrower than required 128",
		},
		{
			name: "decimal scale narrower", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.NumericFieldType, Precision: 20, Scale: 2},
			desired: schema.Column{Name: "value", DataType: schema.TypeDecimal, Precision: 10, Scale: 4}, wantErr: "scale 2 is narrower",
		},
		{
			name: "decimal integer capacity narrower", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.NumericFieldType, Precision: 10, Scale: 5},
			desired: schema.Column{Name: "value", DataType: schema.TypeDecimal, Precision: 12, Scale: 2}, wantErr: "integer-digit capacity 5 is narrower",
		},
		{
			name: "unbounded string accepts bounded", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.StringFieldType},
			desired: schema.Column{Name: "value", DataType: schema.TypeString, MaxLength: 128},
		},
		{
			name: "wider decimal accepts desired", existing: &bigquery.FieldSchema{Name: "value", Type: bigquery.NumericFieldType, Precision: 20, Scale: 5},
			desired: schema.Column{Name: "value", DataType: schema.TypeDecimal, Precision: 10, Scale: 2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBigQuerySchemaCompatibility(
				&bigquery.TableMetadata{Schema: bigquery.Schema{tt.existing}},
				&schema.TableSchema{Columns: []schema.Column{tt.desired}},
				true,
			)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateBigQuerySchemaCompatibility() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateBigQuerySchemaCompatibility() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateBigQuerySchemaCompatibilityTypeKinds(t *testing.T) {
	tests := []struct {
		name             string
		existing         *bigquery.FieldSchema
		desired          schema.Column
		deferTypeChanges bool
		wantErr          string
	}{
		{
			// The reported bug: created INTEGER on a prior run, inferred FLOAT
			// on this one.
			name:             "integer vs float deferred to evolution",
			existing:         &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType},
			desired:          schema.Column{Name: "transaction_fee", DataType: schema.TypeFloat64},
			deferTypeChanges: true,
		},
		{
			name:             "integer vs string deferred to evolution",
			existing:         &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType},
			desired:          schema.Column{Name: "transaction_fee", DataType: schema.TypeString},
			deferTypeChanges: true,
		},
		{
			name:             "string vs decimal deferred to evolution",
			existing:         &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.StringFieldType},
			desired:          schema.Column{Name: "transaction_fee", DataType: schema.TypeDecimal, Precision: 10, Scale: 2},
			deferTypeChanges: true,
		},
		{
			name:     "integer vs float rejected without evolution plan",
			existing: &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType},
			desired:  schema.Column{Name: "transaction_fee", DataType: schema.TypeFloat64},
			wantErr:  "incompatible column",
		},
		{
			name:     "integer vs string rejected without evolution plan",
			existing: &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType},
			desired:  schema.Column{Name: "transaction_fee", DataType: schema.TypeString},
			wantErr:  "incompatible column",
		},
		{
			// scalar<->array is never a widening evolution can perform.
			name:             "repeated existing scalar desired rejected even when deferring",
			existing:         &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType, Repeated: true},
			desired:          schema.Column{Name: "transaction_fee", DataType: schema.TypeInt64},
			deferTypeChanges: true,
			wantErr:          "incompatible column",
		},
		{
			name:             "scalar existing repeated desired rejected even when deferring",
			existing:         &bigquery.FieldSchema{Name: "transaction_fee", Type: bigquery.IntegerFieldType},
			desired:          schema.Column{Name: "transaction_fee", DataType: schema.TypeArray, ArrayType: schema.TypeInt64},
			deferTypeChanges: true,
			wantErr:          "incompatible column",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBigQuerySchemaCompatibility(
				&bigquery.TableMetadata{Schema: bigquery.Schema{tt.existing}},
				&schema.TableSchema{Columns: []schema.Column{tt.desired}},
				tt.deferTypeChanges,
			)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("validateBigQuerySchemaCompatibility() error = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("validateBigQuerySchemaCompatibility() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func writeBigQueryTableMetadata(w http.ResponseWriter, fieldType string) {
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"tableReference": map[string]string{"projectId": "test-project", "datasetId": "test-dataset", "tableId": "events"},
		"etag":           "winner-etag",
		"schema": map[string]interface{}{
			"fields": []map[string]interface{}{{"name": "id", "type": fieldType, "mode": "NULLABLE"}},
		},
	})
}

func TestPrepareInsertFromStagingReturnsMetadataErrorsBeforeQuery(t *testing.T) {
	tests := []struct {
		name           string
		failingDataset string
		wantError      string
	}{
		{name: "target metadata", failingDataset: "target_ds", wantError: "failed to get target table metadata"},
		{name: "staging metadata", failingDataset: "staging_ds", wantError: "failed to get staging table metadata"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var jobCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tables/"):
					if strings.Contains(r.URL.Path, "/datasets/"+tt.failingDataset+"/") {
						w.WriteHeader(http.StatusBadRequest)
						_ = json.NewEncoder(w).Encode(map[string]interface{}{
							"error": map[string]interface{}{"code": http.StatusBadRequest, "message": "metadata unavailable"},
						})
						return
					}
					writeBigQueryTableMetadata(w, "INTEGER")
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
					jobCalls.Add(1)
					http.Error(w, "unexpected query", http.StatusInternalServerError)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			dest := &BigQueryDestination{client: client, projectID: "test-project"}

			_, err = dest.PrepareInsertFromStaging(t.Context(), destination.InsertFromStagingOptions{
				StagingTable: "staging_ds.events",
				TargetTable:  "target_ds.events",
				Columns:      []string{"id"},
			})
			require.ErrorContains(t, err, tt.wantError)
			require.Zero(t, jobCalls.Load())
		})
	}
}

func TestPrepareMergeTableReturnsMetadataErrorBeforeQuery(t *testing.T) {
	var jobCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/tables/"):
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{"code": http.StatusBadRequest, "message": "metadata unavailable"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			jobCalls.Add(1)
			http.Error(w, "unexpected query", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project"}

	_, err = dest.PrepareMergeTable(t.Context(), destination.MergeOptions{
		StagingTable: "staging_ds.events",
		TargetTable:  "target_ds.events",
		PrimaryKeys:  []string{"id"},
		Columns:      []string{"id"},
		Schema:       &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
	})
	require.ErrorContains(t, err, "failed to get target table metadata")
	require.Zero(t, jobCalls.Load())
}

func TestIsAlreadyExistsErrorRejectsOtherConflicts(t *testing.T) {
	err := &googleapi.Error{
		Code:    http.StatusConflict,
		Message: "table operation is temporarily conflicting",
		Errors:  []googleapi.ErrorItem{{Reason: "concurrentUpdate"}},
	}
	if isAlreadyExistsError(err) {
		t.Fatal("isAlreadyExistsError() = true for a non-duplicate conflict")
	}
}

func TestDeleteCDCStateEventsReturnsCompletedJobError(t *testing.T) {
	ctx := context.Background()
	var jobID string
	var submittedSQL string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/queries"):
			var req struct {
				Query string `json:"query"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			submittedSQL = req.Query
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{"projectId": "test-project", "jobId": "age-check", "location": "US"},
				"jobComplete":  true,
				"schema":       map[string]interface{}{"fields": []map[string]string{{"name": "f0_", "type": "INTEGER", "mode": "NULLABLE"}}},
				"rows":         []map[string]interface{}{{"f": []map[string]string{{"v": "0"}}}},
				"totalRows":    "1",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			var req struct {
				JobReference struct {
					JobID string `json:"jobId"`
				} `json:"jobReference"`
				Configuration struct {
					Query struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			jobID = req.JobReference.JobID
			submittedSQL = req.Configuration.Query.Query
			writeBigQueryTestJob(w, jobID, submittedSQL)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"):
			if strings.Contains(submittedSQL, "COUNTIF") {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
					"jobComplete":  true,
					"schema":       map[string]interface{}{"fields": []map[string]string{{"name": "f0_", "type": "INTEGER", "mode": "NULLABLE"}}},
					"rows":         []map[string]interface{}{{"f": []map[string]string{{"v": "0"}}}},
					"totalRows":    "1",
				})
				return
			}
			writeBigQueryTestQueryResults(w, jobID)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
			if strings.Contains(submittedSQL, "COUNTIF") {
				writeBigQueryTestJob(w, jobID, submittedSQL)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference":  map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"query": map[string]interface{}{"query": "DELETE", "useLegacySql": false}},
				"status": map[string]interface{}{
					"state":       "DONE",
					"errorResult": map[string]string{"reason": "accessDenied", "message": "updateData permission denied"},
				},
			})
		default:
			http.Error(w, r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", datasetID: "test-dataset", location: "US"}

	err = dest.DeleteCDCStateEvents(ctx, "test-dataset.cdc_state", "connector-a", []string{"event-a"})
	if err == nil || !strings.Contains(err.Error(), "updateData permission denied") {
		t.Fatalf("DeleteCDCStateEvents() error = %v, want completed job error", err)
	}
}

func TestTruncateTableCancelsAndJoinsServerJobBeforeReturning(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const jobID = "truncate-job"
	var cancelCalls atomic.Int32
	var terminalPolls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/"+jobID+"/cancel"):
			cancelCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference":  map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"query": map[string]interface{}{"query": "TRUNCATE", "useLegacySql": false}},
				"status":        map[string]string{"state": "RUNNING"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"+jobID):
			if cancelCalls.Load() == 0 {
				cancel()
				<-r.Context().Done()
				return
			}
			terminalPolls.Add(1)
			writeBigQueryTestQueryResults(w, jobID)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			terminalPolls.Add(1)
			writeBigQueryTestJob(w, jobID, "TRUNCATE")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(context.Background(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", datasetID: "test-dataset", location: "US"}

	err = dest.TruncateTable(ctx, "test-dataset.events")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TruncateTable() error = %v, want context cancellation", err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel calls = %d, want 1", cancelCalls.Load())
	}
	if terminalPolls.Load() == 0 {
		t.Fatal("TruncateTable() returned before detached terminal polling")
	}
}

func TestTruncateTableWaitsForTerminalJobWhenCancelFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const jobID = "slow-cancel-job"
	var cancelCalls atomic.Int32
	var terminalPolls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/"+jobID+"/cancel"):
			cancelCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"cancel denied"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference":  map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"query": map[string]interface{}{"query": "TRUNCATE", "useLegacySql": false}},
				"status":        map[string]string{"state": "RUNNING"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"+jobID):
			if cancelCalls.Load() == 0 {
				cancel()
				<-r.Context().Done()
				return
			}
			poll := terminalPolls.Add(1)
			if poll == 1 {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
					"jobComplete":  false,
				})
				return
			}
			writeBigQueryTestQueryResults(w, jobID)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			terminalPolls.Add(1)
			writeBigQueryTestJob(w, jobID, "TRUNCATE")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(context.Background(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", datasetID: "test-dataset", location: "US"}

	err = dest.TruncateTable(ctx, "test-dataset.events")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("TruncateTable() error = %v, want cancellation", err)
	}
	if cancelCalls.Load() != 1 {
		t.Fatalf("cancel calls = %d, want 1", cancelCalls.Load())
	}
	if terminalPolls.Load() < 1 {
		t.Fatalf("terminal polls = %d, want at least 1", terminalPolls.Load())
	}
}

func TestLoadJobAmbiguousStartRetriesWithStableJobID(t *testing.T) {
	oldDelay := loadJobStartRetryDelay
	loadJobStartRetryDelay = func(int) time.Duration { return time.Millisecond }
	t.Cleanup(func() { loadJobStartRetryDelay = oldDelay })

	var postCalls atomic.Int32
	var firstJobID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/jobs") {
			http.NotFound(w, r)
			return
		}
		var req struct {
			JobReference struct {
				JobID string `json:"jobId"`
			} `json:"jobReference"`
			Configuration struct {
				Load struct {
					DestinationTable map[string]string `json:"destinationTable"`
				} `json:"load"`
			} `json:"configuration"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		call := postCalls.Add(1)
		if call == 1 {
			firstJobID = req.JobReference.JobID
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"ambiguous backend failure","errors":[{"reason":"backendError"}]}}`))
			return
		}
		if req.JobReference.JobID != firstJobID {
			t.Errorf("retry job ID = %q, want %q", req.JobReference.JobID, firstJobID)
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"jobReference": map[string]string{"projectId": "test-project", "jobId": firstJobID, "location": "US"},
			"configuration": map[string]interface{}{"load": map[string]interface{}{
				"destinationTable": req.Configuration.Load.DestinationTable,
				"sourceUris":       []string{"gs://bucket/chunk.jsonl"},
			}},
			"status": map[string]string{"state": "DONE"},
		})
	}))
	defer server.Close()

	client, err := bigquery.NewClient(context.Background(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US"}
	tableRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	source := bigquery.NewGCSReference("gs://bucket/chunk.jsonl")

	job, err := dest.startLoadJobWithRetry(t.Context(), "ingestr_load_stable_1", tableRef, func() (*bigquery.Loader, func(), error) {
		loader := tableRef.LoaderFrom(source)
		loader.CreateDisposition = bigquery.CreateNever
		loader.WriteDisposition = bigquery.WriteAppend
		return loader, func() {}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.ID() != firstJobID || postCalls.Load() != 2 {
		t.Fatalf("job=%q posts=%d, want stable ID %q over 2 posts", job.ID(), postCalls.Load(), firstJobID)
	}
}

func TestLoadJobAmbiguousStartStopsAfterMaxAttempts(t *testing.T) {
	oldDelay := loadJobStartRetryDelay
	oldWindow := bigQueryAmbiguousJobWindow
	loadJobStartRetryDelay = func(int) time.Duration { return 0 }
	bigQueryAmbiguousJobWindow = time.Nanosecond
	t.Cleanup(func() {
		loadJobStartRetryDelay = oldDelay
		bigQueryAmbiguousJobWindow = oldWindow
	})

	var postCalls atomic.Int32
	const jobID = "ingestr_load_bounded_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			postCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Already Exists: Job test-project:US.ingestr_load_bounded_1","errors":[{"reason":"duplicate","message":"Already Exists: Job test-project:US.ingestr_load_bounded_1"}]}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{
		client:            client,
		projectID:         "test-project",
		location:          "US",
		activeCDCJobs:     map[string]struct{}{jobID: {}},
		cdcJobsReconciled: true,
	}
	tableRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	source := bigquery.NewGCSReference("gs://bucket/chunk.jsonl")

	_, err = dest.startLoadJobWithRetry(t.Context(), jobID, tableRef, func() (*bigquery.Loader, func(), error) {
		loader := tableRef.LoaderFrom(source)
		loader.CreateDisposition = bigquery.CreateNever
		loader.WriteDisposition = bigquery.WriteAppend
		return loader, func() {}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "after 10 attempts") {
		t.Fatalf("error=%v, want bounded retry exhaustion", err)
	}
	if postCalls.Load() != loadJobStartMaxAttempts {
		t.Fatalf("job start calls=%d, want %d", postCalls.Load(), loadJobStartMaxAttempts)
	}
	_, _, active := dest.cdcJobFence()
	if _, ok := active[jobID]; ok {
		t.Fatalf("job %q remained active after start retry exhaustion", jobID)
	}
	if dest.cdcJobsReconciled {
		t.Fatal("CDC job reconciliation remained cached after ambiguous start retry exhaustion")
	}
}

func TestLoadJobAmbiguousStartContinuesWithDiscoveredJobAfterMaxAttempts(t *testing.T) {
	oldStartDelay := loadJobStartRetryDelay
	loadJobStartRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { loadJobStartRetryDelay = oldStartDelay })

	var postCalls atomic.Int32
	var getCalls atomic.Int32
	const jobID = "ingestr_load_discovered_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			postCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Already Exists: Job test-project:US.ingestr_load_discovered_1","errors":[{"reason":"duplicate","message":"Already Exists: Job test-project:US.ingestr_load_discovered_1"}]}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			if getCalls.Add(1) == loadJobStartMaxAttempts+1 {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
					"configuration": map[string]interface{}{"load": map[string]interface{}{
						"destinationTable": map[string]string{"projectId": "test-project", "datasetId": "test-dataset", "tableId": "events"},
						"sourceUris":       []string{"gs://bucket/chunk.jsonl"},
					}},
					"status": map[string]string{"state": "RUNNING"},
				})
				return
			}
			if getCalls.Load() <= loadJobStartMaxAttempts {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found"}}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"permission denied"}}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/"+jobID+"/cancel"):
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{
		client:        client,
		projectID:     "test-project",
		location:      "US",
		activeCDCJobs: map[string]struct{}{jobID: {}},
	}
	tableRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	source := bigquery.NewGCSReference("gs://bucket/chunk.jsonl")

	job, err := dest.startLoadJobWithRetry(t.Context(), jobID, tableRef, func() (*bigquery.Loader, func(), error) {
		loader := tableRef.LoaderFrom(source)
		loader.CreateDisposition = bigquery.CreateNever
		loader.WriteDisposition = bigquery.WriteAppend
		return loader, func() {}, nil
	})
	if err != nil {
		t.Fatalf("startLoadJobWithRetry() error=%v, want discovered job", err)
	}
	if job == nil || job.ID() != jobID {
		t.Fatalf("job=%v, want discovered job %q", job, jobID)
	}
	if postCalls.Load() != loadJobStartMaxAttempts {
		t.Fatalf("job start calls=%d, want %d", postCalls.Load(), loadJobStartMaxAttempts)
	}
	_, _, active := dest.cdcJobFence()
	if _, ok := active[jobID]; !ok {
		t.Fatalf("discovered job %q was released before the caller could wait for it", jobID)
	}
}

func TestCopyJobAmbiguousStartStopsAfterMaxAttempts(t *testing.T) {
	oldDelay := loadJobStartRetryDelay
	oldWindow := bigQueryAmbiguousJobWindow
	loadJobStartRetryDelay = func(int) time.Duration { return 0 }
	bigQueryAmbiguousJobWindow = time.Nanosecond
	t.Cleanup(func() {
		loadJobStartRetryDelay = oldDelay
		bigQueryAmbiguousJobWindow = oldWindow
	})

	var postCalls atomic.Int32
	const jobID = "ingestr_copy_bounded_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			postCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Already Exists: Job test-project:US.ingestr_copy_bounded_1","errors":[{"reason":"duplicate","message":"Already Exists: Job test-project:US.ingestr_copy_bounded_1"}]}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{
		client:            client,
		projectID:         "test-project",
		location:          "US",
		activeCDCJobs:     map[string]struct{}{jobID: {}},
		cdcJobsReconciled: true,
	}
	stagingRef := client.DatasetInProject("test-project", "_bruin_staging").Table("staging_events")
	targetRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	copier := targetRef.CopierFrom(stagingRef)

	_, err = dest.startCopyJobWithRetry(t.Context(), copier, jobID, stagingRef, targetRef)
	if err == nil || !strings.Contains(err.Error(), "after 10 attempts") {
		t.Fatalf("error=%v, want bounded retry exhaustion", err)
	}
	if postCalls.Load() != loadJobStartMaxAttempts {
		t.Fatalf("job start calls=%d, want %d", postCalls.Load(), loadJobStartMaxAttempts)
	}
	_, _, active := dest.cdcJobFence()
	if _, ok := active[jobID]; ok {
		t.Fatalf("job %q remained active after start retry exhaustion", jobID)
	}
	if dest.cdcJobsReconciled {
		t.Fatal("CDC job reconciliation remained cached after ambiguous start retry exhaustion")
	}
}

func TestCopyJobAmbiguousStartContinuesWithDiscoveredJobAfterMaxAttempts(t *testing.T) {
	oldStartDelay := loadJobStartRetryDelay
	loadJobStartRetryDelay = func(int) time.Duration { return 0 }
	t.Cleanup(func() { loadJobStartRetryDelay = oldStartDelay })

	var postCalls atomic.Int32
	var getCalls atomic.Int32
	const jobID = "ingestr_copy_discovered_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			postCalls.Add(1)
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":{"code":409,"message":"Already Exists: Job test-project:US.ingestr_copy_discovered_1","errors":[{"reason":"duplicate","message":"Already Exists: Job test-project:US.ingestr_copy_discovered_1"}]}}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			if getCalls.Add(1) == loadJobStartMaxAttempts+1 {
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
					"configuration": map[string]interface{}{"copy": map[string]interface{}{
						"destinationTable": map[string]string{"projectId": "test-project", "datasetId": "test-dataset", "tableId": "events"},
						"sourceTables":     []map[string]string{{"projectId": "test-project", "datasetId": "_bruin_staging", "tableId": "staging_events"}},
					}},
					"status": map[string]string{"state": "RUNNING"},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"job not found"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{
		client:        client,
		projectID:     "test-project",
		location:      "US",
		activeCDCJobs: map[string]struct{}{jobID: {}},
	}
	stagingRef := client.DatasetInProject("test-project", "_bruin_staging").Table("staging_events")
	targetRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	copier := targetRef.CopierFrom(stagingRef)

	job, err := dest.startCopyJobWithRetry(t.Context(), copier, jobID, stagingRef, targetRef)
	if err != nil {
		t.Fatalf("startCopyJobWithRetry() error=%v, want discovered job", err)
	}
	if job == nil || job.ID() != jobID {
		t.Fatalf("job=%v, want discovered job %q", job, jobID)
	}
	if postCalls.Load() != loadJobStartMaxAttempts {
		t.Fatalf("job start calls=%d, want %d", postCalls.Load(), loadJobStartMaxAttempts)
	}
	_, _, active := dest.cdcJobFence()
	if _, ok := active[jobID]; !ok {
		t.Fatalf("discovered job %q was released before the caller could wait for it", jobID)
	}
}

func TestLoadJobWaitErrorReconcilesOriginalWithoutResubmission(t *testing.T) {
	oldDelay := bigQueryJobReconcileDelay
	bigQueryJobReconcileDelay = time.Millisecond
	t.Cleanup(func() { bigQueryJobReconcileDelay = oldDelay })

	var postCalls atomic.Int32
	var statusCalls atomic.Int32
	const jobID = "ingestr_load_wait_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			postCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"load": map[string]interface{}{
					"destinationTable": map[string]string{"projectId": "test-project", "datasetId": "test-dataset", "tableId": "events"},
					"sourceUris":       []string{"gs://bucket/chunk.jsonl"},
				}},
				"status": map[string]string{"state": "RUNNING"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
			if statusCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":503,"message":"transient status failure"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"load": map[string]interface{}{
					"destinationTable": map[string]string{"projectId": "test-project", "datasetId": "test-dataset", "tableId": "events"},
					"sourceUris":       []string{"gs://bucket/chunk.jsonl"},
				}},
				"status": map[string]string{"state": "DONE"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(context.Background(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	tableRef := client.DatasetInProject("test-project", "test-dataset").Table("events")
	source := bigquery.NewGCSReference("gs://bucket/chunk.jsonl")
	loader := tableRef.LoaderFrom(source)
	loader.JobID = jobID
	loader.ProjectID = "test-project"
	loader.Location = "US"

	job, err := loader.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitForBigQueryJob(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if postCalls.Load() != 1 || statusCalls.Load() < 2 {
		t.Fatalf("posts=%d status polls=%d, want one submission and reconciled status", postCalls.Load(), statusCalls.Load())
	}
}

func TestWaitForBigQueryJobReturnsPermanentPollingError(t *testing.T) {
	oldDelay := bigQueryJobReconcileDelay
	bigQueryJobReconcileDelay = time.Millisecond
	t.Cleanup(func() { bigQueryJobReconcileDelay = oldDelay })
	const jobID = "permanent-poll-error"
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference":  map[string]string{"projectId": "test-project", "jobId": jobID, "location": "US"},
				"configuration": map[string]interface{}{"query": map[string]interface{}{"query": "SELECT 1"}},
				"status":        map[string]string{"state": "RUNNING"},
			})
		case r.Method == http.MethodGet:
			polls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"permission denied"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	query := client.Query("SELECT 1")
	query.JobID = jobID
	query.Location = "US"
	job, err := query.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = waitForBigQueryJob(t.Context(), job)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("wait error = %v, want permanent polling error", err)
	}
	if polls.Load() != 1 {
		t.Fatalf("polls = %d, want one permanent-error poll", polls.Load())
	}
}

func TestWaitForBigQueryJobBoundsRetryablePollingErrors(t *testing.T) {
	oldDelay, oldAttempts, oldTimeout := bigQueryJobReconcileDelay, bigQueryJobAPIAttempts, bigQueryJobAPICallTimeout
	bigQueryJobReconcileDelay, bigQueryJobAPIAttempts, bigQueryJobAPICallTimeout = time.Millisecond, 3, 10*time.Millisecond
	t.Cleanup(func() {
		bigQueryJobReconcileDelay, bigQueryJobAPIAttempts, bigQueryJobAPICallTimeout = oldDelay, oldAttempts, oldTimeout
	})
	const jobID = "bounded-poll-error"
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			writeBigQueryTestJob(w, jobID, "SELECT 1")
			return
		}
		polls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":503,"message":"backend unavailable"}}`))
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	query := client.Query("SELECT 1")
	query.JobID = jobID
	query.Location = "US"
	job, err := query.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = waitForBigQueryJob(t.Context(), job)
	if err == nil || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Fatalf("wait error = %v, want bounded retry exhaustion", err)
	}
	if polls.Load() < 3 || polls.Load() > 12 {
		t.Fatalf("polls = %d, want bounded wait/status calls", polls.Load())
	}
}

func TestAmbiguousJobReconciliationDoesNotTrustFirstNotFound(t *testing.T) {
	oldDelay, oldWindow := bigQueryJobReconcileDelay, bigQueryAmbiguousJobWindow
	bigQueryJobReconcileDelay = time.Millisecond
	bigQueryAmbiguousJobWindow = time.Second
	t.Cleanup(func() { bigQueryJobReconcileDelay, bigQueryAmbiguousJobWindow = oldDelay, oldWindow })
	const jobID = "delayed-visible-job"
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"+jobID):
			if gets.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not visible yet"}}`))
				return
			}
			writeBigQueryTestJob(w, jobID, "MERGE")
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs/"+jobID+"/cancel"):
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	job, err := dest.reconcileAmbiguousBigQueryJob(ctx, jobID)
	if job == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("job=%v err=%v, want discovered job and cancellation", job, err)
	}
	if gets.Load() < 2 {
		t.Fatalf("job GETs=%d, want retry after initial 404", gets.Load())
	}
}

func TestAmbiguousJobPermanentAuthorizationErrorReturns(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"permission denied"}}`))
	}))
	defer server.Close()
	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US"}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	started := time.Now()
	_, err = dest.reconcileAmbiguousBigQueryJob(ctx, "forbidden-job")
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("error=%v, want permanent authorization failure", err)
	}
	if time.Since(started) > time.Second {
		t.Fatalf("permanent authorization failure took %v", time.Since(started))
	}
}

func TestBuildCDCStateFenceQueryDeduplicatesPhysicalRows(t *testing.T) {
	quotedTable := "`test-project`.`test-dataset`.`cdc_state`"
	want := "SELECT DISTINCT `event_id`, `state_generation` FROM " + quotedTable + " WHERE `connector_id` = @connector_id AND `state_kind` = 'run' AND `state_generation` = (SELECT MAX(`state_generation`) FROM " + quotedTable + " WHERE `connector_id` = @connector_id AND `state_kind` = 'run') ORDER BY `event_id`"
	if got := buildCDCStateFenceQuery(quotedTable); got != want {
		t.Fatalf("buildCDCStateFenceQuery() = %q, want %q", got, want)
	}
}

func TestReduceCDCJobMarkersResolvedWinsRegardlessOfRowOrder(t *testing.T) {
	entries := []destination.CDCStateEntry{
		{StateKind: "job", Status: "resolved", Position: "done"},
		{StateKind: "job", Status: "pending", Position: "done"},
		{StateKind: "job", Status: "pending", Position: "live"},
		{StateKind: "checkpoint", Status: "complete", Position: "ignored"},
	}
	got := reduceCDCJobMarkers(entries)
	if got["done"] || !got["live"] {
		t.Fatalf("reduced markers = %v, want done=false live=true", got)
	}
}

func TestResolvedCDCJobIDsOnlyReturnsAgedMarkers(t *testing.T) {
	now := time.Now()
	entries := []destination.CDCStateEntry{
		{StateKind: "job", Status: "resolved", Position: "aged", RecordedAt: now.Add(-time.Hour)},
		{StateKind: "job", Status: "resolved", Position: "young", RecordedAt: now.Add(-time.Minute)},
		{StateKind: "job", Status: "pending", Position: "pending", RecordedAt: now.Add(-time.Hour)},
		{StateKind: "job", Status: "resolved", Position: "aged", RecordedAt: now.Add(-2 * time.Hour)},
	}
	got := resolvedCDCJobIDs(entries, now.Add(-45*time.Minute))
	if len(got) != 1 || got[0] != "aged" {
		t.Fatalf("resolvedCDCJobIDs() = %v, want [aged]", got)
	}
}

func TestCDCJobCleanupThrottleAvoidsRepeatedQueries(t *testing.T) {
	dest := &BigQueryDestination{lastCDCJobCleanup: time.Now()}
	dest.maybeCleanupCDCJobMarkers(t.Context(), "dataset.state", "connector")
}

func TestCDCStatePruneBatchSize(t *testing.T) {
	if got := (&BigQueryDestination{}).CDCStatePruneBatchSize(); got != 10_000 {
		t.Fatalf("CDCStatePruneBatchSize() = %d", got)
	}
}

func TestSchemes(t *testing.T) {
	dest := NewBigQueryDestination()
	schemes := dest.Schemes()

	if len(schemes) != 1 {
		t.Errorf("expected 1 scheme, got %d", len(schemes))
	}
	if schemes[0] != "bigquery" {
		t.Errorf("expected scheme 'bigquery', got '%s'", schemes[0])
	}
}

func TestParseBigQueryURI(t *testing.T) {
	fakeServiceAccountJSON := `{"type":"service_account","project_id":"test"}`
	fakeServiceAccountBase64 := base64.StdEncoding.EncodeToString([]byte(fakeServiceAccountJSON))

	tests := []struct {
		name           string
		uri            string
		wantProjectID  string
		wantDatasetID  string
		wantLocation   string
		wantCredPath   string
		wantCredJSON   string
		wantLoadMethod bigQueryLoadMethod
		wantErr        bool
		errContains    string
	}{
		{
			name:           "simple_uri",
			uri:            "bigquery://my-project",
			wantProjectID:  "my-project",
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_dataset",
			uri:            "bigquery://my-project/my-dataset",
			wantProjectID:  "my-project",
			wantDatasetID:  "my-dataset",
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_credentials_path",
			uri:            "bigquery://my-project?credentials_path=/path/to/creds.json",
			wantProjectID:  "my-project",
			wantCredPath:   "/path/to/creds.json",
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_location",
			uri:            "bigquery://my-project?location=us-central1",
			wantProjectID:  "my-project",
			wantLocation:   "us-central1",
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_all_params",
			uri:            "bigquery://my-project/my-dataset?credentials_path=/creds.json&location=EU",
			wantProjectID:  "my-project",
			wantDatasetID:  "my-dataset",
			wantCredPath:   "/creds.json",
			wantLocation:   "EU",
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_base64_credentials",
			uri:            "bigquery://test-project?credentials_base64=" + fakeServiceAccountBase64,
			wantProjectID:  "test-project",
			wantCredJSON:   fakeServiceAccountJSON,
			wantLoadMethod: loadMethodLoadJob,
			wantErr:        false,
		},
		{
			name:           "with_storage_write_load_method",
			uri:            "bigquery://my-project/my-dataset?load_method=storage_write",
			wantProjectID:  "my-project",
			wantDatasetID:  "my-dataset",
			wantLoadMethod: loadMethodStorageWrite,
			wantErr:        false,
		},
		{
			name:        "missing_project",
			uri:         "bigquery://",
			wantErr:     true,
			errContains: "must include project_id",
		},
		{
			name:        "invalid_uri_no_host",
			uri:         "not a uri",
			wantErr:     true,
			errContains: "must include project_id",
		},
		{
			name:        "invalid_base64",
			uri:         "bigquery://test-project?credentials_base64=invalid!base64",
			wantErr:     true,
			errContains: "decode base64",
		},
		{
			name:        "invalid_load_method",
			uri:         "bigquery://test-project?load_method=invalid",
			wantErr:     true,
			errContains: "unsupported load_method",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := parseBigQueryURI(tt.uri)

			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
					return
				}
				if tt.errContains != "" && !contains(err.Error(), tt.errContains) {
					t.Errorf("error = %v, want substring %s", err, tt.errContains)
				}
				return
			}

			if err != nil {
				t.Errorf("unexpected error: %v", err)
				return
			}

			if cfg.projectID != tt.wantProjectID {
				t.Errorf("projectID = %s, want %s", cfg.projectID, tt.wantProjectID)
			}
			if cfg.datasetID != tt.wantDatasetID {
				t.Errorf("datasetID = %s, want %s", cfg.datasetID, tt.wantDatasetID)
			}
			if cfg.location != tt.wantLocation {
				t.Errorf("location = %s, want %s", cfg.location, tt.wantLocation)
			}
			if cfg.credPath != tt.wantCredPath {
				t.Errorf("credPath = %s, want %s", cfg.credPath, tt.wantCredPath)
			}
			if cfg.credJSON != tt.wantCredJSON {
				t.Errorf("credJSON = %s, want %s", cfg.credJSON, tt.wantCredJSON)
			}
			if cfg.loadMethod != tt.wantLoadMethod {
				t.Errorf("loadMethod = %s, want %s", cfg.loadMethod, tt.wantLoadMethod)
			}
		})
	}
}

func TestIsNotFoundError(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "nil_error",
			err:      nil,
			expected: false,
		},
		{
			name:     "not_found_lowercase",
			err:      &testError{msg: "table not found"},
			expected: true,
		},
		{
			name:     "not_found_uppercase",
			err:      &testError{msg: "Table Not found"},
			expected: true,
		},
		{
			name:     "not_found_all_caps",
			err:      &testError{msg: "NOT_FOUND: table does not exist"},
			expected: true,
		},
		{
			name:     "other_error",
			err:      &testError{msg: "permission denied"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isNotFoundError(tt.err)
			if result != tt.expected {
				t.Errorf("isNotFoundError(%v) = %v, want %v", tt.err, result, tt.expected)
			}
		})
	}
}

func TestSupportsStrategies(t *testing.T) {
	dest := NewBigQueryDestination()
	if !dest.SupportsReplaceStrategy() {
		t.Error("SupportsReplaceStrategy() = false, want true")
	}
	if !dest.SupportsAppendStrategy() {
		t.Error("SupportsAppendStrategy() = false, want true")
	}
	if !dest.SupportsMergeStrategy() {
		t.Error("SupportsMergeStrategy() = false, want true")
	}
	if !dest.SupportsDeleteInsertStrategy() {
		t.Error("SupportsDeleteInsertStrategy() = false, want true")
	}
}

func TestPrepareTableRejectsDatasetLocationMismatchBeforeTableWork(t *testing.T) {
	tests := []struct {
		name      string
		dropFirst bool
	}{
		{name: "destination table", dropFirst: false},
		{name: "staging table", dropFirst: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tableCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/test-dataset") {
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"datasetReference": map[string]string{
							"projectId": "test-project",
							"datasetId": "test-dataset",
						},
						"location": "US",
					})
					return
				}
				tableCalls.Add(1)
				http.NotFound(w, r)
			}))
			defer server.Close()

			client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			dest := &BigQueryDestination{
				client:    client,
				projectID: "test-project",
				location:  "EU",
			}
			err = dest.PrepareTable(t.Context(), destination.PrepareOptions{
				Table:     "test-dataset.events",
				Schema:    &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
				DropFirst: tt.dropFirst,
			})

			var locationErr *datasetLocationMismatchError
			require.ErrorAs(t, err, &locationErr)
			require.Equal(t, "US", locationErr.datasetLocation)
			require.Equal(t, "EU", locationErr.jobLocation)
			require.ErrorContains(t, err, "BigQuery dataset test-project:test-dataset is in location US")
			require.ErrorContains(t, err, "--staging-dataset")
			require.False(t, isRetryableLoadJobError(err))
			require.Zero(t, tableCalls.Load(), "table work must not start after a dataset location mismatch")
		})
	}
}

// When no location is configured, the staging dataset must be created in the
// same location as the target table's dataset (not the hardcoded "US" default).
func TestStagingDatasetInheritsTargetLocationWhenUnset(t *testing.T) {
	var createdLocation atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/target-dataset"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{"projectId": "test-project", "datasetId": "target-dataset"},
				"location":         "EU",
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/_bruin_staging"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found"},
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/datasets"):
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			createdLocation.Store(body["location"])
			_ = json.NewEncoder(w).Encode(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{client: client, projectID: "test-project"}
	require.NoError(t, dest.resolveLocation(t.Context(), "target-dataset.events"))
	require.NoError(t, dest.ensureDatasetExists(t.Context(), "test-project", "_bruin_staging"))
	require.Equal(t, "EU", createdLocation.Load())
}

// A real (non-404) error resolving the target dataset's location must fail
// rather than silently defaulting staging to US; a 404 target resolves to empty.
func TestResolveLocationErrors(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "permission denied", status: http.StatusForbidden, wantErr: true},
		{name: "missing target dataset", status: http.StatusNotFound, wantErr: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{"code": tc.status, "message": "error"},
				})
			}))
			defer server.Close()

			client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
			require.NoError(t, err)
			defer func() { _ = client.Close() }()

			dest := &BigQueryDestination{client: client, projectID: "test-project"}
			err = dest.resolveLocation(t.Context(), "target-dataset.events")
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// With no configured location, a staging dataset in a different location than
// the target's dataset must fail instead of proceeding to a cross-location job.
func TestStagingDatasetLocationMismatchWithoutConfiguredLocation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/target-dataset"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{"projectId": "test-project", "datasetId": "target-dataset"},
				"location":         "US",
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/_bruin_staging"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{"projectId": "test-project", "datasetId": "_bruin_staging"},
				"location":         "EU",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{client: client, projectID: "test-project"}
	require.NoError(t, dest.resolveLocation(t.Context(), "target-dataset.events"))
	err = dest.ensureDatasetExists(t.Context(), "test-project", "_bruin_staging")

	var locationErr *datasetLocationMismatchError
	require.ErrorAs(t, err, &locationErr)
	require.Equal(t, "EU", locationErr.datasetLocation)
	require.Equal(t, "US", locationErr.jobLocation)
}

// No configured location + absent target dataset means a new target defaults to
// US, so a pre-existing staging dataset elsewhere must fail before any load.
func TestStagingDatasetMismatchAgainstDefaultWhenTargetAbsent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/target-dataset"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/_bruin_staging"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{"projectId": "test-project", "datasetId": "_bruin_staging"},
				"location":         "EU",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{client: client, projectID: "test-project"}
	require.NoError(t, dest.resolveLocation(t.Context(), "target-dataset.events"))
	err = dest.ensureDatasetExists(t.Context(), "test-project", "_bruin_staging")

	var locationErr *datasetLocationMismatchError
	require.ErrorAs(t, err, &locationErr)
	require.Equal(t, "EU", locationErr.datasetLocation)
	require.Equal(t, "US", locationErr.jobLocation)
}

// The default-location check must not fire when the pre-existing staging dataset
// already sits in the default US location (target absent, no location configured).
func TestStagingDatasetInDefaultLocationPassesWhenTargetAbsent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/target-dataset"):
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found"},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/_bruin_staging"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{"projectId": "test-project", "datasetId": "_bruin_staging"},
				"location":         "US",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{client: client, projectID: "test-project"}
	require.NoError(t, dest.resolveLocation(t.Context(), "target-dataset.events"))
	require.NoError(t, dest.ensureDatasetExists(t.Context(), "test-project", "_bruin_staging"))
}

func TestEnsureDatasetExistsValidatesConcurrentCreateWinnerLocation(t *testing.T) {
	var metadataCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/test-dataset"):
			if metadataCalls.Add(1) == 1 {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]interface{}{
					"error": map[string]interface{}{"code": http.StatusNotFound, "message": "Not found"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{
					"projectId": "test-project",
					"datasetId": "test-dataset",
				},
				"location": "US",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/datasets"):
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"error": map[string]interface{}{
					"code": http.StatusConflict, "message": "Already Exists",
					"errors": []map[string]string{{"reason": "duplicate", "message": "Already Exists"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client, err := bigquery.NewClient(t.Context(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{client: client, projectID: "test-project", location: "EU"}
	err = dest.ensureDatasetExists(t.Context(), "test-project", "test-dataset")

	var locationErr *datasetLocationMismatchError
	require.ErrorAs(t, err, &locationErr)
	require.EqualValues(t, 2, metadataCalls.Load())
}

// TestEnsureDatasetExists_ConcurrentCallers exercises the knownDatasets
// mutex. Without the mutex (the bug fix), running ensureDatasetExists from
// many goroutines for the same (project, dataset) racing all the way through
// the success path would either panic with "fatal error: concurrent map
// writes" or be flagged by `go test -race`. The fix lives in
// ensureDatasetExists and markDatasetKnown (bigquery.go).
func TestEnsureDatasetExists_ConcurrentCallers(t *testing.T) {
	ctx := context.Background()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Respond to any dataset metadata GET with a minimal stub.
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/datasets/") {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"datasetReference": map[string]string{
					"projectId": "test-project",
					"datasetId": "test-dataset",
				},
				"location": "US",
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	client, err := bigquery.NewClient(ctx, "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	dest := &BigQueryDestination{
		client:    client,
		projectID: "test-project",
		location:  "US",
	}

	const goroutines = 32
	errs := make(chan error, goroutines)
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		go func() {
			<-start
			errs <- dest.ensureDatasetExists(ctx, "test-project", "test-dataset")
		}()
	}
	close(start)

	for i := 0; i < goroutines; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("ensureDatasetExists returned error: %v", err)
		}
	}
}

func TestBeginTransaction_ReturnsScriptTransaction(t *testing.T) {
	dest := NewBigQueryDestination()
	tx, err := dest.BeginTransaction(context.Background())
	if err != nil {
		t.Fatalf("BeginTransaction returned error: %v", err)
	}

	bqTx, ok := tx.(*bigQueryTransaction)
	if !ok {
		t.Fatalf("transaction type = %T, want *bigQueryTransaction", tx)
	}

	if err := bqTx.Exec(context.Background(), "DELETE FROM `p`.`d`.`t` WHERE TRUE"); err != nil {
		t.Fatalf("Exec returned error: %v", err)
	}
	if err := bqTx.Exec(context.Background(), "INSERT INTO `p`.`d`.`t` SELECT * FROM `p`.`d`.`s`"); err != nil {
		t.Fatalf("Exec returned error: %v", err)
	}

	got := buildBigQueryTransactionScript(bqTx.statements...)
	want := "BEGIN TRANSACTION;\n" +
		"DELETE FROM `p`.`d`.`t` WHERE TRUE;\n" +
		"INSERT INTO `p`.`d`.`t` SELECT * FROM `p`.`d`.`s`;\n" +
		"COMMIT TRANSACTION;"
	if got != want {
		t.Fatalf("transaction script =\n%s\nwant:\n%s", got, want)
	}

	if err := bqTx.Exec(context.Background(), "SELECT 1", 1); err == nil || !contains(err.Error(), "does not support positional query args") {
		t.Fatalf("Exec with args error = %v", err)
	}
}

func TestClose_IgnoresTypedNilStorageClient(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.storageArrowClient = (*StorageWriteArrowClient)(nil)

	if err := dest.Close(context.Background()); err != nil {
		t.Fatalf("Close returned error: %v", err)
	}
}

func TestNormalizeSchemaForLoadMethod_RelaxesNullabilityForLoadJobs(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.loadMethod = loadMethodLoadJob

	input := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, Nullable: false},
			{Name: "name", DataType: schema.TypeString, Nullable: false},
		},
	}

	got := dest.normalizeSchemaForLoadMethod(input, nil)
	if got == input {
		t.Fatal("normalizeSchemaForLoadMethod should clone the schema for load jobs")
	}
	for _, col := range got.Columns {
		if !col.Nullable {
			t.Fatalf("column %q remained non-nullable in load-job mode", col.Name)
		}
	}
	if input.Columns[0].Nullable {
		t.Fatal("normalizeSchemaForLoadMethod should not mutate the input schema")
	}
}

func TestNormalizeSchemaForLoadMethod_PreservesCDCKeysCaseInsensitively(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.loadMethod = loadMethodLoadJob

	input := &schema.TableSchema{Columns: []schema.Column{
		{Name: "id", DataType: schema.TypeInt64, Nullable: false},
		{Name: "payload", DataType: schema.TypeString, Nullable: false},
	}}
	got := dest.normalizeSchemaForLoadMethod(input, []string{"ID"})
	if got.Columns[0].Nullable {
		t.Fatal("case-varied CDC key became nullable in load-job mode")
	}
	if !got.Columns[1].Nullable {
		t.Fatal("CDC payload remained required in load-job mode")
	}
}

func TestNormalizeSchemaForLoadMethod_KeepsStorageWriteSchema(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.loadMethod = loadMethodStorageWrite

	input := &schema.TableSchema{
		Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, Nullable: false},
		},
	}

	got := dest.normalizeSchemaForLoadMethod(input, nil)
	if got != input {
		t.Fatal("storage write mode should keep the original schema")
	}
	if got.Columns[0].Nullable {
		t.Fatal("storage write mode should preserve nullability")
	}
}

func TestWriteParallel_ForwardsTablePath(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:       "my_dataset.my_table",
		Parallelism: 2,
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.tablePath != "projects/my-project/datasets/my_dataset/tables/my_table/streams/_default" {
		t.Fatalf("AppendArrowStream tablePath = %q", stub.tablePath)
	}
}

func TestWriteParallel_UsesRequestedParallelismWithinLimit(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:       "my_dataset.my_table",
		Parallelism: 2,
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.parallelism != 2 {
		t.Fatalf("AppendArrowStream parallelism = %d, want 2", stub.parallelism)
	}
}

func TestWriteParallel_UsesPendingStreamsForAtomicCommit(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:        "my_dataset.my_table",
		Parallelism:  8,
		AtomicCommit: true,
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.pendingTablePath != "projects/my-project/datasets/my_dataset/tables/my_table" {
		t.Fatalf("AppendArrowPendingStreams tablePath = %q", stub.pendingTablePath)
	}
	if stub.pendingParallelism != 8 {
		t.Fatalf("AppendArrowPendingStreams parallelism = %d, want 8", stub.pendingParallelism)
	}
	if stub.tablePath != "" {
		t.Fatalf("default stream path should not be used when AtomicCommit=true, got %q", stub.tablePath)
	}
}

func TestSupportsAtomicCommitWrites(t *testing.T) {
	tests := []struct {
		name       string
		loadMethod bigQueryLoadMethod
		want       bool
	}{
		{name: "load job", loadMethod: loadMethodLoadJob, want: true},
		{name: "storage write", loadMethod: loadMethodStorageWrite, want: true},
		{name: "unset defaults to load job", loadMethod: "", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dest := NewBigQueryDestination()
			dest.loadMethod = tt.loadMethod
			if got := dest.SupportsAtomicCommitWrites(); got != tt.want {
				t.Fatalf("SupportsAtomicCommitWrites() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriteParallel_CapsParallelismForDefaultStream(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:       "my_dataset.my_table",
		Parallelism: 16,
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.parallelism != maxDefaultStreamParallelism {
		t.Fatalf("AppendArrowStream parallelism = %d, want %d", stub.parallelism, maxDefaultStreamParallelism)
	}
}

func TestWriteParallel_DefaultsParallelismWhenUnset(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table: "my_dataset.my_table",
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.parallelism != defaultWriteParallelism {
		t.Fatalf("AppendArrowStream parallelism = %d, want %d", stub.parallelism, defaultWriteParallelism)
	}
}

func TestWriteParallel_CapsParallelismForPendingStreams(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:        "my_dataset.my_table",
		Parallelism:  128,
		AtomicCommit: true,
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	stub := dest.storageArrowClient.(*stubStorageArrowAppender)
	if stub.pendingParallelism != maxPendingStreamParallelism {
		t.Fatalf(
			"AppendArrowPendingStreams parallelism = %d, want %d",
			stub.pendingParallelism,
			maxPendingStreamParallelism,
		)
	}
}

func TestWriteParallel_CancelsBridgeOnAppendError(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodStorageWrite
	dest.storageArrowClient = &stubStorageArrowAppender{appendErr: errors.New("append failed")}

	records := make(chan source.RecordBatchResult)

	done := make(chan error, 1)
	go func() {
		done <- dest.WriteParallel(context.Background(), records, destination.WriteOptions{
			Table: "my_dataset.my_table",
		})
	}()

	select {
	case err := <-done:
		if err == nil || err.Error() != "append failed" {
			t.Fatalf("WriteParallel error = %v, want append failed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteParallel did not return after append error")
	}
}

func TestWriteParallel_WaitsOnlyForMatchingPendingTable(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodLoadJob

	var gotDataset string
	var gotTable string
	dest.loadJobWriter = func(_ context.Context, dataset, table string, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
		gotDataset = dataset
		gotTable = table
		for range records {
		}
		return nil
	}

	otherCh := make(chan error, 1)
	targetCh := make(chan error, 1)
	targetCh <- nil
	dest.pendingTableErrs = map[string]chan error{
		"my-project.other_dataset.other_table": otherCh,
		"my-project.my_dataset.my_table":       targetCh,
	}

	records := make(chan source.RecordBatchResult)
	close(records)

	done := make(chan error, 1)
	go func() {
		done <- dest.WriteParallel(context.Background(), records, destination.WriteOptions{
			Table: "my_dataset.my_table",
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WriteParallel returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WriteParallel blocked on unrelated pending table state")
	}

	if _, ok := dest.pendingTableErrs["my-project.my_dataset.my_table"]; ok {
		t.Fatal("matching pending table state was not cleared")
	}
	if _, ok := dest.pendingTableErrs["my-project.other_dataset.other_table"]; !ok {
		t.Fatal("unrelated pending table state should remain")
	}
	if gotDataset != "my_dataset" || gotTable != "my_table" {
		t.Fatalf("load job writer got dataset=%q table=%q", gotDataset, gotTable)
	}
}

func TestWriteParallel_ClearsPendingTableAfterPrepareError(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	dest.loadMethod = loadMethodLoadJob
	dest.loadJobWriter = func(_ context.Context, _, _ string, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
		for range records {
		}
		return nil
	}

	targetCh := make(chan error, 1)
	targetCh <- errors.New("prepare failed")
	dest.pendingTableErrs = map[string]chan error{
		"my-project.my_dataset.my_table": targetCh,
	}

	records := make(chan source.RecordBatchResult)
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table: "my_dataset.my_table",
	})
	if err == nil || err.Error() != "failed to prepare table: prepare failed" {
		t.Fatalf("WriteParallel error = %v, want prepare failure", err)
	}

	if dest.pendingTableErrs != nil {
		if _, ok := dest.pendingTableErrs["my-project.my_dataset.my_table"]; ok {
			t.Fatal("failed pending table state was not cleared")
		}
	}

	done := make(chan error, 1)
	go func() {
		done <- dest.WriteParallel(context.Background(), records, destination.WriteOptions{
			Table: "my_dataset.my_table",
		})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second WriteParallel returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second WriteParallel blocked on drained pending table channel")
	}
}

func TestWriteParallel_UsesLoadJobsByDefault(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	var gotDataset string
	var gotTable string
	var gotBucket string
	var gotLoaderFileSize int
	var gotLoaderFileFormat string
	var gotParallelism int
	var gotStagingTable bool
	var batchCount int
	dest.loadJobWriter = func(_ context.Context, dataset, table string, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
		gotDataset = dataset
		gotTable = table
		gotBucket = opts.StagingBucket
		gotLoaderFileSize = opts.LoaderFileSize
		gotLoaderFileFormat = opts.LoaderFileFormat
		gotParallelism = opts.Parallelism
		gotStagingTable = opts.StagingTable
		for range records {
			batchCount++
		}
		return nil
	}

	records := make(chan source.RecordBatchResult, 2)
	records <- source.RecordBatchResult{}
	close(records)

	err := dest.WriteParallel(context.Background(), records, destination.WriteOptions{
		Table:            "my_dataset.my_table",
		Parallelism:      7,
		StagingTable:     true,
		StagingBucket:    "gs://bucket/prefix",
		LoaderFileSize:   1234,
		LoaderFileFormat: "jsonl",
	})
	if err != nil {
		t.Fatalf("WriteParallel returned error: %v", err)
	}

	if gotDataset != "my_dataset" || gotTable != "my_table" {
		t.Fatalf("load job writer got dataset=%q table=%q", gotDataset, gotTable)
	}
	if gotBucket != "gs://bucket/prefix" {
		t.Fatalf("load job writer got staging bucket %q", gotBucket)
	}
	if gotLoaderFileSize != 1234 {
		t.Fatalf("load job writer got loader file size %d", gotLoaderFileSize)
	}
	if gotLoaderFileFormat != "jsonl" {
		t.Fatalf("load job writer got loader file format %q", gotLoaderFileFormat)
	}
	if gotParallelism != 7 {
		t.Fatalf("load job writer got parallelism %d", gotParallelism)
	}
	if !gotStagingTable {
		t.Fatal("load job writer did not receive staging table flag")
	}
	if batchCount != 1 {
		t.Fatalf("load job writer consumed %d batches, want 1", batchCount)
	}
}

func TestFormatBigQueryValue(t *testing.T) {
	ts := time.Date(2024, 1, 2, 3, 4, 5, 6_000, time.UTC)
	tsPtr := &ts

	tests := []struct {
		name    string
		in      any
		keyType schema.DataType
		want    string
	}{
		{name: "time", in: ts, keyType: schema.TypeTimestampTZ, want: "TIMESTAMP '2024-01-02 03:04:05.000006'"},
		{name: "time_ptr", in: tsPtr, keyType: schema.TypeTimestampTZ, want: "TIMESTAMP '2024-01-02 03:04:05.000006'"},
		{name: "time_ptr_nil", in: (*time.Time)(nil), keyType: schema.TypeTimestampTZ, want: "NULL"},
		{name: "time_date", in: ts, keyType: schema.TypeDate, want: "DATE '2024-01-02'"},
		{name: "time_ptr_date", in: tsPtr, keyType: schema.TypeDate, want: "DATE '2024-01-02'"},
		{name: "string", in: "abc", keyType: schema.TypeString, want: "'abc'"},
		{name: "int", in: int(7), keyType: schema.TypeInt64, want: "7"},
		{name: "int32", in: int32(8), keyType: schema.TypeInt32, want: "8"},
		{name: "int64", in: int64(9), keyType: schema.TypeInt64, want: "9"},
		{name: "float32", in: float32(1.25), keyType: schema.TypeFloat32, want: "1.25"},
		{name: "float64", in: float64(2.5), keyType: schema.TypeFloat64, want: "2.5"},
		{name: "default", in: true, keyType: schema.TypeUnknown, want: "'true'"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := formatBigQueryValue(tt.in, tt.keyType)
			if got != tt.want {
				t.Fatalf("formatBigQueryValue(%T) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestBuildDeleteInsertTransactionScript(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	opts := destination.DeleteInsertOptions{
		StagingTable:       "staging_ds.staging_tbl",
		TargetTable:        "target_ds.target_tbl",
		IncrementalKey:     "ts",
		IncrementalKeyType: schema.TypeInt64,
		IntervalStart:      int64(1),
		IntervalEnd:        int64(10),
		Columns:            []string{"id", "ts", "name"},
		PrimaryKeys:        []string{"id"},
	}

	deleteSQL, insertSQL := dest.buildDeleteInsertStatements("my-project", "staging_ds", "staging_tbl", "target_ds", "target_tbl", opts)
	got := buildBigQueryTransactionScript(deleteSQL, insertSQL)
	want := "BEGIN TRANSACTION;\n" +
		"DELETE FROM `my-project`.`target_ds`.`target_tbl` WHERE `ts` >= 1 AND `ts` <= 10;\n" +
		"INSERT INTO `my-project`.`target_ds`.`target_tbl` (`id`, `ts`, `name`) SELECT `id`, `ts`, `name` FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `id` ORDER BY `ts` DESC) = 1;\n" +
		"COMMIT TRANSACTION;"
	if got != want {
		t.Fatalf("transaction script =\n%s\nwant:\n%s", got, want)
	}
}

func TestParseAlterColumnTypeSQL(t *testing.T) {
	table, column, newType, ok := parseAlterColumnTypeSQL("ALTER TABLE my_dataset.my_table ALTER COLUMN `age` SET DATA TYPE STRING")
	if !ok {
		t.Fatal("expected ALTER COLUMN TYPE SQL to parse")
	}
	if table != "my_dataset.my_table" || column != "age" || newType != "STRING" {
		t.Fatalf("unexpected parse result: table=%q column=%q newType=%q", table, column, newType)
	}
}

func TestParseAlterColumnTypesSQL_MultiClause(t *testing.T) {
	// A comma inside a type (NUMERIC(10,2)) must not be treated as a clause boundary.
	sql := "ALTER TABLE my_dataset.my_table " +
		"ALTER COLUMN `a` SET DATA TYPE STRING, " +
		"ALTER COLUMN `b` SET DATA TYPE NUMERIC(10,2), " +
		"ALTER COLUMN `c` SET DATA TYPE INT64"

	table, changes, ok := parseAlterColumnTypesSQL(sql)
	if !ok {
		t.Fatal("expected multi-clause ALTER to parse")
	}
	if table != "my_dataset.my_table" {
		t.Fatalf("unexpected table: %q", table)
	}
	want := []alterTypeChange{
		{column: "a", newType: "STRING"},
		{column: "b", newType: "NUMERIC(10,2)"},
		{column: "c", newType: "INT64"},
	}
	if len(changes) != len(want) {
		t.Fatalf("expected %d changes, got %d: %#v", len(want), len(changes), changes)
	}
	for i, w := range want {
		if changes[i] != w {
			t.Fatalf("change %d = %#v, want %#v", i, changes[i], w)
		}
	}
}

func TestParseAlterColumnTypesSQL_Invalid(t *testing.T) {
	for _, sql := range []string{
		"DROP TABLE my_dataset.my_table",
		"ALTER TABLE my_dataset.my_table ADD COLUMN foo STRING",
		"ALTER TABLE my_dataset.my_table ALTER COLUMN `a` RENAME TO `b`",
	} {
		if _, _, ok := parseAlterColumnTypesSQL(sql); ok {
			t.Fatalf("expected %q not to parse as ALTER COLUMN TYPE", sql)
		}
	}
}

func TestBatchAlterColumnTypesSQL_RoundTrip(t *testing.T) {
	d := &Dialect{}
	cols := []schema.Column{
		{Name: "a", DataType: schema.TypeString},
		{Name: "b", DataType: schema.TypeInt64},
		{Name: "c", DataType: schema.TypeDecimal, Precision: 10, Scale: 2},
	}

	sql := d.BatchAlterColumnTypesSQL("ds.t", cols)

	if strings.Count(sql, "ALTER TABLE") != 1 {
		t.Fatalf("expected a single ALTER TABLE statement: %s", sql)
	}
	for _, want := range []string{
		"ALTER COLUMN `a` SET DATA TYPE STRING",
		"ALTER COLUMN `b` SET DATA TYPE INT64",
		"ALTER COLUMN `c` SET DATA TYPE NUMERIC(10,2)",
	} {
		if !contains(sql, want) {
			t.Fatalf("batch SQL missing %q:\n%s", want, sql)
		}
	}

	// The rendered statement must parse back into the same changes.
	table, changes, ok := parseAlterColumnTypesSQL(sql)
	if !ok || table != "ds.t" || len(changes) != 3 {
		t.Fatalf("round-trip failed: table=%q changes=%#v ok=%v", table, changes, ok)
	}
	if changes[2] != (alterTypeChange{column: "c", newType: "NUMERIC(10,2)"}) {
		t.Fatalf("comma-bearing type did not round-trip: %#v", changes[2])
	}
}

func TestBatchAlterColumnTypesSQL_Empty(t *testing.T) {
	if sql := (&Dialect{}).BatchAlterColumnTypesSQL("ds.t", nil); sql != "" {
		t.Fatalf("expected empty SQL for no columns, got %q", sql)
	}
}

// End-to-end: the real BigQuery Dialect run through the real BuildMigration must
// collapse multiple type changes into ONE statement (that our parser accepts).
func TestBuildMigration_BigQueryBatchesTypeChanges(t *testing.T) {
	comparison := &schemaevolution.SchemaComparison{
		HasChanges: true,
		Changes: []schemaevolution.SchemaChange{
			{Type: schemaevolution.ChangeWidenType, ColumnName: "a", OldColumn: &schema.Column{Name: "a", DataType: schema.TypeInt32}, NewColumn: schema.Column{Name: "a", DataType: schema.TypeString}},
			{Type: schemaevolution.ChangeWidenType, ColumnName: "b", OldColumn: &schema.Column{Name: "b", DataType: schema.TypeInt32}, NewColumn: schema.Column{Name: "b", DataType: schema.TypeString}},
			{Type: schemaevolution.ChangeWidenType, ColumnName: "c", OldColumn: &schema.Column{Name: "c", DataType: schema.TypeInt32}, NewColumn: schema.Column{Name: "c", DataType: schema.TypeString}},
		},
	}

	stmts, _ := destination.BuildMigration(&Dialect{}, "my_dataset.my_table", comparison)
	if len(stmts) != 1 {
		t.Fatalf("expected a single batched ALTER statement, got %d: %v", len(stmts), stmts)
	}

	table, changes, ok := parseAlterColumnTypesSQL(stmts[0])
	if !ok || table != "my_dataset.my_table" || len(changes) != 3 {
		t.Fatalf("batched statement did not round-trip: table=%q changes=%#v ok=%v\nSQL: %s", table, changes, ok, stmts[0])
	}
	for _, c := range changes {
		if c.newType != "STRING" {
			t.Fatalf("expected STRING target for %q, got %q", c.column, c.newType)
		}
	}
}

func TestBuildBatchAlterColumnTypeRewriteSQL(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	meta := &bigquery.TableMetadata{
		Schema: bigquery.Schema{
			{Name: "id", Type: bigquery.IntegerFieldType},
			{Name: "a", Type: bigquery.IntegerFieldType},
			{Name: "b", Type: bigquery.IntegerFieldType},
		},
	}

	sql, err := dest.buildBatchAlterColumnTypeRewriteSQL(
		"my-project", "my_dataset", "my_table",
		map[string]string{"a": "STRING", "b": "STRING"}, meta,
	)
	if err != nil {
		t.Fatalf("buildBatchAlterColumnTypeRewriteSQL returned error: %v", err)
	}
	// All changed columns cast in ONE rewrite; unchanged column passed through.
	if strings.Count(sql, "CREATE OR REPLACE TABLE") != 1 {
		t.Fatalf("expected a single rewrite statement:\n%s", sql)
	}
	for _, want := range []string{"CAST(`a` AS STRING) AS `a`", "CAST(`b` AS STRING) AS `b`", "`id`"} {
		if !contains(sql, want) {
			t.Fatalf("rewrite SQL missing %q:\n%s", want, sql)
		}
	}

	if _, err := dest.buildBatchAlterColumnTypeRewriteSQL(
		"my-project", "my_dataset", "my_table",
		map[string]string{"missing": "STRING"}, meta,
	); err == nil {
		t.Fatal("expected error when a changed column is absent from the table")
	}
}

func TestNormalizeBigQueryDecimalPrecisionScale(t *testing.T) {
	precision, scale := normalizeBigQueryDecimalPrecisionScale(bigquery.NumericFieldType, 0, 0)
	if precision != 38 || scale != 9 {
		t.Fatalf("NUMERIC(0,0) normalized to (%d,%d), want (38,9)", precision, scale)
	}

	precision, scale = normalizeBigQueryDecimalPrecisionScale(bigquery.BigNumericFieldType, 0, 0)
	if precision != 76 || scale != 38 {
		t.Fatalf("BIGNUMERIC(0,0) normalized to (%d,%d), want (76,38)", precision, scale)
	}
}

func TestBuildAlterColumnTypeRewriteSQL(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	meta := &bigquery.TableMetadata{
		Schema: bigquery.Schema{
			{Name: "id", Type: bigquery.IntegerFieldType},
			{Name: "age", Type: bigquery.IntegerFieldType},
			{Name: "name", Type: bigquery.StringFieldType},
		},
		Clustering: &bigquery.Clustering{Fields: []string{"id"}},
		TimePartitioning: &bigquery.TimePartitioning{
			Field: "created_at",
		},
	}

	sql, err := dest.buildAlterColumnTypeRewriteSQL("my-project", "my_dataset", "my_table", "age", "STRING", meta)
	if err != nil {
		t.Fatalf("buildAlterColumnTypeRewriteSQL returned error: %v", err)
	}
	if !contains(sql, "CREATE OR REPLACE TABLE `my-project`.`my_dataset`.`my_table`") {
		t.Fatalf("rewrite SQL missing table header:\n%s", sql)
	}
	if !contains(sql, "PARTITION BY DATE(`created_at`)") {
		t.Fatalf("rewrite SQL missing partition clause:\n%s", sql)
	}
	if !contains(sql, "CLUSTER BY `id`") {
		t.Fatalf("rewrite SQL missing cluster clause:\n%s", sql)
	}
	if !contains(sql, "CAST(`age` AS STRING) AS `age`") {
		t.Fatalf("rewrite SQL missing cast expression:\n%s", sql)
	}
}

func TestBuildAlterColumnTypeRewriteSQL_DatePartitionNotWrapped(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	meta := &bigquery.TableMetadata{
		Schema: bigquery.Schema{
			{Name: "day", Type: bigquery.DateFieldType},
			{Name: "age", Type: bigquery.IntegerFieldType},
		},
		TimePartitioning: &bigquery.TimePartitioning{
			Field: "day",
		},
	}

	sql, err := dest.buildAlterColumnTypeRewriteSQL("my-project", "my_dataset", "my_table", "age", "STRING", meta)
	if err != nil {
		t.Fatalf("buildAlterColumnTypeRewriteSQL returned error: %v", err)
	}
	if !contains(sql, "PARTITION BY `day`") {
		t.Fatalf("DATE partition column should be referenced bare:\n%s", sql)
	}
	if contains(sql, "PARTITION BY DATE(`day`)") {
		t.Fatalf("DATE partition column must not be wrapped in DATE():\n%s", sql)
	}
}

func TestBuildAlterColumnTypeRewriteSQL_KeepsGranularityAndRange(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"
	cols := bigquery.Schema{
		{Name: "ts", Type: bigquery.TimestampFieldType},
		{Name: "n", Type: bigquery.IntegerFieldType},
		{Name: "age", Type: bigquery.IntegerFieldType},
	}

	tests := map[string]*bigquery.TableMetadata{
		"PARTITION BY TIMESTAMP_TRUNC(`ts`, HOUR)": {
			Schema: cols, TimePartitioning: &bigquery.TimePartitioning{Field: "ts", Type: bigquery.HourPartitioningType},
		},
		"PARTITION BY RANGE_BUCKET(`n`, GENERATE_ARRAY(0, 100, 10))": {
			Schema: cols, RangePartitioning: &bigquery.RangePartitioning{Field: "n", Range: &bigquery.RangePartitioningRange{Start: 0, End: 100, Interval: 10}},
		},
	}
	for want, meta := range tests {
		sql, err := dest.buildAlterColumnTypeRewriteSQL("my-project", "my_dataset", "my_table", "age", "STRING", meta)
		if err != nil {
			t.Fatalf("buildAlterColumnTypeRewriteSQL returned error: %v", err)
		}
		if !contains(sql, want) {
			t.Fatalf("rewrite SQL missing %q:\n%s", want, sql)
		}
	}
}

func TestPartitionByClause(t *testing.T) {
	tests := []struct {
		partitionBy string
		fieldType   bigquery.FieldType
		want        string
	}{
		{"day", bigquery.DateFieldType, "PARTITION BY `day`\n"},
		{"created_at", bigquery.TimestampFieldType, "PARTITION BY DATE(`created_at`)\n"},
		{"created_at", "", "PARTITION BY DATE(`created_at`)\n"},
		{"DATE(created_at)", bigquery.DateTimeFieldType, "PARTITION BY DATE(`created_at`)\n"},
		{"TIMESTAMP_TRUNC(ts, DAY)", bigquery.DateFieldType, "PARTITION BY `ts`\n"},
		{"TIMESTAMP_TRUNC(ts, HOUR)", bigquery.TimestampFieldType, "PARTITION BY TIMESTAMP_TRUNC(`ts`, HOUR)\n"},
		{"TIMESTAMP_TRUNC(ts, MONTH)", bigquery.DateTimeFieldType, "PARTITION BY DATETIME_TRUNC(`ts`, MONTH)\n"},
		{"DATE_TRUNC(day, YEAR)", bigquery.DateFieldType, "PARTITION BY DATE_TRUNC(`day`, YEAR)\n"},
		{"RANGE_BUCKET(id, GENERATE_ARRAY(0, 1000, 10))", bigquery.IntegerFieldType, "PARTITION BY RANGE_BUCKET(`id`, GENERATE_ARRAY(0, 1000, 10))\n"},
	}
	for _, tt := range tests {
		tp, rp, err := bigQueryPartitioning(tt.partitionBy)
		if err != nil {
			t.Fatalf("bigQueryPartitioning(%q): %v", tt.partitionBy, err)
		}
		if got := partitionByClause(tp, rp, tt.fieldType); got != tt.want {
			t.Errorf("partitionByClause(%q, %s) = %q, want %q", tt.partitionBy, tt.fieldType, got, tt.want)
		}
	}
}

func TestBuildMergePartitionPruning(t *testing.T) {
	meta := &bigquery.TableMetadata{
		Schema: bigquery.Schema{
			{Name: "id", Type: bigquery.IntegerFieldType},
			{Name: "day", Type: bigquery.DateFieldType},
			{Name: "created_at", Type: bigquery.TimestampFieldType},
		},
		TimePartitioning: &bigquery.TimePartitioning{Field: "day"},
	}

	pruning := buildMergePartitionPruning(meta, []string{"id", "DAY"})
	if pruning == nil {
		t.Fatal("expected pruning when the partition column is part of the primary key")
	}
	if pruning.Column != "day" || !pruning.IsDate {
		t.Fatalf("unexpected pruning config: %+v", pruning)
	}

	if got := buildMergePartitionPruning(meta, []string{"id"}); got != nil {
		t.Fatalf("expected no pruning when partition column is not part of primary key, got %+v", got)
	}

	meta.TimePartitioning.Field = "created_at"
	pruning = buildMergePartitionPruning(meta, []string{"id", "created_at"})
	if pruning == nil {
		t.Fatal("expected pruning for timestamp partition primary key")
	}
	if pruning.Column != "created_at" || pruning.IsDate {
		t.Fatalf("unexpected timestamp pruning config: %+v", pruning)
	}

	meta.TimePartitioning.Field = ""
	if got := buildMergePartitionPruning(meta, []string{"id", "created_at"}); got != nil {
		t.Fatalf("expected no pruning for ingestion-time partitioned table, got %+v", got)
	}

	if !hasCastForColumn(map[string]string{"Day": "DATE"}, "day") {
		t.Fatal("expected cast map lookup to be case-insensitive")
	}
}

func TestNonNullablePKColumns(t *testing.T) {
	targetMeta := &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "ID", Type: bigquery.IntegerFieldType, Required: true},
		{Name: "tenant_id", Type: bigquery.StringFieldType, Required: true},
		{Name: "region", Type: bigquery.StringFieldType},
	}}

	got := nonNullablePKColumns(targetMeta, nil, []string{"id", "tenant_id", "region"})
	if !got["id"] || !got["tenant_id"] {
		t.Fatalf("expected required PK columns id and tenant_id, got %v", got)
	}
	if got["region"] {
		t.Fatalf("nullable PK column must not be reported as non-nullable, got %v", got)
	}

	if got := nonNullablePKColumns(targetMeta, nil, []string{"region"}); got != nil {
		t.Fatalf("expected nil when no PK column is required, got %v", got)
	}
	if got := nonNullablePKColumns(nil, nil, []string{"id"}); got != nil {
		t.Fatalf("expected nil for missing schema, got %v", got)
	}

	// A relaxed (all-NULLABLE) target must still qualify when the ingestion
	// schema declares the key NOT NULL — staging then holds no NULL keys.
	relaxedMeta := &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "id", Type: bigquery.IntegerFieldType},
	}}
	tableSchema := &schema.TableSchema{Columns: []schema.Column{
		{Name: "ID", DataType: schema.TypeInt64, Nullable: false},
	}}
	got = nonNullablePKColumns(relaxedMeta, tableSchema, []string{"id"})
	if !got["id"] {
		t.Fatalf("expected NOT NULL ingestion schema column to qualify, got %v", got)
	}
}

func TestBuildMergeSQL(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	t.Run("single_pk", func(t *testing.T) {
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, []string{"id", "name", "updated_at"}, nil, "")

		if !contains(sql, "MERGE `my-project`.`target_ds`.`target_tbl` AS t\n") {
			t.Fatalf("sql missing merge header:\n%s", sql)
		}
		if !contains(sql, "USING (SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `id`) = 1) AS s\n") {
			t.Fatalf("sql missing using clause with dedup:\n%s", sql)
		}
		if !contains(sql, "ON (t.`id` = s.`id` OR (t.`id` IS NULL AND s.`id` IS NULL))\n") {
			t.Fatalf("sql missing on clause:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED THEN\n") || !contains(sql, "UPDATE SET") {
			t.Fatalf("sql missing matched update:\n%s", sql)
		}
		if contains(sql, "UPDATE SET t.`id` = s.`id`") {
			t.Fatalf("sql should not update primary key column:\n%s", sql)
		}
		if !contains(sql, "t.`name` = s.`name`") || !contains(sql, "t.`updated_at` = s.`updated_at`") {
			t.Fatalf("sql missing update columns:\n%s", sql)
		}
		if !contains(sql, "WHEN NOT MATCHED THEN\n") || !contains(sql, "INSERT (`id`, `name`, `updated_at`)") {
			t.Fatalf("sql missing insert clause:\n%s", sql)
		}
		if !contains(sql, "VALUES (s.`id`, s.`name`, s.`updated_at`)") {
			t.Fatalf("sql missing insert values:\n%s", sql)
		}
	})

	t.Run("all_columns_are_pk_no_update", func(t *testing.T) {
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, []string{"id"}, nil, "")
		if contains(sql, "WHEN MATCHED THEN") {
			t.Fatalf("sql should not include matched update when there are no non-PK columns:\n%s", sql)
		}
		if !contains(sql, "WHEN NOT MATCHED THEN\n") {
			t.Fatalf("sql missing insert clause:\n%s", sql)
		}
	})

	t.Run("on_clause_is_null_safe_single_pk", func(t *testing.T) {
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, []string{"id", "name"}, nil, "")

		if !contains(sql, "ON (t.`id` = s.`id` OR (t.`id` IS NULL AND s.`id` IS NULL))\n") {
			t.Fatalf("sql missing null-safe on clause:\n%s", sql)
		}
		if contains(sql, "ON t.`id` = s.`id`\n") {
			t.Fatalf("sql should not use bare equality ON clause:\n%s", sql)
		}
	})

	t.Run("on_clause_is_null_safe_composite_pk", func(t *testing.T) {
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"tenant_id", "user_id"}, []string{"tenant_id", "user_id", "value"}, nil, "")

		expected := "ON (t.`tenant_id` = s.`tenant_id` OR (t.`tenant_id` IS NULL AND s.`tenant_id` IS NULL)) AND (t.`user_id` = s.`user_id` OR (t.`user_id` IS NULL AND s.`user_id` IS NULL))\n"
		if !contains(sql, expected) {
			t.Fatalf("sql missing null-safe composite on clause:\n%s", sql)
		}
		if contains(sql, "ON t.`tenant_id` = s.`tenant_id` AND t.`user_id` = s.`user_id`\n") {
			t.Fatalf("sql should not use bare equality composite ON clause:\n%s", sql)
		}
	})

	t.Run("bare_equality_for_required_pk", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPartitionPruning(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, []string{"id", "name"}, nil, "",
			map[string]bool{"id": true}, nil,
		)

		want := strings.Join([]string{
			"MERGE `my-project`.`target_ds`.`target_tbl` AS t",
			"USING (SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `id`) = 1) AS s",
			"ON t.`id` = s.`id`",
			"WHEN MATCHED THEN",
			"  UPDATE SET t.`name` = s.`name`",
			"WHEN NOT MATCHED THEN",
			"  INSERT (`id`, `name`)",
			"  VALUES (s.`id`, s.`name`)",
		}, "\n")
		if sql != want {
			t.Fatalf("unexpected merge SQL:\ngot:\n%s\n\nwant:\n%s", sql, want)
		}
	})

	t.Run("incremental_predicate_is_added_to_on_clause", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPredicate(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, []string{"id", "event_date", "name"}, nil, "",
			map[string]bool{"id": true}, nil, "t.`event_date` >= DATE '2026-07-01'", false,
		)

		if !contains(sql, "ON t.`id` = s.`id` AND (t.`event_date` >= DATE '2026-07-01')\n") {
			t.Fatalf("sql missing incremental predicate in ON clause:\n%s", sql)
		}
	})

	t.Run("mixed_required_and_nullable_pks", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPartitionPruning(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"tenant_id", "user_id"}, []string{"tenant_id", "user_id", "value"}, nil, "",
			map[string]bool{"tenant_id": true}, nil,
		)

		want := strings.Join([]string{
			"MERGE `my-project`.`target_ds`.`target_tbl` AS t",
			"USING (SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `tenant_id`, `user_id`) = 1) AS s",
			"ON t.`tenant_id` = s.`tenant_id` AND (t.`user_id` = s.`user_id` OR (t.`user_id` IS NULL AND s.`user_id` IS NULL))",
			"WHEN MATCHED THEN",
			"  UPDATE SET t.`value` = s.`value`",
			"WHEN NOT MATCHED THEN",
			"  INSERT (`tenant_id`, `user_id`, `value`)",
			"  VALUES (s.`tenant_id`, s.`user_id`, s.`value`)",
		}, "\n")
		if sql != want {
			t.Fatalf("unexpected merge SQL:\ngot:\n%s\n\nwant:\n%s", sql, want)
		}
	})

	t.Run("required_pk_lookup_is_case_insensitive", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPartitionPruning(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"ID"}, []string{"ID", "name"}, nil, "",
			map[string]bool{"id": true}, nil,
		)

		want := strings.Join([]string{
			"MERGE `my-project`.`target_ds`.`target_tbl` AS t",
			"USING (SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `ID`) = 1) AS s",
			"ON t.`ID` = s.`ID`",
			"WHEN MATCHED THEN",
			"  UPDATE SET t.`name` = s.`name`",
			"WHEN NOT MATCHED THEN",
			"  INSERT (`ID`, `name`)",
			"  VALUES (s.`ID`, s.`name`)",
		}, "\n")
		if sql != want {
			t.Fatalf("unexpected merge SQL:\ngot:\n%s\n\nwant:\n%s", sql, want)
		}
	})

	t.Run("with_cast_map", func(t *testing.T) {
		castMap := map[string]string{"day": "STRING"}
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id", "day"}, []string{"id", "day", "amount"}, castMap, "")

		if !contains(sql, "(t.`day` = CAST(s.`day` AS STRING) OR (t.`day` IS NULL AND CAST(s.`day` AS STRING) IS NULL))") {
			t.Fatalf("sql missing cast in ON clause:\n%s", sql)
		}
		if !contains(sql, "t.`amount` = s.`amount`") {
			t.Fatalf("sql should not cast non-mismatched columns:\n%s", sql)
		}
		if !contains(sql, "CAST(s.`day` AS STRING)") {
			t.Fatalf("sql missing cast in INSERT values:\n%s", sql)
		}
		if !contains(sql, "(t.`id` = s.`id` OR (t.`id` IS NULL AND s.`id` IS NULL))") {
			t.Fatalf("sql missing null-safe on clause for non-cast pk:\n%s", sql)
		}
	})

	t.Run("cdc_mode", func(t *testing.T) {
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, []string{"id", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"}, nil, "")

		if !contains(sql, "SELECT la.`id`, act.`name`, la.`_cdc_lsn`, la.`_cdc_deleted`, la.`_cdc_synced_at`, act.`_cdc_lsn` IS NOT NULL AS `__ingestr_has_active`, act.`_cdc_lsn` AS `__ingestr_active_lsn`") {
			t.Fatalf("sql missing composed source columns (data from latest active, CDC from latest overall):\n%s", sql)
		}
		if !contains(sql, "ORDER BY `_cdc_lsn` DESC, `_cdc_deleted` DESC) = 1) AS la") {
			t.Fatalf("sql missing latest-overall dedup:\n%s", sql)
		}
		if !contains(sql, "WHERE `_cdc_deleted` = false QUALIFY ROW_NUMBER() OVER (PARTITION BY `id` ORDER BY `_cdc_lsn` DESC) = 1) AS act") {
			t.Fatalf("sql missing latest-active dedup:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` > t.`_cdc_lsn` OR (s.`_cdc_lsn` = t.`_cdc_lsn` AND s.`_cdc_deleted` = true AND COALESCE(t.`_cdc_deleted`, false) = false)) AND (s.`_cdc_deleted` = false OR (s.`__ingestr_has_active` AND (t.`_cdc_lsn` IS NULL OR s.`__ingestr_active_lsn` >= t.`_cdc_lsn`))) THEN\n  UPDATE SET t.`name` = s.`name`") {
			t.Fatalf("sql missing full update for active or update-then-deleted rows:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` > t.`_cdc_lsn` OR (s.`_cdc_lsn` = t.`_cdc_lsn` AND s.`_cdc_deleted` = true AND COALESCE(t.`_cdc_deleted`, false) = false)) AND s.`_cdc_deleted` = true THEN\n  UPDATE SET t.`_cdc_deleted` = true, t.`_cdc_lsn` = s.`_cdc_lsn`, t.`_cdc_synced_at` = s.`_cdc_synced_at`") {
			t.Fatalf("sql missing CDC-only update for delete-only windows:\n%s", sql)
		}
		if !contains(sql, "WHEN NOT MATCHED THEN\n  INSERT (`id`, `name`, `_cdc_lsn`, `_cdc_deleted`, `_cdc_synced_at`)") {
			t.Fatalf("sql missing insert clause materializing CDC tombstones:\n%s", sql)
		}
		if contains(sql, "WHEN NOT MATCHED AND (s.`_cdc_deleted` = false OR s.`__ingestr_has_active`) THEN") {
			t.Fatalf("sql still drops delete-only tombstones:\n%s", sql)
		}
	})

	t.Run("cdc_mode_internal_alias_collision", func(t *testing.T) {
		columns := []string{
			"id",
			"payload",
			"__INGESTR_HAS_ACTIVE",
			"__ingestr_has_active_2",
			"__INGESTR_ACTIVE_LSN",
			"__ingestr_active_lsn_2",
			"_cdc_lsn",
			"_cdc_deleted",
			"_cdc_synced_at",
		}
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, columns, nil, "")

		if !contains(sql, "act.`_cdc_lsn` IS NOT NULL AS `__ingestr_has_active_3`") {
			t.Fatalf("sql did not allocate a collision-free active marker:\n%s", sql)
		}
		if !contains(sql, "s.`_cdc_deleted` = false OR (s.`__ingestr_has_active_3`") {
			t.Fatalf("sql did not reference the allocated active marker:\n%s", sql)
		}
		if !contains(sql, "act.`_cdc_lsn` AS `__ingestr_active_lsn_3`") || !contains(sql, "s.`__ingestr_active_lsn_3` >= t.`_cdc_lsn`") {
			t.Fatalf("sql did not allocate and reference a collision-free active LSN:\n%s", sql)
		}
		if !contains(sql, "act.`__INGESTR_HAS_ACTIVE`, act.`__ingestr_has_active_2`") {
			t.Fatalf("sql dropped colliding user columns from the active image:\n%s", sql)
		}
		if !contains(sql, "t.`__INGESTR_HAS_ACTIVE` = s.`__INGESTR_HAS_ACTIVE`") || !contains(sql, "t.`__ingestr_has_active_2` = s.`__ingestr_has_active_2`") {
			t.Fatalf("sql did not update colliding user columns:\n%s", sql)
		}
	})

	t.Run("cdc_incremental_predicate_is_not_part_of_key_match", func(t *testing.T) {
		predicate := "t.`id` > 100"
		sql := dest.buildMergeSQLWithPredicate(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, []string{"id", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"}, nil, "",
			map[string]bool{"id": true}, nil, predicate, false,
		)

		if !contains(sql, "ON t.`id` = s.`id`\n") {
			t.Fatalf("CDC merge must match existing rows by primary key:\n%s", sql)
		}
		if contains(sql, "ON t.`id` = s.`id` AND ("+predicate+")") {
			t.Fatalf("incremental predicate in CDC key match can turn an existing row into an insert:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED AND ("+predicate+") AND (t.`_cdc_lsn` IS NULL") {
			t.Fatalf("CDC matched update does not apply the incremental predicate:\n%s", sql)
		}
	})

	t.Run("cdc_hard_delete_mode", func(t *testing.T) {
		columns := []string{"id", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at", "_cdc_unchanged_cols"}
		sql := dest.buildMergeSQLWithPredicate(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, columns, nil, "", map[string]bool{"id": true}, nil, "", true,
		)

		want := "MERGE `my-project`.`target_ds`.`target_tbl` AS t\n" +
			"USING (SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `id` ORDER BY `_cdc_lsn` DESC, `_cdc_deleted` DESC) = 1) AS s\n" +
			"ON t.`id` = s.`id`\n" +
			"WHEN MATCHED AND s.`_cdc_deleted` = true AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` >= t.`_cdc_lsn`) THEN\n" +
			"  DELETE\n" +
			"WHEN MATCHED AND s.`_cdc_deleted` = false AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` > t.`_cdc_lsn`) THEN\n" +
			"  UPDATE SET t.`name` = IF('name' IN UNNEST(IFNULL(JSON_EXTRACT_STRING_ARRAY(LOWER(s.`_cdc_unchanged_cols`)), [])), t.`name`, s.`name`), t.`_cdc_lsn` = s.`_cdc_lsn`, t.`_cdc_deleted` = s.`_cdc_deleted`, t.`_cdc_synced_at` = s.`_cdc_synced_at`\n" +
			"WHEN NOT MATCHED AND s.`_cdc_deleted` = false THEN\n" +
			"  INSERT (`id`, `name`, `_cdc_lsn`, `_cdc_deleted`, `_cdc_synced_at`)\n" +
			"  VALUES (s.`id`, s.`name`, s.`_cdc_lsn`, s.`_cdc_deleted`, s.`_cdc_synced_at`)"
		if sql != want {
			t.Fatalf("unexpected hard-delete merge SQL:\ngot:\n%s\n\nwant:\n%s", sql, want)
		}
	})

	t.Run("cdc_hard_delete_mode_applies_predicate_and_pruning", func(t *testing.T) {
		predicate := "t.`id` > 100"
		sql := dest.buildMergeSQLWithPredicate(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id", "day"}, []string{"id", "day", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"}, nil, "",
			map[string]bool{"id": true, "day": true}, &mergePartitionPruning{Column: "day", IsDate: true}, predicate, true,
		)

		if !contains(sql, "ON t.`id` = s.`id` AND t.`day` = s.`day` AND (t.`day` BETWEEN _ingestr_merge_partition_min AND _ingestr_merge_partition_max OR (_ingestr_merge_partition_has_null AND t.`day` IS NULL))\n") {
			t.Fatalf("hard-delete merge must keep PK match plus partition pruning, without the predicate:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED AND ("+predicate+") AND s.`_cdc_deleted` = true AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` >= t.`_cdc_lsn`) THEN\n  DELETE\n") {
			t.Fatalf("hard delete does not apply the incremental predicate:\n%s", sql)
		}
		if !contains(sql, "WHEN MATCHED AND ("+predicate+") AND s.`_cdc_deleted` = false AND (t.`_cdc_lsn` IS NULL OR s.`_cdc_lsn` > t.`_cdc_lsn`) THEN\n  UPDATE SET") {
			t.Fatalf("hard-delete upsert does not apply the incremental predicate:\n%s", sql)
		}
		if contains(sql, "__ingestr_has_active") || contains(sql, "AS act") {
			t.Fatalf("hard-delete merge should not compose the latest active image:\n%s", sql)
		}
	})

	t.Run("cdc_hard_delete_flag_leaves_soft_and_non_cdc_sql_unchanged", func(t *testing.T) {
		cdcColumns := []string{"id", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"}
		soft := dest.buildMergeSQLWithPredicate("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, cdcColumns, nil, "", nil, nil, "", false)
		if soft != dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, cdcColumns, nil, "") {
			t.Fatalf("soft CDC merge SQL changed")
		}

		plainColumns := []string{"id", "name"}
		plainHard := dest.buildMergeSQLWithPredicate("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, plainColumns, nil, "", nil, nil, "", true)
		if plainHard != dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl", []string{"id"}, plainColumns, nil, "") {
			t.Fatalf("hard-delete flag must not affect non-CDC merges:\n%s", plainHard)
		}
	})

	t.Run("cdc_mode_unchanged_cols_cased_columns", func(t *testing.T) {
		// The source emits _cdc_unchanged_cols with source-side (lower-case)
		// column names; a destination table created with cased columns must
		// still match them, so the containment check compares lower-cased.
		columns := []string{"id", "Name", "CONFIG_DATA", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at", "_cdc_unchanged_cols"}
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, columns, nil, "")

		if !contains(sql, "t.`CONFIG_DATA` = IF('config_data' IN UNNEST(IFNULL(JSON_EXTRACT_STRING_ARRAY(LOWER(s.`_cdc_unchanged_cols`)), [])), t.`CONFIG_DATA`, s.`CONFIG_DATA`)") {
			t.Fatalf("sql missing case-normalized unchanged-cols preservation:\n%s", sql)
		}
		if !contains(sql, "t.`Name` = IF('name' IN UNNEST(") {
			t.Fatalf("sql missing lower-cased literal for cased column:\n%s", sql)
		}
		// staging-only column must not be persisted on the destination
		if !contains(sql, "INSERT (`id`, `Name`, `CONFIG_DATA`, `_cdc_lsn`, `_cdc_deleted`, `_cdc_synced_at`)\n") {
			t.Fatalf("sql INSERT list should exclude _cdc_unchanged_cols:\n%s", sql)
		}
	})

	t.Run("cdc_mode_without_unchanged_cols_column", func(t *testing.T) {
		// Sources that materialize full change rows (e.g. SQL Server CDC) emit
		// no _cdc_unchanged_cols; the merge must not reference it.
		columns := []string{"id", "name", "_cdc_lsn", "_cdc_deleted", "_cdc_synced_at"}
		sql := dest.buildMergeSQL("my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id"}, columns, nil, "")

		if contains(sql, "_cdc_unchanged_cols") {
			t.Fatalf("sql must not reference _cdc_unchanged_cols when absent:\n%s", sql)
		}
	})

	t.Run("date_partition_pruning_when_partition_column_is_pk", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPartitionPruning(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id", "day"}, []string{"id", "day", "name"}, nil, "", nil,
			&mergePartitionPruning{Column: "day", IsDate: true},
		)

		if !contains(sql, "DECLARE _ingestr_merge_partition_min DATE DEFAULT (SELECT MIN(`day`) FROM `my-project`.`staging_ds`.`staging_tbl`);\n") {
			t.Fatalf("sql missing date partition min declaration:\n%s", sql)
		}
		if !contains(sql, "DECLARE _ingestr_merge_partition_max DATE DEFAULT (SELECT MAX(`day`) FROM `my-project`.`staging_ds`.`staging_tbl`);\n") {
			t.Fatalf("sql missing date partition max declaration:\n%s", sql)
		}
		if !contains(sql, "DECLARE _ingestr_merge_partition_has_null BOOL DEFAULT (SELECT COALESCE(LOGICAL_OR(`day` IS NULL), FALSE) FROM `my-project`.`staging_ds`.`staging_tbl`);\n") {
			t.Fatalf("sql missing partition null declaration:\n%s", sql)
		}
		if !contains(sql, "AND (t.`day` BETWEEN _ingestr_merge_partition_min AND _ingestr_merge_partition_max OR (_ingestr_merge_partition_has_null AND t.`day` IS NULL))\n") {
			t.Fatalf("sql missing target partition pruning predicate:\n%s", sql)
		}
	})

	t.Run("timestamp_partition_pruning_uses_date_expression", func(t *testing.T) {
		sql := dest.buildMergeSQLWithPartitionPruning(
			"my-project", "target_ds", "target_tbl", "staging_ds", "staging_tbl",
			[]string{"id", "created_at"}, []string{"id", "created_at", "name"}, nil, "", nil,
			&mergePartitionPruning{Column: "created_at"},
		)

		if !contains(sql, "DECLARE _ingestr_merge_partition_min DATE DEFAULT (SELECT MIN(DATE(`created_at`)) FROM `my-project`.`staging_ds`.`staging_tbl`);\n") {
			t.Fatalf("sql missing timestamp partition min declaration:\n%s", sql)
		}
		if !contains(sql, "AND (DATE(t.`created_at`) BETWEEN _ingestr_merge_partition_min AND _ingestr_merge_partition_max OR (_ingestr_merge_partition_has_null AND t.`created_at` IS NULL))\n") {
			t.Fatalf("sql missing timestamp target partition pruning predicate:\n%s", sql)
		}
	})
}

func TestBuildBigQueryDedupSelect_StringShape(t *testing.T) {
	t.Run("no_primary_keys_returns_plain_select", func(t *testing.T) {
		sql := buildBigQueryDedupSelect("`my-project`.`staging_ds`.`staging_tbl`", nil, "")
		want := "SELECT * FROM `my-project`.`staging_ds`.`staging_tbl`"
		if sql != want {
			t.Fatalf("expected plain select, got:\n%s", sql)
		}
		if contains(sql, "QUALIFY") {
			t.Fatalf("did not expect QUALIFY without primary keys:\n%s", sql)
		}
	})

	t.Run("single_primary_key_adds_qualify_row_number", func(t *testing.T) {
		sql := buildBigQueryDedupSelect("`my-project`.`staging_ds`.`staging_tbl`", []string{"id"}, "")
		want := "SELECT * FROM `my-project`.`staging_ds`.`staging_tbl` QUALIFY ROW_NUMBER() OVER (PARTITION BY `id`) = 1"
		if sql != want {
			t.Fatalf("expected single-PK dedup select, got:\n%s", sql)
		}
	})

	t.Run("composite_primary_keys_partition_in_order", func(t *testing.T) {
		sql := buildBigQueryDedupSelect("`p`.`d`.`t`", []string{"tenant_id", "user_id"}, "")
		if !contains(sql, "PARTITION BY `tenant_id`, `user_id`") {
			t.Fatalf("expected composite PARTITION BY in declared order:\n%s", sql)
		}
	})
}

func TestBuildBigQueryDedupSelect_DuckDBBehavior(t *testing.T) {
	ctx := context.Background()
	dest, path := connectTestDuckDBDest(t, ctx)

	// All DDL/DML up front through the destination (ADBC native). DuckDB only
	// allows one connection to a file, so we close before opening sql.DB for
	// reads below.
	if err := dest.Exec(ctx, `CREATE TABLE staging (id BIGINT, name VARCHAR, score DOUBLE)`); err != nil {
		t.Fatalf("create staging: %v", err)
	}
	if err := dest.Exec(ctx, `INSERT INTO staging VALUES
		(1, 'A',     10.0),
		(1, 'A-dup', 11.0),
		(2, 'B',     20.0),
		(2, 'B-dup', 21.0),
		(3, 'C',     30.0)`); err != nil {
		t.Fatalf("insert staging: %v", err)
	}
	if err := dest.Exec(ctx, `CREATE TABLE staging_composite (tenant_id INT, user_id INT, payload VARCHAR)`); err != nil {
		t.Fatalf("create staging_composite: %v", err)
	}
	if err := dest.Exec(ctx, `INSERT INTO staging_composite VALUES
		(1, 100, 'a'), (1, 100, 'a-dup'),
		(1, 200, 'b'),
		(2, 100, 'c'), (2, 100, 'c-dup')`); err != nil {
		t.Fatalf("insert staging_composite: %v", err)
	}
	if err := dest.Close(ctx); err != nil {
		t.Fatalf("close destination: %v", err)
	}

	db := openTestDuckDBQuery(t, path)

	t.Run("no_pks_returns_all_rows", func(t *testing.T) {
		sql := buildBigQueryDedupSelect("staging", nil, "")
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+sql+")").Scan(&n); err != nil {
			t.Fatalf("execute generated SQL: %v\nSQL: %s", err, sql)
		}
		if n != 5 {
			t.Fatalf("expected all 5 rows returned without dedup, got %d", n)
		}
	})

	t.Run("single_pk_dedups_to_one_row_per_id", func(t *testing.T) {
		sql := duckdbCompatible(buildBigQueryDedupSelect("staging", []string{"id"}, ""))
		rows, err := db.QueryContext(ctx, sql)
		if err != nil {
			t.Fatalf("execute generated SQL: %v\nSQL: %s", err, sql)
		}
		defer func() { _ = rows.Close() }()

		seen := map[int64]bool{}
		for rows.Next() {
			var id int64
			var name string
			var score float64
			if err := rows.Scan(&id, &name, &score); err != nil {
				t.Fatalf("scan: %v", err)
			}
			if seen[id] {
				t.Fatalf("dedup failed: id %d returned more than once", id)
			}
			seen[id] = true
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows.Err: %v", err)
		}
		if len(seen) != 3 {
			t.Fatalf("expected 3 distinct ids after dedup, got %d", len(seen))
		}
	})

	t.Run("composite_pk_dedups_by_combined_key", func(t *testing.T) {
		sql := duckdbCompatible(buildBigQueryDedupSelect("staging_composite", []string{"tenant_id", "user_id"}, ""))
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+sql+")").Scan(&n); err != nil {
			t.Fatalf("execute generated SQL: %v\nSQL: %s", err, sql)
		}
		// Three distinct (tenant_id, user_id) groups: (1,100), (1,200), (2,100).
		if n != 3 {
			t.Fatalf("expected 3 rows after composite-PK dedup, got %d", n)
		}
	})
}

// testError is a simple error type for testing
type testError struct {
	msg string
}

func (e *testError) Error() string {
	return e.msg
}

func TestContains(t *testing.T) {
	tests := []struct {
		name     string
		s        string
		substr   string
		expected bool
	}{
		{name: "empty_substr", s: "abc", substr: "", expected: true},
		{name: "equal", s: "abc", substr: "abc", expected: true},
		{name: "prefix", s: "abc", substr: "a", expected: true},
		{name: "middle", s: "abc", substr: "b", expected: true},
		{name: "suffix", s: "abc", substr: "c", expected: true},
		{name: "missing", s: "abc", substr: "d", expected: false},
		{name: "substr_longer", s: "abc", substr: "abcd", expected: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := contains(tt.s, tt.substr)
			if got != tt.expected {
				t.Fatalf("contains(%q, %q) = %v, want %v", tt.s, tt.substr, got, tt.expected)
			}
		})
	}
}

func TestIsNotFoundError_Wrapped(t *testing.T) {
	err := errors.New("NOT_FOUND: dataset does not exist")
	wrapped := errors.Join(errors.New("other"), err)
	if !isNotFoundError(wrapped) {
		t.Fatalf("expected isNotFoundError to return true for wrapped error: %v", wrapped)
	}
}

func TestPartitionOrClusterMismatch(t *testing.T) {
	tp := func(field string) *bigquery.TimePartitioning { return &bigquery.TimePartitioning{Field: field} }
	cl := func(fields ...string) *bigquery.Clustering { return &bigquery.Clustering{Fields: fields} }

	tests := []struct {
		name        string
		partitionBy string
		clusterBy   []string
		meta        *bigquery.TableMetadata
		want        bool
	}{
		// --- partition: neither side partitioned ---
		{
			name: "no partition either side",
			meta: &bigquery.TableMetadata{},
			want: false,
		},
		{
			name: "no partition, empty TimePartitioning pointer is nil",
			meta: &bigquery.TableMetadata{TimePartitioning: nil},
			want: false,
		},

		// --- partition: field name matching ---
		{
			name:        "same partition field",
			partitionBy: "d1",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1")},
			want:        false,
		},
		{
			name:        "same partition field, config uppercase",
			partitionBy: "D1",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1")},
			want:        false,
		},
		{
			name:        "same partition field, table uppercase",
			partitionBy: "created_at",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("CREATED_AT")},
			want:        false,
		},
		{
			name:        "same partition field, mixed case",
			partitionBy: "EventDate",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("eventdate")},
			want:        false,
		},
		{
			name:        "partition field changed",
			partitionBy: "d2",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1")},
			want:        true,
		},
		{
			name:        "partition field differs only by underscore",
			partitionBy: "created_at",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("createdat")},
			want:        true,
		},
		{
			name:        "partition field is prefix of other",
			partitionBy: "date",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("date2")},
			want:        true,
		},

		// --- partition: presence vs absence ---
		{
			name:        "want partition but table has none",
			partitionBy: "d1",
			meta:        &bigquery.TableMetadata{},
			want:        true,
		},
		{
			name:        "no partition configured leaves column-partitioned table as-is",
			partitionBy: "",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1")},
			want:        false,
		},
		{
			name:        "no partition configured leaves ingestion-time partitioned table as-is",
			partitionBy: "",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("")},
			want:        false,
		},
		{
			name:        "want column partition but table is ingestion-time partitioned",
			partitionBy: "d1",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("")},
			want:        true,
		},

		// --- partition: type compared against what ingestr creates (DAY default) ---
		{
			name:        "same field, table has explicit DAY type",
			partitionBy: "d1",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "d1", Type: bigquery.DayPartitioningType}},
			want:        false,
		},
		{
			name:        "same field, table has HOUR type",
			partitionBy: "ts",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "ts", Type: bigquery.HourPartitioningType}},
			want:        true,
		},
		{
			name:        "same field, table has MONTH type",
			partitionBy: "ts",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "ts", Type: bigquery.MonthPartitioningType}},
			want:        true,
		},

		// --- partition: range partitioning mismatches any configured column partition ---
		{
			name: "range partitioning, none configured, left as-is",
			meta: &bigquery.TableMetadata{RangePartitioning: &bigquery.RangePartitioning{Field: "n"}},
			want: false,
		},
		{
			name:        "range partitioning, want column partition",
			partitionBy: "d1",
			meta:        &bigquery.TableMetadata{RangePartitioning: &bigquery.RangePartitioning{Field: "n"}},
			want:        true,
		},
		{
			name:        "range partitioning wins even if time field would match",
			partitionBy: "d1",
			meta: &bigquery.TableMetadata{
				TimePartitioning:  tp("d1"),
				RangePartitioning: &bigquery.RangePartitioning{Field: "n"},
			},
			want: true,
		},

		// --- partition: expressions carry the granularity or integer range ---
		{
			name:        "HOUR expression matches HOUR table",
			partitionBy: "TIMESTAMP_TRUNC(ts, HOUR)",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "ts", Type: bigquery.HourPartitioningType}},
			want:        false,
		},
		{
			name:        "HOUR expression mismatches DAY table",
			partitionBy: "TIMESTAMP_TRUNC(ts, HOUR)",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("ts")},
			want:        true,
		},
		{
			name:        "DATE() expression matches unset-type table",
			partitionBy: "DATE(ts)",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("ts")},
			want:        false,
		},
		{
			name:        "range expression matches same range",
			partitionBy: "RANGE_BUCKET(n, GENERATE_ARRAY(0, 100, 10))",
			meta:        &bigquery.TableMetadata{RangePartitioning: &bigquery.RangePartitioning{Field: "n", Range: &bigquery.RangePartitioningRange{Start: 0, End: 100, Interval: 10}}},
			want:        false,
		},
		{
			name:        "range expression mismatches different interval",
			partitionBy: "RANGE_BUCKET(n, GENERATE_ARRAY(0, 100, 5))",
			meta:        &bigquery.TableMetadata{RangePartitioning: &bigquery.RangePartitioning{Field: "n", Range: &bigquery.RangePartitioningRange{Start: 0, End: 100, Interval: 10}}},
			want:        true,
		},
		{
			name:        "range expression mismatches time-partitioned table",
			partitionBy: "RANGE_BUCKET(n, GENERATE_ARRAY(0, 100, 10))",
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("n")},
			want:        true,
		},

		// --- clustering only (partition matched on both sides as none) ---
		{
			name:      "cluster: neither side clustered",
			clusterBy: nil,
			meta:      &bigquery.TableMetadata{},
			want:      false,
		},
		{
			name:      "cluster: table has empty Clustering, config none",
			clusterBy: nil,
			meta:      &bigquery.TableMetadata{Clustering: &bigquery.Clustering{}},
			want:      false,
		},
		{
			name:      "cluster: same single field",
			clusterBy: []string{"a"},
			meta:      &bigquery.TableMetadata{Clustering: cl("a")},
			want:      false,
		},
		{
			name:      "cluster: same multi field same order",
			clusterBy: []string{"a", "b", "c"},
			meta:      &bigquery.TableMetadata{Clustering: cl("a", "b", "c")},
			want:      false,
		},
		{
			name:      "cluster: case-insensitive match",
			clusterBy: []string{"Country", "REGION"},
			meta:      &bigquery.TableMetadata{Clustering: cl("country", "region")},
			want:      false,
		},
		{
			name:      "cluster: order changed",
			clusterBy: []string{"a", "b"},
			meta:      &bigquery.TableMetadata{Clustering: cl("b", "a")},
			want:      true,
		},
		{
			name:      "cluster: added (config has, table none)",
			clusterBy: []string{"a"},
			meta:      &bigquery.TableMetadata{},
			want:      true,
		},
		{
			name:      "cluster: none configured leaves clustered table as-is",
			clusterBy: nil,
			meta:      &bigquery.TableMetadata{Clustering: cl("a")},
			want:      false,
		},
		{
			name:      "cluster: subset fewer fields",
			clusterBy: []string{"a"},
			meta:      &bigquery.TableMetadata{Clustering: cl("a", "b")},
			want:      true,
		},
		{
			name:      "cluster: same fields but extra config field",
			clusterBy: []string{"a", "b", "c"},
			meta:      &bigquery.TableMetadata{Clustering: cl("a", "b")},
			want:      true,
		},
		{
			name:      "cluster: one field differs",
			clusterBy: []string{"a", "b"},
			meta:      &bigquery.TableMetadata{Clustering: cl("a", "x")},
			want:      true,
		},

		// --- combined partition + clustering ---
		{
			name:        "combined: partition and cluster both match",
			partitionBy: "d1",
			clusterBy:   []string{"a", "b"},
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1"), Clustering: cl("a", "b")},
			want:        false,
		},
		{
			name:        "combined: partition matches, cluster differs",
			partitionBy: "d1",
			clusterBy:   []string{"a", "b"},
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1"), Clustering: cl("a")},
			want:        true,
		},
		{
			name:        "combined: partition differs, cluster matches",
			partitionBy: "d2",
			clusterBy:   []string{"a"},
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1"), Clustering: cl("a")},
			want:        true,
		},
		{
			name:        "combined: both differ",
			partitionBy: "d2",
			clusterBy:   []string{"a"},
			meta:        &bigquery.TableMetadata{TimePartitioning: tp("d1"), Clustering: cl("b")},
			want:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &BigQueryDestination{partitionBy: tt.partitionBy, clusterBy: tt.clusterBy}
			if got := d.partitionOrClusterMismatch(tt.meta, d.clusterBy); got != tt.want {
				t.Fatalf("partitionOrClusterMismatch() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRecreateSpecGuard(t *testing.T) {
	tests := []struct {
		name        string
		partitionBy string
		clusterBy   []string
		meta        *bigquery.TableMetadata
		wantErr     bool
	}{
		{
			name:      "cluster change would drop live time partitioning",
			clusterBy: []string{"a"},
			meta:      &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "d1"}},
			wantErr:   true,
		},
		{
			name:      "cluster change would drop live range partitioning",
			clusterBy: []string{"a"},
			meta:      &bigquery.TableMetadata{RangePartitioning: &bigquery.RangePartitioning{Field: "n"}},
			wantErr:   true,
		},
		{
			name:        "partition change would drop live clustering",
			partitionBy: "d2",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "d1"}, Clustering: &bigquery.Clustering{Fields: []string{"a"}}},
			wantErr:     true,
		},
		{
			name:        "both halves configured",
			partitionBy: "d2",
			clusterBy:   []string{"b"},
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "d1"}, Clustering: &bigquery.Clustering{Fields: []string{"a"}}},
			wantErr:     false,
		},
		{
			name:        "live table has no other half to drop",
			partitionBy: "d2",
			meta:        &bigquery.TableMetadata{TimePartitioning: &bigquery.TimePartitioning{Field: "d1"}},
			wantErr:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &BigQueryDestination{partitionBy: tt.partitionBy, clusterBy: tt.clusterBy}
			err := d.recreateSpecGuard(tt.meta, "p.ds.events", d.clusterBy)
			if (err != nil) != tt.wantErr {
				t.Fatalf("recreateSpecGuard() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

type swapRecorder struct {
	mu      sync.Mutex
	queries []string
	drops   []string
}

func (r *swapRecorder) addQuery(q string) {
	r.mu.Lock()
	r.queries = append(r.queries, q)
	r.mu.Unlock()
}

func (r *swapRecorder) addDrop(t string) { r.mu.Lock(); r.drops = append(r.drops, t); r.mu.Unlock() }

func (r *swapRecorder) snapshot() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.queries...), append([]string(nil), r.drops...)
}

// newSwapMockDest returns a BigQueryDestination backed by a mock BigQuery API
// that records executed query SQL and table deletes, so rename-aside helpers can
// be tested without a live BigQuery.
func newSwapMockDest(t *testing.T, rec *swapRecorder) (*BigQueryDestination, func()) {
	t.Helper()
	lastSeg := func(path, marker string) string {
		i := strings.LastIndex(path, marker)
		if i < 0 {
			return ""
		}
		seg := path[i+len(marker):]
		if j := strings.IndexAny(seg, "/?"); j >= 0 {
			seg = seg[:j]
		}
		return seg
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/jobs"):
			var req struct {
				JobReference struct {
					JobID string `json:"jobId"`
				} `json:"jobReference"`
				Configuration struct {
					Query struct {
						Query string `json:"query"`
					} `json:"query"`
				} `json:"configuration"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			rec.addQuery(req.Configuration.Query.Query)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{"projectId": "test-project", "jobId": req.JobReference.JobID, "location": "US"},
				"status":       map[string]string{"state": "DONE"},
				"statistics":   map[string]interface{}{"query": map[string]string{"statementType": "SCRIPT"}},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/jobs/"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"jobReference": map[string]string{"projectId": "test-project", "jobId": lastSeg(r.URL.Path, "/jobs/"), "location": "US"},
				"status":       map[string]string{"state": "DONE"},
				"statistics":   map[string]interface{}{"query": map[string]string{"statementType": "SCRIPT"}},
			})
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/queries/"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"jobComplete": true, "totalRows": "0", "schema": map[string]interface{}{"fields": []interface{}{}}})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/tables/"):
			rec.addDrop(lastSeg(r.URL.Path, "/tables/"))
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	client, err := bigquery.NewClient(context.Background(), "test-project", option.WithEndpoint(server.URL), option.WithoutAuthentication())
	if err != nil {
		server.Close()
		t.Fatalf("NewClient() error = %v", err)
	}
	dest := &BigQueryDestination{client: client, projectID: "test-project", location: "US"}
	return dest, func() { _ = client.Close(); server.Close() }
}

func TestRepartitionAsideSuffix(t *testing.T) {
	a := repartitionAsideSuffix()
	if len(a) != 16 {
		t.Fatalf("suffix len = %d, want 16 hex chars (got %q)", len(a), a)
	}
	for _, c := range a {
		if !strings.ContainsRune("0123456789abcdef", c) {
			t.Fatalf("suffix %q has non-hex char %q", a, c)
		}
	}
	if b := repartitionAsideSuffix(); a == b {
		t.Fatalf("two suffixes collided: %q", a)
	}
}

func TestRestoreTargetFromAside(t *testing.T) {
	rec := &swapRecorder{}
	dest, closeFn := newSwapMockDest(t, rec)
	defer closeFn()

	if err := dest.restoreTargetFromAside(context.Background(), "test-project", "ds", "events__ingestr_repartition_abc", "events", time.Time{}); err != nil {
		t.Fatalf("restoreTargetFromAside() error = %v", err)
	}
	queries, _ := rec.snapshot()
	if len(queries) != 2 {
		t.Fatalf("expected 2 queries (restore expiration, rename back), got %d: %v", len(queries), queries)
	}
	if !strings.Contains(queries[0], "SET OPTIONS(expiration_timestamp = NULL)") {
		t.Fatalf("first query must fix the expiration BEFORE the rename (a post-rename failure would leave the restored target expiring), got: %s", queries[0])
	}
	if !strings.Contains(queries[0], "`events__ingestr_repartition_abc`") {
		t.Fatalf("expiration must be fixed on the aside table, got: %s", queries[0])
	}
	if !strings.Contains(queries[1], "RENAME TO `events`") {
		t.Fatalf("second query should rename the aside table back to target, got: %s", queries[1])
	}
}

func TestRestoreTargetFromAsideKeepsOriginalExpiration(t *testing.T) {
	rec := &swapRecorder{}
	dest, closeFn := newSwapMockDest(t, rec)
	defer closeFn()

	expiration := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := dest.restoreTargetFromAside(context.Background(), "test-project", "ds", "events__ingestr_repartition_abc", "events", expiration); err != nil {
		t.Fatalf("restoreTargetFromAside() error = %v", err)
	}
	queries, _ := rec.snapshot()
	want := fmt.Sprintf("SET OPTIONS(expiration_timestamp = TIMESTAMP_MICROS(%d))", expiration.UnixMicro())
	if len(queries) != 2 || !strings.Contains(queries[0], want) {
		t.Fatalf("expected the target's original expiration to be restored (%s), got: %v", want, queries)
	}
}

func TestRenameAsideSwapSuccessDropsOld(t *testing.T) {
	rec := &swapRecorder{}
	dest, closeFn := newSwapMockDest(t, rec)
	defer closeFn()

	swapCalled := false
	err := dest.renameAsideSwap(context.Background(), "test-project", "ds", "events", time.Time{}, func() error {
		swapCalled = true
		return nil
	})
	if err != nil {
		t.Fatalf("renameAsideSwap() error = %v", err)
	}
	if !swapCalled {
		t.Fatal("swap closure was not called")
	}
	queries, drops := rec.snapshot()
	joined := strings.Join(queries, "\n")
	// drop PK (so the rename is allowed) + rename aside + set expiration
	if !strings.Contains(joined, "DROP PRIMARY KEY IF EXISTS") {
		t.Fatalf("expected the primary key to be dropped before renaming, got: %v", queries)
	}
	if !strings.Contains(joined, "RENAME TO") {
		t.Fatalf("expected a rename-aside query, got: %v", queries)
	}
	if len(drops) != 1 || !strings.HasPrefix(drops[0], "events__ingestr_repartition_") {
		t.Fatalf("expected the aside table to be dropped on success, drops = %v", drops)
	}
}

func TestRenameAsideSwapRestoresOnSwapFailure(t *testing.T) {
	rec := &swapRecorder{}
	dest, closeFn := newSwapMockDest(t, rec)
	defer closeFn()

	sentinel := errors.New("swap boom")
	err := dest.renameAsideSwap(context.Background(), "test-project", "ds", "events", time.Time{}, func() error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected the swap error to propagate, got %v", err)
	}
	queries, drops := rec.snapshot()
	if len(drops) != 0 {
		t.Fatalf("must NOT drop the old table when swap fails, drops = %v", drops)
	}
	// Must restore: a RENAME TO `events` and a clear-expiration must appear.
	joined := strings.Join(queries, "\n")
	if !strings.Contains(joined, "RENAME TO `events`") {
		t.Fatalf("expected a restore rename back to target, queries = %v", queries)
	}
	if !strings.Contains(joined, "SET OPTIONS(expiration_timestamp = NULL)") {
		t.Fatalf("restore must clear the expiration, queries = %v", queries)
	}
}

func TestBuildDeleteInsertStatementsWithIncrementalPredicate(t *testing.T) {
	dest := NewBigQueryDestination()
	dest.projectID = "my-project"

	deleteSQL, _ := dest.buildDeleteInsertStatements("my-project", "staging_ds", "staging_tbl", "target_ds", "target_tbl", destination.DeleteInsertOptions{
		StagingTable:         "staging_ds.staging_tbl",
		TargetTable:          "target_ds.target_tbl",
		IncrementalKey:       "ts",
		IncrementalKeyType:   schema.TypeInt64,
		IntervalStart:        int64(1),
		IntervalEnd:          int64(10),
		Columns:              []string{"id", "ts"},
		IncrementalPredicate: "t.event_date >= DATE '2026-01-01'",
	})

	want := "DELETE FROM `my-project`.`target_ds`.`target_tbl` AS t WHERE t.`ts` >= 1 AND t.`ts` <= 10 AND (t.event_date >= DATE '2026-01-01')"
	if deleteSQL != want {
		t.Fatalf("deleteSQL = %q, want %q", deleteSQL, want)
	}
}
