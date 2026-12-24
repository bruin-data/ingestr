package hana

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/bruin-data/ingestr/internal/pktest"
	"github.com/bruin-data/ingestr/pkg/schema"
)

func TestGetSchemaPrimaryKeyLookup(t *testing.T) {
	pktest.Run(t,
		func(name string) []driver.Value { return []driver.Value{name, "INTEGER", "FALSE", nil, nil} },
		func(name any) []driver.Value { return []driver.Value{name} },
		func(db *sql.DB) (*schema.TableSchema, error) {
			return (&HanaSource{db: db}).getSchema(context.Background(), "SHOP.ORDERS")
		})
}
