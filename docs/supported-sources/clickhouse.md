# ClickHouse
ClickHouse is a fast, open-source, column-oriented database management system that allows for high performance data ingestion and querying.

ingestr supports ClickHouse as a source and destination.

## URI format
The URI format for ClickHouse as a source is as follows:

```plaintext
clickhouse://<username>:<password>@<host>:<port>?secure=<secure>
```

The URI format for ClickHouse as a destination is as follows:

```plaintext
clickhouse://<username>:<password>@<host>:<port>?http_port=<http_port>&secure=<secure>&compress=<compress>
```

## URI parameters:
- `username` (required): The username is required to authenticate with the ClickHouse server.
- `password` (required): The password is required to authenticate the provided username.
- `host` (required): The hostname or IP address of the ClickHouse server where the database is hosted.
- `port` (required): The TCP port number used by the ClickHouse server.
- `http_port` (optional): The port number to use when connecting to the ClickHouse server's HTTP interface. By default, it is set to port `8443`. It should only be used when ClickHouse is the destination.
- `secure` (optional): Set to `1` for a secure HTTPS connection or `0` for a non-secure HTTP connection. By default, it is set to `1`.
- `compress` (optional): Compresses the data sent to ClickHouse. Valid values: `lz4`, `zstd`, `none`. By default, data is sent uncompressed. Only applicable when ClickHouse is the destination.
- `cluster` (optional): The ClickHouse cluster name to use for generated DDL. When set, ingestr adds `ON CLUSTER <name>` to `CREATE DATABASE`, `CREATE TABLE`, `DROP TABLE`, `EXCHANGE TABLES`, `RENAME TABLE`, `ALTER TABLE`, and `TRUNCATE TABLE` statements. The cluster must already be configured on the ClickHouse server, and the connected user must be allowed to execute distributed DDL.
- `engine` (optional): The table engine type to use when creating destination tables. Valid values: `merge_tree`, `replacing_merge_tree`, `shared_merge_tree`, `replicated_merge_tree`, `stripe_log`, `tiny_log`. Only applicable when ClickHouse is the destination.
- `engine.<name>` (optional): Engine-level settings to include in the `CREATE TABLE` statement. Prefix each setting name with `engine.`. For example, `engine.index_granularity=8192` will add `SETTINGS index_granularity = 8192` to the table definition. Only applicable when ClickHouse is the destination.

ClickHouse requires a `username`, `password`, `host` and `port` to connect to the ClickHouse server.

### Setting up ClickHouse Credentials

#### For ClickHouse Cloud

1. Log in to [ClickHouse Cloud Console](https://clickhouse.cloud/)
2. Select your service
3. Go to **Connect** → **View connection string**
4. Note the hostname, port, username, and password

#### For Self-Hosted ClickHouse

1. The default username is `default`
2. Set a password in the ClickHouse configuration or create a new user:
   ```sql
   CREATE USER integration_user IDENTIFIED BY 'your_password';
   GRANT SELECT, INSERT, CREATE TABLE, DROP TABLE ON *.* TO integration_user;
   ```
3. Note your server's hostname and ports:
   - Native TCP port: default `9000` (or `9440` for TLS)
   - HTTP port: default `8123` (or `8443` for TLS)

Once you have all the credentials:

```
ingestr ingest \
    --source-uri "stripe://?api_key=key123" \
    --source-table 'event' \
    --dest-uri "clickhouse://user_123:pass123@localhost:9000" \
    --dest-table 'stripe.event'
```

This is a sample command that will copy the data from the Stripe source into ClickHouse.

To create and manage destination tables across a self-hosted cluster, pass the cluster name in the destination URI:

```shell
ingestr ingest \
    --source-uri "stripe://?api_key=key123" \
    --source-table 'event' \
    --dest-uri "clickhouse://user_123:pass123@localhost:9000?cluster=analytics_cluster&engine=replicated_merge_tree" \
    --dest-table 'stripe.event'
```

<img alt="clickhouse_img" src="../media/clickhouse_img.png" />

You can also specify engine settings for the destination table:

```
ingestr ingest \
    --source-uri "stripe://?api_key=key123" \
    --source-table 'event' \
    --dest-uri "clickhouse://user_123:pass123@localhost:9000?engine.index_granularity=8192" \
    --dest-table 'stripe.event'
```


> [!WARNING]
> ingestr does not use ClickHouse transactions. ClickHouse `delete+insert` is supported as a best-effort two-step operation: ingestr runs `ALTER TABLE ... DELETE`, waits for the mutation to finish, and then inserts rows from the staging table. This is not a single atomic transaction.

## Supported destination strategies

When using ClickHouse as a destination, ingestr supports `replace`, `append`, `merge`, `delete+insert`, and `scd2`.

`delete+insert` does not use ClickHouse's experimental transaction feature. Concurrent ingestr runs writing to the same ClickHouse table can still interleave between the delete and insert steps.

## CDC destination notes

These apply when ClickHouse is the destination of a [CDC source](../getting-started/cdc.md).

- **Table engines.** Keyed CDC `merge` targets are created as `ReplacingMergeTree` (or its `Replicated`/`Shared` variant). CDC `append` targets keep every change row, so they are created as `MergeTree` unless you set `engine=replacing_merge_tree`. ingestr never changes the engine of an existing table: CDC append tables created as `ReplacingMergeTree` by earlier versions keep collapsing rows by key until you change the engine yourself.
- **`SYSTEM SYNC REPLICA` privilege.** For `Replicated*` and `Shared*` tables, ingestr runs `SYSTEM SYNC REPLICA` before it copies a CDC target or reads a replicated staging table, so the user needs that privilege, for example `GRANT SYSTEM SYNC REPLICA ON *.* TO integration_user`. When `cluster` is set, the sync runs `ON CLUSTER`.
- **Replicas behind a load balancer.** Without `cluster`, only the replica the connection reached is synced, and a lagging replica can still serve the next read. Set `cluster` in that setup. On ClickHouse Cloud, use `cluster=default`.
- **Sharded clusters are not supported.** If `cluster` names a cluster with more than one shard, managed CDC writes fail with `managed ClickHouse CDC writes are not supported on cluster ...`. Use a single-shard, replicated cluster.
- **Failed `EXCHANGE` on a cluster.** CDC changes are written to a shadow table in `_bruin_staging` and published with `EXCHANGE TABLES ... ON CLUSTER`. If that statement fails, it may have run on only some replicas, so ingestr neither reverts it nor drops anything. The run fails with `the exchange may have applied on only some replicas of cluster ...; _bruin_staging.__ingestr_cdc_shw_... is kept on every replica for manual recovery`. To recover:
  1. On each replica, check whether the target or the shadow holds the new table. For example, compare `uuid` in `clusterAllReplicas('<cluster>', system.tables)`.
  2. Bring every replica to the same state, either by exchanging back where the exchange ran or by finishing it where it didn't.
  3. Drop the shadow table and rerun. The failed batch was not checkpointed, so the rerun applies it again.
