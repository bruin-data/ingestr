//go:build integration

package integration

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	mysqldest "github.com/bruin-data/ingestr/pkg/destination/mysql"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

// The shared MySQL container keeps local_infile off, so these cases need their own.
func TestMySQLLoadDataMatchesInsert(t *testing.T) {
	t.Parallel()
	if !containerWanted("mysql") {
		t.Skip("mysql backend not requested")
	}
	ctx := t.Context()
	container, uri, err := startMySQLContainerRaw(ctx, "load-data")
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })

	admin, err := sql.Open("mysql", mysqlDSN(uri))
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	for _, stmt := range []string{
		"SET GLOBAL local_infile = ON",
		"CREATE DATABASE latin1_db CHARACTER SET latin1",
		"CREATE DATABASE utf8_db CHARACTER SET utf8mb4",
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}

	text := arrow.BinaryTypes.String
	binary := arrow.BinaryTypes.Binary
	float := arrow.PrimitiveTypes.Float64
	tests := []struct {
		name     string
		database string
		ddl      string
		seed     string
		dataType arrow.DataType
		rows     string
		wantErr  string
		want     []string
	}{
		{
			name: "text in latin1 database", database: "latin1_db",
			ddl:      "(id BIGINT PRIMARY KEY, v VARCHAR(50)) CHARACTER SET utf8mb4",
			dataType: text, rows: `[{"id":1,"v":"café €"},{"id":2,"v":null}]`,
			want: []string{"1:636166C3A920E282AC", "2:NULL"},
		},
		{
			name: "binary in latin1 database", database: "latin1_db",
			ddl:      "(id BIGINT PRIMARY KEY, v BLOB)",
			dataType: binary, rows: `[{"id":1,"v":"//4ACVw="},{"id":2,"v":null},{"id":3,"v":""}]`,
			want: []string{"1:FFFE00095C", "2:NULL", "3:"},
		},
		{
			name: "binary in utf8mb4 database", database: "utf8_db",
			ddl:      "(id BIGINT PRIMARY KEY, v BLOB)",
			dataType: binary, rows: `[{"id":1,"v":"//4ACVw="}]`,
			want: []string{"1:FFFE00095C"},
		},
		{
			name: "duplicate key fails the batch", database: "utf8_db",
			ddl:      "(id BIGINT PRIMARY KEY, v VARCHAR(50))",
			seed:     "(1, 'old')",
			dataType: text, rows: `[{"id":2,"v":"b"},{"id":1,"v":"new"}]`,
			wantErr: "Duplicate entry '1'",
			want:    []string{"1:6F6C64"},
		},
		{
			name: "warning that INSERT accepts loads once", database: "utf8_db",
			ddl:      "(id BIGINT, v DECIMAL(10,2))",
			dataType: float, rows: `[{"id":1,"v":1.234},{"id":2,"v":5}]`,
			want: []string{"1:312E3233", "2:352E3030"},
		},
		{
			name: "non-transactional table loads once", database: "utf8_db",
			ddl:      "(id BIGINT, v DECIMAL(10,2)) ENGINE=MyISAM",
			dataType: float, rows: `[{"id":1,"v":1.234}]`,
			want: []string{"1:312E3233"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := tt.database + ".t_" + uniqueSuffix()
			_, err := admin.ExecContext(ctx, "CREATE TABLE "+table+" "+tt.ddl)
			require.NoError(t, err)
			if tt.seed != "" {
				_, err := admin.ExecContext(ctx, "INSERT INTO "+table+" VALUES "+tt.seed)
				require.NoError(t, err)
			}

			dest := mysqldest.NewMySQLDestination()
			require.NoError(t, dest.Connect(ctx, strings.TrimSuffix(uri, mysqlDB)+tt.database))
			t.Cleanup(func() { _ = dest.Close(context.Background()) })

			arrowSchema := arrow.NewSchema([]arrow.Field{
				{Name: "id", Type: arrow.PrimitiveTypes.Int64},
				{Name: "v", Type: tt.dataType, Nullable: true},
			}, nil)
			batch, _, err := array.RecordFromJSON(memory.DefaultAllocator, arrowSchema, strings.NewReader(tt.rows))
			require.NoError(t, err)
			records := make(chan source.RecordBatchResult, 1)
			records <- source.RecordBatchResult{Batch: batch}
			close(records)

			err = dest.Write(ctx, records, destination.WriteOptions{Table: table})
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			rows, err := admin.QueryContext(ctx, "SELECT CONCAT(id, ':', IFNULL(HEX(CAST(v AS BINARY)), 'NULL')) FROM "+table+" ORDER BY id")
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			var got []string
			for rows.Next() {
				var row string
				require.NoError(t, rows.Scan(&row))
				got = append(got, row)
			}
			require.NoError(t, rows.Err())
			require.Equal(t, tt.want, got)
		})
	}
}
