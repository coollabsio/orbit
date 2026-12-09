package views

// Session-authenticated like the task routes; errors use tasks.Problem (task_problem).

import (
	"errors"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// maxOrderIDs bounds one favorites or project reorder; far above any real sidebar.
const maxOrderIDs = 500

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the view routes (view_router).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/views", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/views", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/views/{view_id}", h.get)
	r.Handle("PATCH /api/v1/workspaces/{workspace_id}/views/{view_id}", h.update)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/views/{view_id}", h.delete)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/views/{view_id}/favorite", h.favorite)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/views/{view_id}/favorite", h.unfavorite)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/view-favorites/order", h.reorderFavorites)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/view-preferences/{page_key}", h.getPreference)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/view-preferences/{page_key}", h.putPreference)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/project-order", h.getProjectOrder)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/project-order", h.putProjectOrder)
}

type createBody struct {
	// 1 to 80 characters after trimming.
	Name string `json:"name"`
	// Up to 500 characters.
	Description string `json:"description" default:""`
	// Icon name: ASCII letters, digits, - or _, up to 64 bytes.
	Icon *string `json:"icon"`
	// #rrggbb.
	Color      *string              `json:"color"`
	Visibility Visibility           `json:"visibility"`
	State      taskfilter.ViewState `json:"state"`
}

type updateBody struct {
	ExpectedVersion int64   `json:"expected_version"`
	Name            *string `json:"name"`
	Description     *string `json:"description"`
	// Absent: unchanged. null: clear.
	Icon  httpx.Patch[string] `json:"icon"`
	Color httpx.Patch[string] `json:"color"`
	// Only the view's owner may change this.
	Visibility *Visibility           `json:"visibility"`
	State      *taskfilter.ViewState `json:"state"`
}

type favoritesOrderBody struct {
	// Every view the caller has favorited in this workspace, in the new order.
	ViewIDs []string `json:"view_ids"`
}

type preferenceBody struct {
	State taskfilter.ViewState `json:"state"`
}

// projectOrder is ProjectOrder: the caller's own order of projects in the Tasks sidebar.
type projectOrder struct {
	ProjectIDs []string `json:"project_ids"`
}

func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	return tasks.Scope(c, h.auth)
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.ListViews(c.Context(), workspaceID, actorID)
	if err != nil {
		return tasks.Problem(err)
	}
	return c.OK(list)
}

func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	record, err := h.store.CreateView(c.Context(), workspaceID, actorID, ViewCreate{Name: body.Name,
		Description: body.Description, Icon: body.Icon, Color: body.Color, Visibility: body.Visibility,
		State: body.State}, c.RequestID())
	if err != nil {
		return tasks.Problem(err)
	}
	return c.Created(record)
}

func (h *routes) get(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := tasks.ParseID(c.Path("view_id"))
	if err != nil {
		return err
	}
	record, err := h.store.GetView(c.Context(), workspaceID, actorID, viewID)
	if err != nil {
		return tasks.Problem(err)
	}
	return c.OK(record)
}

func (h *routes) update(c *httpx.Ctx) error {
	var body updateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := tasks.ParseID(c.Path("view_id"))
	if err != nil {
		return err
	}
	record, err := h.store.UpdateView(c.Context(), workspaceID, actorID, viewID, ViewUpdate{
		ExpectedVersion: body.ExpectedVersion, Name: body.Name, Description: body.Description,
		Icon: Patch{Set: body.Icon.Set, Value: body.Icon.Value}, Color: Patch{Set: body.Color.Set, Value: body.Color.Value},
		Visibility: body.Visibility, State: body.State}, c.RequestID())
	if err != nil {
		return tasks.Problem(err)
	}
	return c.OK(record)
}

func (h *routes) delete(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := tasks.ParseID(c.Path("view_id"))
	if err != nil {
		return err
	}
	if err := h.store.DeleteView(c.Context(), workspaceID, actorID, viewID, c.RequestID()); err != nil {
		return tasks.Problem(err)
	}
	return c.NoContent()
}

func (h *routes) favorite(c *httpx.Ctx) error   { return h.changeFavorite(c, true) }
func (h *routes) unfavorite(c *httpx.Ctx) error { return h.changeFavorite(c, false) }

func (h *routes) changeFavorite(c *httpx.Ctx, favorite bool) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewID, err := tasks.ParseID(c.Path("view_id"))
	if err != nil {
		return err
	}
	if err := h.store.SetFavorite(c.Context(), workspaceID, actorID, viewID, favorite, c.RequestID()); err != nil {
		return tasks.Problem(err)
	}
	return c.NoContent()
}

func (h *routes) reorderFavorites(c *httpx.Ctx) error {
	var body favoritesOrderBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	viewIDs, err := parseIDs(body.ViewIDs, "view_ids")
	if err != nil {
		return tasks.Problem(err)
	}
	if err := h.store.ReorderFavorites(c.Context(), workspaceID, actorID, viewIDs, c.RequestID()); err != nil {
		return tasks.Problem(err)
	}
	return c.NoContent()
}

// parseIDs parses ids: at most maxOrderIDs ids; one that does not parse is Invalid(field).
func parseIDs(values []string, field string) ([]id.ID, error) {
	if len(values) > maxOrderIDs {
		return nil, tasks.Invalid(field)
	}
	ids := make([]id.ID, 0, len(values))
	for _, value := range values {
		parsed, err := id.Parse(value)
		if err != nil {
			return nil, tasks.Invalid(field)
		}
		ids = append(ids, parsed)
	}
	return ids, nil
}

func (h *routes) getPreference(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return preferenceInstance(c, err)
	}
	record, err := h.store.GetPreference(c.Context(), workspaceID, actorID, c.Path("page_key"))
	if err != nil {
		return preferenceInstance(c, tasks.Problem(err))
	}
	return c.OK(record)
}

// preferenceInstance sets the instance of a view preference problem as the server has always formatted it: from the decoded path
// parameters, so `project%3A<id>` reads `project:<id>`.
func preferenceInstance(c *httpx.Ctx, err error) error {
	var problem *httpx.Error
	if errors.As(err, &problem) {
		return problem.WithInstance("/api/v1/workspaces/" + c.Path("workspace_id") + "/view-preferences/" +
			c.Path("page_key"))
	}
	return err
}

func (h *routes) putPreference(c *httpx.Ctx) error {
	var body preferenceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return preferenceInstance(c, err)
	}
	record, err := h.store.PutPreference(c.Context(), workspaceID, actorID, c.Path("page_key"), body.State)
	if err != nil {
		return preferenceInstance(c, tasks.Problem(err))
	}
	return c.OK(record)
}

func (h *routes) getProjectOrder(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	ids, err := h.store.ProjectOrder(c.Context(), workspaceID, actorID)
	if err != nil {
		return tasks.Problem(err)
	}
	order := projectOrder{ProjectIDs: make([]string, 0, len(ids))}
	for _, projectID := range ids {
		order.ProjectIDs = append(order.ProjectIDs, projectID.String())
	}
	return c.OK(order)
}

func (h *routes) putProjectOrder(c *httpx.Ctx) error {
	var body projectOrder
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	projectIDs, err := parseIDs(body.ProjectIDs, "project_ids")
	if err != nil {
		return tasks.Problem(err)
	}
	if err := h.store.SetProjectOrder(c.Context(), workspaceID, actorID, projectIDs); err != nil {
		return tasks.Problem(err)
	}
	return c.NoContent()
}
