package backupitems

// The routes: instance admins browse a backup snapshot and copy one page (with its sub-pages) or one
// task into the live workspace, while the server runs.

import (
	"errors"
	"net/http"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth     *session.Authenticator
	identity *identity.Store
	// nil: 503 backup_unavailable.
	backups *backup.Service
	items   *Store
}

func Register(r *httpx.Router, auth *session.Authenticator, identityStore *identity.Store, backups *backup.Service,
	items *Store) {
	h := &routes{auth: auth, identity: identityStore, backups: backups, items: items}
	r.Handle("GET /api/v1/admin/backups/{backup_id}/workspaces", h.listWorkspaces)
	r.Handle("GET /api/v1/admin/backups/{backup_id}/workspaces/{workspace_id}/items", h.listItems)
	r.Handle("POST /api/v1/admin/backups/{backup_id}/workspaces/{workspace_id}/restore", h.restore)
}

type itemList[T any] struct {
	Items []T `json:"items"`
}

// kindParam is the kind query parameter: a struct, so DecodeQuery parses it with UnmarshalText.
type kindParam struct{ Kind }

type itemQuery struct {
	Kind kindParam `json:"kind"`
	// Only items whose title contains this text (any case).
	Q *string `json:"q"`
}

type restoreBody struct {
	Kind Kind `json:"kind"`
	// The item's id in the snapshot.
	ID string `json:"id"`
	// Pages: also copy the sub-pages. Ignored for tasks.
	IncludeChildren bool `json:"include_children" default:""`
}

// listWorkspaces is the workspaces in the snapshot; live ones can receive a restore.
func (h *routes) listWorkspaces(c *httpx.Ctx) error {
	backupID := c.Path("backup_id")
	instance := "/api/v1/admin/backups/" + backupID + "/workspaces"
	_, _, reader, err := h.open(c, backupID)
	if err != nil {
		return at(err, instance)
	}
	defer reader.Close()
	items, err := h.items.Workspaces(c.Context(), reader)
	if err != nil {
		return at(problem(c, err), instance)
	}
	return c.OK(itemList[BackupWorkspace]{Items: items})
}

// listItems is the pages or tasks of a workspace in the snapshot, newest first, at most 200.
func (h *routes) listItems(c *httpx.Ctx) error {
	var query itemQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	backupID, workspace := c.Path("backup_id"), c.Path("workspace_id")
	instance := "/api/v1/admin/backups/" + backupID + "/workspaces/" + workspace + "/items"
	items, err := h.listedItems(c, backupID, workspace, query)
	if err != nil {
		return at(err, instance)
	}
	return c.OK(itemList[BackupItem]{Items: items})
}

func (h *routes) listedItems(c *httpx.Ctx, backupID, workspace string, query itemQuery) ([]BackupItem, error) {
	_, _, reader, err := h.open(c, backupID)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return nil, problem(c, ErrWorkspaceNotFound)
	}
	if err := h.items.RequireWorkspace(c.Context(), reader, workspaceID); err != nil {
		return nil, problem(c, err)
	}
	items, err := h.items.Items(c.Context(), reader, workspaceID, query.Kind.Kind, query.Q)
	if err != nil {
		return nil, problem(c, err)
	}
	return items, nil
}

// restore copies a page (with include_children, its sub-pages) or a task from the snapshot into the live
// workspace as a new item. Comments, history and relations are not copied.
func (h *routes) restore(c *httpx.Ctx) error {
	var body restoreBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	backupID, workspace := c.Path("backup_id"), c.Path("workspace_id")
	instance := "/api/v1/admin/backups/" + backupID + "/workspaces/" + workspace + "/restore"
	restored, err := h.restored(c, backupID, workspace, body)
	if err != nil {
		return at(err, instance)
	}
	return c.Created(restored)
}

func (h *routes) restored(c *httpx.Ctx, backupID, workspace string, body restoreBody) (RestoredItem, error) {
	actorID, snapshot, reader, err := h.open(c, backupID)
	if err != nil {
		return RestoredItem{}, err
	}
	defer reader.Close()
	workspaceID, err := id.Parse(workspace)
	if err != nil {
		return RestoredItem{}, problem(c, ErrWorkspaceNotFound)
	}
	if err := h.items.RequireWorkspace(c.Context(), reader, workspaceID); err != nil {
		return RestoredItem{}, problem(c, err)
	}
	itemID, err := id.Parse(body.ID)
	if err != nil {
		return RestoredItem{}, problem(c, ErrItemNotFound)
	}
	source := Source{BackupID: snapshot.ID, Reader: reader, WorkspaceID: workspaceID, ActorID: actorID,
		RequestID: c.RequestID()}
	var restored RestoredItem
	if body.Kind == KindPage {
		restored, err = h.items.RestorePage(c.Context(), source, itemID, body.IncludeChildren)
	} else {
		restored, err = h.items.RestoreTask(c.Context(), source, itemID)
	}
	if err != nil {
		if internal(err) {
			c.Log().Error("backup item restore failed", "error", err, "backup_id", backupID)
		}
		return RestoredItem{}, problem(c, err)
	}
	return restored, nil
}

// open checks that the caller is an instance admin, then verifies the snapshot (cached for a few minutes) and
// opens it for reading. Close the reader when done.
func (h *routes) open(c *httpx.Ctx, backupID string) (id.ID, backup.BackupSnapshot, *backup.SnapshotReader, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return id.ID{}, backup.BackupSnapshot{}, nil, err
	}
	admin, err := h.identity.IsInstallationAdmin(c.Context(), s.User.ID)
	if err != nil {
		return id.ID{}, backup.BackupSnapshot{}, nil, httpx.Internal(err)
	}
	if !admin {
		return id.ID{}, backup.BackupSnapshot{}, nil, httpx.NewError(http.StatusForbidden,
			"installation_admin_required", "Installation administrator required",
			"Only an installation administrator may do this.")
	}
	if h.backups == nil {
		return id.ID{}, backup.BackupSnapshot{}, nil, httpx.NewError(http.StatusServiceUnavailable,
			"backup_unavailable", "Backup unavailable", "The backup service is not available.")
	}
	snapshot, err := h.backups.VerifiedSnapshot(c.Context(), backupID)
	if backup.IsKind(err, backup.KindNotFound) {
		return id.ID{}, backup.BackupSnapshot{}, nil, httpx.NewError(http.StatusNotFound, "backup_not_found",
			"Backup not found", "The backup does not exist.")
	}
	if err == nil {
		var reader *backup.SnapshotReader
		if reader, err = h.backups.SnapshotReader(snapshot); err == nil {
			return s.User.ID, snapshot, reader, nil
		}
	}
	c.Log().Warn("backup snapshot cannot be read", "error", err, "backup_id", backupID)
	return id.ID{}, backup.BackupSnapshot{}, nil, unreadableProblem()
}

func unreadableProblem() *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "backup_unreadable", "Backup unreadable",
		"Orbit could not read this backup, or it lacks data this restore needs.")
}

// internal: a database or upload error (BackupItemError::Database or Upload, the storage quota included).
func internal(err error) bool {
	var trial *hooks.TrialLimitReached
	var snapshot *backup.Error
	return !errors.Is(err, ErrWorkspaceNotFound) && !errors.Is(err, ErrItemNotFound) &&
		!errors.Is(err, ErrProjectMissing) && !errors.Is(err, ErrTeamspaceMissing) &&
		!errors.Is(err, databases.ErrRowLimit) && !errors.As(err, &trial) && !errors.As(err, &snapshot)
}

// problem maps a store error to a problem.
func problem(c *httpx.Ctx, err error) *httpx.Error {
	var trial *hooks.TrialLimitReached
	var snapshot *backup.Error
	var quota *files.StorageQuotaExceededError
	switch {
	case errors.Is(err, ErrWorkspaceNotFound):
		return httpx.NewError(http.StatusNotFound, "workspace_not_found", "Workspace not found",
			"The workspace is not in this backup, or it no longer exists.")
	case errors.Is(err, ErrItemNotFound):
		return httpx.NewError(http.StatusNotFound, "item_not_found", "Item not found",
			"The item is not in this workspace of the backup.")
	case errors.Is(err, ErrProjectMissing):
		return httpx.NewError(http.StatusConflict, "project_missing", "Project missing",
			"The task's project no longer exists, so the task cannot be restored.")
	case errors.Is(err, ErrTeamspaceMissing):
		return httpx.NewError(http.StatusConflict, "teamspace_missing", "Teamspace missing",
			"The page's teamspace no longer exists, or the owner of the private page left the workspace.")
	case errors.Is(err, databases.ErrRowLimit):
		return httpx.NewError(http.StatusConflict, "database_row_limit", "Database row limit",
			"A database holds at most 5,000 rows.")
	case errors.As(err, &snapshot):
		c.Log().Warn("backup snapshot cannot be read", "error", err)
		return unreadableProblem()
	case errors.As(err, &trial):
		return httpx.NewError(http.StatusPaymentRequired, "trial_limit_reached", "Trial limit reached", trial.Detail())
	case errors.As(err, &quota):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "storage_quota_exceeded", "Storage quota exceeded",
			"The restored files would take the workspace over its storage quota.")
	}
	return httpx.Internal(err)
}

// at gives a problem the instance of the handler: the path with its ids decoded.
func at(err error, instance string) error {
	var problem *httpx.Error
	if errors.As(err, &problem) && problem.Instance == "" {
		problem.WithInstance(instance)
	}
	return err
}
