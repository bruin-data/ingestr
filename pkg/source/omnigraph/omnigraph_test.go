package omnigraph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

const pg = `node Contact { contact_id: String @key
 email: String?
 tags: [String]?
 v: Vector(2)?
 updated_at: DateTime }
edge WorksAt: Contact -> Contact { role: String?
 @key(@src, @dst) }
`

func connect(t *testing.T, h http.HandlerFunc, query string) *Source {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/schema") {
			_ = json.NewEncoder(w).Encode(map[string]any{"schema_source": pg})
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	s := New()
	require.NoError(t, s.Connect(context.Background(), "omnigraph://"+strings.TrimPrefix(srv.URL, "http://")+"/g?secure=false&token=t"+query))
	return s
}

func collect(t *testing.T, tbl source.SourceTable, opts source.ReadOptions) (rows int, batches int) {
	ch, err := tbl.Read(context.Background(), opts)
	require.NoError(t, err)
	for r := range ch {
		require.NoError(t, r.Err)
		rows += int(r.Batch.NumRows())
		batches++
		r.Batch.Release()
	}
	return
}

func TestSchemaAndFullExport(t *testing.T) {
	s := connect(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/graphs/g/export", r.URL.Path)
		for i := 0; i < 5; i++ {
			_, _ = fmt.Fprintf(w, `{"type":"Contact","id":"c%d","data":{"contact_id":"c%d","tags":["a"],"v":[0.5,1],"updated_at":"2026-01-01T00:00:0%d.000Z"}}`+"\n", i, i, i)
		}
	}, "")
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: "Contact"})
	require.NoError(t, err)
	require.Equal(t, []string{"contact_id"}, tbl.PrimaryKeys())
	require.True(t, tbl.HasKnownSchema())
	ts, err := tbl.GetSchema(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{"contact_id", "email", "tags", "v", "updated_at"}, ts.ColumnNames())
	require.Equal(t, config.StrategyMerge, tbl.Strategy())

	rows, batches := collect(t, tbl, source.ReadOptions{PageSize: 2})
	require.Equal(t, 5, rows)
	require.Equal(t, 3, batches)
}

func TestEdgeTableHasEndpointColumns(t *testing.T) {
	s := connect(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, `{"edge":"WorksAt","id":"[\"a\",\"b\"]","from":"a","to":"b","data":{"role":"x"}}`)
	}, "")
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: "WorksAt"})
	require.NoError(t, err)
	ts, _ := tbl.GetSchema(context.Background())
	require.Equal(t, []string{"_from", "_to", "role"}, ts.ColumnNames())
	require.Equal(t, []string{"_from", "_to"}, tbl.PrimaryKeys())
	rows, _ := collect(t, tbl, source.ReadOptions{})
	require.Equal(t, 1, rows)

	_, err = s.GetTable(context.Background(), source.TableRequest{Name: "WorksAt", IncrementalKey: "role"})
	require.ErrorContains(t, err, "edge type")
}

func TestIncrementalKeyMustBeATime(t *testing.T) {
	s := connect(t, func(http.ResponseWriter, *http.Request) {}, "")
	_, err := s.GetTable(context.Background(), source.TableRequest{Name: "Contact", IncrementalKey: "email"})
	require.ErrorContains(t, err, "Date or DateTime")
}

func TestKeysetPagingPinsOneCommitAndResumesAfterTheLastRow(t *testing.T) {
	var bodies []map[string]any
	s := connect(t, func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&b))
		bodies = append(bodies, b)
		page := len(bodies)
		rows := []string{}
		n := 2
		if page == 3 {
			n = 1
		}
		for i := 0; i < n; i++ {
			id := fmt.Sprintf("c%d%d", page, i)
			rows = append(rows, fmt.Sprintf(`{"n.contact_id":%q,"n.updated_at":"2026-01-01T00:00:0%d","__ingestr_id":%q}`, id, page, id))
		}
		_, _ = fmt.Fprintf(w, `{"columns":[],"rows":[%s],"graph_commit_id":"commit-1"}`, strings.Join(rows, ","))
	}, "")
	tbl, err := s.GetTable(context.Background(), source.TableRequest{Name: "Contact", IncrementalKey: "updated_at"})
	require.NoError(t, err)
	lo := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hi := lo.Add(time.Hour)
	rows, batches := collect(t, tbl, source.ReadOptions{IncrementalKey: "updated_at", IntervalStart: &lo, IntervalEnd: &hi, PageSize: 2})
	require.Equal(t, 5, rows)
	require.Equal(t, 3, batches)
	require.Len(t, bodies, 3)

	require.Equal(t, "main", bodies[0]["branch"])
	require.Nil(t, bodies[0]["snapshot"])
	require.Equal(t, "commit-1", bodies[1]["snapshot"], "later pages read the commit page one saw")
	require.Nil(t, bodies[1]["branch"])
	p := bodies[1]["params"].(map[string]any)
	require.Equal(t, "c11", p["lastid"])
	require.Equal(t, "2026-01-01T00:00:01.000Z", p["last"])
	require.Equal(t, "2026-01-01T00:00:00.000Z", p["lo"])
	require.Equal(t, "2026-01-01T01:00:00.000Z", p["hi"])
	q := bodies[1]["query"].(string)
	require.Contains(t, q, "$n.updated_at >= $lo and $n.updated_at <= $hi and ($n.updated_at > $last")
	require.Contains(t, q, "order { $n.updated_at asc, $n.@id asc } limit 2")
	require.NotContains(t, bodies[0]["query"], "$last")
}
