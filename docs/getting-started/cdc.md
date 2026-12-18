---
outline: deep
---

# Change Data Capture (CDC)

Change Data Capture (CDC) is a way of ingesting data that reads a database's own change log — every insert, update, and delete — instead of repeatedly querying the tables. ingestr can capture those changes from several databases and apply them to your destination, keeping it in sync with the source without full reloads or `updated_at`-style polling.

## What is CDC?

Most ingestion strategies read data by *querying*: they run a `SELECT`, often filtered by an incremental key such as `updated_at`, and copy the rows they get back. That works well in many cases, but it has structural limits:

- **Deletes are invisible.** A query only returns rows that still exist, so a row deleted at the source silently lingers in the destination.
- **You need a reliable change column.** Incremental loading depends on a monotonic `updated_at`/`id` column. Not every table has one, and application bugs can leave it stale.
- **Intermediate states are lost.** If a row changes three times between two runs, a query-based load only ever sees the final value.
- **Repeated full scans are expensive.** Without a good incremental key, keeping a large table fresh means re-reading it.

CDC solves these by reading the database's **transaction log** (or an equivalent change feed) — the same internal mechanism the database uses for replication and crash recovery. Because the log records *every* row-level operation in commit order, CDC can reproduce inserts, updates, and deletes exactly as they happened at the source.

## How CDC works in ingestr

Every ingestr CDC connector follows the same two-phase shape:

1. **Snapshot.** On the first run, ingestr takes a consistent snapshot of each selected table and loads it into the destination. This establishes a known baseline and records the log position that corresponds to it.
2. **Stream.** From that position onward, ingestr reads the change log and applies each insert, update, and delete to the destination. Subsequent runs resume from where the previous one left off.

The snapshot-to-stream handoff is designed to be safe: as long as a table has a stable row key to merge on, changes that overlap the boundary are applied idempotently, so no data is lost or double-counted. Tables without such a key are captured as append-only change logs instead (more on those below), and there the guarantee is at-least-once — a retry can leave the same event in the log twice.

### The `merge` strategy, metadata columns, and keyless tables

CDC runs normally use the [`merge` strategy](/getting-started/incremental-loading.md#merge) so that updates and deletes can be applied by row key. You don't have to ask for it: if you pass no strategy, or pass `replace` without `--full-refresh`, ingestr upgrades the run to `merge` on its own. Asking for anything else explicitly either fails or draws a warning, depending on the connector — and `--full-refresh` still does what it says, rebuilding the table from a fresh snapshot.

Every row a CDC merge writes carries three metadata columns in the destination:

| Column | Meaning |
| --- | --- |
| `_cdc_lsn` | The source log position (LSN, GTID, resume token, or version) for the change. Used to order changes and to resume on the next run. |
| `_cdc_deleted` | `true` when the source row was deleted. Deletes are **soft** by default: the row is kept in the destination and flagged rather than physically removed. See [Deletes](#deletes) for hard deletes. |
| `_cdc_synced_at` | When ingestr applied the change to the destination. |

Merging needs a key: to keep a one-row-per-key mirror of a table, ingestr needs a primary key or an equivalent replica-identity index. What happens without one depends on the connector — most connectors simply **skip keyless tables with a warning**. PostgreSQL is the exception: a keyless table with `REPLICA IDENTITY FULL` is still ingested — just as an append-only change log rather than a mirror: a delete is appended as a new row with `_cdc_deleted = true`, and an update shows up as a delete followed by an insert. Because nothing gets merged, a retry can replay events into these tables, and they keep the internal `_cdc_unchanged_cols` column. When ingestr manages the publication, it leaves out PostgreSQL tables that have no usable replica identity at all; if you manage the publication yourself, give such tables a usable replica identity before they start publishing updates or deletes.

### Deletes

For tables with a merge key, deletes are captured as soft deletes: the destination keeps the row and sets `_cdc_deleted = true`. For most databases the deleted row's other columns are preserved as they were, so you retain the last known values. Some sources (SQL Server Change Tracking, PlanetScale) only emit the primary key of a deleted row, so ingestr marks the row deleted without disturbing its other columns. In a keyless append-only table there is no single destination row to flag, so a delete simply lands as one more event in the log.

To remove deleted rows instead, pass `--cdc-delete-behavior=hard`. The merge then deletes the destination row when a key's latest change is a delete, in the same statement or transaction as the rest of the batch (on StarRocks and ClickHouse, which do not use multi-statement transactions for CDC merges, the batch's tombstones are published first and deleted right after). `_cdc_deleted` stays in the table but is always `false` for rows written in this mode. Hard deletes are supported on PostgreSQL, MySQL/MariaDB, SQL Server, Snowflake, BigQuery, DuckDB (local files; not DuckLake), StarRocks, Databricks, Redshift, ClickHouse, Trino, and Microsoft Fabric destinations, for sources that keep CDC state in the destination: PostgreSQL, MySQL/MariaDB, and SQL Server CDC, and SQL Server Change Tracking started with `--stream --full-refresh`. Because MySQL/MariaDB CDC always acquires a destination-side run lease before starting, it is not supported on DuckLake, BigQuery, or Snowflake (or remote DuckDB over Quack), including on non-streaming `--full-refresh` runs. Other sources resume from the newest `_cdc_lsn` stored in the destination table, which hard deletes would remove, so ingestr rejects the combination. Keyless append-only tables keep every event either way.

Switching an existing connector from `soft` to `hard` leaves tombstones it already wrote in place until that key changes again; delete them with `DELETE ... WHERE _cdc_deleted` or rebuild the table with `--full-refresh`.

A non-streaming full refresh supports `hard` even though it uses the replace strategy (subject to the same source-destination support above, including the destination run-lease requirement for MySQL/MariaDB CDC). It rebuilds the table from a fresh snapshot, applies any CDC deletes received during snapshot catch-up, and replaces the destination with the live rows. With `--stream --full-refresh`, keyed tables continue using merge after the snapshot.

```bash
ingestr ingest \
  --source-uri 'postgres+cdc://user:pass@localhost:5432/shop' \
  --source-table 'public.customers' \
  --dest-uri 'duckdb:///shop.duckdb' \
  --cdc-delete-behavior hard
```

### Resuming and full refresh

On every run after the first, a CDC connector resumes from the last durable position rather than re-snapshotting. If that saved position is no longer available in the source's log (for example, the log was truncated or retention expired), the run **fails instead of silently taking a partial snapshot**. To rebuild the destination from a fresh snapshot, run with `--full-refresh`. For a continuous PostgreSQL CDC, MySQL CDC, or SQL Server CDC/Change Tracking stream, use `--full-refresh --stream --refresh-id <unique-request-id>` to reset and continue streaming in one process. Persist the ID and reuse it on retries so completed snapshots are resumed instead of reset again. This requires destination-managed CDC state; see [Refreshing a stream](/commands/ingest.md#refreshing-a-stream).

A non-streaming full refresh can also capture a source `TRUNCATE` that lands while it catches up after the snapshot. ingestr applies the truncate to the staging table before the swap, so only rows written after the truncate are published. Destinations that replace in place without a staging table, such as CSV or Parquet, can't do this without truncating the live table. On those destinations the run fails with `source TRUNCATE during a direct (non-staged) replace`, and you need to rerun the full refresh.

For externally loaded destinations, PostgreSQL supports [CDC without snapshots](/supported-sources/postgres#cdc-without-snapshots) using `--cdc-snapshot-mode never` and `--cdc-start-lsn`. This requires a consistent external baseline and a replication slot retaining changes from that boundary. The saved `never` policy prohibits full refresh and all automatic snapshot fallbacks, including the schema-change rebuilds described below.

The [PostgreSQL snapshot-to-CDC walkthrough](/tutorials/cdc-postgres-snapshot.md) shows how to obtain the snapshot and LSN together, load the snapshot with ingestr, and start CDC without pausing ordinary source writes.

### One-shot vs. streaming

By default a CDC run catches up to the current log position and exits — ideal for scheduled, batch-style syncs. Continuous streaming is available for `postgres+cdc`, `mysql+cdc`, `mariadb+cdc`, `vitess+cdc`, `ps_mysql+cdc`, `mssql+cdc`, `mssql+ct`, and `mongodb+cdc`: pass the `--stream` CLI flag and ingestr stays up as a long-running process, flushing buffered changes to the destination on an interval or record-count trigger, until it is interrupted. Streaming gives at-least-once delivery — for keyed tables the `merge` strategy makes replays harmless, though keyless append-only change logs can end up with duplicate events after a recovery. See [Streaming ingestion](/commands/ingest.md#streaming-ingestion) and [Monitoring a stream](/commands/ingest.md#monitoring-a-stream) for flags (`--flush-interval`, `--flush-records`, `--metrics-addr`) and lag metrics.

### PostgreSQL schema changes while streaming

You can add, alter, or drop columns on a replicated PostgreSQL table without restarting ingestr. When a stream notices that a table's shape has changed — either because logical replication delivers a changed relation, or because the periodic schema check catches it — it rebuilds itself in place:

1. Flush any buffered batches that still use the old schema.
2. Re-read the source schema and take a fresh, consistent snapshot of the affected table.
3. Evolve the destination table so it can hold the new shape.
4. Recreate the staging table.
5. Resume logical replication, taking care not to skip past the transaction that revealed the change.

Keep in mind that the replacement snapshot in step 2 is a full copy of the table, not a delta — on a large table every detected schema change costs a re-snapshot. If you're running a DDL-heavy migration, it can be cheaper to batch the changes together, or pause the stream and let the next run pick them up at once.

If ingestr stops partway through such a snapshot — or through backfilling a table added mid-stream — the next streaming run continues it instead of starting over. Snapshots of tables whose key columns are all `NOT NULL` read in key order and record, after every flush, the last key the destination has durably applied; the restarted run takes a fresh consistent snapshot and copies only the rows after that key, while the rows already copied stay in place. A snapshot starts over instead when the table's schema or identity changed again, the destination table was replaced, or no other table in the stream has resume state (for example, the very first snapshot of a connector).

New columns are added to the destination when it supports schema evolution, and compatible type or nullability changes are applied where the destination allows them. Dropped columns are never deleted from the destination — they stay behind as nullable columns — and a rename looks like a drop plus an add, so you end up with both the old column and the new one. If the destination can't replace the table safely, the run fails rather than pressing on with a wrong schema; a `freeze` schema contract rejects the change too, which is exactly what freezing is for.

How quickly a change is noticed depends on the table. A busy table surfaces it right away, because PostgreSQL sends the changed relation along with the next row. An idle table relies on the periodic check, controlled by the `discover_interval` URI setting (default `30s`) — set it to `0` or `off` and idle tables are no longer proactively checked. One-shot runs simply pick up whatever schema exists when they start; if DDL lands while a one-shot run is mid-decode, the run exits and the next one refreshes and re-snapshots the table.

### Multi-table CDC

If you omit `--source-table`, most CDC connectors run in multi-table mode and replicate every eligible table in the source's capture set. Each table is snapshotted and streamed from its own position; a multi-table run is not a single global point-in-time snapshot across all tables, but each table is individually consistent. Use the `dest_schema` URI parameter to control where multi-table output lands. It applies to multi-table runs only: once `--source-table` names a single table, the destination comes from `--dest-table` and `dest_schema` is ignored.

```plaintext
postgres+cdc://user:pass@host:5432/mydb?dest_schema=analytics
```

#### Destination table naming

When `dest_schema` is set, `--cdc-table-naming` controls how a schema-qualified source table is named at the destination. It has two options:

- **`schema_table`** (default) — the source schema is flattened into the table name. Safe when several source schemas funnel into one destination schema, because names can never collide:

  ```plaintext
  sales.orders   → analytics.sales_orders
  support.orders → analytics.support_orders
  ```

- **`table`** — only the table name is kept. Use it when you replicate a single source schema and want plain table names:

  ```plaintext
  sales.orders    → analytics.orders
  sales.customers → analytics.customers
  ```

  If two source schemas would map a table of the same name to the same destination (`sales.orders` and `support.orders` → `analytics.orders`), the run fails with a collision error instead of mixing their rows.

```bash
ingestr ingest \
    --source-uri "postgres+cdc://user:pass@host:5432/mydb?dest_schema=analytics" \
    --dest-uri "snowflake://user:pass@account/db/analytics" \
    --cdc-table-naming=table
```

The naming mode is part of the connector's identity: switching it on an existing pipeline starts a fresh replication slot, state, and snapshot, and the tables written under the old naming are left in place.

#### Replicating a subset of tables

To replicate only some of those tables, give `--source-table` a comma-separated list. This is still a multi-table run — `dest_schema` applies, and each table gets its own destination table — just restricted to the tables you name.

```bash
ingestr ingest \
    --source-uri "postgres+cdc://user:pass@host:5432/mydb?dest_schema=analytics" \
    --source-table "public.users,public.orders" \
    --dest-uri "bigquery://my-project"
```

Name tables the way the connector reports them: schema-qualified for PostgreSQL outside the `public` schema (`sales.orders`) and for SQL Server always (`dbo.users`), bare for MySQL, Vitess, PlanetScale and MongoDB. Matching is case-insensitive, and a qualifier that the connector drops is accepted either way, so `public.users` and `users` both select the same PostgreSQL table. A name that matches nothing fails the run rather than quietly ingesting less than you asked for.

Two things to know before switching an existing pipeline to a list:

- **The table set is fixed for the run.** A new table at the source is not picked up while a subset is in effect, and the stream is not interrupted by one appearing.
- **A subset is a separate connector.** Its replication slot, run lease and CDC state are keyed to the set of tables you named, so changing the list — or moving between a list and no list — starts a fresh snapshot rather than resuming. That is deliberate: the slot for one subset advances past changes to the tables it filters out, so resuming a different set from it would silently skip them. It also means the old connector's replication slot is left behind holding WAL; drop it once you have moved off it.

For PostgreSQL, listing tables does **not** narrow the publication. `ingestr_publication` is shared across every managed run against the database, so narrowing it would make concurrent pipelines overwrite each other's capture set. The source still receives the other tables' changes and discards them. To stop PostgreSQL from sending them at all, create your own publication and pass `?publication=`, which ingestr never rewrites.

For PostgreSQL, a schema change to a table already in the stream is handled in process, as described above. A brand-new table showing up is a bigger event (unless `--source-table` names a fixed list, in which case new tables are ignored): a one-shot run simply picks it up on its next start, but a running stream can't snapshot it mid-flight — when the periodic check finds one, the stream stops cleanly before touching any destination data and expects whatever supervises it (systemd, Kubernetes, a scheduler) to start it again. The restarted process snapshots the new table and then continues from the WAL still held by the existing slot, so no changes are missed in between. If you manage the publication yourself, remember to add the new table to it — ingestr won't do it for you.

## Supported CDC platforms

ingestr selects the CDC path through a dedicated URI scheme (usually the database scheme with a `+cdc` suffix). Each platform reads changes through the mechanism native to that database:

| Platform | URI scheme(s) | Change mechanism | Docs |
| --- | --- | --- | --- |
| **PostgreSQL** | `postgres+cdc://`, `postgresql+cdc://` | Logical replication (WAL) | [Postgres CDC](/supported-sources/postgres.md#change-data-capture-postgrescdc) |
| **MySQL / MariaDB** | `mysql+cdc://`, `mysql+pymysql+cdc://`, `mariadb+cdc://` | Binary log (binlog) | [MySQL CDC](/supported-sources/mysql.md#change-data-capture) |
| **SQL Server (Change Tracking)** | `mssql+ct://`, `sqlserver+ct://`, `azuresql+ct://`, `azure-sql+ct://` | Change Tracking | [SQL Server Change Tracking](/supported-sources/mssql.md#change-tracking) |
| **SQL Server (log-based CDC)** | `mssql+cdc://`, `sqlserver+cdc://`, `azuresql+cdc://`, `azure-sql+cdc://` | SQL Server CDC capture tables | [SQL Server CDC](/supported-sources/mssql.md#change-data-capture) |
| **MongoDB** | `mongodb+cdc://`, `mongodb+srv+cdc://` | Change streams (oplog) | [MongoDB CDC](/supported-sources/mongodb.md#change-data-capture) |
| **Vitess** | `vitess+cdc://` | vtgate VStream API (gRPC) | [Vitess CDC](/supported-sources/vitess.md#change-data-capture) |
| **PlanetScale** | `ps_mysql+cdc://` | Hosted `psdbconnect` API | [PlanetScale CDC](/supported-sources/planetscale.md#change-data-capture) |

Each platform has requirements and knobs specific to its change mechanism — for example PostgreSQL needs `wal_level=logical` and a `REPLICATION`-privileged user, MySQL needs `binlog_format=ROW` with `binlog_row_image=FULL`, and SQL Server Change Tracking must be enabled per database and table. Follow the platform-specific link above for exact setup, URI parameters, and privileges.

### Platform notes at a glance

- **PostgreSQL** reads logical replication from a publication and slot. It can manage its own `ingestr_publication` or use one you supply, and tracks progress in shared destination state tables rather than the maximum `_cdc_lsn` in a user table. A running stream absorbs column-level schema changes without restarting; picking up a newly added table takes a restart, since the stream exits and lets its supervisor bring it back up. `TRUNCATE` — or dropping and recreating a source table — is captured as a table replacement. On PostgreSQL 16+ it can also read from a hot standby; see [Reading from a standby](/supported-sources/postgres.md#reading-from-a-standby).
- **MySQL / MariaDB** stream the binary log after a consistent snapshot, resuming from durable CDC state recorded in the destination. Pin a unique `server_id` for scheduled or overlapping runs.
- **SQL Server** offers two paths: lightweight **Change Tracking** (net changes since the last version, primary key required) and **log-based CDC** (full row-level change history). Both resume from `_cdc_lsn` and both support `--stream`, though Change Tracking streams a single table at a time.
- **MongoDB** tails change streams from a replica set / Atlas cluster. Being schema-less, it uses schema inference, so the destination schema is derived from sampled documents.
- **Vitess** streams through vtgate's VStream API because a sharded cluster has no single binlog to tail; the position is a VGTID covering every shard, so it works for sharded and unsharded keyspaces alike.
- **PlanetScale** is managed Vitess but does not expose VStream externally, so ingestr uses PlanetScale's hosted `psdbconnect` API over TLS, authenticating with the database credentials already in the URI.

### Overlapping runs on destinations without enforced primary keys {#overlapping-runs-on-bigquery-and-snowflake}

BigQuery, Snowflake, Databricks, Redshift, Trino, and Microsoft Fabric do not enforce primary-key uniqueness — for example, BigQuery and Fabric create `PRIMARY KEY` constraints as `NOT ENFORCED`. On destinations that enforce primary keys, a unique index collapses concurrent inserts into an update if two runs of the same connector overlap. Without enforced uniqueness, both merges can find a key missing and both insert it, leaving two rows for one key. Nothing later repairs this — subsequent merges match both copies and update both.

ClickHouse also does not enforce primary-key uniqueness on insert, though duplicates there are not permanent: ClickHouse CDC requires `ReplacingMergeTree`, reads the target with `FINAL`, and runs `OPTIMIZE TABLE ... FINAL` after each CDC merge, collapsing duplicate versions by sorting key. Overlapping runs still need to be serialized because ClickHouse merges are non-transactional read-then-insert operations (plus a separate delete mutation for hard deletes), so concurrent runs can race and overwrite newer changes or briefly expose unmerged duplicates before compaction.

PostgreSQL CDC is immune, because its replication slot is exclusive: a second run cannot attach to a slot the first one holds, so the overlap never happens in the first place. `mssql+ct`, `mssql+cdc`, `mongodb+cdc`, `vitess+cdc` and `ps_mysql+cdc` have no equivalent interlock against these seven destinations, and ingestr warns at the start of a run when it sees the combination.

MySQL and MariaDB CDC are a separate case: they require a destination-side run lease. Among those seven destinations, Databricks, Redshift, ClickHouse, Trino, and Microsoft Fabric implement destination-side run leases and support `mysql+cdc`, `mysql+pymysql+cdc`, and `mariadb+cdc`; BigQuery and Snowflake do not implement run leases (and DuckLake and remote DuckDB over Quack reject local run leases), so MySQL and MariaDB CDC are rejected there — including on non-streaming `--full-refresh` runs — and a serial schedule does not change that.

The mitigation is operational: keep one run of a connector in flight at a time, with a non-overlapping schedule, a scheduler-level lock, or a single long-lived `--stream` process. A strictly serial schedule is safe, and batch `--full-refresh` runs are unaffected since they do not merge into existing data. Streaming full refresh continues merging after the snapshot and requires the same serialization. [Issue #1190](https://github.com/bruin-data/ingestr/issues/1190) tracks removing the hazard.

## CDC vs. regular incremental loading

CDC is powerful, but it is not always the right tool. Prefer CDC when:

- you need **deletes** reflected in the destination,
- your tables lack a reliable incremental key,
- you want near-real-time sync with `--stream`, or
- repeated full/incremental scans of large tables are too expensive.

Prefer [regular incremental loading](/getting-started/incremental-loading.md) when:

- the source is an API/SaaS platform or a database without a usable change log,
- you cannot enable logical replication / binlog / Change Tracking on the source,
- an `updated_at` column already gives you everything you need, or
- you only need periodic batch refreshes and simplicity matters more than delete-awareness.

## Example

A minimal PostgreSQL CDC run into DuckDB:

```bash
ingestr ingest \
    --source-uri "postgres+cdc://user:pass@localhost:5432/mydb?publication=my_pub" \
    --source-table "public.users" \
    --dest-uri "duckdb:///warehouse.duckdb" \
    --dest-table "public.users"
```

The first run snapshots `public.users` and records the WAL position; each later run applies the inserts, updates, and deletes that happened since. Add `--stream` to keep the process running and apply changes continuously.

## Hands-on tutorials

Walkthroughs that set up a source, take the initial snapshot, and capture live inserts, updates, and deletes:

- [Replicate PostgreSQL to DuckDB with CDC](/tutorials/cdc-postgres-duckdb.md)
- [Replicate PostgreSQL to StarRocks with CDC](/supported-sources/starrocks.md#postgresql-cdc)
- [Replicate MySQL to DuckDB with CDC](/tutorials/cdc-mysql-duckdb.md)
- [Replicate MySQL to StarRocks with CDC](/supported-sources/starrocks.md#mysql-cdc)
- [Replicate SQL Server to DuckDB with CDC](/tutorials/cdc-sqlserver-duckdb.md)
- [Replicate MongoDB to DuckDB with CDC](/tutorials/cdc-mongodb-duckdb.md)

## See also

- [Incremental Loading](/getting-started/incremental-loading.md) — write strategies, including the `merge` strategy CDC builds on.
- [`ingest` command](/commands/ingest.md) — full CLI reference, including `--stream` and streaming flags.
- Platform CDC docs: [Postgres](/supported-sources/postgres.md#change-data-capture-postgrescdc), [MySQL](/supported-sources/mysql.md#change-data-capture), [SQL Server](/supported-sources/mssql.md#change-data-capture), [MongoDB](/supported-sources/mongodb.md#change-data-capture), [Vitess](/supported-sources/vitess.md#change-data-capture), [PlanetScale](/supported-sources/planetscale.md#change-data-capture).
