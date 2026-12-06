package pagefiles

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the page file routes (page_file_router): POST .../files (multipart, one `file` field) and GET
// .../files/{file_id} (download).
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	r.Handle("POST /api/v1/workspaces/{workspace_id}/pages/{page_id}/files", h.upload)
	r.Handle("GET /api/v1/workspaces/{workspace_id}/pages/{page_id}/files/{file_id}", h.download)
}

func (h *routes) upload(c *httpx.Ctx) error {
	// Authorize before the body is read.
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	workspaceID, err := httpx.ParseID(c.Path("workspace_id"), notFound())
	if err != nil {
		return err
	}
	pageID, err := httpx.ParseID(c.Path("page_id"), notFound())
	if err != nil {
		return err
	}
	actorID := s.User.ID
	if err := h.store.AuthorizeUpload(c.Context(), workspaceID, pageID, actorID); err != nil {
		return problem(err)
	}
	staged, err := attachments.StageSingleFile(c.Context(), h.store.Uploads(), c.R, workspaceID, actorID)
	if err != nil {
		switch {
		case errors.Is(err, attachments.ErrUploadTooLarge):
			return tooLarge()
		case errors.Is(err, attachments.ErrInvalidMultipart):
			return invalidMultipart()
		}
		return uploadProblem(err)
	}
	defer staged.Discard(c.Context())
	file, err := h.store.Finalize(c.Context(), workspaceID, pageID, actorID, staged.Upload, c.RequestID())
	if err != nil {
		return problem(err)
	}
	staged.Complete()
	return c.Created(file)
}

func (h *routes) download(c *httpx.Ctx) error {
	s, err := h.auth.Require(c)
	if err != nil {
		return err
	}
	workspaceID, err := httpx.ParseID(c.Path("workspace_id"), notFound())
	if err != nil {
		return err
	}
	pageID, err := httpx.ParseID(c.Path("page_id"), notFound())
	if err != nil {
		return err
	}
	fileID, err := httpx.ParseID(c.Path("file_id"), notFound())
	if err != nil {
		return err
	}
	download, err := h.store.Download(c.Context(), workspaceID, pageID, fileID, s.User.ID)
	if err != nil {
		return problem(err)
	}
	return attachments.WriteDownload(c, download)
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "page_file_not_found", "File not found",
		"The requested page or file was not found.")
}

func invalidMultipart() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		"The request must contain exactly one file field named \"file\".")
}

func tooLarge() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
		"The upload exceeds the configured size limit.")
}

// uploadProblem maps an upload service error. Orbit 0.5.1 also mapped blob store I/O errors of kind FileTooLarge (413) and
// InvalidData (400 invalid_multipart); the Go blob store has no such kinds, so they are 500 here.
func uploadProblem(err error) error {
	var fileTooLarge *files.FileTooLargeError
	var requestTooLarge *files.RequestTooLargeError
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.As(err, &fileTooLarge), errors.As(err, &requestTooLarge):
		return tooLarge()
	case errors.As(err, &quota):
		return attachments.StorageQuotaExceeded()
	case errors.Is(err, files.ErrInvalidDisplayName):
		return httpx.NewError(http.StatusUnprocessableEntity, "validation_failed", "Validation failed",
			"The file name is invalid.")
	case errors.Is(err, files.ErrUnauthorized):
		return notFound()
	}
	return httpx.Internal(err)
}

func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrLocked):
		return httpx.NewError(http.StatusLocked, "page_locked", "Page locked", "The page is locked. Unlock it to add files.")
	}
	return uploadProblem(err)
}
