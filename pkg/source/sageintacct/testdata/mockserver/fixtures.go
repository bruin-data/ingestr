package main

import "strings"

type obj = map[string]any

func ref(key, id, path string) obj {
	return obj{"key": key, "id": id, "href": "/objects/" + path + "/" + key}
}

func audit(created, modified string) obj {
	return obj{
		"createdDateTime":  created,
		"modifiedDateTime": modified,
		"createdByUser":    ref("1", "Admin", "company-config/user"),
		"modifiedByUser":   ref("1", "Admin", "company-config/user"),
	}
}

func dims(location, department string) obj {
	d := obj{}
	if location != "" {
		d["location"] = ref(location, "L"+location, "company-config/location")
	}
	if department != "" {
		d["department"] = ref(department, "D"+department, "company-config/department")
	}
	return d
}

// fixtures holds a small company with two entities (US-100, UK-200). Field names and shapes follow
// the object schemas and examples in the published REST OpenAPI spec.
func fixtures() (map[string]*object, map[string]bool) {
	defs := map[string]struct {
		module    string
		writeOnly []string
		records   []obj
	}{
		"company-config/entity": {records: []obj{
			{"key": "1", "id": "US-100", "name": "Mock US", "baseCurrency": "USD", "status": "active", "isRoot": false, "audit": audit("2024-01-02T10:00:00Z", "2024-11-02T10:00:00Z")},
			{"key": "2", "id": "UK-200", "name": "Mock UK", "baseCurrency": "GBP", "status": "active", "isRoot": false, "audit": audit("2024-01-02T10:00:00Z", "2025-01-12T08:30:00Z")},
		}},
		"company-config/location": {records: []obj{
			{"key": "1", "id": "L1", "name": "New York", "status": "active", "parent": nil, "audit": audit("2024-01-02T10:00:00Z", "2024-06-01T00:00:00Z"), "_entity": "US-100"},
			{"key": "2", "id": "L2", "name": "London", "status": "active", "parent": nil, "audit": audit("2024-01-02T10:00:00Z", "2025-01-20T00:00:00Z"), "_entity": "UK-200"},
			{"key": "3", "id": "L3", "name": "Closed Office", "status": "inactive", "parent": ref("1", "L1", "company-config/location"), "audit": audit("2024-01-02T10:00:00Z", "2025-02-02T00:00:00Z"), "_entity": "US-100"},
		}},
		"company-config/department": {records: []obj{
			{"key": "1", "id": "D1", "name": "Sales", "status": "active", "reportTitle": "Sales", "supervisor": ref("7", "E7", "company-config/employee"), "audit": audit("2024-01-02T10:00:00Z", "2024-03-01T00:00:00Z")},
			{"key": "2", "id": "D2", "name": "Engineering", "status": "active", "reportTitle": nil, "supervisor": ref("8", "E8", "company-config/employee"), "audit": audit("2024-01-02T10:00:00Z", "2025-01-15T12:00:00Z")},
			{"key": "3", "id": "D3", "name": "Old Ops", "status": "inactive", "reportTitle": nil, "supervisor": nil, "audit": audit("2024-01-02T10:00:00Z", "2025-02-10T00:00:00Z")},
		}},
		"company-config/class": {records: []obj{
			{"key": "1", "id": "C-ENT", "name": "Enterprise", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2024-05-01T00:00:00Z")},
			{"key": "2", "id": "C-SMB", "name": "SMB", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2025-01-03T00:00:00Z")},
		}},
		"projects/project": {records: []obj{
			{"key": "11", "id": "P-11", "name": "Platform rebuild", "status": "active", "startDate": "2025-01-01", "endDate": nil, "customer": ref("21", "CUST-21", "accounts-receivable/customer"), "audit": audit("2024-12-01T10:00:00Z", "2025-01-25T00:00:00Z"), "_entity": "US-100"},
			{"key": "12", "id": "P-12", "name": "UK rollout", "status": "active", "startDate": "2025-02-01", "endDate": "2025-06-30", "customer": nil, "audit": audit("2025-01-28T10:00:00Z", "2025-02-05T00:00:00Z"), "_entity": "UK-200"},
		}},
		"general-ledger/account": {records: []obj{
			{"key": "100", "id": "1000", "name": "Cash", "accountType": "balanceSheet", "normalBalance": "debit", "closingType": "nonClosingAccount", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2024-01-02T10:00:00Z")},
			{"key": "120", "id": "1200", "name": "Accounts Receivable", "accountType": "balanceSheet", "normalBalance": "debit", "closingType": "nonClosingAccount", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2025-01-05T09:00:00Z")},
			{"key": "200", "id": "2000", "name": "Accounts Payable", "accountType": "balanceSheet", "normalBalance": "credit", "closingType": "nonClosingAccount", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2025-01-05T09:00:00Z")},
			{"key": "400", "id": "4000", "name": "Revenue", "accountType": "incomeStatement", "normalBalance": "credit", "closingType": "closingAccount", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2025-02-01T00:00:00Z")},
			{"key": "610", "id": "6100", "name": "Software", "accountType": "incomeStatement", "normalBalance": "debit", "closingType": "closingAccount", "status": "inactive", "audit": audit("2024-01-02T10:00:00Z", "2025-02-14T16:45:10Z")},
		}},
		"general-ledger/reporting-period": {records: []obj{
			{"key": "1", "id": "January 2025", "startDate": "2025-01-01", "endDate": "2025-01-31", "reportingPeriodType": "month", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2024-01-02T10:00:00Z")},
			{"key": "2", "id": "February 2025", "startDate": "2025-02-01", "endDate": "2025-02-28", "reportingPeriodType": "month", "status": "active", "audit": audit("2024-01-02T10:00:00Z", "2024-01-02T10:00:00Z")},
		}},
		"general-ledger/journal-entry": {records: []obj{
			{"key": "501", "id": "501", "txnNumber": "1", "glJournal": ref("1", "GJ", "general-ledger/journal"), "description": "January revenue", "postingDate": "2025-01-15", "state": "posted", "lines": []any{}, "audit": audit("2025-01-15T09:00:00Z", "2025-01-15T09:00:00Z"), "_entity": "US-100"},
			{"key": "502", "id": "502", "txnNumber": "2", "glJournal": ref("1", "GJ", "general-ledger/journal"), "description": "Software accrual", "postingDate": "2025-02-03", "state": "posted", "lines": []any{}, "audit": audit("2025-02-03T09:00:00Z", "2025-02-04T11:00:00Z"), "_entity": "US-100"},
			{"key": "503", "id": "503", "txnNumber": "3", "glJournal": ref("1", "GJ", "general-ledger/journal"), "description": "Draft UK accrual", "postingDate": "2025-02-03", "state": "draft", "lines": []any{}, "audit": audit("2025-02-03T09:00:00Z", "2025-02-03T09:00:00Z"), "_entity": "UK-200"},
		}},
		"general-ledger/journal-entry-line": {records: []obj{
			jeLine("5011", "501", "1", "debit", "1200", "120", "1500.00", "2025-01-15", "posted", "1", "1", "USD"),
			jeLine("5012", "501", "2", "credit", "4000", "400", "1500.00", "2025-01-15", "posted", "1", "1", "USD"),
			jeLine("5013", "501", "3", "debit", "1200", "120", "250.50", "2025-01-15", "posted", "1", "1", "USD"),
			jeLine("5014", "501", "4", "credit", "4000", "400", "250.50", "2025-01-15", "posted", "1", "1", "USD"),
			withProject(jeLine("5021", "502", "1", "debit", "6100", "610", "99.99", "2025-02-03", "posted", "1", "2", "USD"), "11"),
			withProject(jeLine("5022", "502", "2", "credit", "2000", "200", "99.99", "2025-02-03", "posted", "1", "2", "USD"), "11"),
			jeLine("5031", "503", "1", "debit", "6100", "610", "10.00", "2025-02-03", "draft", "2", "2", "GBP"),
			jeLine("5032", "503", "2", "credit", "2000", "200", "10.00", "2025-02-03", "draft", "2", "2", "GBP"),
		}},
		"accounts-receivable/customer": {writeOnly: []string{"taxId"}, records: []obj{
			{"key": "21", "id": "CUST-21", "name": "Acme Corp", "status": "active", "creditLimit": "50000.00", "isOnHold": false, "taxId": nil, "parent": nil, "contacts": obj{"default": obj{"key": "301", "id": "Acme AP", "href": "/objects/company-config/contact/301", "email1": "ap@acme.example", "mailingAddress": obj{"city": "New York", "country": "United States"}}}, "audit": audit("2024-02-01T10:00:00Z", "2025-01-10T14:20:00Z")},
			{"key": "22", "id": "CUST-22", "name": "Globex Ltd", "status": "active", "creditLimit": nil, "isOnHold": true, "taxId": nil, "parent": ref("21", "CUST-21", "accounts-receivable/customer"), "contacts": obj{"default": obj{"key": "302", "id": "Globex", "href": "/objects/company-config/contact/302", "email1": nil, "mailingAddress": obj{"city": "London", "country": "United Kingdom"}}}, "audit": audit("2024-03-01T10:00:00Z", "2025-02-11T09:00:00Z"), "_entity": "UK-200"},
			{"key": "23", "id": "CUST-23", "name": "Private Initech", "status": "inactive", "creditLimit": "1000.00", "isOnHold": false, "taxId": nil, "parent": nil, "contacts": obj{"default": obj{"key": "303", "id": "Initech", "href": "/objects/company-config/contact/303", "email1": "x@initech.example", "mailingAddress": obj{"city": "Austin", "country": "United States"}}}, "audit": audit("2024-03-01T10:00:00Z", "2025-02-12T09:00:00Z"), "_entity": "US-100", "_private": true},
		}},
		"accounts-payable/vendor": {records: []obj{
			{"key": "31", "id": "V-31", "name": "Cloud Hosting Inc", "status": "active", "vendorType": ref("1", "Supplier", "accounts-payable/vendor-type"), "isOnHold": false, "audit": audit("2024-02-01T10:00:00Z", "2025-01-03T10:00:00Z")},
			{"key": "32", "id": "V-32", "name": "Office Supplies Ltd", "status": "active", "vendorType": nil, "isOnHold": false, "audit": audit("2024-02-01T10:00:00Z", "2025-02-20T10:00:00Z"), "_entity": "UK-200"},
		}},
		"accounts-receivable/invoice": {records: []obj{
			{"key": "41", "id": "41", "invoiceNumber": "INV-0041", "customer": ref("21", "CUST-21", "accounts-receivable/customer"), "invoiceDate": "2025-01-15", "dueDate": "2025-02-14", "state": "posted", "invoiceSummary": obj{"totalAmount": "1750.50", "totalDue": "750.50", "totalPaid": "1000.00"}, "currency": obj{"baseCurrency": "USD", "txnCurrency": "USD"}, "lines": []any{}, "audit": audit("2025-01-15T09:05:00Z", "2025-02-01T12:00:00Z"), "_entity": "US-100"},
			{"key": "42", "id": "42", "invoiceNumber": "INV-0042", "customer": ref("22", "CUST-22", "accounts-receivable/customer"), "invoiceDate": "2025-02-10", "dueDate": "2025-03-12", "state": "draft", "invoiceSummary": obj{"totalAmount": "400.00", "totalDue": "400.00", "totalPaid": "0.00"}, "currency": obj{"baseCurrency": "GBP", "txnCurrency": "GBP"}, "lines": []any{}, "audit": audit("2025-02-10T09:05:00Z", "2025-02-10T09:05:00Z"), "_entity": "UK-200"},
		}},
		"accounts-receivable/invoice-line": {records: []obj{
			{"key": "411", "id": "411", "invoice": ref("41", "41", "accounts-receivable/invoice"), "lineNumber": 1, "glAccount": ref("400", "4000", "general-ledger/account"), "txnAmount": "1500.00", "baseAmount": "1500.00", "memo": "Subscription", "dimensions": dims("1", "1"), "audit": audit("2025-01-15T09:05:00Z", "2025-01-15T09:05:00Z"), "_entity": "US-100"},
			{"key": "412", "id": "412", "invoice": ref("41", "41", "accounts-receivable/invoice"), "lineNumber": 2, "glAccount": ref("400", "4000", "general-ledger/account"), "txnAmount": "250.50", "baseAmount": "250.50", "memo": "Services", "dimensions": dims("1", ""), "audit": audit("2025-01-15T09:05:00Z", "2025-02-01T12:00:00Z"), "_entity": "US-100"},
			{"key": "421", "id": "421", "invoice": ref("42", "42", "accounts-receivable/invoice"), "lineNumber": 1, "glAccount": ref("400", "4000", "general-ledger/account"), "txnAmount": "400.00", "baseAmount": "400.00", "memo": nil, "dimensions": dims("2", "2"), "audit": audit("2025-02-10T09:05:00Z", "2025-02-10T09:05:00Z"), "_entity": "UK-200"},
		}},
		"accounts-receivable/payment": {records: []obj{
			{"key": "51", "id": "51", "customer": ref("21", "CUST-21", "accounts-receivable/customer"), "paymentMethod": "ach", "paidDate": "2025-02-01", "state": "complete", "paymentSummary": obj{"totalTxnAmount": "1000.00", "totalBaseAmount": "1000.00"}, "lines": []any{}, "audit": audit("2025-02-01T12:00:00Z", "2025-02-01T12:00:00Z"), "_entity": "US-100"},
		}},
		"accounts-payable/bill": {records: []obj{
			{"key": "61", "id": "61", "billNumber": "B-1001", "vendor": ref("31", "V-31", "accounts-payable/vendor"), "createdDate": "2025-02-03", "dueDate": "2025-03-05", "state": "posted", "billSummary": obj{"totalBaseAmount": "99.99", "totalBaseAmountDue": "99.99"}, "lines": []any{}, "audit": audit("2025-02-03T09:00:00Z", "2025-02-04T11:00:00Z"), "_entity": "US-100"},
			{"key": "62", "id": "62", "billNumber": "B-1002", "vendor": ref("32", "V-32", "accounts-payable/vendor"), "createdDate": "2025-01-20", "dueDate": "2025-02-19", "state": "paid", "billSummary": obj{"totalBaseAmount": "10.00", "totalBaseAmountDue": "0.00"}, "lines": []any{}, "audit": audit("2025-01-20T09:00:00Z", "2025-02-19T09:00:00Z"), "_entity": "UK-200"},
		}},
		"accounts-payable/bill-line": {records: []obj{
			{"key": "611", "id": "611", "bill": ref("61", "61", "accounts-payable/bill"), "lineNumber": 1, "glAccount": ref("610", "6100", "general-ledger/account"), "txnAmount": "99.99", "baseAmount": "99.99", "memo": "Hosting", "dimensions": dims("1", "2"), "audit": audit("2025-02-03T09:00:00Z", "2025-02-04T11:00:00Z"), "_entity": "US-100"},
			{"key": "621", "id": "621", "bill": ref("62", "62", "accounts-payable/bill"), "lineNumber": 1, "glAccount": ref("610", "6100", "general-ledger/account"), "txnAmount": "10.00", "baseAmount": "10.00", "memo": nil, "dimensions": dims("2", ""), "audit": audit("2025-01-20T09:00:00Z", "2025-01-20T09:00:00Z"), "_entity": "UK-200"},
		}},
		"contracts/contract": {module: "contracts", records: []obj{
			{"key": "71", "id": "CON-71", "name": "Acme annual", "customer": ref("21", "CUST-21", "accounts-receivable/customer"), "startDate": "2025-01-01", "endDate": "2025-12-31", "state": "inProgress", "status": "active", "contractTotalAmount": "18000.00", "audit": audit("2024-12-15T10:00:00Z", "2025-01-02T10:00:00Z"), "_entity": "US-100"},
		}},
		"contracts/contract-line": {module: "contracts", records: []obj{
			{"key": "711", "id": "711", "contract": ref("71", "CON-71", "contracts/contract"), "lineNumber": 1, "item": ref("9", "SUB", "inventory-control/item"), "startDate": "2025-01-01", "endDate": "2025-12-31", "state": "inProgress", "flatAmount": "12000.00", "audit": audit("2024-12-15T10:00:00Z", "2025-01-02T10:00:00Z"), "_entity": "US-100"},
			{"key": "712", "id": "712", "contract": ref("71", "CON-71", "contracts/contract"), "lineNumber": 2, "item": ref("10", "SUPPORT", "inventory-control/item"), "startDate": "2025-01-01", "endDate": "2025-12-31", "state": "inProgress", "flatAmount": "6000.00", "audit": audit("2024-12-15T10:00:00Z", "2025-02-15T10:00:00Z"), "_entity": "US-100"},
		}},
		"contracts/revenue-schedule": {module: "contracts", records: []obj{
			{"key": "1578", "id": "1578", "journal": "J1", "contract": ref("71", "CON-71", "contracts/contract"), "contractLine": ref("711", "711", "contracts/contract-line"), "status": "inProgress", "revenueScheduleLines": []any{}, "audit": audit("2025-01-02T10:00:00Z", "2025-01-02T10:00:01Z"), "_entity": "US-100"},
		}},
		"contracts/revenue-schedule-line": {module: "contracts", records: []obj{
			{"key": "14423", "id": "14423", "contractRevenueSchedule": ref("1578", "1578", "contracts/revenue-schedule"), "scheduledAmount": "1000.00", "scheduledBaseAmount": "1000.00", "scheduledPostingDate": "2025-01-31", "actualPostingDate": "2025-01-31", "state": "posted", "audit": audit("2025-01-02T10:00:00Z", "2025-01-31T23:00:00Z"), "_entity": "US-100"},
			{"key": "14424", "id": "14424", "contractRevenueSchedule": ref("1578", "1578", "contracts/revenue-schedule"), "scheduledAmount": "1000.00", "scheduledBaseAmount": "1000.00", "scheduledPostingDate": "2025-02-28", "actualPostingDate": nil, "state": "open", "audit": audit("2025-01-02T10:00:00Z", "2025-01-02T10:00:01Z"), "_entity": "US-100"},
		}},
	}

	objects := map[string]*object{}
	for name, def := range defs {
		recs := make([]map[string]any, len(def.records))
		for i, r := range def.records {
			recs[i] = r
		}
		model := modelFor(def.records)
		if fields, ok := model["fields"].(map[string]any); ok {
			for _, f := range def.writeOnly {
				if spec, ok := fields[f].(map[string]any); ok {
					spec["writeOnly"] = true
				}
			}
		}
		objects[name] = &object{model: model, records: recs, module: def.module}
	}

	entities := map[string]bool{}
	for _, e := range objects["company-config/entity"].records {
		entities[e["id"].(string)] = true
	}
	return objects, entities
}

func jeLine(key, entry, lineNo, txnType, accountID, accountKey, amount, entryDate, state, location, department, currency string) obj {
	return obj{
		"key": key, "id": key, "lineNumber": lineNo, "txnType": txnType,
		"txnAmount": amount, "baseAmount": amount, "entryDate": entryDate, "state": state,
		"accountingPeriod": nil,
		"description":      nil,
		"glAccount":        obj{"key": accountKey, "id": accountID, "name": "Account " + accountID, "href": "/objects/general-ledger/account/" + accountKey},
		"journalEntry":     ref(entry, entry, "general-ledger/journal-entry"),
		"currency":         obj{"baseCurrency": currency, "txnCurrency": currency, "exchangeRate": nil},
		"dimensions":       dims(location, department),
		"audit":            audit(entryDate+"T09:00:00Z", entryDate+"T09:00:00Z"),
		"_entity":          map[string]string{"USD": "US-100", "GBP": "UK-200"}[currency],
	}
}

func withProject(line obj, project string) obj {
	line["dimensions"].(obj)["project"] = ref(project, "P-"+project, "projects/project")
	return line
}

// modelFor builds the model service response from the records' shape: maps with a key or id are
// refs, other maps are groups, arrays are owned lists, and everything else is a field.
func modelFor(records []obj) map[string]any {
	model := map[string]any{"fields": map[string]any{}, "groups": map[string]any{}, "refs": map[string]any{}, "lists": []any{}}
	for _, r := range records {
		mergeModel(model, r)
	}
	model["httpMethods"] = "OPTIONS,GET,POST,DELETE,PATCH"
	return model
}

func mergeModel(model map[string]any, record obj) {
	fields := model["fields"].(map[string]any)
	groups := model["groups"].(map[string]any)
	refs := model["refs"].(map[string]any)
	for k, v := range record {
		if strings.HasPrefix(k, "_") {
			continue
		}
		switch val := v.(type) {
		case []any:
			lists := model["lists"].([]any)
			found := false
			for _, l := range lists {
				if l == k {
					found = true
				}
			}
			if !found {
				model["lists"] = append(lists, k)
			}
		case obj:
			_, hasKey := val["key"]
			_, hasID := val["id"]
			target := groups
			if hasKey || hasID {
				target = refs
			}
			sub, ok := target[k].(map[string]any)
			if !ok {
				sub = map[string]any{"fields": map[string]any{}, "groups": map[string]any{}, "refs": map[string]any{}, "lists": []any{}}
				target[k] = sub
			}
			mergeModel(sub, val)
		case nil:
			if _, ok := groups[k]; ok {
				continue
			}
			if _, ok := refs[k]; ok {
				continue
			}
			if _, ok := fields[k]; !ok {
				fields[k] = map[string]any{"type": "string", "readOnly": false, "writeOnly": false, "nullable": true}
			}
		default:
			fields[k] = map[string]any{"type": typeOf(val), "readOnly": false, "writeOnly": false, "nullable": true}
		}
	}
	// A nil seen before the value's real shape is known may have landed in fields.
	for k := range fields {
		if _, ok := groups[k]; ok {
			delete(fields, k)
		}
		if _, ok := refs[k]; ok {
			delete(fields, k)
		}
	}
}

func typeOf(v any) string {
	switch v.(type) {
	case bool:
		return "boolean"
	case int, float64:
		return "integer"
	default:
		return "string"
	}
}
