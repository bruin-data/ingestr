package confluence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/atlassian"
)

const (
	// Confluence publishes no per-second number for API-token traffic, only unquantified burst limits
	// (Jira documents 100 GET/s). 10 req/s stays well under; 429s are retried after Retry-After.
	rateLimit      = 10.0
	rateLimitBurst = 5
	// Atlassian's retry guidance: at most 4 retries, starting at 5s and doubling up to 30s.
	retryCount = 4
	// v2 list endpoints cap limit at 250, and the id filter takes at most 250 IDs.
	maxPageSize = 250
	// v1 CQL search returns up to 1000 results per page when no body is expanded.
	cqlPageSize = 1000
	// v1 user search pages with start/limit; the API documents no maximum.
	userPageSize = 100
	// Number of parallel workers for per-page version fetches.
	parallelism = 4
	// CQL dates are read in the calling user's time zone, so the CQL window is widened by a day
	// on each side and rows are filtered exactly on version.createdAt.
	cqlTimezoneSlack = 24 * time.Hour
	cqlDateFormat    = "2006-01-02 15:04"
	lastModifiedKey  = "lastModifiedAt"
)

var (
	retryWait    = 5 * time.Second
	retryMaxWait = 30 * time.Second
)

var supportedTables = []string{
	"spaces",
	"pages",
	"blogposts",
	"page_versions",
	"footer_comments",
	"labels",
	"users",
}

var validBodyFormats = []string{"storage", "atlas_doc_format"}

type contentType struct {
	cqlType  string
	path     string
	statuses []string
}

var (
	pageContent     = contentType{cqlType: "page", path: "/wiki/api/v2/pages", statuses: []string{"current", "archived", "trashed", "deleted"}}
	blogpostContent = contentType{cqlType: "blogpost", path: "/wiki/api/v2/blogposts", statuses: []string{"current", "trashed", "deleted"}}
	spaceStatuses   = []string{"current", "archived", "trashed"}
)

type ConfluenceSource struct {
	client     *httpclient.Client
	rootURL    string
	bodyFormat string
}

func NewConfluenceSource() *ConfluenceSource {
	return &ConfluenceSource{}
}

func (s *ConfluenceSource) HandlesIncrementality() bool {
	return true
}

func (s *ConfluenceSource) Schemes() []string {
	return []string{"confluence"}
}

func (s *ConfluenceSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}
	s.bodyFormat = creds.bodyFormat

	if creds.baseURL != "" {
		if err := s.connectTo(ctx, creds.baseURL, creds); err != nil {
			return err
		}
		config.Debug("[CONFLUENCE] Connected to base URL: %s", creds.baseURL)
		return nil
	}

	if err := s.connect(ctx, "https://"+creds.domain, creds); err != nil {
		return err
	}
	config.Debug("[CONFLUENCE] Connected to domain: %s", creds.domain)
	return nil
}

// Scoped tokens (e.g. service accounts) are rejected on the site URL and only work through the gateway.
func (s *ConfluenceSource) connect(ctx context.Context, siteURL string, creds confluenceCredentials) error {
	if creds.cloudID != "" {
		return s.connectTo(ctx, atlassian.GatewayBaseURL("confluence", creds.cloudID), creds)
	}

	err := s.connectTo(ctx, siteURL, creds)
	if !errors.Is(err, errUnauthorized) && !errors.Is(err, errForbidden) {
		return err
	}

	cloudID, lookupErr := atlassian.LookupCloudID(ctx, siteURL)
	if lookupErr != nil {
		return fmt.Errorf("%w (cloud ID lookup failed: %v; for service accounts, set cloud_id in the URI)", err, lookupErr)
	}

	config.Debug("[CONFLUENCE] Site URL rejected the credentials, retrying through the API gateway with cloud ID %s", cloudID)
	return s.connectTo(ctx, atlassian.GatewayBaseURL("confluence", cloudID), creds)
}

func (s *ConfluenceSource) connectTo(ctx context.Context, rootURL string, creds confluenceCredentials) error {
	if s.client != nil {
		_ = s.client.Close()
	}
	s.rootURL = rootURL
	s.client = atlassian.NewClient(rootURL, creds.email, creds.apiToken,
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, retryWait, retryMaxWait),
	)
	return s.verifyCredentials(ctx)
}

var (
	errUnauthorized = errors.New("confluence rejected the credentials: check that the api_token is valid, not expired, and belongs to the given email")
	errForbidden    = errors.New("confluence denied access for the credentials (status 403): check that the account has access to Confluence")
)

// Confluence serves rejected credentials as the anonymous user, so tables would silently return 0 rows.
func (s *ConfluenceSource) verifyCredentials(ctx context.Context) error {
	resp, err := s.client.R(ctx).Get("/wiki/rest/api/user/current")
	if err != nil {
		return fmt.Errorf("failed to verify confluence credentials: %w", err)
	}
	switch resp.StatusCode() {
	case http.StatusUnauthorized:
		return errUnauthorized
	case http.StatusForbidden:
		return errForbidden
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("failed to verify confluence credentials: status %d: %s", resp.StatusCode(), resp.String())
	}

	var user struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(resp.Body(), &user); err != nil {
		return fmt.Errorf("failed to parse confluence current user: %w", err)
	}
	if user.Type == "anonymous" {
		return errUnauthorized
	}
	return nil
}

func (s *ConfluenceSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func (s *ConfluenceSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName := req.Name
	if !isValidTable(tableName) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", tableName, strings.Join(supportedTables, ", "))
	}

	primaryKeys := []string{"id"}
	incrementalKey := ""
	strategy := config.StrategyReplace

	switch tableName {
	case "pages", "blogposts", "footer_comments":
		incrementalKey = lastModifiedKey
		strategy = config.StrategyMerge
	case "page_versions":
		primaryKeys = []string{"page_id", "number"}
		incrementalKey = "createdAt"
		strategy = config.StrategyMerge
	case "users":
		primaryKeys = []string{"accountId"}
	}

	return &source.DynamicSourceTable{
		TableName:            tableName,
		TablePrimaryKeys:     primaryKeys,
		TableIncrementalKey:  incrementalKey,
		TableStrategy:        strategy,
		TableIgnoresInterval: strategy == config.StrategyReplace,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("confluence source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, opts)
		},
	}, nil
}

func (s *ConfluenceSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "spaces":
			err = s.readSpaces(ctx, opts, results)
		case "pages":
			err = s.readContent(ctx, pageContent, opts, results)
		case "blogposts":
			err = s.readContent(ctx, blogpostContent, opts, results)
		case "page_versions":
			err = s.readPageVersions(ctx, opts, results)
		case "footer_comments":
			err = s.readFooterComments(ctx, opts, results)
		case "labels":
			err = s.readList(ctx, "/wiki/api/v2/labels", url.Values{}, "labels", opts, results)
		case "users":
			err = s.readUsers(ctx, opts, results)
		default:
			err = fmt.Errorf("unsupported table: %s", table)
		}

		if err != nil {
			select {
			case results <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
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

type confluenceCredentials struct {
	domain     string
	email      string
	apiToken   string
	cloudID    string
	baseURL    string
	bodyFormat string
}

const uriFormat = "confluence://<domain>?email=<email>&api_token=<api_token>"

// parseURI parses confluence://<domain>?email=<email>&api_token=<api_token>[&cloud_id=][&base_url=][&body_format=]
// base_url replaces the site URL (e.g. to point at a mock); body_format adds page/blog/comment bodies.
func parseURI(uri string) (confluenceCredentials, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return confluenceCredentials{}, fmt.Errorf("invalid confluence URI: %w", err)
	}
	if parsed.Scheme != "confluence" {
		return confluenceCredentials{}, fmt.Errorf("invalid confluence URI: must start with confluence://")
	}

	q := parsed.Query()
	creds := confluenceCredentials{
		email:      q.Get("email"),
		apiToken:   q.Get("api_token"),
		cloudID:    q.Get("cloud_id"),
		baseURL:    strings.TrimSuffix(strings.TrimSuffix(q.Get("base_url"), "/"), "/wiki"),
		bodyFormat: q.Get("body_format"),
	}

	if creds.baseURL != "" {
		u, err := url.Parse(creds.baseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return confluenceCredentials{}, fmt.Errorf("base_url must be an http(s) URL, got %q", q.Get("base_url"))
		}
		if creds.cloudID != "" {
			return confluenceCredentials{}, fmt.Errorf("base_url and cloud_id cannot be used together")
		}
	}

	if parsed.Host != "" {
		creds.domain = atlassian.SiteDomain(parsed.Host)
	} else if creds.baseURL == "" {
		return confluenceCredentials{}, fmt.Errorf("domain is required in confluence URI: %s", uriFormat)
	}

	if creds.email == "" {
		return confluenceCredentials{}, fmt.Errorf("email query parameter is required in confluence URI: %s", uriFormat)
	}
	if creds.apiToken == "" {
		return confluenceCredentials{}, fmt.Errorf("api_token query parameter is required in confluence URI: %s", uriFormat)
	}

	if creds.bodyFormat != "" && !contains(validBodyFormats, creds.bodyFormat) {
		return confluenceCredentials{}, fmt.Errorf("invalid body_format %q: must be one of %s", creds.bodyFormat, strings.Join(validBodyFormats, ", "))
	}

	return creds, nil
}

func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

// resolveNext turns a next link into a URL on the connected root. v2 links are "/wiki/api/v2/...",
// v1 links are relative to the /wiki base ("/rest/api/..."), and absolute links may name the site
// host even when we're connected through the gateway or a base_url.
func (s *ConfluenceSource) resolveNext(next string) (string, error) {
	u, err := url.Parse(next)
	if err != nil {
		return "", fmt.Errorf("invalid next link %q: %w", next, err)
	}
	root, err := url.Parse(s.rootURL)
	if err != nil {
		return "", err
	}
	if u.IsAbs() && u.Scheme == root.Scheme && u.Host == root.Host {
		return next, nil
	}

	path := u.EscapedPath()
	if i := strings.Index(path, "/wiki/"); i >= 0 {
		path = path[i:]
	} else {
		path = "/wiki" + path
	}
	resolved := strings.TrimSuffix(s.rootURL, "/") + path
	if u.RawQuery != "" {
		resolved += "?" + u.RawQuery
	}
	return resolved, nil
}

type listResponse struct {
	Results []map[string]any `json:"results"`
	Links   struct {
		Next string `json:"next"`
	} `json:"_links"`
}

// paginate walks an endpoint by following the Link header (or _links.next) until there is no next
// page or onPage asks to stop. Cursors are opaque, so the request URL is never built from one.
func (s *ConfluenceSource) paginate(ctx context.Context, path string, params url.Values, label string, onPage func([]map[string]any) (bool, error)) error {
	next := path
	if len(params) > 0 {
		next += "?" + params.Encode()
	}
	seen := map[string]bool{}

	for next != "" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if seen[next] {
			return fmt.Errorf("confluence %s pagination returned a next link that was already fetched: %s", label, next)
		}
		seen[next] = true

		resp, err := s.client.R(ctx).Get(next)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", label, err)
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("confluence %s returned status %d: %s", label, resp.StatusCode(), resp.String())
		}

		var page listResponse
		if err := jsonUseNumber(resp.Body(), &page); err != nil {
			return fmt.Errorf("failed to parse %s response: %w", label, err)
		}

		stop, err := onPage(page.Results)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}

		link := httpclient.ParseLinkHeader(resp.Header().Get("Link"), "next")
		if link == "" {
			link = page.Links.Next
		}
		if link == "" {
			return nil
		}
		if next, err = s.resolveNext(link); err != nil {
			return err
		}
	}
	return nil
}

func (s *ConfluenceSource) readList(ctx context.Context, path string, params url.Values, label string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[CONFLUENCE] reading %s", label)
	params.Set("limit", strconv.Itoa(maxPageSize))

	total := 0
	err := s.paginate(ctx, path, params, label, func(rows []map[string]any) (bool, error) {
		total += len(rows)
		return false, sendBatch(ctx, rows, label, opts, results)
	})
	if err != nil {
		return err
	}
	config.Debug("[CONFLUENCE] finished reading %s: %d total records", label, total)
	return nil
}

// The status filter takes a single value, so each status is listed separately to include archived spaces.
func (s *ConfluenceSource) readSpaces(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	for _, status := range spaceStatuses {
		params := url.Values{"status": {status}, "description-format": {"plain"}}
		if err := s.readList(ctx, "/wiki/api/v2/spaces", params, "spaces", opts, results); err != nil {
			return err
		}
	}
	return nil
}

func (s *ConfluenceSource) contentParams(ct contentType, withBody bool) url.Values {
	params := url.Values{
		"limit":  {strconv.Itoa(maxPageSize)},
		"status": ct.statuses,
	}
	if withBody && s.bodyFormat != "" {
		params.Set("body-format", s.bodyFormat)
	}
	return params
}

// readContent reads pages or blog posts. Without an interval it lists everything from v2; with one,
// v1 CQL finds the IDs modified in the window (v2 has no updated-since filter) and v2 fetches them.
func (s *ConfluenceSource) readContent(ctx context.Context, ct contentType, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	label := ct.cqlType + "s"
	config.Debug("[CONFLUENCE] reading %s", label)

	emit := func(rows []map[string]any) error {
		return sendBatch(ctx, liftLastModified(filterByInterval(rows, versionCreatedAt, opts)), label, opts, results)
	}

	if opts.IntervalStart == nil && opts.IntervalEnd == nil {
		return s.paginate(ctx, ct.path, s.contentParams(ct, true), label, func(rows []map[string]any) (bool, error) {
			return false, emit(rows)
		})
	}

	return s.forEachModifiedIDBatch(ctx, ct, opts, func(ids []string) error {
		params := s.contentParams(ct, true)
		params.Set("id", strings.Join(ids, ","))
		return s.paginate(ctx, ct.path, params, label, func(rows []map[string]any) (bool, error) {
			return false, emit(rows)
		})
	})
}

// forEachModifiedIDBatch runs a CQL lastmodified search and calls fn with each batch of up to
// maxPageSize new content IDs, so v2 can fetch them with its id filter.
func (s *ConfluenceSource) forEachModifiedIDBatch(ctx context.Context, ct contentType, opts source.ReadOptions, fn func([]string) error) error {
	params := url.Values{
		"cql":   {buildCQL(ct.cqlType, opts.IntervalStart, opts.IntervalEnd)},
		"limit": {strconv.Itoa(cqlPageSize)},
	}

	seen := map[string]bool{}
	return s.paginate(ctx, "/wiki/rest/api/content/search", params, ct.cqlType+" search", func(rows []map[string]any) (bool, error) {
		var ids []string
		for _, row := range rows {
			id := stringValue(row["id"])
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		for start := 0; start < len(ids); start += maxPageSize {
			end := min(start+maxPageSize, len(ids))
			if err := fn(ids[start:end]); err != nil {
				return false, err
			}
		}
		return false, nil
	})
}

func buildCQL(cqlType string, start, end *time.Time) string {
	cql := fmt.Sprintf("type = %s", cqlType)
	if start != nil {
		cql += fmt.Sprintf(` AND lastmodified >= "%s"`, start.UTC().Add(-cqlTimezoneSlack).Format(cqlDateFormat))
	}
	if end != nil {
		cql += fmt.Sprintf(` AND lastmodified <= "%s"`, end.UTC().Add(cqlTimezoneSlack).Format(cqlDateFormat))
	}
	return cql + " ORDER BY lastmodified ASC"
}

// readPageVersions fetches the version history of every page, or only of pages modified since the
// interval start: a new version is what modifies a page, so older pages have no versions in it.
func (s *ConfluenceSource) readPageVersions(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[CONFLUENCE] reading page_versions")

	fetchVersions := func(ids []string) error {
		return runParallel(ctx, ids, func(ctx context.Context, pageID string) error {
			return s.readVersionsOfPage(ctx, pageID, opts, results)
		})
	}

	if opts.IntervalStart == nil && opts.IntervalEnd == nil {
		return s.paginate(ctx, pageContent.path, s.contentParams(pageContent, false), "pages", func(rows []map[string]any) (bool, error) {
			ids := make([]string, 0, len(rows))
			for _, row := range rows {
				if id := stringValue(row["id"]); id != "" {
					ids = append(ids, id)
				}
			}
			return false, fetchVersions(ids)
		})
	}

	// A page last modified after the interval can still have versions inside it, so CQL gets no end bound.
	cqlOpts := opts
	cqlOpts.IntervalEnd = nil
	return s.forEachModifiedIDBatch(ctx, pageContent, cqlOpts, fetchVersions)
}

func (s *ConfluenceSource) readVersionsOfPage(ctx context.Context, pageID string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	params := url.Values{
		"limit": {strconv.Itoa(maxPageSize)},
		"sort":  {"-modified-date"},
	}
	path := fmt.Sprintf("/wiki/api/v2/pages/%s/versions", url.PathEscape(pageID))
	label := fmt.Sprintf("page_versions for page %s", pageID)

	return s.paginate(ctx, path, params, label, func(rows []map[string]any) (bool, error) {
		for _, row := range rows {
			row["page_id"] = pageID
		}
		kept := filterByInterval(rows, func(row map[string]any) string { return stringValue(row["createdAt"]) }, opts)
		if err := sendBatch(ctx, kept, "page_versions", opts, results); err != nil {
			return false, err
		}
		return reachedIntervalStart(rows, func(row map[string]any) string { return stringValue(row["createdAt"]) }, opts), nil
	})
}

// v2 footer comments have no time filter, so they're read newest-modified first and the walk stops
// once a page ends before the interval start.
func (s *ConfluenceSource) readFooterComments(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[CONFLUENCE] reading footer_comments")

	params := url.Values{
		"limit": {strconv.Itoa(maxPageSize)},
		"sort":  {"-modified-date"},
	}
	if s.bodyFormat != "" {
		params.Set("body-format", s.bodyFormat)
	}

	return s.paginate(ctx, "/wiki/api/v2/footer-comments", params, "footer_comments", func(rows []map[string]any) (bool, error) {
		kept := liftLastModified(filterByInterval(rows, versionCreatedAt, opts))
		if err := sendBatch(ctx, kept, "footer_comments", opts, results); err != nil {
			return false, err
		}
		return reachedIntervalStart(rows, versionCreatedAt, opts), nil
	})
}

// readUsers lists users through v1 CQL user search (v2 only looks up known account IDs).
// The search returns at most 10,000 users and pages with start/limit.
func (s *ConfluenceSource) readUsers(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[CONFLUENCE] reading users")

	start := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		resp, err := s.client.R(ctx).
			SetQueryParam("cql", "type = user").
			SetQueryParam("sitePermissionTypeFilter", "all").
			SetQueryParam("start", strconv.Itoa(start)).
			SetQueryParam("limit", strconv.Itoa(userPageSize)).
			Get("/wiki/rest/api/search/user")
		if err != nil {
			return fmt.Errorf("failed to fetch users: %w", err)
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("confluence users returned status %d: %s", resp.StatusCode(), resp.String())
		}

		var page struct {
			Results []struct {
				User map[string]any `json:"user"`
			} `json:"results"`
			TotalSize *int `json:"totalSize"`
		}
		if err := jsonUseNumber(resp.Body(), &page); err != nil {
			return fmt.Errorf("failed to parse users response: %w", err)
		}
		if len(page.Results) == 0 {
			break
		}

		rows := make([]map[string]any, 0, len(page.Results))
		for _, r := range page.Results {
			if r.User != nil {
				rows = append(rows, r.User)
			}
		}
		if err := sendBatch(ctx, rows, "users", opts, results); err != nil {
			return err
		}

		start += len(page.Results)
		if page.TotalSize != nil && start >= *page.TotalSize {
			break
		}
	}

	config.Debug("[CONFLUENCE] finished reading users: %d total records", start)
	return nil
}

func versionCreatedAt(row map[string]any) string {
	version, _ := row["version"].(map[string]any)
	return stringValue(version["createdAt"])
}

// liftLastModified copies version.createdAt to a top-level column so merge has an incremental key.
func liftLastModified(rows []map[string]any) []map[string]any {
	for _, row := range rows {
		if ts := versionCreatedAt(row); ts != "" {
			row[lastModifiedKey] = ts
		}
	}
	return rows
}

// filterByInterval keeps rows whose timestamp falls in [start, end]. Rows with a missing or
// unparseable timestamp are kept rather than silently dropped.
func filterByInterval(rows []map[string]any, ts func(map[string]any) string, opts source.ReadOptions) []map[string]any {
	if opts.IntervalStart == nil && opts.IntervalEnd == nil {
		return rows
	}
	kept := rows[:0]
	for _, row := range rows {
		t, err := time.Parse(time.RFC3339, ts(row))
		if err != nil ||
			(opts.IntervalStart == nil || !t.Before(*opts.IntervalStart)) &&
				(opts.IntervalEnd == nil || !t.After(*opts.IntervalEnd)) {
			kept = append(kept, row)
		}
	}
	return kept
}

// reachedIntervalStart reports whether a page sorted newest first has gone past the interval start.
func reachedIntervalStart(rows []map[string]any, ts func(map[string]any) string, opts source.ReadOptions) bool {
	if opts.IntervalStart == nil || len(rows) == 0 {
		return false
	}
	t, err := time.Parse(time.RFC3339, ts(rows[len(rows)-1]))
	return err == nil && t.Before(*opts.IntervalStart)
}

func stringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	default:
		return ""
	}
}

// runParallel executes fn for each item in parallel with bounded concurrency.
func runParallel[T any](ctx context.Context, items []T, fn func(context.Context, T) error) error {
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	var firstErr error
	var errOnce sync.Once

	for _, item := range items {
		if workerCtx.Err() != nil {
			break
		}

		sem <- struct{}{}
		wg.Add(1)
		go func(it T) {
			defer wg.Done()
			defer func() { <-sem }()

			if err := fn(workerCtx, it); err != nil {
				errOnce.Do(func() { firstErr = err })
				cancel()
			}
		}(item)
	}

	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

func jsonUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

func sendBatch(ctx context.Context, rows []map[string]any, label string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	if len(rows) == 0 {
		return nil
	}

	emit := func(batch []map[string]any) error {
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to build arrow record for %s: %w", label, err)
		}

		select {
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		case results <- source.RecordBatchResult{Batch: record}:
		}
		return nil
	}

	if opts.MaxBatchBytes > 0 {
		start := 0
		var accBytes int64
		for i, row := range rows {
			rowBytes := arrowconv.RowBytes(row)
			if i > start && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := emit(rows[start:i]); err != nil {
					return err
				}
				start = i
				accBytes = 0
			}
			accBytes += rowBytes
		}
		return emit(rows[start:])
	}

	return emit(rows)
}
