#!/usr/bin/env bash
# Runs `ingestr ingest` for the jira worklogs/boards/sprints/issues tables against the mock server into DuckDB.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
ADDR="${ADDR:-127.0.0.1:8089}"
DB="${DB:-/tmp/ingestr_jira_mock.duckdb}"
INGESTR="${INGESTR:-$ROOT/bin/ingestr}"
THROTTLE_EVERY="${THROTTLE_EVERY:-0}"
SOURCE_URI="jira://mock?email=bot%40example.com&api_token=mock-token&base_url=http%3A%2F%2F${ADDR/:/%3A}"

cd "$ROOT"
[ -x "$INGESTR" ] || make build
rm -f "$DB"

go build -o /tmp/jiramock ./tests/jiramock
MOCK_PID=""
start_mock() {
  [ -n "$MOCK_PID" ] && kill "$MOCK_PID" && wait "$MOCK_PID" 2>/dev/null || true
  /tmp/jiramock -addr "$ADDR" -throttle-every "$THROTTLE_EVERY" "$@" >>/tmp/jiramock.log 2>&1 &
  MOCK_PID=$!
  sleep 0.5
  kill -0 "$MOCK_PID" 2>/dev/null || { echo "mock server failed to start, see /tmp/jiramock.log" >&2; exit 1; }
  until curl -sf -u bot@example.com:mock-token "http://$ADDR/rest/api/3/myself" >/dev/null; do sleep 0.2; done
}
trap '[ -n "$MOCK_PID" ] && kill $MOCK_PID 2>/dev/null || true' EXIT
: >/tmp/jiramock.log

ingest() {
  "$INGESTR" ingest --source-uri "$SOURCE_URI" --dest-uri "duckdb:///$DB" --yes --progress log "$@"
}

# Load all worklogs before 10000-10004 are deleted, then pick up the deletions incrementally.
start_mock -no-deletes
ingest --source-table worklogs --dest-table main.worklogs
start_mock
ingest --source-table worklogs --dest-table main.worklogs --interval-start 2026-03-31 --interval-end 2026-04-02
ingest --source-table boards --dest-table main.boards
ingest --source-table sprints --dest-table main.sprints
ingest --source-table issues --dest-table main.issues
# Re-run a window to check merge idempotency.
ingest --source-table worklogs --dest-table main.worklogs --interval-start 2026-02-01 --interval-end 2026-02-02

echo "Loaded into $DB"
