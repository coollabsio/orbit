package assistant

import (
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/session"
)

type fileRoutes struct {
	auth  *session.Authenticator
	files *Files
}

// RegisterFiles adds the upload and download of the files members give the assistant.
func RegisterFiles(r *httpx.Router, auth *session.Authenticator, f *Files) {
	h := &fileRoutes{auth: auth, files: f}
	const base = "/api/v1/workspaces/{workspace_id}/assistant/files"
	r.Handle("POST "+base, h.upload)
	r.Handle("GET "+base+"/{file_id}", h.download)
}

func fileTooLarge() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
		"The file is larger than the assistant accepts.")
}

func invalidUpload() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		"The request must contain exactly one file field named \"file\".")
}

// uploadError is the answer to an upload the service refused.
func uploadError(err error) error {
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.Is(err, ErrFileTooLarge):
		return fileTooLarge()
	case errors.Is(err, ErrFileType):
		return httpx.NewError(http.StatusUnsupportedMediaType, "assistant_file_type", "The assistant cannot read this file",
			"Attach an image (PNG, JPEG, GIF, WebP), a PDF or a text file such as Markdown or CSV.")
	case errors.Is(err, ErrFileName):
		return httpx.Validation("file")
	case errors.As(err, &quota):
		return attachments.StorageQuotaExceeded()
	}
	return httpx.Internal(err)
}

// upload stores one file (a multipart field named "file") for a message that is about to be sent. Put its url in a
// file part of the message. A file that is not sent within a day is removed.
func (h *fileRoutes) upload(c *httpx.Ctx) error {
	ws, actor, err := memberOf(c, h.auth, h.files.db)
	if err != nil {
		return err
	}
	if actor.IsGuest() {
		return unavailable()
	}
	// a file is only for a message, so none while the assistant cannot run here
	if _, err := h.files.settings.Resolve(c.Context(), ws); err != nil {
		return runError(err)
	}
	limit, err := h.files.Limit(c.Context())
	if err != nil {
		return httpx.Internal(err)
	}
	mediaType, params, err := mime.ParseMediaType(c.R.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		return invalidUpload()
	}
	// The multipart framing and the file name take a little more than the file.
	body := http.MaxBytesReader(c.W, c.R.Body, limit+64<<10)
	reader := multipart.NewReader(body, params["boundary"])
	var (
		name  string
		data  []byte
		found bool
	)
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return fileTooLarge()
		}
		if err != nil {
			return invalidUpload()
		}
		if part.FormName() != "file" || part.FileName() == "" || found {
			part.Close()
			return invalidUpload()
		}
		found, name = true, part.FileName()
		data, err = io.ReadAll(io.LimitReader(part, limit+1))
		part.Close()
		if errors.As(err, &tooLarge) || int64(len(data)) > limit {
			return fileTooLarge()
		}
		if err != nil {
			return invalidUpload()
		}
	}
	if !found {
		return invalidUpload()
	}
	file, err := h.files.Upload(c.Context(), ws, actor.UserID, name, data)
	if err != nil {
		return uploadError(err)
	}
	return c.Created(file)
}

// download is a file for the member who uploaded it.
func (h *fileRoutes) download(c *httpx.Ctx) error {
	ws, actor, err := memberOf(c, h.auth, h.files.db)
	if err != nil {
		return err
	}
	file, err := httpx.ParseID(c.Path("file_id"), notFound())
	if err != nil || actor.IsGuest() {
		return notFound()
	}
	download, err := h.files.Download(c.Context(), ws, actor.UserID, file)
	if errors.Is(err, ErrNotFound) {
		return notFound()
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return attachments.WriteDownload(c, download)
}
