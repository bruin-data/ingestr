package postgres_cdc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/source/postgres"
	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// FormatLSN formats an LSN as zero-padded hex (e.g. "00000000/0001FA40").
// This ensures correct lexicographic ordering when stored as strings,
// which is critical for SQL MAX(_cdc_lsn) queries in destinations.
func FormatLSN(lsn pglogrepl.LSN) string {
	return fmt.Sprintf("%08X/%08X", uint32(lsn>>32), uint32(lsn))
}

// FormatChangeLSN extends the durable PostgreSQL position with a fixed-width
// transaction-local sequence. The raw LSN remains the sortable prefix used by
// checkpoints, while row merges gain a deterministic last-operation order.
func FormatChangeLSN(lsn pglogrepl.LSN, sequence uint64) string {
	if sequence == 0 {
		return FormatLSN(lsn)
	}
	return fmt.Sprintf("%s/%016X", FormatLSN(lsn), sequence)
}

type CDCTable struct {
	source      *PostgresCDCSource
	tableName   string
	primaryKeys []string
	strategy    config.IncrementalStrategy
	tableSchema *schema.TableSchema
}

func NewCDCTable(src *PostgresCDCSource, req source.TableRequest) (*CDCTable, error) {
	ctx := context.Background()
	if err := src.validateTablePublished(ctx, req.Name); err != nil {
		return nil, err
	}

	// Fetch schema from database
	tableSchema, err := src.getTableSchema(ctx, req.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema: %w", err)
	}

	// Add CDC metadata columns to schema
	tableSchema = addCDCColumns(tableSchema)

	// Auto-detect primary keys from database if user didn't provide
	pks := req.PrimaryKeys
	if len(pks) == 0 {
		pks = tableSchema.PrimaryKeys
	} else if err := validateConfiguredKeys(ctx, src.queryPool, req.Name, tableSchema, pks); err != nil {
		return nil, err
	}
	// Reconcile the effective merge keys into the schema so the decoder,
	// compaction, and unchanged-TOAST fill all key off the same keys the
	// destination merge uses (user-provided keys are otherwise ignored when the
	// table has no database primary key).
	tableSchema.PrimaryKeys = pks

	// CDC requires merge strategy with primary keys
	strategy := req.Strategy
	if strategy == "" {
		strategy = config.StrategyMerge
	}

	return &CDCTable{
		source:      src,
		tableName:   req.Name,
		primaryKeys: pks,
		strategy:    strategy,
		tableSchema: tableSchema,
	}, nil
}

func (t *CDCTable) Name() string {
	return t.tableName
}

func (t *CDCTable) PrimaryKeys() []string {
	return t.primaryKeys
}

func (t *CDCTable) IncrementalKey() string {
	return ""
}

func (t *CDCTable) Strategy() config.IncrementalStrategy {
	return t.strategy
}

func (t *CDCTable) HasKnownSchema() bool {
	return true
}

func (t *CDCTable) GetSchema(ctx context.Context) (*schema.TableSchema, error) {
	return t.tableSchema, nil
}

func (t *CDCTable) Read(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	startTotal := time.Now()
	config.Debug("[CDC] Starting CDC read from %s", t.tableName)

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		// Create the CDC reader
		reader := NewCDCReader(t.source, t.tableName, t.tableSchema, t.source.cdcConfig)

		// Start reading
		batches, err := reader.Read(ctx, opts)
		if err != nil {
			_ = sendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to start CDC read: %w", err)})
			return
		}

		batchNum := 0
		var totalRows int64

		for batch := range batches {
			if batch.Err != nil {
				_ = sendResult(ctx, results, batch)
				drainRecordBatchResults(batches)
				return
			}

			// Streaming results without a batch still matter: bare commit
			// tokens and schema-change announcements (TableInfo).
			if batch.Batch != nil {
				batchNum++
				totalRows += batch.Batch.NumRows()
				config.Debug("[CDC] Batch %d: %d rows (total: %d)", batchNum, batch.Batch.NumRows(), totalRows)
			}

			if err := sendResult(ctx, results, batch); err != nil {
				drainRecordBatchResults(batches)
				return
			}
		}

		config.Debug("[CDC] Total: %d rows in %d batches, read time: %v", totalRows, batchNum, time.Since(startTotal))
	}()

	return results, nil
}

func drainRecordBatchResults(results <-chan source.RecordBatchResult) {
	for result := range results {
		if result.Batch != nil {
			result.Batch.Release()
		}
	}
}

func getTableSchema(ctx context.Context, pool *pgxpool.Pool, table string) (*schema.TableSchema, error) {
	schemaName, tableName := parseTableName(table)

	query := `
		SELECT
			column_name,
			data_type,
			is_nullable,
			numeric_precision,
			numeric_scale,
			character_maximum_length,
			udt_name
		FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2
		ORDER BY ordinal_position
	`

	rows, err := pool.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to query schema: %w", err)
	}
	defer func() { rows.Close() }()

	var columns []schema.Column
	for rows.Next() {
		var columnName, dataType, isNullable, udtName string
		var numericPrecision, numericScale, charMaxLen *int

		if err := rows.Scan(&columnName, &dataType, &isNullable, &numericPrecision, &numericScale, &charMaxLen, &udtName); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		pgType := dataType
		if dataType == "ARRAY" {
			pgType = udtName
		}
		if dataType == "USER-DEFINED" {
			pgType = udtName
		}

		dt, precision, scale, arrayType := postgres.MapPostgresToDataType(pgType)

		col := schema.Column{
			Name:      columnName,
			DataType:  dt,
			Nullable:  isNullable == "YES",
			ArrayType: arrayType,
		}

		if numericPrecision != nil {
			col.Precision = *numericPrecision
		} else if precision > 0 {
			col.Precision = precision
		}

		if numericScale != nil {
			col.Scale = *numericScale
		} else if scale > 0 {
			col.Scale = scale
		}

		// Wider declarations keep their capped DECIMAL(76,s) type.
		if numericPrecision == nil || *numericPrecision <= 76 {
			postgres.SetNumericSchema(&col, numericPrecision, numericScale, -1)
		}

		if charMaxLen != nil {
			col.MaxLength = *charMaxLen
		}

		columns = append(columns, col)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	if len(columns) == 0 {
		return nil, fmt.Errorf("table %s not found or has no columns", table)
	}

	pkQuery := `
		SELECT attr.attname
		FROM pg_catalog.pg_constraint con
		JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
		JOIN pg_catalog.pg_namespace nsp ON nsp.oid = rel.relnamespace
		CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS key_column(attnum, ordinality)
		JOIN pg_catalog.pg_attribute attr
			ON attr.attrelid = rel.oid AND attr.attnum = key_column.attnum
		WHERE con.contype = 'p'
			AND nsp.nspname = $1
			AND rel.relname = $2
		ORDER BY key_column.ordinality
	`

	var primaryKeys []string
	pkRows, err := pool.Query(ctx, pkQuery, schemaName, tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to query primary keys: %w", err)
	}
	defer func() { pkRows.Close() }()
	for pkRows.Next() {
		var pkName string
		if err := pkRows.Scan(&pkName); err != nil {
			return nil, fmt.Errorf("failed to scan primary key row: %w", err)
		}
		primaryKeys = append(primaryKeys, pkName)
	}
	if err := pkRows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating primary key rows: %w", err)
	}

	// An explicitly selected replica identity overrides the primary key:
	// only its key columns are guaranteed in old tuples from pgoutput.
	identityKeys, err := replicaIdentityIndexColumns(ctx, pool, schemaName, tableName)
	if err != nil {
		return nil, err
	}
	if len(identityKeys) > 0 {
		primaryKeys = identityKeys
	}

	for i := range columns {
		for _, pk := range primaryKeys {
			if columns[i].Name == pk {
				columns[i].IsPrimaryKey = true
				break
			}
		}
	}

	return &schema.TableSchema{
		Name:        tableName,
		Schema:      schemaName,
		Columns:     columns,
		PrimaryKeys: primaryKeys,
	}, nil
}

// replicaIdentityIndexColumns returns the columns of the table's replica
// identity index (REPLICA IDENTITY USING INDEX), in index column order, or nil
// when the table has none.
func replicaIdentityIndexColumns(ctx context.Context, pool *pgxpool.Pool, schemaName, tableName string) ([]string, error) {
	const q = `
		SELECT a.attname
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = k.attnum
		WHERE n.nspname = $1 AND c.relname = $2
		  AND c.relreplident = 'i' AND i.indisreplident AND i.indisvalid
 AND k.ord <= COALESCE((to_jsonb(i)->>'indnkeyatts')::int, i.indnatts)
		ORDER BY k.ord
	`
	rows, err := pool.Query(ctx, q, schemaName, tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to query replica identity index: %w", err)
	}
	defer func() { rows.Close() }()

	var columns []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("failed to scan replica identity column: %w", err)
		}
		columns = append(columns, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating replica identity columns: %w", err)
	}
	return columns, nil
}

func addCDCColumns(tableSchema *schema.TableSchema) *schema.TableSchema {
	cdcColumns := []schema.Column{
		{
			Name:     CDCLSNColumn,
			DataType: schema.TypeString,
			Nullable: false,
		},
		{
			Name:     CDCDeletedColumn,
			DataType: schema.TypeBoolean,
			Nullable: false,
		},
		{
			Name:     CDCSyncedAtColumn,
			DataType: schema.TypeTimestampTZ,
			Nullable: false,
		},
		{
			Name:     CDCUnchangedColsColumn,
			DataType: schema.TypeString,
			Nullable: false,
		},
	}

	newSchema := *tableSchema
	newSchema.Columns = append(tableSchema.Columns, cdcColumns...)

	return &newSchema
}

func parseTableName(table string) (string, string) {
	parts := strings.SplitN(table, ".", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "public", table
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func quoteTableName(table string) string {
	schemaName, tableName := parseTableName(table)
	return quoteIdentifier(schemaName) + "." + quoteIdentifier(tableName)
}

func buildArrowSchema(columns []schema.Column) *arrow.Schema {
	fields := make([]arrow.Field, len(columns))
	for i, col := range columns {
		fields[i] = arrow.Field{
			Name:     col.Name,
			Type:     schema.DataTypeToArrowType(col),
			Nullable: col.Nullable,
		}
	}
	return arrow.NewSchema(fields, nil)
}

// markValidatedJSON flags JSON columns read from json or jsonb, whose text
// PostgreSQL has already validated; rowsToBatch copies that text unchanged.
func markValidatedJSON(arrowSchema *arrow.Schema, columns []schema.Column, fields []pgconn.FieldDescription) *arrow.Schema {
	out := slices.Clone(arrowSchema.Fields())
	changed := false
	for i := range min(len(columns), len(fields), len(out)) {
		if columns[i].DataType == schema.TypeJSON && (fields[i].DataTypeOID == pgtype.JSONOID || fields[i].DataTypeOID == pgtype.JSONBOID) {
			out[i].Metadata = arrow.NewMetadata([]string{schema.JSONValidatedMetadataKey}, []string{"true"})
			changed = true
		}
	}
	if !changed {
		return arrowSchema
	}
	metadata := arrowSchema.Metadata()
	return arrow.NewSchema(out, &metadata)
}

var _ source.SourceTable = (*CDCTable)(nil)

func sameKeyColumns(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	keys := make(map[string]bool, len(a))
	for _, key := range a {
		keys[key] = true
	}
	for _, key := range b {
		if !keys[key] {
			return false
		}
		delete(keys, key)
	}
	return len(keys) == 0
}

func validateConfiguredKeys(ctx context.Context, pool *pgxpool.Pool, table string, tableSchema *schema.TableSchema, keys []string) error {
	if sameKeyColumns(keys, tableSchema.PrimaryKeys) {
		return nil
	}
	schemaName, tableName := parseTableName(table)
	var identity string
	if err := pool.QueryRow(ctx, `SELECT c.relreplident::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname = $2`, schemaName, tableName).Scan(&identity); err != nil {
		return fmt.Errorf("failed to validate replica identity for %s: %w", table, err)
	}
	if identity != "f" {
		return fmt.Errorf("merge keys %v for %s do not match its replica identity keys %v; use the replica identity keys or set REPLICA IDENTITY FULL and restart with --full-refresh", keys, table, tableSchema.PrimaryKeys)
	}
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		found := false
		for _, col := range tableSchema.Columns[:sourceColumnCount(tableSchema)] {
			if col.Name == key {
				found = true
				break
			}
		}
		if !found || seen[key] {
			return fmt.Errorf("invalid merge key %q for %s: keys must be distinct source columns", key, table)
		}
		seen[key] = true
	}
	return nil
}
