# Jira

[Jira](https://www.atlassian.com/software/jira) is a proprietary issue tracking product developed by Atlassian that allows bug tracking and agile project management.

ingestr supports Jira as a source through [Jira's REST API v3](https://developer.atlassian.com/cloud/jira/platform/rest/v3/).

## URI format

The URI format for Jira is:

```plaintext
jira://your-domain.atlassian.net?email=<email>&api_token=<api_token>
```

URI parameters:
- `email`: the email address used for authentication with the Jira API
- `api_token`: the API token for authentication (required for Jira Cloud)
- `cloud_id` (optional): your Atlassian site's cloud ID. Only needed for service accounts, and ingestr detects it automatically when it's not set
- `base_url` (optional): a URL that replaces `https://<domain>`, e.g. to reach Jira through a proxy or to point ingestr at a mock server for testing. Use `https` for anything other than a local test server: over plain `http` your email and API token are sent unencrypted

## Example usage

Assuming your Jira domain is `company.atlassian.net`, email is `user@company.com`, and API token is `ATATT3xFfGF0...`, you can ingest issues into DuckDB using:

```bash
ingestr ingest \
  --source-uri 'jira://company.atlassian.net?email=user@company.com&api_token=ATATT3xFfGF0...' \
  --source-table 'issues' \
  --dest-uri duckdb:///jira.duckdb \
  --dest-table 'dest.issues'
```

## Authentication

To connect to Jira, you need:

1. **Email**: Your Atlassian account email
2. **API Token**: Create one from your [Atlassian Account Settings](https://id.atlassian.com/manage-profile/security/api-tokens)

### Service accounts

Service accounts are the recommended way to connect for data fetching. Create one in [Atlassian Administration](https://admin.atlassian.com) under **Directory → Service accounts**, give it the **User** role on Jira, and create an API token for it with the `read:jira-work` and `read:jira-user` scopes. The `events`, `issue_custom_field_contexts` and `issue_custom_field_options` tables also need the `manage:jira-configuration` scope and the Jira Administration role. The `boards` and `sprints` tables read the Jira Software API and need the `read:board-scope:jira-software`, `read:project:jira` and `read:sprint:jira-software` scopes. Then use the service account's email and token in the URI as usual:

```plaintext
jira://company.atlassian.net?email=<service-account-email>&api_token=<api_token>
```

ingestr detects your site's cloud ID automatically. If that fails, set it explicitly with `cloud_id`. You can find it by opening `https://company.atlassian.net/_edge/tenant_info` in your browser.

## Tables

Jira source allows ingesting the following tables:

| Table | PK | Inc Key | Inc Strategy | Details |
| ----- | -- | ------- | ------------ | ------- |
| `projects` | id | - | replace | Fetches all projects from your Jira instance. |
| `issues` | id | fields.updated | merge | Fetches all issues with support for incremental loading based on updated timestamp. |
| `users` | accountId | - | replace | Fetches users from your Jira instance. |
| `issue_types` | id | - | replace | Fetches all issue types configured in your Jira instance. |
| `statuses` | id | - | replace | Fetches all workflow statuses from your Jira instance. |
| `priorities` | id | - | replace | Fetches all issue priorities from your Jira instance. |
| `resolutions` | id | - | replace | Fetches all issue resolutions from your Jira instance. |
| `project_versions` | id | - | replace | Fetches versions for each project. |
| `project_components` | id | - | replace | Fetches components for each project. |
| `issue_changelogs` | id | - | replace | Fetches changelog entries for all issues across all projects. |
| `worklogs` | id | updated | merge | Fetches time tracking entries for all issues, including who logged the time, when the work started and how long it took. Deleted worklogs are kept as rows with `is_deleted = true` and `deleted_at` set. |
| `boards` | id | - | replace | Fetches all Scrum, Kanban and team-managed boards the account can see, with the project each board belongs to. |
| `sprints` | id | - | replace | Fetches future, active and closed sprints of every board, with their goal and start, end and complete dates. |

Use these as the `--source-table` parameter in the `ingestr ingest` command.

## Filtering archived projects

`projects`, `project_versions` and `project_components` can be suffixed with `:skip_archived` to filter out archived projects.

For instance:
```bash
ingestr ingest \
  --source-uri 'jira://company.atlassian.net?email=user@company.com&api_token=ATATT3xFfGF0...' \
  --source-table 'project_versions:skip_archived' \
  --dest-uri duckdb:///jira.duckdb \
  --dest-table 'dest.live_project_versions'
```

Will only load versions of non-archived projects.

## Sprints and epics on issues

Each row of the `issues` table also has two columns that link it to sprints and epics, no matter which custom field IDs your site uses:

- `sprints`: every sprint the issue has been part of, including the sprint ID, name, state, board and dates. Join it to the `sprints` table on the sprint ID.
- `epic_key`: the key of the issue's epic, taken from the Epic Link field or from the parent issue when the parent is an epic. It's empty on epics and on subtasks: to find a subtask's epic, use the `epic_key` of its parent issue (`fields_parent`).

If you already load `issues` incrementally, these columns are only filled in for issues updated after you upgrade. Run `issues` once with `--full-refresh` to fill them in for every issue.

## Worklogs

The `worklogs` table holds the time logged on issues. Join it to `issues` on `issue_id` to sum the time spent per issue, epic or sprint.

When a worklog is deleted in Jira, ingestr keeps its row, sets `is_deleted` to `true` and `deleted_at` to when it was deleted, and clears its other columns. Filter on `is_deleted = false` to only count time that's still logged.

Jira only lists worklogs that the account is allowed to see, and leaves out changes made in the last minute. Those show up on the next run.

## Incremental Loading

The `issues` and `worklogs` tables support incremental loading. With `--interval-start`, `issues` only fetches issues updated since that time, and `worklogs` only fetches worklogs created, updated or deleted since that time. Without it, both tables fetch everything.

> [!NOTE]
> Most tables use "replace" write disposition, meaning they will overwrite existing data on each run. The `issues` and `worklogs` tables use "merge" disposition, so rows from earlier runs are updated in place.