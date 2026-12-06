package tokenapi

// Task and comment attachments, and doc files. Uploads are stored as the token user's, so a
// service account cannot upload or delete them.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// MaxInlineDownloadBytes is the largest file that a download returns inline.
const MaxInlineDownloadBytes = 64 * 1024

// publicBasePath is public_api::BASE_PATH.
const publicBasePath = "/api/public/v1"

const (
	serviceAccountFiles   = "A service-account token cannot upload or delete files: they are stored as a person's. Use a personal API token."
	commentFilesForbidden = "Only the comment's author (or a workspace owner or admin) may change its attachments"
	quotaDetail           = "This file does not fit in the workspace's storage quota. Delete files you no longer need (files in the trash count until the trash is emptied), or ask the administrator of this Orbit for a higher quota."
)

// TokenFile is an attachment as the public API shows it (schema PublicAttachment).
type TokenFile struct {
	ID           id.ID            `json:"id"`
	TaskID       id.ID            `json:"task_id"`
	CommentID    *id.ID           `json:"comment_id"`
	OwnerID      id.ID            `json:"owner_id"`
	FileName     string           `json:"file_name"`
	MediaType    string           `json:"media_type"`
	ByteSize     uint64           `json:"byte_size"`
	CreatedAt    timestamp.Millis `json:"created_at"`
	Deleted      bool             `json:"deleted"`
	DownloadPath string           `json:"download_path"`
}

// TokenPageFile is a doc file (schema PublicDocFile).
type TokenPageFile struct {
	ID           id.ID            `json:"id"`
	PageID       id.ID            `json:"page_id"`
	URL          string           `json:"url"`
	FileName     string           `json:"file_name"`
	MimeType     string           `json:"mime_type"`
	SizeBytes    uint64           `json:"size_bytes"`
	CreatedAt    timestamp.Millis `json:"created_at"`
	DownloadPath string           `json:"download_path"`
}

// FileDownload is a file to send, with its public API path.
type FileDownload struct {
	Blob         *files.BlobDownload
	DownloadPath string
}

// ReadCapped reads the file when it has at most limit bytes; nil when it is larger. It closes the reader.
func (d *FileDownload) ReadCapped(limit int) ([]byte, error) {
	defer d.Blob.Reader.Close()
	data, err := io.ReadAll(io.LimitReader(d.Blob.Reader, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, nil
	}
	return data, nil
}

// UploadTarget is a checked attachment upload.
type UploadTarget struct {
	taskID    id.ID
	commentID *id.ID
}

// DocUploadTarget is a checked doc file upload.
type DocUploadTarget struct{ pageID id.ID }

// UploadRequestLimit is the largest upload request body.
func (api *TokenApi) UploadRequestLimit() uint64 {
	if api.uploads == nil {
		return files.DefaultUploadLimits().MaxRequestBytes()
	}
	return api.uploads.Limits().MaxRequestBytes()
}

// Uploads is the upload service; an error when none is configured.
func (a *Authorized) Uploads() (*files.UploadService, error) {
	if a.api.uploads == nil {
		return nil, errors.New("upload service not configured")
	}
	return a.api.uploads, nil
}

// Uploader is the workspace and owner of the token's uploads.
func (a *Authorized) Uploader() (workspaceID, actorID id.ID) {
	return a.principal.WorkspaceID, a.principal.ActorID
}

// Attachments is the files of a task, or of one of its comments, oldest first.
func (a *Authorized) Attachments(ctx context.Context, taskRef string, commentID *id.ID, cursor *string,
	limit *int) (tasks.Page[TokenFile], error) {
	var none tasks.Page[TokenFile]
	if err := a.need(apitokens.TasksRead); err != nil {
		return none, err
	}
	n, err := pageLimit(cursor, limit)
	if err != nil {
		return none, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return none, err
	}
	store, err := a.attachmentStore()
	if err != nil {
		return none, err
	}
	p := a.principal
	list, err := store.List(ctx, attachments.MemberCaller(p.ActorID), p.WorkspaceID, task.ID, commentID, cursor,
		uint64(n))
	if err != nil {
		return none, attachmentError(err)
	}
	out := tasks.Page[TokenFile]{Items: make([]TokenFile, 0, len(list.Items)), NextCursor: list.NextCursor}
	for _, file := range list.Items {
		out.Items = append(out.Items, tokenFile(file))
	}
	return out, nil
}

// StartUpload checks an attachment upload before its bytes are staged.
func (a *Authorized) StartUpload(ctx context.Context, taskRef string, commentID *id.ID) (*UploadTarget, error) {
	if err := a.fileWriter(apitokens.TasksWrite); err != nil {
		return nil, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	store, err := a.attachmentStore()
	if err != nil {
		return nil, err
	}
	p := a.principal
	caller := attachments.MemberCaller(p.ActorID)
	if commentID != nil {
		err = store.RequireCommentEditor(ctx, caller, p.WorkspaceID, task.ID, *commentID)
	} else {
		err = store.AuthorizeTask(ctx, caller, p.WorkspaceID, task.ID)
	}
	if err != nil {
		return nil, attachmentError(err)
	}
	return &UploadTarget{taskID: task.ID, commentID: commentID}, nil
}

func (a *Authorized) FinishUpload(ctx context.Context, target *UploadTarget, upload *files.StagedUpload) (TokenFile, error) {
	if err := a.fileWriter(apitokens.TasksWrite); err != nil {
		return TokenFile{}, err
	}
	store, err := a.attachmentStore()
	if err != nil {
		return TokenFile{}, err
	}
	p := a.principal
	file, err := store.Finalize(ctx, attachments.MemberCaller(p.ActorID), p.WorkspaceID, target.taskID,
		target.commentID, false, upload)
	if err != nil {
		return TokenFile{}, attachmentError(err)
	}
	return tokenFile(file), nil
}

func (a *Authorized) UploadAttachment(ctx context.Context, taskRef string, commentID *id.ID, fileName string,
	data []byte) (TokenFile, error) {
	target, err := a.StartUpload(ctx, taskRef, commentID)
	if err != nil {
		return TokenFile{}, err
	}
	uploads, err := a.Uploads()
	if err != nil {
		return TokenFile{}, err
	}
	staged, err := uploads.Stage(ctx, a.principal.WorkspaceID, a.principal.ActorID, fileName, bytes.NewReader(data))
	if err != nil {
		return TokenFile{}, UploadError(err)
	}
	file, err := a.FinishUpload(ctx, target, staged)
	if err != nil {
		_ = uploads.Discard(context.WithoutCancel(ctx), staged)
	}
	return file, err
}

func (a *Authorized) DeleteAttachment(ctx context.Context, taskRef string, commentID *id.ID, attachmentID id.ID) error {
	if err := a.fileWriter(apitokens.TasksWrite); err != nil {
		return err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return err
	}
	store, err := a.attachmentStore()
	if err != nil {
		return err
	}
	p := a.principal
	return attachmentError(store.Delete(ctx, attachments.MemberCaller(p.ActorID), p.WorkspaceID, task.ID, commentID,
		attachmentID, a.requestID, timestamp.Now()))
}

func (a *Authorized) DownloadAttachment(ctx context.Context, taskRef string, commentID *id.ID,
	attachmentID id.ID) (*FileDownload, error) {
	if err := a.need(apitokens.TasksRead); err != nil {
		return nil, err
	}
	task, err := a.task(ctx, taskRef)
	if err != nil {
		return nil, err
	}
	store, err := a.attachmentStore()
	if err != nil {
		return nil, err
	}
	p := a.principal
	blob, err := store.Download(ctx, attachments.MemberCaller(p.ActorID), p.WorkspaceID, task.ID, commentID, attachmentID)
	if err != nil {
		return nil, attachmentError(err)
	}
	return &FileDownload{Blob: blob, DownloadPath: attachmentPath(p.WorkspaceID, task.ID, commentID, attachmentID)}, nil
}

func (a *Authorized) StartDocUpload(ctx context.Context, pageID id.ID) (*DocUploadTarget, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return nil, err
	}
	store, err := a.pageFileStore()
	if err != nil {
		return nil, err
	}
	p := a.principal
	if err := store.AuthorizeUpload(ctx, p.WorkspaceID, pageID, p.ActorID); err != nil {
		return nil, pageFileError(err)
	}
	return &DocUploadTarget{pageID: pageID}, nil
}

func (a *Authorized) FinishDocUpload(ctx context.Context, target *DocUploadTarget, upload *files.StagedUpload) (TokenPageFile, error) {
	if err := a.content(apitokens.DocsWrite); err != nil {
		return TokenPageFile{}, err
	}
	store, err := a.pageFileStore()
	if err != nil {
		return TokenPageFile{}, err
	}
	p := a.principal
	file, err := store.Finalize(ctx, p.WorkspaceID, target.pageID, p.ActorID, upload, a.requestID)
	if err != nil {
		return TokenPageFile{}, pageFileError(err)
	}
	return TokenPageFile{ID: file.ID, PageID: file.PageID, URL: file.URL, FileName: file.FileName,
		MimeType: file.MimeType, SizeBytes: file.SizeBytes, CreatedAt: file.CreatedAt,
		DownloadPath: docFilePath(p.WorkspaceID, file.PageID, file.ID)}, nil
}

func (a *Authorized) UploadDocFile(ctx context.Context, pageID id.ID, fileName string, data []byte) (TokenPageFile, error) {
	target, err := a.StartDocUpload(ctx, pageID)
	if err != nil {
		return TokenPageFile{}, err
	}
	uploads, err := a.Uploads()
	if err != nil {
		return TokenPageFile{}, err
	}
	staged, err := uploads.Stage(ctx, a.principal.WorkspaceID, a.principal.ActorID, fileName, bytes.NewReader(data))
	if err != nil {
		return TokenPageFile{}, UploadError(err)
	}
	file, err := a.FinishDocUpload(ctx, target, staged)
	if err != nil {
		_ = uploads.Discard(context.WithoutCancel(ctx), staged)
	}
	return file, err
}

func (a *Authorized) DownloadDocFile(ctx context.Context, pageID, fileID id.ID) (*FileDownload, error) {
	if err := a.content(apitokens.DocsRead); err != nil {
		return nil, err
	}
	store, err := a.pageFileStore()
	if err != nil {
		return nil, err
	}
	p := a.principal
	blob, err := store.Download(ctx, p.WorkspaceID, pageID, fileID, p.ActorID)
	if err != nil {
		return nil, pageFileError(err)
	}
	return &FileDownload{Blob: blob, DownloadPath: docFilePath(p.WorkspaceID, pageID, fileID)}, nil
}

func (a *Authorized) fileWriter(scope apitokens.Scope) error {
	if err := a.need(scope); err != nil {
		return err
	}
	if a.principal.ServiceAccount != nil {
		return &ForbiddenError{Message: serviceAccountFiles}
	}
	return nil
}

func (a *Authorized) attachmentStore() (*attachments.Store, error) {
	uploads, err := a.Uploads()
	if err != nil {
		return nil, err
	}
	return attachments.NewStore(a.api.db, uploads), nil
}

func (a *Authorized) pageFileStore() (*pagefiles.Store, error) {
	uploads, err := a.Uploads()
	if err != nil {
		return nil, err
	}
	return pagefiles.NewStore(a.api.db, uploads), nil
}

func tokenFile(file attachments.Record) TokenFile {
	return TokenFile{ID: file.ID, TaskID: file.TaskID, CommentID: file.CommentID, OwnerID: file.OwnerID,
		FileName: file.DisplayName, MediaType: file.MediaType, ByteSize: file.ByteSize, CreatedAt: file.CreatedAt,
		Deleted: file.Deleted, DownloadPath: attachmentPath(file.WorkspaceID, file.TaskID, file.CommentID, file.ID)}
}

func attachmentPath(workspaceID, taskID id.ID, commentID *id.ID, fileID id.ID) string {
	if commentID != nil {
		return fmt.Sprintf("%s/workspaces/%s/tasks/%s/comments/%s/attachments/%s/download", publicBasePath,
			workspaceID, taskID, *commentID, fileID)
	}
	return fmt.Sprintf("%s/workspaces/%s/tasks/%s/attachments/%s/download", publicBasePath, workspaceID, taskID, fileID)
}

func docFilePath(workspaceID, pageID, fileID id.ID) string {
	return fmt.Sprintf("%s/workspaces/%s/docs/%s/files/%s", publicBasePath, workspaceID, pageID, fileID)
}

func attachmentError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, attachments.ErrNotFound):
		return ErrNotAvailable
	case errors.Is(err, attachments.ErrForbidden):
		return &ForbiddenError{Message: commentFilesForbidden}
	case errors.Is(err, attachments.ErrInvalidCursor):
		return invalid("Invalid cursor")
	case errors.Is(err, attachments.ErrInvalidRecord):
		return err
	}
	return UploadError(err)
}

func pageFileError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pagefiles.ErrNotFound):
		return ErrNotAvailable
	case errors.Is(err, pagefiles.ErrLocked):
		return &PageError{Err: pages.ErrLocked}
	}
	return UploadError(err)
}

// UploadError is upload_error: what the caller can do about a refused upload.
func UploadError(err error) error {
	var fileTooLarge *files.FileTooLargeError
	var requestTooLarge *files.RequestTooLargeError
	var quota *files.StorageQuotaExceededError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &fileTooLarge), errors.As(err, &requestTooLarge), errors.Is(err, files.ErrBodyTooLarge):
		return TooLarge()
	case errors.Is(err, files.ErrBodyInvalid):
		return invalid("The upload body is invalid")
	case errors.As(err, &quota):
		return &TooLargeError{Code: "storage_quota_exceeded", Detail: quotaDetail}
	case errors.Is(err, files.ErrInvalidDisplayName):
		return invalid("The file name is invalid: 1 to 255 bytes, without control characters")
	case errors.Is(err, files.ErrUnauthorized):
		return ErrNotAvailable
	}
	return err
}

// TooLarge is too_large: the upload limit.
func TooLarge() error {
	return &TooLargeError{Code: "upload_too_large", Detail: "The file is larger than this Orbit's upload limit"}
}
