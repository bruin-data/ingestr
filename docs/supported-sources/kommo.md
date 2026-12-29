# Kommo

[Kommo](https://www.kommo.com/) (formerly amoCRM) is a CRM built around messaging and sales pipelines.

ingestr supports Kommo as a source.

## URI format

The URI format for Kommo is as follows:

```plaintext
kommo://?subdomain=<subdomain>&api_token=<long_lived_token>
```

URI parameters:

- `subdomain`: the part of your account address before `.kommo.com`. For `https://acme.kommo.com`, it is `acme`.
- `api_token`: a long-lived token of a private integration.

## Setting up a Kommo integration

1. Sign in to Kommo as an administrator and create a [private integration](https://developers.kommo.com/docs/private-integration).
2. Open the **Keys and scopes** tab of the integration and click **Generate long-lived token**.
3. Choose an expiration date and copy the token. Kommo shows it only once.

The token has the rights of the administrator who created it, so store it as you would a password.

## Examples

```bash
# Load every lead into DuckDB
ingestr ingest \
  --source-uri 'kommo://?subdomain=acme&api_token=eyJ0...' \
  --source-table 'leads' \
  --dest-uri duckdb:///kommo.duckdb \
  --dest-table 'kommo.leads'

# Load the leads that changed since a date
ingestr ingest \
  --source-uri 'kommo://?subdomain=acme&api_token=eyJ0...' \
  --source-table 'leads' \
  --interval-start '2026-01-01' \
  --dest-uri duckdb:///kommo.duckdb \
  --dest-table 'kommo.leads'

# Load only the history of stage changes
ingestr ingest \
  --source-uri 'kommo://?subdomain=acme&api_token=eyJ0...' \
  --source-table 'events?type=lead_status_changed' \
  --dest-uri duckdb:///kommo.duckdb \
  --dest-table 'kommo.lead_stage_changes'
```

## Tables

Kommo source allows ingesting the following resources into separate tables:

| Table | PK | Inc Key | Inc Strategy | Details |
| --- | --- | --- | --- | --- |
| `leads` | id | updated_at | merge | Leads with their contacts, company, tags, source and loss reason. |
| `deleted_leads` | id | updated_at | merge | Deleted leads that can still be restored. Only `id`, `is_deleted` and `updated_at`. |
| `contacts` | id | updated_at | merge | Contacts with their leads and company. |
| `companies` | id | updated_at | merge | Companies with their leads and contacts. |
| `tasks` | id | updated_at | merge | Tasks, open and completed. |
| `events` | id | created_at | merge | The activity log of the account, such as stage changes and messages. |
| `pipelines` | id | - | replace | Sales pipelines, with their stages in `_embedded`. |
| `users` | id | - | replace | Users of the account, with their roles and groups. |
| `custom_fields` | entity_type, id | - | replace | Definitions of the custom fields of leads, contacts and companies. |

Use the table name as the `--source-table` parameter.

### Filtering events

An account can have hundreds of thousands of events. To load only some of them, pass one or more [event types](https://developers.kommo.com/reference/events-types), separated by commas:

```plaintext
events?type=lead_added,lead_status_changed
```

## Notes

- Kommo sends dates as Unix timestamps. ingestr loads `created_at`, `updated_at`, `closed_at`, `closest_task_at` and `complete_till` as timestamps in UTC.
- Nested fields, such as `custom_fields_values` and `_embedded`, are loaded as JSON.
- `leads` never returns deleted leads. To exclude them from a table loaded earlier, join it with `deleted_leads`. For contacts and companies, use the `contact_deleted` and `company_deleted` events.
