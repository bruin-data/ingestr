package jira

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/internal/output"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	sprintFieldType   = "com.pyxis.greenhopper.jira:gh-sprint"
	epicLinkFieldType = "com.pyxis.greenhopper.jira:gh-epic-link"
	// Epics sit at hierarchy level 1 in both company-managed and team-managed projects.
	epicHierarchyLevel = "1"
)

var sprintTimestampFields = []string{"startDate", "endDate", "completeDate", "createdDate"}

type agileFieldIDs struct {
	sprint   string
	epicLink string
}

// getAgileFieldIDs finds the site-specific custom field IDs of the Jira Software Sprint and Epic Link fields.
func (s *JiraSource) getAgileFieldIDs(ctx context.Context) (agileFieldIDs, error) {
	fields, err := s.getFields(ctx)
	if err != nil {
		return agileFieldIDs{}, err
	}

	var ids agileFieldIDs
	for _, f := range fields {
		id, _ := f["id"].(string)
		fieldSchema, _ := f["schema"].(map[string]any)
		custom, _ := fieldSchema["custom"].(string)
		switch {
		case custom == sprintFieldType && ids.sprint == "":
			ids.sprint = id
		case custom == epicLinkFieldType && ids.epicLink == "":
			ids.epicLink = id
		}
	}
	return ids, nil
}

// addAgileFields copies the sprint field to a stable "sprints" column and sets "epic_key" from the legacy
// Epic Link field, falling back to the parent issue when the parent is an epic.
func addAgileFields(flat map[string]any, ids agileFieldIDs) {
	if ids.sprint != "" {
		flat["sprints"] = flat["fields_"+ids.sprint]
	}

	var epicKey any
	if ids.epicLink != "" {
		if v, ok := flat["fields_"+ids.epicLink].(string); ok && v != "" {
			epicKey = v
		}
	}
	if epicKey == nil {
		if key, ok := parentEpicKey(flat["fields_parent"]); ok {
			epicKey = key
		}
	}
	flat["epic_key"] = epicKey
}

func parentEpicKey(parent any) (string, bool) {
	p, ok := parent.(map[string]any)
	if !ok {
		return "", false
	}
	fields, _ := p["fields"].(map[string]any)
	issueType, _ := fields["issuetype"].(map[string]any)
	if level := fmt.Sprint(issueType["hierarchyLevel"]); level != epicHierarchyLevel {
		return "", false
	}
	key, ok := p["key"].(string)
	return key, ok && key != ""
}

// paginateAgile walks an Agile API endpoint that pages with startAt and isLast. skipStatuses only apply to the
// first page: a failure after some rows were read is an error, not an empty result.
func (s *JiraSource) paginateAgile(ctx context.Context, endpoint, label string, params map[string]string, onPage func([]map[string]any) error, skipStatuses ...int) error {
	startAt := 0

	for page := 0; page < agileMaxPages; page++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		resp, err := s.agileClient.R(ctx).
			SetQueryParams(params).
			SetQueryParam("startAt", strconv.Itoa(startAt)).
			SetQueryParam("maxResults", strconv.Itoa(agilePageSize)).
			Get(endpoint)
		if err != nil {
			return fmt.Errorf("failed to fetch %s: %w", label, err)
		}
		// sprints is a replace table, so only skip responses that mean the board has no sprints to load:
		// a 400 saying so, or a 404 for a board deleted since it was listed. Any other 400 fails the run.
		if startAt == 0 && slices.Contains(skipStatuses, resp.StatusCode()) {
			switch {
			case resp.StatusCode() == http.StatusBadRequest && strings.Contains(resp.String(), "does not support sprints"):
				config.Debug("[JIRA] skipping %s: the board does not support sprints", label)
				return nil
			case resp.StatusCode() != http.StatusBadRequest:
				output.Warnf("Warning: skipping jira %s: status %d: %s\n", label, resp.StatusCode(), resp.String())
				return nil
			}
		}
		if !resp.IsSuccess() {
			return fmt.Errorf("jira %s returned status %d: %s", label, resp.StatusCode(), resp.String())
		}

		var result struct {
			IsLast bool             `json:"isLast"`
			Values []map[string]any `json:"values"`
		}
		if err := jsonUseNumber(resp.Body(), &result); err != nil {
			return fmt.Errorf("failed to parse %s response: %w", label, err)
		}
		if len(result.Values) == 0 {
			return nil
		}
		if err := onPage(result.Values); err != nil {
			return err
		}
		if result.IsLast {
			return nil
		}
		startAt += len(result.Values)
	}

	return fmt.Errorf("jira %s exceeded %d pages; stopping instead of loading a partial result", label, agileMaxPages)
}

func (s *JiraSource) readBoards(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[JIRA] reading boards")

	total := 0
	err := s.paginateAgile(ctx, "/board", "boards", nil, func(rows []map[string]any) error {
		total += len(rows)
		return sendBatch(ctx, rows, "boards", opts, results)
	})
	if err != nil {
		return err
	}

	config.Debug("[JIRA] finished reading boards: %d total records", total)
	return nil
}

type jiraBoard struct {
	id        string
	boardType string
}

func (s *JiraSource) getBoards(ctx context.Context) ([]jiraBoard, error) {
	var boards []jiraBoard
	err := s.paginateAgile(ctx, "/board", "boards", nil, func(rows []map[string]any) error {
		for _, row := range rows {
			if row["id"] == nil {
				continue
			}
			id := fmt.Sprint(row["id"])
			boardType, _ := row["type"].(string)
			boards = append(boards, jiraBoard{id: id, boardType: boardType})
		}
		return nil
	})
	return boards, err
}

// readSprints fetches sprints of every board. A sprint shows up on each board whose filter includes its
// issues, so rows are deduplicated by sprint ID. Kanban boards have no sprints and are skipped.
func (s *JiraSource) readSprints(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	config.Debug("[JIRA] reading sprints")

	boards, err := s.getBoards(ctx)
	if err != nil {
		return err
	}
	boards = slices.DeleteFunc(boards, func(b jiraBoard) bool { return b.boardType == "kanban" })

	var mu sync.Mutex
	seen := make(map[string]struct{})

	err = runParallel(ctx, boards, func(ctx context.Context, board jiraBoard) error {
		endpoint := fmt.Sprintf("/board/%s/sprint", board.id)
		params := map[string]string{"state": "future,active,closed"}
		// 400: the board does not support sprints (e.g. a simple board without sprints enabled); 404: the board was deleted or hidden.
		return s.paginateAgile(ctx, endpoint, "sprints for board "+board.id, params, func(rows []map[string]any) error {
			fresh := make([]map[string]any, 0, len(rows))
			mu.Lock()
			for _, row := range rows {
				if row["id"] == nil {
					continue
				}
				id := fmt.Sprint(row["id"])
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				fresh = append(fresh, row)
			}
			mu.Unlock()

			for _, row := range fresh {
				parseTimestampFields(row, sprintTimestampFields)
			}
			return sendBatch(ctx, fresh, "sprints", opts, results)
		}, http.StatusBadRequest, http.StatusNotFound)
	})
	if err != nil {
		return err
	}

	config.Debug("[JIRA] finished reading sprints: %d total records", len(seen))
	return nil
}

// parseTimestampFields converts Jira's string timestamps to time.Time so they land as timestamp columns.
func parseTimestampFields(row map[string]any, fields []string) {
	for _, f := range fields {
		v, ok := row[f].(string)
		if !ok || v == "" {
			continue
		}
		if t, err := parseJiraTimestamp(v); err == nil {
			row[f] = t.UTC()
		}
	}
}
