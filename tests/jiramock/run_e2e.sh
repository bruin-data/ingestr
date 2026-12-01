#!/usr/bin/env bash
# Runs `ingestr ingest` for the jira worklogs/boards/sprints/issues tables against the mock server into DuckDB.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
ADDR="${ADDR:-127.0.0.1:8089}"
THROTTLE_EVERY="${THROTTLE_EVERY:-0}"
SOURCE_URI="jira://mock?email=bot%40example.com&api_token=mock-token&base_url=http%3A%2F%2F${ADDR/:/%3A}"
# Private work dir for the mock binary, its log and the database, so nothing goes through shared /tmp paths.
WORK="$(mktemp -d)"
DB="$WORK/jira.duckdb"
MOCK_LOG="$WORK/jiramock.log"

cd "$ROOT"
# Rebuild so the checks run against the current source, unless INGESTR names a binary explicitly.
if [ -z "${INGESTR:-}" ]; then
  make build
  INGESTR="$ROOT/bin/ingestr"
fi

go build -o "$WORK/jiramock" ./tests/jiramock
MOCK_PID=""
start_mock() {
  [ -n "$MOCK_PID" ] && kill "$MOCK_PID" && wait "$MOCK_PID" 2>/dev/null || true
  "$WORK/jiramock" -addr "$ADDR" -throttle-every "$THROTTLE_EVERY" "$@" >>"$MOCK_LOG" 2>&1 &
  MOCK_PID=$!
  sleep 0.5
  kill -0 "$MOCK_PID" 2>/dev/null || { echo "mock server failed to start, see $MOCK_LOG" >&2; exit 1; }
  until curl -s -o /dev/null "http://$ADDR/"; do sleep 0.2; done
}
trap '[ -n "$MOCK_PID" ] && kill $MOCK_PID 2>/dev/null || true' EXIT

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

# Assert the loaded data. Each query returns one CSV line compared with the expected value.
DUCKDB_BIN="${DUCKDB_BIN:-duckdb}"
command -v "$DUCKDB_BIN" >/dev/null || { echo "duckdb CLI not found; install it or set DUCKDB_BIN" >&2; exit 1; }
FAILED=0
check() {
  local got
  got="$("$DUCKDB_BIN" -csv -noheader "$DB" -c "$2")"
  if [ "$got" = "$3" ]; then
    echo "ok   $1"
  else
    echo "FAIL $1: got '$got', want '$3'" >&2
    FAILED=1
  fi
}

check "worklogs: rows, distinct ids, deleted" \
  "select count(*), count(distinct id), count(*) filter (where is_deleted) from main.worklogs" "2300,2300,5"
check "worklogs: deleted rows are tombstones" \
  "select count(*) from main.worklogs where is_deleted and deleted_at = updated and author is null and id between '10000' and '10004'" "5"
check "worklogs: live rows keep details" \
  "select count(*) from main.worklogs where not is_deleted and deleted_at is null and time_spent_seconds = 3600 and issue_id is not null" "2295"
check "worklogs: column types" \
  "select string_agg(column_name || ':' || data_type, ' ' order by column_name) from information_schema.columns where table_name = 'worklogs' and column_name in ('created','deleted_at','is_deleted','started','time_spent_seconds','updated')" \
  "created:TIMESTAMP WITH TIME ZONE deleted_at:TIMESTAMP WITH TIME ZONE is_deleted:BOOLEAN started:TIMESTAMP WITH TIME ZONE time_spent_seconds:BIGINT updated:TIMESTAMP WITH TIME ZONE"
check "boards: rows by type" \
  "select string_agg(type, ' ' order by id) from main.boards" "scrum scrum kanban simple"
check "sprints: rows, distinct ids, states" \
  "select count(*), count(distinct id), count(*) filter (where state = 'closed'), count(*) filter (where state = 'active'), count(*) filter (where state = 'future') from main.sprints" "61,61,59,1,1"
check "sprints: dates are UTC timestamps" \
  "select data_type from information_schema.columns where table_name = 'sprints' and column_name = 'start_date'" "TIMESTAMP WITH TIME ZONE"
check "issues: epic_key and sprints links" \
  "select string_agg(key || '=' || coalesce(epic_key, '-') || '/' || coalesce(sprints->>'\$[0].name', '-'), ' ' order by key) from main.issues" \
  "ENG-1=-/- ENG-2=ENG-1/ENG Sprint 60 ENG-3=ENG-1/ENG Sprint 60 ENG-4=ENG-1/ENG Sprint 60"

[ "$FAILED" = 0 ] || { echo "assertions failed; database and mock log left in $WORK" >&2; exit 1; }
echo "All assertions passed; database and mock log in $WORK"
