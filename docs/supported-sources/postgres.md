# Postgres
Postgres is an open source, object-relational database system that provides reliability, data integrity, and correctness.

ingestr supports Postgres as both a source and destination.

## URI format
The URI format for Postgres is as follows:

```plaintext
postgresql://<username>:<password>@<host>:<port>/<database-name>?sslmode=<sslmode>
```

URI parameters:
- `username`: the user name to connect to the database
- `password`: the password for the user
- `host`: the host address of the database server
- `port`: the port number the database server is listening on, the default is 5432
- `database-name`: the name of the database to connect to
- `sslmode`: optional, the SSL mode to use when connecting to the database
- `snapshot`: optional, source-only exported PostgreSQL snapshot identifier. A regular `postgres://` load imports it into read-only, repeatable-read transactions for schema discovery and data reads, including custom queries and extraction partitions. Keep the exporting session open for the entire load; an expired snapshot fails the run. See [Load a snapshot with ingestr and start CDC](/tutorials/cdc-postgres-snapshot.md) for obtaining the snapshot and its matching LSN.

The same URI structure can be used both for sources and destinations. You can read more about SQLAlchemy's Postgres dialect [here](https://docs.sqlalchemy.org/en/14/dialects/postgresql.html).

## Numeric columns

Columns declared as `numeric(p,s)` keep their precision and scale. This also applies to the columns of a `query:` read, as long as PostgreSQL reports a precision for them: plain columns do, computed expressions such as `a / 3` do not.

A `numeric` column without a precision, and a computed numeric expression, is loaded as `DECIMAL(38,9)`: 29 digits before the decimal point and 9 after it. The same rules apply to table reads, `query:` reads, `numeric[]` elements and CDC:

- **Values with more than 9 decimals are rounded** to 9, half away from zero. The load succeeds, and ingestr prints one warning per column. Trailing zeros are not a loss, so `1.500000000000` does not trigger it.
- **Values that cannot be stored fail the load**: numbers with more than 29 digits before the decimal point, `NaN`, `Infinity` and `-Infinity`. The error names the column.

`NaN` also fails the load in columns declared as `numeric(p,s)` and `numeric(p,s)[]`, because a decimal column cannot hold it. PostgreSQL never stores an infinity in such a column.

Some destinations have a lower maximum precision than PostgreSQL. DuckDB, for example, stops at 38 digits and rejects a `numeric(40,2)` column. Set a type it accepts, such as `--columns 'v:decimal(38,2)'`; the load fails if a value does not fit.

Use `--columns` to keep such values. It is applied while reading, so nothing is lost first. A wider decimal is usually the better choice, because the column stays numeric:

```bash
ingestr ingest \
   --source-uri 'postgresql://user:pass@localhost/app?sslmode=disable' \
   --source-table 'public.measurements' \
   --dest-uri 'duckdb:///warehouse.db' \
   --dest-table 'main.measurements' \
   --columns 'ratio:decimal(38,18),reading:string'
```

| Type | Use it for | Result for `0.1234567890123` |
| --- | --- | --- |
| `decimal(38,18)` | Values with up to 20 digits before the decimal point and 18 after it | `0.123456789012300000`, numeric |
| `string` | Everything else: longer values, `NaN` and the infinities | `0.1234567890123`, text |

Values with more than 18 decimals are still rounded in a `decimal(38,18)` column, with a warning, and values with more than 20 digits before the decimal point fail the load. On `numeric[]` columns, `decimal(38,18)` sets the type of the elements. `double` also holds `NaN` and the infinities, but only about 15 significant digits.

If the destination table already exists with a narrower decimal column that cannot be widened, values are rounded to that column's scale and ingestr warns about it. For example, DuckDB keeps an existing `DECIMAL(38,9)` column when you add `--columns 'ratio:decimal(38,18)'`, while PostgreSQL widens it. Rebuild the table with `--full-refresh` to keep every decimal. Values that an earlier run already rounded are not repaired until the table is reloaded.

In CDC, a value that cannot be stored stops the run before its position is confirmed. Run it again with `--columns 'column:string'` to continue from the same change, or use `--full-refresh` if the destination cannot change the column to text. When several tables are replicated, a `--columns` entry applies to that column name in every table.

## Change Data Capture (postgres+cdc)

The `postgres+cdc://` scheme reads changes through PostgreSQL logical replication instead of querying tables: an initial snapshot of each table followed by every insert, update, and delete, applied to the destination with the `merge` strategy. It requires `wal_level=logical` on the source and a user with the `REPLICATION` privilege.

Normal snapshots with supported non-null unique keys divide the table into a queue of ranges shared by `--extract-parallelism` readers. Planning uses the estimated row count, targets 16 ranges per reader or more when ranges would exceed roughly 75,000 rows, and caps the plan at 1,024 ranges. Small tables use fewer ranges. Readers take another range as soon as they finish, reducing the time spent waiting for the last reader. Saved range boundaries remain unchanged on resume, including when the reader count changes.

```plaintext
postgres+cdc://<username>:<password>@<host>:<port>/<database-name>?publication=<name>&slot=<name>&discover_interval=<duration>&state_id=<id>
```

By default a CDC run catches up with the current WAL position and exits. Pass the `--stream` CLI flag to ingest continuously instead.

CDC-specific URI parameters (all optional):
- `publication`: the logical-replication publication to read from. When omitted, ingestr creates and maintains a publication named `ingestr_publication` covering every logged table with a usable replica identity, reconciling it on every run.
- `slot`: the replication slot name. When omitted, ingestr derives a stable name from the publication.
- `state_id`: an optional stable identity for this logical connector. Ingestr otherwise derives one from the source, destination, slot/publication, and table configuration. Set it when multiple otherwise-identical CDC connectors write to the same destination and must keep independent state.
- `mode`: **deprecated and ignored.** Continuous ingestion is controlled by `--stream`. `mode=batch` is accepted as a no-op; `mode=stream` is rejected unless `--stream` is also passed.
- `dest_schema`: optional destination schema/dataset for multi-table CDC runs. It is ignored when `--source-table` names a single table; in that case the destination is `--dest-table` (defaulting to the source table name), which must carry its own schema/dataset qualifier. A comma-separated `--source-table` is still a multi-table run, so `dest_schema` applies.
- `discover_interval`: how often a running stream re-checks the source for new tables (default `30s`, e.g. `1m`, `10s`). Set to `0` or `off` to disable mid-stream discovery.

Without `--source-table`, CDC runs in multi-table mode and replicates every table in the publication. Pass a comma-separated `--source-table` (for example `public.users,sales.orders`) to replicate only some of them; tables in the `public` schema can be named with or without the schema. Deletes are soft: rows are kept in the destination with `_cdc_deleted = true`.

Listing tables does not narrow the publication — `ingestr_publication` is shared by every managed run against the database — so PostgreSQL still sends the other tables' changes and ingestr discards them. Supply your own `publication=` to control what the WAL carries. A subset also gets its own replication slot and CDC state, so changing the list starts a fresh snapshot; see [Multi-table CDC](/getting-started/cdc#multi-table-cdc).

CDC progress is stored in a shared `cdc_state` event table and `cdc_targets` ownership registry in the destination's managed staging namespace (`_bruin_staging` by default, or the destination-specific staging placement). Rows are isolated by connector and source-table identity, so multiple connectors can safely share both tables. Resume never relies on the maximum `_cdc_lsn` in a user table. Normal keyed snapshots can resume saved ranges when the destination checkpoints committed rows and the original replication slot retains the WAL needed to repair changes behind their cursors. Direct StarRocks loads support this during finite single-table and multi-table runs, including an interrupted first snapshot. Without usable range progress or retained WAL, the incomplete snapshot starts again. PostgreSQL `TRUNCATE` events replace the affected destination table before later rows from the same transaction are applied.

### Spooling normal snapshots

Enable `--cdc-snapshot-spool` to capture the change stream while an initial or full-refresh normal snapshot copies, then apply those changes after copying. This is opt-in and supports single-table and multi-table selections. The normal snapshot read and direct destination loading path remain available. Omit `--stream` to catch up and exit, or include it to continue streaming. After this snapshot completes, streaming uses the ordinary reader; later schema-change and newly discovered table backfills use its existing snapshot behavior.

```bash
ingestr ingest \
  --source-uri 'postgres+cdc://user:password@host/database?publication=my_pub' \
  --source-table public.orders \
  --dest-uri 'postgres://user:password@destination/warehouse' \
  --dest-table public.orders \
  --cdc-snapshot-spool \
  --cdc-wal-staging destination
```

Choose storage with `--cdc-wal-staging`:

| Storage | Source WAL during copying | Recovery storage |
|---|---|---|
| `destination` (default with spooling) | Acknowledged after captured changes are durable | Managed `cdc_snapshot_wal` table in the destination |
| `disk` | Acknowledged after captured changes and their metadata are synced | Persistent local directory specified by `--cdc-wal-spool-dir` and destination-managed checkpoints |
| `memory` or `inmemory` | Retained until changes are applied | Source WAL; volatile buffers are rebuilt after a restart |

For disk storage, add `--cdc-wal-staging disk --cdc-wal-spool-dir /persistent/ingestr-spool`. Use a disk with enough capacity for all changes captured over the snapshot duration. The spool does not compact changes to the latest value per key. Destination storage uses destination capacity and adds writes during copying. `--cdc-wal-buffer-bytes` controls the buffering threshold, not the total durable spool size.

Durable changes are retained until their destination application is checkpointed. Keep the destination staging namespace and, for disk storage, the same persistent directory across restarts. Changing the storage mode, directory, table selection, or source/destination identities during an incomplete spool is rejected; `--full-refresh` starts a new baseline. Disabling spooling while its checkpoint is incomplete is also rejected.

Spooling requires non-null primary keys, a destination with CDC-aware keyed merges, table truncation, and managed CDC state. Omit `--incremental-strategy` or set it to `merge`. It cannot be combined with chunked snapshots, `--cdc-snapshot-mode never`, `--cdc-start-lsn`, SQL limits or excluded columns, incremental filters, interval bounds, or extraction partitioning.

Spooling keeps capturing during destination backpressure, so durable storage lets the replication slot advance during copying. Finite runs stop capture after the copy and choose a fixed catch-up endpoint before replaying the spool; subsequent changes remain in source WAL for the next run. PostgreSQL's `restart_lsn` can still lag behind acknowledgments. The normal snapshot transaction remains open for the copy duration; spooling does not shorten it. Chunked snapshots address transaction duration separately.

Environment variables are `INGESTR_CDC_SNAPSHOT_SPOOL`, `INGESTR_CDC_WAL_STAGING`, `INGESTR_CDC_WAL_SPOOL_DIR`, and `INGESTR_CDC_WAL_BUFFER_BYTES`.

### Large initial snapshots

To monitor WAL retention during an initial snapshot, set `--metrics-addr 127.0.0.1:6060` and scrape `/metrics`. The PostgreSQL slot metrics expose retained WAL, the remaining safe WAL allowance, the configured retention limit, and slot status during both batch and streaming runs. They query the primary or standby directly over SQL. See [monitoring metrics and alert examples](/commands/ingest.md#monitoring-a-stream).

Enable `--cdc-snapshot-chunked` to read PostgreSQL CDC snapshots in bounded chunks, each in a separate transaction. This is opt-in; omitting the flag preserves the default snapshot reader. Rows are converted into pages of approximately 16 MiB, or the smaller `--batch-size` value (MiB), and spooled to temporary Arrow files. An explicit `--page-size` adds a row ceiling; without it, the byte target determines page size. For example, 50 KiB rows fill a page in roughly 330 rows. A single row can exceed the byte target. The chunk reader releases its source transaction before waiting for destination writes, limiting the snapshot horizon held by a slow load. Allow temporary disk space for up to two chunks; temporary files are removed when consumed or cancelled.

Set `TMPDIR` to a disk-backed directory if your default temporary directory is memory-backed. A forcibly killed process can leave `ingestr-snapshot-chunk-*.arrow` files there; remove those files after the process stops.

Choose the execution order with `--cdc-snapshot-execution`:

| Execution | Copying and change processing | Pending changes |
|---|---|---|
| `serial` (default) | Copy every selected table in chunks, then decode and apply changes from retained WAL. | Keep WAL in the PostgreSQL replication slot throughout the copy. No concurrent decoder runs during copying. |
| `parallel` | Decode changes while copying chunks; catch up the selected tables' change stream after each chunk. Read the next chunk while the current destination checkpoint completes. | Stage decoded events in memory or in the destination. |

Both execution modes save durable checkpoints, so an interrupted first bootstrap can resume from completed work. Serial execution appends each chunk to the destination staging table and merges once `--flush-records` rows are staged (50,000 by default) or the table copy ends. A restart reads an unmerged window again. The next chunk is read while the current chunk uploads, so two temporary Arrow files can exist during that overlap. The chunk after a merge is not read until the merge and its checkpoint finish. `--flush-interval` does not close a serial window. Parallel execution still merges and checkpoints every chunk. Catch-up includes changes to already copied rows and rows outside the current chunk. Single-table and multi-table selections are supported; omit `--stream` to catch up and exit, or include it to continue processing changes. Serial execution simplifies the copy phase, but the source must have enough space to retain all WAL needed from the initial boundary until copying and catch-up finish.

During parallel copying, inserts and updates that keep the same primary key can be deferred when their key is after the current chunk and within the snapshot's fixed upper bound. A later chunk reads their current state. This optimization applies to signed integer keys, including composite keys. Deletes, primary-key moves, keys beyond the upper bound, and unsupported key types are always applied. Captured WAL stored in the destination remains intact for replay.

While a snapshot chunk is still open, catch-up acknowledges durable progress periodically, including when resuming a backlog, without waiting to reach the end of that backlog. A finite run that is not inside a snapshot reads WAL to the batch barrier, appends those pages to the staging table, and merges once. Omit `--stream` for that behavior. With `--stream`, catch-up keeps acknowledging on the streaming interval. An incomplete chunk's cursor stays unchanged until catch-up finishes; a restart reads that chunk again from a snapshot at or beyond the acknowledged WAL position. PostgreSQL's `confirmed_flush_lsn` tracks acknowledged progress; `restart_lsn` determines how much WAL the slot retains and can lag behind acknowledgments.

Parallel execution reads at most one chunk ahead and commits chunk cursors in order. A prefetched chunk starts after the preceding chunk's WAL catch-up, so it includes changes already applied by that chunk. Page buffers bound snapshot memory independently of chunk size; a single unusually large row can still exceed a batch byte threshold. Each completed chunk logs `slot_ms`, `read_ms`, `load_ms`, `merge_ms`, `catchup_ms`, `checkpoint_ms`, `total_ms`, and the count of deferred changes in `wal_skipped`. Read time includes the local Arrow spool; overlapping stages mean these times need not add up to total elapsed time.

```bash
ingestr ingest \
  --source-uri 'postgres+cdc://user:password@host/database?publication=my_pub' \
  --source-table public.orders \
  --dest-uri 'postgres://user:password@destination/warehouse' \
  --dest-table public.orders \
  --cdc-snapshot-chunked \
  --cdc-snapshot-execution serial \
  --cdc-snapshot-chunk-size 10000 \
  --cdc-snapshot-chunk-timeout 30s \
  --cdc-wal-staging inmemory \
  --cdc-wal-buffer-bytes 67108864 \
  --stream
```

The example uses the default serial execution. To decode changes during copying, set `--cdc-snapshot-execution parallel` and choose where pending logical changes are staged:

| `--cdc-wal-staging` | Pending events | Recovery storage |
|---|---|---|
| `inmemory` (default) | Bounded process memory | PostgreSQL retains the source WAL needed to replay changes after a restart. |
| `destination` | A managed staging table in the destination | Pending logical changes and recovery state persist in the destination. |

Serial execution is the default; keep `--cdc-wal-staging inmemory`. It does not accumulate decoded events during copying: the source retains the WAL instead. Destination staging requires both `--cdc-snapshot-execution parallel` and `--cdc-wal-staging destination`; combining it with serial execution is rejected.

All execution and staging choices save chunk cursors and recovery metadata in the destination's managed `cdc_snapshot_wal` table. Parallel execution with `destination` staging also stores pending logical replication events there, not PostgreSQL WAL segment files. Keep the managed staging namespace alongside the connector's CDC state across restarts. The journal is part of recovery state and must not be deleted while a snapshot is in progress.

Chunking bounds source transaction duration; it does not by itself bound source WAL retention. With parallel execution and memory staging, changes that are not yet recoverable from the destination keep the replication slot's safe position from advancing. Destination staging adds write and storage costs in exchange for durable pending events. Serial execution retains the initial WAL boundary until all tables have been copied, then advances through catch-up. A table remains incomplete while its initial snapshot and required catch-up are in progress.

The chunk size, timeout, and pending-event memory budget must be positive. They default to `10000` rows, `30s`, and `67108864` bytes (64 MiB). The memory budget is a buffering threshold, not a bound on total process memory: a decoded change group, individual row, and snapshot buffers add overhead. It does not limit the source WAL retained by serial execution. The timeout includes temporary replication-slot creation; an expired chunk fails safely and can be retried on the next run. Chunked snapshots cannot be combined with `--cdc-snapshot-mode never` or `--cdc-start-lsn`. Environment variables are `INGESTR_CDC_SNAPSHOT_CHUNKED`, `INGESTR_CDC_SNAPSHOT_EXECUTION`, `INGESTR_CDC_SNAPSHOT_CHUNK_SIZE`, `INGESTR_CDC_SNAPSHOT_CHUNK_TIMEOUT`, `INGESTR_CDC_WAL_STAGING`, and `INGESTR_CDC_WAL_BUFFER_BYTES`.

Chunked snapshots use keyed `merge`. Omit `--incremental-strategy` or set it to `merge`; explicit non-merge strategies are rejected. They read complete selected tables and reject `--sql-limit`, `--sql-exclude-columns`, `--incremental-key`, `--incremental-predicate`, interval bounds, and `--extract-partition-by`.

Requirements and recovery:

- PostgreSQL 14 or newer is required (16 or newer when reading from a standby).
- Every selected table needs non-null keys backed by a unique B-tree index matching the key order, using default operator classes and each key column's collation. Partial and expression indexes are not supported. Composite keys are supported.
- Tables with text, binary, JSON, array, decimal, or unknown column types require `REPLICA IDENTITY FULL` so CDC can supply complete values before a row's baseline has been copied. Set it before bootstrapping, for example `ALTER TABLE public.orders REPLICA IDENTITY FULL`.
- The source needs one spare replication slot and replication connection for each temporary chunk snapshot.
- The destination must support CDC-aware keyed merges, table truncation, and managed CDC state. Chunked snapshots use checkpointed merges even for finite full-refresh runs; they do not use the replacement table swap or repartition path.
- Keep the slot, staging namespace, execution mode, and WAL staging mode stable across restarts. When a table's source schema or PostgreSQL OID changes between runs, ingestr applies destination schema evolution and resnapshots only the changed table(s) in chunks using the configured chunk size, timeout, and execution mode (leaving unchanged tables intact) before replaying WAL past their new snapshot boundary. Changed primary keys, replaced destination tables, lost slot WAL retention, or changed slot/execution/WAL staging settings still stop the run; use `--full-refresh` to establish a new baseline.
- Schema changes and source `TRUNCATE` during an unfinished bootstrap stop the run. Restart with `--full-refresh` to establish a new baseline. After the bootstrap finishes, ordinary CDC truncate handling applies.

### CDC without snapshots

For a complete workflow that creates a matching snapshot/LSN pair, loads the snapshot using ingestr, and starts CDC while source writes continue, see [Load a PostgreSQL snapshot with ingestr and start CDC](/tutorials/cdc-postgres-snapshot.md). It also covers WAL retention, interrupted copies, and subsequent restarts.

If you load the initial data externally, use `--cdc-snapshot-mode never` with `--cdc-start-lsn` to adopt that baseline without reading the source tables' existing rows:

```bash
ingestr ingest \
  --source-uri 'postgres+cdc://user:password@host/database?publication=my_pub&slot=my_slot' \
  --source-table public.orders \
  --dest-uri 'bigquery://project/dataset' \
  --dest-table orders \
  --cdc-snapshot-mode never \
  --cdc-start-lsn '0/16B6C50' \
  --stream
```

The LSN above is an example, not a position to copy. **The preloaded data must represent a transaction-consistent snapshot at the supplied boundary, and the slot must retain all subsequent changes.** Ingestr verifies slot availability and schema compatibility, not the contents of your external snapshot. It cannot derive the boundary from destination rows or an Aurora snapshot timestamp. Creating a slot after an unrelated snapshot, or using the current WAL position after loading it, can leave a gap that ingestr cannot recover. An Aurora S3 export needs a separately verified snapshot/WAL handoff; this flag alone does not establish one.

Requirements and behavior:

- PostgreSQL CDC only, using keyed `merge`. Explicitly select one table or a comma-separated list; every selected destination table must already exist with compatible data columns and merge keys. A multi-table bootstrap uses the same consistent boundary for every selected table.
- Supply an existing, inactive, persistent `pgoutput` slot in the source database. Ingestr refuses a boundary older than the slot's `confirmed_flush_lsn` or `restart_lsn`, unavailable WAL, or a future LSN. No slot is created or replaced in this mode.
- An interrupted bootstrap can retry with the same `--cdc-start-lsn` boundary or with both snapshot flags omitted; ingestr saves the boundary and verifies that the selected source tables and preloaded destinations still match. After bootstrap completes, the same boundary may remain configured or be omitted: subsequent runs use their latest valid managed checkpoints, never the original bootstrap LSN. A different boundary, or supplying the flag to a connector without an external-baseline record, is rejected. Missing or invalid checkpoints still stop the run; retaining the flag cannot re-adopt tables or reset progress.
- The `never` policy is saved with connector state and inherited when the flag is omitted. `--full-refresh` and switching that connector to `--cdc-snapshot-mode auto` are rejected. Keep the same connector identity, table selection, and staging namespace across runs.
- Initial snapshots, recovery snapshots, schema-change snapshots, and automatic backfills are prohibited. Missing or invalid checkpoints, replaced destinations, and source schema or identity changes stop the run. Recovery requires restoring valid state and retained WAL, or explicitly establishing a new external baseline and connector; do not delete state to bypass these checks.
- Required CDC metadata columns are added without rewriting existing row data. Untouched baseline rows have NULL CDC metadata; use `COALESCE(_cdc_deleted, false) = false` when selecting active rows. Updates and deletes populate metadata as changes arrive. Keyed replay is at least once.
- Source WAL `TRUNCATE` events still clear the corresponding destination table. If interrupted before checkpoint persistence, the run replays the truncate and subsequent changes from its previous checkpoint; the destination may remain empty or partially populated until recovery finishes. “Never snapshot” does not mean “ignore destructive source changes.”

Omit `--stream` for a one-shot run that catches up and exits. Without a saved policy or explicit flag, `auto` preserves the default behavior: resume when possible, otherwise allow initial or recovery snapshots and backfills as needed.

### New tables

Tables created on the source after CDC has been set up are picked up automatically, unless `--source-table` names a fixed list — a subset never grows on its own:

- **Without `--stream`**: the next run detects tables that have no state in the destination, snapshots their existing rows through a temporary replication slot (the main slot's position is untouched), and then streams their changes alongside the other tables.
- **With `--stream`**: the running stream re-checks the source every `discover_interval`. When a new eligible table appears, the stream exits before changing destination data and reports that a restart is required. On restart, the table is included in the normal snapshot-and-stream path while the replication slot retains intervening WAL.

With `--cdc-snapshot-chunked`, an ordinary restart keeps the checkpoint for tables that are still selected and copies only tables that were added. Removing a table drops it from the checkpoint. If a retained table's source schema or PostgreSQL OID changed between runs, ingestr evolves the destination schema as supported and resnapshots only the changed table(s) in chunks (resumable across crashes) before continuing WAL replay. Primary key changes, external destination table replacements, lost slot WAL retention, or changed slot/execution/WAL staging modes still stop the run; use `--full-refresh` to establish a new baseline.

With a user-managed publication (`publication=` supplied), ingestr never alters the publication: a new table is picked up after you run `ALTER PUBLICATION ... ADD TABLE` yourself (or immediately, if the publication was created `FOR ALL TABLES`).

The backfill-plus-stream handoff is safe under the `merge` strategy: changes that fall in the overlap between the snapshot and the WAL stream are applied idempotently by primary key. Tables without a primary key (or replica identity) cannot be part of logical replication and are skipped with a warning.

For `REPLICA IDENTITY USING INDEX`, ingestr uses the selected index's key columns for merging, even when the table also has a primary key. Index `INCLUDE` columns are not merge keys. Explicit `--primary-key` columns must match that identity unless the table uses `REPLICA IDENTITY FULL`. If identity keys change during a stream, restart with `--full-refresh` so the destination and decoder use the same keys.

If you update a table's merge key, use `ALTER TABLE schema.table REPLICA IDENTITY FULL` before making those updates. PostgreSQL can omit unchanged TOAST values (large text, JSON, binary, or array values) from the new row image. ingestr preserves them from the old row image or earlier pending changes. If neither contains the value, the run fails before emitting the key move. Enable `REPLICA IDENTITY FULL` and run with `--full-refresh` to recover from an already logged incomplete key move.

Publications must publish `insert`, `update`, `delete`, and `truncate`. ingestr rejects missing operations before taking a snapshot and rechecks publication coverage during replication, even when table discovery is disabled. After restoring a publication that may have skipped events, use `--full-refresh` to rebuild the destination.

Stored generated columns require PostgreSQL 18 or newer and a publication with `publish_generated_columns = stored`. ingestr enables this option on publications it manages. For a custom publication, run `ALTER PUBLICATION publication_name SET (publish_generated_columns = stored)` yourself. Earlier PostgreSQL versions and virtual generated columns are rejected before the snapshot because their values cannot be kept current through logical replication. See [PostgreSQL's generated-column replication documentation](https://www.postgresql.org/docs/18/logical-replication-gencols.html).

### Reading from a standby

On PostgreSQL 16 or newer, `postgres+cdc` can read from a hot standby (read replica) instead of the primary, which keeps the snapshot and decoding work off the primary. ingestr detects the standby itself; the URI is the same.

Requirements:
- `wal_level=logical` on both the primary and the standby.
- `hot_standby_feedback=on` on the standby, which should stream from the primary through a physical replication slot (`primary_slot_name`). Without these, the primary can vacuum away catalog rows the standby's logical slot still needs, and PostgreSQL invalidates the slot. ingestr then reports the invalidation and asks for a `--full-refresh`.
- The publication must already exist. A standby cannot run DDL, so create it on the primary, from where it replicates. When `publication=` is omitted, ingestr prints the `CREATE PUBLICATION ingestr_publication ...` statement to run there. It warns about eligible tables the publication does not include instead of adding them, and leaves them out of the run until you add them on the primary. A table dropped and recreated on the primary leaves a `FOR TABLE` publication; a single-table `--stream` run then fails with the `ALTER PUBLICATION ... ADD TABLE` statement to run, a single-table batch run fails because the table is not in the publication, and a multi-table `--stream` run pauses that table until it is added back, then re-snapshots it. With the managed publication, the stream also warns with the statement to run.

Behavior that differs from the primary:
- Creating a replication slot on a standby waits until the primary logs a running-transactions record. An active primary does this every 15 seconds; an idle one does not, and slot creation waits until it does. ingestr warns when this takes longer than 20 seconds. Run `SELECT pg_log_standby_snapshot();` on the primary to unblock it.
- A run without `--stream` stops at the standby's replay position when the run started, rather than at a marker written to the WAL, because a standby cannot write WAL.
- Slots created on a standby keep working after that standby is promoted.

Chunked snapshots create a temporary slot for every chunk, so these waits can dominate snapshot time. ingestr warns when starting a chunked snapshot on a standby. Run [`pg_log_standby_snapshot()`](https://www.postgresql.org/docs/17/logicaldecoding-explanation.html) regularly on the **primary** during the snapshot; with [`pg_cron`](https://github.com/citusdata/pg_cron) installed and configured there, for example:

```sql
SELECT cron.schedule('ingestr-standby-snapshot', '1 seconds', 'SELECT pg_log_standby_snapshot()');
```

The function writes a running-transactions record to WAL. Remove the job when it is no longer needed with `SELECT cron.unschedule('ingestr-standby-snapshot');`. Scheduling it on the replica does not help because it must run on the primary.

### Tutorial

For a step-by-step walkthrough — from enabling logical replication to streaming live inserts, updates, and deletes into DuckDB — see [Replicate PostgreSQL to DuckDB with CDC](/tutorials/cdc-postgres-duckdb.md).
