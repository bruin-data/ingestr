// Package omnigraph is the HTTP client, schema reader and type mapping shared
// by the Omnigraph source and destination.
package omnigraph

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

const (
	// APIContract is the value every request must send in Omnigraph-Http-Api.
	APIContract = "0.14"

	// MaxKeyedRows is the most keyed entities of one type that Omnigraph
	// accepts in one commit.
	MaxKeyedRows = 8192

	// DefaultBatchBytes keeps one load body well under the server's 32 MiB
	// per-table budget for one commit.
	DefaultBatchBytes = 16 << 20

	DefaultBranch = "main"
)

// Config is parsed from omnigraph://host[:port]/graph?... .
type Config struct {
	BaseURL  string
	Graph    string
	Branch   string
	Actor    string
	Token    string
	OAuth    *OAuthConfig
	Insecure bool

	// BatchRows and BatchBytes bound one load commit.
	BatchRows  int
	BatchBytes int

	// Atomic makes a destination write land on a staging branch that is
	// merged into Branch only once every chunk has committed.
	Atomic bool

	// AllowPartialMerge lets a merge omit properties of the target type,
	// which Omnigraph erases on the merged entities.
	AllowPartialMerge bool

	// Pin makes the source read from a branch frozen at the head commit.
	Pin bool
}

type OAuthConfig struct {
	TokenEndpoint string
	ClientID      string
	ClientSecret  string
	Scope         string
	Audience      string
}

func ParseURI(raw string) (*Config, error) {
	if !strings.HasPrefix(raw, "omnigraph://") {
		return nil, fmt.Errorf("invalid omnigraph URI: must start with omnigraph://")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("failed to parse omnigraph URI: %w", err)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("host is required in omnigraph URI: omnigraph://host[:port]/graph")
	}
	graph := strings.Trim(u.Path, "/")
	if graph == "" || strings.Contains(graph, "/") {
		return nil, fmt.Errorf("omnigraph URI must name exactly one graph: omnigraph://host[:port]/graph")
	}

	q := u.Query()
	cfg := &Config{
		Graph:      graph,
		Branch:     DefaultBranch,
		Actor:      q.Get("actor"),
		Token:      q.Get("token"),
		BatchRows:  MaxKeyedRows,
		BatchBytes: DefaultBatchBytes,
	}
	if b := q.Get("branch"); b != "" {
		cfg.Branch = b
	}

	secure, err := boolParam(q, "secure", true)
	if err != nil {
		return nil, err
	}
	scheme := "https"
	if !secure {
		scheme = "http"
	}
	host := u.Host
	if u.Port() == "" && !secure {
		host = u.Hostname() + ":8080"
	}
	cfg.BaseURL = scheme + "://" + host

	if cfg.Atomic, err = boolParam(q, "atomic", false); err != nil {
		return nil, err
	}
	if cfg.AllowPartialMerge, err = boolParam(q, "allow_partial_merge", false); err != nil {
		return nil, err
	}
	if cfg.Pin, err = boolParam(q, "pin", false); err != nil {
		return nil, err
	}

	if v := q.Get("batch_rows"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxKeyedRows {
			return nil, fmt.Errorf("batch_rows must be between 1 and %d: omnigraph refuses more keyed rows per type in one commit", MaxKeyedRows)
		}
		cfg.BatchRows = n
	}
	if v := q.Get("batch_bytes"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1<<10 || n > 30<<20 {
			return nil, fmt.Errorf("batch_bytes must be between 1024 and %d", 30<<20)
		}
		cfg.BatchBytes = n
	}

	if endpoint := q.Get("token_endpoint"); endpoint != "" || q.Get("client_id") != "" || q.Get("client_secret") != "" {
		if cfg.Token != "" {
			return nil, fmt.Errorf("omnigraph URI sets both token and OAuth client credentials; use one")
		}
		if endpoint == "" || q.Get("client_id") == "" || q.Get("client_secret") == "" {
			return nil, fmt.Errorf("OAuth client credentials need token_endpoint, client_id and client_secret")
		}
		cfg.OAuth = &OAuthConfig{
			TokenEndpoint: endpoint,
			ClientID:      q.Get("client_id"),
			ClientSecret:  q.Get("client_secret"),
			Scope:         q.Get("scope"),
			Audience:      q.Get("audience"),
		}
	}
	if cfg.Token == "" && cfg.OAuth == nil {
		return nil, fmt.Errorf("omnigraph URI needs token=<bearer> or token_endpoint, client_id and client_secret")
	}
	return cfg, nil
}

func boolParam(q url.Values, name string, def bool) (bool, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", name, v)
	}
	return b, nil
}
