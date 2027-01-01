package iceberg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow/array"
	iceberggo "github.com/apache/iceberg-go"
	icebergcatalog "github.com/apache/iceberg-go/catalog"
	_ "github.com/apache/iceberg-go/catalog/glue"
	_ "github.com/apache/iceberg-go/catalog/hadoop"
	_ "github.com/apache/iceberg-go/catalog/hive"
	_ "github.com/apache/iceberg-go/catalog/rest"
	_ "github.com/apache/iceberg-go/catalog/rest/sigv4"
	_ "github.com/apache/iceberg-go/catalog/sql"
	_ "github.com/apache/iceberg-go/io/gocloud"
	icebergtable "github.com/apache/iceberg-go/table"
	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

type preparedTable struct {
	schema      *schema.TableSchema
	replace     bool
	partitionBy string
}

type Destination struct {
	cfg     icebergConfig
	catalog icebergcatalog.Catalog

	mu                       sync.Mutex
	prepared                 map[string]preparedTable
	orphanCleanupLastAttempt map[string]time.Time
}

const (
	managedExpiresAtProperty = "ingestr.managed-staging.expires-at-ms"
	orphanCleanupRetention   = 72 * time.Hour
	orphanCleanupInterval    = 24 * time.Hour
)

func NewDestination() *Destination {
	return &Destination{}
}

func (d *Destination) Schemes() []string {
	return []string{"iceberg", "iceberg+rest", "iceberg+r2", "iceberg+glue", "iceberg+hive", "iceberg+hadoop", "iceberg+sql", "iceberg+sqlite", "iceberg+postgres"}
}

func (d *Destination) Connect(ctx context.Context, rawURI string) error {
	cfg, err := parseIcebergConfig(rawURI)
	if err != nil {
		return err
	}

	cat, err := icebergcatalog.Load(ctx, cfg.CatalogName, cfg.Properties)
	if err != nil {
		return fmt.Errorf("iceberg: failed to load catalog: %w", err)
	}

	d.cfg = cfg
	d.catalog = cat
	d.prepared = make(map[string]preparedTable)
	d.orphanCleanupLastAttempt = make(map[string]time.Time)
	config.Debug("[ICEBERG] Connected catalog type=%s name=%s", cat.CatalogType(), cfg.CatalogName)
	return nil
}

// ManagedStagingPolicy keeps the default _bruin_staging namespace, except on S3
// Tables, which rejects namespaces starting with an underscore.
func (d *Destination) ManagedStagingPolicy() destination.ReplaceStagingPolicy {
	policy := destination.ReplaceStagingPolicy{DefaultPlacement: destination.ReplaceStagingManagedSchema}
	if isS3TablesCatalog(d.cfg.Properties) {
		policy.DefaultManagedSchema = "bruin_staging"
	}
	return policy
}

func (d *Destination) Close(ctx context.Context) error {
	cat := d.catalog
	d.catalog = nil
	d.prepared = nil
	d.orphanCleanupLastAttempt = nil
	if closer, ok := cat.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			return fmt.Errorf("iceberg: failed to close catalog: %w", err)
		}
	}
	return nil
}

func (d *Destination) PrepareTable(ctx context.Context, opts destination.PrepareOptions) error {
	if d.catalog == nil {
		return errors.New("iceberg destination not connected")
	}
	if opts.Schema == nil {
		return errors.New("iceberg destination requires schema")
	}
	tableSchema := prepareTableSchema(opts.Schema, opts.PrimaryKeys)

	ident, err := parseIdentifier(opts.Table)
	if err != nil {
		return err
	}
	namespace := icebergcatalog.NamespaceFromIdent(ident)
	if err := d.ensureNamespace(ctx, namespace); err != nil {
		return err
	}
	if opts.ExpiresAfter > 0 {
		d.purgeExpiredManagedTables(ctx, namespace, ident, time.Now())
	}

	exists, err := d.tableExists(ctx, ident)
	if err != nil {
		return err
	}
	if exists {
		tbl, err := d.catalog.LoadTable(ctx, ident)
		if err != nil {
			return fmt.Errorf("iceberg: failed to load table %s: %w", opts.Table, err)
		}
		d.cleanupOldOrphans(ctx, tbl)
		if opts.DropFirst {
			if err := validateIdentifierFieldsForEvolution(tbl.Schema(), tableSchema, true); err != nil {
				return err
			}
		}
		if opts.ExpiresAfter > 0 {
			if err := setManagedExpiration(ctx, tbl, time.Now().Add(opts.ExpiresAfter)); err != nil {
				return fmt.Errorf("iceberg: failed to refresh managed table expiration for %s: %w", opts.Table, err)
			}
		}
	} else {
		createOpts := opts
		createOpts.Schema = tableSchema
		if err := d.createTable(ctx, ident, createOpts); err != nil {
			return err
		}
	}

	d.mu.Lock()
	d.prepared[opts.Table] = preparedTable{schema: tableSchema, replace: opts.DropFirst, partitionBy: opts.PartitionBy}
	d.mu.Unlock()
	return nil
}

func (d *Destination) Write(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	return d.WriteParallel(ctx, records, opts)
}

func (d *Destination) WriteParallel(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	if d.catalog == nil {
		return errors.New("iceberg destination not connected")
	}
	ident, err := parseIdentifier(opts.Table)
	if err != nil {
		return err
	}
	tbl, err := d.catalog.LoadTable(ctx, ident)
	if err != nil {
		return fmt.Errorf("iceberg: failed to load table %s: %w", opts.Table, err)
	}

	prepared := d.lookupPrepared(opts.Table)
	writeSchema := prepared.schema
	if writeSchema == nil {
		writeSchema = opts.Schema
	}
	if writeSchema == nil {
		return errors.New("iceberg destination requires schema for write")
	}

	targetSchema := tbl.Schema()
	if prepared.replace && prepared.schema != nil {
		targetSchema, err = icebergSchemaFromTableSchema(prepared.schema)
		if err != nil {
			return fmt.Errorf("iceberg: failed to build replacement schema for table %s: %w", opts.Table, err)
		}
	}
	reader, err := newTableRecordBatchReader(ctx, records, icebergArrowSchema(writeSchema), targetSchema)
	if err != nil {
		return fmt.Errorf("iceberg: invalid write schema for table %s: %w", opts.Table, err)
	}
	defer reader.Release()

	var writeReader array.RecordReader = reader
	if opts.DeduplicatePrimaryKeys {
		if !prepared.replace {
			return fmt.Errorf("iceberg: primary-key deduplication is only supported for replace writes")
		}
		if len(opts.PrimaryKeys) > 0 && !identifierFieldsEqual(targetSchema, opts.PrimaryKeys, false) {
			return fmt.Errorf("iceberg: requested deduplication keys do not match table %s identifier fields", opts.Table)
		}
		primaryKeys, err := identifierFieldNames(targetSchema)
		if err != nil {
			return fmt.Errorf("iceberg: failed to resolve identifier fields for table %s: %w", opts.Table, err)
		}
		if len(primaryKeys) == 0 {
			return fmt.Errorf("iceberg: table %s has no identifier fields for replace deduplication", opts.Table)
		}

		deduped, sorter, err := newDeduplicatedReplaceReader(reader, primaryKeys, opts.IncrementalKey, opts.Table)
		if err != nil {
			return fmt.Errorf("iceberg: failed to deduplicate replacement data for table %s: %w", opts.Table, err)
		}
		defer sorter.Close()
		defer deduped.Release()
		writeReader = deduped
	}

	props := iceberggo.Properties{
		"ingestr.destination": "iceberg",
	}
	if prepared.replace {
		props["ingestr.operation"] = "replace"
		_, err = d.overwritePrepared(ctx, tbl, writeReader, props, prepared)
	} else {
		props["ingestr.operation"] = "append"
		_, err = tbl.Append(ctx, reader, props)
		if err == nil {
			err = reader.Err()
		}
	}
	if err != nil {
		return fmt.Errorf("iceberg: failed to write table %s: %w", opts.Table, err)
	}
	return nil
}

func (d *Destination) SwapTable(_ context.Context, _ destination.SwapOptions) error {
	return errors.New("iceberg destination does not support atomic table swap")
}

func (d *Destination) DropTable(ctx context.Context, table string) error {
	if d.catalog == nil {
		return errors.New("iceberg destination not connected")
	}
	ident, err := parseIdentifier(table)
	if err != nil {
		return err
	}
	if err := d.purgeTable(ctx, ident); err != nil && !isMissingTableOrNamespace(err) {
		return fmt.Errorf("iceberg: failed to drop table %s: %w", table, err)
	}
	d.mu.Lock()
	delete(d.prepared, table)
	delete(d.orphanCleanupLastAttempt, table)
	d.mu.Unlock()
	return nil
}

func (d *Destination) Exec(ctx context.Context, sql string, args ...interface{}) error {
	return errors.New("iceberg destination does not support SQL execution")
}

func (d *Destination) BeginTransaction(ctx context.Context) (destination.Transaction, error) {
	return nil, errors.New("iceberg destination does not support SQL transactions")
}

func (d *Destination) GetTableSchema(ctx context.Context, table string) (*schema.TableSchema, error) {
	if d.catalog == nil {
		return nil, errors.New("iceberg destination not connected")
	}
	ident, err := parseIdentifier(table)
	if err != nil {
		return nil, err
	}
	exists, err := d.tableExists(ctx, ident)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}

	tbl, err := d.catalog.LoadTable(ctx, ident)
	if err != nil {
		if isMissingTableOrNamespace(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("iceberg: failed to load table %s: %w", table, err)
	}
	return tableSchemaFromIceberg(table, tbl.Schema())
}

func (d *Destination) GetScheme() string {
	return "iceberg"
}

func (d *Destination) SupportsReplaceStrategy() bool            { return true }
func (d *Destination) SupportsAppendStrategy() bool             { return true }
func (d *Destination) SupportsMergeStrategy() bool              { return true }
func (d *Destination) SupportsDeleteInsertStrategy() bool       { return true }
func (d *Destination) SupportsDeleteInsertScope() bool          { return true }
func (d *Destination) SupportsSCD2Strategy() bool               { return true }
func (d *Destination) SupportsAtomicSwap() bool                 { return false }
func (d *Destination) SupportsDirectReplaceDeduplication() bool { return true }
func (d *Destination) SupportsCDCMerge() bool                   { return true }
func (d *Destination) SupportsCDCUnchangedCols() bool           { return true }

func (d *Destination) createTable(ctx context.Context, ident icebergtable.Identifier, opts destination.PrepareOptions) error {
	iceSchema, err := icebergSchemaFromTableSchema(opts.Schema)
	if err != nil {
		return err
	}

	properties := maps.Clone(d.cfg.TableProperties)
	if properties == nil {
		properties = iceberggo.Properties{}
	}
	if opts.ExpiresAfter > 0 {
		properties[managedExpiresAtProperty] = strconv.FormatInt(time.Now().Add(opts.ExpiresAfter).UnixMilli(), 10)
	}

	createOpts := []icebergcatalog.CreateTableOpt{}
	if len(properties) > 0 {
		createOpts = append(createOpts, icebergcatalog.WithProperties(properties))
	}
	if d.cfg.TableLocation != "" {
		createOpts = append(createOpts, icebergcatalog.WithLocation(renderTableLocation(d.cfg.TableLocation, ident)))
	}
	if opts.PartitionBy != "" {
		spec, err := newPartitionSpec(iceSchema, opts.PartitionBy)
		if err != nil {
			return err
		}
		createOpts = append(createOpts, icebergcatalog.WithPartitionSpec(&spec))
	}

	if err := d.ensureLocalTableDirs(ident); err != nil {
		return err
	}
	if _, err := d.catalog.CreateTable(ctx, ident, iceSchema, createOpts...); err != nil {
		if errors.Is(err, icebergcatalog.ErrTableAlreadyExists) {
			return nil
		}
		return fmt.Errorf("iceberg: failed to create table %s: %w", strings.Join(ident, "."), err)
	}
	return nil
}

func setManagedExpiration(ctx context.Context, tbl *icebergtable.Table, expiresAt time.Time) error {
	txn := tbl.NewTransaction()
	if err := txn.SetProperties(iceberggo.Properties{
		managedExpiresAtProperty: strconv.FormatInt(expiresAt.UnixMilli(), 10),
	}); err != nil {
		return err
	}
	_, err := txn.Commit(ctx)
	return err
}

func (d *Destination) purgeTable(ctx context.Context, ident icebergtable.Identifier) error {
	if purger, ok := d.catalog.(icebergcatalog.PurgeableTable); ok {
		return purger.PurgeTable(ctx, ident)
	}
	return d.catalog.DropTable(ctx, ident)
}

func (d *Destination) purgeExpiredManagedTables(ctx context.Context, namespace, exclude icebergtable.Identifier, now time.Time) {
	var expired []icebergtable.Identifier
	for ident, err := range d.catalog.ListTables(ctx, namespace) {
		if err != nil {
			config.Debug("[ICEBERG] Warning: failed to list managed tables for expiry cleanup: %v", err)
			return
		}
		if slices.Equal(ident, exclude) {
			continue
		}
		tbl, err := d.catalog.LoadTable(ctx, ident)
		if err != nil {
			if !isMissingTableOrNamespace(err) {
				config.Debug("[ICEBERG] Warning: failed to load managed table %s for expiry cleanup: %v", strings.Join(ident, "."), err)
			}
			continue
		}
		expiresAtMillis, err := strconv.ParseInt(tbl.Properties().Get(managedExpiresAtProperty, ""), 10, 64)
		if err != nil || now.Before(time.UnixMilli(expiresAtMillis)) {
			continue
		}
		expired = append(expired, ident)
	}
	for _, ident := range expired {
		if err := d.purgeTable(ctx, ident); err != nil && !isMissingTableOrNamespace(err) {
			config.Debug("[ICEBERG] Warning: failed to purge expired managed table %s: %v", strings.Join(ident, "."), err)
		}
	}
}

func (d *Destination) cleanupOldOrphans(ctx context.Context, tbl *icebergtable.Table) {
	if !tbl.Properties().GetBool("gc.enabled", true) {
		return
	}
	tableName := strings.Join(tbl.Identifier(), ".")
	now := time.Now()
	d.mu.Lock()
	if lastAttempt := d.orphanCleanupLastAttempt[tableName]; now.Sub(lastAttempt) < orphanCleanupInterval {
		d.mu.Unlock()
		return
	}
	d.orphanCleanupLastAttempt[tableName] = now
	d.mu.Unlock()

	result, err := tbl.DeleteOrphanFiles(ctx, icebergtable.WithFilesOlderThan(orphanCleanupRetention))
	if err != nil {
		config.Debug("[ICEBERG] Warning: failed to clean old orphan files for table %s: %v", tableName, err)
		return
	}
	if len(result.DeletedFiles) > 0 {
		config.Debug("[ICEBERG] Removed %d old orphan file(s) for table %s", len(result.DeletedFiles), tableName)
	}
}

// sameIcebergType compares types ignoring list element IDs, which each table assigns itself.
func sameIcebergType(a, b iceberggo.Type) bool {
	al, aIsList := a.(*iceberggo.ListType)
	bl, bIsList := b.(*iceberggo.ListType)
	if aIsList && bIsList {
		return al.ElementRequired == bl.ElementRequired && sameIcebergType(al.Element, bl.Element)
	}
	return a.Equals(b)
}

func (d *Destination) stageTableSchemaUpdate(txn *icebergtable.Transaction, tbl *icebergtable.Table, desired *schema.TableSchema, reset bool) (bool, error) {
	if err := validateIdentifierFieldsForEvolution(tbl.Schema(), desired, reset); err != nil {
		return false, err
	}
	update := txn.UpdateSchema(true, reset, icebergtable.WithNameMapping(tbl.NameMapping()))
	changed := false

	desiredColumns := make(map[string]struct{}, len(desired.Columns))
	for _, col := range desired.Columns {
		desiredColumns[col.Name] = struct{}{}
	}
	if reset {
		for _, field := range tbl.Schema().Fields() {
			if _, ok := desiredColumns[field.Name]; ok {
				continue
			}
			update.DeleteColumn([]string{field.Name})
			changed = true
		}
	}

	for _, col := range desired.Columns {
		targetType, err := icebergTypeForColumn(col)
		if err != nil {
			return false, fmt.Errorf("iceberg: failed to map column %q type: %w", col.Name, err)
		}
		field, ok := tbl.Schema().FindFieldByName(col.Name)
		if !ok {
			update.AddColumn([]string{col.Name}, targetType, "", reset && !col.Nullable, nil)
			changed = true
			continue
		}

		if !sameIcebergType(field.Type, targetType) {
			path, from, to := []string{col.Name}, field.Type, targetType
			oldList, oldIsList := field.Type.(*iceberggo.ListType)
			newList, newIsList := targetType.(*iceberggo.ListType)
			if oldIsList && newIsList {
				path, from, to = []string{col.Name, "element"}, oldList.Element, newList.Element
			}
			if !reset {
				if _, err := iceberggo.PromoteType(from, to); err != nil {
					return false, fmt.Errorf("iceberg: column %q type change from %s to %s is not supported: %w", col.Name, field.Type, targetType, err)
				}
			}
			update.UpdateColumn(path, icebergtable.ColumnUpdate{
				FieldType: iceberggo.Optional[iceberggo.Type]{Valid: true, Val: to},
			})
			changed = true
		}
		if field.Required && col.Nullable {
			update.UpdateColumn([]string{col.Name}, icebergtable.ColumnUpdate{
				Required: iceberggo.Optional[bool]{Valid: true, Val: false},
			})
			changed = true
		}
		if reset && !field.Required && !col.Nullable {
			update.UpdateColumn([]string{col.Name}, icebergtable.ColumnUpdate{
				Required: iceberggo.Optional[bool]{Valid: true, Val: true},
			})
			changed = true
		}
	}
	if !identifierFieldsEqual(tbl.Schema(), desired.PrimaryKeys, reset) {
		paths := make([][]string, 0, len(desired.PrimaryKeys))
		for _, pk := range desired.PrimaryKeys {
			paths = append(paths, []string{pk})
		}
		update.SetIdentifierField(paths)
		changed = true
	}

	if !changed {
		return false, nil
	}
	if err := update.Commit(); err != nil {
		return false, fmt.Errorf("iceberg: failed to update table schema: %w", err)
	}
	return true, nil
}

func (d *Destination) stagePartitionSpecUpdate(txn *icebergtable.Transaction, tbl *icebergtable.Table, partitionBy string) (bool, error) {
	if partitionSpecMatches(tbl, partitionBy) {
		return false, nil
	}
	update := txn.UpdateSpec(true)
	spec := tbl.Metadata().PartitionSpec()
	for _, field := range spec.Fields() {
		update.RemoveField(field.Name)
	}
	if partitionBy != "" {
		column, transform, err := partitionTransform(tbl.Schema(), partitionBy)
		if err != nil {
			return false, err
		}
		update.AddField(column, transform, "")
	}
	if err := update.Commit(); err != nil {
		return false, fmt.Errorf("iceberg: failed to update partition spec: %w", err)
	}
	return true, nil
}

func (d *Destination) overwritePrepared(ctx context.Context, tbl *icebergtable.Table, reader array.RecordReader, props iceberggo.Properties, prepared preparedTable) (*icebergtable.Table, error) {
	txn := tbl.NewTransaction()
	if prepared.schema != nil {
		if _, err := d.stageTableSchemaUpdate(txn, tbl, prepared.schema, true); err != nil {
			return nil, err
		}
	}
	if _, err := d.stagePartitionSpecUpdate(txn, tbl, prepared.partitionBy); err != nil {
		return nil, err
	}
	if err := txn.Overwrite(ctx, reader, props); err != nil {
		return nil, err
	}
	if err := reader.Err(); err != nil {
		return nil, err
	}
	return txn.Commit(ctx)
}

func (d *Destination) ensureNamespace(ctx context.Context, namespace icebergtable.Identifier) error {
	if len(namespace) == 0 || !d.cfg.CreateNamespace {
		return nil
	}
	for i := 1; i <= len(namespace); i++ {
		current := namespace[:i]
		exists, err := d.catalog.CheckNamespaceExists(ctx, current)
		if err != nil && !errors.Is(err, icebergcatalog.ErrNoSuchNamespace) {
			return fmt.Errorf("iceberg: failed to check namespace %s: %w", strings.Join(current, "."), err)
		}
		if exists {
			continue
		}
		if err := d.catalog.CreateNamespace(ctx, current, iceberggo.Properties{}); err != nil && !errors.Is(err, icebergcatalog.ErrNamespaceAlreadyExists) {
			// A concurrent writer may have created it; the sql catalog reports that
			// as a driver error rather than ErrNamespaceAlreadyExists.
			if exists, checkErr := d.catalog.CheckNamespaceExists(ctx, current); checkErr == nil && exists {
				continue
			}

			return fmt.Errorf("iceberg: failed to create namespace %s: %w", strings.Join(current, "."), err)
		}
	}
	return nil
}

func (d *Destination) tableExists(ctx context.Context, ident icebergtable.Identifier) (bool, error) {
	exists, err := d.catalog.CheckTableExists(ctx, ident)
	if err != nil {
		if isMissingTableOrNamespace(err) {
			return false, nil
		}
		return false, fmt.Errorf("iceberg: failed to check table %s: %w", strings.Join(ident, "."), err)
	}
	return exists, nil
}

func (d *Destination) lookupPrepared(table string) preparedTable {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.prepared[table]
}

func parseIdentifier(table string) (icebergtable.Identifier, error) {
	table = strings.TrimSpace(table)
	if table == "" {
		return nil, errors.New("iceberg table identifier is required")
	}
	ident := icebergcatalog.ToIdentifier(table)
	for _, part := range ident {
		if part == "" {
			return nil, fmt.Errorf("iceberg table identifier %q contains an empty component", table)
		}
	}
	return ident, nil
}

func isMissingTableOrNamespace(err error) bool {
	return errors.Is(err, icebergcatalog.ErrNoSuchTable) || errors.Is(err, icebergcatalog.ErrNoSuchNamespace)
}

func renderTableLocation(template string, ident icebergtable.Identifier) string {
	namespaceParts := ident[:len(ident)-1]
	tableName := ident[len(ident)-1]
	replacer := strings.NewReplacer(
		"{namespace}", strings.Join(namespaceParts, "/"),
		"{namespace_dot}", strings.Join(namespaceParts, "."),
		"{table}", tableName,
		"{identifier}", strings.Join(ident, "/"),
		"{identifier_dot}", strings.Join(ident, "."),
	)
	return replacer.Replace(template)
}

func (d *Destination) ensureLocalTableDirs(ident icebergtable.Identifier) error {
	location, ok := d.localTableLocation(ident)
	if !ok {
		return nil
	}
	mode := fs.FileMode(0o755)
	forceMode := false
	if d.cfg.Properties.Get("type", "") == "rest" {
		// A local REST warehouse is shared by the catalog server and this process,
		// which may run as different UIDs.
		mode = 0o777
		forceMode = true
	}
	for _, dir := range []string{location, filepath.Join(location, "data"), filepath.Join(location, "metadata")} {
		if err := os.MkdirAll(dir, mode); err != nil {
			return fmt.Errorf("iceberg: failed to create local table directory %s: %w", dir, err)
		}
		if forceMode {
			if err := os.Chmod(dir, mode); err != nil {
				return fmt.Errorf("iceberg: failed to set local table directory permissions %s: %w", dir, err)
			}
		}
	}
	return nil
}

func (d *Destination) localTableLocation(ident icebergtable.Identifier) (string, bool) {
	restCatalog := d.cfg.Properties.Get("type", "") == "rest"
	if d.cfg.TableLocation != "" {
		return warehouseLocalPath(renderTableLocation(d.cfg.TableLocation, ident), restCatalog)
	}
	warehouse, ok := warehouseLocalPath(d.cfg.Properties.Get("warehouse", ""), restCatalog)
	if !ok || warehouse == "" {
		return "", false
	}
	parts := append([]string{warehouse}, ident...)
	return filepath.Join(parts...), true
}

// warehouseLocalPath reports whether a warehouse/table-location value points at
// the local filesystem. For REST catalogs a scheme-less relative value is a
// catalog warehouse identifier (e.g. R2's "<account>_<bucket>", or a Glue
// warehouse), not a path, so only file:// URLs and absolute paths qualify. Other
// catalog types keep treating any non-URI value as a local path.
func warehouseLocalPath(location string, restCatalog bool) (string, bool) {
	if restCatalog {
		return localFilesystemPath(location)
	}
	if location != "" && !strings.Contains(location, "://") {
		return location, true
	}
	return localFilesystemPath(location)
}

func localFilesystemPath(location string) (string, bool) {
	if location == "" {
		return "", false
	}
	if strings.Contains(location, "://") {
		parsed, err := url.Parse(location)
		if err != nil || parsed.Scheme != "file" {
			return "", false
		}
		return parsed.Path, parsed.Path != ""
	}
	if !filepath.IsAbs(location) {
		return "", false
	}
	return location, true
}

func prepareTableSchema(s *schema.TableSchema, primaryKeys []string) *schema.TableSchema {
	out := *s
	out.Columns = append([]schema.Column(nil), s.Columns...)
	out.PrimaryKeys = append([]string(nil), s.PrimaryKeys...)
	if len(primaryKeys) > 0 {
		out.PrimaryKeys = append([]string(nil), primaryKeys...)
	}

	identifierFields := make(map[string]struct{}, len(out.PrimaryKeys))
	for _, primaryKey := range out.PrimaryKeys {
		identifierFields[primaryKey] = struct{}{}
	}
	for i := range out.Columns {
		_, identifier := identifierFields[out.Columns[i].Name]
		out.Columns[i].Nullable = !identifier
	}
	return &out
}

func validateIdentifierFieldsForEvolution(current *iceberggo.Schema, desired *schema.TableSchema, reset bool) error {
	if len(desired.PrimaryKeys) == 0 {
		return nil
	}
	if _, err := icebergSchemaFromTableSchema(desired); err != nil {
		return err
	}
	if reset {
		return nil
	}

	currentFields := make(map[string]iceberggo.NestedField, current.NumFields())
	for _, field := range current.Fields() {
		currentFields[field.Name] = field
	}
	for _, pk := range desired.PrimaryKeys {
		field, ok := currentFields[pk]
		if !ok {
			return fmt.Errorf("primary key %q cannot be set on a new column without replace mode", pk)
		}
		if err := validateIdentifierField(pk, field); err != nil {
			return err
		}
	}
	return nil
}

func identifierFieldsEqual(iceSchema *iceberggo.Schema, primaryKeys []string, allowClear bool) bool {
	if len(primaryKeys) == 0 && !allowClear {
		return true
	}
	if len(iceSchema.IdentifierFieldIDs) != len(primaryKeys) {
		return false
	}
	current := make(map[string]struct{}, len(iceSchema.IdentifierFieldIDs))
	for _, id := range iceSchema.IdentifierFieldIDs {
		if name, ok := iceSchema.FindColumnName(id); ok {
			current[name] = struct{}{}
		}
	}
	for _, pk := range primaryKeys {
		if _, ok := current[pk]; !ok {
			return false
		}
	}
	return true
}

func partitionSpecMatches(tbl *icebergtable.Table, partitionBy string) bool {
	spec := tbl.Metadata().PartitionSpec()
	fields := make([]iceberggo.PartitionField, 0)
	for _, field := range spec.Fields() {
		fields = append(fields, field)
	}
	if partitionBy == "" {
		return len(fields) == 0
	}
	if len(fields) != 1 {
		return false
	}
	column, transform, err := partitionTransform(tbl.Schema(), partitionBy)
	if err != nil {
		return false
	}
	sourceField, ok := tbl.Schema().FindFieldByName(column)
	if !ok {
		return false
	}
	field := fields[0]
	return field.SourceID() == sourceField.ID && field.Transform.Equals(transform)
}

// partitionTransform maps a partition_by value to its source column and Iceberg transform.
// A value naming an existing field is a column even if it looks like a transform.
func partitionTransform(iceSchema *iceberggo.Schema, partitionBy string) (string, iceberggo.Transform, error) {
	if _, ok := iceSchema.FindFieldByName(partitionBy); ok {
		return partitionBy, iceberggo.IdentityTransform{}, nil
	}
	spec, err := schema.ParseIcebergPartitionBy(partitionBy)
	if err != nil {
		return "", nil, fmt.Errorf("iceberg: %w", err)
	}
	switch {
	case spec.Bucket > 0:
		return spec.Column, iceberggo.BucketTransform{NumBuckets: spec.Bucket}, nil
	case spec.Truncate > 0:
		return spec.Column, iceberggo.TruncateTransform{Width: spec.Truncate}, nil
	}
	switch spec.Granularity {
	case "HOUR":
		return spec.Column, iceberggo.HourTransform{}, nil
	case "DAY":
		return spec.Column, iceberggo.DayTransform{}, nil
	case "MONTH":
		return spec.Column, iceberggo.MonthTransform{}, nil
	case "YEAR":
		return spec.Column, iceberggo.YearTransform{}, nil
	default:
		return spec.Column, iceberggo.IdentityTransform{}, nil
	}
}

func newPartitionSpec(iceSchema *iceberggo.Schema, partitionBy string) (iceberggo.PartitionSpec, error) {
	column, transform, err := partitionTransform(iceSchema, partitionBy)
	if err != nil {
		return iceberggo.PartitionSpec{}, err
	}
	field, ok := iceSchema.FindFieldByName(column)
	if !ok {
		return iceberggo.PartitionSpec{}, fmt.Errorf("iceberg: invalid partition column %q: not found in schema", column)
	}
	if !transform.CanTransform(field.Type) {
		return iceberggo.PartitionSpec{}, fmt.Errorf("iceberg: partition_by %q: %s cannot transform %s column %q", partitionBy, transform, field.Type, column)
	}
	name, err := iceberggo.GeneratePartitionFieldName(iceSchema, iceberggo.PartitionField{SourceIDs: []int{field.ID}, Transform: transform})
	if err != nil {
		return iceberggo.PartitionSpec{}, fmt.Errorf("iceberg: invalid partition column %q: %w", column, err)
	}
	return iceberggo.NewPartitionSpecOpts(iceberggo.AddPartitionFieldByName(column, name, transform, iceSchema, nil))
}
