// Command mockserver serves a small, deterministic imitation of the Gong v2 API, built from
// Gong's public API reference, so the gong source can be run end to end without an account:
//
//	go run ./pkg/source/gong/testdata/mockserver -addr 127.0.0.1:8089
//	ingestr ingest --source-uri 'gong://?access_key=mock-key&access_key_secret=mock-secret&base_url=http://127.0.0.1:8089' ...
//
// It checks auth, pages every list with records.cursor, filters calls on their start time,
// answers an empty result with Gong's JSON 404, and can throttle with 429 + Retry-After.
package main

import (
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	dayLayout       = "2006-01-02"
	companyTimeZone = "America/New_York"
)

type server struct {
	key, secret, token string
	pageSize           int
	throttleEvery      int64
	requests           int64
	today              time.Time
	calls              []call
}

type call struct {
	id, title, started, primaryUserID string
	duration                          int
}

var users = []map[string]interface{}{
	{"id": "234599484848423", "emailAddress": "ada@example.com", "created": "2025-01-10T09:00:00Z", "active": true, "firstName": "Ada", "lastName": "Lovelace", "title": "AE", "managerId": "", "emailAliases": []string{}, "settings": map[string]interface{}{"webConferencesRecorded": true, "telephonyCallsImported": false}, "spokenLanguages": []map[string]interface{}{{"language": "en-US", "primary": true}}},
	{"id": "234599484848424", "emailAddress": "grace@example.com", "created": "2025-02-11T09:00:00Z", "active": true, "firstName": "Grace", "lastName": "Hopper", "title": "SDR", "managerId": "234599484848423", "emailAliases": []string{"gh@example.com"}, "settings": map[string]interface{}{"webConferencesRecorded": true, "telephonyCallsImported": true}, "spokenLanguages": []map[string]interface{}{}},
	{"id": "234599484848425", "emailAddress": "alan@example.com", "created": "2024-03-12T09:00:00Z", "active": false, "firstName": "Alan", "lastName": "Turing", "title": "SE", "managerId": "234599484848423", "emailAliases": []string{}, "settings": map[string]interface{}{"webConferencesRecorded": false, "telephonyCallsImported": false}, "spokenLanguages": []map[string]interface{}{}},
}

var workspaces = []map[string]interface{}{
	{"id": "623457276584334", "name": "Sales", "description": "Sales team workspace"},
	{"id": "623457276584335", "name": "Customer Success", "description": ""},
}

var scorecards = []map[string]interface{}{
	{"scorecardId": json.Number("9007199254740993"), "scorecardName": "Discovery", "workspaceId": json.Number("623457276584334"), "enabled": true, "updaterUserId": json.Number("234599484848423"), "created": "2025-01-01T10:00:00Z", "updated": "2025-06-01T10:00:00Z", "reviewMethod": "AUTOMATIC", "questions": []map[string]interface{}{{"questionId": json.Number("1001"), "questionRevisionId": json.Number("2001"), "questionText": "Did the rep confirm budget?", "isOverall": false, "questionType": "SCALE", "minRange": 1, "maxRange": 5}}},
	{"scorecardId": json.Number("8"), "scorecardName": "Demo", "workspaceId": json.Number("623457276584335"), "enabled": false, "updaterUserId": json.Number("234599484848424"), "created": "2025-02-01T10:00:00Z", "updated": "2025-02-01T10:00:00Z", "reviewMethod": "MANUAL", "questions": []map[string]interface{}{}},
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8089", "listen address")
	key := flag.String("key", "mock-key", "access key accepted with Basic auth")
	secret := flag.String("secret", "mock-secret", "access key secret accepted with Basic auth")
	token := flag.String("token", "mock-token", "OAuth access token accepted with Bearer auth")
	pageSize := flag.Int("page-size", 2, "records per page (Gong uses 100; small pages exercise the cursor)")
	throttle := flag.Int64("throttle-every", 0, "answer every Nth request with 429 and Retry-After: 1 (0 disables)")
	companyLoc, err := time.LoadLocation(companyTimeZone)
	if err != nil {
		log.Fatalf("loading %s: %v", companyTimeZone, err)
	}
	today := flag.String("today", time.Now().In(companyLoc).Format(dayLayout), "the mock's current day in the company's timezone; stats requests with a later toDate are rejected")
	flag.Parse()

	day, err := time.Parse(dayLayout, *today)
	if err != nil {
		log.Fatalf("invalid -today: %v", err)
	}
	s := &server{key: *key, secret: *secret, token: *token, pageSize: *pageSize, throttleEvery: *throttle, today: day, calls: []call{
		{id: "7782342274025937895", title: "Intro call with Acme", started: "2026-11-01T15:00:00Z", primaryUserID: "234599484848423", duration: 1800},
		{id: "7782342274025937896", title: "Acme discovery", started: "2026-11-02T10:30:00Z", primaryUserID: "234599484848424", duration: 2700},
		{id: "7782342274025937897", title: "Globex demo", started: "2026-11-02T23:59:59Z", primaryUserID: "234599484848423", duration: 3600},
		{id: "7782342274025937898", title: "Initech pricing", started: "2026-11-03T08:00:00Z", primaryUserID: "234599484848424", duration: 1200},
		{id: "7782342274025937899", title: "Internal pipeline review", started: "2026-11-05T12:00:00Z", primaryUserID: "234599484848423", duration: 900},
	}}

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/users", s.handle(http.MethodGet, s.users))
	mux.HandleFunc("/v2/workspaces", s.handle(http.MethodGet, s.workspaces))
	mux.HandleFunc("/v2/settings/scorecards", s.handle(http.MethodGet, s.scorecards))
	mux.HandleFunc("/v2/calls/extensive", s.handle(http.MethodPost, s.callsExtensive))
	mux.HandleFunc("/v2/calls/transcript", s.handle(http.MethodPost, s.transcripts))
	mux.HandleFunc("/v2/stats/activity/day-by-day", s.handle(http.MethodPost, s.dayByDay))
	mux.HandleFunc("/v2/stats/interaction", s.handle(http.MethodPost, s.interaction))
	mux.HandleFunc("/v2/stats/activity/aggregate", s.handle(http.MethodPost, s.aggregate))

	log.Printf("gong mock listening on http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

type request struct {
	Cursor string                 `json:"cursor"`
	Filter map[string]interface{} `json:"filter"`
	// ContentSelector is accepted but every call is returned with the same fields.
	ContentSelector map[string]interface{} `json:"contentSelector"`
}

type handlerFunc func(w http.ResponseWriter, r *http.Request, req request) (int, interface{})

func (s *server) handle(method string, h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&s.requests, 1)
		log.Printf("%s %s", r.Method, r.URL.RequestURI())
		if s.throttleEvery > 0 && n%s.throttleEvery == 0 {
			log.Printf("-> 429 Retry-After: 1")
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, gongError("API request limit exceeded"))
			return
		}
		if !s.authorized(r.Header.Get("Authorization")) {
			writeJSON(w, http.StatusUnauthorized, gongError("Access denied"))
			return
		}
		if r.Method != method {
			writeJSON(w, http.StatusMethodNotAllowed, gongError("Method not allowed"))
			return
		}
		var req request
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, gongError("Malformed request: "+err.Error()))
				return
			}
		} else {
			req.Cursor = r.URL.Query().Get("cursor")
		}
		status, body := h(w, r, req)
		writeJSON(w, status, body)
	}
}

func (s *server) authorized(header string) bool {
	if header == "Bearer "+s.token {
		return true
	}
	basic := base64.StdEncoding.EncodeToString([]byte(s.key + ":" + s.secret))
	return header == "Basic "+basic
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func gongError(msg string) map[string]interface{} {
	return map[string]interface{}{"requestId": "mock-" + strconv.FormatInt(time.Now().UnixNano(), 36), "errors": []string{msg}}
}

// page slices items for the given cursor and returns the records envelope Gong sends.
func (s *server) page(cursor string, total int) (int, int, map[string]interface{}, error) {
	offset := 0
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return 0, 0, nil, err
		}
		if offset, err = strconv.Atoi(strings.TrimPrefix(string(raw), "offset:")); err != nil {
			return 0, 0, nil, err
		}
	}
	end := min(offset+s.pageSize, total)
	records := map[string]interface{}{
		"totalRecords":      total,
		"currentPageSize":   end - offset,
		"currentPageNumber": offset / s.pageSize,
	}
	if end < total {
		records["cursor"] = base64.RawURLEncoding.EncodeToString([]byte("offset:" + strconv.Itoa(end)))
	}
	return offset, end, records, nil
}

func (s *server) users(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	from, to, records, err := s.page(req.Cursor, len(users))
	if err != nil {
		return http.StatusBadRequest, gongError("Invalid cursor")
	}
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "records": records, "users": users[from:to]}
}

func (s *server) workspaces(_ http.ResponseWriter, _ *http.Request, _ request) (int, interface{}) {
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "workspaces": workspaces}
}

func (s *server) scorecards(_ http.ResponseWriter, _ *http.Request, _ request) (int, interface{}) {
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "scorecards": scorecards}
}

// filterCalls applies fromDateTime (inclusive), toDateTime (exclusive) and callIds.
func (s *server) filterCalls(filter map[string]interface{}) ([]call, error) {
	var from, to time.Time
	var err error
	if v, ok := filter["fromDateTime"].(string); ok {
		if from, err = time.Parse(time.RFC3339, v); err != nil {
			return nil, fmt.Errorf("invalid fromDateTime %q", v)
		}
	}
	if v, ok := filter["toDateTime"].(string); ok {
		if to, err = time.Parse(time.RFC3339, v); err != nil {
			return nil, fmt.Errorf("invalid toDateTime %q", v)
		}
	}
	var ids map[string]bool
	if raw, ok := filter["callIds"].([]interface{}); ok {
		if len(raw) > 100 {
			return nil, fmt.Errorf("callIds is limited to 100 items")
		}
		ids = map[string]bool{}
		for _, id := range raw {
			ids[fmt.Sprint(id)] = true
		}
	}
	var out []call
	for _, c := range s.calls {
		started, _ := time.Parse(time.RFC3339, c.started)
		if !from.IsZero() && started.Before(from) {
			continue
		}
		if !to.IsZero() && !started.Before(to) {
			continue
		}
		if ids != nil && !ids[c.id] {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (s *server) callsExtensive(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	if req.Filter == nil {
		return http.StatusBadRequest, gongError("filter is required")
	}
	calls, err := s.filterCalls(req.Filter)
	if err != nil {
		return http.StatusBadRequest, gongError(err.Error())
	}
	if len(calls) == 0 {
		return http.StatusNotFound, gongError("No calls found corresponding to the provided filters")
	}
	from, to, records, err := s.page(req.Cursor, len(calls))
	if err != nil {
		return http.StatusBadRequest, gongError("Invalid cursor")
	}
	var out []map[string]interface{}
	for _, c := range calls[from:to] {
		item := map[string]interface{}{"metaData": map[string]interface{}{
			"id": c.id, "url": "https://app.gong.io/call?id=" + c.id, "title": c.title, "scheduled": c.started, "started": c.started,
			"duration": c.duration, "primaryUserId": c.primaryUserID, "direction": "Conference", "system": "Zoom", "scope": "External",
			"media": "Video", "language": "eng", "workspaceId": "623457276584334", "isPrivate": false,
		}}
		if req.ContentSelector != nil {
			item["context"] = []map[string]interface{}{{"system": "Salesforce", "objects": []map[string]interface{}{{"objectType": "Opportunity", "objectId": "0065g00000" + c.id[len(c.id)-4:], "fields": []map[string]interface{}{{"name": "StageName", "value": "Discovery"}}}}}}
			item["parties"] = []map[string]interface{}{
				{"id": "1" + c.id[len(c.id)-4:], "emailAddress": "ada@example.com", "name": "Ada Lovelace", "affiliation": "Internal", "userId": c.primaryUserID, "speakerId": "s1", "methods": []string{"Invitee"}},
				{"id": "2" + c.id[len(c.id)-4:], "emailAddress": "buyer@acme.test", "name": "Buyer", "affiliation": "External", "speakerId": "s2", "methods": []string{"Attendee"}},
			}
			item["content"] = map[string]interface{}{"topics": []map[string]interface{}{{"name": "Pricing", "duration": 120}}, "trackers": []map[string]interface{}{{"id": "t1", "name": "Competitors", "count": 2, "type": "KEYWORD"}}, "brief": "Discussed " + c.title}
			item["interaction"] = map[string]interface{}{"speakers": []map[string]interface{}{{"id": "s1", "userId": c.primaryUserID, "talkTime": 600.5}}, "questions": map[string]interface{}{"companyCount": 4, "nonCompanyCount": 2}}
			item["collaboration"] = map[string]interface{}{"publicComments": []map[string]interface{}{}}
		}
		out = append(out, item)
	}
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "records": records, "calls": out}
}

func (s *server) transcripts(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	if req.Filter == nil {
		return http.StatusBadRequest, gongError("filter is required")
	}
	calls, err := s.filterCalls(req.Filter)
	if err != nil {
		return http.StatusBadRequest, gongError(err.Error())
	}
	// The last call has no transcript yet, as for a call still being processed.
	var withTranscript []call
	for _, c := range calls {
		if c.id != "7782342274025937899" {
			withTranscript = append(withTranscript, c)
		}
	}
	if len(withTranscript) == 0 {
		return http.StatusNotFound, gongError("No calls found corresponding to the provided filters")
	}
	from, to, records, err := s.page(req.Cursor, len(withTranscript))
	if err != nil {
		return http.StatusBadRequest, gongError("Invalid cursor")
	}
	var out []map[string]interface{}
	for _, c := range withTranscript[from:to] {
		out = append(out, map[string]interface{}{"callId": c.id, "transcript": []map[string]interface{}{
			{"speakerId": "s1", "topic": "Intro", "sentences": []map[string]interface{}{{"start": 460, "end": 1200, "text": "Thanks for joining " + c.title + "."}}},
			{"speakerId": "s2", "topic": "Pricing", "sentences": []map[string]interface{}{{"start": 1300, "end": 2950, "text": "What does it cost?"}, {"start": 3000, "end": 3600, "text": "Roughly."}}},
		}})
	}
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "records": records, "callTranscripts": out}
}

// statsRange parses the fromDate (inclusive) / toDate (exclusive) filter of the stats endpoints.
func (s *server) statsRange(filter map[string]interface{}) (time.Time, time.Time, error) {
	fromRaw, _ := filter["fromDate"].(string)
	toRaw, _ := filter["toDate"].(string)
	from, err := time.Parse(dayLayout, fromRaw)
	if err != nil {
		return from, from, fmt.Errorf("invalid fromDate %q", fromRaw)
	}
	to, err := time.Parse(dayLayout, toRaw)
	if err != nil {
		return from, to, fmt.Errorf("invalid toDate %q", toRaw)
	}
	if to.After(s.today) {
		return from, to, fmt.Errorf("toDate %s should not exceed the current day %s", toRaw, s.today.Format(dayLayout))
	}
	if !from.Before(to) {
		return from, to, fmt.Errorf("fromDate must be before toDate")
	}
	return from, to, nil
}

func (s *server) callsStartedOn(day time.Time, userID string) []string {
	var ids []string
	for _, c := range s.calls {
		if strings.HasPrefix(c.started, day.Format(dayLayout)) && c.primaryUserID == userID {
			ids = append(ids, c.id)
		}
	}
	sort.Strings(ids)
	return ids
}

func (s *server) dayByDay(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	from, to, err := s.statsRange(req.Filter)
	if err != nil {
		return http.StatusBadRequest, gongError(err.Error())
	}
	active := users[:2]
	first, last, records, err := s.page(req.Cursor, len(active))
	if err != nil {
		return http.StatusBadRequest, gongError("Invalid cursor")
	}
	// Company timezone is America/New_York (UTC-5 in November).
	loc := time.FixedZone("EST", -5*3600)
	var out []map[string]interface{}
	for _, u := range active[first:last] {
		var days []map[string]interface{}
		for d := from; d.Before(to); d = d.AddDate(0, 0, 1) {
			start := time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
			hosted := s.callsStartedOn(d, u["id"].(string))
			days = append(days, map[string]interface{}{
				"callsAsHost": hosted, "callsAttended": []string{}, "callsGaveFeedback": []string{}, "callsRequestedFeedback": []string{},
				"callsReceivedFeedback": []string{}, "ownCallsListenedTo": hosted, "othersCallsListenedTo": []string{}, "callsSharedInternally": []string{},
				"callsSharedExternally": []string{}, "callsScorecardsFilled": []string{}, "callsScorecardsReceived": []string{},
				"callsCommentsGiven": []string{}, "callsCommentsReceived": []string{}, "callsMarkedAsFeedbackGiven": []string{}, "callsMarkedAsFeedbackReceived": []string{},
				"fromDate": start.Format(time.RFC3339), "toDate": start.AddDate(0, 0, 1).Format(time.RFC3339),
			})
		}
		out = append(out, map[string]interface{}{"userId": u["id"], "userEmailAddress": u["emailAddress"], "userDailyActivityStats": days})
	}
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "records": records, "usersDetailedActivities": out}
}

func (s *server) aggregate(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	if _, _, err := s.statsRange(req.Filter); err != nil {
		return http.StatusBadRequest, gongError(err.Error())
	}
	var stats []map[string]interface{}
	for _, u := range users[:2] {
		stats = append(stats, map[string]interface{}{"userId": u["id"], "userEmailAddress": u["emailAddress"], "userAggregateActivityStats": map[string]interface{}{}})
	}
	return http.StatusOK, map[string]interface{}{"requestId": "mock", "timeZone": companyTimeZone, "usersAggregateActivityStats": stats}
}

func (s *server) interaction(_ http.ResponseWriter, _ *http.Request, req request) (int, interface{}) {
	from, to, err := s.statsRange(req.Filter)
	if err != nil {
		return http.StatusBadRequest, gongError(err.Error())
	}
	var stats []map[string]interface{}
	for _, u := range users[:2] {
		calls := 0
		for d := from; d.Before(to); d = d.AddDate(0, 0, 1) {
			calls += len(s.callsStartedOn(d, u["id"].(string)))
		}
		if calls == 0 {
			continue
		}
		stats = append(stats, map[string]interface{}{"userId": u["id"], "userEmailAddress": u["emailAddress"], "personInteractionStats": []map[string]interface{}{
			{"name": "Longest Monologue", "value": 95.5 + float64(calls)},
			{"name": "Interactivity", "value": 6.1},
			{"name": "Patience", "value": 0.8},
			{"name": "Question Rate", "value": calls * 3},
		}})
	}
	if len(stats) == 0 {
		return http.StatusNotFound, gongError("No stats found for the specified period")
	}
	first, last, records, err := s.page(req.Cursor, len(stats))
	if err != nil {
		return http.StatusBadRequest, gongError("Invalid cursor")
	}
	return http.StatusOK, map[string]interface{}{
		"requestId": "mock", "records": records, "timeZone": companyTimeZone,
		"fromDateTime": from.Format(dayLayout) + "T00:00:00-05:00", "toDateTime": to.Format(dayLayout) + "T00:00:00-05:00",
		"peopleInteractionStats": stats[first:last],
	}
}
