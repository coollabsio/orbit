package publicapi

// database_views.go: docs database creation, views and linked views under
// /databases and /docs/{page_id}.

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "POST "+ws+"/databases", h.createDatabase)
		h.handle(r, "GET "+ws+"/docs/{page_id}/database/views", h.databaseViews)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/views", h.createView)
		h.handle(r, "GET "+ws+"/docs/{page_id}/database/views/{view_id}", h.databaseView)
		h.handle(r, "PATCH "+ws+"/docs/{page_id}/database/views/{view_id}", h.updateView)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/database/views/{view_id}", h.deleteView)
		h.handle(r, "POST "+ws+"/docs/{page_id}/database/links", h.createLink)
		h.handle(r, "DELETE "+ws+"/docs/{page_id}/database/links/{link_id}", h.deleteLink)
	})
}

type createDatabaseBody struct {
	ParentID    *id.ID                         `json:"parent_id"`
	TeamspaceID *id.ID                         `json:"teamspace_id"`
	Private     *bool                          `json:"private"`
	Title       string                         `json:"title" default:""`
	Icon        *string                        `json:"icon"`
	Properties  *[]databases.AgentPropertySpec `json:"properties"`
	Views       *[]databases.AgentViewSpec     `json:"views"`
}

type linkQuery struct {
	LinkID *id.ID `json:"link_id"`
}

type createLinkBody struct {
	HostPageID id.ID  `json:"host_page_id"`
	FromViewID *id.ID `json:"from_view_id"`
}

// views is the list of a database's views (no cursor).
type views struct {
	Items []databases.AgentViewDetail `json:"items"`
}

func (h *routes) createDatabase(c *httpx.Ctx, p *apitokens.Principal) error {
	var body createDatabaseBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	input := tokenapi.NewDatabase{ParentID: body.ParentID, TeamspaceID: body.TeamspaceID, Private: body.Private,
		Title: body.Title, Icon: body.Icon}
	if body.Properties != nil {
		input.Properties = append([]databases.AgentPropertySpec{}, *body.Properties...)
	}
	if body.Views != nil {
		input.Views = append([]databases.AgentViewSpec{}, *body.Views...)
	}
	database, err := api.CreateDatabase(c.Context(), input)
	if err != nil {
		return err
	}
	return c.Created(database)
}

func (h *routes) databaseViews(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var q linkQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	items, err := api.DatabaseViews(c.Context(), pageID, q.LinkID)
	if err != nil {
		return err
	}
	if items == nil {
		items = []databases.AgentViewDetail{}
	}
	return c.OK(views{Items: items})
}

func (h *routes) databaseView(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, viewID, err := viewPath(c)
	if err != nil {
		return err
	}
	var q linkQuery
	if err := h.query(c, p, apitokens.DocsRead, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.DatabaseView(c.Context(), pageID, viewID, q.LinkID)
	if err != nil {
		return err
	}
	return c.OK(view)
}

func (h *routes) createView(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var q linkQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	var spec databases.AgentViewSpec
	if err := agentBody(c, p, apitokens.DocsWrite, &spec); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.CreateDatabaseView(c.Context(), pageID, q.LinkID, spec)
	if err != nil {
		return err
	}
	return c.Created(view)
}

func (h *routes) updateView(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, viewID, err := viewPath(c)
	if err != nil {
		return err
	}
	var q linkQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	var changes databases.AgentViewChanges
	if err := agentBody(c, p, apitokens.DocsWrite, &changes); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	view, err := api.UpdateDatabaseView(c.Context(), pageID, viewID, q.LinkID, changes)
	if err != nil {
		return err
	}
	return c.OK(view)
}

func (h *routes) deleteView(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, viewID, err := viewPath(c)
	if err != nil {
		return err
	}
	var q linkQuery
	if err := h.query(c, p, apitokens.DocsWrite, &q); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteDatabaseView(c.Context(), pageID, viewID, q.LinkID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) createLink(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	var body createLinkBody
	if err := h.body(c, p, apitokens.DocsWrite, &body); err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	linked, err := api.CreateDatabaseLink(c.Context(), pageID, body.HostPageID, body.FromViewID)
	if err != nil {
		return err
	}
	return c.Created(linked)
}

func (h *routes) deleteLink(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	linkID, err := pathID(c, "link_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteDatabaseLink(c.Context(), pageID, linkID); err != nil {
		return err
	}
	return c.NoContent()
}

// agentBody is the `input!` macro for a body that is a databases agent type (AgentViewSpec, AgentViewChanges):
// those decode themselves with strict JSON rules (UnmarshalJSON), so the JSON object goes to them as it is.
func agentBody(c *httpx.Ctx, p *apitokens.Principal, scope apitokens.Scope, dst json.Unmarshaler) error {
	if !p.Allows(scope) {
		return problem(tokenapi.ErrMissingScope)
	}
	object, err := c.DecodeJSONObject()
	if err != nil {
		return invalidInput()
	}
	raw, err := jsonx.Marshal(object)
	if err != nil || dst.UnmarshalJSON(raw) != nil {
		return invalidInput()
	}
	return nil
}

func viewPath(c *httpx.Ctx) (pageID, viewID id.ID, err error) {
	if pageID, err = pathID(c, "page_id"); err != nil {
		return id.ID{}, id.ID{}, err
	}
	viewID, err = pathID(c, "view_id")
	return pageID, viewID, err
}
