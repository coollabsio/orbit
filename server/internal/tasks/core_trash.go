package tasks

// Owner: CORE-WRITES. Delete, purge, restore and empty the trash, with their routes.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// DeleteTask moves a live task and its live sub-issues to the trash (delete_task).
func (s *Store) DeleteTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	if err := s.deleteTask(ctx, workspaceID, taskID, actorID, expectedVersion, requestID, now); err != nil {
		return err
	}
	// Open task descriptions re-check access (closed while the task is in the trash).
	hooks.RevalidateDocs(&workspaceID)
	return nil
}

func (s *Store) deleteTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	if err := s.checkProjectGrant(ctx, tx, workspaceID, taskID); err != nil {
		return err
	}
	current, err := taskInTx(ctx, tx, s.db.Backend(), access.ScopeOf(actor), workspaceID, taskID, false)
	if err != nil {
		return err
	}
	if err := s.trashInTx(ctx, tx, workspaceID, actorID, &current, expectedVersion, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// PurgeTask deletes a task forever with the sub-issues that were trashed with it, as the trash retention purge
// does after 30 days (purge_task). A live task needs expectedVersion and is first moved to the trash with its live
// sub-issues, like DeleteTask; without it only a task in the trash is deleted (ErrTaskNotTrashed otherwise). A
// task in the trash cannot change, so its version is not checked. It takes pages.purge or tasks.purge.
func (s *Store) PurgeTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion *uint64,
	requestID string, now timestamp.Millis) error {
	if err := s.purgeTask(ctx, workspaceID, taskID, actorID, expectedVersion, requestID, now); err != nil {
		return err
	}
	hooks.RevalidateDocs(&workspaceID)
	return nil
}

func (s *Store) purgeTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion *uint64,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return err
	}
	scope := access.ScopeOf(actor)
	if err := s.checkProjectGrant(ctx, tx, workspaceID, taskID); err != nil {
		return err
	}
	task, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
	if errors.Is(err, ErrNotFound) {
		task, err = taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, true)
	}
	if err != nil {
		return err
	}
	if !actor.CanPurgeTask(task.ProjectID) {
		return ErrForbidden
	}
	var deletedAt timestamp.Millis
	switch {
	case task.DeletedAt != nil:
		deletedAt = *task.DeletedAt
	case expectedVersion == nil:
		return ErrTaskNotTrashed
	default:
		if err := s.trashInTx(ctx, tx, workspaceID, actorID, &task, *expectedVersion, requestID, now); err != nil {
			return err
		}
		deletedAt = now
	}
	batch, err := trashedWith(ctx, tx, taskID, deletedAt)
	if err != nil {
		return err
	}
	for _, purged := range append([]id.ID{taskID}, batch...) {
		if _, _, err := purgeTaskInTx(ctx, tx, purged.String(), now); err != nil {
			return err
		}
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.purged", "task", taskID, requestID,
		map[string]any{"tasks": len(batch) + 1}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// trashInTx moves the live task current and its live sub-issues to the trash (trash_in_tx).
func (s *Store) trashInTx(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, current *TaskRecord,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	taskID := current.ID
	version, err := s.expectedVersion(expectedVersion, *current)
	if err != nil {
		return err
	}
	descendants, err := liveDescendants(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET deleted_at = $1, version = version + 1, updated_at = $2 "+
		"WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NULL AND version = $5",
		now, now, taskID, workspaceID, int64(version)); err != nil {
		return err
	}
	for _, descendant := range descendants {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET deleted_at = $1, version = version + 1, updated_at = $2 "+
			"WHERE id = $3 AND deleted_at IS NULL", now, now, descendant); err != nil {
			return err
		}
	}
	for _, trashed := range append([]id.ID{taskID}, descendants...) {
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.deleted", "task", trashed, requestID, nil, now); err != nil {
			return err
		}
	}
	// Rule A: trashing the last open child may complete the parent. DELETE answers 204, so the auto-closed list
	// is not returned.
	if current.ParentTaskID != nil {
		autoClosed := []AutoClosed{}
		return closeAncestorsInTx(ctx, tx, s.automationActor(workspaceID, actorID, requestID, now),
			*current.ParentTaskID, taskID, &autoClosed)
	}
	return nil
}

// RestoreTask brings a task back from the trash with the sub-issues trashed with it (restore_task). A task whose
// parent is still in the trash comes back top-level.
func (s *Store) RestoreTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) (TaskRecord, error) {
	task, err := s.restoreTask(ctx, workspaceID, taskID, actorID, expectedVersion, requestID, now)
	if err != nil {
		return TaskRecord{}, err
	}
	// Open task descriptions re-check access (closed while the task is in the trash).
	hooks.RevalidateDocs(&workspaceID)
	return task, nil
}

func (s *Store) restoreTask(ctx context.Context, workspaceID, taskID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) (TaskRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return TaskRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskRecord{}, err
	}
	scope := access.ScopeOf(actor)
	current, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, true)
	if err != nil {
		return TaskRecord{}, err
	}
	if current.DeletedAt == nil || current.DeletedAt.Int64() <= trashCutoff(now) {
		return TaskRecord{}, ErrNotFound
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return TaskRecord{}, err
	}
	if err := validateProjectStatus(ctx, tx, scope, workspaceID, current.ProjectID, current.StatusID); err != nil {
		return TaskRecord{}, err
	}
	deletedAt := *current.DeletedAt
	descendants, err := trashedWith(ctx, tx, taskID, deletedAt)
	if err != nil {
		return TaskRecord{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitTasks, int64(len(descendants))+1); err != nil {
		return TaskRecord{}, err
	}
	// A task restored while its parent is still in the trash comes back top-level.
	var parentTaskID *id.ID
	if current.ParentTaskID != nil {
		live, err := taskIsLiveInTx(ctx, tx, *current.ParentTaskID)
		if err != nil {
			return TaskRecord{}, err
		}
		if live {
			parentTaskID = current.ParentTaskID
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET deleted_at = NULL, parent_task_id = $1, version = version + 1, "+
		"updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NOT NULL AND version = $5",
		parentTaskID, now, taskID, workspaceID, int64(expectedVersion)); err != nil {
		return TaskRecord{}, err
	}
	for _, descendant := range descendants {
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET deleted_at = NULL, version = version + 1, updated_at = $1 "+
			"WHERE id = $2 AND deleted_at = $3", now, descendant, deletedAt); err != nil {
			return TaskRecord{}, err
		}
	}
	for _, restored := range append([]id.ID{taskID}, descendants...) {
		if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "task.restored", "task", restored, requestID, now); err != nil {
			return TaskRecord{}, err
		}
	}
	if !samePtr(parentTaskID, current.ParentTaskID) {
		// The trashed parent's project, so the activity feed can build its identifier even though the parent
		// itself is not visible.
		fromProjectID, err := projectIDOfInTx(ctx, tx, current.ParentTaskID)
		if err != nil {
			return TaskRecord{}, err
		}
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "task.parent_changed",
			Outcome: audit.Success, ResourceType: "task", ResourceID: &taskID, RequestID: requestID,
			Metadata: map[string]any{"from": current.ParentTaskID, "to": nil, "from_project_id": fromProjectID,
				"to_project_id": nil}, Now: now}); err != nil {
			return TaskRecord{}, err
		}
	}
	task, err := taskInTx(ctx, tx, s.db.Backend(), scope, workspaceID, taskID, false)
	if err != nil {
		return TaskRecord{}, err
	}
	return task, tx.Commit()
}

// EmptyTrash deletes forever every trashed task and every trashed project with all its tasks (empty_trash).
// Workspace owners and admins only (pages.purge); a token grant names live projects, so a granted token cannot.
func (s *Store) EmptyTrash(ctx context.Context, workspaceID, actorID id.ID, requestID string,
	now timestamp.Millis) (TaskTrashEmptied, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return TaskTrashEmptied{}, err
	}
	if s.grant != nil || !actor.Can(policy.PagesPurge) {
		return TaskTrashEmptied{}, ErrForbidden
	}
	result, err := s.emptyTrashBatches(ctx, workspaceID, actorID, requestID, now)
	hooks.RevalidateDocs(&workspaceID)
	return result, err
}

func (s *Store) emptyTrashBatches(ctx context.Context, workspaceID, actorID id.ID, requestID string,
	now timestamp.Millis) (TaskTrashEmptied, error) {
	cutoff := trashCutoff(now)
	var emptied TaskTrashEmptied
	for {
		purged, err := s.emptyTrashBatch(ctx, workspaceID, actorID, cutoff, requestID, now)
		if err != nil {
			return TaskTrashEmptied{}, err
		}
		if purged == 0 {
			break
		}
		emptied.PurgedTasks += purged
	}
	projects, err := queryStrings(ctx, s.db.Pool(), "SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at > $2 "+
		"ORDER BY deleted_at, id", workspaceID, cutoff)
	if err != nil {
		return TaskTrashEmptied{}, err
	}
	for _, value := range projects {
		projectID, err := parseStoredID(value)
		if err != nil {
			return TaskTrashEmptied{}, err
		}
		tasks, ok, err := s.purgeTrashedProject(ctx, workspaceID, projectID, actorID, requestID, now)
		if err != nil {
			return TaskTrashEmptied{}, err
		}
		if ok {
			emptied.PurgedTasks += tasks
			emptied.PurgedProjects++
		}
	}
	return emptied, nil
}

// emptyTrashBatch deletes up to purgeBatch trashed tasks of live projects in one write transaction; 0 when none
// is left.
func (s *Store) emptyTrashBatch(ctx context.Context, workspaceID, actorID id.ID, cutoff int64, requestID string,
	now timestamp.Millis) (uint64, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Selected inside the write transaction, so a task restored meanwhile is skipped.
	batch, err := queryStrings(ctx, tx, "SELECT tasks.id FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.workspace_id = $1 AND tasks.deleted_at > $2 AND projects.deleted_at IS NULL "+
		"ORDER BY tasks.id LIMIT $3", workspaceID, cutoff, purgeBatch)
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	for _, value := range batch {
		if _, _, err := purgeTaskInTx(ctx, tx, value, now); err != nil {
			return 0, err
		}
		taskID, err := parseStoredID(value)
		if err != nil {
			return 0, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "task.purged", "task", taskID, requestID,
			map[string]any{"tasks": 1}, now); err != nil {
			return 0, err
		}
	}
	return uint64(len(batch)), tx.Commit()
}

// purgeTaskInTx is purge_task_in_tx: it deletes the task forever, for the trash retention purge and PurgeTask: its
// attachments (their blobs, and the stored files through attachment_file_deletions, when no other reference holds
// them), the duplicates it held, and through the foreign keys its comments, relations, description document and
// the rest. It returns how many attachment references and blobs went. META's purge of a project calls it.
func purgeTaskInTx(ctx context.Context, tx *sql.Tx, taskID string, now timestamp.Millis) (references, blobs uint64, err error) {
	type blob struct{ id, storageKey string }
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT attachment_blobs.id, attachment_blobs.storage_key "+
		"FROM attachment_references JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id "+
		"WHERE attachment_references.task_id = $1", taskID)
	if err != nil {
		return 0, 0, err
	}
	var held []blob
	for rows.Next() {
		var b blob
		if err := rows.Scan(&b.id, &b.storageKey); err != nil {
			rows.Close()
			return 0, 0, err
		}
		held = append(held, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM attachment_references WHERE task_id = $1", taskID)
	if err != nil {
		return 0, 0, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	references = uint64(deleted)
	if err := releaseDuplicatesInTx(ctx, tx, taskID, now); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id = $1", taskID); err != nil {
		return 0, 0, err
	}
	for _, b := range held {
		var count int64
		if err := tx.QueryRowContext(ctx, files.BlobReferenceCount, b.id, b.id).Scan(&count); err != nil {
			return 0, 0, err
		}
		if count != 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO attachment_file_deletions (id, path_kind, path, created_at) "+
			"VALUES ($1, 'blob', $2, $3) ON CONFLICT DO NOTHING", id.New(), b.storageKey, now); err != nil {
			return 0, 0, err
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM attachment_blobs WHERE id = $1", b.id)
		if err != nil {
			return 0, 0, err
		}
		gone, err := result.RowsAffected()
		if err != nil {
			return 0, 0, err
		}
		blobs += uint64(gone)
	}
	return references, blobs, nil
}

// PurgeTaskInTx is purgeTaskInTx for the workspace retention purge.
func PurgeTaskInTx(ctx context.Context, tx *sql.Tx, taskID string, now timestamp.Millis) (references, blobs uint64, err error) {
	return purgeTaskInTx(ctx, tx, taskID, now)
}

func (h *routes) deleteTask(c *httpx.Ctx) error {
	var query mutationQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	if err := h.store.DeleteTask(c.Context(), workspaceID, taskID, actorID, query.ExpectedVersion, c.RequestID(),
		timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) restoreTask(c *httpx.Ctx) error {
	var body restoreBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	task, err := h.store.RestoreTask(c.Context(), workspaceID, taskID, actorID, body.ExpectedVersion, c.RequestID(),
		timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(task)
}

// purgeTask deletes a task in the trash forever with the sub-issues trashed with it. Members without the purge
// permission get 403; a live task gets 409 task_not_trashed.
func (h *routes) purgeTask(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	if err := h.store.PurgeTask(c.Context(), workspaceID, taskID, actorID, nil, c.RequestID(), timestamp.Now()); err != nil {
		return Problem(err)
	}
	return c.NoContent()
}

func (h *routes) emptyTaskTrash(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	emptied, err := h.store.EmptyTrash(c.Context(), workspaceID, actorID, c.RequestID(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(emptied)
}
