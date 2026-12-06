package trello

// The Trello import API under /api/v1/workspaces/{workspace_id}/imports/trello. Mirrors
// the Asana and Linear import APIs: an import is visible only to the member who created it; everyone else (admins
// included) gets 404.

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

// Register adds the routes (trello_import_router).
func Register(r *httpx.Router, auth *session.Authenticator, service *Service) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/trello", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/trello", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/trello/{import_id}", h.get)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/trello/{import_id}/start", h.start)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/trello/{import_id}/cancel", h.cancel)
}

type createBody struct {
	// Key is the API key of a Trello Power-Up (its Trello Auth tab in the Power-Up admin portal).
	Key string `json:"key"`
	// Token is a user token authorized for that key (scope=read). Both are validated with Trello, stored
	// encrypted, and deleted when the import ends.
	Token string `json:"token"`
}

type startBody struct {
	// BoardIDs are boards of the scan tree to import (each becomes a new Orbit project).
	BoardIDs []string `json:"board_ids"`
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

// create validates the API key and token with Trello, stores both encrypted and starts the scan.
func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Create(c.Context(), workspaceID, userID, body.Key, body.Token)
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

// list is the caller's 20 most recent Trello imports in this workspace (without trees).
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

// get is one of the caller's Trello imports: status, progress and report. The scan tree (once scanned) only with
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

// start starts a scanned import with the boards to import.
func (h *routes) start(c *httpx.Ctx) error {
	var body startBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	if len(body.BoardIDs) == 0 || len(body.BoardIDs) > 1_000 {
		return httpx.Validation("board_ids")
	}
	view, err := h.service.Start(c.Context(), workspaceID, userID, importID, body.BoardIDs)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

// cancel cancels a scan or import and deletes its API key and token; what was already imported stays.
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
	return httpx.NewError(http.StatusNotFound, "trello_import_not_found", "Import not found",
		"The requested import was not found.")
}

// problem is import_problem.
func problem(err error) error {
	var (
		invalid   *InvalidError
		rejected  *RejectedError
		malformed *MalformedError
	)
	switch {
	case errors.Is(err, ErrNotFound):
		return importNotFound()
	case errors.As(err, &invalid):
		return httpx.Validation(invalid.Field)
	case errors.Is(err, ErrAppKeyMissing):
		return httpx.NewError(http.StatusConflict, "app_key_missing", "App key missing",
			"The server app key (ORBIT_APP_KEY) must be configured before importing from Trello.")
	case errors.As(err, &rejected) && rejected.Credential == CredentialKey:
		return httpx.NewError(http.StatusUnprocessableEntity, "trello_key_invalid", "Trello API key invalid",
			"Trello rejected this API key ("+rejected.Reason+"). Copy the key again from the Trello Auth tab of your "+
				"Power-Up.")
	case rejected != nil:
		return httpx.NewError(http.StatusUnprocessableEntity, "trello_token_invalid", "Trello token invalid",
			"Trello rejected this token ("+rejected.Reason+"). Generate a new token for this API key and paste it.")
	case errors.As(err, &malformed) && malformed.Credential == CredentialKey:
		return httpx.NewError(http.StatusUnprocessableEntity, "trello_key_invalid", "Trello API key invalid",
			"This is not a Trello API key: a key has only letters and digits. Copy it again from the Trello Auth tab "+
				"of your Power-Up.")
	case malformed != nil:
		return httpx.NewError(http.StatusUnprocessableEntity, "trello_token_invalid", "Trello token invalid",
			"This is not a Trello token: a token has only letters and digits. Copy it again from the authorization "+
				"page.")
	case errors.Is(err, ErrTrelloUnavailable):
		return httpx.NewError(http.StatusBadGateway, "trello_unavailable", "Trello unavailable",
			"Trello could not be reached. Try again in a moment.")
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "import_in_progress", "Import in progress",
			"You already have an import running. Wait for it to finish or cancel it.")
	case errors.Is(err, ErrStateConflict):
		return httpx.NewError(http.StatusConflict, "trello_import_state_conflict", "Import state conflict",
			"The import is not in a state that allows this action.")
	}
	slog.Error("Trello import storage failed", "error", err)
	return httpx.Internal(err)
}
