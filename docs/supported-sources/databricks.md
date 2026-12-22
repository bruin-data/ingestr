# Databricks
Databricks is a platform for big data analytics and artificial intelligence.

ingestr supports Databricks as both a source and destination.

## URI format

### Access Token Authentication
The traditional URI format for Databricks using an access token:

```plaintext
databricks://token:<access_token>@<server_hostname>?http_path=<http_path>&catalog=<catalog>&schema=<schema>
```

URI parameters:
- `access_token`: the access token to connect to the Databricks instance
- `server_hostname`: the hostname of the Databricks instance
- `http_path`: the path to the Databricks instance
- `catalog`: the catalog to connect to
- `schema`: the schema to connect to

### OAuth M2M Authentication (Service Principal)
You can also authenticate using OAuth machine-to-machine (M2M) credentials with a service principal's client ID and client secret:

```plaintext
databricks://@<server_hostname>?http_path=<http_path>&catalog=<catalog>&schema=<schema>&client_id=<client_id>&client_secret=<client_secret>
```

URI parameters:
- `server_hostname`: the hostname of the Databricks instance
- `http_path`: the path to the Databricks instance
- `catalog`: the catalog to connect to
- `schema`: the schema to connect to
- `client_id`: the service principal's client ID (application ID)
- `client_secret`: the OAuth secret for the service principal

To set up OAuth M2M authentication:
1. Create a service principal in your Databricks workspace
2. Generate an OAuth secret for the service principal
3. Ensure the service principal has the necessary permissions to access your workspace resources

You can read more about Databricks OAuth M2M authentication [here](https://docs.databricks.com/en/dev-tools/auth/oauth-m2m.html).

The same URI structure can be used both for sources and destinations. You can read more about SQLAlchemy's Databricks dialect [here](https://docs.databricks.com/en/dev-tools/sqlalchemy.html).

## Reading large tables

Large results are downloaded in parts, several at a time. `--extract-parallelism` sets how many parts are downloaded at once (default 5). Each part in progress uses about 20 MB of memory.

## Supported destination strategies

When using Databricks as a destination, ingestr supports `replace`, `append`, `merge`, and `delete+insert`.

`delete+insert` is executed as a Databricks `BEGIN ATOMIC ... END` compound statement so the delete and insert run together. `scd2` is not supported for Databricks destinations. ingestr does not expose a separate destination transaction API for Databricks; transaction requests fail instead of returning a no-op transaction wrapper.

When the source gains new columns, `append`, `merge` and `delete+insert` runs add them to the existing table. Column type changes are not applied in place. The run fails instead, so rebuild the table with `replace` or `--full-refresh`.

Staging tables left behind by failed runs are cleaned up automatically only in the default `ingestr_staging` schema. If you point `--staging-dataset` at another schema, drop leftover staging tables there yourself.

## CDC destination notes

- **Lost leases.** MySQL/MariaDB CDC connectors hold a run lease in Databricks. PostgreSQL CDC relies on its exclusive replication slot instead. SQL Server CDC and Change Tracking have no run lease, so they must be run serially (see [Overlapping runs](../getting-started/cdc.md#overlapping-runs-on-bigquery-and-snowflake)). If another run takes over a held lease, for example an overlapping run, or a run that stalled long enough for its lease to expire, the displaced run fails with `connector lease lost`. A CDC merge in progress is rolled back. A full-refresh table swap that already published is left in place rather than rolled back, because the run that took over may have changed the target since. In either case the displaced run doesn't undo the other run's work. Keep one run of a connector in flight at a time, then rerun.
- **Swap orphans.** Unity Catalog has no conditional DDL. When a table swap finds a table it can't prove is its own, ingestr renames that table to `__ingestr_swap_orphan_<table>_<suffix>` instead of dropping it. The renamed table stays in its own schema, which is the target's schema or the staging schema. This can happen, for example, when another process replaced the target mid-swap. ingestr never drops these tables. Check what each one holds, keep anything you need, then drop it.
- **Nullable keys.** CDC merges match key columns NULL-safely (`<=>`), so a row with a NULL key column is updated in place instead of being inserted again.
