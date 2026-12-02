package omnigraph

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Disposition struct {
	Effects string `json:"effects"`
	Action  string `json:"action"`
}

// APIError is an error response from the server.
type APIError struct {
	Status      int
	Code        string
	Message     string
	Disposition Disposition
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("omnigraph %d %s: %s (effects=%s, action=%s)", e.Status, e.Code, e.Message, e.Disposition.Effects, e.Disposition.Action)
}

// OutcomeUnknownError means a write may or may not have been published.
type OutcomeUnknownError struct{ Cause error }

func (e *OutcomeUnknownError) Error() string {
	return "omnigraph write outcome unknown: " + e.Cause.Error()
}
func (e *OutcomeUnknownError) Unwrap() error { return e.Cause }

func IsOutcomeUnknown(err error) bool {
	var u *OutcomeUnknownError
	return errors.As(err, &u)
}

func IsCode(err error, code string) bool {
	var a *APIError
	return errors.As(err, &a) && a.Code == code
}

func IsStatus(err error, status int) bool {
	var a *APIError
	return errors.As(err, &a) && a.Status == status
}

type Client struct {
	cfg  *Config
	http *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time

	retries int
	backoff time.Duration
}

func NewClient(cfg *Config) *Client {
	return &Client{
		cfg:     cfg,
		http:    &http.Client{Timeout: 0},
		token:   cfg.Token,
		retries: 4,
		backoff: 500 * time.Millisecond,
	}
}

func (c *Client) Config() *Config { return c.cfg }

func (c *Client) bearer(ctx context.Context, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.OAuth == nil {
		return c.token, nil
	}
	if !force && c.token != "" && time.Now().Before(c.expires.Add(-30*time.Second)) {
		return c.token, nil
	}
	o := c.cfg.OAuth
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {o.ClientID}, "client_secret": {o.ClientSecret}}
	if o.Scope != "" {
		form.Set("scope", o.Scope)
	}
	if o.Audience != "" {
		form.Set("audience", o.Audience)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 25 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("omnigraph token exchange failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("omnigraph token exchange failed: HTTP %d", resp.StatusCode)
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" || tr.ExpiresIn <= 0 {
		return "", fmt.Errorf("omnigraph token exchange returned no access_token with a positive expires_in")
	}
	c.token = tr.AccessToken
	c.expires = time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second)
	return c.token, nil
}

type request struct {
	method string
	path   string // below /graphs/{graph}
	query  url.Values
	body   []byte
	ctype  string
}

func (c *Client) graphPath(p string) string {
	return c.cfg.BaseURL + "/graphs/" + url.PathEscape(c.cfg.Graph) + p
}

// send performs one HTTP exchange. A 401 re-acquires the credential once;
// that is safe for writes because a 401 happens before any effect.
func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		tok, err := c.bearer(ctx, attempt > 0)
		if err != nil {
			return nil, err
		}
		u := c.graphPath(r.path)
		if len(r.query) > 0 {
			u += "?" + r.query.Encode()
		}
		var rd io.Reader
		if r.body != nil {
			rd = bytes.NewReader(r.body)
		}
		req, err := http.NewRequestWithContext(ctx, r.method, u, rd)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Omnigraph-Http-Api", APIContract)
		if c.cfg.Actor != "" {
			req.Header.Set("Omnigraph-If-Actor", c.cfg.Actor)
		}
		if r.ctype != "" {
			req.Header.Set("Content-Type", r.ctype)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && c.cfg.OAuth != nil && attempt == 0 {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			continue
		}
		return resp, nil
	}
}

func decodeError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	e := &APIError{Status: resp.StatusCode, Message: strings.TrimSpace(string(body))}
	var parsed struct {
		Error       string          `json:"error"`
		Code        string          `json:"code"`
		Disposition Disposition     `json:"disposition"`
		KeyConflict json.RawMessage `json:"key_conflict"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error != "" {
		e.Message, e.Code, e.Disposition = parsed.Error, parsed.Code, parsed.Disposition
		if len(parsed.KeyConflict) > 0 && string(parsed.KeyConflict) != "null" {
			e.Code = "key_conflict"
		}
	}
	if after := resp.Header.Get("Retry-After"); after != "" {
		if s, err := strconv.Atoi(after); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
	}
	return e
}

func retryDelay(e *APIError, def time.Duration) time.Duration {
	if e.RetryAfter > 0 {
		return e.RetryAfter
	}
	return def
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// readJSON runs an idempotent request, retrying throttling, gateway errors and
// transport failures.
func (c *Client) readJSON(ctx context.Context, r request, out any) error {
	var last error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			d := c.backoff << (attempt - 1)
			var ae *APIError
			if errors.As(last, &ae) {
				d = retryDelay(ae, d)
			}
			if err := sleep(ctx, d); err != nil {
				return err
			}
		}
		resp, err := c.send(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			last = err
			continue
		}
		if resp.StatusCode >= 300 {
			ae := decodeError(resp).(*APIError)
			if retryableStatus(ae.Status) {
				last = ae
				continue
			}
			return ae
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			last = err
			continue
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(body, out)
	}
	return fmt.Errorf("omnigraph read failed after %d attempts: %w", c.retries+1, last)
}

func retryableStatus(s int) bool {
	return s == http.StatusTooManyRequests || s == http.StatusBadGateway || s == http.StatusServiceUnavailable || s == http.StatusGatewayTimeout
}

// writeJSON runs an effectful request once per call. Only a refusal that the
// server states had no effects and asks to retry (429) is retried here; any
// other failure that may have published is returned as OutcomeUnknownError so
// that the caller reconciles against the graph before writing again.
func (c *Client) writeJSON(ctx context.Context, r request, out any) error {
	var last error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			d := c.backoff << (attempt - 1)
			var ae *APIError
			if errors.As(last, &ae) {
				d = retryDelay(ae, d)
			}
			if err := sleep(ctx, d); err != nil {
				return err
			}
		}
		resp, err := c.send(ctx, r)
		if err != nil {
			if ctx.Err() != nil {
				return &OutcomeUnknownError{Cause: ctx.Err()}
			}
			return &OutcomeUnknownError{Cause: err}
		}
		if resp.StatusCode >= 300 {
			ae := decodeError(resp).(*APIError)
			if ae.Status == http.StatusTooManyRequests && ae.Disposition.Effects == "none" || ae.Status == http.StatusTooManyRequests && ae.Disposition.Effects == "" {
				last = ae
				continue
			}
			if ae.Disposition.Effects == "unknown" || ae.Disposition.Effects == "partial" || ae.Code == "outcome_unknown" ||
				(ae.Disposition.Effects == "" && ae.Status >= 500) || ae.Status == http.StatusBadGateway || ae.Status == http.StatusGatewayTimeout {
				return &OutcomeUnknownError{Cause: ae}
			}
			return ae
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			return &OutcomeUnknownError{Cause: err}
		}
		if out == nil {
			return nil
		}
		if err := json.Unmarshal(body, out); err != nil {
			return &OutcomeUnknownError{Cause: err}
		}
		return nil
	}
	return fmt.Errorf("omnigraph write throttled after %d attempts: %w", c.retries+1, last)
}

type Commit struct {
	ID             string `json:"graph_commit_id"`
	ManifestVer    int64  `json:"graph_manifest_version"`
	ParentID       string `json:"parent_commit_id"`
	ActorID        string `json:"actor_id"`
	CreatedAtMicro int64  `json:"created_at"`
}

type LoadResult struct {
	Branch       string  `json:"branch"`
	Commit       *Commit `json:"commit"`
	TotalEntries int     `json:"total_entities"`
}

func (c *Client) Schema(ctx context.Context) (*Schema, error) {
	var out struct {
		Source string `json:"schema_source"`
	}
	if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/schema"}, &out); err != nil {
		return nil, err
	}
	return ParseSchema(out.Source)
}

type SnapshotDataset struct {
	Name        string `json:"name"`
	TableKey    string `json:"table_key"`
	EntityCount int64  `json:"entity_count"`
}

// EntityCounts returns the entity count of each node and edge type on a branch.
func (c *Client) EntityCounts(ctx context.Context, branch string) (map[string]int64, error) {
	var out struct {
		Datasets []map[string]any `json:"datasets"`
	}
	q := url.Values{"branch": {branch}}
	if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/snapshot", query: q}, &out); err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	for _, d := range out.Datasets {
		var name string
		for _, k := range []string{"type_name", "name", "table_key", "path"} {
			if s, ok := d[k].(string); ok && s != "" {
				name = s
				break
			}
		}
		n, _ := d["entity_count"].(float64)
		counts[name] = int64(n)
	}
	return counts, nil
}

func (c *Client) Load(ctx context.Context, branch, from, mode string, ndjson []byte) (*LoadResult, error) {
	q := url.Values{"branch": {branch}, "mode": {mode}}
	if from != "" {
		q.Set("from", from)
	}
	var out LoadResult
	err := c.writeJSON(ctx, request{method: http.MethodPost, path: "/load/ndjson", query: q, body: ndjson, ctype: "application/x-ndjson"}, &out)
	return &out, err
}

type ReadResult struct {
	Columns  []string          `json:"columns"`
	Rows     []json.RawMessage `json:"rows"`
	CommitID string            `json:"graph_commit_id"`
}

func (c *Client) Query(ctx context.Context, gq string, params map[string]any, branch, snapshot string) (*ReadResult, error) {
	body := map[string]any{"query": gq}
	if params != nil {
		body["params"] = params
	}
	if snapshot != "" {
		body["snapshot"] = snapshot
	} else if branch != "" {
		body["branch"] = branch
	}
	b, _ := json.Marshal(body)
	var out ReadResult
	if err := c.readJSON(ctx, request{method: http.MethodPost, path: "/query", body: b, ctype: "application/json"}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Head(ctx context.Context, branch string) (string, error) {
	var out struct {
		Commits []Commit `json:"commits"`
	}
	q := url.Values{"branch": {branch}, "limit": {"1"}}
	if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/commits", query: q}, &out); err != nil {
		return "", err
	}
	if len(out.Commits) == 0 {
		return "", nil
	}
	return out.Commits[0].ID, nil
}

// CommitsSince lists commits on a branch newer than stop, oldest first. It
// reports false when stop is not in the first max commits.
func (c *Client) CommitsSince(ctx context.Context, branch, stop string, max int) ([]Commit, bool, error) {
	var out struct {
		Commits []Commit `json:"commits"`
	}
	q := url.Values{"branch": {branch}, "limit": {strconv.Itoa(max)}}
	if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/commits", query: q}, &out); err != nil {
		return nil, false, err
	}
	var newer []Commit
	found := stop == ""
	for _, cm := range out.Commits {
		if cm.ID == stop {
			found = true
			break
		}
		newer = append(newer, cm)
	}
	for i, j := 0, len(newer)-1; i < j; i, j = i+1, j-1 {
		newer[i], newer[j] = newer[j], newer[i]
	}
	return newer, found, nil
}

type EntityChange struct {
	Kind string `json:"kind"`
	Type struct {
		Name string `json:"name"`
	} `json:"type"`
	ID    string `json:"id"`
	Op    string `json:"op"`
	After *struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Endpoints  *struct {
			Src string `json:"src"`
			Dst string `json:"dst"`
		} `json:"endpoints"`
	} `json:"after"`
}

// CommitChanges returns every entity change one commit made.
func (c *Client) CommitChanges(ctx context.Context, commitID string) ([]EntityChange, error) {
	var all []EntityChange
	token := ""
	for {
		q := url.Values{"limit": {"8192"}}
		if token != "" {
			q.Set("page_token", token)
		}
		var out struct {
			Changes []EntityChange `json:"changes"`
			Next    string         `json:"next_page_token"`
		}
		if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/commits/" + url.PathEscape(commitID) + "/changes", query: q}, &out); err != nil {
			return nil, err
		}
		all = append(all, out.Changes...)
		if out.Next == "" {
			return all, nil
		}
		token = out.Next
	}
}

func (c *Client) CreateBranch(ctx context.Context, name, from, fromCommit string) (string, error) {
	body := map[string]any{"name": name}
	if fromCommit != "" {
		body["from_commit"] = fromCommit
	} else if from != "" {
		body["from"] = from
	}
	b, _ := json.Marshal(body)
	var out struct {
		FromCommit string `json:"from_commit_id"`
	}
	err := c.writeJSON(ctx, request{method: http.MethodPost, path: "/branches", body: b, ctype: "application/json"}, &out)
	return out.FromCommit, err
}

func (c *Client) BranchExists(ctx context.Context, name string) (bool, error) {
	var out struct {
		Branches []json.RawMessage `json:"branches"`
	}
	if err := c.readJSON(ctx, request{method: http.MethodGet, path: "/branches"}, &out); err != nil {
		return false, err
	}
	for _, raw := range out.Branches {
		var s string
		if json.Unmarshal(raw, &s) == nil && s == name {
			return true, nil
		}
		var o struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &o) == nil && o.Name == name {
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) MergeBranch(ctx context.Context, source, target string) error {
	b, _ := json.Marshal(map[string]any{"source": source, "target": target})
	return c.writeJSON(ctx, request{method: http.MethodPost, path: "/branches/merge", body: b, ctype: "application/json"}, nil)
}

func (c *Client) DeleteBranch(ctx context.Context, name string) error {
	err := c.writeJSON(ctx, request{method: http.MethodDelete, path: "/branches/" + url.PathEscape(name)}, nil)
	if IsStatus(err, http.StatusNotFound) {
		return nil
	}
	return err
}

// Export streams a branch's entities as NDJSON lines. The caller must close
// the returned reader.
func (c *Client) Export(ctx context.Context, branch string, types []string) (io.ReadCloser, error) {
	b, _ := json.Marshal(map[string]any{"branch": branch, "type_names": types})
	var last error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			if err := sleep(ctx, c.backoff<<(attempt-1)); err != nil {
				return nil, err
			}
		}
		resp, err := c.send(ctx, request{method: http.MethodPost, path: "/export", body: b, ctype: "application/json"})
		if err != nil {
			last = err
			continue
		}
		if resp.StatusCode >= 300 {
			ae := decodeError(resp).(*APIError)
			if retryableStatus(ae.Status) {
				last = ae
				continue
			}
			return nil, ae
		}
		return resp.Body, nil
	}
	return nil, fmt.Errorf("omnigraph export failed after %d attempts: %w", c.retries+1, last)
}
