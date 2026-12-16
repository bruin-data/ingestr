package salesforce

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
