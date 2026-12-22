# Trino
Trino (formerly PrestoSQL) is a distributed SQL query engine designed for fast analytics on large datasets across multiple data sources.

ingestr supports Trino as both a source and destination.

> [!WARNING]
> Trino is currently supported as a beta platform, which means that some features might not work as expected.

## URI format
The URI format for Trino is as follows:

```plaintext
trino://<username>:<password>@<host>:<port>/<catalog>/<schema>
```

URI parameters:
- `username`: your Trino username (required)
- `password`: your Trino password (optional, depending on authentication)
- `host`: the Trino server hostname or IP address
- `port`: the Trino server port (default: 8080)
- `catalog`: the Trino catalog to connect to
- `schema`: the default schema (default: `default`)

Destination URI parameters:

- `json_type`: controls how ingestr writes JSON columns. `varchar` is the default and works across Trino catalogs. `variant` writes Iceberg v3 `VARIANT` columns and requires Trino 481 or newer.

The same URI structure can be used both for sources and destinations. You can read more about SQLAlchemy's Trino dialect [here](https://github.com/trinodb/trino-python-client).

### Authentication methods
Trino supports various authentication methods:

1. **No Authentication**: For development/testing environments
   ```
   trino://user@localhost:8080/catalog
   ```

2. **Basic Authentication**: Username and password
   ```
   trino://user:password@localhost:8080/catalog
   ```

3. **Other Methods**: For Kerberos, JWT, or certificate-based authentication, consult your Trino administrator for the appropriate connection parameters.

## Table naming
When specifying tables for Trino (both source and destination), use the format:

```plaintext
schema.table_name
```

For example:
- `default.users` - accesses the `users` table in the `default` schema
- `analytics.events` - accesses the `events` table in the `analytics` schema

The catalog is specified in the connection URI, not in the table name.

## Examples

### Using Trino as a source
```bash
ingestr ingest \
    --source-uri 'trino://admin@localhost:8080/iceberg' \
    --source-table 'default.source_table' \
    --dest-uri 'duckdb:///output.db' \
    --dest-table 'main.destination_table'
```

### Using Trino as a destination
```bash
ingestr ingest \
    --source-uri 'postgresql://user:pass@localhost:5432/sourcedb' \
    --source-table 'public.customers' \
    --dest-uri 'trino://admin@localhost:8080/hive' \
    --dest-table 'default.customers'
```

### With authentication
```bash
ingestr ingest \
    --source-uri 'mysql://user:pass@localhost:3306/sourcedb' \
    --source-table 'orders' \
    --dest-uri 'trino://user:password@trino-server:8443/iceberg' \
    --dest-table 'sales.orders'
```

### Iceberg v3 variant columns

Use `json_type=variant` to preserve JSON values as native Iceberg v3 semi-structured data:

```bash
ingestr ingest \
    --source-uri 'postgresql://user:pass@localhost:5432/sourcedb' \
    --source-table 'public.events' \
    --dest-uri 'trino://admin@localhost:8080/iceberg/sales?json_type=variant' \
    --dest-table 'sales.events'
```

Ingestr creates new tables with `WITH (format_version = 3)` and writes JSON values as `VARIANT`. Existing tables must already use Iceberg format version 3 and their corresponding JSON columns must be `VARIANT`; ingestr does not upgrade tables or columns implicitly.

## Supported write dispositions
When using Trino as a destination, ingestr supports `replace`, `append`, `merge`, `delete+insert`, and `scd2`. For `delete+insert`, ingestr starts a Trino `READ WRITE` transaction and rolls it back if either statement fails:

```bash
ingestr ingest \
    --source-uri 'postgresql://user:pass@localhost:5432/sourcedb' \
    --source-table 'public.events' \
    --dest-uri 'trino://admin@localhost:8080/hive/default' \
    --dest-table 'default.events' \
    --incremental-key 'partition_id' \
    --incremental-strategy 'delete+insert'
```

Transaction and `DELETE` support depend on the Trino catalog connector and target table. ingestr enables the strategy by default and returns the error from Trino when the catalog or table does not support it. Verify compatibility for your deployment before using this strategy.

The Hive connector supports multi-statement writes by default when `hive.single-statement-writes=false`. For ordinary non-transactional Hive tables, `DELETE` only works when its predicate selects complete partitions. This means the target table must already have compatible partitioning, the incremental key must be a partition column, and the interval bounds must cover complete partition values. Trino transactional Hive tables allow row-level deletes, but do not support writes in the explicit multi-statement transaction required by this strategy.

The Iceberg connector does **not** support multi-statement writes in current Trino versions. Iceberg snapshot atomicity applies to each individual statement, not to a `DELETE` and `INSERT` spanning one Trino transaction. Iceberg and other unsupported connectors reject the operation with an error such as `Catalog only supports writes using autocommit`.

Outside CDC, `merge` treats NULL as a key value: a row whose primary key, or part of a composite key, is NULL updates the existing row with the same key instead of being inserted again. If the target already holds several rows for such a key, all of them are updated and none are removed.

`replace` uses `CREATE OR REPLACE TABLE`. On catalogs that don't support it, ingestr first tries a `DELETE` and `INSERT` in one transaction, which keeps the existing table and its schema. If the existing table's columns or types differ from the replacement, or the catalog doesn't support transactions or `DELETE`, ingestr instead drops the existing table and renames the staging table into place. That fallback is not atomic: readers can briefly see no table. If the rename fails, the target stays missing and ingestr drops the staging table, so rerun the load from the source.

## CDC destination notes

Managed CDC is built for the Iceberg connector. Other connectors that support `MERGE` also work, with the weaker guarantees noted below.

- **Don't edit ingestr's table comments.** Each managed CDC target has a `__ingestr_cdc_incarnation=<marker>` comment on the table and on its `_cdc_lsn` column. ingestr treats a changed table comment as a replaced table and fails with `physical incarnation changed`. Don't overwrite or remove these comments.
- **Use one Trino identity per connector.** To recover an interrupted multi-table batch, ingestr waits until that batch's in-flight statements have left `system.runtime.queries`. Trino only shows a user the queries it is allowed to view. Run every ingestr writer for the same CDC targets as the same Trino user, or let those users view each other's queries.
- **No outside writers.** Concurrent writes from other tools into a managed CDC target are not supported. On Iceberg, ingestr checks the table's snapshot refs (`$refs`) and aborts its own write if someone else committed in between. Catalogs without snapshot refs have no such check, so an outside write that lands during a batch or its recovery can be lost.
- **When recovery refuses to roll back.** After an interrupted batch, the next run restores the batch's targets from their backups. It only does this when it can prove the current table is the batch's own publish. Otherwise it fails with `refusing to roll back Trino CDC target ...`, naming the target, the batch, the backup table and the journal table. To resolve it:
  1. List every target in the batch, not just the one named in the error. A multi-table batch stops at the first target it can't restore: `SELECT target_table, backup_name FROM <catalog>._bruin_staging.__ingestr_cdc_batch_journal WHERE batch_id = '<batch id>'`.
  2. For each target, compare it with its backup (`_bruin_staging.<backup_name>`). Decide which rows are correct, and restore from the backup wherever the target should go back to its pre-batch state.
  3. Only after every target is reconciled, delete the batch's journal rows: `DELETE FROM <catalog>._bruin_staging.__ingestr_cdc_batch_journal WHERE batch_id = '<batch id>'`. The backups are kept until you do this. Afterwards a later run drops them.
  4. Rerun. Changes that were not committed are applied again.

## Data type handling
Trino automatically handles most SQL data type conversions. When used as a destination:
- JSON types are converted to `VARCHAR` by default, or to Iceberg v3 `VARIANT` with `json_type=variant`
- Binary types are converted to TEXT/VARCHAR
- All integer types are mapped to BIGINT for compatibility
- Timestamps without a time zone are treated as UTC, whatever the Trino server's own time zone. ingestr sets its session time zone to UTC. If the server overrides this with `sql.forced-session-time-zone`, `delete+insert` on a timestamp key without a time zone uses that zone for the interval bounds

## Limitations

### As a destination
- Case-sensitive identifiers (table and column names preserve case)
- `VARIANT` JSON columns require Iceberg format version 3 and Trino 481 or newer
- Memory catalog does not support DELETE and UPDATE operations (affects merge/scd2 in test environments)
