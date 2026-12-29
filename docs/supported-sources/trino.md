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
When using Trino as a destination, ingestr supports `replace`, `append`, `merge`, `delete+insert`, and `scd2`. `delete+insert` [depends on the connector and the table](#delete-insert).

`merge` treats NULL as a key value: a row whose primary key, or part of a composite key, is NULL updates the existing row with the same key instead of being inserted again. If the target already holds several rows for such a key, all of them are updated and none are removed.

On catalogs backed by a database such as PostgreSQL, Trino only runs `MERGE` on a target that has a primary key. Tables that ingestr creates through Trino have none, so add one before the first `merge` and again after every `replace`. For a PostgreSQL catalog named `pg`, this can be done through Trino:

```sql
CALL pg.system.execute(query => 'ALTER TABLE shop.orders ADD PRIMARY KEY (id)')
```

### How `scd2` writes versions

`scd2` closes old versions and inserts new ones with a single `MERGE`. On Iceberg that is one commit: queries never see a key without its current version or with two, and a load that fails leaves the table as it was. Run the same command again to finish it. If two loads change the same table at once, Iceberg rejects one of them with a commit conflict. Run that one again.

- **Connectors.** `scd2` needs `MERGE`. Memory tables and ordinary Hive tables don't support it, so the load fails before it changes the target. A PostgreSQL table needs a primary key that includes `_scd_valid_from`, such as `(id, _scd_valid_from)`, because the table holds several versions of each key.
- **NULL keys.** NULL counts as a key value, as in `merge`.
- **Duplicate keys.** If a load has several different rows for one key, all of them become current versions, and every later load that still has them closes them and inserts them again. Make sure that `--primary-key` is unique in the source.
- **Tables written by older versions.** If a failed load left a key without a current version, the next load that has the key inserts one. The time in between stays uncovered. Older versions of ingestr also added a version of rows with a NULL key on every load. These stay in the table as closed versions.

### Duplicate keys in `replace`

Outside CDC, `replace` with `--primary-key` works on every catalog, including those without `MERGE`. It keeps one row per key: the one with the greatest `--incremental-key`, where NULL counts as lowest, or any of them without an incremental key. NULL counts as a key value here too.

### How `replace` swaps the table

A failed or killed `replace` always leaves the complete previous table or the complete new rows behind. How the new table goes live depends on the catalog:

| Catalog | Swap | What readers see |
|---|---|---|
| Supports `CREATE OR REPLACE TABLE`, such as Iceberg | One atomic statement | The old or the new table |
| Hive, partitioned table, same columns | `DELETE` and `INSERT` in one transaction, which keeps the table and its partitioning | The old or the new rows. While Hive commits, a query can see a mix of old and new partitions, or fail |
| Everything else, such as PostgreSQL, memory, unpartitioned Hive tables, or changed columns | Renames | The old or the new table. Between the two renames, and for queries already running on Hive, a query can fail |

For the last case, ingestr:

1. Puts the new rows in `<table>__ingestr_new_<id>`, in the target's schema. The `<id>` is different for every run. It renames the staging table where the connector allows that. PostgreSQL can't rename across schemas and no connector can across catalogs, so there it copies the rows inside Trino. To avoid the copy, pass the target's schema as `--staging-dataset`.
2. Renames the target to `<table>__ingestr_backup`.
3. Renames `<table>__ingestr_new_<id>` to the target.
4. Drops the backup.

Long table names are shortened to make room for the suffix. If a step fails, ingestr puts the previous table back. If it can't, the error names the tables that hold the previous and the new rows. The next ingestr load of the same table restores the backup if the target is missing. It fails if its user isn't allowed to read or rename the backup. The next successful `replace` removes the backup, and also any `<table>__ingestr_new_<id>` tables older than a day. Don't use these names for your own tables.

- **The table is created anew.** The renames don't carry over partitioning, table properties, comments, grants, primary keys or indexes. A PostgreSQL table needs its primary key [added again](#supported-write-dispositions) before the next `merge`.
- **Hive commits aren't atomic across partitions.** If Trino itself stops during the commit, a partitioned table can hold a mix of old and new partitions. ingestr keeps all new rows in `<table>__ingestr_new` or in the staging table, and the error names it. Run the `replace` again to fix the table.
- **PostgreSQL views.** A table that a view depends on can't be dropped. `replace` then fails, keeps the previous table under its name so the view still works, and leaves the new rows in `<table>__ingestr_new_<id>`. Each failed run leaves one such table.
- **Two `replace` runs at the same time.** Each run has its own table for its new rows, so the target always ends up with the complete rows of one run. The other run can fail, in which case run it again. Connectors that can't rename tables don't have this protection, so don't overlap runs there.
- **Connectors that can't rename tables at all.** ingestr copies the tables instead of renaming them. The table is then missing for as long as the copy takes, and the previous one is kept as the backup until the copy is complete.

### `delete+insert`

`delete+insert` replaces all rows in an interval of the incremental key, both ends included, in one commit. See [how the interval is chosen](/getting-started/incremental-loading.md#delete-insert).

```bash
ingestr ingest \
    --source-uri 'postgresql://user:pass@localhost:5432/sourcedb' \
    --source-table 'public.events' \
    --dest-uri 'trino://admin@localhost:8080/iceberg/sales' \
    --dest-table 'sales.events' \
    --incremental-key 'event_date' \
    --incremental-strategy 'delete+insert'
```

| Target table | How the interval is replaced |
|---|---|
| Iceberg (format version 2 or later), Delta Lake, transactional Hive tables | One `MERGE` that deletes the old rows and inserts the new ones |
| Hive tables partitioned by the incremental key | `DELETE` and `INSERT` in one transaction. The interval has to cover whole partitions. This needs `hive.single-statement-writes=false`, which is the default |
| Other Hive tables, PostgreSQL, memory and other connectors | Not supported. The load fails before it changes anything |

- **Failed loads.** Readers see the old or the new rows of the interval, never a mix. The exception is a Hive interval of several partitions: while Hive commits, a query can see old and new partitions. If a load fails or is stopped, run it again: the result is the same as if it had worked the first time. This doesn't hold for rows whose incremental key is NULL. They belong to no interval, so every load inserts them again.
- **Two loads into the same table at the same time.** If they replace the same interval, Iceberg accepts one of them and the other fails with a commit conflict. Run that one again. Loads of different intervals can conflict too if the table isn't partitioned by the incremental key.
- **Duplicate rows** are kept, unless you set `--primary-key`. Then only the row with the greatest incremental key is kept for each primary key of the load.
- **Large tables.** Partition the table by the incremental key, or by a transform of it such as `day(event_time)`. Trino then only reads the partitions of the interval.
- **Deleted rows on Iceberg** stay in the data files and are marked in delete files, as with `merge`. Run `ALTER TABLE ... EXECUTE optimize` from time to time to rewrite them.

### How rows are inserted

ingestr writes rows with `INSERT` statements that are as large as the server allows, up to 25,000 rows each. On Iceberg, every statement adds one snapshot and usually one data file. Use `--loader-file-size` to change the number of rows. Fewer rows make more and smaller files.

- **Staging tables on PostgreSQL and memory catalogs** get several `INSERT` statements at once. That covers every strategy except `append`. `--destination-parallelism` sets how many, 5 by default. Each one uses its own PostgreSQL connections, so keep the database's `max_connections` in mind.
- **Everything else** gets one statement at a time per table. Iceberg and Hive reject concurrent commits to the same table.
- **Partitioned tables.** By default, Trino's Iceberg and Hive writers each keep at most 100 partitions open per statement. If the rows of an `INSERT` need more, Trino rejects it and ingestr sends the same rows again in smaller statements. Sorting the source by the partition column avoids that.

If an `INSERT` fails for any other reason, ingestr cancels the others, exits with the error and doesn't send any statement again. `append` then leaves [part of the rows](#when-an-append-fails) in the target. The other strategies leave the target unchanged.

**Trino's memory.** Trino keeps the full text of finished statements, and the loaded rows are part of it. They take about 5 bytes of the coordinator's heap per character: roughly 0.7 GB per million rows of five short columns. The heap is freed after 15 minutes, and a load that sends more than the heap can hold in that time can crash a small Trino. To load several million rows through a small coordinator, lower both `query.min-expire-age` (15 minutes by default) and `task.info.max-age` (5 minutes by default) in the server's `config.properties`, for example to `1m`. Lowering only one of them doesn't help. Trino always keeps the last 100 statements (`query.max-history`), which is about 0.5 GB.

**Bulk loads into Iceberg.** ingestr's [Iceberg destination](/supported-sources/iceberg.md) writes data files directly to object storage instead of sending rows through Trino, and is much faster. Use it for large loads if it supports your catalog. Trino can query the tables it writes.

### When an `append` fails

`append` writes straight to the target. If a load fails or is stopped, the rows of all finished `INSERT` statements stay there. Those are the first rows ingestr read. If the connection to Trino broke, the statement that was running may have been applied too. **Running the same `append` again inserts those rows a second time.**

If the rows have a primary key and the connector supports `MERGE`, such as Iceberg, finish the load with `merge` instead of a retry. It updates the rows that are already there and inserts the rest. On PostgreSQL, [add the primary key](#supported-write-dispositions) to the target first. Using `merge` from the start avoids the problem.

Otherwise, remove the rows of the failed load and run the `append` again. Every load has its own `_ingestr_run_id`, unless you use `--no-run-id`:

```sql
-- the failed load is usually the latest one
SELECT _ingestr_run_id, count(*), max(_ingestr_loaded_at)
FROM iceberg.sales.events
GROUP BY 1 ORDER BY 3 DESC;

DELETE FROM iceberg.sales.events WHERE _ingestr_run_id = '<run id>';
```

Memory tables and ordinary Hive tables support neither `MERGE` nor `DELETE` of single rows. There, copy the rows you want to keep into a new table with `CREATE TABLE ... AS SELECT ... WHERE _ingestr_run_id IS DISTINCT FROM '<run id>'`. To avoid partial loads, load into a separate table with `replace`, then copy it into the target with one `INSERT INTO ... SELECT` in Trino.

### Long rows and wide tables

Trino rejects statements longer than `query.max-length`, which is 1,000,000 characters by default. ingestr starts a new statement before the text gets longer than that. If the server's limit is lower, ingestr reads it from the error and splits further. A higher server limit only matters for single rows.

A single row that is over the limit by itself is sent as a compressed prepared statement in a request header. By default Trino accepts about 2 MB there, so how large a row can be depends on how well it compresses. A proxy in front of Trino may allow less. If the row still doesn't fit, the load fails with an error that names the table, the column with the largest value and the sizes. Raise `query.max-length` on the Trino server to load such rows.

### When a column's type changes

If a source column now has a wider type than the target column, `append`, `merge`, `delete+insert` and `scd2` first widen the target column with `ALTER TABLE ... ALTER COLUMN ... SET DATA TYPE`, before they write any row to it. Existing rows keep their exact values. What works depends on the connector:

| Source column changes | Iceberg | PostgreSQL | Memory, Hive |
|---|---|---|---|
| Smaller to larger integer type | Yes | Yes | No |
| `real` to `double` | Yes | Yes | No |
| `decimal` with more digits before the point | Yes | Yes | No |
| `decimal` with more digits after the point | No | Yes | No |
| Integer to `decimal`, `integer` to `double` | No | Yes | No |
| `varchar(n)` to longer text | Not needed | Yes | No |
| The first three inside an `array` | Yes | No arrays | No |

ingestr never changes a column to a type that can't hold all its values exactly, such as `bigint` to `double`, or two decimal types that together need more than 38 digits. It doesn't change between unrelated types either, such as `integer` to `varchar`.

When the column can't be changed, the load fails with an error that names the column and both types. No row is written to the target, but other columns may already have been widened. You can then:

- Recreate the table with the new type, for example with `CREATE TABLE ... AS SELECT CAST(...)` in Trino, and run the load again.
- Reload the whole table from the source with `--full-refresh`. This replaces all its rows, including those that no longer exist in the source.
- Keep the old type with `--columns`, for example `--columns 'price:decimal(38,2)'`. Values are converted to that type without a check: decimals can lose digits after the point, and integers that don't fit are stored as wrong numbers.

A source column with a narrower type than the target always loads, and the target keeps its type. The type also stays with `--schema-contract freeze`, which fails the load, and `--schema-contract discard_value`, which stores NULL in the column for the rows of that load.

`--schema-contract discard_row` widens the column with `append` and `merge`, but drops the rows of that load that have a value in it. The next load keeps them. With `scd2`, `delete+insert` and every CDC load, dropping rows would close, delete or miss rows in the target, so the load fails before it changes anything. Run it once with `--schema-contract evolve` to widen the column and keep the rows. Setting the wider type with `--columns` doesn't help, because `discard_row` drops the rows then too. `scd2` also fails this way when the source has a new column.

## CDC destination notes

Managed CDC is built for the Iceberg connector. Other connectors that support `MERGE` also work, with the weaker guarantees noted below.

- **Don't edit ingestr's table comments.** Each managed CDC target has a `__ingestr_cdc_incarnation=<marker>` comment on the table and on its `_cdc_lsn` column. ingestr treats a changed table comment as a replaced table and fails with `physical incarnation changed`. Don't overwrite or remove these comments.
- **Use one Trino identity per connector.** To recover an interrupted multi-table batch, ingestr waits until that batch's in-flight statements have left `system.runtime.queries`. Trino only shows a user the queries it is allowed to view. Run every ingestr writer for the same CDC targets as the same Trino user, or let those users view each other's queries.
- **No outside writers.** Concurrent writes from other tools into a managed CDC target are not supported. On Iceberg, ingestr checks the table's snapshot refs (`$refs`) and aborts its own write if someone else committed in between. Catalogs without snapshot refs have no such check, so an outside write that lands during a batch or its recovery can be lost.
- **One run per target at a time.** Each run locks its targets while it writes, and a MySQL or MariaDB CDC run also holds one lock from start to end. A lock is a small `cdc_tlock_...` or `cdc_lease_...` table in `_bruin_staging`. These tables stay there between runs. Don't delete them while a run is active.
  - A run that finds a lock waits for it, and after a few seconds prints which lock it is waiting for. A run that ends normally, fails or is stopped with Ctrl-C frees its locks at once. After a run is killed, its locks expire within 2 minutes.
  - A run confirms its locks every 10 seconds. If Trino confirms none for 60 seconds, for example because it is overloaded or restarting, the run stops with `lost: it could not be renewed in time`. Run the same command again to continue. The same happens when the ingestr process is paused for longer than that, for example on a laptop that goes to sleep.
  - Upgrade all runs that write to the same target together. Versions up to 1.1.104 and later ones respect each other's locks, but when several runs compete for an expired lock, an old and a new one can both get it for a moment.
  - Keep the clock of the Trino coordinator synchronized. Locks stay safe when it jumps by less than 60 seconds, for example after a failover to another coordinator.
- **When recovery refuses to roll back.** After an interrupted batch, the next run restores the batch's targets from their backups. It only does this when it can prove the current table is the batch's own publish. Otherwise it fails with `refusing to roll back Trino CDC target ...`, naming the target, the batch, the backup table and the journal table. To resolve it:
  1. List every target in the batch, not just the one named in the error. A multi-table batch stops at the first target it can't restore: `SELECT target_table, backup_name FROM <catalog>._bruin_staging.__ingestr_cdc_batch_journal WHERE batch_id = '<batch id>'`.
  2. For each target, compare it with its backup (`_bruin_staging.<backup_name>`). Decide which rows are correct, and restore from the backup wherever the target should go back to its pre-batch state.
  3. Only after every target is reconciled, delete the batch's journal rows: `DELETE FROM <catalog>._bruin_staging.__ingestr_cdc_batch_journal WHERE batch_id = '<batch id>'`. The backups are kept until you do this. Afterwards a later run drops them.
  4. Rerun. Changes that were not committed are applied again.

## Data type handling
Trino automatically handles most SQL data type conversions. When used as a destination:
- JSON types are converted to `VARCHAR` by default, or to Iceberg v3 `VARIANT` with `json_type=variant`
- Binary types are converted to TEXT/VARCHAR
- Hive tables store timestamps with a time zone, UUIDs and times [as other types](#hive-tables)
- When a source column's type changes, [the target column is widened if the connector allows it](#when-a-column-s-type-changes)
- Timestamps without a time zone are treated as UTC, whatever the Trino server's own time zone. This also holds if the server sets `sql.forced-session-time-zone`

### Hive tables

Hive has no type for timestamps with a time zone, UUIDs and times. In a catalog that uses Trino's Hive connector, ingestr stores them like this, also inside arrays. This includes ingestr's own `_ingestr_loaded_at`, `_scd_valid_from` and `_scd_valid_to`. Other connectors keep the original types.

| Source type | Stored as | Example |
|---|---|---|
| Timestamp with time zone | `timestamp`, in UTC | `2024-03-10 01:30:00-05:00` becomes `2024-03-10 06:30:00`. **The original offset is lost** |
| UUID | `varchar`, in lower case | `a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11` |
| Time | `varchar`, always with six digits after the second, so that it sorts correctly | `09:05:00.000000` |

Tables you created yourself also work, for example with `varchar(36)` or `char(36)` for UUIDs. If a table has no `_ingestr_loaded_at` column, the first load adds it, and older rows have NULL there. Use `--no-load-timestamp` to leave it out.

`merge` and `scd2` need a transactional table, which ingestr doesn't create. Create it before the first load, with `WITH (format = 'ORC', transactional = true)`. For `scd2`, add the columns `_scd_valid_from timestamp`, `_scd_valid_to timestamp` and `_scd_is_current boolean`. CDC is not supported on Hive.

ingestr recognizes a Hive catalog by its connector, not by its name. If the Trino user can't read `system.metadata.catalogs`, ingestr looks at the catalog's session properties instead, which needs no privileges. Keep `--staging-dataset` in the same catalog as the target.

#### Timestamp precision

ingestr writes microseconds. A Hive catalog accepts a single precision, which is milliseconds unless `hive.timestamp-precision` says otherwise, so ingestr sets the session property `<catalog>.timestamp_precision` to `MICROSECONDS` for its own statements. A catalog set to `NANOSECONDS` stays that way.

**Other Trino sessions still read with the catalog's precision, and round to milliseconds by default.** To see the microseconds, run `SET SESSION <catalog>.timestamp_precision = 'MICROSECONDS'`, or set `hive.timestamp-precision=MICROSECONDS` in the catalog.

Timestamps are rounded to milliseconds, with a warning, in these cases:

- The connection sets `<catalog>.timestamp_precision` to `MILLISECONDS`.
- The catalog uses milliseconds and the user may not set the session property.
- The table is partitioned by a timestamp column. Hive only supports milliseconds there, and that applies to all timestamps of the table.

In these cases, a load fails if the incremental key of `delete+insert`, a primary key or the timestamp column that partitions the table has microseconds. Different keys could become equal, and a later `DELETE` or `MERGE` could lose rows. Keys that are exact in milliseconds, such as dates and hours, work as usual.

Trino's file formats have limits of their own:

- **Avro** only stores milliseconds. ingestr doesn't warn about this.
- **ORC**, Trino's default, returns timestamps with a fraction in the last second before 1970 one second late.
- **Parquet, Avro and RCBinary** move timestamps by an hour if they fall into the hour that the clocks skip in the Trino server's time zone. Run Trino in UTC to avoid that, or set `hive.parquet.time-zone=UTC` or `hive.rcfile.time-zone=UTC` in the catalog. Avro has no such setting.

## Limitations

### As a destination
- Case-sensitive identifiers (table and column names preserve case)
- `VARIANT` JSON columns require Iceberg format version 3 and Trino 481 or newer
- Memory catalog does not support DELETE and UPDATE operations (affects merge/scd2 in test environments)
