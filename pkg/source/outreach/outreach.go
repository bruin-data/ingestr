package outreach

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/golang-jwt/jwt/v5"
	"resty.dev/v3"
)

const (
	defaultBaseURL     = "https://api.outreach.io/api/v2"
	defaultTokenURL    = "https://api.outreach.io/oauth/token"
	defaultS2SURL      = "https://api.outreach.io/api/app/installs/%s/actions/accessToken"
	jsonAPIContentType = "application/vnd.api+json"

	// Outreach allows 10,000 requests per hour per user; 80% of that is 8,000/3,600 ≈ 2.22 req/s.
	rateLimit      = 10000 * 0.8 / 3600
	rateLimitBurst = 5

	maxPageSize = 1000

	retryCount       = 5
	defaultRetryWait = time.Second
	// The limit window is an hour, so a 429 can ask to wait almost that long.
	maxRateLimitWait = 65 * time.Minute
	// Outreach issues one access token per user every 60 seconds; a 429 without reset headers waits that long.
	defaultRateLimitWait = time.Minute
	retryAfterHeader     = "X-Ingestr-Retry-After"

	defaultTokenTTL  = 2 * time.Hour
	s2sTokenTTL      = time.Hour
	tokenRefreshSkew = 5 * time.Minute

	incrementalKey = "updatedAt"
)

var tableEndpoints = map[string]string{
	"accounts":           "/accounts",
	"calls":              "/calls",
	"mailings":           "/mailings",
	"opportunities":      "/opportunities",
	"opportunity_stages": "/opportunityStages",
	"prospects":          "/prospects",
	"sequence_states":    "/sequenceStates",
	"sequence_steps":     "/sequenceSteps",
	"sequences":          "/sequences",
	"stages":             "/stages",
	"tasks":              "/tasks",
	"users":              "/users",
}

// S2S tokens don't cover these endpoints: they're missing from the S2S scopes and the spec allows only OAuth.
var oauthOnlyTables = map[string]bool{
	"opportunity_stages": true,
	"sequence_steps":     true,
	"stages":             true,
}

var supportedTables = []string{
	"accounts",
	"calls",
	"mailings",
	"opportunities",
	"opportunity_stages",
	"prospects",
	"sequence_states",
	"sequence_steps",
	"sequences",
	"stages",
	"tasks",
	"users",
}

type OutreachSource struct {
	tokens        *tokenSource
	client        *httpclient.Client
	retryWait     time.Duration
	rateLimitWait time.Duration
}

func NewOutreachSource() *OutreachSource {
	return &OutreachSource{retryWait: defaultRetryWait, rateLimitWait: defaultRateLimitWait}
}

func (s *OutreachSource) HandlesIncrementality() bool {
	return true
}

func (s *OutreachSource) Schemes() []string {
	return []string{"outreach"}
}

func (s *OutreachSource) Connect(ctx context.Context, uri string) error {
	creds, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.tokens = &tokenSource{
		client:       s.newHTTPClient(httpclient.WithAllowNonIdempotentRetry()),
		tokenURL:     creds.tokenURL,
		clientID:     creds.clientID,
		clientSecret: creds.clientSecret,
		refreshToken: creds.refreshToken,
		accessToken:  creds.accessToken,
		s2sAppID:     creds.s2sAppID,
		privateKey:   creds.privateKey,
	}
	if _, err := s.tokens.get(ctx); err != nil {
		return fmt.Errorf("failed to obtain outreach access token: %w", err)
	}

	s.client = s.newHTTPClient(
		httpclient.WithBaseURL(creds.baseURL),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithHeader("Accept", jsonAPIContentType),
		httpclient.WithHeader("Content-Type", jsonAPIContentType),
	)

	config.Debug("[OUTREACH] Connected successfully (base_url=%s, refresh=%t)", creds.baseURL, s.tokens.canRefresh())
	return nil
}

func (s *OutreachSource) newHTTPClient(opts ...httpclient.Option) *httpclient.Client {
	base := []httpclient.Option{
		httpclient.WithTimeout(60 * time.Second),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithRetry(retryCount, s.retryWait, maxRateLimitWait),
		httpclient.WithRetryStrategy(s.retryStrategy),
	}
	client := httpclient.New(append(base, opts...)...)
	client.Resty().AddResponseMiddleware(moveRetryAfter)
	return client
}

func (s *OutreachSource) Close(ctx context.Context) error {
	var closeErr error
	if s.client != nil {
		closeErr = s.client.Close()
	}
	if s.tokens != nil && s.tokens.client != nil {
		if err := s.tokens.client.Close(); err != nil && closeErr == nil {
			closeErr = err
		}
	}
	return closeErr
}

type outreachCredentials struct {
	accessToken  string
	clientID     string
	clientSecret string
	refreshToken string
	s2sAppID     string
	privateKey   *rsa.PrivateKey
	baseURL      string
	tokenURL     string
}

func parseURI(uri string) (*outreachCredentials, error) {
	if !strings.HasPrefix(uri, "outreach://") {
		return nil, fmt.Errorf("invalid outreach URI: must start with outreach://")
	}

	rest := strings.TrimPrefix(strings.TrimPrefix(uri, "outreach://"), "?")
	values, err := url.ParseQuery(rest)
	if err != nil {
		return nil, fmt.Errorf("failed to parse outreach URI query: %w", err)
	}

	creds := &outreachCredentials{
		accessToken:  values.Get("access_token"),
		clientID:     values.Get("client_id"),
		clientSecret: values.Get("client_secret"),
		refreshToken: values.Get("refresh_token"),
		baseURL:      values.Get("base_url"),
		tokenURL:     values.Get("token_url"),
	}

	hasRefresh := creds.clientID != "" || creds.clientSecret != "" || creds.refreshToken != ""
	if hasRefresh && (creds.clientID == "" || creds.clientSecret == "" || creds.refreshToken == "") {
		return nil, fmt.Errorf("outreach requires client_id, client_secret and refresh_token together")
	}

	installID, privateKey := values.Get("install_id"), values.Get("private_key")
	creds.s2sAppID = values.Get("s2s_app_id")
	hasS2S := creds.s2sAppID != "" || installID != "" || privateKey != ""
	if hasS2S && (creds.s2sAppID == "" || installID == "" || privateKey == "") {
		return nil, fmt.Errorf("outreach requires s2s_app_id, install_id and private_key together")
	}
	if hasS2S && (hasRefresh || creds.accessToken != "") {
		return nil, fmt.Errorf("outreach accepts either S2S credentials (s2s_app_id, install_id, private_key) or OAuth credentials, not both")
	}
	if creds.accessToken == "" && !hasRefresh && !hasS2S {
		return nil, fmt.Errorf("outreach requires access_token, client_id + client_secret + refresh_token, or s2s_app_id + install_id + private_key")
	}
	if hasS2S {
		key, err := parsePrivateKey(privateKey)
		if err != nil {
			return nil, err
		}
		creds.privateKey = key
	}

	if creds.baseURL == "" {
		creds.baseURL = defaultBaseURL
	}
	if creds.tokenURL == "" {
		creds.tokenURL = defaultTokenURL
		if hasS2S {
			creds.tokenURL = fmt.Sprintf(defaultS2SURL, url.PathEscape(installID))
		}
	}
	if err := validateHTTPURL("base_url", creds.baseURL); err != nil {
		return nil, err
	}
	if err := validateHTTPURL("token_url", creds.tokenURL); err != nil {
		return nil, err
	}
	creds.baseURL = strings.TrimRight(creds.baseURL, "/")

	return creds, nil
}

// parsePrivateKey reads a base64-encoded PEM RSA key. An unescaped "+" in the URI query decodes
// to a space, so spaces are turned back into "+".
func parsePrivateKey(b64 string) (*rsa.PrivateKey, error) {
	pem, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(strings.TrimSpace(b64), " ", "+"))
	if err != nil {
		return nil, fmt.Errorf("invalid outreach private_key: must be a base64-encoded PEM: %w", err)
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM(pem)
	if err != nil {
		return nil, fmt.Errorf("invalid outreach private_key: %w", err)
	}
	return key, nil
}

func validateHTTPURL(param, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid outreach %s %q: must be an absolute http(s) URL", param, raw)
	}
	return nil
}

// tokenSource hands out the current access token, refreshing it shortly before it expires or
// after the API rejects it. A token passed as access_token has no known expiry. With S2S
// credentials it mints a new token from the private key instead of refreshing one.
type tokenSource struct {
	mu           sync.Mutex
	client       *httpclient.Client
	tokenURL     string
	clientID     string
	clientSecret string
	refreshToken string
	accessToken  string
	expiry       time.Time
	s2sAppID     string
	privateKey   *rsa.PrivateKey
}

func (t *tokenSource) canRefresh() bool {
	return t.refreshToken != "" || t.privateKey != nil
}

func (t *tokenSource) isS2S() bool {
	return t.privateKey != nil
}

func (t *tokenSource) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.accessToken != "" && (t.expiry.IsZero() || time.Until(t.expiry) > tokenRefreshSkew) {
		return t.accessToken, nil
	}
	if !t.canRefresh() {
		return "", fmt.Errorf("outreach access token expired and no refresh_token was provided")
	}
	return t.refreshLocked(ctx)
}

// invalidate drops a token the API rejected so the next get refreshes it, unless another caller
// already replaced it. It reports whether retrying with a new token can help.
func (t *tokenSource) invalidate(stale string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !t.canRefresh() {
		return false
	}
	if t.accessToken == stale {
		t.accessToken = ""
	}
	return true
}

func (t *tokenSource) refreshLocked(ctx context.Context) (string, error) {
	request := t.requestOAuthToken
	if t.isS2S() {
		request = t.requestS2SToken
	}
	token, ttl, err := request(ctx)
	if err != nil {
		return "", err
	}
	t.accessToken = token
	t.expiry = time.Now().Add(ttl)
	config.Debug("[OUTREACH] Refreshed access token, expires in %s", ttl)
	return token, nil
}

// requestS2SToken signs an app token with the private key and exchanges it for an S2S token,
// which Outreach issues for one hour with no refresh token.
func (t *tokenSource) requestS2SToken(ctx context.Context) (string, time.Duration, error) {
	now := time.Now()
	appToken, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.RegisteredClaims{
		Issuer:    t.s2sAppID,
		IssuedAt:  jwt.NewNumericDate(now),
		ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	}).SignedString(t.privateKey)
	if err != nil {
		return "", 0, fmt.Errorf("failed to sign outreach S2S app token: %w", err)
	}

	resp, err := t.client.R(ctx).
		SetHeader("Authorization", "Bearer "+appToken).
		Post(t.tokenURL)
	if err != nil {
		return "", 0, fmt.Errorf("failed to request outreach S2S token: %w", err)
	}
	if !resp.IsSuccess() {
		return "", 0, fmt.Errorf("outreach S2S token endpoint returned status %d: %s", resp.StatusCode(), resp.String())
	}

	var body struct {
		Data struct {
			Meta struct {
				AccessToken string `json:"accessToken"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := json.Unmarshal(resp.Body(), &body); err != nil {
		return "", 0, fmt.Errorf("failed to parse outreach S2S token response: %w", err)
	}
	if body.Data.Meta.AccessToken == "" {
		return "", 0, fmt.Errorf("data.meta.accessToken missing in outreach S2S token response")
	}
	return body.Data.Meta.AccessToken, s2sTokenTTL, nil
}

func (t *tokenSource) requestOAuthToken(ctx context.Context) (string, time.Duration, error) {
	resp, err := t.client.R(ctx).
		SetFormData(map[string]string{
			"client_id":     t.clientID,
			"client_secret": t.clientSecret,
			"grant_type":    "refresh_token",
			"refresh_token": t.refreshToken,
		}).
		Post(t.tokenURL)
	if err != nil {
		return "", 0, fmt.Errorf("failed to request outreach access token: %w", err)
	}
	if !resp.IsSuccess() {
		return "", 0, fmt.Errorf("outreach token endpoint returned status %d: %s", resp.StatusCode(), resp.String())
	}

	var body struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(resp.Body(), &body); err != nil {
		return "", 0, fmt.Errorf("failed to parse outreach token response: %w", err)
	}
	if body.AccessToken == "" {
		return "", 0, fmt.Errorf("access_token missing in outreach token response")
	}

	ttl := time.Duration(body.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = defaultTokenTTL
	}
	// The token response carries a refresh_token too; keep the newest in case Outreach rotates it.
	if body.RefreshToken != "" {
		t.refreshToken = body.RefreshToken
	}
	return body.AccessToken, ttl, nil
}

// moveRetryAfter hides Retry-After from resty, which would otherwise wait it out unclamped and
// read an epoch X-RateLimit-Reset alias as a number of seconds.
func moveRetryAfter(_ *resty.Client, resp *resty.Response) error {
	h := resp.Header()
	if v := h.Get("Retry-After"); v != "" {
		h.Del("Retry-After")
		h.Set(retryAfterHeader, v)
	}
	return nil
}

func (s *OutreachSource) retryStrategy(resp *httpclient.Response, _ error) (time.Duration, error) {
	if resp != nil && resp.StatusCode() == http.StatusTooManyRequests {
		wait, ok := rateLimitWait(resp.Header(), time.Now())
		if !ok {
			wait = s.rateLimitWait
		}
		wait = min(max(wait, s.retryWait), maxRateLimitWait)
		output.Warnf("\nWarning: Outreach rate limit exceeded, waiting %v before retrying\n", wait.Round(time.Second))
		return wait, nil
	}
	attempt := 1
	if resp != nil && resp.Attempt() > 0 {
		attempt = resp.Attempt()
	}
	return s.retryWait << (attempt - 1), nil
}

// rateLimitWait reads when the limit resets. Outreach doesn't document the format of
// X-RateLimit-Reset, so accept seconds to wait, epoch seconds or milliseconds, and timestamps.
func rateLimitWait(h http.Header, now time.Time) (time.Duration, bool) {
	for _, name := range []string{"X-RateLimit-Reset", retryAfterHeader} {
		if wait, ok := parseResetValue(h.Get(name), now); ok {
			return wait, true
		}
	}
	return 0, false
}

func parseResetValue(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseFloat(v, 64); err == nil {
		switch {
		case n >= 1e12:
			return time.UnixMilli(int64(n)).Sub(now), true
		case n >= 1e9:
			return time.Unix(int64(n), 0).Sub(now) + time.Second, true
		default:
			return time.Duration(n * float64(time.Second)), true
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t.Sub(now), true
	}
	if t, err := http.ParseTime(v); err == nil {
		return t.Sub(now), true
	}
	// The documented 429 message says "please try again at 2017-01-01T00:00:00", without a zone.
	if t, err := time.Parse("2006-01-02T15:04:05", v); err == nil {
		return t.Sub(now), true
	}
	return 0, false
}

func isValidTable(table string) bool {
	_, ok := tableEndpoints[table]
	return ok
}

func (s *OutreachSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	tableName := req.Name
	if !isValidTable(tableName) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", tableName, strings.Join(supportedTables, ", "))
	}
	if oauthOnlyTables[tableName] && s.tokens != nil && s.tokens.isS2S() {
		return nil, fmt.Errorf("outreach table %s is not available with S2S credentials; use OAuth credentials (client_id, client_secret, refresh_token) or access_token", tableName)
	}

	return &source.DynamicSourceTable{
		TableName:           tableName,
		TablePrimaryKeys:    []string{"id"},
		TableIncrementalKey: incrementalKey,
		TableStrategy:       config.StrategyMerge,
		KnownSchema:         false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("outreach source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, tableName, opts)
		},
	}, nil
}

func (s *OutreachSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)
		config.Debug("[OUTREACH] reading %s", table)
		if err := s.paginateAndSend(ctx, table, tableEndpoints[table], opts, results); err != nil {
			select {
			case results <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
		}
	}()

	return results, nil
}

type jsonAPIPage struct {
	Data  []map[string]any `json:"data"`
	Links struct {
		Next string `json:"next"`
	} `json:"links"`
}

func (s *OutreachSource) paginateAndSend(ctx context.Context, table, path string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	query := url.Values{}
	query.Set("page[size]", strconv.Itoa(maxPageSize))
	query.Set("count", "false")
	if filter := updatedAtFilter(opts.IntervalStart, opts.IntervalEnd); filter != "" {
		query.Set("filter[updatedAt]", filter)
	}

	total := 0
	var batch []map[string]any
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to build arrow record for %s: %w", table, err)
		}
		select {
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		case results <- source.RecordBatchResult{Batch: record}:
		}
		total += len(batch)
		config.Debug("[OUTREACH] %s: sent %d records (total: %d)", table, len(batch), total)
		batch = nil
		accBytes = 0
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		page, err := s.getPage(ctx, path, query)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", table, err)
		}

		for _, resource := range page.Data {
			row := toRow(resource)
			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(row)
				if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						return err
					}
				}
				accBytes += rowBytes
			}
			batch = append(batch, row)
		}
		if err := flush(); err != nil {
			return err
		}

		if page.Links.Next == "" || len(page.Data) == 0 {
			break
		}
		// Only the query of links.next is replayed, so requests and the bearer token stay on base_url.
		next, err := url.Parse(page.Links.Next)
		if err != nil {
			return fmt.Errorf("invalid links.next for %s: %w", table, err)
		}
		query = next.Query()
	}

	config.Debug("[OUTREACH] finished reading %s: %d total records", table, total)
	return nil
}

func (s *OutreachSource) getPage(ctx context.Context, path string, query url.Values) (*jsonAPIPage, error) {
	refreshed := false
	for {
		token, err := s.tokens.get(ctx)
		if err != nil {
			return nil, err
		}

		resp, err := s.client.R(ctx).
			SetHeader("Authorization", "Bearer "+token).
			SetQueryParamValues(query).
			Get(path)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode() == http.StatusUnauthorized && !refreshed && s.tokens.invalidate(token) {
			config.Debug("[OUTREACH] %s returned 401, refreshing the access token", path)
			refreshed = true
			continue
		}
		if !resp.IsSuccess() {
			return nil, fmt.Errorf("outreach %s returned status %d: %s", path, resp.StatusCode(), resp.String())
		}

		var page jsonAPIPage
		if err := jsonUseNumber(resp.Body(), &page); err != nil {
			return nil, fmt.Errorf("failed to parse %s response: %w", path, err)
		}
		return &page, nil
	}
}

// updatedAtFilter builds Outreach's inclusive range filter. The end is rounded up to the next second
// so sub-second updates at the boundary aren't dropped.
func updatedAtFilter(start, end *time.Time) string {
	if start == nil && end == nil {
		return ""
	}
	lo, hi := "neginf", "inf"
	if start != nil {
		lo = start.UTC().Truncate(time.Second).Format(time.RFC3339)
	}
	if end != nil {
		e := end.UTC()
		if t := e.Truncate(time.Second); !t.Equal(e) {
			e = t.Add(time.Second)
		}
		hi = e.Format(time.RFC3339)
	}
	return lo + ".." + hi
}

// toRow unwraps a JSON:API resource: attributes become columns, relationships stay JSON, and
// each to-one relationship's id is lifted to <name>Id.
func toRow(resource map[string]any) map[string]any {
	row := make(map[string]any)
	if attrs, ok := resource["attributes"].(map[string]any); ok {
		for k, v := range attrs {
			row[k] = v
		}
	}
	row["id"] = resource["id"]
	row["type"] = resource["type"]

	rels, ok := resource["relationships"].(map[string]any)
	if !ok {
		return row
	}
	row["relationships"] = rels
	for name, rel := range rels {
		relMap, ok := rel.(map[string]any)
		if !ok {
			continue
		}
		data, ok := relMap["data"]
		if !ok {
			continue
		}
		col := name + "Id"
		if _, exists := row[col]; exists {
			continue
		}
		switch d := data.(type) {
		case nil:
			row[col] = nil
		case map[string]any:
			row[col] = d["id"]
		}
	}
	return row
}

func jsonUseNumber(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}
