package tasks

// Owner: SOCIAL. Time logged on tasks. An entry belongs to one person: everyone logs,
// edits and deletes their own time, and time.manage covers the time of other members.

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // A bundled tzdb: the zones do not depend on the host.
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// MaxMinutes is the longest single entry: one day.
	MaxMinutes = 24 * 60
	// MaxNoteChars is the longest note, in characters.
	MaxNoteChars = 10_000
)

const timeEntryColumns = "task_time_entries.id, task_time_entries.workspace_id, task_time_entries.task_id, " +
	"tasks.project_id, task_time_entries.user_id, task_time_entries.minutes, task_time_entries.worked_on, " +
	"task_time_entries.note, task_time_entries.billable, task_time_entries.created_by, " +
	"task_time_entries.comment_id, task_time_entries.version, task_time_entries.created_at, " +
	"task_time_entries.updated_at"

type TimeEntryRecord struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	TaskID      id.ID `json:"task_id"`
	ProjectID   id.ID `json:"project_id"`
	// The member who did the work.
	UserID id.ID `json:"user_id"`
	// Whole minutes, 1 to 1440.
	Minutes uint32 `json:"minutes"`
	// The calendar day of the work, YYYY-MM-DD, in the person's timezone.
	WorkedOn string `json:"worked_on"`
	// Markdown; empty when the entry has no note.
	Note     string `json:"note"`
	Billable bool   `json:"billable"`
	// The member who logged the entry.
	CreatedBy id.ID `json:"created_by"`
	// The comment the time was logged with (/spend); nil otherwise or once it is deleted.
	CommentID *id.ID           `json:"comment_id"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
	// Whether the caller may edit and delete this entry.
	CanEdit bool `json:"can_edit"`
}

// TaskTimeEntries is the time logged on a task, oldest day first, with the totals shown on the task.
type TaskTimeEntries struct {
	Items []TimeEntryRecord `json:"items"`
	// Minutes logged on the task itself.
	TotalMinutes int64 `json:"total_minutes"`
	// Minutes logged on its live sub-issues, at every depth, that the caller sees.
	SubIssuesMinutes int64 `json:"sub_issues_minutes"`
}

// NewTimeEntry is a new entry. UserID defaults to the caller, WorkedOn to today in that person's timezone (UTC
// when their profile has none).
type NewTimeEntry struct {
	UserID   *id.ID
	Minutes  uint32
	WorkedOn *string
	Note     string
	Billable bool
}

// TimeEntryChanges are the fields an edit changes; nil keeps the current value.
type TimeEntryChanges struct {
	UserID   *id.ID
	Minutes  *uint32
	WorkedOn *string
	Note     *string
	Billable *bool
}

// checkedEntry is a new entry after its fields were checked.
type checkedEntry struct {
	userID    id.ID
	minutes   uint32
	workedOn  string
	note      string
	billable  bool
	commentID *id.ID
}

// workedOnPattern is the text of a calendar date: a date in extended (YYYY-MM-DD) or basic (YYYYMMDD)
// form, the year optionally as a sign and six digits, then optionally a time and an offset, then annotations.
var workedOnPattern = regexp.MustCompile(`^(?:([+-]\d{6})|(\d{4}))(?:-(\d{2})-(\d{2})|(\d{2})(\d{2}))` +
	`(?:[Tt ](\d{2}(?::\d{2}(?::\d{2})?)?|\d{2}(?:\d{2}(?:\d{2})?)?)(?:[.,]\d{1,9})?` +
	`([Zz]|[+-]\d{2}(?::?\d{2}(?::?\d{2}(?:[.,]\d{1,9})?)?)?)?)?(?:\[[^\]]*\])*$`)

// ParseWorkedOn parses value (trimmed) as a YYYY-MM-DD calendar date. A time may follow, but not a
// Zulu offset (a calendar date is not a UTC instant); a year outside 0000..9999 is Invalid worked_on.
func ParseWorkedOn(value string) (string, error) {
	invalid := Invalid("worked_on")
	parts := workedOnPattern.FindStringSubmatch(strings.TrimSpace(value))
	if parts == nil || strings.EqualFold(parts[8], "z") || !validClock(parts[7]) {
		return "", invalid
	}
	yearText, month, day := parts[2], parts[3], parts[4]
	if month == "" {
		month, day = parts[5], parts[6]
	}
	if yearText == "" {
		// a signed six-digit year: only 0..9999 prints as four digits (-000000 is refused)
		if parts[1] == "-000000" {
			return "", invalid
		}
		year, _ := strconv.Atoi(parts[1][1:])
		if parts[1][0] == '-' && year != 0 || year > 9999 {
			return "", invalid
		}
		yearText = strconv.Itoa(year)
		yearText = strings.Repeat("0", 4-len(yearText)) + yearText
	}
	year, _ := strconv.Atoi(yearText)
	m, _ := strconv.Atoi(month)
	d, _ := strconv.Atoi(day)
	if m < 1 || m > 12 || d < 1 || d > daysInMonth(year, m) {
		return "", invalid
	}
	return yearText + "-" + month + "-" + day, nil
}

// validClock: hour 0-23, minute 0-59, second 0-60 (a leap second), in either form ("" has no time).
func validClock(clock string) bool {
	digits := strings.ReplaceAll(clock, ":", "")
	for i, limit := range []int{23, 59, 60} {
		if len(digits) < 2*i+2 {
			break
		}
		if value, _ := strconv.Atoi(digits[2*i : 2*i+2]); value > limit {
			return false
		}
	}
	return true
}

func daysInMonth(year, month int) int {
	return time.Date(2000+year%400, time.Month(month)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func checkMinutes(minutes uint32) (uint32, error) {
	if minutes < 1 || minutes > MaxMinutes {
		return 0, Invalid("minutes")
	}
	return minutes, nil
}

func checkNote(note string) (string, error) {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) > MaxNoteChars {
		return "", Invalid("note")
	}
	return note, nil
}

// TimeEntries is every entry of a task the caller sees, with the task's and its sub-issues' totals.
func (s *Store) TimeEntries(ctx context.Context, workspaceID, taskID, actorID id.ID) (TaskTimeEntries, error) {
	actor, err := access.Require(ctx, s.db.Pool(), workspaceID, actorID)
	if err != nil {
		return TaskTimeEntries{}, err
	}
	if err := s.requireVisibleTask(ctx, workspaceID, taskID, actorID); err != nil {
		return TaskTimeEntries{}, err
	}
	rows, err := s.db.Pool().QueryContext(ctx, "SELECT "+timeEntryColumns+" FROM task_time_entries "+
		"JOIN tasks ON tasks.id = task_time_entries.task_id "+
		"WHERE task_time_entries.workspace_id = $1 AND task_time_entries.task_id = $2 "+
		"ORDER BY task_time_entries.worked_on, task_time_entries.created_at, task_time_entries.id", workspaceID, taskID)
	if err != nil {
		return TaskTimeEntries{}, err
	}
	defer rows.Close()
	result := TaskTimeEntries{Items: []TimeEntryRecord{}}
	for rows.Next() {
		entry, err := scanTimeEntry(rows.Scan, actor)
		if err != nil {
			return TaskTimeEntries{}, err
		}
		result.Items = append(result.Items, entry)
		result.TotalMinutes += int64(entry.Minutes)
	}
	if err := rows.Err(); err != nil {
		return TaskTimeEntries{}, err
	}
	query := db.NewSqlBuilder("WITH RECURSIVE sub(id) AS (SELECT id FROM tasks WHERE parent_task_id = ")
	query.PushBind(taskID).Push(" AND workspace_id = ").PushBind(workspaceID).
		Push(" AND deleted_at IS NULL UNION SELECT tasks.id FROM tasks JOIN sub ON tasks.parent_task_id = sub.id " +
			"WHERE tasks.deleted_at IS NULL) " +
			"SELECT CAST(COALESCE(SUM(task_time_entries.minutes), 0) AS BIGINT) AS minutes FROM task_time_entries " +
			"JOIN tasks ON tasks.id = task_time_entries.task_id " +
			"WHERE task_time_entries.task_id IN (SELECT id FROM sub) AND ").
		Push(access.ScopeOf(actor).Project("tasks.project_id"))
	if granted, ok := s.grantedProjects(); ok {
		query.Push(" AND tasks.project_id IN ('', ")
		ids := query.Separated(", ")
		for _, projectID := range granted {
			ids.PushBind(projectID)
		}
		ids.PushUnseparated(")")
	}
	if err := s.db.Pool().QueryRowContext(ctx, query.SQL(), query.Args()...).Scan(&result.SubIssuesMinutes); err != nil {
		return TaskTimeEntries{}, err
	}
	return result, nil
}

// TimeEntry is one entry, when the caller sees its task.
func (s *Store) TimeEntry(ctx context.Context, workspaceID, entryID, actorID id.ID) (TimeEntryRecord, error) {
	tx, err := s.db.Pool().BeginTx(ctx, nil)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	defer tx.Rollback()
	entry, _, err := s.entryInTx(ctx, tx, workspaceID, entryID, actorID)
	return entry, err
}

// CreateTimeEntry logs time on a task.
func (s *Store) CreateTimeEntry(ctx context.Context, workspaceID, taskID, actorID id.ID, entry NewTimeEntry,
	requestID string, now timestamp.Millis) (TimeEntryRecord, error) {
	minutes, err := checkMinutes(entry.Minutes)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	note, err := checkNote(entry.Note)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	userID := actorID
	if entry.UserID != nil {
		userID = *entry.UserID
	}
	workedOn, err := s.workedOn(ctx, entry.WorkedOn, userID, now)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TimeEntryRecord{}, err
	}
	defer tx.Rollback()
	record, err := s.insertEntryInTx(ctx, tx, workspaceID, taskID, actorID, checkedEntry{userID: userID,
		minutes: minutes, workedOn: workedOn, note: note, billable: entry.Billable}, requestID, now)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	return record, tx.Commit()
}

// CreateCommentWithTime writes a comment and the time it logs (/spend in the composer) in one transaction. The
// entry is the caller's, and its note is a copy of the comment's markdown.
func (s *Store) CreateCommentWithTime(ctx context.Context, workspaceID, taskID, actorID id.ID, parentID *id.ID,
	content CommentContent, minutes uint32, workedOn *string, requestID string,
	now timestamp.Millis) (CommentRecord, TimeEntryRecord, error) {
	minutes, err := checkMinutes(minutes)
	if err != nil {
		return CommentRecord{}, TimeEntryRecord{}, err
	}
	day, err := s.workedOn(ctx, workedOn, actorID, now)
	if err != nil {
		return CommentRecord{}, TimeEntryRecord{}, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return CommentRecord{}, TimeEntryRecord{}, err
	}
	defer tx.Rollback()
	comment, err := s.insertCommentInTx(ctx, tx, workspaceID, taskID, actorID, parentID, content, ImportedComment{},
		requestID, now)
	if err != nil {
		return CommentRecord{}, TimeEntryRecord{}, err
	}
	note := strings.TrimSpace(comment.Body)
	if utf8.RuneCountInString(note) > MaxNoteChars {
		note = string([]rune(note)[:MaxNoteChars])
	}
	entry, err := s.insertEntryInTx(ctx, tx, workspaceID, taskID, actorID, checkedEntry{userID: actorID,
		minutes: minutes, workedOn: day, note: note, commentID: &comment.ID}, requestID, now)
	if err != nil {
		return CommentRecord{}, TimeEntryRecord{}, err
	}
	return comment, entry, tx.Commit()
}

// workedOn is the day given, else today for userID.
func (s *Store) workedOn(ctx context.Context, value *string, userID id.ID, now timestamp.Millis) (string, error) {
	if value != nil {
		return ParseWorkedOn(*value)
	}
	return s.todayOf(ctx, userID, now)
}

// insertEntryInTx checks that the actor may log entry on the live task of a project with time tracking on, then
// writes it with its audit event (insert_entry_in_tx).
func (s *Store) insertEntryInTx(ctx context.Context, tx *sql.Tx, workspaceID, taskID, actorID id.ID, entry checkedEntry,
	requestID string, now timestamp.Millis) (TimeEntryRecord, error) {
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	var projectText string
	if err := tx.QueryRowContext(ctx, "SELECT project_id FROM tasks WHERE id = $1 AND workspace_id = $2",
		taskID, workspaceID).Scan(&projectText); err != nil {
		return TimeEntryRecord{}, err
	}
	projectID, err := parseStoredID(projectText)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	if err := s.requireGrantedProject(projectID); err != nil {
		return TimeEntryRecord{}, err
	}
	on, err := timeTrackingOn(ctx, tx, projectID)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	if !on {
		return TimeEntryRecord{}, Refused(TimeTrackingOff)
	}
	if !actor.CanManageTimeOf(projectID, entry.userID) {
		return TimeEntryRecord{}, ErrForbidden
	}
	if err := validateMember(ctx, tx, workspaceID, entry.userID, "user_id"); err != nil {
		return TimeEntryRecord{}, err
	}
	entryID := id.New()
	if _, err := tx.ExecContext(ctx, "INSERT INTO task_time_entries (id, workspace_id, task_id, user_id, minutes, "+
		"worked_on, note, billable, created_by, comment_id, version, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11, $11)",
		entryID, workspaceID, taskID, entry.userID, int64(entry.minutes), entry.workedOn, entry.note,
		boolFlag(entry.billable), actorID, entry.commentID, now); err != nil {
		return TimeEntryRecord{}, err
	}
	record := TimeEntryRecord{ID: entryID, WorkspaceID: workspaceID, TaskID: taskID, ProjectID: projectID,
		UserID: entry.userID, Minutes: entry.minutes, WorkedOn: entry.workedOn, Note: entry.note,
		Billable: entry.billable, CreatedBy: actorID, CommentID: entry.commentID, CreatedAt: now, UpdatedAt: now,
		CanEdit: true}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "time_entry.created", "time_entry", entryID, requestID,
		timeEntryAudit(record), now); err != nil {
		return TimeEntryRecord{}, err
	}
	return record, nil
}

// UpdateTimeEntry changes an entry. expectedVersion, when given, must be the entry's version.
func (s *Store) UpdateTimeEntry(ctx context.Context, workspaceID, entryID, actorID id.ID, changes TimeEntryChanges,
	expectedVersion *uint64, requestID string, now timestamp.Millis) (TimeEntryRecord, error) {
	var (
		minutes        *uint32
		workedOn, note *string
	)
	if changes.Minutes != nil {
		checked, err := checkMinutes(*changes.Minutes)
		if err != nil {
			return TimeEntryRecord{}, err
		}
		minutes = &checked
	}
	if changes.WorkedOn != nil {
		day, err := ParseWorkedOn(*changes.WorkedOn)
		if err != nil {
			return TimeEntryRecord{}, err
		}
		workedOn = &day
	}
	if changes.Note != nil {
		checked, err := checkNote(*changes.Note)
		if err != nil {
			return TimeEntryRecord{}, err
		}
		note = &checked
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return TimeEntryRecord{}, err
	}
	defer tx.Rollback()
	current, actor, err := s.entryInTx(ctx, tx, workspaceID, entryID, actorID)
	if err != nil {
		return TimeEntryRecord{}, err
	}
	if !current.CanEdit {
		return TimeEntryRecord{}, ErrForbidden
	}
	if expectedVersion != nil {
		if err := checkVersion(*expectedVersion, current.Version, current); err != nil {
			return TimeEntryRecord{}, err
		}
	}
	if changes.UserID != nil && *changes.UserID != current.UserID {
		if !actor.CanManageTimeOf(current.ProjectID, *changes.UserID) {
			return TimeEntryRecord{}, ErrForbidden
		}
		if err := validateMember(ctx, tx, workspaceID, *changes.UserID, "user_id"); err != nil {
			return TimeEntryRecord{}, err
		}
	}
	record := current
	if changes.UserID != nil {
		record.UserID = *changes.UserID
	}
	if minutes != nil {
		record.Minutes = *minutes
	}
	if workedOn != nil {
		record.WorkedOn = *workedOn
	}
	if note != nil {
		record.Note = *note
	}
	if changes.Billable != nil {
		record.Billable = *changes.Billable
	}
	record.Version = current.Version + 1
	record.UpdatedAt = now
	record.CanEdit = actor.CanManageTimeOf(current.ProjectID, record.UserID)
	result, err := tx.ExecContext(ctx, "UPDATE task_time_entries SET user_id = $1, minutes = $2, worked_on = $3, "+
		"note = $4, billable = $5, version = version + 1, updated_at = $6 WHERE id = $7 AND workspace_id = $8 AND version = $9",
		record.UserID, int64(record.Minutes), record.WorkedOn, record.Note, boolFlag(record.Billable), now, entryID,
		workspaceID, int64(current.Version))
	if err != nil {
		return TimeEntryRecord{}, err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return TimeEntryRecord{}, errors.Join(ErrConflict, err)
	}
	metadata := timeEntryAudit(record)
	metadata["previous"] = map[string]any{"user_id": current.UserID, "minutes": current.Minutes,
		"worked_on": current.WorkedOn, "billable": current.Billable}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "time_entry.updated", "time_entry", entryID, requestID,
		metadata, now); err != nil {
		return TimeEntryRecord{}, err
	}
	return record, tx.Commit()
}

// DeleteTimeEntry removes an entry.
func (s *Store) DeleteTimeEntry(ctx context.Context, workspaceID, entryID, actorID id.ID, requestID string,
	now timestamp.Millis) error {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, _, err := s.entryInTx(ctx, tx, workspaceID, entryID, actorID)
	if err != nil {
		return err
	}
	if !current.CanEdit {
		return ErrForbidden
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM task_time_entries WHERE id = $1 AND workspace_id = $2",
		entryID, workspaceID); err != nil {
		return err
	}
	if err := s.recordWrite(ctx, tx, workspaceID, actorID, "time_entry.deleted", "time_entry", entryID, requestID,
		timeEntryAudit(current), now); err != nil {
		return err
	}
	return tx.Commit()
}

// todayOf is the calendar day now falls on in the timezone of userID's profile, else in UTC (today_of).
func (s *Store) todayOf(ctx context.Context, userID id.ID, now timestamp.Millis) (string, error) {
	var zone *string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT timezone FROM users WHERE id = $1", userID).Scan(&zone)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	location := time.UTC
	if zone != nil && *zone != "" && *zone != "Local" {
		if loaded, err := time.LoadLocation(*zone); err == nil {
			location = loaded
		}
	}
	return time.UnixMilli(now.Int64()).In(location).Format("2006-01-02"), nil
}

// entryInTx is the entry and the acting member, when the caller sees the entry's live task (entry_in_tx).
func (s *Store) entryInTx(ctx context.Context, tx *sql.Tx, workspaceID, entryID, actorID id.ID) (TimeEntryRecord, *policy.Actor, error) {
	var columns entryColumns
	err := tx.QueryRowContext(ctx, "SELECT "+timeEntryColumns+" FROM task_time_entries "+
		"JOIN tasks ON tasks.id = task_time_entries.task_id "+
		"WHERE task_time_entries.id = $1 AND task_time_entries.workspace_id = $2", entryID, workspaceID).
		Scan(columns.dest()...)
	if err != nil {
		return TimeEntryRecord{}, nil, noRows(err)
	}
	taskID, err := parseStoredID(columns.task)
	if err != nil {
		return TimeEntryRecord{}, nil, err
	}
	actor, err := access.RequireTask(ctx, tx, workspaceID, taskID, actorID)
	if err != nil {
		return TimeEntryRecord{}, nil, err
	}
	entry, err := columns.entry(actor)
	if err != nil {
		return TimeEntryRecord{}, nil, err
	}
	if err := s.requireGrantedProject(entry.ProjectID); err != nil {
		return TimeEntryRecord{}, nil, err
	}
	return entry, actor, nil
}

// timeEntryAudit is the audit metadata of an entry: what was logged, never the note (it can be long; the audit row
// caps at 2 KB).
func timeEntryAudit(entry TimeEntryRecord) map[string]any {
	return map[string]any{"task_id": entry.TaskID, "project_id": entry.ProjectID, "user_id": entry.UserID,
		"minutes": entry.Minutes, "worked_on": entry.WorkedOn, "billable": entry.Billable}
}

// entryColumns is a row of timeEntryColumns.
type entryColumns struct {
	id, workspace, task, project, user, createdBy string
	minutes, billable, version, createdAt         int64
	updatedAt                                     int64
	workedOn, note                                string
	comment                                       *string
}

func (c *entryColumns) dest() []any {
	return []any{&c.id, &c.workspace, &c.task, &c.project, &c.user, &c.minutes, &c.workedOn, &c.note, &c.billable,
		&c.createdBy, &c.comment, &c.version, &c.createdAt, &c.updatedAt}
}

// entry is entry_from_row.
func (c *entryColumns) entry(actor *policy.Actor) (TimeEntryRecord, error) {
	var (
		e   TimeEntryRecord
		err error
	)
	for _, field := range []struct {
		text string
		dst  *id.ID
	}{{c.project, &e.ProjectID}, {c.user, &e.UserID}, {c.id, &e.ID}, {c.workspace, &e.WorkspaceID},
		{c.task, &e.TaskID}, {c.createdBy, &e.CreatedBy}} {
		if *field.dst, err = parseStoredID(field.text); err != nil {
			return TimeEntryRecord{}, err
		}
	}
	if c.minutes < 0 || c.minutes > int64(^uint32(0)) || c.version < 0 {
		return TimeEntryRecord{}, ErrConflict
	}
	e.Minutes = uint32(c.minutes)
	e.WorkedOn, e.Note, e.Billable = c.workedOn, c.note, c.billable != 0
	if e.CommentID, err = socialOptionalID(c.comment); err != nil {
		return TimeEntryRecord{}, err
	}
	e.Version = uint64(c.version)
	e.CreatedAt, e.UpdatedAt = timestamp.Millis(c.createdAt), timestamp.Millis(c.updatedAt)
	e.CanEdit = actor.CanManageTimeOf(e.ProjectID, e.UserID)
	return e, nil
}

func scanTimeEntry(scan func(dest ...any) error, actor *policy.Actor) (TimeEntryRecord, error) {
	var columns entryColumns
	if err := scan(columns.dest()...); err != nil {
		return TimeEntryRecord{}, err
	}
	return columns.entry(actor)
}
