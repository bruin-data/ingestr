//go:build integration

package trino

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/testutil/trinotest"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
)

const (
	hiveCatalogProperties = `connector.name=hive
hive.metastore.uri=thrift://hadoop-master:9083
fs.hadoop.enabled=true
hive.config.resources=/etc/trino/hdfs-site.xml
hive.metastore-cache-ttl=0s
hive.single-statement-writes=false
`
	hdfsSiteXML = `<?xml version="1.0" encoding="UTF-8"?>
<configuration>
  <property>
    <name>fs.defaultFS</name>
    <value>hdfs://hadoop-master:9000</value>
  </property>
  <property>
    <name>dfs.client.use.datanode.hostname</name>
    <value>true</value>
  </property>
  <property>
    <name>dfs.datanode.use.datanode.hostname</name>
    <value>true</value>
  </property>
  <property>
    <name>dfs.replication</name>
    <value>1</value>
  </property>
  <property>
    <name>dfs.client.read.shortcircuit</name>
    <value>false</value>
  </property>
</configuration>
`
)

type hiveTransactionTestRow struct {
	id          int64
	value       string
	partitionID int64
}

func TestDeleteInsertStrategyHiveTransaction(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Trino integration test in short mode")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)

	testNetwork, err := network.New(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = testNetwork.Remove(context.Background()) })

	hadoop, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "ghcr.io/trinodb/testing/hive3.1:129",
			// Trino talks directly to the metastore and HDFS, not HiveServer2.
			Cmd:          []string{"bash", "-ec", "rm /etc/supervisord.d/hive-server2.conf; exec /root/entrypoint.sh"},
			Hostname:     "hadoop-master",
			Env:          map[string]string{"TZ": "UTC", "JAVA_TOOL_OPTIONS": "-XX:TieredStopAtLevel=1"},
			ExposedPorts: []string{"9083/tcp"},
			Networks:     []string{testNetwork.Name},
			NetworkAliases: map[string][]string{
				testNetwork.Name: {"hadoop-master"},
			},
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = hadoop.Terminate(context.Background(), testcontainers.StopTimeout(0)) })

	trinoContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "trinodb/trino:483",
			Cmd:          trinotest.Command("hive"),
			Env:          map[string]string{"TZ": "America/New_York", "JAVA_TOOL_OPTIONS": trinotest.JavaOptions},
			ExposedPorts: []string{"8080/tcp"},
			Networks:     []string{testNetwork.Name},
			Files: []testcontainers.ContainerFile{
				{
					// The server ignores the client's time zone.
					Reader:            strings.NewReader(trinotest.Config + "sql.forced-session-time-zone=America/New_York\n"),
					ContainerFilePath: "/etc/trino/config.properties",
					FileMode:          0o644,
				},
				{
					Reader:            strings.NewReader(hiveCatalogProperties),
					ContainerFilePath: "/etc/trino/catalog/hive.properties",
					FileMode:          0o644,
				},
				{
					Reader:            strings.NewReader(hiveCatalogProperties + "hive.timestamp-precision=NANOSECONDS\n"),
					ContainerFilePath: "/etc/trino/catalog/hive_ns.properties",
					FileMode:          0o644,
				},
				{
					Reader:            strings.NewReader(hdfsSiteXML),
					ContainerFilePath: "/etc/trino/hdfs-site.xml",
					FileMode:          0o644,
				},
			},
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = trinoContainer.Terminate(context.Background(), testcontainers.StopTimeout(0)) })
	// Boot both JVMs while this test is queued behind the other parallel tests.
	t.Parallel()
	require.NoError(t, wait.ForLog("======== SERVER STARTED ========").WithStartupTimeout(2*time.Minute).WaitUntilReady(ctx, trinoContainer))
	require.NoError(t, wait.ForListeningPort("9083/tcp").SkipInternalCheck().WithStartupTimeout(2*time.Minute).WaitUntilReady(ctx, hadoop))

	host, err := trinoContainer.Host(ctx)
	require.NoError(t, err)
	port, err := trinoContainer.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)

	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(ctx, fmt.Sprintf("trino://test@%s:%s/hive/ingestr_it", host, port.Port())))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	require.True(t, dest.SupportsDeleteInsertStrategy())
	require.NoError(t, dest.Exec(ctx, "CREATE SCHEMA hive.ingestr_it"))
	t.Run("transactions", func(t *testing.T) {
		t.Parallel()
		statements := []string{
			"CREATE TABLE hive.ingestr_it.target (id BIGINT, value VARCHAR, partition_id BIGINT) WITH (format = 'ORC', partitioned_by = ARRAY['partition_id'])",
			"INSERT INTO hive.ingestr_it.target VALUES (1, 'keep', 1), (2, 'old', 2)",
			"CREATE TABLE hive.ingestr_it.stage_bad (id BIGINT, value ARRAY(VARCHAR), partition_id BIGINT) WITH (format = 'ORC')",
			"INSERT INTO hive.ingestr_it.stage_bad VALUES (20, ARRAY['invalid'], 2)",
		}
		for _, statement := range statements {
			require.NoError(t, dest.Exec(ctx, statement))
		}

		// A non-transactional Hive table can only delete complete partitions.
		opts := destination.DeleteInsertOptions{
			StagingTable:   "hive.ingestr_it.stage_bad",
			TargetTable:    "hive.ingestr_it.target",
			IncrementalKey: "partition_id",
			IntervalStart:  int64(2),
			IntervalEnd:    int64(2),
			Columns:        []string{"id", "value", "partition_id"},
			PrimaryKeys:    []string{"id"},
		}
		err := dest.DeleteInsertTable(ctx, opts)
		require.ErrorContains(t, err, "failed to insert records")
		require.ErrorContains(t, err, "mismatched column types")
		require.Equal(t, []hiveTransactionTestRow{
			{id: 1, value: "keep", partitionID: 1},
			{id: 2, value: "old", partitionID: 2},
		}, readHiveTransactionTestRows(t, ctx, dest))

		require.NoError(t, dest.Exec(ctx, "CREATE TABLE hive.ingestr_it.stage_good (id BIGINT, value VARCHAR, partition_id BIGINT) WITH (format = 'ORC')"))
		require.NoError(t, dest.Exec(ctx, "INSERT INTO hive.ingestr_it.stage_good VALUES (20, 'new', 2)"))
		opts.StagingTable = "hive.ingestr_it.stage_good"
		require.NoError(t, dest.DeleteInsertTable(ctx, opts))
		require.Equal(t, []hiveTransactionTestRow{
			{id: 1, value: "keep", partitionID: 1},
			{id: 20, value: "new", partitionID: 2},
		}, readHiveTransactionTestRows(t, ctx, dest))

		t.Run("depends on the table", func(t *testing.T) {
			for _, statement := range []string{
				"CREATE TABLE hive.ingestr_it.plain (id BIGINT, value VARCHAR, partition_id BIGINT) WITH (format = 'ORC')",
				"CREATE TABLE hive.ingestr_it.acid (id BIGINT, value VARCHAR, partition_id BIGINT) WITH (format = 'ORC', transactional = true)",
				"INSERT INTO hive.ingestr_it.acid VALUES (1, 'keep', 1), (2, 'old', 2), (3, 'keep', 3)",
			} {
				require.NoError(t, dest.Exec(ctx, statement))
			}
			check := func(table string) error {
				return dest.CheckDeleteInsert(ctx, destination.DeleteInsertCheckOptions{TargetTable: "ingestr_it." + table, IncrementalKey: "partition_id"})
			}
			require.NoError(t, check("target"))
			require.NoError(t, check("acid"))
			require.ErrorContains(t, check("plain"), "nothing was changed")

			acid := opts
			acid.TargetTable = "hive.ingestr_it.acid"
			require.NoError(t, dest.DeleteInsertTable(ctx, acid))
			require.Equal(t, []hiveTransactionTestRow{
				{id: 1, value: "keep", partitionID: 1}, {id: 20, value: "new", partitionID: 2}, {id: 3, value: "keep", partitionID: 3},
			}, readHiveTransactionTestTableRows(t, ctx, dest, "acid"))
		})
	})

	t.Run("replace partitioned table", func(t *testing.T) {
		t.Parallel()
		columns := &schema.TableSchema{Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64}, {Name: "value", DataType: schema.TypeString}, {Name: "partition_id", DataType: schema.TypeInt64},
		}}
		require.NoError(t, dest.Exec(ctx, "CREATE TABLE hive.ingestr_it.replace_partitioned (id BIGINT, value VARCHAR, partition_id BIGINT) WITH (format = 'ORC', partitioned_by = ARRAY['partition_id'])"))
		require.NoError(t, dest.Exec(ctx, "INSERT INTO hive.ingestr_it.replace_partitioned VALUES (9, 'old', 1), (9, 'old', 9)"))
		require.NoError(t, dest.PrepareTable(ctx, destination.PrepareOptions{Table: "_bruin_staging.replace_partitioned", Schema: columns}))
		require.NoError(t, dest.Exec(ctx, "INSERT INTO hive._bruin_staging.replace_partitioned VALUES (1, 'first', 1), (2, 'second', 2)"))
		// A run killed between renames leaves only its backup.
		require.NoError(t, dest.Exec(ctx, "ALTER TABLE hive.ingestr_it.replace_partitioned RENAME TO hive.ingestr_it.replace_partitioned__ingestr_backup"))
		restored, err := dest.GetTableSchema(ctx, "ingestr_it.replace_partitioned")
		require.NoError(t, err)
		require.NotNil(t, restored)
		require.NoError(t, dest.SwapTable(ctx, destination.SwapOptions{StagingTable: "_bruin_staging.replace_partitioned", TargetTable: "ingestr_it.replace_partitioned", Schema: columns}))
		require.Equal(t, []hiveTransactionTestRow{{1, "first", 1}, {2, "second", 2}}, readHiveTransactionTestTableRows(t, ctx, dest, "replace_partitioned"))
		var ddl string
		require.NoError(t, dest.db.QueryRowContext(ctx, "SHOW CREATE TABLE hive.ingestr_it.replace_partitioned").Scan(&ddl))
		require.Contains(t, ddl, "partitioned_by = ARRAY['partition_id']")
	})
	testHiveTypes(ctx, t, dest)
}

func readHiveTransactionTestRows(t *testing.T, ctx context.Context, dest *TrinoDestination) []hiveTransactionTestRow {
	return readHiveTransactionTestTableRows(t, ctx, dest, "target")
}

func readHiveTransactionTestTableRows(t *testing.T, ctx context.Context, dest *TrinoDestination, table string) []hiveTransactionTestRow {
	t.Helper()

	rows, err := dest.db.QueryContext(ctx, fmt.Sprintf("SELECT id, value, partition_id FROM hive.ingestr_it.%s ORDER BY partition_id", quoteIdentifier(table)))
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()

	var result []hiveTransactionTestRow
	for rows.Next() {
		var row hiveTransactionTestRow
		require.NoError(t, rows.Scan(&row.id, &row.value, &row.partitionID))
		result = append(result, row)
	}
	require.NoError(t, rows.Err())
	return result
}
