package teamspaces

import (
	"errors"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the teamspace routes (teamspace_router).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/teamspaces", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/teamspaces", h.create)
	r.Handle("PATCH /api/v1/workspaces/{workspace_id}/teamspaces/{teamspace_id}", h.update)
	r.Handle("DELETE /api/v1/workspaces/{workspace_id}/teamspaces/{teamspace_id}", h.delete)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/teamspaces/{teamspace_id}/move", h.move)
}

type createBody struct {
	// 1 to 100 characters after trimming.
	Name string  `json:"name"`
	Icon *string `json:"icon"`
}

type updateBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	// 1 to 100 characters after trimming.
	Name *string `json:"name"`
	// Absent: unchanged. null: cleared.
	Icon httpx.Patch[string] `json:"icon"`
	// The project whose docs the teamspace holds. Absent: unchanged. null: global docs.
	ProjectID httpx.Patch[id.ID] `json:"project_id"`
}

type moveBody struct {
	ExpectedVersion uint64 `json:"expected_version"`
	// Index among the workspace's teamspaces; larger values move it last. 0 makes it the default teamspace.
	Position int64 `json:"position"`
}

type mutationQuery struct {
	ExpectedVersion uint64 `json:"expected_version"`
}

func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	list, err := h.store.Teamspaces(c.Context(), workspaceID, actorID)
	if err != nil {
		return problem(err)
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
	name, err := validName(body.Name)
	if err != nil {
		return err
	}
	var icon *string
	if body.Icon != nil {
		value, err := validIcon(*body.Icon)
		if err != nil {
			return err
		}
		icon = &value
	}
	teamspace, err := h.store.Create(c.Context(), workspaceID, actorID, name, icon, c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.Created(teamspace)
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
	teamspaceID, err := httpx.ParseID(c.Path("teamspace_id"), notFound())
	if err != nil {
		return err
	}
	changes := Changes{ProjectID: body.ProjectID}
	if body.Name != nil {
		name, err := validName(*body.Name)
		if err != nil {
			return err
		}
		changes.Name = &name
	}
	if body.Icon.Set {
		changes.Icon.Set = true
		if body.Icon.Value != nil {
			icon, err := validIcon(*body.Icon.Value)
			if err != nil {
				return err
			}
			changes.Icon.Value = &icon
		}
	}
	teamspace, err := h.store.Update(c.Context(), workspaceID, teamspaceID, actorID, body.ExpectedVersion, changes,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(teamspace)
}

func (h *routes) delete(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	teamspaceID, err := httpx.ParseID(c.Path("teamspace_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.Delete(c.Context(), workspaceID, teamspaceID, actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

func (h *routes) move(c *httpx.Ctx) error {
	var body moveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	teamspaceID, err := httpx.ParseID(c.Path("teamspace_id"), notFound())
	if err != nil {
		return err
	}
	if body.Position < 0 {
		return httpx.Validation("position")
	}
	list, err := h.store.Move(c.Context(), workspaceID, teamspaceID, actorID, body.ExpectedVersion, body.Position,
		c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(list)
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func validName(value string) (string, error) {
	return httpx.Text(value, 100, 400, "name")
}

// validIcon: an emoji or a short custom emoji code; null clears it, a blank string is rejected.
func validIcon(value string) (string, error) {
	if strings.TrimSpace(value) == "" {
		return "", httpx.Validation("icon")
	}
	return httpx.Bounded(value, 64, 256, "icon")
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "teamspace_not_found", "Teamspace not found",
		"The requested teamspace was not found.")
}

// problem maps a store error to its response (teamspace_problem).
func problem(err error) error {
	var conflict *VersionConflictError
	switch {
	case errors.As(err, &conflict):
		return httpx.VersionConflict(conflict.Current)
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Only workspace owners and administrators may delete teamspaces.")
	case errors.Is(err, ErrNotEmpty):
		return httpx.NewError(http.StatusConflict, "teamspace_not_empty", "Teamspace not empty",
			"Move or delete the teamspace's pages before deleting it.")
	case errors.Is(err, ErrLastTeamspace):
		return httpx.NewError(http.StatusUnprocessableEntity, "last_teamspace", "Last teamspace",
			"A workspace keeps at least one teamspace.")
	case errors.Is(err, ErrProjectNotFound):
		return httpx.NewError(http.StatusUnprocessableEntity, "project_not_found", "Project not found",
			"The project does not exist or is not visible.")
	case errors.Is(err, ErrProjectTaken):
		return httpx.NewError(http.StatusConflict, "project_has_teamspace", "Project has a teamspace",
			"Another teamspace already holds this project's docs.")
	}
	return httpx.Internal(err)
}
