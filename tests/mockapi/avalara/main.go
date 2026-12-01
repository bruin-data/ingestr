// Command avalara is a small AvaTax REST v2 mock for exercising the avalara source end to end without
// live credentials. Shapes follow the public swagger (sandbox-rest.avatax.com/swagger/v2/swagger.json).
//
//	go run ./tests/mockapi/avalara -addr 127.0.0.1:8089
//	ingestr ingest --source-uri 'avalara://?account_id=1100012345&license_key=mock&base_url=http://127.0.0.1:8089/api/v2' ...
package main

import (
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

const (
	defaultMaxTop   = 1000
	defaultDateDays = 30
)

type record = map[string]interface{}

type server struct {
	accountID  string
	licenseKey string
	maxTop     int
	now        time.Time

	throttleMu   sync.Mutex
	throttleLeft map[string]int

	companies    []record
	transactions map[string][]record
	nexus        []record
	taxCodes     []record
	items        []record
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8089", "listen address")
	accountID := flag.String("account-id", "1100012345", "accepted Basic auth username (account ID)")
	licenseKey := flag.String("license-key", "mock", "accepted Basic auth password (license key)")
	maxTop := flag.Int("max-top", defaultMaxTop, "largest $top the mock honors; lower it to force multiple pages")
	throttle := flag.Int("throttle", 0, "answer the first N requests to each path with 429 RateLimitExceededError (1723)")
	empty := flag.Bool("empty-reference", false, "serve nexus, tax codes and items as empty sets, e.g. after everything was deleted")
	flag.Parse()

	s := newServer(*accountID, *licenseKey, *maxTop, *throttle, time.Now().UTC())
	if *empty {
		s.nexus, s.taxCodes, s.items = nil, nil, nil
	}
	log.Printf("AvaTax mock listening on http://%s/api/v2", *addr)
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func newServer(accountID, licenseKey string, maxTop, throttle int, now time.Time) *server {
	s := &server{
		accountID:    accountID,
		licenseKey:   licenseKey,
		maxTop:       maxTop,
		now:          now,
		throttleLeft: map[string]int{},
		transactions: map[string][]record{},
	}
	if throttle > 0 {
		for _, p := range []string{"/api/v2/companies", "/api/v2/nexus", "/api/v2/taxcodes", "/api/v2/items"} {
			s.throttleLeft[p] = throttle
		}
	}
	s.seed()
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s", r.Method, r.URL.RequestURI())

	if r.URL.Path == "/api/v2/utilities/ping" {
		writeJSON(w, http.StatusOK, record{"version": "mock", "authenticated": s.authenticated(r), "authenticationType": "AccountIdLicenseKey"})
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "InvalidHttpMethod", "Only GET is mocked.", 0)
		return
	}
	if !s.authenticated(r) {
		writeError(w, http.StatusUnauthorized, "AuthenticationException", "Authentication failed.", 34)
		return
	}
	if s.throttled(r.URL.EscapedPath()) {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "RateLimitExceededError", "The request has exceeded the maximum number of concurrent transactions.", 1723)
		return
	}

	path := r.URL.EscapedPath()
	switch {
	case path == "/api/v2/companies":
		s.list(w, r, s.companies, nil)
	case path == "/api/v2/nexus":
		s.list(w, r, s.nexus, nil)
	case path == "/api/v2/taxcodes":
		s.list(w, r, s.taxCodes, nil)
	case path == "/api/v2/items":
		s.list(w, r, s.items, nil)
	case strings.HasPrefix(path, "/api/v2/companies/") && strings.HasSuffix(path, "/transactions"):
		code := unescapeCode(strings.TrimSuffix(strings.TrimPrefix(path, "/api/v2/companies/"), "/transactions"))
		txs, ok := s.transactions[code]
		if !ok {
			writeError(w, http.StatusNotFound, "EntityNotFoundError", fmt.Sprintf("Company '%s' not found.", code), 4)
			return
		}
		s.list(w, r, txs, s.shapeTransaction)
	default:
		writeError(w, http.StatusNotFound, "EntityNotFoundError", "No mock for "+path, 4)
	}
}

func (s *server) authenticated(r *http.Request) bool {
	user, pass, ok := r.BasicAuth()
	return ok && user == s.accountID && pass == s.licenseKey
}

func (s *server) throttled(path string) bool {
	s.throttleMu.Lock()
	defer s.throttleMu.Unlock()
	if s.throttleLeft[path] > 0 {
		s.throttleLeft[path]--
		return true
	}
	return false
}

// unescapeCode reverses AvaTax's documented path escapes for company and transaction codes.
func unescapeCode(code string) string {
	code, _ = url.PathUnescape(code)
	return strings.NewReplacer(
		"_-ava2f-_", "/",
		"_-ava2b-_", "+",
		"_-ava3f-_", "?",
		"_-ava25-_", "%",
		"_-ava23-_", "#",
	).Replace(code)
}

func (s *server) list(w http.ResponseWriter, r *http.Request, all []record, shape func(record, string) record) {
	q := r.URL.Query()

	clauses, err := parseFilter(q.Get("$filter"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "InvalidQueryField", "Unable to parse filter.", 64, err.Error())
		return
	}
	if shape != nil && !hasField(clauses, "date") {
		// ListTransactionsByCompany: without a `date` criterion only the last 30 days are returned.
		clauses = append(clauses, clause{field: "date", op: "ge", value: s.now.AddDate(0, 0, -defaultDateDays).Format("2006-01-02")})
	}

	var matched []record
	for _, rec := range all {
		ok, err := matches(rec, clauses)
		if err != nil {
			writeError(w, http.StatusBadRequest, "InvalidQueryField", "Unable to parse filter.", 64, err.Error())
			return
		}
		if ok {
			matched = append(matched, rec)
		}
	}

	if ob := q.Get("$orderBy"); ob != "" {
		if err := orderBy(matched, ob); err != nil {
			writeError(w, http.StatusBadRequest, "InvalidQueryField", "Unable to parse $orderBy.", 64, err.Error())
			return
		}
	}

	top, skip := s.maxTop, 0
	if v := q.Get("$top"); v != "" {
		if top, err = strconv.Atoi(v); err != nil || top < 0 {
			writeError(w, http.StatusBadRequest, "InvalidQueryValue", "$top must be a non-negative integer.", 65)
			return
		}
		if top == 0 || top > s.maxTop {
			top = s.maxTop
		}
	}
	if v := q.Get("$skip"); v != "" {
		if skip, err = strconv.Atoi(v); err != nil || skip < 0 {
			writeError(w, http.StatusBadRequest, "InvalidQueryValue", "$skip must be a non-negative integer.", 65)
			return
		}
	}

	end := min(skip+top, len(matched))
	page := []record{}
	if skip < len(matched) {
		page = matched[skip:end]
	}
	if shape != nil {
		shaped := make([]record, len(page))
		for i, rec := range page {
			shaped[i] = shape(rec, q.Get("$include"))
		}
		page = shaped
	}

	resp := record{"@recordsetCount": len(matched), "value": page}
	if end < len(matched) {
		next := url.Values{}
		for k, v := range q {
			next[k] = v
		}
		next.Set("$top", strconv.Itoa(top))
		next.Set("$skip", strconv.Itoa(end))
		resp["@nextLink"] = r.URL.Path + "?" + next.Encode()
	}
	writeJSON(w, http.StatusOK, resp)
}

// shapeTransaction applies $include: lines and summary are only returned when asked for.
func (s *server) shapeTransaction(tx record, include string) record {
	inc := map[string]bool{}
	for _, part := range strings.Split(include, ",") {
		inc[strings.ToLower(strings.TrimSpace(part))] = true
	}
	withSummary := inc["summary"]
	withDetails := inc["details"] || withSummary
	withLines := inc["lines"] || withDetails

	out := record{}
	for k, v := range tx {
		switch k {
		case "lines":
			if !withLines {
				continue
			}
			if !withDetails {
				var stripped []record
				for _, l := range v.([]record) {
					c := record{}
					for lk, lv := range l {
						if lk != "details" {
							c[lk] = lv
						}
					}
					stripped = append(stripped, c)
				}
				v = stripped
			}
		case "summary":
			if !withSummary {
				continue
			}
		}
		out[k] = v
	}
	return out
}

type clause struct {
	field string
	op    string
	value string
}

func parseFilter(f string) ([]clause, error) {
	f = strings.TrimSpace(f)
	if f == "" {
		return nil, nil
	}
	var out []clause
	for _, part := range strings.Split(f, " and ") {
		fields := strings.Fields(part)
		if len(fields) != 3 {
			return nil, fmt.Errorf("the mock only supports `field op value` clauses joined by `and`, got %q", part)
		}
		op := strings.ToLower(fields[1])
		switch op {
		case "eq", "ne", "gt", "ge", "lt", "le":
		default:
			return nil, fmt.Errorf("unsupported operator %q", fields[1])
		}
		out = append(out, clause{field: fields[0], op: op, value: strings.Trim(fields[2], "'\"")})
	}
	return out, nil
}

func hasField(clauses []clause, field string) bool {
	for _, c := range clauses {
		if strings.EqualFold(c.field, field) {
			return true
		}
	}
	return false
}

func matches(rec record, clauses []clause) (bool, error) {
	for _, c := range clauses {
		raw, ok := lookup(rec, c.field)
		if !ok {
			return false, fmt.Errorf("the field named '%s' could not be found", c.field)
		}
		cmp, err := compare(raw, c.value)
		if err != nil {
			return false, fmt.Errorf("field '%s': %w", c.field, err)
		}
		var ok2 bool
		switch c.op {
		case "eq":
			ok2 = cmp == 0
		case "ne":
			ok2 = cmp != 0
		case "gt":
			ok2 = cmp > 0
		case "ge":
			ok2 = cmp >= 0
		case "lt":
			ok2 = cmp < 0
		case "le":
			ok2 = cmp <= 0
		}
		if !ok2 {
			return false, nil
		}
	}
	return true, nil
}

func lookup(rec record, field string) (interface{}, bool) {
	for k, v := range rec {
		if strings.EqualFold(k, field) {
			return v, true
		}
	}
	return nil, false
}

var timeLayouts = []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02"}

func parseTime(v string) (time.Time, bool) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func compare(raw interface{}, literal string) (int, error) {
	switch v := raw.(type) {
	case int:
		return compareInt(int64(v), literal)
	case int64:
		return compareInt(v, literal)
	case string:
		if t, ok := parseTime(v); ok {
			lt, ok := parseTime(literal)
			if !ok {
				return 0, fmt.Errorf("%q is not a date", literal)
			}
			return t.Compare(lt), nil
		}
		return strings.Compare(v, literal), nil
	default:
		return 0, fmt.Errorf("not filterable")
	}
}

func compareInt(v int64, literal string) (int, error) {
	n, err := strconv.ParseInt(literal, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not an integer", literal)
	}
	switch {
	case v < n:
		return -1, nil
	case v > n:
		return 1, nil
	}
	return 0, nil
}

func orderBy(recs []record, spec string) error {
	parts := strings.Fields(spec)
	if len(parts) == 0 || len(parts) > 2 {
		return fmt.Errorf("the mock supports a single `field [ASC|DESC]` sort, got %q", spec)
	}
	desc := len(parts) == 2 && strings.EqualFold(parts[1], "desc")
	var sortErr error
	sort.SliceStable(recs, func(i, j int) bool {
		a, _ := lookup(recs[i], parts[0])
		b, ok := lookup(recs[j], parts[0])
		if !ok {
			sortErr = fmt.Errorf("the field named '%s' could not be found", parts[0])
			return false
		}
		c, err := compare(a, fmt.Sprint(b))
		if err != nil {
			sortErr = err
			return false
		}
		if desc {
			return c > 0
		}
		return c < 0
	})
	return sortErr
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError renders AvaTax's ErrorResult envelope.
func writeError(w http.ResponseWriter, status int, code, message string, number int, description ...string) {
	desc := message
	if len(description) > 0 {
		desc = description[0]
	}
	writeJSON(w, status, record{
		"error": record{
			"code":    code,
			"message": message,
			"target":  "HttpRequest",
			"details": []record{{
				"code":        code,
				"number":      number,
				"message":     message,
				"description": desc,
				"faultCode":   "Client",
				"helpLink":    "http://developer.avalara.com/avatax/errors/" + code,
				"severity":    "Error",
			}},
		},
	})
}

func (s *server) seed() {
	day := func(daysAgo int) string { return s.now.AddDate(0, 0, -daysAgo).Format("2006-01-02") }
	ts := func(daysAgo int) string { return s.now.AddDate(0, 0, -daysAgo).Format("2006-01-02T15:04:05") }

	s.companies = []record{
		{"id": 7001, "accountId": 1100012345, "companyCode": "DEFAULT", "name": "Joann Retail Inc", "isDefault": true, "isActive": true, "defaultCountry": "US", "baseCurrencyCode": "USD", "taxpayerIdNumber": "123456789", "isTest": false, "createdDate": ts(900), "modifiedDate": ts(40)},
		{"id": 7002, "accountId": 1100012345, "companyCode": "JOANN/WEST", "name": "Joann West LLC", "isDefault": false, "isActive": true, "defaultCountry": "US", "baseCurrencyCode": "USD", "parentCompanyId": 7001, "createdDate": ts(500), "modifiedDate": ts(10)},
		{"id": 7003, "accountId": 1100012345, "companyCode": "Joann Canada", "name": "Joann Canada ULC", "isDefault": false, "isActive": false, "defaultCountry": "CA", "baseCurrencyCode": "CAD", "createdDate": ts(300), "modifiedDate": ts(300)},
	}

	mkTx := func(id, companyID int, code, status, docType string, txDaysAgo, modDaysAgo int, region string, amount float64) record {
		rate := 0.101
		tax := float64(int(amount*rate*100+0.5)) / 100
		lineID := int64(id)*10 + 1
		return record{
			"id": int64(id), "code": code, "companyId": companyID, "date": day(txDaysAgo), "taxDate": ts(txDaysAgo),
			"status": status, "type": docType, "currencyCode": "USD", "customerCode": "CUST-" + strconv.Itoa(id%7),
			"reconciled": false, "locked": false, "version": 1, "region": region, "country": "US",
			"totalAmount": amount, "totalExempt": 0.0, "totalDiscount": 0.0, "totalTax": tax, "totalTaxable": amount, "totalTaxCalculated": tax,
			"modifiedDate": ts(modDaysAgo), "modifiedUserId": 55,
			"lines": []record{{
				"id": lineID, "transactionId": int64(id), "lineNumber": "1", "itemCode": "YARN-001", "taxCode": "P0000000",
				"quantity": 1.0, "lineAmount": amount, "tax": tax, "taxableAmount": amount, "taxCalculated": tax, "isItemTaxable": true,
				"details": []record{
					{"id": lineID*10 + 1, "transactionLineId": lineID, "transactionId": int64(id), "country": "US", "region": region, "jurisType": "STA", "jurisName": "WASHINGTON", "rate": 0.065, "tax": float64(int(amount*0.065*100+0.5)) / 100, "taxableAmount": amount, "taxName": "WA STATE TAX"},
					{"id": lineID*10 + 2, "transactionLineId": lineID, "transactionId": int64(id), "country": "US", "region": region, "jurisType": "CIT", "jurisName": "SEATTLE", "rate": 0.036, "tax": tax - float64(int(amount*0.065*100+0.5))/100, "taxableAmount": amount, "taxName": "WA CITY TAX"},
				},
			}},
			"summary": []record{
				{"country": "US", "region": region, "jurisType": "State", "jurisName": "WASHINGTON", "taxName": "WA STATE TAX", "rate": 0.065, "taxable": amount},
				{"country": "US", "region": region, "jurisType": "City", "jurisName": "SEATTLE", "taxName": "WA CITY TAX", "rate": 0.036, "taxable": amount},
			},
		}
	}

	var def []record
	for i := 0; i < 5; i++ {
		def = append(def, mkTx(900001+i, 7001, fmt.Sprintf("INV-%04d", i+1), "Committed", "SalesInvoice", 5+i, 2+i, "WA", 100+float64(i)*10))
	}
	// Dated a year ago (outside the 30-day default) but adjusted recently: only a `date ge` filter returns it.
	def = append(def, mkTx(900010, 7001, "INV-OLD-ADJ", "Committed", "SalesInvoice", 365, 1, "WA", 250))
	def = append(def, mkTx(900011, 7001, "INV-VOID", "Cancelled", "SalesInvoice", 20, 3, "WA", 75))
	def = append(def, mkTx(900012, 7001, "RET-0001", "Committed", "ReturnInvoice", 8, 8, "WA", -40))
	s.transactions["DEFAULT"] = def

	s.transactions["JOANN/WEST"] = []record{
		mkTx(910001, 7002, "W-INV-1", "Committed", "SalesInvoice", 3, 3, "CA", 500),
		mkTx(910002, 7002, "W-INV-2", "Saved", "SalesInvoice", 60, 45, "CA", 80.25),
	}
	s.transactions["Joann Canada"] = []record{}

	s.nexus = []record{
		{"id": 81001, "companyId": 7001, "country": "US", "region": "WA", "jurisTypeId": "STA", "jurisdictionTypeId": "State", "jurisCode": "53", "jurisName": "WASHINGTON", "effectiveDate": "2015-01-01", "endDate": "9999-12-31", "nexusTypeId": "SalesOrSellersUseTax", "sourcing": "Destination", "hasLocalNexus": true, "localNexusTypeId": "All", "streamlinedSalesTax": true, "createdDate": ts(900), "modifiedDate": ts(400)},
		{"id": 81002, "companyId": 7001, "country": "US", "region": "CA", "jurisTypeId": "STA", "jurisdictionTypeId": "State", "jurisCode": "06", "jurisName": "CALIFORNIA", "effectiveDate": "2018-07-01", "nexusTypeId": "SalesOrSellersUseTax", "sourcing": "Mixed", "hasLocalNexus": false, "localNexusTypeId": nil, "createdDate": ts(800), "modifiedDate": ts(30)},
		{"id": 81003, "companyId": 7002, "country": "US", "region": "CA", "jurisTypeId": "STA", "jurisdictionTypeId": "State", "jurisCode": "06", "jurisName": "CALIFORNIA", "effectiveDate": "2019-01-01", "nexusTypeId": "SalesOrSellersUseTax", "sourcing": "Mixed", "createdDate": ts(500), "modifiedDate": ts(500)},
	}

	s.taxCodes = []record{
		{"id": 52001, "companyId": 7001, "taxCode": "JOANN-FABRIC", "taxCodeTypeId": "P", "description": "Fabric by the yard", "parentTaxCode": "P0000000", "isPhysical": true, "goodsServiceCode": 0, "isActive": true, "isSSTCertified": false, "createdDate": ts(700), "modifiedDate": ts(90)},
		{"id": 52002, "companyId": 7001, "taxCode": "JOANN-CLASS", "taxCodeTypeId": "S", "description": "In-store craft classes", "parentTaxCode": "S0000000", "isPhysical": false, "goodsServiceCode": 0, "isActive": false, "isSSTCertified": false, "createdDate": ts(600), "modifiedDate": ts(15)},
	}

	for i := 0; i < 5; i++ {
		s.items = append(s.items, record{
			"id": int64(3000001 + i), "companyId": 7001 + i%2, "itemCode": fmt.Sprintf("SKU-%03d", i+1), "taxCode": "P0000000",
			"description": fmt.Sprintf("Craft item %d", i+1), "itemGroup": "Crafts", "category": "Supplies",
			"createdDate": ts(200 - i), "modifiedDate": ts(10 + i),
			"parameters": []record{{"name": "ProductWeight", "value": strconv.Itoa(i + 1), "unit": "pound"}},
			"tags":       []record{{"tagName": "seasonal"}},
		})
	}
}
