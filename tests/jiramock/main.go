// Command jiramock serves a fixed Jira Cloud dataset over the platform REST v3 and Jira Software Agile
// endpoints that the jira source reads, so `ingestr ingest` can run end to end without a live site.
// Response shapes follow Atlassian's published API docs. See README.md for usage.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	email           = "bot@example.com"
	apiToken        = "mock-token"
	worklogPageSize = 1000
	agileMaxResults = 50
	worklogCount    = 2300
)

var (
	base       = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jiraLayout = "2006-01-02T15:04:05.000-0700"
)

type change struct {
	id      int64
	updated time.Time
}

type dataset struct {
	updated []change
	deleted []change
	boards  []map[string]any
	sprints map[int][]map[string]any
	issues  []map[string]any
}

func newDataset(withDeletes bool) *dataset {
	d := &dataset{sprints: map[int][]map[string]any{}}

	// One worklog change every hour from 2026-01-01; worklogs 1..5 are deleted on 2026-04-01.
	for i := range worklogCount {
		d.updated = append(d.updated, change{id: int64(10000 + i), updated: base.Add(time.Duration(i) * time.Hour)})
	}
	if withDeletes {
		for i := range 5 {
			d.deleted = append(d.deleted, change{id: int64(10000 + i), updated: time.Date(2026, 4, 1, 0, i, 0, 0, time.UTC)})
		}
		// Deleted worklogs no longer show up as updated.
		d.updated = d.updated[5:]
	}

	for _, b := range []struct {
		id  int
		typ string
	}{{1, "scrum"}, {2, "scrum"}, {3, "kanban"}, {4, "simple"}} {
		d.boards = append(d.boards, map[string]any{
			"id":   b.id,
			"self": fmt.Sprintf("https://mock.atlassian.net/rest/agile/1.0/board/%d", b.id),
			"name": fmt.Sprintf("ENG %s board %d", b.typ, b.id),
			"type": b.typ,
			"location": map[string]any{
				"projectId": 10000, "projectKey": "ENG", "projectName": "Engineering",
				"projectTypeKey": "software", "displayName": "Engineering (ENG)", "name": "Engineering (ENG)",
			},
		})
	}
	// Board 1 has 60 sprints (two Agile pages); sprint 60 also shows up on board 2.
	for i := 1; i <= 60; i++ {
		d.sprints[1] = append(d.sprints[1], sprint(i, 1, base.AddDate(0, 0, 14*(i-60))))
	}
	d.sprints[2] = []map[string]any{sprint(101, 2, base), d.sprints[1][59]}

	for i := 1; i <= 4; i++ {
		fields := map[string]any{
			"summary":           fmt.Sprintf("Issue %d", i),
			"updated":           base.Add(time.Duration(i) * time.Hour).Format(jiraLayout),
			"issuetype":         map[string]any{"id": "10001", "name": "Story", "hierarchyLevel": 0},
			"customfield_10020": []map[string]any{{"id": 60, "name": "ENG Sprint 60", "state": "active", "boardId": 1}},
			"customfield_10014": nil,
		}
		switch i {
		case 1:
			fields["issuetype"] = map[string]any{"id": "10000", "name": "Epic", "hierarchyLevel": 1}
			fields["customfield_10020"] = nil
		case 2, 3:
			fields["parent"] = map[string]any{"id": "10001", "key": "ENG-1", "fields": map[string]any{
				"summary": "Issue 1", "issuetype": map[string]any{"id": "10000", "name": "Epic", "hierarchyLevel": 1},
			}}
		case 4:
			fields["customfield_10014"] = "ENG-1"
		}
		d.issues = append(d.issues, map[string]any{
			"id": strconv.Itoa(10000 + i), "key": fmt.Sprintf("ENG-%d", i),
			"self": fmt.Sprintf("https://mock.atlassian.net/rest/api/3/issue/%d", 10000+i), "fields": fields,
		})
	}
	return d
}

func sprint(id, board int, start time.Time) map[string]any {
	s := map[string]any{
		"id":            id,
		"self":          fmt.Sprintf("https://mock.atlassian.net/rest/agile/1.0/sprint/%d", id),
		"name":          fmt.Sprintf("ENG Sprint %d", id),
		"originBoardId": board,
		"goal":          "ship it",
		"createdDate":   start.AddDate(0, 0, -7).Format("2006-01-02T15:04:05.000Z"),
	}
	switch {
	case start.Before(base):
		s["state"] = "closed"
		s["startDate"] = start.Format("2006-01-02T15:04:05.000-07:00")
		s["endDate"] = start.AddDate(0, 0, 14).Format("2006-01-02T15:04:05.000-07:00")
		s["completeDate"] = start.AddDate(0, 0, 14).Format("2006-01-02T15:04:05.000-07:00")
	case id == 60:
		s["state"] = "active"
		s["startDate"] = start.Format("2006-01-02T15:04:05.000-07:00")
		s["endDate"] = start.AddDate(0, 0, 14).Format("2006-01-02T15:04:05.000-07:00")
	default:
		s["state"] = "future"
	}
	return s
}

type server struct {
	d             *dataset
	throttleEvery int64
	requests      atomic.Int64
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s", r.Method, r.URL.RequestURI())
	if user, pass, ok := r.BasicAuth(); !ok || user != email || pass != apiToken {
		writeError(w, http.StatusUnauthorized, "Client must be authenticated to access this resource.")
		return
	}
	if n := s.requests.Add(1); s.throttleEvery > 0 && n%s.throttleEvery == 0 {
		log.Printf("-> 429 Retry-After: 1")
		w.Header().Set("Retry-After", "1")
		w.Header().Set("RateLimit-Reason", "jira-burst-based")
		writeError(w, http.StatusTooManyRequests, "Rate limit exceeded.")
		return
	}

	path := r.URL.Path
	switch {
	case path == "/rest/api/3/myself":
		writeJSON(w, map[string]any{"accountId": "mock-account", "emailAddress": email, "active": true})
	case path == "/rest/api/3/field":
		writeJSON(w, []map[string]any{
			{"id": "summary", "name": "Summary", "custom": false, "schema": map[string]any{"type": "string", "system": "summary"}},
			{"id": "customfield_10020", "name": "Sprint", "custom": true, "schema": map[string]any{"type": "array", "items": "json", "custom": "com.pyxis.greenhopper.jira:gh-sprint", "customId": 10020}},
			{"id": "customfield_10014", "name": "Epic Link", "custom": true, "schema": map[string]any{"type": "any", "custom": "com.pyxis.greenhopper.jira:gh-epic-link", "customId": 10014}},
		})
	case path == "/rest/api/3/search/jql":
		writeJSON(w, map[string]any{"issues": s.d.issues, "isLast": true})
	case path == "/rest/api/3/worklog/updated":
		s.changes(w, r, "/worklog/updated", s.d.updated)
	case path == "/rest/api/3/worklog/deleted":
		s.changes(w, r, "/worklog/deleted", s.d.deleted)
	case path == "/rest/api/3/worklog/list":
		s.worklogList(w, r)
	case path == "/rest/agile/1.0/board":
		agilePage(w, r, s.d.boards)
	case strings.HasPrefix(path, "/rest/agile/1.0/board/") && strings.HasSuffix(path, "/sprint"):
		s.boardSprints(w, r, strings.TrimSuffix(strings.TrimPrefix(path, "/rest/agile/1.0/board/"), "/sprint"))
	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}

// changes serves /worklog/updated and /worklog/deleted: values after `since`, oldest first, 1000 per page.
func (s *server) changes(w http.ResponseWriter, r *http.Request, endpoint string, all []change) {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if err != nil && r.URL.Query().Get("since") != "" {
		writeError(w, http.StatusBadRequest, "since must be a UNIX timestamp in milliseconds")
		return
	}
	// Like Jira, never return changes from the minute preceding the request.
	cutoff := time.Now().Add(-time.Minute).UnixMilli()
	var rest []change
	for _, c := range all {
		if ms := c.updated.UnixMilli(); ms > since && ms <= cutoff {
			rest = append(rest, c)
		}
	}
	page := rest[:min(len(rest), worklogPageSize)]
	values := make([]map[string]any, 0, len(page))
	for _, c := range page {
		values = append(values, map[string]any{"worklogId": c.id, "updatedTime": c.updated.UnixMilli(), "properties": []any{}})
	}
	resp := map[string]any{
		"self":     fmt.Sprintf("https://mock.atlassian.net/rest/api/3%s?since=%d", endpoint, since),
		"since":    since,
		"lastPage": len(rest) <= worklogPageSize,
		"values":   values,
	}
	if len(page) > 0 {
		until := page[len(page)-1].updated.UnixMilli()
		resp["until"] = until
		resp["nextPage"] = fmt.Sprintf("https://mock.atlassian.net/rest/api/3%s?since=%d", endpoint, until)
	}
	writeJSON(w, resp)
}

func (s *server) worklogList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var body struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(body.IDs) == 0 || len(body.IDs) > 1000 {
		writeError(w, http.StatusBadRequest, "The request contains more than 1000 worklog IDs or is empty.")
		return
	}
	byID := make(map[int64]change, len(s.d.updated))
	for _, c := range s.d.updated {
		byID[c.id] = c
	}
	author := map[string]any{"accountId": "5b10a2844c20165700ede21g", "displayName": "Mia Krystof", "active": true}
	out := make([]map[string]any, 0, len(body.IDs))
	for _, id := range body.IDs {
		c, ok := byID[id]
		if !ok {
			continue
		}
		issue := 10001 + int(id%4)
		out = append(out, map[string]any{
			"id":               strconv.FormatInt(id, 10),
			"issueId":          strconv.Itoa(issue),
			"self":             fmt.Sprintf("https://mock.atlassian.net/rest/api/3/issue/%d/worklog/%d", issue, id),
			"author":           author,
			"updateAuthor":     author,
			"comment":          map[string]any{"type": "doc", "version": 1, "content": []any{map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "I did some work here."}}}}},
			"created":          c.updated.Add(-time.Hour).Format(jiraLayout),
			"updated":          c.updated.Format(jiraLayout),
			"started":          c.updated.Add(-2 * time.Hour).Format(jiraLayout),
			"timeSpent":        "1h",
			"timeSpentSeconds": 3600,
		})
	}
	writeJSON(w, out)
}

func (s *server) boardSprints(w http.ResponseWriter, r *http.Request, rawID string) {
	id, err := strconv.Atoi(rawID)
	if err != nil || id < 1 || id > len(s.d.boards) {
		writeError(w, http.StatusNotFound, "Board does not exist or you do not have permission to see it.")
		return
	}
	if typ := s.d.boards[id-1]["type"]; typ != "scrum" {
		writeError(w, http.StatusBadRequest, "The board does not support sprints")
		return
	}
	states := map[string]bool{}
	for _, st := range strings.Split(r.URL.Query().Get("state"), ",") {
		states[st] = true
	}
	var values []map[string]any
	for _, sp := range s.d.sprints[id] {
		if len(states) == 1 && states[""] || states[sp["state"].(string)] {
			values = append(values, sp)
		}
	}
	agilePage(w, r, values)
}

// agilePage pages like the Agile API: startAt offset, maxResults capped at 50, isLast on the final page.
func agilePage(w http.ResponseWriter, r *http.Request, all []map[string]any) {
	startAt, _ := strconv.Atoi(r.URL.Query().Get("startAt"))
	maxResults, _ := strconv.Atoi(r.URL.Query().Get("maxResults"))
	if maxResults <= 0 || maxResults > agileMaxResults {
		maxResults = agileMaxResults
	}
	start := min(startAt, len(all))
	end := min(start+maxResults, len(all))
	writeJSON(w, map[string]any{
		"maxResults": maxResults,
		"startAt":    startAt,
		"total":      len(all),
		"isLast":     end >= len(all),
		"values":     append([]map[string]any{}, all[start:end]...),
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errorMessages": []string{msg}, "errors": map[string]any{}})
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8089", "listen address")
	throttleEvery := flag.Int64("throttle-every", 0, "answer every Nth request with 429 and Retry-After: 1 (0 disables)")
	noDeletes := flag.Bool("no-deletes", false, "serve the dataset as it was before worklogs 10000-10004 were deleted")
	flag.Parse()

	srv := &http.Server{Addr: *addr, Handler: &server{d: newDataset(!*noDeletes), throttleEvery: *throttleEvery}, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("mock Jira listening on http://%s (email=%s api_token=%s)", *addr, email, apiToken)
	log.Fatal(srv.ListenAndServe())
}
