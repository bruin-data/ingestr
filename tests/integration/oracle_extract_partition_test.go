//go:build integration

package integration

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/pipeline"
	"github.com/stretchr/testify/require"
)

func TestOracleCustomQueryExtractPartitioning(t *testing.T) {
	t.Parallel()
	if oracleDest.uri == "" {
		t.Skip("shared oracle destination container not available")
	}
	db, err := sql.Open("oracle", oracleSQLConnString(oracleDest.uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	suffix := strings.ToUpper(uniqueSuffix())
	orders, customers := "XP_ORDERS_"+suffix, "XP_CUSTOMERS_"+suffix
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf(`DROP TABLE "%s" PURGE`, orders))
		_, _ = db.Exec(fmt.Sprintf(`DROP TABLE "%s" PURGE`, customers))
	})
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE TABLE "%s" ("ID" NUMBER(10,0), "CUSTOMER_ID" NUMBER(10,0), "AMOUNT" NUMBER(12,2), "CREATED_AT" DATE)`, orders),
		fmt.Sprintf(`CREATE TABLE "%s" ("ID" NUMBER(10,0) PRIMARY KEY, "NAME" VARCHAR2(32 CHAR))`, customers),
		fmt.Sprintf(`INSERT INTO "%s" SELECT LEVEL, 'customer ' || LEVEL FROM DUAL CONNECT BY LEVEL <= 5`, customers),
		fmt.Sprintf(`INSERT INTO "%s" SELECT LEVEL, MOD(LEVEL, 5) + 1, LEVEL / 4, DATE '2024-01-01' + LEVEL / 1440 FROM DUAL CONNECT BY LEVEL <= 1000`, orders),
		fmt.Sprintf(`INSERT INTO "%s" VALUES (NULL, 1, 7.5, DATE '2024-01-02')`, orders),
		fmt.Sprintf(`INSERT INTO "%s" VALUES (NULL, 2, 2.5, DATE '2024-01-02')`, orders),
	} {
		_, err := db.ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	query := fmt.Sprintf(`query:SELECT o."ID" AS "order_id", c."NAME", o."AMOUNT", o."CREATED_AT" FROM "%s" o JOIN "%s" c ON c."ID" = o."CUSTOMER_ID";`, orders, customers)

	run := func(t *testing.T, dest string, configure func(*config.IngestConfig)) error {
		t.Cleanup(func() { _, _ = db.Exec(fmt.Sprintf(`DROP TABLE "%s" PURGE`, dest)) })
		cfg := config.DefaultConfig()
		cfg.SourceURI = oracleDest.uri
		cfg.SourceTable = query
		cfg.DestURI = oracleDest.uri
		cfg.DestTable = dest
		cfg.IncrementalStrategy = config.StrategyReplace
		cfg.ExtractParallelism = 3
		cfg.NoLoadTimestamp = true
		cfg.NoRunID = true
		cfg.Yes = true
		configure(cfg)
		require.NoError(t, cfg.Validate())
		return pipeline.New(cfg).Run(t.Context())
	}
	assertLoaded := func(t *testing.T, dest string) {
		var count, distinct, nulls int
		var idSum, amountSum float64
		require.NoError(t, db.QueryRowContext(t.Context(), fmt.Sprintf(
			`SELECT COUNT(*), COUNT(DISTINCT "ORDER_ID"), COUNT(*) - COUNT("ORDER_ID"), SUM("ORDER_ID"), SUM("AMOUNT") FROM "%s"`, dest,
		)).Scan(&count, &distinct, &nulls, &idSum, &amountSum))
		require.Equal(t, 1002, count)
		require.Equal(t, 1000, distinct)
		require.Equal(t, 2, nulls)
		require.InDelta(t, 500500, idSum, 0.001)
		require.InDelta(t, 500500.0/4+10, amountSum, 0.001)
	}

	t.Run("fixed numeric interval", func(t *testing.T) {
		dest := "XP_FIXED_" + suffix
		require.NoError(t, run(t, dest, func(cfg *config.IngestConfig) {
			cfg.ExtractPartitionBy = "order_id"
			cfg.ExtractPartitionNumericInterval = 128
		}))
		assertLoaded(t, dest)
	})

	t.Run("auto interval", func(t *testing.T) {
		dest := "XP_AUTO_" + suffix
		require.NoError(t, run(t, dest, func(cfg *config.IngestConfig) {
			cfg.ExtractPartitionBy = "ORDER_ID"
			cfg.ExtractPartitionAuto = true
		}))
		assertLoaded(t, dest)
	})

	t.Run("time column is rejected", func(t *testing.T) {
		start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(48 * time.Hour)
		err := run(t, "XP_TIME_"+suffix, func(cfg *config.IngestConfig) {
			cfg.IntervalStart = &start
			cfg.IntervalEnd = &end
			cfg.ExtractPartitionBy = "CREATED_AT"
			cfg.ExtractPartitionInterval = 6 * time.Hour
		})
		require.ErrorContains(t, err, "oracle extract partitioning supports integer columns only")
	})
}
