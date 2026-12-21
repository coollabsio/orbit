package mcp

// The task, project, comment and listing tools.

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type taskArgs struct {
	TaskID string `json:"task_id"`
}

type projectArgs struct {
	ProjectID string `json:"project_id"`
}

type projectPageArgs struct {
	ProjectID string  `json:"project_id"`
	Cursor    *string `json:"cursor"`
	Limit     *uint   `json:"limit"`
}

type cursorArgs struct {
	Cursor *string `json:"cursor"`
	Limit  *uint   `json:"limit"`
}

type createTaskArgs struct {
	ProjectID    string   `json:"project_id"`
	StatusID     string   `json:"status_id"`
	Title        string   `json:"title"`
	Description  string   `json:"description" default:""`
	Priority     string   `json:"priority" default:""`
	ParentTaskID *string  `json:"parent_task_id"`
	AssigneeIDs  []string `json:"assignee_ids" default:""`
	LabelIDs     []string `json:"label_ids" default:""`
	MilestoneID  *string  `json:"milestone_id"`
	CycleID      *string  `json:"cycle_id"`
	Estimate     *int64   `json:"estimate"`
	DueAt        *string  `json:"due_at"`
	DueStartAt   *string  `json:"due_start_at"`
}

type updateTaskArgs struct {
	TaskID          string                            `json:"task_id"`
	ExpectedVersion uint64                            `json:"expected_version"`
	ProjectID       *string                           `json:"project_id"`
	Title           *string                           `json:"title"`
	Description     *string                           `json:"description"`
	StatusID        *string                           `json:"status_id"`
	Priority        *string                           `json:"priority"`
	ParentTaskID    httpx.Patch[string]               `json:"parent_task_id"`
	AssigneeIDs     *[]string                         `json:"assignee_ids"`
	LabelIDs        *[]string                         `json:"label_ids"`
	Recurrence      httpx.Patch[tasks.TaskRecurrence] `json:"recurrence"`
	MilestoneID     httpx.Patch[string]               `json:"milestone_id"`
	CycleID         httpx.Patch[string]               `json:"cycle_id"`
	Estimate        httpx.Patch[int64]                `json:"estimate"`
	DuplicateOfID   httpx.Patch[string]               `json:"duplicate_of_id"`
	DueAt           httpx.Patch[string]               `json:"due_at"`
	DueStartAt      httpx.Patch[string]               `json:"due_start_at"`
}

type deleteTaskArgs struct {
	TaskID          string `json:"task_id"`
	ExpectedVersion uint64 `json:"expected_version"`
	Permanent       bool   `json:"permanent" default:""`
}

type listTasksArgs struct {
	ProjectID      *string `json:"project_id"`
	Query          *string `json:"query"`
	ParentTaskID   *string `json:"parent_task_id"`
	MilestoneID    *string `json:"milestone_id"`
	CycleID        *string `json:"cycle_id"`
	ViewID         *string `json:"view_id"`
	Cursor         *string `json:"cursor"`
	Limit          *uint   `json:"limit"`
	Completed      *bool   `json:"completed"`
	StatusID       *string `json:"status_id"`
	AssigneeID     *string `json:"assignee_id"`
	LabelID        *string `json:"label_id"`
	Priority       *string `json:"priority"`
	DueBefore      *string `json:"due_before"`
	DueAfter       *string `json:"due_after"`
	HasDueDate     *bool   `json:"has_due_date"`
	CompletedAfter *string `json:"completed_after"`
}

type aggregateTasksArgs struct {
	GroupBy        string  `json:"group_by"`
	Measure        *string `json:"measure"`
	WeekOf         *string `json:"week_of"`
	Completed      *bool   `json:"completed"`
	ProjectID      *string `json:"project_id"`
	Query          *string `json:"query"`
	ParentTaskID   *string `json:"parent_task_id"`
	MilestoneID    *string `json:"milestone_id"`
	CycleID        *string `json:"cycle_id"`
	ViewID         *string `json:"view_id"`
	StatusID       *string `json:"status_id"`
	AssigneeID     *string `json:"assignee_id"`
	LabelID        *string `json:"label_id"`
	Priority       *string `json:"priority"`
	DueBefore      *string `json:"due_before"`
	DueAfter       *string `json:"due_after"`
	HasDueDate     *bool   `json:"has_due_date"`
	CompletedAfter *string `json:"completed_after"`
}

type commentsArgs struct {
	TaskID string  `json:"task_id"`
	Cursor *string `json:"cursor"`
	Limit  *uint   `json:"limit"`
}

type createCommentArgs struct {
	TaskID           string   `json:"task_id"`
	Body             string   `json:"body"`
	ParentID         *string  `json:"parent_id"`
	MentionedUserIDs []string `json:"mentioned_user_ids" default:""`
}

type createProjectArgs struct {
	Name  string  `json:"name"`
	Key   string  `json:"key"`
	Color *string `json:"color"`
}

// commentOut is public_api's CommentOut (schema PublicComment).
type commentOut struct {
	ID                   id.ID            `json:"id"`
	TaskID               id.ID            `json:"task_id"`
	AuthorID             id.ID            `json:"author_id"`
	AuthorServiceAccount *tokenapi.Named  `json:"author_service_account"`
	Body                 string           `json:"body"`
	ParentID             *id.ID           `json:"parent_id"`
	ExternalID           *string          `json:"external_id"`
	Version              uint64           `json:"version"`
	CreatedAt            timestamp.Millis `json:"created_at"`
	UpdatedAt            timestamp.Millis `json:"updated_at"`
}

func newCommentOut(c tasks.CommentRecord) commentOut {
	out := commentOut{ID: c.ID, TaskID: c.TaskID, AuthorID: c.AuthorID, Body: c.Body, ParentID: c.ParentID,
		ExternalID: c.ExternalID, Version: c.Version, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt}
	if c.AuthorServiceAccountID != nil {
		name := ""
		if c.AuthorServiceAccountName != nil {
			name = *c.AuthorServiceAccountName
		}
		out.AuthorServiceAccount = &tokenapi.Named{ID: *c.AuthorServiceAccountID, Name: name}
	}
	return out
}

// page is {"items": …, "next_cursor": …}.
func page[T any](p tasks.Page[T]) map[string]any {
	return map[string]any{"items": items(p.Items), "next_cursor": p.NextCursor}
}

// items keeps an empty list as [] (a Vec), never null.
func items[T any](list []T) []T {
	if list == nil {
		return []T{}
	}
	return list
}

// optionalTask resolves an optional Option<Option<String>> task reference (patch) to its id.
func optionalTask(ctx context.Context, api *tokenapi.Authorized, ref httpx.Patch[string]) (httpx.Patch[id.ID], error) {
	if !ref.Set {
		return httpx.Patch[id.ID]{}, nil
	}
	resolved, err := api.OptionalTaskID(ctx, ref.Value)
	if err != nil {
		return httpx.Patch[id.ID]{}, err
	}
	return httpx.Patch[id.ID]{Set: true, Value: resolved}, nil
}

func planID(ref httpx.Patch[string]) (httpx.Patch[id.ID], error) {
	if !ref.Set {
		return httpx.Patch[id.ID]{}, nil
	}
	parsed, err := optionalID(ref.Value)
	if err != nil {
		return httpx.Patch[id.ID]{}, err
	}
	return httpx.Patch[id.ID]{Set: true, Value: parsed}, nil
}

func dueChange(ref httpx.Patch[string], field string) (httpx.Patch[timestamp.Millis], error) {
	if !ref.Set {
		return httpx.Patch[timestamp.Millis]{}, nil
	}
	at, err := parseDue(ref.Value, field)
	if err != nil {
		return httpx.Patch[timestamp.Millis]{}, err
	}
	return httpx.Patch[timestamp.Millis]{Set: true, Value: at}, nil
}

func init() {
	register("create_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		a := createTaskArgs{Priority: "none"}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		statusID, err := id1(a.StatusID)
		if err != nil {
			return nil, err
		}
		assignees, err := ids(a.AssigneeIDs)
		if err != nil {
			return nil, err
		}
		labels, err := ids(a.LabelIDs)
		if err != nil {
			return nil, err
		}
		milestone, err := optionalID(a.MilestoneID)
		if err != nil {
			return nil, err
		}
		cycle, err := optionalID(a.CycleID)
		if err != nil {
			return nil, err
		}
		dueAt, err := parseDue(a.DueAt, "due_at")
		if err != nil {
			return nil, err
		}
		dueStartAt, err := parseDue(a.DueStartAt, "due_start_at")
		if err != nil {
			return nil, err
		}
		parent, err := api.OptionalTaskID(ctx, a.ParentTaskID)
		if err != nil {
			return nil, err
		}
		task, err := api.CreateTask(ctx, tokenapi.NewTask{ProjectID: projectID, StatusID: statusID, Title: a.Title,
			Description: a.Description, Priority: a.Priority, AssigneeIDs: assignees, LabelIDs: labels,
			ParentTaskID: parent, DueStartAt: dueStartAt, DueAt: dueAt, MilestoneID: milestone, CycleID: cycle,
			Estimate: a.Estimate})
		if err != nil {
			return nil, err
		}
		return task.Value, nil
	})
	register("update_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateTaskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		patch, err := taskPatch(ctx, api, a)
		if err != nil {
			return nil, err
		}
		return api.UpdateTask(ctx, a.TaskID, a.ExpectedVersion, patch)
	})
	register("delete_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteTaskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		if err := api.DeleteTask(ctx, a.TaskID, a.ExpectedVersion, a.Permanent); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	})
	register("list_task_statuses", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectPageArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		p, err := api.Statuses(ctx, projectID, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("list_labels", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectPageArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		p, err := api.Labels(ctx, projectID, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("list_milestones", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		list, err := api.Milestones(ctx, projectID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("list_cycles", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		list, err := api.Cycles(ctx, projectID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("list_members", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a cursorArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.Members(ctx, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("list_comments", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a commentsArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.Comments(ctx, a.TaskID, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		out := make([]commentOut, 0, len(p.Items))
		for _, c := range p.Items {
			out = append(out, newCommentOut(c))
		}
		return map[string]any{"items": out, "next_cursor": p.NextCursor}, nil
	})
	register("create_comment", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createCommentArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		parent, err := optionalID(a.ParentID)
		if err != nil {
			return nil, err
		}
		mentioned, err := ids(a.MentionedUserIDs)
		if err != nil {
			return nil, err
		}
		comment, err := api.CreateComment(ctx, a.TaskID, tokenapi.NewComment{Body: a.Body, ParentID: parent,
			MentionedUserIDs: mentioned})
		if err != nil {
			return nil, err
		}
		return newCommentOut(comment.Value), nil
	})
	register("create_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createProjectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.CreateProject(ctx, a.Name, a.Key, a.Color)
	})
	register("list_projects", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		list, err := api.Projects(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("list_tasks", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a listTasksArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		query, err := taskQuery(ctx, api, a)
		if err != nil {
			return nil, err
		}
		p, err := api.ListTasks(ctx, query)
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("aggregate_tasks", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a aggregateTasksArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		query, err := taskQuery(ctx, api, listTasksArgs{ProjectID: a.ProjectID, Query: a.Query, ParentTaskID: a.ParentTaskID,
			MilestoneID: a.MilestoneID, CycleID: a.CycleID, ViewID: a.ViewID, StatusID: a.StatusID,
			AssigneeID: a.AssigneeID, LabelID: a.LabelID, Priority: a.Priority, DueBefore: a.DueBefore,
			DueAfter: a.DueAfter, HasDueDate: a.HasDueDate, CompletedAfter: a.CompletedAfter})
		if err != nil {
			return nil, err
		}
		return api.AggregateTasks(ctx, tokenapi.AggregateQuery{TaskQuery: query, GroupBy: a.GroupBy,
			Measure: deref(a.Measure), WeekOf: deref(a.WeekOf), Completed: a.Completed})
	})
	register("get_task", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.GetTask(ctx, a.TaskID)
	})
}

// taskPatch is the TaskPatch of update_task arguments: ids and dates parse first (protocol errors), then the task
// references resolve (tool errors).
func taskPatch(ctx context.Context, api *tokenapi.Authorized, a updateTaskArgs) (tokenapi.TaskPatch, error) {
	patch := tokenapi.TaskPatch{Title: a.Title, Description: a.Description, Priority: a.Priority,
		Recurrence: a.Recurrence, Estimate: a.Estimate}
	var err error
	if patch.ProjectID, err = optionalID(a.ProjectID); err != nil {
		return patch, err
	}
	if patch.StatusID, err = optionalID(a.StatusID); err != nil {
		return patch, err
	}
	if a.AssigneeIDs != nil {
		parsed, err := ids(*a.AssigneeIDs)
		if err != nil {
			return patch, err
		}
		patch.AssigneeIDs = &parsed
	}
	if a.LabelIDs != nil {
		parsed, err := ids(*a.LabelIDs)
		if err != nil {
			return patch, err
		}
		patch.LabelIDs = &parsed
	}
	if patch.MilestoneID, err = planID(a.MilestoneID); err != nil {
		return patch, err
	}
	if patch.CycleID, err = planID(a.CycleID); err != nil {
		return patch, err
	}
	if patch.DueAt, err = dueChange(a.DueAt, "due_at"); err != nil {
		return patch, err
	}
	if patch.DueStartAt, err = dueChange(a.DueStartAt, "due_start_at"); err != nil {
		return patch, err
	}
	if patch.ParentTaskID, err = optionalTask(ctx, api, a.ParentTaskID); err != nil {
		return patch, err
	}
	if patch.DuplicateOfID, err = optionalTask(ctx, api, a.DuplicateOfID); err != nil {
		return patch, err
	}
	return patch, nil
}

// taskQuery is the list_tasks filters of a, as a query.
func taskQuery(ctx context.Context, api *tokenapi.Authorized, a listTasksArgs) (tokenapi.TaskQuery, error) {
	projectID, err := optionalID(a.ProjectID)
	if err != nil {
		return tokenapi.TaskQuery{}, err
	}
	viewID, err := optionalID(a.ViewID)
	if err != nil {
		return tokenapi.TaskQuery{}, err
	}
	query := tokenapi.TaskQuery{ProjectID: projectID, ViewID: viewID, Query: a.Query, Cursor: a.Cursor,
		Limit: limit(a.Limit), HasDueDate: a.HasDueDate, Completed: a.Completed}
	if query.StatusID, err = optionalID(a.StatusID); err != nil {
		return tokenapi.TaskQuery{}, err
	}
	if query.LabelID, err = optionalID(a.LabelID); err != nil {
		return tokenapi.TaskQuery{}, err
	}
	if a.AssigneeID != nil {
		switch *a.AssigneeID {
		case "none":
			query.Assignee = &tokenapi.AssigneeFilter{}
		case "me":
			me := api.Principal().ActorID
			query.Assignee = &tokenapi.AssigneeFilter{User: &me}
		default:
			user, err := id.Parse(*a.AssigneeID)
			if err != nil {
				return tokenapi.TaskQuery{}, invalidParams("assignee_id must be a member's id, me or none")
			}
			query.Assignee = &tokenapi.AssigneeFilter{User: &user}
		}
	}
	if a.Priority != nil {
		if !slices.Contains(tokenapi.Priorities, *a.Priority) {
			return tokenapi.TaskQuery{}, invalidParams("priority must be urgent, high, medium, low or none")
		}
		query.Priority = a.Priority
	}
	if query.DueBefore, err = parseDue(a.DueBefore, "due_before"); err != nil {
		return tokenapi.TaskQuery{}, err
	}
	if query.DueAfter, err = parseDue(a.DueAfter, "due_after"); err != nil {
		return tokenapi.TaskQuery{}, err
	}
	if a.CompletedAfter != nil {
		// a day starts at its UTC midnight
		at, ok := tokenapi.ParsePlanTime(*a.CompletedAfter, 0)
		if !ok {
			return tokenapi.TaskQuery{}, invalidParams("completed_after must be YYYY-MM-DD or an RFC 3339 time")
		}
		query.CompletedAfter = &at
	}
	if a.MilestoneID != nil {
		filter, err := tokenapi.ParseMilestoneFilter(*a.MilestoneID)
		if err != nil {
			return tokenapi.TaskQuery{}, err
		}
		query.Milestone = &filter
	}
	if a.CycleID != nil {
		filter, err := tokenapi.ParseCycleFilter(*a.CycleID)
		if err != nil {
			return tokenapi.TaskQuery{}, err
		}
		query.Cycle = &filter
	}
	if query.ParentTaskID, err = api.OptionalTaskID(ctx, a.ParentTaskID); err != nil {
		return tokenapi.TaskQuery{}, err
	}
	return query, nil
}
