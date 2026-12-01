// Command mockserver serves a deterministic fake of the documented 11x read endpoints
// (https://docs.julian.11x.ai/openapi.json) so the 11x source can be run end to end:
//
//	go run ./pkg/source/elevenx/testdata/mockserver -addr 127.0.0.1:8711
//	ingestr ingest --source-uri '11x://?api_key=mock-key&org_id=org-mock&base_url=http://127.0.0.1:8711/api/v1' ...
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

const dateLayout = "2006-01-02"

type server struct {
	apiKey           string
	orgID            string
	agents           int
	sequencesPerDay  int
	rateLimitEvery   int64
	requests         atomic.Int64
	rateLimitedTotal atomic.Int64
}

func main() {
	s := &server{}
	addr := flag.String("addr", "127.0.0.1:8711", "listen address")
	flag.StringVar(&s.apiKey, "api-key", "mock-key", "accepted x-api-key value")
	flag.StringVar(&s.orgID, "org-id", "org-mock", "accepted orgId value")
	flag.IntVar(&s.agents, "agents", 3, "number of agents")
	flag.IntVar(&s.sequencesPerDay, "sequences-per-day", 2, "conversation sequences that start per agent per day")
	flag.Int64Var(&s.rateLimitEvery, "rate-limit-every", 25, "answer every Nth request with 429 + Retry-After (0 disables)")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/agents", s.listAgents)
	mux.HandleFunc("GET /api/v1/agents/{agentId}/outcomes", s.outcomes)
	mux.HandleFunc("GET /api/v1/agents/{agentId}/input-variables", s.inputVariables)
	mux.HandleFunc("GET /api/v1/agents/{agentId}/extracted-variables", s.extractedVariables)
	mux.HandleFunc("GET /api/v1/credits/usage", s.creditUsage)
	mux.HandleFunc("GET /api/v1/conversations/search/{agentId}", s.searchConversations)
	mux.HandleFunc("GET /api/v1/conversations/metadata/{sequenceId}", s.conversationMetadata)

	log.Printf("11x mock listening on http://%s/api/v1 (api key %q, org %q)", *addr, s.apiKey, s.orgID)
	log.Fatal(http.ListenAndServe(*addr, s.middleware(mux)))
}

func (s *server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := s.requests.Add(1)
		log.Printf("%s %s", r.Method, r.URL.RequestURI())
		if r.Header.Get("x-api-key") != s.apiKey {
			writeError(w, http.StatusUnauthorized, "INVALID_API_KEY", "API key missing or invalid")
			return
		}
		if s.rateLimitEvery > 0 && n%s.rateLimitEvery == 0 {
			s.rateLimitedTotal.Add(1)
			w.Header().Set("Retry-After", "1")
			w.Header().Set("X-RateLimit-Limit", "600")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10))
			writeJSON(w, http.StatusTooManyRequests, map[string]interface{}{
				"error": "RATE_LIMITED", "message": "Rate limit of 600 requests per minute exceeded", "retryable": true,
			})
			log.Printf("  -> 429 (total %d)", s.rateLimitedTotal.Load())
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"error": code, "message": message})
}

func agentID(i int) string { return fmt.Sprintf("agent.mock%03d", i) }

func (s *server) agentIndex(id string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "agent.mock"))
	if err != nil || !strings.HasPrefix(id, "agent.mock") || n < 0 || n >= s.agents {
		return 0, false
	}
	return n, true
}

func (s *server) requireAgent(w http.ResponseWriter, r *http.Request) (int, bool) {
	idx, ok := s.agentIndex(r.PathValue("agentId"))
	if !ok {
		writeError(w, http.StatusUnauthorized, "INVALID_API_KEY", "agent does not exist or does not belong to your organization")
	}
	return idx, ok
}

func (s *server) listAgents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("orgId") == "" || q.Get("orgId") != s.orgID {
		writeError(w, http.StatusBadRequest, "INVALID_ORG_ID", "orgId is required and must match the API key's organization")
		return
	}
	page := 1
	if p := q.Get("page"); p != "" {
		var err error
		if page, err = strconv.Atoi(p); err != nil || page < 1 {
			writeError(w, http.StatusBadRequest, "INVALID_PAGINATION", "page must be a positive integer")
			return
		}
	}
	const pageSize = 100
	statuses := []string{"ACTIVE", "PAUSED", "ARCHIVED"}
	totalPages := (s.agents + pageSize - 1) / pageSize
	agents := []map[string]interface{}{}
	for i := (page - 1) * pageSize; i < s.agents && i < page*pageSize; i++ {
		agents = append(agents, map[string]interface{}{
			"agentId": agentID(i),
			"name":    fmt.Sprintf("Mock Agent %d", i),
			"status":  statuses[i%len(statuses)],
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"agents": agents,
		"pagination": map[string]interface{}{
			"page": page, "pageSize": pageSize, "totalItems": s.agents, "totalPages": totalPages, "hasMore": page < totalPages,
		},
	})
}

func (s *server) outcomes(w http.ResponseWriter, r *http.Request) {
	idx, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	outcomes := []map[string]interface{}{}
	// The last agent has no enabled outcomes, to exercise empty fan-out responses.
	if idx != s.agents-1 {
		outcomes = append(outcomes,
			map[string]interface{}{"outcomeDefinitionId": fmt.Sprintf("od_%d_interested", idx), "name": "interested"},
			map[string]interface{}{"outcomeDefinitionId": fmt.Sprintf("od_%d_meeting", idx), "name": "meeting_booked"},
		)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"outcomes": outcomes})
}

func (s *server) inputVariables(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAgent(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"inputVariables": []map[string]interface{}{
		{"slug": "account_id", "displayName": "Account ID", "description": "CRM account identifier"},
		{"slug": "first_name", "displayName": "First name", "description": "Contact first name"},
	}})
}

func (s *server) extractedVariables(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAgent(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"extractedVariables": []map[string]interface{}{
		{"slug": "budget", "displayName": "Budget", "description": "Stated budget", "type": "NUMBER"},
		{"slug": "stage", "displayName": "Stage", "description": "Buying stage", "type": "DROPDOWN", "dropdownOptions": []string{"research", "evaluation", "purchase"}},
		{"slug": "callback_at", "displayName": "Callback", "description": "Requested callback time", "type": "DATE/TIME", "datetimeFormat": "YYYY-MM-DD HH:mm", "formatDatetimeInUtc": true},
	}})
}

func parseDate(v string) (time.Time, bool) {
	t, err := time.Parse(dateLayout, v)
	return t, err == nil && t.Format(dateLayout) == v
}

func (s *server) creditUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	today := time.Now().UTC().Truncate(24 * time.Hour)
	if q.Get("month") != "" && (q.Get("startDate") != "" || q.Get("endDate") != "") {
		writeError(w, http.StatusBadRequest, "INVALID_PARAMS", "month is mutually exclusive with startDate/endDate")
		return
	}
	if q.Get("month") != "" || (q.Get("startDate") == "" && q.Get("endDate") == "") {
		writeError(w, http.StatusBadRequest, "UNSUPPORTED_BY_MOCK", "mock serves range mode only")
		return
	}
	start, okStart := parseDate(q.Get("startDate"))
	end, okEnd := parseDate(q.Get("endDate"))
	switch {
	case !okStart || !okEnd:
		writeError(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "startDate and endDate must both be YYYY-MM-DD")
		return
	case start.After(end):
		writeError(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "startDate is after endDate")
		return
	case end.After(today):
		writeError(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "endDate cannot be in the future")
		return
	case end.Sub(start) > 365*24*time.Hour:
		writeError(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "range cannot exceed 366 days")
		return
	}

	agents := []map[string]interface{}{}
	var total float64
	for i := 0; i < s.agents; i++ {
		var spent float64
		var txns int
		for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
			spent += float64((d.Day()*(i+3))%11) + 0.5
			txns += d.Day()%4 + 1
		}
		total += spent
		agents = append(agents, map[string]interface{}{"agentId": agentID(i), "agentName": fmt.Sprintf("Mock Agent %d", i), "spentCredits": spent, "transactionCount": txns})
	}
	if start.Day()%2 == 0 {
		total += 2
		agents = append(agents, map[string]interface{}{"agentId": nil, "agentName": nil, "spentCredits": 2, "transactionCount": 1})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"period":       map[string]interface{}{"type": "range", "startDate": q.Get("startDate"), "endDate": q.Get("endDate")},
		"organization": map[string]interface{}{"allocatedCredits": nil, "spentCredits": total, "remainingCredits": nil, "percentageUsed": nil},
		"agents":       agents,
	})
}

// Sequence ids encode agent, start day and index. Every sequence has two call steps,
// on its start day and the day after, so it matches two daily search windows.
func sequenceID(agent int, day time.Time, i int) string {
	return fmt.Sprintf("call-sequence.%s.%s.%d", agentID(agent), day.Format("20060102"), i)
}

func (s *server) searchConversations(w http.ResponseWriter, r *http.Request) {
	idx, ok := s.requireAgent(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	start, okStart := parseDate(q.Get("start"))
	end, okEnd := parseDate(q.Get("end"))
	if !okStart || !okEnd || start.After(end) {
		writeError(w, http.StatusBadRequest, "INVALID_DATE_RANGE", "start/end must be YYYY-MM-DD with start <= end")
		return
	}
	limit, offset := 100, 0
	var err error
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 500 {
			writeError(w, http.StatusBadRequest, "INVALID_PAGINATION", "limit must be 1-500")
			return
		}
	}
	if v := q.Get("offset"); v != "" {
		if offset, err = strconv.Atoi(v); err != nil || offset < 0 {
			writeError(w, http.StatusBadRequest, "INVALID_PAGINATION", "offset must be >= 0")
			return
		}
	}

	var ids []string
	for d := start.AddDate(0, 0, -1); !d.After(end); d = d.AddDate(0, 0, 1) {
		for i := 0; i < s.sequencesPerDay; i++ {
			ids = append(ids, sequenceID(idx, d, i))
		}
	}
	from := min(offset, len(ids))
	to := min(from+limit, len(ids))
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"sequenceIds": append([]string{}, ids[from:to]...),
		"pagination":  map[string]interface{}{"total": len(ids), "limit": limit, "offset": offset, "hasMore": to < len(ids)},
	})
}

func (s *server) conversationMetadata(w http.ResponseWriter, r *http.Request) {
	sequence := r.PathValue("sequenceId")
	parts := strings.Split(strings.TrimPrefix(sequence, "call-sequence."), ".")
	if len(parts) != 4 {
		writeError(w, http.StatusNotFound, "CONVERSATION_NOT_FOUND", "the sequence does not exist or does not belong to your organization")
		return
	}
	agent := parts[0] + "." + parts[1]
	idx, okAgent := s.agentIndex(agent)
	day, err := time.Parse("20060102", parts[2])
	if !okAgent || err != nil {
		writeError(w, http.StatusNotFound, "CONVERSATION_NOT_FOUND", "the sequence does not exist or does not belong to your organization")
		return
	}

	steps := []map[string]interface{}{}
	for step := 0; step < 2; step++ {
		scheduled := day.AddDate(0, 0, step).Add(time.Duration(9+idx) * time.Hour)
		callID := fmt.Sprintf("call.%s.%d", strings.TrimPrefix(sequence, "call-sequence."), step+1)
		result := map[string]interface{}{
			"resultType":    "Voicemail",
			"summary":       "Left a voicemail.",
			"transcription": "",
			"outcomes":      []interface{}{},
		}
		if step == 1 {
			result = map[string]interface{}{
				"resultType":         "Goal Completed",
				"summary":            "Lead agreed to a demo.",
				"transcription":      "Agent: Hi, this is Julian from Mock Co.\nLead: Hi! Yes, let's book a demo.",
				"extractedVariables": map[string]interface{}{"budget": 25000, "stage": "evaluation"},
				"agentActions":       []map[string]interface{}{{"description": "Booked meeting", "status": "completed", "actionKey": "book_meeting", "completedAt": scheduled.Add(4 * time.Minute).Format(time.RFC3339)}},
				"humanActions":       []interface{}{},
				"outcomes":           []map[string]interface{}{{"name": "meeting_booked", "reasoning": "Lead accepted a demo slot."}},
				"followUpMeetingDetails": map[string]interface{}{
					"meetingStartTime": scheduled.AddDate(0, 0, 2).Format(time.RFC3339),
					"meetingEndTime":   scheduled.AddDate(0, 0, 2).Add(30 * time.Minute).Format(time.RFC3339),
					"hostEmail":        "ae@mock.example",
					"timezone":         "America/New_York",
				},
			}
		}
		steps = append(steps, map[string]interface{}{
			"agentId":              agent,
			"agentName":            fmt.Sprintf("Mock Agent %d", idx),
			"callId":               callID,
			"name":                 "Pat Example",
			"phoneNumber":          "+12025550142",
			"phoneNumberExt":       "",
			"fromPhoneNumber":      "+12025550100",
			"scheduledAt":          scheduled.Format(time.RFC3339),
			"callInitiatedAt":      scheduled.Add(5 * time.Second).Format(time.RFC3339),
			"callEndedAt":          scheduled.Add(3 * time.Minute).Format(time.RFC3339),
			"timezone":             "America/New_York",
			"direction":            "outbound",
			"customInputVariables": map[string]string{"account_id": "acme-123", "first_name": "Pat"},
			"duration":             175,
			"callUrl":              "https://julian.11x.ai/calls/" + callID,
			"rescheduledAt":        nil,
			"callResult":           result,
			"sequence":             map[string]interface{}{"sequenceId": sequence, "lifecycleStatus": "done"},
			"promptVersionId":      "pv_mock_1",
			"attempt":              1,
			"createdAt":            day.Format(time.RFC3339),
			"updatedAt":            scheduled.Add(10 * time.Minute).Format(time.RFC3339),
			"callStatus":           "completed",
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"sequenceId": sequence, "metadata": steps})
}
