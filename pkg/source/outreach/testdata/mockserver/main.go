// Command mockserver is a small stand-in for the Outreach API v2, built from the public docs at
// developers.outreach.io, for end-to-end runs of the outreach source without a live account:
//
//	go run ./pkg/source/outreach/testdata/mockserver -addr 127.0.0.1:8089 -page-size 2
//	ingestr ingest --source-uri 'outreach://?client_id=mock-client&client_secret=mock-secret&refresh_token=mock-refresh&base_url=http://127.0.0.1:8089/api/v2&token_url=http://127.0.0.1:8089/oauth/token' ...
package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const jsonAPIContentType = "application/vnd.api+json"

type resource struct {
	id        int
	typ       string
	updatedAt time.Time
	attrs     map[string]any
	rels      map[string]any
}

type mock struct {
	clientID      string
	clientSecret  string
	refreshToken  string
	tokenTTL      time.Duration
	maxPageSize   int
	throttleFirst bool
	revokeEvery   int

	mu        sync.Mutex
	tokens    map[string]time.Time
	issued    int
	requests  int
	throttled map[string]bool
	data      map[string][]resource
}

func main() {
	m := &mock{tokens: map[string]time.Time{}, throttled: map[string]bool{}, data: fixtures()}
	addr := flag.String("addr", "127.0.0.1:8089", "listen address")
	flag.StringVar(&m.clientID, "client-id", "mock-client", "accepted OAuth client_id")
	flag.StringVar(&m.clientSecret, "client-secret", "mock-secret", "accepted OAuth client_secret")
	flag.StringVar(&m.refreshToken, "refresh-token", "mock-refresh", "accepted OAuth refresh_token")
	flag.DurationVar(&m.tokenTTL, "token-ttl", 2*time.Hour, "access token lifetime (expires_in)")
	flag.IntVar(&m.maxPageSize, "page-size", 1000, "cap on records per page, to force pagination on the small dataset")
	flag.BoolVar(&m.throttleFirst, "throttle-first", false, "answer the first request to each collection with 429")
	flag.IntVar(&m.revokeEvery, "revoke-every", 0, "revoke the access token after every N API requests (0 = never)")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth/token", m.token)
	mux.HandleFunc("GET /api/v2/{collection}", m.collection)

	log.Printf("outreach mock listening on http://%s (api: /api/v2, token: /oauth/token)", *addr)
	srv := &http.Server{Addr: *addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		log.Printf("%s %s %d", r.Method, r.URL.RequestURI(), rec.status)
	})
}

func writeJSON(w http.ResponseWriter, status int, contentType string, body any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, id, title, detail string) {
	writeJSON(w, status, jsonAPIContentType, map[string]any{
		"errors": []map[string]any{{"id": id, "title": title, "detail": detail}},
	})
}

// token implements the refresh_token grant of POST /oauth/token.
func (m *mock) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, "application/json", map[string]string{"error": "invalid_request"})
		return
	}
	if r.PostForm.Get("grant_type") != "refresh_token" {
		writeJSON(w, http.StatusBadRequest, "application/json", map[string]string{"error": "unsupported_grant_type"})
		return
	}
	if r.PostForm.Get("client_id") != m.clientID || r.PostForm.Get("client_secret") != m.clientSecret {
		writeJSON(w, http.StatusUnauthorized, "application/json", map[string]string{"error": "invalid_client"})
		return
	}
	if r.PostForm.Get("refresh_token") != m.refreshToken {
		writeJSON(w, http.StatusBadRequest, "application/json", map[string]string{"error": "invalid_grant"})
		return
	}

	m.mu.Lock()
	m.issued++
	token := fmt.Sprintf("mock-access-%d", m.issued)
	m.tokens[token] = time.Now().Add(m.tokenTTL)
	m.mu.Unlock()

	writeJSON(w, http.StatusOK, "application/json", map[string]any{
		"access_token":  token,
		"token_type":    "Bearer",
		"expires_in":    int(m.tokenTTL.Seconds()),
		"refresh_token": m.refreshToken,
		"scope":         "prospects.read accounts.read",
		"created_at":    time.Now().Unix(),
	})
}

func (m *mock) authorize(r *http.Request) bool {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expiry, ok := m.tokens[token]
	if !ok || time.Now().After(expiry) {
		return false
	}
	m.requests++
	if m.revokeEvery > 0 && m.requests%m.revokeEvery == 0 {
		delete(m.tokens, token)
	}
	return true
}

func (m *mock) collection(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("collection")
	items, ok := m.data[name]
	if !ok {
		writeError(w, http.StatusNotFound, "resourceNotFound", "Resource Not Found", fmt.Sprintf("Could not find resource %q.", name))
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), jsonAPIContentType) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupportedMediaType", "Unsupported Media Type", "The Content-Type header must be application/vnd.api+json.")
		return
	}
	if !m.authorize(r) {
		writeError(w, http.StatusUnauthorized, "unauthorized", "Unauthorized", "The access token is invalid or has expired.")
		return
	}

	reset := time.Now().Truncate(time.Hour).Add(time.Hour)
	w.Header().Set("X-RateLimit-Limit", "10000")
	w.Header().Set("X-RateLimit-Remaining", "9999")
	w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))

	m.mu.Lock()
	throttle := m.throttleFirst && !m.throttled[name]
	m.throttled[name] = true
	m.mu.Unlock()
	if throttle {
		retryAt := time.Now().Add(2 * time.Second)
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(retryAt.Unix(), 10))
		w.Header().Set("Retry-After", strconv.FormatInt(retryAt.Unix(), 10))
		writeError(w, http.StatusTooManyRequests, "rateLimitExceeded", "Rate Limit Exceeded",
			fmt.Sprintf("You have exceeded your permitted rate limit of 10,000; please try again at %s.", retryAt.UTC().Format("2006-01-02T15:04:05")))
		return
	}

	q := r.URL.Query()
	size := 50
	if v := q.Get("page[size]"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusUnprocessableEntity, "validationError", "Validation Error", "page[size] must be a positive integer.")
			return
		}
		if n > 1000 {
			writeError(w, http.StatusUnprocessableEntity, "validationError", "Validation Error", "Page limits must not be larger than 1000.")
			return
		}
		size = n
	}
	size = min(size, m.maxPageSize)

	after := 0
	if v := q.Get("page[after]"); v != "" {
		raw, err := base64.RawURLEncoding.DecodeString(v)
		if err == nil {
			after, err = strconv.Atoi(string(raw))
		}
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "validationError", "Validation Error", "Invalid page[after] cursor.")
			return
		}
	}

	from, to := time.Time{}, time.Time{}
	if v := q.Get("filter[updatedAt]"); v != "" {
		var err error
		if from, to, err = parseRange(v); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "invalidFilter", "Invalid Filter", err.Error())
			return
		}
	}

	var page []map[string]any
	more := false
	last := 0
	for _, res := range items {
		if res.id <= after || (!from.IsZero() && res.updatedAt.Before(from)) || (!to.IsZero() && res.updatedAt.After(to)) {
			continue
		}
		if len(page) == size {
			more = true
			break
		}
		page = append(page, render(res))
		last = res.id
	}
	if page == nil {
		page = []map[string]any{}
	}

	self := "http://" + r.Host + r.URL.Path
	firstQ := cloneQuery(q)
	firstQ.Del("page[after]")
	links := map[string]any{"first": self + "?" + firstQ.Encode()}
	if more {
		nextQ := cloneQuery(q)
		nextQ.Set("page[size]", strconv.Itoa(size))
		nextQ.Set("page[after]", base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(last))))
		links["next"] = self + "?" + nextQ.Encode()
	}
	writeJSON(w, http.StatusOK, jsonAPIContentType, map[string]any{"data": page, "links": links})
}

func cloneQuery(q url.Values) url.Values {
	out := url.Values{}
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// parseRange reads the documented range syntax: "<from>..<to>", where either side may be
// neginf/inf and the bounds are inclusive.
func parseRange(v string) (time.Time, time.Time, error) {
	lo, hi, ok := strings.Cut(v, "..")
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("filter[updatedAt] must be a range like 2017-01-01..inf, got %q", v)
	}
	parse := func(s, open string) (time.Time, error) {
		if s == open {
			return time.Time{}, nil
		}
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, nil
			}
		}
		return time.Time{}, fmt.Errorf("invalid date %q in filter[updatedAt]", s)
	}
	from, err := parse(lo, "neginf")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parse(hi, "inf")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return from, to, nil
}

func render(res resource) map[string]any {
	attrs := map[string]any{"updatedAt": stamp(res.updatedAt)}
	for k, v := range res.attrs {
		attrs[k] = v
	}
	return map[string]any{
		"type":          res.typ,
		"id":            res.id,
		"attributes":    attrs,
		"relationships": res.rels,
		"links":         map[string]any{"self": fmt.Sprintf("https://api.outreach.io/api/v2/%ss/%d", res.typ, res.id)},
	}
}

func stamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func one(typ string, id int) map[string]any {
	return map[string]any{"data": map[string]any{"type": typ, "id": id}}
}

func none() map[string]any {
	return map[string]any{"data": nil}
}

func many(collection, filter string, id int) map[string]any {
	return map[string]any{"links": map[string]any{
		"related": fmt.Sprintf("https://api.outreach.io/api/v2/%s?filter[%s][id]=%d", collection, filter, id),
	}}
}

func manyData(typ string, ids ...int) map[string]any {
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]any{"type": typ, "id": id})
	}
	return map[string]any{"data": data}
}

func fixtures() map[string][]resource {
	created := ts("2024-06-01T09:00:00Z")
	data := map[string][]resource{
		"users": {
			{id: 1, typ: "user", updatedAt: ts("2025-01-10T08:00:00Z"), attrs: map[string]any{"firstName": "Ada", "lastName": "Lovelace", "name": "Ada Lovelace", "email": "ada@example.com", "title": "AE", "locked": false, "createdAt": stamp(created)},
				rels: map[string]any{"creator": none(), "updater": none(), "role": one("role", 1), "profile": one("profile", 1), "mailbox": one("mailbox", 1), "teams": manyData("team", 1)}},
			{id: 2, typ: "user", updatedAt: ts("2025-06-01T08:00:00Z"), attrs: map[string]any{"firstName": "Grace", "lastName": "Hopper", "name": "Grace Hopper", "email": "grace@example.com", "title": "SDR", "locked": false, "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "updater": one("user", 1), "role": one("role", 2), "profile": one("profile", 1), "mailbox": one("mailbox", 2), "teams": manyData("team", 1, 2)}},
			{id: 3, typ: "user", updatedAt: ts("2026-02-01T08:00:00Z"), attrs: map[string]any{"firstName": "Linus", "lastName": "Torvalds", "name": "Linus Torvalds", "email": "linus@example.com", "title": "SDR", "locked": true, "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "updater": one("user", 2), "role": one("role", 2), "profile": one("profile", 1), "mailbox": none(), "teams": manyData("team")}},
		},
		"stages": {
			{id: 1, typ: "stage", updatedAt: ts("2025-01-01T00:00:00Z"), attrs: map[string]any{"name": "Cold", "order": 1, "color": "#cccccc", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "updater": none(), "prospects": many("prospects", "stage", 1)}},
			{id: 2, typ: "stage", updatedAt: ts("2025-01-01T00:00:00Z"), attrs: map[string]any{"name": "Engaged", "order": 2, "color": "#3399ff", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "updater": none(), "prospects": many("prospects", "stage", 2)}},
			{id: 3, typ: "stage", updatedAt: ts("2026-03-01T00:00:00Z"), attrs: map[string]any{"name": "Customer", "order": 3, "color": "#33cc33", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "updater": one("user", 2), "prospects": many("prospects", "stage", 3)}},
		},
		"opportunityStages": {
			{id: 1, typ: "opportunityStage", updatedAt: ts("2025-01-01T00:00:00Z"), attrs: map[string]any{"name": "Prospecting", "order": 1, "isClosed": false, "color": "#cccccc", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "opportunities": many("opportunities", "opportunityStage", 1)}},
			{id: 2, typ: "opportunityStage", updatedAt: ts("2025-01-01T00:00:00Z"), attrs: map[string]any{"name": "Negotiation", "order": 2, "isClosed": false, "color": "#ff9900", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "opportunities": many("opportunities", "opportunityStage", 2)}},
			{id: 3, typ: "opportunityStage", updatedAt: ts("2025-09-01T00:00:00Z"), attrs: map[string]any{"name": "Closed Won", "order": 3, "isClosed": true, "color": "#33cc33", "createdAt": stamp(created)}, rels: map[string]any{"creator": one("user", 1), "opportunities": many("opportunities", "opportunityStage", 3)}},
		},
		"accounts": {
			{id: 1, typ: "account", updatedAt: ts("2025-02-01T12:00:00Z"), attrs: map[string]any{"name": "Acme Corporation", "domain": "acme.example", "named": true, "numberOfEmployees": 1200, "buyerIntentScore": 0.82, "tags": []string{"enterprise", "priority"}, "custom1": "EMEA", "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "owner": one("user", 1), "updater": one("user", 2), "prospects": many("prospects", "account", 1), "tasks": many("tasks", "account", 1)}},
			{id: 2, typ: "account", updatedAt: ts("2025-07-15T12:00:00Z"), attrs: map[string]any{"name": "Globex", "domain": "globex.example", "named": true, "numberOfEmployees": 300, "buyerIntentScore": nil, "tags": []string{}, "custom1": nil, "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "owner": one("user", 2), "updater": none(), "prospects": many("prospects", "account", 2), "tasks": many("tasks", "account", 2)}},
			{id: 3, typ: "account", updatedAt: ts("2026-01-20T12:00:00Z"), attrs: map[string]any{"name": "Initech", "domain": "initech.example", "named": true, "numberOfEmployees": 45, "buyerIntentScore": 0.1, "tags": []string{"smb"}, "custom1": "NA", "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 2), "owner": one("user", 2), "updater": one("user", 2), "prospects": many("prospects", "account", 3), "tasks": many("tasks", "account", 3)}},
			{id: 4, typ: "account", updatedAt: ts("2026-05-05T12:00:00Z"), attrs: map[string]any{"name": "Umbrella", "domain": "umbrella.example", "named": true, "numberOfEmployees": 9000, "buyerIntentScore": 0.5, "tags": []string{"enterprise"}, "custom1": "APAC", "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "owner": one("user", 3), "updater": one("user", 1), "prospects": many("prospects", "account", 4), "tasks": many("tasks", "account", 4)}},
		},
		"sequences": {
			{id: 1, typ: "sequence", updatedAt: ts("2025-03-01T10:00:00Z"), attrs: map[string]any{"name": "Outbound Q1", "enabled": true, "locked": false, "sequenceType": "interval", "shareType": "shared", "sequenceStepCount": 3, "deliverCount": 120, "replyCount": 14, "tags": []string{"outbound"}, "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 1), "owner": one("user", 1), "updater": one("user", 1), "ruleset": one("ruleset", 1), "sequenceSteps": manyData("sequenceStep", 1, 2, 3), "sequenceStates": many("sequenceStates", "sequence", 1)}},
			{id: 2, typ: "sequence", updatedAt: ts("2026-04-01T10:00:00Z"), attrs: map[string]any{"name": "Renewals", "enabled": false, "locked": true, "lockedAt": stamp(ts("2026-04-01T10:00:00Z")), "sequenceType": "date", "shareType": "private", "sequenceStepCount": 1, "deliverCount": 4, "replyCount": 1, "tags": []string{}, "createdAt": stamp(created)},
				rels: map[string]any{"creator": one("user", 2), "owner": one("user", 2), "updater": one("user", 2), "ruleset": none(), "sequenceSteps": manyData("sequenceStep", 4), "sequenceStates": many("sequenceStates", "sequence", 2)}},
		},
		"sequenceSteps": {
			{id: 1, typ: "sequenceStep", updatedAt: ts("2025-03-01T10:05:00Z"), attrs: map[string]any{"displayName": "Auto email", "order": 1, "stepType": "auto_email", "interval": 0, "createdAt": stamp(created)}, rels: map[string]any{"sequence": one("sequence", 1), "creator": one("user", 1), "updater": none(), "callPurpose": none(), "taskPriority": one("taskPriority", 1)}},
			{id: 2, typ: "sequenceStep", updatedAt: ts("2025-03-01T10:06:00Z"), attrs: map[string]any{"displayName": "Call", "order": 2, "stepType": "call", "interval": 86400, "createdAt": stamp(created)}, rels: map[string]any{"sequence": one("sequence", 1), "creator": one("user", 1), "updater": none(), "callPurpose": one("callPurpose", 1), "taskPriority": one("taskPriority", 2)}},
			{id: 3, typ: "sequenceStep", updatedAt: ts("2025-11-11T10:07:00Z"), attrs: map[string]any{"displayName": "Manual email", "order": 3, "stepType": "manual_email", "interval": 172800, "taskNote": "Personalize", "createdAt": stamp(created)}, rels: map[string]any{"sequence": one("sequence", 1), "creator": one("user", 1), "updater": one("user", 2), "callPurpose": none(), "taskPriority": one("taskPriority", 1)}},
			{id: 4, typ: "sequenceStep", updatedAt: ts("2026-04-01T10:01:00Z"), attrs: map[string]any{"displayName": "Renewal email", "order": 1, "stepType": "auto_email", "interval": 0, "date": "2026-05-01", "createdAt": stamp(created)}, rels: map[string]any{"sequence": one("sequence", 2), "creator": one("user", 2), "updater": none(), "callPurpose": none(), "taskPriority": one("taskPriority", 1)}},
		},
	}

	prospectNames := []struct{ first, last string }{{"Wile", "Coyote"}, {"Hank", "Scorpio"}, {"Peter", "Gibbons"}, {"Milton", "Waddams"}, {"Jill", "Valentine"}, {"Albert", "Wesker"}, {"Road", "Runner"}}
	for i, n := range prospectNames {
		id := i + 1
		account := one("account", (i%4)+1)
		if id == 5 {
			account = none()
		}
		stage := one("stage", (i%3)+1)
		if id == 6 {
			stage = none()
		}
		attrs := map[string]any{
			"firstName": n.first, "lastName": n.last, "title": "Director", "company": "Example",
			"emails": []string{strings.ToLower(n.first) + "@example.com"},
			"tags":   []string{"imported"}, "openCount": id * 3, "replyCount": id % 2, "custom1": nil,
			"createdAt": stamp(created), "trashedAt": nil,
		}
		updatedAt := ts("2025-01-15T09:00:00Z").AddDate(0, 2*i, 0)
		if id == 7 {
			attrs["trashedAt"] = stamp(updatedAt)
		}
		data["prospects"] = append(data["prospects"], resource{
			id: id, typ: "prospect", updatedAt: updatedAt, attrs: attrs,
			rels: map[string]any{
				"account": account, "owner": one("user", (i%3)+1), "creator": one("user", 1), "updater": one("user", 2),
				"stage": stage, "persona": none(), "emailAddresses": manyData("emailAddress", 100+id),
				"sequenceStates": many("sequenceStates", "prospect", id), "mailings": many("mailings", "prospect", id),
			},
		})
	}

	for i := 1; i <= 3; i++ {
		attrs := map[string]any{"name": fmt.Sprintf("Deal %d", i), "amount": 10000 * i, "amountPrecise": fmt.Sprintf("%d.50", 10000*i), "currencyType": "USD", "closeDate": stamp(ts("2026-09-30T00:00:00Z")), "probability": 25 * i, "createdAt": stamp(created), "trashedAt": nil}
		updatedAt := ts("2025-04-01T00:00:00Z").AddDate(0, 5*(i-1), 0)
		if i == 3 {
			attrs["trashedAt"] = stamp(updatedAt)
		}
		data["opportunities"] = append(data["opportunities"], resource{
			id: i, typ: "opportunity", updatedAt: updatedAt, attrs: attrs,
			rels: map[string]any{"account": one("account", i), "opportunityStage": one("opportunityStage", i), "owner": one("user", 1), "creator": one("user", 1), "updater": none(), "stage": none(), "prospects": many("prospects", "opportunities", i)},
		})
	}

	states := []string{"active", "finished", "paused", "failed", "active"}
	for i, st := range states {
		id := i + 1
		seq, step := 1, (i%3)+1
		if id == 5 {
			seq, step = 2, 4
		}
		data["sequenceStates"] = append(data["sequenceStates"], resource{
			id: id, typ: "sequenceState", updatedAt: ts("2025-03-10T00:00:00Z").AddDate(0, 3*i, 0),
			attrs: map[string]any{"state": st, "stateChangedAt": stamp(ts("2025-03-10T00:00:00Z")), "deliverCount": id, "replyCount": id % 2, "errorReason": nil, "createdAt": stamp(created)},
			rels: map[string]any{
				"prospect": one("prospect", id), "sequence": one("sequence", seq), "sequenceStep": one("sequenceStep", step), "account": one("account", (i%4)+1),
				"mailbox": one("mailbox", 1), "creator": one("user", 1), "opportunity": none(), "batchItemCreator": none(),
				"activeStepMailings": manyData("mailing"), "mailings": many("mailings", "sequenceState", id),
			},
		})
	}

	for i := 1; i <= 6; i++ {
		state := "delivered"
		if i == 6 {
			state = "bounced"
		}
		ss := one("sequenceState", ((i-1)%5)+1)
		if i == 4 {
			ss = none()
		}
		data["mailings"] = append(data["mailings"], resource{
			id: i, typ: "mailing", updatedAt: ts("2025-03-11T00:00:00Z").AddDate(0, 3*(i-1), 0),
			attrs: map[string]any{"subject": fmt.Sprintf("Hello #%d", i), "mailingType": "sequence", "state": state, "openCount": i, "clickCount": i / 2, "deliveredAt": stamp(ts("2025-03-11T00:00:00Z")), "bodyText": "Hi there", "references": []string{}, "messageId": fmt.Sprintf("<m%d@example.com>", i), "createdAt": stamp(created)},
			rels: map[string]any{
				"prospect": one("prospect", ((i-1)%7)+1), "sequence": one("sequence", 1), "sequenceState": ss, "sequenceStep": one("sequenceStep", 1),
				"mailbox": one("mailbox", 1), "user": one("user", 1), "template": none(), "task": none(), "opportunity": none(), "followUpSequence": none(),
				"recipients": manyData("recipient", 200+i), "tasks": manyData("task"),
			},
		})
	}

	outcomes := []string{"Answered", "No Answer", "Voicemail", "Answered"}
	for i, outcome := range outcomes {
		id := i + 1
		data["calls"] = append(data["calls"], resource{
			id: id, typ: "call", updatedAt: ts("2025-05-01T15:00:00Z").AddDate(0, 4*i, 0),
			attrs: map[string]any{"direction": "outbound", "outcome": outcome, "state": "completed", "from": "+15550000001", "to": fmt.Sprintf("+1555000010%d", id), "note": nil, "tags": []string{}, "dialedAt": stamp(ts("2025-05-01T15:00:00Z")), "createdAt": stamp(created)},
			rels: map[string]any{
				"prospect": one("prospect", id), "user": one("user", (i%3)+1), "sequence": one("sequence", 1), "sequenceState": one("sequenceState", id), "sequenceStep": one("sequenceStep", 2),
				"callDisposition": one("callDisposition", 1), "callPurpose": one("callPurpose", 1), "opportunity": none(), "phoneNumber": one("phoneNumber", 300+id), "task": none(),
			},
		})
	}

	for i := 1; i <= 5; i++ {
		subject := one("prospect", i)
		if i == 5 {
			subject = one("account", 2)
		}
		data["tasks"] = append(data["tasks"], resource{
			id: i, typ: "task", updatedAt: ts("2025-02-20T00:00:00Z").AddDate(0, 4*(i-1), 0),
			attrs: map[string]any{"action": "call", "taskType": "manual", "state": map[bool]string{true: "completed", false: "incomplete"}[i%2 == 0], "completed": i%2 == 0, "dueAt": stamp(ts("2026-12-01T00:00:00Z")), "note": nil, "createdAt": stamp(created)},
			rels: map[string]any{
				"subject": subject, "prospect": one("prospect", i), "account": none(), "owner": one("user", 2), "creator": one("user", 1), "completer": none(),
				"sequence": none(), "sequenceState": none(), "sequenceStep": none(), "taskPriority": one("taskPriority", 1), "call": none(), "mailing": none(),
				"opportunity": none(), "template": none(), "sequenceTemplate": none(), "taskPurpose": none(), "taskDisposition": none(), "calls": many("calls", "task", i),
			},
		})
	}

	for _, items := range data {
		sort.Slice(items, func(a, b int) bool { return items[a].id < items[b].id })
	}
	return data
}
