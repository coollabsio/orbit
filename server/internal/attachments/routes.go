package attachments

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth  *session.Authenticator
	store *Store
}

// Register adds the attachment routes (attachment_router) and the project icon routes.
func Register(r *httpx.Router, auth *session.Authenticator, store *Store) {
	h := &routes{auth: auth, store: store}
	const task = "/api/v1/workspaces/{workspace_id}/tasks/{task_id}"
	r.Handle("GET "+task+"/attachments", h.listTask)
	r.Handle("POST "+task+"/attachments", h.uploadTask)
	r.Handle("DELETE "+task+"/attachments/{attachment_id}", h.deleteTask)
	r.Handle("GET "+task+"/attachments/{attachment_id}/download", h.downloadTask)
	r.Handle("GET "+task+"/comments/{comment_id}/attachments", h.listComment)
	r.Handle("POST "+task+"/comments/{comment_id}/attachments", h.uploadComment)
	r.Handle("DELETE "+task+"/comments/{comment_id}/attachments/{attachment_id}", h.deleteComment)
	r.Handle("GET "+task+"/comments/{comment_id}/attachments/{attachment_id}/download", h.downloadComment)
	r.Handle("POST "+task+"/comments/attachments", h.createAttachmentComment)
	icons := &iconRoutes{auth: auth, db: store.db, uploads: store.uploads}
	const icon = "/api/v1/workspaces/{workspace_id}/projects/{project_id}/icon"
	r.Handle("GET "+icon, icons.get)
	r.Handle("PUT "+icon, icons.put)
	r.Handle("DELETE "+icon, icons.remove)
}

// pageQuery is the cursor and limit of a list (a URL-encoded query): other parameters are
// ignored, a repeated or unparsable one is a 400.
func pageQuery(rawQuery string) (cursor *string, limit uint64, err error) {
	limit = 50
	seen := map[string]bool{}
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		key, value = formDecode(key), formDecode(value)
		if key != "cursor" && key != "limit" {
			continue
		}
		if seen[key] {
			return nil, 0, invalidQuery()
		}
		seen[key] = true
		if key == "cursor" {
			cursor = &value
			continue
		}
		// usize::from_str takes one leading `+`.
		parsed, err := strconv.ParseUint(strings.TrimPrefix(value, "+"), 10, 64)
		if err != nil {
			return nil, 0, invalidQuery()
		}
		limit = parsed
	}
	return cursor, limit, nil
}

// formDecode decodes application/x-www-form-urlencoded text like form_urlencoded: `+` is a space, and an invalid
// percent sequence stays as it is.
func formDecode(value string) string {
	value = strings.ReplaceAll(value, "+", " ")
	if decoded, err := url.PathUnescape(value); err == nil {
		return decoded
	}
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) {
			if b, err := strconv.ParseUint(value[i+1:i+3], 16, 8); err == nil {
				out.WriteByte(byte(b))
				i += 2
				continue
			}
		}
		out.WriteByte(value[i])
	}
	return out.String()
}

func (h *routes) listTask(c *httpx.Ctx) error { return h.list(c, false) }

func (h *routes) listComment(c *httpx.Ctx) error { return h.list(c, true) }

func (h *routes) list(c *httpx.Ctx, ofComment bool) error {
	cursor, limit, err := pageQuery(c.R.URL.RawQuery)
	if err != nil {
		return err
	}
	workspaceID, taskID, caller, err := h.authorizeTask(c)
	if err != nil {
		return err
	}
	var commentID *id.ID
	if ofComment {
		comment, err := httpx.ParseID(c.Path("comment_id"), notFound())
		if err != nil {
			return err
		}
		if err := h.store.RequireComment(c.Context(), caller, workspaceID, taskID, comment); err != nil {
			return problem(err)
		}
		commentID = &comment
	}
	page, err := h.store.List(c.Context(), caller, workspaceID, taskID, commentID, cursor, limit)
	if err != nil {
		return problem(err)
	}
	return c.OK(page)
}

func (h *routes) uploadTask(c *httpx.Ctx) error {
	workspaceID, taskID, caller, err := h.authorizeTask(c)
	if err != nil {
		return err
	}
	// `?inline=1`: a file pasted into the description or a comment's text (not listed).
	inline := false
	for _, pair := range strings.Split(c.R.URL.RawQuery, "&") {
		inline = inline || pair == "inline=1"
	}
	return h.upload(c, workspaceID, taskID, nil, inline, caller)
}

func (h *routes) uploadComment(c *httpx.Ctx) error {
	workspaceID, taskID, caller, err := h.authorizeTask(c)
	if err != nil {
		return err
	}
	commentID, err := httpx.ParseID(c.Path("comment_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.RequireCommentEditor(c.Context(), caller, workspaceID, taskID, commentID); err != nil {
		return problem(err)
	}
	return h.upload(c, workspaceID, taskID, &commentID, false, caller)
}

func (h *routes) upload(c *httpx.Ctx, workspaceID, taskID id.ID, commentID *id.ID, inline bool, caller Caller) error {
	staged, err := StageSingleFile(c.Context(), h.store.uploads, c.R, workspaceID, caller.userID())
	if err != nil {
		return stageProblem(err)
	}
	defer staged.Discard(c.Context())
	record, err := h.store.Finalize(c.Context(), caller, workspaceID, taskID, commentID, inline, staged.Upload)
	if err != nil {
		return problem(err)
	}
	staged.Complete()
	return c.Created(record)
}

type attachmentComment struct {
	Comment     *CommentRecord `json:"comment"`
	Attachments []Record       `json:"attachments"`
}

func (h *routes) createAttachmentComment(c *httpx.Ctx) error {
	workspaceID, taskID, caller, err := h.authorizeTask(c)
	if err != nil {
		return err
	}
	staged, err := StageSingleFile(c.Context(), h.store.uploads, c.R, workspaceID, caller.userID())
	if err != nil {
		return stageProblem(err)
	}
	defer staged.Discard(c.Context())
	record, comment, err := h.store.FinalizeAttachmentComment(c.Context(), caller, workspaceID, taskID,
		c.RequestID(), staged.Upload)
	if err != nil {
		return problem(err)
	}
	staged.Complete()
	return c.Created(attachmentComment{Comment: comment, Attachments: []Record{record}})
}

func (h *routes) deleteTask(c *httpx.Ctx) error { return h.delete(c, false) }

func (h *routes) deleteComment(c *httpx.Ctx) error { return h.delete(c, true) }

func (h *routes) delete(c *httpx.Ctx, ofComment bool) error {
	workspaceID, taskID, caller, attachmentID, commentID, err := h.attachmentPath(c, ofComment)
	if err != nil {
		return err
	}
	if err := h.store.Delete(c.Context(), caller, workspaceID, taskID, commentID, attachmentID, c.RequestID(),
		timestamp.Now()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

func (h *routes) downloadTask(c *httpx.Ctx) error { return h.download(c, false) }

func (h *routes) downloadComment(c *httpx.Ctx) error { return h.download(c, true) }

func (h *routes) download(c *httpx.Ctx, ofComment bool) error {
	workspaceID, taskID, caller, attachmentID, commentID, err := h.attachmentPath(c, ofComment)
	if err != nil {
		return err
	}
	download, err := h.store.Download(c.Context(), caller, workspaceID, taskID, commentID, attachmentID)
	if err != nil {
		return problem(err)
	}
	return WriteDownload(c, download)
}

// WriteDownload streams a blob with the download safety headers: type, disposition, nosniff (download_response),
// and 410 for a deleted file.
func WriteDownload(c *httpx.Ctx, download *files.BlobDownload) error {
	defer download.Reader.Close()
	headers, ok := ContentHeaders(download.Metadata)
	if !ok {
		return httpx.Internal(errors.New("invalid stored file headers"))
	}
	header := c.W.Header()
	for name, values := range headers {
		header[name] = values
	}
	status := http.StatusOK
	if download.Deleted {
		status = http.StatusGone
	}
	c.W.WriteHeader(status)
	_, _ = io.Copy(c.W, download.Reader)
	return nil
}

// ContentHeaders are the safety headers of a served blob: Content-Type, Content-Disposition and
// `X-Content-Type-Options: nosniff` (content_headers). False when the stored metadata cannot form header values.
// Drive's download uses them and then replaces the disposition.
func ContentHeaders(metadata files.DownloadMetadata) (http.Header, bool) {
	if !validHeaderValue(metadata.ContentType) || !validHeaderValue(metadata.ContentDisposition) {
		return nil, false
	}
	header := http.Header{}
	header.Set("Content-Type", metadata.ContentType)
	header.Set("Content-Disposition", metadata.ContentDisposition)
	header.Set("X-Content-Type-Options", metadata.XContentTypeOptions)
	return header, true
}

// validHeaderValue is HeaderValue::from_str: no control character but tab.
func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

// authorizeTask: the session (401), the path IDs (404), then the caller's access to the task (404). It runs
// before the body is read.
func (h *routes) authorizeTask(c *httpx.Ctx) (workspaceID, taskID id.ID, caller Caller, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return workspaceID, taskID, caller, err
	}
	if workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound()); err != nil {
		return workspaceID, taskID, caller, err
	}
	if taskID, err = httpx.ParseID(c.Path("task_id"), notFound()); err != nil {
		return workspaceID, taskID, caller, err
	}
	caller = SessionCaller(s)
	if err := h.store.AuthorizeTask(c.Context(), caller, workspaceID, taskID); err != nil {
		return workspaceID, taskID, caller, problem(err)
	}
	return workspaceID, taskID, caller, nil
}

// attachmentPath is authorizeTask plus the attachment and comment IDs of the path.
func (h *routes) attachmentPath(c *httpx.Ctx, ofComment bool) (workspaceID, taskID id.ID, caller Caller,
	attachmentID id.ID, commentID *id.ID, err error) {
	if workspaceID, taskID, caller, err = h.authorizeTask(c); err != nil {
		return
	}
	if attachmentID, err = httpx.ParseID(c.Path("attachment_id"), notFound()); err != nil {
		return
	}
	if ofComment {
		var comment id.ID
		if comment, err = httpx.ParseID(c.Path("comment_id"), notFound()); err != nil {
			return
		}
		commentID = &comment
	}
	return
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "attachment_not_found", "Attachment not found",
		"The requested attachment was not found.")
}

func invalidMultipart() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		"The request must contain at least one valid file field.")
}

func invalidQuery() *httpx.Error {
	return httpx.NewError(http.StatusBadRequest, "invalid_request", "Invalid request",
		"The query parameters are not valid for this endpoint.")
}

func requestTooLarge() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
		"The upload exceeds the configured request size limit.")
}

// StorageQuotaDetail is the detail of 413 storage_quota_exceeded.
const StorageQuotaDetail = "This file does not fit in the workspace's storage quota. Delete files you no " +
	"longer need (files in the trash count until the trash is emptied), or ask the administrator of this Orbit for a " +
	"higher quota."

// StorageQuotaExceeded is 413 storage_quota_exceeded: the file would take the workspace over its storage quota.
func StorageQuotaExceeded() *httpx.Error {
	return httpx.NewError(http.StatusRequestEntityTooLarge, "storage_quota_exceeded", "Storage quota exceeded",
		StorageQuotaDetail)
}

// stageProblem maps a StageSingleFile error (stage_request).
func stageProblem(err error) error {
	switch {
	case errors.Is(err, ErrUploadTooLarge):
		return requestTooLarge()
	case errors.Is(err, ErrInvalidMultipart):
		return invalidMultipart()
	}
	return uploadProblem(err)
}

// uploadProblem maps an upload service error (AttachmentApiError::upload).
func uploadProblem(err error) error {
	var fileTooLarge *files.FileTooLargeError
	var requestTooLargeError *files.RequestTooLargeError
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.As(err, &fileTooLarge), errors.As(err, &requestTooLargeError):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "upload_too_large", "Upload too large",
			"The upload exceeds the configured size limit.")
	case errors.As(err, &quota):
		return StorageQuotaExceeded()
	case errors.Is(err, files.ErrInvalidDisplayName):
		return httpx.NewError(http.StatusUnprocessableEntity, "validation_failed", "Validation failed",
			"The attachment filename is invalid.")
	case errors.Is(err, files.ErrUnauthorized):
		return notFound()
	}
	return httpx.Internal(err)
}

// problem maps a store error (AttachmentApiError::repository).
func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "task_action_forbidden", "Action forbidden",
			"You do not have permission to change this resource.")
	case errors.Is(err, ErrInvalidCursor):
		return httpx.NewError(http.StatusBadRequest, "invalid_cursor", "Invalid cursor",
			"The pagination cursor is invalid for this collection.")
	}
	return uploadProblem(err)
}
