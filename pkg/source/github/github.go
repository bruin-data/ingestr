package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	ingestrhttp "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"resty.dev/v3"
)

// Variables rather than constants so tests can point the source at a local server and shorten the waits.
var (
	restApiBaseUrl = "https://api.github.com"
	graphqlBaseUrl = "https://api.github.com/graphql"

	retryWait              = 1 * time.Second
	secondaryRateLimitWait = 1 * time.Minute
)

const (
	maxPageSize      = 100 // GitHub GraphQL allows up to 100
	defaultBatchSize = 50
	// A page of 50 pull requests with reviews, labels and reviewDecision nears GitHub's 10s timeout.
	pullRequestPageSize = 25
	rateLimit           = 10
	rateLimitBurst      = 5

	retryCount   = 5
	retryMaxWait = 1 * time.Hour // GitHub rate-limit windows reset hourly
	backoffMax   = 30 * time.Second

	secondaryRateLimitText = "secondary rate limit"
	retryAfterHeader       = "X-Ingestr-Retry-After"
	// Matches both GraphQL primary-limit types: RATE_LIMITED (query costs more than the points left)
	// and RATE_LIMIT (no points left).
	graphQLRateLimitType = "RATE_LIMIT"
)

type githubRateLimit int

const (
	notRateLimited githubRateLimit = iota
	primaryRateLimit
	secondaryRateLimit
)

var supportedTables = []string{
	"commits",
	"issues",
	"pull_request_commits",
	"pull_requests",
	"repo_events",
	"repositories",
	"stargazers",
}

var graphQLTables = map[string]bool{
	"issues":               true,
	"pull_request_commits": true,
	"pull_requests":        true,
	"stargazers":           true,
}

var repoListTables = map[string]bool{
	"commits":              true,
	"pull_request_commits": true,
	"pull_requests":        true,
}

// The fields GitHub's OpenAPI marks as required on every repository list response; the rest are inferred.
var repositoryFields = []schema.Column{
	{Name: "id", DataType: schema.TypeInt64, Nullable: false},
	{Name: "node_id", DataType: schema.TypeString, Nullable: true},
	{Name: "name", DataType: schema.TypeString, Nullable: true},
	{Name: "full_name", DataType: schema.TypeString, Nullable: true},
	{Name: "owner", DataType: schema.TypeJSON, Nullable: true},
	{Name: "private", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "fork", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "html_url", DataType: schema.TypeString, Nullable: true},
	{Name: "description", DataType: schema.TypeString, Nullable: true},
}

var issueFields = []schema.Column{
	{Name: "number", DataType: schema.TypeInt64, Nullable: false},
	{Name: "url", DataType: schema.TypeString, Nullable: true},
	{Name: "title", DataType: schema.TypeString, Nullable: true},
	{Name: "body", DataType: schema.TypeString, Nullable: true},
	{Name: "author", DataType: schema.TypeJSON, Nullable: true},
	{Name: "authorAssociation", DataType: schema.TypeString, Nullable: true},
	{Name: "closed", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "closedAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "createdAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "state", DataType: schema.TypeString, Nullable: true},
	{Name: "updatedAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "reactionsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "reactions", DataType: schema.TypeJSON, Nullable: true},
	{Name: "commentsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "comments", DataType: schema.TypeJSON, Nullable: true},
}

var pullRequestFields = []schema.Column{
	{Name: "repo", DataType: schema.TypeString, Nullable: false},
	{Name: "number", DataType: schema.TypeInt64, Nullable: false},
	{Name: "url", DataType: schema.TypeString, Nullable: false},
	{Name: "title", DataType: schema.TypeString, Nullable: true},
	{Name: "body", DataType: schema.TypeString, Nullable: true},
	{Name: "author", DataType: schema.TypeJSON, Nullable: true},
	{Name: "authorAssociation", DataType: schema.TypeString, Nullable: true},
	{Name: "closed", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "closedAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "createdAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "state", DataType: schema.TypeString, Nullable: true},
	{Name: "updatedAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "merged", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "mergedAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "mergedBy", DataType: schema.TypeJSON, Nullable: true},
	{Name: "isDraft", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "additions", DataType: schema.TypeInt64, Nullable: true},
	{Name: "deletions", DataType: schema.TypeInt64, Nullable: true},
	{Name: "baseRefName", DataType: schema.TypeString, Nullable: true},
	{Name: "headRefName", DataType: schema.TypeString, Nullable: true},
	{Name: "reviewDecision", DataType: schema.TypeString, Nullable: true},
	{Name: "labelsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "labels", DataType: schema.TypeJSON, Nullable: true},
	{Name: "reviewsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "reviews", DataType: schema.TypeJSON, Nullable: true},
	{Name: "labelEventsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "labelEvents", DataType: schema.TypeJSON, Nullable: true},
	{Name: "reactionsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "reactions", DataType: schema.TypeJSON, Nullable: true},
	{Name: "commentsTotalCount", DataType: schema.TypeInt64, Nullable: true},
	{Name: "comments", DataType: schema.TypeJSON, Nullable: true},
}

var repoEventFields = []schema.Column{
	{Name: "id", DataType: schema.TypeString, Nullable: false},
	{Name: "type", DataType: schema.TypeString, Nullable: true},
	{Name: "created_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "actor", DataType: schema.TypeJSON, Nullable: true},
	{Name: "repo", DataType: schema.TypeJSON, Nullable: true},
	{Name: "payload", DataType: schema.TypeJSON, Nullable: true},
	{Name: "public", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "org", DataType: schema.TypeJSON, Nullable: true},
}

var commitFields = []schema.Column{
	{Name: "sha", DataType: schema.TypeString, Nullable: false},
	{Name: "repo", DataType: schema.TypeString, Nullable: false},
	{Name: "committed_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "branch", DataType: schema.TypeString, Nullable: true},
	{Name: "node_id", DataType: schema.TypeString, Nullable: true},
	{Name: "commit", DataType: schema.TypeJSON, Nullable: true},
	{Name: "url", DataType: schema.TypeString, Nullable: true},
	{Name: "html_url", DataType: schema.TypeString, Nullable: true},
	{Name: "comments_url", DataType: schema.TypeString, Nullable: true},
	{Name: "author", DataType: schema.TypeJSON, Nullable: true},
	{Name: "committer", DataType: schema.TypeJSON, Nullable: true},
	{Name: "parents", DataType: schema.TypeJSON, Nullable: true},
}

var prCommitFields = []schema.Column{
	{Name: "repo", DataType: schema.TypeString, Nullable: false},
	{Name: "pr_number", DataType: schema.TypeInt64, Nullable: false},
	{Name: "sha", DataType: schema.TypeString, Nullable: false},
	{Name: "pr_state", DataType: schema.TypeString, Nullable: true},
	{Name: "pr_url", DataType: schema.TypeString, Nullable: true},
	{Name: "pr_title", DataType: schema.TypeString, Nullable: true},
	{Name: "pr_author", DataType: schema.TypeString, Nullable: true},
	{Name: "pr_created_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "pr_updated_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "pr_closed_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "pr_merged_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "base_ref", DataType: schema.TypeString, Nullable: true},
	{Name: "head_ref", DataType: schema.TypeString, Nullable: true},
	{Name: "head_repo", DataType: schema.TypeString, Nullable: true},
	{Name: "merge_commit_sha", DataType: schema.TypeString, Nullable: true},
	{Name: "commit_url", DataType: schema.TypeString, Nullable: true},
	{Name: "message", DataType: schema.TypeString, Nullable: true},
	{Name: "author_name", DataType: schema.TypeString, Nullable: true},
	{Name: "author_email", DataType: schema.TypeString, Nullable: true},
	{Name: "author_login", DataType: schema.TypeString, Nullable: true},
	{Name: "authored_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "committer_name", DataType: schema.TypeString, Nullable: true},
	{Name: "committer_email", DataType: schema.TypeString, Nullable: true},
	{Name: "committer_login", DataType: schema.TypeString, Nullable: true},
	{Name: "committed_at", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "parent_count", DataType: schema.TypeInt64, Nullable: true},
	{Name: "verified", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "verification_reason", DataType: schema.TypeString, Nullable: true},
	{Name: "signed_by_github", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "replaced_by_force_push", DataType: schema.TypeBoolean, Nullable: true},
	{Name: "replaced_at", DataType: schema.TypeTimestampTZ, Nullable: true},
}

var stargazerFields = []schema.Column{
	{Name: "starredAt", DataType: schema.TypeTimestampTZ, Nullable: true},
	{Name: "node", DataType: schema.TypeJSON, Nullable: true},
}

type GithubSource struct {
	owner         string
	repo          string
	apiKey        string
	restClient    *ingestrhttp.Client
	graphqlClient *ingestrhttp.Client
}

func NewGitHubSource() *GithubSource {
	return &GithubSource{}
}

func (s *GithubSource) HandlesIncrementality() bool {
	return true
}

func (s *GithubSource) Schemes() []string {
	return []string{"github"}
}

func (s *GithubSource) Connect(ctx context.Context, uri string) error {
	owner, repo, apiKey, err := parseGitHubURI(uri)
	if err != nil {
		return err
	}

	s.owner = owner
	s.repo = repo
	s.apiKey = apiKey

	// Build client options
	restOpts := []ingestrhttp.Option{
		ingestrhttp.WithBaseURL(restApiBaseUrl),
		ingestrhttp.WithTimeout(60 * time.Second),
		ingestrhttp.WithRateLimiter(rateLimit, rateLimitBurst),
		ingestrhttp.WithRetry(retryCount, retryWait, retryMaxWait),
		ingestrhttp.WithRetryCondition(githubRetryCondition),
		ingestrhttp.WithRetryStrategy(s.githubRetryStrategy),
		ingestrhttp.WithDebug(config.DebugMode),
	}

	graphqlOpts := []ingestrhttp.Option{
		ingestrhttp.WithBaseURL(graphqlBaseUrl),
		ingestrhttp.WithTimeout(60 * time.Second),
		ingestrhttp.WithRateLimiter(rateLimit, rateLimitBurst),
		ingestrhttp.WithRetry(retryCount, retryWait, retryMaxWait),
		// GraphQL queries are POSTs but read-only; resty skips retries for POST otherwise.
		ingestrhttp.WithAllowNonIdempotentRetry(),
		ingestrhttp.WithRetryCondition(githubRetryCondition),
		ingestrhttp.WithRetryStrategy(s.githubRetryStrategy),
		ingestrhttp.WithDebug(config.DebugMode),
	}

	// Add auth if access_token is provided (optional - unauthenticated has 60 req/hour limit)
	if s.apiKey != "" {
		restOpts = append(restOpts, ingestrhttp.WithAuth(ingestrhttp.NewBearerAuth(s.apiKey)))
		graphqlOpts = append(graphqlOpts, ingestrhttp.WithAuth(ingestrhttp.NewBearerAuth(s.apiKey)))
		config.Debug("[GITHUB] Connected to %s (authenticated)", s.target())
	} else {
		config.Debug("[GITHUB] Connected to %s (unauthenticated - 60 requests/hour limit)", s.target())
	}

	s.restClient = ingestrhttp.New(restOpts...)
	s.graphqlClient = ingestrhttp.New(graphqlOpts...)
	s.restClient.Resty().AddResponseMiddleware(moveRetryAfter)
	s.graphqlClient.Resty().AddResponseMiddleware(moveRetryAfter)

	return nil
}

// moveRetryAfter moves Retry-After to retryAfterHeader. resty waits out a 429/503 with Retry-After
// itself, without calling the retry strategy, so that wait would skip clampWait and the warning.
func moveRetryAfter(_ *resty.Client, resp *resty.Response) error {
	h := resp.Header()
	if v := h.Get("Retry-After"); v != "" {
		h.Del("Retry-After")
		h.Set(retryAfterHeader, v)
	}
	return nil
}

func githubRetryCondition(resp *ingestrhttp.Response, _ error) bool {
	return githubRateLimitKind(resp) != notRateLimited
}

// githubRetryStrategy waits as long as GitHub asks, with a warning, and backs off exponentially
// after other errors.
func (s *GithubSource) githubRetryStrategy(resp *ingestrhttp.Response, _ error) (time.Duration, error) {
	wait, kind, ok := githubRetryWait(resp, time.Now())
	if !ok {
		return githubBackoff(resp), nil
	}
	if kind == notRateLimited {
		output.Warnf("\nWarning: GitHub answered %d for %s and asked to retry later, waiting %v before retrying\n", resp.StatusCode(), s.target(), roundWait(wait))
	} else {
		output.Warnf("\nWarning: GitHub rate limit exceeded for %s, waiting %v before retrying\n", s.target(), roundWait(wait))
	}
	return wait, nil
}

// githubRateLimitKind tells GitHub's rate-limit answers apart. REST answers 403/429. GraphQL answers
// 200 with a RATE_LIMIT* error type for its primary limit, and 200 or 403 with a message for its
// secondary limit. A 429 is always a rate limit.
func githubRateLimitKind(resp *ingestrhttp.Response) githubRateLimit {
	if resp == nil {
		return notRateLimited
	}
	h := resp.Header()
	switch resp.StatusCode() {
	case http.StatusTooManyRequests:
		if h.Get("X-RateLimit-Remaining") == "0" {
			return primaryRateLimit
		}
		return secondaryRateLimit
	case http.StatusForbidden:
		if h.Get("X-RateLimit-Remaining") == "0" {
			return primaryRateLimit
		}
		if h.Get(retryAfterHeader) != "" || mentionsRateLimit(resp.String()) {
			return secondaryRateLimit
		}
	case http.StatusOK:
		return graphQLRateLimitKind(resp.Body())
	}
	return notRateLimited
}

// graphQLRateLimitKind reads only the errors of a GraphQL response. A secondary-limit message wins
// over a RATE_LIMIT* type, so the shorter wait is used when both appear.
func graphQLRateLimitKind(body []byte) githubRateLimit {
	if !bytes.Contains(body, []byte(`"errors"`)) {
		return notRateLimited
	}
	var parsed struct {
		Errors []graphQLError `json:"errors"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return notRateLimited
	}
	kind := notRateLimited
	for _, e := range parsed.Errors {
		if mentionsSecondaryLimit(e.Message) {
			return secondaryRateLimit
		}
		if strings.Contains(e.Type, graphQLRateLimitType) {
			kind = primaryRateLimit
		}
	}
	return kind
}

func mentionsRateLimit(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, "rate limit") || strings.Contains(t, "abuse detection")
}

func mentionsSecondaryLimit(text string) bool {
	t := strings.ToLower(text)
	return strings.Contains(t, secondaryRateLimitText) || strings.Contains(t, "abuse detection")
}

// githubRetryWait returns how long GitHub asks us to wait: Retry-After, else until
// x-ratelimit-reset for a primary limit or a spent quota, else a wait that doubles per attempt
// from secondaryRateLimitWait. A GraphQL query that costs more than the points left keeps
// x-ratelimit-remaining above zero, so the reset is used for every primary limit; a reset that has
// already passed while the limit still holds gets the doubling wait instead. Times come from the
// response's Date header, so a local clock ahead of GitHub's doesn't end a wait early. Never below
// retryWait, since resty treats a zero delay as "wait the maximum".
func githubRetryWait(resp *ingestrhttp.Response, now time.Time) (time.Duration, githubRateLimit, bool) {
	if resp == nil {
		return 0, notRateLimited, false
	}
	kind := githubRateLimitKind(resp)
	h := resp.Header()
	now = serverTime(h, now)
	if wait, ok := retryAfter(h, now); ok {
		return clampWait(wait), kind, true
	}
	if kind == notRateLimited {
		return 0, kind, false
	}
	if kind == primaryRateLimit || h.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if wait := time.Unix(reset, 0).Sub(now) + time.Second; wait > 0 {
				return clampWait(wait), kind, true
			}
		}
	}
	return clampWait(secondaryRateLimitWait << (retryAttempt(resp) - 1)), kind, true
}

// retryAfter parses the moved Retry-After header: seconds, capped at retryMaxWait before they are
// converted so a huge value can't overflow, or an HTTP date.
func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	v := strings.TrimSpace(h.Get(retryAfterHeader))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		return time.Duration(min(max(secs, 0), int64(retryMaxWait/time.Second))) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return t.Sub(now), true
	}
	return 0, false
}

func serverTime(h http.Header, fallback time.Time) time.Time {
	if t, err := http.ParseTime(h.Get("Date")); err == nil {
		return t
	}
	return fallback
}

func clampWait(d time.Duration) time.Duration {
	return min(max(d, retryWait), retryMaxWait)
}

func roundWait(d time.Duration) time.Duration {
	if d < time.Second {
		return d
	}
	return d.Round(time.Second)
}

func retryAttempt(resp *ingestrhttp.Response) int {
	if resp != nil && resp.Attempt() > 0 {
		return min(resp.Attempt(), 16)
	}
	return 1
}

func githubBackoff(resp *ingestrhttp.Response) time.Duration {
	return min(retryWait<<(retryAttempt(resp)-1), backoffMax)
}

// target names the run in messages: owner/repo, just the owner when no repo is set, or the
// listed repositories when the URI has no owner.
func (s *GithubSource) target() string {
	switch {
	case s.owner == "":
		return "the listed repositories"
	case s.repo == "":
		return s.owner
	}
	return s.owner + "/" + s.repo
}

func parseGitHubURI(uri string) (owner, repo, apiKey string, err error) {
	if !strings.HasPrefix(uri, "github://") {
		return "", "", "", fmt.Errorf("invalid github URI: must start with github://")
	}

	rest := strings.TrimPrefix(uri, "github://")
	parts := strings.SplitN(rest, "?", 2)

	if len(parts) < 2 {
		return "", "", "", fmt.Errorf("github URI must include query parameters (github://?access_token=...&owner=...&repo=...)")
	}

	values, err := url.ParseQuery(parts[1])
	if err != nil {
		return "", "", "", fmt.Errorf("failed to parse github URI query: %w", err)
	}

	// Get owner and repo from query parameters
	owner = values.Get("owner")
	repo = values.Get("repo")

	if strings.Contains(owner, "/") {
		return "", "", "", fmt.Errorf("owner must be a user or organization login, got %q", owner)
	}
	if strings.Contains(repo, "/") {
		return "", "", "", fmt.Errorf("repo must be a bare repository name, got %q: set owner=<owner> and repo=<name>", repo)
	}
	if repo != "" && owner == "" {
		return "", "", "", fmt.Errorf("repo %q needs owner in the URI (github://?access_token=...&owner=<owner>&repo=%s)", repo, repo)
	}

	// Accept both api_key and access_token for flexibility (optional)
	apiKey = values.Get("api_key")
	if apiKey == "" {
		apiKey = values.Get("access_token")
	}
	// access_token is optional - unauthenticated requests have lower rate limits (60/hour vs 5000/hour)

	return owner, repo, apiKey, nil
}

func (s *GithubSource) Close(ctx context.Context) error {
	var errs []error
	if s.restClient != nil {
		if err := s.restClient.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.graphqlClient != nil {
		if err := s.graphqlClient.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

func (s *GithubSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName, sel, err := parseTableName(req.Name, s.owner)
	if err != nil {
		return nil, err
	}

	if !isValidTable(tableName) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", req.Name, strings.Join(supportedTables, ", "))
	}

	switch {
	case repoListTables[tableName]:
		if sel == nil && s.owner == "" {
			return nil, fmt.Errorf("table %[1]s needs owner in the URI, or a list of repositories: %[1]s:<owner>/<repo>, or %[1]s:<owner>/* for every repository of an owner", tableName)
		}
	case tableName == "repositories":
		if s.owner == "" {
			return nil, fmt.Errorf("table repositories needs owner in the URI")
		}
	default:
		if s.repo == "" {
			return nil, fmt.Errorf("table %s needs owner and repo in the URI (only commits, pull_request_commits and pull_requests can list repositories)", tableName)
		}
	}

	tableSchema, err := s.getSchema(ctx, tableName)
	if err != nil {
		return nil, err
	}
	if tableName == "commits" && s.readsManyRepos(sel) {
		tableSchema.PrimaryKeys = []string{"repo", "sha"}
	}

	// Default strategy is replace; repo_events and commits use merge with incremental loading
	incrementalKey := ""
	strategy := config.StrategyReplace

	switch tableName {
	case "repo_events":
		incrementalKey = "created_at"
		strategy = config.StrategyMerge
	case "commits":
		incrementalKey = "committed_at"
		strategy = config.StrategyMerge
	case "pull_request_commits":
		incrementalKey = "pr_updated_at"
		strategy = config.StrategyMerge
	case "pull_requests":
		incrementalKey = "updatedAt"
		strategy = config.StrategyMerge
	}

	return &source.DynamicSourceTable{
		TableName:           tableName,
		TablePrimaryKeys:    tableSchema.PrimaryKeys, // Use primary keys from schema
		TableIncrementalKey: incrementalKey,
		TableStrategy:       strategy,
		KnownSchema:         false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return tableSchema, nil
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, sel, opts)
		},
	}, nil
}

// repoSelection is the parsed list of a "commits:...", "pull_request_commits:..." or
// "pull_requests:..." table: repositories named one by one, as owner/name in the order written, and
// owners whose every repository is read through <owner>/*.
type repoSelection struct {
	repos  []string
	owners []string
}

// parseTableName splits "commits:<repo>,<owner>/<repo>,<owner>/*" (or the same list after
// pull_request_commits or pull_requests) into the table and its selection: trimmed, a bare name
// under defaultOwner, without empty entries or case-insensitive duplicates. The selection is nil
// without a list. Other tables keep their full name, so a ":" suffix fails the table check.
func parseTableName(name, defaultOwner string) (string, *repoSelection, error) {
	base, args, ok := strings.Cut(name, ":")
	if !ok || !repoListTables[base] {
		return name, nil, nil
	}

	sel := &repoSelection{}
	seenRepos := make(map[string]bool)
	seenOwners := make(map[string]bool)
	for _, entry := range strings.Split(args, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		owner, repo, qualified := strings.Cut(entry, "/")
		owner, repo = strings.TrimSpace(owner), strings.TrimSpace(repo)
		switch {
		case strings.Contains(owner, "*"):
			return "", nil, wildcardError(entry, name)
		case !qualified && defaultOwner == "":
			return "", nil, fmt.Errorf("repository %q in table %s has no owner and the URI has no owner: write it as <owner>/%s, or use <owner>/* for every repository of an owner", entry, name, entry)
		case !qualified:
			owner, repo = defaultOwner, owner
		case owner == "" || strings.Contains(repo, "/"):
			return "", nil, invalidRepositoryError(entry, name, defaultOwner)
		case repo == "*":
			if !seenOwners[strings.ToLower(owner)] {
				seenOwners[strings.ToLower(owner)] = true
				sel.owners = append(sel.owners, owner)
			}
			continue
		case strings.Contains(repo, "*"):
			return "", nil, wildcardError(entry, name)
		case repo == "":
			return "", nil, fmt.Errorf("invalid repository %q in table %s: use %s/* for every repository of %s, or %s/<repo>", entry, name, owner, owner, owner)
		}
		fullName := owner + "/" + repo
		if seenRepos[strings.ToLower(fullName)] {
			continue
		}
		seenRepos[strings.ToLower(fullName)] = true
		sel.repos = append(sel.repos, fullName)
	}
	if len(sel.repos) == 0 && len(sel.owners) == 0 {
		return "", nil, fmt.Errorf("table %s lists no repositories, use %s:<repo>,<owner>/<repo>,<owner>/*", name, base)
	}
	return base, sel, nil
}

func wildcardError(entry, table string) error {
	return fmt.Errorf("invalid repository %q in table %s: a wildcard can only be <owner>/*, which reads every repository of the owner", entry, table)
}

func invalidRepositoryError(entry, table, defaultOwner string) error {
	if defaultOwner == "" {
		return fmt.Errorf("invalid repository %q in table %s: use <owner>/<repo>, or <owner>/* for every repository of an owner", entry, table)
	}
	return fmt.Errorf("invalid repository %q in table %s: use <repo> for a repository of %s, <owner>/<repo>, or <owner>/* for every repository of an owner", entry, table, defaultOwner)
}

// readsManyRepos reports whether rows come from a repository list or from every repository of the
// owner, rather than from the URI repo alone.
func (s *GithubSource) readsManyRepos(sel *repoSelection) bool {
	return sel != nil || s.repo == ""
}

func (s *GithubSource) getSchema(ctx context.Context, table string) (*schema.TableSchema, error) {
	var fields []schema.Column
	var primaryKeys []string

	switch table {
	case "commits":
		fields = commitFields
		primaryKeys = []string{"sha"}
	case "issues":
		fields = issueFields
		primaryKeys = nil
	case "pull_request_commits":
		fields = prCommitFields
		primaryKeys = []string{"repo", "pr_number", "sha"}
	case "pull_requests":
		fields = pullRequestFields
		primaryKeys = []string{"url"}
	case "repo_events":
		fields = repoEventFields
		primaryKeys = []string{"id"}
	case "repositories":
		fields = repositoryFields
		primaryKeys = []string{"id"}
	case "stargazers":
		fields = stargazerFields
		primaryKeys = nil
	default:
		return nil, fmt.Errorf("unsupported table: %s", table)
	}

	return &schema.TableSchema{
		Name:        table,
		Columns:     fields,
		PrimaryKeys: primaryKeys,
	}, nil
}

func (s *GithubSource) read(ctx context.Context, table string, sel *repoSelection, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	if !isValidTable(table) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", table, strings.Join(supportedTables, ", "))
	}
	if s.apiKey == "" && graphQLTables[table] {
		return nil, fmt.Errorf("the %s table reads GitHub's GraphQL API, which needs an access_token", table)
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "commits":
			err = s.readCommits(ctx, opts, results, sel)
		case "issues":
			err = s.readIssues(ctx, opts, results)
		case "pull_request_commits":
			err = s.readPRCommits(ctx, opts, results, sel)
		case "pull_requests":
			err = s.readPullRequests(ctx, opts, results, sel)
		case "repo_events":
			err = s.readRepoEvents(ctx, opts, results)
		case "repositories":
			err = s.readRepositories(ctx, opts, results)
		case "stargazers":
			err = s.readStargazers(ctx, opts, results)
		default:
			err = fmt.Errorf("unsupported table: %s", table)
		}

		if err != nil {
			results <- source.RecordBatchResult{Err: err}
		}
	}()

	return results, nil
}

func isValidTable(table string) bool {
	for _, t := range supportedTables {
		if t == table {
			return true
		}
	}
	return false
}

// GraphQL types
type graphQLRequest struct {
	Query     string                 `json:"query"`
	Variables map[string]interface{} `json:"variables,omitempty"`
}

type graphQLResponse struct {
	Data      json.RawMessage `json:"data"`
	Errors    []graphQLError  `json:"errors,omitempty"`
	RateLimit *rateLimitInfo  `json:"rateLimit,omitempty"`
}

type graphQLError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// graphQLErrors is a GraphQL answer with errors, kept typed so callers can tell a missing
// repository (NOT_FOUND) from other failures.
type graphQLErrors []graphQLError

func (e graphQLErrors) Error() string {
	msgs := make([]string, 0, len(e))
	for _, ge := range e {
		msgs = append(msgs, ge.Message)
	}
	return "graphql errors: " + strings.Join(msgs, "; ")
}

func (e graphQLErrors) allOfType(t string) bool {
	for _, ge := range e {
		if ge.Type != t {
			return false
		}
	}
	return len(e) > 0
}

type rateLimitInfo struct {
	Limit     int    `json:"limit"`
	Cost      int    `json:"cost"`
	Remaining int    `json:"remaining"`
	ResetAt   string `json:"resetAt"`
}

func (s *GithubSource) executeGraphQL(ctx context.Context, query string, variables map[string]interface{}) (json.RawMessage, *rateLimitInfo, error) {
	reqBody := graphQLRequest{
		Query:     query,
		Variables: variables,
	}

	config.Debug("[GITHUB] Executing GraphQL query")

	httpResp, err := s.graphqlClient.R(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(reqBody).
		Post("")
	if err != nil {
		return nil, nil, fmt.Errorf("graphql request failed: %w", err)
	}

	if !httpResp.IsSuccess() {
		return nil, nil, fmt.Errorf("graphql request failed with status %d: %s", httpResp.StatusCode(), httpResp.String())
	}

	// Decoded here rather than via SetResult: the rate-limit retry condition reads the body,
	// and a result reused across retries would keep a rate-limited attempt's errors.
	var resp graphQLResponse
	if err := httpResp.JSON(&resp); err != nil {
		return nil, nil, fmt.Errorf("failed to decode graphql response: %w", err)
	}

	if len(resp.Errors) > 0 {
		return nil, nil, graphQLErrors(resp.Errors)
	}

	// Extract rateLimit from data (GitHub returns it in the data field)
	var rateLimit *rateLimitInfo
	var dataMap map[string]interface{}
	if err := json.Unmarshal(resp.Data, &dataMap); err == nil {
		if rlData, ok := dataMap["rateLimit"].(map[string]interface{}); ok {
			rateLimit = &rateLimitInfo{}
			if limit, ok := rlData["limit"].(float64); ok {
				rateLimit.Limit = int(limit)
			}
			if cost, ok := rlData["cost"].(float64); ok {
				rateLimit.Cost = int(cost)
			}
			if remaining, ok := rlData["remaining"].(float64); ok {
				rateLimit.Remaining = int(remaining)
			}
			if resetAt, ok := rlData["resetAt"].(string); ok {
				rateLimit.ResetAt = resetAt
			}
		}
	}

	// Log rate limit info
	if rateLimit != nil {
		config.Debug("[GITHUB] Rate limit: %d/%d remaining (cost: %d, resets: %s)",
			rateLimit.Remaining, rateLimit.Limit, rateLimit.Cost, rateLimit.ResetAt)
	}

	return resp.Data, rateLimit, nil
}

// GraphQL Queries
const issuesQuery = `
query($owner: String!, $name: String!, $issues_per_page: Int!, $first_reactions: Int!, $first_comments: Int!, $page_after: String) {
  repository(owner: $owner, name: $name) {
    issues(first: $issues_per_page, orderBy: {field: CREATED_AT, direction: DESC}, after: $page_after) {
      totalCount
      pageInfo {
        endCursor
        startCursor
      }
      nodes {
        number
        url
        title
        body
        author {login avatarUrl url}
        authorAssociation
        closed
        closedAt
        createdAt
        state
        updatedAt
        reactions(first: $first_reactions) {
          totalCount
          nodes {
            user {login avatarUrl url}
            content
            createdAt
          }
        }
        comments(first: $first_comments) {
          totalCount
          nodes {
            id
            url
            body
            author {avatarUrl login url}
            authorAssociation
            createdAt
            reactionGroups {content createdAt}
			# reactions(first: 0) {
            #   totalCount
            #   nodes {
            #     # id
            #     user {login avatarUrl url}
            #     content
            #     createdAt
            #   }
            # }
          }
        }
      }
    }
  }
  rateLimit {
    limit
    cost
    remaining
    resetAt
  }
}`

const pullRequestsQuery = `
query($owner: String!, $name: String!, $issues_per_page: Int!, $first_reactions: Int!, $first_comments: Int!, $page_after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: $issues_per_page, orderBy: {field: UPDATED_AT, direction: DESC}, after: $page_after) {
      totalCount
      pageInfo {
        endCursor
        startCursor
      }
      nodes {
        number
        url
        title
        body
        author {login avatarUrl url __typename}
        authorAssociation
        closed
        closedAt
        createdAt
        state
        updatedAt
        merged
        mergedAt
        mergedBy {login url __typename}
        isDraft
        additions
        deletions
        baseRefName
        headRefName
        reviewDecision
        labels(first: 100) {
          totalCount
          nodes {name}
        }
        reviews(first: 100) {
          totalCount
          nodes {
            id
            url
            author {login url __typename}
            authorAssociation
            state
            body
            submittedAt
            commit {oid}
          }
        }
        labelEvents: timelineItems(itemTypes: [LABELED_EVENT, UNLABELED_EVENT], first: 100) {
          totalCount
          nodes {
            __typename
            ... on LabeledEvent {actor {login __typename} label {name} createdAt}
            ... on UnlabeledEvent {actor {login __typename} label {name} createdAt}
          }
        }
        reactions(first: $first_reactions) {
          totalCount
          nodes {
            user {login avatarUrl url}
            content
            createdAt
          }
        }
        comments(first: $first_comments) {
          totalCount
          nodes {
            id
            url
            body
            author {avatarUrl login url}
            authorAssociation
            createdAt
            reactionGroups {content createdAt}
			# reactions(first: 0) {
            #   totalCount
            #   nodes {
            #     # id
            #     user {login avatarUrl url}
            #     content
            #     createdAt
            #   }
            # }
          }
        }
      }
    }
  }
  rateLimit {
    limit
    cost
    remaining
    resetAt
  }
}`

const stargazersQuery = `
query($owner: String!, $name: String!, $items_per_page: Int!, $page_after: String) {
  repository(owner: $owner, name: $name) {
    stargazers(first: $items_per_page, orderBy: {field: STARRED_AT, direction: DESC}, after: $page_after) {
      pageInfo {
        endCursor
        startCursor
      }
      edges {
        starredAt
        node {
          login
          avatarUrl
          url
        }
      }
    }
  }
  rateLimit {
    limit
    cost
    remaining
    resetAt
  }
}`

const commentReactionsQuery = `
node_%s: node(id:"%s") {
     ... on IssueComment {
      id
      reactions(first: 100) {
        totalCount
        nodes {
            user {login avatarUrl url}
            content
            createdAt
          }
      }
    }
  }
}`

func (s *GithubSource) readIssues(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[GITHUB] Reading issues for %s/%s", s.owner, s.repo)

	pageSize := opts.PageSize
	if pageSize <= 0 || pageSize > maxPageSize {
		pageSize = defaultBatchSize
	}

	variables := map[string]interface{}{
		"issues_per_page": pageSize,
		"first_reactions": 100,
		"first_comments":  100,
	}

	_, err := s.paginateGraphQL(ctx, opts, results, s.owner, s.repo, issuesQuery, "issues", "nodes", issueFields, variables, s.transformIssue, nil)
	return err
}

func normalizeDictionaries(item map[string]interface{}) map[string]interface{} {
	normalized := make(map[string]interface{})
	for key, value := range item {
		if valueMap, ok := value.(map[string]interface{}); ok {
			if totalCount, hasTotalCount := valueMap["totalCount"]; hasTotalCount {
				normalized[key+"TotalCount"] = totalCount
				if nodes, hasNodes := valueMap["nodes"]; hasNodes {
					normalized[key] = nodes
				}
			} else {
				normalized[key] = value
			}
		} else {
			normalized[key] = value
		}
	}
	return normalized
}

func (s *GithubSource) transformIssue(node map[string]interface{}) map[string]interface{} {
	return normalizeDictionaries(node)
}

func (s *GithubSource) readPullRequests(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, sel *repoSelection) error {
	return s.readSelectedRepos(ctx, opts, sel, "pull requests", func(ctx context.Context, opts source.ReadOptions, fullName string) (int, error) {
		return s.readRepoPullRequests(ctx, opts, results, fullName)
	})
}

// readRepoPullRequests lists one repository's pull requests by last update, newest first, and
// emits those updated in the interval, each once per run.
func (s *GithubSource) readRepoPullRequests(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName string) (int, error) {
	config.Debug("[GITHUB] Reading pull requests for %s", fullName)
	owner, name, _ := strings.Cut(fullName, "/")

	pageSize := opts.PageSize
	if pageSize <= 0 || pageSize > maxPageSize {
		pageSize = pullRequestPageSize
	}

	variables := map[string]interface{}{
		"issues_per_page": pageSize,
		"first_reactions": 100,
		"first_comments":  100,
	}

	transform := func(node map[string]interface{}) map[string]interface{} {
		row := normalizeDictionaries(node)
		row["repo"] = fullName
		return row
	}
	seen := make(map[string]bool)
	inInterval := func(node map[string]interface{}) (bool, bool, error) {
		updatedAt, _ := node["updatedAt"].(string)
		read, stop, err := prInInterval(updatedAt, opts)
		if err != nil || !read {
			return read, stop, err
		}
		prURL, _ := node["url"].(string)
		if seen[prURL] {
			return false, false, nil
		}
		seen[prURL] = true
		return true, false, nil
	}

	sent, err := s.paginateGraphQL(ctx, opts, results, owner, name, pullRequestsQuery, "pullRequests", "nodes", pullRequestFields, variables, transform, inInterval)
	if err != nil {
		err = fmt.Errorf("failed to list the pull requests of %s: %w", fullName, err)
		var gqlErr graphQLErrors
		if errors.As(err, &gqlErr) && prRepoUnavailable(gqlErr) {
			return sent, unavailableRepoError{err, "NOT_FOUND"}
		}
	}
	return sent, err
}

func (s *GithubSource) readStargazers(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[GITHUB] Reading stargazers for %s/%s", s.owner, s.repo)

	pageSize := opts.PageSize
	if pageSize <= 0 || pageSize > maxPageSize {
		pageSize = defaultBatchSize
	}

	variables := map[string]interface{}{
		"items_per_page": pageSize,
	}

	_, err := s.paginateGraphQL(ctx, opts, results, s.owner, s.repo, stargazersQuery, "stargazers", "edges", stargazerFields, variables, s.transformStargazer, nil)
	return err
}

func (s *GithubSource) transformStargazer(edge map[string]interface{}) map[string]interface{} {
	return edge
}

func (s *GithubSource) readRepoEvents(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[GITHUB] Reading repo events for %s/%s", s.owner, s.repo)

	// Get date filters for incremental loading
	startFilter := opts.IntervalStart
	endFilter := opts.IntervalEnd

	// GitHub Events API only returns max ~300 events (3 pages) and max 30 days
	eventsPath := fmt.Sprintf("/repos/%s/%s/events?per_page=100", url.PathEscape(s.owner), url.PathEscape(s.repo))
	nextURL := eventsPath
	totalSent := 0
	batchNum := 0
	var lastRemaining string

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		var events []map[string]interface{}
		httpResp, err := s.restClient.R(ctx).
			SetResult(&events).
			Get(nextURL)
		if err != nil {
			return fmt.Errorf("failed to fetch repo events: %w", err)
		}

		if !httpResp.IsSuccess() {
			return fmt.Errorf("failed to fetch repo events with status %d: %s", httpResp.StatusCode(), httpResp.String())
		}

		remaining := httpResp.Header().Get("x-ratelimit-remaining")
		if remaining != "" {
			lastRemaining = remaining
		}
		config.Debug("[GITHUB] Got %d events, requests remaining: %s", len(events), remaining)

		if len(events) == 0 {
			break
		}

		// Filter events by date range (incremental logic - client-side)
		var filteredEvents []map[string]interface{}
		var accBytes int64
		stopPagination := false

		flush := func() error {
			if len(filteredEvents) == 0 {
				return nil
			}
			record, err := arrowconv.ItemsToArrowRecordWithSchema(filteredEvents, repoEventFields, opts.ExcludeColumns)
			if err != nil {
				return fmt.Errorf("failed to convert events to Arrow: %w", err)
			}

			batchNum++
			config.Debug("[GITHUB] Sending batch %d with %d events", batchNum, len(filteredEvents))
			results <- source.RecordBatchResult{Batch: record}
			totalSent += len(filteredEvents)

			// Update rate limit info below the spinner (on a separate line)
			if lastRemaining != "" {
				config.Debug("[GITHUB] repo_events: %d rows | requests: %d | remaining: %s",
					totalSent, batchNum, lastRemaining)
			}

			filteredEvents = nil
			accBytes = 0
			return nil
		}

		for _, event := range events {
			var createdAtStr string
			if v, ok := event["created_at"]; ok {
				if s, ok := v.(string); ok {
					createdAtStr = s
				}
			}
			if createdAtStr == "" {
				continue
			}

			eventDate, err := time.Parse(time.RFC3339, createdAtStr)
			if err != nil {
				continue
			}

			// Events are returned newest first
			// If we hit an event older than start filter, stop pagination
			if startFilter != nil && eventDate.Before(*startFilter) {
				stopPagination = true
				break
			}

			// Skip events newer than end filter
			if endFilter != nil && eventDate.After(*endFilter) {
				continue
			}

			transformed := s.transformRepoEvent(event)

			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(transformed)
				if len(filteredEvents) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						return err
					}
				}
				accBytes += rowBytes
			}
			filteredEvents = append(filteredEvents, transformed)

			if opts.Limit > 0 && totalSent+len(filteredEvents) >= opts.Limit {
				stopPagination = true
				break
			}
		}

		if err := flush(); err != nil {
			return err
		}

		if opts.Limit > 0 && totalSent >= opts.Limit {
			config.Debug("[GITHUB] Reached limit of %d records", opts.Limit)
			break
		}

		if stopPagination {
			config.Debug("[GITHUB] Reached events older than start filter, stopping pagination")
			break
		}

		// Check for next page using Link header
		linkHeader := httpResp.Header().Get("Link")
		nextURL = extractNextPageURL(linkHeader)
		if nextURL == "" {
			break
		}
	}

	config.Debug("[GITHUB] Finished reading repo events, total records: %d", totalSent)
	// No need to print at the end - last iteration already printed the final state
	return nil
}

var errEmptyRepository = errors.New("repository is empty")

// unavailableRepoError is GitHub's answer saying the repository can't be read with this token:
// missing, blocked, or forbidden for a reason other than a rate limit. answer is the REST status
// or the GraphQL error type.
type unavailableRepoError struct {
	error
	answer string
}

func repoUnavailable(resp *ingestrhttp.Response) bool {
	switch resp.StatusCode() {
	case http.StatusNotFound, http.StatusUnavailableForLegalReasons:
		return true
	case http.StatusForbidden:
		return githubRateLimitKind(resp) == notRateLimited
	}
	return false
}

func (s *GithubSource) readCommits(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, sel *repoSelection) error {
	return s.readSelectedRepos(ctx, opts, sel, "commits", func(ctx context.Context, opts source.ReadOptions, fullName string) (int, error) {
		return s.readRepoCommits(ctx, opts, results, fullName)
	})
}

// readSelectedRepos reads the URI repo, or the selected repositories, or every repository of the
// owner except forks when neither is given, with readRepo. A repository found through an owner's
// listing that can't be read is skipped with a warning; a repository named in the list or the URI
// fails the run.
func (s *GithubSource) readSelectedRepos(ctx context.Context, opts source.ReadOptions, sel *repoSelection, what string, readRepo func(context.Context, source.ReadOptions, string) (int, error)) error {
	repos, err := s.resolveCommitRepos(ctx, sel, what)
	if err != nil {
		return err
	}

	sent := 0
	for _, r := range repos {
		repoOpts := opts
		if opts.Limit > 0 {
			repoOpts.Limit = opts.Limit - sent
			if repoOpts.Limit <= 0 {
				break
			}
		}
		n, err := readRepo(ctx, repoOpts, r.fullName)
		sent += n
		var unavailable unavailableRepoError
		if !r.explicit && errors.As(err, &unavailable) {
			output.Warnf("\nWarning: skipping the %s of %s, GitHub answered %s\n", what, r.fullName, unavailable.answer)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// readRepoCommits lists the commits that reached the default branch in the interval, via repository
// activity; before the first recorded activity (early March 2023 at the earliest) it filters by committer date.
func (s *GithubSource) readRepoCommits(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName string) (int, error) {
	config.Debug("[GITHUB] Reading commits for %s", fullName)
	branch, err := s.defaultBranch(ctx, fullName)
	if err != nil {
		return 0, err
	}
	if opts.IntervalStart == nil {
		return s.readRepoCommitsByDate(ctx, opts, results, fullName, branch, nil, nil, opts.IntervalEnd)
	}

	recordedFrom, err := s.firstBranchActivity(ctx, fullName, branch)
	if err != nil {
		return s.readCommitsWithoutActivity(ctx, opts, results, fullName, branch, nil, *opts.IntervalStart, opts.IntervalEnd, err)
	}
	end := opts.IntervalEnd
	if recordedFrom.IsZero() || (end != nil && end.Before(recordedFrom)) {
		return s.readRepoCommitsByDate(ctx, opts, results, fullName, branch, nil, opts.IntervalStart, end)
	}

	start := *opts.IntervalStart
	sent := 0
	seen := map[string]bool{}
	if start.Before(recordedFrom) {
		n, err := s.readRepoCommitsByDate(ctx, opts, results, fullName, branch, seen, &start, &recordedFrom)
		sent += n
		if err != nil || (opts.Limit > 0 && sent >= opts.Limit) {
			return sent, err
		}
		start = recordedFrom
	}
	activityOpts := opts
	if opts.Limit > 0 {
		activityOpts.Limit = opts.Limit - sent
	}
	n, err := s.readRepoCommitsByActivity(ctx, activityOpts, results, fullName, branch, seen, start, end)
	return sent + n, err
}

func (s *GithubSource) readRepoCommitsByDate(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, start, end *time.Time) (int, error) {
	params := url.Values{}
	params.Set("per_page", strconv.Itoa(maxPageSize))
	if start != nil {
		params.Set("since", start.UTC().Format(time.RFC3339))
	}
	if end != nil {
		params.Set("until", end.UTC().Format(time.RFC3339))
	}
	n, err := s.paginateCommits(ctx, opts, results, fullName, branch, seen, repoPath(fullName)+"/commits?"+params.Encode(), "")
	if errors.Is(err, errEmptyRepository) {
		config.Debug("[GITHUB] %s has no commits yet", fullName)
		return n, nil
	}
	return n, err
}

// readRepoCommitsByActivity compares the branch after the last push before start with after the last push
// in [start, end], so a push GitHub didn't record is read by the next window with a recorded push.
func (s *GithubSource) readRepoCommitsByActivity(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, start time.Time, end *time.Time) (int, error) {
	var base string
	var states []string
	chained, forced := false, false
	params := url.Values{"ref": {branch}, "per_page": {strconv.Itoa(maxPageSize)}}
	for nextURL := repoPath(fullName) + "/activity?" + params.Encode(); nextURL != "" && !chained; {
		var page []branchActivity
		resp, err := s.getRepoJSON(ctx, nextURL, fullName, "activity", &page)
		if err != nil {
			return s.readCommitsWithoutActivity(ctx, opts, results, fullName, branch, seen, start, end, err)
		}
		nextURL = extractNextPageURL(resp.Header().Get("Link"))
		for _, a := range page {
			if end != nil && a.Timestamp.After(*end) {
				continue
			}
			if a.Timestamp.Before(start) {
				base, chained = a.After, true
				break
			}
			if !isZeroSHA(a.After) {
				states = append(states, a.After)
			}
			forced = forced || a.ActivityType == "force_push"
			base = a.Before
		}
	}
	if len(states) == 0 {
		config.Debug("[GITHUB] %s had no pushes to %s in the interval", fullName, branch)
		return 0, nil
	}
	slices.Reverse(states)
	n, err := s.readPushes(ctx, opts, results, fullName, branch, seen, base, states, forced)
	var missing missingCommitError
	if errors.As(err, &missing) {
		output.Warnf("\nWarning: GitHub no longer has commit %s of %s, the head after a push in %s; no more commits of that window are loaded\n", missing.sha, fullName, windowText(start, end))
		return n, nil
	}
	return n, err
}

// readCommitsWithoutActivity lists a window by committer date when GitHub won't show the branch's pushes.
func (s *GithubSource) readCommitsWithoutActivity(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, start time.Time, end *time.Time, err error) (int, error) {
	var unavailable unavailableRepoError
	if !errors.As(err, &unavailable) {
		return 0, err
	}
	output.Warnf("\nWarning: GitHub answered %s to the push activity of %s, so commits of %s are filtered by commit date and can miss commits merged after their date\n", unavailable.answer, fullName, windowText(start, end))
	return s.readRepoCommitsByDate(ctx, opts, results, fullName, branch, seen, &start, end)
}

func windowText(start time.Time, end *time.Time) string {
	to := "now"
	if end != nil {
		to = end.UTC().Format(time.RFC3339)
	}
	return start.UTC().Format(time.RFC3339) + " to " + to
}

// missingCommitError is a branch head GitHub no longer serves, e.g. one a force push dropped that was later deleted.
type missingCommitError struct{ sha string }

func (e missingCommitError) Error() string { return "commit " + e.sha + " not found" }

func (s *GithubSource) readPushes(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, base string, states []string, forced bool) (int, error) {
	if !forced {
		return s.readCommitRange(ctx, opts, results, fullName, branch, seen, base, states)
	}
	// A force push can drop commits from the final head, so read each push from the previous head.
	sent := 0
	for _, head := range states {
		stepOpts := opts
		if opts.Limit > 0 {
			stepOpts.Limit = opts.Limit - sent
		}
		n, err := s.readCommitRange(ctx, stepOpts, results, fullName, branch, seen, base, []string{head})
		sent += n
		if err != nil || (opts.Limit > 0 && sent >= opts.Limit) {
			return sent, err
		}
		base = head
	}
	return sent, nil
}

// compareCommitCap is the most commits GitHub's compare API lists; it reports total_commits as the cap.
const compareCommitCap = 10000

var errCompareCapped = errors.New("comparison has more commits than GitHub lists")

func compareCapped(body []byte) bool {
	var cmp struct {
		TotalCommits int `json:"total_commits"`
	}
	return json.Unmarshal(body, &cmp) == nil && cmp.TotalCommits >= compareCommitCap
}

// readCommitRange lists the commits between base and the last of states, the branch heads after each push
// in order. Over the compare cap it splits at the middle push; histories compare can't relate are listed whole.
func (s *GithubSource) readCommitRange(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, base string, states []string) (int, error) {
	head := states[len(states)-1]
	perPage := "?per_page=" + strconv.Itoa(maxPageSize)
	listHead := func() (int, error) {
		n, err := s.paginateCommits(ctx, opts, results, fullName, branch, seen, repoPath(fullName)+"/commits"+perPage+"&sha="+url.QueryEscape(head), "")
		var unavailable unavailableRepoError
		if n == 0 && errors.As(err, &unavailable) && unavailable.answer == "404" {
			return 0, missingCommitError{head}
		}
		return n, err
	}
	if isZeroSHA(base) {
		return listHead()
	}

	comparePath := repoPath(fullName) + "/compare/" + url.PathEscape(base+"..."+head)
	n, err := s.paginateCommits(ctx, opts, results, fullName, branch, seen, comparePath+perPage, "commits")
	var unavailable unavailableRepoError
	if n == 0 && errors.As(err, &unavailable) && unavailable.answer == "404" {
		config.Debug("[GITHUB] %s can't compare %s...%s, listing the history of %s", fullName, base, head, head)
		return listHead()
	}
	if !errors.Is(err, errCompareCapped) {
		return n, err
	}
	if len(states) == 1 {
		output.Warnf("\nWarning: more than %d commits reached %s in one push, listing the whole history of %s\n", compareCommitCap, fullName, head)
		return listHead()
	}

	mid := len(states) / 2
	n, err = s.readCommitRange(ctx, opts, results, fullName, branch, seen, base, states[:mid])
	if err != nil || (opts.Limit > 0 && n >= opts.Limit) {
		return n, err
	}
	if opts.Limit > 0 {
		opts.Limit -= n
	}
	m, err := s.readCommitRange(ctx, opts, results, fullName, branch, seen, states[mid-1], states[mid:])
	return n + m, err
}

func (s *GithubSource) defaultBranch(ctx context.Context, fullName string) (string, error) {
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	_, err := s.getRepoJSON(ctx, repoPath(fullName), fullName, "repository", &repo)
	return repo.DefaultBranch, err
}

func (s *GithubSource) firstBranchActivity(ctx context.Context, fullName, branch string) (time.Time, error) {
	params := url.Values{"ref": {branch}, "direction": {"asc"}, "per_page": {"1"}}
	var first []branchActivity
	if _, err := s.getRepoJSON(ctx, repoPath(fullName)+"/activity?"+params.Encode(), fullName, "activity", &first); err != nil {
		return time.Time{}, err
	}
	if len(first) == 0 {
		return time.Time{}, nil
	}
	return first[0].Timestamp, nil
}

type branchActivity struct {
	Before       string    `json:"before"`
	After        string    `json:"after"`
	Timestamp    time.Time `json:"timestamp"`
	ActivityType string    `json:"activity_type"`
}

func isZeroSHA(sha string) bool {
	return strings.Trim(sha, "0") == ""
}

func repoPath(fullName string) string {
	owner, name, _ := strings.Cut(fullName, "/")
	return fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(name))
}

func (s *GithubSource) getRepoJSON(ctx context.Context, path, fullName, what string, out interface{}) (*ingestrhttp.Response, error) {
	resp, err := s.restClient.R(ctx).SetResult(out).Get(path)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch the %s of %s: %w", what, fullName, err)
	}
	if !resp.IsSuccess() {
		err := fmt.Errorf("failed to fetch the %s of %s with status %d: %s", what, fullName, resp.StatusCode(), resp.String())
		if repoUnavailable(resp) {
			return nil, unavailableRepoError{err, strconv.Itoa(resp.StatusCode())}
		}
		return nil, err
	}
	return resp, nil
}

// paginateCommits skips commits already in seen, when given, so a repeat doesn't count toward the limit.
func (s *GithubSource) paginateCommits(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName, branch string, seen map[string]bool, path, itemsKey string) (int, error) {
	return s.paginateREST(ctx, opts, results, path, itemsKey, "commits", commitFields, func(c map[string]interface{}) bool {
		if seen != nil {
			sha, _ := c["sha"].(string)
			if seen[sha] {
				return false
			}
			seen[sha] = true
		}
		c["committed_at"] = committerDate(c)
		c["repo"] = fullName
		c["branch"] = nullIfEmpty(branch)
		return true
	})
}

// commitRepo is a repository to read commits from. explicit is false when it was found through an
// owner's listing rather than named in the list or the URI.
type commitRepo struct {
	fullName string
	explicit bool
}

// resolveCommitRepos returns the repositories to read under GitHub's full names: the selected
// repositories in their order, then the repositories of each selected owner except forks and
// those already selected; or the URI repo; or every repository of the URI owner except forks.
func (s *GithubSource) resolveCommitRepos(ctx context.Context, sel *repoSelection, what string) ([]commitRepo, error) {
	switch {
	case sel != nil:
		named, err := s.lookupRepos(ctx, sel.repos)
		if err != nil {
			return nil, err
		}
		repos := make([]commitRepo, 0, len(named))
		seen := make(map[string]bool)
		for _, fullName := range named {
			seen[strings.ToLower(fullName)] = true
			repos = append(repos, commitRepo{fullName: fullName, explicit: true})
		}
		for _, owner := range sel.owners {
			listed, err := s.ownerCommitRepos(ctx, owner, what)
			if err != nil {
				return nil, err
			}
			for _, r := range listed {
				if !seen[strings.ToLower(r.fullName)] {
					seen[strings.ToLower(r.fullName)] = true
					repos = append(repos, r)
				}
			}
		}
		return repos, nil
	case s.repo != "":
		named, err := s.lookupRepos(ctx, []string{s.owner + "/" + s.repo})
		if err != nil {
			return nil, err
		}
		repos := make([]commitRepo, 0, len(named))
		for _, fullName := range named {
			repos = append(repos, commitRepo{fullName: fullName, explicit: true})
		}
		return repos, nil
	}
	return s.ownerCommitRepos(ctx, s.owner, what)
}

func (s *GithubSource) ownerCommitRepos(ctx context.Context, owner, what string) ([]commitRepo, error) {
	names, forks, err := s.listOwnerRepoNames(ctx, owner)
	if err != nil {
		return nil, err
	}
	output.Infof("[GITHUB] Reading the %s of %d repositories of %s (forks skipped: %d)\n", what, len(names), owner, forks)
	repos := make([]commitRepo, 0, len(names))
	for _, fullName := range names {
		repos = append(repos, commitRepo{fullName: fullName})
	}
	return repos, nil
}

// lookupRepos looks up each repository and returns GitHub's full names, following renames and
// dropping repositories named twice. Repositories that are missing or not readable with this
// token fail the run before anything is read from them, all named at once.
func (s *GithubSource) lookupRepos(ctx context.Context, fullNames []string) ([]string, error) {
	var resolved, missing []string
	seen := make(map[string]bool)
	for _, fullName := range fullNames {
		canonical, found, err := s.lookupRepo(ctx, fullName)
		if err != nil {
			return nil, err
		}
		if !found {
			missing = append(missing, fullName)
			continue
		}
		if seen[strings.ToLower(canonical)] {
			continue
		}
		seen[strings.ToLower(canonical)] = true
		resolved = append(resolved, canonical)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("github repositories not found or not accessible with this token: %s", strings.Join(missing, ", "))
	}
	return resolved, nil
}

func (s *GithubSource) lookupRepo(ctx context.Context, fullName string) (string, bool, error) {
	owner, name, _ := strings.Cut(fullName, "/")
	var repo struct {
		FullName string `json:"full_name"`
	}
	resp, err := s.restClient.R(ctx).SetResult(&repo).Get(fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(name)))
	if err != nil {
		return "", false, fmt.Errorf("failed to look up github repository %s: %w", fullName, err)
	}
	if repoUnavailable(resp) {
		return "", false, nil
	}
	if !resp.IsSuccess() || repo.FullName == "" {
		return "", false, fmt.Errorf("failed to look up github repository %s with status %d: %s", fullName, resp.StatusCode(), resp.String())
	}
	return repo.FullName, true, nil
}

// listOwnerRepoNames lists the repositories the repositories table would read, once each, and
// returns the full names of those that aren't forks with the number of forks left out.
func (s *GithubSource) listOwnerRepoNames(ctx context.Context, owner string) ([]string, int, error) {
	listings, err := s.repositoryListings(ctx, owner)
	if err != nil {
		return nil, 0, err
	}

	seen := make(map[interface{}]bool)
	var names []string
	forks := 0
	for _, l := range listings {
		for nextURL := l.path; nextURL != ""; {
			resp, err := s.restClient.R(ctx).Get(nextURL)
			if err != nil {
				return nil, 0, fmt.Errorf("failed to list github repositories of %s: %w", owner, err)
			}
			if !resp.IsSuccess() {
				return nil, 0, fmt.Errorf("failed to list github repositories of %s with status %d: %s", owner, resp.StatusCode(), resp.String())
			}
			items, err := decodeRESTItems(resp.Body(), l.itemsKey)
			if err != nil {
				return nil, 0, fmt.Errorf("failed to decode github repositories of %s: %w", owner, err)
			}
			for _, item := range items {
				if (l.keep != nil && !l.keep(item)) || seen[item["id"]] {
					continue
				}
				seen[item["id"]] = true
				if fork, _ := item["fork"].(bool); fork {
					forks++
					continue
				}
				names = append(names, repoFullName(owner, item))
			}
			nextURL = extractNextPageURL(resp.Header().Get("Link"))
		}
	}
	return names, forks, nil
}

func repoFullName(owner string, repo map[string]interface{}) string {
	if fullName, _ := repo["full_name"].(string); fullName != "" {
		return fullName
	}
	name, _ := repo["name"].(string)
	return owner + "/" + name
}

type restListing struct {
	path     string
	itemsKey string
	keep     func(map[string]interface{}) bool
}

// readRepositories lists the repositories owned by the URI owner. A repository reachable through
// more than one listing is emitted once.
func (s *GithubSource) readRepositories(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[GITHUB] Reading repositories for %s", s.owner)

	listings, err := s.repositoryListings(ctx, s.owner)
	if err != nil {
		return err
	}

	seen := make(map[interface{}]bool)
	sent := 0
	for _, l := range listings {
		filter := l.keep
		keep := func(item map[string]interface{}) bool {
			if filter != nil && !filter(item) {
				return false
			}
			id := item["id"]
			if seen[id] {
				return false
			}
			seen[id] = true
			return true
		}
		listingOpts := opts
		if opts.Limit > 0 {
			listingOpts.Limit = opts.Limit - sent
			if listingOpts.Limit <= 0 {
				break
			}
		}
		n, err := s.paginateREST(ctx, listingOpts, results, l.path, l.itemsKey, "repositories", repositoryFields, keep)
		if err != nil {
			return err
		}
		sent += n
	}
	return nil
}

// repositoryListings picks the endpoints that cover ownerName's repositories for this token:
// org repos via /orgs, the token user's own via /user/repos, otherwise the public list, plus the
// installation's repositories when the token is a GitHub App installation token.
func (s *GithubSource) repositoryListings(ctx context.Context, ownerName string) ([]restListing, error) {
	params := url.Values{}
	params.Set("per_page", strconv.Itoa(maxPageSize))

	var owner struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	}
	resp, err := s.restClient.R(ctx).SetResult(&owner).Get("/users/" + url.PathEscape(ownerName))
	if err != nil {
		return nil, fmt.Errorf("failed to look up github owner %s: %w", ownerName, err)
	}
	if !resp.IsSuccess() {
		return nil, fmt.Errorf("failed to look up github owner %s with status %d: %s", ownerName, resp.StatusCode(), resp.String())
	}

	if owner.Type == "Organization" {
		params.Set("type", "all")
		return []restListing{{path: fmt.Sprintf("/orgs/%s/repos?%s", url.PathEscape(ownerName), params.Encode())}}, nil
	}

	login := ""
	if s.apiKey != "" {
		login, err = s.authenticatedLogin(ctx)
		if err != nil {
			return nil, err
		}
		if login != "" && strings.EqualFold(login, owner.Login) {
			params.Set("affiliation", "owner")
			params.Set("visibility", "all")
			return []restListing{{path: "/user/repos?" + params.Encode()}}, nil
		}
	}

	params.Set("type", "owner")
	listings := []restListing{{path: fmt.Sprintf("/users/%s/repos?%s", url.PathEscape(ownerName), params.Encode())}}

	if s.apiKey != "" && login == "" {
		installation, err := s.installationListing(ctx, owner.Login)
		if err != nil {
			return nil, err
		}
		if installation != nil {
			listings = append(listings, *installation)
		} else {
			output.Warnf("\nWarning: the GitHub token has no user and no app installation, listing only the public repositories of %s\n", owner.Login)
		}
	}
	return listings, nil
}

// installationListing returns the installation's repositories owned by owner when the token is a
// GitHub App installation token (only those can read /installation/repositories), else nil.
func (s *GithubSource) installationListing(ctx context.Context, owner string) (*restListing, error) {
	resp, err := s.restClient.R(ctx).Get("/installation/repositories?per_page=1")
	if err != nil {
		return nil, fmt.Errorf("failed to probe github installation repositories: %w", err)
	}
	if !resp.IsSuccess() {
		if tokenLacksAccess(resp) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to probe github installation repositories with status %d: %s", resp.StatusCode(), resp.String())
	}
	config.Debug("[GITHUB] Installation token detected, adding the installation's repositories owned by %s", owner)
	return &restListing{
		path:     "/installation/repositories?per_page=" + strconv.Itoa(maxPageSize),
		itemsKey: "repositories",
		keep: func(item map[string]interface{}) bool {
			o, _ := item["owner"].(map[string]interface{})
			login, _ := o["login"].(string)
			return strings.EqualFold(login, owner)
		},
	}, nil
}

// authenticatedLogin returns the token's user login, or "" when the token has no user
// (e.g. a GitHub App installation token). Any other failure is an error, so an outage can't
// shrink the table to public repositories.
func (s *GithubSource) authenticatedLogin(ctx context.Context) (string, error) {
	var user struct {
		Login string `json:"login"`
	}
	resp, err := s.restClient.R(ctx).SetResult(&user).Get("/user")
	if err != nil {
		return "", fmt.Errorf("failed to resolve the authenticated github user: %w", err)
	}
	if resp.IsSuccess() {
		return user.Login, nil
	}
	if tokenLacksAccess(resp) {
		return "", nil
	}
	return "", fmt.Errorf("failed to resolve the authenticated github user with status %d: %s", resp.StatusCode(), resp.String())
}

// tokenLacksAccess reports a 401, or a 403 that is not a rate limit: the token can't use the
// endpoint at all, as opposed to GitHub failing or throttling.
func tokenLacksAccess(resp *ingestrhttp.Response) bool {
	switch resp.StatusCode() {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		return githubRateLimitKind(resp) == notRateLimited
	}
	return false
}

func (s *GithubSource) paginateREST(
	ctx context.Context,
	opts source.ReadOptions,
	results chan<- source.RecordBatchResult,
	path, itemsKey, table string,
	fields []schema.Column,
	keep func(map[string]interface{}) bool,
) (int, error) {
	nextURL := path
	totalSent := 0

	for nextURL != "" {
		select {
		case <-ctx.Done():
			return totalSent, ctx.Err()
		default:
		}

		httpResp, err := s.restClient.R(ctx).Get(nextURL)
		if err != nil {
			return totalSent, fmt.Errorf("failed to fetch %s: %w", table, err)
		}

		if table == "commits" && isEmptyRepository(httpResp) {
			return totalSent, errEmptyRepository
		}

		if !httpResp.IsSuccess() {
			err := fmt.Errorf("failed to fetch %s with status %d: %s", table, httpResp.StatusCode(), httpResp.String())
			if repoUnavailable(httpResp) {
				return totalSent, unavailableRepoError{err, strconv.Itoa(httpResp.StatusCode())}
			}
			return totalSent, err
		}
		if table == "commits" && itemsKey == "commits" && compareCapped(httpResp.Body()) {
			return totalSent, errCompareCapped
		}

		items, err := decodeRESTItems(httpResp.Body(), itemsKey)
		if err != nil {
			return totalSent, fmt.Errorf("failed to decode %s: %w", table, err)
		}
		config.Debug("[GITHUB] Got %d %s, requests remaining: %s", len(items), table, httpResp.Header().Get("x-ratelimit-remaining"))

		if keep != nil {
			kept := items[:0]
			for _, item := range items {
				if keep(item) {
					kept = append(kept, item)
				}
			}
			items = kept
		}

		if opts.Limit > 0 && totalSent+len(items) > opts.Limit {
			items = items[:opts.Limit-totalSent]
		}

		var batch []map[string]interface{}
		var batchBytes int64
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, fields, opts.ExcludeColumns)
			if err != nil {
				return fmt.Errorf("failed to convert %s to Arrow: %w", table, err)
			}
			results <- source.RecordBatchResult{Batch: record}
			totalSent += len(batch)
			batch = nil
			batchBytes = 0
			return nil
		}

		for _, item := range items {
			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(item)
				if len(batch) > 0 && batchBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						return totalSent, err
					}
				}
				batchBytes += rowBytes
			}
			batch = append(batch, item)
		}
		if err := flush(); err != nil {
			return totalSent, err
		}

		if opts.Limit > 0 && totalSent >= opts.Limit {
			break
		}
		nextURL = extractNextPageURL(httpResp.Header().Get("Link"))
	}

	config.Debug("[GITHUB] Finished reading %s, total records: %d", table, totalSent)
	return totalSent, nil
}

// decodeRESTItems reads a REST list page: a JSON array, or the array under itemsKey for
// endpoints that wrap it (e.g. /installation/repositories).
func decodeRESTItems(body []byte, itemsKey string) ([]map[string]interface{}, error) {
	var items []map[string]interface{}
	if itemsKey == "" {
		err := json.Unmarshal(body, &items)
		return items, err
	}
	var wrapper map[string]json.RawMessage
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, err
	}
	raw, ok := wrapper[itemsKey]
	if !ok {
		return nil, fmt.Errorf("response has no %q field", itemsKey)
	}
	err := json.Unmarshal(raw, &items)
	return items, err
}

func committerDate(c map[string]interface{}) interface{} {
	commit, _ := c["commit"].(map[string]interface{})
	committer, _ := commit["committer"].(map[string]interface{})
	return committer["date"]
}

// isEmptyRepository reports GitHub's answer for a repository with no commits yet:
// 409 "Git Repository is empty.". The other tables read such a repo as zero rows.
func isEmptyRepository(resp *ingestrhttp.Response) bool {
	return resp.StatusCode() == http.StatusConflict && strings.Contains(resp.String(), "Git Repository is empty")
}

// extractNextPageURL extracts the next page URL from GitHub's Link header
func extractNextPageURL(linkHeader string) string {
	if linkHeader == "" {
		return ""
	}

	links := strings.Split(linkHeader, ",")
	for _, link := range links {
		parts := strings.Split(strings.TrimSpace(link), ";")
		if len(parts) < 2 {
			continue
		}

		urlPart := strings.TrimSpace(parts[0])
		relPart := strings.TrimSpace(parts[1])

		if strings.Contains(relPart, `rel="next"`) {
			// Extract URL from <url>
			urlPart = strings.TrimPrefix(urlPart, "<")
			urlPart = strings.TrimSuffix(urlPart, ">")
			// Return relative path
			if strings.HasPrefix(urlPart, restApiBaseUrl) {
				return strings.TrimPrefix(urlPart, restApiBaseUrl)
			}
			return urlPart
		}
	}

	return ""
}

func (s *GithubSource) transformRepoEvent(event map[string]interface{}) map[string]interface{} {
	return event
}

// fetchCommentReactions fetches reactions for comments that have any reactions (using reactionGroups)
func (s *GithubSource) fetchCommentReactions(ctx context.Context, rawItems []interface{}) error {
	// Extract comment IDs that have reactions
	var commentIDsWithReactions []string
	commentNodeMap := make(map[string]map[string]interface{}) // commentID -> comment node

	for _, item := range rawItems {
		itemMap, ok := item.(map[string]interface{})
		if !ok {
			continue
		}

		// Get comments from the item
		commentsData, ok := itemMap["comments"].(map[string]interface{})
		if !ok {
			continue
		}

		commentsNodes, ok := commentsData["nodes"].([]interface{})
		if !ok {
			continue
		}

		for _, comment := range commentsNodes {
			commentNode, ok := comment.(map[string]interface{})
			if !ok {
				continue
			}

			commentID, ok := commentNode["id"].(string)
			if !ok || commentID == "" {
				continue
			}

			// Check reactionGroups to see if this comment has any reactions
			reactionGroups, ok := commentNode["reactionGroups"].([]interface{})
			if !ok {
				continue
			}

			hasReactions := false
			for _, rg := range reactionGroups {
				rgMap, ok := rg.(map[string]interface{})
				if !ok {
					continue
				}
				users, ok := rgMap["users"].(map[string]interface{})
				if !ok {
					continue
				}
				totalCount, ok := users["totalCount"].(float64)
				if ok && totalCount > 0 {
					hasReactions = true
					break
				}
			}

			if hasReactions {
				commentIDsWithReactions = append(commentIDsWithReactions, commentID)
				commentNodeMap[commentID] = commentNode
			}
		}
	}

	if len(commentIDsWithReactions) == 0 {
		return nil // No comments with reactions
	}

	config.Debug("[GITHUB] Fetching reactions for %d comments with reactions", len(commentIDsWithReactions))

	batchSize := 50
	numBatches := (len(commentIDsWithReactions) + batchSize - 1) / batchSize

	sem := make(chan struct{}, 3)
	errChan := make(chan error, numBatches)
	var wg sync.WaitGroup

	for i := 0; i < len(commentIDsWithReactions); i += batchSize {
		end := i + batchSize
		if end > len(commentIDsWithReactions) {
			end = len(commentIDsWithReactions)
		}
		batch := commentIDsWithReactions[i:end]

		wg.Add(1)
		go func(b []string) {
			defer wg.Done()
			sem <- struct{}{}        // Acquire semaphore
			defer func() { <-sem }() // Release semaphore

			if err := s.fetchReactionsForComments(ctx, b, commentNodeMap); err != nil {
				errChan <- fmt.Errorf("failed to fetch reactions for comment batch: %w", err)
			}
		}(batch)
	}

	// Wait for all goroutines to complete
	wg.Wait()
	close(errChan)

	// Check for errors
	if len(errChan) > 0 {
		var errs []string
		for err := range errChan {
			errs = append(errs, err.Error())
		}
		return fmt.Errorf("errors fetching comment reactions: %s", strings.Join(errs, "; "))
	}

	return nil
}

// fetchReactionsForComments fetches reactions for a batch of comments
func (s *GithubSource) fetchReactionsForComments(ctx context.Context, commentIDs []string, commentNodeMap map[string]map[string]interface{}) error {
	// Build a batch query for multiple comments
	var queryParts []string
	for i, commentID := range commentIDs {
		alias := fmt.Sprintf("node_%d", i)
		queryPart := fmt.Sprintf(commentReactionsQuery, alias, commentID)
		queryParts = append(queryParts, queryPart)
	}

	query := "query {\n" + strings.Join(queryParts, "\n") + "\n  rateLimit { limit cost remaining resetAt }\n}"

	data, rateLimit, err := s.executeGraphQL(ctx, query, nil)
	if err != nil {
		return err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("failed to parse reactions response: %w", err)
	}

	// Log query cost and remaining credits for comment reactions fetch
	if rateLimit != nil {
		config.Debug("[GITHUB] Fetched reactions for %d comments, query cost %d, remaining credits: %d",
			len(commentIDs), rateLimit.Cost, rateLimit.Remaining)
	}

	// Merge reactions back into comments
	for i, commentID := range commentIDs {
		alias := fmt.Sprintf("node_%d", i)
		nodeData, ok := result[alias].(map[string]interface{})
		if !ok {
			continue
		}

		commentNode, ok := commentNodeMap[commentID]
		if !ok {
			continue
		}

		// Extract reactions from the response
		reactionsData, ok := nodeData["reactions"].(map[string]interface{})
		if ok {
			commentNode["reactions"] = reactionsData
		}
	}

	return nil
}

// paginateGraphQL handles cursor-based pagination for GraphQL queries
func (s *GithubSource) paginateGraphQL(
	ctx context.Context,
	opts source.ReadOptions,
	results chan<- source.RecordBatchResult,
	owner, name string,
	query, rootField, extractKey string,
	fields []schema.Column,
	variables map[string]interface{},
	transform func(map[string]interface{}) map[string]interface{},
	inInterval func(map[string]interface{}) (read, stop bool, err error),
) (int, error) {
	var cursor *string
	totalSent := 0
	batchNum := 0
	totalCost := 0

	for {
		select {
		case <-ctx.Done():
			return totalSent, ctx.Err()
		default:
		}

		// Copy base variables and add pagination
		vars := map[string]interface{}{
			"owner": owner,
			"name":  name,
		}
		for k, v := range variables {
			vars[k] = v
		}
		if cursor != nil {
			vars["page_after"] = *cursor
		}

		data, rateLimit, err := s.executeGraphQL(ctx, query, vars)
		if err != nil {
			return totalSent, fmt.Errorf("failed to fetch %s: %w", rootField, err)
		}

		var result map[string]interface{}
		if err := json.Unmarshal(data, &result); err != nil {
			return totalSent, fmt.Errorf("failed to parse %s response: %w", rootField, err)
		}

		repoData, ok := result["repository"].(map[string]interface{})
		if !ok {
			return totalSent, fmt.Errorf("unexpected response format: missing repository")
		}

		connectionData, ok := repoData[rootField].(map[string]interface{})
		if !ok {
			return totalSent, fmt.Errorf("unexpected response format for %s", rootField)
		}

		// Extract items from either "nodes" or "edges"
		rawItems, ok := connectionData[extractKey].([]interface{})
		if !ok || len(rawItems) == 0 {
			config.Debug("[GITHUB] No more %s to fetch", rootField)
			break
		}

		pastInterval := false
		if inInterval != nil {
			var kept []interface{}
			for _, item := range rawItems {
				itemMap, _ := item.(map[string]interface{})
				read, stop, err := inInterval(itemMap)
				if err != nil {
					return totalSent, fmt.Errorf("failed to read %s: %w", rootField, err)
				}
				if stop {
					pastInterval = true
					break
				}
				if read {
					kept = append(kept, item)
				}
			}
			rawItems = kept
		}

		// For issues and pull_requests, fetch reactions for comments that have them
		if rootField == "issues" || rootField == "pullRequests" {
			if err := s.fetchCommentReactions(ctx, rawItems); err != nil {
				output.Warnf("\nWarning: could not fetch comment reactions for %s/%s, writing these %s without them: %v\n", owner, name, rootField, err)
			}
		}

		var items []map[string]interface{}
		var accBytes int64

		flush := func() error {
			if len(items) == 0 {
				return nil
			}
			record, err := arrowconv.ItemsToArrowRecordWithSchema(items, fields, opts.ExcludeColumns)
			if err != nil {
				return fmt.Errorf("failed to convert %s to Arrow: %w", rootField, err)
			}

			batchNum++
			config.Debug("[GITHUB] Sending batch %d with %d %s", batchNum, len(items), rootField)
			results <- source.RecordBatchResult{Batch: record}
			totalSent += len(items)

			// Update rate limit info below the spinner (on a separate line)
			if rateLimit != nil {
				totalCost += rateLimit.Cost
				config.Debug("[GITHUB] %s: %d rows | total cost: %d | remaining: %d",
					rootField, totalSent, totalCost, rateLimit.Remaining)
			}

			items = nil
			accBytes = 0
			return nil
		}

		for _, item := range rawItems {
			itemMap, ok := item.(map[string]interface{})
			if !ok {
				continue
			}

			transformed := transform(itemMap)

			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(transformed)
				if len(items) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						return totalSent, err
					}
				}
				accBytes += rowBytes
			}
			items = append(items, transformed)

			if opts.Limit > 0 && totalSent+len(items) >= opts.Limit {
				break
			}
		}

		if err := flush(); err != nil {
			return totalSent, err
		}

		if opts.Limit > 0 && totalSent >= opts.Limit {
			config.Debug("[GITHUB] Reached limit of %d records", opts.Limit)
			break
		}
		if pastInterval {
			break
		}

		pageInfoData, ok := connectionData["pageInfo"].(map[string]interface{})
		if !ok {
			break
		}

		endCursor, ok := pageInfoData["endCursor"].(string)
		if !ok || endCursor == "" {
			break
		}
		cursor = &endCursor
	}

	config.Debug("[GITHUB] Finished reading %s, total records: %d", rootField, totalSent)
	// No need to print at the end - last iteration already printed the final state
	return totalSent, nil
}

// GitHub lists at most the newest 250 commits of a pull request, in GraphQL as in REST.
const prCommitListCap = 250

// When a pull request changes while it is read, it is read again: at most prCommitPageRetries
// times while its commit pages are read, and at most prForcePushPageRetries times while its force
// pushes are read, which reads its commit pages again too. With 1 and 1, a pull request is read at
// most 4 times.
const (
	prCommitPageRetries    = 1
	prForcePushPageRetries = 1
)

const (
	gitHubCommitterEmail = "noreply@github.com"
	webFlowLogin         = "web-flow"
)

const prCommitFragment = `
fragment prCommit on Commit {
  oid
  url
  message
  author { name email date user { login } }
  committer { name email date user { login } }
  parents { totalCount }
  signature { isValid state wasSignedByGitHub }
}`

const prForcePushNodes = `nodes { ... on HeadRefForcePushedEvent { createdAt beforeCommit { oid } } }`

// prNodeFragment is everything read about a pull request, by the listing and when a pull request is
// read again.
const prNodeFragment = `
fragment prNode on PullRequest {
  number
  url
  title
  state
  author { login }
  createdAt
  updatedAt
  closedAt
  mergedAt
  baseRefName
  baseRefOid
  headRefName
  headRefOid
  headRepository { nameWithOwner }
  mergeCommit { oid }
  commits(first: 100) {
    totalCount
    pageInfo { hasNextPage endCursor }
    nodes { commit { ...prCommit } }
  }
  forcePushes: timelineItems(itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT], first: 100) {
    pageInfo { hasNextPage endCursor }
    ` + prForcePushNodes + `
  }
}`

const pullRequestCommitsQuery = `
query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: 50, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes { ...prNode }
    }
  }
  rateLimit { limit cost remaining resetAt }
}` + prNodeFragment + prCommitFragment

const pullRequestQuery = `
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) { ...prNode }
  }
  rateLimit { limit cost remaining resetAt }
}` + prNodeFragment + prCommitFragment

const prCommitsPageQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      headRefOid
      commits(first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        nodes { commit { ...prCommit } }
      }
    }
  }
  rateLimit { limit cost remaining resetAt }
}` + prCommitFragment

const prForcePushesPageQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      headRefOid
      forcePushes: timelineItems(itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT], first: 100, after: $after) {
        pageInfo { hasNextPage endCursor }
        ` + prForcePushNodes + `
      }
    }
  }
  rateLimit { limit cost remaining resetAt }
}`

type gqlPageInfo struct {
	HasNextPage bool   `json:"hasNextPage"`
	EndCursor   string `json:"endCursor"`
}

type gqlLogin struct {
	Login string `json:"login"`
}

type gqlGitActor struct {
	Name  string    `json:"name"`
	Email string    `json:"email"`
	Date  string    `json:"date"`
	User  *gqlLogin `json:"user"`
}

type gqlCommit struct {
	Oid       string      `json:"oid"`
	URL       string      `json:"url"`
	Message   string      `json:"message"`
	Author    gqlGitActor `json:"author"`
	Committer gqlGitActor `json:"committer"`
	Parents   struct {
		TotalCount int `json:"totalCount"`
	} `json:"parents"`
	Signature *struct {
		IsValid           bool   `json:"isValid"`
		State             string `json:"state"`
		WasSignedByGitHub bool   `json:"wasSignedByGitHub"`
	} `json:"signature"`
}

type prCommitConnection struct {
	TotalCount int         `json:"totalCount"`
	PageInfo   gqlPageInfo `json:"pageInfo"`
	Nodes      []struct {
		Commit gqlCommit `json:"commit"`
	} `json:"nodes"`
}

type forcePushEvent struct {
	CreatedAt    string `json:"createdAt"`
	BeforeCommit *struct {
		Oid string `json:"oid"`
	} `json:"beforeCommit"`
}

type forcePushConnection struct {
	PageInfo gqlPageInfo       `json:"pageInfo"`
	Nodes    []*forcePushEvent `json:"nodes"`
}

type pullRequestNode struct {
	Number         int       `json:"number"`
	URL            string    `json:"url"`
	Title          string    `json:"title"`
	State          string    `json:"state"`
	Author         *gqlLogin `json:"author"`
	CreatedAt      string    `json:"createdAt"`
	UpdatedAt      string    `json:"updatedAt"`
	ClosedAt       *string   `json:"closedAt"`
	MergedAt       *string   `json:"mergedAt"`
	BaseRefName    string    `json:"baseRefName"`
	BaseRefOid     string    `json:"baseRefOid"`
	HeadRefName    string    `json:"headRefName"`
	HeadRefOid     string    `json:"headRefOid"`
	HeadRepository *struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"headRepository"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
	Commits     prCommitConnection  `json:"commits"`
	ForcePushes forcePushConnection `json:"forcePushes"`
}

type restGitActor struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Date  string `json:"date"`
}

type restCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message      string        `json:"message"`
		Author       *restGitActor `json:"author"`
		Committer    *restGitActor `json:"committer"`
		Verification *struct {
			Verified bool   `json:"verified"`
			Reason   string `json:"reason"`
		} `json:"verification"`
	} `json:"commit"`
	Author    *gqlLogin `json:"author"`
	Committer *gqlLogin `json:"committer"`
	Parents   []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
}

type compareResponse struct {
	Status   string       `json:"status"`
	AheadBy  int          `json:"ahead_by"`
	BehindBy int          `json:"behind_by"`
	Commits  []restCommit `json:"commits"`
}

var errNoCommonAncestor = errors.New("no common ancestor")

// compareFailedError is a compare GitHub refused, with its status.
type compareFailedError struct {
	error
	status int
}

// commitSet keeps rows by SHA in the order they were first added.
type commitSet struct {
	order []string
	rows  map[string]map[string]interface{}
}

func newCommitSet() *commitSet {
	return &commitSet{rows: make(map[string]map[string]interface{})}
}

func (c *commitSet) add(sha string, row map[string]interface{}) {
	if _, ok := c.rows[sha]; ok {
		return
	}
	c.order = append(c.order, sha)
	c.rows[sha] = row
}

func (c *commitSet) has(sha string) bool {
	_, ok := c.rows[sha]
	return ok
}

func (s *GithubSource) readPRCommits(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, sel *repoSelection) error {
	return s.readSelectedRepos(ctx, opts, sel, "pull request commits", func(ctx context.Context, opts source.ReadOptions, fullName string) (int, error) {
		return s.readRepoPRCommits(ctx, opts, results, fullName)
	})
}

// readRepoPRCommits lists one repository's pull requests by last update, newest first, and emits
// the commits of each pull request in the interval: its final version and the commits only found
// in versions replaced by force pushes. Each pull request is emitted once per run.
func (s *GithubSource) readRepoPRCommits(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult, fullName string) (int, error) {
	config.Debug("[GITHUB] Reading pull request commits for %s", fullName)
	owner, name, _ := strings.Cut(fullName, "/")
	out := &rowBatcher{results: results, fields: prCommitFields, opts: opts, table: "pull_request_commits"}
	seen := make(map[int]bool)
	after := ""

	for {
		if err := ctx.Err(); err != nil {
			return out.sent, err
		}
		vars := map[string]interface{}{"owner": owner, "name": name}
		if after != "" {
			vars["after"] = after
		}
		data, _, err := s.executeGraphQL(ctx, pullRequestCommitsQuery, vars)
		if err != nil {
			err = fmt.Errorf("failed to list the pull requests of %s: %w", fullName, err)
			var gqlErr graphQLErrors
			if errors.As(err, &gqlErr) && prRepoUnavailable(gqlErr) {
				return out.sent, unavailableRepoError{err, "NOT_FOUND"}
			}
			return out.sent, err
		}
		var page struct {
			Repository *struct {
				PullRequests struct {
					PageInfo gqlPageInfo       `json:"pageInfo"`
					Nodes    []pullRequestNode `json:"nodes"`
				} `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &page); err != nil {
			return out.sent, fmt.Errorf("failed to decode the pull requests of %s: %w", fullName, err)
		}
		if page.Repository == nil {
			return out.sent, fmt.Errorf("unexpected response format: missing repository %s", fullName)
		}

		for _, pr := range page.Repository.PullRequests.Nodes {
			read, stop, err := prInInterval(pr.UpdatedAt, opts)
			if err != nil {
				return out.sent, fmt.Errorf("pull request %s#%d: %w", fullName, pr.Number, err)
			}
			if stop {
				return out.sent, out.flush()
			}
			if !read || seen[pr.Number] {
				continue
			}
			seen[pr.Number] = true
			rows, err := s.pullRequestCommitRows(ctx, fullName, pr, opts)
			if err != nil {
				return out.sent, err
			}
			for _, row := range rows {
				full, err := out.add(row)
				if err != nil || full {
					if err == nil {
						err = out.flush()
					}
					return out.sent, err
				}
			}
		}
		if err := out.flush(); err != nil {
			return out.sent, err
		}
		if !page.Repository.PullRequests.PageInfo.HasNextPage || page.Repository.PullRequests.PageInfo.EndCursor == "" {
			return out.sent, nil
		}
		after = page.Repository.PullRequests.PageInfo.EndCursor
	}
}

// prRepoUnavailable reports a repository GraphQL can't resolve. Other errors, such as a token
// without access to pull requests, fail the run: they would hit every repository alike.
func prRepoUnavailable(err graphQLErrors) bool {
	return err.allOfType("NOT_FOUND")
}

// prInInterval reads a pull request last updated in the interval, like the incremental keys
// pr_updated_at and updatedAt. Pull requests come newest update first: those updated at or after the
// end are skipped, and the first one updated before the start stops the listing.
func prInInterval(updatedAt string, opts source.ReadOptions) (read, stop bool, err error) {
	if opts.IntervalStart == nil && opts.IntervalEnd == nil {
		return true, false, nil
	}
	updated, err := time.Parse(time.RFC3339, updatedAt)
	if err != nil {
		return false, false, fmt.Errorf("invalid updatedAt %q: %w", updatedAt, err)
	}
	if opts.IntervalStart != nil && updated.Before(*opts.IntervalStart) {
		return false, true, nil
	}
	if opts.IntervalEnd != nil && !updated.Before(*opts.IntervalEnd) {
		return false, false, nil
	}
	return true, false, nil
}

// pullRequestCommitRows reads the pull request's final version and its force pushes. When its head
// changes while more than one page of force pushes is read, the whole pull request is read again,
// with a warning, up to prForcePushPageRetries times, so the force pushes belong to the version read.
func (s *GithubSource) pullRequestCommitRows(ctx context.Context, fullName string, pr pullRequestNode, opts source.ReadOptions) ([]map[string]interface{}, error) {
	var final *commitSet
	var baseInFinal *bool
	var events []*forcePushEvent
	for retry := 0; ; retry++ {
		var read, headMoved bool
		var err error
		pr, final, baseInFinal, read, err = s.finalPRVersion(ctx, fullName, pr, opts)
		if err != nil || !read {
			return nil, err
		}
		if events, headMoved, err = s.forcePushEvents(ctx, fullName, pr); err != nil {
			return nil, err
		}
		if !headMoved {
			break
		}
		if retry == prForcePushPageRetries {
			return nil, fmt.Errorf("pull request %s#%d: its head changed while its force pushes were read, also when read again", fullName, pr.Number)
		}
		output.Warnf("\nWarning: pull request %s#%d: its head changed while its force pushes were read, reading it again (retry %d of %d)\n", fullName, pr.Number, retry+1, prForcePushPageRetries)
		if pr, read, err = s.rereadPullRequest(ctx, fullName, pr.Number, opts); err != nil || !read {
			return nil, err
		}
	}
	replaced, replacedAt, err := s.replacedPRCommits(ctx, fullName, pr, final, baseInFinal, events)
	if err != nil {
		return nil, err
	}
	fromCompare := []*commitSet{replaced}
	if baseInFinal != nil {
		fromCompare = append(fromCompare, final)
	}
	if err := s.applyGitHubSignatures(ctx, fullName, pr.Number, fromCompare...); err != nil {
		return nil, err
	}

	prColumns := pullRequestColumns(fullName, pr)
	rows := make([]map[string]interface{}, 0, len(final.order)+len(replaced.order))
	for _, sha := range final.order {
		rows = append(rows, prCommitRow(prColumns, final.rows[sha], false, nil))
	}
	for _, sha := range replaced.order {
		rows = append(rows, prCommitRow(prColumns, replaced.rows[sha], true, replacedAt[sha].UTC()))
	}
	return rows, nil
}

// applyGitHubSignatures sets signed_by_github on the rows of sets, all read through compare, from
// GraphQL's wasSignedByGitHub, which REST doesn't return. A commit GitHub can't find keeps the value
// restCommitRow infers, with a warning.
func (s *GithubSource) applyGitHubSignatures(ctx context.Context, fullName string, number int, sets ...*commitSet) error {
	var shas []string
	for _, set := range sets {
		shas = append(shas, set.order...)
	}
	if len(shas) == 0 {
		return nil
	}
	signed, err := s.githubSignatures(ctx, fullName, shas)
	if err != nil {
		return fmt.Errorf("failed to read the signatures of pull request %s#%d: %w", fullName, number, err)
	}
	missing := 0
	for _, set := range sets {
		for _, sha := range set.order {
			if v, ok := signed[sha]; ok {
				set.rows[sha]["signed_by_github"] = v
			} else {
				missing++
			}
		}
	}
	if missing > 0 {
		output.Warnf("\nWarning: GitHub did not find %d commits of pull request %s#%d when reading their signatures, their signed_by_github is inferred from the committer\n", missing, fullName, number)
	}
	return nil
}

// githubSignatures reads wasSignedByGitHub for the given commits, maxPageSize per GraphQL query.
// Commits GitHub can't find are left out.
func (s *GithubSource) githubSignatures(ctx context.Context, fullName string, shas []string) (map[string]bool, error) {
	owner, name, _ := strings.Cut(fullName, "/")
	signed := make(map[string]bool, len(shas))
	for start := 0; start < len(shas); start += maxPageSize {
		batch := shas[start:min(start+maxPageSize, len(shas))]
		parts := make([]string, len(batch))
		for i, sha := range batch {
			parts[i] = fmt.Sprintf("c%d: object(oid: %q) { ... on Commit { signature { wasSignedByGitHub } } }", i, sha)
		}
		query := "query($owner: String!, $name: String!) { repository(owner: $owner, name: $name) { " + strings.Join(parts, " ") + " } rateLimit { limit cost remaining resetAt } }"
		data, _, err := s.executeGraphQL(ctx, query, map[string]interface{}{"owner": owner, "name": name})
		if err != nil {
			return nil, err
		}
		var res struct {
			Repository map[string]*struct {
				Signature *struct {
					WasSignedByGitHub bool `json:"wasSignedByGitHub"`
				} `json:"signature"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(data, &res); err != nil {
			return nil, fmt.Errorf("failed to decode commit signatures: %w", err)
		}
		for i, sha := range batch {
			if c := res.Repository[fmt.Sprintf("c%d", i)]; c != nil {
				signed[sha] = c.Signature != nil && c.Signature.WasSignedByGitHub
			}
		}
	}
	return signed, nil
}

func prCommitRow(prColumns, commit map[string]interface{}, replaced bool, replacedAt interface{}) map[string]interface{} {
	row := make(map[string]interface{}, len(prColumns)+len(commit)+2)
	for k, v := range prColumns {
		row[k] = v
	}
	for k, v := range commit {
		row[k] = v
	}
	row["replaced_by_force_push"] = replaced
	row["replaced_at"] = replacedAt
	return row
}

// prCompareBase is the base every compare of a pull request starts from. GitHub freezes baseRefOid
// at the merge, so it also holds for merged pull requests, fast-forward merges included.
func prCompareBase(pr pullRequestNode) string {
	return pr.BaseRefOid
}

// finalPRVersion returns the commits of the pull request's head: GraphQL's list up to
// prCommitListCap commits, else every commit compare finds between the base and the head. It returns
// the pull request as last read (listedPRCommits may read it again) and read = false when it is to be
// skipped. baseInFinal is set when the compare shows the base inside the head, nil when no compare
// was needed.
func (s *GithubSource) finalPRVersion(ctx context.Context, fullName string, pr pullRequestNode, opts source.ReadOptions) (pullRequestNode, *commitSet, *bool, bool, error) {
	final := newCommitSet()
	if pr.Commits.TotalCount <= prCommitListCap {
		listed, commits, read, err := s.listedPRCommits(ctx, fullName, pr, opts)
		if err != nil || !read {
			return listed, nil, nil, false, err
		}
		pr = listed
		if pr.Commits.TotalCount <= prCommitListCap {
			for _, c := range commits {
				final.add(c.Oid, graphQLCommitRow(c))
			}
			return pr, final, nil, true, nil
		}
	}

	commits, behindBy, err := s.compareAll(ctx, fullName, prCompareBase(pr), pr.HeadRefOid)
	if err != nil {
		return pr, nil, nil, false, fmt.Errorf("failed to read the commits of pull request %s#%d: %w", fullName, pr.Number, err)
	}
	for _, c := range commits {
		final.add(c.SHA, restCommitRow(c))
	}
	baseInFinal := behindBy == 0
	return pr, final, &baseInFinal, true, nil
}

// replacedPRCommits reads the version each force push replaced and keeps the commits that are not
// in the final version. When the base is inside the final head, compare(head...before) gives
// exactly those commits; otherwise the version is read from the base and the final version is
// taken out.
func (s *GithubSource) replacedPRCommits(ctx context.Context, fullName string, pr pullRequestNode, final *commitSet, baseInFinal *bool, events []*forcePushEvent) (*commitSet, map[string]time.Time, error) {
	replaced := newCommitSet()
	replacedAt := make(map[string]time.Time)
	if len(events) == 0 {
		return replaced, replacedAt, nil
	}
	var err error

	base := prCompareBase(pr)
	if baseInFinal == nil {
		res, err := s.fetchCompare(ctx, fullName, base, pr.HeadRefOid, 1)
		if err != nil && !errors.Is(err, errNoCommonAncestor) {
			return nil, nil, fmt.Errorf("failed to compare pull request %s#%d with its base: %w", fullName, pr.Number, err)
		}
		inside := err == nil && res.BehindBy == 0
		baseInFinal = &inside
	}

	for _, e := range events {
		before := e.BeforeCommit.Oid
		var version []restCommit
		if *baseInFinal {
			version, _, err = s.compareAll(ctx, fullName, pr.HeadRefOid, before)
		} else {
			version, _, err = s.compareAll(ctx, fullName, base, before)
		}
		if replacedVersionUnavailable(err) {
			output.Warnf("\nWarning: skipping the version of pull request %s#%d replaced by the force push at %s: %v\n", fullName, pr.Number, e.CreatedAt, err)
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read the version of pull request %s#%d replaced by the force push at %s: %w", fullName, pr.Number, e.CreatedAt, err)
		}
		at, err := time.Parse(time.RFC3339, e.CreatedAt)
		if err != nil {
			return nil, nil, fmt.Errorf("pull request %s#%d: invalid force push time %q: %w", fullName, pr.Number, e.CreatedAt, err)
		}
		for _, c := range version {
			if final.has(c.SHA) {
				continue
			}
			replaced.add(c.SHA, restCommitRow(c))
			markReplaced(replacedAt, c.SHA, at)
		}
	}
	return replaced, replacedAt, nil
}

// markReplaced keeps the latest force push that replaced a version holding the commit: the push
// that took it out of the pull request for good. Normal pushes only add commits, so every earlier
// replaced version holding it was followed by one that still had it.
func markReplaced(replacedAt map[string]time.Time, sha string, at time.Time) {
	if prev, ok := replacedAt[sha]; !ok || at.After(prev) {
		replacedAt[sha] = at
	}
}

// replacedVersionUnavailable reports a replaced head GitHub no longer serves (404) or doesn't know
// (422). The rest of the pull request is still read.
func replacedVersionUnavailable(err error) bool {
	var failed compareFailedError
	return errors.As(err, &failed) && (failed.status == http.StatusNotFound || failed.status == http.StatusUnprocessableEntity)
}

// forcePushEvents returns the pull request's force pushes with a replaced head, oldest first, and
// whether its head moved away from pr's while the pages after the first were read. A force push
// whose replaced head GitHub no longer shows is skipped with a warning.
func (s *GithubSource) forcePushEvents(ctx context.Context, fullName string, pr pullRequestNode) ([]*forcePushEvent, bool, error) {
	nodes := pr.ForcePushes.Nodes
	pageInfo := pr.ForcePushes.PageInfo
	for pageInfo.HasNextPage {
		if pageInfo.EndCursor == "" {
			return nil, false, fmt.Errorf("pull request %s#%d: GitHub reported more force pushes without a cursor to read them", fullName, pr.Number)
		}
		var page struct {
			HeadRefOid  string              `json:"headRefOid"`
			ForcePushes forcePushConnection `json:"forcePushes"`
		}
		if err := s.pullRequestPage(ctx, fullName, pr.Number, prForcePushesPageQuery, pageInfo.EndCursor, &page); err != nil {
			return nil, false, err
		}
		if page.HeadRefOid != pr.HeadRefOid {
			return nil, true, nil
		}
		nodes = append(nodes, page.ForcePushes.Nodes...)
		pageInfo = page.ForcePushes.PageInfo
	}

	var events []*forcePushEvent
	for _, e := range nodes {
		if e == nil {
			continue
		}
		if e.BeforeCommit == nil || e.BeforeCommit.Oid == "" {
			output.Warnf("\nWarning: GitHub does not show the head replaced by the force push at %s in pull request %s#%d, skipping that version\n", e.CreatedAt, fullName, pr.Number)
			continue
		}
		events = append(events, e)
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].CreatedAt < events[j].CreatedAt })
	return events, false, nil
}

// listedPRCommits returns the pull request's commits as GitHub lists them, reading the pages after
// the first 100. Over prCommitListCap commits GitHub lists only the newest ones. When the pull
// request changes between two pages (its head moves) or the commits read don't match the count, the
// whole pull request is read again, with a warning, up to prCommitPageRetries times; then the run
// fails. It returns the pull request as last read, and read = false when that read shows it updated
// outside the interval, so the run whose interval holds its last update reads it.
func (s *GithubSource) listedPRCommits(ctx context.Context, fullName string, pr pullRequestNode, opts source.ReadOptions) (pullRequestNode, []gqlCommit, bool, error) {
	for retry := 0; ; retry++ {
		commits, headMoved, err := s.prCommitPages(ctx, fullName, pr.Number, pr.Commits, pr.HeadRefOid)
		if err != nil {
			return pr, nil, false, err
		}
		want := min(pr.Commits.TotalCount, prCommitListCap)
		if !headMoved && len(commits) == want {
			return pr, commits, true, nil
		}
		problem := fmt.Sprintf("GitHub listed %d commits, expected %d", len(commits), want)
		if headMoved {
			problem = "its head changed while its commits were read"
		}
		if retry == prCommitPageRetries {
			return pr, nil, false, fmt.Errorf("pull request %s#%d: %s, also when read again", fullName, pr.Number, problem)
		}
		output.Warnf("\nWarning: pull request %s#%d: %s, reading its commits again (retry %d of %d)\n", fullName, pr.Number, problem, retry+1, prCommitPageRetries)
		var read bool
		if pr, read, err = s.rereadPullRequest(ctx, fullName, pr.Number, opts); err != nil || !read {
			return pr, nil, false, err
		}
	}
}

// rereadPullRequest reads a pull request again with everything the listing reads. read is false when
// it was updated outside the interval meanwhile: it is skipped, with a warning, and the run whose
// interval holds its last update reads it.
func (s *GithubSource) rereadPullRequest(ctx context.Context, fullName string, number int, opts source.ReadOptions) (pullRequestNode, bool, error) {
	var pr pullRequestNode
	if err := s.pullRequestPage(ctx, fullName, number, pullRequestQuery, "", &pr); err != nil {
		return pr, false, err
	}
	read, _, err := prInInterval(pr.UpdatedAt, opts)
	if err == nil && !read {
		output.Warnf("\nWarning: pull request %s#%d was updated after the interval while it was read, skipping it; the run whose interval holds its last update reads it\n", fullName, number)
	}
	return pr, read, err
}

// prCommitPages reads the commit pages after first and reports whether the pull request's head moved
// away from head meanwhile.
func (s *GithubSource) prCommitPages(ctx context.Context, fullName string, number int, first prCommitConnection, head string) ([]gqlCommit, bool, error) {
	nodes := first.Nodes
	pageInfo := first.PageInfo
	headMoved := false
	for pageInfo.HasNextPage {
		if pageInfo.EndCursor == "" {
			return nil, false, fmt.Errorf("pull request %s#%d: GitHub reported more commits without a cursor to read them", fullName, number)
		}
		var page struct {
			HeadRefOid string             `json:"headRefOid"`
			Commits    prCommitConnection `json:"commits"`
		}
		if err := s.pullRequestPage(ctx, fullName, number, prCommitsPageQuery, pageInfo.EndCursor, &page); err != nil {
			return nil, false, err
		}
		headMoved = headMoved || page.HeadRefOid != head
		nodes = append(nodes, page.Commits.Nodes...)
		pageInfo = page.Commits.PageInfo
	}
	commits := make([]gqlCommit, 0, len(nodes))
	for _, n := range nodes {
		commits = append(commits, n.Commit)
	}
	return commits, headMoved, nil
}

// pullRequestPage runs a per-pull-request follow-up query and decodes its pullRequest object.
func (s *GithubSource) pullRequestPage(ctx context.Context, fullName string, number int, query, after string, into interface{}) error {
	owner, name, _ := strings.Cut(fullName, "/")
	vars := map[string]interface{}{"owner": owner, "name": name, "number": number}
	if after != "" {
		vars["after"] = after
	}
	data, _, err := s.executeGraphQL(ctx, query, vars)
	if err != nil {
		return fmt.Errorf("failed to read pull request %s#%d: %w", fullName, number, err)
	}
	var page struct {
		Repository *struct {
			PullRequest json.RawMessage `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return fmt.Errorf("failed to decode pull request %s#%d: %w", fullName, number, err)
	}
	if page.Repository == nil || len(page.Repository.PullRequest) == 0 || string(page.Repository.PullRequest) == "null" {
		return fmt.Errorf("unexpected response format: missing pull request %s#%d", fullName, number)
	}
	if err := json.Unmarshal(page.Repository.PullRequest, into); err != nil {
		return fmt.Errorf("failed to decode pull request %s#%d: %w", fullName, number, err)
	}
	return nil
}

// compareAll returns every commit reachable from head and not from base, which a single compare
// cuts at about 10,000. When fewer commits come back than ahead_by, the parents of returned commits
// that were not returned become new heads, each compared with base, level by level. A head with no
// common ancestor with base is listed whole. The union must match ahead_by of base...head. It also
// returns behind_by of base...head (-1 without a common ancestor).
func (s *GithubSource) compareAll(ctx context.Context, fullName, base, head string) ([]restCommit, int, error) {
	var collected []restCommit
	found := make(map[string]bool)
	queued := map[string]bool{head: true}
	queue := []string{head}
	total, behindBy := -1, -1

	for len(queue) > 0 {
		h := queue[0]
		queue = queue[1:]
		if found[h] || (h == base && total >= 0) {
			continue
		}

		var commits []restCommit
		var aheadBy int
		res, err := s.fetchCompare(ctx, fullName, base, h, maxPageSize)
		switch {
		case errors.Is(err, errNoCommonAncestor):
			commits, err = s.listCommitHistory(ctx, fullName, h)
			if err != nil {
				return nil, 0, err
			}
			aheadBy = len(commits)
		case err != nil:
			return nil, 0, err
		default:
			commits, aheadBy = res.Commits, res.AheadBy
		}
		if total < 0 {
			total = aheadBy
			if res != nil {
				behindBy = res.BehindBy
			}
		}

		returned := make(map[string]bool, len(commits))
		for _, c := range commits {
			returned[c.SHA] = true
			if !found[c.SHA] {
				found[c.SHA] = true
				collected = append(collected, c)
			}
		}
		if len(commits) < aheadBy {
			var frontier []string
			for _, c := range commits {
				for _, p := range c.Parents {
					if !returned[p.SHA] && !found[p.SHA] && !queued[p.SHA] {
						queued[p.SHA] = true
						frontier = append(frontier, p.SHA)
					}
				}
			}
			config.Debug("[GITHUB] compare %s...%s in %s returned %d of %d commits, splitting at %d heads", shortSHA(base), shortSHA(h), fullName, len(commits), aheadBy, len(frontier))
			queue = append(queue, frontier...)
		}
	}

	if len(collected) != total {
		return nil, 0, fmt.Errorf("compare %s...%s in %s found %d commits, GitHub counts %d", shortSHA(base), shortSHA(head), fullName, len(collected), total)
	}
	return collected, behindBy, nil
}

// fetchCompare reads compare base...head, all pages of perPage commits: until a short page, a page
// with nothing new, or ahead_by commits.
func (s *GithubSource) fetchCompare(ctx context.Context, fullName, base, head string, perPage int) (*compareResponse, error) {
	owner, name, _ := strings.Cut(fullName, "/")
	path := fmt.Sprintf("/repos/%s/%s/compare/%s...%s", url.PathEscape(owner), url.PathEscape(name), url.PathEscape(base), url.PathEscape(head))
	var res *compareResponse
	seen := make(map[string]bool)

	for page := 1; ; page++ {
		resp, err := s.restClient.R(ctx).Get(path + "?per_page=" + strconv.Itoa(perPage) + "&page=" + strconv.Itoa(page))
		if err != nil {
			return nil, fmt.Errorf("failed to compare %s...%s in %s: %w", shortSHA(base), shortSHA(head), fullName, err)
		}
		if !resp.IsSuccess() {
			if resp.StatusCode() == http.StatusNotFound && strings.Contains(resp.String(), "No common ancestor") {
				return nil, errNoCommonAncestor
			}
			return nil, compareFailedError{fmt.Errorf("compare %s...%s in %s failed with status %d: %s", shortSHA(base), shortSHA(head), fullName, resp.StatusCode(), resp.String()), resp.StatusCode()}
		}
		var pageRes compareResponse
		if err := json.Unmarshal(resp.Body(), &pageRes); err != nil {
			return nil, fmt.Errorf("failed to decode compare %s...%s in %s: %w", shortSHA(base), shortSHA(head), fullName, err)
		}
		if res == nil {
			res = &compareResponse{Status: pageRes.Status, AheadBy: pageRes.AheadBy, BehindBy: pageRes.BehindBy}
		}
		added := 0
		for _, c := range pageRes.Commits {
			if !seen[c.SHA] {
				seen[c.SHA] = true
				res.Commits = append(res.Commits, c)
				added++
			}
		}
		if perPage < maxPageSize || len(pageRes.Commits) < perPage || added == 0 || len(res.Commits) >= res.AheadBy {
			return res, nil
		}
	}
}

// listCommitHistory lists every commit reachable from head, for a head that shares no history with
// the base. This listing has no 10,000 cap.
func (s *GithubSource) listCommitHistory(ctx context.Context, fullName, head string) ([]restCommit, error) {
	owner, name, _ := strings.Cut(fullName, "/")
	params := url.Values{}
	params.Set("sha", head)
	params.Set("per_page", strconv.Itoa(maxPageSize))
	var commits []restCommit
	for next := fmt.Sprintf("/repos/%s/%s/commits?%s", url.PathEscape(owner), url.PathEscape(name), params.Encode()); next != ""; {
		resp, err := s.restClient.R(ctx).Get(next)
		if err != nil {
			return nil, fmt.Errorf("failed to list the history of %s in %s: %w", shortSHA(head), fullName, err)
		}
		if !resp.IsSuccess() {
			return nil, compareFailedError{fmt.Errorf("listing the history of %s in %s failed with status %d: %s", shortSHA(head), fullName, resp.StatusCode(), resp.String()), resp.StatusCode()}
		}
		var page []restCommit
		if err := json.Unmarshal(resp.Body(), &page); err != nil {
			return nil, fmt.Errorf("failed to decode the history of %s in %s: %w", shortSHA(head), fullName, err)
		}
		commits = append(commits, page...)
		next = extractNextPageURL(resp.Header().Get("Link"))
	}
	return commits, nil
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func pullRequestColumns(fullName string, pr pullRequestNode) map[string]interface{} {
	cols := map[string]interface{}{
		"repo":             fullName,
		"pr_number":        pr.Number,
		"pr_state":         strings.ToLower(pr.State),
		"pr_url":           pr.URL,
		"pr_title":         pr.Title,
		"pr_author":        nil,
		"pr_created_at":    nullIfEmpty(pr.CreatedAt),
		"pr_updated_at":    nullIfEmpty(pr.UpdatedAt),
		"pr_closed_at":     nil,
		"pr_merged_at":     nil,
		"base_ref":         pr.BaseRefName,
		"head_ref":         pr.HeadRefName,
		"head_repo":        nil,
		"merge_commit_sha": nil,
	}
	if pr.Author != nil {
		cols["pr_author"] = pr.Author.Login
	}
	if pr.ClosedAt != nil {
		cols["pr_closed_at"] = *pr.ClosedAt
	}
	if pr.MergedAt != nil {
		cols["pr_merged_at"] = *pr.MergedAt
	}
	if pr.HeadRepository != nil {
		cols["head_repo"] = pr.HeadRepository.NameWithOwner
	}
	if pr.MergeCommit != nil {
		cols["merge_commit_sha"] = pr.MergeCommit.Oid
	}
	return cols
}

func graphQLCommitRow(c gqlCommit) map[string]interface{} {
	row := map[string]interface{}{
		"sha":                 c.Oid,
		"commit_url":          c.URL,
		"message":             c.Message,
		"author_name":         nullIfEmpty(c.Author.Name),
		"author_email":        nullIfEmpty(c.Author.Email),
		"author_login":        gitActorLogin(c.Author),
		"authored_at":         nullIfEmpty(c.Author.Date),
		"committer_name":      nullIfEmpty(c.Committer.Name),
		"committer_email":     nullIfEmpty(c.Committer.Email),
		"committer_login":     gitActorLogin(c.Committer),
		"committed_at":        nullIfEmpty(c.Committer.Date),
		"parent_count":        c.Parents.TotalCount,
		"verified":            false,
		"verification_reason": "unsigned",
		"signed_by_github":    false,
	}
	if sig := c.Signature; sig != nil {
		row["verified"] = sig.IsValid
		row["verification_reason"] = signatureReason(sig.State)
		row["signed_by_github"] = sig.WasSignedByGitHub
	}
	return row
}

// gitActorLogin is the account GitHub links to a commit's author or committer. GraphQL shows
// commits GitHub made itself with no account, where REST shows web-flow.
func gitActorLogin(a gqlGitActor) interface{} {
	if a.User != nil && a.User.Login != "" {
		return a.User.Login
	}
	if strings.EqualFold(a.Email, gitHubCommitterEmail) {
		return webFlowLogin
	}
	return nil
}

var signatureReasons = map[string]string{
	"MALFORMED_SIG":    "malformed_signature",
	"UNKNOWN_SIG_TYPE": "unknown_signature_type",
}

// signatureReason maps GraphQL's GitSignatureState to the REST verification reason.
func signatureReason(state string) string {
	if reason, ok := signatureReasons[state]; ok {
		return reason
	}
	return strings.ToLower(state)
}

func restCommitRow(c restCommit) map[string]interface{} {
	row := map[string]interface{}{
		"sha":                 c.SHA,
		"commit_url":          c.HTMLURL,
		"message":             c.Commit.Message,
		"author_name":         nil,
		"author_email":        nil,
		"author_login":        nil,
		"authored_at":         nil,
		"committer_name":      nil,
		"committer_email":     nil,
		"committer_login":     nil,
		"committed_at":        nil,
		"parent_count":        len(c.Parents),
		"verified":            false,
		"verification_reason": nil,
		"signed_by_github":    false,
	}
	if a := c.Commit.Author; a != nil {
		row["author_name"], row["author_email"], row["authored_at"] = nullIfEmpty(a.Name), nullIfEmpty(a.Email), nullIfEmpty(a.Date)
	}
	if a := c.Commit.Committer; a != nil {
		row["committer_name"], row["committer_email"], row["committed_at"] = nullIfEmpty(a.Name), nullIfEmpty(a.Email), nullIfEmpty(a.Date)
	}
	if c.Author != nil && c.Author.Login != "" {
		row["author_login"] = c.Author.Login
	}
	committerLogin := ""
	if c.Committer != nil {
		committerLogin = c.Committer.Login
	}
	if committerLogin != "" {
		row["committer_login"] = committerLogin
	}
	if v := c.Commit.Verification; v != nil {
		row["verified"] = v.Verified
		row["verification_reason"] = nullIfEmpty(v.Reason)
		row["signed_by_github"] = v.Verified && committerLogin == webFlowLogin
	}
	return row
}

func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

// rowBatcher converts rows to Arrow batches, splitting at opts.MaxBatchBytes and stopping at
// opts.Limit.
type rowBatcher struct {
	results chan<- source.RecordBatchResult
	fields  []schema.Column
	opts    source.ReadOptions
	table   string
	items   []map[string]interface{}
	bytes   int64
	sent    int
}

// add queues a row and reports whether opts.Limit is reached.
func (b *rowBatcher) add(row map[string]interface{}) (bool, error) {
	if b.opts.MaxBatchBytes > 0 {
		rowBytes := arrowconv.RowBytes(row)
		if len(b.items) > 0 && b.bytes+rowBytes > b.opts.MaxBatchBytes {
			if err := b.flush(); err != nil {
				return false, err
			}
		}
		b.bytes += rowBytes
	}
	b.items = append(b.items, row)
	return b.opts.Limit > 0 && b.sent+len(b.items) >= b.opts.Limit, nil
}

func (b *rowBatcher) flush() error {
	if len(b.items) == 0 {
		return nil
	}
	record, err := arrowconv.ItemsToArrowRecordWithSchema(b.items, b.fields, b.opts.ExcludeColumns)
	if err != nil {
		return fmt.Errorf("failed to convert %s to Arrow: %w", b.table, err)
	}
	b.results <- source.RecordBatchResult{Batch: record}
	b.sent += len(b.items)
	b.items = nil
	b.bytes = 0
	return nil
}
