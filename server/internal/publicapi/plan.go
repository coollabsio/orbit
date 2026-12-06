package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// milestone and cycle writes, and status and label deletes. A date field takes YYYY-MM-DD or an
// RFC 3339 time, as the MCP tools do.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "POST "+ws+"/projects/{project_id}/milestones", h.createMilestone)
		h.handle(r, "PATCH "+ws+"/projects/{project_id}/milestones/{milestone_id}", h.updateMilestone)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/milestones/{milestone_id}", h.deleteMilestone)
		h.handle(r, "POST "+ws+"/projects/{project_id}/cycles", h.createCycle)
		h.handle(r, "PATCH "+ws+"/projects/{project_id}/cycles/{cycle_id}", h.updateCycle)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/cycles/{cycle_id}", h.deleteCycle)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/statuses/{status_id}", h.deleteStatus)
		h.handle(r, "DELETE "+ws+"/projects/{project_id}/labels/{label_id}", h.deleteLabel)
	})
}

type createMilestoneBody struct {
	Name        string  `json:"name"`
	Description *string `json:"description"`
	TargetAt    *string `json:"target_at"`
}

type updateMilestoneBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Name            *string             `json:"name"`
	Description     httpx.Patch[string] `json:"description"`
	TargetAt        httpx.Patch[string] `json:"target_at"`
	Position        *int64              `json:"position"`
}

type createCycleBody struct {
	Name     *string `json:"name"`
	StartsAt *string `json:"starts_at"`
	EndsAt   *string `json:"ends_at"`
}

type updateCycleBody struct {
	ExpectedVersion uint64              `json:"expected_version"`
	Name            httpx.Patch[string] `json:"name"`
	StartsAt        *string             `json:"starts_at"`
	EndsAt          *string             `json:"ends_at"`
}

const (
	targetAtDetail = "target_at must be YYYY-MM-DD or an RFC 3339 time"
	startsAtDetail = "starts_at must be YYYY-MM-DD or an RFC 3339 time"
	endsAtDetail   = "ends_at must be YYYY-MM-DD or an RFC 3339 time"
)

// planTime is plan_time: nil stays nil; text that is not a day or a time is invalid.
func planTime(raw *string, dayOffsetMS int64, invalid string) (*timestamp.Millis, error) {
	if raw == nil {
		return nil, nil
	}
	t, ok := tokenapi.ParsePlanTime(*raw, dayOffsetMS)
	if !ok {
		return nil, &tokenapi.InvalidError{Message: invalid}
	}
	return &t, nil
}

func (h *routes) createMilestone(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body createMilestoneBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	targetAt, err := planTime(body.TargetAt, tokenapi.NoonMS, targetAtDetail)
	if err != nil {
		return err
	}
	milestone, err := api.CreateMilestone(c.Context(), project, body.Name, body.Description, targetAt)
	if err != nil {
		return err
	}
	return c.Created(milestoneOut(milestone))
}

func (h *routes) updateMilestone(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	milestoneID, err := pathID(c, "milestone_id")
	if err != nil {
		return err
	}
	var body updateMilestoneBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	changes := tasks.MilestoneChanges{Name: body.Name, Description: body.Description, Position: body.Position}
	if body.TargetAt.Set {
		targetAt, err := planTime(body.TargetAt.Value, tokenapi.NoonMS, targetAtDetail)
		if err != nil {
			return err
		}
		changes.TargetAt = httpx.Patch[timestamp.Millis]{Set: true, Value: targetAt}
	}
	milestone, err := api.UpdateMilestone(c.Context(), project, milestoneID, body.ExpectedVersion, changes)
	if err != nil {
		return err
	}
	return c.OK(milestoneOut(milestone))
}

func (h *routes) deleteMilestone(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	milestoneID, err := pathID(c, "milestone_id")
	if err != nil {
		return err
	}
	var query expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteMilestone(c.Context(), project, milestoneID, query.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) createCycle(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	var body createCycleBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	startsAt, err := planTime(body.StartsAt, 0, startsAtDetail)
	if err != nil {
		return err
	}
	endsAt, err := planTime(body.EndsAt, 0, endsAtDetail)
	if err != nil {
		return err
	}
	cycle, err := api.CreateCycle(c.Context(), project, body.Name, startsAt, endsAt)
	if err != nil {
		return err
	}
	return c.Created(cycleOut(cycle))
}

func (h *routes) updateCycle(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	cycleID, err := pathID(c, "cycle_id")
	if err != nil {
		return err
	}
	var body updateCycleBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	startsAt, err := planTime(body.StartsAt, 0, startsAtDetail)
	if err != nil {
		return err
	}
	endsAt, err := planTime(body.EndsAt, 0, endsAtDetail)
	if err != nil {
		return err
	}
	changes := tasks.CycleChanges{Name: body.Name, StartsAt: startsAt, EndsAt: endsAt}
	cycle, err := api.UpdateCycle(c.Context(), project, cycleID, body.ExpectedVersion, changes)
	if err != nil {
		return err
	}
	return c.OK(cycleOut(cycle))
}

func (h *routes) deleteCycle(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	cycleID, err := pathID(c, "cycle_id")
	if err != nil {
		return err
	}
	var query expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteCycle(c.Context(), project, cycleID, query.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) deleteStatus(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	statusID, err := pathID(c, "status_id")
	if err != nil {
		return err
	}
	var query expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteStatus(c.Context(), project, statusID, query.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) deleteLabel(c *httpx.Ctx, p *apitokens.Principal) error {
	project, err := pathID(c, "project_id")
	if err != nil {
		return err
	}
	labelID, err := pathID(c, "label_id")
	if err != nil {
		return err
	}
	var query expectedVersionQuery
	if err := h.query(c, p, apitokens.TasksWrite, &query); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteLabel(c.Context(), project, labelID, query.ExpectedVersion); err != nil {
		return err
	}
	return c.NoContent()
}
