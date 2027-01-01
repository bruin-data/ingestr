package oracle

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
		func(name string) []driver.Value { return []driver.Value{name, "NUMBER", "N", nil, nil, nil} },
		func(name any) []driver.Value { return []driver.Value{name, "ENABLED", "VALIDATED"} },
		func(db *sql.DB) (*schema.TableSchema, error) {
			return (&OracleSource{db: db}).getSchema(context.Background(), "SHOP.ORDERS")
		})
}
