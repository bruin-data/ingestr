package databricks

import (
	"context"
	"strings"
	"testing"

	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	dbsql "github.com/databricks/databricks-sdk-go/service/sql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaEvolutionTreatsStoredTypesAsUnchanged(t *testing.T) {
	dest := &DatabricksDestination{catalog: "main", schemaName: "analytics"}
	source := &schema.TableSchema{Columns: []schema.Column{
		{Name: "id", DataType: schema.TypeInt64, IsPrimaryKey: true},
		{Name: "payload", DataType: schema.TypeJSON, Nullable: true},
		{Name: "uid", DataType: schema.TypeUUID, Nullable: true},
		{Name: "at", DataType: schema.TypeTime, Nullable: true},
		{Name: "amount", DataType: schema.TypeDecimal, Nullable: true},
		{Name: "added", DataType: schema.TypeString, Nullable: true},
	}}
	stored := &schema.TableSchema{Columns: []schema.Column{}}
	for _, col := range source.Columns[:5] {
		c := MapDatabricksTypeToSchema(MapDataTypeToDatabricks(col))
		c.Name = col.Name
		stored.Columns = append(stored.Columns, c)
	}

	cmp, err := schemaevolution.Compare(source, stored, &schemaevolution.CompareOptions{
		NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn,
		PrimaryKeys:           []string{"id"},
	})
	require.NoError(t, err)
	require.Len(t, cmp.Changes, 1, "only the genuinely new column is a change: %+v", cmp.Changes)
	assert.Equal(t, schemaevolution.ChangeAddColumn, cmp.Changes[0].Type)
	assert.Equal(t, "added", cmp.Changes[0].ColumnName)
}

func TestApplySchemaEvolutionAddsColumns(t *testing.T) {
	var stmts []string
	dest, _ := newTestDatabricksDestination(t, func(stmt string, _ dbsql.ExecuteStatementRequest) (dbsql.StatementResponse, error) {
		stmts = append(stmts, stmt)
		return dbsql.StatementResponse{}, nil
	})
	_, err := dest.ApplySchemaEvolution(context.Background(), "analytics.orders", &schemaevolution.SchemaComparison{
		HasChanges: true,
		Changes: []schemaevolution.SchemaChange{
			{Type: schemaevolution.ChangeAddColumn, ColumnName: "note", NewColumn: schema.Column{Name: "note", DataType: schema.TypeString, Nullable: true}},
			{Type: schemaevolution.ChangeAddColumn, ColumnName: "qty", NewColumn: schema.Column{Name: "qty", DataType: schema.TypeInt64, Nullable: true}},
		},
	})
	require.NoError(t, err)
	require.Len(t, stmts, 1)
	assert.Equal(t, "ALTER TABLE `main`.`analytics`.`orders` ADD COLUMNS (`note` STRING, `qty` BIGINT)", strings.TrimSpace(stmts[0]))
	assert.False(t, dest.SupportsColumnTypeChanges())
}

func TestRunLeaseRenewalUpdatesSingleHeartbeatRow(t *testing.T) {
	var stmts []string
	dest, _ := newTestDatabricksDestination(t, func(stmt string, _ dbsql.ExecuteStatementRequest) (dbsql.StatementResponse, error) {
		stmts = append(stmts, stmt)
		return dbsql.StatementResponse{}, nil
	})
	lease := &databricksCDCRunLease{d: dest, catalog: "main", schema: stagingSchema, name: "cdc_lease_x", token: "tok"}
	require.NoError(t, lease.renew(context.Background()))
	require.Len(t, stmts, 1)
	assert.Equal(t, "UPDATE `main`.`ingestr_staging`.`cdc_lease_x` SET `heartbeat` = CURRENT_TIMESTAMP() WHERE `owner` = 'tok'", stmts[0])
}
