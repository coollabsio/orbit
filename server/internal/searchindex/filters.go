package searchindex

import (
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// DayMS is one day in milliseconds.
const DayMS int64 = 24 * 60 * 60 * 1000

// Source is a source of ⌘K that filters apply to; the others (conversations, projects, pull requests,
// people) are SourceOther and take no filter.
type Source int

const (
	SourceTasks Source = iota
	SourceTaskComments
	SourcePages
	SourcePageComments
	SourceMessages
	SourceMail
	SourceOther
)

// TextSources are the sources with a full-text index.
var TextSources = []Source{SourceTasks, SourceTaskComments, SourcePages, SourcePageComments, SourceMessages,
	SourceMail}

// TaskState is `is:` of a task.
type TaskState int

const (
	// TaskOpen: not started or started.
	TaskOpen TaskState = iota + 1
	// TaskDone: completed.
	TaskDone
	// TaskClosed: completed, cancelled or a duplicate.
	TaskClosed
)

// Due is `due:` of a task.
type Due int

const (
	// DueOverdue: due before now and still open.
	DueOverdue Due = iota + 1
	// DueToday: due today (the caller's day).
	DueToday
	// DueWeek: due in the next seven days, from the start of today.
	DueWeek
)

// MailFilter holds mail's operators for the mail source.
type MailFilter struct {
	From, To, Subject, Label *string
	// Folder is a mail folder name (inbox, archive, spam, trash).
	Folder                         *string
	Unread, Starred, HasAttachment bool
	Before, After                  *int64
}

// Filters are the filters of a query, resolved in the caller's workspace. A nil field is not in the query.
type Filters struct {
	// Authors is `from:`: the members it names (name or email; me). Empty when it names nobody.
	Authors []id.ID
	// Assignees is `assignee:` (and is:mine).
	Assignees []id.ID
	// Conversations is `in:`: channels and DMs by name.
	Conversations []id.ID
	// Projects is `in:` or `project:`: projects by key or name.
	Projects []id.ID
	// Status is `status:`: a status name, lower case.
	Status *string
	State  TaskState
	Due    Due
	// Label is `label:`, lower case.
	Label *string
	// HasFile is `has:file`.
	HasFile bool
	// Before is `before:`: the start of that day (the caller's), in ms.
	Before *int64
	// After is `after:`: the start of that day, in ms (inclusive).
	After *int64
	// Today is the start of the caller's today, in ms (for due:).
	Today int64
	// Now is the time of the search, in ms.
	Now  int64
	Mail MailFilter
	// Grant is an API token's approved projects: tasks and comments of these only (not a filter of the query,
	// so it does not count in IsEmpty). Nil: every project the member sees.
	Grant []id.ID
	// leftOut are the sources that cannot apply every filter of the query.
	leftOut map[Source]bool
}

// Set reports whether ids is set (a nil slice is "not in the query"; an empty one names nothing).
func set(ids []id.ID) bool { return ids != nil }

// IsEmpty: no filter at all.
func (f *Filters) IsEmpty() bool {
	return len(f.leftOut) == 0 && !set(f.Authors) && !set(f.Assignees) && !set(f.Conversations) &&
		!set(f.Projects) && f.Status == nil && f.State == 0 && f.Due == 0 && f.Label == nil && !f.HasFile &&
		f.Before == nil && f.After == nil
}

// AppliesTo says whether source can apply every filter of the query.
func (f *Filters) AppliesTo(source Source) bool { return !f.leftOut[source] }

// LeaveOutBut leaves out each source but those in keep (the ones that apply a filter): filters only narrow.
func (f *Filters) LeaveOutBut(keep ...Source) {
	if f.leftOut == nil {
		f.leftOut = map[Source]bool{}
	}
	for _, source := range append(append([]Source{}, TextSources...), SourceOther) {
		kept := false
		for _, k := range keep {
			kept = kept || k == source
		}
		if !kept {
			f.leftOut[source] = true
		}
	}
}

// Columns says where a source's query keeps the values its filters compare (SQL expressions); "" where the
// source has no such value.
type Columns struct {
	Author       string
	Conversation string
	Project      string
	// Created is the time before: and after: compare.
	Created string
	// Message is a chat message id (has:file).
	Message string
	// Task is a task id (assignee:, status:, is:, due:, label:).
	Task string
}

// Push appends the conditions of columns for the filters a source applies, each starting with " AND ".
func (f *Filters) Push(sql *db.SqlBuilder, columns Columns) {
	if f.Grant != nil && columns.Project != "" {
		pushIn(sql, columns.Project, f.Grant)
	}
	if set(f.Authors) && columns.Author != "" {
		pushIn(sql, columns.Author, f.Authors)
	}
	if set(f.Conversations) && columns.Conversation != "" {
		pushIn(sql, columns.Conversation, f.Conversations)
	}
	if set(f.Projects) && columns.Project != "" {
		pushIn(sql, columns.Project, f.Projects)
	}
	if columns.Created != "" {
		if f.After != nil {
			sql.Push(" AND " + columns.Created + " >= ").PushBind(*f.After)
		}
		if f.Before != nil {
			sql.Push(" AND " + columns.Created + " < ").PushBind(*f.Before)
		}
	}
	if f.HasFile && columns.Message != "" {
		sql.Push(" AND EXISTS (SELECT 1 FROM chat_message_files WHERE chat_message_files.message_id = " +
			columns.Message + ")")
	}
	task := columns.Task
	if task == "" {
		return
	}
	if set(f.Assignees) && len(f.Assignees) == 0 {
		// is:mine with an assignee: that names someone else: no task matches (and `IN ()` is not SQL)
		sql.Push(" AND 1 = 0")
	} else if set(f.Assignees) {
		sql.Push(" AND EXISTS (SELECT 1 FROM task_assignees AS filter_assignee WHERE filter_assignee.task_id = " +
			task + " AND filter_assignee.user_id IN (")
		pushIDs(sql, f.Assignees)
		sql.Push("))")
	}
	category := "(SELECT filter_status.category FROM tasks AS filter_task " +
		"JOIN task_statuses AS filter_status ON filter_status.id = filter_task.status_id " +
		"WHERE filter_task.id = " + task + ")"
	if f.Status != nil {
		sql.Push(" AND EXISTS (SELECT 1 FROM tasks AS filter_task " +
			"JOIN task_statuses AS filter_status ON filter_status.id = filter_task.status_id " +
			"WHERE filter_task.id = " + task + " AND lower(filter_status.name) = ").PushBind(*f.Status).Push(")")
	}
	switch f.State {
	case TaskOpen:
		sql.Push(" AND " + category + " IN ('unstarted', 'started')")
	case TaskDone:
		sql.Push(" AND " + category + " = 'completed'")
	case TaskClosed:
		sql.Push(" AND " + category + " IN ('completed', 'cancelled', 'duplicate')")
	}
	if f.Due != 0 {
		dueAt := "(SELECT due_task.due_at FROM tasks AS due_task WHERE due_task.id = " + task + ")"
		switch f.Due {
		case DueOverdue:
			sql.Push(" AND " + dueAt + " < ").PushBind(f.Now).
				Push(" AND " + category + " IN ('unstarted', 'started')")
		case DueToday:
			sql.Push(" AND " + dueAt + " >= ").PushBind(f.Today).Push(" AND " + dueAt + " < ").
				PushBind(f.Today + DayMS)
		case DueWeek:
			sql.Push(" AND " + dueAt + " >= ").PushBind(f.Today).Push(" AND " + dueAt + " < ").
				PushBind(f.Today + 7*DayMS)
		}
	}
	if f.Label != nil {
		sql.Push(" AND EXISTS (SELECT 1 FROM task_labels AS filter_label_link " +
			"JOIN labels AS filter_label ON filter_label.id = filter_label_link.label_id " +
			"WHERE filter_label_link.task_id = " + task + " AND lower(filter_label.name) = ").
			PushBind(*f.Label).Push(")")
	}
}

func pushIn(sql *db.SqlBuilder, column string, ids []id.ID) {
	if len(ids) == 0 {
		sql.Push(" AND 1 = 0")
		return
	}
	sql.Push(" AND " + column + " IN (")
	pushIDs(sql, ids)
	sql.Push(")")
}

func pushIDs(sql *db.SqlBuilder, ids []id.ID) {
	list := sql.Separated(", ")
	for _, value := range ids {
		list.PushBind(value.String())
	}
}

// Intersect is what two filters of one key both name; previous nil is the first.
func Intersect(previous, ids []id.ID) []id.ID {
	if previous == nil {
		if ids == nil {
			return []id.ID{}
		}
		return ids
	}
	out := []id.ID{}
	for _, value := range previous {
		for _, other := range ids {
			if value == other {
				out = append(out, value)
				break
			}
		}
	}
	return out
}
