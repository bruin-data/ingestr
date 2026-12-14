package jira

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/atlassian"
)

func TestParseURI(t *testing.T) {
	tests := []struct {
		name    string
		uri     string
		want    jiraCredentials
		wantErr bool
	}{
		{
			name: "valid URI with full domain",
			uri:  "jira://mycompany.atlassian.net?email=user@example.com&api_token=abc123",
			want: jiraCredentials{
				domain:   "mycompany.atlassian.net",
				email:    "user@example.com",
				apiToken: "abc123",
			},
		},
		{
			name: "valid URI with subdomain only",
			uri:  "jira://mycompany?email=user@example.com&api_token=abc123",
			want: jiraCredentials{
				domain:   "mycompany.atlassian.net",
				email:    "user@example.com",
				apiToken: "abc123",
			},
		},
		{
			name: "valid URI with special chars in token",
			uri:  "jira://test.atlassian.net?email=a@b.com&api_token=tok%3Den%3D",
			want: jiraCredentials{
				domain:   "test.atlassian.net",
				email:    "a@b.com",
				apiToken: "tok=en=",
			},
		},
		{
			name: "valid URI with cloud_id for service accounts",
			uri:  "jira://mycompany?email=bot@serviceaccount.atlassian.com&api_token=abc123&cloud_id=1234-abcd",
			want: jiraCredentials{
				domain:   "mycompany.atlassian.net",
				email:    "bot@serviceaccount.atlassian.com",
				apiToken: "abc123",
				cloudID:  "1234-abcd",
			},
		},
		{
			name: "valid URI with base_url for a mock server",
			uri:  "jira://mock?email=a@b.com&api_token=tok&base_url=http%3A%2F%2F127.0.0.1%3A8089%2F",
			want: jiraCredentials{
				domain:   "mock.atlassian.net",
				email:    "a@b.com",
				apiToken: "tok",
				baseURL:  "http://127.0.0.1:8089",
			},
		},
		{
			name:    "base_url without scheme",
			uri:     "jira://mock?email=a@b.com&api_token=tok&base_url=127.0.0.1:8089",
			wantErr: true,
		},
		{
			name:    "base_url with unsupported scheme",
			uri:     "jira://mock?email=a@b.com&api_token=tok&base_url=ftp%3A%2F%2Fhost",
			wantErr: true,
		},
		{
			name:    "wrong scheme",
			uri:     "http://mycompany.atlassian.net?email=user@example.com&api_token=abc123",
			wantErr: true,
		},
		{
			name:    "missing domain",
			uri:     "jira://?email=user@example.com&api_token=abc123",
			wantErr: true,
		},
		{
			name:    "missing email",
			uri:     "jira://mycompany.atlassian.net?api_token=abc123",
			wantErr: true,
		},
		{
			name:    "missing api_token",
			uri:     "jira://mycompany.atlassian.net?email=user@example.com",
			wantErr: true,
		},
		{
			name:    "empty URI",
			uri:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURI(tt.uri)
			if (err != nil) != tt.wantErr {
				t.Errorf("parseURI() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if got.domain != tt.want.domain {
					t.Errorf("parseURI() domain = %v, want %v", got.domain, tt.want.domain)
				}
				if got.email != tt.want.email {
					t.Errorf("parseURI() email = %v, want %v", got.email, tt.want.email)
				}
				if got.apiToken != tt.want.apiToken {
					t.Errorf("parseURI() apiToken = %v, want %v", got.apiToken, tt.want.apiToken)
				}
				if got.cloudID != tt.want.cloudID {
					t.Errorf("parseURI() cloudID = %v, want %v", got.cloudID, tt.want.cloudID)
				}
				if got.baseURL != tt.want.baseURL {
					t.Errorf("parseURI() baseURL = %v, want %v", got.baseURL, tt.want.baseURL)
				}
			}
		})
	}
}

func TestParseTableName(t *testing.T) {
	tests := []struct {
		input           string
		wantName        string
		wantSkipArchive bool
	}{
		{"projects", "projects", false},
		{"projects:skip_archived", "projects", true},
		{"project_versions:skip_archived", "project_versions", true},
		{"project_components:skip_archived", "project_components", true},
		{"issues", "issues", false},
		{"issues:skip_archived", "issues", true},
		{"projects:other_suffix", "projects", false},
		{"projects:", "projects", false},
	}

	for _, tt := range tests {
		name, skipArchived := parseTableName(tt.input)
		if name != tt.wantName || skipArchived != tt.wantSkipArchive {
			t.Errorf("parseTableName(%q) = (%q, %v), want (%q, %v)", tt.input, name, skipArchived, tt.wantName, tt.wantSkipArchive)
		}
	}
}

func TestIsValidTable(t *testing.T) {
	validTables := []string{
		"projects", "issues", "users", "issue_types",
		"statuses", "priorities", "resolutions", "events",
		"project_versions", "project_components", "issue_changelogs",
		"worklogs", "boards", "sprints",
	}

	for _, table := range validTables {
		if !isValidTable(table) {
			t.Errorf("isValidTable(%q) = false, want true", table)
		}
	}

	invalidTables := []string{"", "unknown", "Projects", "ISSUES", "ticket", "Worklogs", "sprint_issues"}
	for _, table := range invalidTables {
		if isValidTable(table) {
			t.Errorf("isValidTable(%q) = true, want false", table)
		}
	}
}

func TestFlattenIssue(t *testing.T) {
	issue := map[string]interface{}{
		"id":   "10001",
		"key":  "PROJ-1",
		"self": "https://example.atlassian.net/rest/api/3/issue/10001",
		"fields": map[string]interface{}{
			"summary": "Test issue",
			"status": map[string]interface{}{
				"name": "Open",
				"id":   "1",
			},
			"updated": "2024-01-15T10:30:00.000+0000",
		},
	}

	flat := flattenIssue(issue)

	if flat["id"] != "10001" {
		t.Errorf("flattenIssue() id = %v, want 10001", flat["id"])
	}
	if flat["key"] != "PROJ-1" {
		t.Errorf("flattenIssue() key = %v, want PROJ-1", flat["key"])
	}
	if flat["fields_summary"] != "Test issue" {
		t.Errorf("flattenIssue() fields_summary = %v, want Test issue", flat["fields_summary"])
	}
	if flat["fields_updated"] != "2024-01-15T10:30:00.000+0000" {
		t.Errorf("flattenIssue() fields_updated = %v, want 2024-01-15T10:30:00.000+0000", flat["fields_updated"])
	}

	status, ok := flat["fields_status"].(map[string]interface{})
	if !ok {
		t.Fatalf("flattenIssue() fields_status is not a map")
	}
	if status["name"] != "Open" {
		t.Errorf("flattenIssue() fields_status.name = %v, want Open", status["name"])
	}

	if _, exists := flat["fields"]; exists {
		t.Error("flattenIssue() should not contain 'fields' key")
	}
}

func TestJsonUseNumber(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{
			name:  "large integer preserved",
			input: `{"id": 9007199254740993}`,
		},
		{
			name:  "float preserved",
			input: `{"value": 3.14}`,
		},
		{
			name:    "invalid JSON",
			input:   `{invalid}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var result map[string]interface{}
			err := jsonUseNumber([]byte(tt.input), &result)
			if (err != nil) != tt.wantErr {
				t.Errorf("jsonUseNumber() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				for _, v := range result {
					if _, ok := v.(json.Number); !ok {
						t.Errorf("jsonUseNumber() value type = %T, want json.Number", v)
					}
				}
			}
		})
	}
}

func TestJiraByteCap(t *testing.T) {
	wide := strings.Repeat("x", 2048)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		rows := []map[string]interface{}{}
		if calls == 1 {
			for i := 0; i < 50; i++ {
				rows = append(rows, map[string]interface{}{"id": i, "name": wide})
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer srv.Close()

	run := func(max int64) (int64, int64) {
		calls = 0
		s := &JiraSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
		results, err := s.read(context.Background(), "issue_types", source.ReadOptions{MaxBatchBytes: max}, false)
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

func TestJiraVerifyCredentials(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/myself" {
			t.Errorf("unexpected path %s", r.URL.Path)
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		w.WriteHeader(status)
		if status == http.StatusForbidden {
			_, _ = w.Write([]byte("<html><body>null - null</body></html>"))
		}
	}))
	defer srv.Close()

	s := &JiraSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}
	if err := s.verifyCredentials(context.Background()); err != nil {
		t.Fatalf("expected success, got %v", err)
	}

	status = http.StatusUnauthorized
	err := s.verifyCredentials(context.Background())
	if err == nil || !strings.Contains(err.Error(), "jira rejected the credentials") {
		t.Fatalf("expected credentials error, got %v", err)
	}

	status = http.StatusForbidden
	err = s.verifyCredentials(context.Background())
	if !errors.Is(err, errJiraForbidden) || strings.Contains(err.Error(), "<html>") {
		t.Fatalf("expected short forbidden error without the HTML body, got %v", err)
	}
}

func TestJiraConnectFallsBackToGateway(t *testing.T) {
	creds := jiraCredentials{email: "bot@serviceaccount.atlassian.com", apiToken: "tok"}

	var gatewayPaths []string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gatewayPaths = append(gatewayPaths, r.URL.Path)
		if user, pass, ok := r.BasicAuth(); !ok || user != creds.email || pass != creds.apiToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer gateway.Close()

	siteStatus := http.StatusUnauthorized
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_edge/tenant_info":
			_, _ = w.Write([]byte(`{"cloudId":"abc-123"}`))
		case "/rest/api/3/myself":
			w.WriteHeader(siteStatus)
		default:
			t.Errorf("unexpected site path %s", r.URL.Path)
		}
	}))
	defer site.Close()

	orig := atlassian.GatewayURL
	atlassian.GatewayURL = gateway.URL
	defer func() { atlassian.GatewayURL = orig }()

	s := &JiraSource{}
	if err := s.connect(context.Background(), site.URL, creds); err != nil {
		t.Fatalf("expected gateway fallback to succeed, got %v", err)
	}
	if len(gatewayPaths) != 1 || gatewayPaths[0] != "/jira/abc-123/rest/api/3/myself" {
		t.Fatalf("unexpected gateway calls %v", gatewayPaths)
	}

	gatewayPaths = nil
	siteStatus = http.StatusForbidden
	if err := s.connect(context.Background(), site.URL, creds); err != nil {
		t.Fatalf("expected gateway fallback on 403 to succeed, got %v", err)
	}
	if len(gatewayPaths) != 1 || gatewayPaths[0] != "/jira/abc-123/rest/api/3/myself" {
		t.Fatalf("unexpected gateway calls %v", gatewayPaths)
	}

	gatewayPaths = nil
	siteStatus = http.StatusOK
	if err := s.connect(context.Background(), site.URL, creds); err != nil {
		t.Fatalf("expected site URL to succeed, got %v", err)
	}
	if len(gatewayPaths) != 0 {
		t.Fatalf("gateway should not be called when the site URL works, got %v", gatewayPaths)
	}

	creds.cloudID = "explicit-id"
	if err := s.connect(context.Background(), site.URL, creds); err != nil {
		t.Fatalf("expected explicit cloud_id to succeed, got %v", err)
	}
	if len(gatewayPaths) != 1 || gatewayPaths[0] != "/jira/explicit-id/rest/api/3/myself" {
		t.Fatalf("unexpected gateway calls %v", gatewayPaths)
	}
}

func TestJiraConnectReportsCloudIDLookupFailure(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_edge/tenant_info" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer site.Close()

	s := &JiraSource{}
	err := s.connect(context.Background(), site.URL, jiraCredentials{email: "a@b.com", apiToken: "tok"})
	if !errors.Is(err, errJiraUnauthorized) || !strings.Contains(err.Error(), "set cloud_id") {
		t.Fatalf("expected unauthorized error with cloud_id hint, got %v", err)
	}
}

func TestJiraProjectsSingleFetchWith100PlusProjects(t *testing.T) {
	const totalProjects = 105
	projects := make([]map[string]any, totalProjects)
	for i := range totalProjects {
		projects[i] = map[string]any{
			"id":   fmt.Sprintf("%d", 10000+i),
			"key":  fmt.Sprintf("PROJ%d", i),
			"name": fmt.Sprintf("Project %d", i),
		}
	}

	var projectCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/project" {
			http.NotFound(w, r)
			return
		}
		projectCalls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(projects)
	}))
	defer srv.Close()

	s := &JiraSource{client: httpclient.New(httpclient.WithBaseURL(srv.URL))}

	t.Run("projects table", func(t *testing.T) {
		projectCalls = 0
		results, err := s.read(context.Background(), "projects", source.ReadOptions{}, false)
		if err != nil {
			t.Fatal(err)
		}
		var rows int64
		for res := range results {
			if res.Err != nil {
				t.Fatal(res.Err)
			}
			rows += res.Batch.NumRows()
			res.Batch.Release()
		}
		if projectCalls != 1 {
			t.Errorf("GET /project calls = %d, want 1", projectCalls)
		}
		if rows != totalProjects {
			t.Errorf("projects rows = %d, want %d", rows, totalProjects)
		}
	})

	t.Run("getProjectKeys", func(t *testing.T) {
		projectCalls = 0
		keys, err := s.getProjectKeys(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if projectCalls != 1 {
			t.Errorf("GET /project calls = %d, want 1", projectCalls)
		}
		if len(keys) != totalProjects {
			t.Errorf("project keys = %d, want %d", len(keys), totalProjects)
		}
	})
}
