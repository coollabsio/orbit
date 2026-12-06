package tasks

// Owner: CORE-WRITES. The checks and row writes of task writes (status, assignees, labels, estimate, plan) and the list of
// updated fields.

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// validateProjectStatus: statusID is a status of the live project projectID, and that project is in scope
// (ErrNotFound otherwise).
func validateProjectStatus(ctx context.Context, tx *sql.Tx, scope access.Scope, workspaceID, projectID, statusID id.ID) error {
	var exists int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_statuses JOIN projects ON projects.id = task_statuses.project_id "+
		"WHERE task_statuses.id = $1 AND task_statuses.project_id = $2 AND task_statuses.workspace_id = $3 "+
		"AND projects.deleted_at IS NULL AND "+scope.Project("projects.id"),
		statusID, projectID, workspaceID).Scan(&exists); err != nil {
		return err
	}
	if exists != 1 {
		return ErrNotFound
	}
	return nil
}

// hasDuplicates: an id appears twice.
func hasDuplicates(ids []id.ID) bool {
	seen := make(map[id.ID]bool, len(ids))
	for _, value := range ids {
		if seen[value] {
			return true
		}
		seen[value] = true
	}
	return false
}

// validateAssignees: distinct active members who are not guests (Invalid assignee_ids).
func validateAssignees(ctx context.Context, tx *sql.Tx, workspaceID id.ID, ids []id.ID) error {
	if hasDuplicates(ids) {
		return Invalid("assignee_ids")
	}
	for _, userID := range ids {
		if err := validateMember(ctx, tx, workspaceID, userID, "assignee_ids"); err != nil {
			return err
		}
	}
	return nil
}

// validateAssigneesSeeProject: nobody is assigned to a task of a project they do not see.
func validateAssigneesSeeProject(ctx context.Context, tx *sql.Tx, projectID id.ID, ids []id.ID) error {
	for _, userID := range ids {
		sees, err := access.UserSeesProject(ctx, tx, projectID, userID)
		if err != nil {
			return err
		}
		if !sees {
			return Invalid("assignee_ids")
		}
	}
	return nil
}

// validateLabels: distinct labels of the task's project (Invalid label_ids).
func validateLabels(ctx context.Context, tx *sql.Tx, workspaceID, projectID id.ID, ids []id.ID) error {
	if hasDuplicates(ids) {
		return Invalid("label_ids")
	}
	for _, labelID := range ids {
		var exists int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM labels WHERE workspace_id = $1 AND project_id = $2 AND id = $3",
			workspaceID, projectID, labelID).Scan(&exists); err != nil {
			return err
		}
		if exists != 1 {
			return Invalid("label_ids")
		}
	}
	return nil
}

func validateEstimate(estimate *int64) error {
	if estimate != nil && (*estimate < 0 || *estimate > MaxEstimate) {
		return Invalid("estimate")
	}
	return nil
}

// plan is a per-project planning item a task points at (Plan).
type plan int

const (
	planMilestone plan = iota
	planCycle
)

// validatePlan: planID (when set) is a milestone or cycle of projectID, so a mismatch is a 422 naming the field
// instead of the tasks_*_validate_* trigger's error.
func validatePlan(ctx context.Context, tx *sql.Tx, kind plan, projectID id.ID, planID *id.ID) error {
	if planID == nil {
		return nil
	}
	query, field := "SELECT EXISTS(SELECT 1 FROM task_milestones WHERE id = $1 AND project_id = $2)", "milestone_id"
	if kind == planCycle {
		query, field = "SELECT EXISTS(SELECT 1 FROM task_cycles WHERE id = $1 AND project_id = $2)", "cycle_id"
	}
	var exists db.Flag
	if err := tx.QueryRowContext(ctx, query, *planID, projectID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return Invalid(field)
	}
	return nil
}

func replaceAssignees(ctx context.Context, tx *sql.Tx, taskID id.ID, ids []id.ID) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_assignees WHERE task_id = $1", taskID); err != nil {
		return err
	}
	for _, userID := range ids {
		var membershipID string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM memberships WHERE workspace_id = "+
			"(SELECT workspace_id FROM tasks WHERE id = $1) AND user_id = $2 AND role <> 'guest'",
			taskID, userID).Scan(&membershipID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_assignees (task_id, membership_id, user_id) VALUES ($1, $2, $3)",
			taskID, membershipID, userID); err != nil {
			return err
		}
	}
	return nil
}

func replaceLabels(ctx context.Context, tx *sql.Tx, taskID id.ID, ids []id.ID) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_labels WHERE task_id = $1", taskID); err != nil {
		return err
	}
	for _, labelID := range ids {
		if _, err := tx.ExecContext(ctx, "INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", taskID, labelID); err != nil {
			return err
		}
	}
	return nil
}

// matchingStatusInTx is the status a task in statusID takes in projectID when it moves there without an explicit
// status: the same name and category, else the first status of the same category, else the first unstarted
// status, else the first status. Never the Duplicate status (matching_status_in_tx).
func matchingStatusInTx(ctx context.Context, tx *sql.Tx, workspaceID, statusID, projectID id.ID) (id.ID, error) {
	var target string
	err := tx.QueryRowContext(ctx, "SELECT target.id FROM task_statuses AS target "+
		"LEFT JOIN task_statuses AS source ON source.id = $1 AND source.workspace_id = target.workspace_id "+
		"WHERE target.workspace_id = $2 AND target.project_id = $3 AND target.category <> 'duplicate' "+
		"ORDER BY (target.category = source.category AND LOWER(target.name) = LOWER(source.name)) DESC, "+
		"(target.category = source.category) DESC, (target.category = 'unstarted') DESC, "+
		"target.position, target.id LIMIT 1", statusID, workspaceID, projectID).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, ErrNotFound
	}
	if err != nil {
		return id.ID{}, err
	}
	return parseStoredID(target)
}

// matchingLabelsInTx is, for each of labelIDs, the label of projectID with the same name (case-insensitive), in
// id order. A project can hold both "Bug" and "bug"; the exact name wins, then the oldest (matching_labels_in_tx).
func matchingLabelsInTx(ctx context.Context, tx *sql.Tx, labelIDs []id.ID, projectID id.ID) ([]id.ID, error) {
	query := db.NewSqlBuilder("SELECT source.id AS source_id, target.id AS target_id FROM labels AS source " +
		"JOIN labels AS target ON lower(trim(target.name)) = lower(trim(source.name)) " +
		"AND target.workspace_id = source.workspace_id WHERE target.project_id = ")
	query.PushBind(projectID)
	query.Push(" AND source.id IN (")
	for i, labelID := range labelIDs {
		if i > 0 {
			query.Push(", ")
		}
		query.PushBind(labelID)
	}
	query.Push(") ORDER BY source.id, CASE WHEN target.name = source.name THEN 0 ELSE 1 END, target.id")
	rows, err := tx.QueryContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return nil, err
	}
	type pair struct{ source, target string }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.source, &p.target); err != nil {
			rows.Close()
			return nil, err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	matched := []id.ID{}
	lastSource := ""
	for _, p := range pairs {
		if p.source == lastSource {
			continue
		}
		lastSource = p.source
		target, err := parseStoredID(p.target)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(matched, target) {
			matched = append(matched, target)
		}
	}
	slices.SortFunc(matched, compareIDs)
	return matched, nil
}

// updatedFields is what one update changed, for the activity feed (updated_fields): {field: {from, to}},
// {added, removed} for assignees and labels, true for long text. Parent and duplicate changes have their own
// events, and a status that follows a duplicate mark is part of that event.
func updatedFields(update *TaskUpdate, before, after *TaskRecord) map[string]any {
	moved := func(before, after []id.ID) map[string]any {
		added, removed := []id.ID{}, []id.ID{}
		for _, value := range after {
			if !slices.Contains(before, value) {
				added = append(added, value)
			}
		}
		for _, value := range before {
			if !slices.Contains(after, value) {
				removed = append(removed, value)
			}
		}
		return map[string]any{"added": added, "removed": removed}
	}
	fromTo := func(from, to any) map[string]any { return map[string]any{"from": from, "to": to} }
	changes := map[string]any{}
	if before.ProjectID != after.ProjectID {
		changes["project"] = fromTo(before.ProjectID, after.ProjectID)
	}
	if before.StatusID != after.StatusID && !update.Changes.DuplicateOfID.Set {
		changes["status"] = fromTo(before.StatusID, after.StatusID)
	}
	if before.Priority != after.Priority {
		changes["priority"] = fromTo(before.Priority, after.Priority)
	}
	if !slices.Equal(before.AssigneeIDs, after.AssigneeIDs) {
		changes["assignees"] = moved(before.AssigneeIDs, after.AssigneeIDs)
	}
	if !slices.Equal(before.LabelIDs, after.LabelIDs) {
		changes["labels"] = moved(before.LabelIDs, after.LabelIDs)
	}
	if !samePtr(before.DueAt, after.DueAt) || !samePtr(before.DueStartAt, after.DueStartAt) {
		changes["due"] = map[string]any{"start": after.DueStartAt, "end": after.DueAt}
	}
	if before.Title != after.Title {
		changes["title"] = fromTo(before.Title, after.Title)
	}
	if before.Description != after.Description {
		changes["description"] = true
	}
	if !samePtr(before.SourceURL, after.SourceURL) {
		changes["source_url"] = true
	}
	if !sameRecurrence(before.Recurrence, after.Recurrence) {
		// A JSON value, so its keys are sorted.
		var recurrence any
		if after.Recurrence != nil {
			object, err := toJSONObject(after.Recurrence)
			if err == nil {
				recurrence = object
			}
		}
		changes["recurrence"] = recurrence
	}
	if !samePtr(before.MilestoneID, after.MilestoneID) {
		changes["milestone"] = fromTo(before.MilestoneID, after.MilestoneID)
	}
	if !samePtr(before.CycleID, after.CycleID) {
		changes["cycle"] = fromTo(before.CycleID, after.CycleID)
	}
	if !samePtr(before.Estimate, after.Estimate) {
		changes["estimate"] = fromTo(before.Estimate, after.Estimate)
	}
	return changes
}

func samePtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func sameRecurrence(a, b *TaskRecurrence) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Frequency == b.Frequency && a.Interval == b.Interval && a.Base == b.Base && slices.Equal(a.Weekdays, b.Weekdays)
}
