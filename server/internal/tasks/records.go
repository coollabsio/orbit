package tasks

import (
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The API records of tasks. Field order is the field order of the JSON clients read; a pointer
// without omitempty is an Option that encodes as null. Never give a record a MarshalJSON method: TrashedTask and
// TrashedProject embed them to flatten them, and a promoted MarshalJSON would replace the whole object.

// TaskTrashEmptied is the result of emptying the tasks trash.
type TaskTrashEmptied struct {
	// Tasks deleted forever, also those of the purged projects.
	PurgedTasks    uint64 `json:"purged_tasks"`
	PurgedProjects uint64 `json:"purged_projects"`
}

// TrashedTask is a task in the trash (or in a trashed project), with its status and labels and who moved it there
// (flattened into the task).
type TrashedTask struct {
	TaskRecord
	Status StatusRecord  `json:"status"`
	Labels []LabelRecord `json:"labels"`
	// The user who moved the task to the trash, from the audit log; null for an API service account or when the
	// audit row is gone.
	DeletedBy *id.ID `json:"deleted_by"`
}

// TrashedProject is a project in the trash, with its statuses and who moved it there.
type TrashedProject struct {
	ProjectRecord
	Statuses  []StatusRecord `json:"statuses"`
	DeletedBy *id.ID         `json:"deleted_by"`
}

type ProjectRecord struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	Name        string `json:"name"`
	Key         string `json:"key"`
	Color       string `json:"color"`
	// Close a task automatically when all its sub-issues are done (rule A).
	AutoCloseParent bool `json:"auto_close_parent"`
	// Close open sub-issues when their parent closes (rule B).
	AutoCloseSubIssues bool `json:"auto_close_sub_issues"`
	Private            bool `json:"private"`
	// The project's own icon image, when it has one (ProjectIconURL).
	IconURL   *string           `json:"icon_url"`
	Version   uint64            `json:"version"`
	DeletedAt *timestamp.Millis `json:"deleted_at"`
	CreatedAt timestamp.Millis  `json:"created_at"`
	UpdatedAt timestamp.Millis  `json:"updated_at"`
}

type StatusRecord struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	ProjectID   id.ID  `json:"project_id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Color       string `json:"color"`
	Category    string `json:"category"`
	Position    int64  `json:"position"`
	Version     uint64 `json:"version"`
}

type LabelRecord struct {
	ID          id.ID  `json:"id"`
	WorkspaceID id.ID  `json:"workspace_id"`
	ProjectID   id.ID  `json:"project_id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Version     uint64 `json:"version"`
}

type TaskRecord struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	ProjectID   id.ID `json:"project_id"`
	StatusID    id.ID `json:"status_id"`
	// Per-project sequence number: the identifier is `{project key}-{number}`.
	Number int64  `json:"number"`
	Title  string `json:"title"`
	// Markdown copy of DescriptionJSON.
	Description string `json:"description"`
	// BlockNote blocks (JSON values as doc.Parse reads them); nil (null) before rich text and in task lists. An
	// empty description is a non-nil empty slice ([]).
	DescriptionJSON []any `json:"description_json"`
	// Epoch of the description's co-editing document.
	CollabEpoch string  `json:"collab_epoch"`
	SourceURL   *string `json:"source_url"`
	Priority    string  `json:"priority"`
	Position    int64   `json:"position"`
	CreatorID   *id.ID  `json:"creator_id"`
	// Only the token API shows CompletedAt and ExternalID.
	CompletedAt               *timestamp.Millis `json:"-"`
	ExternalID                *string           `json:"-"`
	CreatorServiceAccountID   *id.ID            `json:"creator_service_account_id"`
	CreatorServiceAccountName *string           `json:"creator_service_account_name"`
	AssigneeIDs               []id.ID           `json:"assignee_ids"`
	LabelIDs                  []id.ID           `json:"label_ids"`
	DueStartAt                *timestamp.Millis `json:"due_start_at"`
	DueAt                     *timestamp.Millis `json:"due_at"`
	Recurrence                *TaskRecurrence   `json:"recurrence"`
	MilestoneID               *id.ID            `json:"milestone_id"`
	CycleID                   *id.ID            `json:"cycle_id"`
	Estimate                  *int64            `json:"estimate"`
	Version                   uint64            `json:"version"`
	DeletedAt                 *timestamp.Millis `json:"deleted_at"`
	CreatedAt                 timestamp.Millis  `json:"created_at"`
	UpdatedAt                 timestamp.Millis  `json:"updated_at"`
	// The task this one duplicates; null when it is not a duplicate or its target is in the trash.
	DuplicateOf *TaskRef `json:"duplicate_of"`
	// True while at least one live open task blocks it.
	Blocked      bool     `json:"blocked"`
	ParentTaskID *id.ID   `json:"parent_task_id"`
	Parent       *TaskRef `json:"parent"`
	// Direct live children, and those of them in a completed, cancelled or duplicate status.
	SubIssueCount       int64            `json:"sub_issue_count"`
	SubIssueClosedCount int64            `json:"sub_issue_closed_count"`
	FieldValues         []TaskFieldValue `json:"field_values"`
	// GET /tasks/{id} only: visible ancestors, root first (left out when nil).
	Ancestors *[]TaskRef `json:"ancestors,omitempty"`
	// Task trash only: descendants trashed together with this task (left out when nil).
	TrashedDescendantCount *int64 `json:"trashed_descendant_count,omitempty"`
}

// TaskRef is a task reference small enough to embed.
type TaskRef struct {
	ID         id.ID  `json:"id"`
	ProjectID  id.ID  `json:"project_id"`
	ProjectKey string `json:"project_key"`
	Number     int64  `json:"number"`
	Title      string `json:"title"`
}

// RecurrenceFrequency and RecurrenceBase are the snake_case enums of a recurrence rule.
type RecurrenceFrequency string

const (
	FrequencyDaily   RecurrenceFrequency = "daily"
	FrequencyWeekly  RecurrenceFrequency = "weekly"
	FrequencyMonthly RecurrenceFrequency = "monthly"
	FrequencyYearly  RecurrenceFrequency = "yearly"
)

type RecurrenceBase string

const (
	// BaseDue: a fixed calendar counted from the due date (missed dates are skipped).
	BaseDue RecurrenceBase = "due"
	// BaseCompletion: the next due date is interval units after the day the task was completed.
	BaseCompletion RecurrenceBase = "completion"
)

// RecurrenceWeekday is mon … sun.
type RecurrenceWeekday string

// Weekdays lists the weekdays Monday first; the index is the bit of the stored weekday set
// (task_recurrences.weekdays, WeekdaySet: 1 << days from Monday).
var Weekdays = [7]RecurrenceWeekday{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

// TaskRecurrence is how a task repeats, as clients read and write it.
type TaskRecurrence struct {
	Frequency RecurrenceFrequency `json:"frequency"`
	// Every Interval days, weeks, months or years (1 to 365).
	Interval uint16 `json:"interval"`
	// Weekly rules from the due date only; never nil when read from the database.
	Weekdays []RecurrenceWeekday `json:"weekdays"`
	Base     RecurrenceBase      `json:"base"`
}

type CommentRecord struct {
	ID          id.ID `json:"id"`
	WorkspaceID id.ID `json:"workspace_id"`
	TaskID      id.ID `json:"task_id"`
	// The member the comment was written as (for a service account's comment: the member the write was
	// checked as).
	AuthorID                 id.ID   `json:"author_id"`
	AuthorServiceAccountID   *id.ID  `json:"author_service_account_id"`
	AuthorServiceAccountName *string `json:"author_service_account_name"`
	ParentID                 *id.ID  `json:"parent_id"`
	// Only the token API shows ExternalID.
	ExternalID *string `json:"-"`
	// Markdown copy of BodyJSON.
	Body string `json:"body"`
	// BlockNote blocks; nil (null) for a comment written before rich text.
	BodyJSON  []any            `json:"body_json"`
	CanEdit   bool             `json:"can_edit"`
	CanDelete bool             `json:"can_delete"`
	Version   uint64           `json:"version"`
	CreatedAt timestamp.Millis `json:"created_at"`
	UpdatedAt timestamp.Millis `json:"updated_at"`
}

type NotificationRecord struct {
	ID              id.ID `json:"id"`
	WorkspaceID     id.ID `json:"workspace_id"`
	RecipientUserID id.ID `json:"recipient_user_id"`
	ActorUserID     id.ID `json:"actor_user_id"`
	// task_assigned, comment_mentioned, description_mentioned, page_comment_mentioned, page_mentioned,
	// chat_mentioned, import_finished, chat_reported, github_review_requested, github_review, github_merged, or
	// drive_shared (a Drive item shared with the recipient, or a shared drive they were added to).
	Kind               string  `json:"kind"`
	TaskID             *id.ID  `json:"task_id"`
	CommentID          *id.ID  `json:"comment_id"`
	PageID             *id.ID  `json:"page_id"`
	PageThreadID       *id.ID  `json:"page_thread_id"`
	PageCommentID      *id.ID  `json:"page_comment_id"`
	PageBlockID        *string `json:"page_block_id"`
	ChatConversationID *id.ID  `json:"chat_conversation_id"`
	ChatMessageID      *id.ID  `json:"chat_message_id"`
	ImportSource       *string `json:"import_source"`
	ImportID           *id.ID  `json:"import_id"`
	ImportStatus       *string `json:"import_status"`
	GithubRepository   *string `json:"github_repository"`
	GithubPullNumber   *int64  `json:"github_pull_number"`
	GithubActorLogin   *string `json:"github_actor_login"`
	GithubReviewState  *string `json:"github_review_state"`
	ChatReportID       *id.ID  `json:"chat_report_id"`
	// The item of a drive_shared notification for an item shared with the recipient.
	DriveItemID *id.ID `json:"drive_item_id"`
	// The shared drive of a drive_shared notification for a drive the recipient was added to.
	DriveID *id.ID `json:"drive_id"`
	// The name of the item of a drive_shared notification.
	DriveItemName *string `json:"drive_item_name"`
	// file or folder: the kind of the item of a drive_shared notification.
	DriveItemKind *string `json:"drive_item_kind"`
	// The name of the shared drive of a drive_shared notification for a drive the recipient was added to.
	DriveName          *string           `json:"drive_name"`
	TaskStatusName     *string           `json:"task_status_name"`
	TaskStatusColor    *string           `json:"task_status_color"`
	TaskStatusCategory *string           `json:"task_status_category"`
	ReadAt             *timestamp.Millis `json:"read_at"`
	CreatedAt          timestamp.Millis  `json:"created_at"`
}

// GithubLink is a GitHub issue or pull request linked to a task.
type GithubLink struct {
	// issue or pull_request.
	Kind  string `json:"kind"`
	Title string `json:"title"`
	URL   string `json:"url"`
	State string `json:"state"`
	// true for a synced issue or its pull request; false for a pull request that only names the task.
	Source bool `json:"source"`
}

// Page is one page of a cursor-paged list. Items is never nil (an empty page encodes as []).
type Page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}
