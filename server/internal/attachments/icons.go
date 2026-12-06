package attachments

// A project's own icon image (issue #146). The
// image is an attachment blob of the project's workspace, so it goes to S3 with all other files when S3 is on;
// reconcile deletes a replaced or removed one.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

// maxIconBytes is the largest accepted icon. The apps upload a 256 px square, far below this.
const maxIconBytes = 512 * 1024

// iconInstance is the `instance` of every problem of the icon routes.
const iconInstance = "/api/v1/workspaces/{workspace_id}/projects/{project_id}/icon"

var (
	errProjectNotFound  = errors.New("project not found")
	errProjectForbidden = errors.New("the actor does not manage the project")
)

// projectRecord is a project as the API shows it, in the shape of the tasks package's ProjectRecord
// (in the tasks package). The tasks package (D3) owns projects; this copy reads only what the icon routes return.
type projectRecord struct {
	ID                 id.ID             `json:"id"`
	WorkspaceID        id.ID             `json:"workspace_id"`
	Name               string            `json:"name"`
	Key                string            `json:"key"`
	Color              string            `json:"color"`
	AutoCloseParent    bool              `json:"auto_close_parent"`
	AutoCloseSubIssues bool              `json:"auto_close_sub_issues"`
	Private            bool              `json:"private"`
	IconURL            *string           `json:"icon_url"`
	Version            uint64            `json:"version"`
	DeletedAt          *timestamp.Millis `json:"deleted_at"`
	CreatedAt          timestamp.Millis  `json:"created_at"`
	UpdatedAt          timestamp.Millis  `json:"updated_at"`
}

// ProjectIconURL is the URL of a project's icon; updatedAt is when it last changed (nil while there is none), so
// a new image is a new URL.
func ProjectIconURL(workspaceID, projectID id.ID, updatedAt *int64) *string {
	if updatedAt == nil {
		return nil
	}
	url := "/api/v1/workspaces/" + workspaceID.String() + "/projects/" + projectID.String() + "/icon?v=" +
		strconv.FormatInt(*updatedAt, 10)
	return &url
}

type iconRoutes struct {
	auth    *session.Authenticator
	db      *db.Database
	uploads *files.UploadService
}

// scope is the signed-in user (401) and the workspace and project of the path (404).
func (h *iconRoutes) scope(c *httpx.Ctx) (workspaceID, projectID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return workspaceID, projectID, actorID, err.(*httpx.Error).WithInstance(iconInstance)
	}
	if workspaceID, err = httpx.ParseID(c.Path("workspace_id"), taskNotFound()); err != nil {
		return
	}
	projectID, err = httpx.ParseID(c.Path("project_id"), taskNotFound())
	return workspaceID, projectID, s.User.ID, err
}

// put sets the project's icon, shown in place of its colour. Only a manager of the project may change it.
func (h *iconRoutes) put(c *httpx.Ctx) error {
	// the image plus the multipart framing
	c.R.Body = http.MaxBytesReader(c.W, c.R.Body, maxIconBytes+16*1024)
	reader, ok := multipartReader(c.R)
	if !ok {
		// A body that is not multipart is rejected before the handler runs.
		c.W.Header().Set("Content-Type", "text/plain; charset=utf-8")
		c.W.WriteHeader(http.StatusBadRequest)
		_, _ = c.W.Write([]byte("Invalid `boundary` for `multipart/form-data` request"))
		return nil
	}
	workspaceID, projectID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	invalidMultipart := httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		`Send the image as the multipart field "file".`).WithInstance(iconInstance)
	tooLarge := httpx.NewError(http.StatusRequestEntityTooLarge, "icon_too_large", "Image too large",
		"The image must be at most 512 KiB.").WithInstance(iconInstance)
	readError := func(err error) error {
		if errors.Is(readFailure(err), ErrUploadTooLarge) {
			return tooLarge
		}
		return invalidMultipart
	}
	var image []byte
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return readError(err)
		}
		if name, _, _ := partNames(part); name == "file" {
			if image, err = io.ReadAll(part); err != nil {
				return readError(err)
			}
		}
	}
	if len(image) == 0 {
		return invalidMultipart
	}
	if len(image) > maxIconBytes {
		return tooLarge
	}
	mimeType, ok := ImageMIMEType(image)
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_icon", "Invalid image",
			"Upload a PNG, JPEG or WebP image.").WithInstance(iconInstance)
	}
	project, err := h.setIcon(c.Context(), workspaceID, projectID, actorID, mimeType, image, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return iconProblem(err)
	}
	return c.OK(project)
}

// remove removes the project's icon, so the project shows its colour again.
func (h *iconRoutes) remove(c *httpx.Ctx) error {
	workspaceID, projectID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	project, err := h.removeIcon(c.Context(), workspaceID, projectID, actorID, c.RequestID(), timestamp.Now())
	if err != nil {
		return iconProblem(err)
	}
	return c.OK(project)
}

// get is the project's icon image, for everyone who sees the project. The `icon_url` of the project changes with
// every new image, so the response can be cached for good.
func (h *iconRoutes) get(c *httpx.Ctx) error {
	workspaceID, projectID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	// A project without an icon and a project the caller cannot see look the same.
	mimeType, image, err := h.icon(c.Context(), workspaceID, projectID, actorID)
	if err != nil {
		return iconProblem(err)
	}
	if image == nil {
		return taskNotFound()
	}
	if !validHeaderValue(mimeType) {
		return httpx.Internal(errors.New("invalid icon type")).WithInstance(iconInstance)
	}
	header := c.W.Header()
	header.Set("Content-Type", mimeType)
	header.Set("X-Content-Type-Options", "nosniff")
	// the URL carries the upload time, so a new icon is a new URL
	header.Set("Cache-Control", "private, max-age=31536000, immutable")
	header.Set("Content-Length", strconv.Itoa(len(image)))
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(image)
	return nil
}

// ImageMIMEType is the type of a PNG, JPEG or WebP image from its first bytes (avatar_mime_type).
func ImageMIMEType(image []byte) (string, bool) {
	switch {
	case bytes.HasPrefix(image, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", true
	case bytes.HasPrefix(image, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg", true
	case len(image) >= 12 && bytes.HasPrefix(image, []byte("RIFF")) && string(image[8:12]) == "WEBP":
		return "image/webp", true
	}
	return "", false
}

// setIcon replaces the icon of a live project. Only a manager of the project may change it. mimeType is what the
// caller read from the bytes.
func (h *iconRoutes) setIcon(ctx context.Context, workspaceID, projectID, actorID id.ID, mimeType string,
	image []byte, requestID string, now timestamp.Millis) (projectRecord, error) {
	finalization, err := h.uploads.BeginFinalization(ctx)
	if err != nil {
		return projectRecord{}, err
	}
	defer finalization.Close()
	// Checked before the bytes are stored, so a refused request stores nothing, and again in the transaction,
	// which decides.
	check, err := h.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return projectRecord{}, err
	}
	_, err = manageableProject(ctx, check, workspaceID, projectID, actorID)
	check.Rollback()
	if err != nil {
		return projectRecord{}, err
	}
	prepared, err := finalization.PrepareBytes(ctx, workspaceID, image)
	if err != nil {
		return projectRecord{}, err
	}
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return projectRecord{}, err
	}
	defer tx.Rollback()
	project, err := manageableProject(ctx, tx, workspaceID, projectID, actorID)
	if err != nil {
		return projectRecord{}, err
	}
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return projectRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO project_icons (project_id, workspace_id, mime_type, blob_id, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5) ON CONFLICT (project_id) DO UPDATE SET "+
		"mime_type = excluded.mime_type, blob_id = excluded.blob_id, updated_at = excluded.updated_at",
		projectID, workspaceID, mimeType, blob.ID, now); err != nil {
		return projectRecord{}, err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "project.updated",
		Outcome: audit.Success, ResourceType: "project", ResourceID: &projectID, RequestID: requestID,
		Metadata: map[string]any{"changes": map[string]any{"icon": map[string]any{"to": "image"}}}, Now: now}); err != nil {
		return projectRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return projectRecord{}, err
	}
	version := now.Int64()
	project.IconURL = ProjectIconURL(workspaceID, projectID, &version)
	return project, nil
}

// removeIcon removes the icon of a live project; nothing changes when it has none.
func (h *iconRoutes) removeIcon(ctx context.Context, workspaceID, projectID, actorID id.ID, requestID string,
	now timestamp.Millis) (projectRecord, error) {
	tx, err := h.db.ImmediateTransaction(ctx)
	if err != nil {
		return projectRecord{}, err
	}
	defer tx.Rollback()
	project, err := manageableProject(ctx, tx, workspaceID, projectID, actorID)
	if err != nil {
		return projectRecord{}, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM project_icons WHERE project_id = $1", projectID)
	if err != nil {
		return projectRecord{}, err
	}
	if removed, err := result.RowsAffected(); err != nil {
		return projectRecord{}, err
	} else if removed > 0 {
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "project.updated",
			Outcome: audit.Success, ResourceType: "project", ResourceID: &projectID, RequestID: requestID,
			Metadata: map[string]any{"changes": map[string]any{"icon": map[string]any{"to": nil}}}, Now: now}); err != nil {
			return projectRecord{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return projectRecord{}, err
	}
	project.IconURL = nil
	return project, nil
}

// icon is the icon of a project, for everyone who sees the project (trashed projects included, so the trash can
// show it); nil bytes without one. An icon whose file is in no storage tier (for example, deleted from the bucket
// by hand) is removed, so the project shows its colour until someone uploads a new one.
func (h *iconRoutes) icon(ctx context.Context, workspaceID, projectID, actorID id.ID) (string, []byte, error) {
	actor, err := access.Actor(ctx, h.db.Pool(), workspaceID, actorID)
	if err != nil {
		return "", nil, err
	}
	if actor == nil {
		return "", nil, errProjectNotFound
	}
	var mimeType, blobID string
	var storageKey *string
	err = h.db.Pool().QueryRowContext(ctx, "SELECT i.mime_type, i.blob_id, b.storage_key FROM project_icons i "+
		"JOIN projects ON projects.id = i.project_id "+
		"LEFT JOIN attachment_blobs b ON b.id = i.blob_id "+
		"WHERE i.project_id = $1 AND i.workspace_id = $2 AND "+access.ScopeOf(actor).Project("projects.id"),
		projectID, workspaceID).Scan(&mimeType, &blobID, &storageKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if storageKey != nil {
		image, err := h.uploads.ReadBlob(ctx, *storageKey)
		var ioErr *files.IOError
		switch {
		case err == nil:
			return mimeType, image, nil
		case errors.As(err, &ioErr) && errors.Is(err, fs.ErrNotExist):
		default:
			// A bucket that is down is not a missing file: keep the icon.
			return "", nil, err
		}
	}
	slog.Warn("project icon file is missing; removing the icon", "project_id", projectID.String())
	// The same blob only: an icon uploaded meanwhile stays.
	if _, err := h.db.Pool().ExecContext(ctx, "DELETE FROM project_icons WHERE project_id = $1 AND blob_id = $2",
		projectID, blobID); err != nil {
		return "", nil, err
	}
	return "", nil, nil
}

// manageableProject is the live project, when the actor sees it and manages it.
func manageableProject(ctx context.Context, q db.Querier, workspaceID, projectID, actorID id.ID) (projectRecord, error) {
	actor, err := access.Actor(ctx, q, workspaceID, actorID)
	if err != nil {
		return projectRecord{}, err
	}
	if actor == nil {
		return projectRecord{}, errProjectNotFound
	}
	project, err := liveProject(ctx, q, actor, workspaceID, projectID)
	if err != nil {
		return projectRecord{}, err
	}
	if !actor.CanManageProject(projectID) {
		return projectRecord{}, errProjectForbidden
	}
	return project, nil
}

// liveProject is project_in_tx for a project that is not in the trash.
func liveProject(ctx context.Context, q db.Querier, actor *policy.Actor, workspaceID, projectID id.ID) (projectRecord, error) {
	var p projectRecord
	var autoCloseParent, autoCloseSubIssues, private db.Flag
	var version int64
	var iconUpdatedAt *int64
	err := q.QueryRowContext(ctx, "SELECT id, workspace_id, name, COALESCE(restore_project_key, project_key) AS project_key, "+
		"color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, "+
		"(SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at "+
		"FROM projects WHERE id = $1 AND workspace_id = $2 AND (($3 = 1 AND deleted_at IS NOT NULL) OR ($4 = 0 AND deleted_at IS NULL)) AND "+
		access.ScopeOf(actor).Project("projects.id"),
		projectID, workspaceID, int64(0), int64(0)).
		Scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Key, &p.Color, &autoCloseParent, &autoCloseSubIssues, &private,
			&version, &p.DeletedAt, &p.CreatedAt, &p.UpdatedAt, &iconUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return p, errProjectNotFound
	}
	if err != nil {
		return p, err
	}
	if version < 0 {
		return p, errors.New("project version is negative")
	}
	p.AutoCloseParent, p.AutoCloseSubIssues, p.Private = bool(autoCloseParent), bool(autoCloseSubIssues), bool(private)
	p.Version = uint64(version)
	p.IconURL = ProjectIconURL(p.WorkspaceID, p.ID, iconUpdatedAt)
	return p, nil
}

func taskNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "task_resource_not_found", "Task resource not found",
		"The requested task resource was not found.").WithInstance(iconInstance)
}

// iconProblem maps an icon error (icon_problem through task_problem).
func iconProblem(err error) error {
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.Is(err, errProjectNotFound):
		return taskNotFound()
	case errors.Is(err, errProjectForbidden):
		return httpx.NewError(http.StatusForbidden, "task_action_forbidden", "Action forbidden",
			"You do not have permission to change this resource.").WithInstance(iconInstance)
	case errors.As(err, &quota):
		return StorageQuotaExceeded().WithInstance(iconInstance)
	}
	return httpx.Internal(err).WithInstance(iconInstance)
}
