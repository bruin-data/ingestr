package fabric

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	mssql "github.com/microsoft/go-mssqldb"
)

func TestWithObjectHint(t *testing.T) {
	const hint = "The table or view may not exist, or it exists but the connection's login has no permission to read it, so check the name or that login's access to the lakehouse or warehouse"

	missing := fmt.Errorf("failed to execute custom query: %w", mssql.Error{Number: 208, Message: "Invalid object name 'lh_bronze.raw'."})
	got := withObjectHint(missing)
	if !strings.Contains(got.Error(), "Invalid object name 'lh_bronze.raw'.") || !strings.Contains(got.Error(), hint) {
		t.Fatalf("expected original error and hint, got %q", got)
	}
	var sqlErr mssql.Error
	if !errors.As(got, &sqlErr) {
		t.Fatalf("expected wrapped mssql.Error to survive")
	}

	badColumn := fmt.Errorf("failed to execute custom query: %w", mssql.Error{Number: 207, Message: "Invalid column name 'x'."})
	if got := withObjectHint(badColumn); strings.Contains(got.Error(), hint) {
		t.Fatalf("unexpected hint on non-208 error: %q", got)
	}
}

func TestURIToConnString(t *testing.T) {
	tests := []struct {
		name         string
		uri          string
		wantErr      bool
		wantHost     string
		wantUser     string // expected decoded user-id ("" means no userinfo)
		wantPassword string
		wantQuery    map[string]string
	}{
		{
			name:         "service principal with tenant",
			uri:          "fabric://client-id:s3cr3t@abc.datawarehouse.fabric.microsoft.com/MyWarehouse?tenant_id=tenant-123",
			wantHost:     "abc.datawarehouse.fabric.microsoft.com:1433",
			wantUser:     "client-id@tenant-123",
			wantPassword: "s3cr3t",
			wantQuery: map[string]string{
				"fedauth":  "ActiveDirectoryServicePrincipal",
				"database": "MyWarehouse",
				"encrypt":  "true",
			},
		},
		{
			name:     "no credentials defaults to ActiveDirectoryDefault",
			uri:      "fabric://abc.datawarehouse.fabric.microsoft.com/wh",
			wantHost: "abc.datawarehouse.fabric.microsoft.com:1433",
			wantUser: "",
			wantQuery: map[string]string{
				"fedauth":  "ActiveDirectoryDefault",
				"database": "wh",
				"encrypt":  "true",
			},
		},
		{
			name:         "explicit fedauth and port are preserved",
			uri:          "fabric://client-id:token@host.example.com:1234/wh?fedauth=ActiveDirectoryServicePrincipalAccessToken&tenant_id=t1",
			wantHost:     "host.example.com:1234",
			wantUser:     "client-id@t1",
			wantPassword: "token",
			wantQuery: map[string]string{
				"fedauth":  "ActiveDirectoryServicePrincipalAccessToken",
				"database": "wh",
				"encrypt":  "true",
			},
		},
		{
			name:    "wrong scheme errors",
			uri:     "mssql://user:pass@host/db",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			connStr, err := uriToConnString(tt.uri)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (connStr=%q)", connStr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			u, perr := url.Parse(connStr)
			if perr != nil {
				t.Fatalf("result DSN is not a valid URL: %v", perr)
			}
			if u.Scheme != "sqlserver" {
				t.Errorf("scheme = %q, want sqlserver", u.Scheme)
			}
			if u.Host != tt.wantHost {
				t.Errorf("host = %q, want %q", u.Host, tt.wantHost)
			}

			gotUser := ""
			if u.User != nil {
				gotUser = u.User.Username()
			}
			if gotUser != tt.wantUser {
				t.Errorf("user = %q, want %q", gotUser, tt.wantUser)
			}
			if tt.wantPassword != "" {
				gotPass, _ := u.User.Password()
				if gotPass != tt.wantPassword {
					t.Errorf("password = %q, want %q", gotPass, tt.wantPassword)
				}
			}

			q := u.Query()
			for k, want := range tt.wantQuery {
				if got := q.Get(k); got != want {
					t.Errorf("query[%q] = %q, want %q", k, got, want)
				}
			}
			if q.Has("tenant_id") {
				t.Errorf("tenant_id should not appear in DSN query, got %q", q.Get("tenant_id"))
			}
		})
	}
}
