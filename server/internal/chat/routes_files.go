package chat

// routes_files.go: chat files, upload (one multipart `file` field), download, and the
// files of a conversation.

import (
	"errors"
	"math"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

func init() {
	extraRoutes = append(extraRoutes, func(r *httpx.Router, h *routes) {
		const ws = "/api/v1/workspaces/{workspace_id}"
		r.Handle("POST "+ws+"/chat/files", h.uploadFile)
		r.Handle("GET "+ws+"/chat/files/{file_id}", h.downloadFile)
		r.Handle("GET "+ws+"/chat/conversations/{conversation_id}/files", h.listFiles)
	})
}

// fileSize is ChatFileSize: the size of an image in pixels, as the uploader measured it. Only a hint for the
// message list to reserve space; values out of range are dropped.
type fileSize struct {
	width, height *uint32
}

// parseFileSize reads the query of the file route: unknown parameters are ignored; a
// repeated or unparsable width or height is an error.
func parseFileSize(raw string) (fileSize, bool) {
	var size fileSize
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		var target **uint32
		switch formDecode(name) {
		case "width":
			target = &size.width
		case "height":
			target = &size.height
		default:
			continue
		}
		if *target != nil {
			return size, false
		}
		n, problem := parseU64(formDecode(value))
		if problem != "" || n > math.MaxUint32 {
			return size, false
		}
		v := uint32(n)
		*target = &v
	}
	return size, true
}

// uploadFile uploads a file for a message that is about to be sent. Pass its id in file_ids of the send. A file
// that is not sent within a day is removed.
func (h *routes) uploadFile(c *httpx.Ctx) error {
	// Authorize before the body is read.
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	size, ok := parseFileSize(c.R.URL.RawQuery)
	if !ok {
		return problem(invalid("width"))
	}
	if err := h.store.AuthorizeUpload(c.Context(), k.workspaceID, k.actorID); err != nil {
		return problem(err)
	}
	staged, err := attachments.StageSingleFile(c.Context(), h.store.uploads, c.R, k.workspaceID, k.actorID)
	switch {
	case errors.Is(err, attachments.ErrUploadTooLarge):
		return uploadTooLarge()
	case errors.Is(err, attachments.ErrInvalidMultipart):
		return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
			"The request must contain exactly one file field named \"file\".")
	case err != nil:
		return uploadProblem(err)
	}
	defer staged.Discard(c.Context())
	file, err := h.store.FinalizeFile(c.Context(), k.workspaceID, k.actorID, staged.Upload, size.width, size.height)
	if err != nil {
		return problem(err)
	}
	staged.Complete()
	return c.Created(file)
}

func (h *routes) downloadFile(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	fileID, err := pathID(c, "file_id")
	if err != nil {
		return err
	}
	download, err := h.store.DownloadFile(c.Context(), k.workspaceID, k.actorID, fileID)
	if err != nil {
		return problem(err)
	}
	return attachments.WriteDownload(c, download)
}

// listFiles is the messages of a conversation that have files, newest first (at most 100).
func (h *routes) listFiles(c *httpx.Ctx) error {
	k, err := h.enter(c)
	if err != nil {
		return err
	}
	conversationID, err := pathID(c, "conversation_id")
	if err != nil {
		return err
	}
	messages, err := h.store.ListFiles(c.Context(), k.workspaceID, k.actorID, conversationID)
	return read(c, messages, err)
}

func uploadTooLarge() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
		"The upload exceeds the configured size limit.")
}

// uploadProblem maps an error of the upload service, and is the generic 500 for any other
// error.
func uploadProblem(err error) *httpx.Error {
	var (
		fileTooLarge    *files.FileTooLargeError
		requestTooLarge *files.RequestTooLargeError
		quota           *files.StorageQuotaExceededError
	)
	switch {
	case errors.As(err, &fileTooLarge), errors.As(err, &requestTooLarge):
		return uploadTooLarge()
	case errors.As(err, &quota):
		return attachments.StorageQuotaExceeded()
	case errors.Is(err, files.ErrInvalidDisplayName):
		return httpx.Validation("file")
	}
	return httpx.Internal(err)
}
