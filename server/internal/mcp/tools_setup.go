package mcp

// The project setup, relation and time entry tools.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type updateProjectArgs struct {
	ProjectID       string  `json:"project_id"`
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Color           *string `json:"color"`
}

type createStatusArgs struct {
	ProjectID   string  `json:"project_id"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Color       *string `json:"color"`
	Description *string `json:"description"`
	Position    *int64  `json:"position"`
}

type updateStatusArgs struct {
	ProjectID       string  `json:"project_id"`
	StatusID        string  `json:"status_id"`
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Category        *string `json:"category"`
	Color           *string `json:"color"`
	Description     *string `json:"description"`
	Position        *int64  `json:"position"`
}

type createLabelArgs struct {
	ProjectID string  `json:"project_id"`
	Name      string  `json:"name"`
	Color     *string `json:"color"`
}

type updateLabelArgs struct {
	ProjectID       string  `json:"project_id"`
	LabelID         string  `json:"label_id"`
	ExpectedVersion uint64  `json:"expected_version"`
	Name            *string `json:"name"`
	Color           *string `json:"color"`
}

type createRelationArgs struct {
	TaskID      string                    `json:"task_id"`
	Kind        tasks.NewTaskRelationType `json:"type"`
	OtherTaskID string                    `json:"other_task_id"`
}

type deleteRelationArgs struct {
	TaskID     string `json:"task_id"`
	RelationID string `json:"relation_id"`
}

type logTimeArgs struct {
	TaskID   string  `json:"task_id"`
	Minutes  uint32  `json:"minutes"`
	WorkedOn *string `json:"worked_on"`
	Note     *string `json:"note"`
	Billable *bool   `json:"billable"`
	UserID   *string `json:"user_id"`
}

type updateTimeEntryArgs struct {
	EntryID         string  `json:"entry_id"`
	ExpectedVersion *uint64 `json:"expected_version"`
	Minutes         *uint32 `json:"minutes"`
	WorkedOn        *string `json:"worked_on"`
	Note            *string `json:"note"`
	Billable        *bool   `json:"billable"`
	UserID          *string `json:"user_id"`
}

type entryArgs struct {
	EntryID string `json:"entry_id"`
}

var deleted = map[string]bool{"deleted": true}

// two parses two ids in order.
func two(x, y string) (id.ID, id.ID, error) {
	first, err := id1(x)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	second, err := id1(y)
	return first, second, err
}

func init() {
	register("update_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateProjectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.UpdateProject(ctx, projectID, a.ExpectedVersion, a.Name, a.Color)
	})
	register("create_task_status", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createStatusArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.CreateStatus(ctx, projectID, tokenapi.StatusPatch{Name: &a.Name, Description: a.Description,
			Color: a.Color, Category: &a.Category, Position: a.Position})
	})
	register("update_task_status", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateStatusArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, statusID, err := two(a.ProjectID, a.StatusID)
		if err != nil {
			return nil, err
		}
		return api.UpdateStatus(ctx, projectID, statusID, a.ExpectedVersion, tokenapi.StatusPatch{Name: a.Name,
			Description: a.Description, Color: a.Color, Category: a.Category, Position: a.Position})
	})
	register("create_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createLabelArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.CreateLabel(ctx, projectID, a.Name, a.Color)
	})
	register("update_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateLabelArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, labelID, err := two(a.ProjectID, a.LabelID)
		if err != nil {
			return nil, err
		}
		return api.UpdateLabel(ctx, projectID, labelID, a.ExpectedVersion, a.Name, a.Color)
	})
	register("list_task_relations", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := api.Relations(ctx, a.TaskID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(list)}, nil
	})
	register("create_task_relation", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createRelationArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		relation, err := api.AddRelation(ctx, a.TaskID, a.Kind, a.OtherTaskID)
		var taskErr *tokenapi.TaskError
		if errors.As(err, &taskErr) && errors.Is(taskErr.Err, tasks.ErrConflict) {
			return nil, refusal("The tasks have a duplicate relation or a blocks relation in the other direction; delete it first")
		}
		if err != nil {
			return nil, err
		}
		return relation, nil
	})
	register("delete_task_relation", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteRelationArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		relationID, err := id1(a.RelationID)
		if err != nil {
			return nil, err
		}
		if err := api.RemoveRelation(ctx, a.TaskID, relationID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("list_time_entries", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		return api.TimeEntries(ctx, a.TaskID)
	})
	register("log_time", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a logTimeArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		userID, err := optionalID(a.UserID)
		if err != nil {
			return nil, err
		}
		return api.LogTime(ctx, a.TaskID, tasks.NewTimeEntry{UserID: userID, Minutes: a.Minutes, WorkedOn: a.WorkedOn,
			Note: deref(a.Note), Billable: deref(a.Billable)})
	})
	register("update_time_entry", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateTimeEntryArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		userID, err := optionalID(a.UserID)
		if err != nil {
			return nil, err
		}
		entryID, err := id1(a.EntryID)
		if err != nil {
			return nil, err
		}
		return api.UpdateTimeEntry(ctx, entryID, tasks.TimeEntryChanges{UserID: userID, Minutes: a.Minutes,
			WorkedOn: a.WorkedOn, Note: a.Note, Billable: a.Billable}, a.ExpectedVersion)
	})
	register("delete_time_entry", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a entryArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		entryID, err := id1(a.EntryID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteTimeEntry(ctx, entryID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
}

func deref[T any](value *T) T {
	var zero T
	if value == nil {
		return zero
	}
	return *value
}
