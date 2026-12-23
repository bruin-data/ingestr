package postgres

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/numericguard"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// SchemaFunc reads the schema of schemaName.tableName over conn. It lets a
// source that speaks the Postgres wire protocol but has its own catalog, such
// as Redshift, replace the information_schema and pg_catalog queries.
type SchemaFunc func(ctx context.Context, conn *pgx.Conn, schemaName, tableName string) (*schema.TableSchema, error)

type PostgresSource struct {
	pool       *pgxpool.Pool
	uri        string
	snapshot   string
	schemaFunc SchemaFunc
	overrides  ColumnOverrides
	loss       *numericguard.Loss
	// queryDecimals holds the names of numeric columns seen in custom queries.
	queryDecimals sync.Map
}

func NewPostgresSource() *PostgresSource {
	return &PostgresSource{loss: numericguard.NewLoss()}
}

func NewPostgresSourceWithSchemaFunc(fn SchemaFunc) *PostgresSource {
	return &PostgresSource{schemaFunc: fn, loss: numericguard.NewLoss()}
}

// SetColumnOverrides implements source.ColumnOverrider.
func (s *PostgresSource) SetColumnOverrides(columns, schemaNaming string) error {
	overrides, err := ParseColumnOverrides(columns, schemaNaming)
	if err != nil {
		return err
	}
	s.overrides = overrides
	return nil
}

// ChecksQueryDecimal implements source.ColumnOverrider.
func (s *PostgresSource) ChecksQueryDecimal(column string) bool {
	_, ok := s.queryDecimals.Load(column)
	return ok
}

func (s *PostgresSource) queryColumns(typeMap *pgtype.Map, fields []pgconn.FieldDescription) []schema.Column {
	columns := make([]schema.Column, len(fields))
	for i, field := range fields {
		columns[i] = s.overrides.queryColumn(typeMap, field)
		if columns[i].NumericCheck != schema.NumericUnchecked {
			s.queryDecimals.Store(columns[i].Name, struct{}{})
		}
	}
	return columns
}

func (s *PostgresSource) Schemes() []string {
	return []string{"postgres", "postgresql", "postgresql+psycopg2"}
}

func (s *PostgresSource) Connect(ctx context.Context, uri string) error {
	normalizedURI, snapshot, err := parseSnapshotURI(uri)
	if err != nil {
		return err
	}

	pgConfig, err := pgxpool.ParseConfig(normalizedURI)
	if err != nil {
		return fmt.Errorf("failed to parse connection string: %w", err)
	}
	if snapshot != "" {
		pgConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	}

	pool, err := pgxpool.NewWithConfig(ctx, pgConfig)
	if err != nil {
		return fmt.Errorf("failed to connect to postgres: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return fmt.Errorf("failed to ping postgres: %w", err)
	}

	s.pool = pool
	s.uri = uri
	s.snapshot = snapshot
	if snapshot != "" {
		_, release, err := s.acquireReadConnection(ctx)
		if err != nil {
			pool.Close()
			s.pool = nil
			return err
		}
		release()
	}
	return nil
}

func (s *PostgresSource) Close(ctx context.Context) error {
	s.loss.Report()
	if s.pool != nil {
		s.pool.Close()
	}
	return nil
}

func (s *PostgresSource) HandlesIncrementality() bool {
	return false
}

func (s *PostgresSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if req.Name == "" {
		return nil, fmt.Errorf("table name is required")
	}

	if _, ok := source.IsCustomQuery(req.Name); ok {
		return source.PartitionedCustomQueryTable(req, s.ExecuteCustomQuery, source.PartitionedCustomQueryOptions{
			QuoteIdentifier: quoteIdentifier,
			FormatTime:      source.DefaultSQLTimeFormat,
			GetSchema:       s.getCustomQuerySchema,
			DiscoverBounds:  s.discoverCustomQueryExtractPartitionBounds,
		})
	}

	// Fetch schema from database
	tableSchema, err := s.getSchema(ctx, req.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema: %w", err)
	}

	pks, pksUnique := source.ResolvePrimaryKeys(req.PrimaryKeys, tableSchema.PrimaryKeys, true)

	// Use user's strategy or default to replace
	strategy := req.Strategy
	if strategy == "" {
		strategy = config.StrategyReplace
	}

	return &source.DynamicSourceTable{
		TableName:                        req.Name,
		TablePrimaryKeys:                 pks,
		TablePrimaryKeysUnique:           pksUnique,
		TableIncrementalKey:              req.IncrementalKey,
		TableStrategy:                    strategy,
		TableSupportsExtractPartitioning: true,
		KnownSchema:                      true,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return tableSchema, nil
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, req.Name, tableSchema, opts)
		},
	}, nil
}

func (s *PostgresSource) getSchema(ctx context.Context, table string) (*schema.TableSchema, error) {
	schemaName, tableName := parseTableName(table)

	if s.schemaFunc != nil {
		conn, release, err := s.acquireReadConnection(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		return s.schemaFunc(ctx, conn.Conn(), schemaName, tableName)
	}

	query := `
		WITH primary_keys AS (
			SELECT attr.attname AS column_name, key_column.ordinality AS ordinal_position
			FROM pg_catalog.pg_constraint con
			JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
			JOIN pg_catalog.pg_namespace nsp ON nsp.oid = rel.relnamespace
			CROSS JOIN LATERAL unnest(con.conkey) WITH ORDINALITY AS key_column(attnum, ordinality)
			JOIN pg_catalog.pg_attribute attr
				ON attr.attrelid = rel.oid AND attr.attnum = key_column.attnum
			WHERE con.contype = 'p'
				AND nsp.nspname = $1
				AND rel.relname = $2
		)
		SELECT
			c.column_name,
			c.data_type,
			c.is_nullable,
			c.numeric_precision,
			c.numeric_scale,
			c.character_maximum_length,
			c.udt_name,
			pk.ordinal_position,
			COALESCE(attr.atttypmod, -1)
		FROM information_schema.columns c
		LEFT JOIN primary_keys pk ON pk.column_name = c.column_name
		LEFT JOIN pg_catalog.pg_namespace nsp ON nsp.nspname = c.table_schema
		LEFT JOIN pg_catalog.pg_class rel ON rel.relnamespace = nsp.oid AND rel.relname = c.table_name
		LEFT JOIN pg_catalog.pg_attribute attr ON attr.attrelid = rel.oid AND attr.attname = c.column_name
		WHERE c.table_schema = $1 AND c.table_name = $2
		ORDER BY c.ordinal_position
	`

	conn, release, err := s.acquireReadConnection(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	rows, err := conn.Query(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to query schema: %w", err)
	}
	defer rows.Close()

	var columns []schema.Column
	var pkColumns []struct {
		name    string
		ordinal int
	}
	for rows.Next() {
		var columnName, dataType, isNullable, udtName string
		var numericPrecision, numericScale, charMaxLen *int
		var pkOrdinal *int
		var typmod int32

		if err := rows.Scan(&columnName, &dataType, &isNullable, &numericPrecision, &numericScale, &charMaxLen, &udtName, &pkOrdinal, &typmod); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		pgType := dataType
		if dataType == "ARRAY" {
			pgType = udtName
		}
		if dataType == "USER-DEFINED" {
			pgType = udtName
		}

		dt, precision, scale, arrayType := MapPostgresToDataType(pgType)

		col := schema.Column{
			Name:      columnName,
			DataType:  dt,
			Nullable:  isNullable == "YES",
			ArrayType: arrayType,
		}
		if pkOrdinal != nil {
			col.IsPrimaryKey = true
			pkColumns = append(pkColumns, struct {
				name    string
				ordinal int
			}{name: columnName, ordinal: *pkOrdinal})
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

		SetNumericSchema(&col, numericPrecision, numericScale, typmod)
		s.overrides.ApplyTable(&col)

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

	sort.Slice(pkColumns, func(i, j int) bool {
		return pkColumns[i].ordinal < pkColumns[j].ordinal
	})
	primaryKeys := make([]string, len(pkColumns))
	for i, pk := range pkColumns {
		primaryKeys[i] = pk.name
	}

	return &schema.TableSchema{
		Name:        tableName,
		Schema:      schemaName,
		Columns:     columns,
		PrimaryKeys: primaryKeys,
	}, nil
}

func (s *PostgresSource) read(ctx context.Context, table string, tableSchema *schema.TableSchema, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	startTotal := time.Now()
	config.Debug("[SOURCE] Starting read from %s", table)

	// Use provided schema if available, otherwise use the one we already have
	schemaToUse := tableSchema
	if opts.Schema != nil {
		schemaToUse = opts.Schema
		config.Debug("[SOURCE] Using provided schema (%d columns)", len(schemaToUse.Columns))
	} else {
		config.Debug("[SOURCE] Using pre-fetched schema (%d columns)", len(schemaToUse.Columns))
	}

	columns := slices.Clone(filterColumns(schemaToUse.Columns, opts.ExcludeColumns))
	for i := range columns {
		s.overrides.ApplyRead(&columns[i])
	}
	arrowSchema := buildArrowSchema(columns)

	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	read := func(ctx context.Context, readOpts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
		return s.readQuery(ctx, table, columns, arrowSchema, batchSize, startTotal, readOpts)
	}
	discover := func(ctx context.Context, readOpts source.ReadOptions) (source.ExtractPartitionBounds, error) {
		return s.discoverExtractPartitionBounds(ctx, table, tableSchema, readOpts)
	}

	return source.ReadExtractPartitions(ctx, opts, tableSchema, read, discover)
}

func (s *PostgresSource) readQuery(ctx context.Context, table string, columns []schema.Column, arrowSchema *arrow.Schema, batchSize int, startTotal time.Time, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, source.RecordBatchBufferSize(opts, 8))

	go func() {
		defer close(results)

		startConn := time.Now()
		conn, release, err := s.acquireReadConnection(ctx)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to acquire connection: %w", err)})
			return
		}
		defer release()
		config.Debug("[SOURCE] Connection acquired in %v", time.Since(startConn))

		query := buildSelectQuery(table, columns, opts)

		startQuery := time.Now()
		rows, err := queryWithTextStrings(ctx, conn, query, columns)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to query: %w", err)})
			return
		}
		defer rows.Close()
		config.Debug("[SOURCE] Query started in %v", time.Since(startQuery))

		batchNum := 0
		totalRows := int64(0)

		for {
			startBatch := time.Now()
			record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, batchSize, opts.MaxBatchBytes, s.loss)
			if err != nil {
				source.SendResult(ctx, results, source.RecordBatchResult{Err: err})
				return
			}

			if count == 0 {
				break
			}

			batchNum++
			totalRows += count
			config.Debug("[SOURCE] Batch %d: %d rows read in %v (total: %d)", batchNum, count, time.Since(startBatch), totalRows)

			if !source.SendResult(ctx, results, source.RecordBatchResult{Batch: record}) {
				return
			}
		}

		config.Debug("[SOURCE] Total: %d rows in %d batches, read time: %v", totalRows, batchNum, time.Since(startTotal))
	}()

	return results, nil
}

func (s *PostgresSource) discoverExtractPartitionBounds(ctx context.Context, table string, tableSchema *schema.TableSchema, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	conn, release, err := s.acquireReadConnection(ctx)
	if err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to acquire connection: %w", err)
	}
	defer release()

	// COUNT(*) forces a full scan; MIN/MAX on an indexed NOT NULL column does not.
	if opts.IncrementalKey == "" && postgresColumnIsNonNullable(tableSchema, opts.ExtractPartitionBy) {
		query := fmt.Sprintf("SELECT MIN(%[1]s), MAX(%[1]s) FROM %[2]s", quoteIdentifier(opts.ExtractPartitionBy), quoteTableName(table))
		var minValue, maxValue any
		if err := conn.QueryRow(ctx, query).Scan(&minValue, &maxValue); err != nil {
			return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover extract partition bounds: %w", err)
		}
		if minValue == nil || maxValue == nil {
			return source.ExtractPartitionBounds{}, nil
		}
		return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, minValue, maxValue, 1, 1)
	}

	query := source.SQLExtractPartitionBoundsQuery(table, opts.ExtractPartitionBy, opts.IncrementalKey, opts.IncrementalKeyDataType, opts.IntervalStart, opts.IntervalEnd, quoteIdentifier, quoteTableName, source.DefaultSQLTimeFormat)
	var minValue, maxValue any
	var totalCount, nonNullCount int64
	if err := conn.QueryRow(ctx, query).Scan(&minValue, &maxValue, &totalCount, &nonNullCount); err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover extract partition bounds: %w", err)
	}
	return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, minValue, maxValue, totalCount, nonNullCount)
}

func (s *PostgresSource) getCustomQuerySchema(ctx context.Context, query string) (*schema.TableSchema, error) {
	conn, release, err := s.acquireReadConnection(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire connection: %w", err)
	}
	defer release()

	rows, err := conn.Query(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect custom query schema: %w", err)
	}
	defer rows.Close()

	fields := rows.FieldDescriptions()
	typeMap := conn.Conn().TypeMap()
	columns := s.queryColumns(typeMap, fields)

	return &schema.TableSchema{Name: source.CustomQueryTableName, Columns: columns}, nil
}

func (s *PostgresSource) discoverCustomQueryExtractPartitionBounds(ctx context.Context, query string, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	conn, release, err := s.acquireReadConnection(ctx)
	if err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to acquire connection: %w", err)
	}
	defer release()

	var minValue, maxValue any
	var totalCount, nonNullCount int64
	if err := conn.QueryRow(ctx, query).Scan(&minValue, &maxValue, &totalCount, &nonNullCount); err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover custom query extract partition bounds: %w", err)
	}
	return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, minValue, maxValue, totalCount, nonNullCount)
}

func (s *PostgresSource) ExecuteCustomQuery(ctx context.Context, query string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	if s.snapshot != "" {
		query = source.SQLCustomQuerySelectQuery(query, source.ReadOptions{}, quoteIdentifier, source.DefaultSQLTimeFormat)
	}
	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		conn, release, err := s.acquireReadConnection(ctx)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to acquire connection: %w", err)})
			return
		}
		defer release()

		config.Debug("[SOURCE] Executing custom query: %s", query)
		typeMap := conn.Conn().TypeMap()
		var rows pgx.Rows
		var columns []schema.Column
		if description, descErr := conn.Conn().PgConn().Prepare(ctx, "", query, nil); descErr == nil {
			columns = s.queryColumns(typeMap, description.Fields)
			rows, err = conn.Query(ctx, query, TextResultFormats(typeMap, description.Fields, columns, postgresTextFormat))
		} else if conn.Conn().PgConn().TxStatus() != 'I' {
			err = descErr
		} else {
			rows, err = conn.Query(ctx, query)
		}
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to execute custom query: %w", err)})
			return
		}
		defer rows.Close()
		if columns == nil {
			columns = s.queryColumns(typeMap, rows.FieldDescriptions())
		}
		arrowSchema := buildArrowSchema(columns)

		for {
			record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, batchSize, opts.MaxBatchBytes, s.loss)
			if err != nil {
				source.SendResult(ctx, results, source.RecordBatchResult{Err: err})
				return
			}
			if count == 0 {
				break
			}
			if !source.SendResult(ctx, results, source.RecordBatchResult{Batch: record}) {
				return
			}
		}
	}()

	return results, nil
}

func parseTableName(table string) (string, string) {
	parts := strings.SplitN(table, ".", 2)
	if len(parts) == 2 {
		return parts[0], parts[1]
	}
	return "public", table
}

// quoteTableName returns a Postgres-safe "schema"."table" form so that
// mixed-case identifiers survive the server's unquoted-identifier folding.
func quoteTableName(table string) string {
	schemaName, tableName := parseTableName(table)
	return quoteIdentifier(schemaName) + "." + quoteIdentifier(tableName)
}

func quoteIdentifier(name string) string {
	if strings.HasPrefix(name, `"`) && strings.HasSuffix(name, `"`) {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func filterColumns(columns []schema.Column, exclude []string) []schema.Column {
	if len(exclude) == 0 {
		return columns
	}

	excludeMap := make(map[string]bool)
	for _, col := range exclude {
		excludeMap[strings.ToLower(col)] = true
	}

	var filtered []schema.Column
	for _, col := range columns {
		if !excludeMap[strings.ToLower(col.Name)] {
			filtered = append(filtered, col)
		}
	}
	return filtered
}

// queryWithTextStrings reads string-typed columns in PostgreSQL text format.
// pgx decodes types such as interval, bit, ranges, geometry, and "char" into
// Go structs or integers, while their text form is the value users expect.
func queryWithTextStrings(ctx context.Context, conn *pgxpool.Conn, query string, columns []schema.Column) (pgx.Rows, error) {
	description, err := conn.Conn().PgConn().Prepare(ctx, "", query, nil)
	// Retrying inside a transaction can hide the original preparation error.
	if err != nil && conn.Conn().PgConn().TxStatus() != 'I' {
		return nil, err
	}
	if err != nil || len(description.Fields) != len(columns) {
		return conn.Query(ctx, query)
	}
	return conn.Query(ctx, query, TextResultFormats(conn.Conn().TypeMap(), description.Fields, columns, postgresTextFormat))
}

// TextResultFormats requests text for the columns useText selects and each
// type's preferred format otherwise.
func TextResultFormats(typeMap *pgtype.Map, fields []pgconn.FieldDescription, columns []schema.Column, useText func(schema.Column) bool) pgx.QueryResultFormats {
	formats := make(pgx.QueryResultFormats, len(fields))
	for i, field := range fields {
		formats[i] = typeMap.FormatCodeForOID(field.DataTypeOID)
		if i < len(columns) && useText(columns[i]) {
			formats[i] = pgx.TextFormatCode
		}
	}
	return formats
}

func postgresTextColumn(col schema.Column) bool {
	return col.DataType == schema.TypeString || col.DataType == schema.TypeInterval
}

func postgresTextFormat(col schema.Column) bool {
	return IsCheckedNumeric(col) || postgresTextColumn(col) || (col.DataType == schema.TypeArray && postgresTextColumn(schema.Column{DataType: col.ArrayType}))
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

func buildSelectQuery(table string, columns []schema.Column, opts source.ReadOptions) string {
	colNames := make([]string, len(columns))
	for i, col := range columns {
		colNames[i] = quoteIdentifier(col.Name)
	}

	query := fmt.Sprintf("SELECT %s FROM %s", strings.Join(colNames, ", "), quoteTableName(table))

	var conditions []string
	if opts.IncrementalKey != "" {
		conditions = append(conditions, source.SQLTimeRangeConditions(opts.IncrementalKey, opts.IntervalStart, opts.IntervalEnd, "<=", quoteIdentifier, source.DefaultSQLTimeFormat)...)
	}
	conditions = append(conditions, source.SQLExtractPartitionConditions(opts, quoteIdentifier, source.DefaultSQLTimeFormat)...)

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	if opts.Limit > 0 {
		query += fmt.Sprintf(" LIMIT %d", opts.Limit)
	}

	return query
}

func rowsToArrowRecordBatch(rows pgx.Rows, arrowSchema *arrow.Schema, columns []schema.Column, batchSize int, maxBatchBytes int64, loss *numericguard.Loss) (arrow.RecordBatch, int64, error) {
	mem := memory.NewGoAllocator()
	builders := make([]array.Builder, len(columns))

	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
		if batchSize > 0 {
			builders[i].Reserve(batchSize)
		}
	}

	fields := rows.FieldDescriptions()
	if len(fields) != len(builders) {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, fmt.Errorf("postgres returned %d columns, expected %d", len(fields), len(builders))
	}
	typeMap := pgtype.NewMap()
	if conn := rows.Conn(); conn != nil {
		typeMap = conn.TypeMap()
	}
	appenders := make([]postgresRawAppender, len(builders))
	for i := range builders {
		appenders[i] = newPostgresRawAppender(builders[i], fields[i], columns[i], typeMap, loss)
	}

	var rowCount int64
	var accBytes int64
	for rows.Next() {
		raw := rows.RawValues()
		if err := appendPostgresRawRow(appenders, builders, raw); err != nil {
			for _, b := range builders {
				b.Release()
			}
			return nil, 0, err
		}
		rowCount++
		if maxBatchBytes > 0 {
			for _, rv := range raw {
				accBytes += int64(len(rv))
			}
		}

		if batchSize > 0 && rowCount >= int64(batchSize) {
			break
		}
		if maxBatchBytes > 0 && accBytes >= maxBatchBytes {
			break
		}
	}

	if rowCount == 0 {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, nil
	}

	if err := rows.Err(); err != nil {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, fmt.Errorf("error iterating rows: %w", err)
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
		b.Release()
	}

	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)

	for _, arr := range arrays {
		arr.Release()
	}

	return record, rowCount, nil
}

func convertValue(val interface{}, col schema.Column) interface{} {
	if val == nil {
		return nil
	}
	if col.DataType == schema.TypeUUID {
		return convertUUIDValue(val)
	}
	switch v := val.(type) {
	case string:
		// pgx returns arrays of types it does not know (e.g. enum[]) as text.
		if col.DataType != schema.TypeArray {
			return val
		}
		elems, ok := ParseArrayLiteral(v)
		if !ok {
			return val
		}
		elemCol := schema.Column{DataType: col.ArrayType, Precision: col.Precision, Scale: col.Scale}
		out := make([]any, len(elems))
		for i, e := range elems {
			if !e.IsNull {
				out[i] = convertValue(e.Value, elemCol)
			}
		}
		return out
	case []any:
		if col.DataType != schema.TypeArray {
			return val
		}
		elemCol := schema.Column{DataType: col.ArrayType, Precision: col.Precision, Scale: col.Scale}
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = convertValue(e, elemCol)
		}
		return out
	case pgtype.Numeric:
		if !v.Valid || v.NaN || v.InfinityModifier != pgtype.Finite {
			return nil
		}
		if col.DataType == schema.TypeString {
			if s, err := v.Value(); err == nil {
				if str, ok := s.(string); ok {
					return str
				}
			}
		}
		return numericToBigInt(v, col.Scale)
	case pgtype.Time:
		if !v.Valid {
			return nil
		}
		return time.Date(0, time.January, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(v.Microseconds) * time.Microsecond)
	case driver.Valuer:
		// Array elements are decoded by pgx; render struct values (interval,
		// bit, ...) as PostgreSQL text like the scalar text-format path.
		if col.DataType == schema.TypeString || col.DataType == schema.TypeInterval {
			if text, err := v.Value(); err == nil {
				if str, ok := text.(string); ok {
					return str
				}
			}
		}
		return val
	default:
		return val
	}
}

func numericToBigInt(num pgtype.Numeric, targetScale int) *big.Int {
	result := new(big.Int).Set(num.Int)

	currentExp := int(num.Exp)
	targetExp := -targetScale

	diff := currentExp - targetExp
	if diff > 0 {
		multiplier := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(diff)), nil)
		result.Mul(result, multiplier)
	} else if diff < 0 {
		divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(-diff)), nil)
		result.Div(result, divisor)
	}

	return result
}

func convertUUIDValue(val interface{}) interface{} {
	switch v := val.(type) {
	case pgtype.UUID:
		if !v.Valid {
			return nil
		}
		return v.String()
	case [16]byte:
		return pgtype.UUID{Bytes: v, Valid: true}.String()
	case []byte:
		if len(v) == 16 {
			var bytes [16]byte
			copy(bytes[:], v)
			return pgtype.UUID{Bytes: bytes, Valid: true}.String()
		}
		return string(v)
	case string:
		return v
	case fmt.Stringer:
		return v.String()
	default:
		return val
	}
}

var (
	_ source.Source          = (*PostgresSource)(nil)
	_ source.ColumnOverrider = (*PostgresSource)(nil)
)

func postgresColumnIsNonNullable(tableSchema *schema.TableSchema, columnName string) bool {
	if tableSchema == nil {
		return false
	}
	for _, column := range tableSchema.Columns {
		if column.Name == columnName {
			return !column.Nullable
		}
	}
	return false
}
