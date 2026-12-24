package trino

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/trinodb/trino-go-client/trino"
)

const (
	sessionHeader = "X-Trino-Session"

	hiveMilliseconds = 3
	hiveMicroseconds = 6
	hiveNanoseconds  = 9

	uuidTextLength = len("00000000-0000-0000-0000-000000000000")
	timeTextLength = len("00:00:00.000000")
)

var hivePrecisionNames = map[int]string{
	hiveMilliseconds: "MILLISECONDS",
	hiveMicroseconds: "MICROSECONDS",
	hiveNanoseconds:  "NANOSECONDS",
}

// hiveTypes says how a Hive catalog stores the types it lacks: timestamps with a time zone as UTC without
// one, and UUIDs and times as text. A nil *hiveTypes stands for any other connector and changes nothing.
type hiveTypes struct {
	catalog string
	// Hive accepts exactly one precision at a time, set by hive.timestamp-precision or the session.
	timestampPrecision int
	setInSession       bool
	overridesUser      bool     // replaces a precision that the connection sets
	partitionedBy      []string // the timestamp columns that partition the table
}

// name adapts a type, or an expression around one, that was written for the other connectors.
func (h *hiveTypes) name(trinoType string) string {
	if h == nil {
		return trinoType
	}
	timestamp := fmt.Sprintf("TIMESTAMP(%d)", h.timestampPrecision)
	return strings.NewReplacer(
		"TIMESTAMP(6) WITH TIME ZONE", timestamp,
		"TIMESTAMP(6)", timestamp,
		"TIME(6)", trinoVarchar,
		"UUID", trinoVarchar,
	).Replace(trinoType)
}

func (h *hiveTypes) sessionProperty() string {
	return h.catalog + ".timestamp_precision"
}

type hiveContextKey struct{}

// hiveTypesFrom returns the types of the first table given to withHiveTypes.
func hiveTypesFrom(ctx context.Context) *hiveTypes {
	if types, _ := ctx.Value(hiveContextKey{}).([]*hiveTypes); len(types) > 0 {
		return types[0]
	}
	return nil
}

// withHiveTypes makes the statements that run with the returned context use the best timestamp precision
// the tables accept. The first table is the one that is written to.
func (d *TrinoDestination) withHiveTypes(ctx context.Context, tables ...string) (context.Context, error) {
	var types []*hiveTypes
	for _, table := range tables {
		catalog, schemaName, tableName := d.parseTableName(table)
		catalog = strings.ToLower(catalog)
		if slices.ContainsFunc(types, func(h *hiveTypes) bool { return h != nil && h.catalog == catalog }) {
			continue
		}
		h, err := d.hiveCatalogTypes(ctx, catalog)
		if err == nil && h != nil && len(types) == 0 {
			h, err = d.hiveTableTypes(ctx, h, trinoTable{catalog, schemaName, tableName})
		}
		if err != nil {
			return nil, err
		}
		types = append(types, h)
	}
	return context.WithValue(ctx, hiveContextKey{}, types), nil
}

// hiveCatalogTypes returns nil if the catalog's connector is not Hive.
func (d *TrinoDestination) hiveCatalogTypes(ctx context.Context, catalog string) (*hiveTypes, error) {
	d.hiveMu.Lock()
	defer d.hiveMu.Unlock()
	if h, ok := d.hiveCatalogs[catalog]; ok {
		return h, nil
	}
	h, err := d.inspectHiveCatalog(ctx, catalog)
	if err != nil {
		return nil, err
	}
	if d.hiveCatalogs == nil {
		d.hiveCatalogs = make(map[string]*hiveTypes)
	}
	d.hiveCatalogs[catalog] = h
	return h, nil
}

func (d *TrinoDestination) inspectHiveCatalog(ctx context.Context, catalog string) (*hiveTypes, error) {
	connector := d.connectorName(ctx, catalog)
	if connector != "" && connector != "hive" {
		return nil, nil
	}
	precision, isDefault, err := d.hiveTimestampPrecision(ctx, catalog)
	if err != nil && connector == "" {
		config.Debug("[TRINO] Could not read the session properties of catalog %s, assuming it is not Hive: %v", catalog, err)
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the timestamp precision of Hive catalog %s: %w", catalog, err)
	}
	if precision == 0 {
		return nil, nil
	}
	configured := &hiveTypes{catalog: catalog, timestampPrecision: precision}
	if precision >= hiveMicroseconds {
		return configured, nil
	}

	reason := "the connection sets " + configured.sessionProperty()
	if isDefault {
		raised := &hiveTypes{catalog: catalog, timestampPrecision: hiveMicroseconds, setInSession: true}
		precision, _, err := d.hiveTimestampPrecision(context.WithValue(ctx, hiveContextKey{}, []*hiveTypes{raised}), catalog)
		var trinoErr *trino.ErrTrino
		switch {
		case err == nil && precision == hiveMicroseconds:
			return raised, nil
		case errors.As(err, &trinoErr) && trinoErr.ErrorName == "PERMISSION_DENIED":
			reason = fmt.Sprintf("the user may not set the session property %s, and the catalog's hive.timestamp-precision is MILLISECONDS", configured.sessionProperty())
		case err != nil:
			return nil, fmt.Errorf("failed to raise the timestamp precision of Hive catalog %s: %w", catalog, err)
		}
	}
	output.Warnf("Warning: timestamps are rounded to milliseconds in Hive catalog %s: %s\n", catalog, reason)
	return configured, nil
}

func (d *TrinoDestination) rejectHiveCDC() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	h, err := d.hiveCatalogTypes(ctx, strings.ToLower(d.catalog))
	if err != nil {
		return err
	}
	if h != nil {
		return fmt.Errorf("CDC is not supported in Trino catalog %s, because it uses the Hive connector; use a catalog of the Iceberg connector", d.catalog)
	}
	return nil
}

// hiveTimestampPrecision returns 0 if the catalog is not Hive. SHOW SESSION needs no privileges, so this
// also works for users who can't see the connector's name.
func (d *TrinoDestination) hiveTimestampPrecision(ctx context.Context, catalog string) (precision int, isDefault bool, err error) {
	pattern := strings.NewReplacer(`\`, `\\`, `_`, `\_`, `%`, `\%`).Replace(catalog) + ".%"
	rows, err := d.db.QueryContext(ctx, "SHOW SESSION LIKE "+escapeString(pattern)+` ESCAPE '\'`)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, value, defaultValue, dataType, description string
		if err := rows.Scan(&name, &value, &defaultValue, &dataType, &description); err != nil {
			return 0, false, err
		}
		switch strings.TrimPrefix(name, catalog+".") {
		case "timestamp_precision":
			for p, precisionName := range hivePrecisionNames {
				if strings.EqualFold(value, precisionName) {
					precision, isDefault = p, value == defaultValue
				}
			}
		case "expire_snapshots_min_retention":
			// An Iceberg property. The Lakehouse connector has those of Hive too, but creates Iceberg tables.
			return 0, false, nil
		}
	}
	return precision, isDefault, rows.Err()
}

// hiveTableTypes lowers the precision for a table partitioned by a timestamp, because Hive only writes
// partitions in milliseconds. The precision applies to all timestamps of a statement.
func (d *TrinoDestination) hiveTableTypes(ctx context.Context, h *hiveTypes, table trinoTable) (*hiveTypes, error) {
	key := strings.ToLower(table.fqn())
	cached, known := d.hiveTimestampPartitions.Load(key)
	if !known {
		found, err := d.readHiveTimestampPartitions(ctx, table)
		if err != nil {
			return nil, err
		}
		cached, known = d.hiveTimestampPartitions.LoadOrStore(key, found)
		if !known && len(found) > 0 && h.timestampPrecision != hiveMilliseconds {
			output.Warnf("Warning: all timestamps are rounded to milliseconds in %s, because it is partitioned by timestamp column %s and Hive only supports milliseconds there\n", table.fqn(), strings.Join(quoteColumns(found), ", "))
		}
	}
	columns := cached.([]string)
	if len(columns) == 0 {
		return h, nil
	}
	if h.timestampPrecision == hiveMilliseconds {
		return &hiveTypes{catalog: h.catalog, timestampPrecision: hiveMilliseconds, partitionedBy: columns}, nil
	}
	return &hiveTypes{catalog: h.catalog, timestampPrecision: hiveMilliseconds, setInSession: true, overridesUser: true, partitionedBy: columns}, nil
}

// readHiveTimestampPartitions returns nothing if the table doesn't exist.
func (d *TrinoDestination) readHiveTimestampPartitions(ctx context.Context, table trinoTable) ([]string, error) {
	rows, err := d.db.QueryContext(ctx, "SHOW COLUMNS FROM "+table.fqn())
	if err != nil {
		if isTrinoMissingObject(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read the partition columns of %s: %w", table.fqn(), err)
	}
	defer func() { _ = rows.Close() }()
	var columns []string
	for rows.Next() {
		var name, dataType, extra, comment string
		if err := rows.Scan(&name, &dataType, &extra, &comment); err != nil {
			return nil, fmt.Errorf("failed to read the partition columns of %s: %w", table.fqn(), err)
		}
		if extra == "partition key" && strings.HasPrefix(dataType, "timestamp") {
			columns = append(columns, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to read the partition columns of %s: %w", table.fqn(), err)
	}
	return columns, nil
}

// hiveSourceColumn gives a source column the type its values have in a Hive table, so that a column
// ingestr stored in another type doesn't look like a type change.
func hiveSourceColumn(source, dest schema.Column) schema.Column {
	from, to := &source.DataType, dest.DataType
	if source.DataType == schema.TypeArray && dest.DataType == schema.TypeArray {
		from, to = &source.ArrayType, dest.ArrayType
	}
	switch {
	case *from == schema.TypeTimestampTZ && to == schema.TypeTimestamp:
		*from = to
	case *from == schema.TypeUUID && to == schema.TypeString:
		*from, source.MaxLength = to, uuidTextLength
	case *from == schema.TypeTime && to == schema.TypeString:
		*from, source.MaxLength = to, timeTextLength
	}
	return source
}

type stagedColumn struct{ table, column string }

// noteRoundedKeys remembers the timestamp columns of a table that milliseconds can't hold. It fails if
// one of them partitions the table.
func (d *TrinoDestination) noteRoundedKeys(ctx context.Context, table string, batch arrow.RecordBatch) error {
	h := hiveTypesFrom(ctx)
	if h == nil {
		return nil
	}
	for i, column := range batch.Columns() {
		timestamps, ok := column.(*array.Timestamp)
		if !ok {
			continue
		}
		for row, value := range timestamps.TimestampValues() {
			if value%1000 != 0 && timestamps.IsValid(row) {
				d.hiveMicrosecondColumns.Store(stagedColumn{table, strings.ToLower(batch.ColumnName(i))}, true)
				break
			}
		}
	}
	return d.rejectRoundedKeys(ctx, table, table)
}

// copyRoundedKeys is for replace, which removes duplicates by merging into a second staging table.
func (d *TrinoDestination) copyRoundedKeys(from, to string) {
	d.hiveMicrosecondColumns.Range(func(key, _ any) bool {
		if staged := key.(stagedColumn); staged.table == from {
			d.hiveMicrosecondColumns.Store(stagedColumn{to, staged.column}, true)
		}
		return true
	})
}

// rejectRoundedKeys fails if Hive would round one of the keys or the column that partitions the target.
// Rows with different keys could then replace each other, and a delete+insert could delete rows next to
// its interval, because it finds rows by the partition they were stored in.
func (d *TrinoDestination) rejectRoundedKeys(ctx context.Context, stagingFQN, targetFQN string, keys ...string) error {
	h := hiveTypesFrom(ctx)
	if h == nil || h.timestampPrecision != hiveMilliseconds {
		return nil
	}
	for _, key := range slices.Concat(keys, h.partitionedBy) {
		if _, rounded := d.hiveMicrosecondColumns.Load(stagedColumn{stagingFQN, strings.ToLower(key)}); rounded {
			return fmt.Errorf("key column %q has timestamps with microseconds, but Hive table %s can only store milliseconds, so different keys could become equal; use a key without microseconds, such as a date", key, targetFQN)
		}
	}
	return nil
}

// hiveSessionRoundTripper sets the timestamp precision of the statement's context. trino-go-client only has session properties for a whole connection.
type hiveSessionRoundTripper struct {
	base http.RoundTripper
}

func (t *hiveSessionRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	types, _ := req.Context().Value(hiveContextKey{}).([]*hiveTypes)
	var properties []string
	if header := strings.Join(req.Header.Values(sessionHeader), ","); header != "" {
		properties = strings.Split(header, ",")
	}
	changed := false
	for _, h := range types {
		if h == nil || !h.setInSession {
			continue
		}
		setsPrecision := func(property string) bool {
			return strings.HasPrefix(strings.TrimSpace(property), h.sessionProperty()+"=")
		}
		if h.overridesUser {
			properties = slices.DeleteFunc(properties, setsPrecision)
		} else if slices.ContainsFunc(properties, setsPrecision) {
			continue
		}
		properties = append(properties, h.sessionProperty()+"="+hivePrecisionNames[h.timestampPrecision])
		changed = true
	}
	if changed {
		req = req.Clone(req.Context())
		req.Header.Set(sessionHeader, strings.Join(properties, ","))
	}
	return t.base.RoundTrip(req)
}
