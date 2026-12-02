# Omnigraph

[Omnigraph](https://github.com/ModernRelay/omnigraph) is a graph database with typed nodes and edges, branches, and a commit history.

ingestr supports Omnigraph as both a source and a destination. **The connector is a beta.** Read [Beta limits](#beta-limits) before you plan a load.

ingestr talks to the Omnigraph HTTP API (contract `0.14`). It needs no other client library.

## URI format

```plaintext
omnigraph://host[:port]/graph?token=<bearer>&secure=<true|false>&branch=<branch>
```

URI parameters:

- `host`, `port`: the server. With `secure=false` the default port is 8080.
- `graph`: the graph to use. It is the path of the URI.
- `token`: a bearer token the server accepts.
- `token_endpoint`, `client_id`, `client_secret`, `scope`, `audience`: OAuth client credentials, instead of `token`. ingestr sends one `client_credentials` request to `token_endpoint`, caches the `access_token` until shortly before `expires_in`, and asks again after a `401`. Use either `token` or the OAuth set, not both. See [Limits of authentication](#limits-of-authentication).
- `secure`: use HTTPS. Default `true`.
- `branch`: the branch to read or write. Default `main`.
- `actor`: sent as `Omnigraph-If-Actor`. The server refuses the request if the credential belongs to another actor.
- `batch_rows`: rows per commit, at most 8192. Default 8192.
- `batch_bytes`: bytes of JSON per commit. Default 16 MiB, at most 30 MiB.
- `atomic`: destination only. When `true`, every strategy writes to a staging branch and merges it into `branch` only when all chunks have committed. Replace always does this.
- `allow_partial_merge`: destination only. See [Merge](#merge).
- `pin`: source only. When `true`, the run reads a branch forked at the head commit. It needs permission to create and delete a branch.

## Tables

One node type or one edge type is one table. Use the type name as the table name.

A node table has one column per property. A property that is a `Vector(N)` or a list is an array column. `Blob` properties are left out.

An edge table has the columns `_from` and `_to`, then one column per property. `_from` and `_to` hold the keys of the two nodes. Omnigraph does not let a property name start with `_`, so these names never clash.

The primary key of a table is the `@key` of its type. For an edge it is `_from` and `_to` (plus any other key property) when the edge declares `@key(@src, @dst)`.

ingestr never creates or changes a type. Apply the schema first with `omnigraph schema apply` or `omnigraph cluster apply`. A load into a type that is not in the schema fails with a list of the types that are.

## Using Omnigraph as a destination

Always pass `--incremental-strategy`. ingestr refuses to start without it, because the default, `replace`, replaces the whole table.

```bash
ingestr ingest \
  --source-uri "postgres://user:pass@localhost:5432/crm" \
  --source-table "public.contacts" \
  --dest-uri "omnigraph://og.example.com/crm?token=$OMNIGRAPH_TOKEN" \
  --dest-table "Contact" \
  --incremental-strategy merge \
  --primary-key contact_id
```

Source column names must equal property names. ingestr does not change the case of the columns when the destination is Omnigraph.

Load the node types before the edge types that point at them. An edge to a node that is not yet committed is refused. In Bruin, use `depends` between the assets.

### Strategies

| Strategy | What ingestr does |
| --- | --- |
| `append` | Loads with Omnigraph `append` mode. A key that already exists is refused with `key_conflict`. |
| `merge` | Loads with Omnigraph `merge` mode: insert new keys and replace entities with the same key. |
| `replace` | Writes to a staging branch, then merges that branch into the target. See [Replace](#replace). |

`update`, `delete`, `delete+insert` and `scd2` are not supported.

### Chunks and commits

Omnigraph accepts at most 8,192 keyed entities of one type in one commit, and about 32 MiB of them. ingestr sends one commit for every chunk of at most `batch_rows` rows and `batch_bytes` bytes. A load of one million rows is 123 commits. Without `atomic=true`, a failed run leaves the commits that were done.

### Merge

Omnigraph `merge` replaces the whole entity. A property that is not in the load is erased on every row that matches. ingestr therefore refuses a merge when the source does not carry every property of the type, and tells you which. Add `allow_partial_merge=true` to accept the erasure.

A NULL in a column is written as an absent property. On a merge it erases the stored value.

A merge into a type needs a key:

- A node type without `@key` is refused.
- An edge type without `@key(@src, @dst)` is refused, because every run would add the same edges again.

If one chunk holds the same key twice, ingestr keeps the last row. `append` refuses it.

### Replace

Omnigraph can replace a type only when the new rows are loaded in one commit, and one commit is limited to 8,192 rows. ingestr replaces in these steps:

1. Fork a staging branch from the target branch.
2. Load the first chunk with `overwrite` mode, which drops all rows of the type, then load the rest with `merge` (or `append` for a type without a key).
3. Merge the staging branch into the target branch, and delete it.

If any step fails, ingestr deletes the staging branch and the target is unchanged. Readers see either the old table or the new one. While the staging branch exists, Omnigraph refuses `schema apply`.

ingestr refuses a replace in two cases:

- A node type that committed edges refer to. Omnigraph does not allow a load that removes the end of a committed edge. Replace the edge type first, or use `merge`.
- A source with no rows. Omnigraph cannot empty a type through a load.

### Safe retries

Omnigraph has no request id on a load. When a response is lost (a timeout, a reset connection, `outcome_unknown`, a 5xx), ingestr does not know if the commit was made. It then reads the target instead of guessing:

- `merge` and `overwrite` give the same result when sent twice, so ingestr sends them again, up to three times.
- A keyed `append` is checked first. ingestr lists the commits that are newer than the last known head. If one of them inserted exactly the keys of this chunk, the chunk has landed and is not sent again. If none did, ingestr sends it again. If the server then answers `key_conflict`, ingestr stops: the keys came from somewhere else, or from a copy of this chunk that landed late.
- An `append` into a type without `@key` is never sent again. The ids are made by the server, so a second copy would be a duplicate. The error names the branch and the commit to check.

A `429` is retried after `Retry-After`, because it is refused before any effect. The check cannot prove who wrote a commit. It proves that a commit inserted the same set of keys.

## Using Omnigraph as a source

```bash
ingestr ingest \
  --source-uri "omnigraph://og.example.com/crm?token=$OMNIGRAPH_TOKEN" \
  --source-table "Contact" \
  --dest-uri "duckdb:///crm.duckdb" \
  --dest-table "main.contact"
```

### Full extract

Without `--incremental-key`, ingestr streams the type with `POST /export`. One export reads one commit of the graph, so one table is always consistent. To read several types from the same commit, add `pin=true` (ingestr forks a branch at the head commit and reads it), or give `branch=` the name of a branch you froze yourself.

### Incremental extract

Give `--incremental-key` a `Date` or `DateTime` property of a node type, and `--interval-start` and `--interval-end`.

ingestr reads the rows with `start <= key <= end` in pages of at most 5,000 rows, ordered by the key and the entity id. Omnigraph queries have no offset, so each page starts after the last row of the page before. All pages are read at the commit that page one was served from. Both ends of the interval are inclusive. Rows with the same key value can span pages without loss.

Incremental extract of an edge type is not available: use a full extract.

### Types

| Omnigraph | ingestr / Arrow |
| --- | --- |
| `String`, `enum(...)` | string |
| `Bool` | boolean |
| `I32`, `I64` | int32, int64 |
| `U32` | int64 |
| `U64` | decimal(20, 0) |
| `F32`, `F64` | float32, float64 |
| `Date` | date |
| `DateTime` | timestamp with time zone (UTC), microseconds |
| `Vector(N)`, `[T]` | list of float32, list of T |
| `Blob` | not supported |

On the destination side, `DateTime` is cut to the millisecond, because Omnigraph refuses finer values. A `Vector(N)` must receive exactly N values. A JSON array from a source without a schema is accepted for a vector or a list.

## Beta limits

These are limits of this release. They are measured, not estimates.

- **8,192 rows per commit.** Omnigraph accepts at most 8,192 keyed entities of one type in one commit. A load is a series of commits, not one transaction. Use `atomic=true` to get all-or-nothing visibility; it costs a branch merge.
- **Commits get slower as a table grows.** A load builds no index. The time of one commit rose from 0.1 s on an empty table to about 0.5 s at one million rows, so the speed of an append falls as the table fills.
- **No parallel writes.** Commits on one branch are serial. ingestr writes one chunk at a time.
- **No Arrow on the wire.** Data goes as NDJSON, and extract of a filtered range is paged by query. See the numbers below.
- **Server memory.** Omnigraph reads a whole load body into memory. Over the whole one-million-row test, the memory of the server process peaked at 7.7 GB.
- **The source has no change feed.** Omnigraph's change feed is not used. Any additive schema change makes every held feed cursor fail with `409 schema_boundary`, so a feed source would have to read the whole graph again after each change. Incremental extract uses the interval of the run instead and keeps no cursor.
- **A schema change during a run is not handled.** Pages are read at one commit, but a `schema apply` is refused only while a branch other than `main` exists. Do not change the schema while a run is working.
- **Types are not created.** Apply the schema first.
- **Edge identity.** An edge without `@key(@src, @dst)` cannot be merged. A key can be declared only when the type is created.
- **Replace** of a node type that has edges, and replace with no rows, are refused (see [Replace](#replace)).
- **Merge replaces the entity**, and erases properties that the load omits.
- **Retries prove less than a request id would.** See [Safe retries](#safe-retries).
- **Blob and delete.** `Blob` properties, and the `delete`, `update`, `delete+insert` and `scd2` strategies, are not supported.

### Limits of authentication

ingestr sends the credential as a bearer token. The OAuth option exchanges client credentials at the token endpoint you give and uses the `access_token` it returns. The managed Omnigraph platform issues its data tokens through the control plane, with a step that today only the `omnigraph` CLI performs. This connector does not do that step. It was tested with a static bearer token on a local server, and with a mock token endpoint.

### Measured throughput

One run of each phase, through the `ingestr` binary, against `omnigraph-server` built from `main` (v0.17.2) on local disk. The client and the server shared one machine (32 cores, 64 GB). Rows have 3 to 5 properties; the vector rows have 8 floats. The server memory is the peak resident size of the server process.

| Phase | 100,000 rows | 1,000,000 rows |
| --- | --- | --- |
| append, node (Contact) | 2.4 s, 41k rows/s | 44.4 s, 22.5k rows/s |
| append, keyed edge (WorksAt) | 2.3 s, 44k rows/s | 46.1 s, 21.7k rows/s |
| append, node with a vector column | 2.5 s, 40k rows/s | 42.9 s, 23.3k rows/s |
| merge, 20% of the table (half updates, half new) | 0.9 s, 21k rows/s | 4.5 s, 44k rows/s |
| replace, edge type | 9.5 s, 10.5k rows/s | 32.8 s, 30.5k rows/s |
| replace, node type without edges | 11.1 s, 9.0k rows/s | 28.9 s, 34.7k rows/s |
| extract, full node type | 1.7 s, 64k rows/s | 8.8 s, 125k rows/s |
| extract, full edge type | 1.1 s, 95k rows/s | 5.3 s, 188k rows/s |
| extract, incremental, 20% of the table | 2.7 s, 7.3k rows/s | 54 s, 3.7k rows/s |
| server memory, peak over all phases | 710 MB | 7.7 GB |

A replace costs a fixed several seconds for the staging branch and its merge, which is why it is slower per row at 100,000 rows. Incremental extract reads 5,000 rows per query, and each query costs more as the table grows.

## What would lift the limits

These are changes in Omnigraph, not in ingestr:

| Limit | Change in Omnigraph |
| --- | --- |
| 8,192 rows per commit, whole-input memory, replace of a node type with edges | Bulk load as a query plan for append, merge and replace in one commit (RFC `2026-10-15-bulk-load-as-a-query-plan`); a `replace where` mode that removes dependent edges in the same commit |
| Commits slow down as a table grows | A served `index build`, and index coverage in the load result |
| Retries that need a history check | A client request id recorded in the commit, and `if-graph-commit` on `load` |
| NDJSON on the wire, no commit id on an export, paged queries for a range | Arrow IPC for `/query`, `/export` and `/changes`; `snapshot` and a filter on `/export`, and the commit id in its response |
| Schema read by parsing `.pg` text | A structured schema endpoint with Arrow types, keys and edge ends |
| Merge erases omitted properties; duplicate key in one batch | Partial-column merge; last-wins for duplicate keys, as `write:5` says |
| Change feed breaks on a schema change | Continue the feed over an additive schema change |
| No bearer token for a managed cluster without the CLI | Document the data-token exchange as plain HTTP |
