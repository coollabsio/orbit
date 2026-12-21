package tasks

// Owner: CORE (lead). The store types that the CORE files share: task inputs, changes, outcomes, the
// list filter, and the actors of the sub-issue automation and of relation writes.

import (
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
)

// CreateTask is a new task.
type CreateTask struct {
	ProjectID id.ID
	StatusID  id.ID
	Title     string
	// Markdown; ignored when DescriptionJSON is set.
	Description string
	// BlockNote blocks (the markdown copy is made from them); nil when not sent.
	DescriptionJSON []any
	SourceURL       *string
	Priority        string
	Position        *int64
	AssigneeIDs     []id.ID
	LabelIDs        []id.ID
	DueStartAt      *timestamp.Millis
	DueAt           *timestamp.Millis
	ParentTaskID    *id.ID
	// A milestone of ProjectID.
	MilestoneID *id.ID
	// A cycle of ProjectID.
	CycleID *id.ID
	// Points, at most MaxEstimate.
	Estimate *int64
}

// ImportedTask is what an imported task keeps from the source tool; nil takes Orbit's value.
type ImportedTask struct {
	// Kept when the status is closed.
	CompletedAt *timestamp.Millis
	CreatedAt   *timestamp.Millis
	// CreatedAt when unset.
	UpdatedAt *timestamp.Millis
	// Must be free in the project (ErrConflict otherwise); later tasks are numbered after it.
	Number *int64
	// An active member who is not a guest.
	CreatorID *id.ID
	// The source tool's ID, unique in the workspace (ErrConflict otherwise).
	ExternalID *string
}

// TaskChanges is a task PATCH. A pointer is an optional value; an httpx.Patch is an optional value that may be null
// (Set false: unchanged; Value nil: cleared).
type TaskChanges struct {
	ProjectID *id.ID
	StatusID  *id.ID
	Title     *string
	// A new description as markdown (converted to blocks); at most one of the two is set.
	Description *string
	// A new description as BlockNote blocks (nil: unchanged).
	DescriptionJSON []any
	SourceURL       httpx.Patch[string]
	Priority        *string
	Position        *int64
	// nil: unchanged; non-nil (also empty): replace.
	AssigneeIDs *[]id.ID
	LabelIDs    *[]id.ID
	DueStartAt  httpx.Patch[timestamp.Millis]
	DueAt       httpx.Patch[timestamp.Millis]
	// Value set marks the task as a duplicate of it; Value nil unmarks it.
	DuplicateOfID httpx.Patch[id.ID]
	// Value set makes the task a sub-issue of it; Value nil detaches it.
	ParentTaskID httpx.Patch[id.ID]
	// Value set sets or replaces the series' rule; Value nil stops repeating.
	Recurrence httpx.Patch[RecurrenceRule]
	// A milestone of the task's (new) project, or cleared. Absent on a project move: the target project's
	// milestone of the same name, else none.
	MilestoneID httpx.Patch[id.ID]
	// A cycle of the task's (new) project, or cleared. Absent on a project move: none.
	CycleID  httpx.Patch[id.ID]
	Estimate httpx.Patch[int64]
}

// changesDescription: the PATCH writes the description (see TaskChanges).
func (c *TaskChanges) changesDescription() bool {
	return c.Description != nil || c.DescriptionJSON != nil
}

// TaskUpdate is one task's PATCH with the version the caller saw.
type TaskUpdate struct {
	ID              id.ID
	ExpectedVersion uint64
	Changes         TaskChanges
}

// AutoClosed is a task the sub-issue automation changed in the same request (auto_closed of PATCH and bulk
// responses).
type AutoClosed struct {
	ID       id.ID `json:"id"`
	StatusID id.ID `json:"status_id"`
}

// TaskUpdateOutcome is a create or PATCH result: the task as stored after the request, plus what the automation
// changed.
type TaskUpdateOutcome struct {
	Task       TaskRecord
	AutoClosed []AutoClosed
}

// BulkUpdateOutcome is a bulk result: the updated tasks in request order, plus what the automation changed.
type BulkUpdateOutcome struct {
	Tasks      []TaskRecord
	AutoClosed []AutoClosed
}

// TaskSortKind is the column of TaskSort.
type TaskSortKind int

const (
	SortPosition TaskSortKind = iota
	SortPriority
	SortTitle
	SortCreatedAt
	SortUpdatedAt
	// Undated tasks sort last in both directions.
	SortDueDate
	// Unestimated tasks sort last in both directions.
	SortEstimate
	// A task field's value (taskfilter.PushCustomSortKey); tasks without one sort last in both directions.
	SortCustomField
)

// TaskSort is a task sort; FieldID is the field of SortCustomField.
type TaskSort struct {
	Kind    TaskSortKind
	FieldID id.ID
}

type SortOrder string

const (
	SortAsc  SortOrder = "asc"
	SortDesc SortOrder = "desc"
)

// TaskFilter is a task list query.
type TaskFilter struct {
	// The complete filter: project scope, preset and user conditions (or converted legacy query parameters).
	// Store.Tasks validates it.
	Tree          taskfilter.FilterGroup
	ShowCompleted taskfilter.ShowCompleted
	Sort          TaskSort
	Order         SortOrder
	// Only direct children of this task.
	ParentTaskID *id.ID
	// hidden lists top-level tasks only.
	SubIssues taskfilter.SubIssuesDisplay
	// true: only completed tasks (with a completed_at); false: only open ones.
	Completed *bool
	// Only tasks completed at or after this moment.
	CompletedAfter *timestamp.Millis
}

// automationActor is who and when, for the audit rows the sub-issue automation and recurrence write.
// ServiceAccount is set when an integration made the triggering change; its
// audit rows then carry no user actor.
type automationActor struct {
	WorkspaceID    id.ID
	ActorID        id.ID
	ServiceAccount *ServiceAccount
	RequestID      string
	Now            timestamp.Millis
}

// relationActor is who changed a relation: a member, or GitHub acting through its service account.
type relationActor struct {
	UserID         id.ID
	ServiceAccount *ServiceAccount
}

// RecurrenceRule is a checked rule, as stored, without the anchor and time zone the server adds.
// Weekdays is the WeekdaySet bits (1 << days from Monday).
type RecurrenceRule struct {
	Frequency RecurrenceFrequency
	Interval  uint16
	Weekdays  uint8
	Base      RecurrenceBase
}
