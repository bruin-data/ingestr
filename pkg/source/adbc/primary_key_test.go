package adbc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"

	"github.com/bruin-data/ingestr/internal/pktest"
	"github.com/bruin-data/ingestr/pkg/schema"
)

type keyDialect struct{ Dialect }

func (keyDialect) Name() string                           { return "TEST" }
func (keyDialect) ParseTableName(string) (string, string) { return "shop", "orders" }
func (keyDialect) SchemaQuery() string                    { return "SELECT columns" }
func (keyDialect) PrimaryKeyQuery() string                { return "SELECT key" }
func (keyDialect) ParsePrimaryKeyResult(v interface{}) []string {
	return []string{v.(string)}
}

func (keyDialect) MapDataType(string) (schema.DataType, int, int, schema.DataType) {
	return schema.TypeInt64, 0, 0, schema.TypeUnknown
}

func TestGetSchemaPrimaryKeyLookup(t *testing.T) {
	pktest.Run(t,
		func(name string) []driver.Value { return []driver.Value{name, "INTEGER", "NO"} },
		func(name any) []driver.Value {
			if name == nil {
				return nil
			}
			return []driver.Value{name}
		},
		func(db *sql.DB) (*schema.TableSchema, error) {
			tableSchema, _, err := (&ADBCSource{db: db, dialect: keyDialect{}}).getSchema(context.Background(), "shop.orders")
			return tableSchema, err
		})
}
