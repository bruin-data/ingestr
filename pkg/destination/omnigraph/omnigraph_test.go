package omnigraph

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
	"github.com/stretchr/testify/require"
)

const pg = `node Contact { contact_id: String @key
 email: String?
 n: I64 }
node Note { body: String }
node Leaf { k: String @key }
edge WorksAt: Contact -> Contact { role: String?
 @key(@src, @dst) }
edge Mentions: Contact -> Contact { w: I32? }
`

type load struct {
	branch, mode string
	lines        []map[string]any
}

// fakeServer is a minimal in-memory Omnigraph: it records loads, publishes one
// commit per load, and can lose the response of chosen loads after applying
// them.
type fakeServer struct {
	mu      sync.Mutex
	loads   []load
	commits []string
	changes map[string][]map[string]any
	keys    map[string]bool
	// dropResponse[i] drops the response of the i-th load (0-based) after it applied.
	dropResponse map[int]bool
	branches     map[string]bool
	merges       int
	counts       map[string]int
}

func newFake() *fakeServer {
	return &fakeServer{changes: map[string][]map[string]any{}, keys: map[string]bool{}, dropResponse: map[int]bool{}, branches: map[string]bool{"main": true}, counts: map[string]int{}, commits: []string{"c0"}}
}

func (f *fakeServer) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/graphs/g")
		switch {
		case p == "/schema":
			_ = json.NewEncoder(w).Encode(map[string]any{"schema_source": pg})
		case p == "/snapshot":
			ds := []map[string]any{}
			for k, v := range f.counts {
				ds = append(ds, map[string]any{"type_name": k, "entity_count": v})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"datasets": ds})
		case p == "/commits":
			out := []map[string]any{}
			for i := len(f.commits) - 1; i >= 0; i-- {
				out = append(out, map[string]any{"graph_commit_id": f.commits[i]})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commits": out})
		case strings.HasSuffix(p, "/changes"):
			id := strings.Split(p, "/")[2]
			_ = json.NewEncoder(w).Encode(map[string]any{"changes": f.changes[id]})
		case p == "/branches" && r.Method == http.MethodPost:
			var b struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&b)
			f.branches[b.Name] = true
			_ = json.NewEncoder(w).Encode(map[string]any{"from_commit_id": "c0"})
		case p == "/branches/merge":
			f.merges++
			_, _ = w.Write([]byte(`{}`))
		case strings.HasPrefix(p, "/branches/") && r.Method == http.MethodDelete:
			delete(f.branches, strings.TrimPrefix(p, "/branches/"))
			_, _ = w.Write([]byte(`{}`))
		case p == "/load/ndjson":
			l := load{branch: r.URL.Query().Get("branch"), mode: r.URL.Query().Get("mode")}
			sc := bufio.NewScanner(r.Body)
			sc.Buffer(nil, 64<<20)
			var changes []map[string]any
			for sc.Scan() {
				var m map[string]any
				require.NoError(t, json.Unmarshal(sc.Bytes(), &m))
				l.lines = append(l.lines, m)
				data, _ := m["data"].(map[string]any)
				ch := map[string]any{"kind": "node", "type": map[string]any{"name": m["type"]}, "id": "x", "op": "insert"}
				after := map[string]any{"properties": data}
				if e, ok := m["edge"]; ok {
					ch["type"] = map[string]any{"name": e}
					after["endpoints"] = map[string]any{"src": m["from"], "dst": m["to"]}
				}
				ch["after"] = after
				changes = append(changes, ch)
			}
			idx := len(f.loads)
			f.loads = append(f.loads, l)
			if l.mode == "append" {
				for _, m := range l.lines {
					k := fmt.Sprint(m["data"])
					if f.keys[k] {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"error":"dup","code":"conflict","key_conflict":{"entity_id":"x"},"disposition":{"effects":"none","action":"refresh"}}`))
						return
					}
				}
				for _, m := range l.lines {
					f.keys[fmt.Sprint(m["data"])] = true
				}
			}
			id := fmt.Sprintf("c%d", len(f.commits))
			f.commits = append(f.commits, id)
			f.changes[id] = changes
			if f.dropResponse[idx] {
				hj, _ := w.(http.Hijacker)
				conn, _, _ := hj.Hijack()
				_ = conn.Close()
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"commit": map[string]any{"graph_commit_id": id}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func setup(t *testing.T, f *fakeServer, query string) *Destination {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	d := New()
	require.NoError(t, d.Connect(context.Background(), "omnigraph://"+strings.TrimPrefix(srv.URL, "http://")+"/g?secure=false&token=tok"+query))
	return d
}

func contactBatch(from, n int) arrow.RecordBatch {
	sch := arrow.NewSchema([]arrow.Field{{Name: "contact_id", Type: arrow.BinaryTypes.String}, {Name: "email", Type: arrow.BinaryTypes.String, Nullable: true}, {Name: "n", Type: arrow.PrimitiveTypes.Int64}}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), sch)
	defer b.Release()
	for i := from; i < from+n; i++ {
		b.Field(0).(*array.StringBuilder).Append(fmt.Sprintf("c%d", i))
		if i%2 == 0 {
			b.Field(1).(*array.StringBuilder).AppendNull()
		} else {
			b.Field(1).(*array.StringBuilder).Append("e")
		}
		b.Field(2).(*array.Int64Builder).Append(int64(i))
	}
	return b.NewRecordBatch()
}

func contactSchema() *schema.TableSchema {
	return &schema.TableSchema{Columns: []schema.Column{{Name: "contact_id"}, {Name: "email"}, {Name: "n"}}, PrimaryKeys: []string{"contact_id"}}
}

func feed(batches ...arrow.RecordBatch) <-chan source.RecordBatchResult {
	ch := make(chan source.RecordBatchResult, len(batches))
	for _, b := range batches {
		ch <- source.RecordBatchResult{Batch: b}
	}
	close(ch)
	return ch
}

func write(d *Destination, strategy string, in <-chan source.RecordBatchResult) error {
	return d.WriteParallel(context.Background(), in, destination.WriteOptions{Table: "Contact", Strategy: strategy, Schema: contactSchema(), PrimaryKeys: []string{"contact_id"}})
}

func TestChunksUnderTheKeyedCap(t *testing.T) {
	f := newFake()
	d := setup(t, f, "")
	require.NoError(t, write(d, "append", feed(contactBatch(0, 20000))))
	require.Len(t, f.loads, 3)
	require.Len(t, f.loads[0].lines, 8192)
	require.Len(t, f.loads[1].lines, 8192)
	require.Len(t, f.loads[2].lines, 20000-2*8192)
	for _, l := range f.loads {
		require.Equal(t, "append", l.mode)
		require.Equal(t, "main", l.branch)
	}
	_, hasEmail := f.loads[0].lines[0]["data"].(map[string]any)["email"]
	require.False(t, hasEmail, "a null cell is left out of data")
}

func TestByteBudgetSplitsABatch(t *testing.T) {
	f := newFake()
	d := setup(t, f, "&batch_bytes=2048")
	require.NoError(t, write(d, "merge", feed(contactBatch(0, 200))))
	require.Greater(t, len(f.loads), 3)
}

func TestMergeKeepsLastDuplicateAppendRefuses(t *testing.T) {
	f := newFake()
	d := setup(t, f, "")
	b := contactBatch(0, 2)
	dup := contactBatch(0, 1)
	require.NoError(t, write(d, "merge", feed(b, dup)))
	require.Len(t, f.loads[0].lines, 2)

	err := write(d, "append", feed(contactBatch(5, 1), contactBatch(5, 1)))
	require.ErrorContains(t, err, "duplicate key")
}

func TestMergeRefusals(t *testing.T) {
	d := setup(t, newFake(), "")
	run := func(table, strategy string, cols ...string) error {
		var sc schema.TableSchema
		for _, c := range cols {
			sc.Columns = append(sc.Columns, schema.Column{Name: c})
		}
		_, err := d.plan(context.Background(), table, strategy, &sc, nil)
		return err
	}
	require.ErrorContains(t, run("Mentions", "merge", "_from", "_to", "w"), "duplicate edge")
	require.ErrorContains(t, run("Note", "merge", "body"), "no @key")
	require.ErrorContains(t, run("Contact", "merge", "contact_id", "n"), "erased")
	require.ErrorContains(t, run("Contact", "merge", "contact_id", "email"), "required property Contact.n")
	require.ErrorContains(t, run("WorksAt", "append", "role"), "endpoint column _from")
	require.ErrorContains(t, run("Contact", "append", "contact_id", "n", "nope"), "not a property")
	require.ErrorContains(t, run("Contact", "delete", "contact_id", "n"), "not supported")
	require.NoError(t, run("Contact", "merge", "contact_id", "email", "n"))
	require.NoError(t, run("Contact", "append", "contact_id", "n", "_ingestr_run_id"))
}

func TestReplaceRefusedWhenEdgesReferenceTheNode(t *testing.T) {
	f := newFake()
	f.counts["WorksAt"] = 3
	d := setup(t, f, "")
	err := write(d, "replace", feed(contactBatch(0, 1)))
	require.ErrorContains(t, err, "edge type WorksAt holds 3 edges")
	require.Empty(t, f.loads)
}

func TestReplaceStagesOnABranch(t *testing.T) {
	f := newFake()
	d := setup(t, f, "")
	require.NoError(t, write(d, "replace", feed(contactBatch(0, 9000))))
	require.Len(t, f.loads, 2)
	require.Equal(t, "overwrite", f.loads[0].mode)
	require.Equal(t, "merge", f.loads[1].mode)
	require.NotEqual(t, "main", f.loads[0].branch)
	require.Equal(t, f.loads[0].branch, f.loads[1].branch)
	require.Equal(t, 1, f.merges)
	require.Equal(t, map[string]bool{"main": true}, f.branches, "the staging branch is deleted")

	err := write(d, "replace", feed())
	require.ErrorContains(t, err, "zero source rows")
}

func TestLostAppendResponseIsReconciledNotDuplicated(t *testing.T) {
	f := newFake()
	f.dropResponse[0] = true
	d := setup(t, f, "")
	require.NoError(t, write(d, "append", feed(contactBatch(0, 10))))
	require.Len(t, f.loads, 1, "the chunk landed, the history check found it, no second append was sent")
}

func TestLostResponseThenLateLandingIsDetectedByKeyConflict(t *testing.T) {
	f := newFake()
	d := setup(t, f, "")
	srv := f
	_ = srv
	// first response lost and its commit invisible to the history check
	f.dropResponse[0] = true
	orig := f.handler(t)
	hide := true
	srvr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hide && strings.HasSuffix(r.URL.Path, "/commits") {
			_, _ = w.Write([]byte(`{"commits":[{"graph_commit_id":"c0"}]}`))
			return
		}
		orig.ServeHTTP(w, r)
	}))
	defer srvr.Close()
	d = New()
	require.NoError(t, d.Connect(context.Background(), "omnigraph://"+strings.TrimPrefix(srvr.URL, "http://")+"/g?secure=false&token=tok"))
	hide = true
	err := write(d, "append", feed(contactBatch(0, 4)))
	require.ErrorContains(t, err, "key_conflict")
}

func TestUnkeyedAppendIsNeverRetried(t *testing.T) {
	f := newFake()
	f.dropResponse[0] = true
	d := setup(t, f, "")
	sch := arrow.NewSchema([]arrow.Field{{Name: "body", Type: arrow.BinaryTypes.String}}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), sch)
	b.Field(0).(*array.StringBuilder).Append("x")
	rec := b.NewRecordBatch()
	err := d.WriteParallel(context.Background(), feed(rec), destination.WriteOptions{Table: "Note", Strategy: "append", Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "body"}}}})
	require.ErrorContains(t, err, "outcome unknown")
	require.Len(t, f.loads, 1)
}

func TestEdgeEnvelope(t *testing.T) {
	f := newFake()
	d := setup(t, f, "")
	sch := arrow.NewSchema([]arrow.Field{{Name: "_from", Type: arrow.BinaryTypes.String}, {Name: "_to", Type: arrow.BinaryTypes.String}, {Name: "role", Type: arrow.BinaryTypes.String}}, nil)
	b := array.NewRecordBuilder(memory.NewGoAllocator(), sch)
	for _, s := range []string{"a", "b", "r"} {
		_ = s
	}
	b.Field(0).(*array.StringBuilder).Append("a")
	b.Field(1).(*array.StringBuilder).Append("b")
	b.Field(2).(*array.StringBuilder).Append("r")
	err := d.WriteParallel(context.Background(), feed(b.NewRecordBatch()), destination.WriteOptions{Table: "WorksAt", Strategy: "merge", Schema: &schema.TableSchema{Columns: []schema.Column{{Name: "_from"}, {Name: "_to"}, {Name: "role"}}}, PrimaryKeys: []string{"_from", "_to"}})
	require.NoError(t, err)
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(f.loads[0].lines[0])
	require.JSONEq(t, `{"edge":"WorksAt","from":"a","to":"b","data":{"role":"r"}}`, buf.String())
}
