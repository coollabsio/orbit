package tasks

// Owner: META. Projects and the project trash.

import (
	"context"
	"fmt"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// trashRetentionMillis: what stays in the trash this long is purged, and no longer listed or restored.
	trashRetentionMillis int64 = 30 * 24 * 60 * 60 * 1_000
	// purgeBatch: tasks deleted forever per write transaction when a project or the trash is emptied.
	purgeBatch int64 = 200
)

// DefaultStatuses are the statuses of a new project, in position order (orbit_domain DEFAULT_STATUSES).
var DefaultStatuses = [...]struct{ Name, Color, Category string }{
	{"Backlog", "#8b8f98", "unstarted"},
	{"Todo", "#8b8f98", "unstarted"},
	{"In Progress", "#f2c94c", "started"},
	{"Done", "#4cb782", "completed"},
	{"Cancelled", "#8b8f98", "cancelled"},
	{"Duplicate", "#8b8f98", "duplicate"},
}

// trashCutoff is the oldest deleted_at that is still in the trash at now (exclusive).
func trashCutoff(now timestamp.Millis) int64 { return saturatingSub(now.Int64(), trashRetentionMillis) }

func saturatingSub(a, b int64) int64 {
	if b > 0 && a < -1<<63+b {
		return -1 << 63
	}
	return a - b
}

// clampLimit is limit.clamp(1, 100).
func clampLimit(limit int) int { return min(max(limit, 1), 100) }

// scanProjects reads every row of a projectColumns query.
func scanProjects(ctx context.Context, q db.Querier, query string, args ...any) ([]ProjectRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := []ProjectRecord{}
	for rows.Next() {
		project, err := scanProject(rows.Scan)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

// ApprovedProjects is MCP project discovery: the live projects among projectIDs that the actor sees, by name
// (approved_projects).
func (s *Store) ApprovedProjects(ctx context.Context, workspaceID, actorID id.ID, projectIDs []id.ID) ([]ProjectRecord, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	if len(projectIDs) == 0 {
		return []ProjectRecord{}, nil
	}
	query := db.NewSqlBuilder("SELECT " + projectColumns("project_key") + " FROM projects WHERE deleted_at IS NULL AND workspace_id = ")
	query.PushBind(workspaceID).Push(" AND id IN (")
	ids := query.Separated(", ")
	for _, projectID := range projectIDs {
		ids.PushBind(projectID)
	}
	ids.PushUnseparated(") AND ")
	query.Push(access.ScopeOf(actor).Project("projects.id")).Push(" ORDER BY name, id")
	return scanProjects(ctx, s.db.Pool(), query.SQL(), query.Args()...)
}

// Projects is the live projects the actor sees, by name (projects).
func (s *Store) Projects(ctx context.Context, workspaceID, actorID id.ID, cursor *string, limit int) (Page[ProjectRecord], error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	fingerprint := "projects:" + workspaceID.String()
	name, lastID, after, err := cursorPair(cursor, fingerprint)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + projectColumns("project_key") + " FROM projects WHERE workspace_id = ")
	query.PushBind(workspaceID).Push(" AND deleted_at IS NULL AND ").Push(access.ScopeOf(actor).Project("projects.id"))
	if after {
		query.Push(" AND (name > ").PushBind(name).Push(" OR (name = ").PushBind(name).Push(" AND id > ").
			PushBind(lastID).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY name, id LIMIT ").PushBind(int64(limit + 1))
	items, err := scanProjects(ctx, s.db.Pool(), query.SQL(), query.Args()...)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(p ProjectRecord) []string { return []string{p.Name, p.ID.String()} })
}

// CreateProject is create_project.
func (s *Store) CreateProject(ctx context.Context, workspaceID, actorID id.ID, name, key, color string, private bool,
	requestID string, now timestamp.Millis) (ProjectRecord, error) {
	return s.CreateProjectWithID(ctx, id.New(), workspaceID, actorID, name, key, color, private, requestID, now)
}

// CreateProjectWithID is create_project under a caller-chosen id (an import records it before creating). A
// private project starts with its creator as the only member; the creator manages the project.
func (s *Store) CreateProjectWithID(ctx context.Context, projectID, workspaceID, actorID id.ID, name, key, color string,
	private bool, requestID string, now timestamp.Millis) (ProjectRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ProjectRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.Require(ctx, tx, workspaceID, actorID); err != nil {
		return ProjectRecord{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, version, "+
		"created_at, updated_at, created_by) VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8, $9)",
		projectID, workspaceID, name, key, color, boolFlag(private), now, now, actorID)
	if db.IsUniqueViolation(err) {
		return ProjectRecord{}, ErrConflict
	}
	if err != nil {
		return ProjectRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO member_project_grants (project_id, user_id, permission) VALUES ($1, $2, $3)",
		projectID, actorID, string(policy.ProjectsManage)); err != nil {
		return ProjectRecord{}, err
	}
	if private {
		if _, err := insertProjectMember(ctx, tx, workspaceID, projectID, actorID, now); err != nil {
			return ProjectRecord{}, err
		}
	}
	if err := insertDefaultStatuses(ctx, tx, workspaceID, projectID, now); err != nil {
		return ProjectRecord{}, err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "project.created", "project", projectID, requestID, nil, now); err != nil {
		return ProjectRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProjectRecord{}, err
	}
	return ProjectRecord{ID: projectID, WorkspaceID: workspaceID, Name: name, Key: key, Color: color,
		AutoCloseParent: true, AutoCloseSubIssues: true, Private: private, CreatedAt: now, UpdatedAt: now}, nil
}

func insertDefaultStatuses(ctx context.Context, q db.Querier, workspaceID, projectID id.ID, now timestamp.Millis) error {
	for position, status := range DefaultStatuses {
		if _, err := q.ExecContext(ctx, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, "+
			"category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, '', $5, $6, $7, 0, $8, $9)",
			id.New(), workspaceID, projectID, status.Name, status.Color, status.Category, int64(position), now, now); err != nil {
			return err
		}
	}
	return nil
}

// ProjectChanges is the optional part of a project update (ProjectAutomationPatch and private); nil keeps a value.
type ProjectChanges struct {
	AutoCloseParent    *bool
	AutoCloseSubIssues *bool
	// Making a project private adds the caller to its members.
	Private *bool
}

// optionalFlag binds an optional bool as a 0/1 BIGINT or NULL.
func optionalFlag(value *bool) *int64 {
	if value == nil {
		return nil
	}
	flag := boolFlag(*value)
	return &flag
}

// UpdateProject is update_project.
func (s *Store) UpdateProject(ctx context.Context, workspaceID, projectID, actorID id.ID, name, key, color string,
	changes ProjectChanges, expectedVersion uint64, requestID string, now timestamp.Millis) (ProjectRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ProjectRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return ProjectRecord{}, err
	}
	current, err := projectInTx(ctx, tx, access.ScopeOf(actor), workspaceID, projectID, false)
	if err != nil {
		return ProjectRecord{}, err
	}
	if err := requireManager(actor, projectID); err != nil {
		return ProjectRecord{}, err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return ProjectRecord{}, err
	}
	result, err := tx.ExecContext(ctx, "UPDATE projects SET name = $1, project_key = $2, color = $3, "+
		"auto_close_parent = COALESCE($4, auto_close_parent), "+
		"auto_close_sub_issues = COALESCE($5, auto_close_sub_issues), "+
		"private = COALESCE($6, private), version = version + 1, updated_at = $7 "+
		"WHERE id = $8 AND workspace_id = $9 AND deleted_at IS NULL AND version = $10",
		name, key, color, optionalFlag(changes.AutoCloseParent), optionalFlag(changes.AutoCloseSubIssues),
		optionalFlag(changes.Private), now, projectID, workspaceID, int64(expectedVersion))
	if db.IsUniqueViolation(err) {
		return ProjectRecord{}, ErrConflict
	}
	if err != nil {
		return ProjectRecord{}, err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return ProjectRecord{}, err
	} else if affected != 1 {
		return ProjectRecord{}, ErrConflict
	}
	private := current.Private
	if changes.Private != nil {
		private = *changes.Private
	}
	metadata := map[string]any{}
	if private != current.Private {
		metadata["changes"] = map[string]any{"private": map[string]any{"from": current.Private, "to": private}}
	}
	if private && !current.Private {
		// Whoever makes a project private keeps seeing it.
		if _, err := insertProjectMember(ctx, tx, workspaceID, projectID, actorID, now); err != nil {
			return ProjectRecord{}, err
		}
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "project.updated", "project", projectID, requestID, metadata, now); err != nil {
		return ProjectRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProjectRecord{}, err
	}
	if private != current.Private {
		// Open task descriptions re-check who may read them.
		hooks.RevalidateDocs(&workspaceID)
	}
	updated := current
	updated.Private, updated.Name, updated.Key, updated.Color = private, name, key, color
	if changes.AutoCloseParent != nil {
		updated.AutoCloseParent = *changes.AutoCloseParent
	}
	if changes.AutoCloseSubIssues != nil {
		updated.AutoCloseSubIssues = *changes.AutoCloseSubIssues
	}
	updated.Version, updated.UpdatedAt = current.Version+1, now
	return updated, nil
}

// DeleteProject moves a project to the trash: its key is freed (kept in restore_project_key) (delete_project).
func (s *Store) DeleteProject(ctx context.Context, workspaceID, projectID, actorID id.ID, expectedVersion uint64,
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
	current, err := projectInTx(ctx, tx, access.ScopeOf(actor), workspaceID, projectID, false)
	if err != nil {
		return err
	}
	if err := requireManager(actor, projectID); err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET restore_project_key = project_key, project_key = $1, "+
		"deleted_at = $2, version = version + 1, updated_at = $3 WHERE id = $4 AND workspace_id = $5 "+
		"AND deleted_at IS NULL AND version = $6",
		"__deleted__"+projectID.String(), now, now, projectID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "project.deleted", "project", projectID, requestID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Open task descriptions re-check access (closed while the task is in the trash).
	hooks.RevalidateDocs(&workspaceID)
	return nil
}

// RestoreProject takes a project out of the trash under its own key (restore_project).
func (s *Store) RestoreProject(ctx context.Context, workspaceID, projectID, actorID id.ID, expectedVersion uint64,
	requestID string, now timestamp.Millis) (ProjectRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return ProjectRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return ProjectRecord{}, err
	}
	current, err := projectInTx(ctx, tx, access.ScopeOf(actor), workspaceID, projectID, true)
	if err != nil {
		return ProjectRecord{}, err
	}
	if err := requireManager(actor, projectID); err != nil {
		return ProjectRecord{}, err
	}
	if current.DeletedAt == nil || current.DeletedAt.Int64() <= trashCutoff(now) {
		return ProjectRecord{}, ErrNotFound
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return ProjectRecord{}, err
	}
	var restoreKey *string
	if err := tx.QueryRowContext(ctx, "SELECT restore_project_key FROM projects WHERE id = $1 AND workspace_id = $2",
		projectID, workspaceID).Scan(&restoreKey); err != nil {
		return ProjectRecord{}, err
	}
	if restoreKey == nil {
		return ProjectRecord{}, ErrConflict
	}
	var conflict int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE workspace_id = $1 AND project_key = $2 "+
		"AND deleted_at IS NULL", workspaceID, *restoreKey).Scan(&conflict); err != nil {
		return ProjectRecord{}, err
	}
	if conflict != 0 {
		return ProjectRecord{}, &RestoreConflictError{Field: "key"}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE projects SET project_key = $1, restore_project_key = NULL, deleted_at = NULL, "+
		"version = version + 1, updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND version = $5",
		*restoreKey, now, projectID, workspaceID, int64(expectedVersion)); err != nil {
		return ProjectRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "project.restored", "project", projectID, requestID, now); err != nil {
		return ProjectRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return ProjectRecord{}, err
	}
	restored := current
	restored.Key, restored.Version, restored.DeletedAt, restored.UpdatedAt = *restoreKey, current.Version+1, nil, now
	return restored, nil
}

// ProjectTrash is the projects in the trash that the actor sees, last deleted first (project_trash).
func (s *Store) ProjectTrash(ctx context.Context, workspaceID, actorID id.ID, cursor *string, limit int,
	now timestamp.Millis) (Page[ProjectRecord], error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	fingerprint := "project-trash:" + workspaceID.String()
	deletedAt, lastID, after, err := cursorI64Pair(cursor, fingerprint)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + projectColumns(projectKeyWithRestore) + " FROM projects WHERE workspace_id = ")
	query.PushBind(workspaceID).Push(" AND deleted_at > ").PushBind(trashCutoff(now)).Push(" AND ").
		Push(access.ScopeOf(actor).Project("projects.id"))
	if after {
		query.Push(" AND (deleted_at < ").PushBind(deletedAt).Push(" OR (deleted_at = ").PushBind(deletedAt).
			Push(" AND id < ").PushBind(lastID).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY deleted_at DESC, id DESC LIMIT ").PushBind(int64(limit + 1))
	items, err := scanProjects(ctx, s.db.Pool(), query.SQL(), query.Args()...)
	if err != nil {
		return Page[ProjectRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(p ProjectRecord) []string {
		var deleted int64
		if p.DeletedAt != nil {
			deleted = p.DeletedAt.Int64()
		}
		return []string{strconv.FormatInt(deleted, 10), p.ID.String()}
	})
}

// PurgeProject deletes the trashed project forever with all its tasks, as the retention purge does after 30
// days. Like purge_task, it takes pages.purge or tasks.purge on the project (purge_project).
func (s *Store) PurgeProject(ctx context.Context, workspaceID, projectID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return err
	}
	if err := s.requireGrantedProject(projectID); err != nil {
		return err
	}
	var deletedAt *int64
	err = s.db.Pool().QueryRowContext(ctx, "SELECT deleted_at FROM projects WHERE id = $1 AND workspace_id = $2 AND "+
		access.ScopeOf(actor).Project("projects.id"), projectID, workspaceID).Scan(&deletedAt)
	if err != nil {
		return noRows(err)
	}
	if deletedAt == nil {
		return ErrProjectNotTrashed
	}
	if *deletedAt <= trashCutoff(now) {
		return ErrNotFound
	}
	if !actor.CanPurgeTask(projectID) {
		return ErrForbidden
	}
	_, purged, err := s.purgeTrashedProject(ctx, workspaceID, projectID, actorID, requestID, now)
	hooks.RevalidateDocs(&workspaceID)
	if err != nil {
		return err
	}
	if !purged {
		// Restored while its tasks were being purged.
		return ErrProjectNotTrashed
	}
	return nil
}

// purgeTrashedProject deletes the tasks of a trashed project, purgeBatch per write transaction (whatever their own
// deleted_at), then the project row in its own transaction. Each transaction first checks that the project is
// still in the trash, so a concurrent restore stops it (ok false), and a run that stopped midway is finished by
// the next. Sub-issues in other projects lose their parent (ON DELETE SET NULL). purged counts the tasks this run
// deleted (purge_trashed_project).
func (s *Store) purgeTrashedProject(ctx context.Context, workspaceID, projectID, actorID id.ID, requestID string,
	now timestamp.Millis) (purged uint64, ok bool, err error) {
	for {
		done, batch, err := s.purgeTrashedProjectBatch(ctx, workspaceID, projectID, actorID, requestID, purged, now)
		if err != nil || done {
			return purged, err == nil && batch >= 0, err
		}
		purged += uint64(batch)
	}
}

// purgeTrashedProjectBatch is one write transaction of purgeTrashedProject: done with batch -1 when the project
// left the trash, done when the project row went, else batch tasks were deleted.
func (s *Store) purgeTrashedProjectBatch(ctx context.Context, workspaceID, projectID, actorID id.ID, requestID string,
	purgedSoFar uint64, now timestamp.Millis) (done bool, batch int, err error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return false, 0, err
	}
	defer tx.Rollback()
	var trashed int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NOT NULL", projectID, workspaceID).Scan(&trashed); err != nil {
		return false, 0, err
	}
	if trashed == 0 {
		return true, -1, nil
	}
	taskIDs, err := queryStrings(ctx, tx, "SELECT id FROM tasks WHERE project_id = $1 ORDER BY id LIMIT $2", projectID, purgeBatch)
	if err != nil {
		return false, 0, err
	}
	if len(taskIDs) == 0 {
		// API token grants hold the project with ON DELETE RESTRICT; the token keeps its other projects.
		// Statuses and labels go through the foreign keys.
		for _, statement := range []string{
			"DELETE FROM api_token_projects WHERE project_id = $1",
			"UPDATE api_tokens SET project_id = NULL WHERE project_id = $1",
		} {
			if _, err := tx.ExecContext(ctx, statement, projectID); err != nil {
				return false, 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM projects WHERE id = $1 AND workspace_id = $2", projectID, workspaceID); err != nil {
			return false, 0, err
		}
		if err := s.recordWrite(ctx, tx, workspaceID, actorID, "project.purged", "project", projectID, requestID,
			map[string]any{"tasks": purgedSoFar}, now); err != nil {
			return false, 0, err
		}
		return true, 0, tx.Commit()
	}
	for _, taskID := range taskIDs {
		if _, _, err := purgeTaskInTx(ctx, tx, taskID, now); err != nil {
			return false, 0, err
		}
	}
	return false, len(taskIDs), tx.Commit()
}

// queryStrings is a list of text values of one column.
func queryStrings(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// trashedProjectRecord is a project in the trash that the actor sees (trashed_project_record).
func (s *Store) trashedProjectRecord(ctx context.Context, workspaceID, projectID, actorID id.ID,
	now timestamp.Millis) (ProjectRecord, *policy.Actor, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return ProjectRecord{}, nil, err
	}
	if err := s.requireGrantedProject(projectID); err != nil {
		return ProjectRecord{}, nil, err
	}
	project, err := scanProject(s.db.Pool().QueryRowContext(ctx, "SELECT "+projectColumns(projectKeyWithRestore)+
		" FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at > $3 AND "+
		access.ScopeOf(actor).Project("projects.id"), projectID, workspaceID, trashCutoff(now)).Scan)
	return project, actor, noRows(err)
}

// TrashedProject is a project in the trash with its statuses and who moved it there (trashed_project).
func (s *Store) TrashedProject(ctx context.Context, workspaceID, projectID, actorID id.ID, now timestamp.Millis) (TrashedProject, error) {
	project, _, err := s.trashedProjectRecord(ctx, workspaceID, projectID, actorID, now)
	if err != nil {
		return TrashedProject{}, err
	}
	var by *id.ID
	if project.DeletedAt != nil {
		if by, err = deletedBy(ctx, s.db.Pool(), workspaceID, "project.deleted", "project", projectID, *project.DeletedAt); err != nil {
			return TrashedProject{}, err
		}
	}
	statuses, err := scanStatuses(ctx, s.db.Pool(), "SELECT "+statusColumns+" FROM task_statuses WHERE project_id = $1 "+
		"ORDER BY position, id", projectID)
	if err != nil {
		return TrashedProject{}, err
	}
	return TrashedProject{ProjectRecord: project, Statuses: statuses, DeletedBy: by}, nil
}

// TrashedProjectTasks is the tasks of a trashed project (whatever their own deleted_at), by number
// (trashed_project_tasks).
func (s *Store) TrashedProjectTasks(ctx context.Context, workspaceID, projectID, actorID id.ID, cursor *string, limit int,
	now timestamp.Millis) (Page[TaskRecord], error) {
	_, actor, err := s.trashedProjectRecord(ctx, workspaceID, projectID, actorID, now)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	fingerprint := "trashed-project-tasks:" + projectID.String()
	number, lastID, after, err := cursorI64Pair(cursor, fingerprint)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	query := db.NewSqlBuilder(fmt.Sprintf("SELECT %s FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.project_id = ", taskColumns(s.db.Backend(), false, access.ScopeOf(actor))))
	query.PushBind(projectID)
	if after {
		query.Push(" AND (tasks.number > ").PushBind(number).Push(" OR (tasks.number = ").PushBind(number).
			Push(" AND tasks.id > ").PushBind(lastID).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY tasks.number, tasks.id LIMIT ").PushBind(int64(limit + 1))
	rows, err := s.db.Pool().QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	items, err := scanTaskRows(rows, nil)
	if err != nil {
		return Page[TaskRecord]{}, err
	}
	if err := finishTasks(ctx, s.db.Pool(), items, false); err != nil {
		return Page[TaskRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(t TaskRecord) []string {
		return []string{strconv.FormatInt(t.Number, 10), t.ID.String()}
	})
}
