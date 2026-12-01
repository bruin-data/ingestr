package jira

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/source"
	"golang.org/x/sync/errgroup"
)

// Jira leaves changes from the minute before a request out of /worklog/updated and /worklog/deleted,
// so an incremental run starts that much earlier to pick up what the previous run couldn't see.
const worklogChangeDelay = time.Minute

var worklogTimestampFields = []string{"created", "updated", "started"}

type worklogChange struct {
	WorklogID   int64 `json:"worklogId"`
	UpdatedTime int64 `json:"updatedTime"`
}

type worklogChangePage struct {
	LastPage bool            `json:"lastPage"`
	NextPage string          `json:"nextPage"`
	Until    int64           `json:"until"`
	Values   []worklogChange `json:"values"`
}

// readWorklogs lists worklog IDs changed since the interval start, fetches them in batches of up to
// 1000 IDs, then emits a tombstone (is_deleted=true) for every worklog deleted in the same window.
func (s *JiraSource) readWorklogs(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[JIRA] reading worklogs")

	var since int64
	if opts.IntervalStart != nil {
		since = max(opts.IntervalStart.Add(-worklogChangeDelay).UnixMilli(), 0)
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(parallelism)
	flush := func(ids []int64) {
		batch := slices.Clone(ids)
		g.Go(func() error {
			return s.emitWorklogs(gctx, batch, opts, results)
		})
	}

	var pending []int64
	scanErr := s.scanWorklogChanges(gctx, "/worklog/updated", "updated worklogs", since, opts.IntervalEnd, func(changes []worklogChange) error {
		for _, c := range changes {
			pending = append(pending, c.WorklogID)
		}
		for len(pending) >= worklogBatchSize {
			flush(pending[:worklogBatchSize])
			pending = pending[worklogBatchSize:]
		}
		return nil
	})
	if scanErr == nil && len(pending) > 0 {
		flush(pending)
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if scanErr != nil {
		return scanErr
	}

	deleted := 0
	err := s.scanWorklogChanges(ctx, "/worklog/deleted", "deleted worklogs", since, opts.IntervalEnd, func(changes []worklogChange) error {
		rows := make([]map[string]any, 0, len(changes))
		for _, c := range changes {
			deletedAt := time.UnixMilli(c.UpdatedTime).UTC()
			rows = append(rows, map[string]any{
				"id":         strconv.FormatInt(c.WorklogID, 10),
				"updated":    deletedAt,
				"is_deleted": true,
				"deleted_at": deletedAt,
			})
		}
		deleted += len(rows)
		return sendBatch(ctx, rows, "worklogs", opts, results)
	})
	if err != nil {
		return err
	}

	config.Debug("[JIRA] finished reading worklogs (%d deleted)", deleted)
	return nil
}

// scanWorklogChanges walks /worklog/updated or /worklog/deleted. Values come oldest first, so the scan
// stops at the first change after intervalEnd.
func (s *JiraSource) scanWorklogChanges(ctx context.Context, endpoint, label string, since int64, intervalEnd *time.Time, onPage func([]worklogChange) error) error {
	for page := 0; page < worklogMaxPages; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		resp, err := s.client.R(ctx).
			SetQueryParam("since", strconv.FormatInt(since, 10)).
			Get(endpoint)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", label, err)
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("jira %s returned status %d: %s", label, resp.StatusCode(), resp.String())
		}

		var result worklogChangePage
		if err := json.Unmarshal(resp.Body(), &result); err != nil {
			return fmt.Errorf("failed to parse %s response: %w", label, err)
		}

		changes := result.Values
		pastEnd := false
		if intervalEnd != nil {
			endMs := intervalEnd.UnixMilli()
			for i, c := range changes {
				if c.UpdatedTime > endMs {
					changes = changes[:i]
					pastEnd = true
					break
				}
			}
		}

		if len(changes) > 0 {
			if err := onPage(changes); err != nil {
				return err
			}
		}
		if result.LastPage || pastEnd || len(result.Values) == 0 {
			return nil
		}

		next := nextWorklogSince(result)
		if next <= since {
			return fmt.Errorf("jira %s did not advance past since=%d", label, since)
		}
		since = next
	}

	return fmt.Errorf("jira %s exceeded %d pages; stopping instead of loading a partial result", label, worklogMaxPages)
}

// nextWorklogSince reads since from nextPage instead of following the URL: nextPage points at the site URL,
// which scoped tokens can't use through the API gateway.
func nextWorklogSince(page worklogChangePage) int64 {
	if u, err := url.Parse(page.NextPage); err == nil {
		if v, err := strconv.ParseInt(u.Query().Get("since"), 10, 64); err == nil {
			return v
		}
	}
	return page.Until
}

func (s *JiraSource) emitWorklogs(ctx context.Context, ids []int64, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	resp, err := s.client.R(ctx).
		SetAllowNonIdempotentRetry().
		SetHeader("Content-Type", "application/json").
		SetBody(map[string]any{"ids": ids}).
		Post("/worklog/list")
	if err != nil {
		return fmt.Errorf("failed to fetch worklogs: %w", err)
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("jira worklog list returned status %d: %s", resp.StatusCode(), resp.String())
	}

	var worklogs []map[string]any
	if err := jsonUseNumber(resp.Body(), &worklogs); err != nil {
		return fmt.Errorf("failed to parse worklog list response: %w", err)
	}

	for _, w := range worklogs {
		parseTimestampFields(w, worklogTimestampFields)
		w["is_deleted"] = false
	}
	return sendBatch(ctx, worklogs, "worklogs", opts, results)
}
