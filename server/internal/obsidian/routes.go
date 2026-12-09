package obsidian

// The Obsidian import API under /api/v1/workspaces/{workspace_id}/imports/obsidian. An
// import is visible only to the member who created it; everyone else (admins included) gets 404.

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

type routes struct {
	auth    *session.Authenticator
	service *ObsidianImportService
}

// Register adds the routes. The upload's body limit is the server's request limit
// (ORBIT_UPLOAD_MAX_REQUEST_BYTES).
func Register(r *httpx.Router, auth *session.Authenticator, service *ObsidianImportService) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/obsidian", h.list)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/obsidian", h.create)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/imports/obsidian/{import_id}", h.get)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/obsidian/{import_id}/start", h.start)
	r.Handle("POST /api/v1/workspaces/{workspace_id}/imports/obsidian/{import_id}/cancel", h.cancel)
}

// selectionBody is {"all": true} for the whole vault, or {"paths": [...]} for these folders and notes (a folder
// brings everything in it).
type selectionBody struct {
	All   *bool     `json:"all"`
	Paths *[]string `json:"paths"`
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
	Items []ObsidianImport `json:"items"`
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

// create uploads a vault (multipart, one .zip in file), stores it and starts the scan.
func (h *routes) create(c *httpx.Ctx) error {
	// Authorize before the body is read.
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	upload, err := h.service.Prepare(c.Context(), workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	maxBytes := h.service.MaxArchiveBytes()
	name, size, err := receive(c.R, upload.Path, maxBytes)
	if err != nil {
		_ = os.Remove(upload.Path)
		return problem(err)
	}
	view, err := h.service.Create(c.Context(), workspaceID, userID, upload, name, size)
	if err != nil {
		return problem(err)
	}
	return c.Created(view)
}

// receive streams the file field to path; it returns the file name and size. Errors: ErrArchiveTooLarge,
// ErrArchiveInvalid, or a storage error (Unavailable).
func receive(r *http.Request, path string, maxBytes uint64) (string, uint64, error) {
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return "", 0, ErrArchiveInvalid
	}
	readFailure := func(err error) error {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ErrArchiveTooLarge
		}
		return ErrArchiveInvalid
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			return "", 0, ErrArchiveInvalid
		}
		if err != nil {
			return "", 0, readFailure(err)
		}
		_, disposition, _ := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if disposition["name"] != "file" {
			continue
		}
		name, ok := disposition["filename"]
		if !ok {
			name = "vault.zip"
		}
		file, err := os.Create(path)
		if err != nil {
			return "", 0, unavailable(err.Error())
		}
		var size uint64
		buffer := make([]byte, 64*1024)
		for {
			count, readErr := part.Read(buffer)
			if count > 0 {
				size += uint64(count)
				if size > maxBytes {
					file.Close()
					return "", 0, ErrArchiveTooLarge
				}
				if _, err := file.Write(buffer[:count]); err != nil {
					file.Close()
					return "", 0, unavailable(err.Error())
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				file.Close()
				return "", 0, readFailure(readErr)
			}
		}
		if err := file.Close(); err != nil {
			return "", 0, unavailable(err.Error())
		}
		return name, size, nil
	}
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
	paths := body.Selection.Paths
	switch all := body.Selection.All; {
	case all != nil && *all && paths == nil:
		selection.All = true
	case (all == nil || !*all) && paths != nil && len(*paths) > 0 && len(*paths) <= MaxPages:
		selection.Paths = *paths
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

// cancel cancels a scan or import and deletes the uploaded archive; pages already imported stay.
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
	return httpx.NewError(http.StatusNotFound, "obsidian_import_not_found", "Import not found",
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
	case errors.Is(err, ErrInProgress):
		return httpx.NewError(http.StatusConflict, "import_in_progress", "Import in progress",
			"You already have an import running. Wait for it to finish or cancel it.")
	case errors.Is(err, ErrStateConflict):
		return httpx.NewError(http.StatusConflict, "obsidian_import_state_conflict", "Import state conflict",
			"The import is not in a state that allows this action.")
	case errors.Is(err, ErrTooLarge):
		return httpx.NewError(http.StatusUnprocessableEntity, "obsidian_import_too_large", "Import too large",
			"An import can contain at most 5,000 pages.")
	case errors.Is(err, ErrArchiveTooLarge):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "obsidian_archive_too_large", "Archive too large",
			"The archive is larger than the server's upload limit.")
	case errors.Is(err, ErrArchiveInvalid):
		return httpx.NewError(http.StatusUnprocessableEntity, "obsidian_archive_invalid", "Not a zip archive",
			"Upload the vault as one .zip file.")
	case errors.Is(err, ErrPageNotFound):
		return httpx.NewError(http.StatusNotFound, "page_not_found", "Page not found",
			"The destination page was not found.")
	case errors.Is(err, ErrTeamspaceNotFound):
		return httpx.NewError(http.StatusNotFound, "teamspace_not_found", "Teamspace not found",
			"The destination teamspace was not found.")
	}
	slog.Error("Obsidian import storage failed", "error", err)
	return httpx.Internal(err)
}
