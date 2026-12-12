package iceberg

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/stretchr/testify/require"
)

func TestGetMaxCDCLSN(t *testing.T) {
	syncedAt := micros(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))

	t.Run("missing namespace returns empty", func(t *testing.T) {
		dest := newHadoopDestination(t)
		lsn, err := dest.GetMaxCDCLSN(context.Background(), "lake.cdc.missing")
		require.NoError(t, err)
		require.Empty(t, lsn)
	})

	t.Run("missing table in existing namespace returns empty", func(t *testing.T) {
		dest := newHadoopDestination(t)
		writeTableRows(t, dest, "lake.cdc.present", mergeTestSchema(), false, [][]any{
			{int64(1), "alpha", 1.5, syncedAt},
		})
		lsn, err := dest.GetMaxCDCLSN(context.Background(), "lake.cdc.missing")
		require.NoError(t, err)
		require.Empty(t, lsn)
	})

	t.Run("table without _cdc_lsn returns empty", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.plain"
		writeTableRows(t, dest, table, mergeTestSchema(), false, [][]any{
			{int64(1), "alpha", 1.5, syncedAt},
		})
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Empty(t, lsn)
	})

	t.Run("table created but never written returns empty", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.unwritten"
		require.NoError(t, dest.PrepareTable(context.Background(), destination.PrepareOptions{
			Table:  table,
			Schema: cdcSchema(false),
		}))
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Empty(t, lsn)
	})

	t.Run("returns byte-order max", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.max"
		writeTableRows(t, dest, table, cdcSchema(false), false, [][]any{
			{int64(1), "alpha", nil, "0/100", false, syncedAt},
			{int64(2), "bravo", nil, "0/9", false, syncedAt},
			{int64(3), "charlie", nil, "0/230", false, syncedAt},
			{int64(4), "delta", nil, nil, false, syncedAt},
		})
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Equal(t, "0/9", lsn)
	})

	t.Run("returns newest vitess-style position", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.vitess"
		older := fmt.Sprintf("%020d:%06d:%s", 5, 1, "cGF5bG9hZC1h")
		newer := fmt.Sprintf("%020d:%06d:%s", 12, 0, "cGF5bG9hZC1i")
		writeTableRows(t, dest, table, cdcSchema(false), false, [][]any{
			{int64(1), "alpha", nil, newer, false, syncedAt},
			{int64(2), "bravo", nil, older, false, syncedAt},
		})
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Equal(t, newer, lsn)
	})

	t.Run("after CDC merge the tombstone LSN is the max", func(t *testing.T) {
		dest := newHadoopDestination(t)
		ctx := context.Background()
		target := "lake.cdc.merge_target"
		staging := "lake.cdc.merge_staging"
		writeTableRows(t, dest, target, cdcSchema(false), false, [][]any{
			{int64(1), "alpha", "payload-1", "0/100", false, syncedAt - 10},
			{int64(2), "bravo", "payload-2", "0/100", false, syncedAt - 10},
			{int64(3), "charlie", "payload-3", "0/100", false, syncedAt - 10},
		})
		writeTableRows(t, dest, staging, cdcSchema(true), true, [][]any{
			{int64(1), "alpha-updated", "payload-1b", "0/200", false, syncedAt, nil},
			{int64(1), nil, nil, "0/300", true, syncedAt + 1, nil},
			{int64(2), "bravo-updated", nil, "0/210", false, syncedAt, `["payload"]`},
			{int64(4), "delta", "payload-4", "0/220", false, syncedAt, nil},
			{int64(5), nil, nil, "0/230", true, syncedAt, nil},
		})
		require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
			StagingTable: staging,
			TargetTable:  target,
			PrimaryKeys:  []string{"id"},
			Columns:      []string{"id", "name", "payload", destination.CDCLSNColumn, destination.CDCDeletedColumn, destination.CDCSyncedAtColumn, destination.CDCUnchangedColsColumn},
		}))

		lsn, err := dest.GetMaxCDCLSN(ctx, target)
		require.NoError(t, err)
		require.Equal(t, "0/300", lsn)
	})

	t.Run("honors equality deletes from row-delta merges", func(t *testing.T) {
		dest := newHadoopDestination(t)
		ctx := context.Background()
		target := "lake.cdc.rowdelta_target"
		staging := "lake.cdc.rowdelta_staging"
		tableSchema := &schema.TableSchema{Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, Nullable: false},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeString, Nullable: true},
		}}
		writeTableRows(t, dest, target, tableSchema, false, [][]any{
			{int64(1), "9"},
		})
		writeTableRows(t, dest, staging, tableSchema, true, [][]any{
			{int64(1), "1"},
		})
		require.NoError(t, dest.MergeTable(ctx, destination.MergeOptions{
			StagingTable: staging,
			TargetTable:  target,
			PrimaryKeys:  []string{"id"},
			Columns:      []string{"id", destination.CDCLSNColumn},
		}))
		requireEqualityDeletes(t, dest, target)

		lsn, err := dest.GetMaxCDCLSN(ctx, target)
		require.NoError(t, err)
		require.Equal(t, "1", lsn, "the superseded row's LSN must not be visible")
	})

	t.Run("all-NULL column returns empty", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.nulls"
		writeTableRows(t, dest, table, cdcSchema(false), false, [][]any{
			{int64(1), "alpha", nil, nil, false, syncedAt},
			{int64(2), "bravo", nil, nil, false, syncedAt},
		})
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Empty(t, lsn)
	})

	t.Run("non-string _cdc_lsn errors", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.int_lsn"
		writeTableRows(t, dest, table, &schema.TableSchema{Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, Nullable: false},
			{Name: destination.CDCLSNColumn, DataType: schema.TypeInt64, Nullable: true},
		}}, false, [][]any{
			{int64(1), int64(42)},
		})
		_, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.ErrorContains(t, err, destination.CDCLSNColumn)
	})

	t.Run("matches the column case-insensitively", func(t *testing.T) {
		dest := newHadoopDestination(t)
		table := "lake.cdc.upper"
		writeTableRows(t, dest, table, &schema.TableSchema{Columns: []schema.Column{
			{Name: "id", DataType: schema.TypeInt64, Nullable: false},
			{Name: "_CDC_LSN", DataType: schema.TypeString, Nullable: true},
		}}, false, [][]any{
			{int64(1), "0/100"},
			{int64(2), "0/200"},
		})
		tbl, err := dest.loadIcebergTable(context.Background(), table)
		require.NoError(t, err)
		_, ok := tbl.Schema().FindFieldByName("_CDC_LSN")
		require.True(t, ok, "expected the upper-case column name to be kept on write")
		lsn, err := dest.GetMaxCDCLSN(context.Background(), table)
		require.NoError(t, err)
		require.Equal(t, "0/200", lsn)
	})
}
