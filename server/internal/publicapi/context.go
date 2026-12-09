package publicapi

// context.go: teamspaces and task activity.

import (
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/teamspaces", h.teamspaces)
		h.handle(r, "GET "+ws+"/tasks/{task}/activity", h.taskActivity)
	})
}

func (h *routes) teamspaces(c *httpx.Ctx, p *apitokens.Principal) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	teamspaces, err := api.ListTeamspaces(c.Context())
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TeamspaceView]{Items: teamspaces})
}

func (h *routes) taskActivity(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.TaskActivityPage(c.Context(), c.Path("task"), q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TaskActivity]{Items: page.Items, NextCursor: page.NextCursor})
}
