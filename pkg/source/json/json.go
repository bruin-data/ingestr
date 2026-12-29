package json

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

type JSONSource struct {
	filePath string
}

func NewJSONSource() *JSONSource {
	return &JSONSource{}
}

func (s *JSONSource) Schemes() []string {
	return []string{"json"}
}

func (s *JSONSource) Connect(ctx context.Context, uri string) error {
	filePath := extractFilePath(uri)
	if filePath == "" {
		return fmt.Errorf("invalid JSON URI: %s", uri)
	}

	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("failed to access JSON file: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("path is a directory, not a file: %s", filePath)
	}

	s.filePath = filePath
	config.Debug("[JSON] Connected to file: %s", filePath)
	return nil
}

func extractFilePath(uri string) string {
	for _, prefix := range []string{"json://", "json:"} {
		if strings.HasPrefix(uri, prefix) {
			path := strings.TrimPrefix(uri, prefix)
			path = strings.TrimPrefix(path, "//")
			return path
		}
	}
	return ""
}

func (s *JSONSource) Close(ctx context.Context) error {
	return nil
}

func (s *JSONSource) HandlesIncrementality() bool {
	return false
}

func (s *JSONSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	strategy := req.Strategy
	if strategy == "" {
		strategy = config.StrategyReplace
	}

	return &source.DynamicSourceTable{
		TableName:           req.Name,
		TablePrimaryKeys:    req.PrimaryKeys,
		TableIncrementalKey: req.IncrementalKey,
		TableStrategy:       strategy,
		KnownSchema:         false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("JSON does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, opts)
		},
	}, nil
}

func (s *JSONSource) read(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	startTotal := time.Now()
	config.Debug("[JSON] Starting read from file: %s", s.filePath)

	batchSize := opts.PageSize
	if batchSize <= 0 {
		batchSize = 10000
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		data, err := os.ReadFile(s.filePath)
		if err != nil {
			results <- source.RecordBatchResult{Err: fmt.Errorf("failed to read JSON file: %w", err)}
			return
		}

		var items []map[string]interface{}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if err := decoder.Decode(&items); err != nil {
			results <- source.RecordBatchResult{Err: fmt.Errorf("failed to parse JSON array: %w", err)}
			return
		}
		if err := decoder.Decode(&struct{}{}); err != io.EOF {
			if err == nil {
				err = fmt.Errorf("multiple JSON values")
			}
			results <- source.RecordBatchResult{Err: fmt.Errorf("failed to parse JSON array: %w", err)}
			return
		}

		if len(items) == 0 {
			config.Debug("[JSON] Empty array, no records to process")
			return
		}

		limit := len(items)
		if opts.Limit > 0 && opts.Limit < limit {
			limit = opts.Limit
		}
		items = items[:limit]

		batchNum := 0
		totalRows := 0

		var batch []map[string]interface{}
		var accBytes int64
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
			if err != nil {
				return fmt.Errorf("failed to convert to Arrow: %w", err)
			}
			batchNum++
			totalRows += len(batch)
			config.Debug("[JSON] Batch %d: %d items (total: %d)", batchNum, len(batch), totalRows)
			results <- source.RecordBatchResult{Batch: record}
			batch = nil
			accBytes = 0
			return nil
		}

		for _, row := range items {
			if opts.MaxBatchBytes > 0 {
				rowBytes := arrowconv.RowBytes(row)
				if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
					if err := flush(); err != nil {
						results <- source.RecordBatchResult{Err: err}
						return
					}
				}
				accBytes += rowBytes
			}
			batch = append(batch, row)
			if len(batch) >= batchSize {
				if err := flush(); err != nil {
					results <- source.RecordBatchResult{Err: err}
					return
				}
			}
		}
		if err := flush(); err != nil {
			results <- source.RecordBatchResult{Err: err}
			return
		}

		config.Debug("[JSON] Total: %d items in %d batches, read time: %v", totalRows, batchNum, time.Since(startTotal))
	}()

	return results, nil
}

var _ source.Source = (*JSONSource)(nil)
