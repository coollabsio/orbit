package tasks

// Owner: CORE-WRITES. The routes that create, update, bulk update and reorder tasks, with their bodies and responses.

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// createTaskBody is CreateTaskBody.
type createTaskBody struct {
	ProjectID   string `json:"project_id"`
	StatusID    string `json:"status_id"`
	Title       string `json:"title"`
	Description string `json:"description" default:""`
	// An optional list of values: null leaves it nil.
	DescriptionJSON *blocksField      `json:"description_json"`
	SourceURL       *string           `json:"source_url"`
	Priority        string            `json:"priority" default:""`
	Position        *int64            `json:"position"`
	AssigneeIDs     []string          `json:"assignee_ids" default:""`
	LabelIDs        []string          `json:"label_ids" default:""`
	DueStartAt      *timestamp.Millis `json:"due_start_at"`
	DueAt           *timestamp.Millis `json:"due_at"`
	ParentTaskID    *string           `json:"parent_task_id"`
	MilestoneID     *string           `json:"milestone_id"`
	CycleID         *string           `json:"cycle_id"`
	Estimate        *int64            `json:"estimate"`
}

// taskUpdateBody is TaskUpdateBody.
type taskUpdateBody struct {
	ExpectedVersion uint64                        `json:"expected_version"`
	ProjectID       *string                       `json:"project_id"`
	StatusID        *string                       `json:"status_id"`
	Title           *string                       `json:"title"`
	Description     *string                       `json:"description"`
	DescriptionJSON *blocksField                  `json:"description_json"`
	SourceURL       httpx.Patch[string]           `json:"source_url"`
	Priority        *string                       `json:"priority"`
	Position        *int64                        `json:"position"`
	AssigneeIDs     *[]string                     `json:"assignee_ids"`
	LabelIDs        *[]string                     `json:"label_ids"`
	DueStartAt      httpx.Patch[timestamp.Millis] `json:"due_start_at"`
	DueAt           httpx.Patch[timestamp.Millis] `json:"due_at"`
	DuplicateOfID   httpx.Patch[string]           `json:"duplicate_of_id"`
	ParentTaskID    httpx.Patch[string]           `json:"parent_task_id"`
	Recurrence      httpx.Patch[TaskRecurrence]   `json:"recurrence"`
	MilestoneID     httpx.Patch[string]           `json:"milestone_id"`
	CycleID         httpx.Patch[string]           `json:"cycle_id"`
	Estimate        httpx.Patch[int64]            `json:"estimate"`
}

// bulkItem is BulkItem: a taskUpdateBody with the task's id, without description_json and recurrence.
type bulkItem struct {
	ID              string                        `json:"id"`
	ExpectedVersion uint64                        `json:"expected_version"`
	ProjectID       *string                       `json:"project_id"`
	StatusID        *string                       `json:"status_id"`
	Title           *string                       `json:"title"`
	Description     *string                       `json:"description"`
	SourceURL       httpx.Patch[string]           `json:"source_url"`
	Priority        *string                       `json:"priority"`
	Position        *int64                        `json:"position"`
	AssigneeIDs     *[]string                     `json:"assignee_ids"`
	LabelIDs        *[]string                     `json:"label_ids"`
	DueStartAt      httpx.Patch[timestamp.Millis] `json:"due_start_at"`
	DueAt           httpx.Patch[timestamp.Millis] `json:"due_at"`
	DuplicateOfID   httpx.Patch[string]           `json:"duplicate_of_id"`
	ParentTaskID    httpx.Patch[string]           `json:"parent_task_id"`
	MilestoneID     httpx.Patch[string]           `json:"milestone_id"`
	CycleID         httpx.Patch[string]           `json:"cycle_id"`
	Estimate        httpx.Patch[int64]            `json:"estimate"`
}

// taskUpdateResponse is TaskUpdateResponse: the task (flattened) plus what the sub-issue automation changed.
type taskUpdateResponse struct {
	TaskRecord
	AutoClosed []AutoClosed `json:"auto_closed"`
}

// taskBulkResponse is TaskBulkResponse: the updated tasks (no further pages) plus the automation's changes.
type taskBulkResponse struct {
	Items      []TaskRecord `json:"items"`
	NextCursor *string      `json:"next_cursor"`
	AutoClosed []AutoClosed `json:"auto_closed"`
}

func (h *routes) createTask(c *httpx.Ctx) error {
	body := createTaskBody{Priority: "none"}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	input, err := createInput(&body)
	if err != nil {
		return err
	}
	outcome, err := h.store.CreateTask(c.Context(), workspaceID, actorID, input, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.Created(taskUpdateResponse{TaskRecord: outcome.Task, AutoClosed: outcome.AutoClosed})
}

// createInput is the CreateTask of a body, checked in the order the handler checks it.
func createInput(body *createTaskBody) (CreateTask, error) {
	var (
		input CreateTask
		err   error
	)
	hasMarkdown := body.Description != ""
	if input.ProjectID, err = ParseID(body.ProjectID); err != nil {
		return CreateTask{}, err
	}
	if input.StatusID, err = ParseID(body.StatusID); err != nil {
		return CreateTask{}, err
	}
	if input.Title, err = httpx.Text(body.Title, 500, 500, "title"); err != nil {
		return CreateTask{}, err
	}
	if input.Description, err = httpx.Bounded(body.Description, 100_000, 100_000, "description"); err != nil {
		return CreateTask{}, err
	}
	if input.DescriptionJSON, err = descriptionJSON(body.DescriptionJSON, hasMarkdown); err != nil {
		return CreateTask{}, err
	}
	if input.SourceURL, err = sourceURL(body.SourceURL); err != nil {
		return CreateTask{}, err
	}
	if input.Priority, err = priority(body.Priority); err != nil {
		return CreateTask{}, err
	}
	input.Position = body.Position
	if input.AssigneeIDs, err = parseIDs(body.AssigneeIDs); err != nil {
		return CreateTask{}, err
	}
	if input.LabelIDs, err = parseIDs(body.LabelIDs); err != nil {
		return CreateTask{}, err
	}
	input.DueStartAt, input.DueAt = body.DueStartAt, body.DueAt
	if input.ParentTaskID, err = optionalID(body.ParentTaskID); err != nil {
		return CreateTask{}, err
	}
	if input.MilestoneID, err = optionalID(body.MilestoneID); err != nil {
		return CreateTask{}, err
	}
	if input.CycleID, err = optionalID(body.CycleID); err != nil {
		return CreateTask{}, err
	}
	input.Estimate = body.Estimate
	return input, nil
}

func (h *routes) updateTask(c *httpx.Ctx) error {
	var body taskUpdateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	update, err := taskUpdate(c.Path("task_id"), &body)
	if err != nil {
		return err
	}
	outcome, err := h.store.UpdateTask(c.Context(), workspaceID, actorID, update, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(taskUpdateResponse{TaskRecord: outcome.Task, AutoClosed: outcome.AutoClosed})
}

func (h *routes) bulkTasks(c *httpx.Ctx) error {
	var body struct {
		Updates []json.RawMessage `json:"updates"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	// BulkItem is part of the body: the extractor rejects a bad item before authentication.
	items := make([]bulkItem, len(body.Updates))
	for i, raw := range body.Updates {
		if err := httpx.DecodeStrict(raw, &items[i]); err != nil {
			return invalidBody()
		}
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	if len(items) == 0 || len(items) > 100 {
		return httpx.Validation("updates")
	}
	updates := make([]TaskUpdate, 0, len(items))
	ids := make([]id.ID, 0, len(items))
	for i := range items {
		item := &items[i]
		update, err := taskUpdate(item.ID, &taskUpdateBody{ExpectedVersion: item.ExpectedVersion,
			ProjectID: item.ProjectID, StatusID: item.StatusID, Title: item.Title, Description: item.Description,
			SourceURL: item.SourceURL, Priority: item.Priority, Position: item.Position, AssigneeIDs: item.AssigneeIDs,
			LabelIDs: item.LabelIDs, DueStartAt: item.DueStartAt, DueAt: item.DueAt, DuplicateOfID: item.DuplicateOfID,
			ParentTaskID: item.ParentTaskID, MilestoneID: item.MilestoneID, CycleID: item.CycleID,
			Estimate: item.Estimate})
		if err != nil {
			return err
		}
		updates = append(updates, update)
		ids = append(ids, update.ID)
	}
	if err := rejectDuplicateIDs(ids, "updates"); err != nil {
		return err
	}
	outcome, err := h.store.BulkUpdateTasks(c.Context(), workspaceID, actorID, updates, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(taskBulkResponse{Items: outcome.Tasks, AutoClosed: outcome.AutoClosed})
}

func (h *routes) reorderTasks(c *httpx.Ctx) error {
	var body reorderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	if err := body.decoded(); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	items, err := parseReorder(body.Items)
	if err != nil {
		return err
	}
	tasks, err := h.store.ReorderTasks(c.Context(), workspaceID, actorID, items, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(Page[TaskRecord]{Items: tasks})
}

// taskUpdate is the checked TaskUpdate of a body, in the order the function checks it.
func taskUpdate(taskID string, body *taskUpdateBody) (TaskUpdate, error) {
	var (
		update = TaskUpdate{ExpectedVersion: body.ExpectedVersion}
		c      = &update.Changes
		err    error
	)
	if update.ID, err = ParseID(taskID); err != nil {
		return TaskUpdate{}, err
	}
	if c.ProjectID, err = optionalID(body.ProjectID); err != nil {
		return TaskUpdate{}, err
	}
	if c.StatusID, err = optionalID(body.StatusID); err != nil {
		return TaskUpdate{}, err
	}
	if body.Title != nil {
		title, err := httpx.Text(*body.Title, 500, 500, "title")
		if err != nil {
			return TaskUpdate{}, err
		}
		c.Title = &title
	}
	if c.DescriptionJSON, err = descriptionJSON(body.DescriptionJSON, body.Description != nil); err != nil {
		return TaskUpdate{}, err
	}
	if body.Description != nil {
		description, err := httpx.Bounded(*body.Description, 100_000, 100_000, "description")
		if err != nil {
			return TaskUpdate{}, err
		}
		c.Description = &description
	}
	if c.SourceURL.Set = body.SourceURL.Set; body.SourceURL.Value != nil {
		if c.SourceURL.Value, err = sourceURL(body.SourceURL.Value); err != nil {
			return TaskUpdate{}, err
		}
	}
	if body.Priority != nil {
		value, err := priority(*body.Priority)
		if err != nil {
			return TaskUpdate{}, err
		}
		c.Priority = &value
	}
	c.Position = body.Position
	if c.AssigneeIDs, err = optionalIDs(body.AssigneeIDs); err != nil {
		return TaskUpdate{}, err
	}
	if c.LabelIDs, err = optionalIDs(body.LabelIDs); err != nil {
		return TaskUpdate{}, err
	}
	c.DueStartAt, c.DueAt = body.DueStartAt, body.DueAt
	if c.DuplicateOfID, err = patchID(body.DuplicateOfID); err != nil {
		return TaskUpdate{}, err
	}
	if c.ParentTaskID, err = patchID(body.ParentTaskID); err != nil {
		return TaskUpdate{}, err
	}
	if c.Recurrence.Set = body.Recurrence.Set; body.Recurrence.Value != nil {
		rule, err := body.Recurrence.Value.Rule()
		if err != nil {
			return TaskUpdate{}, httpx.Validation("recurrence")
		}
		c.Recurrence.Value = &rule
	}
	if c.MilestoneID, err = patchID(body.MilestoneID); err != nil {
		return TaskUpdate{}, err
	}
	if c.CycleID, err = patchID(body.CycleID); err != nil {
		return TaskUpdate{}, err
	}
	c.Estimate = body.Estimate
	return update, nil
}

// descriptionJSON is description_json: blocks with no markdown beside them and at most 1 MB of JSON (422
// description_json). nil stays nil; an empty array stays a non-nil empty description.
func descriptionJSON(blocks *blocksField, withMarkdown bool) ([]any, error) {
	if blocks == nil {
		return nil, nil
	}
	if withMarkdown || blocksTooLarge(*blocks) {
		return nil, httpx.Validation("description_json")
	}
	return nonNilBlocks(*blocks), nil
}

// sourceURL is source_url: an absolute http(s) URL of at most 2048 bytes (422 source_url).
func sourceURL(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	url, err := httpx.HTTPURL(*value, "source_url")
	if err != nil {
		return nil, err
	}
	return &url, nil
}

// optionalIDs is an optional list of IDs, parsed.
func optionalIDs(values *[]string) (*[]id.ID, error) {
	if values == nil {
		return nil, nil
	}
	ids, err := parseIDs(*values)
	if err != nil {
		return nil, err
	}
	return &ids, nil
}

// patchID is an optional ID that may be null, parsed.
func patchID(value httpx.Patch[string]) (httpx.Patch[id.ID], error) {
	parsed, err := optionalID(value.Value)
	if err != nil {
		return httpx.Patch[id.ID]{}, err
	}
	return httpx.Patch[id.ID]{Set: value.Set, Value: parsed}, nil
}
