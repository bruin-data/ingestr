// Command mockserver is a small Confluence Cloud API mock built from the public REST v2 and v1 docs,
// for running `ingestr ingest` end to end without a live site. It serves deterministic data.
//
//	go run ./pkg/source/confluence/testdata/mockserver -addr 127.0.0.1:8090
//	ingestr ingest --source-uri 'confluence://?email=bot@example.com&api_token=tok&base_url=http://127.0.0.1:8090' ...
package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	numPages     = 600
	numBlogposts = 30
	numComments  = 400
	numLabels    = 300
	numUsers     = 230
	cqlMaxLimit  = 1000
	cqlBodyLimit = 50
	v2MaxLimit   = 250
)

var (
	addr          = flag.String("addr", "127.0.0.1:8090", "listen address")
	email         = flag.String("email", "bot@example.com", "accepted Basic auth user")
	token         = flag.String("token", "tok", "accepted Basic auth password")
	throttleEvery = flag.Int("throttle-every", 0, "answer every Nth request with 429 + Retry-After: 1 (0 = off)")

	base     = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	requests int64
)

type content struct {
	id       int
	kind     string
	status   string
	spaceID  string
	created  time.Time
	versions []time.Time
}

func (c content) modified() time.Time { return c.versions[len(c.versions)-1] }

var (
	pages     []content
	blogposts []content
	comments  []map[string]any
)

func ts(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func seed() {
	for i := 1; i <= numPages; i++ {
		c := content{id: 1000 + i, kind: "page", status: "current", spaceID: strconv.Itoa(1 + i%2), created: base.Add(time.Duration(i) * time.Hour)}
		switch {
		case i%97 == 0:
			c.status = "trashed"
		case i%50 == 0:
			c.status = "archived"
		}
		for v := 0; v <= i%4; v++ {
			c.versions = append(c.versions, c.created.Add(time.Duration(v)*24*time.Hour))
		}
		pages = append(pages, c)
	}
	for i := 1; i <= numBlogposts; i++ {
		c := content{id: 5000 + i, kind: "blogpost", status: "current", spaceID: "1", created: base.Add(time.Duration(i) * 24 * time.Hour)}
		c.versions = []time.Time{c.created, c.created.Add(2 * time.Hour)}
		blogposts = append(blogposts, c)
	}
	for i := 1; i <= numComments; i++ {
		p := pages[i%numPages]
		modified := p.created.Add(time.Duration(i) * time.Minute)
		comments = append(comments, map[string]any{
			"id":      strconv.Itoa(9000 + i),
			"status":  "current",
			"title":   "Re: Page " + strconv.Itoa(p.id),
			"pageId":  strconv.Itoa(p.id),
			"version": map[string]any{"number": 1, "createdAt": ts(modified), "minorEdit": false, "authorId": "acc-1"},
			"_links":  map[string]any{"webui": fmt.Sprintf("/spaces/ENG/pages/%d?focusedCommentId=%d", p.id, 9000+i)},
		})
	}
}

func body(format string, text string) map[string]any {
	switch format {
	case "storage":
		return map[string]any{"storage": map[string]any{"representation": "storage", "value": "<p>" + text + "</p>"}}
	case "atlas_doc_format":
		doc := fmt.Sprintf(`{"type":"doc","version":1,"content":[{"type":"paragraph","content":[{"type":"text","text":%q}]}]}`, text)
		return map[string]any{"atlas_doc_format": map[string]any{"representation": "atlas_doc_format", "value": doc}}
	}
	return nil
}

func (c content) json(bodyFormat string) map[string]any {
	title := fmt.Sprintf("%s %d", strings.Title(c.kind), c.id) //nolint:staticcheck
	out := map[string]any{
		"id":        strconv.Itoa(c.id),
		"status":    c.status,
		"title":     title,
		"spaceId":   c.spaceID,
		"authorId":  "acc-1",
		"createdAt": ts(c.created),
		"version":   map[string]any{"createdAt": ts(c.modified()), "message": "", "number": len(c.versions), "minorEdit": false, "authorId": "acc-2"},
		"_links":    map[string]any{"webui": fmt.Sprintf("/spaces/ENG/%ss/%d", c.kind, c.id), "editui": fmt.Sprintf("/pages/resumedraft.action?draftId=%d", c.id), "tinyui": "/x/abc"},
	}
	if c.kind == "page" {
		out["parentType"] = "page"
		out["parentId"] = "1001"
		out["position"] = c.id
		out["ownerId"] = "acc-1"
		out["lastOwnerId"] = nil
	}
	if b := body(bodyFormat, title+" body"); b != nil {
		out["body"] = b
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func v2Error(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"errors": []map[string]any{{"status": status, "code": http.StatusText(status), "title": msg}}})
}

// listParam reads a v2 array param sent either repeated or comma-separated.
func listParam(r *http.Request, name string) []string {
	var out []string
	for _, v := range r.URL.Query()[name] {
		for _, p := range strings.Split(v, ",") {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// v2Page serves rows with an opaque cursor, a relative Link header and _links.next, as the v2 docs describe.
func v2Page(w http.ResponseWriter, r *http.Request, rows []map[string]any) {
	q := r.URL.Query()
	limit := 25
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 1 || n > v2MaxLimit {
			v2Error(w, http.StatusBadRequest, "limit must be between 1 and 250")
			return
		}
		limit = n
	}
	offset := 0
	if c := q.Get("cursor"); c != "" {
		raw, err := base64.RawURLEncoding.DecodeString(c)
		if err == nil {
			offset, err = strconv.Atoi(strings.TrimPrefix(string(raw), "off:"))
		}
		if err != nil || offset > len(rows) {
			v2Error(w, http.StatusBadRequest, "invalid cursor")
			return
		}
	}
	end := min(offset+limit, len(rows))
	links := map[string]any{"base": "https://mock.atlassian.net/wiki"}
	if end < len(rows) {
		q.Set("cursor", base64.RawURLEncoding.EncodeToString([]byte("off:"+strconv.Itoa(end))))
		next := r.URL.Path + "?" + q.Encode()
		w.Header().Set("Link", fmt.Sprintf(`<%s>; rel="next", <https://mock.atlassian.net/wiki>; rel="base"`, next))
		links["next"] = next
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": rows[offset:end], "_links": links})
}

func listContent(items []content, defaultStatuses []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		statuses := listParam(r, "status")
		if len(statuses) == 0 {
			statuses = defaultStatuses
		}
		ids := listParam(r, "id")
		if len(ids) > v2MaxLimit {
			v2Error(w, http.StatusBadRequest, "id accepts at most 250 values")
			return
		}
		bodyFormat := r.URL.Query().Get("body-format")
		if bodyFormat != "" && bodyFormat != "storage" && bodyFormat != "atlas_doc_format" {
			v2Error(w, http.StatusBadRequest, "invalid body-format")
			return
		}
		var rows []map[string]any
		for _, c := range items {
			if !contains(statuses, c.status) || (len(ids) > 0 && !contains(ids, strconv.Itoa(c.id))) {
				continue
			}
			rows = append(rows, c.json(bodyFormat))
		}
		v2Page(w, r, rows)
	}
}

func pageVersions(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/wiki/api/v2/pages/"), "/versions")
	for _, p := range pages {
		if strconv.Itoa(p.id) != idStr {
			continue
		}
		var rows []map[string]any
		for n, t := range p.versions {
			rows = append(rows, map[string]any{
				"number": n + 1, "createdAt": ts(t), "message": fmt.Sprintf("edit %d", n+1), "minorEdit": n%2 == 1, "authorId": "acc-2",
				"page": map[string]any{"id": idStr, "title": fmt.Sprintf("Page %s", idStr)},
			})
		}
		if r.URL.Query().Get("sort") == "-modified-date" {
			sort.Slice(rows, func(i, j int) bool { return rows[i]["number"].(int) > rows[j]["number"].(int) })
		}
		v2Page(w, r, rows)
		return
	}
	v2Error(w, http.StatusNotFound, "page not found")
}

func footerComments(w http.ResponseWriter, r *http.Request) {
	bodyFormat := r.URL.Query().Get("body-format")
	rows := make([]map[string]any, 0, len(comments))
	for _, c := range comments {
		row := map[string]any{}
		for k, v := range c {
			row[k] = v
		}
		if b := body(bodyFormat, "comment "+c["id"].(string)); b != nil {
			row["body"] = b
		}
		rows = append(rows, row)
	}
	created := func(i int) string { return rows[i]["version"].(map[string]any)["createdAt"].(string) }
	switch r.URL.Query().Get("sort") {
	case "-modified-date", "-created-date":
		sort.SliceStable(rows, func(i, j int) bool { return created(i) > created(j) })
	case "modified-date", "created-date":
		sort.SliceStable(rows, func(i, j int) bool { return created(i) < created(j) })
	}
	v2Page(w, r, rows)
}

func spaces(w http.ResponseWriter, r *http.Request) {
	all := []map[string]any{
		{"id": "1", "key": "ENG", "name": "Engineering", "type": "global", "status": "current", "authorId": "acc-1", "createdAt": ts(base), "homepageId": "1001", "description": map[string]any{"plain": map[string]any{"value": "Engineering docs", "representation": "plain"}}},
		{"id": "2", "key": "SALES", "name": "Sales", "type": "global", "status": "current", "authorId": "acc-1", "createdAt": ts(base), "homepageId": "1002"},
		{"id": "3", "key": "OLD", "name": "Old wiki", "type": "global", "status": "archived", "authorId": "acc-1", "createdAt": ts(base), "homepageId": "1003"},
		{"id": "4", "key": "~acc1", "name": "Ada", "type": "personal", "status": "current", "authorId": "acc-1", "createdAt": ts(base)},
	}
	status := r.URL.Query().Get("status")
	var rows []map[string]any
	for _, s := range all {
		if status == "" || s["status"] == status {
			rows = append(rows, s)
		}
	}
	v2Page(w, r, rows)
}

func labels(w http.ResponseWriter, r *http.Request) {
	rows := make([]map[string]any, 0, numLabels)
	for i := 1; i <= numLabels; i++ {
		rows = append(rows, map[string]any{"id": strconv.Itoa(7000 + i), "name": fmt.Sprintf("label-%d", i), "prefix": "global"})
	}
	v2Page(w, r, rows)
}

var (
	cqlType  = regexp.MustCompile(`type\s*=\s*(\w+)`)
	cqlRange = regexp.MustCompile(`lastmodified\s*(>=|<=|>|<)\s*"([^"]+)"`)
)

// contentSearch implements the subset of v1 CQL content search the source uses: type plus
// lastmodified bounds (the mock's "user time zone" is UTC). Like CQL, it only sees current content.
func contentSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	cql := q.Get("cql")
	m := cqlType.FindStringSubmatch(cql)
	if m == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"statusCode": 400, "message": "Could not parse cql : " + cql})
		return
	}
	items := map[string][]content{"page": pages, "blogpost": blogposts}[m[1]]

	var from, to time.Time
	for _, rm := range cqlRange.FindAllStringSubmatch(cql, -1) {
		t, err := time.Parse("2006-01-02 15:04", rm[2])
		if err != nil {
			t, err = time.Parse("2006/01/02 15:04", rm[2])
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"statusCode": 400, "message": "invalid date " + rm[2]})
			return
		}
		if strings.HasPrefix(rm[1], ">") {
			from = t
		} else {
			to = t
		}
	}

	limit := 25
	if l := q.Get("limit"); l != "" {
		limit, _ = strconv.Atoi(l)
	}
	maxLimit := cqlMaxLimit
	if strings.Contains(q.Get("expand"), "body") {
		maxLimit = cqlBodyLimit
	}
	limit = min(max(limit, 1), maxLimit)

	var matched []content
	for _, c := range items {
		mod := c.modified()
		if c.status != "current" || (!from.IsZero() && mod.Before(from)) || (!to.IsZero() && mod.After(to)) {
			continue
		}
		matched = append(matched, c)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].modified().Before(matched[j].modified()) })

	offset := 0
	if c := q.Get("cursor"); c != "" {
		raw, _ := base64.RawURLEncoding.DecodeString(c)
		offset, _ = strconv.Atoi(string(raw))
	}
	end := min(offset+limit, len(matched))
	results := []map[string]any{}
	for _, c := range matched[offset:end] {
		results = append(results, map[string]any{"id": strconv.Itoa(c.id), "type": c.kind, "status": c.status, "title": fmt.Sprintf("%d", c.id), "_links": map[string]any{"webui": "/x"}})
	}
	links := map[string]any{"base": "https://mock.atlassian.net/wiki", "context": "/wiki", "self": "https://mock.atlassian.net/wiki/rest/api/content/search"}
	if end < len(matched) {
		q.Set("cursor", base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(end))))
		links["next"] = "/rest/api/content/search?" + q.Encode()
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "start": offset, "limit": limit, "size": len(results), "_links": links})
}

func userSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("cql") != "type = user" && q.Get("cql") != "type=user" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"statusCode": 400, "message": "unsupported cql"})
		return
	}
	start, _ := strconv.Atoi(q.Get("start"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	limit = min(max(limit, 1), 100)
	results := []map[string]any{}
	for i := start; i < min(start+limit, numUsers); i++ {
		user := map[string]any{
			"type": "known", "accountId": fmt.Sprintf("acc-%d", i), "accountType": "atlassian",
			"email": fmt.Sprintf("user%d@example.com", i), "publicName": fmt.Sprintf("User %d", i), "displayName": fmt.Sprintf("User %d", i),
			"timeZone": "UTC", "isExternalCollaborator": i%25 == 0,
			"profilePicture": map[string]any{"path": "/wiki/aa-avatar/x", "width": 48, "height": 48, "isDefault": true},
		}
		results = append(results, map[string]any{"user": user, "title": user["displayName"], "excerpt": "", "url": "/people/" + user["accountId"].(string), "entityType": "user", "lastModified": ts(base)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "start": start, "limit": limit, "size": len(results), "totalSize": numUsers, "_links": map[string]any{"base": "https://mock.atlassian.net/wiki"}})
}

func main() {
	flag.Parse()
	seed()

	mux := http.NewServeMux()
	mux.HandleFunc("/wiki/rest/api/user/current", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"type": "known", "accountId": "acc-bot", "accountType": "app", "displayName": "Mock bot"})
	})
	mux.HandleFunc("/wiki/api/v2/spaces", spaces)
	mux.HandleFunc("/wiki/api/v2/pages", listContent(pages, []string{"current", "archived"}))
	mux.HandleFunc("/wiki/api/v2/blogposts", listContent(blogposts, []string{"current"}))
	mux.HandleFunc("/wiki/api/v2/pages/", pageVersions)
	mux.HandleFunc("/wiki/api/v2/footer-comments", footerComments)
	mux.HandleFunc("/wiki/api/v2/labels", labels)
	mux.HandleFunc("/wiki/rest/api/content/search", contentSearch)
	mux.HandleFunc("/wiki/rest/api/search/user", userSearch)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&requests, 1)
		if user, pass, ok := r.BasicAuth(); !ok || user != *email || pass != *token {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"code": 401, "message": "Unauthorized; scope does not match"})
			return
		}
		if *throttleEvery > 0 && n%int64(*throttleEvery) == 0 {
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"message": "Rate limit exceeded"})
			log.Printf("429 %s", r.URL.Path)
			return
		}
		mux.ServeHTTP(w, r)
	})

	log.Printf("confluence mock listening on http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, handler))
}
