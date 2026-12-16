package avalara

import "github.com/bruin-data/ingestr/pkg/schema"

type columnSet struct {
	ints, floats, bools, dates, timestamps, strings, json []string
}

// referenceColumns lists every field of the swagger model behind each replace table, so an empty
// reload recreates the table with all its columns instead of dropping them.
var referenceColumns = map[string]columnSet{
	"companies": { // CompanyModel
		ints:       []string{"id", "accountId", "parentCompanyId", "defaultLocationId", "createdUserId", "modifiedUserId"},
		bools:      []string{"isDefault", "isActive", "isFein", "hasProfile", "isReportingEntity", "warningsEnabled", "isTest", "inProgress", "isDeleted", "isAdvSave"},
		dates:      []string{"sstEffectiveDate"},
		timestamps: []string{"createdDate", "modifiedDate"},
		strings:    []string{"sstPid", "companyCode", "name", "taxpayerIdNumber", "defaultCountry", "baseCurrencyCode", "roundingLevelId", "taxDependencyLevelId", "businessIdentificationNo", "mossId", "mossCountry", "companyUrl", "companyDescription"},
		json:       []string{"contacts", "items", "locations", "nexus", "settings", "taxCodes", "taxRules", "upcs", "nonReportingChildCompanies", "exemptCerts", "parameters", "supplierandcustomers"},
	},
	"nexus": { // NexusModel
		ints:       []string{"id", "companyId", "createdUserId", "modifiedUserId", "taxAuthorityId"},
		bools:      []string{"hasLocalNexus", "hasPermanentEstablishment", "streamlinedSalesTax", "isSSTActive", "isSellerImporterOfRecord", "taxableNexus"},
		dates:      []string{"effectiveDate", "endDate"},
		timestamps: []string{"createdDate", "modifiedDate"},
		strings:    []string{"country", "region", "jurisTypeId", "jurisdictionTypeId", "jurisCode", "jurisName", "shortName", "signatureCode", "stateAssignedNo", "nexusTypeId", "sourcing", "localNexusTypeId", "taxId", "taxTypeGroup", "nexusTaxTypeGroup", "taxName"},
		json:       []string{"parameters"},
	},
	"tax_codes": { // TaxCodeModel
		ints:       []string{"id", "companyId", "goodsServiceCode", "createdUserId", "modifiedUserId"},
		bools:      []string{"isPhysical", "isActive", "isSSTCertified"},
		timestamps: []string{"createdDate", "modifiedDate"},
		strings:    []string{"taxCode", "taxCodeTypeId", "description", "parentTaxCode", "entityUseCode"},
	},
	"items": { // ItemModel
		ints:       []string{"id", "companyId", "taxCodeId", "createdUserId", "modifiedUserId"},
		timestamps: []string{"createdDate", "modifiedDate"},
		strings:    []string{"itemCode", "taxCode", "description", "itemGroup", "category", "source", "sourceEntityId", "itemType", "upc", "summary"},
		json:       []string{"classifications", "parameters", "customParameters", "tags", "properties", "itemStatus", "taxCodeRecommendationStatus", "taxCodeRecommendations", "taxCodeDetails", "hsCodeClassificationStatus", "image"},
	},
}

func (c columnSet) columns() []schema.Column {
	var cols []schema.Column
	add := func(names []string, t schema.DataType) {
		for _, n := range names {
			cols = append(cols, schema.Column{Name: n, DataType: t, Nullable: n != "id", IsPrimaryKey: n == "id"})
		}
	}
	add(c.ints, schema.TypeInt64)
	add(c.floats, schema.TypeFloat64)
	add(c.bools, schema.TypeBoolean)
	add(c.dates, schema.TypeDate)
	add(c.timestamps, schema.TypeTimestampTZ)
	add(c.strings, schema.TypeString)
	add(c.json, schema.TypeJSON)
	return cols
}
