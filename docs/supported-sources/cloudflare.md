# Cloudflare

[Cloudflare](https://www.cloudflare.com/) runs CDN, security, DNS, Zero Trust, and developer platform services (Workers, R2, D1, KV, Queues, and more). ingestr supports Cloudflare as a source. It covers the whole public Cloudflare API:

- **REST API**: every public `GET` endpoint in Cloudflare's [OpenAPI schema](https://github.com/cloudflare/api-schemas) is available as a table, which comes to 1,670 tables across accounts, zones, users, and organizations. See the [full table reference](/supported-sources/cloudflare-tables.md).
- **GraphQL Analytics API**: every analytics dataset (`httpRequestsAdaptiveGroups`, `firewallEventsAdaptive`, `workersInvocationsAdaptive`, and about 350 more), plus arbitrary custom GraphQL queries.
- **Any other endpoint**: `api:<path>` reads any REST path, including endpoints added after this release.

Cloudflare Radar's public Internet data has its own source, [Cloudflare Radar](/supported-sources/cloudflare-radar.md).

## URI format

```plaintext
cloudflare://?api_token=<api-token>
```

URI parameters:

- `api_token`: A Cloudflare [API token](https://developers.cloudflare.com/fundamentals/api/get-started/create-token/). Either a user token or an account-owned token works.
- `api_key` and `email`: A legacy Global API key and the account email. Use these instead of `api_token`.
- `account_id` (optional): One or more account IDs, comma-separated. Without it, ingestr reads every account the token can see.
- `zone_id` (optional): One or more zone IDs, comma-separated. Without it, ingestr reads every zone in the selected accounts.
- `concurrency` (optional, default `4`, max `16`): How many fan-out requests run in parallel. Every request still counts against Cloudflare's rate limit.

Give the token read permissions for the products you want to ingest, for example *Zone → DNS → Read*, *Zone → Analytics → Read*, *Account → Workers Scripts → Read*, or *Account → Access: Audit Logs → Read*. If the token lacks a permission, that table fails with Cloudflare's `403 Authentication error`.

## REST tables

Table names follow the API path:

- Account-scoped endpoints drop the `/accounts/{account_id}` prefix, so `/accounts/{account_id}/workers/scripts` is `workers_scripts`.
- Zone-scoped endpoints start with `zone_`, so `/zones/{zone_id}/dns_records` is `zone_dns_records`.
- Endpoints that fetch a single object by ID end in `_detail`, so `/zones/{zone_id}/dns_records/{dns_record_id}` is `zone_dns_records_detail`.

```sh
ingestr ingest \
    --source-uri 'cloudflare://?api_token=your-token' \
    --source-table 'zone_dns_records' \
    --dest-uri 'duckdb:///cloudflare.duckdb' \
    --dest-table 'main.dns_records'
```

Some commonly used tables:

| Table | Data |
| --- | --- |
| `accounts`, `zones` | Accounts and zones the token can access |
| `zone_dns_records` | DNS records for every zone |
| `zone_settings` | Every zone setting |
| `zone_rulesets`, `rulesets` | WAF, transform, cache, and redirect rulesets |
| `zone_logs_received` | Logpull HTTP request logs (Enterprise) |
| `audit_logs`, `logs_audit` | Account audit logs (v1 and v2) |
| `workers_scripts`, `workers_scripts_settings` | Workers and their settings |
| `storage_kv_namespaces`, `storage_kv_namespaces_keys`, `storage_kv_namespaces_values_detail` | Workers KV namespaces, keys, and values |
| `r2_buckets`, `d1_database`, `queues` | R2 buckets, D1 databases, Queues |
| `access_apps`, `access_users`, `gateway_rules`, `devices` | Zero Trust Access, Gateway, and devices |
| `members`, `roles`, `tokens` | Account members, roles, and API tokens |
| `alerting_v3_history` | Notification history |

### Parent resources

Paths with placeholders are filled in automatically. `{account_id}` and `{zone_id}` resolve to every account or zone in scope. Other placeholders resolve from their parent list: `workers_scripts_settings` lists the scripts first, then reads the settings of each one. Each row carries the IDs it was read under, such as `zone_id` or `script_name`, and those IDs are part of the table's primary key.

To read only some parents, pass their IDs on the table name:

```sh
--source-table 'workers_scripts_settings?script_name=api,web'
--source-table 'storage_kv_namespaces_keys?namespace_id=0f2ac74b498b48028cb68387c421e279'
```

The [table reference](/supported-sources/cloudflare-tables.md) marks any placeholder that has no parent list as *required*. You have to pass those explicitly, for example `zone_api_gateway_labels_managed_detail?name=cloudflare.api.abuse`.

### Query parameters

Any query parameter the endpoint accepts can be added to the table name. Unknown parameters are rejected so typos don't go unnoticed.

```sh
--source-table 'zone_dns_records?type=CNAME&proxied=true'
--source-table 'analytics_engine_sql?query=SELECT blob1, count() FROM my_dataset GROUP BY blob1'
```

### Incremental loading

Endpoints with a time filter, such as audit logs, notification history, access requests, Logpull, and DEX tests, pass `--interval-start` and `--interval-end` to the API.

- Rows that have an ID are merged on it.
- Rows without an ID are replaced by window (`delete+insert`) on their timestamp.
- Analytics reports without either are loaded as a snapshot of the requested window.

Endpoints whose only time filter is a creation date, and all configuration endpoints, are re-read in full on every run with the `replace` strategy. Pass `--incremental-strategy` and `--primary-key` to override any table's defaults.

Endpoints that require a time range, such as `logs_audit` and `dex_colos`, read the last 24 hours when no interval is given. `zone_logs_received` (Logpull) reads every field in one-hour windows, the API's maximum. It defaults to the last hour, and log retention must be enabled for the zone.

### Response formats

JSON list endpoints are paginated automatically, using whichever page, cursor, offset, or SCIM `startIndex` style the endpoint supports. Single-object endpoints load one row per object. NDJSON (Logpull) is streamed, and CSV (indicator feeds) is parsed into rows. Text and file endpoints, such as `zone_dns_records_export` (a BIND zone file) or Worker script content, load one row with `content`, `content_type`, and `content_encoding`. Content that isn't valid UTF-8 is base64-encoded.

### Any other path

`api:` reads any REST `GET` path. `{account_id}` and `{zone_id}` are filled in automatically, and any other placeholder takes its value from the query string:

```sh
--source-table 'api:/zones/{zone_id}/dns_records?type=MX'
--source-table 'api:/accounts/{account_id}/workers/scripts/{script_name}/schedules?script_name=api'
```

## GraphQL Analytics

### Dataset tables

`graphql:<dataset>` builds the query for you. It reads the dataset's fields from the GraphQL schema, and its limits (maximum time range, number of fields, page size, retention) from your account's settings.

```sh
ingestr ingest \
    --source-uri 'cloudflare://?api_token=your-token' \
    --source-table 'graphql:httpRequestsAdaptiveGroups?dimensions=clientCountryName,edgeResponseStatus' \
    --dest-uri 'duckdb:///cloudflare.duckdb' \
    --dest-table 'main.http_requests' \
    --interval-start '2026-12-01' --interval-end '2026-12-08'
```

- **Aggregate datasets** (those with `dimensions`, such as `httpRequests1dGroups`, `httpRequestsAdaptiveGroups`, or `workersInvocationsAdaptive`) group by a time bucket plus any `dimensions` you add. The bucket is `date` for daily datasets, `datetimeHour` for hourly ones, and `datetimeHour` or `date` for adaptive ones. By default the table includes `count` and every `sum`, `avg`, and `uniq` metric. For datasets that only expose gauges, such as `r2StorageAdaptiveGroups`, it includes the `max` and `min` metrics instead. Choose metrics with `metrics=count,sum.edgeResponseBytes,avg.sampleInterval`, and use `sum.*` for a whole group. Dimensions become top-level columns. Metrics become `sum_<field>`, `avg_<field>`, and so on. The table is loaded with `delete+insert` on the time bucket, with a primary key of the zone or account tag plus the dimensions.
- **Event datasets** (such as `firewallEventsAdaptive`, `httpRequestsAdaptive`, or `dnsAnalyticsAdaptive`) return raw rows. By default they select every field, up to the dataset's field limit. Choose fields with `fields=datetime,action,clientIP,ruleId`. These tables are loaded with `delete+insert` on `datetime`.

Other parameters:

- `filter`: A JSON GraphQL filter, for example `filter={"requestSource":"eyeball","edgeResponseStatus_geq":500}`. Cloudflare counts filter fields against the dataset's field limit.
- `scope`: `zone` or `account`, for datasets that exist in both. The default is zone.
- `window`: The time span of each query, capped at the dataset's maximum.
- `limit`: Rows per query, capped at the dataset's page size.
- `lookback`: The time range to read when no interval is given. The default is 24 hours, or 7 days for daily datasets.

A query that hits the row limit is retried with a narrower time window. Windows widen again once results get sparse, so busy zones with millions of firewall events per hour load completely. If even the smallest window (one second, or one day for daily datasets) still hits the limit, the run fails instead of loading partial data; raise `limit` or narrow it with `filter`. An interval that starts before the dataset's retention limit is rejected, so a reload can't delete history Cloudflare no longer has. Without an interval, the default lookback is cut to the retention limit.

### Custom queries

The `graphql` table runs your own query. Pass it URL-encoded on the table name with `query=`, or put it in a file and pass `query_file=`:

```graphql
query ($zoneTag: string!, $start: Time!, $end: Time!, $limit: uint64!) {
  viewer {
    zones(filter: { zoneTag: $zoneTag }) {
      series: httpRequestsAdaptiveGroups(
        limit: $limit
        filter: { datetime_geq: $start, datetime_lt: $end }
      ) {
        count
        dimensions { datetimeHour clientCountryName }
        sum { edgeResponseBytes }
      }
    }
  }
}
```

```sh
--source-table 'graphql?query_file=./http_by_country.graphql&window=6h'
```

ingestr fills in the variables your query declares:

- `$zoneTag` runs the query once per zone in scope.
- `$accountTag` runs the query once per account.
- `$start`/`$end` (RFC 3339) and `$startDate`/`$endDate` (dates) cover the run interval in `window`-sized steps. Without an interval, they cover the `lookback` period (default 24 hours).
- `$limit` is the `limit` parameter (default 10,000). When `$limit` and a time range are both declared, a full page splits the window.

Add more variables with `variables={"host":"example.com"}`. Each element of every list under `viewer.zones[]` or `viewer.accounts[]` becomes a row. Nested objects are flattened to `parent_child` columns, so `dimensions { date }` becomes `dimensions_date`. Rows also get the `zoneTag` or `accountTag` they were read for. When a query has several lists, a `dataset` column holds the alias each row came from. Timed queries load with `append` by default. Set `--incremental-strategy`, `--primary-key`, and `--incremental-key` to fit your query.

## Query endpoints

Two read-only `POST` query endpoints are also available as tables:

- `d1_query?sql=<SELECT ...>&params=[...]&database_id=<uuid>` runs SQL against D1. Without `database_id`, it runs against every database. Only a single `SELECT`, `WITH`, `PRAGMA`, `EXPLAIN`, or `VALUES` statement is accepted, and statements containing write keywords (`INSERT`, `UPDATE`, `DELETE`, `DROP`, and so on) are rejected.
- `workers_observability_query?view=events&parameters=<json>` runs a [Workers Observability](https://developers.cloudflare.com/workers/observability/) telemetry query over the run interval. The default is the last 24 hours. Events are paginated automatically and merged on their event ID.

## Notes

- Rate limits: REST requests are capped at about 3.2 per second, 80% of Cloudflare's 1,200 requests per 5 minutes. GraphQL requests are capped at about 0.8 per second, 80% of 300 queries per 5 minutes. Requests that get a 429 or 5xx are retried with backoff.
- Some endpoints depend on your plan or entitlements, such as Logpull, Bot Management, or Magic Transit. Without the entitlement, Cloudflare returns an error for that table.
- When a child resource disappears between listing its parent and reading it (404), it is skipped.
- When a table fans out over several parents or documented values (for example, every Logpush dataset), parents that reject the request with a 4xx error, such as Cloudflare-managed rulesets or datasets a product doesn't support, are skipped. The table fails only if every one of them is rejected.
- Account-owned tokens can't read `/user/...` endpoints. Use a user token for `user_*` tables.
- A few `GET` routes change state, such as browser DevTools target activate and close. Those, and internal health probes, are left out of the catalog.
