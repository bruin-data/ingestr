package concur

import (
	"fmt"
	"slices"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
)

type columnSet struct {
	bools, strings, json []string
}

// referenceColumns lists the swagger model fields behind each replace table, so an empty reload
// still recreates the table and clears rows deleted in Concur.
var referenceColumns = map[string]columnSet{
	"purchase_orders": { // PurchaseOrder
		bools: []string{"IsChangeOrder"},
		strings: []string{
			"ID", "URI", "PurchaseOrderNumber", "PurchaseRequestNumber", "Name", "Description", "Status", "IsTest",
			"OrderDate", "NeededByDate", "RequestedDeliveryDate", "RequestedBy", "CurrencyCode", "AmountWithoutVat",
			"Tax", "Shipping", "ShippingDescription", "ShippingMethodKey", "ShippingTermsKey", "VatAmountOne",
			"VatAmountTwo", "VatRateOne", "VatRateTwo", "DiscountPercentage", "DiscountTerms", "PaymentTerms",
			"LedgerCode", "PolicyExternalID", "PoVendorTaxId", "ProvincialTaxId", "ReceiptType", "VendorCode",
			"VendorAddressCode", "VendorAccountNumber",
			"Custom1", "Custom2", "Custom3", "Custom4", "Custom5", "Custom6", "Custom7", "Custom8", "Custom9", "Custom10",
			"Custom11", "Custom12", "Custom13", "Custom14", "Custom15", "Custom16", "Custom17", "Custom18", "Custom19",
			"Custom20", "Custom21", "Custom22", "Custom23", "Custom24",
		},
		json: []string{"BillToAddress", "ShipToAddress", "LineItem"},
	},
	"purchase_order_receipts": { // PurchaseOrderReceipt
		strings: []string{
			"ID", "URI", "PurchaseOrderNumber", "LineItemExternalID", "GoodsReceiptNumber", "DeliverySlipNumber",
			"ReceivedDate", "ReceivedQuantity", "UnitOfMeasureCode", "Deleted", "Version",
			"Custom1", "Custom2", "Custom3", "Custom4", "Custom5", "Custom6", "Custom7", "Custom8", "Custom9", "Custom10",
		},
	},
	"vendors": { // Vendor
		strings: []string{
			"ID", "URI", "VendorCode", "VendorName", "VendorFormName", "AddressCode", "AddressImportSyncID", "Approved",
			"Address1", "Address2", "Address3", "City", "State", "PostalCode", "Country", "CountryCode",
			"ContactFirstName", "ContactLastName", "ContactEmail", "ContactPhoneNumber", "PurchaseOrderContactFirstName",
			"PurchaseOrderContactLastName", "PurchaseOrderContactEmail", "PurchaseOrderContactPhoneNumber",
			"AccountNumber", "CurrencyCode", "DefaultEmployeeID", "DefaultExpenseTypeName", "DiscountPercentage",
			"DiscountTermsDays", "IsLineItemVatIncld", "IsVisibleForContentExtraction", "PaymentMethodType",
			"PaymentTerms", "ShippingMethod", "ShippingTerms", "TaxID", "TaxType", "ProvincialTaxID", "VoucherNotes",
			"Custom1", "Custom2", "Custom3", "Custom4", "Custom5", "Custom6", "Custom7", "Custom8", "Custom9", "Custom10",
			"Custom11", "Custom12", "Custom13", "Custom14", "Custom15", "Custom16", "Custom17", "Custom18", "Custom19",
			"Custom20",
		},
		json: []string{"StatusList", "VendorBankList", "VendorGroupList"},
	},
	"localized_data": { // LocalizationData, plus the Type the source adds
		strings: []string{"Type", "Code", "LangCode", "LocalizedValue"},
	},
}

// emptyExtractSchema gives an empty replace load the documented columns. Merge tables keep
// inference, since an empty incremental window changes nothing.
func emptyExtractSchema(name string, tc tableConfig) (*schema.TableSchema, error) {
	cols, ok := referenceColumns[name]
	if tc.strategy != config.StrategyReplace || !ok {
		return nil, fmt.Errorf("concur source does not have a predefined schema; schema inference is required")
	}
	var columns []schema.Column
	add := func(names []string, t schema.DataType) {
		for _, n := range names {
			pk := slices.Contains(tc.primaryKeys, n)
			columns = append(columns, schema.Column{Name: n, DataType: t, Nullable: !pk, IsPrimaryKey: pk})
		}
	}
	add(cols.bools, schema.TypeBoolean)
	add(cols.strings, schema.TypeString)
	add(cols.json, schema.TypeJSON)
	return &schema.TableSchema{Name: name, Columns: columns, PrimaryKeys: tc.primaryKeys}, nil
}
