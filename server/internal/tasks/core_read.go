package tasks

// Owner: CORE-READS. Reading one task, the task trash, a trashed task and the task activity, with their routes.

import (
	"context"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ResolveTaskID resolves a {task_id} path segment: a task UUID, or an identifier such as ENG-12
// (case-insensitive) of a task in a live project of the workspace. An identifier the task had before it moved to
// another project keeps resolving while no live task holds it. It only resolves; the caller still reads the task
// through an access-checked method (resolve_task_id).
func (s *Store) ResolveTaskID(ctx context.Context, workspaceID id.ID, value string) (id.ID, error) {
	if parsed, err := id.Parse(value); err == nil {
		return parsed, nil
	}
	key, number, ok := ParseTaskIdentifier(value)
	if !ok {
		return id.ID{}, ErrNotFound
	}
	var taskID string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT task_id FROM ( "+
		"SELECT tasks.id AS task_id, 0 AS alias FROM tasks "+
		"JOIN projects ON projects.id = tasks.project_id "+
		"WHERE projects.workspace_id = $1 AND projects.project_key = $2 AND tasks.number = $3 "+
		"AND projects.deleted_at IS NULL "+
		"UNION ALL "+
		"SELECT task_number_aliases.task_id, 1 FROM task_number_aliases "+
		"JOIN projects ON projects.id = task_number_aliases.project_id "+
		"WHERE projects.workspace_id = $1 AND projects.project_key = $2 "+
		"AND task_number_aliases.number = $3 AND projects.deleted_at IS NULL "+
		") ORDER BY alias LIMIT 1", workspaceID.String(), key, number).Scan(&taskID)
	if err != nil {
		return id.ID{}, noRows(err)
	}
	return parseStoredID(taskID)
}

// GetTask is get_task: a live task the actor sees, with its visible ancestors.
func (s *Store) GetTask(ctx context.Context, workspaceID, taskID, actorID id.ID) (TaskRecord, error) {
	pool := s.db.Pool()
	actor, err := access.Require(ctx, pool, workspaceID, actorID)
	if err != nil {
		return TaskRecord{}, err
	}
	scope := access.ScopeOf(actor)
	// Edits of an open description reach description_json within seconds; reads see them now.
	s.flushTaskDoc(ctx, taskID)
	task, err := taskInTx(ctx, pool, s.db.Backend(), scope, workspaceID, taskID, false)
	if err != nil {
		return TaskRecord{}, err
	}
	refs, err := ancestors(ctx, pool, scope, taskID)
	if err != nil {
		return TaskRecord{}, err
	}
	if refs == nil {
		refs = []TaskRef{}
	}
	task.Ancestors = &refs
	return task, nil
}

// TaskTrash is task_trash: the tasks trashed within the retention period, in live projects the actor sees,
// newest first, each with the number of descendants trashed with it.
func (s *Store) TaskTrash(ctx context.Context, workspaceID, actorID id.ID, cursor *string, limit int,
	now timestamp.Millis) (Page[TaskRecord], error) {
	pool := s.db.Pool()
	actor, err := access.Require(ctx, pool, workspaceID, actorID)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	scope := access.ScopeOf(actor)
	fingerprint := "task-trash:" + workspaceID.String()
	deletedAt, lastID, after, err := cursorI64Pair(cursor, fingerprint)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + taskColumns(s.db.Backend(), false, scope) +
		" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = ")
	query.PushBind(workspaceID.String()).Push(" AND tasks.deleted_at > ").PushBind(trashCutoff(now)).
		Push(" AND projects.deleted_at IS NULL AND ").Push(scope.Project("tasks.project_id"))
	if after {
		query.Push(" AND (tasks.deleted_at < ").PushBind(deletedAt).Push(" OR (tasks.deleted_at = ").PushBind(deletedAt).
			Push(" AND tasks.id < ").PushBind(lastID.String()).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY tasks.deleted_at DESC, tasks.id DESC LIMIT ").PushBind(int64(limit + 1))
	rows, err := pool.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	items, err := scanTaskRows(rows, nil)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	if err := finishTasks(ctx, pool, items, false); err != nil {
		return Page[TaskRecord]{}, err
	}
	page, err := finishPage(items, limit, fingerprint, func(task TaskRecord) []string {
		var deleted int64
		if task.DeletedAt != nil {
			deleted = task.DeletedAt.Int64()
		}
		return []string{strconv.FormatInt(deleted, 10), task.ID.String()}
	})
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	ids := make([]id.ID, len(page.Items))
	for i, task := range page.Items {
		ids[i] = task.ID
	}
	counts, err := trashedWithCounts(ctx, pool, ids)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	for i := range page.Items {
		count := counts[page.Items[i].ID]
		page.Items[i].TrashedDescendantCount = &count
	}
	return page, nil
}

// TrashedTask is trashed_task: a task the trash shows, for its preview: trashed itself, or in a trashed project,
// within the retention period.
func (s *Store) TrashedTask(ctx context.Context, workspaceID, taskID, actorID id.ID, now timestamp.Millis) (
	TrashedTask, error) {
	pool := s.db.Pool()
	actor, err := access.Require(ctx, pool, workspaceID, actorID)
	if err != nil {
		return TrashedTask{}, err
	}
	scope := access.ScopeOf(actor)
	cutoff := trashCutoff(now)
	rows, err := pool.QueryContext(ctx, "SELECT "+taskColumns(s.db.Backend(), true, scope)+
		" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 "+
		"AND ((tasks.deleted_at > $3 AND projects.deleted_at IS NULL) OR projects.deleted_at > $4) AND "+
		scope.Project("tasks.project_id"), taskID.String(), workspaceID.String(), cutoff, cutoff)
	if err != nil {
		return TrashedTask{}, err
	}
	tasks, err := scanTaskRows(rows, nil)
	if err != nil {
		return TrashedTask{}, err
	}
	if len(tasks) == 0 {
		return TrashedTask{}, ErrNotFound
	}
	if err := finishTasks(ctx, pool, tasks[:1], false); err != nil {
		return TrashedTask{}, err
	}
	task := tasks[0]
	if err := s.requireGrantedProject(task.ProjectID); err != nil {
		return TrashedTask{}, err
	}
	var by *id.ID
	if task.DeletedAt != nil {
		if by, err = deletedBy(ctx, pool, workspaceID, "task.deleted", "task", taskID, *task.DeletedAt); err != nil {
			return TrashedTask{}, err
		}
	}
	status, err := scanStatus(pool.QueryRowContext(ctx, "SELECT "+statusColumns+" FROM task_statuses WHERE id = $1",
		task.StatusID.String()).Scan)
	if err != nil {
		return TrashedTask{}, err
	}
	labels, err := scanLabels(ctx, pool, "SELECT "+labelColumns+" FROM labels "+
		"WHERE id IN (SELECT label_id FROM task_labels WHERE task_id = $1) ORDER BY name, id", taskID.String())
	if err != nil {
		return TrashedTask{}, err
	}
	return TrashedTask{TaskRecord: task, Status: status, Labels: labels, DeletedBy: by}, nil
}

// TaskActivity is task_activity: the audit events of a task the actor sees, newest first.
func (s *Store) TaskActivity(ctx context.Context, workspaceID, taskID, actorID id.ID, cursor *string, limit int) (
	Page[audit.Event], error) {
	if _, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return Page[audit.Event]{}, err
	}
	if _, err := s.GetTask(ctx, workspaceID, taskID, actorID); err != nil {
		return Page[audit.Event]{}, err
	}
	var after *id.ID
	if cursor != nil {
		parsed, err := id.Parse(*cursor)
		if err != nil {
			return Page[audit.Event]{}, ErrInvalidCursor
		}
		after = &parsed
	}
	events, next, err := audit.ListResource(ctx, s.db.Pool(), workspaceID, "task", taskID, after, clampLimit(limit))
	if err != nil {
		return Page[audit.Event]{}, err
	}
	page := Page[audit.Event]{Items: events}
	if next != nil {
		text := next.String()
		page.NextCursor = &text
	}
	return page, nil
}

// getTask is get_task: task_id is the task UUID or its identifier, such as ENG-12 (case-insensitive).
func (h *routes) getTask(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := h.store.ResolveTaskID(c.Context(), workspaceID, c.Path("task_id"))
	if err != nil {
		return Problem(err)
	}
	task, err := h.store.GetTask(c.Context(), workspaceID, taskID, actorID)
	if err != nil {
		return Problem(err)
	}
	return c.OK(task)
}

func (h *routes) listTaskTrash(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	trash, err := h.store.TaskTrash(c.Context(), workspaceID, actorID, page.Cursor, page.limit(), timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(trash)
}

// getTrashedTask is get_trashed_task: a task the trash shows (trashed, or in a trashed project), for its
// read-only preview.
func (h *routes) getTrashedTask(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	taskID, err := ParseID(c.Path("task_id"))
	if err != nil {
		return err
	}
	task, err := h.store.TrashedTask(c.Context(), workspaceID, taskID, actorID, timestamp.Now())
	if err != nil {
		return Problem(err)
	}
	return c.OK(task)
}

func (h *routes) listTaskActivity(c *httpx.Ctx) error {
	page := newPageQuery()
	if err := c.DecodeQuery(&page); err != nil {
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
	events, err := h.store.TaskActivity(c.Context(), workspaceID, taskID, actorID, page.Cursor, page.limit())
	if err != nil {
		return Problem(err)
	}
	return c.OK(events)
}
