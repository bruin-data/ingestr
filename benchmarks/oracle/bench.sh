#!/bin/bash
# Oracle -> Oracle replace benchmark between two local containers.
#
#   docker run -d --name ora-bench-src -p 1531:1521 -e ORACLE_PASSWORD=oracle -e APP_USER=bench -e APP_USER_PASSWORD=bench gvenzl/oracle-free:23-slim
#   docker run -d --name ora-bench-dst -p 1532:1521 -e ORACLE_PASSWORD=oracle -e APP_USER=bench -e APP_USER_PASSWORD=bench gvenzl/oracle-free:23-slim
#   docker cp benchmarks/oracle/seed.sql ora-bench-src:/tmp/seed.sql
#   docker exec ora-bench-src sqlplus -s bench/bench@localhost:1521/FREEPDB1 @/tmp/seed.sql
#   for c in ora-bench-src ora-bench-dst; do docker cp benchmarks/oracle/tune.sql $c:/tmp/tune.sql; docker exec $c sqlplus -s / as sysdba @/tmp/tune.sql; done
#
# usage: benchmarks/oracle/bench.sh [BENCH_100K|BENCH_1M] [runs] [extra ingestr args...]
set -euo pipefail
cd "$(dirname "$0")/../.."
TABLE=${1:-BENCH_100K}
RUNS=${2:-3}
shift $(( $# < 2 ? $# : 2 ))
SRC=${ORA_SRC_URI:-"oracle://bench:bench@localhost:1531/FREEPDB1"}
DST=${ORA_DST_URI:-"oracle://bench:bench@localhost:1532/FREEPDB1"}
LOG=${ORA_BENCH_LOG:-/tmp/orabench.log}
for i in $(seq 1 "$RUNS"); do
  start=$(python3 -c 'import time;print(time.time())')
  if ! "${INGESTR_BIN:-./bin/ingestr}" ingest --source-uri="$SRC" --source-table="BENCH.$TABLE" \
      --dest-uri="$DST" --dest-table="BENCH.DEST_$TABLE" --yes --progress log "$@" >"$LOG" 2>&1; then
    echo "run $i: FAILED"; tail -20 "$LOG"; exit 1
  fi
  end=$(python3 -c 'import time;print(time.time())')
  python3 -c "print('run $i: %.3fs' % ($end-$start))"
done
