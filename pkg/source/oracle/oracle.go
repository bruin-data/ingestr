package oracle

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/oracleutil"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	goora "github.com/sijms/go-ora/v2"
)

type OracleSource struct {
	db *sql.DB
	// dataDB reads table data in the driver's raw column mode (see rawrows.go).
	// Result sets in that mode can only be read with NextRaw, so metadata and
	// custom queries use db.
	dataDB    *sql.DB
	uri       string
	tzColumns map[string]bool // columns that are TIMESTAMP WITH TIME ZONE — need SYS_EXTRACT_UTC
	pkUnique  bool
}

func NewOracleSource() *OracleSource {
	return &OracleSource{}
}

func (s *OracleSource) Schemes() []string {
	return []string{"oracle", "oracle+cx_oracle"}
}

func (s *OracleSource) Connect(ctx context.Context, uri string) error {
	connStrs, err := buildConnStrings(uri)
	if err != nil {
		return fmt.Errorf("failed to parse Oracle URI: %w", err)
	}

	db, connStr, err := oracleutil.OpenFirst(ctx, connStrs, func(connStr string) (*sql.DB, error) {
		db, err := sql.Open("oracle", oracleutil.WithDefaultPrefetch(connStr))
		if err != nil {
			return nil, err
		}
		db.SetMaxOpenConns(10)
		db.SetMaxIdleConns(5)
		db.SetConnMaxLifetime(5 * time.Minute)
		return db, nil
	}, func(_ string, err error) {
		config.Debug("[SOURCE] Oracle connection attempt failed: %v", err)
	})
	if err != nil {
		return fmt.Errorf("failed to connect to Oracle: %w", err)
	}

	dataDB, err := sql.Open("oracle", oracleutil.WithOption(oracleutil.WithDefaultPrefetch(connStr), "RAW_COLUMNS", "TRUE"))
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("failed to open Oracle data connection: %w", err)
	}
	dataDB.SetMaxOpenConns(10)
	dataDB.SetMaxIdleConns(5)
	dataDB.SetConnMaxLifetime(5 * time.Minute)

	s.db = db
	s.dataDB = dataDB
	s.uri = uri
	return nil
}

// buildConnStrings returns one or more go-ora connection strings to try.
// When ?service_name= or ?SID= is explicit, returns a single string.
// When only /dbname is in the path (ingestr format), returns two strings:
// first try as SID (ingestr behavior), then as service name (fallback for modern Oracle).
//
// Supported formats:
//   - oracle://user:pass@host:port/dbname              (try SID first, then service name)
//   - oracle+cx_oracle://user:pass@host:port/dbname    (ingestr scheme, same as above)
//   - oracle://user:pass@host:port/?service_name=X     (service name only)
//   - oracle://user:pass@host:port?SID=X               (SID only)
func buildConnStrings(uri string) ([]string, error) {
	normalized := uri
	if strings.HasPrefix(strings.ToLower(uri), "oracle+cx_oracle://") {
		normalized = "oracle://" + uri[len("oracle+cx_oracle://"):]
	}

	normalized, err := oracleutil.LiftInlineDescriptor(normalized)
	if err != nil {
		return nil, err
	}

	u, err := url.Parse(normalized)
	if err != nil {
		return nil, err
	}

	scheme := strings.ToLower(u.Scheme)
	if scheme != "oracle" {
		return nil, fmt.Errorf("unsupported scheme: %s", scheme)
	}

	connStr, hasDescriptor, err := oracleutil.DescriptorConnString(u)
	if err != nil {
		return nil, err
	}
	if hasDescriptor {
		return []string{connStr}, nil
	}

	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "1521"
	}

	var userInfo *url.Userinfo
	if u.User != nil {
		user := u.User.Username()
		password, hasPass := u.User.Password()
		if hasPass {
			userInfo = url.UserPassword(user, password)
		} else {
			userInfo = url.User(user)
		}
	}

	query := u.Query()
	pathValue := strings.TrimPrefix(u.Path, "/")
	serviceName := query.Get("service_name")

	buildURL := func(path string, q url.Values) string {
		connURL := &url.URL{
			Scheme: "oracle",
			Host:   fmt.Sprintf("%s:%s", host, port),
			Path:   path,
			User:   userInfo,
		}
		if len(q) > 0 {
			connURL.RawQuery = q.Encode()
		}
		return connURL.String()
	}

	if serviceName != "" {
		// Explicit service name — single attempt
		q := u.Query()
		q.Del("service_name")
		return []string{buildURL("/"+serviceName, q)}, nil
	}

	if query.Get("SID") != "" {
		// Explicit SID — single attempt
		return []string{buildURL("/", query)}, nil
	}

	if pathValue != "" {
		// Path with no explicit param — try SID first (ingestr compat), then service name (modern Oracle)
		sidQuery := u.Query()
		sidQuery.Set("SID", pathValue)
		svcQuery := u.Query()
		return []string{
			buildURL("/", sidQuery),
			buildURL("/"+pathValue, svcQuery),
		}, nil
	}

	return []string{buildURL("/", query)}, nil
}

func (s *OracleSource) Close(ctx context.Context) error {
	if s.dataDB != nil {
		_ = s.dataDB.Close()
	}
	if s.db != nil {
		return s.db.Close()
	}
	return nil
}

func (s *OracleSource) HandlesIncrementality() bool {
	return false
}

func (s *OracleSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if _, ok := source.IsCustomQuery(req.Name); ok {
		return source.PartitionedCustomQueryTable(req, s.ExecuteCustomQuery, source.PartitionedCustomQueryOptions{
			QuoteIdentifier:         quoteIdentifier,
			FormatTime:              source.NativeSQLTimeFormat,
			GetSchema:               s.getCustomQuerySchema,
			DiscoverBounds:          s.discoverCustomQueryExtractPartitionBounds,
			OmitAliasAS:             true,
			ValidatePartitionColumn: validateOraclePartitionColumn,
		})
	}

	tableSchema, err := s.getSchema(ctx, req.Name)
	if err != nil {
		return nil, err
	}

	pks, pksUnique := source.ResolvePrimaryKeys(req.PrimaryKeys, tableSchema.PrimaryKeys, s.pkUnique)

	strategy := req.Strategy
	if strategy == "" {
		strategy = config.StrategyReplace
	}

	tableName := req.Name
	tzCols := s.tzColumns // snapshot per table to avoid shared state across GetTable calls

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
			return s.read(ctx, tableName, tableSchema, opts, tzCols)
		},
	}, nil
}

func (s *OracleSource) getSchema(ctx context.Context, table string) (*schema.TableSchema, error) {
	schemaName, tableName := parseTableName(table)

	// If no schema specified, get current user as default schema
	if schemaName == "" {
		var currentUser string
		err := s.db.QueryRowContext(ctx, "SELECT USER FROM DUAL").Scan(&currentUser)
		if err != nil {
			return nil, fmt.Errorf("failed to get current user: %w", err)
		}
		schemaName = currentUser
	}

	query := `
		SELECT
			COLUMN_NAME,
			DATA_TYPE,
			NULLABLE,
			DATA_PRECISION,
			DATA_SCALE,
			CHAR_LENGTH
		FROM ALL_TAB_COLUMNS
		WHERE OWNER = :1 AND TABLE_NAME = :2
		ORDER BY COLUMN_ID
	`

	rows, err := s.db.QueryContext(ctx, query, strings.ToUpper(schemaName), strings.ToUpper(tableName))
	if err != nil {
		return nil, fmt.Errorf("failed to query schema: %w", err)
	}
	defer func() { _ = rows.Close() }()

	s.tzColumns = make(map[string]bool)

	var columns []schema.Column
	declaredPrecision := map[string]bool{}
	for rows.Next() {
		var columnName, dataType, nullable string
		var dataPrecision, dataScale, charLength sql.NullInt64

		if err := rows.Scan(&columnName, &dataType, &nullable, &dataPrecision, &dataScale, &charLength); err != nil {
			return nil, fmt.Errorf("failed to scan row: %w", err)
		}

		// Track TIMESTAMP WITH TIME ZONE columns — go-ora drops the TZ offset,
		// so we need to wrap these with SYS_EXTRACT_UTC() in queries.
		upperDataType := strings.ToUpper(dataType)
		if strings.Contains(upperDataType, "WITH TIME ZONE") || strings.Contains(upperDataType, "WITH LOCAL TIME ZONE") {
			s.tzColumns[columnName] = true
		}

		dt, precision, scale, arrayType := MapOracleToDataType(dataType)

		col := schema.Column{
			Name:      columnName,
			DataType:  dt,
			Nullable:  nullable == "Y",
			ArrayType: arrayType,
		}

		if dataPrecision.Valid {
			col.Precision = int(dataPrecision.Int64)
			declaredPrecision[columnName] = true
		} else if dt == schema.TypeDecimal && dataScale.Valid && dataScale.Int64 == 0 {
			// Oracle INTEGER/SMALLINT aliases report as NUMBER with NULL precision and scale=0.
			// Map these to Int64 (BIGINT) to match ingestr/SQLAlchemy behavior.
			col.DataType = schema.TypeInt64
			col.Precision = 0
		} else if precision > 0 {
			col.Precision = precision
		}

		if dataScale.Valid {
			col.Scale = int(dataScale.Int64)
		} else if scale > 0 {
			col.Scale = scale
		}

		if charLength.Valid {
			col.MaxLength = int(charLength.Int64)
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
		SELECT cc.COLUMN_NAME, c.STATUS, c.VALIDATED
		FROM ALL_CONSTRAINTS c
		JOIN ALL_CONS_COLUMNS cc
			ON c.CONSTRAINT_NAME = cc.CONSTRAINT_NAME
			AND c.OWNER = cc.OWNER
		WHERE c.CONSTRAINT_TYPE = 'P'
			AND c.OWNER = :1
			AND c.TABLE_NAME = :2
		ORDER BY cc.POSITION
	`

	pkRows, err := s.db.QueryContext(ctx, pkQuery, strings.ToUpper(schemaName), strings.ToUpper(tableName))
	if err != nil {
		return nil, fmt.Errorf("failed to query primary key: %w", err)
	}
	defer func() { _ = pkRows.Close() }()

	var primaryKeys []string
	enforced := true
	for pkRows.Next() {
		var pkName, status, validated string
		if err := pkRows.Scan(&pkName, &status, &validated); err != nil {
			return nil, fmt.Errorf("failed to read primary key: %w", err)
		}
		primaryKeys = append(primaryKeys, pkName)
		enforced = enforced && status == "ENABLED" && validated == "VALIDATED"
	}
	if err := pkRows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read primary key: %w", err)
	}
	s.pkUnique = enforced && len(primaryKeys) > 0 && primaryKeysConvertLosslessly(columns, primaryKeys, declaredPrecision)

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

func (s *OracleSource) read(ctx context.Context, table string, tableSchema *schema.TableSchema, opts source.ReadOptions, tzColumns map[string]bool) (<-chan source.RecordBatchResult, error) {
	startTotal := time.Now()
	config.Debug("[SOURCE] Starting read from %s", table)

	columns := filterColumns(tableSchema.Columns, opts.ExcludeColumns)
	arrowSchema := buildArrowSchema(columns)

	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	asOf := ""
	if opts.ExtractPartitioningEnabled() {
		asOf = s.snapshotSCN(ctx, table)
	}

	read := func(ctx context.Context, readOpts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
		return s.readQuery(ctx, table, columns, arrowSchema, batchSize, startTotal, readOpts, tzColumns, asOf)
	}
	discover := func(ctx context.Context, readOpts source.ReadOptions) (source.ExtractPartitionBounds, error) {
		return s.discoverExtractPartitionBounds(ctx, table, readOpts, asOf)
	}
	if opts.ExtractPartitioningEnabled() {
		if col, err := source.ValidateExtractPartitionColumn(tableSchema, opts.ExtractPartitionBy); err == nil {
			for _, c := range tableSchema.Columns {
				if c.Name == col {
					if err := validateOraclePartitionColumn(c); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return source.ReadExtractPartitions(ctx, opts, tableSchema, read, discover)
}

// snapshotSCN returns an SCN that every partition of an extract-partitioned
// read queries AS OF, so the parallel sessions see one consistent snapshot. It
// needs the current SCN (V$DATABASE or DBMS_FLASHBACK) and flashback query on
// the table; without them each partition reads at its own start time.
func (s *OracleSource) snapshotSCN(ctx context.Context, table string) string {
	var scn string
	for _, query := range []string{
		"SELECT TO_CHAR(CURRENT_SCN) FROM V$DATABASE",
		"SELECT TO_CHAR(DBMS_FLASHBACK.GET_SYSTEM_CHANGE_NUMBER) FROM DUAL",
	} {
		if err := s.db.QueryRowContext(ctx, query).Scan(&scn); err == nil {
			break
		}
		scn = ""
	}
	if scn == "" {
		config.Debug("[SOURCE] Partitions of %s read independently: the current SCN is not readable (grant SELECT on V_$DATABASE or EXECUTE on DBMS_FLASHBACK for a consistent snapshot)", table)
		return ""
	}
	var probe int
	err := s.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s AS OF SCN %s WHERE ROWNUM = 1", quoteTable(table), scn)).Scan(&probe)
	if err != nil {
		config.Debug("[SOURCE] Partitions of %s read independently: flashback query failed: %v", table, err)
		return ""
	}
	config.Debug("[SOURCE] Partitions of %s read as of SCN %s", table, scn)
	return scn
}

// primaryKeysConvertLosslessly reports whether distinct key values stay
// distinct after conversion to Arrow. Fractional seconds beyond microseconds,
// NUMBERs without a declared precision (read as DECIMAL(38,9)) and floats can
// collapse distinct keys, so those keys are not reported as unique.
func primaryKeysConvertLosslessly(columns []schema.Column, primaryKeys []string, declaredPrecision map[string]bool) bool {
	for _, pk := range primaryKeys {
		lossless := false
		for _, col := range columns {
			if col.Name != pk {
				continue
			}
			switch col.DataType {
			case schema.TypeString, schema.TypeBinary, schema.TypeInt8, schema.TypeInt16, schema.TypeInt32, schema.TypeInt64:
				lossless = true
			case schema.TypeDecimal:
				lossless = declaredPrecision[col.Name] && col.Precision <= 38 && col.Scale >= 0 && col.Scale <= col.Precision
			case schema.TypeTimestamp, schema.TypeTimestampTZ:
				lossless = col.Scale <= 6
			}
		}
		if !lossless {
			return false
		}
	}
	return true
}

func oracleNumericPartitionColumn(col schema.Column) bool {
	switch col.DataType {
	case schema.TypeInt8, schema.TypeInt16, schema.TypeInt32, schema.TypeInt64:
		return true
	case schema.TypeDecimal:
		return col.Scale == 0
	}
	return false
}

func validateOraclePartitionColumn(col schema.Column) error {
	if !oracleNumericPartitionColumn(col) {
		return fmt.Errorf("oracle extract partitioning supports integer columns only; %q is %s", col.Name, col.DataType)
	}
	return nil
}

func (s *OracleSource) discoverExtractPartitionBounds(ctx context.Context, table string, opts source.ReadOptions, asOf string) (source.ExtractPartitionBounds, error) {
	partition := quoteIdentifier(opts.ExtractPartitionBy)
	query := fmt.Sprintf("SELECT MIN(%s), MAX(%s), COUNT(*), COUNT(%s) FROM %s%s", partition, partition, partition, quoteTable(table), asOfClause(asOf))
	bounds, err := s.queryNumericPartitionBounds(ctx, query, opts)
	if err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover extract partition bounds: %w", err)
	}
	return bounds, nil
}

func (s *OracleSource) discoverCustomQueryExtractPartitionBounds(ctx context.Context, query string, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	bounds, err := s.queryNumericPartitionBounds(ctx, query, opts)
	if err != nil {
		return source.ExtractPartitionBounds{}, fmt.Errorf("failed to discover custom query extract partition bounds: %w", err)
	}
	return bounds, nil
}

func (s *OracleSource) queryNumericPartitionBounds(ctx context.Context, query string, opts source.ReadOptions) (source.ExtractPartitionBounds, error) {
	config.Debug("[SOURCE] Bounds query: %s", query)
	var minValue, maxValue sql.NullInt64
	var totalCount, nonNullCount int64
	if err := s.db.QueryRowContext(ctx, query).Scan(&minValue, &maxValue, &totalCount, &nonNullCount); err != nil {
		return source.ExtractPartitionBounds{}, err
	}
	var lo, hi any
	if minValue.Valid {
		lo, hi = minValue.Int64, maxValue.Int64
	}
	return source.ExtractPartitionBoundsFromValues(opts.ExtractPartitionKind, lo, hi, totalCount, nonNullCount)
}

func (s *OracleSource) getCustomQuerySchema(ctx context.Context, query string) (*schema.TableSchema, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect custom query schema: %w", err)
	}
	defer func() { _ = rows.Close() }()
	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return nil, fmt.Errorf("failed to get custom query column types: %w", err)
	}
	return &schema.TableSchema{Name: source.CustomQueryTableName, Columns: customQueryColumns(colTypes)}, nil
}

func customQueryColumns(colTypes []*sql.ColumnType) []schema.Column {
	columns := make([]schema.Column, len(colTypes))
	for i, ct := range colTypes {
		dt, precision, scale, arrayType := MapOracleToDataType(ct.DatabaseTypeName())
		// Expressions and unconstrained NUMBERs report an out-of-range scale; keep the default for them.
		if p, s, ok := ct.DecimalSize(); ok && dt == schema.TypeDecimal && p > 0 && s >= 0 && s <= p {
			precision, scale = int(p), int(s)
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

// readRaw reads the query in the driver's raw column mode. It reports false,
// without reading rows, when the result set has column types that mode skips.
func (s *OracleSource) readRaw(ctx context.Context, query string, arrowSchema *arrow.Schema, columns []schema.Column, batchSize int, maxBatchBytes int64, results chan<- source.RecordBatchResult) (bool, error) {
	conn, err := s.dataDB.Conn(ctx)
	if err != nil {
		return true, fmt.Errorf("failed to get connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	handled := true
	err = conn.Raw(func(driverConn any) error {
		queryer, ok := driverConn.(driver.QueryerContext)
		if !ok {
			handled = false
			return nil
		}
		rows, err := queryer.QueryContext(ctx, query, nil)
		if err != nil {
			return fmt.Errorf("failed to query: %w", err)
		}
		defer func() { _ = rows.Close() }()
		ds, ok := rows.(*goora.DataSet)
		if !ok || !ds.RawMode() {
			handled = false
			return nil
		}
		types := ds.RawColumnTypes()
		if len(types) != len(columns) {
			handled = false
			return nil
		}
		defer beginOracleReadGC()()
		values := make([][]byte, len(columns))
		pipe := newRawRowPipe(ctx, ds, len(columns))
		defer pipe.Close()
		for {
			record, count, err := rawRowsToArrowRecordBatch(pipe, types, values, arrowSchema, columns, batchSize, maxBatchBytes)
			if err != nil {
				return err
			}
			if count == 0 {
				return nil
			}
			select {
			case results <- source.RecordBatchResult{Batch: record}:
			case <-ctx.Done():
				record.Release()
				return ctx.Err()
			}
		}
	})
	return handled, err
}

func (s *OracleSource) readQuery(ctx context.Context, table string, columns []schema.Column, arrowSchema *arrow.Schema, batchSize int, startTotal time.Time, opts source.ReadOptions, tzColumns map[string]bool, asOf string) (<-chan source.RecordBatchResult, error) {
	results := make(chan source.RecordBatchResult, source.RecordBatchBufferSize(opts, 8))

	go func() {
		defer close(results)

		query := buildSelectQueryAsOf(table, columns, opts, tzColumns, asOf)
		rawQuery := buildSelectQueryFor(table, columns, opts, tzColumns, asOf, true)
		config.Debug("[SOURCE] Query: %s", rawQuery)

		startQuery := time.Now()
		if handled, err := s.readRaw(ctx, rawQuery, arrowSchema, columns, batchSize, opts.MaxBatchBytes, results); handled {
			if err != nil {
				select {
				case results <- source.RecordBatchResult{Err: err}:
				case <-ctx.Done():
				}
			}
			config.Debug("[SOURCE] Raw read finished in %v", time.Since(startTotal))
			return
		}
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: fmt.Errorf("failed to query: %w", err)})
			return
		}
		defer func() { _ = rows.Close() }()
		config.Debug("[SOURCE] Query started in %v", time.Since(startQuery))
		defer beginOracleReadGC()()
		pipe := newRowPipe(ctx, rows, len(columns))
		defer pipe.Close()

		batchNum := 0
		totalRows := int64(0)

		for {
			startBatch := time.Now()
			record, count, err := rowsToArrowRecordBatch(pipe, arrowSchema, columns, batchSize, opts.MaxBatchBytes)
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

			select {
			case results <- source.RecordBatchResult{Batch: record}:
			case <-ctx.Done():
				record.Release()
				return
			}
		}

		config.Debug("[SOURCE] Total: %d rows in %d batches, read time: %v", totalRows, batchNum, time.Since(startTotal))
	}()

	return results, nil
}

func (s *OracleSource) ExecuteCustomQuery(ctx context.Context, query string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 100000
	}

	results := make(chan source.RecordBatchResult, source.RecordBatchBufferSize(opts, 8))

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

		columns := customQueryColumns(colTypes)
		arrowSchema := buildArrowSchema(columns)
		defer beginOracleReadGC()()
		pipe := newRowPipe(ctx, rows, len(columns))
		defer pipe.Close()

		for {
			record, count, err := rowsToArrowRecordBatch(pipe, arrowSchema, columns, batchSize, opts.MaxBatchBytes)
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
	return "", table
}

func filterColumns(columns []schema.Column, exclude []string) []schema.Column {
	if len(exclude) == 0 {
		return columns
	}

	excludeMap := make(map[string]bool)
	for _, col := range exclude {
		excludeMap[strings.ToUpper(col)] = true
	}

	var filtered []schema.Column
	for _, col := range columns {
		if !excludeMap[strings.ToUpper(col.Name)] {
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

func asOfClause(scn string) string {
	if scn == "" {
		return ""
	}
	return " AS OF SCN " + scn
}

func buildSelectQuery(table string, columns []schema.Column, opts source.ReadOptions, tzColumns map[string]bool) string {
	return buildSelectQueryAsOf(table, columns, opts, tzColumns, "")
}

func buildSelectQueryAsOf(table string, columns []schema.Column, opts source.ReadOptions, tzColumns map[string]bool, asOf string) string {
	return buildSelectQueryFor(table, columns, opts, tzColumns, asOf, false)
}

// buildSelectQueryFor builds the table query. rawMode selects plain date and
// time columns: the raw column decoder reads them as UTC directly, so the
// FROM_TZ wrapping the driver path needs would only cost server CPU.
func buildSelectQueryFor(table string, columns []schema.Column, opts source.ReadOptions, tzColumns map[string]bool, asOf string, rawMode bool) string {
	colNames := make([]string, len(columns))
	for i, col := range columns {
		name := quoteIdentifier(col.Name)
		if rawMode {
			if tzColumns[col.Name] {
				colNames[i] = fmt.Sprintf("SYS_EXTRACT_UTC(%s) AS %s", name, name)
			} else {
				colNames[i] = name
			}
			continue
		}
		// Date and time values arrive as TIMESTAMP WITH TIME ZONE at +00:00: go-ora
		// decodes those straight to UTC, while plain DATE/TIMESTAMP values cost
		// a zone comparison (and a time.Now call) each. SYS_EXTRACT_UTC keeps the
		// absolute instant of zoned columns, whose offset go-ora would drop.
		switch {
		case tzColumns[col.Name]:
			colNames[i] = fmt.Sprintf("FROM_TZ(SYS_EXTRACT_UTC(%s), '+00:00') AS %s", name, name)
		case col.DataType == schema.TypeTimestamp:
			colNames[i] = fmt.Sprintf("FROM_TZ(%s, '+00:00') AS %s", name, name)
		case col.DataType == schema.TypeTimestampTZ:
			colNames[i] = fmt.Sprintf("FROM_TZ(CAST(%s AS TIMESTAMP(0)), '+00:00') AS %s", name, name)
		default:
			colNames[i] = name
		}
	}

	query := fmt.Sprintf("SELECT %s FROM %s%s", strings.Join(colNames, ", "), quoteTable(table), asOfClause(asOf))

	var conditions []string
	if opts.IncrementalKey != "" {
		if opts.IntervalStart != nil {
			conditions = append(conditions, fmt.Sprintf("%s >= TO_TIMESTAMP('%s', 'YYYY-MM-DD HH24:MI:SS')", quoteIdentifier(opts.IncrementalKey), opts.IntervalStart.Format("2006-01-02 15:04:05")))
		}
		if opts.IntervalEnd != nil {
			conditions = append(conditions, fmt.Sprintf("%s <= TO_TIMESTAMP('%s', 'YYYY-MM-DD HH24:MI:SS')", quoteIdentifier(opts.IncrementalKey), opts.IntervalEnd.Format("2006-01-02 15:04:05")))
		}
	}

	if opts.ExtractPartitionIsNull {
		conditions = append(conditions, quoteIdentifier(opts.ExtractPartitionBy)+" IS NULL")
	} else if opts.ExtractPartitionBy != "" {
		conditions = append(conditions, source.SQLNumericRangeConditions(opts.ExtractPartitionBy, opts.ExtractPartitionNumericStart, opts.ExtractPartitionNumericEnd, opts.ExtractPartitionEndOperator(), quoteIdentifier)...)
	}

	if len(conditions) > 0 {
		query += " WHERE " + strings.Join(conditions, " AND ")
	}

	if opts.Limit > 0 {
		query += fmt.Sprintf(" FETCH FIRST %d ROWS ONLY", opts.Limit)
	}

	return query
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func quoteTable(table string) string {
	parts := strings.SplitN(table, ".", 2)
	if len(parts) == 2 {
		return quoteIdentifier(strings.ToUpper(parts[0])) + "." + quoteIdentifier(strings.ToUpper(parts[1]))
	}
	return quoteIdentifier(strings.ToUpper(table))
}

func rowsToArrowRecordBatch(pipe *rowPipe, arrowSchema *arrow.Schema, columns []schema.Column, batchSize int, maxBatchBytes int64) (arrow.RecordBatch, int64, error) {
	mem := memory.NewGoAllocator()
	builders := make([]array.Builder, len(columns))
	for i, field := range arrowSchema.Fields() {
		builders[i] = array.NewBuilder(mem, field.Type)
	}
	release := func() {
		for _, b := range builders {
			b.Release()
		}
	}

	var rowCount int64
	var accBytes int64
	for {
		row, ok := pipe.Next()
		if !ok {
			break
		}
		for i, val := range row {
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

	if rowCount == 0 {
		release()
		return nil, 0, pipe.Err()
	}

	arrays := make([]arrow.Array, len(builders))
	for i, b := range builders {
		arrays[i] = b.NewArray()
	}
	release()

	record := array.NewRecordBatch(arrowSchema, arrays, rowCount)
	for _, arr := range arrays {
		arr.Release()
	}
	return record, rowCount, nil
}
