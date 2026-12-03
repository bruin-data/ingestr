package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/bruin-data/ingestr/pkg/tablename"
	mssqldb "github.com/microsoft/go-mssqldb"
	_ "github.com/microsoft/go-mssqldb/azuread"
)

const (
	sqlServerDriverName = "sqlserver"
	azureSQLDriverName  = "azuresql"

	// go-mssqldb defaults to 4096-byte TDS packets, which bottlenecks bulk
	// extraction on packet-processing overhead. Use the protocol maximum like
	// the MSSQL destination does; the server negotiates down (e.g. to 16383
	// on encrypted connections) when needed.
	defaultPacketSize = "32767"
)

type MSSQLSource struct {
	db             *sql.DB
	uri            string
	guidConversion bool
}

func NewMSSQLSource() *MSSQLSource {
	return &MSSQLSource{}
}

func (s *MSSQLSource) Schemes() []string {
	return []string{"mssql", "sqlserver", "mssql+pyodbc", "azuresql", "azure-sql"}
}

func (s *MSSQLSource) Connect(ctx context.Context, uri string) error {
	connStr, driverName, err := URIToConnString(uri)
	if err != nil {
		return fmt.Errorf("failed to parse SQL Server URI: %w", err)
	}

	db, err := sql.Open(driverName, connStr)
	if err != nil {
		return fmt.Errorf("failed to open SQL Server connection: %w", err)
	}

	// Configure connection pool
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(5 * time.Minute)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("failed to ping SQL Server: %w", err)
	}

	s.db = db
	s.uri = uri
	s.guidConversion = guidConversionEnabled(connStr)
	return nil
}

// URIToConnString converts SQL Server and Azure SQL URIs to the connection
// string format expected by go-mssqldb.
// URI format: mssql://user:pass@host:port/database?param=value
// Conn string format: sqlserver://user:pass@host:port?database=db&param=value
func URIToConnString(uri string) (string, string, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return "", "", err
	}

	scheme := strings.ToLower(u.Scheme)
	isAzureSQL := scheme == "azuresql" || scheme == "azure-sql"
	if !strings.HasPrefix(scheme, "mssql") && scheme != "sqlserver" && !isAzureSQL {
		return "", "", fmt.Errorf("unsupported scheme: %s", scheme)
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "1433"
	}

	var user, password string
	if u.User != nil {
		user = u.User.Username()
		password, _ = u.User.Password()
	}

	database := strings.TrimPrefix(u.Path, "/")
	query := u.Query()
	deleteQueryParamCI(query, "driver")
	normalizeTrustServerCertificate(query)

	if _, hasPacketSize := normalizeQueryParamCI(query, "packet size"); !hasPacketSize {
		query.Set("packet size", defaultPacketSize)
	}

	auth, hasAuthentication := normalizeQueryParamCI(query, "authentication")
	if hasAuthentication {
		deleteQueryParamCI(query, "authentication")
		if _, hasFedAuth := normalizeQueryParamCI(query, "fedauth"); !hasFedAuth {
			if fedAuth := fedAuthFromAuthentication(auth); fedAuth != "" {
				query.Set("fedauth", fedAuth)
			}
		}
	}

	fedAuth, hasFedAuth := normalizeQueryParamCI(query, "fedauth")
	tenantID, hasTenantID := normalizeQueryParamCI(query, "tenant_id")
	if hasTenantID {
		deleteQueryParamCI(query, "tenant_id")
	}

	if isAzureSQL {
		if _, hasEncrypt := normalizeQueryParamCI(query, "encrypt"); !hasEncrypt {
			query.Set("encrypt", "true")
		}
		if !hasFedAuth {
			switch {
			case tenantID != "" && user != "":
				fedAuth = "ActiveDirectoryServicePrincipal"
				query.Set("fedauth", fedAuth)
			case user == "":
				fedAuth = "ActiveDirectoryDefault"
				query.Set("fedauth", fedAuth)
			}
		}
	}

	driverName := sqlServerDriverName
	if isAzureSQL || hasFedAuth || hasAuthentication {
		driverName = azureSQLDriverName
	}

	if tenantID != "" && user != "" && isServicePrincipalFedAuth(fedAuth) && !strings.Contains(user, "@") {
		user = user + "@" + tenantID
	}

	connURL := &url.URL{
		Scheme: "sqlserver",
		Host:   fmt.Sprintf("%s:%s", host, port),
	}

	if user != "" || password != "" {
		if password != "" {
			connURL.User = url.UserPassword(user, password)
		} else {
			connURL.User = url.User(user)
		}
	}

	if database != "" {
		query.Set("database", database)
	}
	connURL.RawQuery = query.Encode()

	return connURL.String(), driverName, nil
}

func normalizeQueryParamCI(query url.Values, canonical string) (string, bool) {
	for key, values := range query {
		if !strings.EqualFold(key, canonical) {
			continue
		}
		value := ""
		if len(values) > 0 {
			value = values[0]
		}
		if key != canonical {
			query.Del(key)
			query.Set(canonical, value)
		}
		return value, true
	}
	return "", false
}

// go-mssqldb parses TrustServerCertificate with strconv.ParseBool, which rejects the ODBC "yes"/"no" spelling.
func normalizeTrustServerCertificate(query url.Values) {
	for key, values := range query {
		if !strings.EqualFold(key, "TrustServerCertificate") {
			continue
		}
		for i, value := range values {
			switch strings.ToLower(strings.TrimSpace(value)) {
			case "yes":
				values[i] = "true"
			case "no":
				values[i] = "false"
			}
		}
	}
}

func deleteQueryParamCI(query url.Values, key string) {
	for existing := range query {
		if strings.EqualFold(existing, key) {
			query.Del(existing)
		}
	}
}

func fedAuthFromAuthentication(authentication string) string {
	normalized := strings.ToLower(strings.ReplaceAll(authentication, " ", ""))
	switch normalized {
	case "activedirectoryaccesstoken", "activedirectoryserviceprincipalaccesstoken":
		return "ActiveDirectoryServicePrincipalAccessToken"
	case "activedirectoryserviceprincipal", "activedirectoryapplication":
		return "ActiveDirectoryServicePrincipal"
	case "activedirectorydefault":
		return "ActiveDirectoryDefault"
	case "activedirectorymanagedidentity", "activedirectorymsi":
		return "ActiveDirectoryManagedIdentity"
	case "activedirectorypassword":
		return "ActiveDirectoryPassword"
	case "activedirectoryazcli":
		return "ActiveDirectoryAzCli"
	case "activedirectorydevicecode":
		return "ActiveDirectoryDeviceCode"
	case "activedirectoryinteractive":
		return "ActiveDirectoryInteractive"
	default:
		return ""
	}
}

func isServicePrincipalFedAuth(fedAuth string) bool {
	return strings.EqualFold(fedAuth, "ActiveDirectoryServicePrincipal") ||
		strings.EqualFold(fedAuth, "ActiveDirectoryApplication")
}

func guidConversionEnabled(connStr string) bool {
	u, err := url.Parse(connStr)
	if err != nil {
		return false
	}

	raw, ok := normalizeQueryParamCI(u.Query(), "guid conversion")
	if !ok || raw == "" {
		return false
	}

	enabled, err := strconv.ParseBool(raw)
	return err == nil && enabled
}

func (s *MSSQLSource) Close(ctx context.Context) error {
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *MSSQLSource) HandlesIncrementality() bool {
	return false
}

func (s *MSSQLSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if _, ok := source.IsCustomQuery(req.Name); ok {
		return source.PartitionedCustomQueryTable(req, s.ExecuteCustomQuery, source.PartitionedCustomQueryOptions{
			QuoteIdentifier: quoteColumn,
			FormatTime:      source.NativeSQLTimeFormat,
			GetSchema:       s.getCustomQuerySchema,
			DiscoverBounds:  s.discoverCustomQueryExtractPartitionBounds,
		})
	}

	tableSchema, err := s.getSchema(ctx, req.Name)
	if err != nil {
		return nil, err
	}

	pks, pksUnique := source.ResolvePrimaryKeys(req.PrimaryKeys, tableSchema.PrimaryKeys, true)

	// Use user's strategy or default to replace
	strategy := req.Strategy
	if strategy == "" {
		strategy = config.StrategyReplace
	}

	tableName := req.Name
	return &source.DynamicSourceTable{
		TableName:                        tableName,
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
			return s.read(ctx, tableName, tableSchema, opts)
		},
	}, nil
}

func (s *MSSQLSource) getSchema(ctx context.Context, table string) (*schema.TableSchema, error) {
	tableRef := parseMSSQLTableRef(table)
	schemaName, tableName := tableRef.schemaName, tableRef.tableName
	query, pkQuery := schemaMetadataQueries(tableRef)

	rows, err := s.db.QueryContext(ctx, query, schemaName, tableName)
	if err != nil {
		return nil, fmt.Errorf("failed to query schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var columns []schema.Column
	for rows.Next() {
		var columnName, dataType, isNullable string
		var numericPrecision, numericScale, charMaxLen sql.NullInt64

		if err := rows.Scan(&columnName, &dataType, &isNullable, &numericPrecision, &numericScale, &charMaxLen); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		dt, precision, scale, arrayType := MapMSSQLToDataType(dataType)

		col := schema.Column{
			Name:      columnName,
			DataType:  dt,
			Nullable:  isNullable == "YES",
			ArrayType: arrayType,
		}

		if numericPrecision.Valid {
			col.Precision = int(numericPrecision.Int64)
		} else if precision > 0 {
			col.Precision = precision
		}

		if numericScale.Valid {
			col.Scale = int(numericScale.Int64)
		} else if scale > 0 {
			col.Scale = scale
		}

		if charMaxLen.Valid {
			col.MaxLength = int(charMaxLen.Int64)
		}

		columns = append(columns, col)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating rows: %w", err)
	}

	if len(columns) == 0 {
		return nil, fmt.Errorf("table %s not found or has no columns", table)
	}

	var primaryKeys []string
	pkRows, err := s.db.QueryContext(ctx, pkQuery, schemaName, tableName)
	if err == nil {
		defer func() { _ = pkRows.Close() }()
		for pkRows.Next() {
			var pkName string
			if err := pkRows.Scan(&pkName); err == nil {
				primaryKeys = append(primaryKeys, pkName)
			}
		}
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

func schemaMetadataQueries(tableRef mssqlTableRef) (string, string) {
	infoSchema := tableRef.informationSchemaQualifier()
	columnsQuery := fmt.Sprintf(`
		SELECT
			COLUMN_NAME,
			DATA_TYPE,
			IS_NULLABLE,
			NUMERIC_PRECISION,
			NUMERIC_SCALE,
			CHARACTER_MAXIMUM_LENGTH
		FROM %s.COLUMNS
		WHERE TABLE_SCHEMA = @p1 AND TABLE_NAME = @p2
		ORDER BY ORDINAL_POSITION
	`, infoSchema)

	pkQuery := fmt.Sprintf(`
		SELECT c.COLUMN_NAME
		FROM %s.TABLE_CONSTRAINTS tc
		JOIN %s.KEY_COLUMN_USAGE c
			ON tc.CONSTRAINT_NAME = c.CONSTRAINT_NAME
			AND tc.TABLE_SCHEMA = c.TABLE_SCHEMA
		WHERE tc.CONSTRAINT_TYPE = 'PRIMARY KEY'
			AND tc.TABLE_SCHEMA = @p1
			AND tc.TABLE_NAME = @p2
		ORDER BY c.ORDINAL_POSITION
	`, infoSchema, infoSchema)

	return columnsQuery, pkQuery
}

func (s *MSSQLSource) read(ctx context.Context, table string, tableSchema *schema.TableSchema, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	startTotal := time.Now()
	config.Debug("[SOURCE] Starting read from %s", table)

	schemaToUse := tableSchema
	if opts.Schema != nil {
		schemaToUse = opts.Schema
		config.Debug("[SOURCE] Using provided schema (%d columns)", len(schemaToUse.Columns))
	} else {
		config.Debug("[SOURCE] Using pre-fetched schema (%d columns)", len(schemaToUse.Columns))
	}

	columns := filterColumns(schemaToUse.Columns, opts.ExcludeColumns)
	arrowSchema := buildArrowSchema(columns)

	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	read := func(ctx context.Context, readOpts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
		return s.readQuery(ctx, table, columns, arrowSchema, batchSize, startTotal, readOpts)
	}
	discover := func(ctx context.Context, readOpts source.ReadOptions) (source.ExtractPartitionBounds, error) {
		return s.discoverExtractPartitionBounds(ctx, table, readOpts)
	}

	return source.ReadExtractPartitions(ctx, opts, tableSchema, read, discover)
}

func (s *MSSQLSource) readQuery(ctx context.Context, table string, columns []schema.Column, arrowSchema *arrow.Schema, batchSize int, startTotal time.Time, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, source.RecordBatchBufferSize(opts, 8))

	go func() {
		defer close(results)

		query := buildSelectQuery(table, columns, opts)

		startQuery := time.Now()
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to query: %w", err)})
			return
		}
		defer func() { _ = rows.Close() }()
		config.Debug("[SOURCE] Query started in %v", time.Since(startQuery))

		batchNum := 0
		totalRows := int64(0)

		for {
			startBatch := time.Now()
			record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, batchSize, opts.MaxBatchBytes, s.guidConversion)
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

func (s *MSSQLSource) discoverExtractPartitionBounds(ctx context.Context, table string, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	query := source.SQLExtractPartitionBoundsQuery(table, opts.ExtractPartitionBy, opts.IncrementalKey, opts.IncrementalKeyDataType, opts.IntervalStart, opts.IntervalEnd, quoteColumn, quoteTable, source.NativeSQLTimeFormat)

	var minValue, maxValue any
	var totalCount, nonNullCount int64
	if err := s.db.QueryRowContext(ctx, query).Scan(&minValue, &maxValue, &totalCount, &nonNullCount); err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover extract partition bounds: %w", err)
	}
	return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, minValue, maxValue, totalCount, nonNullCount)
}

func (s *MSSQLSource) getCustomQuerySchema(ctx context.Context, query string) (*schema.TableSchema, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect custom query schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("failed to get custom query column types: %w", err)
	}
	return &schema.TableSchema{Name: source.CustomQueryTableName, Columns: mssqlCustomQueryColumns(colTypes)}, nil
}

func (s *MSSQLSource) discoverCustomQueryExtractPartitionBounds(ctx context.Context, query string, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	var minValue, maxValue any
	var totalCount, nonNullCount int64
	if err := s.db.QueryRowContext(ctx, query).Scan(&minValue, &maxValue, &totalCount, &nonNullCount); err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover custom query extract partition bounds: %w", err)
	}
	return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, minValue, maxValue, totalCount, nonNullCount)
}

func (s *MSSQLSource) ExecuteCustomQuery(ctx context.Context, query string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		config.Debug("[SOURCE] Executing custom query: %s", query)
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to execute custom query: %w", err)})
			return
		}
		defer func() { _ = rows.Close() }()

		colTypes, err := rows.ColumnTypes()
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to get column types: %w", err)})
			return
		}

		columns := mssqlCustomQueryColumns(colTypes)
		arrowSchema := buildArrowSchema(columns)

		for {
			record, count, err := rowsToArrowRecordBatch(rows, arrowSchema, columns, batchSize, opts.MaxBatchBytes, s.guidConversion)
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

func mssqlCustomQueryColumns(colTypes []*sql.ColumnType) []schema.Column {
	columns := make([]schema.Column, len(colTypes))
	for i, ct := range colTypes {
		dt, precision, scale, arrayType := MapMSSQLToDataType(ct.DatabaseTypeName())
		if dt == schema.TypeDecimal {
			if p, s, ok := ct.DecimalSize(); ok {
				precision, scale = int(p), int(s)
			}
		}
		nullable, _ := ct.Nullable()
		columns[i] = schema.Column{
			Name:      ct.Name(),
			DataType:  dt,
			Nullable:  nullable,
			Precision: precision,
			Scale:     scale,
			ArrayType: arrayType,
		}
	}
	return columns
}

type mssqlTableRef struct {
	parts        []string
	catalogParts []string
	schemaName   string
	tableName    string
}

func parseTableName(table string) (string, string) {
	tableRef := parseMSSQLTableRef(table)
	return tableRef.schemaName, tableRef.tableName
}

func parseMSSQLTableRef(table string) mssqlTableRef {
	parts := splitMSSQLIdentifierPath(table)
	tableName := parts[len(parts)-1]
	schemaName := "dbo"
	if len(parts) > 1 && parts[len(parts)-2] != "" {
		schemaName = parts[len(parts)-2]
	}

	var catalogParts []string
	if len(parts) > 2 {
		catalogParts = parts[:len(parts)-2]
	}

	return mssqlTableRef{
		parts:        parts,
		catalogParts: catalogParts,
		schemaName:   schemaName,
		tableName:    tableName,
	}
}

func (r mssqlTableRef) informationSchemaQualifier() string {
	if len(r.catalogParts) == 0 {
		return "INFORMATION_SCHEMA"
	}
	quotedCatalog := quoteCatalogIdentifierPath(r.catalogParts)
	if quotedCatalog == "" {
		return "INFORMATION_SCHEMA"
	}
	return quotedCatalog + ".INFORMATION_SCHEMA"
}

// splitMSSQLIdentifierPath splits a possibly multi-part, bracket/quote-aware
// identifier into its normalized components. It delegates to the shared
// tablename.Split so source and destination split names identically.
func splitMSSQLIdentifierPath(path string) []string {
	return tablename.Split(path)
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
		colNames[i] = quoteColumn(col.Name)
	}

	// Handle TOP for limit (SQL Server uses TOP instead of LIMIT)
	selectClause := "SELECT"
	if opts.Limit > 0 {
		selectClause = fmt.Sprintf("SELECT TOP %d", opts.Limit)
	}

	query := fmt.Sprintf("%s %s FROM %s", selectClause, strings.Join(colNames, ", "), quoteTable(table))

	var conditions []string
	if opts.IncrementalKey != "" {
		conditions = append(conditions, source.SQLTimeRangeConditions(opts.IncrementalKey, opts.IntervalStart, opts.IntervalEnd, "<=", quoteColumn, source.NativeSQLTimeFormat)...)
	}
	conditions = append(conditions, source.SQLExtractPartitionConditions(opts, quoteColumn, source.NativeSQLTimeFormat)...)

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	return query
}

func quoteTable(table string) string {
	tableRef := parseMSSQLTableRef(table)
	return quoteIdentifierPath(tableRef.parts)
}

// quoteIdentifierPath joins parts as bracket-quoted SQL Server identifiers.
// Empty parts are kept as empty strings so two-dot notation (e.g. [db]..[table])
// round-trips correctly when tableRef.parts is passed directly.
func quoteIdentifierPath(parts []string) string {
	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			quoted = append(quoted, "")
			continue
		}
		quoted = append(quoted, quoteColumn(part))
	}
	return strings.Join(quoted, ".")
}

func quoteCatalogIdentifierPath(parts []string) string {
	quoted := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		quoted = append(quoted, quoteColumn(part))
	}
	return strings.Join(quoted, ".")
}

func quoteColumn(name string) string {
	return fmt.Sprintf("[%s]", strings.ReplaceAll(name, "]", "]]"))
}

func rowsToArrowRecordBatch(rows *sql.Rows, arrowSchema *arrow.Schema, columns []schema.Column, batchSize int, maxBatchBytes int64, guidConversion bool) (arrow.RecordBatch, int64, error) {
	mem := memory.NewGoAllocator()
	builders := make([]array.Builder, len(columns))

	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
	}

	// Prepare scan destinations
	scanDest := make([]interface{}, len(columns))
	for i := range columns {
		scanDest[i] = new(interface{})
	}

	var rowCount int64
	var accBytes int64
	for rows.Next() {
		if err := rows.Scan(scanDest...); err != nil {
			for _, b := range builders {
				b.Release()
			}
			return nil, 0, fmt.Errorf("failed to scan row: %w", err)
		}

		for i, dest := range scanDest {
			val := *dest.(*interface{})
			if columns[i].DataType == schema.TypeUUID {
				var err error
				val, err = normalizeUUIDValue(val, guidConversion)
				if err != nil {
					for _, b := range builders {
						b.Release()
					}
					return nil, 0, fmt.Errorf("failed to convert uniqueidentifier column %q: %w", columns[i].Name, err)
				}
			}
			arrowconv.AppendValue(builders[i], val)
			if maxBatchBytes > 0 {
				accBytes += arrowconv.ValueBytes(val)
			}
		}
		rowCount++

		if batchSize > 0 && rowCount >= int64(batchSize) {
			break
		}
		if maxBatchBytes > 0 && accBytes >= maxBatchBytes {
			break
		}
	}

	if err := rows.Err(); err != nil {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, fmt.Errorf("error iterating rows: %w", err)
	}

	if rowCount == 0 {
		for _, b := range builders {
			b.Release()
		}
		return nil, 0, nil
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
	}

	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)

	for _, arr := range arrays {
		arr.Release()
	}

	return record, rowCount, nil
}

// NormalizeUUIDValue converts the driver's raw uniqueidentifier
// representation into its canonical string form, honoring the connection's
// "guid conversion" byte-order setting. Shared with the CDC source, which
// scans the same driver values.
func NormalizeUUIDValue(val interface{}, guidConversion bool) (interface{}, error) {
	return normalizeUUIDValue(val, guidConversion)
}

// GUIDConversionEnabled reports whether the connection string enables the
// go-mssqldb "guid conversion" setting, which changes uniqueidentifier byte
// order on the wire.
func GUIDConversionEnabled(connStr string) bool {
	return guidConversionEnabled(connStr)
}

func normalizeUUIDValue(val interface{}, guidConversion bool) (interface{}, error) {
	switch v := val.(type) {
	case nil:
		return nil, nil
	case []byte:
		return formatUUIDBytes(v, guidConversion)
	case mssqldb.UniqueIdentifier:
		return v.String(), nil
	case *mssqldb.UniqueIdentifier:
		if v == nil {
			return nil, nil
		}
		return v.String(), nil
	case mssqldb.NullUniqueIdentifier:
		if !v.Valid {
			return nil, nil
		}
		return v.UUID.String(), nil
	case *mssqldb.NullUniqueIdentifier:
		if v == nil || !v.Valid {
			return nil, nil
		}
		return v.UUID.String(), nil
	default:
		return val, nil
	}
}

func formatUUIDBytes(raw []byte, guidConversion bool) (string, error) {
	if len(raw) != 16 {
		return "", fmt.Errorf("invalid uniqueidentifier length %d", len(raw))
	}

	if guidConversion {
		return fmt.Sprintf("%X-%X-%X-%X-%X", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:]), nil
	}

	var uuid mssqldb.UniqueIdentifier
	if err := uuid.Scan(raw); err != nil {
		return "", err
	}
	return uuid.String(), nil
}

// SnapshotIsolationAllowed reports whether the database permits SNAPSHOT
// isolation (sys.databases.snapshot_isolation_state = 1). Shared with the CDC
// source.
func SnapshotIsolationAllowed(ctx context.Context, db *sql.DB) (bool, error) {
	var state int
	if err := db.QueryRowContext(ctx, "SELECT CONVERT(int, snapshot_isolation_state) FROM sys.databases WHERE database_id = DB_ID()").Scan(&state); err != nil {
		return false, fmt.Errorf("failed to check snapshot isolation state: %w", err)
	}
	return state == 1, nil
}

// IsSnapshotIsolationUnavailableError matches error 3952: the database does
// not allow SNAPSHOT isolation (ALLOW_SNAPSHOT_ISOLATION is OFF).
func IsSnapshotIsolationUnavailableError(err error) bool {
	var sqlErr mssqldb.Error
	return errors.As(err, &sqlErr) && sqlErr.Number == 3952
}
