package workspaceexport

// The routes: start, list and download the caller’s full or personal exports. A read-only
// (billing) workspace still exports.

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

type routes struct {
	auth    *session.Authenticator
	exports *Service
}

// Register mounts the export routes (workspace_export_router).
func Register(r *httpx.Router, auth *session.Authenticator, exports *Service) {
	h := &routes{auth: auth, exports: exports}
	r.Handle("POST /api/v1/workspaces/{workspace_id}/exports", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/exports", h.list)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/exports/{export_id}/download", h.download)
}

// withInstance gives a problem the instance of the handler: the path with its ids decoded.
func withInstance(err error, instance string) error {
	var problem *httpx.Error
	if errors.As(err, &problem) && problem.Instance == "" {
		problem.WithInstance(instance)
	}
	return err
}

// scope is the session's user and the workspace path id.
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, id.ID{}, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), tasks.NotFound())
	return workspaceID, s.User.ID, err
}

func requestedMode(c *httpx.Ctx) (ExportMode, error) {
	var query struct {
		Mode *string `json:"mode"`
	}
	if err := c.DecodeQuery(&query); err != nil {
		return "", err
	}
	if query.Mode == nil || *query.Mode == "full" {
		return ModeFull, nil
	}
	if *query.Mode == "personal" {
		return ModePersonal, nil
	}
	return "", httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request", "Choose full or personal export.")
}

// create starts an export of the selected mode (202). One export of the caller at a time
// (409).
func (h *routes) create(c *httpx.Ctx) error {
	instance := "/api/v1/workspaces/" + c.Path("workspace_id") + "/exports"
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return withInstance(err, instance)
	}
	mode, err := requestedMode(c)
	if err != nil {
		return withInstance(err, instance)
	}
	created, err := h.exports.queue(c.Context(), workspaceID, actorID, mode, false, c.RequestID())
	if err != nil {
		return withInstance(problem(err), instance)
	}
	return c.JSON(http.StatusAccepted, created)
}

// list is the caller's exports that have not expired, newest first.
func (h *routes) list(c *httpx.Ctx) error {
	instance := "/api/v1/workspaces/" + c.Path("workspace_id") + "/exports"
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return withInstance(err, instance)
	}
	mode, err := requestedMode(c)
	if err != nil {
		return withInstance(err, instance)
	}
	items, err := h.exports.List(c.Context(), workspaceID, actorID, mode)
	if err != nil {
		return withInstance(problem(err), instance)
	}
	return c.OK(WorkspaceExportList{Items: items})
}

// download is the ZIP archive of a ready export (the layout is in its README.txt).
func (h *routes) download(c *httpx.Ctx) error {
	instance := "/api/v1/workspaces/" + c.Path("workspace_id") + "/exports/" + c.Path("export_id") + "/download"
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return withInstance(err, instance)
	}
	exportID, err := httpx.ParseID(c.Path("export_id"), tasks.NotFound())
	if err != nil {
		return withInstance(err, instance)
	}
	mode, err := requestedMode(c)
	if err != nil {
		return withInstance(err, instance)
	}
	download, err := h.exports.Download(c.Context(), workspaceID, exportID, actorID, mode, c.RequestID())
	if err != nil {
		return withInstance(problem(err), instance)
	}
	defer download.Reader.Close()
	header := c.W.Header()
	header.Set("Content-Type", "application/zip")
	header.Set("Content-Disposition", "attachment; filename=\""+export.ASCIIFileName(download.FileName)+
		"\"; filename*="+export.RFC5987(download.FileName))
	header.Set("Content-Length", strconv.FormatUint(download.SizeBytes, 10))
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	c.W.WriteHeader(http.StatusOK)
	_, _ = io.Copy(c.W, download.Reader)
	return nil
}

// problem maps a service error to a problem.
func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return httpx.NewError(http.StatusNotFound, "workspace_resource_not_found", "Workspace resource not found",
			"The requested workspace resource was not found.")
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"You do not have permission for this export.")
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "export_in_progress", "Export in progress",
			"An export that you started is already being prepared. Wait until it is ready.")
	}
	slog.Error("workspace export request failed", "error", err.Error())
	return httpx.Internal(err)
}
