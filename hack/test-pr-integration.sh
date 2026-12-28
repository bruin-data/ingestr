#!/usr/bin/env bash
set -euo pipefail

export SF_DISABLE_MINICORE=true INGESTR_QUIET_PROGRESS=1
suite=$1
flags=(-tags integration -p 4 -parallel 8 -timeout 20m)

# Keep each package on one runner so its tests share containers. The two
# longest connector suites each get a runner of their own.
case "$suite" in
  trino|clickhouse)
    exec go test "${flags[@]}" -v "./pkg/destination/$suite" "./pkg/source/$suite"
    ;;
  packages)
    packages=$(go list -tags integration ./pkg/... | grep -Ev '/(source|destination)/(trino|clickhouse)$')
    exec go test "${flags[@]}" $packages
    ;;
esac

# TestMain starts the requested shared databases. Match top-level test names
# only; the catch-all below ensures new tests run without editing the matrix.
declare -A tests=(
  [postgres]='PostgresCDC'
  [mssql]='MSSQL|AzureSQL'
  [mysql]='MySQL|Vitess|PlanetScale'
  [streaming]='RabbitMQ|MQTT|NATS|Redis|Pulsar|Kafka|SQS|Kinesis|PubSub'
  [services]='Cassandra|DynamoDB|Elasticsearch|CrateDB|CouchDB|MongoDB|Spanner|CSVToAzureBlob'
  [destinations]='Destinations_|ChessSource_'
  [starrocks]='StarRocks|Iceberg|Trino'
)
case "$suite" in
  postgres) export INTEGRATION_BACKENDS=postgres,mysql,starrocks ;;
  mssql) export INTEGRATION_BACKENDS=postgres,mysql,mssql ;;
  mysql) export INTEGRATION_BACKENDS=postgres,mysql ;;
  streaming) export INTEGRATION_BACKENDS=postgres,rabbitmq,mqtt ;;
  services) export INTEGRATION_BACKENDS=postgres,mongodb,cassandra,dynamodb,elasticsearch,cratedb ;;
  destinations) export INTEGRATION_BACKENDS=postgres,clickhouse,mysql,mssql,oracle,cratedb,maxcompute,mongodb,starrocks,minio ;;
  starrocks) export INTEGRATION_BACKENDS=postgres,starrocks,minio ;;
  other)
    export INTEGRATION_BACKENDS=postgres,mysql,mssql,oracle,clickhouse,minio
    IFS='|'
    exec go test "${flags[@]}" -v -skip "^Test(${tests[*]})" ./tests/integration/...
    ;;
  *) echo "Unknown integration suite: $suite" >&2; exit 1 ;;
esac
exec go test "${flags[@]}" -v -run "^Test(${tests[$suite]})" ./tests/integration/...
