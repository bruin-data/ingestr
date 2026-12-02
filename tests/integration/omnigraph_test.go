//go:build integration

package integration

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

// These tests need a running omnigraph-server whose graph declares:
//
//	node Account { account_id: String @key
//	               name: String
//	               tier: enum(free, pro, enterprise)
//	               updated_at: DateTime }
//	node Doc     { doc_id: String @key
//	               title: String
//	               embedding: Vector(8)
//	               updated_at: DateTime }
//	edge DocOf: Doc -> Account @card(0..) { role: String?
//	               @key(@src, @dst) }
//
// and are skipped unless OMNIGRAPH_TEST_URI is set, for example
// omnigraph://127.0.0.1:8080/crm?secure=false&token=tok. Doc is replaced by
// the test, so use a scratch graph.

func omnigraphURI(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}
	uri := os.Getenv("OMNIGRAPH_TEST_URI")
	if uri == "" {
		t.Skip("OMNIGRAPH_TEST_URI is not set")
	}
	return uri
}

func writeJSONLines(t *testing.T, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func runToOmnigraph(t *testing.T, uri, jsonl, table string, strategy config.IncrementalStrategy, primaryKeys ...string) error {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.SourceURI = "jsonl://" + jsonl
	cfg.SourceTable = "rows"
	cfg.DestURI = uri
	cfg.DestTable = table
	cfg.IncrementalStrategy = strategy
	cfg.IncrementalStrategyExplicit = true
	cfg.PrimaryKeys = primaryKeys
	cfg.NoLoadTimestamp = true
	cfg.NoRunID = true
	cfg.Yes = true
	return pipeline.New(cfg).Run(context.Background())
}

func readFromOmnigraph(t *testing.T, uri, table string) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "readback.db")
	cfg := config.DefaultConfig()
	cfg.SourceURI = uri
	cfg.SourceTable = table
	cfg.DestURI = "sqlite:///" + path
	cfg.DestTable = "readback"
	cfg.IncrementalStrategy = config.StrategyReplace
	cfg.IncrementalStrategyExplicit = true
	cfg.NoLoadTimestamp = true
	cfg.NoRunID = true
	cfg.Yes = true
	require.NoError(t, pipeline.New(cfg).Run(context.Background()))
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestOmnigraphAppendMergeAndReadBack(t *testing.T) {
	uri := omnigraphURI(t)
	p := "it" + uniqueSuffix()
	row := func(id, name, tier, ts string) string {
		return fmt.Sprintf(`{"account_id":%q,"name":%q,"tier":%q,"updated_at":%q}`, p+id, name, tier, ts)
	}

	first := writeJSONLines(t, "first.jsonl",
		row("a", "Acme", "free", "2026-03-01T00:00:00Z"),
		row("b", "Bolt", "pro", "2026-03-02T00:00:00Z"))
	require.NoError(t, runToOmnigraph(t, uri, first, "Account", config.StrategyAppend))

	err := runToOmnigraph(t, uri, first, "Account", config.StrategyAppend)
	require.ErrorContains(t, err, "key_conflict", "a second append of the same keys is refused, not duplicated")

	second := writeJSONLines(t, "second.jsonl",
		row("b", "Bolt Inc", "enterprise", "2026-03-03T00:00:00Z"),
		row("c", "Cirrus", "free", "2026-03-04T00:00:00Z"))
	require.NoError(t, runToOmnigraph(t, uri, second, "Account", config.StrategyMerge, "account_id"))

	db := readFromOmnigraph(t, uri, "Account")
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM readback WHERE account_id LIKE ?", p+"%").Scan(&count))
	require.Equal(t, 3, count)
	var name, tier string
	require.NoError(t, db.QueryRow("SELECT name, tier FROM readback WHERE account_id = ?", p+"b").Scan(&name, &tier))
	require.Equal(t, "Bolt Inc", name)
	require.Equal(t, "enterprise", tier)
}

func TestOmnigraphRefusesWhatItCannotDoSafely(t *testing.T) {
	uri := omnigraphURI(t)
	f := writeJSONLines(t, "x.jsonl", `{"account_id":"x","name":"X","tier":"free","updated_at":"2026-03-01T00:00:00Z"}`)

	err := runToOmnigraph(t, uri, f, "NoSuchType", config.StrategyAppend)
	require.ErrorContains(t, err, "not declared in the graph schema")

	partial := writeJSONLines(t, "partial.jsonl", `{"account_id":"x","name":"X","updated_at":"2026-03-01T00:00:00Z"}`)
	err = runToOmnigraph(t, uri, partial, "Account", config.StrategyMerge, "account_id")
	require.ErrorContains(t, err, "required property Account.tier is missing")
}

func TestOmnigraphReplaceVectorNodeAndEdgeLoad(t *testing.T) {
	uri := omnigraphURI(t)
	p := "it" + uniqueSuffix()
	doc := func(id string, ts string) string {
		return fmt.Sprintf(`{"doc_id":%q,"title":"t","embedding":[0.5,1.5,2.5,3.5,4.5,5.5,6.5,7.5],"updated_at":%q}`, p+id, ts)
	}
	docs := writeJSONLines(t, "docs.jsonl", doc("1", "2026-03-01T00:00:00Z"), doc("2", "2026-03-02T00:00:00Z"))
	require.NoError(t, runToOmnigraph(t, uri, docs, "Doc", config.StrategyReplace))

	db := readFromOmnigraph(t, uri, "Doc")
	var count int
	require.NoError(t, db.QueryRow("SELECT COUNT(*) FROM readback").Scan(&count))
	require.Equal(t, 2, count)
	var embedding string
	require.NoError(t, db.QueryRow("SELECT embedding FROM readback WHERE doc_id = ?", p+"1").Scan(&embedding))
	require.Contains(t, embedding, "2.5")

	acct := writeJSONLines(t, "acct.jsonl", fmt.Sprintf(`{"account_id":%q,"name":"A","tier":"free","updated_at":"2026-03-01T00:00:00Z"}`, p+"a"))
	require.NoError(t, runToOmnigraph(t, uri, acct, "Account", config.StrategyAppend))
	edges := writeJSONLines(t, "edges.jsonl", fmt.Sprintf(`{"_from":%q,"_to":%q,"role":"owner"}`, p+"1", p+"a"))
	require.NoError(t, runToOmnigraph(t, uri, edges, "DocOf", config.StrategyMerge, "_from", "_to"))
	require.NoError(t, runToOmnigraph(t, uri, edges, "DocOf", config.StrategyMerge, "_from", "_to"), "a keyed edge merge is idempotent")

	edb := readFromOmnigraph(t, uri, "DocOf")
	require.NoError(t, edb.QueryRow("SELECT COUNT(*) FROM readback WHERE _from = ?", p+"1").Scan(&count))
	require.Equal(t, 1, count)

	err := runToOmnigraph(t, uri, docs, "Doc", config.StrategyReplace)
	require.ErrorContains(t, err, "refused", "replace of a node type that committed edges reference is refused")
}
