package taskade

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bruin-data/ingestr/internal/config"
	"github.com/bruin-data/ingestr/pkg/arrowconv"
	httpclient "github.com/bruin-data/ingestr/pkg/http"
	"github.com/bruin-data/ingestr/pkg/schema"
	"github.com/bruin-data/ingestr/pkg/source"
)

const (
	baseURL = "https://www.taskade.com/api/v1"
	// Taskade allows 40 requests per 60 seconds for each IP address. We use 24 per minute,
	// because other clients on the same address share that limit.
	rateLimit      = 0.4
	rateLimitBurst = 1
	maxPageSize    = 1000
	retryCount     = 5
	retryMaxWait   = 60 * time.Second
)

var supportedTables = []string{"workspaces", "folders", "projects", "tasks"}

type TaskadeSource struct {
	client *httpclient.Client
}

func NewTaskadeSource() *TaskadeSource {
	return &TaskadeSource{}
}

func (s *TaskadeSource) Schemes() []string {
	return []string{"taskade"}
}

func (s *TaskadeSource) HandlesIncrementality() bool {
	return true
}

func (s *TaskadeSource) Connect(ctx context.Context, uri string) error {
	apiKey, err := parseURI(uri)
	if err != nil {
		return err
	}

	s.client = newClient(baseURL, apiKey)
	config.Debug("[TASKADE] Connected to %s", baseURL)
	return nil
}

func newClient(baseURL, apiKey string) *httpclient.Client {
	return httpclient.New(
		httpclient.WithBaseURL(baseURL),
		httpclient.WithTimeout(60*time.Second),
		httpclient.WithRateLimiter(rateLimit, rateLimitBurst),
		httpclient.WithRetry(retryCount, time.Second, retryMaxWait),
		httpclient.WithDebug(config.DebugMode),
		httpclient.WithAuth(httpclient.NewBearerAuth(apiKey)),
	)
}

func parseURI(uri string) (string, error) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return "", fmt.Errorf("invalid taskade URI: %w", err)
	}
	if parsed.Scheme != "taskade" {
		return "", fmt.Errorf("invalid taskade URI: must start with taskade://")
	}

	apiKey := parsed.Query().Get("api_key")
	if apiKey == "" {
		return "", fmt.Errorf("api_key is required in taskade URI: taskade://?api_key=<personal_access_token>")
	}
	return apiKey, nil
}

func (s *TaskadeSource) Close(ctx context.Context) error {
	if s.client != nil {
		return s.client.Close()
	}
	return nil
}

func isValidTable(table string) bool {
	for _, t := range supportedTables {
		if t == table {
			return true
		}
	}
	return false
}

func (s *TaskadeSource) GetTable(ctx context.Context, req source.TableRequest) (source.SourceTable, error) {
	if !isValidTable(req.Name) {
		return nil, fmt.Errorf("unsupported table: %s (supported: %s)", req.Name, strings.Join(supportedTables, ", "))
	}

	primaryKeys := []string{"id"}
	if req.Name == "tasks" {
		// A copied project keeps the task ids of the original.
		primaryKeys = []string{"projectId", "id"}
	}

	return &source.DynamicSourceTable{
		TableName:            req.Name,
		TablePrimaryKeys:     primaryKeys,
		TableStrategy:        config.StrategyReplace,
		TableIgnoresInterval: true,
		KnownSchema:          false,
		SchemaFn: func(ctx context.Context) (*schema.TableSchema, error) {
			return nil, fmt.Errorf("taskade source does not have a predefined schema; schema inference is required")
		},
		ReadFn: func(ctx context.Context, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
			return s.read(ctx, req.Name, opts)
		},
	}, nil
}

func (s *TaskadeSource) read(ctx context.Context, table string, opts source.ReadOptions) (<-chan source.RecordBatchResult, error) {
	if !isValidTable(table) {
		return nil, fmt.Errorf("unsupported table: %s", table)
	}

	results := make(chan source.RecordBatchResult, 8)

	go func() {
		defer close(results)

		var err error
		switch table {
		case "workspaces":
			err = s.readWorkspaces(ctx, opts, results)
		case "folders":
			err = s.readFolders(ctx, opts, results)
		case "projects":
			err = s.walkProjects(ctx, func(projects []map[string]any) error {
				return sendItems(ctx, "projects", projects, opts, results)
			})
		case "tasks":
			err = s.walkProjects(ctx, func(projects []map[string]any) error {
				for _, project := range projects {
					if err := s.readProjectTasks(ctx, stringField(project, "id"), opts, results); err != nil {
						return err
					}
				}
				return nil
			})
		}
		if err != nil {
			source.SendResult(ctx, results, source.RecordBatchResult{Err: err})
		}
	}()

	return results, nil
}

type listResponse struct {
	Items      []map[string]any `json:"items"`
	HasMore    bool             `json:"hasMore"`
	NextCursor *string          `json:"nextCursor"`
}

func (s *TaskadeSource) list(ctx context.Context, path string, params map[string]string) (*listResponse, error) {
	config.Debug("[TASKADE] Fetching %s params=%v", path, params)

	resp, err := s.client.R(ctx).SetQueryParams(params).Get(path)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch %s: %w", path, err)
	}
	if !resp.IsSuccess() {
		return nil, fmt.Errorf("taskade API %s returned status %d: %s", path, resp.StatusCode(), resp.String())
	}

	var page listResponse
	if err := json.Unmarshal(resp.Body(), &page); err != nil {
		return nil, fmt.Errorf("failed to parse %s response: %w", path, err)
	}

	// The API documents list items as nullable.
	items := page.Items[:0]
	for _, item := range page.Items {
		if item != nil {
			items = append(items, item)
		}
	}
	page.Items = items
	return &page, nil
}

func (s *TaskadeSource) listWorkspaces(ctx context.Context) ([]map[string]any, error) {
	page, err := s.list(ctx, "/workspaces", nil)
	if err != nil {
		return nil, err
	}
	return page.Items, nil
}

func (s *TaskadeSource) listFolders(ctx context.Context, workspaceID string) ([]map[string]any, error) {
	page, err := s.list(ctx, "/workspaces/"+url.PathEscape(workspaceID)+"/folders", nil)
	if err != nil {
		return nil, err
	}
	for _, folder := range page.Items {
		folder["workspaceId"] = workspaceID
	}
	return page.Items, nil
}

func (s *TaskadeSource) readWorkspaces(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	workspaces, err := s.listWorkspaces(ctx)
	if err != nil {
		return err
	}
	return sendItems(ctx, "workspaces", workspaces, opts, results)
}

func (s *TaskadeSource) readFolders(ctx context.Context, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	workspaces, err := s.listWorkspaces(ctx)
	if err != nil {
		return err
	}
	for _, workspace := range workspaces {
		folders, err := s.listFolders(ctx, stringField(workspace, "id"))
		if err != nil {
			return err
		}
		if err := sendItems(ctx, "folders", folders, opts, results); err != nil {
			return err
		}
	}
	return nil
}

// walkProjects calls fn with the projects of each workspace and each of its folders.
// A workspace or folder lists only its own projects, not those of its folders.
func (s *TaskadeSource) walkProjects(ctx context.Context, fn func(projects []map[string]any) error) error {
	workspaces, err := s.listWorkspaces(ctx)
	if err != nil {
		return err
	}
	for _, workspace := range workspaces {
		workspaceID := stringField(workspace, "id")
		folders, err := s.listFolders(ctx, workspaceID)
		if err != nil {
			return err
		}
		folderIDs := []string{workspaceID}
		for _, folder := range folders {
			if id := stringField(folder, "id"); id != workspaceID {
				folderIDs = append(folderIDs, id)
			}
		}
		for _, folderID := range folderIDs {
			page, err := s.list(ctx, "/folders/"+url.PathEscape(folderID)+"/projects", nil)
			if err != nil {
				return err
			}
			for _, project := range page.Items {
				project["workspaceId"] = workspaceID
				project["folderId"] = folderID
			}
			if err := fn(page.Items); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *TaskadeSource) readProjectTasks(ctx context.Context, projectID string, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	path := "/projects/" + url.PathEscape(projectID) + "/tasks"
	params := map[string]string{"limit": strconv.Itoa(maxPageSize)}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		page, err := s.list(ctx, path, params)
		if err != nil {
			return err
		}
		for _, task := range page.Items {
			task["projectId"] = projectID
		}
		if err := sendItems(ctx, "tasks", page.Items, opts, results); err != nil {
			return err
		}

		if !page.HasMore {
			return nil
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return fmt.Errorf("taskade API %s reported more tasks but returned no cursor", path)
		}
		if *page.NextCursor == params["after"] {
			return fmt.Errorf("taskade API %s returned the same cursor %q twice", path, *page.NextCursor)
		}
		params["after"] = *page.NextCursor
	}
}

func sendItems(ctx context.Context, table string, rows []map[string]any, opts source.ReadOptions, results chan<- source.RecordBatchResult) error {
	var batch []map[string]any
	var accBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		record, err := arrowconv.ItemsToArrowRecordWithSchema(batch, nil, opts.ExcludeColumns)
		if err != nil {
			return fmt.Errorf("failed to build arrow record for %s: %w", table, err)
		}
		if !source.SendResult(ctx, results, source.RecordBatchResult{Batch: record}) {
			return ctx.Err()
		}
		batch = nil
		accBytes = 0
		return nil
	}

	for _, row := range rows {
		if opts.MaxBatchBytes > 0 {
			rowBytes := arrowconv.RowBytes(row)
			if len(batch) > 0 && accBytes+rowBytes > opts.MaxBatchBytes {
				if err := flush(); err != nil {
					return err
				}
			}
			accBytes += rowBytes
		}
		batch = append(batch, row)
	}
	return flush()
}

func stringField(item map[string]any, key string) string {
	v, _ := item[key].(string)
	return v
}

var _ source.Source = (*TaskadeSource)(nil)
