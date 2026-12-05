package importpeople

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth     *session.Authenticator
	database *db.Database
}

// Register adds the people import routes.
func Register(r *httpx.Router, auth *session.Authenticator, database *db.Database) {
	h := &routes{auth: auth, database: database}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/import-people", h.list)
	r.Handle("PUT /api/v1/workspaces/{workspace_id}/import-people/{person_id}", h.update)
}

type listResponse struct {
	Items []Person `json:"items"`
}

type updateBody struct {
	// The member who gets the person's tasks; null takes them back off the tasks.
	UserID *string `json:"user_id"`
}

// list: the people that Asana, Linear and Trello imports could not assign (no member had their email), with their
// tasks that are not deleted. Workspace admins only.
func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	items, err := List(c.Context(), h.database, workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	return c.OK(listResponse{Items: items})
}

// update maps a person to a member (any member; the email need not match): their tasks lose the previously mapped
// member and get this one, without notifications. Workspace admins only.
func (h *routes) update(c *httpx.Ctx) error {
	var body updateBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	personID, err := httpx.ParseID(c.Path("person_id"), notFound())
	if err != nil {
		return err
	}
	var userID *id.ID
	if body.UserID != nil {
		parsed, err := id.Parse(*body.UserID)
		if err != nil {
			return httpx.Validation("user_id")
		}
		userID = &parsed
	}
	person, err := SetMember(c.Context(), h.database, workspaceID, actorID, personID, userID, c.RequestID())
	if err != nil {
		return problem(err)
	}
	return c.OK(person)
}

// scope is the signed-in user (401 first) and the workspace of the path.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, userID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "import_person_not_found", "Person not found",
		"The requested person from an import was not found.")
}

func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Action forbidden",
			"Only workspace admins can assign people from imports.")
	case errors.Is(err, ErrInvalidMember):
		return httpx.Validation("user_id")
	}
	return httpx.Internal(err)
}
