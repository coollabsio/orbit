// Package taskimport has the pieces the task importers (Asana, Linear, Trello) share. The job kind
// and its failure model, the request spacing of their API clients, dates, the Orbit projects, statuses, labels
// and files they create, and the markdown they write. Each importer keeps its own tables, SQL and source mapping.
package taskimport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tasks"
)

// ProjectColors and LabelColors are the colors of the projects and labels an importer creates, in turn.
var (
	ProjectColors = [6]string{"#5e6ad2", "#26b5ce", "#4cb782", "#f2c94c", "#f2994a", "#eb5757"}
	LabelColors   = [6]string{"#eb5757", "#f2994a", "#f2c94c", "#4cb782", "#26b5ce", "#bb87fc"}
)

// JobKind is job_kind: both job kinds of an importer run two at a time on all servers and one per workspace
// (defaults; Admin can change them), with a few retries for outages of the source. Same as the Notion import.
func JobKind(name string) jobs.JobKind {
	return jobs.NewJobKind(name).
		WithConcurrencyLimit(2).
		WithWorkspaceLimit(1).
		WithRetryPolicy(5, []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, 30 * time.Minute}).
		WithSensitiveFields("token")
}

// JobRun is one job attempt. The job's ctx ends on server shutdown (the job resumes later); LastAttempt turns a
// transient source failure into a failed import instead of a retry.
type JobRun struct {
	LastAttempt bool
}

// RunOf is the JobRun of a job handler's attempt.
func RunOf(job jobs.JobContext) JobRun {
	return JobRun{LastAttempt: job.Claim.Attempt >= job.Job.MaxAttempts}
}

// FailureKind says what a Failure means for the import.
type FailureKind int

const (
	// Interrupted is a server shutdown: the job is requeued and resumes; it never fails the import.
	Interrupted FailureKind = iota
	// Item: record on the item and continue.
	Item
	// Fatal: stop the import (revoked token, read-only workspace, task limit).
	Fatal
	// Transient: the source is overloaded or unreachable: retry the job later.
	Transient
)

// Failure is why one item could not be imported, and what that means for the import.
type Failure struct {
	Kind    FailureKind
	Message string
}

func (f *Failure) Error() string { return f.Message }

func ItemFailure(message string) *Failure      { return &Failure{Kind: Item, Message: message} }
func FatalFailure(message string) *Failure     { return &Failure{Kind: Fatal, Message: message} }
func TransientFailure(message string) *Failure { return &Failure{Kind: Transient, Message: message} }

// InterruptedFailure is Failure::Interrupted.
var InterruptedFailure = &Failure{Kind: Interrupted}

// FailureOf converts an error to a Failure: a *Failure stays, a task store error maps to its own failure, any other
// error is a transient database error.
func FailureOf(err error) *Failure {
	if err == nil {
		return nil
	}
	var failure *Failure
	if errors.As(err, &failure) {
		return failure
	}
	var trial *hooks.TrialLimitReached
	if errors.As(err, &trial) {
		return FatalFailure("The import stopped at the trial's limit. " + trial.Detail())
	}
	if errors.Is(err, access.ErrNotFound) {
		return ItemFailure("The project or task was deleted during the import.")
	}
	if text, ok := taskErrorText(err); ok {
		return ItemFailure("Orbit refused the task: " + text + ".")
	}
	return TransientFailure("database error: " + err.Error())
}

// taskErrorText is the Display text of a TaskError variant other than NotFound, Unavailable and TrialLimit.
func taskErrorText(err error) (string, bool) {
	if errors.Is(err, access.ErrForbidden) {
		return "the caller may not change this resource", true
	}
	for _, known := range []error{tasks.ErrConflict, tasks.ErrGithubContentReadOnly, tasks.ErrGithubLinkedMove,
		tasks.ErrIntegrationConflict, tasks.ErrInvalidCursor, tasks.ErrParentCycle, tasks.ErrParentInvalid,
		tasks.ErrCycleOverlap, tasks.ErrNoNextCycle, tasks.ErrProjectNotTrashed, tasks.ErrTaskNotTrashed,
		tasks.ErrBusy} {
		if errors.Is(err, known) {
			return known.Error(), true
		}
	}
	var (
		invalid  *tasks.InvalidError
		refused  *tasks.RefusedError
		restore  *tasks.RestoreConflictError
		version  *tasks.VersionConflictError
		filter   *tasks.InvalidFilterError
		matching error
	)
	switch {
	case errors.As(err, &invalid):
		matching = invalid
	case errors.As(err, &refused):
		matching = refused
	case errors.As(err, &restore):
		matching = restore
	case errors.As(err, &version):
		matching = version
	case errors.As(err, &filter):
		matching = filter
	default:
		return "", false
	}
	return matching.Error(), true
}

// Stopped is stopped: on shutdown, leave the job to resume later.
func Stopped(ctx context.Context) error {
	if ctx.Err() != nil {
		return InterruptedFailure
	}
	return nil
}

// Retryable is retryable.
func Retryable(err error) error { return jobs.Retryable(err.Error()) }

// ParseStoredID is parse_stored_id.
func ParseStoredID(value string) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, FatalFailure("Stored import data is invalid.")
	}
	return parsed, nil
}

// EnsureWritable is ensure_writable: on Orbit Cloud, a read-only workspace (past its trial, no subscription)
// takes no imports.
func EnsureWritable(ctx context.Context, workspaceID id.ID) error {
	access, err := hooks.WriteAccess(ctx, workspaceID)
	if err != nil {
		return FailureOf(err)
	}
	if access == hooks.AccessReadOnly {
		return FatalFailure("The import stopped because the workspace is read-only: it has no active subscription.")
	}
	return nil
}

const activeMembersSQL = "FROM memberships JOIN users ON users.id = memberships.user_id " +
	"WHERE memberships.workspace_id = $1 AND memberships.role <> 'guest' AND users.suspended_at IS NULL"

// MemberEmails is member_emails: lowercase email → user id of the workspace's active members (assignees are
// matched by email). Guests are left out: a task cannot have a guest assignee.
func MemberEmails(ctx context.Context, q db.Querier, workspaceID id.ID) (map[string]id.ID, error) {
	members := map[string]id.ID{}
	err := eachMember(ctx, q, "SELECT users.id, users.normalized_email "+activeMembersSQL, workspaceID,
		func(userID id.ID, email string) { members[strings.ToLower(email)] = userID })
	return members, err
}

// MemberNames is member_names: lowercase trimmed display name → user ids of the workspace's active members
// (assignees are matched by name when the source has no emails).
func MemberNames(ctx context.Context, q db.Querier, workspaceID id.ID) (map[string][]id.ID, error) {
	names := map[string][]id.ID{}
	err := eachMember(ctx, q, "SELECT users.id, users.display_name "+activeMembersSQL, workspaceID,
		func(userID id.ID, name string) {
			if name = strings.ToLower(TrimSpace(name)); name != "" {
				names[name] = append(names[name], userID)
			}
		})
	return names, err
}

func eachMember(ctx context.Context, q db.Querier, query string, workspaceID id.ID, add func(id.ID, string)) error {
	rows, err := q.QueryContext(ctx, query, workspaceID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, value string
		if err := rows.Scan(&raw, &value); err != nil {
			return err
		}
		if userID, err := id.Parse(raw); err == nil {
			add(userID, value)
		}
	}
	return rows.Err()
}

// Status is one row of ProjectStatuses.
type Status struct {
	ID       id.ID
	Name     string
	Category string
}

// ProjectStatuses is project_statuses: the project's statuses in board order.
func ProjectStatuses(ctx context.Context, q db.Querier, projectID id.ID) ([]Status, error) {
	rows, err := q.QueryContext(ctx, "SELECT id, name, category FROM task_statuses WHERE project_id = $1 "+
		"ORDER BY position, id", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var statuses []Status
	for rows.Next() {
		var (
			raw    string
			status Status
		)
		if err := rows.Scan(&raw, &status.Name, &status.Category); err != nil {
			return nil, err
		}
		if status.ID, err = id.Parse(raw); err == nil {
			statuses = append(statuses, status)
		}
	}
	return statuses, rows.Err()
}

// ColumnCategory is column_category: the status category of a new status for a source column (Asana section,
// Trello list). A done-looking name is completed, the first column unstarted, the others started.
func ColumnCategory(name string, position int) string {
	switch strings.ToLower(TrimSpace(name)) {
	case "done", "complete", "completed", "closed", "shipped":
		return "completed"
	}
	if position == 0 {
		return "unstarted"
	}
	return "started"
}

// CategoryColor is category_color: the color of a new status in category.
func CategoryColor(category string) string {
	switch category {
	case "completed":
		return "#4cb782"
	case "started":
		return "#f2c94c"
	case "cancelled":
		return "#95a2b3"
	}
	return "#8b8f98"
}

// Column is a source column (id, name) of ColumnStatuses.
type Column struct{ ID, Name string }

// MappedColumn is a (column id, status id) pair of ColumnStatuses.
type MappedColumn struct{ ColumnID, StatusID string }

// ColumnStatuses is column_statuses: maps source columns in board order to the project's statuses. A status with
// the same name (any case) is reused, otherwise one is created with ColumnCategory. Returns the pairs in column
// order.
func ColumnStatuses(ctx context.Context, database *db.Database, store *tasks.Store, workspaceID, projectID,
	userID id.ID, requestID string, columns []Column) ([]MappedColumn, error) {
	statuses, err := ProjectStatuses(ctx, database.Pool(), projectID)
	if err != nil {
		return nil, FailureOf(err)
	}
	mapped := make([]MappedColumn, 0, len(columns))
	for position, column := range columns {
		var statusID *id.ID
		for _, existing := range statuses {
			if existing.Category != "duplicate" && strings.ToLower(existing.Name) == strings.ToLower(column.Name) {
				statusID = &existing.ID
				break
			}
		}
		if statusID == nil {
			category := ColumnCategory(column.Name, position)
			status, err := store.CreateStatus(ctx, workspaceID, projectID, userID, column.Name, "",
				CategoryColor(category), category, nil, requestID, timestamp.Now())
			if err != nil {
				return nil, FailureOf(err)
			}
			statuses = append(statuses, Status{ID: status.ID, Name: column.Name, Category: category})
			statusID = &status.ID
		}
		mapped = append(mapped, MappedColumn{ColumnID: column.ID, StatusID: statusID.String()})
	}
	return mapped, nil
}

// Tables are the tables of one importer, for ReuseEarlierProjects and ReuseEarlierTasks.
type Tables struct {
	// Imports is linear_imports.
	Imports string
	// Items is linear_import_items.
	Items string
	// SourceID is the source id column of an item: linear_id.
	SourceID string
	// ProjectKind and TaskKind are the item kinds of a source project (team) and of a source task (issue).
	ProjectKind string
	TaskKind    string
}

// finished: an earlier import that no longer runs; what it made can be reused.
const finished = "('completed', 'failed', 'cancelled', 'expired')"

// ReuseEarlierProjects is reuse_earlier_projects: gives each new project item the Orbit project of the newest
// earlier import of the same source project in this workspace, while that project still exists. A second import
// of a team, board or project (for example after a trial stopped the first) then fills the same project.
func ReuseEarlierProjects(ctx context.Context, tx *sql.Tx, t Tables, importID, workspaceID id.ID) error {
	_, err := tx.ExecContext(ctx, "UPDATE "+t.Items+" AS items SET orbit_id = ("+
		"SELECT earlier.orbit_id FROM "+t.Items+" AS earlier "+
		"JOIN "+t.Imports+" AS imports ON imports.id = earlier.import_id "+
		"JOIN projects ON projects.id = earlier.orbit_id "+
		"WHERE earlier.kind = items.kind AND earlier."+t.SourceID+" = items."+t.SourceID+" "+
		"AND earlier.import_id <> items.import_id AND imports.workspace_id = $2 "+
		"AND imports.status IN "+finished+" "+
		"AND projects.workspace_id = $2 AND projects.deleted_at IS NULL "+
		"ORDER BY imports.created_at DESC LIMIT 1) "+
		"WHERE items.import_id = $1 AND items.kind = '"+t.ProjectKind+"' AND items.orbit_id IS NULL",
		importID, workspaceID)
	return err
}

// ReuseEarlierTasks is reuse_earlier_tasks: gives each new pending task item the Orbit task of the newest earlier
// import of the same source task in this workspace, while that task and its project still exist, so it is not
// created twice. A task the earlier import finished is marked filled and counted as done; one it stopped on
// continues like a resumed import.
func ReuseEarlierTasks(ctx context.Context, tx *sql.Tx, t Tables, importID, workspaceID id.ID) error {
	if _, err := tx.ExecContext(ctx, "UPDATE "+t.Items+" AS items SET orbit_id = ("+
		"SELECT earlier.orbit_id FROM "+t.Items+" AS earlier "+
		"JOIN "+t.Imports+" AS imports ON imports.id = earlier.import_id "+
		"JOIN tasks ON tasks.id = earlier.orbit_id "+
		"JOIN projects ON projects.id = tasks.project_id "+
		"WHERE earlier.kind = items.kind AND earlier."+t.SourceID+" = items."+t.SourceID+" "+
		"AND earlier.import_id <> items.import_id AND imports.workspace_id = $2 "+
		"AND imports.status IN "+finished+" AND tasks.deleted_at IS NULL "+
		"AND projects.workspace_id = $2 AND projects.deleted_at IS NULL "+
		"ORDER BY imports.created_at DESC LIMIT 1) "+
		"WHERE items.import_id = $1 AND items.kind = '"+t.TaskKind+"' AND items.state = 'pending' "+
		"AND items.orbit_id IS NULL", importID, workspaceID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE "+t.Items+" AS items SET state = 'filled', data_json = NULL "+
		"WHERE items.import_id = $1 AND items.kind = '"+t.TaskKind+"' AND items.state = 'pending' "+
		"AND items.orbit_id IS NOT NULL AND EXISTS ("+
		"SELECT 1 FROM "+t.Items+" AS earlier WHERE earlier.kind = items.kind "+
		"AND earlier."+t.SourceID+" = items."+t.SourceID+" AND earlier.orbit_id = items.orbit_id "+
		"AND earlier.import_id <> items.import_id AND earlier.state = 'filled')", importID)
	if err != nil {
		return err
	}
	filled, err := result.RowsAffected()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE "+t.Imports+" SET done = done + $1 WHERE id = $2", filled, importID)
	return err
}

// NewProject is what the importer creates the Orbit project with.
type NewProject struct {
	ID          id.ID
	WorkspaceID id.ID
	UserID      id.ID
	Name        string
	// FallbackName is used when the name is empty.
	FallbackName string
	// KeyBase is the preferred project key; a number is appended while it is taken.
	KeyBase   string
	Color     string
	RequestID string
}

// EnsureProject is ensure_project: creates the project under its recorded id unless it exists (an earlier
// attempt made it).
func EnsureProject(ctx context.Context, database *db.Database, store *tasks.Store, project NewProject) error {
	var exists int64
	if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE id = $1", project.ID).
		Scan(&exists); err != nil {
		return FailureOf(err)
	}
	if exists > 0 {
		return nil
	}
	name := Clamp(TrimSpace(project.Name), 200, 200)
	if name == "" {
		name = project.FallbackName
	}
	base := project.KeyBase
	for attempt := 1; attempt <= 50; attempt++ {
		key := base
		if attempt > 1 {
			suffix := fmt.Sprint(attempt)
			key = base[:min(len(base), 20-len(suffix))] + suffix
		}
		_, err := store.CreateProjectWithID(ctx, project.ID, project.WorkspaceID, project.UserID, name, key,
			project.Color, false, project.RequestID, timestamp.Now())
		switch {
		case err == nil:
			return nil
		case errors.Is(err, tasks.ErrConflict):
		case errors.Is(err, tasks.ErrNotFound):
			return FatalFailure("The importing member left the workspace.")
		default:
			return FailureOf(err)
		}
	}
	return ItemFailure("No free project key was found for this project.")
}

// ProjectKeyBase is project_key_base: a project key from a project name. The initials of a multi-word name, else
// its first letters; fallback when nothing usable is left.
func ProjectKeyBase(name, fallback string) string {
	words := strings.FieldsFunc(name, func(c rune) bool {
		return !(c < utf8.RuneSelf && (c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'))
	})
	key := ""
	if len(words) >= 2 {
		for _, word := range words[:min(len(words), 5)] {
			key += strings.ToUpper(word[:1])
		}
	} else if len(words) == 1 {
		word := strings.ToUpper(words[0])
		key = word[:min(len(word), 4)]
	}
	if key == "" {
		return fallback
	}
	return key
}

// FindOrCreateLabel is find_or_create_label: the project's label named name, created when missing; a label with
// the same name in another case is reused.
func FindOrCreateLabel(ctx context.Context, database *db.Database, store *tasks.Store, workspaceID, projectID,
	userID id.ID, name, color, requestID string) (id.ID, error) {
	label, err := store.CreateLabel(ctx, workspaceID, projectID, userID, name, color, requestID, timestamp.Now())
	if err == nil {
		return label.ID, nil
	}
	if !errors.Is(err, tasks.ErrConflict) {
		return id.ID{}, FailureOf(err)
	}
	var found string
	err = database.Pool().QueryRowContext(ctx, "SELECT id FROM labels WHERE project_id = $1 AND lower(name) = lower($2)",
		projectID, name).Scan(&found)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, FailureOf(err)
	}
	if parsed, err := id.Parse(found); err == nil {
		return parsed, nil
	}
	return id.ID{}, ItemFailure("The label " + name + " could not be created.")
}

// FindOrCreateMilestone is find_or_create_milestone: the project's milestone named name, created after its others
// when missing. An existing milestone keeps its description and target date.
func FindOrCreateMilestone(ctx context.Context, database *db.Database, store *tasks.Store, workspaceID, projectID,
	userID id.ID, name string, description *string, targetAt *timestamp.Millis, requestID string) (id.ID, error) {
	found := func() (*id.ID, error) {
		var raw string
		err := database.Pool().QueryRowContext(ctx, "SELECT id FROM task_milestones WHERE project_id = $1 AND name = $2",
			projectID, name).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		parsed, err := id.Parse(raw)
		if err != nil {
			return nil, nil
		}
		return &parsed, nil
	}
	if existing, err := found(); err != nil {
		return id.ID{}, FailureOf(err)
	} else if existing != nil {
		return *existing, nil
	}
	milestone, err := store.CreateMilestone(ctx, workspaceID, projectID, userID, name, description, targetAt,
		requestID, timestamp.Now())
	if err == nil {
		return milestone.ID, nil
	}
	if !errors.Is(err, tasks.ErrConflict) {
		return id.ID{}, FailureOf(err)
	}
	existing, err := found()
	if err != nil {
		return id.ID{}, FailureOf(err)
	}
	if existing == nil {
		return id.ID{}, ItemFailure("The milestone " + name + " could not be created.")
	}
	return *existing, nil
}

// NameOr is name_or: a trimmed, clamped name, or fallback when it is empty.
func NameOr(name *string, fallback string) string {
	if name != nil {
		if clamped := Clamp(TrimSpace(*name), 200, 800); clamped != "" {
			return clamped
		}
	}
	return fallback
}

// AttachedKind is what AttachOnce did with a file.
type AttachedKind int

const (
	// AttachedExisting: the task already had a file with these bytes (an earlier attempt attached it).
	AttachedExisting AttachedKind = iota
	AttachedCreated
	// AttachedRefused: Orbit refused the file (type, size or storage quota).
	AttachedRefused
)

// AttachOnce is attach_once: attaches data as name unless a file with the same content is in attached (the task's
// files, see attachments.Store.TaskFiles); a new file is added to attached.
func AttachOnce(ctx context.Context, store *attachments.Store, attached *[]attachments.TaskFile, workspaceID, taskID,
	userID id.ID, name string, data []byte) (AttachedKind, id.ID) {
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	for _, existing := range *attached {
		if existing.SHA256 == digest && existing.ByteSize == int64(len(data)) {
			return AttachedExisting, existing.ID
		}
	}
	created, err := store.CreateFromBytes(ctx, workspaceID, taskID, userID, name, data)
	if err != nil {
		slog.Debug("imported file could not be attached", "error", err)
		return AttachedRefused, id.ID{}
	}
	*attached = append(*attached, attachments.TaskFile{ID: created.ID, SHA256: digest, ByteSize: int64(created.ByteSize)})
	return AttachedCreated, created.ID
}

// AttachmentURL is attachment_url: the Orbit URL that replaces a source file URL in imported markdown.
func AttachmentURL(workspaceID, taskID, attachmentID id.ID) string {
	return "/api/v1/workspaces/" + workspaceID.String() + "/tasks/" + taskID.String() + "/attachments/" +
		attachmentID.String() + "/download"
}
