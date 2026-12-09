package tasks

// Owner: CORE-SUBREL. Task relations and the relation routes. A duplicate relation is kept in sync with the
// project's system Duplicate status: a task is in that status exactly while it has an outgoing duplicate relation.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const relationDuplicate = "duplicate"

// auditTitleChars keeps titles in audit metadata short so events stay under the audit size cap.
const auditTitleChars = 200

func statusCategoryInTx(ctx context.Context, tx *sql.Tx, workspaceID, statusID id.ID) (string, error) {
	var category string
	err := tx.QueryRowContext(ctx, "SELECT category FROM task_statuses WHERE id = $1 AND workspace_id = $2",
		statusID, workspaceID).Scan(&category)
	return category, noRows(err)
}

func duplicateStatusIDInTx(ctx context.Context, tx *sql.Tx, workspaceID, projectID id.ID) (id.ID, error) {
	var statusID id.ID
	err := tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 "+
		"AND category = 'duplicate'", workspaceID, projectID).Scan(&statusID)
	return statusID, noRows(err)
}

// restoreStatusIDInTx is where an unmarked duplicate goes: the status it had before it was marked, while that still
// exists in projectID, otherwise the project's default status (Invalid duplicate_of_id when it has none).
func restoreStatusIDInTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID, projectID id.ID) (id.ID, error) {
	var previous id.ID
	err := tx.QueryRowContext(ctx, "SELECT task_statuses.id FROM task_relations "+
		"JOIN task_statuses ON task_statuses.id = task_relations.previous_status_id "+
		"WHERE task_relations.task_id = $1 AND task_relations.type = 'duplicate' "+
		"AND task_statuses.workspace_id = $2 AND task_statuses.project_id = $3 "+
		"AND task_statuses.category <> 'duplicate'", taskID, workspaceID, projectID).Scan(&previous)
	if err == nil {
		return previous, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, err
	}
	fallback, err := defaultStatusIDInTx(ctx, tx, workspaceID, projectID)
	if err != nil {
		return id.ID{}, err
	}
	if fallback == nil {
		return id.ID{}, Invalid("duplicate_of_id")
	}
	return *fallback, nil
}

// defaultStatusIDInTx is a project's default status: its first unstarted status, otherwise its first status that is
// not the Duplicate status.
func defaultStatusIDInTx(ctx context.Context, tx *sql.Tx, workspaceID, projectID id.ID) (*id.ID, error) {
	var statusID id.ID
	err := tx.QueryRowContext(ctx, "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 "+
		"AND category <> 'duplicate' "+
		"ORDER BY CASE category WHEN 'unstarted' THEN 0 ELSE 1 END, position, id LIMIT 1",
		workspaceID, projectID).Scan(&statusID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &statusID, nil
}

// releaseDuplicatesInTx moves every duplicate of taskID out of the Duplicate status. Run before taskID is
// hard-deleted: the duplicate relations cascade away, so the duplicates must not stay in it.
func releaseDuplicatesInTx(ctx context.Context, tx *sql.Tx, taskID string, now timestamp.Millis) error {
	rows, err := tx.QueryContext(ctx, "SELECT tasks.id, tasks.workspace_id, tasks.project_id FROM task_relations "+
		"JOIN tasks ON tasks.id = task_relations.task_id "+
		"WHERE task_relations.related_task_id = $1 AND task_relations.type = 'duplicate'", taskID)
	if err != nil {
		return err
	}
	type duplicate struct{ id, workspaceID, projectID id.ID }
	var duplicates []duplicate
	for rows.Next() {
		var d duplicate
		if err := rows.Scan(&d.id, &d.workspaceID, &d.projectID); err != nil {
			rows.Close()
			return err
		}
		duplicates = append(duplicates, d)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range duplicates {
		statusID, err := restoreStatusIDInTx(ctx, tx, d.workspaceID, d.id, d.projectID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET status_id = $1, version = version + 1, updated_at = $2 "+
			"WHERE id = $3", statusID, now, d.id); err != nil {
			return err
		}
	}
	return nil
}

// visibleTaskTitleInTx is the title of a live task (neither it nor its project in the trash) in a project in
// scope; nil when it is not one.
func visibleTaskTitleInTx(ctx context.Context, q db.Querier, scope access.Scope, workspaceID, taskID id.ID) (*string, error) {
	var title string
	err := q.QueryRowContext(ctx, "SELECT tasks.title FROM tasks JOIN projects ON projects.id = tasks.project_id "+
		"WHERE tasks.id = $1 AND tasks.workspace_id = $2 AND tasks.deleted_at IS NULL "+
		"AND projects.deleted_at IS NULL AND "+scope.Project("tasks.project_id"), taskID, workspaceID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &title, nil
}

// recordRelationAudit records action on both tasks of a relation; each event describes the other task. taskID is
// the relation's source (the duplicate, or the blocker). direction is relative to the task the event is stored on:
// the source's event is outgoing, the target's (the canonical, or the blocked task) incoming.
func recordRelationAudit(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor relationActor, action,
	relationType string, taskID, relatedTaskID id.ID, requestID string, now timestamp.Millis) error {
	for _, side := range []struct {
		resource, other id.ID
		direction       string
	}{{taskID, relatedTaskID, "outgoing"}, {relatedTaskID, taskID, "incoming"}} {
		var title, projectID string
		if err := tx.QueryRowContext(ctx, "SELECT title, project_id FROM tasks WHERE id = $1", side.other).
			Scan(&title, &projectID); err != nil {
			return err
		}
		if runes := []rune(title); len(runes) > auditTitleChars {
			title = string(runes[:auditTitleChars])
		}
		metadata := map[string]any{
			"type":                    relationType,
			"direction":               side.direction,
			"related_task_id":         side.other,
			"related_task_project_id": projectID,
			"related_task_title":      title,
		}
		actorID := &actor.UserID
		if account := actor.ServiceAccount; account != nil {
			metadata["actor_service_account_id"] = account.ID
			metadata["actor_service_account_name"] = account.Name
			actorID = nil
		}
		resource := side.resource
		if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: actorID, Action: action,
			Outcome: audit.Success, ResourceType: "task", ResourceID: &resource, RequestID: requestID,
			Metadata: metadata, Now: now}); err != nil {
			return err
		}
	}
	return nil
}

// deleteDuplicateRelationInTx deletes taskID's duplicate relation, if any, and audits it. The caller owns the
// task's status change. It reports whether a relation existed.
func deleteDuplicateRelationInTx(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor relationActor, taskID id.ID,
	requestID string, now timestamp.Millis) (bool, error) {
	var relationID string
	var relatedTaskID id.ID
	err := tx.QueryRowContext(ctx, "SELECT id, related_task_id FROM task_relations WHERE task_id = $1 "+
		"AND type = 'duplicate'", taskID).Scan(&relationID, &relatedTaskID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_relations WHERE id = $1", relationID); err != nil {
		return false, err
	}
	if err := recordRelationAudit(ctx, tx, workspaceID, actor, "task.unmarked_duplicate", relationDuplicate, taskID,
		relatedTaskID, requestID, now); err != nil {
		return false, err
	}
	return true, nil
}

// deletePlainPairInTx removes a blocks or related relation between two tasks, in either direction, and audits it.
func deletePlainPairInTx(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor relationActor, first, second id.ID,
	requestID string, now timestamp.Millis) error {
	var (
		relationID, relationType string
		source, target           id.ID
	)
	err := tx.QueryRowContext(ctx, "SELECT id, task_id, related_task_id, type FROM task_relations WHERE type <> 'duplicate' "+
		"AND ((task_id = $1 AND related_task_id = $2) OR (task_id = $3 AND related_task_id = $4))",
		first, second, second, first).Scan(&relationID, &source, &target, &relationType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_relations WHERE id = $1", relationID); err != nil {
		return err
	}
	return recordRelationAudit(ctx, tx, workspaceID, actor, "task.relation_removed", relationType, source, target,
		requestID, now)
}

// markDuplicateInTx makes taskID a duplicate of targetID. The caller has already moved the task into its project's
// Duplicate status; previousStatusID is the status it had before. Duplicates of taskID are re-pointed to targetID
// (without a version bump) so chains never form.
func markDuplicateInTx(ctx context.Context, tx *sql.Tx, scope access.Scope, workspaceID id.ID, actor relationActor,
	taskID, previousStatusID, targetID id.ID, requestID string, now timestamp.Millis) error {
	if targetID == taskID {
		return Invalid("duplicate_of_id")
	}
	title, err := visibleTaskTitleInTx(ctx, tx, scope, workspaceID, targetID)
	if err != nil {
		return err
	}
	if title == nil {
		return Invalid("duplicate_of_id")
	}
	var targetIsDuplicate db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM task_relations WHERE task_id = $1 "+
		"AND type = 'duplicate')", targetID).Scan(&targetIsDuplicate); err != nil {
		return err
	}
	if targetIsDuplicate {
		return Invalid("duplicate_of_id")
	}
	var existingID string
	var existingTarget *id.ID
	err = tx.QueryRowContext(ctx, "SELECT id, related_task_id FROM task_relations WHERE task_id = $1 "+
		"AND type = 'duplicate'", taskID).Scan(&existingID, &existingTarget)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if existingTarget != nil && *existingTarget == targetID {
		return nil
	}
	if err := deletePlainPairInTx(ctx, tx, workspaceID, actor, taskID, targetID, requestID, now); err != nil {
		return err
	}

	// Re-point this task's own duplicates first: the chain triggers reject a new duplicate relation for a task that
	// others still point at.
	followers, err := queryIDs(ctx, tx, "SELECT task_id FROM task_relations WHERE related_task_id = $1 "+
		"AND type = 'duplicate'", taskID)
	if err != nil {
		return err
	}
	for _, follower := range followers {
		if err := deletePlainPairInTx(ctx, tx, workspaceID, actor, follower, targetID, requestID, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_relations SET related_task_id = $1 WHERE task_id = $2 "+
			"AND type = 'duplicate'", targetID, follower); err != nil {
			return err
		}
		if err := recordRelationAudit(ctx, tx, workspaceID, actor, "task.unmarked_duplicate", relationDuplicate,
			follower, taskID, requestID, now); err != nil {
			return err
		}
		if err := recordRelationAudit(ctx, tx, workspaceID, actor, "task.marked_duplicate", relationDuplicate,
			follower, targetID, requestID, now); err != nil {
			return err
		}
	}

	if existingTarget != nil {
		// Re-point, keeping the original previous_status_id.
		if _, err := tx.ExecContext(ctx, "UPDATE task_relations SET related_task_id = $1 WHERE id = $2",
			targetID, existingID); err != nil {
			return err
		}
		if err := recordRelationAudit(ctx, tx, workspaceID, actor, "task.unmarked_duplicate", relationDuplicate,
			taskID, *existingTarget, requestID, now); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, "+
		"type, previous_status_id, created_by, created_at) VALUES ($1, $2, $3, $4, 'duplicate', $5, $6, $7)",
		id.New(), workspaceID, taskID, targetID, previousStatusID, actor.UserID, now); err != nil {
		return err
	}
	return recordRelationAudit(ctx, tx, workspaceID, actor, "task.marked_duplicate", relationDuplicate, taskID,
		targetID, requestID, now)
}

// TaskRelationType is the stored type of a relation.
type TaskRelationType string

const (
	RelationBlocks    TaskRelationType = "blocks"
	RelationRelated   TaskRelationType = "related"
	RelationDuplicate TaskRelationType = "duplicate"
)

type TaskRelationDirection string

const (
	RelationOutgoing TaskRelationDirection = "outgoing"
	RelationIncoming TaskRelationDirection = "incoming"
)

// NewTaskRelationType is a relation type a client can create. Duplicates go through duplicate_of_id on task
// updates.
type NewTaskRelationType string

const (
	NewRelationBlocks    NewTaskRelationType = "blocks"
	NewRelationBlockedBy NewTaskRelationType = "blocked_by"
	NewRelationRelated   NewTaskRelationType = "related"
)

// UnmarshalJSON accepts the snake_case variants only.
func (t *NewTaskRelationType) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch kind := NewTaskRelationType(value); kind {
	case NewRelationBlocks, NewRelationBlockedBy, NewRelationRelated:
		*t = kind
		return nil
	}
	return fmt.Errorf("unknown variant %q", value)
}

// RelatedTask is the other task of a relation, as seen from the task being viewed.
type RelatedTask struct {
	ID        id.ID `json:"id"`
	ProjectID id.ID `json:"project_id"`
	// The task's number in its project; with the project key it makes the identifier (ENG-12).
	Number   int64  `json:"number"`
	Title    string `json:"title"`
	StatusID id.ID  `json:"status_id"`
	// The other task's version, so it can be updated in place from the relation row.
	Version uint64 `json:"version"`
}

type TaskRelationRecord struct {
	ID   id.ID            `json:"id"`
	Type TaskRelationType `json:"type"`
	// Outgoing when the viewed task is the relation's source (the blocker or the duplicate).
	Direction TaskRelationDirection `json:"direction"`
	Task      RelatedTask           `json:"task"`
	CreatedAt timestamp.Millis      `json:"created_at"`
}

// relationSelect is the relations of a viewer task (args: viewer, workspace, viewer, viewer). Only relations whose
// other task and project are live, and in scope, are returned.
func relationSelect(scope access.Scope) string {
	return "SELECT task_relations.id, task_relations.type, task_relations.task_id, " +
		"task_relations.created_at, other.id AS other_id, other.project_id AS other_project_id, " +
		"other.number AS other_number, other.title AS other_title, other.status_id AS other_status_id, " +
		"other.version AS other_version " +
		"FROM task_relations " +
		"JOIN tasks AS other ON other.id = CASE WHEN task_relations.task_id = $1 " +
		"THEN task_relations.related_task_id ELSE task_relations.task_id END " +
		"JOIN projects AS other_project ON other_project.id = other.project_id " +
		"WHERE task_relations.workspace_id = $2 " +
		"AND (task_relations.task_id = $3 OR task_relations.related_task_id = $4) " +
		"AND other.deleted_at IS NULL AND other_project.deleted_at IS NULL AND " + scope.Project("other.project_id")
}

// scanRelations reads relationSelect's rows as seen from viewerID (relation_from_row).
func scanRelations(rows *sql.Rows, viewerID id.ID) ([]TaskRelationRecord, error) {
	defer rows.Close()
	relations := []TaskRelationRecord{}
	for rows.Next() {
		var (
			r              TaskRelationRecord
			relationType   string
			source         id.ID
			number         sql.NullInt64
			version, since int64
		)
		if err := rows.Scan(&r.ID, &relationType, &source, &since, &r.Task.ID, &r.Task.ProjectID, &number,
			&r.Task.Title, &r.Task.StatusID, &version); err != nil {
			return nil, err
		}
		switch kind := TaskRelationType(relationType); kind {
		case RelationBlocks, RelationRelated, RelationDuplicate:
			r.Type = kind
		default:
			return nil, ErrConflict
		}
		r.Direction = RelationIncoming
		if source == viewerID {
			r.Direction = RelationOutgoing
		}
		r.Task.Number = number.Int64
		if version < 0 {
			return nil, ErrConflict
		}
		r.Task.Version = uint64(version)
		r.CreatedAt = timestamp.Millis(since)
		relations = append(relations, r)
	}
	return relations, rows.Err()
}

func relationInTx(ctx context.Context, tx *sql.Tx, scope access.Scope, workspaceID, viewerID, relationID id.ID) (
	TaskRelationRecord, error) {
	rows, err := tx.QueryContext(ctx, relationSelect(scope)+" AND task_relations.id = $5",
		viewerID, workspaceID, viewerID, viewerID, relationID)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	relations, err := scanRelations(rows, viewerID)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	if len(relations) == 0 {
		return TaskRelationRecord{}, ErrNotFound
	}
	return relations[0], nil
}

// TaskRelations is the relations of a task the actor sees, oldest first (task_relations).
func (s *Store) TaskRelations(ctx context.Context, workspaceID, taskID, actorID id.ID) ([]TaskRelationRecord, error) {
	// get_task: the task must be live and visible.
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return nil, err
	}
	scope := access.ScopeOf(actor)
	title, err := visibleTaskTitleInTx(ctx, s.db.Pool(), scope, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	if title == nil {
		return nil, ErrNotFound
	}
	rows, err := s.db.Pool().QueryContext(ctx, relationSelect(scope)+" ORDER BY task_relations.created_at, task_relations.id",
		taskID, workspaceID, taskID, taskID)
	if err != nil {
		return nil, err
	}
	return scanRelations(rows, taskID)
}

// AddTaskRelation links two visible tasks (add_task_relation). An existing blocks or related relation between them
// is replaced; the same relation again returns it; a duplicate pair or a blocks relation in the other direction is
// ErrConflict.
func (s *Store) AddTaskRelation(ctx context.Context, workspaceID, taskID, actorID id.ID, kind NewTaskRelationType,
	otherID id.ID, requestID string, now timestamp.Millis) (TaskRelationRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	defer tx.Rollback()
	actor, err := access.Require(ctx, tx, workspaceID, actorID)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	scope := access.ScopeOf(actor)
	title, err := visibleTaskTitleInTx(ctx, tx, scope, workspaceID, taskID)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	if title == nil {
		return TaskRelationRecord{}, ErrNotFound
	}
	if otherID == taskID {
		return TaskRelationRecord{}, Invalid("task_id")
	}
	if title, err = visibleTaskTitleInTx(ctx, tx, scope, workspaceID, otherID); err != nil {
		return TaskRelationRecord{}, err
	}
	if title == nil {
		return TaskRelationRecord{}, Invalid("task_id")
	}
	source, target, relationType := taskID, otherID, RelationBlocks
	switch kind {
	case NewRelationBlockedBy:
		source, target = otherID, taskID
	case NewRelationRelated:
		relationType = RelationRelated
		if taskID.String() >= otherID.String() {
			source, target = otherID, taskID
		}
	}
	relation := relationActor{UserID: actorID}

	var (
		existingID, existingSource, existingTarget id.ID
		existingType                               string
	)
	err = tx.QueryRowContext(ctx, "SELECT id, task_id, related_task_id, type FROM task_relations "+
		"WHERE (task_id = $1 AND related_task_id = $2) OR (task_id = $3 AND related_task_id = $4)",
		source, target, target, source).Scan(&existingID, &existingSource, &existingTarget, &existingType)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return TaskRelationRecord{}, err
	default:
		reversedBlocks := existingType == string(RelationBlocks) && relationType == RelationBlocks &&
			existingSource != source
		if existingType == relationDuplicate || reversedBlocks {
			return TaskRelationRecord{}, ErrConflict
		}
		if existingType == string(relationType) && existingSource == source {
			record, err := relationInTx(ctx, tx, scope, workspaceID, taskID, existingID)
			if err != nil {
				return TaskRelationRecord{}, err
			}
			return record, tx.Commit()
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM task_relations WHERE id = $1", existingID); err != nil {
			return TaskRelationRecord{}, err
		}
		if err := recordRelationAudit(ctx, tx, workspaceID, relation, "task.relation_removed", existingType,
			existingSource, existingTarget, requestID, now); err != nil {
			return TaskRelationRecord{}, err
		}
	}
	relationID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, type, "+
		"previous_status_id, created_by, created_at) VALUES ($1, $2, $3, $4, $5, NULL, $6, $7)",
		relationID, workspaceID, source, target, string(relationType), actorID, now); err != nil {
		return TaskRelationRecord{}, err
	}
	if err := recordRelationAudit(ctx, tx, workspaceID, relation, "task.relation_added", string(relationType),
		source, target, requestID, now); err != nil {
		return TaskRelationRecord{}, err
	}
	record, err := relationInTx(ctx, tx, scope, workspaceID, taskID, relationID)
	if err != nil {
		return TaskRelationRecord{}, err
	}
	return record, tx.Commit()
}

// RemoveTaskRelation deletes a relation seen from taskID (remove_task_relation). Deleting a duplicate relation runs
// the unmark path, so the duplicate also leaves the Duplicate status.
func (s *Store) RemoveTaskRelation(ctx context.Context, workspaceID, taskID, relationID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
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
	title, err := visibleTaskTitleInTx(ctx, tx, scope, workspaceID, taskID)
	if err != nil {
		return err
	}
	if title == nil {
		return ErrNotFound
	}
	relation, err := relationInTx(ctx, tx, scope, workspaceID, taskID, relationID)
	if err != nil {
		return err
	}
	source, target := relation.Task.ID, taskID
	if relation.Direction == RelationOutgoing {
		source, target = taskID, relation.Task.ID
	}
	if relation.Type == RelationDuplicate {
		if err := s.unmarkDuplicateInTx(ctx, tx, scope, workspaceID, actorID, source, requestID, now); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, "DELETE FROM task_relations WHERE id = $1", relationID); err != nil {
			return err
		}
		relationType := string(RelationRelated)
		if relation.Type == RelationBlocks {
			relationType = string(RelationBlocks)
		}
		if err := recordRelationAudit(ctx, tx, workspaceID, relationActor{UserID: actorID}, "task.relation_removed",
			relationType, source, target, requestID, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
