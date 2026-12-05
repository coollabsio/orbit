package publicapi

// files.go: task and comment attachments, and doc files. Uploads are multipart/form-data
// with one `file` field, as in the web app; the server detects the type from the bytes. Downloads stream the
// bytes with the stored type, Content-Disposition and nosniff. Uploads and deletes act as the token's user (a
// service-account token gets 403).

import (
	"errors"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func init() {
	areas = append(areas, func(h *routes, r *httpx.Router) {
		h.handle(r, "GET "+ws+"/tasks/{task}/attachments", h.taskAttachments)
		h.handle(r, "POST "+ws+"/tasks/{task}/attachments", h.uploadTaskAttachment)
		h.handle(r, "DELETE "+ws+"/tasks/{task}/attachments/{attachment_id}", h.deleteTaskAttachment)
		h.handle(r, "GET "+ws+"/tasks/{task}/attachments/{attachment_id}/download", h.downloadTaskAttachment)
		h.handle(r, "GET "+ws+"/tasks/{task}/comments/{comment_id}/attachments", h.commentAttachments)
		h.handle(r, "POST "+ws+"/tasks/{task}/comments/{comment_id}/attachments", h.uploadCommentAttachment)
		h.handle(r, "DELETE "+ws+"/tasks/{task}/comments/{comment_id}/attachments/{attachment_id}",
			h.deleteCommentAttachment)
		h.handle(r, "GET "+ws+"/tasks/{task}/comments/{comment_id}/attachments/{attachment_id}/download",
			h.downloadCommentAttachment)
		h.handle(r, "POST "+ws+"/docs/{page_id}/files", h.uploadDocFile)
		h.handle(r, "GET "+ws+"/docs/{page_id}/files/{file_id}", h.downloadDocFile)
	})
}

func (h *routes) taskAttachments(c *httpx.Ctx, p *apitokens.Principal) error {
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	return h.listFiles(c, p, nil, q)
}

func (h *routes) commentAttachments(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	var q pageQuery
	if err := h.query(c, p, apitokens.TasksRead, &q); err != nil {
		return err
	}
	return h.listFiles(c, p, &commentID, q)
}

func (h *routes) listFiles(c *httpx.Ctx, p *apitokens.Principal, commentID *id.ID, q pageQuery) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	page, err := api.Attachments(c.Context(), c.Path("task"), commentID, q.Cursor, limitOf(q.Limit))
	if err != nil {
		return err
	}
	return c.OK(List[tokenapi.TokenFile]{Items: page.Items, NextCursor: page.NextCursor})
}

func (h *routes) uploadTaskAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	return h.uploadFile(c, p, nil)
}

func (h *routes) uploadCommentAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	return h.uploadFile(c, p, &commentID)
}

func (h *routes) uploadFile(c *httpx.Ctx, p *apitokens.Principal, commentID *id.ID) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	// Checked before the body is read.
	target, err := api.StartUpload(c.Context(), c.Path("task"), commentID)
	if err != nil {
		return err
	}
	staged, err := h.stage(c, api)
	if err != nil {
		return err
	}
	defer staged.Discard(c.Context())
	file, err := api.FinishUpload(c.Context(), target, staged.Upload)
	if err != nil {
		return err
	}
	staged.Complete()
	return c.Created(file)
}

func (h *routes) deleteTaskAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	return h.deleteFile(c, p, nil, attachmentID)
}

func (h *routes) deleteCommentAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	return h.deleteFile(c, p, &commentID, attachmentID)
}

func (h *routes) deleteFile(c *httpx.Ctx, p *apitokens.Principal, commentID *id.ID, attachmentID id.ID) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksWrite, c.RequestID())
	if err != nil {
		return err
	}
	if err := api.DeleteAttachment(c.Context(), c.Path("task"), commentID, attachmentID); err != nil {
		return err
	}
	return c.NoContent()
}

func (h *routes) downloadTaskAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	return h.downloadFile(c, p, nil, attachmentID)
}

func (h *routes) downloadCommentAttachment(c *httpx.Ctx, p *apitokens.Principal) error {
	commentID, err := pathID(c, "comment_id")
	if err != nil {
		return err
	}
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	return h.downloadFile(c, p, &commentID, attachmentID)
}

func (h *routes) downloadFile(c *httpx.Ctx, p *apitokens.Principal, commentID *id.ID, attachmentID id.ID) error {
	api, err := h.api.Authorize(c.Context(), p, apitokens.TasksRead, c.RequestID())
	if err != nil {
		return err
	}
	download, err := api.DownloadAttachment(c.Context(), c.Path("task"), commentID, attachmentID)
	if err != nil {
		return err
	}
	return stream(c, download)
}

func (h *routes) uploadDocFile(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsWrite, c.RequestID())
	if err != nil {
		return err
	}
	target, err := api.StartDocUpload(c.Context(), pageID)
	if err != nil {
		return err
	}
	staged, err := h.stage(c, api)
	if err != nil {
		return err
	}
	defer staged.Discard(c.Context())
	file, err := api.FinishDocUpload(c.Context(), target, staged.Upload)
	if err != nil {
		return err
	}
	staged.Complete()
	return c.Created(file)
}

func (h *routes) downloadDocFile(c *httpx.Ctx, p *apitokens.Principal) error {
	pageID, err := pathID(c, "page_id")
	if err != nil {
		return err
	}
	fileID, err := pathID(c, "file_id")
	if err != nil {
		return err
	}
	api, err := h.api.Authorize(c.Context(), p, apitokens.DocsRead, c.RequestID())
	if err != nil {
		return err
	}
	download, err := api.DownloadDocFile(c.Context(), pageID, fileID)
	if err != nil {
		return err
	}
	return stream(c, download)
}

// stage reads the one `file` field of the multipart body, bounded by the upload request limit (the routes'
// DefaultBodyLimit).
func (h *routes) stage(c *httpx.Ctx, api *tokenapi.Authorized) (*attachments.Staged, error) {
	uploads, err := api.Uploads()
	if err != nil {
		return nil, err
	}
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, int64(min(h.api.UploadRequestLimit(), 1<<62)))
	workspaceID, actorID := api.Uploader()
	staged, err := attachments.StageSingleFile(c.Context(), uploads, c.R, workspaceID, actorID)
	switch {
	case err == nil:
		return staged, nil
	case errors.Is(err, files.ErrBodyTooLarge), errors.Is(err, files.ErrBodyInvalid):
		return nil, tokenapi.UploadError(err) // StageFailure::Upload: a failed read of the file part
	case errors.Is(err, attachments.ErrUploadTooLarge):
		return nil, tokenapi.TooLarge()
	case errors.Is(err, attachments.ErrInvalidMultipart):
		return nil, &tokenapi.InvalidError{Message: "Send multipart/form-data with exactly one file field named `file`"}
	}
	return nil, tokenapi.UploadError(err)
}

func stream(c *httpx.Ctx, download *tokenapi.FileDownload) error {
	if err := attachments.WriteDownload(c, download.Blob); err != nil {
		return errors.New("invalid stored file headers")
	}
	return nil
}
