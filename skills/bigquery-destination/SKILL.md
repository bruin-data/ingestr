---
name: bigquery-destination
description: How the ingestr BigQuery destination works — the staging→swap write path, load methods (load_job/storage_write), where dedup happens, copy-job vs CTAS swap selection, partition/cluster change handling (rename-aside), and merge partition pruning. Use when changing anything in pkg/destination/bigquery/ or BigQuery-affecting behavior in the replace/merge strategies (pkg/strategy/replace.go, pkg/strategy/merge.go). If your change alters behavior described here, update this file in the same change.
---

# BigQuery Destination — Implementation

How ingestr writes data to BigQuery, including how partition/cluster changes are handled.

> **Maintenance:** this file documents current behavior. If your change alters anything described here, update the relevant section in the same PR.

## 1. Write Path

Replace flows through a staging table:

```
source  ->  staging table  ->  destination table
```

- The staging table is created first with the configured partition/clustering.
- Data is loaded into staging.
- Replace swaps staging into the destination.

## 2. Loading Data into Staging (load methods)

- **`load_job`** (default): a BigQuery load job.
- **`storage_write`**: the BigQuery Storage Write API.
- A transient `Not found: Dataset` immediately after dataset creation is retryable, but BigQuery's `was not found in location` variant is permanent and fails immediately.

Selected via the destination URI: `bigquery://project/dataset?load_method=storage_write`. Default is `load_job`.

## 3. Preparing Tables (`PrepareTable`)

- Before inspecting or creating a table, `PrepareTable` ensures its dataset exists. The location it creates a dataset in is the **effective location** (`effectiveLocation`): the URI's configured `location` if set, otherwise the location resolved once from the target table's dataset (`resolveLocation`, cached in `resolvedLocation`). So with **no `location` configured**, a newly created `_bruin_staging` inherits the target table's location instead of the hardcoded `US` default, keeping staging and target in the same location so the cross-location swap failure never arises. `resolveLocation` runs at the top of `PrepareTable` off `opts.TargetTable` (replace sets it on the staging prepare, since replace prepares only the staging table) or `opts.Table` (other strategies prepare the target first, which resolves it); the resolved value flows through `effectiveLocation()` into every dataset create and every load/copy/query job's `Location`. If a dataset already exists and its live BigQuery location differs from the effective location, preparation fails with an actionable, non-retryable `datasetLocationMismatchError`. When no location resolves (none configured and the target dataset does not exist yet), the effective location falls back to `defaultDatasetLocation` (`US`) for this check too, so a pre-existing `_bruin_staging` in a non-US region still fails fast rather than loading and dying at swap time on a cross-location job. Projects that write in multiple locations need a separate staging dataset per location, selected with `--staging-dataset`.
- Tables are created through the BigQuery API (`BuildTableMetadata` -> `FieldSchema`, `TimePartitioning{Field, Type}` or `RangePartitioning`, `Clustering{Fields}`), not SQL DDL. See section 9 for how `partition_by` maps to these.
- **Staging table**: prepared with `DropFirst = true` and the configured `PartitionBy` / `ClusterBy`. After synchronous dataset existence/location validation, the remaining work runs asynchronously alongside source reading. `DropFirst` tries to create the table via the BigQuery API first, so a fresh staging name produces no failed query job. Only an already-exists conflict triggers `TRUNCATE TABLE`. Other create errors propagate to the writer. If the table disappears before truncation, preparation falls back to a fresh create. An existing staging table is truncated and reused unless its columns no longer fit the requested schema (type kind, `Repeated`, or a narrower length/precision, per `validateBigQuerySchemaCompatibility`), in which case it is dropped and recreated so `DropFirst` always yields the prepared schema.
- **Partition column type** (`validatePartitionColumnType`): a new destination table, or a staging table that will be swapped in (`TargetTable` set), fails before creation when BigQuery cannot partition on the column's type (time partitioning needs DATE/TIMESTAMP/DATETIME, `RANGE_BUCKET` needs INTEGER). A merge or delete+insert staging table is created without partitioning instead, because staging follows the existing target's column types and a target whose partition column is STRING must keep loading.
- **Loads without rows** (`source.EmptyTable`, currently an Arrow file without record batches): schema evolution only adds missing columns and never retypes or relaxes existing ones.
- **Destination table**: created only if it does not already exist; if it exists, schema evolution runs instead (`addMissingColumns`, plus REQUIRED→NULLABLE column relaxation for load jobs).
- **Primary key constraint**: `BuildTableMetadata` adds an informational (`NOT ENFORCED`) `PRIMARY KEY` constraint when primary keys are present. BigQuery never enforces uniqueness with it — it is only a query-optimizer hint; ingestr's own dedup guarantees uniqueness. Whether the destination ends up carrying the constraint depends on the swap path: the copy job (and the merge/append `PrepareTable` path) inherit it from staging (pk present); CTAS does not declare one (pk absent). BigQuery caps the constraint at 16 columns — with more PKs the constraint is skipped with a warning (merge still works; the MERGE SQL keys on the in-memory PK list, not the constraint).
- **Default PK clustering** (`defaultClusteringFromPrimaryKeys`): when no `cluster_by` is configured, ingestr clusters the table by up to 4 clusterable primary-key columns (skipping repeated fields and non-clusterable types: FLOAT, BYTES, TIME, JSON) so PK-joined MERGEs can prune clustered blocks instead of scanning the whole table. Applied both at table creation (`BuildTableMetadata`) and at swap time (`effectiveClusterBy`).
- **CDC mode**: non-PK columns are made nullable in staging and keyed merge targets because CDC DELETE events carry only key values. Existing REQUIRED non-key target fields are relaxed before merge, including with `storage_write`, so delete-only tombstones can be stored.
- **Sized string columns**: a `STRING(n)`/`BYTES(n)` bound (from a source `varchar(n)` or a `--columns` override) rides on `schema.Column.MaxLength`. `BuildBigQuerySchema` writes it to `FieldSchema.MaxLength` on create, and **`GetTableSchema` reads it back** — the read-back must preserve it, otherwise an unchanged sized column looks unbounded to schema evolution and a subsequent incremental run derives an unbounded prepared schema that no longer matches the bounded table. When the target already exists, `validateBigQuerySchemaCompatibility` fail-fasts on an incompatible existing column (a bounded column asked to become unbounded, a bound narrower than required, or insufficient NUMERIC precision/scale) rather than silently truncating. Widening a bounded string in place is *not* auto-applied — a wider requirement is rejected, not `ALTER`ed (the one exception is the CDC `_cdc_lsn` state column, which is explicitly widened to unbounded).
- **Array read-back**: `GetTableSchema` maps a `REPEATED` field to `TypeArray` with `ArrayType` set from the element type. Without the element type, every typed array looked changed on the next run and evolution tried `ALTER ... SET DATA TYPE ARRAY<JSON>`, which BigQuery rejects. Array elements are still created without precision/scale/length, so `ARRAY<NUMERIC>` reads back as (38,9).
- **Differing column type kind** (e.g. existing `INTEGER`, desired `FLOAT`): handled by schema evolution, not by the compat check, because `PrepareTable` runs with the *final* schema but **before** the strategy calls `job.ApplyEvolution` — the physical column is still the old type when the check runs, so rejecting would kill the very `ALTER` that resolves it. The `deferTypeChanges` argument to `reconcileExistingTable` gates this: `true` on the "table already existed" path (a plan exists, defer to it); `false` on the concurrent-create-winner path, where evolution planning saw the table absent, so **no plan exists** and the mismatch is rejected — the run fails and a retry re-plans against the now-existing table. Deferring there would let the write hit an incompatible physical column and truncate silently via the merge cast. A `Repeated` (scalar↔array) mismatch is not a widening evolution can perform and is always rejected.

## 4. Deduplication (where it happens)

Two places dedup by primary key, both using `QUALIFY ROW_NUMBER()`:

- **In the MERGE statement's `USING` clause** (`buildMergeSQLWithPartitionPruning`). Used by:
  - the merge write strategy (upsert into the existing target), and
  - the replace strategy's dedup path: `deduplicateStaging` runs `MergeTable` to collapse a PK-free raw staging table into a fresh, deduplicated "normalised" staging table (created in the target's dataset), then drops the raw staging.
- **In the CTAS swap select** (`buildBigQueryDedupSelect`). This only runs when primary keys are present at swap time, which for BigQuery is the fast path (source guarantees unique PKs), so it operates on already-unique data.

So the swap reads either the normalised staging (dedup already done) or the raw staging (no dedup needed).

The guaranteed-unique fast path is source-declared. Connectors only declare
auto-detected, database-enforced primary keys unique; user-supplied keys,
custom-query keys, and informational constraints remain untrusted and continue
through deduplication. A `--columns` type override keeps the fast path unless
it changes the cast or write type of a column feeding a primary key, and
`--trim-whitespace` drops it for string keys (both always drop it for
schema-less sources); see `transformersMayChangePrimaryKeys` in
`pkg/strategy/replace.go`.

Keyed CDC batch full refreshes with `--cdc-delete-behavior=hard` always use the
normalised staging path, even when source keys are guaranteed unique. Its merge
honors `CDCHardDelete`, so a delete arriving after the snapshot removes that key
before the swap. Raw and normalised staging are prepared in CDC mode to admit
key-only delete events; the normalised table and swap schema omit staging-only
CDC columns. Soft-delete and non-CDC replacement retain the unique-key fast path.

## 5. Swap: Staging -> Destination (replace strategy, `SwapTable`)

Two swap mechanisms:

- **copy job** (`swapTableWithCopyJob`): `CreateDisposition = CreateIfNeeded`, `WriteDisposition = WriteTruncate`. Free (no query billing). If the target does not exist it is created, inheriting staging's schema and partition. Cannot dedup and cannot read the streaming buffer.
- **CTAS**: `CREATE OR REPLACE TABLE target [PARTITION BY ...] [CLUSTER BY ...] AS SELECT ... FROM staging`. Billed (scans staging). Reads the streaming buffer. *Can* dedup (`buildBigQueryDedupSelect` emits a `QUALIFY` when PKs are present at swap) — but in practice that only fires on the fast path, where the data is already unique, so it's a no-op; when CTAS reads a normalised staging the PKs have been nilled and the select is a bare `SELECT *`. The `CLUSTER BY` uses the effective clustering (configured `cluster_by`, or the default PK clustering).

Before either path, `SwapTable` ensures the **target dataset exists** (replace only PrepareTables the staging side; CREATE OR REPLACE and copy jobs do not auto-create datasets). After a successful swap, the **staging table is deleted** (best-effort, 30s timeout).

Both `startLoadJobWithRetry` and `startCopyJobWithRetry` cap ambiguous-start retries at `loadJobStartMaxAttempts` (10), so a persistent `NotFound`/duplicate (e.g. a missing dataset) can't retry forever. On exhaustion each adopts an already-submitted job of the same ID if one exists, else fails.

Branch:

```
if load method == load_job AND no primary keys at swap:
    copy job
else:
    CTAS   (needed for dedup, or for storage_write's streaming buffer)
```

The branch keys on primary keys being empty **at swap time**, not on the source lacking a primary key. In the dedup path, `replace.go` collapses duplicates into the normalised staging (via `MergeTable`) and then NILS the primary keys, so "no PKs at swap" is a consequence of dedup, not of a missing source PK. That is why the copy job can read a normalised staging table.

**Swap selection (replace strategy):**

- Source has PKs, not guaranteed-unique -> dedup runs: raw -> normalised staging via MERGE, then PKs nilled. `load_job` uses the copy job, `storage_write` uses CTAS. Both read the normalised (already-deduped) staging.
- No PKs -> no dedup: raw staging. `load_job` uses the copy job, `storage_write` uses CTAS.
- PKs guaranteed-unique (fast path) -> no dedup, PKs kept: CTAS (its QUALIFY dedup is a no-op since the data is already unique). Reads the raw staging.
- `storage_write` always uses CTAS (a copy job can't read the streaming buffer).

So the copy job reads a normalised staging only in the "source has PKs + needs dedup + `load_job`" case; CTAS on `load_job` happens only in the fast-path (guaranteed-unique) case.

## 6. Partition / Cluster Change (rename-aside)

BigQuery cannot change a table's partitioning in place:

- `CREATE OR REPLACE` rejects a table with a different partitioning spec.
- A copy job cannot repartition an existing table.

So a changed `partition_by`/`cluster_by` requires recreating the table.

`SwapTable` detects a mismatch once (`partitionOrClusterMismatch`) and, on a mismatch, first runs a guard, then recreates the target via a rename-aside shared by both swap paths (copy job and CTAS).

**Guard (`recreateSpecGuard`):** a recreate keeps only the *configured* spec, so it refuses to proceed when it would silently drop a live spec half the user didn't configure — e.g. the table is partitioned but no `partition_by` is configured (a clustering change would drop the partitioning), or the table is clustered but the effective `cluster_by` is empty. The error tells the user to pass the missing option to keep (or change) it.

**Rename-aside steps:**

1. **Drop the target's primary-key constraint if present:**
   ```sql
   ALTER TABLE target DROP PRIMARY KEY IF EXISTS
   ```
   BigQuery refuses to RENAME a table that has a `PRIMARY KEY` constraint. The constraint is informational (`NOT ENFORCED`) and the recreated target's spec comes from the swap, so dropping it is safe. `IF EXISTS` makes this a no-op when the target has none (e.g. a CTAS-created target, which never has one).
2. **Rename the existing target out of the way:**
   ```sql
   ALTER TABLE target RENAME TO target__ingestr_repartition_<nonce>
   ```
   (the nonce is random; retried with a new nonce on the rare name collision). RENAME is not idempotent — a retried job can report failure even though an earlier attempt committed — so on a rename error the code probes whether the rename actually landed (`tableRenameLanded`) before treating it as failed.
3. **Set a 24h expiration on the aside table** (crash safety net if a later drop never runs):
   ```sql
   ALTER TABLE <aside> SET OPTIONS(expiration_timestamp = TIMESTAMP_ADD(CURRENT_TIMESTAMP(), INTERVAL 24 HOUR))
   ```
4. **Run the swap** (copy job or CTAS) into a fresh target with the new spec. Because the target name is now free, `CreateIfNeeded` / `CREATE OR REPLACE` creates it fresh with the new partition/clustering (no "different partitioning spec" error).
5. **Success:** drop the aside table (best-effort; the expiration cleans it up otherwise).
6. **Failure:** restore. But first, a special case: the swap may have "failed" only because `ctx` was canceled (Ctrl-C, timeout) while the job actually committed server-side — so if the **new target already exists, it is kept** (not clobbered) and the aside is left to expire. Otherwise the aside is renamed back to target — restoring its **original expiration first** (captured before the rename; `NULL` if it had none), because the 24h aside expiration survives the rename and would otherwise self-destruct the restored target — then the swap error is returned. The restore runs on a context detached from the (possibly canceled) request context.

The old data is kept until the new table is confirmed, so a failed swap is recoverable (rename back). All of RENAME, SET OPTIONS, DROP, and the copy job are free (0 bytes billed); only storage is paid.

> **Caveat:** recreating the target drops any table-level metadata ingestr does not itself manage but a user may have set manually on the destination — table/partition expiration, `require_partition_filter`, description, labels, column policy tags, row-level access policies, and CMEK. (The CTAS path already reset these via `CREATE OR REPLACE` regardless; the copy-job path preserved them on an in-place `WRITE_TRUNCATE` but not through a rename-aside recreate.)

**Scope:** this runs only in `SwapTable`, i.e. only for the replace strategy (and ordinary batch full-refresh, which forces replace). Opted-in PostgreSQL chunked CDC snapshots use checkpointed streaming merges even in finite batch mode, including full-refresh, so they do not take the swap or repartition path. Merge and append upsert/insert in place and do not repartition. When an existing table's partitioning (or an explicitly configured `cluster_by`) differs from the requested spec, the non-DropFirst `PrepareTable` path logs a warning that the old spec is kept until a replace or ordinary batch `--full-refresh` run.

## 7. Partition / Cluster Mismatch Check (`partitionOrClusterMismatch`)

The check only runs at all when a spec is configured (`partition_by` set, or the effective `cluster_by` non-empty — which includes the *default PK clustering*, so a clustering mismatch can trigger a recreate even with no user `cluster_by`). An empty configured spec means "leave as-is".

Returns `true` (recreate) if any of these differ from the configured spec:

- The partitioning kind differs (time vs integer range).
- Partition field differs, or is absent when a partition is configured (compared case-insensitively).
- Time partition type differs from the configured granularity (an unset type on either side is treated as the default, DAY).
- Integer range (start, end, interval) differs.
- Clustering fields differ by count, order, or name (case-insensitive) from the effective `cluster_by`.

## 8. `partition_by` / `cluster_by` Naming

- `partition_by` and `cluster_by` are normalized through the same naming convention as the columns (default snake_case; no-op under direct naming), because they name destination columns.
- Applies to both the user-specified value and a `PartitionedTable` source hint.
- Example: `partition_by "updatedAt"` becomes `"updated_at"` under snake_case, matching the destination column.
- For an expression, only the column inside is normalized (`schema.MapPartitionColumn`): `TIMESTAMP_TRUNC(updatedAt, HOUR)` becomes `TIMESTAMP_TRUNC(updated_at, HOUR)`.

## 9. `partition_by` Expressions

`partition_by` takes a bare column or the same expressions a Bruin `bq.sql` asset writes (`schema.ParseBigQueryPartitionBy`):

- bare column -> `TimePartitioning{Field}` with the type unset, i.e. BigQuery's default DAY (unchanged legacy behavior).
- `DATE(col)` -> DAY; `DATE_TRUNC`/`DATETIME_TRUNC`/`TIMESTAMP_TRUNC(col, HOUR|DAY|MONTH|YEAR)` -> that `Type`.
- `RANGE_BUCKET(col, GENERATE_ARRAY(start, end, interval))` -> `RangePartitioning` (requires start < end, interval > 0).

The function name only carries the granularity: `partitionByClause` (CTAS swap, type rewrite) picks the `*_TRUNC` matching the column's actual type and keeps `col` / `DATE(col)` for DAY. `applyPartitionNaming` keeps a value as an expression when it parses for the destination (`IngestConfig.ParsePartitionExpression`), and otherwise falls back to the whole value as a column name, so `Amount (USD)` still works. A value with `(` that is neither fails with `"..." is neither a supported expression (...) nor a column` (`validatePartitionBy`, after the source schema is known); DuckLake accepts no expressions; other destinations ignore partition_by. Each destination takes its native syntax: Iceberg parses its own transforms (`schema.ParseIcebergPartitionBy`: `day(col)`, `bucket(N, col)`, ...) and rejects the BigQuery forms; `PrepareTable` re-validates. A changed granularity or range is applied only by replace/full-refresh (rename-aside recreate, section 6). Merge partition pruning applies to time partitioning only.

## 10. Merge Strategy (`MergeTable`)

- **Chunked PostgreSQL CDC snapshots:** `--cdc-snapshot-chunked` routes single-table and multi-table runs through the checkpointed streaming merge executor, including finite runs without `--stream`. Chunking remains disabled by default. Each chunk releases its source transaction before destination writes. Rows are spooled as page-sized Arrow batches in a temporary file and streamed into staging without retaining the whole chunk in memory. Snapshot rows merge before captured WAL, and chunk progress is acknowledged only after both merges succeed. Parallel execution reads at most one following chunk while the current checkpoint is pending, starting after the current WAL catch-up barrier so the prefetched snapshot includes already-applied hard deletes; its resume key remains uncommitted until its own checkpoint. `--cdc-snapshot-execution serial` (default) copies all selected tables before decoding and applying retained source WAL; explicit `parallel` decodes changes while copying and catches up after each chunk. Serial execution requires `--cdc-wal-staging inmemory` and retains the initial WAL boundary throughout copying. `--cdc-wal-staging destination` requires `--cdc-snapshot-execution parallel` and stores pending logical replication events in the managed `cdc_snapshot_wal` table; parallel `inmemory` keeps pending events in bounded memory and retains source WAL for recovery. Bootstrap checkpoints are durable in every mode. Finite runs catch up and exit; they do not use replace staging or `SwapTable`.
- **Streaming full refresh:** `--full-refresh --stream` retains merge/append after rebuilding selected tables through the existing snapshot truncate boundaries. `--refresh-id` stores an independent operation record in destination CDC metadata and fences resume to the refresh generation or later; completed snapshots survive retries. It does not use the batch swap/repartition path.
- **CDC snapshot safety:** batch merges durably invalidate the prior snapshot epoch before truncating any target for a replacement snapshot or source truncate. Exception: PostgreSQL `--cdc-snapshot-mode never` only permits replayable WAL truncates, so batch and streaming merges retain the last certified checkpoint until the truncate and subsequent writes are durable. A restart replays the truncate and following changes from retained WAL. Ordinary replacement snapshots still invalidate their epoch and cannot resume from an older completion marker, even when their partial reload has an LSN at or below the prior checkpoint. The destination incarnation stays pinned through target mutation and final checkpoint persistence.
- Runs a MERGE statement:
  ```sql
  MERGE target AS t
  USING (SELECT ... FROM staging QUALIFY ROW_NUMBER() OVER (PARTITION BY pk ...) = 1) AS s
  ON t.pk = s.pk
  WHEN MATCHED THEN UPDATE SET ...
  WHEN NOT MATCHED THEN INSERT ...
  ```
- **ON condition:** null-safe (`t.pk = s.pk OR (t.pk IS NULL AND s.pk IS NULL)`) for nullable PKs; bare `t.pk = s.pk` for non-nullable PKs (the null-safe OR disables clustered block pruning). "Non-nullable" means REQUIRED in the target table *or* NOT NULL in the ingestion schema.
- **Target partition pruning** (`buildMergePartitionPruning`): when the target's time-partition field is part of the merge PK (type DATE/TIMESTAMP/DATETIME, and not subject to a type cast), the script `DECLARE`s the staging min/max (and a has-null flag) of that field and adds a `t.<partition> BETWEEN min AND max` predicate to the `ON` clause, so the MERGE scans only the affected target partitions instead of the whole table. Skipped (with a debug log of the reason) when the partition field isn't a PK, has an unsupported type, or requires casting.
- **Type casts** (`buildCastMap`): staging/target schemas are compared and mismatched columns are `CAST` on the staging side of the MERGE.
- **CDC ordering:** CDC matches use the primary key (plus safe partition pruning) without the user incremental predicate; that predicate applies only to matched updates so an existing row cannot become a duplicate insert. Matched updates require a greater `_cdc_lsn`, except an equal-LSN delete may supersede an active row. The merge source combines the latest active row image with the latest overall CDC metadata; row data is applied only when that active image is not older than the target, while newer delete metadata can still advance independently. Its synthetic composition aliases are allocated case-insensitively around source columns. An unknown delete-only key is materialized as a payload-null tombstone so its LSN fences stale replay. PostgreSQL CDC is serialized by its source lease. MySQL CDC is rejected outright: `Pipeline.Run` requires a `ManagedCDCRunLeaser`, which BigQuery does not implement (nor any of the `CDCConditional*` fencing interfaces `validateMySQLCDCMutationFencing` demands). The remaining change sources (`mssql+ct`, `mssql+cdc`, `mongodb+cdc`, `vitess+cdc`, `ps_mysql+cdc`) have no run lease either, but `warnUnserializedCDCRuns` (`pkg/pipeline/pipeline.go`) only warns for them — it used to reject them. BigQuery's informational primary key cannot prevent two concurrent MERGEs from inserting the same absent key, so overlapping runs of one connector can leave permanent duplicate rows; run such connectors serially. Tracked in [#1190](https://github.com/bruin-data/ingestr/issues/1190).
- **CDC hard delete** (`--cdc-delete-behavior=hard`, `MergeOptions.CDCHardDelete`; BigQuery advertises `SupportsCDCHardDelete`): still one atomic MERGE, but the source is just the latest change per PK overall (`_cdc_lsn DESC, _cdc_deleted DESC`, no active-image composition). Clauses, in order: `WHEN MATCHED AND s._cdc_deleted AND (t._cdc_lsn IS NULL OR s._cdc_lsn >= t._cdc_lsn) THEN DELETE`; `WHEN MATCHED AND NOT s._cdc_deleted AND (t._cdc_lsn IS NULL OR s._cdc_lsn > t._cdc_lsn) THEN UPDATE` (same SET list as soft mode, so it also revives older soft-mode tombstones); `WHEN NOT MATCHED AND NOT s._cdc_deleted THEN INSERT` (no tombstones). The incremental predicate guards both matched clauses; partition pruning stays in `ON`. Soft-mode SQL is unchanged.
- Operates in place on the existing destination; does not repartition. If the target was just created asynchronously by `PrepareTable` (the dedup path's normalised staging), MergeTable waits for that pending creation before running, so the MERGE doesn't 404.

## 11. Append Strategy

- Inserts/appends rows directly into the destination table; no swap.

(BigQuery also implements `DeleteInsertTable` — DELETE + INSERT wrapped in a `BEGIN TRANSACTION` script — and SCD2 SQL builders, used by the delete+insert and SCD2 strategies. Neither repartitions. With `--incremental-predicate`, the DELETE aliases the target as `t` (same alias as MERGE) and ANDs the predicate after the interval bounds, so a predicate on a partition column other than the incremental key prunes the DELETE scan; the INSERT is unaffected.)

## 12. Relevant BigQuery Constraints (all verified live)

- A table's partitioning cannot be altered in place; changing it requires recreating the table.
- `CREATE OR REPLACE TABLE` cannot replace a table with a different partitioning spec ("Instead, DROP the table, and then recreate it").
- A copy job (`WRITE_TRUNCATE`) cannot repartition an existing table ("incompatible partitioning spec").
- `ALTER TABLE RENAME` cannot rename onto an existing table (must drop/rename first); it is same-dataset only.
- A table with a `PRIMARY KEY` constraint cannot be renamed; drop it first (`ALTER TABLE ... DROP PRIMARY KEY IF EXISTS`).
- A `PRIMARY KEY` constraint is always `NOT ENFORCED` (BigQuery has no enforced mode); it is a query-optimizer hint, not a uniqueness guarantee.
- DDL (`DROP`/`CREATE`/`ALTER`) is not allowed inside a transaction, so there is no atomic drop+recreate.
- An `expiration_timestamp` survives `ALTER TABLE RENAME`.
- Copy jobs, RENAME, SET OPTIONS and DROP are free (0 bytes billed); CTAS is billed as a query.

## 13. Key Files

- `pkg/destination/bigquery/bigquery.go` — `PrepareTable`, `SwapTable`, `renameAsideSwap`, `renameTargetAside`, `restoreTargetFromAside`, `runCTASSwap`, `partitionOrClusterMismatch`, `recreateSpecGuard`, `effectiveClusterBy`, `MergeTable`, merge partition pruning helpers.
- `pkg/destination/bigquery/load_job.go` — `swapTableWithCopyJob` (copy job), load-job writes.
- `pkg/destination/bigquery/storage_write_arrow.go` — Storage Write API writes.
- `pkg/destination/bigquery/mapper.go` — `BuildTableMetadata`, `BuildBigQuerySchema`, `defaultClusteringFromPrimaryKeys`.
- `pkg/strategy/replace.go` — replace flow, `deduplicateStaging` (raw -> normalised).
- `pkg/strategy/merge.go` — merge flow.
- `pkg/pipeline/pipeline.go` — naming convention, `partition_by`/`cluster_by` normalization.
- `pkg/schema/partition.go` — `ParseBigQueryPartitionBy`, `ParseIcebergPartitionBy`, `MapPartitionColumn` (partition_by expressions).
