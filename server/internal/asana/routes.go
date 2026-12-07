package asana

// The Asana import API under /api/v1/workspaces/{workspace_id}/imports/asana. Mirrors
// the Notion import API: an import is visible only to the member who created it; everyone else (admins included)
// gets 404.

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth    *session.Authenticator
	service *Service
}

// Register adds the routes (asana_import_router).
func Register(r *httpx.Router, auth *session.Authenticator, service *Service) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/asana", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/asana", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/asana/{import_id}", h.get)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/asana/{import_id}/start", h.start)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/asana/{import_id}/cancel", h.cancel)
}

type createBody struct {
	// Token is an Asana personal access token. Validated with Asana, stored encrypted, and deleted when the import
	// ends.
	Token string `json:"token"`
}

type startBody struct {
	// ProjectGIDs are projects of the scan tree to import (each becomes a new Orbit project).
	ProjectGIDs []string `json:"project_gids"`
}

type detailQuery struct {
	// Include "tree" adds the scan tree; without it tree is null.
	Include *string `json:"include"`
}

type importList struct {
	Items []Import `json:"items"`
}

func (h *routes) scope(c *httpx.Ctx) (workspaceID, userID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), importNotFound())
	return workspaceID, s.User.ID, err
}

func (h *routes) importScope(c *httpx.Ctx) (workspaceID, userID, importID id.ID, err error) {
	if workspaceID, userID, err = h.scope(c); err != nil {
		return
	}
	importID, err = httpx.ParseID(c.Path("import_id"), importNotFound())
	return
}

// create validates the token with Asana, stores it encrypted and starts the scan.
func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Create(c.Context(), workspaceID, userID, body.Token)
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

// list is the caller's 20 most recent Asana imports in this workspace (without trees).
func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	items, err := h.service.List(c.Context(), workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	return c.OK(importList{Items: items})
}

// get is one of the caller's Asana imports: status, progress and report. The scan tree (once scanned) only with
// ?include=tree.
func (h *routes) get(c *httpx.Ctx) error {
	var query detailQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	if query.Include != nil && *query.Include != "tree" {
		return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
			"The request query is not valid for this endpoint.")
	}
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Get(c.Context(), workspaceID, userID, importID, query.Include != nil)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

// start starts a scanned import with the projects to import.
func (h *routes) start(c *httpx.Ctx) error {
	var body startBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	if len(body.ProjectGIDs) == 0 || len(body.ProjectGIDs) > 5_000 {
		return httpx.Validation("project_gids")
	}
	view, err := h.service.Start(c.Context(), workspaceID, userID, importID, body.ProjectGIDs)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

// cancel cancels a scan or import and deletes its token; what was already imported stays.
func (h *routes) cancel(c *httpx.Ctx) error {
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Cancel(c.Context(), workspaceID, userID, importID)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

func importNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "asana_import_not_found", "Import not found",
		"The requested import was not found.")
}

// problem is import_problem.
func problem(err error) error {
	var invalid *InvalidError
	switch {
	case errors.Is(err, ErrNotFound):
		return importNotFound()
	case errors.As(err, &invalid):
		return httpx.Validation(invalid.Field)
	case errors.Is(err, ErrAppKeyMissing):
		return httpx.NewError(http.StatusConflict, "app_key_missing", "App key missing",
			"The server app key (ORBIT_APP_KEY) must be configured before importing from Asana.")
	case errors.Is(err, ErrTokenInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "asana_token_invalid", "Asana token invalid",
			"Asana rejected the token. Paste a valid personal access token.")
	case errors.Is(err, ErrAsanaUnavailable):
		return httpx.NewError(http.StatusBadGateway, "asana_unavailable", "Asana unavailable",
			"Asana could not be reached. Try again in a moment.")
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "import_in_progress", "Import in progress",
			"You already have an import running. Wait for it to finish or cancel it.")
	case errors.Is(err, ErrStateConflict):
		return httpx.NewError(http.StatusConflict, "asana_import_state_conflict", "Import state conflict",
			"The import is not in a state that allows this action.")
	}
	slog.Error("Asana import storage failed", "error", err)
	return httpx.Internal(err)
}
