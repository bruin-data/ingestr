# Jira mock server

A small HTTP server that serves a fixed Jira Cloud dataset with the request and response shapes from
Atlassian's published docs for the endpoints the `jira` source reads for `worklogs`, `boards`, `sprints`
and `issues`. It is only for local testing; it has not been compared with a live Jira site.

```bash
go run ./tests/jiramock -addr 127.0.0.1:8089   # serve
go run ./tests/jiramock -throttle-every 7       # every 7th request gets 429 + Retry-After: 1
go run ./tests/jiramock -no-deletes            # dataset before worklogs 10000-10004 were deleted

ingestr ingest \
  --source-uri 'jira://mock?email=bot%40example.com&api_token=mock-token&base_url=http%3A%2F%2F127.0.0.1%3A8089' \
  --source-table worklogs --dest-uri duckdb:///jira.duckdb --dest-table main.worklogs
```

`run_e2e.sh` rebuilds ingestr (or uses `INGESTR=/path/to/ingestr`), loads every table into a DuckDB file in a fresh
`mktemp -d` directory (including an incremental
run that picks up deleted worklogs and a re-run of an earlier window), then asserts row counts, distinct IDs,
tombstones, column types and the issue sprint/epic links. It needs the `duckdb` CLI (or `DUCKDB_BIN=/path/to/duckdb`)
and leaves the database and mock log in that directory for inspection.

Dataset:

- 2,300 worklogs, one per hour from 2026-01-01 (more than two `/worklog/updated` pages of 1,000); worklogs
  10000-10004 are deleted on 2026-04-01.
- 4 boards: two scrum, one kanban, one simple board without sprints (returns 400 for sprints).
- 61 sprints: 60 on board 1 (two Agile pages of 50) and one on board 2, plus sprint 60 shared by both boards.
- 4 issues with a Sprint custom field, an epic and both epic link styles (Epic Link field and parent).
