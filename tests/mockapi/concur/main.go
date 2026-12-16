// Command concur is a small SAP Concur Invoice API mock for exercising the concur source end to end
// without live credentials. Shapes follow developer.concur.com and the v3 swagger files.
//
//	go run ./tests/mockapi/concur -addr 127.0.0.1:8090
//	ingestr ingest --source-uri 'concur://?client_id=mock&client_secret=mock&refresh_token=mock&base_url=http://127.0.0.1:8090' ...
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type record = map[string]any

type server struct {
	clientID, clientSecret, refreshToken string
	selfURL                              string
	pageSize                             int

	digests   []record
	invoices  map[string]record
	pos       map[string]record
	receipts  []record
	vendors   []record
	payments  []record
	localized map[string][]record
}

const accessToken = "mock-access-token"

func main() {
	addr := flag.String("addr", "127.0.0.1:8090", "listen address")
	clientID := flag.String("client-id", "mock", "accepted client_id")
	clientSecret := flag.String("client-secret", "mock", "accepted client_secret")
	refreshToken := flag.String("refresh-token", "mock", "accepted refresh_token")
	pageSize := flag.Int("page-size", 1000, "largest v3 page the mock returns; lower it to force multiple pages")
	flag.Parse()

	s := newServer(*clientID, *clientSecret, *refreshToken, "http://"+*addr, *pageSize)
	log.Printf("Concur mock listening on http://%s", *addr)
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func newServer(clientID, clientSecret, refreshToken, selfURL string, pageSize int) *server {
	s := &server{
		clientID: clientID, clientSecret: clientSecret, refreshToken: refreshToken,
		selfURL: selfURL, pageSize: pageSize,
		invoices: map[string]record{}, pos: map[string]record{}, localized: map[string][]record{},
	}

	// 25 invoices modified every 3 days from 2024-01-01; inv-005 and inv-017 are deleted.
	base := time.Date(2024, 1, 1, 9, 30, 0, 0, time.UTC)
	for i := 1; i <= 25; i++ {
		id := fmt.Sprintf("inv-%03d", i)
		modified := base.AddDate(0, 0, (i-1)*3)
		deleted := i == 5 || i == 17
		po := fmt.Sprintf("PO-%d", 100+i%5)
		if i == 25 {
			po = "PO-999" // referenced, but Concur has no such purchase order
		}
		total := fmt.Sprintf("%d.50", 100*i)
		s.digests = append(s.digests, record{
			"ID": "digest-" + id, "PaymentRequestId": id, "URI": selfURL + "/api/v3.0/invoice/paymentrequestdigests/digest-" + id,
			"InvoiceNumber": fmt.Sprintf("V-%04d", i), "VendorName": fmt.Sprintf("Vendor %d", i%7), "Total": total,
			"CurrencyCode": "USD", "ApprovalStatusCode": "A_APPR", "PaymentStatusCode": "P_PAID",
			"CreateDate":       modified.AddDate(0, 0, -2).Format("2006-01-02T15:04:05"),
			"LastModifiedDate": modified.Format("2006-01-02T15:04:05"), "IsDeleted": deleted,
			"PurchaseOrderNumber": po,
		})
		grn := fmt.Sprintf("GR-%03d", i)
		s.invoices[id] = record{
			"ID": id, "InvoiceNumber": fmt.Sprintf("V-%04d", i), "InvoiceAmount": total, "CurrencyCode": "USD",
			"PurchaseOrderNumber": po, "IsPaymentRequestDeleted": deleted, "ApprovalStatus": "A_APPR",
			"LineItems": record{"LineItem": []any{
				record{
					"LineItemId": id + "-1", "PurchaseOrderNumber": po, "Description": "Widgets", "Quantity": "2", "TotalPrice": total,
					"MatchedPurchaseOrderReceipts": []any{record{"GoodsReceiptNumber": grn}},
					"Allocations":                  record{"Allocation": []any{record{"Percentage": "100", "Custom1": "CC-10"}}},
				},
			}},
		}
		s.receipts = append(s.receipts, record{
			"ID": "rcpt-" + grn, "PurchaseOrderNumber": po, "LineItemExternalID": "L1", "GoodsReceiptNumber": grn,
			"ReceivedDate": modified.Format("2006-01-02"), "ReceivedQuantity": "2", "Deleted": false,
		})
	}
	// A receipt on PO-100 that no invoice line is matched to.
	s.receipts = append(s.receipts, record{
		"ID": "rcpt-GR-EXTRA", "PurchaseOrderNumber": "PO-100", "LineItemExternalID": "L2",
		"GoodsReceiptNumber": "GR-EXTRA", "ReceivedDate": "2024-03-20", "ReceivedQuantity": "1", "Deleted": false,
	})
	for i := 100; i <= 104; i++ {
		n := fmt.Sprintf("PO-%d", i)
		status := "Transmitted"
		if i%2 == 0 {
			status = "Closed"
		}
		s.pos[n] = record{
			"ID": "po-id-" + strconv.Itoa(i), "PurchaseOrderNumber": n, "Status": status, "CurrencyCode": "USD",
			"LineItem": []any{record{"ExternalID": "L1", "Description": "Widgets", "Quantity": "2"}},
		}
	}
	for i := 1; i <= 7; i++ {
		s.vendors = append(s.vendors, record{
			"ID": fmt.Sprintf("vendor-%d", i), "VendorCode": fmt.Sprintf("V%03d", i),
			"VendorName": fmt.Sprintf("Vendor %d", i%7), "AddressCode": "MAIN", "Approved": strconv.FormatBool(i != 3),
		})
	}
	// 520 payments, one per 4 hours from 2024-01-01, so a full read needs two 500-row pages.
	for i := 0; i < 520; i++ {
		s.payments = append(s.payments, record{
			"requestId": fmt.Sprintf("pay-%04d", i), "invoiceNumber": fmt.Sprintf("V-%04d", i%25+1),
			"paymentStatus": "PAID", "paymentAmount": json.Number(fmt.Sprintf("%d.25", 50+i)),
			"paymentStatusDate": base.Add(time.Duration(i) * 4 * time.Hour).Format("2006-01-02"),
		})
	}
	codes := map[string][]string{
		"approvalStatus": {"A_APPR", "A_PEND"}, "paymentStatus": {"P_PAID", "P_NOTP"}, "expenseType": {"OFFSP"},
		"ledgerCode": {"DEFAULT"}, "dataSourceCode": {"API"}, "payMethod": {"ACH"},
		"receiptConfirmation": {"NONE"}, "unitOfMeasure": {"EA"},
	}
	for typ, cs := range codes {
		for _, c := range cs {
			s.localized[typ] = append(s.localized[typ], record{"Code": c, "LocalizedValue": c + " value"})
		}
	}
	return s
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf("%s %s", r.Method, r.URL.RequestURI())
	if r.Method == http.MethodPost && r.URL.Path == "/oauth2/v0/token" {
		s.token(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+accessToken {
		writeJSON(w, http.StatusUnauthorized, record{"Message": "invalid token"})
		return
	}
	q := r.URL.Query()
	p := r.URL.Path
	switch {
	case p == "/api/v3.0/invoice/paymentrequestdigests":
		s.page(w, p, q.Get("offset"), q.Get("limit"), filterDigests(s.digests, q.Get("lastModifiedDateAfter"), q.Get("lastModifiedDateBefore")))
	case strings.HasPrefix(p, "/api/v3.0/invoice/paymentrequest/"):
		s.byKey(w, s.invoices, strings.TrimPrefix(p, "/api/v3.0/invoice/paymentrequest/"))
	case strings.HasPrefix(p, "/api/v3.0/invoice/purchaseorders/"):
		s.byKey(w, s.pos, strings.TrimPrefix(p, "/api/v3.0/invoice/purchaseorders/"))
	case p == "/api/v3.0/invoice/purchaseorderreceipts":
		// SAP's sample collection lists receipts by purchaseOrderNumber alone; goodsReceiptNumber narrows it.
		if q.Get("purchaseOrderNumber") == "" {
			writeJSON(w, http.StatusBadRequest, record{"Message": "purchaseOrderNumber is required"})
			return
		}
		var items []record
		for _, rc := range s.receipts {
			grn := q.Get("goodsReceiptNumber")
			if rc["PurchaseOrderNumber"] == q.Get("purchaseOrderNumber") && (grn == "" || rc["GoodsReceiptNumber"] == grn) {
				items = append(items, rc)
			}
		}
		s.page(w, p, q.Get("offset"), q.Get("limit"), items)
	case p == "/api/v3.1/invoice/vendors":
		s.page(w, p, q.Get("offset"), q.Get("limit"), s.vendors)
	case p == "/api/v3.0/invoice/localizeddata":
		lang := q.Get("langCode")
		if lang == "" {
			lang = "en"
		}
		var items []any
		for _, rec := range s.localized[q.Get("type")] {
			items = append(items, record{"Code": rec["Code"], "LocalizedValue": rec["LocalizedValue"], "LangCode": lang})
		}
		writeJSON(w, http.StatusOK, record{"LocalizationData": items, "TotalCount": len(items)})
	case p == "/invoice/payment-confirmation/v4/payments" && r.Method == http.MethodGet:
		s.payments4(w, q.Get("page"), q.Get("limit"), q.Get("payStatusFromDate"), q.Get("payStatusToDate"))
	default:
		writeJSON(w, http.StatusNotFound, record{"Message": "not found"})
	}
}

func (s *server) token(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("grant_type") != "refresh_token" || r.FormValue("client_id") != s.clientID ||
		r.FormValue("client_secret") != s.clientSecret || r.FormValue("refresh_token") != s.refreshToken {
		writeJSON(w, http.StatusUnauthorized, record{"error": "invalid_grant", "error_description": "refresh token is invalid or expired"})
		return
	}
	writeJSON(w, http.StatusOK, record{
		"access_token": accessToken, "token_type": "Bearer", "expires_in": "3600",
		"refresh_token": s.refreshToken, "geolocation": s.selfURL,
	})
}

// filterDigests treats After as inclusive and Before as exclusive, both on whole dates.
func filterDigests(all []record, after, before string) []record {
	var out []record
	for _, d := range all {
		day := d["LastModifiedDate"].(string)[:10]
		if (after == "" || day >= after) && (before == "" || day < before) {
			out = append(out, d)
		}
	}
	return out
}

// page serves a v3 collection. Like Concur, NextPage points at www.concursolutions.com, not this host.
func (s *server) page(w http.ResponseWriter, path, offsetParam, limitParam string, items []record) {
	offset, _ := strconv.Atoi(offsetParam)
	limit, err := strconv.Atoi(limitParam)
	if err != nil || limit <= 0 {
		limit = 25
	}
	limit = min(limit, s.pageSize)
	end := min(offset+limit, len(items))
	pageItems := []any{}
	for _, it := range items[min(offset, len(items)):end] {
		pageItems = append(pageItems, it)
	}
	next := ""
	if end < len(items) {
		next = fmt.Sprintf("https://www.concursolutions.com%s?offset=%d&limit=%d", path, end, limit)
	}
	writeJSON(w, http.StatusOK, record{"Items": pageItems, "NextPage": next, "TotalCount": len(items)})
}

func (s *server) byKey(w http.ResponseWriter, m map[string]record, key string) {
	if rec, ok := m[key]; ok {
		writeJSON(w, http.StatusOK, rec)
		return
	}
	writeJSON(w, http.StatusNotFound, record{"Message": "not found"})
}

func (s *server) payments4(w http.ResponseWriter, pageParam, limitParam, from, to string) {
	page, err := strconv.Atoi(pageParam)
	if err != nil || page < 1 {
		page = 1
	}
	limit, err := strconv.Atoi(limitParam)
	if err != nil || limit < 1 || limit > 500 {
		limit = 500
	}
	var matched []any
	for _, p := range s.payments {
		day := p["paymentStatusDate"].(string)
		if (from == "" || day >= from) && (to == "" || day <= to) {
			matched = append(matched, p)
		}
	}
	start := min((page-1)*limit, len(matched))
	writeJSON(w, http.StatusOK, record{"paymentsList": matched[start:min(start+limit, len(matched))]})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
