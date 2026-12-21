package clickhouse

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

type strategySQLConn struct {
	driver.Conn
	t            *testing.T
	statements   []string
	failExchange bool
	targetEngine string
}

func (c *strategySQLConn) Exec(_ context.Context, query string, _ ...any) error {
	c.statements = append(c.statements, strings.Join(strings.Fields(query), " "))
	if c.failExchange && strings.HasPrefix(query, "EXCHANGE TABLES") {
		return errors.New("exchange unavailable")
	}
	return nil
}

func (c *strategySQLConn) Query(_ context.Context, query string, args ...any) (driver.Rows, error) {
	require.Equal(c.t, "SELECT count(), anyIf(latest_fail_reason, latest_fail_reason != '') FROM system.mutations WHERE database = ? AND table = ? AND is_done = 0", query)
	require.Equal(c.t, []any{"warehouse", "order"}, args)
	c.statements = append(c.statements, "WAIT FOR MUTATIONS")
	return &completedMutationRows{}, nil
}

func (c *strategySQLConn) QueryRow(_ context.Context, query string, args ...any) driver.Row {
	require.Equal(c.t, "SELECT engine FROM system.tables WHERE database = ? AND name = ?", query)
	require.Equal(c.t, []any{"warehouse", "order"}, args)
	return &engineRow{engine: c.targetEngine}
}

type engineRow struct {
	driver.Row
	engine string
}

func (r *engineRow) Scan(dest ...any) error {
	*dest[0].(*string) = r.engine
	return nil
}

type completedMutationRows struct{ driver.Rows }

func (*completedMutationRows) Next() bool { return true }
func (*completedMutationRows) Scan(dest ...any) error {
	*dest[0].(*uint64) = 0
	*dest[1].(*string) = ""
	return nil
}
func (*completedMutationRows) Err() error   { return nil }
func (*completedMutationRows) Close() error { return nil }

func TestMergeExpectedSQL(t *testing.T) {
	c := &strategySQLConn{t: t}
	d := &ClickHouseDestination{conn: c, database: "warehouse"}
	require.NoError(t, d.MergeTable(t.Context(), destination.MergeOptions{
		TargetTable: "order", StagingTable: "landing.stage",
		Columns: []string{"tenant", "key`id", "value"}, PrimaryKeys: []string{"tenant", "key`id"},
	}))
	require.Equal(t, []string{
		"INSERT INTO `warehouse`.`order` (`tenant`, `key``id`, `value`) SELECT `tenant`, `key``id`, `value` FROM `landing`.`stage`",
		"OPTIMIZE TABLE `warehouse`.`order` FINAL",
	}, c.statements)
}

func TestSCD2ChangeConditions(t *testing.T) {
	require.Equal(t, "0", buildChangeConditionsClickHouse(nil, "target", "source"))
	require.Equal(t,
		"NOT (ifNull(target.`first` = source.`first`, 0) OR (target.`first` IS NULL AND source.`first` IS NULL)) OR NOT (ifNull(target.`second` = source.`second`, 0) OR (target.`second` IS NULL AND source.`second` IS NULL))",
		buildChangeConditionsClickHouse([]string{"first", "second"}, "target", "source"))
}

func TestSCD2ExpectedSQL(t *testing.T) {
	for _, incremental := range []bool{false, true} {
		name := "snapshot"
		if incremental {
			name = "incremental"
		}
		t.Run(name, func(t *testing.T) {
			c := &strategySQLConn{t: t}
			d := &ClickHouseDestination{conn: c, database: "warehouse"}
			opts := destination.SCD2Options{
				TargetTable: "order", StagingTable: "landing.stage",
				Columns:     []string{"tenant", "key`id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
				PrimaryKeys: []string{"tenant", "key`id"}, Timestamp: time.Date(2026, 2, 3, 4, 5, 6, 123456000, time.UTC),
			}
			if incremental {
				opts.IncrementalKey = "value"
			}
			require.NoError(t, d.SCD2Table(t.Context(), opts))
			want := []string{
				"ALTER TABLE `warehouse`.`order` UPDATE _scd_valid_to = toDateTime64('2026-02-03 04:05:06.123456', 6), _scd_is_current = 0 WHERE _scd_is_current = 1 AND (`tenant`, `key``id`) IN ( SELECT __ingestr_target.`tenant`, __ingestr_target.`key``id` FROM `warehouse`.`order` AS __ingestr_target INNER JOIN `landing`.`stage` AS __ingestr_source ON __ingestr_target.`tenant` = __ingestr_source.`tenant` AND __ingestr_target.`key``id` = __ingestr_source.`key``id` WHERE __ingestr_target._scd_is_current = 1 AND (NOT (ifNull(__ingestr_target.`value` = __ingestr_source.`value`, 0) OR (__ingestr_target.`value` IS NULL AND __ingestr_source.`value` IS NULL))) )",
				"WAIT FOR MUTATIONS",
			}
			if !incremental {
				want = append(want, "ALTER TABLE `warehouse`.`order` UPDATE _scd_valid_to = toDateTime64('2026-02-03 04:05:06.123456', 6), _scd_is_current = 0 WHERE _scd_is_current = 1 AND (`tenant`, `key``id`) NOT IN (SELECT `tenant`, `key``id` FROM `landing`.`stage`)", "WAIT FOR MUTATIONS")
			}
			want = append(want, "INSERT INTO `warehouse`.`order` (`tenant`, `key``id`, `value`, `_scd_valid_from`, `_scd_valid_to`, `_scd_is_current`) SELECT __ingestr_source.`tenant`, __ingestr_source.`key``id`, __ingestr_source.`value`, __ingestr_source.`_scd_valid_from`, __ingestr_source.`_scd_valid_to`, __ingestr_source.`_scd_is_current` FROM `landing`.`stage` AS __ingestr_source LEFT ANTI JOIN `warehouse`.`order` AS __ingestr_target ON __ingestr_target.`tenant` = __ingestr_source.`tenant` AND __ingestr_target.`key``id` = __ingestr_source.`key``id` AND __ingestr_target._scd_is_current = 1")
			require.Equal(t, want, c.statements)
		})
	}
}

func TestDeleteInsertExpectedSQL(t *testing.T) {
	for _, withKeys := range []bool{false, true} {
		name := "without keys"
		if withKeys {
			name = "composite keys"
		}
		t.Run(name, func(t *testing.T) {
			c := &strategySQLConn{t: t}
			d := &ClickHouseDestination{conn: c, database: "warehouse"}
			opts := destination.DeleteInsertOptions{TargetTable: "order", StagingTable: "landing.stage", Columns: []string{"tenant", "id", "version"}, IncrementalKey: "version", IntervalStart: 11, IntervalEnd: 29}
			selectSQL := "SELECT `tenant`, `id`, `version` FROM `landing`.`stage`"
			if withKeys {
				opts.PrimaryKeys = []string{"tenant", "id"}
				selectSQL = "SELECT `tenant`, `id`, `version` FROM (SELECT `tenant`, `id`, `version`, ROW_NUMBER() OVER (PARTITION BY `tenant`, `id` ORDER BY CASE WHEN `version` IS NULL THEN 1 ELSE 0 END ASC, `version` DESC) AS __bruin_dedup_rn FROM `landing`.`stage`) AS _numbered WHERE __bruin_dedup_rn = 1"
			}
			require.NoError(t, d.DeleteInsertTable(t.Context(), opts))
			require.Equal(t, []string{"ALTER TABLE `warehouse`.`order` DELETE WHERE `version` >= 11 AND `version` <= 29", "WAIT FOR MUTATIONS", "INSERT INTO `warehouse`.`order` (`tenant`, `id`, `version`) " + selectSQL}, c.statements)
		})
	}
}

func TestClusterDDLExpectedSQL(t *testing.T) {
	t.Parallel()

	c := &strategySQLConn{t: t, failExchange: true}
	d := &ClickHouseDestination{conn: c, database: "default", cluster: "analytics_cluster"}
	require.NoError(t, d.PrepareTable(t.Context(), destination.PrepareOptions{
		Table:     "analytics.events",
		Schema:    &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}},
		DropFirst: true,
	}))
	require.NoError(t, d.DropTable(t.Context(), "analytics.events"))
	require.NoError(t, d.TruncateTable(t.Context(), "analytics.events"))
	require.NoError(t, d.SwapTable(t.Context(), destination.SwapOptions{
		StagingTable: "analytics.events_staging",
		TargetTable:  "analytics.events",
	}))

	require.Contains(t, c.statements, "CREATE DATABASE IF NOT EXISTS `analytics` ON CLUSTER `analytics_cluster`")
	require.Contains(t, c.statements, "DROP TABLE IF EXISTS `analytics`.`events` ON CLUSTER `analytics_cluster`")
	require.Contains(t, c.statements, "CREATE TABLE IF NOT EXISTS `analytics`.`events` ON CLUSTER `analytics_cluster` ( `id` Int64 ) ENGINE = MergeTree() ORDER BY (tuple())")
	require.Contains(t, c.statements, "TRUNCATE TABLE `analytics`.`events` ON CLUSTER `analytics_cluster`")
	require.Contains(t, c.statements, "EXCHANGE TABLES `analytics`.`events_staging` AND `analytics`.`events` ON CLUSTER `analytics_cluster`")

	renameCount := 0
	for _, statement := range c.statements {
		if strings.HasPrefix(statement, "RENAME TABLE ") {
			renameCount++
			require.Contains(t, statement, " ON CLUSTER `analytics_cluster`")
		}
	}
	require.Equal(t, 2, renameCount)
}

func TestSCD2ClusterExpectedSQL(t *testing.T) {
	t.Parallel()

	c := &strategySQLConn{t: t}
	d := &ClickHouseDestination{conn: c, database: "warehouse", cluster: "analytics_cluster"}
	require.NoError(t, d.SCD2Table(t.Context(), destination.SCD2Options{
		TargetTable: "order", StagingTable: "landing.stage",
		Columns:     []string{"id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
		PrimaryKeys: []string{"id"}, Timestamp: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
	}))

	require.Contains(t, c.statements[0], "ALTER TABLE `warehouse`.`order` ON CLUSTER `analytics_cluster` UPDATE")
	require.Contains(t, c.statements[2], "ALTER TABLE `warehouse`.`order` ON CLUSTER `analytics_cluster` UPDATE")
}

func TestSCD2ReplicatedClusterExpectedSQL(t *testing.T) {
	t.Parallel()

	c := &strategySQLConn{t: t, targetEngine: "ReplicatedMergeTree"}
	d := &ClickHouseDestination{conn: c, database: "warehouse", cluster: "analytics_cluster", engineType: "replicated_merge_tree"}
	require.NoError(t, d.SCD2Table(t.Context(), destination.SCD2Options{
		TargetTable: "order", StagingTable: "landing.stage",
		Columns:     []string{"id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
		PrimaryKeys: []string{"id"}, Timestamp: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
	}))

	require.Equal(t, "SYSTEM SYNC REPLICA ON CLUSTER `analytics_cluster` `landing`.`stage`", c.statements[0])
	require.Equal(t, "SYSTEM SYNC REPLICA ON CLUSTER `analytics_cluster` `warehouse`.`order`", c.statements[1])
	for _, i := range []int{2, 4} {
		require.True(t, strings.HasSuffix(c.statements[i], " SETTINGS allow_nondeterministic_mutations = 1, mutations_sync = 2"), c.statements[i])
	}
	require.NotContains(t, c.statements[6], "SETTINGS")
}

func TestSCD2ReplicatedEngineOnExistingMergeTreeTarget(t *testing.T) {
	t.Parallel()

	c := &strategySQLConn{t: t, targetEngine: "MergeTree"}
	d := &ClickHouseDestination{conn: c, database: "warehouse", cluster: "analytics_cluster", engineType: "replicated_merge_tree"}
	require.NoError(t, d.SCD2Table(t.Context(), destination.SCD2Options{
		TargetTable: "order", StagingTable: "landing.stage",
		Columns:     []string{"id", "value", "_scd_valid_from", "_scd_valid_to", "_scd_is_current"},
		PrimaryKeys: []string{"id"}, Timestamp: time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC),
	}))

	for _, statement := range c.statements {
		require.NotContains(t, statement, "SYNC REPLICA")
		require.NotContains(t, statement, "SETTINGS")
	}
}

func TestSwapTableDropsDisplacedTableAfterExchange(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		cluster string
		want    string
	}{
		{cluster: "", want: "DROP TABLE IF EXISTS `analytics`.`events_staging`"},
		{cluster: "analytics_cluster", want: "DROP TABLE IF EXISTS `analytics`.`events_staging` ON CLUSTER `analytics_cluster`"},
	} {
		c := &strategySQLConn{t: t}
		d := &ClickHouseDestination{conn: c, database: "default", cluster: tc.cluster}
		require.NoError(t, d.SwapTable(t.Context(), destination.SwapOptions{
			StagingTable: "analytics.events_staging",
			TargetTable:  "analytics.events",
		}))
		require.Contains(t, c.statements, tc.want)
		for _, statement := range c.statements {
			require.False(t, strings.HasPrefix(statement, "RENAME TABLE "), "EXCHANGE succeeded, no RENAME fallback expected: %s", statement)
		}
	}
}
