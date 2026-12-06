package publicapi

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// Blocks and related links between tasks.

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/tasks/{task}/relations", h.relations)
		h.handle(r, "POST "+ws+"/tasks/{task}/relations", h.createRelation)
		h.handle(r, "DELETE "+ws+"/tasks/{task}/relations/{relation_id}", h.deleteRelation)
	})
}

type createRelationBody struct {
	Kind   tasks.NewTaskRelationType `json:"type"`
	TaskID string                    `json:"task_id"`
}

func (h *routes) relations(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	relations, err := api.Relations(c.Context(), c.Path("task"))
	if err != nil {
		return err
	}
	return c.OK(List[tasks.TaskRelationRecord]{Items: relations})
}

func (h *routes) createRelation(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createRelationBody
	if err := h.body(c, p, apitokens.TasksWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	relation, err := api.AddRelation(c.Context(), c.Path("task"), body.Kind, body.TaskID)
	if err != nil {
		return err
	}
	return c.Created(relation)
}

func (h *routes) deleteRelation(c *httpx.Ctx, p *apitokens.Principal) error {
	relationID, err := pathID(c, "relation_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.RemoveRelation(c.Context(), c.Path("task"), relationID); err != nil {
		return err
	}
	return c.NoContent()
}
