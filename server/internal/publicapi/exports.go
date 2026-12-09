package publicapi

// The export routes: exports belong to the token's only workspace, which the token already
// names. A token may run the one export mode that its only scope allows.

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "POST "+BasePath+"/exports", h.createExport)
		h.handle(r, "GET "+BasePath+"/exports/{export_id}", h.getExport)
		h.handle(r, "GET "+BasePath+"/exports/{export_id}/download", h.downloadExport)
	})
}

// exportAccess is export_access: the export that the token's scope allows.
func (h *routes) exportAccess(p *apitokens.Principal) (workspaceexport.ExportMode, error) {
	if h.Exports == nil {
		return "", errors.New("workspace export service not configured")
	}
	mode := apitokens.ExportMode(p.Scopes)
	if mode == "" || p.ServiceAccount != nil {
		return "", tokenapi.ErrMissingScope
	}
	return workspaceexport.ExportMode(mode), nil
}

// exportError maps an export refusal to a problem.
func exportError(err error) error {
	var storage *workspaceexport.StorageError
	switch {
	case errors.Is(err, workspaceexport.ErrNotFound):
		return notFound()
	case errors.Is(err, workspaceexport.ErrForbidden):
		return newProblem(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"The token's creator may no longer run this export: a full export needs a workspace owner or administrator.")
	case errors.Is(err, workspaceexport.ErrInProgress):
		return newProblem(http.StatusConflict, "export_in_progress", "Export in progress",
			"An export that you started is already being prepared.")
	case errors.Is(err, workspaceexport.ErrCancelled), errors.As(err, &storage):
		slog.Error("public workspace export request failed", "error", err)
	}
	return internal(err)
}

// exportReply is export_reply: 202 while the export is queued or running, 200 once it is ready or failed.
func exportReply(c *httpx.Ctx, export workspaceexport.WorkspaceExport, err error) error {
	if err != nil {
		return exportError(err)
	}
	if export.Status == workspaceexport.StatusQueued || export.Status == workspaceexport.StatusRunning {
		return c.JSON(http.StatusAccepted, export)
	}
	return c.OK(export)
}

type createExportBody struct {
	// full needs a workspace:export token, personal a workspace:export:personal token.
	Mode string `json:"mode"`
}

func (h *routes) createExport(c *httpx.Ctx, p *apitokens.Principal) error {
	mode, err := h.exportAccess(p)
	if err != nil {
		return err
	}
	var body createExportBody
	if c.DecodeJSON(&body) != nil || (body.Mode != "full" && body.Mode != "personal") {
		return invalidRequest("The JSON body must be {\"mode\": \"full\"} or {\"mode\": \"personal\"}.")
	}
	if workspaceexport.ExportMode(body.Mode) != mode {
		return tokenapi.ErrMissingScope
	}
	export, err := h.Exports.Start(c.Context(), p.WorkspaceID, p.ActorID, mode, c.RequestID())
	return exportReply(c, export, err)
}

func (h *routes) getExport(c *httpx.Ctx, p *apitokens.Principal) error {
	mode, err := h.exportAccess(p)
	if err != nil {
		return err
	}
	exportID, err := pathID(c, "export_id")
	if err != nil {
		return err
	}
	export, err := h.Exports.Get(c.Context(), p.WorkspaceID, exportID, p.ActorID, mode)
	return exportReply(c, export, err)
}

func (h *routes) downloadExport(c *httpx.Ctx, p *apitokens.Principal) error {
	mode, err := h.exportAccess(p)
	if err != nil {
		return err
	}
	exportID, err := pathID(c, "export_id")
	if err != nil {
		return err
	}
	current, err := h.Exports.Get(c.Context(), p.WorkspaceID, exportID, p.ActorID, mode)
	if err != nil {
		return exportError(err)
	}
	if current.Status != workspaceexport.StatusReady {
		return newProblem(http.StatusConflict, "export_not_ready", "Export not ready",
			"The export is queued, running or failed. Poll `GET /exports/{export_id}` until its status is `ready`.")
	}
	download, err := h.Exports.Download(c.Context(), p.WorkspaceID, exportID, p.ActorID, mode, c.RequestID())
	if err != nil {
		return exportError(err)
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
