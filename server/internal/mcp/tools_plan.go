package mcp

// Milestones and cycles, and status and label deletes.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

type createMilestoneArgs struct {
	ProjectID   string  `json:"project_id"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	TargetAt    *string `json:"target_at"`
}

type updateMilestoneArgs struct {
	ProjectID       string              `json:"project_id"`
	MilestoneID     string              `json:"milestone_id"`
	ExpectedVersion uint64              `json:"expected_version"`
	Name            *string             `json:"name"`
	Description     httpx.Patch[string] `json:"description"`
	TargetAt        httpx.Patch[string] `json:"target_at"`
	Position        *int64              `json:"position"`
}

type deleteMilestoneArgs struct {
	ProjectID       string `json:"project_id"`
	MilestoneID     string `json:"milestone_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type createCycleArgs struct {
	ProjectID string  `json:"project_id"`
	Name      *string `json:"name"`
	StartsAt  *string `json:"starts_at"`
	EndsAt    *string `json:"ends_at"`
}

type updateCycleArgs struct {
	ProjectID       string              `json:"project_id"`
	CycleID         string              `json:"cycle_id"`
	ExpectedVersion uint64              `json:"expected_version"`
	Name            httpx.Patch[string] `json:"name"`
	StartsAt        *string             `json:"starts_at"`
	EndsAt          *string             `json:"ends_at"`
}

type deleteCycleArgs struct {
	ProjectID       string `json:"project_id"`
	CycleID         string `json:"cycle_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type deleteStatusArgs struct {
	ProjectID       string `json:"project_id"`
	StatusID        string `json:"status_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

type deleteLabelArgs struct {
	ProjectID       string `json:"project_id"`
	LabelID         string `json:"label_id"`
	ExpectedVersion uint64 `json:"expected_version"`
}

// planTime parses a date or time argument.
func planTime(raw *string, field string, offset int64) (*timestamp.Millis, error) {
	if raw == nil {
		return nil, nil
	}
	at, ok := tokenapi.ParsePlanTime(*raw, offset)
	if !ok {
		return nil, invalidParams(field + " must be YYYY-MM-DD or an RFC 3339 time such as 2026-11-23T00:00:00Z")
	}
	return &at, nil
}

func init() {
	register("create_milestone", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createMilestoneArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		targetAt, err := planTime(a.TargetAt, "target_at", tokenapi.NoonMS)
		if err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.CreateMilestone(ctx, projectID, a.Name, a.Description, targetAt)
	})
	register("update_milestone", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateMilestoneArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		changes := tasks.MilestoneChanges{Name: a.Name, Description: a.Description, Position: a.Position}
		if a.TargetAt.Set {
			at, err := planTime(a.TargetAt.Value, "target_at", tokenapi.NoonMS)
			if err != nil {
				return nil, err
			}
			changes.TargetAt = httpx.Patch[timestamp.Millis]{Set: true, Value: at}
		}
		projectID, milestoneID, err := two(a.ProjectID, a.MilestoneID)
		if err != nil {
			return nil, err
		}
		return api.UpdateMilestone(ctx, projectID, milestoneID, a.ExpectedVersion, changes)
	})
	register("delete_milestone", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteMilestoneArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, milestoneID, err := two(a.ProjectID, a.MilestoneID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteMilestone(ctx, projectID, milestoneID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("create_cycle", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a createCycleArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		startsAt, err := planTime(a.StartsAt, "starts_at", 0)
		if err != nil {
			return nil, err
		}
		endsAt, err := planTime(a.EndsAt, "ends_at", 0)
		if err != nil {
			return nil, err
		}
		projectID, err := id1(a.ProjectID)
		if err != nil {
			return nil, err
		}
		return api.CreateCycle(ctx, projectID, a.Name, startsAt, endsAt)
	})
	register("update_cycle", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a updateCycleArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		changes := tasks.CycleChanges{Name: a.Name}
		var err error
		if changes.StartsAt, err = planTime(a.StartsAt, "starts_at", 0); err != nil {
			return nil, err
		}
		if changes.EndsAt, err = planTime(a.EndsAt, "ends_at", 0); err != nil {
			return nil, err
		}
		projectID, cycleID, err := two(a.ProjectID, a.CycleID)
		if err != nil {
			return nil, err
		}
		return api.UpdateCycle(ctx, projectID, cycleID, a.ExpectedVersion, changes)
	})
	register("delete_cycle", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteCycleArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, cycleID, err := two(a.ProjectID, a.CycleID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteCycle(ctx, projectID, cycleID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("delete_task_status", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteStatusArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, statusID, err := two(a.ProjectID, a.StatusID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteStatus(ctx, projectID, statusID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
	register("delete_label", func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error) {
		var a deleteLabelArgs
		if err := decode(args, &a); err != nil {
			return nil, err
		}
		projectID, labelID, err := two(a.ProjectID, a.LabelID)
		if err != nil {
			return nil, err
		}
		if err := api.DeleteLabel(ctx, projectID, labelID, a.ExpectedVersion); err != nil {
			return nil, err
		}
		return deleted, nil
	})
}
