package omnigraph

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	og "github.com/bruin-data/ingestr/internal/omnigraph"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	defaultPageSize = 10000
	maxQueryPage    = 5000
)

type Source struct {
	client *og.Client
	cfg    *og.Config
	schema *og.Schema
}

func New() *Source { return &Source{} }

func (s *Source) Schemes() []string           { return []string{"omnigraph"} }
func (s *Source) HandlesIncrementality() bool { return false }

func (s *Source) Connect(ctx context.Context, uri string) error {
	cfg, err := og.ParseURI(uri)
	if err != nil {
		return err
	}
	s.cfg = cfg
	s.client = og.NewClient(cfg)
	sch, err := s.client.Schema(ctx)
	if err != nil {
		return fmt.Errorf("failed to read the graph schema from omnigraph: %w", err)
	}
	s.schema = sch
	config.Debug("[OMNIGRAPH] connected to %s graph %s branch %s (%d types)", cfg.BaseURL, cfg.Graph, cfg.Branch, len(sch.Types))
	return nil
}

func (s *Source) Close(context.Context) error { return nil }

// GetTable exposes one node or edge type as a table. A node table has one
// column per property; an edge table has _from and _to, the keys of its
// endpoints, then one column per property.
func (s *Source) GetTable(_ context.Context, req source.TableRequest) (source.SourceTable, error) {
	t, err := s.schema.Lookup(req.Name)
	if err != nil {
		return nil, err
	}
	ts := og.TableSchema(t)

	incKey := req.IncrementalKey
	if incKey != "" {
		if t.IsEdge {
			return nil, fmt.Errorf("incremental extraction by %q is not available on edge type %s: edges have no property filter in a query; extract it in full", incKey, t.Name)
		}
		prop, ok := t.Prop(incKey)
		if !ok || (prop.Type.Kind != og.KDateTime && prop.Type.Kind != og.KDate) {
			return nil, fmt.Errorf("incremental key %q must be a Date or DateTime property of %s", incKey, t.Name)
		}
		if !t.Keyed() {
			config.Debug("[OMNIGRAPH] %s has no @key; the incremental cursor pages on the entity id", t.Name)
		}
		ts.IncrementalKey = incKey
	}

	pks := ts.PrimaryKeys
	if len(req.PrimaryKeys) > 0 && len(pks) == 0 {
		pks = req.PrimaryKeys
	}
	strategy := config.StrategyReplace
	if len(pks) > 0 {
		strategy = config.StrategyMerge
	}
	if req.StrategySet {
		strategy = req.Strategy
	}

	return &source.DynamicSourceTable{
		TableName:           t.Name,
		TablePrimaryKeys:    pks,
		TableIncrementalKey: incKey,
		TableStrategy:       strategy,
		KnownSchema:         true,
		SchemaFn:            func(context.Context) (*schema.TableSchema, error) { return ts, nil },
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, t, ts, opts)
		},
	}, nil
}

func (s *Source) read(ctx context.Context, t *og.Type, ts *schema.TableSchema, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	cols := make([]schema.Column, 0, len(ts.Columns))
	for _, c := range ts.Columns {
		if !slices.ContainsFunc(opts.ExcludeColumns, func(x string) bool { return strings.EqualFold(x, c.Name) }) {
			cols = append(cols, c)
		}
	}
	page := opts.PageSize
	if page <= 0 {
		page = defaultPageSize
	}
	out := make(chan source.RecordBatchResult, 8)
	go func() {
		defer close(out)
		var err error
		if opts.IncrementalKey != "" && !t.IsEdge {
			err = s.readKeyset(ctx, t, cols, opts, page, out)
		} else {
			err = s.readExport(ctx, t, cols, page, out)
		}
		if err != nil {
			select {
			case out <- source.RecordBatchResult{Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	return out, nil
}

func send(ctx context.Context, out chan<- source.RecordBatchResult, cols []schema.Column, rows []map[string]interface{}) error {
	rec, err := arrowconv.ItemsToArrowRecordWithSchema(rows, cols, nil)
	if err != nil {
		return err
	}
	select {
	case out <- source.RecordBatchResult{Batch: rec}:
		return nil
	case <-ctx.Done():
		rec.Release()
		return ctx.Err()
	}
}

// readBranch returns the branch to export. With pin=true the source forks a
// branch at the head commit and reads that, so every type read in this run is
// served from one commit even while the graph is written; the returned
// cleanup deletes the fork.
func (s *Source) readBranch(ctx context.Context) (string, func(), error) {
	if !s.cfg.Pin {
		return s.cfg.Branch, func() {}, nil
	}
	head, err := s.client.Head(ctx, s.cfg.Branch)
	if err != nil {
		return "", nil, fmt.Errorf("failed to read the head of %s: %w", s.cfg.Branch, err)
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := "ingestr/pin/" + hex.EncodeToString(rnd[:])
	if _, err := s.client.CreateBranch(ctx, name, "", head); err != nil {
		return "", nil, fmt.Errorf("pin=true needs permission to create a branch at commit %s: %w", head, err)
	}
	config.Debug("[OMNIGRAPH] pinned %s at commit %s as branch %s", s.cfg.Branch, head, name)
	return name, func() {
		if err := s.client.DeleteBranch(context.WithoutCancel(ctx), name); err != nil {
			config.Debug("[OMNIGRAPH] failed to delete pin branch %s: %v", name, err)
		}
	}, nil
}

type exportRecord struct {
	ID   string                     `json:"id"`
	From string                     `json:"from"`
	To   string                     `json:"to"`
	Data map[string]json.RawMessage `json:"data"`
}

func (s *Source) readExport(ctx context.Context, t *og.Type, cols []schema.Column, page int, out chan<- source.RecordBatchResult) error {
	branch, cleanup, err := s.readBranch(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	body, err := s.client.Export(ctx, branch, []string{t.Name})
	if err != nil {
		return fmt.Errorf("failed to export %s: %w", t.Name, err)
	}
	defer func() { _ = body.Close() }()

	dec := json.NewDecoder(body)
	rows := make([]map[string]interface{}, 0, page)
	for {
		var rec exportRecord
		if err := dec.Decode(&rec); err != nil {
			if err == io.EOF {
				break
			}
			return fmt.Errorf("export of %s was cut off after the stream began (Omnigraph ends a failed export as a truncated body): %w", t.Name, err)
		}
		row := map[string]interface{}{}
		if t.IsEdge {
			row[og.EdgeFrom], row[og.EdgeTo] = rec.From, rec.To
		}
		for _, p := range t.Props {
			raw, ok := rec.Data[p.Name]
			if !ok {
				continue
			}
			v, err := og.Decode(raw, p.Type)
			if err != nil {
				if p.Type.Kind == og.KBlob {
					continue
				}
				return fmt.Errorf("%s.%s: %w", t.Name, p.Name, err)
			}
			row[p.Name] = v
		}
		rows = append(rows, row)
		if len(rows) >= page {
			if err := send(ctx, out, cols, rows); err != nil {
				return err
			}
			rows = make([]map[string]interface{}, 0, page)
		}
	}
	if len(rows) > 0 {
		return send(ctx, out, cols, rows)
	}
	return nil
}

// readKeyset pages a node type by (cursor, @id). Omnigraph queries have no
// offset, so each page resumes after the last (cursor, id) pair, and every page
// after the first is read at the commit the first page was served from.
func (s *Source) readKeyset(ctx context.Context, t *og.Type, cols []schema.Column, opts source.ReadOptions, page int, out chan<- source.RecordBatchResult) error {
	cursor, ok := t.Prop(opts.IncrementalKey)
	if !ok {
		return fmt.Errorf("incremental key %q is not a property of %s", opts.IncrementalKey, t.Name)
	}
	gqType := string(cursor.Type.Kind)
	if page > maxQueryPage {
		page = maxQueryPage
	}

	var proj []string
	var props []og.Property
	for _, c := range cols {
		p, ok := t.Prop(c.Name)
		if !ok {
			continue
		}
		props = append(props, p)
		proj = append(proj, "$n."+p.Name)
	}
	idCol := "__ingestr_id"
	proj = append(proj, "$n.@id as "+idCol)

	var conds []string
	params := map[string]any{}
	decls := []string{}
	if opts.IntervalStart != nil {
		conds = append(conds, fmt.Sprintf("$n.%s >= $lo", cursor.Name))
		decls = append(decls, "$lo: "+gqType)
		params["lo"] = og.FormatBound(*opts.IntervalStart, cursor.Type.Kind)
	}
	if opts.IntervalEnd != nil {
		conds = append(conds, fmt.Sprintf("$n.%s <= $hi", cursor.Name))
		decls = append(decls, "$hi: "+gqType)
		params["hi"] = og.FormatBound(*opts.IntervalEnd, cursor.Type.Kind)
	}
	build := func(withKeyset bool) string {
		c := slices.Clone(conds)
		d := slices.Clone(decls)
		if withKeyset {
			c = append(c, fmt.Sprintf("($n.%[1]s > $last or ($n.%[1]s = $last and $n.@id > $lastid))", cursor.Name))
			d = append(d, "$last: "+gqType, "$lastid: String")
		}
		match := "$n: " + t.Name
		if len(c) > 0 {
			match += "\n  " + strings.Join(c, " and ")
		}
		return fmt.Sprintf("query page(%s) { match { %s } return { %s } order { $n.%s asc, $n.@id asc } limit %d }",
			strings.Join(d, ", "), match, strings.Join(proj, ", "), cursor.Name, page)
	}
	first, next := build(false), build(true)

	snapshot := ""
	branch := s.cfg.Branch
	var lastCur any
	lastID := ""
	for pageNo := 0; ; pageNo++ {
		q, p := first, params
		if pageNo > 0 {
			q = next
			p = map[string]any{"last": lastCur, "lastid": lastID}
			for k, v := range params {
				p[k] = v
			}
		}
		res, err := s.client.Query(ctx, q, p, branch, snapshot)
		if err != nil {
			return fmt.Errorf("incremental read of %s page %d failed: %w", t.Name, pageNo+1, err)
		}
		if snapshot == "" {
			snapshot = res.CommitID
		}
		if len(res.Rows) == 0 {
			return nil
		}
		rows := make([]map[string]interface{}, 0, len(res.Rows))
		for _, raw := range res.Rows {
			var cells map[string]json.RawMessage
			if err := json.Unmarshal(raw, &cells); err != nil {
				return fmt.Errorf("unexpected row shape from omnigraph: %w", err)
			}
			row := map[string]interface{}{}
			for _, pr := range props {
				c, ok := cells["n."+pr.Name]
				if !ok {
					continue
				}
				v, err := og.Decode(c, pr.Type)
				if err != nil {
					return fmt.Errorf("%s.%s: %w", t.Name, pr.Name, err)
				}
				row[pr.Name] = v
			}
			rows = append(rows, row)
			_ = json.Unmarshal(cells[idCol], &lastID)
			if c, ok := cells["n."+cursor.Name]; ok {
				var cs string
				_ = json.Unmarshal(c, &cs)
				lastCur = cursorLiteral(cs, cursor.Type.Kind)
			}
		}
		if err := send(ctx, out, cols, rows); err != nil {
			return err
		}
		if len(res.Rows) < page {
			return nil
		}
	}
}

// cursorLiteral turns a value read back from a query into a parameter literal.
// Queries return DateTime without a zone or a trailing Z.
func cursorLiteral(s string, k og.Kind) string {
	if k == og.KDate {
		return s
	}
	for _, l := range []string{"2006-01-02T15:04:05.999999999", time.RFC3339Nano} {
		if t, err := time.ParseInLocation(l, s, time.UTC); err == nil {
			return og.FormatBound(t, k)
		}
	}
	return s
}
