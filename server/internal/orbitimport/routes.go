package orbitimport

// The Orbit import API under /api/v1/workspaces/{workspace_id}/imports/orbit. Mirrors the
// Linear import API: an import is visible only to the member who created it; everyone else (admins included) gets
// 404. A full import needs an owner or admin of this workspace, a personal one any member but a guest.

import (
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

// UploadPathSuffix is the end of the archive upload route; the platform body limit lets it through.
const UploadPathSuffix = "/imports/orbit/upload"

// UploadBodyLimit is the largest upload request: the archive and room for the multipart boundaries and headers.
func UploadBodyLimit(maxArchiveBytes uint64) int64 {
	return int64(min(maxArchiveBytes, uint64(1)<<62)) + 64*1024
}

type routes struct {
	auth    *session.Authenticator
	service *Service
}

// Register adds the routes.
func Register(r *httpx.Router, auth *session.Authenticator, service *Service) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/orbit", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/orbit", h.create)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/orbit/upload", h.upload)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/orbit/{import_id}", h.get)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/orbit/{import_id}/start", h.start)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/orbit/{import_id}/cancel", h.cancel)
}

type createBody struct {
	// URL is the other Orbit instance, https://orbit.example.com.
	URL string `json:"url"`
	// Token is an export API token of the source workspace (workspace:export for a full import,
	// workspace:export:personal for a personal one). Stored encrypted and deleted once the archive is downloaded.
	Token string `json:"token"`
}

type startBody struct {
	Selection Selection `json:"selection"`
}

type detailQuery struct {
	// Include "tree" adds the tree; without it tree is null.
	Include *string `json:"include"`
}

type importList struct {
	Imports []OrbitImport `json:"imports"`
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

// create validates the token with the other instance, stores it encrypted and starts the fetch.
func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Create(c.Context(), workspaceID, userID, body.URL, body.Token)
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

// upload takes an export archive (multipart, one .zip in file), stores it and reads it.
func (h *routes) upload(c *httpx.Ctx) error {
	// Authorize before the body is read.
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	upload, err := h.service.PrepareUpload(c.Context(), workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	size, err := receive(c.R, upload, h.service.MaxArchive())
	if err != nil {
		_ = os.Remove(upload.Path)
		return problem(err)
	}
	view, err := h.service.CreateUpload(c.Context(), workspaceID, userID, upload, size)
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

// receive streams the file field to the upload's path and returns its size. Errors: ErrExportTooLarge,
// ErrFormatUnsupported (not multipart, no file field, a malformed body) or a storage error.
func receive(r *http.Request, upload Upload, maxBytes uint64) (uint64, error) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return 0, ErrFormatUnsupported
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	readFailure := func(err error) error {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ErrExportTooLarge
		}
		return ErrFormatUnsupported
	}
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return 0, ErrFormatUnsupported
		}
		if err != nil {
			return 0, readFailure(err)
		}
		if part.FormName() != "file" {
			continue
		}
		file, err := os.Create(upload.Path)
		if err != nil {
			return 0, unavailable(err.Error())
		}
		var size uint64
		buffer := make([]byte, 64*1024)
		for {
			n, readErr := part.Read(buffer)
			size += uint64(n)
			if size > maxBytes {
				file.Close()
				return 0, ErrExportTooLarge
			}
			if n > 0 {
				if _, err := file.Write(buffer[:n]); err != nil {
					file.Close()
					return 0, unavailable(err.Error())
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				file.Close()
				return 0, readFailure(readErr)
			}
		}
		if err := file.Close(); err != nil {
			return 0, unavailable(err.Error())
		}
		return size, nil
	}
}

// list is the caller's 20 most recent Orbit imports in this workspace (without trees).
func (h *routes) list(c *httpx.Ctx) error {
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	imports, err := h.service.List(c.Context(), workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	return c.OK(importList{Imports: imports})
}

// get is one of the caller's Orbit imports: status, phase, progress and report. The tree (once ready) only with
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

// start starts a ready import with what to import.
func (h *routes) start(c *httpx.Ctx) error {
	var body startBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, importID, err := h.importScope(c)
	if err != nil {
		return err
	}
	view, err := h.service.Start(c.Context(), workspaceID, userID, importID, body.Selection)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}

// cancel cancels a fetch or import and deletes its token and archive; what was already imported stays.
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
	return httpx.NewError(http.StatusNotFound, "orbit_import_not_found", "Import not found",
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
			"The server app key (ORBIT_APP_KEY) must be configured before importing from another Orbit.")
	case errors.Is(err, ErrURLInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "orbit_url_invalid", "Instance URL invalid",
			"Enter the other Orbit's address as https://orbit.example.com.")
	case errors.Is(err, ErrTokenInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "orbit_token_invalid", "API token invalid",
			"The other Orbit rejected the API token. Paste a valid export token.")
	case errors.Is(err, ErrScopeMissing):
		return httpx.NewError(http.StatusUnprocessableEntity, "orbit_scope_missing", "Export scope missing",
			"The API token is not an export token. Create one with the workspace:export or "+
				"workspace:export:personal scope.")
	case errors.Is(err, ErrUnreachable):
		return httpx.NewError(http.StatusBadGateway, "orbit_unreachable", "Orbit instance unreachable",
			"The other Orbit could not be reached. Check the address and try again in a moment.")
	case errors.Is(err, ErrExportTooLarge):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "orbit_export_too_large", "Export too large",
			"The archive is larger than the server's import limit.")
	case errors.Is(err, ErrFormatUnsupported):
		return httpx.NewError(http.StatusUnprocessableEntity, "orbit_format_unsupported", "Not an Orbit export",
			"Upload the ZIP archive of an Orbit workspace export.")
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "import_in_progress", "Import in progress",
			"You already have an import running. Wait for it to finish or cancel it.")
	case errors.Is(err, ErrStateConflict):
		return httpx.NewError(http.StatusConflict, "orbit_import_state_conflict", "Import state conflict",
			"The import is not in a state that allows this action.")
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "forbidden", "Forbidden",
			"A full import needs a workspace owner or administrator.")
	}
	slog.Error("Orbit import storage failed", "error", err)
	return httpx.Internal(err)
}
