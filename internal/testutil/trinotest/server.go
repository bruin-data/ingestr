//go:build integration

package trinotest

import "strings"

// Short-lived coordinators don't need the JVM to optimize for peak throughput.
const JavaOptions = "-Xmx2g -XX:TieredStopAtLevel=1"

// Keep partitioned joins parallel without retaining thousands of query plans.
const Config = `coordinator=true
node-scheduler.include-coordinator=true
discovery.uri=http://localhost:8080
task.concurrency=2
query.min-hash-partition-count=1
query.min-hash-partition-count-for-write=1
query.min-expire-age=5s
query.max-history=50
`

// Keep the memory catalog but skip the image's unused sample catalogs.
func Command(plugins ...string) []string {
	plugins = append(plugins, "geospatial", "memory")
	return []string{"bash", "-ec", `mkdir /tmp/plugins
rm /etc/trino/catalog/{jmx,tpch,tpcds}.properties
ln -s /usr/lib/trino/plugin/{` + strings.Join(plugins, ",") + `} /tmp/plugins/
exec /usr/lib/trino/bin/run-trino -Dplugin.dir=/tmp/plugins`}
}
