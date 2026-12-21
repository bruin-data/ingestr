package cloudflare

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	logpullPath        = "/zones/{zone_id}/logs/received"
	logpullWindow      = time.Hour
	streamBatchRows    = 10000
	maxErrorBodyLength = 2000
)

var cursorPaths = []string{
	"result_info.cursor", "result_info.cursors.after", "result_info.next_cursor", "result_info.next_page_token",
	"result_info.continuation_token", "next_page_token", "next_cursor", "nextCursor", "continuation_token",
	"result.cursor", "result.next_cursor", "result.nextCursor", "result.next_page_token", "result.continuation_token",
}

func asAPIError(err error, target **apiError) bool {
	return errors.As(err, target)
}

func newAPIError(method string, status int, path string, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if len(msg) > maxErrorBodyLength {
		msg = msg[:maxErrorBodyLength] + "..."
	}
	return &apiError{method: method, status: status, path: path, body: msg}
}

func decodeJSON(body []byte) (interface{}, error) {
	var out interface{}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func lookup(v interface{}, path string) (interface{}, bool) {
	if path == "" {
		return v, true
	}
	cur := v
	for _, part := range strings.Split(path, ".") {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func intAt(v interface{}, path string) (int, bool) {
	raw, ok := lookup(v, path)
	if !ok {
		return 0, false
	}
	switch n := raw.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			f, ferr := n.Float64()
			if ferr != nil {
				return 0, false
			}
			return int(f), true
		}
		return int(i), true
	case float64:
		return int(n), true
	}
	return 0, false
}

// extractItems pulls the rows out of a decoded response body.
func extractItems(body interface{}, resultPath string) []map[string]interface{} {
	value, found := lookup(body, resultPath)
	if !found {
		root, ok := body.(map[string]interface{})
		if !ok {
			return nil
		}
		if _, envelope := root["success"]; envelope {
			return nil
		}
		return []map[string]interface{}{root}
	}
	switch v := value.(type) {
	case []interface{}:
		items := make([]map[string]interface{}, 0, len(v))
		for _, elem := range v {
			if m, ok := elem.(map[string]interface{}); ok {
				items = append(items, m)
			} else if elem != nil {
				items = append(items, map[string]interface{}{"value": elem})
			}
		}
		return items
	case map[string]interface{}:
		return []map[string]interface{}{v}
	case nil:
		return nil
	default:
		return []map[string]interface{}{{"value": v}}
	}
}

func envelopeError(body interface{}) error {
	root, ok := body.(map[string]interface{})
	if !ok {
		return nil
	}
	if success, ok := root["success"].(bool); ok && !success {
		errs, _ := json.Marshal(root["errors"])
		return fmt.Errorf("API returned success=false: %s", errs)
	}
	return nil
}

func (s *CloudflareSource) get(ctx context.Context, path string, query url.Values, accept string) ([]byte, string, error) {
	req := s.client.R(ctx).SetQueryParamValues(query)
	if accept != "" {
		req = req.SetHeader("Accept", accept)
	}
	resp, err := req.Get(path)
	if err != nil {
		return nil, "", fmt.Errorf("GET %s: %w", path, err)
	}
	if !resp.IsSuccess() {
		return nil, "", newAPIError("GET", resp.StatusCode(), path, resp.Body())
	}
	return resp.Body(), resp.Header().Get("Content-Type"), nil
}

// fetchPages walks every page of an endpoint and hands each page's rows to emit.
func (s *CloudflareSource) fetchPages(ctx context.Context, ep *endpoint, path string, query url.Values, dynamic bool, emit func([]map[string]interface{}) error) error {
	switch ep.Format {
	case formatNDJSON:
		return s.streamNDJSON(ctx, path, query, emit)
	case formatCSV:
		return s.fetchCSV(ctx, path, query, emit)
	case formatText, formatBinary:
		return s.fetchRaw(ctx, path, query, emit)
	}

	pg := ep.Paging
	if pg == nil {
		pg = &paging{}
	}
	if dynamic {
		pg = &paging{Page: "page", Cursor: "cursor"}
	}
	query = cloneValues(query)
	size := 0
	if pg.Size != "" {
		if user := query.Get(pg.Size); user != "" {
			size, _ = strconv.Atoi(user)
		} else if pg.MaxSize > 0 {
			size = min(pg.MaxSize, maxPageSize)
			query.Set(pg.Size, strconv.Itoa(size))
		}
	}
	page := 1
	if pg.Page != "" && query.Get(pg.Page) != "" {
		page, _ = strconv.Atoi(query.Get(pg.Page))
	}
	offset := 0
	if pg.Offset != "" {
		offset, _ = strconv.Atoi(query.Get(pg.Offset))
	}
	startIndex := 1
	if v, err := strconv.Atoi(query.Get("startIndex")); err == nil && v > 0 {
		startIndex = v
	}
	lastCursor := ""
	lastFingerprint := ""

	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if n >= maxPages {
			config.Debug("[CLOUDFLARE] %s: stopping after %d pages", path, maxPages)
			return nil
		}

		raw, _, err := s.get(ctx, path, query, "")
		if err != nil {
			return err
		}
		body, err := decodeJSON(raw)
		if err != nil {
			return fmt.Errorf("failed to decode %s: %w", path, err)
		}
		if err := envelopeError(body); err != nil {
			return fmt.Errorf("GET %s: %w", path, err)
		}
		resultPath := ep.ResultPath
		if ep.Format == formatSCIM && resultPath == "" {
			resultPath = "Resources"
		}
		items := extractItems(body, resultPath)
		if len(items) == 0 {
			return nil
		}
		// An endpoint that ignores the paging param would otherwise repeat page one forever.
		fingerprint := pageFingerprint(items)
		if n > 0 && fingerprint == lastFingerprint {
			config.Debug("[CLOUDFLARE] %s: page %d repeats the previous page; stopping", path, n+1)
			return nil
		}
		lastFingerprint = fingerprint
		if err := emit(items); err != nil {
			return err
		}

		if pg.Cursor != "" {
			if next := findCursor(body); next != "" && next != lastCursor {
				lastCursor = next
				query.Set(pg.Cursor, next)
				if pg.Page != "" {
					query.Del(pg.Page)
				}
				continue
			}
			if lastCursor != "" || pg.Page == "" {
				return nil
			}
		}

		switch {
		case pg.Page != "":
			if !hasNextPage(body, page, size, len(items)) {
				return nil
			}
			page++
			query.Set(pg.Page, strconv.Itoa(page))
		case pg.Offset != "":
			offset += len(items)
			total, hasTotal := firstInt(body, "result_info.total_count", "result_info.total", "total", "result_info.count_total")
			if (hasTotal && offset >= total) || (!hasTotal && (size == 0 || len(items) < size)) {
				return nil
			}
			query.Set(pg.Offset, strconv.Itoa(offset))
		case pg.StartIndex:
			total, ok := intAt(body, "totalResults")
			if !ok || startIndex+len(items) > total {
				return nil
			}
			startIndex += len(items)
			query.Set("startIndex", strconv.Itoa(startIndex))
		default:
			return nil
		}
	}
}

func pageFingerprint(items []map[string]interface{}) string {
	first, _ := json.Marshal(items[0])
	last, _ := json.Marshal(items[len(items)-1])
	return fmt.Sprintf("%d:%s:%s", len(items), first, last)
}

func findCursor(body interface{}) string {
	for _, p := range cursorPaths {
		if v, ok := lookup(body, p); ok {
			if str := stringValue(v); str != "" {
				return str
			}
		}
	}
	return ""
}

func firstInt(body interface{}, paths ...string) (int, bool) {
	for _, p := range paths {
		if v, ok := intAt(body, p); ok {
			return v, true
		}
	}
	return 0, false
}

func hasNextPage(body interface{}, page, size, got int) bool {
	if total, ok := intAt(body, "result_info.total_pages"); ok && total > 0 {
		return page < total
	}
	if more, ok := lookup(body, "result_info.has_more"); ok {
		if b, isBool := more.(bool); isBool {
			return b
		}
	}
	perPage := size
	if pp, ok := intAt(body, "result_info.per_page"); ok && pp > 0 {
		perPage = pp
	}
	if total, ok := firstInt(body, "result_info.total_count", "result_info.total"); ok && perPage > 0 {
		return page*perPage < total
	}
	return perPage > 0 && got >= perPage
}

func (s *CloudflareSource) fetchCSV(ctx context.Context, path string, query url.Values, emit func([]map[string]interface{}) error) error {
	raw, _, err := s.get(ctx, path, query, "text/csv")
	if err != nil {
		return err
	}
	reader := csv.NewReader(bytes.NewReader(raw))
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to parse CSV from %s: %w", path, err)
	}
	var batch []map[string]interface{}
	for {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("failed to parse CSV from %s: %w", path, err)
		}
		row := make(map[string]interface{}, len(header))
		for i, col := range header {
			if i < len(record) {
				row[col] = record[i]
			}
		}
		batch = append(batch, row)
		if len(batch) >= streamBatchRows {
			if err := emit(batch); err != nil {
				return err
			}
			batch = nil
		}
	}
	if len(batch) > 0 {
		return emit(batch)
	}
	return nil
}

func (s *CloudflareSource) fetchRaw(ctx context.Context, path string, query url.Values, emit func([]map[string]interface{}) error) error {
	raw, contentType, err := s.get(ctx, path, query, "*/*")
	if err != nil {
		return err
	}
	row := map[string]interface{}{"content_type": contentType, "content_length": len(raw)}
	if utf8.Valid(raw) {
		row["content"] = string(raw)
		row["content_encoding"] = "utf-8"
	} else {
		row["content"] = base64.StdEncoding.EncodeToString(raw)
		row["content_encoding"] = "base64"
	}
	return emit([]map[string]interface{}{row})
}

// streamNDJSON reads newline-delimited JSON without buffering the whole response.
func (s *CloudflareSource) streamNDJSON(ctx context.Context, path string, query url.Values, emit func([]map[string]interface{}) error) error {
	if err := s.restLimiter.Wait(ctx); err != nil {
		return err
	}
	resp, err := s.client.Resty().R().
		SetContext(ctx).
		SetQueryParamsFromValues(query).
		SetHeader("Accept", "application/x-ndjson, application/json").
		SetDoNotParseResponse(true).
		Get(path)
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if !resp.IsSuccess() {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyLength))
		return newAPIError("GET", resp.StatusCode(), path, body)
	}

	reader := bufio.NewReaderSize(resp.Body, 1<<20)
	dec := json.NewDecoder(reader)
	dec.UseNumber()
	var batch []map[string]interface{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var row map[string]interface{}
		if err := dec.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("failed to decode NDJSON from %s: %w", path, err)
		}
		batch = append(batch, row)
		if len(batch) >= streamBatchRows {
			if err := emit(batch); err != nil {
				return err
			}
			batch = nil
		}
	}
	if len(batch) > 0 {
		return emit(batch)
	}
	return nil
}

// readLogpull pulls Logpull (logs/received) in one-hour windows, the API's maximum span.
func (s *CloudflareSource) readLogpull(ctx context.Context, path string, query url.Values, opts source.ReadOptions, emit func([]map[string]interface{}) error) error {
	query = cloneValues(query)
	if query.Get("fields") == "" {
		raw, _, err := s.get(ctx, path+"/fields", nil, "")
		if err != nil {
			return fmt.Errorf("failed to list Logpull fields: %w", err)
		}
		var fields map[string]interface{}
		if err := json.Unmarshal(raw, &fields); err != nil {
			return fmt.Errorf("failed to decode Logpull fields: %w", err)
		}
		names := make([]string, 0, len(fields))
		for name := range fields {
			names = append(names, name)
		}
		sort.Strings(names)
		query.Set("fields", strings.Join(names, ","))
	}
	if query.Get("timestamps") == "" {
		query.Set("timestamps", "rfc3339")
	}
	if query.Get("start") != "" || query.Get("end") != "" {
		return s.streamNDJSON(ctx, path, query, emit)
	}

	latest := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	end := latest
	if opts.IntervalEnd != nil && opts.IntervalEnd.Before(latest) {
		end = opts.IntervalEnd.UTC()
	}
	start := end.Add(-logpullWindow)
	if opts.IntervalStart != nil {
		start = opts.IntervalStart.UTC()
	}
	for w := start; w.Before(end); w = w.Add(logpullWindow) {
		wEnd := w.Add(logpullWindow)
		if wEnd.After(end) {
			wEnd = end
		}
		query.Set("start", w.Format(time.RFC3339))
		query.Set("end", wEnd.Format(time.RFC3339))
		if err := s.streamNDJSON(ctx, path, query, emit); err != nil {
			return err
		}
	}
	return nil
}

func emitRecords(ctx context.Context, items []map[string]interface{}, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	send := func(batch []map[string]interface{}) error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to convert rows to Arrow: %w", err)
		}
		select {
		case results <- source.RecordBatchResult{Batch: record}:
			return nil
		case <-ctx.Done():
			record.Release()
			return ctx.Err()
		}
	}
	if opts.MaxBatchBytes <= 0 {
		return send(items)
	}
	var batch []map[string]interface{}
	var accBytes int64
	for _, row := range items {
		rowBytes := arrowconv.RowBytes(row)
		if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
			if err := send(batch); err != nil {
				return err
			}
			batch = nil
			accBytes = 0
		}
		batch = append(batch, row)
		accBytes += rowBytes
	}
	return send(batch)
}
