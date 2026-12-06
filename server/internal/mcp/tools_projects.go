package mcp

// Project lifecycle and members, task bulk writes and reorders, cycle rollover and GitHub links.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type reorderItemArgs struct {
	ID              string `json:"id"`
	ExpectedVersion uint64 `json:"expected_version"`
	Position        int64  `json:"position"`
}

type projectVersionArgs struct {
	ProjectID       string `json:"project_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type projectMemberArgs struct {
	ProjectID string `json:"project_id"`
	UserID    string `json:"user_id"`
}

type cycleArgs struct {
	ProjectID string `json:"project_id"`
	CycleID   string `json:"cycle_id"`
}

// strictList decodes each item of a list argument with strict rules (unknown fields refused and required fields
// apply to the items too, which DecodeStrict checks only at the top level).
func strictList[T any](raw []json.RawMessage) ([]T, error) {
	out := make([]T, 0, len(raw))
	for _, item := range raw {
		var value T
		if err := httpx.DecodeStrict(item, &value); err != nil {
			return nil, invalidParams("Invalid tool arguments")
		}
		out = append(out, value)
	}
	return out, nil
}

func reorderItems(raw []json.RawMessage) ([]tokenapi.ReorderItem, error) {
	list, err := strictList[reorderItemArgs](raw)
	if err != nil {
		return nil, err
	}
	out := make([]tokenapi.ReorderItem, 0, len(list))
	for _, item := range list {
		out = append(out, tokenapi.ReorderItem{ID: item.ID, ExpectedVersion: item.ExpectedVersion, Position: item.Position})
	}
	return out, nil
}

func init() {
	register("bulk_update_tasks", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Updates []json.RawMessage `json:"updates"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := strictList[updateTaskArgs](a.Updates)
		if err != nil {
			return nil, err
		}
		updates := make([]tokenapi.BulkTaskUpdate, 0, len(list))
		for _, item := range list {
			patch, err := taskPatch(ctx, api, item)
			if err != nil {
				return nil, err
			}
			updates = append(updates, tokenapi.BulkTaskUpdate{Task: item.TaskID, ExpectedVersion: item.ExpectedVersion,
				Patch: patch})
		}
		return api.BulkUpdateTasks(ctx, updates)
	})
	register("reorder_tasks", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := reorderItems(a.Items)
		if err != nil {
			return nil, err
		}
		views, err := api.ReorderTasks(ctx, list)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(views)}, nil
	})
	register("list_task_github_links", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a taskArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		links, err := api.GithubLinks(ctx, a.TaskID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(links)}, nil
	})
	register("empty_task_trash", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var empty struct{}
		if err := decode(args, &empty); err != nil {
			return nil, err
		}
		return api.EmptyTaskTrash(ctx)
	})
	register("delete_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectVersionArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteProject(ctx, projectID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("list_project_trash", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a cursorArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		p, err := api.ProjectTrash(ctx, a.Cursor, limit(a.Limit))
		if err != nil {
			return nil, err
		}
		return page(p), nil
	})
	register("get_trashed_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.TrashedProject(ctx, projectID)
	})
	register("restore_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectVersionArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.RestoreProject(ctx, projectID, a.ExpectedVersion)
	})
	register("purge_project", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		if err := api.PurgeProject(ctx, projectID); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("list_project_members", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		members, err := api.ProjectMembers(ctx, projectID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(members)}, nil
	})
	register("add_project_member", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectMemberArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, userID, err := two(a.ProjectID, a.UserID)
		if err != nil {
			return nil, err
		}
		return api.AddProjectMember(ctx, projectID, userID)
	})
	register("remove_project_member", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a projectMemberArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, userID, err := two(a.ProjectID, a.UserID)
		if err != nil {
			return nil, err
		}
		if err := api.RemoveProjectMember(ctx, projectID, userID); err != nil {
			return nil, err
		}
		return map[string]bool{"removed": true}, nil
	})
	register("reorder_task_statuses", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ProjectID string            `json:"project_id"`
			Items     []json.RawMessage `json:"items"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := reorderItems(a.Items)
		if err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		statuses, err := api.ReorderStatuses(ctx, projectID, list)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(statuses)}, nil
	})
	register("reorder_milestones", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a struct {
			ProjectID string            `json:"project_id"`
			Items     []json.RawMessage `json:"items"`
		}
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		list, err := reorderItems(a.Items)
		if err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		milestones, err := api.ReorderMilestones(ctx, projectID, list)
		if err != nil {
			return nil, err
		}
		return map[string]any{"items": items(milestones)}, nil
	})
	register("move_unfinished_cycle_tasks", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a cycleArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, cycleID, err := two(a.ProjectID, a.CycleID)
		if err != nil {
			return nil, err
		}
		outcome, err := api.MoveUnfinishedCycleTasks(ctx, projectID, cycleID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"moved": outcome.Moved, "to_cycle": outcome.ToCycle}, nil
	})
}
