package tasks

// Owner: META. Project statuses and labels.

import (
	"context"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func scanStatuses(ctx context.Context, q db.Querier, query string, args ...any) ([]StatusRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	statuses := []StatusRecord{}
	for rows.Next() {
		status, err := scanStatus(rows.Scan)
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, rows.Err()
}

func scanLabels(ctx context.Context, q db.Querier, query string, args ...any) ([]LabelRecord, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := []LabelRecord{}
	for rows.Next() {
		label, err := scanLabel(rows.Scan)
		if err != nil {
			return nil, err
		}
		labels = append(labels, label)
	}
	return labels, rows.Err()
}

// Statuses is the project's statuses by position (statuses).
func (s *Store) Statuses(ctx context.Context, workspaceID, projectID, actorID id.ID, cursor *string,
	limit int) (Page[StatusRecord], error) {
	if _, err := access.RequireProject(ctx, s.db.Pool(), workspaceID, projectID, actorID); err != nil {
		return Page[StatusRecord]{}, err
	}
	fingerprint := "statuses:" + projectID.String()
	position, lastID, after, err := cursorI64Pair(cursor, fingerprint)
	if err != nil {
		return Page[StatusRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + statusColumns + " FROM task_statuses WHERE workspace_id = ")
	query.PushBind(workspaceID).Push(" AND project_id = ").PushBind(projectID)
	if after {
		query.Push(" AND (position > ").PushBind(position).Push(" OR (position = ").PushBind(position).
			Push(" AND id > ").PushBind(lastID).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY position, id LIMIT ").PushBind(int64(limit + 1))
	items, err := scanStatuses(ctx, s.db.Pool(), query.SQL(), query.Args()...)
	if err != nil {
		return Page[StatusRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(status StatusRecord) []string {
		return []string{strconv.FormatInt(status.Position, 10), status.ID.String()}
	})
}

// CreateStatus adds a status; position nil puts it last. A second duplicate status is Invalid(category)
// (create_status).
func (s *Store) CreateStatus(ctx context.Context, workspaceID, projectID, actorID id.ID, name, description, color,
	category string, position *int64, requestID string, now timestamp.Millis) (StatusRecord, error) {
	if category == "duplicate" {
		return StatusRecord{}, Invalid("category")
	}
	statusID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return StatusRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return StatusRecord{}, err
	}
	var at int64
	if position != nil {
		at = *position
	} else if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(position) + 1, 0) FROM task_statuses "+
		"WHERE workspace_id = $1 AND project_id = $2", workspaceID, projectID).Scan(&at); err != nil {
		return StatusRecord{}, err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, "+
		"category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10)",
		statusID, workspaceID, projectID, name, description, color, category, at, now, now); err != nil {
		return StatusRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "status.created", "status", statusID, requestID, now); err != nil {
		return StatusRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return StatusRecord{}, err
	}
	return StatusRecord{ID: statusID, WorkspaceID: workspaceID, ProjectID: projectID, Name: name, Description: description,
		Color: color, Category: category, Position: at}, nil
}

// statusDone: tasks in a completed or cancelled status have completed_at set.
func statusDone(category string) bool { return category == "completed" || category == "cancelled" }

// UpdateStatus replaces a status (description nil keeps it). A status cannot become or stop being the duplicate
// status (update_status).
func (s *Store) UpdateStatus(ctx context.Context, workspaceID, projectID, statusID, actorID id.ID, name string,
	description *string, color, category string, position int64, expectedVersion uint64, requestID string,
	now timestamp.Millis) (StatusRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return StatusRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return StatusRecord{}, err
	}
	current, err := statusInTx(ctx, tx, workspaceID, projectID, statusID)
	if err != nil {
		return StatusRecord{}, err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return StatusRecord{}, err
	}
	if (current.Category == "duplicate") != (category == "duplicate") {
		return StatusRecord{}, Invalid("category")
	}
	newDescription := current.Description
	if description != nil {
		newDescription = *description
	}
	if _, err := tx.ExecContext(ctx, "UPDATE task_statuses SET name = $1, description = $2, color = $3, category = $4, "+
		"position = $5, version = version + 1, updated_at = $6 WHERE id = $7 AND workspace_id = $8 AND project_id = $9 "+
		"AND version = $10", name, newDescription, color, category, position, now, statusID, workspaceID, projectID,
		int64(expectedVersion)); err != nil {
		return StatusRecord{}, err
	}
	// The completed_at triggers (0033) only see status_id changes: a category change moves every task in the
	// status into or out of done here, as of now.
	if statusDone(current.Category) != statusDone(category) {
		var completedAt *timestamp.Millis
		if statusDone(category) {
			completedAt = &now
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tasks SET completed_at = $1 WHERE workspace_id = $2 AND status_id = $3",
			completedAt, workspaceID, statusID); err != nil {
			return StatusRecord{}, err
		}
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "status.updated", "status", statusID, requestID, now); err != nil {
		return StatusRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return StatusRecord{}, err
	}
	updated := current
	updated.Name, updated.Description, updated.Color, updated.Category = name, newDescription, color, category
	updated.Position, updated.Version = position, current.Version+1
	return updated, nil
}

// Status is a status of the project, for a partial update (the token API).
func (s *Store) Status(ctx context.Context, workspaceID, projectID, statusID id.ID) (StatusRecord, error) {
	return statusInTx(ctx, s.db.Pool(), workspaceID, projectID, statusID)
}

// Label is a label of the project, for a partial update (the token API).
func (s *Store) Label(ctx context.Context, workspaceID, projectID, labelID id.ID) (LabelRecord, error) {
	return labelInTx(ctx, s.db.Pool(), workspaceID, projectID, labelID)
}

// DeleteStatus deletes a status no task uses (ErrConflict otherwise); the duplicate status stays
// (delete_status).
func (s *Store) DeleteStatus(ctx context.Context, workspaceID, projectID, statusID, actorID id.ID,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return err
	}
	current, err := statusInTx(ctx, tx, workspaceID, projectID, statusID)
	if err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if current.Category == "duplicate" {
		return Invalid("status_id")
	}
	var tasks int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM tasks WHERE workspace_id = $1 AND status_id = $2",
		workspaceID, statusID).Scan(&tasks); err != nil {
		return err
	}
	if tasks != 0 {
		return ErrConflict
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_statuses WHERE id = $1 AND workspace_id = $2 AND project_id = $3 "+
		"AND version = $4", statusID, workspaceID, projectID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "status.deleted", "status", statusID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}

// ReorderStatuses sets each item's position; it returns the changed statuses in the items' order
// (reorder_statuses).
func (s *Store) ReorderStatuses(ctx context.Context, workspaceID, projectID, actorID id.ID, items []reorderEntry,
	requestID string, now timestamp.Millis) ([]StatusRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return nil, err
	}
	result := make([]StatusRecord, 0, len(items))
	for _, item := range items {
		current, err := statusInTx(ctx, tx, workspaceID, projectID, item.ID)
		if err != nil {
			return nil, err
		}
		if err := checkVersion(item.ExpectedVersion, current.Version, current); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE task_statuses SET position = $1, version = version + 1, updated_at = $2 "+
			"WHERE id = $3 AND workspace_id = $4 AND project_id = $5 AND version = $6",
			item.Position, now, item.ID, workspaceID, projectID, int64(item.ExpectedVersion)); err != nil {
			return nil, err
		}
		current.Position, current.Version = item.Position, current.Version+1
		result = append(result, current)
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "status.reordered", "project", projectID, requestID, now); err != nil {
		return nil, err
	}
	return result, tx.Commit()
}

// Labels is the labels of one project, or with projectID nil the labels of every live project the actor sees
// (for views across projects), by name (labels).
func (s *Store) Labels(ctx context.Context, workspaceID id.ID, projectID *id.ID, actorID id.ID, cursor *string,
	limit int) (Page[LabelRecord], error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return Page[LabelRecord]{}, err
	}
	fingerprint := "labels:" + workspaceID.String()
	if projectID != nil {
		if _, err := access.RequireProject(ctx, s.db.Pool(), workspaceID, *projectID, actorID); err != nil {
			return Page[LabelRecord]{}, err
		}
		fingerprint += ":" + projectID.String()
	}
	name, lastID, after, err := cursorPair(cursor, fingerprint)
	if err != nil {
		return Page[LabelRecord]{}, err
	}
	query := db.NewSqlBuilder("SELECT " + labelColumns + " FROM labels WHERE workspace_id = ")
	query.PushBind(workspaceID)
	if projectID != nil {
		query.Push(" AND project_id = ").PushBind(*projectID)
	} else {
		query.Push(" AND project_id IN (SELECT id FROM projects WHERE workspace_id = labels.workspace_id " +
			"AND deleted_at IS NULL) AND ").Push(access.ScopeOf(actor).Project("labels.project_id"))
	}
	if after {
		query.Push(" AND (name > ").PushBind(name).Push(" OR (name = ").PushBind(name).Push(" AND id > ").
			PushBind(lastID).Push("))")
	}
	limit = clampLimit(limit)
	query.Push(" ORDER BY name, id LIMIT ").PushBind(int64(limit + 1))
	items, err := scanLabels(ctx, s.db.Pool(), query.SQL(), query.Args()...)
	if err != nil {
		return Page[LabelRecord]{}, err
	}
	return finishPage(items, limit, fingerprint, func(label LabelRecord) []string {
		return []string{label.Name, label.ID.String()}
	})
}

// CreateLabel adds a label; a name the project already has is ErrConflict (create_label).
func (s *Store) CreateLabel(ctx context.Context, workspaceID, projectID, actorID id.ID, name, color, requestID string,
	now timestamp.Millis) (LabelRecord, error) {
	labelID := id.New()
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return LabelRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return LabelRecord{}, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO labels (id, workspace_id, project_id, name, color, version, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, $5, 0, $6, $7)", labelID, workspaceID, projectID, name, color, now, now)
	if db.IsUniqueViolation(err) {
		return LabelRecord{}, ErrConflict
	}
	if err != nil {
		return LabelRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "label.created", "label", labelID, requestID, now); err != nil {
		return LabelRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return LabelRecord{}, err
	}
	return LabelRecord{ID: labelID, WorkspaceID: workspaceID, ProjectID: projectID, Name: name, Color: color}, nil
}

// UpdateLabel renames and recolors a label (update_label).
func (s *Store) UpdateLabel(ctx context.Context, workspaceID, projectID, labelID, actorID id.ID, name, color string,
	expectedVersion uint64, requestID string, now timestamp.Millis) (LabelRecord, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return LabelRecord{}, err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return LabelRecord{}, err
	}
	current, err := labelInTx(ctx, tx, workspaceID, projectID, labelID)
	if err != nil {
		return LabelRecord{}, err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return LabelRecord{}, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE labels SET name = $1, color = $2, version = version + 1, updated_at = $3 "+
		"WHERE id = $4 AND workspace_id = $5 AND version = $6", name, color, now, labelID, workspaceID, int64(expectedVersion))
	if db.IsUniqueViolation(err) {
		return LabelRecord{}, ErrConflict
	}
	if err != nil {
		return LabelRecord{}, err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "label.updated", "label", labelID, requestID, now); err != nil {
		return LabelRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return LabelRecord{}, err
	}
	current.Name, current.Color, current.Version = name, color, current.Version+1
	return current, nil
}

// DeleteLabel deletes a label; task_labels rows go with it (ON DELETE CASCADE) (delete_label).
func (s *Store) DeleteLabel(ctx context.Context, workspaceID, projectID, labelID, actorID id.ID,
	expectedVersion uint64, requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := access.RequireManager(ctx, tx, workspaceID, projectID, actorID); err != nil {
		return err
	}
	current, err := labelInTx(ctx, tx, workspaceID, projectID, labelID)
	if err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version, current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM labels WHERE id = $1 AND workspace_id = $2 AND version = $3",
		labelID, workspaceID, int64(expectedVersion)); err != nil {
		return err
	}
	if err := audit.RecordMutation(ctx, tx, workspaceID, actorID, "label.deleted", "label", labelID, requestID, now); err != nil {
		return err
	}
	return tx.Commit()
}
