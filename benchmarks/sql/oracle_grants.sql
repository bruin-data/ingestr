-- Benchmark-only: other tools create their own schemas (Airbyte writes raw
-- records to AIRBYTE_INTERNAL), which needs DBA rights for the app user. The
-- containers only listen on 127.0.0.1 (docker-compose.yml).
-- Mounted into /container-entrypoint-initdb.d.
ALTER SESSION SET CONTAINER = FREEPDB1;
GRANT DBA TO bench_user;
EXIT
