package importpeople

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// Person is a person from an import, with the number of their tasks that are not deleted (schema ImportPerson).
type Person struct {
	ID     id.ID  `json:"id"`
	Source Source `json:"source"`
	Name   string `json:"name"`
	// Lowercase; null when the source did not give one.
	Email *string `json:"email"`
	// The member their tasks are assigned to; null when not mapped.
	UserID    *id.ID `json:"user_id"`
	TaskCount uint32 `json:"task_count"`
	// A job is still moving the tasks to user_id.
	Assigning bool `json:"assigning"`
}

// The errors; routes.go maps each to its problem.
var (
	ErrNotFound      = errors.New("import person was not found")
	ErrForbidden     = errors.New("only workspace admins map imported people")
	ErrInvalidMember = errors.New("the user is not an active member of the workspace")
)

const personColumns = "import_people.id, import_people.source, import_people.name, " +
	"import_people.email, import_people.user_id, import_people.assigning, COUNT(tasks.id) AS task_count " +
	"FROM import_people " +
	"JOIN import_person_tasks ON import_person_tasks.person_id = import_people.id " +
	"JOIN tasks ON tasks.id = import_person_tasks.task_id AND tasks.workspace_id = import_people.workspace_id " +
	"AND tasks.deleted_at IS NULL " +
	"JOIN projects ON projects.id = tasks.project_id AND projects.deleted_at IS NULL"

const personGroup = "GROUP BY import_people.id, import_people.source, import_people.name, " +
	"import_people.email, import_people.user_id, import_people.assigning, import_people.name_key"

type scanner interface{ Scan(dest ...any) error }

// scanPerson is person_from_row: a row whose id, source or user id does not parse is skipped (ok false); a
// user id that does not parse reads as null.
func scanPerson(row scanner) (Person, bool, error) {
	var personID, source string
	var userID *string
	var assigning db.Flag
	var taskCount int64
	var person Person
	if err := row.Scan(&personID, &source, &person.Name, &person.Email, &userID, &assigning, &taskCount); err != nil {
		return Person{}, false, err
	}
	parsedID, err := id.Parse(personID)
	if err != nil {
		return Person{}, false, nil
	}
	parsedSource, ok := parseSource(source)
	if !ok {
		return Person{}, false, nil
	}
	person.ID, person.Source, person.Assigning = parsedID, parsedSource, bool(assigning)
	if userID != nil {
		if parsed, err := id.Parse(*userID); err == nil {
			person.UserID = &parsed
		}
	}
	// u32::try_from(count).unwrap_or(u32::MAX)
	person.TaskCount = math.MaxUint32
	if taskCount >= 0 && taskCount <= math.MaxUint32 {
		person.TaskCount = uint32(taskCount)
	}
	return person, true, nil
}

func requireAdmin(ctx context.Context, database *db.Database, workspaceID, actorID id.ID) error {
	actor, err := access.Actor(ctx, database.Pool(), workspaceID, actorID)
	if err != nil {
		return err
	}
	if actor == nil {
		return ErrNotFound
	}
	if !actor.Can(policy.MembersManage) {
		return ErrForbidden
	}
	return nil
}

// List is the workspace's people with at least one task that is not deleted, by name. Admins only.
func List(ctx context.Context, database *db.Database, workspaceID, actorID id.ID) ([]Person, error) {
	if err := requireAdmin(ctx, database, workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := database.Pool().QueryContext(ctx, "SELECT "+personColumns+" WHERE import_people.workspace_id = $1 "+
		personGroup+" ORDER BY import_people.name_key, import_people.source, import_people.id", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	people := []Person{}
	for rows.Next() {
		person, ok, err := scanPerson(rows)
		if err != nil {
			return nil, err
		}
		if ok {
			people = append(people, person)
		}
	}
	return people, rows.Err()
}

func person(ctx context.Context, database *db.Database, workspaceID, personID id.ID) (Person, error) {
	found, ok, err := scanPerson(database.Pool().QueryRowContext(ctx, "SELECT "+personColumns+
		" WHERE import_people.workspace_id = $1 AND import_people.id = $2 "+personGroup, workspaceID, personID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Person{}, err
	}
	if ok {
		return found, nil
	}
	// Every task of the person was deleted meanwhile.
	found, ok, err = scanPerson(database.Pool().QueryRowContext(ctx, "SELECT id, source, name, email, user_id, "+
		"assigning, CAST(0 AS BIGINT) AS task_count FROM import_people WHERE workspace_id = $1 AND id = $2",
		workspaceID, personID))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Person{}, err
	}
	if !ok {
		return Person{}, ErrNotFound
	}
	return found, nil
}

// AssignJob is the kind of the job that moves a person's tasks after an admin picked a member.
const AssignJob = "import_people.assign"

// AssignJobKind is the job kind with its default policy (JobKind::new(ASSIGN_JOB)).
func AssignJobKind() jobs.JobKind { return jobs.NewJobKind(AssignJob) }

// assignJob is the job payload. Queued jobs hold it with sorted keys: the
// fields are in that order.
type assignJob struct {
	ActorID     id.ID  `json:"actor_id"`
	From        *id.ID `json:"from"`
	PersonID    id.ID  `json:"person_id"`
	RequestID   string `json:"request_id"`
	To          *id.ID `json:"to"`
	WorkspaceID id.ID  `json:"workspace_id"`
}

// SetMember maps the person to userID (nil unmaps) and queues the job that moves each of their tasks that is not
// deleted from the previous member to the new one, without notifications. The person is assigning until that job
// ends. Admins only.
func SetMember(ctx context.Context, database *db.Database, workspaceID, actorID, personID id.ID, userID *id.ID,
	requestID string) (Person, error) {
	if err := requireAdmin(ctx, database, workspaceID, actorID); err != nil {
		return Person{}, err
	}
	previous, err := mapPerson(ctx, database, workspaceID, personID, userID, true)
	if err != nil {
		return Person{}, err
	}
	payload, err := jsonx.Marshal(assignJob{ActorID: actorID, From: previous, PersonID: personID,
		RequestID: requestID, To: userID, WorkspaceID: workspaceID})
	if err != nil {
		return Person{}, err
	}
	job := jobs.NewJob(AssignJobKind(), payload, timestamp.Now()).WithWorkspace(workspaceID.String())
	if _, err := jobs.NewJobStore(database).Enqueue(ctx, job); err != nil {
		slog.Warn("the import person job could not be queued", "person_id", personID.String(), "error", err)
		if _, err := database.Pool().ExecContext(ctx, "UPDATE import_people SET assigning = 0 WHERE id = $1",
			personID); err != nil {
			return Person{}, err
		}
	}
	return person(ctx, database, workspaceID, personID)
}

// AssignJobHandler is the AssignJob handler (register_job). A failed run is retried: moving a task twice changes
// nothing. After the last attempt the person stops showing as assigning.
func AssignJobHandler(database *db.Database) jobs.Handler {
	return func(ctx context.Context, job jobs.JobContext) error {
		return RunAssignJob(ctx, database, job.Job.Payload, job.Claim.Attempt >= job.Job.MaxAttempts)
	}
}

// RunAssignJob is one run of AssignJob with its payload.
func RunAssignJob(ctx context.Context, database *db.Database, payload json.RawMessage, lastAttempt bool) error {
	var job assignJob
	if err := json.Unmarshal(payload, &job); err != nil {
		return jobs.Permanent(fmt.Sprintf("invalid %s payload", AssignJob))
	}
	result := moveTasks(ctx, database, job.WorkspaceID, job.ActorID, job.PersonID, job.From, job.To, job.RequestID)
	if result == nil || lastAttempt {
		// only the job of the latest pick ends the work: an older one sees another member
		if _, err := database.Pool().ExecContext(ctx, "UPDATE import_people SET assigning = 0 WHERE id = $1 "+
			"AND user_id IS NOT DISTINCT FROM $2", job.PersonID, job.To); err != nil {
			return jobs.Retryable(err.Error())
		}
	}
	if result != nil {
		return jobs.Retryable(result.Error())
	}
	return nil
}

// mapPerson sets the person's member and returns the previous one (map). assigning marks the tasks as not moved
// yet.
func mapPerson(ctx context.Context, database *db.Database, workspaceID, personID id.ID, userID *id.ID,
	assigning bool) (*id.ID, error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var stored *string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM import_people WHERE id = $1 AND workspace_id = $2",
		personID, workspaceID).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var previous *id.ID
	if stored != nil {
		if parsed, err := id.Parse(*stored); err == nil {
			previous = &parsed
		}
	}
	if userID != nil {
		var active int64
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id "+
			"WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND users.suspended_at IS NULL",
			workspaceID, *userID).Scan(&active); err != nil {
			return nil, err
		}
		if active != 1 {
			return nil, ErrInvalidMember
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE import_people SET user_id = $1, assigning = $2, updated_at = $3 "+
		"WHERE id = $4", userID, db.Flag(assigning), timestamp.Now(), personID); err != nil {
		return nil, err
	}
	return previous, tx.Commit()
}

// assignBatch is the tasks per transaction while a person's tasks change hands. A write transaction holds every
// writer of the database, and 4,000 tasks in one held them for 15 seconds.
const assignBatch = 200

// moveTasks moves the person's tasks from from to to in batches. It stops when the person was mapped to someone
// else meanwhile: the newer pick moves every task from to to its own member.
func moveTasks(ctx context.Context, database *db.Database, workspaceID, actorID, personID id.ID, from, to *id.ID,
	requestID string) error {
	now := timestamp.Now()
	rows, err := database.Pool().QueryContext(ctx,
		"SELECT task_id FROM import_person_tasks WHERE person_id = $1 ORDER BY task_id", personID)
	if err != nil {
		return err
	}
	var taskIDs []id.ID
	for rows.Next() {
		var taskID string
		if err := rows.Scan(&taskID); err != nil {
			rows.Close()
			return err
		}
		if parsed, err := id.Parse(taskID); err == nil {
			taskIDs = append(taskIDs, parsed)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for start := 0; start < len(taskIDs); start += assignBatch {
		batch := taskIDs[start:min(start+assignBatch, len(taskIDs))]
		done, err := moveBatch(ctx, database, workspaceID, actorID, personID, batch, from, to, requestID, now)
		if err != nil {
			return err
		}
		if done {
			break
		}
	}
	return nil
}

// moveBatch moves one batch in its own transaction; done when the person was mapped to someone else.
func moveBatch(ctx context.Context, database *db.Database, workspaceID, actorID, personID id.ID, batch []id.ID,
	from, to *id.ID, requestID string, now timestamp.Millis) (done bool, err error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var current *string
	err = tx.QueryRowContext(ctx, "SELECT user_id FROM import_people WHERE id = $1", personID).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var want *string
	if to != nil {
		value := to.String()
		want = &value
	}
	if (current == nil) != (want == nil) || current != nil && *current != *want {
		return true, nil
	}
	if _, err := hooks.SwapAssigneeInTx(ctx, tx, workspaceID, actorID, batch, from, to, requestID, now); err != nil {
		return false, err
	}
	return false, tx.Commit()
}

// MapJoinedMember runs after a member joined: it maps every unmapped person of the workspace with the member's
// email to them and assigns their tasks, with the member as the actor. It never fails the join.
func MapJoinedMember(ctx context.Context, database *db.Database, membershipID id.ID, requestID string) {
	if err := mapJoinedMember(ctx, database, membershipID, requestID); err != nil {
		slog.Warn("mapping imported people to a new member failed", "error", err,
			"membership_id", membershipID.String())
	}
}

func mapJoinedMember(ctx context.Context, database *db.Database, membershipID id.ID, requestID string) error {
	var workspace, user, email string
	err := database.Pool().QueryRowContext(ctx, "SELECT memberships.workspace_id, memberships.user_id, "+
		"users.normalized_email FROM memberships JOIN users ON users.id = memberships.user_id "+
		"WHERE memberships.id = $1", membershipID).Scan(&workspace, &user, &email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	workspaceID, err1 := id.Parse(workspace)
	userID, err2 := id.Parse(user)
	if err1 != nil || err2 != nil {
		return nil
	}
	rows, err := database.Pool().QueryContext(ctx,
		"SELECT id FROM import_people WHERE workspace_id = $1 AND email = $2 AND user_id IS NULL",
		workspaceID, strings.ToLower(email))
	if err != nil {
		return err
	}
	var people []id.ID
	for rows.Next() {
		var personID string
		if err := rows.Scan(&personID); err != nil {
			rows.Close()
			return err
		}
		if parsed, err := id.Parse(personID); err == nil {
			people = append(people, parsed)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, personID := range people {
		previous, err := mapPerson(ctx, database, workspaceID, personID, &userID, false)
		if err != nil {
			return err
		}
		if err := moveTasks(ctx, database, workspaceID, userID, personID, previous, &userID, requestID); err != nil {
			return err
		}
	}
	return nil
}

// Backfill runs at server start: it reads the people of the imports queued in import_people_backfill (imports made
// before people were kept) from their task descriptions, then dequeues each import. A failure leaves the rest
// queued for the next start.
func Backfill(ctx context.Context, database *db.Database) {
	if err := backfill(ctx, database); err != nil {
		if db.IsTransientLockError(err) {
			slog.Info("imported people backfill postponed to the next start", "error", err)
		} else {
			slog.Warn("imported people backfill failed", "error", err)
		}
	}
}

func backfill(ctx context.Context, database *db.Database) error {
	type queuedImport struct{ importID, source string }
	rows, err := database.Pool().QueryContext(ctx, "SELECT import_id, source FROM import_people_backfill")
	if err != nil {
		return err
	}
	var queued []queuedImport
	for rows.Next() {
		var row queuedImport
		if err := rows.Scan(&row.importID, &row.source); err != nil {
			rows.Close()
			return err
		}
		queued = append(queued, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range queued {
		if source, ok := parseSource(row.source); ok {
			if err := backfillImport(ctx, database, source, row.importID); err != nil {
				return err
			}
		}
		if _, err := database.Pool().ExecContext(ctx,
			"DELETE FROM import_people_backfill WHERE source = $1 AND import_id = $2", row.source, row.importID); err != nil {
			return err
		}
	}
	return nil
}

func backfillImport(ctx context.Context, database *db.Database, source Source, importID string) error {
	imports, items, kind := "asana_imports", "asana_import_items", "task"
	switch source {
	case Linear:
		imports, items, kind = "linear_imports", "linear_import_items", "issue"
	case Trello:
		imports, items, kind = "trello_imports", "trello_import_items", "card"
	}
	query := strings.NewReplacer("{items}", items, "{imports}", imports).Replace(
		"SELECT tasks.id, tasks.workspace_id, tasks.description FROM {items} " +
			"JOIN {imports} ON {imports}.id = {items}.import_id " +
			"JOIN tasks ON tasks.id = {items}.orbit_id AND tasks.workspace_id = {imports}.workspace_id " +
			"WHERE {items}.import_id = $1 AND {items}.kind = $2")
	rows, err := database.Pool().QueryContext(ctx, query, importID, kind)
	if err != nil {
		return err
	}
	type task struct{ id, workspace, description string }
	var tasks []task
	for rows.Next() {
		var t task
		if err := rows.Scan(&t.id, &t.workspace, &t.description); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, t := range tasks {
		taskID, err1 := id.Parse(t.id)
		workspaceID, err2 := id.Parse(t.workspace)
		if err1 != nil || err2 != nil {
			continue
		}
		for _, name := range SourcePeople(source, t.description) {
			if err := Record(ctx, database, workspaceID, source, name, nil, taskID); err != nil {
				return err
			}
		}
	}
	return nil
}
