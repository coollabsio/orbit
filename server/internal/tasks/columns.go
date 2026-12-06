package tasks

// The column lists and row decoders of tasks and the single-row reads every area uses.
//
// database/sql runs one statement at a time on a transaction: read every row of a list (and close it) before the
// next query. scanTaskRows and finishTasks are split for that.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// jsonObjectSQL is the opening and closing of a json_object(...) call whose result decodes as TEXT.
func jsonObjectSQL(backend db.Backend) (open, close string) {
	if backend == db.Postgres {
		return "json_build_object(", ")::text"
	}
	return "json_object(", ")"
}

// visibleParentFrom and visibleParentWhere are the rule of a visible parent: live, in a live project,
// and in scope. The aliases are parent and parent_project.
const visibleParentFrom = "tasks AS parent JOIN projects AS parent_project ON parent_project.id = parent.project_id"

func visibleParentWhere(scope access.Scope) string {
	return "parent.deleted_at IS NULL AND parent_project.deleted_at IS NULL AND " + scope.Project("parent.project_id")
}

// parentSubquery renders the visible parent parentIDSQL as a TaskRef JSON object, or NULL.
func parentSubquery(backend db.Backend, scope access.Scope, parentIDSQL string) string {
	open, close := jsonObjectSQL(backend)
	return fmt.Sprintf("(SELECT %s'id', parent.id, 'project_id', parent.project_id, "+
		"'project_key', parent_project.project_key, 'number', parent.number, 'title', parent.title%s "+
		"FROM %s WHERE parent.id = %s AND %s)", open, close, visibleParentFrom, parentIDSQL, visibleParentWhere(scope))
}

// duplicateOfSubquery renders the live duplicate target of taskIDSQL as a TaskRef JSON object, or NULL when the
// task is no duplicate, its target or the target's project is in the trash, or the target's project is out of
// scope.
func duplicateOfSubquery(backend db.Backend, scope access.Scope, taskIDSQL string) string {
	open, close := jsonObjectSQL(backend)
	return fmt.Sprintf("(SELECT %s'id', canonical.id, 'project_id', canonical.project_id, 'project_key', "+
		"canonical_project.project_key, 'number', canonical.number, 'title', canonical.title%s "+
		"FROM task_relations AS duplicate_relation "+
		"JOIN tasks AS canonical ON canonical.id = duplicate_relation.related_task_id "+
		"JOIN projects AS canonical_project ON canonical_project.id = canonical.project_id "+
		"WHERE duplicate_relation.task_id = %s AND duplicate_relation.type = 'duplicate' "+
		"AND canonical.deleted_at IS NULL AND canonical_project.deleted_at IS NULL AND %s)",
		open, close, taskIDSQL, scope.Project("canonical.project_id"))
}

// recurrenceSubquery is the json_object a task query selects as recurrence_json.
func recurrenceSubquery(backend db.Backend) string {
	open, close := jsonObjectSQL(backend)
	return fmt.Sprintf("(SELECT %s'frequency', task_recurrences.frequency, 'interval', task_recurrences.interval_count, "+
		"'weekdays', task_recurrences.weekdays, 'base', task_recurrences.base%s "+
		"FROM task_recurrences WHERE task_recurrences.id = tasks.recurrence_id)", open, close)
}

// taskColumns is the column list of every TaskRecord query, read by scanTaskRows (task_columns). Lists leave
// description_json out (rich false: null in the record). What the record says about other tasks (parent,
// duplicate target, sub-issue counts) leaves out tasks in projects out of scope; blocked counts every open
// blocker. The query must join projects only if it filters on it; the columns read tasks.* only.
func taskColumns(backend db.Backend, rich bool, scope access.Scope) string {
	visibleChild := scope.Project("child.project_id")
	description := "NULL"
	if rich {
		description = "tasks.description_json"
	}
	return "tasks.id, tasks.workspace_id, tasks.project_id, tasks.status_id, tasks.number, tasks.title, " +
		"tasks.description, " + description + " AS description_json, " +
		"COALESCE((SELECT epoch FROM task_collab_docs WHERE task_collab_docs.task_id = tasks.id), " +
		"(SELECT generation FROM page_collab_meta WHERE page_collab_meta.id = 1), '') AS collab_epoch, " +
		"tasks.source_url, tasks.priority, tasks.position, tasks.creator_id, " +
		"tasks.completed_at, tasks.external_id, tasks.creator_service_account_id, " +
		"(SELECT name FROM service_accounts WHERE id = tasks.creator_service_account_id) AS creator_service_account_name, " +
		"tasks.due_start_at, tasks.due_at, " + recurrenceSubquery(backend) + " AS recurrence_json, " +
		"tasks.milestone_id, tasks.cycle_id, tasks.estimate, " +
		"tasks.version, tasks.deleted_at, tasks.created_at, tasks.updated_at, " +
		duplicateOfSubquery(backend, scope, "tasks.id") + " AS duplicate_of_json, " +
		"EXISTS (SELECT 1 FROM task_relations AS blocker_relation " +
		"JOIN tasks AS blocker ON blocker.id = blocker_relation.task_id " +
		"JOIN projects AS blocker_project ON blocker_project.id = blocker.project_id " +
		"JOIN task_statuses AS blocker_status ON blocker_status.id = blocker.status_id " +
		"WHERE blocker_relation.related_task_id = tasks.id AND blocker_relation.type = 'blocks' " +
		"AND blocker.deleted_at IS NULL AND blocker_project.deleted_at IS NULL " +
		"AND blocker_status.category NOT IN ('completed', 'cancelled', 'duplicate')) AS blocked, " +
		"tasks.parent_task_id, " + parentSubquery(backend, scope, "tasks.parent_task_id") + " AS parent_json, " +
		"(SELECT COUNT(*) FROM tasks AS child " +
		"JOIN projects AS child_project ON child_project.id = child.project_id " +
		"WHERE child.parent_task_id = tasks.id AND child.deleted_at IS NULL " +
		"AND child_project.deleted_at IS NULL AND " + visibleChild + ") AS sub_issue_count, " +
		"(SELECT COUNT(*) FROM tasks AS child " +
		"JOIN projects AS child_project ON child_project.id = child.project_id " +
		"JOIN task_statuses AS child_status ON child_status.id = child.status_id " +
		"WHERE child.parent_task_id = tasks.id AND child.deleted_at IS NULL " +
		"AND child_project.deleted_at IS NULL AND " + visibleChild + " " +
		"AND child_status.category IN ('completed', 'cancelled', 'duplicate')) AS sub_issue_closed_count"
}

// taskRow is one row of taskColumns as scanned, before it becomes a TaskRecord.
type taskRow struct {
	record                                         TaskRecord
	number, estimate                               sql.NullInt64
	descriptionJSON, sourceURL, creatorID          *string
	completedAt, dueStartAt, dueAt, deletedAt      *int64
	externalID, serviceAccountName, recurrenceJSON *string
	serviceAccountID, milestoneID, cycleID         *id.ID
	parentTaskID                                   *id.ID
	version                                        int64
	duplicateOfJSON, parentJSON                    *string
	blocked                                        db.Flag
}

// dest is the scan destinations of taskColumns, in order.
func (r *taskRow) dest() []any {
	t := &r.record
	return []any{&t.ID, &t.WorkspaceID, &t.ProjectID, &t.StatusID, &r.number, &t.Title, &t.Description,
		&r.descriptionJSON, &t.CollabEpoch, &r.sourceURL, &t.Priority, &t.Position, &r.creatorID,
		&r.completedAt, &r.externalID, &r.serviceAccountID, &r.serviceAccountName,
		&r.dueStartAt, &r.dueAt, &r.recurrenceJSON, &r.milestoneID, &r.cycleID, &r.estimate,
		&r.version, &r.deletedAt, &t.CreatedAt, &t.UpdatedAt,
		&r.duplicateOfJSON, &r.blocked, &r.parentTaskID, &r.parentJSON, &t.SubIssueCount, &t.SubIssueClosedCount}
}

// task is task_record_from_row without assignees, labels and field values (empty, non-nil).
func (r *taskRow) task() (TaskRecord, error) {
	t := r.record
	// Assigned by the tasks_number_* triggers, so never NULL once the insert finished.
	t.Number = r.number.Int64
	if r.descriptionJSON != nil {
		if blocks, err := doc.ParseBlocks([]byte(*r.descriptionJSON)); err == nil {
			t.DescriptionJSON = blocks
		}
	}
	t.SourceURL = r.sourceURL
	t.CreatorServiceAccountID = r.serviceAccountID
	if r.serviceAccountID == nil {
		if r.creatorID == nil {
			return TaskRecord{}, errors.New("task has neither a creator nor a creating service account")
		}
		creator, err := parseStoredID(*r.creatorID)
		if err != nil {
			return TaskRecord{}, err
		}
		t.CreatorID = &creator
	}
	t.CompletedAt = millis(r.completedAt)
	t.ExternalID = r.externalID
	t.CreatorServiceAccountName = r.serviceAccountName
	t.AssigneeIDs, t.LabelIDs, t.FieldValues = []id.ID{}, []id.ID{}, []TaskFieldValue{}
	t.DueStartAt, t.DueAt = millis(r.dueStartAt), millis(r.dueAt)
	t.Recurrence = recurrenceFromJSON(r.recurrenceJSON)
	t.MilestoneID, t.CycleID = r.milestoneID, r.cycleID
	if r.estimate.Valid {
		t.Estimate = &r.estimate.Int64
	}
	version, err := parseVersion(r.version)
	if err != nil {
		return TaskRecord{}, err
	}
	t.Version = version
	t.DeletedAt = millis(r.deletedAt)
	if t.DuplicateOf, err = parseTaskRef(r.duplicateOfJSON); err != nil {
		return TaskRecord{}, err
	}
	t.Blocked = bool(r.blocked)
	t.ParentTaskID = r.parentTaskID
	if t.Parent, err = parseTaskRef(r.parentJSON); err != nil {
		return TaskRecord{}, err
	}
	return t, nil
}

// scanTaskRows reads every row of a taskColumns query and closes rows. extra, when given, makes the destinations
// of the columns selected after taskColumns, once per row (for example webhook_project_key).
func scanTaskRows(rows *sql.Rows, extra func() []any) ([]TaskRecord, error) {
	defer rows.Close()
	tasks := []TaskRecord{}
	for rows.Next() {
		var row taskRow
		dest := row.dest()
		if extra != nil {
			dest = append(dest, extra()...)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		task, err := row.task()
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

// loadTaskLists fills each task's assignees and labels, one query each per task, as task_from_row does. Only
// active members are assignees; both lists sort by id.
func loadTaskLists(ctx context.Context, q db.Querier, tasks []TaskRecord) error {
	for i := range tasks {
		assignees, err := queryIDs(ctx, q, "SELECT task_assignees.user_id FROM task_assignees "+
			"JOIN memberships ON memberships.id = task_assignees.membership_id "+
			"JOIN users ON users.id = task_assignees.user_id "+
			"JOIN tasks ON tasks.id = task_assignees.task_id "+
			"WHERE task_assignees.task_id = $1 AND memberships.workspace_id = tasks.workspace_id "+
			"AND memberships.user_id = task_assignees.user_id AND users.suspended_at IS NULL "+
			"ORDER BY task_assignees.user_id", tasks[i].ID)
		if err != nil {
			return err
		}
		labels, err := queryIDs(ctx, q, "SELECT label_id FROM task_labels WHERE task_id = $1 ORDER BY label_id", tasks[i].ID)
		if err != nil {
			return err
		}
		tasks[i].AssigneeIDs, tasks[i].LabelIDs = assignees, labels
	}
	return nil
}

// loadFieldValues fills the field values of tasks in one query (values_by_task).
func loadFieldValues(ctx context.Context, q db.Querier, tasks []TaskRecord) error {
	ids := make([]id.ID, len(tasks))
	for i, task := range tasks {
		ids[i] = task.ID
	}
	values, err := valuesByTask(ctx, q, ids)
	if err != nil {
		return err
	}
	for i := range tasks {
		if list, ok := values[tasks[i].ID]; ok {
			tasks[i].FieldValues = list
		}
	}
	return nil
}

// finishTasks completes scanned tasks as task_from_row does: assignees and labels per task, field values unless
// withoutFields (task_from_row_without_fields, for lists that call loadFieldValues once for the page).
func finishTasks(ctx context.Context, q db.Querier, tasks []TaskRecord, withoutFields bool) error {
	if err := loadTaskLists(ctx, q, tasks); err != nil {
		return err
	}
	if withoutFields {
		return nil
	}
	return loadFieldValues(ctx, q, tasks)
}

// taskInTx is a task in scope, live (deleted false: in a live project) or in the trash (deleted true: also in a
// trashed project), or ErrNotFound (task_in_tx). It works on the pool too.
func taskInTx(ctx context.Context, q db.Querier, backend db.Backend, scope access.Scope, workspaceID, taskID id.ID,
	deleted bool) (TaskRecord, error) {
	flag := boolFlag(deleted)
	rows, err := q.QueryContext(ctx, "SELECT "+taskColumns(backend, true, scope)+
		" FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 "+
		"AND (($3 = 1 AND tasks.deleted_at IS NOT NULL) OR ($4 = 0 AND tasks.deleted_at IS NULL)) "+
		"AND ($5 = 1 OR projects.deleted_at IS NULL) AND "+scope.Project("tasks.project_id"),
		taskID, workspaceID, flag, flag, flag)
	if err != nil {
		return TaskRecord{}, err
	}
	tasks, err := scanTaskRows(rows, nil)
	if err != nil {
		return TaskRecord{}, err
	}
	if len(tasks) == 0 {
		return TaskRecord{}, ErrNotFound
	}
	if err := finishTasks(ctx, q, tasks[:1], false); err != nil {
		return TaskRecord{}, err
	}
	return tasks[0], nil
}

// WebhookTaskInTx is a task, live or in the trash, with its project key, for an outgoing webhook event
// (webhook_task_in_tx); ok is false when the task is gone.
func WebhookTaskInTx(ctx context.Context, tx *sql.Tx, backend db.Backend, workspaceID, taskID id.ID) (
	task TaskRecord, projectKey string, ok bool, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+taskColumns(backend, false, access.ScopeAll)+
		", projects.project_key AS webhook_project_key FROM tasks "+
		"JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2",
		taskID, workspaceID)
	if err != nil {
		return TaskRecord{}, "", false, err
	}
	tasks, err := scanTaskRows(rows, func() []any { return []any{&projectKey} })
	if err != nil || len(tasks) == 0 {
		return TaskRecord{}, "", false, err
	}
	if err := finishTasks(ctx, tx, tasks, false); err != nil {
		return TaskRecord{}, "", false, err
	}
	return tasks[0], projectKey, true, nil
}

// parseTaskRef reads a TaskRef JSON object of parentSubquery or duplicateOfSubquery (parse_task_ref): NULL is
// nil, a missing number is 0, and anything that does not decode is ErrConflict.
func parseTaskRef(text *string) (*TaskRef, error) {
	if text == nil {
		return nil, nil
	}
	var raw struct {
		ID         *id.ID          `json:"id"`
		ProjectID  *id.ID          `json:"project_id"`
		ProjectKey *string         `json:"project_key"`
		Number     json.RawMessage `json:"number"`
		Title      *string         `json:"title"`
	}
	if err := json.Unmarshal([]byte(*text), &raw); err != nil ||
		raw.ID == nil || raw.ProjectID == nil || raw.ProjectKey == nil || raw.Title == nil {
		return nil, ErrConflict
	}
	ref := TaskRef{ID: *raw.ID, ProjectID: *raw.ProjectID, ProjectKey: *raw.ProjectKey, Title: *raw.Title}
	if raw.Number != nil {
		number, err := strconv.ParseInt(string(bytes.TrimSpace(raw.Number)), 10, 64)
		if err != nil {
			return nil, ErrConflict
		}
		ref.Number = number
	}
	return &ref, nil
}

// recurrenceFromJSON decodes recurrenceSubquery's column: nil when the task does
// not repeat or the stored rule is not one this server knows.
func recurrenceFromJSON(text *string) *TaskRecurrence {
	if text == nil {
		return nil
	}
	var stored struct {
		Frequency *string `json:"frequency"`
		Interval  *int64  `json:"interval"`
		Weekdays  *int64  `json:"weekdays"`
		Base      *string `json:"base"`
	}
	if json.Unmarshal([]byte(*text), &stored) != nil || stored.Frequency == nil || stored.Interval == nil ||
		stored.Weekdays == nil || stored.Base == nil {
		return nil
	}
	frequency := RecurrenceFrequency(*stored.Frequency)
	switch frequency {
	case FrequencyDaily, FrequencyWeekly, FrequencyMonthly, FrequencyYearly:
	default:
		return nil
	}
	base := RecurrenceBase(*stored.Base)
	if base != BaseDue && base != BaseCompletion {
		return nil
	}
	if *stored.Interval < 0 || *stored.Interval > 65535 {
		return nil
	}
	weekdays := []RecurrenceWeekday{}
	for bit, day := range Weekdays {
		if *stored.Weekdays&0x7f&(1<<bit) != 0 {
			weekdays = append(weekdays, day)
		}
	}
	return &TaskRecurrence{Frequency: frequency, Interval: uint16(*stored.Interval), Weekdays: weekdays, Base: base}
}

// projectColumns is the select list scanProject reads. key is the SQL of the key column: "project_key" in the
// live lists, "COALESCE(restore_project_key, project_key) AS project_key" where trashed projects show (their key
// was freed and is kept in restore_project_key).
func projectColumns(key string) string {
	return "id, workspace_id, name, " + key + ", color, auto_close_parent, auto_close_sub_issues, private, version, " +
		"deleted_at, created_at, updated_at, " +
		"(SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at"
}

// projectKeyWithRestore is the key column of projectColumns that shows a trashed project's own key.
const projectKeyWithRestore = "COALESCE(restore_project_key, project_key) AS project_key"

// scanProject reads one row of projectColumns (project_from_row); pass rows.Scan or row.Scan.
func scanProject(scan func(dest ...any) error) (ProjectRecord, error) {
	var (
		p                                       ProjectRecord
		autoCloseParent, autoCloseSubs, private db.Flag
		version                                 int64
		deletedAt, iconUpdatedAt                *int64
	)
	if err := scan(&p.ID, &p.WorkspaceID, &p.Name, &p.Key, &p.Color, &autoCloseParent, &autoCloseSubs, &private,
		&version, &deletedAt, &p.CreatedAt, &p.UpdatedAt, &iconUpdatedAt); err != nil {
		return ProjectRecord{}, err
	}
	p.AutoCloseParent, p.AutoCloseSubIssues, p.Private = bool(autoCloseParent), bool(autoCloseSubs), bool(private)
	p.IconURL = projectIconURL(p.WorkspaceID, p.ID, iconUpdatedAt)
	p.DeletedAt = millis(deletedAt)
	var err error
	p.Version, err = parseVersion(version)
	return p, err
}

// projectIconURL is the URL of a project's icon; updatedAt is when it last changed (nil while there is none), so a
// new image is a new URL (project_icon_url).
func projectIconURL(workspaceID, projectID id.ID, updatedAt *int64) *string {
	if updatedAt == nil {
		return nil
	}
	url := fmt.Sprintf("/api/v1/workspaces/%s/projects/%s/icon?v=%d", workspaceID, projectID, *updatedAt)
	return &url
}

// statusColumns and labelColumns are the select lists of scanStatus and scanLabel.
const (
	statusColumns = "id, workspace_id, project_id, name, description, color, category, position, version"
	labelColumns  = "id, workspace_id, project_id, name, color, version"
)

// scanStatus reads one row of statusColumns (status_from_row).
func scanStatus(scan func(dest ...any) error) (StatusRecord, error) {
	var (
		s       StatusRecord
		version int64
	)
	if err := scan(&s.ID, &s.WorkspaceID, &s.ProjectID, &s.Name, &s.Description, &s.Color, &s.Category,
		&s.Position, &version); err != nil {
		return StatusRecord{}, err
	}
	var err error
	s.Version, err = parseVersion(version)
	return s, err
}

// scanLabel reads one row of labelColumns (label_from_row).
func scanLabel(scan func(dest ...any) error) (LabelRecord, error) {
	var (
		l       LabelRecord
		version int64
	)
	if err := scan(&l.ID, &l.WorkspaceID, &l.ProjectID, &l.Name, &l.Color, &version); err != nil {
		return LabelRecord{}, err
	}
	var err error
	l.Version, err = parseVersion(version)
	return l, err
}

// projectInTx is a project in scope, live (deleted false) or in the trash (deleted true), or ErrNotFound
// (project_in_tx). Its key is the project's own key also in the trash.
func projectInTx(ctx context.Context, q db.Querier, scope access.Scope, workspaceID, projectID id.ID,
	deleted bool) (ProjectRecord, error) {
	flag := boolFlag(deleted)
	project, err := scanProject(q.QueryRowContext(ctx, "SELECT "+projectColumns(projectKeyWithRestore)+
		" FROM projects WHERE id = $1 AND workspace_id = $2 AND (($3 = 1 AND deleted_at IS NOT NULL) "+
		"OR ($4 = 0 AND deleted_at IS NULL)) AND "+scope.Project("projects.id"),
		projectID, workspaceID, flag, flag).Scan)
	return project, noRows(err)
}

// statusInTx is a status of the project, or ErrNotFound (status_in_tx).
func statusInTx(ctx context.Context, q db.Querier, workspaceID, projectID, statusID id.ID) (StatusRecord, error) {
	status, err := scanStatus(q.QueryRowContext(ctx, "SELECT "+statusColumns+
		" FROM task_statuses WHERE id = $1 AND workspace_id = $2 AND project_id = $3",
		statusID, workspaceID, projectID).Scan)
	return status, noRows(err)
}

// labelInTx is a label of the project, or ErrNotFound (label_in_tx).
func labelInTx(ctx context.Context, q db.Querier, workspaceID, projectID, labelID id.ID) (LabelRecord, error) {
	label, err := scanLabel(q.QueryRowContext(ctx, "SELECT "+labelColumns+
		" FROM labels WHERE id = $1 AND workspace_id = $2 AND project_id = $3",
		labelID, workspaceID, projectID).Scan)
	return label, noRows(err)
}

// noRows turns sql.ErrNoRows into ErrNotFound (a missing row is not found).
func noRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// queryIDs is a list of ids of one column.
func queryIDs(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []id.ID{}
	for rows.Next() {
		var value id.ID
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		ids = append(ids, value)
	}
	return ids, rows.Err()
}

// parseStoredID is parse_id of a stored id: ErrConflict when it is not one.
func parseStoredID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, ErrConflict
	}
	return parsed, nil
}

// parseVersion is parse_version: a stored version below 0 is ErrConflict.
func parseVersion(value int64) (uint64, error) {
	if value < 0 {
		return 0, ErrConflict
	}
	return uint64(value), nil
}

func millis(value *int64) *timestamp.Millis {
	if value == nil {
		return nil
	}
	m := timestamp.Millis(*value)
	return &m
}

// boolFlag binds a bool as the 0/1 BIGINT of the schema.
func boolFlag(value bool) int64 {
	if value {
		return 1
	}
	return 0
}
