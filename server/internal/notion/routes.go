package notion

// The Notion import API under /api/v1/workspaces/{workspace_id}/imports/notion. An import is
// visible only to the member who created it; everyone else (admins included) gets 404.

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
	service *NotionImportService
}

// Register adds the routes (import_router).
func Register(r *httpx.Router, auth *session.Authenticator, service *NotionImportService) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/notion", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/notion", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/notion/{import_id}", h.get)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/notion/{import_id}/start", h.start)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/notion/{import_id}/cancel", h.cancel)
}

type createBody struct {
	// Token is a Notion personal access token (recommended) or internal connection token. Validated with Notion,
	// stored encrypted, and deleted when the import ends.
	Token string `json:"token"`
}

// selectionBody is {"all": true} for everything the token can see, or {"notion_ids": [...]} for these pages and
// all their sub-pages.
type selectionBody struct {
	All       *bool     `json:"all"`
	NotionIDs *[]string `json:"notion_ids"`
}

// destinationBody is where the imported top-level pages go. With parent_page_id they become its sub-pages (and
// join its space); otherwise they go to the root of teamspace_id, of the caller's private space (private: true),
// or of the default teamspace.
type destinationBody struct {
	TeamspaceID  *string `json:"teamspace_id"`
	Private      *bool   `json:"private"`
	ParentPageID *string `json:"parent_page_id"`
}

type startBody struct {
	Selection   selectionBody   `json:"selection"`
	Destination destinationBody `json:"destination" default:""`
}

type detailQuery struct {
	// Include "tree" adds the scan tree; without it tree is null.
	Include *string `json:"include"`
}

type importList struct {
	Items []NotionImport `json:"items"`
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

// create validates the token with Notion, stores it encrypted and starts the scan.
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

// list is the caller's 20 most recent imports in this workspace (without trees).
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

// get is one of the caller's imports: status, progress and report. The scan tree (once scanned) only with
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

// start starts a scanned import with a selection and a destination.
func (h *routes) start(c *httpx.Ctx) error {
	var body startBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	var selection ImportSelection
	ids := body.Selection.NotionIDs
	switch all := body.Selection.All; {
	case all != nil && *all && ids == nil:
		selection.All = true
	case (all == nil || !*all) && ids != nil && len(*ids) > 0 && len(*ids) <= MaxPages:
		selection.NotionIDs = *ids
	default:
		return httpx.Validation("selection")
	}
	destination := ImportDestination{Private: body.Destination.Private}
	if raw := body.Destination.TeamspaceID; raw != nil {
		teamspaceID, err := id.Parse(*raw)
		if err != nil {
			return problem(ErrTeamspaceNotFound)
		}
		destination.TeamspaceID = &teamspaceID
	}
	if raw := body.Destination.ParentPageID; raw != nil {
		parentPageID, err := id.Parse(*raw)
		if err != nil {
			return problem(ErrPageNotFound)
		}
		destination.ParentPageID = &parentPageID
	}
	view, err := h.service.Start(c.Context(), workspaceID, userID, importID, selection, destination)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

// cancel cancels a scan or import and deletes its token; pages already imported stay.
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
	return httpx.NewError(http.StatusNotFound, "notion_import_not_found", "Import not found",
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
			"The server app key (ORBIT_APP_KEY) must be configured before importing from Notion.")
	case errors.Is(err, ErrTokenInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "notion_token_invalid", "Notion token invalid",
			"Notion rejected the token. Paste a valid personal access token or connection token.")
	case errors.Is(err, ErrNotionUnavailable):
		return httpx.NewError(http.StatusBadGateway, "notion_unavailable", "Notion unavailable",
			"Notion could not be reached. Try again in a moment.")
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "import_in_progress", "Import in progress",
			"You already have an import running. Wait for it to finish or cancel it.")
	case errors.Is(err, ErrStateConflict):
		return httpx.NewError(http.StatusConflict, "notion_import_state_conflict", "Import state conflict",
			"The import is not in a state that allows this action.")
	case errors.Is(err, ErrTooLarge):
		return httpx.NewError(http.StatusUnprocessableEntity, "notion_import_too_large", "Import too large",
			"An import can contain at most 5,000 pages.")
	case errors.Is(err, ErrPageNotFound):
		return httpx.NewError(http.StatusNotFound, "page_not_found", "Page not found",
			"The destination page was not found.")
	case errors.Is(err, ErrTeamspaceNotFound):
		return httpx.NewError(http.StatusNotFound, "teamspace_not_found", "Teamspace not found",
			"The destination teamspace was not found.")
	}
	slog.Error("Notion import storage failed", "error", err)
	return httpx.Internal(err)
}
