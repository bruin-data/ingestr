package cloudflare

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	baseURL = "https://api.cloudflare.com/client/v4"

	// Cloudflare allows 1,200 REST requests per five minutes per user/token.
	restRateLimit      = 3.2
	restRateLimitBurst = 5
	// The GraphQL Analytics API allows 300 queries per five minutes.
	graphqlRateLimit      = 0.8
	graphqlRateLimitBurst = 3

	defaultConcurrency = 4
	maxConcurrency     = 16
	maxPageSize        = 1000
	maxPages           = 100000

	apiTablePrefix     = "api:"
	graphqlTablePrefix = "graphql:"
	graphqlTableName   = "graphql"
)

type credentials struct {
	apiToken    string
	apiKey      string
	email       string
	accountIDs  []string
	zoneIDs     []string
	concurrency int
}

type CloudflareSource struct {
	baseURL     string
	restRPS     float64
	graphqlRPS  float64
	creds       credentials
	client      *httpclient.Client
	gqlClient   *httpclient.Client
	restLimiter *httpclient.RateLimiter

	mu        sync.Mutex
	accounts  []string
	zones     []zoneRef
	listCache map[string][]map[string]interface{}
}

type zoneRef struct {
	id        string
	accountID string
}

func NewCloudflareSource() *CloudflareSource {
	return &CloudflareSource{}
}

func (s *CloudflareSource) HandlesIncrementality() bool {
	return true
}

func (s *CloudflareSource) Schemes() []string {
	return []string{"cloudflare"}
}

func (s *CloudflareSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}
	s.creds = creds
	if s.baseURL == "" {
		s.baseURL = baseURL
	}
	if s.restRPS == 0 {
		s.restRPS = restRateLimit
	}
	if s.graphqlRPS == 0 {
		s.graphqlRPS = graphqlRateLimit
	}
	s.restLimiter = httpclient.NewRateLimiter(s.restRPS, restRateLimitBurst)
	s.listCache = map[string][]map[string]interface{}{}

	common := []httpclient.Option{
		httpclient.WithBaseURL(s.baseURL),
		httpclient.WithTimeout(120 * time.Second),
		httpclient.WithRetry(5, 2*time.Second, 60*time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithHeaders(s.authHeaders()),
	}
	s.client = httpclient.New(append(common, httpclient.WithRateLimiterInstance(s.restLimiter))...)
	s.gqlClient = httpclient.New(append(common,
		httpclient.WithRateLimiter(s.graphqlRPS, graphqlRateLimitBurst),
		httpclient.WithAllowNonIdempotentRetry(),
	)...)
	return nil
}

func (s *CloudflareSource) authHeaders() map[string]string {
	if s.creds.apiToken != "" {
		return map[string]string{"Authorization": "Bearer " + s.creds.apiToken}
	}
	return map[string]string{"X-Auth-Key": s.creds.apiKey, "X-Auth-Email": s.creds.email}
}

func (s *CloudflareSource) Close(ctx context.Context) error {
	var err error
	for _, c := range []*httpclient.Client{s.client, s.gqlClient} {
		if c != nil {
			if cerr := c.Close(); cerr != nil && err == nil {
				err = cerr
			}
		}
	}
	return err
}

func parseURI(uri string) (credentials, error) {
	var creds credentials
	parsed, err := url.Parse(uri)
	if err != nil {
		return creds, fmt.Errorf("failed to parse Cloudflare URI: %w", err)
	}
	if parsed.Scheme != "cloudflare" {
		return creds, fmt.Errorf("invalid Cloudflare URI: must start with cloudflare://")
	}
	if parsed.Host != "" || strings.Trim(parsed.Path, "/") != "" {
		return creds, fmt.Errorf("invalid Cloudflare URI: credentials must be query parameters, e.g. cloudflare://?api_token=<token>")
	}

	q := parsed.Query()
	for key := range q {
		switch key {
		case "api_token", "api_key", "email", "account_id", "zone_id", "concurrency":
		default:
			return creds, fmt.Errorf("unknown Cloudflare URI parameter %q (supported: api_token, api_key, email, account_id, zone_id, concurrency)", key)
		}
	}
	creds.apiToken = q.Get("api_token")
	creds.apiKey = q.Get("api_key")
	creds.email = q.Get("email")
	switch {
	case creds.apiToken != "" && (creds.apiKey != "" || creds.email != ""):
		return creds, fmt.Errorf("use either api_token or api_key+email in the Cloudflare URI, not both")
	case creds.apiToken == "" && (creds.apiKey == "" || creds.email == ""):
		return creds, fmt.Errorf("api_token (or api_key and email) is required in the Cloudflare URI")
	}
	creds.accountIDs = splitList(q["account_id"])
	creds.zoneIDs = splitList(q["zone_id"])

	creds.concurrency = defaultConcurrency
	if raw := q.Get("concurrency"); raw != "" {
		var n int
		if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n < 1 || n > maxConcurrency {
			return creds, fmt.Errorf("concurrency must be an integer between 1 and %d", maxConcurrency)
		}
		creds.concurrency = n
	}
	return creds, nil
}

func splitList(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if part != "" && !seen[part] {
				seen[part] = true
				out = append(out, part)
			}
		}
	}
	return out
}

func (s *CloudflareSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	var (
		table *tableDef
		err   error
	)
	switch {
	case req.Name == graphqlTableName || strings.HasPrefix(req.Name, graphqlTableName+"?"):
		table, err = s.customGraphQLTable(req.Name)
	case strings.HasPrefix(req.Name, graphqlTablePrefix):
		table, err = s.datasetGraphQLTable(ctx, req.Name)
	case strings.HasPrefix(req.Name, apiTablePrefix):
		table, err = s.rawAPITable(req.Name)
	case isPostTable(baseName(req.Name)):
		table, err = s.postTable(req.Name)
	default:
		table, err = s.catalogTable(req.Name)
	}
	if err != nil {
		return nil, err
	}

	strategy := table.strategy
	if req.StrategySet {
		strategy = req.Strategy
	}
	primaryKeys := table.primaryKeys
	if len(req.PrimaryKeys) > 0 {
		primaryKeys = req.PrimaryKeys
	}
	incrementalKey := table.incrementalKey
	if req.IncrementalKey != "" {
		incrementalKey = req.IncrementalKey
	}

	return &source.DynamicSourceTable{
		TableName:            req.Name,
		TablePrimaryKeys:     primaryKeys,
		TableIncrementalKey:  incrementalKey,
		TableStrategy:        strategy,
		TableIgnoresInterval: table.ignoresInterval,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("schema inference is required for the Cloudflare source")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			results := make(chan source.RecordBatchResult, 8)
			go func() {
				defer close(results)
				if err := table.read(ctx, opts, results); err != nil {
					select {
					case results <- source.RecordBatchResult{Err: fmt.Errorf("cloudflare %s: %w", req.Name, err)}:
					case <-ctx.Done():
					}
				}
			}()
			return results, nil
		},
	}, nil
}

type tableDef struct {
	primaryKeys     []string
	incrementalKey  string
	strategy        config.IncrementalStrategy
	ignoresInterval bool
	read            func(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error
}

func isValidTable(name string) bool {
	if name == graphqlTableName || strings.HasPrefix(name, graphqlTableName+"?") ||
		strings.HasPrefix(name, graphqlTablePrefix) || strings.HasPrefix(name, apiTablePrefix) {
		return true
	}
	c, err := loadCatalog()
	if err != nil {
		return false
	}
	base := baseName(name)
	_, ok := c.byName[base]
	return ok || isPostTable(base)
}

func baseName(name string) string {
	base, _, _ := strings.Cut(name, "?")
	return base
}
