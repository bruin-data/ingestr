package duckdb

import (
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/pkg/source/adbc"
)

func TestDialectEnforcesPrimaryKeys(t *testing.T) {
	var provider adbc.PrimaryKeyEnforcementProvider = NewDialect()
	if !provider.EnforcesPrimaryKeys() {
		t.Fatal("DuckDB primary keys should be enforced")
	}
}

func TestParseDBPath_MotherDuck(t *testing.T) {
	tests := []struct {
		name        string
		uri         string
		expected    string
		expectError bool
	}{
		{
			name:     "motherduck_with_database",
			uri:      "motherduck://mydb?token=test123",
			expected: "md:mydb?motherduck_token=test123",
		},
		{
			name:     "motherduck_without_database_uses_default",
			uri:      "motherduck://?token=test123",
			expected: "md:?motherduck_token=test123",
		},
		{
			name:     "md_scheme_with_database",
			uri:      "md://mydb?token=test123",
			expected: "md:mydb?motherduck_token=test123",
		},
		{
			name:     "md_scheme_without_database_uses_default",
			uri:      "md://?token=test123",
			expected: "md:?motherduck_token=test123",
		},
		{
			name:        "motherduck_without_token",
			uri:         "motherduck://mydb",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseDBPath(tt.uri)
			if tt.expectError {
				if err == nil {
					t.Errorf("expected error for URI %s, got nil", tt.uri)
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error for URI %s: %v", tt.uri, err)
				return
			}
			if result != tt.expected {
				t.Errorf("parseDBPath(%s) = %s, want %s", tt.uri, result, tt.expected)
			}
		})
	}
}

func TestBuildConnectionString_MotherDuck(t *testing.T) {
	d := NewDialect()

	tests := []struct {
		name        string
		uri         string
		expected    string
		expectError bool
	}{
		{
			name:     "motherduck_uri",
			uri:      "motherduck://mydb?token=test123",
			expected: "driver=duckdb;path=md:mydb?motherduck_token=test123",
		},
		{
			name:     "md_uri",
			uri:      "md://mydb?token=test123",
			expected: "driver=duckdb;path=md:mydb?motherduck_token=test123",
		},
		{
			name:     "duckdb_uri_unchanged",
			uri:      "duckdb:///:memory:",
			expected: "driver=duckdb;path=:memory:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := d.BuildConnectionString(tt.uri)
			if tt.expectError {
				if err == nil {
					t.Errorf("expected error for URI %s, got nil", tt.uri)
				}
				return
			}
			if err != nil {
				t.Errorf("unexpected error for URI %s: %v", tt.uri, err)
				return
			}
			if result != tt.expected {
				t.Errorf("BuildConnectionString(%s) = %s, want %s", tt.uri, result, tt.expected)
			}
		})
	}
}

func TestSchemes_IncludesMotherDuck(t *testing.T) {
	d := NewDialect()
	schemes := d.Schemes()

	expected := map[string]bool{"duckdb": true, "motherduck": true, "md": true}
	if len(schemes) != len(expected) {
		t.Errorf("expected %d schemes, got %d: %v", len(expected), len(schemes), schemes)
	}
	for _, s := range schemes {
		if !expected[s] {
			t.Errorf("unexpected scheme: %s", s)
		}
	}
}

func TestDialectColumnExpression(t *testing.T) {
	var provider adbc.ColumnExpressionProvider = NewDialect()
	cases := map[string]string{
		"INTERVAL":                      `CAST("c" AS VARCHAR)`,
		"TIME WITH TIME ZONE":           `CAST("c" AS VARCHAR)`,
		"INTERVAL[]":                    `CAST("c" AS VARCHAR[])`,
		"INTERVAL[][]":                  `CAST("c" AS VARCHAR[][])`,
		"INTERVAL[2]":                   `CAST("c" AS VARCHAR)`,
		"INTERVAL[2][]":                 `CAST("c" AS VARCHAR[])`,
		"INTERVAL[][12]":                `CAST("c" AS VARCHAR)`,
		"TIME WITH TIME ZONE[]":         `CAST("c" AS VARCHAR[])`,
		"STRUCT(a INTEGER, b VARCHAR)":  `CAST(to_json("c") AS VARCHAR)`,
		"MAP(VARCHAR, INTEGER)":         `CAST(to_json("c") AS VARCHAR)`,
		"STRUCT(x INTEGER)[]":           `CAST(to_json("c") AS VARCHAR)`,
		"STRUCT(x INTEGER)[2]":          `CAST(to_json("c") AS VARCHAR)`,
		"UHUGEINT":                      `CAST("c" AS HUGEINT)`,
		"UHUGEINT[]":                    `CAST("c" AS HUGEINT[])`,
		"UHUGEINT[2][]":                 `CAST("c" AS HUGEINT[2][])`,
		"HUGEINT":                       "",
		"VARCHAR":                       "",
		"INTEGER[]":                     "",
		"INTEGER[2]":                    "",
		"TIME[]":                        "",
		"TIME":                          "",
		"UNION(num INTEGER, s VARCHAR)": "",
	}
	for nativeType, want := range cases {
		got, isJSON := provider.ColumnExpression(nativeType, `"c"`)
		if got != want {
			t.Errorf("ColumnExpression(%q) = %q, want %q", nativeType, got, want)
		}
		if wantJSON := strings.Contains(want, "to_json"); isJSON != wantJSON {
			t.Errorf("ColumnExpression(%q) isJSON = %t, want %t", nativeType, isJSON, wantJSON)
		}
	}
}
