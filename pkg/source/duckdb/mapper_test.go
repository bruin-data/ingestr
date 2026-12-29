package duckdb

import (
	"testing"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/assert"
)

func TestMapDuckDBArrayOfDecimal(t *testing.T) {
	for _, typ := range []string{"DECIMAL(5,2)[]", "DECIMAL(5,2) LIST"} {
		dt, p, s, at := MapDuckDBToDataType(typ)
		assert.Equal(t, schema.TypeArray, dt, typ)
		assert.Equal(t, schema.TypeDecimal, at, typ)
		assert.Equal(t, 5, p, typ)
		assert.Equal(t, 2, s, typ)
	}
}

func TestDuckDBColumnTypeNestedArrays(t *testing.T) {
	for _, typ := range []string{"DECIMAL(5,2)[][][]", "DECIMAL(5,2) LIST[][]"} {
		col := duckDBColumnType(typ)
		for range 2 {
			assert.Equal(t, schema.TypeArray, col.DataType, typ)
			assert.Equal(t, schema.TypeArray, col.ArrayType, typ)
			if !assert.NotNil(t, col.ArrayElement, typ) {
				return
			}
			col = *col.ArrayElement
		}
		assert.Equal(t, schema.Column{DataType: schema.TypeArray, ArrayType: schema.TypeDecimal, Precision: 5, Scale: 2}, col, typ)
	}
	assert.Nil(t, duckDBColumnType("VARCHAR[]").ArrayElement)
}

func TestMapDuckDBTypeNamesContainingOtherTypes(t *testing.T) {
	type mapped struct {
		dataType         schema.DataType
		precision, scale int
		arrayType        schema.DataType
	}
	text := mapped{dataType: schema.TypeString}
	textArray := mapped{dataType: schema.TypeArray, arrayType: schema.TypeString}

	tests := map[string]mapped{
		"DECIMAL(9,3)":             {dataType: schema.TypeDecimal, precision: 9, scale: 3},
		"decimal(38, 10)":          {dataType: schema.TypeDecimal, precision: 38, scale: 10},
		"NUMERIC(5,1)":             {dataType: schema.TypeDecimal, precision: 5, scale: 1},
		"decimal128(38, 10)":       {dataType: schema.TypeDecimal, precision: 38, scale: 10},
		"HUGEINT[]":                {dataType: schema.TypeArray, precision: 38, arrayType: schema.TypeDecimal},
		"TIMESTAMP":                {dataType: schema.TypeTimestamp},
		"TIMESTAMP_NS":             {dataType: schema.TypeTimestamp},
		"timestamp[us]":            {dataType: schema.TypeTimestamp},
		"TIMESTAMP WITH TIME ZONE": {dataType: schema.TypeTimestampTZ},
		"timestamp[us, tz=UTC]":    {dataType: schema.TypeTimestampTZ},
		"TIMESTAMP[]":              {dataType: schema.TypeArray, arrayType: schema.TypeTimestamp},
		"DECIMAL(9,3)[][]":         {dataType: schema.TypeArray, precision: 9, scale: 3, arrayType: schema.TypeArray},

		"list<l: decimal(9, 3), nullable>":                      text,
		"list<l: list<l: decimal(9, 3), nullable>, nullable>":   text,
		"fixed_size_list<: decimal(9, 3), nullable>[1]":         text,
		"fixed_size_list<: timestamp[us, tz=UTC], nullable>[1]": text,
		"map<utf8, decimal(38, 0), items_nullable>":             text,
		"struct<a: decimal(9, 3) nullable>":                     text,
		"sparse_union<num: type=decimal(9, 3), nullable=0>":     text,
		"DECIMAL(9,3)[1]":             text,
		"DECIMAL(9,3)[][1]":           text,
		"DECIMAL(9,3)[1][]":           textArray,
		"HUGEINT[1]":                  text,
		"TIMESTAMP[1]":                text,
		"TIMESTAMP_NS[1]":             text,
		"TIMESTAMP WITH TIME ZONE[1]": text,
		"TIMESTAMP[2][]":              textArray,
		"MAP(VARCHAR, DECIMAL(9,3))":  text,
		"STRUCT(a DECIMAL(9,3))":      text,
		"STRUCT(a DECIMAL(9,3))[]":    textArray,
		"STRUCT(a NUMERIC(9,3))":      text,
		`STRUCT("decimal(9,3)" INTEGER, "timestamp" INTEGER)`:    text,
		"UNION(num DECIMAL(9,3), str VARCHAR)":                   text,
		"ENUM('decimal(9,3)', 'numeric(9,3)', 'timestamp', 'x')": text,
		"ENUM('a[]', 'b[1]', 'c list')":                          text,
		"ENUM('decimal(9,3)', 'x')[]":                            textArray,
	}
	for typ, want := range tests {
		dt, p, s, at := MapDuckDBToDataType(typ)
		assert.Equal(t, want, mapped{dt, p, s, at}, typ)
	}
}
