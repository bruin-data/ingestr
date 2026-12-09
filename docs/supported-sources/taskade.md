# Taskade

[Taskade](https://www.taskade.com/) is an AI-native workspace where Taskade Genesis turns one prompt into a live, hosted app with AI agents and automations.

ingestr supports Taskade as a source.

## URI format

The URI format for Taskade is as follows:

```plaintext
taskade://?api_key=<personal_access_token>
```

URI parameters:

- `api_key`: a Taskade personal access token.

## Setting up a Taskade integration

1. In Taskade, open **Settings**, then **API**.
2. Create a personal access token and copy it into the `api_key` parameter of the URI.

ingestr reads every workspace, folder, project and task that the owner of the token can see.

## Examples

```bash
# Load every project into DuckDB
ingestr ingest \
  --source-uri 'taskade://?api_key=tskdp_123' \
  --source-table 'projects' \
  --dest-uri duckdb:///taskade.duckdb \
  --dest-table 'taskade.projects'

# Load every task of every project
ingestr ingest \
  --source-uri 'taskade://?api_key=tskdp_123' \
  --source-table 'tasks' \
  --dest-uri duckdb:///taskade.duckdb \
  --dest-table 'taskade.tasks'
```

## Tables

| Table | PK | Inc Key | Inc Strategy | Details |
| ----- | -- | ------- | ------------ | ------- |
| `workspaces` | id | - | replace | Workspaces of the token owner. |
| `folders` | id | - | replace | Folders of each workspace, with `workspaceId`. |
| `projects` | id | - | replace | Projects of each workspace and folder, with `workspaceId` and `folderId`. |
| `tasks` | projectId, id | - | replace | Tasks of each project, completed ones included, with `projectId`. `parentId` links a subtask to its parent. |

Use these as the `--source-table` parameter in the `ingestr ingest` command.

## Notes

- The Taskade API has no change timestamps, so each run reloads the whole table.
- Archived projects stay in the `projects` table, and their tasks stay in the `tasks` table. The API does not mark a project as archived.
- The `tasks` table reads the projects one by one, so it takes longer on an account with many projects.
