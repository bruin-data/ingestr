package omnigraph

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/bruin-data/ingestr/internal/config"
	og "github.com/bruin-data/ingestr/internal/omnigraph"
	"github.com/bruin-data/ingestr/pkg/destination"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	maxReplays    = 3
	maxCommitScan = 200
)

type Destination struct {
	client *og.Client
	cfg    *og.Config
	schema *og.Schema
}

func New() *Destination { return &Destination{} }

func (d *Destination) Schemes() []string { return []string{"omnigraph"} }
func (d *Destination) GetScheme() string { return "omnigraph" }

func (d *Destination) IsReverseETL()             {}
func (d *Destination) RequiresVerbatimColumns()  {}
func (d *Destination) RequiresExplicitStrategy() {}

func (d *Destination) Connect(ctx context.Context, uri string) error {
	cfg, err := og.ParseURI(uri)
	if err != nil {
		return err
	}
	d.cfg = cfg
	d.client = og.NewClient(cfg)
	sch, err := d.client.Schema(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the graph schema from omnigraph: %w", err)
	}
	d.schema = sch
	config.Debug("[OMNIGRAPH DEST] connected to %s graph %s branch %s (%d types)", cfg.BaseURL, cfg.Graph, cfg.Branch, len(sch.Types))
	return nil
}

func (d *Destination) Close(context.Context) error { return nil }

func (d *Destination) CheckConnection(ctx context.Context) error {
	_, err := d.client.Schema(ctx)
	return err
}

func (d *Destination) SupportsReplaceStrategy() bool      { return true }
func (d *Destination) SupportsAppendStrategy() bool       { return true }
func (d *Destination) SupportsMergeStrategy() bool        { return true }
func (d *Destination) SupportsDeleteInsertStrategy() bool { return false }
func (d *Destination) SupportsSCD2Strategy() bool         { return false }
func (d *Destination) SupportsAtomicSwap() bool           { return false }

// GetTableSchema reports no table: the pipeline would otherwise pad a source
// that lacks a property with a null column, and a merge would then erase that
// property without the destination being able to tell. PrepareTable validates
// the source columns against the graph schema itself.
func (d *Destination) GetTableSchema(context.Context, string) (*schema.TableSchema, error) {
	return nil, nil
}

var errUnsupported = errors.New("is not supported by the omnigraph destination")

func (d *Destination) SwapTable(context.Context, destination.SwapOptions) error {
	return fmt.Errorf("table swap %w: replace runs on a staging branch", errUnsupported)
}

func (d *Destination) MergeTable(context.Context, destination.MergeOptions) error {
	return fmt.Errorf("staged merge %w: merge writes by key directly", errUnsupported)
}

func (d *Destination) DeleteInsertTable(context.Context, destination.DeleteInsertOptions) error {
	return fmt.Errorf("delete+insert %w", errUnsupported)
}

func (d *Destination) SCD2Table(context.Context, destination.SCD2Options) error {
	return fmt.Errorf("scd2 %w", errUnsupported)
}

func (d *Destination) DropTable(context.Context, string) error {
	return fmt.Errorf("dropping a type %w: change the schema with omnigraph schema apply or cluster apply", errUnsupported)
}

func (d *Destination) Exec(context.Context, string, ...interface{}) error {
	return fmt.Errorf("exec %w", errUnsupported)
}

func (d *Destination) BeginTransaction(context.Context) (destination.Transaction, error) {
	return nil, fmt.Errorf("transactions %w", errUnsupported)
}

type plan struct {
	typ      *og.Type
	strategy string
	// cols is the ordered list of source columns that become properties.
	cols []string
}

// PrepareTable validates that the load can run. Omnigraph does not create
// types from a load: the schema is applied separately.
func (d *Destination) PrepareTable(ctx context.Context, opts destination.PrepareOptions) error {
	_, err := d.plan(ctx, opts.Table, opts.Strategy, opts.Schema, opts.PrimaryKeys)
	return err
}

func (d *Destination) plan(ctx context.Context, table, strategy string, src *schema.TableSchema, primaryKeys []string) (*plan, error) {
	t, err := d.schema.Lookup(table)
	if err != nil {
		return nil, err
	}
	switch strategy {
	case "append", "merge", "replace":
	case "":
		return nil, fmt.Errorf("omnigraph needs an explicit --incremental-strategy: append, merge or replace")
	default:
		return nil, fmt.Errorf("the %s strategy %w; use append, merge or replace", strategy, errUnsupported)
	}
	if src == nil {
		return nil, fmt.Errorf("omnigraph destination needs the source schema")
	}

	have := map[string]bool{}
	for _, c := range src.Columns {
		have[c.Name] = true
	}
	p := &plan{typ: t, strategy: strategy}
	if t.IsEdge {
		for _, e := range []string{og.EdgeFrom, og.EdgeTo} {
			if !have[e] {
				return nil, fmt.Errorf("edge type %s needs the endpoint column %s in the source (the key of the %s node); add it with a SQL alias", t.Name, e, map[string]string{og.EdgeFrom: t.From, og.EdgeTo: t.To}[e])
			}
		}
	}
	for _, c := range src.Columns {
		if t.IsEdge && (c.Name == og.EdgeFrom || c.Name == og.EdgeTo) || isFrameworkColumn(c.Name) {
			continue
		}
		prop, ok := t.Prop(c.Name)
		if !ok {
			return nil, fmt.Errorf("column %q is not a property of %s %s; Omnigraph does not create properties from a load (declared: %s)", c.Name, kindName(t), t.Name, propNames(t))
		}
		if prop.Type.Kind == og.KBlob {
			return nil, fmt.Errorf("property %s.%s is a Blob; the omnigraph destination does not load Blob properties", t.Name, c.Name)
		}
		p.cols = append(p.cols, c.Name)
	}
	for _, prop := range t.Props {
		if !have[prop.Name] && !prop.Nullable && prop.Type.Kind != og.KBlob {
			return nil, fmt.Errorf("required property %s.%s is missing from the source columns", t.Name, prop.Name)
		}
	}

	switch strategy {
	case "merge":
		if !t.Keyed() {
			if t.IsEdge {
				return nil, fmt.Errorf("merge into edge type %s is refused: it has no @key(@src, @dst), so every merge would insert a duplicate edge; declare the key when the edge type is created, or use replace", t.Name)
			}
			return nil, fmt.Errorf("merge into node type %s is refused: it has no @key, so rows cannot be matched", t.Name)
		}
		want := og.PrimaryKeys(t)
		if len(primaryKeys) > 0 && !sameSet(primaryKeys, want) {
			return nil, fmt.Errorf("--primary-key %v does not match the @key of %s, which is %v", primaryKeys, t.Name, want)
		}
		if !d.cfg.AllowPartialMerge {
			var missing []string
			for _, prop := range t.Props {
				if !have[prop.Name] && prop.Type.Kind != og.KBlob {
					missing = append(missing, prop.Name)
				}
			}
			if len(missing) > 0 {
				return nil, fmt.Errorf("merge into %s without the properties %v is refused: Omnigraph merge replaces the whole entity, so the omitted properties would be erased on every matched row; select them, or add allow_partial_merge=true to accept the erasure", t.Name, missing)
			}
		}
	case "replace":
		if !t.IsEdge {
			counts, err := d.client.EntityCounts(ctx, d.cfg.Branch)
			if err != nil {
				return nil, fmt.Errorf("failed to read entity counts: %w", err)
			}
			for _, e := range d.schema.Types {
				if e.IsEdge && (e.From == t.Name || e.To == t.Name) && counts[e.Name] > 0 {
					return nil, fmt.Errorf("replace of node type %s is refused: edge type %s holds %d edges that reference it, and Omnigraph rejects a load that removes an endpoint of a committed edge; replace %s first (or empty it), or use merge", t.Name, e.Name, counts[e.Name], e.Name)
				}
			}
		}
	case "append":
		if len(primaryKeys) > 0 && !t.Keyed() {
			config.Debug("[OMNIGRAPH DEST] %s has no @key; append cannot detect a retried duplicate", t.Name)
		}
	}
	return p, nil
}

func isFrameworkColumn(name string) bool {
	return strings.HasPrefix(name, "_ingestr_") || strings.HasPrefix(name, "_dlt_")
}

func kindName(t *og.Type) string {
	if t.IsEdge {
		return "edge type"
	}
	return "node type"
}

func propNames(t *og.Type) string {
	var n []string
	for _, p := range t.Props {
		n = append(n, p.Name)
	}
	return strings.Join(n, ", ")
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

func (d *Destination) Write(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	return d.WriteParallel(ctx, records, opts)
}

// WriteParallel writes sequentially: Omnigraph serialises commits on a branch,
// and ordering matters for replace.
func (d *Destination) WriteParallel(ctx context.Context, records <-chan source.RecordBatchResult, opts destination.WriteOptions) error {
	p, err := d.plan(ctx, opts.Table, opts.Strategy, opts.Schema, opts.PrimaryKeys)
	if err != nil {
		drain(records)
		return err
	}
	w := &writer{d: d, p: p, table: opts.Table, primaryKeys: opts.PrimaryKeys}
	err = w.run(ctx, records)
	if err != nil {
		drain(records)
	}
	return err
}

func drain(records <-chan source.RecordBatchResult) {
	for r := range records {
		if r.Batch != nil {
			r.Batch.Release()
		}
	}
}

type writer struct {
	d           *Destination
	p           *plan
	table       string
	primaryKeys []string

	branch string
	staged bool
	head   string
	mode   string

	chunk   chunk
	commits int
	rows    int64
}

type chunk struct {
	lines   [][]byte
	keys    []string
	byKey   map[string]int
	bytes   int
	rowsOut int
}

func (c *chunk) reset() {
	c.lines, c.keys, c.bytes = c.lines[:0], c.keys[:0], 0
	c.byKey = nil
}

func (w *writer) run(ctx context.Context, records <-chan source.RecordBatchResult) (err error) {
	cfg := w.d.cfg
	stage := w.p.strategy == "replace" || cfg.Atomic
	w.branch = cfg.Branch
	started := false

	defer func() {
		if w.staged {
			cctx := context.WithoutCancel(ctx)
			if err != nil {
				if derr := w.d.client.DeleteBranch(cctx, w.branch); derr != nil {
					config.Debug("[OMNIGRAPH DEST] failed to delete staging branch %s: %v", w.branch, derr)
				}
			}
		}
	}()

	begin := func() error {
		if started {
			return nil
		}
		started = true
		if stage {
			if err := w.openStage(ctx); err != nil {
				return err
			}
		}
		w.mode = w.firstMode()
		h, err := w.d.client.Head(ctx, w.branch)
		if err != nil {
			return fmt.Errorf("failed to read the head of branch %s: %w", w.branch, err)
		}
		w.head = h
		return nil
	}

	for r := range records {
		if r.Err != nil {
			return r.Err
		}
		if r.Batch == nil {
			continue
		}
		if r.Batch.NumRows() == 0 {
			r.Batch.Release()
			continue
		}
		if !started {
			p, err := w.d.plan(ctx, w.table, w.p.strategy, batchSchema(r.Batch), w.primaryKeys)
			if err != nil {
				r.Batch.Release()
				return err
			}
			w.p = p
		}
		if err := begin(); err != nil {
			r.Batch.Release()
			return err
		}
		err := w.addBatch(ctx, r.Batch)
		r.Batch.Release()
		if err != nil {
			return err
		}
	}
	if !started {
		if w.p.strategy == "replace" {
			return fmt.Errorf("replace of %s with zero source rows is refused: Omnigraph cannot truncate a type through a load", w.p.typ.Name)
		}
		return nil
	}
	if err := w.flush(ctx); err != nil {
		return err
	}
	if w.staged {
		if err := w.publishStage(ctx); err != nil {
			return err
		}
	}
	config.Debug("[OMNIGRAPH DEST] %s: %d rows in %d commits", w.p.typ.Name, w.rows, w.commits)
	return nil
}

func (w *writer) firstMode() string {
	switch w.p.strategy {
	case "replace":
		return "overwrite"
	case "merge":
		return "merge"
	}
	return "append"
}

func (w *writer) followMode() string {
	if w.p.strategy == "replace" {
		if w.p.typ.Keyed() {
			return "merge"
		}
		return "append"
	}
	return w.firstMode()
}

func (w *writer) openStage(ctx context.Context) error {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := fmt.Sprintf("ingestr/%s/%s", w.p.typ.Name, hex.EncodeToString(rnd[:]))
	c := w.d.client
	if _, err := c.CreateBranch(ctx, name, w.d.cfg.Branch, ""); err != nil {
		if !og.IsOutcomeUnknown(err) {
			return fmt.Errorf("failed to create staging branch %s: %w", name, err)
		}
		exists, qerr := c.BranchExists(ctx, name)
		if qerr != nil || !exists {
			return fmt.Errorf("failed to create staging branch %s: %w", name, err)
		}
	}
	w.branch, w.staged = name, true
	return nil
}

func (w *writer) publishStage(ctx context.Context) error {
	c := w.d.client
	var err error
	mergeStart := time.Now()
	for i := 0; i < maxReplays; i++ {
		err = c.MergeBranch(ctx, w.branch, w.d.cfg.Branch)
		if err == nil || !og.IsOutcomeUnknown(err) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("failed to merge staging branch %s into %s: %w", w.branch, w.d.cfg.Branch, err)
	}
	config.Debug("[OMNIGRAPH DEST] merged staging branch %s into %s in %v", w.branch, w.d.cfg.Branch, time.Since(mergeStart))
	stage := w.branch
	w.staged = false
	if err := c.DeleteBranch(ctx, stage); err != nil {
		config.Debug("[OMNIGRAPH DEST] merged, but could not delete staging branch %s: %v", stage, err)
	}
	return nil
}

func (w *writer) addBatch(ctx context.Context, b arrow.RecordBatch) error {
	t := w.p.typ
	cols := make(map[string]arrow.Array, b.NumCols())
	for i := 0; i < int(b.NumCols()); i++ {
		cols[b.ColumnName(i)] = b.Column(i)
	}
	maxRows, maxBytes := w.d.cfg.BatchRows, w.d.cfg.BatchBytes
	var buf bytes.Buffer
	for row := 0; row < int(b.NumRows()); row++ {
		data := make(map[string]any, len(w.p.cols))
		for _, name := range w.p.cols {
			prop, _ := t.Prop(name)
			v, err := og.Encode(cols[name], row, prop.Type)
			if err != nil {
				return fmt.Errorf("%s.%s row %d: %w", t.Name, name, w.rows+int64(w.chunk.rowsOut), err)
			}
			if v != nil {
				data[name] = v
			}
		}
		env := map[string]any{"data": data}
		var from, to any
		if t.IsEdge {
			var err error
			if from, err = og.Encode(cols[og.EdgeFrom], row, og.PropType{Kind: og.KString}); err != nil {
				return fmt.Errorf("%s.%s: %w", t.Name, og.EdgeFrom, err)
			}
			if to, err = og.Encode(cols[og.EdgeTo], row, og.PropType{Kind: og.KString}); err != nil {
				return fmt.Errorf("%s.%s: %w", t.Name, og.EdgeTo, err)
			}
			if from == nil || to == nil {
				return fmt.Errorf("edge %s row %d has a null endpoint", t.Name, w.rows+int64(w.chunk.rowsOut))
			}
			env["edge"], env["from"], env["to"] = t.Name, from, to
		} else {
			env["type"] = t.Name
		}
		buf.Reset()
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(env); err != nil {
			return err
		}
		line := bytes.TrimRight(buf.Bytes(), "\n")
		if len(line) > maxBytes {
			return fmt.Errorf("one %s row is %d bytes, over batch_bytes=%d", t.Name, len(line), maxBytes)
		}
		if w.chunk.bytes+len(line)+1 > maxBytes || len(w.chunk.lines) >= maxRows {
			if err := w.flush(ctx); err != nil {
				return err
			}
		}
		key := ""
		if t.Keyed() {
			key = w.rowKey(from, to, data)
		}
		if err := w.chunk.add(append([]byte(nil), line...), key, w.mode); err != nil {
			return fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	return nil
}

func (w *writer) rowKey(from, to any, data map[string]any) string {
	var parts []any
	for _, k := range w.p.typ.Key {
		switch k {
		case "@src":
			parts = append(parts, from)
		case "@dst":
			parts = append(parts, to)
		default:
			parts = append(parts, data[k])
		}
	}
	return canonical(parts)
}

func canonical(v any) string {
	b, _ := json.Marshal(v)
	var back any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&back) != nil {
		return string(b)
	}
	out, _ := json.Marshal(back)
	return string(out)
}

func (c *chunk) add(line []byte, key, mode string) error {
	if key != "" {
		if c.byKey == nil {
			c.byKey = map[string]int{}
		}
		if i, dup := c.byKey[key]; dup {
			if mode == "append" {
				return fmt.Errorf("duplicate key %s in the source; append requires unique keys (use merge to keep the last row)", key)
			}
			c.bytes += len(line) - len(c.lines[i])
			c.lines[i] = line
			return nil
		}
		c.byKey[key] = len(c.lines)
	}
	c.lines = append(c.lines, line)
	c.keys = append(c.keys, key)
	c.bytes += len(line) + 1
	return nil
}

func (w *writer) flush(ctx context.Context) error {
	if len(w.chunk.lines) == 0 {
		return nil
	}
	body := append(bytes.Join(w.chunk.lines, []byte("\n")), '\n')
	n := len(w.chunk.lines)
	mode := w.mode
	commitStart := time.Now()
	res, err := w.load(ctx, mode, body)
	if err != nil {
		return fmt.Errorf("commit %d (%d %s rows, mode %s) failed: %w", w.commits+1, n, w.p.typ.Name, mode, err)
	}
	if res != "" {
		w.head = res
	}
	w.commits++
	w.rows += int64(n)
	config.Debug("[OMNIGRAPH DEST] commit %d: %d %s rows, mode %s, %v", w.commits, n, w.p.typ.Name, mode, time.Since(commitStart))
	w.chunk.reset()
	w.mode = w.followMode()
	return nil
}

// load sends one chunk and returns the commit it published. An uncertain
// outcome is reconciled against the graph: merge and overwrite are replayed,
// because replaying them lands the same state; a keyed append is first checked
// against the branch history and then retried, relying on key_conflict to
// detect a copy that landed late; an unkeyed append is never retried.
func (w *writer) load(ctx context.Context, mode string, body []byte) (string, error) {
	c := w.d.client
	var lastErr error
	for attempt := 0; attempt <= maxReplays; attempt++ {
		res, err := c.Load(ctx, w.branch, "", mode, body)
		if err == nil {
			if res.Commit != nil {
				return res.Commit.ID, nil
			}
			return "", nil
		}
		lastErr = err
		if mode == "append" && w.p.typ.Keyed() && og.IsCode(err, "key_conflict") && attempt > 0 {
			landed, id, rerr := w.reconcile(ctx)
			if rerr != nil {
				return "", fmt.Errorf("append hit key_conflict after an uncertain attempt and the history check failed: %w", rerr)
			}
			if landed {
				return id, nil
			}
			return "", fmt.Errorf("append hit key_conflict after an uncertain attempt, but no commit of this chunk is in the history of %s; the keys were written by someone else: %w", w.branch, err)
		}
		if !og.IsOutcomeUnknown(err) {
			return "", err
		}
		if mode == "append" {
			if !w.p.typ.Keyed() {
				return "", fmt.Errorf("outcome unknown and %s has no @key, so the append cannot be checked or retried safely; inspect branch %s since commit %s before re-running: %w", w.p.typ.Name, w.branch, w.head, err)
			}
			landed, id, rerr := w.reconcile(ctx)
			if rerr != nil {
				return "", fmt.Errorf("outcome unknown and the history check failed: %v: %w", rerr, err)
			}
			if landed {
				return id, nil
			}
		}
	}
	return "", fmt.Errorf("giving up after %d uncertain attempts: %w", maxReplays+1, lastErr)
}

// reconcile reports whether a commit newer than w.head inserted exactly the
// keys of the pending chunk.
func (w *writer) reconcile(ctx context.Context) (bool, string, error) {
	c := w.d.client
	commits, found, err := c.CommitsSince(ctx, w.branch, w.head, maxCommitScan)
	if err != nil {
		return false, "", err
	}
	if !found {
		return false, "", fmt.Errorf("commit %s is no longer within the last %d commits of %s", w.head, maxCommitScan, w.branch)
	}
	want := map[string]bool{}
	for _, k := range w.chunk.keys {
		want[k] = true
	}
	for _, cm := range commits {
		changes, err := c.CommitChanges(ctx, cm.ID)
		if err != nil {
			return false, "", err
		}
		got := map[string]bool{}
		other := false
		for _, ch := range changes {
			if ch.Type.Name != w.p.typ.Name || ch.Op != "insert" || ch.After == nil {
				other = true
				break
			}
			got[w.changeKey(ch)] = true
		}
		if !other && len(got) == len(want) && sameKeys(got, want) {
			return true, cm.ID, nil
		}
	}
	return false, "", nil
}

func (w *writer) changeKey(ch og.EntityChange) string {
	var parts []any
	for _, k := range w.p.typ.Key {
		switch k {
		case "@src":
			parts = append(parts, ch.After.Endpoints.Src)
		case "@dst":
			parts = append(parts, ch.After.Endpoints.Dst)
		default:
			var v any
			dec := json.NewDecoder(bytes.NewReader(ch.After.Properties[k]))
			dec.UseNumber()
			_ = dec.Decode(&v)
			parts = append(parts, v)
		}
	}
	return canonical(parts)
}

func sameKeys(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

var (
	_ destination.ReverseETLDestination       = (*Destination)(nil)
	_ destination.VerbatimColumnsDestination  = (*Destination)(nil)
	_ destination.ExplicitStrategyDestination = (*Destination)(nil)
)

// batchSchema lists the columns a batch really carries, which can be fewer
// than the schema the pipeline planned with (for example after
// --sql-exclude-columns).
func batchSchema(b arrow.RecordBatch) *schema.TableSchema {
	ts := &schema.TableSchema{}
	for i := 0; i < int(b.NumCols()); i++ {
		ts.Columns = append(ts.Columns, schema.Column{Name: b.ColumnName(i)})
	}
	return ts
}
