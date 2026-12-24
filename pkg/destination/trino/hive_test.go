package trino

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/schemaevolution"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

var hiveMicros = &hiveTypes{catalog: "cat", timestampPrecision: hiveMicroseconds}

func TestHiveTypes(t *testing.T) {
	t.Parallel()

	millis, nanos := &hiveTypes{catalog: "cat", timestampPrecision: hiveMilliseconds}, &hiveTypes{catalog: "cat", timestampPrecision: hiveNanoseconds}
	arrayOf := func(element schema.DataType) schema.Column {
		return schema.Column{DataType: schema.TypeArray, ArrayType: element}
	}
	for _, tt := range []struct {
		column        schema.Column
		others        string // Iceberg, memory, PostgreSQL and so on
		ms, us, nanos string
	}{
		{schema.Column{DataType: schema.TypeTimestampTZ}, "TIMESTAMP(6) WITH TIME ZONE", "TIMESTAMP(3)", "TIMESTAMP(6)", "TIMESTAMP(9)"},
		{schema.Column{DataType: schema.TypeTimestamp}, "TIMESTAMP(6)", "TIMESTAMP(3)", "TIMESTAMP(6)", "TIMESTAMP(9)"},
		{schema.Column{DataType: schema.TypeTime}, "TIME(6)", "VARCHAR", "VARCHAR", "VARCHAR"},
		{schema.Column{DataType: schema.TypeUUID}, "UUID", "VARCHAR", "VARCHAR", "VARCHAR"},
		{arrayOf(schema.TypeTimestampTZ), "ARRAY(TIMESTAMP(6) WITH TIME ZONE)", "ARRAY(TIMESTAMP(3))", "ARRAY(TIMESTAMP(6))", "ARRAY(TIMESTAMP(9))"},
		{arrayOf(schema.TypeTime), "ARRAY(TIME(6))", "ARRAY(VARCHAR)", "ARRAY(VARCHAR)", "ARRAY(VARCHAR)"},
		{arrayOf(schema.TypeUUID), "ARRAY(UUID)", "ARRAY(VARCHAR)", "ARRAY(VARCHAR)", "ARRAY(VARCHAR)"},
		{schema.Column{DataType: schema.TypeBoolean}, "BOOLEAN", "BOOLEAN", "BOOLEAN", "BOOLEAN"},
		{schema.Column{DataType: schema.TypeInt64}, "BIGINT", "BIGINT", "BIGINT", "BIGINT"},
		{schema.Column{DataType: schema.TypeFloat64}, "DOUBLE", "DOUBLE", "DOUBLE", "DOUBLE"},
		{schema.Column{DataType: schema.TypeDecimal, Precision: 10, Scale: 2}, "DECIMAL(10,2)", "DECIMAL(10,2)", "DECIMAL(10,2)", "DECIMAL(10,2)"},
		{schema.Column{DataType: schema.TypeDate}, "DATE", "DATE", "DATE", "DATE"},
		{schema.Column{DataType: schema.TypeString}, "VARCHAR", "VARCHAR", "VARCHAR", "VARCHAR"},
	} {
		require.Equal(t, tt.others, (&Dialect{}).TypeName(tt.column))
		require.Equal(t, tt.ms, (&Dialect{hive: millis}).TypeName(tt.column))
		require.Equal(t, tt.us, (&Dialect{hive: hiveMicros}).TypeName(tt.column))
		require.Equal(t, tt.nanos, (&Dialect{hive: nanos}).TypeName(tt.column))
	}
}

func TestHiveStatements(t *testing.T) {
	t.Parallel()

	columns := []schema.Column{
		{Name: "UUID", DataType: schema.TypeUUID},
		{Name: "TIME(6)", DataType: schema.TypeTime},
		{Name: "tz", DataType: schema.TypeTimestampTZ},
	}
	arrowSchema := arrow.NewSchema([]arrow.Field{
		{Name: "UUID", Type: arrow.BinaryTypes.String},
		{Name: "TIME(6)", Type: arrow.FixedWidthTypes.Time64us},
		{Name: "tz", Type: arrow.FixedWidthTypes.Timestamp_us},
	}, nil)
	for _, tt := range []struct {
		name                       string
		dialect                    *Dialect
		uuid, time, tz             string
		uuidValue, timeValue, tzer string
	}{
		{"other connectors", &Dialect{}, "UUID", "TIME(6)", "TIMESTAMP(6) WITH TIME ZONE", "CAST(c0 AS UUID)", "CAST(c1 AS TIME(6))", "CAST(c2 AS TIMESTAMP(6) WITH TIME ZONE)"},
		{"hive", &Dialect{hive: hiveMicros}, "VARCHAR", "VARCHAR", "TIMESTAMP(6)", "CAST(c0 AS VARCHAR)", "CAST(c1 AS VARCHAR)", "CAST(c2 AS TIMESTAMP(6))"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			create := buildCreateTableSQL("cat", "sch", "UUID", columns, tt.dialect)
			require.Contains(t, create, fmt.Sprintf("\"cat\".\"sch\".\"UUID\" (\n  \"UUID\" %s,\n  \"TIME(6)\" %s,\n  \"tz\" %s\n)", tt.uuid, tt.time, tt.tz))
			insert := newInsertStatement(`"cat"."sch"."UUID"`, arrowSchema, map[string]bool{"uuid": true}, tt.dialect).prefix
			require.Contains(t, insert, `INSERT INTO "cat"."sch"."UUID" ("UUID", "TIME(6)", "tz")`)
			require.Contains(t, insert, "SELECT "+strings.Join([]string{tt.uuidValue, tt.timeValue, tt.tzer}, ", ")+"\n")
		})
	}
}

func TestHiveColumnsAreNotTypeChanges(t *testing.T) {
	t.Parallel()

	table := func(uuid, time, tz schema.Column) *schema.TableSchema {
		uuid.Name, time.Name, tz.Name = "u", "t", "tz"
		return &schema.TableSchema{Columns: []schema.Column{uuid, time, tz}}
	}
	of := func(dataType schema.DataType, maxLength int) schema.Column {
		return schema.Column{DataType: dataType, MaxLength: maxLength}
	}
	arrayOf := func(element schema.DataType) schema.Column {
		return schema.Column{DataType: schema.TypeArray, ArrayType: element}
	}
	sourceTable := table(of(schema.TypeUUID, 0), of(schema.TypeTime, 0), of(schema.TypeTimestampTZ, 0))
	compare := func(isHive bool, source, target *schema.TableSchema) []schemaevolution.SchemaChange {
		dest := NewTrinoDestination()
		dest.targetIsHive.Store(isHive)
		comparison, err := schemaevolution.Compare(source, target, &schemaevolution.CompareOptions{NormalizeSourceColumn: dest.NormalizeSchemaEvolutionSourceColumn})
		require.NoError(t, err)
		return comparison.Changes
	}

	require.Empty(t, compare(true, sourceTable, table(of(schema.TypeString, 0), of(schema.TypeString, 0), of(schema.TypeTimestamp, 0))))
	require.Empty(t, compare(true, sourceTable, table(of(schema.TypeString, 36), of(schema.TypeString, 15), of(schema.TypeTimestamp, 0))))
	require.Empty(t, compare(true,
		table(arrayOf(schema.TypeUUID), arrayOf(schema.TypeTime), arrayOf(schema.TypeTimestampTZ)),
		table(arrayOf(schema.TypeString), arrayOf(schema.TypeString), arrayOf(schema.TypeTimestamp))))

	short := compare(true, sourceTable, table(of(schema.TypeString, 10), of(schema.TypeString, 8), of(schema.TypeTimestamp, 0)))
	require.Len(t, short, 2, "text too short for the values is still a type change")
	require.NotEmpty(t, compare(false, sourceTable, table(of(schema.TypeString, 0), of(schema.TypeString, 0), of(schema.TypeTimestamp, 0))), "other connectors")
}

// hiveServer answers the queries that find out about a catalog, and records the session of all others.
type hiveServer struct {
	connector     string // "" denies access to the system catalog
	precision     string // "" means the connector has no such property
	iceberg       bool   // has Iceberg's properties
	denySession   bool
	sessionFails  bool
	partitionedBy string // type of the column that partitions the table tbl

	mu       sync.Mutex
	queries  []string
	sessions []string
}

func (s *hiveServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if page := r.URL.Query().Get("page"); page != "" {
		_, _ = io.WriteString(w, page)
		return
	}
	body, _ := io.ReadAll(r.Body)
	query, session := string(body), strings.Join(r.Header.Values(sessionHeader), ",")
	s.mu.Lock()
	s.queries, s.sessions = append(s.queries, query), append(s.sessions, session)
	s.mu.Unlock()

	reply := func(columns int, rows ...[]string) {
		if columns == 0 {
			_, _ = io.WriteString(w, `{"id":"q","stats":{"state":"FINISHED"}}`)
			return
		}
		varchar := `{"name":"c","type":"varchar","typeSignature":{"rawType":"varchar","arguments":[{"kind":"LONG","value":2147483647}]}}`
		data, _ := json.Marshal(rows)
		page := fmt.Sprintf(`{"id":"q","stats":{"state":"FINISHED"},"columns":[%s],"data":%s}`, strings.Repeat(varchar+",", columns-1)+varchar, data)
		_, _ = fmt.Fprintf(w, `{"id":"q","stats":{"state":"RUNNING"},"nextUri":%q}`, "http://"+r.Host+"/?page="+url.QueryEscape(page))
	}
	fail := func(name string) {
		_, _ = fmt.Fprintf(w, `{"id":"q","stats":{"state":"FAILED"},"error":{"message":"no","errorName":%q,"errorType":"USER_ERROR"}}`, name)
	}
	switch {
	case strings.Contains(session, "MICROSECONDS") && s.denySession:
		fail("PERMISSION_DENIED")
	case strings.Contains(query, "system.metadata.catalogs"):
		if s.connector == "" {
			fail("PERMISSION_DENIED")
			return
		}
		reply(1, []string{s.connector})
	case strings.HasPrefix(query, "SHOW SESSION"):
		if s.sessionFails {
			fail("GENERIC_INTERNAL_ERROR")
			return
		}
		rows := [][]string{}
		if s.iceberg {
			rows = append(rows, []string{"cat.expire_snapshots_min_retention", "7d", "7d", "varchar", ""})
		}
		if s.precision != "" {
			value := s.precision
			for _, name := range hivePrecisionNames {
				if strings.Contains(session, "cat.timestamp_precision="+name) {
					value = name
				}
			}
			rows = append(rows, []string{"cat.timestamp_precision", value, s.precision, "varchar", ""})
		}
		reply(5, rows...)
	case strings.HasPrefix(query, "SHOW COLUMNS"):
		rows := [][]string{{"id", "bigint", "", ""}}
		if s.partitionedBy != "" && strings.Contains(query, `"tbl"`) {
			rows = append(rows, []string{"at", s.partitionedBy, "partition key", ""}, []string{"other", s.partitionedBy, "partition key", ""})
		}
		reply(4, rows...)
	default:
		reply(0)
	}
}

func connectHiveServer(t *testing.T, server *hiveServer, session string) *TrinoDestination {
	t.Helper()
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	uri := "trino://user@" + strings.TrimPrefix(httpServer.URL, "http://") + "/cat/sch"
	if session != "" {
		uri += "?http_headers=" + url.QueryEscape(fmt.Sprintf(`{"X-Trino-Session":%q}`, session))
	}
	dest := NewTrinoDestination()
	require.NoError(t, dest.Connect(t.Context(), uri))
	t.Cleanup(func() { _ = dest.Close(context.Background()) })
	return dest
}

func TestHiveDetection(t *testing.T) {
	t.Parallel()

	const micros = "cat.timestamp_precision=MICROSECONDS"
	for _, tt := range []struct {
		name          string
		server        *hiveServer
		session       string
		wantPrecision int // 0 means the catalog is not treated as Hive
		wantSession   string
	}{
		{"iceberg", &hiveServer{connector: "iceberg", precision: "MILLISECONDS"}, "", 0, ""},
		{"hive", &hiveServer{connector: "hive", precision: "MILLISECONDS"}, "", hiveMicroseconds, micros},
		{"hive in microseconds", &hiveServer{connector: "hive", precision: "MICROSECONDS"}, "", hiveMicroseconds, ""},
		{"hive in nanoseconds", &hiveServer{connector: "hive", precision: "NANOSECONDS"}, "", hiveNanoseconds, ""},
		{"connector hidden", &hiveServer{precision: "MILLISECONDS"}, "", hiveMicroseconds, micros},
		{"connector hidden, not hive", &hiveServer{}, "", 0, ""},
		{"connector hidden, creates iceberg tables", &hiveServer{precision: "MILLISECONDS", iceberg: true}, "", 0, ""},
		{"all metadata hidden", &hiveServer{sessionFails: true}, "", 0, ""},
		{"session property denied", &hiveServer{connector: "hive", precision: "MILLISECONDS", denySession: true}, "", hiveMilliseconds, ""},
		{"precision set by the user", &hiveServer{connector: "hive", precision: "MICROSECONDS"}, "cat.timestamp_precision=MILLISECONDS", hiveMilliseconds, "cat.timestamp_precision=MILLISECONDS"},
		{"other property set by the user", &hiveServer{connector: "hive", precision: "MILLISECONDS"}, "cat.x=1", hiveMicroseconds, "cat.x=1," + micros},
		{"partitioned by a timestamp", &hiveServer{connector: "hive", precision: "MICROSECONDS", partitionedBy: "timestamp(3)"}, "", hiveMilliseconds, "cat.timestamp_precision=MILLISECONDS"},
		{"partitioned by a timestamp, precision set by the user", &hiveServer{connector: "hive", precision: "MILLISECONDS", partitionedBy: "timestamp(3)"}, "cat.x=1,cat.timestamp_precision=NANOSECONDS", hiveMilliseconds, "cat.x=1,cat.timestamp_precision=MILLISECONDS"},
		{"partitioned by a number", &hiveServer{connector: "hive", precision: "MICROSECONDS", partitionedBy: "bigint"}, "", hiveMicroseconds, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dest := connectHiveServer(t, tt.server, tt.session)
			for range 2 {
				require.NoError(t, dest.PrepareTable(t.Context(), destination.PrepareOptions{Table: "sch.tbl", Schema: &schema.TableSchema{
					Columns: []schema.Column{{Name: "at", DataType: schema.TypeTimestampTZ}},
				}}))
			}

			want, creates, lookups := "TIMESTAMP(6) WITH TIME ZONE", 0, 0
			if tt.wantPrecision != 0 {
				want = fmt.Sprintf("TIMESTAMP(%d)", tt.wantPrecision)
			}
			for i, query := range tt.server.queries {
				if strings.Contains(query, "system.metadata.catalogs") {
					lookups++
				}
				if strings.HasPrefix(query, "CREATE TABLE") {
					creates++
					require.Contains(t, query, `"at" `+want+"\n")
					require.Equal(t, tt.wantSession, tt.server.sessions[i])
				}
			}
			require.Equal(t, 2, creates)
			require.Equal(t, 1, lookups, "the connector is looked up once")
		})
	}

	t.Run("unreadable precision", func(t *testing.T) {
		t.Parallel()
		dest := connectHiveServer(t, &hiveServer{connector: "hive", sessionFails: true}, "")
		err := dest.PrepareTable(t.Context(), destination.PrepareOptions{Table: "sch.tbl", Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}}}})
		require.ErrorContains(t, err, "failed to read the timestamp precision of Hive catalog cat")
	})
}

func TestHiveRejectsCDC(t *testing.T) {
	t.Parallel()

	hive := connectHiveServer(t, &hiveServer{connector: "hive", precision: "MILLISECONDS"}, "")
	require.ErrorContains(t, hive.ValidateManagedCDCState(), "CDC is not supported in Trino catalog cat")
	iceberg := connectHiveServer(t, &hiveServer{connector: "iceberg"}, "")
	require.NoError(t, iceberg.ValidateManagedCDCState())
}

func TestHiveRejectsRoundedKeys(t *testing.T) {
	t.Parallel()

	noon := time.Date(2024, 3, 10, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name     string
		server   *hiveServer
		at       time.Time
		rejected bool
	}{
		{"milliseconds only", &hiveServer{connector: "hive", precision: "MILLISECONDS", denySession: true}, noon.Add(time.Microsecond), true},
		{"timestamp partition", &hiveServer{connector: "hive", precision: "MICROSECONDS", partitionedBy: "timestamp(3)"}, noon.Add(time.Microsecond), true},
		{"timestamp partition, milliseconds only", &hiveServer{connector: "hive", precision: "MILLISECONDS", denySession: true, partitionedBy: "timestamp(3)"}, noon.Add(time.Microsecond), true},
		{"timestamp partition, key in milliseconds", &hiveServer{connector: "hive", precision: "MICROSECONDS", partitionedBy: "timestamp(3)"}, noon.Add(time.Millisecond), false},
		{"before 1970", &hiveServer{connector: "hive", precision: "MILLISECONDS", denySession: true}, time.UnixMicro(-1), true},
		{"key in milliseconds", &hiveServer{connector: "hive", precision: "MILLISECONDS", denySession: true}, noon.Add(time.Millisecond), false},
		{"microseconds", &hiveServer{connector: "hive", precision: "MILLISECONDS"}, noon.Add(time.Microsecond), false},
		{"iceberg", &hiveServer{connector: "iceberg"}, noon.Add(time.Microsecond), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dest := connectHiveServer(t, tt.server, "")
			dest.atomicRecoveryEnabled = false
			builder := array.NewRecordBuilder(memory.DefaultAllocator, arrow.NewSchema([]arrow.Field{
				{Name: "id", Type: arrow.PrimitiveTypes.Int64}, {Name: "At", Type: arrow.FixedWidthTypes.Timestamp_us, Nullable: true},
			}, nil))
			defer builder.Release()
			builder.Field(0).(*array.Int64Builder).AppendValues([]int64{1, 2, 3}, nil)
			builder.Field(1).AppendNull()
			builder.Field(1).(*array.TimestampBuilder).Append(arrow.Timestamp(noon.UnixMicro()))
			builder.Field(1).(*array.TimestampBuilder).Append(arrow.Timestamp(tt.at.UnixMicro()))
			batch := builder.NewRecordBatch()
			defer batch.Release()
			write := func(table string) error {
				batch.Retain()
				records := make(chan source.RecordBatchResult, 1)
				records <- source.RecordBatchResult{Batch: batch}
				close(records)
				return dest.Write(t.Context(), records, destination.WriteOptions{Table: table})
			}
			require.NoError(t, write("sch.stage"))

			before := len(tt.server.queries)
			for name, err := range map[string]error{
				"delete+insert": dest.DeleteInsertTable(t.Context(), destination.DeleteInsertOptions{StagingTable: "sch.stage", TargetTable: "sch.tbl", IncrementalKey: "at", IntervalStart: noon, IntervalEnd: noon, Columns: []string{"id", "at"}}),
				"merge":         dest.MergeTable(t.Context(), destination.MergeOptions{StagingTable: "sch.stage", TargetTable: "sch.tbl", PrimaryKeys: []string{"id", "at"}, Columns: []string{"id", "at"}, TargetEmpty: true}),
				"scd2":          dest.SCD2Table(t.Context(), destination.SCD2Options{StagingTable: "sch.stage", TargetTable: "sch.tbl", PrimaryKeys: []string{"at"}, Columns: []string{"id", "at"}, Timestamp: noon}),
			} {
				if tt.rejected {
					require.ErrorContains(t, err, "can only store milliseconds", name)
				} else {
					require.NotContains(t, fmt.Sprint(err), "can only store milliseconds", name)
				}
			}
			if tt.rejected {
				for _, query := range tt.server.queries[before:] {
					require.True(t, strings.HasPrefix(query, "SHOW COLUMNS"), "nothing may change: %s", query)
				}
			}

			columns := &schema.TableSchema{Columns: []schema.Column{{Name: "id", DataType: schema.TypeInt64}, {Name: "at", DataType: schema.TypeTimestampTZ}}}
			err := dest.SwapTable(t.Context(), destination.SwapOptions{StagingTable: "sch.stage", TargetTable: "sch.tbl", PrimaryKeys: []string{"at"}, Schema: columns})
			if tt.rejected {
				require.ErrorContains(t, err, "can only store milliseconds", "replace of unique keys")
			} else {
				require.NotContains(t, fmt.Sprint(err), "can only store milliseconds", "replace of unique keys")
			}

			// These have no key, but a rounded partition would mislead the next delete+insert.
			partitioned := tt.server.partitionedBy != ""
			_ = dest.MergeTable(t.Context(), destination.MergeOptions{StagingTable: "sch.stage", TargetTable: "sch.stage_dedup", PrimaryKeys: []string{"id"}, Columns: []string{"id", "at"}, TargetEmpty: true})
			before = len(tt.server.queries)
			for name, err := range map[string]error{
				"append":                write("sch.tbl"),
				"replace":               dest.SwapTable(t.Context(), destination.SwapOptions{StagingTable: "sch.stage", TargetTable: "sch.tbl", Schema: columns}),
				"deduplicating replace": dest.SwapTable(t.Context(), destination.SwapOptions{StagingTable: "sch.stage_dedup", TargetTable: "sch.tbl", PrimaryKeys: []string{"id"}, Schema: columns}),
			} {
				if partitioned && tt.rejected {
					require.ErrorContains(t, err, "can only store milliseconds", name)
				} else {
					require.NotContains(t, fmt.Sprint(err), "can only store milliseconds", name)
				}
			}
			if partitioned && tt.rejected {
				require.Len(t, tt.server.queries, before, "nothing may change")
			}
		})
	}
}
