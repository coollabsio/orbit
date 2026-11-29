use orbit_domain::{Actor, DEFAULT_STATUSES, Permission, StatusCategory};
use orbit_platform::SqlBuilder;
use orbit_platform::{BLOB_REFERENCE_COUNT, Backend, Database, Flag, Id, Row, TimestampMillis};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{Any, Transaction};
use thiserror::Error;
use utoipa::ToSchema;

use super::billing::{TrialCapacityError, TrialLimitReached, ensure_trial_capacity};
use super::membership;
use super::page_mentions::mentioned_users;
use super::pages::revision;
use super::project_access::{self, ProjectScope};
use super::project_members;
use super::sub_issues::{self, AutoClosed};
use super::task_filter::{self, FilterError, FilterGroup, ShowCompleted, SubIssuesDisplay};
use super::task_recurrences::{self, RecurrenceRule, TaskRecurrence};
use super::task_relations::{self, RelationActor};
use crate::audit::{self, AuditOutcome};
use crate::billing::TrialLimit;
use crate::collab::kind_task::members;
use crate::collab::markdown_import::markdown_to_blocks;
use crate::collab::sanitize::{sanitize_blocks_for, trim_comment_blocks};
use crate::collab::{CollabError, CollabHub, CollabWrite, DocKey, DocKind, LinkPolicy};
use crate::export::markdown::{KeepLinks, blocks_to_markdown};

mod cycles;
mod fields;
mod github_links;
mod milestones;
mod project_icons;

pub use project_icons::{ProjectIconError, project_icon_url};

pub use cycles::{CycleChanges, CycleMoveOutcome, CycleRecord};
pub use fields::{
    ImportedOption, MAX_FIELDS, MAX_OPTIONS, TIME_TRACKING_EXISTS, TIME_TRACKING_OFF,
    TIME_TRACKING_VALUE, TaskFieldKind, TaskFieldOption, TaskFieldOptionInput, TaskFieldRecord,
    TaskFieldValue, checked_value, live_value,
};
pub(super) use fields::time_tracking_on;
pub use github_links::GithubLink;
pub use milestones::{MilestoneChanges, MilestoneRecord};

/// The largest task estimate, in points.
pub const MAX_ESTIMATE: i64 = 1_000;

const TRASH_RETENTION_MILLIS: i64 = 30 * 24 * 60 * 60 * 1_000;
/// Tasks deleted forever per write transaction when a project or the trash is emptied: the
/// transaction holds every writer, and imported projects have thousands of tasks.
const PURGE_BATCH: i64 = 200;

/// Result of emptying the tasks trash.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct TaskTrashEmptied {
    /// Tasks deleted forever, also those of the purged projects.
    pub purged_tasks: u64,
    pub purged_projects: u64,
}

/// A task in the trash (or in a trashed project), with who moved it there. It carries its
/// status and labels: the status and label lists leave out trashed projects.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct TrashedTask {
    #[serde(flatten)]
    pub task: TaskRecord,
    pub status: StatusRecord,
    pub labels: Vec<LabelRecord>,
    /// The user who moved the task to the trash, from the audit log; null for an API service
    /// account or when the audit row is gone.
    #[schema(value_type = Option<String>, required = true)]
    pub deleted_by: Option<Id>,
}

/// A project in the trash, with who moved it there and its statuses (the status list leaves
/// out trashed projects).
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct TrashedProject {
    #[serde(flatten)]
    pub project: ProjectRecord,
    pub statuses: Vec<StatusRecord>,
    /// The user who moved the project to the trash, from the audit log; null when unknown.
    #[schema(value_type = Option<String>, required = true)]
    pub deleted_by: Option<Id>,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct ProjectRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    pub name: String,
    pub key: String,
    pub color: String,
    /// Close a task automatically when all its sub-issues are done (rule A).
    pub auto_close_parent: bool,
    /// Close open sub-issues when their parent closes (rule B).
    pub auto_close_sub_issues: bool,
    /// Only the project's members, and workspace owners and admins, see a private project and
    /// what is in it. Everyone else gets the answers of a missing project.
    pub private: bool,
    /// The project's own icon image (`GET`), when it has one; apps show the colour otherwise. The URL changes
    /// with every new image.
    pub icon_url: Option<String>,
    pub version: u64,
    #[schema(value_type = Option<String>, format = DateTime)]
    pub deleted_at: Option<TimestampMillis>,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct StatusRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub project_id: Id,
    pub name: String,
    pub description: String,
    pub color: String,
    pub category: String,
    pub position: i64,
    pub version: u64,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct LabelRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub project_id: Id,
    pub name: String,
    pub color: String,
    pub version: u64,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct TaskRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub project_id: Id,
    #[schema(value_type = String)]
    pub status_id: Id,
    /// Per-project sequence number: the task's identifier is `{project key}-{number}`, e.g.
    /// `ENG-12`. Reassigned when the task moves to another project; never reused.
    pub number: i64,
    pub title: String,
    /// Markdown copy of `description_json` (search, MCP, GitHub, API clients).
    pub description: String,
    /// BlockNote blocks, the description's source; null for a task written before rich text
    /// (only `description` exists then) and in task lists (read the task for it).
    #[schema(required = true, value_type = Option<Vec<Object>>)]
    pub description_json: Option<Vec<Value>>,
    /// Epoch of the description's co-editing document (`/tasks/{id}/collab?epoch=`).
    pub collab_epoch: String,
    pub source_url: Option<String>,
    pub priority: String,
    pub position: i64,
    #[schema(value_type = Option<String>)]
    pub creator_id: Option<Id>,
    /// When the task entered a completed or cancelled status. Only the token API shows it.
    #[serde(skip)]
    pub completed_at: Option<TimestampMillis>,
    /// The source tool's ID of an imported task (`tasks:import`). Only the token API shows it.
    #[serde(skip)]
    pub external_id: Option<String>,
    #[schema(value_type = Option<String>)]
    pub creator_service_account_id: Option<Id>,
    pub creator_service_account_name: Option<String>,
    #[schema(value_type = Vec<String>)]
    pub assignee_ids: Vec<Id>,
    #[schema(value_type = Vec<String>)]
    pub label_ids: Vec<Id>,
    #[schema(value_type = Option<String>, format = DateTime)]
    pub due_start_at: Option<TimestampMillis>,
    #[schema(value_type = Option<String>, format = DateTime)]
    pub due_at: Option<TimestampMillis>,
    /// How the task repeats; null when it does not. Completing it creates the next occurrence.
    #[schema(required = true)]
    pub recurrence: Option<TaskRecurrence>,
    /// A milestone of the task's project; null when none.
    #[schema(value_type = Option<String>, required = true)]
    pub milestone_id: Option<Id>,
    /// A cycle of the task's project; null when none.
    #[schema(value_type = Option<String>, required = true)]
    pub cycle_id: Option<Id>,
    /// Points, 0 to 1000; null when not estimated.
    #[schema(required = true, minimum = 0, maximum = 1000)]
    pub estimate: Option<i64>,
    pub version: u64,
    #[schema(value_type = Option<String>, format = DateTime)]
    pub deleted_at: Option<TimestampMillis>,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
    /// The task this one duplicates; null when it is not a duplicate or its target is in the trash.
    #[schema(required = true)]
    pub duplicate_of: Option<TaskRef>,
    /// True while at least one live task that is not completed, cancelled or a duplicate blocks it.
    pub blocked: bool,
    /// The direct parent; null for top-level tasks.
    #[schema(value_type = Option<String>, required = true)]
    pub parent_task_id: Option<Id>,
    /// The parent while it is visible (live, in a live project); null otherwise.
    #[schema(required = true)]
    pub parent: Option<TaskRef>,
    /// Direct live children (sub-issues).
    pub sub_issue_count: i64,
    /// Direct live children in a completed, cancelled or duplicate status.
    pub sub_issue_closed_count: i64,
    /// The task's custom field values (by field id), also of fields its project does not show;
    /// options removed from a field are left out.
    pub field_values: Vec<TaskFieldValue>,
    /// `GET /tasks/{id}` only: visible ancestors, root first.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub ancestors: Option<Vec<TaskRef>>,
    /// Task trash only: descendants trashed together with this task (restored with it).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub trashed_descendant_count: Option<i64>,
}

/// A task reference small enough to embed; clients build the display identifier
/// (`{project_key}-{number}`) themselves.
#[derive(Clone, Debug, Deserialize, Serialize, ToSchema)]
pub struct TaskRef {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub project_id: Id,
    /// The key of the task's (live) project, e.g. `ORB`.
    pub project_key: String,
    /// The task's number in that project.
    #[serde(default)]
    #[schema(required = true)]
    pub number: i64,
    pub title: String,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct CommentRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub task_id: Id,
    /// The member the comment was written as. For a comment from a service account's API token,
    /// the workspace member the write was checked as; show `author_service_account_name` then.
    #[schema(value_type = String)]
    pub author_id: Id,
    /// Set when a service account wrote the comment through an API token.
    #[schema(value_type = Option<String>, required = true)]
    pub author_service_account_id: Option<Id>,
    #[schema(required = true)]
    pub author_service_account_name: Option<String>,
    #[schema(value_type = Option<String>)]
    pub parent_id: Option<Id>,
    /// The source tool's ID of an imported comment (`tasks:import`). Only the token API shows it.
    #[serde(skip)]
    pub external_id: Option<String>,
    /// Markdown copy of `body_json`.
    pub body: String,
    /// BlockNote blocks, the comment's source; null for a comment written before rich text.
    #[schema(required = true, value_type = Option<Vec<Object>>)]
    pub body_json: Option<Vec<Value>>,
    /// Whether the caller may edit this comment.
    pub can_edit: bool,
    /// Whether the caller may delete this comment.
    pub can_delete: bool,
    pub version: u64,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct NotificationRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub workspace_id: Id,
    #[schema(value_type = String)]
    pub recipient_user_id: Id,
    #[schema(value_type = String)]
    pub actor_user_id: Id,
    /// `task_assigned`, `comment_mentioned` (task comment), `description_mentioned` (task
    /// description), `page_comment_mentioned`, `page_mentioned` (an @mention in a page body) or
    /// `chat_mentioned` (a chat message), `import_finished` (a long import ended), `chat_reported` (a member
    /// reported a chat message), or a GitHub pull request notice: `github_review_requested`, `github_review`,
    /// `github_merged`, or `drive_shared` (a Drive item shared with the recipient, or a shared drive they were
    /// added to).
    pub kind: String,
    /// Set for task notifications.
    #[schema(value_type = Option<String>)]
    pub task_id: Option<Id>,
    /// The task comment of a `comment_mentioned` notification.
    #[schema(value_type = Option<String>)]
    pub comment_id: Option<Id>,
    /// Page, thread and comment of a `page_comment_mentioned` notification; the page of a
    /// `page_mentioned` one.
    #[schema(value_type = Option<String>)]
    pub page_id: Option<Id>,
    #[schema(value_type = Option<String>)]
    pub page_thread_id: Option<Id>,
    #[schema(value_type = Option<String>)]
    pub page_comment_id: Option<Id>,
    /// The block with the mention of a `page_mentioned` notification (a deep link anchor).
    pub page_block_id: Option<String>,
    /// Conversation and message of a `chat_mentioned` notification.
    #[schema(value_type = Option<String>)]
    pub chat_conversation_id: Option<Id>,
    #[schema(value_type = Option<String>)]
    pub chat_message_id: Option<Id>,
    /// The importer of an `import_finished` notification: `asana`, `linear`, `trello`, `notion`
    /// or `obsidian`.
    pub import_source: Option<String>,
    /// The import of an `import_finished` notification.
    #[schema(value_type = Option<String>)]
    pub import_id: Option<Id>,
    /// How the import ended: `completed` or `failed`.
    pub import_status: Option<String>,
    /// GitHub notices (`github_review_requested`, `github_review`, `github_merged`): the repository (`owner/repo`)
    /// and the pull request number.
    pub github_repository: Option<String>,
    pub github_pull_number: Option<i64>,
    /// Who acted on GitHub (their GitHub login; they may have no Orbit account).
    pub github_actor_login: Option<String>,
    /// A `github_review`'s result: `approved`, `changes_requested` or `commented`.
    pub github_review_state: Option<String>,
    /// The report of a `chat_reported` notification (a member reported a chat message).
    #[schema(value_type = Option<String>)]
    pub chat_report_id: Option<Id>,
    /// The item of a `drive_shared` notification for an item shared with the recipient.
    #[schema(value_type = Option<String>)]
    pub drive_item_id: Option<Id>,
    /// The shared drive of a `drive_shared` notification for a drive the recipient was added to.
    #[schema(value_type = Option<String>)]
    pub drive_id: Option<Id>,
    /// The name of the item of a `drive_shared` notification.
    pub drive_item_name: Option<String>,
    /// `file` or `folder`: the kind of the item of a `drive_shared` notification.
    pub drive_item_kind: Option<String>,
    /// The name of the shared drive of a `drive_shared` notification for a drive the recipient was added to.
    pub drive_name: Option<String>,
    #[schema(value_type = Option<String>, format = DateTime)]
    pub read_at: Option<TimestampMillis>,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
}

/// Project PATCH switches; `None` keeps the stored value.
#[derive(Clone, Copy, Debug, Default)]
pub struct ProjectAutomationPatch {
    pub auto_close_parent: Option<bool>,
    pub auto_close_sub_issues: Option<bool>,
}

#[derive(Clone, Debug)]
pub struct CreateTask {
    pub project_id: Id,
    pub status_id: Id,
    pub title: String,
    /// Markdown; ignored when `description_json` is set.
    pub description: String,
    /// BlockNote blocks (the markdown copy is made from them).
    pub description_json: Option<Vec<Value>>,
    pub source_url: Option<String>,
    pub priority: String,
    pub position: Option<i64>,
    pub assignee_ids: Vec<Id>,
    pub label_ids: Vec<Id>,
    pub due_start_at: Option<TimestampMillis>,
    pub due_at: Option<TimestampMillis>,
    pub parent_task_id: Option<Id>,
    /// A milestone of `project_id`.
    pub milestone_id: Option<Id>,
    /// A cycle of `project_id`.
    pub cycle_id: Option<Id>,
    /// Points, at most [`MAX_ESTIMATE`].
    pub estimate: Option<i64>,
}

/// What an imported task keeps from the source tool; `None` takes Orbit's value (the import
/// time, the next number, the importing member).
#[derive(Clone, Debug, Default)]
pub struct ImportedTask {
    /// Kept when the status is closed.
    pub completed_at: Option<TimestampMillis>,
    pub created_at: Option<TimestampMillis>,
    /// `created_at` when unset.
    pub updated_at: Option<TimestampMillis>,
    /// Must be free in the project (`Conflict` otherwise); later tasks are numbered after it.
    pub number: Option<i64>,
    /// An active member who is not a guest.
    pub creator_id: Option<Id>,
    /// The source tool's ID, unique in the workspace (`Conflict` otherwise).
    pub external_id: Option<String>,
}

impl ImportedTask {
    #[must_use]
    pub fn completed(completed_at: Option<TimestampMillis>) -> Self {
        Self {
            completed_at,
            ..Self::default()
        }
    }
}

/// What an imported comment keeps from the source tool; `None` takes Orbit's value.
#[derive(Clone, Debug, Default)]
pub struct ImportedComment {
    /// An active member who is not a guest.
    pub author_id: Option<Id>,
    pub created_at: Option<TimestampMillis>,
    /// `created_at` when unset.
    pub updated_at: Option<TimestampMillis>,
    /// The source tool's ID, unique in the workspace (`Conflict` otherwise).
    pub external_id: Option<String>,
}

/// How `insert_task` creates a task: as a person does (notifications, sub-issue automation), or
/// silently for an import.
#[derive(Clone)]
enum CreateMode {
    Interactive,
    Import(ImportedTask),
}

#[derive(Clone, Debug)]
pub struct DiscordTask {
    pub source_url: String,
    pub event_id: String,
    pub payload_hash: [u8; 32],
    pub project_id: Id,
    pub title: String,
    pub description: String,
}

#[derive(Clone, Debug)]
pub struct GithubWorkItem {
    pub repository: String,
    pub number: i64,
    pub project_id: Id,
    pub title: String,
    pub description: String,
    pub kind: &'static str,
    pub state: &'static str,
    pub state_changed: bool,
}

/// What a comment says: BlockNote blocks (mentions are read from them), or markdown with the
/// members the client mentions.
#[derive(Clone, Debug)]
pub enum CommentContent {
    Blocks(Vec<Value>),
    Markdown {
        body: String,
        mentioned_user_ids: Vec<Id>,
    },
}

#[derive(Clone, Debug, Default)]
pub struct TaskChanges {
    pub project_id: Option<Id>,
    pub status_id: Option<Id>,
    pub title: Option<String>,
    /// A new description as markdown (converted to blocks); at most one of the two is set.
    pub description: Option<String>,
    /// A new description as BlockNote blocks.
    pub description_json: Option<Vec<Value>>,
    pub source_url: Option<Option<String>>,
    pub priority: Option<String>,
    pub position: Option<i64>,
    pub assignee_ids: Option<Vec<Id>>,
    pub label_ids: Option<Vec<Id>>,
    pub due_start_at: Option<Option<TimestampMillis>>,
    pub due_at: Option<Option<TimestampMillis>>,
    /// `Some(Some(id))` marks the task as a duplicate of `id`; `Some(None)` unmarks it.
    pub duplicate_of_id: Option<Option<Id>>,
    /// `Some(Some(id))` makes the task a sub-issue of `id`; `Some(None)` detaches it.
    pub parent_task_id: Option<Option<Id>>,
    /// `Some(Some(rule))` sets or replaces the series' rule; `Some(None)` stops repeating.
    pub recurrence: Option<Option<RecurrenceRule>>,
    /// A milestone of the task's (new) project, or `Some(None)` to clear it. Absent on a project
    /// move: the target project's milestone of the same name, else none.
    pub milestone_id: Option<Option<Id>>,
    /// A cycle of the task's (new) project, or `Some(None)` to clear it. Absent on a project
    /// move: none.
    pub cycle_id: Option<Option<Id>>,
    pub estimate: Option<Option<i64>>,
}

#[derive(Clone, Debug)]
pub struct TaskUpdate {
    pub id: Id,
    pub expected_version: u64,
    pub changes: TaskChanges,
}

/// A create or PATCH result: the task as stored after the request, plus what the automation
/// changed.
#[derive(Clone, Debug)]
pub struct TaskUpdateOutcome {
    pub task: TaskRecord,
    pub auto_closed: Vec<AutoClosed>,
}

/// A bulk result: the updated tasks in request order, plus what the automation changed.
#[derive(Clone, Debug)]
pub struct BulkUpdateOutcome {
    pub tasks: Vec<TaskRecord>,
    pub auto_closed: Vec<AutoClosed>,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum TaskSort {
    Position,
    Priority,
    Title,
    CreatedAt,
    UpdatedAt,
    /// Undated tasks sort last in both directions.
    DueDate,
    /// Unestimated tasks sort last in both directions.
    Estimate,
    /// A task field's value (`task_filter::push_custom_sort_key`); tasks without one sort last
    /// in both directions.
    CustomField(Id),
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub enum SortOrder {
    Asc,
    Desc,
}

#[derive(Clone, Debug)]
pub struct TaskFilter {
    /// The complete filter: project scope, preset and user conditions (or converted legacy
    /// query parameters). `tasks()` validates it.
    pub tree: FilterGroup,
    pub show_completed: ShowCompleted,
    pub sort: TaskSort,
    pub order: SortOrder,
    /// Only direct children of this task (`GET /tasks?parent_task_id=`, `POST /tasks/query`).
    pub parent_task_id: Option<Id>,
    /// `hidden` lists top-level tasks only.
    pub sub_issues: SubIssuesDisplay,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct Page<T> {
    pub items: Vec<T>,
    pub next_cursor: Option<String>,
}

#[derive(Debug, Error)]
pub enum TaskError {
    #[error("task resource was not found")]
    NotFound,
    #[error("task input is invalid: {field}")]
    Invalid { field: &'static str },
    /// A well-formed request that the workspace's setup refuses; the message tells the caller
    /// what to do instead.
    #[error("{0}")]
    Refused(&'static str),
    #[error("task operation conflicts with current state")]
    Conflict,
    #[error("GitHub controls this task's title and description")]
    GithubContentReadOnly,
    #[error("a task synced with a GitHub issue cannot move to another project")]
    GithubLinkedMove,
    #[error("integration event conflicts with its original payload")]
    IntegrationConflict,
    #[error("restore conflicts with the current {field}")]
    RestoreConflict { field: &'static str },
    #[error("the supplied cursor is invalid")]
    InvalidCursor,
    #[error("stale version")]
    VersionConflict { current: Box<Value> },
    #[error("filter is invalid at {path}: {message}")]
    InvalidFilter { path: String, message: &'static str },
    #[error("the caller may not change this resource")]
    Forbidden,
    #[error("the parent would create a cycle")]
    ParentCycle,
    #[error("the parent task is not available")]
    ParentInvalid,
    #[error("the cycle overlaps another cycle of the project")]
    CycleOverlap,
    #[error("the project has no cycle after this one")]
    NoNextCycle,
    #[error("only a project in the trash can be deleted forever")]
    ProjectNotTrashed,
    #[error("only a task in the trash can be deleted forever")]
    TaskNotTrashed,
    #[error("task repository is unavailable")]
    Unavailable(#[from] sqlx::Error),
    /// Co-editing is at its memory budget, or another server reset the document: try again.
    #[error("the task's co-editing document is busy")]
    Busy,
    /// Orbit Cloud: the trial workspace holds as many tasks as the trial allows.
    #[error("trial limit reached")]
    TrialLimit(TrialLimitReached),
}

impl From<TrialCapacityError> for TaskError {
    fn from(error: TrialCapacityError) -> Self {
        match error {
            TrialCapacityError::Reached(reached) => Self::TrialLimit(reached),
            TrialCapacityError::Database(error) => Self::Unavailable(error),
        }
    }
}

impl From<CollabError> for TaskError {
    fn from(error: CollabError) -> Self {
        match error {
            CollabError::NotFound => Self::NotFound,
            CollabError::Unavailable(error) => Self::Unavailable(error),
            CollabError::Overloaded | CollabError::Reset => Self::Busy,
            CollabError::Corrupt(reason) => Self::Unavailable(sqlx::Error::Protocol(reason)),
        }
    }
}

impl TaskChanges {
    fn changes_description(&self) -> bool {
        self.description.is_some() || self.description_json.is_some()
    }
}

impl From<FilterError> for TaskError {
    fn from(error: FilterError) -> Self {
        Self::InvalidFilter {
            path: error.path,
            message: error.message,
        }
    }
}

/// The API token behind a write, for its audit rows: the token, and the service account it acts as.
#[derive(Clone, Debug)]
pub struct TokenActor {
    pub token_id: Id,
    pub service_account: Option<(Id, String)>,
}

#[derive(Clone)]
pub struct TaskRepository {
    database: Database,
    project_grant: Option<Vec<Id>>,
    token: Option<TokenActor>,
    /// `expected_version` of task updates and deletes is the task's [`revision`].
    revisions: bool,
    /// An import (`tasks:import` token): writes notify nobody and run no sub-issue automation.
    importing: bool,
}

impl TaskRepository {
    pub fn with_project_grant(&self, projects: Vec<Id>) -> Self {
        Self {
            project_grant: Some(projects),
            ..self.clone()
        }
    }

    #[must_use]
    pub fn with_token(self, token: TokenActor) -> Self {
        Self {
            token: Some(token),
            ..self
        }
    }

    /// Updates and deletes check the task's [`revision`] instead of its version, so they also
    /// conflict with co-edits of the description made after the caller's read (the token API).
    #[must_use]
    pub fn with_revisions(self) -> Self {
        Self {
            revisions: true,
            ..self
        }
    }

    /// Writes copy another tool's state: no notifications, no sub-issue automation.
    #[must_use]
    pub fn with_import(self) -> Self {
        Self {
            importing: true,
            ..self
        }
    }

    /// The task's version when `expected` proves that the caller saw `current`: `expected` is
    /// the version, or with [`Self::with_revisions`] the revision.
    fn expected_version(&self, expected: u64, current: &TaskRecord) -> Result<u64, TaskError> {
        if !self.revisions {
            check_version(expected, current.version, current)?;
            return Ok(current.version);
        }
        let revision = revision(current.version, current.updated_at);
        if expected != revision {
            // The conflict names the value the caller sends next.
            let mut record = serde_json::to_value(current).map_err(|_| TaskError::Conflict)?;
            record["version"] = json!(revision);
            return Err(TaskError::VersionConflict {
                current: Box::new(record),
            });
        }
        Ok(current.version)
    }

    /// Whether the write notifies members. A service account's write does not: a notification
    /// names a member as the actor, and no member did it. An import does not either.
    fn notifies(&self) -> bool {
        !self.importing && self.service_account().is_none()
    }

    fn service_account(&self) -> Option<(Id, &str)> {
        self.token
            .as_ref()
            .and_then(|token| token.service_account.as_ref())
            .map(|(id, name)| (*id, name.as_str()))
    }

    /// The audit actor and metadata of a write: the person, or for a service-account token none,
    /// with the token and service account named in `metadata`.
    fn attribution(&self, actor_id: Id, mut metadata: Value) -> (Option<Id>, Value) {
        let Some(token) = &self.token else {
            return (Some(actor_id), metadata);
        };
        metadata["api_token_id"] = json!(token.token_id);
        match &token.service_account {
            Some((id, name)) => {
                metadata["actor_service_account_id"] = json!(id);
                metadata["actor_service_account_name"] = json!(name);
                (None, metadata)
            }
            None => (Some(actor_id), metadata),
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) async fn record_write(
        &self,
        tx: &mut Transaction<'_, Any>,
        workspace_id: Id,
        actor_id: Id,
        (action, resource_type): (&str, &str),
        resource_id: Id,
        request_id: &str,
        metadata: Value,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let (actor, metadata) = self.attribution(actor_id, metadata);
        audit::record(
            tx,
            workspace_id,
            actor,
            action,
            AuditOutcome::Success,
            resource_type,
            Some(resource_id),
            request_id,
            metadata,
            now,
        )
        .await?;
        Ok(())
    }
    async fn check_project_grant(
        &self,
        tx: &mut sqlx::Transaction<'_, sqlx::Any>,
        workspace: Id,
        task: Id,
    ) -> Result<(), TaskError> {
        let Some(grant) = &self.project_grant else {
            return Ok(());
        };
        let projects: Vec<String> = sqlx::query_scalar("WITH RECURSIVE edges(a, b) AS (SELECT id, parent_task_id FROM tasks WHERE workspace_id = $2 AND parent_task_id IS NOT NULL UNION SELECT parent_task_id, id FROM tasks WHERE workspace_id = $2 AND parent_task_id IS NOT NULL), related(id) AS (SELECT id FROM tasks WHERE id = $1 AND workspace_id = $2 UNION SELECT e.b FROM edges e JOIN related r ON e.a = r.id) SELECT DISTINCT project_id FROM tasks WHERE id IN (SELECT id FROM related)").bind(task.to_string()).bind(workspace.to_string()).fetch_all(&mut **tx).await?;
        if projects.is_empty()
            || projects
                .iter()
                .any(|p| !grant.iter().any(|id| id.to_string() == *p))
        {
            return Err(TaskError::NotFound);
        }
        Ok(())
    }

    pub async fn reconcile_github_attribution(
        &self,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let workspaces = sqlx::query("SELECT DISTINCT workspace_id FROM github_issue_links")
            .fetch_all(self.database.pool())
            .await?;
        for row in workspaces {
            let workspace_id = parse_id(row.get("workspace_id"))?;
            let mut tx = self.database.immediate_transaction().await?;
            let owner: Option<String> = sqlx::query_scalar(
                "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role = 'owner' LIMIT 1",
            )
            .bind(workspace_id.to_string())
            .fetch_optional(&mut *tx)
            .await?;
            let Some(owner) = owner else { continue };
            let (service_account_id, service_account_name) =
                github_service_account_in_tx(&mut tx, workspace_id, parse_id(owner)?, now).await?;
            sqlx::query("UPDATE tasks SET creator_service_account_id = $1 WHERE workspace_id = $2 AND creator_service_account_id IS NULL AND id IN (SELECT task_id FROM github_issue_links WHERE workspace_id = $3)")
                .bind(service_account_id.to_string()).bind(workspace_id.to_string())
                .bind(workspace_id.to_string()).execute(&mut *tx).await?;
            let metadata = match self.database.backend() {
                Backend::Sqlite => {
                    "json_set(metadata_json, '$.actor_service_account_id', $1, '$.actor_service_account_name', $2)"
                }
                Backend::Postgres => {
                    "(metadata_json::jsonb || jsonb_build_object('actor_service_account_id', $1::text, 'actor_service_account_name', $2::text))::text"
                }
            };
            sqlx::query(sqlx::AssertSqlSafe(format!("UPDATE audit_events SET actor_id = NULL, metadata_json = {metadata} WHERE workspace_id = $3 AND resource_type = 'task' AND resource_id IN (SELECT task_id FROM github_issue_links WHERE workspace_id = $4) AND actor_id IS NOT NULL AND action IN ('task.created', 'github.work_item.link.updated', 'github.issue.link.updated')")))
                .bind(service_account_id.to_string()).bind(&service_account_name)
                .bind(workspace_id.to_string()).bind(workspace_id.to_string())
                .execute(&mut *tx).await?;
            tx.commit().await?;
        }
        Ok(())
    }

    pub async fn task_activity(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<audit::AuditEvent>, TaskError> {
        require_access(self.database.pool(), workspace_id, actor_id).await?;
        self.get_task(workspace_id, task_id, actor_id).await?;
        let cursor = cursor
            .map(str::parse)
            .transpose()
            .map_err(|_| TaskError::InvalidCursor)?;
        let (items, next) = audit::list_resource(
            &self.database,
            workspace_id,
            "task",
            task_id,
            cursor,
            limit.clamp(1, 100),
        )
        .await?;
        Ok(Page {
            items,
            next_cursor: next.map(|id| id.to_string()),
        })
    }

    #[must_use]
    pub fn new(database: Database) -> Self {
        Self {
            database,
            project_grant: None,
            token: None,
            revisions: false,
            importing: false,
        }
    }

    #[must_use]
    pub fn database(&self) -> &Database {
        &self.database
    }

    /// The projects `actor_id` sees; outsiders and guests are `NotFound`.
    pub(crate) async fn project_scope(
        &self,
        workspace_id: Id,
        actor_id: Id,
    ) -> Result<ProjectScope, TaskError> {
        Ok(ProjectScope::of(
            &require_access(self.database.pool(), workspace_id, actor_id).await?,
        ))
    }

    /// MCP project discovery: filter the grant before returning any records.
    pub async fn approved_projects(
        &self,
        workspace_id: Id,
        actor_id: Id,
        project_ids: &[Id],
    ) -> Result<Vec<ProjectRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        if project_ids.is_empty() {
            return Ok(Vec::new());
        }
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, name, project_key, color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, (SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at FROM projects WHERE deleted_at IS NULL AND workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND id IN (");
        let mut ids = query.separated(", ");
        for id in project_ids {
            ids.push_bind(id.to_string());
        }
        ids.push_unseparated(") AND ");
        query
            .push(scope.project("projects.id"))
            .push(" ORDER BY name, id");
        query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(project_from_row)
            .collect()
    }

    pub async fn projects(
        &self,
        workspace_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<ProjectRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        let fingerprint = format!("projects:{workspace_id}");
        let after = cursor_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, name, project_key, color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, (SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at \
             FROM projects WHERE workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND deleted_at IS NULL AND ")
            .push(scope.project("projects.id"));
        if let Some((name, id)) = after {
            query
                .push(" AND (name > ")
                .push_bind(name.clone())
                .push(" OR (name = ")
                .push_bind(name)
                .push(" AND id > ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY name, id LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(project_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |project| {
            vec![project.name.clone(), project.id.to_string()]
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn create_project(
        &self,
        workspace_id: Id,
        actor_id: Id,
        name: String,
        key: String,
        color: String,
        private: bool,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<ProjectRecord, TaskError> {
        self.create_project_with_id(
            Id::new_v7(),
            workspace_id,
            actor_id,
            name,
            key,
            color,
            private,
            request_id,
            now,
        )
        .await
    }

    /// `create_project` under a caller-chosen id (an import records it before creating). A
    /// private project starts with its creator as the only member.
    #[allow(clippy::too_many_arguments)]
    pub async fn create_project_with_id(
        &self,
        project_id: Id,
        workspace_id: Id,
        actor_id: Id,
        name: String,
        key: String,
        color: String,
        private: bool,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<ProjectRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_access_tx(&mut tx, workspace_id, actor_id).await?;
        let inserted = sqlx::query(
            "INSERT INTO projects (id, workspace_id, name, project_key, color, private, version, created_at, updated_at, created_by) \
             VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8, $9)",
        )
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .bind(&name)
        .bind(&key)
        .bind(&color)
        .bind(i64::from(private))
        .bind(now.as_millis())
        .bind(now.as_millis())
        .bind(actor_id.to_string())
        .execute(&mut *tx)
        .await;
        if is_unique_violation(&inserted) {
            return Err(TaskError::Conflict);
        }
        inserted?;
        // The creator manages the project until an owner or admin revokes it.
        sqlx::query(
            "INSERT INTO member_project_grants (project_id, user_id, permission) VALUES ($1, $2, $3)",
        )
        .bind(project_id.to_string())
        .bind(actor_id.to_string())
        .bind(Permission::ProjectsManage.as_str())
        .execute(&mut *tx)
        .await?;
        if private {
            project_members::insert_in_tx(&mut tx, workspace_id, project_id, actor_id, now).await?;
        }
        insert_default_statuses(&mut tx, workspace_id, project_id, now).await?;
        self.record_write(
            &mut tx,
            workspace_id,
            actor_id,
            ("project.created", "project"),
            project_id,
            request_id,
            json!({}),
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(ProjectRecord {
            id: project_id,
            workspace_id,
            name,
            key,
            color,
            auto_close_parent: true,
            auto_close_sub_issues: true,
            private,
            icon_url: None,
            version: 0,
            deleted_at: None,
            created_at: now,
            updated_at: now,
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn update_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        name: String,
        key: String,
        color: String,
        automation: ProjectAutomationPatch,
        private: Option<bool>,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<ProjectRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_access_tx(&mut tx, workspace_id, actor_id).await?;
        let scope = ProjectScope::of(&actor);
        let current = project_in_tx(&mut tx, scope, workspace_id, project_id, false).await?;
        require_manager(&actor, project_id)?;
        check_version(expected_version, current.version, &current)?;
        let updated = sqlx::query(
            "UPDATE projects SET name = $1, project_key = $2, color = $3, \
             auto_close_parent = COALESCE($4, auto_close_parent), \
             auto_close_sub_issues = COALESCE($5, auto_close_sub_issues), \
             private = COALESCE($6, private), version = version + 1, updated_at = $7 \
             WHERE id = $8 AND workspace_id = $9 AND deleted_at IS NULL AND version = $10",
        )
        .bind(&name)
        .bind(&key)
        .bind(&color)
        .bind(automation.auto_close_parent.map(i64::from))
        .bind(automation.auto_close_sub_issues.map(i64::from))
        .bind(private.map(i64::from))
        .bind(now.as_millis())
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .bind(expected_version as i64)
        .execute(&mut *tx)
        .await;
        if is_unique_violation(&updated) {
            return Err(TaskError::Conflict);
        }
        if updated?.rows_affected() != 1 {
            return Err(TaskError::Conflict);
        }
        let private = private.unwrap_or(current.private);
        let metadata = if private == current.private {
            json!({})
        } else {
            json!({ "changes": { "private": { "from": current.private, "to": private } } })
        };
        if private && !current.private {
            // Whoever makes a project private keeps seeing it.
            project_members::insert_in_tx(&mut tx, workspace_id, project_id, actor_id, now).await?;
        }
        self.record_write(
            &mut tx,
            workspace_id,
            actor_id,
            ("project.updated", "project"),
            project_id,
            request_id,
            metadata,
            now,
        )
        .await?;
        tx.commit().await?;
        if private != current.private {
            // Open task descriptions re-check who may read them.
            CollabHub::revalidate_database(&self.database, Some(workspace_id));
        }
        Ok(ProjectRecord {
            private,
            name,
            key,
            color,
            auto_close_parent: automation
                .auto_close_parent
                .unwrap_or(current.auto_close_parent),
            auto_close_sub_issues: automation
                .auto_close_sub_issues
                .unwrap_or(current.auto_close_sub_issues),
            version: current.version + 1,
            updated_at: now,
            ..current
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn delete_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_access_tx(&mut tx, workspace_id, actor_id).await?;
        let scope = ProjectScope::of(&actor);
        let current = project_in_tx(&mut tx, scope, workspace_id, project_id, false).await?;
        require_manager(&actor, project_id)?;
        check_version(expected_version, current.version, &current)?;
        let tombstone = format!("__deleted__{project_id}");
        sqlx::query(
            "UPDATE projects SET restore_project_key = project_key, project_key = $1, deleted_at = $2, \
             version = version + 1, updated_at = $3 WHERE id = $4 AND workspace_id = $5 AND deleted_at IS NULL AND version = $6",
        )
        .bind(tombstone)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .bind(expected_version as i64)
        .execute(&mut *tx)
        .await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "project.deleted",
            "project",
            project_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        // Open task descriptions re-check access (closed while the task is in the trash).
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn restore_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<ProjectRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_access_tx(&mut tx, workspace_id, actor_id).await?;
        let scope = ProjectScope::of(&actor);
        let current = project_in_tx(&mut tx, scope, workspace_id, project_id, true).await?;
        require_manager(&actor, project_id)?;
        if current.deleted_at.is_none_or(|deleted| {
            deleted.as_millis() <= now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS)
        }) {
            return Err(TaskError::NotFound);
        }
        check_version(expected_version, current.version, &current)?;
        let restore_key: Option<String> = sqlx::query_scalar(
            "SELECT restore_project_key FROM projects WHERE id = $1 AND workspace_id = $2",
        )
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_one(&mut *tx)
        .await?;
        let restore_key = restore_key.ok_or(TaskError::Conflict)?;
        let conflict: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM projects WHERE workspace_id = $1 AND project_key = $2 AND deleted_at IS NULL",
        )
        .bind(workspace_id.to_string())
        .bind(&restore_key)
        .fetch_one(&mut *tx)
        .await?;
        if conflict != 0 {
            return Err(TaskError::RestoreConflict { field: "key" });
        }
        sqlx::query(
            "UPDATE projects SET project_key = $1, restore_project_key = NULL, deleted_at = NULL, \
             version = version + 1, updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND version = $5",
        )
        .bind(&restore_key)
        .bind(now.as_millis())
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .bind(expected_version as i64)
        .execute(&mut *tx)
        .await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "project.restored",
            "project",
            project_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(ProjectRecord {
            key: restore_key,
            version: current.version + 1,
            deleted_at: None,
            updated_at: now,
            ..current
        })
    }

    pub async fn project_trash(
        &self,
        workspace_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
        now: TimestampMillis,
    ) -> Result<Page<ProjectRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        let fingerprint = format!("project-trash:{workspace_id}");
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, name, COALESCE(restore_project_key, project_key) AS project_key, color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, (SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at \
             FROM projects WHERE workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND deleted_at > ")
            .push_bind(now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS))
            .push(" AND ")
            .push(scope.project("projects.id"));
        if let Some((deleted_at, id)) = after {
            query
                .push(" AND (deleted_at < ")
                .push_bind(deleted_at)
                .push(" OR (deleted_at = ")
                .push_bind(deleted_at)
                .push(" AND id < ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY deleted_at DESC, id DESC LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(project_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |project| {
            vec![
                project
                    .deleted_at
                    .map_or(0, TimestampMillis::as_millis)
                    .to_string(),
                project.id.to_string(),
            ]
        })
    }

    /// Deletes the trashed project `project_id` forever with all its tasks, as the trash
    /// retention purge does after 30 days. Like [`Self::purge_task`], it takes a workspace owner
    /// or admin.
    pub async fn purge_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let actor = require_access(self.database.pool(), workspace_id, actor_id).await?;
        let scope = ProjectScope::of(&actor);
        self.require_granted_project(project_id)?;
        let deleted_at: Option<i64> = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
            "SELECT deleted_at FROM projects WHERE id = $1 AND workspace_id = $2 AND {}",
            scope.project("projects.id")
        )))
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_optional(self.database.pool())
        .await?
        .ok_or(TaskError::NotFound)?;
        let Some(deleted_at) = deleted_at else {
            return Err(TaskError::ProjectNotTrashed);
        };
        if deleted_at <= now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS) {
            return Err(TaskError::NotFound);
        }
        if !actor.can_purge_task(project_id) {
            return Err(TaskError::Forbidden);
        }
        let purged = self
            .purge_trashed_project(workspace_id, project_id, actor_id, request_id, now)
            .await;
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        match purged? {
            Some(_) => Ok(()),
            // Restored while its tasks were being purged.
            None => Err(TaskError::ProjectNotTrashed),
        }
    }

    /// Deletes forever every task and project the tasks trash shows: the trashed tasks of live
    /// projects, then each trashed project with all its tasks. `purged_tasks` counts every task
    /// deleted, also those of the projects.
    pub async fn empty_trash(
        &self,
        workspace_id: Id,
        actor_id: Id,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskTrashEmptied, TaskError> {
        let actor = require_access(self.database.pool(), workspace_id, actor_id).await?;
        // A grant names live projects; the trash spans the whole workspace.
        if self.project_grant.is_some() || !actor.can(Permission::PagesPurge) {
            return Err(TaskError::Forbidden);
        }
        let result = self
            .empty_trash_batches(workspace_id, actor_id, request_id, now)
            .await;
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        result
    }

    async fn empty_trash_batches(
        &self,
        workspace_id: Id,
        actor_id: Id,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskTrashEmptied, TaskError> {
        let cutoff = now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS);
        let mut purged_tasks = 0_u64;
        loop {
            let mut tx = self.database.immediate_transaction().await?;
            // Selected inside the write transaction, so a task restored meanwhile is skipped.
            let batch = sqlx::query_scalar::<_, String>(
                "SELECT tasks.id FROM tasks JOIN projects ON projects.id = tasks.project_id \
                 WHERE tasks.workspace_id = $1 AND tasks.deleted_at > $2 AND projects.deleted_at IS NULL \
                 ORDER BY tasks.id LIMIT $3",
            )
            .bind(workspace_id.to_string())
            .bind(cutoff)
            .bind(PURGE_BATCH)
            .fetch_all(&mut *tx)
            .await?;
            if batch.is_empty() {
                break;
            }
            for id in &batch {
                purge_task_in_tx(&mut tx, id, now).await?;
                self.record_write(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    ("task.purged", "task"),
                    parse_id(id.clone())?,
                    request_id,
                    json!({"tasks": 1}),
                    now,
                )
                .await?;
            }
            tx.commit().await?;
            purged_tasks += batch.len() as u64;
        }
        let projects = sqlx::query_scalar::<_, String>(
            "SELECT id FROM projects WHERE workspace_id = $1 AND deleted_at > $2 ORDER BY deleted_at, id",
        )
        .bind(workspace_id.to_string())
        .bind(cutoff)
        .fetch_all(self.database.pool())
        .await?;
        let mut purged_projects = 0_u64;
        for project_id in projects {
            if let Some(tasks) = self
                .purge_trashed_project(
                    workspace_id,
                    parse_id(project_id)?,
                    actor_id,
                    request_id,
                    now,
                )
                .await?
            {
                purged_tasks += tasks;
                purged_projects += 1;
            }
        }
        Ok(TaskTrashEmptied {
            purged_tasks,
            purged_projects,
        })
    }

    /// Deletes the tasks of a trashed project, [`PURGE_BATCH`] per write transaction (whatever
    /// their own `deleted_at`), then the project row in its own transaction. Each transaction
    /// first checks that the project is still in the trash, so a concurrent restore stops it
    /// (`None`), and a run that stopped midway is finished by the next. Sub-issues in other
    /// projects lose their parent (`parent_task_id` is `ON DELETE SET NULL`), as in the
    /// retention purge. Returns how many tasks this run deleted.
    async fn purge_trashed_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<Option<u64>, TaskError> {
        let mut purged = 0_u64;
        loop {
            let mut tx = self.database.immediate_transaction().await?;
            let trashed: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NOT NULL",
            )
            .bind(project_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_one(&mut *tx)
            .await?;
            if trashed == 0 {
                return Ok(None);
            }
            let batch = sqlx::query_scalar::<_, String>(
                "SELECT id FROM tasks WHERE project_id = $1 ORDER BY id LIMIT $2",
            )
            .bind(project_id.to_string())
            .bind(PURGE_BATCH)
            .fetch_all(&mut *tx)
            .await?;
            if batch.is_empty() {
                // API token grants hold the project with ON DELETE RESTRICT; the token keeps
                // its other projects. Statuses and labels go through the foreign keys.
                sqlx::query("DELETE FROM api_token_projects WHERE project_id = $1")
                    .bind(project_id.to_string())
                    .execute(&mut *tx)
                    .await?;
                sqlx::query("UPDATE api_tokens SET project_id = NULL WHERE project_id = $1")
                    .bind(project_id.to_string())
                    .execute(&mut *tx)
                    .await?;
                sqlx::query("DELETE FROM projects WHERE id = $1 AND workspace_id = $2")
                    .bind(project_id.to_string())
                    .bind(workspace_id.to_string())
                    .execute(&mut *tx)
                    .await?;
                self.record_write(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    ("project.purged", "project"),
                    project_id,
                    request_id,
                    json!({"tasks": purged}),
                    now,
                )
                .await?;
                tx.commit().await?;
                return Ok(Some(purged));
            }
            for id in &batch {
                purge_task_in_tx(&mut tx, id, now).await?;
            }
            tx.commit().await?;
            purged += batch.len() as u64;
        }
    }

    pub async fn statuses(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<StatusRecord>, TaskError> {
        require_project(self.database.pool(), workspace_id, project_id, actor_id).await?;
        let fingerprint = format!("statuses:{project_id}");
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, project_id, name, description, color, category, position, version \
             FROM task_statuses WHERE workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND project_id = ")
            .push_bind(project_id.to_string());
        if let Some((position, id)) = after {
            query
                .push(" AND (position > ")
                .push_bind(position)
                .push(" OR (position = ")
                .push_bind(position)
                .push(" AND id > ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY position, id LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(status_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |status| {
            vec![status.position.to_string(), status.id.to_string()]
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn create_status(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        name: String,
        description: String,
        color: String,
        category: String,
        position: Option<i64>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<StatusRecord, TaskError> {
        if category == StatusCategory::Duplicate.as_str() {
            return Err(TaskError::Invalid { field: "category" });
        }
        let id = Id::new_v7();
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let position = match position { Some(value) => value, None => sqlx::query_scalar::<_, i64>("SELECT COALESCE(MAX(position) + 1, 0) FROM task_statuses WHERE workspace_id = $1 AND project_id = $2").bind(workspace_id.to_string()).bind(project_id.to_string()).fetch_one(&mut *tx).await? };
        sqlx::query("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, $9, $10)")
            .bind(id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(&name).bind(&description).bind(&color).bind(&category).bind(position).bind(now.as_millis()).bind(now.as_millis()).execute(&mut *tx).await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "status.created",
            "status",
            id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(StatusRecord {
            id,
            workspace_id,
            project_id,
            name,
            description,
            color,
            category,
            position,
            version: 0,
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn update_status(
        &self,
        workspace_id: Id,
        project_id: Id,
        status_id: Id,
        actor_id: Id,
        name: String,
        description: Option<String>,
        color: String,
        category: String,
        position: i64,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<StatusRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let current = status_in_tx(&mut tx, workspace_id, project_id, status_id).await?;
        check_version(expected_version, current.version, &current)?;
        let duplicate = StatusCategory::Duplicate.as_str();
        if (current.category == duplicate) != (category == duplicate) {
            return Err(TaskError::Invalid { field: "category" });
        }
        let description = description.unwrap_or_else(|| current.description.clone());
        sqlx::query("UPDATE task_statuses SET name = $1, description = $2, color = $3, category = $4, position = $5, version = version + 1, updated_at = $6 WHERE id = $7 AND workspace_id = $8 AND project_id = $9 AND version = $10")
            .bind(&name).bind(&description).bind(&color).bind(&category).bind(position).bind(now.as_millis()).bind(status_id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await?;
        // The completed_at triggers (0033) only see status_id changes: a category change moves
        // every task in the status into or out of done here, as of now.
        let done = |category: &str| category == "completed" || category == "cancelled";
        if done(&current.category) != done(&category) {
            sqlx::query(
                "UPDATE tasks SET completed_at = $1 WHERE workspace_id = $2 AND status_id = $3",
            )
            .bind(done(&category).then_some(now.as_millis()))
            .bind(workspace_id.to_string())
            .bind(status_id.to_string())
            .execute(&mut *tx)
            .await?;
        }
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "status.updated",
            "status",
            status_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(StatusRecord {
            name,
            description,
            color,
            category,
            position,
            version: current.version + 1,
            ..current
        })
    }

    /// A status of the project, for a partial update (the token API).
    pub async fn status(
        &self,
        workspace_id: Id,
        project_id: Id,
        status_id: Id,
    ) -> Result<StatusRecord, TaskError> {
        let mut tx = self.database.pool().begin().await?;
        status_in_tx(&mut tx, workspace_id, project_id, status_id).await
    }

    /// A label of the project, for a partial update (the token API).
    pub async fn label(
        &self,
        workspace_id: Id,
        project_id: Id,
        label_id: Id,
    ) -> Result<LabelRecord, TaskError> {
        let mut tx = self.database.pool().begin().await?;
        label_in_tx(&mut tx, workspace_id, project_id, label_id).await
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn delete_status(
        &self,
        workspace_id: Id,
        project_id: Id,
        status_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let current = status_in_tx(&mut tx, workspace_id, project_id, status_id).await?;
        check_version(expected_version, current.version, &current)?;
        if current.category == StatusCategory::Duplicate.as_str() {
            return Err(TaskError::Invalid { field: "status_id" });
        }
        let tasks: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM tasks WHERE workspace_id = $1 AND status_id = $2",
        )
        .bind(workspace_id.to_string())
        .bind(status_id.to_string())
        .fetch_one(&mut *tx)
        .await?;
        if tasks != 0 {
            return Err(TaskError::Conflict);
        }
        sqlx::query("DELETE FROM task_statuses WHERE id = $1 AND workspace_id = $2 AND project_id = $3 AND version = $4").bind(status_id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "status.deleted",
            "status",
            status_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }

    pub async fn reorder_statuses(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        items: &[(Id, u64, i64)],
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<Vec<StatusRecord>, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let mut result = Vec::with_capacity(items.len());
        for &(id, expected, position) in items {
            let current = status_in_tx(&mut tx, workspace_id, project_id, id).await?;
            check_version(expected, current.version, &current)?;
            sqlx::query("UPDATE task_statuses SET position = $1, version = version + 1, updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND project_id = $5 AND version = $6").bind(position).bind(now.as_millis()).bind(id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(expected as i64).execute(&mut *tx).await?;
            result.push(StatusRecord {
                position,
                version: current.version + 1,
                ..current
            });
        }
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "status.reordered",
            "project",
            project_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(result)
    }

    /// The labels of one project, or with `project_id` `None` the labels of every live project
    /// (for views across projects).
    pub async fn labels(
        &self,
        workspace_id: Id,
        project_id: Option<Id>,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<LabelRecord>, TaskError> {
        let scope = self.project_scope(workspace_id, actor_id).await?;
        let fingerprint = match project_id {
            Some(project_id) => {
                require_project(self.database.pool(), workspace_id, project_id, actor_id).await?;
                format!("labels:{workspace_id}:{project_id}")
            }
            None => format!("labels:{workspace_id}"),
        };
        let after = cursor_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, project_id, name, color, version FROM labels WHERE workspace_id = ",
        );
        query.push_bind(workspace_id.to_string());
        match project_id {
            Some(project_id) => {
                query
                    .push(" AND project_id = ")
                    .push_bind(project_id.to_string());
            }
            None => {
                query.push(
                    " AND project_id IN (SELECT id FROM projects WHERE workspace_id = labels.workspace_id \
                     AND deleted_at IS NULL) AND ",
                );
                query.push(scope.project("labels.project_id"));
            }
        }
        if let Some((name, id)) = after {
            query
                .push(" AND (name > ")
                .push_bind(name.clone())
                .push(" OR (name = ")
                .push_bind(name)
                .push(" AND id > ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY name, id LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(label_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |label| {
            vec![label.name.clone(), label.id.to_string()]
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn create_label(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        name: String,
        color: String,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<LabelRecord, TaskError> {
        let id = Id::new_v7();
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let inserted = sqlx::query("INSERT INTO labels (id, workspace_id, project_id, name, color, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, 0, $6, $7)").bind(id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(&name).bind(&color).bind(now.as_millis()).bind(now.as_millis()).execute(&mut *tx).await;
        if is_unique_violation(&inserted) {
            return Err(TaskError::Conflict);
        }
        inserted?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "label.created",
            "label",
            id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(LabelRecord {
            id,
            workspace_id,
            project_id,
            name,
            color,
            version: 0,
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn update_label(
        &self,
        workspace_id: Id,
        project_id: Id,
        label_id: Id,
        actor_id: Id,
        name: String,
        color: String,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<LabelRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let current = label_in_tx(&mut tx, workspace_id, project_id, label_id).await?;
        check_version(expected_version, current.version, &current)?;
        let updated = sqlx::query("UPDATE labels SET name = $1, color = $2, version = version + 1, updated_at = $3 WHERE id = $4 AND workspace_id = $5 AND version = $6").bind(&name).bind(&color).bind(now.as_millis()).bind(label_id.to_string()).bind(workspace_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await;
        if is_unique_violation(&updated) {
            return Err(TaskError::Conflict);
        }
        updated?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "label.updated",
            "label",
            label_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(LabelRecord {
            name,
            color,
            version: current.version + 1,
            ..current
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn delete_label(
        &self,
        workspace_id: Id,
        project_id: Id,
        label_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        require_manager_tx(&mut tx, workspace_id, project_id, actor_id).await?;
        let current = label_in_tx(&mut tx, workspace_id, project_id, label_id).await?;
        check_version(expected_version, current.version, &current)?;
        // task_labels rows go with the label (ON DELETE CASCADE).
        sqlx::query("DELETE FROM labels WHERE id = $1 AND workspace_id = $2 AND version = $3")
            .bind(label_id.to_string())
            .bind(workspace_id.to_string())
            .bind(expected_version as i64)
            .execute(&mut *tx)
            .await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "label.deleted",
            "label",
            label_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }
}

impl TaskRepository {
    /// Lists live tasks that match `filter`. `now` resolves relative dates and the
    /// `show_completed` window; handlers pass `TimestampMillis::now()`.
    pub async fn tasks(
        &self,
        workspace_id: Id,
        actor_id: Id,
        filter: &TaskFilter,
        cursor: Option<&str>,
        limit: usize,
        now: TimestampMillis,
    ) -> Result<Page<TaskRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        task_filter::validate_filter(&filter.tree)?;
        let custom_sort = match filter.sort {
            TaskSort::CustomField(field_id) => Some(field_id),
            _ => None,
        };
        let mut field_ids = task_filter::custom_field_ids(&filter.tree);
        field_ids.extend(custom_sort);
        let custom_fields =
            fields::custom_field_specs(self.database.pool(), workspace_id, &field_ids).await?;
        task_filter::validate_custom_fields(&filter.tree, &custom_fields)?;
        let backend = self.database.backend();
        let fingerprint = task_fingerprint(workspace_id, filter);
        // A custom field sorts by (has value, value, id); every other sort by (value, id).
        let sort_key = custom_sort.map(|field_id| {
            let spec = custom_fields.get(&field_id);
            let key_type = task_filter::custom_sort_key_type(spec);
            let push_key = move |query: &mut SqlBuilder| {
                task_filter::push_custom_sort_key(query, field_id, spec, backend);
            };
            (key_type, push_key)
        });
        let mut query = SqlBuilder::new(format!("SELECT {}", task_columns(backend, false, scope)));
        if let Some((_, push_key)) = &sort_key {
            query.push(", ");
            push_key(&mut query);
            query.push(" AS custom_sort_key");
        }
        query.push(
            " FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = ",
        );
        query.push_bind(workspace_id.to_string());
        query
            .push(" AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND ")
            .push(scope.project("tasks.project_id"));
        task_filter::push_filter(
            &mut query,
            &filter.tree,
            &task_filter::FilterContext {
                scope,
                actor_id,
                now,
                backend,
                custom_fields: &custom_fields,
            },
        );
        task_filter::push_show_completed(&mut query, filter.show_completed, now);
        if let Some(parent_id) = filter.parent_task_id {
            query
                .push(" AND tasks.parent_task_id = ")
                .push_bind(parent_id.to_string());
        }
        if filter.sub_issues == SubIssuesDisplay::Hidden {
            // A sub-issue whose parent is hidden shows no parent, so it lists as top-level.
            query
                .push(" AND NOT ")
                .push(sub_issues::has_visible_parent_sql(
                    scope,
                    "tasks.parent_task_id",
                ));
        }
        let (operator, direction) = if filter.order == SortOrder::Asc {
            (">", " ASC")
        } else {
            ("<", " DESC")
        };
        if let Some((key_type, push_key)) = &sort_key {
            match custom_cursor(cursor, &fingerprint)? {
                Some((Some(raw_value), id)) => {
                    // after a task with a value: a later value, the same value and a later id,
                    // or no value (those come last)
                    query.push(" AND ((");
                    push_key(&mut query);
                    query.push(" IS NOT NULL AND (");
                    push_key(&mut query);
                    query.push(" ").push(operator).push(" ");
                    push_sort_key_value(&mut query, *key_type, &raw_value)?;
                    query.push(" OR (");
                    push_key(&mut query);
                    query.push(" = ");
                    push_sort_key_value(&mut query, *key_type, &raw_value)?;
                    query
                        .push(" AND tasks.id ")
                        .push(operator)
                        .push(" ")
                        .push_bind(id.to_string())
                        .push("))) OR ");
                    push_key(&mut query);
                    query.push(" IS NULL)");
                }
                Some((None, id)) => {
                    query.push(" AND ");
                    push_key(&mut query);
                    query
                        .push(" IS NULL AND tasks.id ")
                        .push(operator)
                        .push(" ")
                        .push_bind(id.to_string());
                }
                None => {}
            }
            query
                .push(" ORDER BY custom_sort_key")
                .push(direction)
                .push(" NULLS LAST, tasks.id")
                .push(direction);
        } else {
            let column = task_sort_column(&filter.sort, &filter.order);
            if let Some((raw_value, id)) = cursor_pair(cursor, &fingerprint)? {
                query
                    .push(" AND (")
                    .push(column)
                    .push(" ")
                    .push(operator)
                    .push(" ");
                push_cursor_value(&mut query, &filter.sort, &raw_value)?;
                query.push(" OR (").push(column).push(" = ");
                push_cursor_value(&mut query, &filter.sort, &raw_value)?;
                query
                    .push(" AND tasks.id ")
                    .push(operator)
                    .push(" ")
                    .push_bind(id.to_string())
                    .push("))");
            }
            query
                .push(" ORDER BY ")
                .push(column)
                .push(direction)
                .push(", tasks.id")
                .push(direction);
        }
        let limit = limit.clamp(1, 100);
        query.push(" LIMIT ").push_bind((limit + 1) as i64);
        let rows = query.build().fetch_all(self.database.pool()).await?;
        let mut tasks = Vec::with_capacity(rows.len());
        for row in rows {
            let key = sort_key
                .as_ref()
                .map(|(key_type, _)| custom_sort_key_text(&row, *key_type));
            tasks.push((
                task_from_row_without_fields(self.database.pool(), row).await?,
                key,
            ));
        }
        let ids: Vec<Id> = tasks.iter().map(|(task, _)| task.id).collect();
        let mut values = fields::values_by_task(self.database.pool(), &ids).await?;
        for (task, _) in &mut tasks {
            task.field_values = values.remove(&task.id).unwrap_or_default();
        }
        let page = finish_page(tasks, limit, &fingerprint, |(task, key)| match key {
            Some(Some(value)) => vec!["1".to_owned(), value.clone(), task.id.to_string()],
            Some(None) => vec!["0".to_owned(), String::new(), task.id.to_string()],
            None => task_cursor_key(task, filter),
        })?;
        Ok(Page {
            items: page.items.into_iter().map(|(task, _)| task).collect(),
            next_cursor: page.next_cursor,
        })
    }

    /// Resolves a `{task_id}` path segment: a task UUID, or an identifier such as `ENG-12`
    /// (case-insensitive) of a task in a live project of the workspace. An identifier the task
    /// had before it moved to another project keeps resolving while no live task holds it.
    /// Only resolves; the caller still reads the task through an access-checked method.
    pub async fn resolve_task_id(&self, workspace_id: Id, value: &str) -> Result<Id, TaskError> {
        if let Ok(id) = value.parse::<Id>() {
            return Ok(id);
        }
        let (key, number) = parse_task_identifier(value).ok_or(TaskError::NotFound)?;
        sqlx::query_scalar::<_, String>(
            "SELECT task_id FROM ( \
             SELECT tasks.id AS task_id, 0 AS alias FROM tasks \
             JOIN projects ON projects.id = tasks.project_id \
             WHERE projects.workspace_id = $1 AND projects.project_key = $2 AND tasks.number = $3 \
             AND projects.deleted_at IS NULL \
             UNION ALL \
             SELECT task_number_aliases.task_id, 1 FROM task_number_aliases \
             JOIN projects ON projects.id = task_number_aliases.project_id \
             WHERE projects.workspace_id = $1 AND projects.project_key = $2 \
             AND task_number_aliases.number = $3 AND projects.deleted_at IS NULL \
             ) ORDER BY alias LIMIT 1",
        )
        .bind(workspace_id.to_string())
        .bind(key)
        .bind(number)
        .fetch_optional(self.database.pool())
        .await?
        .map(parse_id)
        .transpose()?
        .ok_or(TaskError::NotFound)
    }

    pub async fn get_task(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
    ) -> Result<TaskRecord, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        // Edits of an open description reach `description_json` within seconds; reads see them now.
        if let Some(hub) = CollabHub::existing(&self.database) {
            hub.flush(DocKey::task(task_id)).await;
        }
        let sql = format!(
            "SELECT {} FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 \
             AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND {}",
            task_columns(self.database.backend(), true, scope),
            scope.project("tasks.project_id")
        );
        let row = sqlx::query(sqlx::AssertSqlSafe(sql))
            .bind(task_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_optional(self.database.pool())
            .await?
            .ok_or(TaskError::NotFound)?;
        let mut task = task_from_row(self.database.pool(), row).await?;
        task.ancestors = Some(sub_issues::ancestors(self.database.pool(), scope, task_id).await?);
        Ok(task)
    }

    pub async fn create_task(
        &self,
        workspace_id: Id,
        actor_id: Id,
        input: CreateTask,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskUpdateOutcome, TaskError> {
        self.insert_task(
            Id::new_v7(),
            workspace_id,
            actor_id,
            input,
            CreateMode::Interactive,
            request_id,
            now,
        )
        .await
    }

    /// Creates a task copied from another tool under a caller-chosen `id` (recorded before the
    /// call, so a restarted import can tell whether it already exists). Unlike `create_task` it
    /// notifies nobody (assignees, mentions) and runs no sub-issue automation: the source
    /// already decided each task's state. `source` keeps the source tool's dates, number,
    /// creator and ID (see [`ImportedTask`]). The audit record is written as usual.
    #[allow(clippy::too_many_arguments)]
    pub async fn import_task(
        &self,
        id: Id,
        workspace_id: Id,
        actor_id: Id,
        input: CreateTask,
        source: ImportedTask,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskRecord, TaskError> {
        self.insert_task(
            id,
            workspace_id,
            actor_id,
            input,
            CreateMode::Import(source),
            request_id,
            now,
        )
        .await
        .map(|outcome| outcome.task)
    }

    #[allow(clippy::too_many_arguments)]
    async fn insert_task(
        &self,
        id: Id,
        workspace_id: Id,
        actor_id: Id,
        input: CreateTask,
        mode: CreateMode,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskUpdateOutcome, TaskError> {
        let interactive = matches!(mode, CreateMode::Interactive);
        if input
            .due_start_at
            .is_some_and(|start| input.due_at.is_none_or(|end| start > end))
        {
            return Err(TaskError::Invalid {
                field: "due_start_at",
            });
        }
        validate_estimate(input.estimate)?;
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let scope = ProjectScope::of(&require_access_tx(&mut tx, workspace_id, actor_id).await?);
        if self
            .project_grant
            .as_ref()
            .is_some_and(|g| !g.contains(&input.project_id))
        {
            return Err(TaskError::NotFound);
        }
        // The new sub-issue joins its parent's tree, which task automation can change.
        if let Some(parent_id) = input.parent_task_id {
            self.check_project_grant(&mut tx, workspace_id, parent_id)
                .await?;
        }
        ensure_trial_capacity(&self.database, &mut tx, workspace_id, TrialLimit::Tasks, 1).await?;
        validate_project_status(
            &mut tx,
            scope,
            workspace_id,
            input.project_id,
            input.status_id,
        )
        .await?;
        if task_relations::status_category_in_tx(&mut tx, workspace_id, input.status_id).await?
            == task_relations::DUPLICATE
        {
            return Err(TaskError::Invalid { field: "status_id" });
        }
        validate_assignees(&mut tx, workspace_id, &input.assignee_ids).await?;
        validate_assignees_see_project(&mut tx, input.project_id, &input.assignee_ids).await?;
        validate_labels(&mut tx, workspace_id, input.project_id, &input.label_ids).await?;
        validate_plan(
            &mut tx,
            Plan::Milestone,
            input.project_id,
            input.milestone_id,
        )
        .await?;
        validate_plan(&mut tx, Plan::Cycle, input.project_id, input.cycle_id).await?;
        if let Some(parent_id) = input.parent_task_id {
            sub_issues::validate_parent_in_tx(&mut tx, scope, workspace_id, None, parent_id)
                .await?;
        }
        let source = match &mode {
            CreateMode::Import(source) => source.clone(),
            CreateMode::Interactive => ImportedTask::default(),
        };
        if let Some(creator_id) = source.creator_id {
            validate_member(&mut tx, workspace_id, creator_id, "creator_id").await?;
        }
        if let Some(number) = source.number {
            // Any task holds its number for good, trashed ones included (`tasks_project_number`).
            let taken: i64 = sqlx::query_scalar(
                "SELECT COUNT(*) FROM tasks WHERE project_id = $1 AND number = $2",
            )
            .bind(input.project_id.to_string())
            .bind(number)
            .fetch_one(&mut *tx)
            .await?;
            if taken > 0 {
                return Err(TaskError::Conflict);
            }
        }
        // A member named as the creator replaces the token's service account.
        let service_account = self
            .service_account()
            .filter(|_| source.creator_id.is_none());
        let blocks = insert_task_rows_in_tx(
            &mut tx,
            id,
            workspace_id,
            actor_id,
            service_account.map(|(id, _)| id),
            &input,
            &source,
            None,
            now,
        )
        .await?;
        let notifies = interactive && self.notifies();
        if let Some(blocks) = blocks.as_ref().filter(|_| notifies) {
            // everyone the new description mentions is newly mentioned
            notify_description_mentions(&mut tx, workspace_id, id, &[], blocks, actor_id, now)
                .await?;
        }
        if notifies {
            notify_users(
                &mut tx,
                workspace_id,
                actor_id,
                NotificationRequest {
                    kind: "task_assigned",
                    task_id: id,
                    comment_id: None,
                    recipients: &input.assignee_ids,
                },
                now,
            )
            .await?;
        }
        self.record_write(
            &mut tx,
            workspace_id,
            actor_id,
            ("task.created", "task"),
            id,
            request_id,
            json!({}),
            now,
        )
        .await?;
        // Rule A: a sub-issue created closed can complete its parent (an open one never does).
        let mut auto_closed = Vec::new();
        if interactive && let Some(parent_id) = input.parent_task_id {
            let actor = sub_issues::AutomationActor {
                workspace_id,
                actor_id,
                service_account: self.service_account(),
                request_id,
                now,
            };
            sub_issues::close_ancestors_in_tx(&mut tx, actor, parent_id, id, &mut auto_closed)
                .await?;
            // A recurring parent the new sub-issue closed repeats.
            task_recurrences::spawn_next_in_tx(&self.database, &mut tx, actor).await?;
        }
        let task = task_in_tx(&mut tx, scope, workspace_id, id, false).await?;
        tx.commit().await?;
        Ok(TaskUpdateOutcome { task, auto_closed })
    }

    pub async fn sync_github_work_item(
        &self,
        workspace_id: Id,
        actor_id: Id,
        issue: GithubWorkItem,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<Id, TaskError> {
        // A linked task's live description is replaced with the issue body in the transaction
        // below; its room is locked first.
        let linked: Option<String> = sqlx::query_scalar(
            "SELECT task_id FROM github_issue_links WHERE workspace_id = $1 AND repository = $2 AND issue_number = $3",
        )
        .bind(workspace_id.to_string())
        .bind(&issue.repository)
        .bind(issue.number)
        .fetch_optional(self.database.pool())
        .await?;
        let mut collab = match linked.map(parse_id).transpose()? {
            Some(task_id) => Some((
                task_id,
                CollabHub::of(&self.database)
                    .write(DocKey::task(task_id))
                    .await?,
            )),
            None => None,
        };
        let mut tx = self.database.immediate_transaction().await?;
        require_access_tx(&mut tx, workspace_id, actor_id).await?;
        // The repository's connection chose the project; the sync runs for it, not for a reader.
        let scope = ProjectScope::All;
        let (service_account_id, service_account_name) =
            github_service_account_in_tx(&mut tx, workspace_id, actor_id, now).await?;
        project_in_tx(&mut tx, scope, workspace_id, issue.project_id, false).await?;
        if issue.kind == "pull_request" {
            sqlx::query("DELETE FROM github_pull_links WHERE workspace_id = $1 AND repository = $2 AND pull_number = $3")
                .bind(workspace_id.to_string()).bind(&issue.repository).bind(issue.number)
                .execute(&mut *tx).await?;
        }
        let path = if issue.kind == "pull_request" {
            "pull"
        } else {
            "issues"
        };
        let issue_url = format!(
            "https://github.com/{}/{path}/{}",
            issue.repository, issue.number
        );
        let status_category = match (issue.kind, issue.state) {
            ("pull_request", "merged") | ("issue", "closed") => "completed",
            ("pull_request", "closed") => "cancelled",
            _ => "unstarted",
        };
        let existing = sqlx::query(
            "SELECT github_issue_links.task_id, github_issue_links.kind, tasks.project_id, tasks.status_id, tasks.deleted_at FROM github_issue_links JOIN tasks ON tasks.id = github_issue_links.task_id WHERE github_issue_links.workspace_id = $1 AND repository = $2 AND issue_number = $3",
        ).bind(workspace_id.to_string()).bind(&issue.repository).bind(issue.number).fetch_optional(&mut *tx).await?;
        if let Some(row) = &existing {
            let was_deleted = row.get::<Option<i64>, _>("deleted_at").is_some();
            let task_id = parse_id(row.get("task_id"))?;
            if was_deleted {
                ensure_trial_capacity(&self.database, &mut tx, workspace_id, TrialLimit::Tasks, 1)
                    .await?;
            }
            if parse_id(row.get("project_id"))? != issue.project_id
                || row.get::<String, _>("kind") != issue.kind
            {
                return Err(TaskError::IntegrationConflict);
            }
            let current_status_id: String = row.get("status_id");
            let status_id: String = if issue.state_changed || was_deleted {
                sqlx::query_scalar(
                        "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 AND category = $3 ORDER BY CASE WHEN lower(name) = 'done' THEN 0 ELSE 1 END, position, id LIMIT 1",
                    ).bind(workspace_id.to_string()).bind(row.get::<String, _>("project_id"))
                        .bind(status_category).fetch_optional(&mut *tx).await?
                        .unwrap_or_else(|| current_status_id.clone())
            } else {
                current_status_id.clone()
            };
            let leaves_duplicate = current_status_id != status_id
                && task_relations::status_category_in_tx(
                    &mut tx,
                    workspace_id,
                    parse_id(current_status_id)?,
                )
                .await?
                    == task_relations::DUPLICATE;
            let before = sub_issues::snapshot_in_tx(&mut tx, task_id).await?;
            // Spec §5: a task un-trashed while its parent is still in the trash comes back
            // top-level, as in `restore_task`.
            let orphaned_from = match before.as_ref().and_then(|before| before.parent_task_id) {
                Some(parent_id)
                    if was_deleted
                        && !sub_issues::task_is_live_in_tx(&mut tx, parent_id).await? =>
                {
                    Some(parent_id)
                }
                _ => None,
            };
            let stored_description: String =
                sqlx::query_scalar("SELECT description FROM tasks WHERE id = $1")
                    .bind(task_id.to_string())
                    .fetch_one(&mut *tx)
                    .await?;
            if stored_description != issue.description {
                let members = members(&mut *tx, workspace_id).await?;
                let blocks = sanitize_blocks_for(
                    &markdown_to_blocks(&issue.description, &members),
                    &task_policy(workspace_id, task_id),
                );
                sqlx::query("UPDATE tasks SET description_json = $1 WHERE id = $2")
                    .bind(Value::Array(blocks.clone()).to_string())
                    .bind(task_id.to_string())
                    .execute(&mut *tx)
                    .await?;
                if let Some((_, collab)) = collab.as_mut().filter(|(id, _)| *id == task_id) {
                    collab.replace(&mut tx, &blocks, actor_id, now).await?;
                }
            }
            let changed = sqlx::query(
                    "UPDATE tasks SET title = $1, description = $2, source_url = $3, status_id = $4, deleted_at = NULL, version = version + 1, updated_at = $5 WHERE id = $6 AND workspace_id = $7 AND (deleted_at IS NOT NULL OR title != $8 OR description != $9 OR source_url IS DISTINCT FROM $10 OR status_id != $11)",
                ).bind(&issue.title).bind(&issue.description).bind(&issue_url).bind(&status_id).bind(now.as_millis())
                    .bind(task_id.to_string()).bind(workspace_id.to_string())
                    .bind(&issue.title).bind(&issue.description).bind(&issue_url).bind(&status_id).execute(&mut *tx).await?;
            if let Some(parent_id) = orphaned_from {
                // The UPDATE above always ran (the task was in the trash) and bumped the version.
                sqlx::query("UPDATE tasks SET parent_task_id = NULL WHERE id = $1")
                    .bind(task_id.to_string())
                    .execute(&mut *tx)
                    .await?;
                let from_project_id =
                    sub_issues::project_id_of_in_tx(&mut tx, Some(parent_id)).await?;
                audit::record(
                    &mut tx,
                    workspace_id,
                    None,
                    "task.parent_changed",
                    AuditOutcome::Success,
                    "task",
                    Some(task_id),
                    request_id,
                    json!({
                        "from": parent_id,
                        "to": Value::Null,
                        "from_project_id": from_project_id,
                        "to_project_id": Value::Null,
                        "actor_service_account_id": service_account_id,
                        "actor_service_account_name": service_account_name,
                    }),
                    now,
                )
                .await?;
            }
            if leaves_duplicate {
                task_relations::delete_duplicate_relation_in_tx(
                    &mut tx,
                    workspace_id,
                    RelationActor {
                        user_id: actor_id,
                        service_account: Some((service_account_id, &service_account_name)),
                    },
                    task_id,
                    request_id,
                    now,
                )
                .await?;
            }
            if changed.rows_affected() > 0 {
                record_principal_mutation(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    Some((service_account_id, &service_account_name)),
                    if was_deleted {
                        "task.restored"
                    } else {
                        "task.updated"
                    },
                    "task",
                    task_id,
                    request_id,
                    now,
                )
                .await?;
            }
            // Spec §4: the automation follows every write path, GitHub's included.
            let after = sub_issues::snapshot_in_tx(&mut tx, task_id).await?;
            let actor = sub_issues::AutomationActor {
                workspace_id,
                actor_id,
                service_account: Some((service_account_id, &service_account_name)),
                request_id,
                now,
            };
            if let (Some(before), Some(after)) = (before, after) {
                let mut auto_closed = Vec::new();
                sub_issues::run_automation_in_tx(
                    &mut tx,
                    actor,
                    task_id,
                    &before,
                    &after,
                    &mut auto_closed,
                )
                .await?;
            }
            task_recurrences::spawn_next_in_tx(&self.database, &mut tx, actor).await?;
            let resumed = sqlx::query("UPDATE github_issue_links SET sync_paused = 0, pull_state = $1 WHERE task_id = $2 AND (sync_paused != 0 OR pull_state IS DISTINCT FROM $3)")
                    .bind(issue.state)
                    .bind(task_id.to_string())
                    .bind(issue.state)
                    .execute(&mut *tx)
                    .await?;
            if resumed.rows_affected() > 0 && changed.rows_affected() == 0 {
                record_principal_mutation(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    Some((service_account_id, &service_account_name)),
                    "github.work_item.link.updated",
                    "task",
                    task_id,
                    request_id,
                    now,
                )
                .await?;
            }
            tx.commit().await?;
            if let Some((_, collab)) = collab {
                collab.commit();
            }
            return Ok(task_id);
        }
        ensure_trial_capacity(&self.database, &mut tx, workspace_id, TrialLimit::Tasks, 1).await?;
        let status_id: String = sqlx::query_scalar(
            "SELECT id FROM task_statuses WHERE workspace_id = $1 AND project_id = $2 AND category <> 'duplicate' ORDER BY CASE WHEN category = $3 THEN 0 WHEN category = 'unstarted' THEN 1 ELSE 2 END, CASE WHEN lower(name) = 'done' THEN 0 ELSE 1 END, position, id LIMIT 1",
        ).bind(workspace_id.to_string()).bind(issue.project_id.to_string())
            .bind(status_category)
            .fetch_optional(&mut *tx).await?.ok_or(TaskError::NotFound)?;
        let label_id = if let Some(id) = sqlx::query_scalar::<_, String>(
            "SELECT id FROM labels WHERE workspace_id = $1 AND project_id = $2 AND lower(name) = 'github' ORDER BY id LIMIT 1",
        ).bind(workspace_id.to_string()).bind(issue.project_id.to_string()).fetch_optional(&mut *tx).await? {
            id
        } else {
            let id = Id::new_v7();
            sqlx::query("INSERT INTO labels (id, workspace_id, project_id, name, color, version, created_at, updated_at) VALUES ($1, $2, $3, 'GitHub', '#6e7681', 0, $4, $5)")
                .bind(id.to_string()).bind(workspace_id.to_string()).bind(issue.project_id.to_string()).bind(now.as_millis()).bind(now.as_millis()).execute(&mut *tx).await?;
            record_principal_mutation(&mut tx, workspace_id, actor_id,
                Some((service_account_id, &service_account_name)),
                "label.created", "label", id, request_id, now).await?;
            id.to_string()
        };
        let task_id = Id::new_v7();
        let position: i64 = sqlx::query_scalar(
            "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL",
        ).bind(workspace_id.to_string()).bind(issue.project_id.to_string()).bind(&status_id).fetch_one(&mut *tx).await?;
        sqlx::query("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, source_url, priority, position, creator_id, creator_service_account_id, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'none', $8, $9, $10, 0, $11, $12)")
            .bind(task_id.to_string()).bind(workspace_id.to_string()).bind(issue.project_id.to_string())
            .bind(&status_id).bind(&issue.title).bind(&issue.description).bind(&issue_url).bind(position)
            .bind(actor_id.to_string()).bind(service_account_id.to_string())
            .bind(now.as_millis()).bind(now.as_millis()).execute(&mut *tx).await?;
        sqlx::query("INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)")
            .bind(task_id.to_string())
            .bind(&label_id)
            .execute(&mut *tx)
            .await?;
        sqlx::query("INSERT INTO github_issue_links (workspace_id, repository, issue_number, task_id, kind, pull_state) VALUES ($1, $2, $3, $4, $5, $6)")
            .bind(workspace_id.to_string()).bind(&issue.repository).bind(issue.number)
            .bind(task_id.to_string()).bind(issue.kind).bind(issue.state).execute(&mut *tx).await?;
        record_principal_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            Some((service_account_id, &service_account_name)),
            "task.created",
            "task",
            task_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(task_id)
    }

    pub async fn create_discord_task(
        &self,
        workspace_id: Id,
        actor_id: Id,
        service_account_id: Option<Id>,
        input: DiscordTask,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(TaskRecord, bool), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        // The Discord connection chose the project; the task is created for it.
        let scope = ProjectScope::All;
        let service_account_name = if let Some(service_account_id) = service_account_id {
            let name = sqlx::query_scalar::<_, String>(
                "SELECT name FROM service_accounts WHERE id = $1 AND workspace_id = $2 AND disabled_at IS NULL",
            )
            .bind(service_account_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_optional(&mut *tx)
            .await?;
            Some(name.ok_or(TaskError::NotFound)?)
        } else {
            require_access_tx(&mut tx, workspace_id, actor_id).await?;
            None
        };

        if let Some(row) = sqlx::query(
            "SELECT integration_events.task_id, integration_events.payload_hash, tasks.deleted_at \
             FROM integration_events \
             JOIN tasks ON tasks.id = integration_events.task_id \
             WHERE integration_events.workspace_id = $1 AND integration_events.provider = 'discord' AND integration_events.external_event_id = $2",
        )
        .bind(workspace_id.to_string())
        .bind(&input.event_id)
        .fetch_optional(&mut *tx)
        .await?
        {
            let task_id = parse_id(row.get("task_id"))?;
            if row.get::<Option<i64>, _>("deleted_at").is_some() {
                sqlx::query(
                    "DELETE FROM integration_events WHERE workspace_id = $1 AND provider = 'discord' AND external_event_id = $2",
                )
                .bind(workspace_id.to_string())
                .bind(&input.event_id)
                .execute(&mut *tx)
                .await?;
            } else {
                if row.get::<Vec<u8>, _>("payload_hash") != input.payload_hash {
                    return Err(TaskError::IntegrationConflict);
                }
                let task = task_in_tx(&mut tx, scope, workspace_id, task_id, false).await?;
                tx.commit().await?;
                return Ok((task, false));
            }
        }

        project_in_tx(&mut tx, scope, workspace_id, input.project_id, false).await?;
        ensure_trial_capacity(&self.database, &mut tx, workspace_id, TrialLimit::Tasks, 1).await?;
        let status_id =
            task_relations::default_status_id_in_tx(&mut tx, workspace_id, input.project_id)
                .await?
                .ok_or(TaskError::NotFound)?;

        let existing_label = sqlx::query_scalar::<_, String>(
            "SELECT id FROM labels WHERE workspace_id = $1 AND project_id = $2 AND lower(name) = 'discord' ORDER BY id LIMIT 1",
        )
        .bind(workspace_id.to_string())
        .bind(input.project_id.to_string())
        .fetch_optional(&mut *tx)
        .await?;
        let label_id = if let Some(id) = existing_label {
            parse_id(id)?
        } else {
            let id = Id::new_v7();
            sqlx::query("INSERT INTO labels (id, workspace_id, project_id, name, color, version, created_at, updated_at) VALUES ($1, $2, $3, 'Discord', '#5865F2', 0, $4, $5)")
                .bind(id.to_string()).bind(workspace_id.to_string()).bind(input.project_id.to_string()).bind(now.as_millis()).bind(now.as_millis()).execute(&mut *tx).await?;
            record_principal_mutation(
                &mut tx,
                workspace_id,
                actor_id,
                service_account_id.zip(service_account_name.as_deref()),
                "label.created",
                "label",
                id,
                request_id,
                now,
            )
            .await?;
            id
        };

        let task_id = Id::new_v7();
        let position = sqlx::query_scalar::<_, i64>(
            "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL",
        )
        .bind(workspace_id.to_string()).bind(input.project_id.to_string()).bind(status_id.to_string())
        .fetch_one(&mut *tx).await?;
        sqlx::query(
            "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, source_url, priority, position, creator_id, creator_service_account_id, version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'none', $8, $9, $10, 0, $11, $12)",
        )
        .bind(task_id.to_string()).bind(workspace_id.to_string()).bind(input.project_id.to_string()).bind(status_id.to_string())
        .bind(&input.title).bind(&input.description).bind(&input.source_url).bind(position).bind(actor_id.to_string()).bind(service_account_id.map(|id| id.to_string())).bind(now.as_millis()).bind(now.as_millis())
        .execute(&mut *tx).await?;
        sqlx::query("INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)")
            .bind(task_id.to_string())
            .bind(label_id.to_string())
            .execute(&mut *tx)
            .await?;
        sqlx::query("INSERT INTO integration_events (workspace_id, provider, external_event_id, payload_hash, task_id, created_at) VALUES ($1, 'discord', $2, $3, $4, $5)")
            .bind(workspace_id.to_string()).bind(&input.event_id).bind(input.payload_hash.to_vec()).bind(task_id.to_string()).bind(now.as_millis())
            .execute(&mut *tx).await?;
        record_principal_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            service_account_id.zip(service_account_name.as_deref()),
            "task.created",
            "task",
            task_id,
            request_id,
            now,
        )
        .await?;
        let task = task_in_tx(&mut tx, scope, workspace_id, task_id, false).await?;
        tx.commit().await?;
        Ok((task, true))
    }

    pub async fn update_task(
        &self,
        workspace_id: Id,
        actor_id: Id,
        update: &TaskUpdate,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskUpdateOutcome, TaskError> {
        // The description's live document is replaced in the same transaction (room lock first).
        let mut collab = match update.changes.changes_description() {
            true => Some(
                CollabHub::of(&self.database)
                    .write(DocKey::task(update.id))
                    .await?,
            ),
            false => None,
        };
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let scope = ProjectScope::of(&require_access_tx(&mut tx, workspace_id, actor_id).await?);
        self.check_project_grant(&mut tx, workspace_id, update.id)
            .await?;
        // A new parent joins its tree to the task's tree.
        if let Some(Some(parent_id)) = update.changes.parent_task_id {
            self.check_project_grant(&mut tx, workspace_id, parent_id)
                .await?;
        }
        let before = sub_issues::snapshot_in_tx(&mut tx, update.id).await?;
        let task_before = task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?;
        // Read after the description's pending co-edits were stored (the room lock above).
        let update = &TaskUpdate {
            expected_version: self.expected_version(update.expected_version, &task_before)?,
            ..update.clone()
        };
        let blocks = update_task_in_tx(
            &mut tx,
            scope,
            workspace_id,
            actor_id,
            update,
            request_id,
            now,
            self.notifies(),
        )
        .await?;
        if let (Some(collab), Some(blocks)) = (collab.as_mut(), &blocks) {
            collab.replace(&mut tx, blocks, actor_id, now).await?;
        }
        let after = sub_issues::snapshot_in_tx(&mut tx, update.id).await?;
        let task_after = task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?;
        self.record_write(
            &mut tx,
            workspace_id,
            actor_id,
            ("task.updated", "task"),
            update.id,
            request_id,
            json!({ "changes": updated_fields(update, &task_before, &task_after) }),
            now,
        )
        .await?;
        let mut auto_closed = Vec::new();
        let actor = sub_issues::AutomationActor {
            workspace_id,
            actor_id,
            service_account: self.service_account(),
            request_id,
            now,
        };
        // An import write runs no automation: the source already decided each task's state.
        if let (Some(before), Some(after), false) = (before, after, self.importing) {
            sub_issues::run_automation_in_tx(
                &mut tx,
                actor,
                update.id,
                &before,
                &after,
                &mut auto_closed,
            )
            .await?;
        }
        if !self.importing {
            task_recurrences::spawn_next_in_tx(&self.database, &mut tx, actor).await?;
        }
        // Re-read: the automation may have changed this task's sub-issue counts.
        let task = task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?;
        tx.commit().await?;
        if let Some(collab) = collab {
            collab.commit();
        }
        Ok(TaskUpdateOutcome { task, auto_closed })
    }

    /// Replaces `from` with `to` among the assignees of each task, in the caller's transaction
    /// and without notifications: Settings → Import gives all tasks of an imported person to a
    /// member at once, and one notification per task would bury them. Skips deleted tasks and
    /// tasks with another assignee who left the workspace. Returns how many tasks changed.
    #[allow(clippy::too_many_arguments)]
    pub(crate) async fn swap_assignee_in_tx(
        &self,
        tx: &mut Transaction<'_, Any>,
        workspace_id: Id,
        actor_id: Id,
        task_ids: &[Id],
        (from, to): (Option<Id>, Option<Id>),
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<u32, TaskError> {
        // An import's own tasks, whatever project the importing member sees.
        let scope = ProjectScope::All;
        let mut changed = 0;
        for &task_id in task_ids {
            let before = match task_in_tx(tx, scope, workspace_id, task_id, false).await {
                Ok(task) => task,
                Err(TaskError::NotFound) => continue,
                Err(error) => return Err(error),
            };
            let mut assignees: Vec<Id> = before
                .assignee_ids
                .iter()
                .copied()
                .filter(|id| Some(*id) != from)
                .collect();
            if let Some(to) = to
                && !assignees.contains(&to)
            {
                assignees.push(to);
            }
            if assignees.len() == before.assignee_ids.len()
                && assignees.iter().all(|id| before.assignee_ids.contains(id))
            {
                continue;
            }
            let update = TaskUpdate {
                id: task_id,
                expected_version: before.version,
                changes: TaskChanges {
                    assignee_ids: Some(assignees),
                    ..TaskChanges::default()
                },
            };
            // Validation fails before any write, so the transaction stays usable.
            match update_task_in_tx(
                tx,
                scope,
                workspace_id,
                actor_id,
                &update,
                request_id,
                now,
                false,
            )
            .await
            {
                Ok(_) => {}
                Err(TaskError::Invalid {
                    field: "assignee_ids",
                }) => continue,
                Err(error) => return Err(error),
            }
            let after = task_in_tx(tx, scope, workspace_id, task_id, false).await?;
            self.record_write(
                tx,
                workspace_id,
                actor_id,
                ("task.updated", "task"),
                task_id,
                request_id,
                json!({ "changes": updated_fields(&update, &before, &after) }),
                now,
            )
            .await?;
            changed += 1;
        }
        Ok(changed)
    }

    pub async fn bulk_update_tasks(
        &self,
        workspace_id: Id,
        actor_id: Id,
        updates: &[TaskUpdate],
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<BulkUpdateOutcome, TaskError> {
        self.update_many_tasks(
            workspace_id,
            actor_id,
            updates,
            "task.bulk_updated",
            request_id,
            now,
        )
        .await
    }

    async fn update_many_tasks(
        &self,
        workspace_id: Id,
        actor_id: Id,
        updates: &[TaskUpdate],
        action: &str,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<BulkUpdateOutcome, TaskError> {
        // Live descriptions are replaced in the same transaction; rooms are locked first, in id
        // order (a BTreeMap), so two bulk writes never wait on each other's rooms.
        let mut collabs: std::collections::BTreeMap<Id, CollabWrite> =
            std::collections::BTreeMap::new();
        let mut ids: Vec<Id> = updates
            .iter()
            .filter(|update| update.changes.changes_description())
            .map(|update| update.id)
            .collect();
        ids.sort_unstable();
        ids.dedup();
        for id in ids {
            collabs.insert(
                id,
                CollabHub::of(&self.database)
                    .write(DocKey::task(id))
                    .await?,
            );
        }
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let scope = ProjectScope::of(&require_access_tx(&mut tx, workspace_id, actor_id).await?);
        // Each item's before/after pair brackets its own write only; the automation runs after
        // every write, so its result never depends on the order of the items.
        let mut snapshots = Vec::with_capacity(updates.len());
        for update in updates {
            // As in `update_task`: an API token writes only trees of its projects.
            self.check_project_grant(&mut tx, workspace_id, update.id)
                .await?;
            if let Some(Some(parent_id)) = update.changes.parent_task_id {
                self.check_project_grant(&mut tx, workspace_id, parent_id)
                    .await?;
            }
            let before = sub_issues::snapshot_in_tx(&mut tx, update.id).await?;
            let task_before = task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?;
            let update = &TaskUpdate {
                expected_version: self.expected_version(update.expected_version, &task_before)?,
                ..update.clone()
            };
            let blocks = update_task_in_tx(
                &mut tx,
                scope,
                workspace_id,
                actor_id,
                update,
                request_id,
                now,
                self.notifies(),
            )
            .await?;
            if let (Some(collab), Some(blocks)) = (collabs.get_mut(&update.id), &blocks) {
                collab.replace(&mut tx, blocks, actor_id, now).await?;
            }
            let after = sub_issues::snapshot_in_tx(&mut tx, update.id).await?;
            snapshots.push(before.zip(after));
            // The task's own activity feed shows what changed (a reorder alone changes nothing it shows).
            let task_after = task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?;
            let changes = updated_fields(update, &task_before, &task_after);
            if changes.as_object().is_some_and(|fields| !fields.is_empty()) {
                self.record_write(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    ("task.updated", "task"),
                    update.id,
                    request_id,
                    json!({ "changes": changes }),
                    now,
                )
                .await?;
            }
        }
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            action,
            "workspace",
            workspace_id,
            request_id,
            now,
        )
        .await?;
        // Every item is written before the automation runs, so closing a parent together with
        // its children never leaves a later item with a stale version.
        let actor = sub_issues::AutomationActor {
            workspace_id,
            actor_id,
            service_account: self.service_account(),
            request_id,
            now,
        };
        let mut auto_closed = Vec::new();
        for (update, snapshot) in updates.iter().zip(&snapshots) {
            // An import write runs no automation, as in `update_task`.
            if let (Some((before, after)), false) = (snapshot, self.importing) {
                sub_issues::run_automation_in_tx(
                    &mut tx,
                    actor,
                    update.id,
                    before,
                    after,
                    &mut auto_closed,
                )
                .await?;
            }
        }
        task_recurrences::spawn_next_in_tx(&self.database, &mut tx, actor).await?;
        let mut tasks = Vec::with_capacity(updates.len());
        for update in updates {
            tasks.push(task_in_tx(&mut tx, scope, workspace_id, update.id, false).await?);
        }
        tx.commit().await?;
        for collab in collabs.into_values() {
            collab.commit();
        }
        Ok(BulkUpdateOutcome { tasks, auto_closed })
    }

    pub async fn reorder_tasks(
        &self,
        workspace_id: Id,
        actor_id: Id,
        items: &[(Id, u64, i64)],
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<Vec<TaskRecord>, TaskError> {
        let updates = items
            .iter()
            .map(|&(id, expected_version, position)| TaskUpdate {
                id,
                expected_version,
                changes: TaskChanges {
                    position: Some(position),
                    ..TaskChanges::default()
                },
            })
            .collect::<Vec<_>>();
        self.update_many_tasks(
            workspace_id,
            actor_id,
            &updates,
            "task.reordered",
            request_id,
            now,
        )
        .await
        .map(|outcome| outcome.tasks)
    }

    pub async fn delete_task(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let scope = ProjectScope::of(&require_access_tx(&mut tx, workspace_id, actor_id).await?);
        self.check_project_grant(&mut tx, workspace_id, task_id)
            .await?;
        let current = task_in_tx(&mut tx, scope, workspace_id, task_id, false).await?;
        self.trash_in_tx(
            &mut tx,
            workspace_id,
            actor_id,
            &current,
            expected_version,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        // Open task descriptions re-check access (closed while the task is in the trash).
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        Ok(())
    }

    /// Deletes a task forever with the sub-issues that were trashed with it, as the trash
    /// retention purge does after 30 days. A live task needs `expected_version` and is first
    /// moved to the trash with its live sub-issues, like [`Self::delete_task`]. A task in the
    /// trash cannot change, so its version is not checked. Like teamspace pages, it takes a
    /// workspace owner or admin. Without `expected_version` only a task in the trash is deleted
    /// ([`TaskError::TaskNotTrashed`] otherwise).
    #[allow(clippy::too_many_arguments)]
    pub async fn purge_task(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        expected_version: Option<u64>,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_access_tx(&mut tx, workspace_id, actor_id).await?;
        let scope = ProjectScope::of(&actor);
        self.check_project_grant(&mut tx, workspace_id, task_id)
            .await?;
        let task = match task_in_tx(&mut tx, scope, workspace_id, task_id, false).await {
            Err(TaskError::NotFound) => {
                task_in_tx(&mut tx, scope, workspace_id, task_id, true).await?
            }
            result => result?,
        };
        if !actor.can_purge_task(task.project_id) {
            return Err(TaskError::Forbidden);
        }
        let deleted_at = match (task.deleted_at, expected_version) {
            (Some(deleted_at), _) => deleted_at.as_millis(),
            (None, None) => return Err(TaskError::TaskNotTrashed),
            (None, Some(expected_version)) => {
                self.trash_in_tx(
                    &mut tx,
                    workspace_id,
                    actor_id,
                    &task,
                    expected_version,
                    request_id,
                    now,
                )
                .await?;
                now.as_millis()
            }
        };
        let batch = sub_issues::trashed_with(&mut *tx, task_id, deleted_at).await?;
        for id in std::iter::once(task_id).chain(batch.iter().copied()) {
            purge_task_in_tx(&mut tx, &id.to_string(), now).await?;
        }
        self.record_write(
            &mut tx,
            workspace_id,
            actor_id,
            ("task.purged", "task"),
            task_id,
            request_id,
            json!({"tasks": batch.len() + 1}),
            now,
        )
        .await?;
        tx.commit().await?;
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        Ok(())
    }

    /// Moves the live task `current` and its live sub-issues to the trash.
    #[allow(clippy::too_many_arguments)]
    async fn trash_in_tx(
        &self,
        tx: &mut Transaction<'_, Any>,
        workspace_id: Id,
        actor_id: Id,
        current: &TaskRecord,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let task_id = current.id;
        let expected_version = self.expected_version(expected_version, current)?;
        let descendants = sub_issues::live_descendants(&mut **tx, task_id).await?;
        sqlx::query("UPDATE tasks SET deleted_at = $1, version = version + 1, updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NULL AND version = $5")
            .bind(now.as_millis()).bind(now.as_millis()).bind(task_id.to_string()).bind(workspace_id.to_string()).bind(expected_version as i64).execute(&mut **tx).await?;
        for id in &descendants {
            sqlx::query("UPDATE tasks SET deleted_at = $1, version = version + 1, updated_at = $2 WHERE id = $3 AND deleted_at IS NULL")
                .bind(now.as_millis())
                .bind(now.as_millis())
                .bind(id.to_string())
                .execute(&mut **tx)
                .await?;
        }
        for id in std::iter::once(task_id).chain(descendants.iter().copied()) {
            self.record_write(
                tx,
                workspace_id,
                actor_id,
                ("task.deleted", "task"),
                id,
                request_id,
                json!({}),
                now,
            )
            .await?;
        }
        // Rule A: trashing the last open child may complete the parent. DELETE answers 204, so
        // the auto-closed list is not returned.
        if let Some(parent_id) = current.parent_task_id {
            let actor = sub_issues::AutomationActor {
                workspace_id,
                actor_id,
                service_account: self.service_account(),
                request_id,
                now,
            };
            let mut auto_closed = Vec::new();
            sub_issues::close_ancestors_in_tx(tx, actor, parent_id, task_id, &mut auto_closed)
                .await?;
        }
        Ok(())
    }

    pub async fn restore_task(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<TaskRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let scope = ProjectScope::of(&require_access_tx(&mut tx, workspace_id, actor_id).await?);
        let current = task_in_tx(&mut tx, scope, workspace_id, task_id, true).await?;
        if current.deleted_at.is_none_or(|deleted| {
            deleted.as_millis() <= now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS)
        }) {
            return Err(TaskError::NotFound);
        }
        check_version(expected_version, current.version, &current)?;
        validate_project_status(
            &mut tx,
            scope,
            workspace_id,
            current.project_id,
            current.status_id,
        )
        .await?;
        let deleted_at = current
            .deleted_at
            .map(TimestampMillis::as_millis)
            .ok_or(TaskError::NotFound)?;
        let descendants = sub_issues::trashed_with(&mut *tx, task_id, deleted_at).await?;
        let restored = i64::try_from(descendants.len())
            .unwrap_or(i64::MAX)
            .saturating_add(1);
        ensure_trial_capacity(
            &self.database,
            &mut tx,
            workspace_id,
            TrialLimit::Tasks,
            restored,
        )
        .await?;
        // A task restored while its parent is still in the trash comes back top-level.
        let parent_task_id = match current.parent_task_id {
            Some(parent_id) => sub_issues::task_is_live_in_tx(&mut tx, parent_id)
                .await?
                .then_some(parent_id),
            None => None,
        };
        sqlx::query("UPDATE tasks SET deleted_at = NULL, parent_task_id = $1, version = version + 1, updated_at = $2 WHERE id = $3 AND workspace_id = $4 AND deleted_at IS NOT NULL AND version = $5")
            .bind(parent_task_id.map(|id| id.to_string())).bind(now.as_millis()).bind(task_id.to_string()).bind(workspace_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await?;
        for id in &descendants {
            sqlx::query("UPDATE tasks SET deleted_at = NULL, version = version + 1, updated_at = $1 WHERE id = $2 AND deleted_at = $3")
                .bind(now.as_millis())
                .bind(id.to_string())
                .bind(deleted_at)
                .execute(&mut *tx)
                .await?;
        }
        for id in std::iter::once(task_id).chain(descendants.iter().copied()) {
            record_mutation(
                &mut tx,
                workspace_id,
                actor_id,
                "task.restored",
                "task",
                id,
                request_id,
                now,
            )
            .await?;
        }
        if parent_task_id != current.parent_task_id {
            // The trashed parent's project, so the activity feed can build its identifier even
            // though the parent itself is not visible.
            let from_project_id =
                sub_issues::project_id_of_in_tx(&mut tx, current.parent_task_id).await?;
            audit::record(
                &mut tx,
                workspace_id,
                Some(actor_id),
                "task.parent_changed",
                AuditOutcome::Success,
                "task",
                Some(task_id),
                request_id,
                json!({
                    "from": current.parent_task_id,
                    "to": Value::Null,
                    "from_project_id": from_project_id,
                    "to_project_id": Value::Null,
                }),
                now,
            )
            .await?;
        }
        let task = task_in_tx(&mut tx, scope, workspace_id, task_id, false).await?;
        tx.commit().await?;
        // Open task descriptions re-check access (closed while the task is in the trash).
        CollabHub::revalidate_database(&self.database, Some(workspace_id));
        Ok(task)
    }

    pub async fn task_trash(
        &self,
        workspace_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
        now: TimestampMillis,
    ) -> Result<Page<TaskRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        let fingerprint = format!("task-trash:{workspace_id}");
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(format!(
            "SELECT {} FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = ",
            task_columns(self.database.backend(), false, scope)
        ));
        query
            .push_bind(workspace_id.to_string())
            .push(" AND tasks.deleted_at > ")
            .push_bind(now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS))
            .push(" AND projects.deleted_at IS NULL AND ")
            .push(scope.project("tasks.project_id"));
        if let Some((deleted_at, id)) = after {
            query
                .push(" AND (tasks.deleted_at < ")
                .push_bind(deleted_at)
                .push(" OR (tasks.deleted_at = ")
                .push_bind(deleted_at)
                .push(" AND tasks.id < ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY tasks.deleted_at DESC, tasks.id DESC LIMIT ")
            .push_bind((limit + 1) as i64);
        let rows = query.build().fetch_all(self.database.pool()).await?;
        let mut items = Vec::with_capacity(rows.len());
        for row in rows {
            items.push(task_from_row(self.database.pool(), row).await?);
        }
        let mut page = finish_page(items, limit, &fingerprint, |task| {
            vec![
                task.deleted_at
                    .map_or(0, TimestampMillis::as_millis)
                    .to_string(),
                task.id.to_string(),
            ]
        })?;
        let ids: Vec<Id> = page.items.iter().map(|task| task.id).collect();
        let counts = sub_issues::trashed_with_counts(self.database.pool(), &ids).await?;
        for task in &mut page.items {
            task.trashed_descendant_count = Some(counts.get(&task.id).copied().unwrap_or(0));
        }
        Ok(page)
    }

    /// A task the trash shows, for its preview: trashed itself, or in a trashed project, within
    /// the retention period.
    pub async fn trashed_task(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        now: TimestampMillis,
    ) -> Result<TrashedTask, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        let cutoff = now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS);
        let sql = format!(
            "SELECT {} FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 \
             AND ((tasks.deleted_at > $3 AND projects.deleted_at IS NULL) OR projects.deleted_at > $4) AND {}",
            task_columns(self.database.backend(), true, scope),
            scope.project("tasks.project_id")
        );
        let row = sqlx::query(sqlx::AssertSqlSafe(sql))
            .bind(task_id.to_string())
            .bind(workspace_id.to_string())
            .bind(cutoff)
            .bind(cutoff)
            .fetch_optional(self.database.pool())
            .await?
            .ok_or(TaskError::NotFound)?;
        let task = task_from_row(self.database.pool(), row).await?;
        self.require_granted_project(task.project_id)?;
        let deleted_by = match task.deleted_at {
            Some(deleted_at) => {
                deleted_by(
                    self.database.pool(),
                    workspace_id,
                    ("task.deleted", "task"),
                    task_id,
                    deleted_at,
                )
                .await?
            }
            None => None,
        };
        let pool = self.database.pool();
        let status = status_from_row(
            sqlx::query("SELECT id, workspace_id, project_id, name, description, color, category, position, version FROM task_statuses WHERE id = $1")
                .bind(task.status_id.to_string())
                .fetch_one(pool)
                .await?,
        )?;
        let labels = sqlx::query(
            "SELECT id, workspace_id, project_id, name, color, version FROM labels \
             WHERE id IN (SELECT label_id FROM task_labels WHERE task_id = $1) ORDER BY name, id",
        )
        .bind(task_id.to_string())
        .fetch_all(pool)
        .await?
        .into_iter()
        .map(label_from_row)
        .collect::<Result<_, _>>()?;
        Ok(TrashedTask {
            task,
            status,
            labels,
            deleted_by,
        })
    }

    /// A project in the trash within the retention period, for its preview.
    pub async fn trashed_project(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        now: TimestampMillis,
    ) -> Result<TrashedProject, TaskError> {
        let project = self
            .trashed_project_record(workspace_id, project_id, actor_id, now)
            .await?;
        let deleted_by = match project.deleted_at {
            Some(deleted_at) => {
                deleted_by(
                    self.database.pool(),
                    workspace_id,
                    ("project.deleted", "project"),
                    project_id,
                    deleted_at,
                )
                .await?
            }
            None => None,
        };
        let statuses = sqlx::query(
            "SELECT id, workspace_id, project_id, name, description, color, category, position, version \
             FROM task_statuses WHERE project_id = $1 ORDER BY position, id",
        )
        .bind(project_id.to_string())
        .fetch_all(self.database.pool())
        .await?
        .into_iter()
        .map(status_from_row)
        .collect::<Result<_, _>>()?;
        Ok(TrashedProject {
            project,
            statuses,
            deleted_by,
        })
    }

    /// The tasks of a trashed project (whatever their own `deleted_at`), by number.
    pub async fn trashed_project_tasks(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
        now: TimestampMillis,
    ) -> Result<Page<TaskRecord>, TaskError> {
        self.trashed_project_record(workspace_id, project_id, actor_id, now)
            .await?;
        let scope = self.project_scope(workspace_id, actor_id).await?;
        let fingerprint = format!("trashed-project-tasks:{project_id}");
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(format!(
            "SELECT {} FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.project_id = ",
            task_columns(self.database.backend(), false, scope)
        ));
        query.push_bind(project_id.to_string());
        if let Some((number, id)) = after {
            query
                .push(" AND (tasks.number > ")
                .push_bind(number)
                .push(" OR (tasks.number = ")
                .push_bind(number)
                .push(" AND tasks.id > ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY tasks.number, tasks.id LIMIT ")
            .push_bind((limit + 1) as i64);
        let rows = query.build().fetch_all(self.database.pool()).await?;
        let mut items = Vec::with_capacity(rows.len());
        for row in rows {
            items.push(task_from_row(self.database.pool(), row).await?);
        }
        finish_page(items, limit, &fingerprint, |task| {
            vec![task.number.to_string(), task.id.to_string()]
        })
    }

    async fn trashed_project_record(
        &self,
        workspace_id: Id,
        project_id: Id,
        actor_id: Id,
        now: TimestampMillis,
    ) -> Result<ProjectRecord, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        self.require_granted_project(project_id)?;
        let row = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT id, workspace_id, name, COALESCE(restore_project_key, project_key) AS project_key, color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, (SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at \
             FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at > $3 AND {}",
            scope.project("projects.id")
        )))
        .bind(project_id.to_string())
        .bind(workspace_id.to_string())
        .bind(now.as_millis().saturating_sub(TRASH_RETENTION_MILLIS))
        .fetch_optional(self.database.pool())
        .await?
        .ok_or(TaskError::NotFound)?;
        project_from_row(row)
    }

    /// The projects an API token was granted; `None` without a token grant.
    pub(super) fn granted_projects(&self) -> Option<&[Id]> {
        self.project_grant.as_deref()
    }

    /// An API token reads only the projects it was granted.
    pub(super) fn require_granted_project(&self, project_id: Id) -> Result<(), TaskError> {
        if self
            .project_grant
            .as_ref()
            .is_some_and(|grant| !grant.contains(&project_id))
        {
            return Err(TaskError::NotFound);
        }
        Ok(())
    }

    pub async fn comment(
        &self,
        workspace_id: Id,
        task_id: Id,
        comment_id: Id,
        actor_id: Id,
    ) -> Result<CommentRecord, TaskError> {
        let mut tx = self.database.pool().begin().await?;
        let actor = require_task_tx(&mut tx, workspace_id, task_id, actor_id).await?;
        comment_in_tx(&mut tx, workspace_id, task_id, comment_id, &actor).await
    }

    pub async fn comments(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<CommentRecord>, TaskError> {
        let actor = require_access(self.database.pool(), workspace_id, actor_id).await?;
        self.get_task(workspace_id, task_id, actor_id).await?;
        let fingerprint = format!("comments:{task_id}");
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT task_comments.id, task_comments.workspace_id, task_id, author_id, author_service_account_id, \
             service_accounts.name AS author_service_account_name, parent_id, task_comments.external_id, body, body_json, task_comments.version, \
             task_comments.created_at, task_comments.updated_at, \
             (SELECT tasks.project_id FROM tasks WHERE tasks.id = task_comments.task_id) AS project_id FROM task_comments \
             LEFT JOIN service_accounts ON service_accounts.id = task_comments.author_service_account_id \
             WHERE task_comments.workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND task_id = ")
            .push_bind(task_id.to_string());
        if let Some((created_at, id)) = after {
            query
                .push(" AND (task_comments.created_at > ")
                .push_bind(created_at)
                .push(" OR (task_comments.created_at = ")
                .push_bind(created_at)
                .push(" AND task_comments.id > ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY task_comments.created_at, task_comments.id LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(|row| comment_from_row(row, &actor))
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |comment| {
            vec![
                comment.created_at.as_millis().to_string(),
                comment.id.to_string(),
            ]
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn create_comment(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        parent_id: Option<Id>,
        content: CommentContent,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<CommentRecord, TaskError> {
        self.import_comment(
            workspace_id,
            task_id,
            actor_id,
            parent_id,
            content,
            ImportedComment::default(),
            request_id,
            now,
        )
        .await
    }

    /// Writes a comment copied from another tool: `source` keeps its author, dates and ID (see
    /// [`ImportedComment`]). Notifies nobody when the repository is [`Self::with_import`].
    #[allow(clippy::too_many_arguments)]
    pub async fn import_comment(
        &self,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        parent_id: Option<Id>,
        content: CommentContent,
        source: ImportedComment,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<CommentRecord, TaskError> {
        let mut tx = self.database.workspace_transaction(workspace_id).await?;
        let record = self
            .insert_comment_in_tx(
                &mut tx,
                workspace_id,
                task_id,
                actor_id,
                parent_id,
                content,
                source,
                request_id,
                now,
            )
            .await?;
        tx.commit().await?;
        Ok(record)
    }

    /// [`Self::import_comment`] inside the caller's write transaction.
    #[allow(clippy::too_many_arguments)]
    pub(super) async fn insert_comment_in_tx(
        &self,
        tx: &mut Transaction<'_, Any>,
        workspace_id: Id,
        task_id: Id,
        actor_id: Id,
        parent_id: Option<Id>,
        content: CommentContent,
        source: ImportedComment,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<CommentRecord, TaskError> {
        let id = Id::new_v7();
        let actor = require_task_tx(tx, workspace_id, task_id, actor_id).await?;
        if let Some(grant) = &self.project_grant {
            let project: String = sqlx::query_scalar(
                "SELECT project_id FROM tasks WHERE id = $1 AND workspace_id = $2",
            )
            .bind(task_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_one(&mut **tx)
            .await?;
            if !grant.iter().any(|id| id.to_string() == project) {
                return Err(TaskError::NotFound);
            }
        }
        if let Some(parent_id) = parent_id {
            let exists: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3").bind(parent_id.to_string()).bind(workspace_id.to_string()).bind(task_id.to_string()).fetch_one(&mut **tx).await?;
            if exists != 1 {
                return Err(TaskError::NotFound);
            }
        }
        let task_project_id = parse_id(
            sqlx::query_scalar::<_, String>(
                "SELECT project_id FROM tasks WHERE id = $1 AND workspace_id = $2",
            )
            .bind(task_id.to_string())
            .bind(workspace_id.to_string())
            .fetch_one(&mut **tx)
            .await?,
        )?;
        let (body, blocks) = comment_content(tx, workspace_id, task_id, &content).await?;
        let mentioned_user_ids = match content {
            CommentContent::Blocks(_) => {
                let mentioned = mentioned_users(&blocks).into_keys().collect::<Vec<_>>();
                mentionable(tx, workspace_id, mentioned, actor_id).await?
            }
            CommentContent::Markdown {
                mentioned_user_ids, ..
            } => mentioned_user_ids,
        };
        if let Some(author_id) = source.author_id {
            validate_member(tx, workspace_id, author_id, "author_id").await?;
        }
        // A member named as the author replaces the token's service account.
        let author_id = source.author_id.unwrap_or(actor_id);
        let service_account = self
            .service_account()
            .filter(|_| source.author_id.is_none());
        let created_at = source.created_at.unwrap_or(now);
        let updated_at = source.updated_at.unwrap_or(created_at);
        let inserted = sqlx::query("INSERT INTO task_comments (id, workspace_id, task_id, author_id, parent_id, body, body_json, version, created_at, updated_at, author_service_account_id, external_id) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9, $10, $11)")
            .bind(id.to_string()).bind(workspace_id.to_string()).bind(task_id.to_string()).bind(author_id.to_string()).bind(parent_id.map(|id| id.to_string())).bind(&body).bind(Value::Array(blocks.clone()).to_string()).bind(created_at.as_millis()).bind(updated_at.as_millis()).bind(service_account.map(|(id, _)| id.to_string())).bind(source.external_id.as_deref()).execute(&mut **tx).await;
        // Another request wrote the same `external_id` first.
        if is_unique_violation(&inserted) {
            return Err(TaskError::Conflict);
        }
        inserted?;
        if self.notifies() {
            notify_users(
                tx,
                workspace_id,
                actor_id,
                NotificationRequest {
                    kind: "comment_mentioned",
                    task_id,
                    comment_id: Some(id),
                    recipients: &mentioned_user_ids,
                },
                now,
            )
            .await?;
        }
        self.record_write(
            tx,
            workspace_id,
            actor_id,
            ("comment.created", "comment"),
            id,
            request_id,
            json!({}),
            now,
        )
        .await?;
        Ok(CommentRecord {
            id,
            workspace_id,
            task_id,
            author_id,
            author_service_account_id: service_account.map(|(id, _)| id),
            author_service_account_name: service_account.map(|(_, name)| name.to_owned()),
            parent_id,
            external_id: source.external_id,
            body,
            body_json: Some(blocks),
            can_edit: actor.can_edit_comment(service_account.is_none().then_some(author_id)),
            can_delete: actor.can_delete_comment(
                task_project_id,
                service_account.is_none().then_some(author_id),
            ),
            version: 0,
            created_at,
            updated_at,
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn update_comment(
        &self,
        workspace_id: Id,
        task_id: Id,
        comment_id: Id,
        actor_id: Id,
        content: CommentContent,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<CommentRecord, TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_task_tx(&mut tx, workspace_id, task_id, actor_id).await?;
        let current = comment_in_tx(&mut tx, workspace_id, task_id, comment_id, &actor).await?;
        if !current.can_edit {
            return Err(TaskError::Forbidden);
        }
        check_version(expected_version, current.version, &current)?;
        let (body, blocks) = comment_content(&mut tx, workspace_id, task_id, &content).await?;
        // Only members the edit adds are notified.
        let before = match &current.body_json {
            Some(blocks) => blocks.clone(),
            None => imported_description(&mut tx, workspace_id, &current.body).await?,
        };
        let known = mentioned_users(&before);
        let added = mentioned_users(&blocks)
            .into_keys()
            .filter(|id| !known.contains_key(id))
            .collect();
        let added = mentionable(&mut tx, workspace_id, added, actor_id).await?;
        sqlx::query("UPDATE task_comments SET body = $1, body_json = $2, version = version + 1, updated_at = $3 WHERE id = $4 AND workspace_id = $5 AND task_id = $6 AND version = $7")
            .bind(&body).bind(Value::Array(blocks.clone()).to_string()).bind(now.as_millis()).bind(comment_id.to_string()).bind(workspace_id.to_string()).bind(task_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await?;
        notify_users(
            &mut tx,
            workspace_id,
            actor_id,
            NotificationRequest {
                kind: "comment_mentioned",
                task_id,
                comment_id: Some(comment_id),
                recipients: &added,
            },
            now,
        )
        .await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "comment.updated",
            "comment",
            comment_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(CommentRecord {
            body,
            body_json: Some(blocks),
            version: current.version + 1,
            updated_at: now,
            ..current
        })
    }

    #[allow(clippy::too_many_arguments)]
    pub async fn delete_comment(
        &self,
        workspace_id: Id,
        task_id: Id,
        comment_id: Id,
        actor_id: Id,
        expected_version: u64,
        request_id: &str,
        now: TimestampMillis,
    ) -> Result<(), TaskError> {
        let mut tx = self.database.immediate_transaction().await?;
        let actor = require_task_tx(&mut tx, workspace_id, task_id, actor_id).await?;
        let current = comment_in_tx(&mut tx, workspace_id, task_id, comment_id, &actor).await?;
        if !current.can_delete {
            return Err(TaskError::Forbidden);
        }
        check_version(expected_version, current.version, &current)?;
        sqlx::query("DELETE FROM task_comments WHERE id = $1 AND workspace_id = $2 AND task_id = $3 AND version = $4").bind(comment_id.to_string()).bind(workspace_id.to_string()).bind(task_id.to_string()).bind(expected_version as i64).execute(&mut *tx).await?;
        record_mutation(
            &mut tx,
            workspace_id,
            actor_id,
            "comment.deleted",
            "comment",
            comment_id,
            request_id,
            now,
        )
        .await?;
        tx.commit().await?;
        Ok(())
    }

    pub async fn notifications(
        &self,
        workspace_id: Id,
        actor_id: Id,
        unread_only: bool,
        cursor: Option<&str>,
        limit: usize,
    ) -> Result<Page<NotificationRecord>, TaskError> {
        let scope =
            ProjectScope::of(&require_access(self.database.pool(), workspace_id, actor_id).await?);
        let fingerprint = format!("notifications:{actor_id}:{}", unread_only);
        let after = cursor_i64_pair(cursor, &fingerprint)?;
        let mut query = SqlBuilder::new(
            "SELECT id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, comment_id, page_id, \
             page_thread_id, page_comment_id, page_block_id, chat_conversation_id, chat_message_id, import_source, import_id, import_status, github_repository, github_pull_number, github_actor_login, github_review_state, chat_report_id, drive_item_id, drive_id, \
             (SELECT di.name FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_name, \
             (SELECT di.kind FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_kind, \
             (SELECT d.name FROM drives d WHERE d.id = notifications.drive_id) AS drive_name, \
             read_at, created_at FROM notifications WHERE workspace_id = ",
        );
        query
            .push_bind(workspace_id.to_string())
            .push(" AND recipient_user_id = ")
            .push_bind(actor_id.to_string())
            // Page-comment mentions stay hidden while the page is trashed or out of the
            // recipient's reach (moved into someone else's private space).
            .push(
                " AND (page_id IS NULL OR EXISTS (SELECT 1 FROM pages WHERE pages.id = notifications.page_id \
                 AND pages.deleted_at IS NULL \
                 AND (pages.teamspace_id IS NOT NULL OR pages.owner_id = notifications.recipient_user_id)))",
            )
            // Chat mentions stay hidden once the recipient cannot read the conversation
            // (it left a private channel).
            .push(
                " AND (chat_conversation_id IS NULL OR EXISTS (SELECT 1 FROM chat_conversations c \
                 WHERE c.id = notifications.chat_conversation_id AND (c.kind = 'public' \
                 OR EXISTS (SELECT 1 FROM chat_members WHERE chat_members.conversation_id = c.id \
                 AND chat_members.user_id = notifications.recipient_user_id)) AND ",
            )
            .push(crate::repositories::chat::reachable_dm())
            .push("))")
            // Task notifications stay hidden once the recipient no longer sees the project.
            .push(" AND (task_id IS NULL OR ")
            .push(scope.task("notifications.task_id"))
            .push(")")
            // A Drive notice stays hidden once the recipient lost the item or the shared drive.
            .push(" AND (drive_item_id IS NULL OR ")
            .push(crate::drive::access::user_sees_item_sql(
                "notifications.drive_item_id",
                "notifications.recipient_user_id",
            ))
            .push(") AND (drive_id IS NULL OR ")
            .push(crate::drive::access::user_in_drive_sql(
                "notifications.drive_id",
                "notifications.recipient_user_id",
            ))
            .push(")");
        if unread_only {
            query.push(" AND read_at IS NULL");
        }
        if let Some((created_at, id)) = after {
            query
                .push(" AND (created_at < ")
                .push_bind(created_at)
                .push(" OR (created_at = ")
                .push_bind(created_at)
                .push(" AND id < ")
                .push_bind(id.to_string())
                .push("))");
        }
        let limit = limit.clamp(1, 100);
        query
            .push(" ORDER BY created_at DESC, id DESC LIMIT ")
            .push_bind((limit + 1) as i64);
        let items = query
            .build()
            .fetch_all(self.database.pool())
            .await?
            .into_iter()
            .map(notification_from_row)
            .collect::<Result<Vec<_>, _>>()?;
        finish_page(items, limit, &fingerprint, |notification| {
            vec![
                notification.created_at.as_millis().to_string(),
                notification.id.to_string(),
            ]
        })
    }

    pub async fn mark_notification_read(
        &self,
        workspace_id: Id,
        actor_id: Id,
        notification_id: Id,
        now: TimestampMillis,
    ) -> Result<NotificationRecord, TaskError> {
        require_access(self.database.pool(), workspace_id, actor_id).await?;
        let mut tx = self.database.immediate_transaction().await?;
        sqlx::query(
            "UPDATE notifications SET read_at = COALESCE(read_at, $1) \
             WHERE id = $2 AND workspace_id = $3 AND recipient_user_id = $4",
        )
        .bind(now.as_millis())
        .bind(notification_id.to_string())
        .bind(workspace_id.to_string())
        .bind(actor_id.to_string())
        .execute(&mut *tx)
        .await?;
        // A Drive notice the recipient can no longer see is hidden as in the list, so the current name of an
        // item or drive they lost does not leak.
        let row = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, comment_id, page_id, \
             page_thread_id, page_comment_id, page_block_id, chat_conversation_id, chat_message_id, import_source, import_id, import_status, github_repository, github_pull_number, github_actor_login, github_review_state, chat_report_id, drive_item_id, drive_id, \
             (SELECT di.name FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_name, \
             (SELECT di.kind FROM drive_items di WHERE di.id = notifications.drive_item_id) AS drive_item_kind, \
             (SELECT d.name FROM drives d WHERE d.id = notifications.drive_id) AS drive_name, \
             read_at, created_at FROM notifications WHERE id = $1 AND workspace_id = $2 AND recipient_user_id = $3 \
             AND (drive_item_id IS NULL OR {}) AND (drive_id IS NULL OR {})",
            crate::drive::access::user_sees_item_sql(
                "notifications.drive_item_id",
                "notifications.recipient_user_id",
            ),
            crate::drive::access::user_in_drive_sql(
                "notifications.drive_id",
                "notifications.recipient_user_id",
            ),
        )))
        .bind(notification_id.to_string())
        .bind(workspace_id.to_string())
        .bind(actor_id.to_string())
        .fetch_optional(&mut *tx)
        .await?
        .ok_or(TaskError::NotFound)?;
        tx.commit().await?;
        notification_from_row(row)
    }

    pub async fn mark_notifications_read(
        &self,
        workspace_id: Id,
        actor_id: Id,
        now: TimestampMillis,
    ) -> Result<u64, TaskError> {
        require_access(self.database.pool(), workspace_id, actor_id).await?;
        let changed = sqlx::query(
            "UPDATE notifications SET read_at = $1 WHERE workspace_id = $2 AND recipient_user_id = $3 AND read_at IS NULL",
        )
        .bind(now.as_millis())
        .bind(workspace_id.to_string())
        .bind(actor_id.to_string())
        .execute(self.database.pool())
        .await?
        .rows_affected();
        Ok(changed)
    }
}

/// Writes a new task with its assignees and labels, validated by the caller; no notifications
/// and no audit record. Returns the description's blocks (for the mention notifications).
#[allow(clippy::too_many_arguments)]
pub(super) async fn insert_task_rows_in_tx(
    tx: &mut Transaction<'_, Any>,
    id: Id,
    workspace_id: Id,
    actor_id: Id,
    creator_service_account_id: Option<Id>,
    input: &CreateTask,
    source: &ImportedTask,
    recurrence_id: Option<&str>,
    now: TimestampMillis,
) -> Result<Option<Vec<Value>>, TaskError> {
    let position = match input.position {
        Some(position) => position,
        None => sqlx::query_scalar::<_, i64>(
            "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 AND project_id = $2 AND status_id = $3 AND deleted_at IS NULL",
        )
        .bind(workspace_id.to_string())
        .bind(input.project_id.to_string())
        .bind(input.status_id.to_string())
        .fetch_one(&mut **tx)
        .await?,
    };
    // A markdown description stays markdown until the description is first opened.
    let (description, blocks) = match &input.description_json {
        Some(blocks) => {
            let (markdown, blocks) = description_from_blocks(workspace_id, id, blocks);
            (markdown, Some(blocks))
        }
        // markdown (API, MCP, chat): converted now, so its mentions notify like typed ones
        None if input.description.trim().is_empty() => (input.description.clone(), None),
        None => {
            let members = members(&mut **tx, workspace_id).await?;
            let blocks = sanitize_blocks_for(
                &markdown_to_blocks(&input.description, &members),
                &task_policy(workspace_id, id),
            );
            (input.description.clone(), Some(blocks))
        }
    };
    let description_json = blocks
        .as_ref()
        .map(|blocks| Value::Array(blocks.clone()).to_string());
    let created_at = source.created_at.unwrap_or(now);
    let inserted = sqlx::query(
        "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, source_url, priority, position, creator_id, due_start_at, due_at, parent_task_id, version, created_at, updated_at, description_json, creator_service_account_id, completed_at, recurrence_id, number, external_id, milestone_id, cycle_id, estimate) \
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 0, $14, $15, $16, $17, \
         CASE WHEN EXISTS (SELECT 1 FROM task_statuses WHERE id = $18 AND category IN ('completed', 'cancelled')) THEN $19 END, $20, $21, $22, $23, $24, $25)",
    )
    .bind(id.to_string())
    .bind(workspace_id.to_string())
    .bind(input.project_id.to_string())
    .bind(input.status_id.to_string())
    .bind(&input.title)
    .bind(&description)
    .bind(&input.source_url)
    .bind(&input.priority)
    .bind(position)
    .bind(source.creator_id.unwrap_or(actor_id).to_string())
    .bind(input.due_start_at.map(TimestampMillis::as_millis))
    .bind(input.due_at.map(TimestampMillis::as_millis))
    .bind(input.parent_task_id.map(|id| id.to_string()))
    .bind(created_at.as_millis())
    .bind(source.updated_at.unwrap_or(created_at).as_millis())
    .bind(description_json)
    .bind(creator_service_account_id.map(|id| id.to_string()))
    .bind(input.status_id.to_string())
    .bind(source.completed_at.map(TimestampMillis::as_millis))
    .bind(recurrence_id)
    .bind(source.number)
    .bind(source.external_id.as_deref())
    .bind(input.milestone_id.map(|id| id.to_string()))
    .bind(input.cycle_id.map(|id| id.to_string()))
    .bind(input.estimate)
    .execute(&mut **tx)
    .await;
    // Another request wrote the same `external_id` first.
    if is_unique_violation(&inserted) {
        return Err(TaskError::Conflict);
    }
    inserted?;
    replace_assignees(tx, id, &input.assignee_ids).await?;
    replace_labels(tx, id, &input.label_ids).await?;
    Ok(blocks)
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn update_task_in_tx(
    tx: &mut Transaction<'_, Any>,
    scope: ProjectScope,
    workspace_id: Id,
    actor_id: Id,
    update: &TaskUpdate,
    request_id: &str,
    now: TimestampMillis,
    notify: bool,
) -> Result<Option<Vec<Value>>, TaskError> {
    let current = task_in_tx(tx, scope, workspace_id, update.id, false).await?;
    check_version(update.expected_version, current.version, &current)?;
    if update.changes.duplicate_of_id.is_some() && update.changes.status_id.is_some() {
        return Err(TaskError::Invalid {
            field: "duplicate_of_id",
        });
    }
    let project_id = update.changes.project_id.unwrap_or(current.project_id);
    let moves_project = project_id != current.project_id;
    let edits_content = update.changes.title.is_some() || update.changes.changes_description();
    if edits_content || moves_project {
        let Flag(linked) = sqlx::query_scalar(
            "SELECT EXISTS(SELECT 1 FROM github_issue_links WHERE workspace_id = $1 AND task_id = $2)",
        )
        .bind(workspace_id.to_string())
        .bind(update.id.to_string())
        .fetch_one(&mut **tx)
        .await?;
        if linked {
            // GitHub sync finds the task through its project's repository connection; in
            // another project the next sync would conflict, so a move is refused too.
            return Err(if edits_content {
                TaskError::GithubContentReadOnly
            } else {
                TaskError::GithubLinkedMove
            });
        }
    }
    // Only these changes can move the task into or out of the Duplicate status.
    let duplicate_may_change = update.changes.duplicate_of_id.is_some()
        || update.changes.status_id.is_some()
        || project_id != current.project_id;
    let was_duplicate = duplicate_may_change
        && task_relations::status_category_in_tx(tx, workspace_id, current.status_id).await?
            == task_relations::DUPLICATE;
    // The Duplicate status is entered only through duplicate_of_id and follows project moves.
    let status_id = match update.changes.duplicate_of_id {
        Some(Some(_)) => {
            task_relations::duplicate_status_id_in_tx(tx, workspace_id, project_id).await?
        }
        Some(None) if was_duplicate => {
            task_relations::restore_status_id_in_tx(tx, workspace_id, update.id, project_id).await?
        }
        Some(None) => current.status_id,
        None => match update.changes.status_id {
            Some(status_id) if status_id != current.status_id => {
                if task_relations::status_category_in_tx(tx, workspace_id, status_id).await?
                    == task_relations::DUPLICATE
                {
                    return Err(TaskError::Invalid { field: "status_id" });
                }
                status_id
            }
            Some(status_id) => status_id,
            None if was_duplicate && moves_project => {
                task_relations::duplicate_status_id_in_tx(tx, workspace_id, project_id).await?
            }
            None if moves_project => {
                matching_status_in_tx(tx, workspace_id, current.status_id, project_id).await?
            }
            None => current.status_id,
        },
    };
    // A move into a project the actor does not see fails here, like a move into a missing one.
    validate_project_status(tx, scope, workspace_id, project_id, status_id).await?;
    if let Some(assignees) = &update.changes.assignee_ids {
        validate_assignees(tx, workspace_id, assignees).await?;
        // Someone assigned before the project became private stays; only new ones are checked.
        let added: Vec<Id> = assignees
            .iter()
            .copied()
            .filter(|id| !current.assignee_ids.contains(id))
            .collect();
        validate_assignees_see_project(tx, project_id, &added).await?;
    }
    // A moved task keeps the labels whose name the target project also has.
    let label_ids = match &update.changes.label_ids {
        Some(labels) => {
            validate_labels(tx, workspace_id, project_id, labels).await?;
            Some(labels.clone())
        }
        None if moves_project && !current.label_ids.is_empty() => {
            Some(matching_labels_in_tx(tx, &current.label_ids, project_id).await?)
        }
        None => None,
    };
    let milestone_id = match update.changes.milestone_id {
        Some(requested) => {
            validate_plan(tx, Plan::Milestone, project_id, requested).await?;
            requested
        }
        None => match current.milestone_id {
            Some(milestone_id) if moves_project => {
                milestones::matching_milestone_in_tx(tx, milestone_id, project_id).await?
            }
            current => current,
        },
    };
    // Cycles are per-project time boxes, so a moved task leaves its cycle.
    let cycle_id = match update.changes.cycle_id {
        Some(requested) => {
            validate_plan(tx, Plan::Cycle, project_id, requested).await?;
            requested
        }
        None if moves_project => None,
        None => current.cycle_id,
    };
    let estimate = match update.changes.estimate {
        Some(estimate) => {
            validate_estimate(estimate)?;
            estimate
        }
        None => current.estimate,
    };
    let parent_task_id = match update.changes.parent_task_id {
        Some(Some(parent_id)) if Some(parent_id) != current.parent_task_id => {
            sub_issues::validate_parent_in_tx(tx, scope, workspace_id, Some(update.id), parent_id)
                .await?;
            Some(parent_id)
        }
        Some(requested) => requested,
        None => current.parent_task_id,
    };
    let title = update
        .changes
        .title
        .clone()
        .unwrap_or(current.title.clone());
    // A new description: its blocks (for `description_json` and the live document) and markdown.
    let new_description = match (
        &update.changes.description,
        &update.changes.description_json,
    ) {
        (_, Some(blocks)) => Some(description_from_blocks(workspace_id, update.id, blocks)),
        (Some(markdown), None) => {
            let members = members(&mut **tx, workspace_id).await?;
            let blocks = sanitize_blocks_for(
                &markdown_to_blocks(markdown, &members),
                &task_policy(workspace_id, update.id),
            );
            Some((markdown.clone(), blocks))
        }
        (None, None) => None,
    };
    let description = new_description.as_ref().map_or_else(
        || current.description.clone(),
        |(markdown, _)| markdown.clone(),
    );
    let source_url = update
        .changes
        .source_url
        .clone()
        .unwrap_or(current.source_url.clone());
    let priority = update
        .changes
        .priority
        .clone()
        .unwrap_or(current.priority.clone());
    let position = match update.changes.position {
        Some(position) => position,
        // A moved task goes to the end of its column in the target project.
        None if moves_project => {
            sqlx::query_scalar::<_, i64>(
                "SELECT COALESCE(MAX(position) + 1, 0) FROM tasks WHERE workspace_id = $1 AND project_id = $2 \
                 AND status_id = $3 AND deleted_at IS NULL AND id <> $4",
            )
            .bind(workspace_id.to_string())
            .bind(project_id.to_string())
            .bind(status_id.to_string())
            .bind(update.id.to_string())
            .fetch_one(&mut **tx)
            .await?
        }
        None => current.position,
    };
    let due_at = update.changes.due_at.unwrap_or(current.due_at);
    let due_start_at =
        if matches!(update.changes.due_at, Some(None)) && update.changes.due_start_at.is_none() {
            None
        } else {
            update.changes.due_start_at.unwrap_or(current.due_start_at)
        };
    if due_start_at.is_some_and(|start| due_at.is_none_or(|end| start > end)) {
        return Err(TaskError::Invalid {
            field: "due_start_at",
        });
    }
    // A project move clears `number`; the `tasks_number_project_change` trigger assigns the
    // target project's next one (clearing it here keeps the old number from colliding there)
    // and keeps the old identifier in `task_number_aliases`.
    sqlx::query("UPDATE tasks SET project_id = $1, number = CASE WHEN project_id = $2 THEN number ELSE NULL END, status_id = $3, title = $4, description = $5, source_url = $6, priority = $7, position = $8, due_start_at = $9, due_at = $10, parent_task_id = $11, version = version + 1, updated_at = $12, milestone_id = $16, cycle_id = $17, estimate = $18 WHERE id = $13 AND workspace_id = $14 AND deleted_at IS NULL AND version = $15")
        .bind(project_id.to_string()).bind(project_id.to_string()).bind(status_id.to_string()).bind(&title).bind(&description).bind(&source_url).bind(&priority).bind(position).bind(due_start_at.map(TimestampMillis::as_millis)).bind(due_at.map(TimestampMillis::as_millis)).bind(parent_task_id.map(|id| id.to_string())).bind(now.as_millis()).bind(update.id.to_string()).bind(workspace_id.to_string()).bind(update.expected_version as i64)
        .bind(milestone_id.map(|id| id.to_string())).bind(cycle_id.map(|id| id.to_string())).bind(estimate).execute(&mut **tx).await?;
    if let Some(rule) = update.changes.recurrence {
        task_recurrences::set_in_tx(tx, workspace_id, update.id, actor_id, rule, due_at, now)
            .await?;
    }
    if parent_task_id != current.parent_task_id {
        // Project ids let the activity feed build cross-project identifiers (ORB-91C0). A hidden
        // old parent (trashed, or in a trashed project) has no `current.parent`, so read its
        // project straight from `tasks`.
        let from_project_id = match &current.parent {
            Some(parent) => Some(parent.project_id),
            None => sub_issues::project_id_of_in_tx(tx, current.parent_task_id).await?,
        };
        // A new parent passed `validate_parent_in_tx`, so it is visible.
        let to_project_id = sub_issues::project_id_of_in_tx(tx, parent_task_id).await?;
        audit::record(
            tx,
            workspace_id,
            Some(actor_id),
            "task.parent_changed",
            AuditOutcome::Success,
            "task",
            Some(update.id),
            request_id,
            json!({
                "from": current.parent_task_id,
                "to": parent_task_id,
                "from_project_id": from_project_id,
                "to_project_id": to_project_id,
            }),
            now,
        )
        .await?;
    }
    let actor = RelationActor {
        user_id: actor_id,
        service_account: None,
    };
    match update.changes.duplicate_of_id {
        Some(Some(target_id)) => {
            task_relations::mark_duplicate_in_tx(
                tx,
                scope,
                workspace_id,
                actor,
                update.id,
                current.status_id,
                target_id,
                request_id,
                now,
            )
            .await?;
        }
        Some(None) => {
            task_relations::delete_duplicate_relation_in_tx(
                tx,
                workspace_id,
                actor,
                update.id,
                request_id,
                now,
            )
            .await?;
        }
        None if was_duplicate
            && status_id != current.status_id
            && update.changes.status_id.is_some() =>
        {
            task_relations::delete_duplicate_relation_in_tx(
                tx,
                workspace_id,
                actor,
                update.id,
                request_id,
                now,
            )
            .await?;
        }
        None => {}
    }
    if let Some(assignees) = &update.changes.assignee_ids {
        let added: Vec<Id> = assignees
            .iter()
            .copied()
            .filter(|id| !current.assignee_ids.contains(id))
            .collect();
        replace_assignees(tx, update.id, assignees).await?;
        if notify {
            notify_users(
                tx,
                workspace_id,
                actor_id,
                NotificationRequest {
                    kind: "task_assigned",
                    task_id: update.id,
                    comment_id: None,
                    recipients: &added,
                },
                now,
            )
            .await?;
        }
    }
    if let Some(labels) = &label_ids {
        replace_labels(tx, update.id, labels).await?;
    }
    let Some((_, blocks)) = new_description else {
        return Ok(None);
    };
    let before = match current.description_json.clone() {
        Some(blocks) => blocks,
        None => imported_description(tx, workspace_id, &current.description).await?,
    };
    if notify {
        notify_description_mentions(tx, workspace_id, update.id, &before, &blocks, actor_id, now)
            .await?;
    }
    sqlx::query("UPDATE tasks SET description_json = $1 WHERE id = $2")
        .bind(Value::Array(blocks.clone()).to_string())
        .bind(update.id.to_string())
        .execute(&mut **tx)
        .await?;
    Ok(Some(blocks))
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Cursor {
    version: u8,
    fingerprint: String,
    key: Vec<String>,
}

fn finish_page<T>(
    mut items: Vec<T>,
    limit: usize,
    fingerprint: &str,
    key: impl Fn(&T) -> Vec<String>,
) -> Result<Page<T>, TaskError> {
    let has_more = items.len() > limit;
    items.truncate(limit);
    let next_cursor = if has_more {
        items
            .last()
            .map(|last| encode_cursor(fingerprint, key(last)))
            .transpose()?
    } else {
        None
    };
    Ok(Page { items, next_cursor })
}

fn encode_cursor(fingerprint: &str, key: Vec<String>) -> Result<String, TaskError> {
    let bytes = serde_json::to_vec(&Cursor {
        version: 1,
        fingerprint: fingerprint.to_owned(),
        key,
    })
    .map_err(|_| TaskError::InvalidCursor)?;
    Ok(bytes.iter().map(|byte| format!("{byte:02x}")).collect())
}

fn decode_cursor(value: &str) -> Result<Cursor, TaskError> {
    if !value.len().is_multiple_of(2) || value.len() > 8_192 {
        return Err(TaskError::InvalidCursor);
    }
    let bytes = (0..value.len())
        .step_by(2)
        .map(|index| u8::from_str_radix(&value[index..index + 2], 16))
        .collect::<Result<Vec<_>, _>>()
        .map_err(|_| TaskError::InvalidCursor)?;
    serde_json::from_slice(&bytes).map_err(|_| TaskError::InvalidCursor)
}

fn validated_cursor(
    value: Option<&str>,
    fingerprint: &str,
) -> Result<Option<Vec<String>>, TaskError> {
    value
        .map(decode_cursor)
        .transpose()?
        .map(|cursor| {
            if cursor.version != 1 || cursor.fingerprint != fingerprint {
                Err(TaskError::InvalidCursor)
            } else {
                Ok(cursor.key)
            }
        })
        .transpose()
}

fn cursor_pair(value: Option<&str>, fingerprint: &str) -> Result<Option<(String, Id)>, TaskError> {
    let Some(key) = validated_cursor(value, fingerprint)? else {
        return Ok(None);
    };
    let [value, raw_id] = key.as_slice() else {
        return Err(TaskError::InvalidCursor);
    };
    let id = raw_id.parse().map_err(|_| TaskError::InvalidCursor)?;
    Ok(Some((value.clone(), id)))
}

fn cursor_i64_pair(value: Option<&str>, fingerprint: &str) -> Result<Option<(i64, Id)>, TaskError> {
    cursor_pair(value, fingerprint)?
        .map(|(value, id)| {
            value
                .parse()
                .map(|value| (value, id))
                .map_err(|_| TaskError::InvalidCursor)
        })
        .transpose()
}

/// A custom-field sort cursor: the sort key (`None`: the task had no value) and the task id.
fn custom_cursor(
    value: Option<&str>,
    fingerprint: &str,
) -> Result<Option<(Option<String>, Id)>, TaskError> {
    let Some(key) = validated_cursor(value, fingerprint)? else {
        return Ok(None);
    };
    let [flag, value, raw_id] = key.as_slice() else {
        return Err(TaskError::InvalidCursor);
    };
    let id = raw_id.parse().map_err(|_| TaskError::InvalidCursor)?;
    match flag.as_str() {
        "1" => Ok(Some((Some(value.clone()), id))),
        "0" => Ok(Some((None, id))),
        _ => Err(TaskError::InvalidCursor),
    }
}

/// The row's `custom_sort_key` as the database computed it, so the cursor compares exactly.
fn custom_sort_key_text(
    row: &sqlx::any::AnyRow,
    key_type: task_filter::SortKeyType,
) -> Option<String> {
    match key_type {
        task_filter::SortKeyType::Real => row
            .get::<Option<f64>, _>("custom_sort_key")
            .map(|value| value.to_string()),
        task_filter::SortKeyType::Integer => row
            .get::<Option<i64>, _>("custom_sort_key")
            .map(|value| value.to_string()),
        task_filter::SortKeyType::Text => row.get::<Option<String>, _>("custom_sort_key"),
    }
}

fn push_sort_key_value(
    query: &mut SqlBuilder,
    key_type: task_filter::SortKeyType,
    value: &str,
) -> Result<(), TaskError> {
    match key_type {
        task_filter::SortKeyType::Real => {
            let number = value
                .parse::<f64>()
                .ok()
                .filter(|number| number.is_finite())
                .ok_or(TaskError::InvalidCursor)?;
            query.push_bind(number);
        }
        task_filter::SortKeyType::Integer => {
            query.push_bind(value.parse::<i64>().map_err(|_| TaskError::InvalidCursor)?);
        }
        task_filter::SortKeyType::Text => {
            query.push_bind(value.to_owned());
        }
    }
    Ok(())
}

fn task_fingerprint(workspace_id: Id, filter: &TaskFilter) -> String {
    // Hash the tree: a 50-condition filter would not fit the 8 KiB cursor limit.
    let tree = serde_json::to_vec(&filter.tree).unwrap_or_default();
    let digest: String = Sha256::digest(&tree)
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect();
    format!(
        "tasks:w={workspace_id}:f={digest}:c={:?}:sort={:?}:order={:?}:p={:?}:s={:?}",
        filter.show_completed,
        filter.sort,
        filter.order,
        filter.parent_task_id.map(|id| id.to_string()),
        filter.sub_issues,
    )
}

/// The COALESCE value that keeps tasks without a due date or estimate last in either direction.
fn nulls_last_sentinel(order: &SortOrder) -> i64 {
    match order {
        SortOrder::Asc => i64::MAX,
        SortOrder::Desc => -i64::MAX,
    }
}

fn task_cursor_key(task: &TaskRecord, filter: &TaskFilter) -> Vec<String> {
    let primary = match filter.sort {
        TaskSort::Position => task.position.to_string(),
        TaskSort::Priority => priority_rank(&task.priority).to_string(),
        TaskSort::Title => task.title.clone(),
        TaskSort::CreatedAt => task.created_at.as_millis().to_string(),
        TaskSort::UpdatedAt => task.updated_at.as_millis().to_string(),
        TaskSort::DueDate => task
            .due_at
            .map_or(
                nulls_last_sentinel(&filter.order),
                TimestampMillis::as_millis,
            )
            .to_string(),
        TaskSort::Estimate => task
            .estimate
            .unwrap_or(nulls_last_sentinel(&filter.order))
            .to_string(),
        // `tasks()` keys these pages by the database's sort key instead.
        TaskSort::CustomField(_) => String::new(),
    };
    vec![primary, task.id.to_string()]
}

fn task_sort_column(sort: &TaskSort, order: &SortOrder) -> &'static str {
    match (sort, order) {
        (TaskSort::Position, _) => "tasks.position",
        (TaskSort::Priority, _) => {
            "CASE tasks.priority WHEN 'urgent' THEN 0 WHEN 'high' THEN 1 WHEN 'medium' THEN 2 WHEN 'low' THEN 3 ELSE 4 END"
        }
        // Case-insensitive, so "apple" sorts next to "Apple" and not after "Zebra".
        // `push_cursor_value` lowers the cursor title to match.
        (TaskSort::Title, _) => "lower(tasks.title)",
        (TaskSort::CreatedAt, _) => "tasks.created_at",
        (TaskSort::UpdatedAt, _) => "tasks.updated_at",
        // The literals are nulls_last_sentinel's values.
        (TaskSort::DueDate, SortOrder::Asc) => "COALESCE(tasks.due_at, 9223372036854775807)",
        (TaskSort::DueDate, SortOrder::Desc) => "COALESCE(tasks.due_at, -9223372036854775807)",
        (TaskSort::Estimate, SortOrder::Asc) => "COALESCE(tasks.estimate, 9223372036854775807)",
        (TaskSort::Estimate, SortOrder::Desc) => "COALESCE(tasks.estimate, -9223372036854775807)",
        // `tasks()` sorts these by `task_filter::push_custom_sort_key`.
        (TaskSort::CustomField(_), _) => "tasks.position",
    }
}

fn push_cursor_value(
    query: &mut SqlBuilder,
    sort: &TaskSort,
    value: &str,
) -> Result<(), TaskError> {
    match sort {
        TaskSort::Title => {
            query.push("lower(").push_bind(value.to_owned()).push(")");
        }
        TaskSort::Position
        | TaskSort::Priority
        | TaskSort::CreatedAt
        | TaskSort::UpdatedAt
        | TaskSort::DueDate
        | TaskSort::Estimate
        | TaskSort::CustomField(_) => {
            query.push_bind(value.parse::<i64>().map_err(|_| TaskError::InvalidCursor)?);
        }
    }
    Ok(())
}

fn priority_rank(priority: &str) -> i64 {
    match priority {
        "urgent" => 0,
        "high" => 1,
        "medium" => 2,
        "low" => 3,
        _ => 4,
    }
}

/// The acting member; outsiders and trashed workspaces are `NotFound`.
pub(super) async fn require_access(
    pool: &sqlx::AnyPool,
    workspace_id: Id,
    actor_id: Id,
) -> Result<Actor, TaskError> {
    membership::actor(pool, workspace_id, actor_id)
        .await?
        .ok_or(TaskError::NotFound)
}

pub(super) async fn require_access_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
) -> Result<Actor, TaskError> {
    membership::actor(&mut **tx, workspace_id, actor_id)
        .await?
        .ok_or(TaskError::NotFound)
}

/// The acting member, when the live project `project_id` exists and the member sees it.
async fn require_project(
    pool: &sqlx::AnyPool,
    workspace_id: Id,
    project_id: Id,
    actor_id: Id,
) -> Result<(), TaskError> {
    let scope = ProjectScope::of(&require_access(pool, workspace_id, actor_id).await?);
    let exists: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL AND {}",
        scope.project("projects.id")
    )))
    .bind(project_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_one(pool)
    .await?;
    if exists == 1 {
        Ok(())
    } else {
        Err(TaskError::NotFound)
    }
}

/// `Forbidden` unless the actor manages the project. Call it after the project was found, so
/// someone who cannot see the project still gets `NotFound`.
pub(super) fn require_manager(actor: &Actor, project_id: Id) -> Result<(), TaskError> {
    if actor.can_manage_project(project_id) {
        Ok(())
    } else {
        Err(TaskError::Forbidden)
    }
}

/// As `require_project_tx`, and the actor must manage the project.
pub(super) async fn require_manager_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    actor_id: Id,
) -> Result<(), TaskError> {
    require_project_tx(tx, workspace_id, project_id, actor_id).await?;
    let actor = require_access_tx(tx, workspace_id, actor_id).await?;
    require_manager(&actor, project_id)
}

pub(super) async fn require_project_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    actor_id: Id,
) -> Result<(), TaskError> {
    let scope = ProjectScope::of(&require_access_tx(tx, workspace_id, actor_id).await?);
    let exists: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT COUNT(*) FROM projects WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL AND {}",
        scope.project("projects.id")
    )))
    .bind(project_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    if exists == 1 {
        Ok(())
    } else {
        Err(TaskError::NotFound)
    }
}

pub(super) async fn require_task_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    task_id: Id,
    actor_id: Id,
) -> Result<Actor, TaskError> {
    let actor = require_access_tx(tx, workspace_id, actor_id).await?;
    let exists: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT COUNT(*) FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 AND tasks.deleted_at IS NULL AND projects.deleted_at IS NULL AND {}",
        ProjectScope::of(&actor).project("tasks.project_id")
    )))
        .bind(task_id.to_string()).bind(workspace_id.to_string()).fetch_one(&mut **tx).await?;
    if exists == 1 {
        Ok(actor)
    } else {
        Err(TaskError::NotFound)
    }
}

/// The status a task in `status_id` takes in `project_id` when it moves there without an
/// explicit status: the same name and category, else the first status of the same category,
/// else the first unstarted status, else the first status. Never the Duplicate status (a
/// duplicate follows the move through `duplicate_status_id_in_tx`).
async fn matching_status_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    status_id: Id,
    project_id: Id,
) -> Result<Id, TaskError> {
    sqlx::query_scalar::<_, String>(
        "SELECT target.id FROM task_statuses AS target \
         LEFT JOIN task_statuses AS source ON source.id = $1 AND source.workspace_id = target.workspace_id \
         WHERE target.workspace_id = $2 AND target.project_id = $3 AND target.category <> 'duplicate' \
         ORDER BY (target.category = source.category AND LOWER(target.name) = LOWER(source.name)) DESC, \
         (target.category = source.category) DESC, (target.category = 'unstarted') DESC, \
         target.position, target.id LIMIT 1",
    )
    .bind(status_id.to_string())
    .bind(workspace_id.to_string())
    .bind(project_id.to_string())
    .fetch_optional(&mut **tx)
    .await?
    .map(parse_id)
    .transpose()?
    .ok_or(TaskError::NotFound)
}

/// For each of `label_ids`, the label of `project_id` with the same name (case-insensitive). A
/// project can hold both "Bug" and "bug"; the exact name wins, then the oldest.
async fn matching_labels_in_tx(
    tx: &mut Transaction<'_, Any>,
    label_ids: &[Id],
    project_id: Id,
) -> Result<Vec<Id>, TaskError> {
    let mut query = SqlBuilder::new(
        "SELECT source.id AS source_id, target.id AS target_id FROM labels AS source \
         JOIN labels AS target ON lower(trim(target.name)) = lower(trim(source.name)) \
         AND target.workspace_id = source.workspace_id WHERE target.project_id = ",
    );
    query
        .push_bind(project_id.to_string())
        .push(" AND source.id IN (");
    let mut list = query.separated(", ");
    for id in label_ids {
        list.push_bind(id.to_string());
    }
    list.push_unseparated(
        ") ORDER BY source.id, CASE WHEN target.name = source.name THEN 0 ELSE 1 END, target.id",
    );
    let mut matched = Vec::new();
    let mut last_source = None;
    for row in query.build().fetch_all(&mut **tx).await? {
        let source: String = row.get("source_id");
        if last_source.as_ref() == Some(&source) {
            continue;
        }
        last_source = Some(source);
        let target = parse_id(row.get::<String, _>("target_id"))?;
        if !matched.contains(&target) {
            matched.push(target);
        }
    }
    matched.sort_unstable();
    Ok(matched)
}

/// `status_id` is a status of the live project `project_id`, and that project is in `scope`.
async fn validate_project_status(
    tx: &mut Transaction<'_, Any>,
    scope: ProjectScope,
    workspace_id: Id,
    project_id: Id,
    status_id: Id,
) -> Result<(), TaskError> {
    let exists: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT COUNT(*) FROM task_statuses JOIN projects ON projects.id = task_statuses.project_id \
         WHERE task_statuses.id = $1 AND task_statuses.project_id = $2 AND task_statuses.workspace_id = $3 \
         AND projects.deleted_at IS NULL AND {}",
        scope.project("projects.id")
    )))
    .bind(status_id.to_string()).bind(project_id.to_string()).bind(workspace_id.to_string()).fetch_one(&mut **tx).await?;
    if exists == 1 {
        Ok(())
    } else {
        Err(TaskError::NotFound)
    }
}

/// `user_id` is an active member of the workspace who is not a guest.
pub(super) async fn validate_member(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    user_id: Id,
    field: &'static str,
) -> Result<(), TaskError> {
    let exists: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND memberships.role <> 'guest' AND users.suspended_at IS NULL")
        .bind(workspace_id.to_string()).bind(user_id.to_string()).fetch_one(&mut **tx).await?;
    if exists == 1 {
        Ok(())
    } else {
        Err(TaskError::Invalid { field })
    }
}

async fn validate_assignees(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    ids: &[Id],
) -> Result<(), TaskError> {
    let mut unique = ids.to_vec();
    unique.sort_unstable();
    unique.dedup();
    if unique.len() != ids.len() {
        return Err(TaskError::Invalid {
            field: "assignee_ids",
        });
    }
    for id in ids {
        validate_member(tx, workspace_id, *id, "assignee_ids").await?;
    }
    Ok(())
}

/// Nobody is assigned to a task of a project they do not see.
async fn validate_assignees_see_project(
    tx: &mut Transaction<'_, Any>,
    project_id: Id,
    ids: &[Id],
) -> Result<(), TaskError> {
    for id in ids {
        if !project_access::user_sees_project(&mut **tx, project_id, *id).await? {
            return Err(TaskError::Invalid {
                field: "assignee_ids",
            });
        }
    }
    Ok(())
}

pub(super) struct NotificationRequest<'a> {
    pub(super) kind: &'a str,
    pub(super) task_id: Id,
    pub(super) comment_id: Option<Id>,
    pub(super) recipients: &'a [Id],
}

pub(super) async fn notify_users(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    request: NotificationRequest<'_>,
    now: TimestampMillis,
) -> Result<(), TaskError> {
    let field = if matches!(request.kind, "comment_mentioned" | "description_mentioned") {
        "mentioned_user_ids"
    } else {
        "assignee_ids"
    };
    let mut unique = request.recipients.to_vec();
    unique.sort_unstable();
    unique.dedup();
    if unique.len() != request.recipients.len() {
        return Err(TaskError::Invalid { field });
    }
    for recipient in request
        .recipients
        .iter()
        .copied()
        .filter(|id| *id != actor_id)
    {
        let exists: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM memberships JOIN users ON users.id = memberships.user_id \
             WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 AND memberships.role <> 'guest' \
             AND users.suspended_at IS NULL",
        )
        .bind(workspace_id.to_string())
        .bind(recipient.to_string())
        .fetch_one(&mut **tx)
        .await?;
        if exists != 1 {
            return Err(TaskError::Invalid { field });
        }
        // A mention of someone who does not see the task's project tells them nothing.
        if !project_access::user_sees_task(&mut **tx, request.task_id, recipient).await? {
            continue;
        }
        let mut dedupe_key = format!(
            "{workspace_id}:{recipient}:{}:{}",
            request.kind,
            request.comment_id.unwrap_or(request.task_id)
        );
        if request.kind == "description_mentioned" {
            // a description can mention someone again later (see `DESCRIPTION_MENTION_WINDOW_MS`)
            dedupe_key.push_str(&format!(":{}", now.as_millis()));
        }
        sqlx::query(
            "INSERT INTO notifications \
             (id, workspace_id, recipient_user_id, actor_user_id, kind, task_id, comment_id, dedupe_key, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT DO NOTHING",
        )
        .bind(Id::new_v7().to_string())
        .bind(workspace_id.to_string())
        .bind(recipient.to_string())
        .bind(actor_id.to_string())
        .bind(request.kind)
        .bind(request.task_id.to_string())
        .bind(request.comment_id.map(|id| id.to_string()))
        .bind(dedupe_key)
        .bind(now.as_millis())
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}

/// Every label must belong to the task's project.
async fn validate_labels(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    ids: &[Id],
) -> Result<(), TaskError> {
    let mut unique = ids.to_vec();
    unique.sort_unstable();
    unique.dedup();
    if unique.len() != ids.len() {
        return Err(TaskError::Invalid { field: "label_ids" });
    }
    for id in ids {
        let exists: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM labels WHERE workspace_id = $1 AND project_id = $2 AND id = $3",
        )
        .bind(workspace_id.to_string())
        .bind(project_id.to_string())
        .bind(id.to_string())
        .fetch_one(&mut **tx)
        .await?;
        if exists != 1 {
            return Err(TaskError::Invalid { field: "label_ids" });
        }
    }
    Ok(())
}

fn validate_estimate(estimate: Option<i64>) -> Result<(), TaskError> {
    if estimate.is_some_and(|points| !(0..=MAX_ESTIMATE).contains(&points)) {
        return Err(TaskError::Invalid { field: "estimate" });
    }
    Ok(())
}

/// A per-project planning item a task points at.
#[derive(Clone, Copy)]
enum Plan {
    Milestone,
    Cycle,
}

/// Checks that `id` is a milestone or cycle of `project_id`, so a mismatch is a 422 naming the
/// field instead of the `tasks_*_validate_*` trigger's error.
async fn validate_plan(
    tx: &mut Transaction<'_, Any>,
    plan: Plan,
    project_id: Id,
    id: Option<Id>,
) -> Result<(), TaskError> {
    let Some(id) = id else {
        return Ok(());
    };
    let (sql, field) = match plan {
        Plan::Milestone => (
            "SELECT EXISTS(SELECT 1 FROM task_milestones WHERE id = $1 AND project_id = $2)",
            "milestone_id",
        ),
        Plan::Cycle => (
            "SELECT EXISTS(SELECT 1 FROM task_cycles WHERE id = $1 AND project_id = $2)",
            "cycle_id",
        ),
    };
    let Flag(exists) = sqlx::query_scalar(sql)
        .bind(id.to_string())
        .bind(project_id.to_string())
        .fetch_one(&mut **tx)
        .await?;
    if exists {
        Ok(())
    } else {
        Err(TaskError::Invalid { field })
    }
}

async fn replace_assignees(
    tx: &mut Transaction<'_, Any>,
    task_id: Id,
    ids: &[Id],
) -> Result<(), TaskError> {
    sqlx::query("DELETE FROM task_assignees WHERE task_id = $1")
        .bind(task_id.to_string())
        .execute(&mut **tx)
        .await?;
    for id in ids {
        let membership_id: String = sqlx::query_scalar(
            "SELECT id FROM memberships WHERE workspace_id = (SELECT workspace_id FROM tasks WHERE id = $1) AND user_id = $2 \
             AND role <> 'guest'",
        )
        .bind(task_id.to_string())
        .bind(id.to_string())
        .fetch_one(&mut **tx)
        .await?;
        sqlx::query(
            "INSERT INTO task_assignees (task_id, membership_id, user_id) VALUES ($1, $2, $3)",
        )
        .bind(task_id.to_string())
        .bind(membership_id)
        .bind(id.to_string())
        .execute(&mut **tx)
        .await?;
    }
    Ok(())
}

async fn replace_labels(
    tx: &mut Transaction<'_, Any>,
    task_id: Id,
    ids: &[Id],
) -> Result<(), TaskError> {
    sqlx::query("DELETE FROM task_labels WHERE task_id = $1")
        .bind(task_id.to_string())
        .execute(&mut **tx)
        .await?;
    for id in ids {
        sqlx::query("INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)")
            .bind(task_id.to_string())
            .bind(id.to_string())
            .execute(&mut **tx)
            .await?;
    }
    Ok(())
}

async fn insert_default_statuses(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    now: TimestampMillis,
) -> Result<(), TaskError> {
    for (position, (name, color, category)) in DEFAULT_STATUSES.into_iter().enumerate() {
        sqlx::query("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, version, created_at, updated_at) VALUES ($1, $2, $3, $4, '', $5, $6, $7, 0, $8, $9)")
            .bind(Id::new_v7().to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).bind(name).bind(color).bind(category.as_str()).bind(position as i64).bind(now.as_millis()).bind(now.as_millis()).execute(&mut **tx).await?;
    }
    Ok(())
}

/// What one update changed, for the activity feed: `{field: {from, to}}`, `{added, removed}` for
/// assignees and labels, `true` for long text. Parent and duplicate changes have their own events,
/// and a status that follows a duplicate mark is part of that event.
fn updated_fields(update: &TaskUpdate, before: &TaskRecord, after: &TaskRecord) -> Value {
    fn moved(before: &[Id], after: &[Id]) -> Value {
        let added: Vec<_> = after.iter().filter(|id| !before.contains(id)).collect();
        let removed: Vec<_> = before.iter().filter(|id| !after.contains(id)).collect();
        json!({ "added": added, "removed": removed })
    }
    let mut changes = serde_json::Map::new();
    if before.project_id != after.project_id {
        changes.insert(
            "project".into(),
            json!({ "from": before.project_id, "to": after.project_id }),
        );
    }
    if before.status_id != after.status_id && update.changes.duplicate_of_id.is_none() {
        changes.insert(
            "status".into(),
            json!({ "from": before.status_id, "to": after.status_id }),
        );
    }
    if before.priority != after.priority {
        changes.insert(
            "priority".into(),
            json!({ "from": before.priority, "to": after.priority }),
        );
    }
    if before.assignee_ids != after.assignee_ids {
        changes.insert(
            "assignees".into(),
            moved(&before.assignee_ids, &after.assignee_ids),
        );
    }
    if before.label_ids != after.label_ids {
        changes.insert("labels".into(), moved(&before.label_ids, &after.label_ids));
    }
    if before.due_at != after.due_at || before.due_start_at != after.due_start_at {
        changes.insert(
            "due".into(),
            json!({ "start": after.due_start_at, "end": after.due_at }),
        );
    }
    if before.title != after.title {
        changes.insert(
            "title".into(),
            json!({ "from": before.title, "to": after.title }),
        );
    }
    if before.description != after.description {
        changes.insert("description".into(), json!(true));
    }
    if before.source_url != after.source_url {
        changes.insert("source_url".into(), json!(true));
    }
    if before.recurrence != after.recurrence {
        changes.insert("recurrence".into(), json!(after.recurrence));
    }
    if before.milestone_id != after.milestone_id {
        changes.insert(
            "milestone".into(),
            json!({ "from": before.milestone_id, "to": after.milestone_id }),
        );
    }
    if before.cycle_id != after.cycle_id {
        changes.insert(
            "cycle".into(),
            json!({ "from": before.cycle_id, "to": after.cycle_id }),
        );
    }
    if before.estimate != after.estimate {
        changes.insert(
            "estimate".into(),
            json!({ "from": before.estimate, "to": after.estimate }),
        );
    }
    Value::Object(changes)
}

/// A member mentioned in a description again within this time (removed and added back while
/// editing) is not notified again.
const DESCRIPTION_MENTION_WINDOW_MS: i64 = 10 * 60 * 1000;

/// The markdown copy of a description is cut to this many characters.
const DESCRIPTION_MAX_CHARS: usize = 100_000;

/// The content policy of a task's description (its own attachments, no page blocks).
fn task_policy(workspace_id: Id, task_id: Id) -> LinkPolicy {
    LinkPolicy {
        kind: DocKind::Task,
        workspace_id,
        doc_id: task_id,
    }
}

/// The markdown of `blocks`, cut to [`DESCRIPTION_MAX_CHARS`].
fn description_markdown(blocks: &[Value]) -> String {
    blocks_to_markdown(blocks, &KeepLinks)
        .chars()
        .take(DESCRIPTION_MAX_CHARS)
        .collect()
}

/// Blocks sent for a description: sanitized, with their markdown copy.
pub(super) fn description_from_blocks(
    workspace_id: Id,
    task_id: Id,
    blocks: &[Value],
) -> (String, Vec<Value>) {
    let blocks = sanitize_blocks_for(blocks, &task_policy(workspace_id, task_id));
    (description_markdown(&blocks), blocks)
}

/// The blocks a description written before rich text has once it is opened (see
/// [`crate::collab::kind_task::content`]).
async fn imported_description(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    markdown: &str,
) -> Result<Vec<Value>, TaskError> {
    let members = members(&mut **tx, workspace_id).await?;
    Ok(markdown_to_blocks(markdown, &members))
}

/// The users of `candidates` who can be notified: active members of the workspace, not `author`.
async fn mentionable(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    candidates: Vec<Id>,
    author: Id,
) -> Result<Vec<Id>, TaskError> {
    let mut recipients = Vec::new();
    for user_id in candidates.into_iter().filter(|id| *id != author) {
        let Flag(member) = sqlx::query_scalar(
            "SELECT EXISTS(SELECT 1 FROM memberships JOIN users ON users.id = memberships.user_id \
             WHERE memberships.workspace_id = $1 AND memberships.user_id = $2 \
             AND memberships.role <> 'guest' AND users.suspended_at IS NULL)",
        )
        .bind(workspace_id.to_string())
        .bind(user_id.to_string())
        .fetch_one(&mut **tx)
        .await?;
        if member {
            recipients.push(user_id);
        }
    }
    Ok(recipients)
}

/// A comment's markdown and blocks: blocks are sanitized (an empty comment is invalid) and
/// rendered as markdown; markdown is kept as written and converted to blocks.
async fn comment_content(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    task_id: Id,
    content: &CommentContent,
) -> Result<(String, Vec<Value>), TaskError> {
    let policy = task_policy(workspace_id, task_id);
    match content {
        CommentContent::Blocks(blocks) => {
            let blocks = trim_comment_blocks(sanitize_blocks_for(blocks, &policy));
            if !has_content(&Value::Array(blocks.clone())) {
                return Err(TaskError::Invalid { field: "body_json" });
            }
            Ok((description_markdown(&blocks), blocks))
        }
        CommentContent::Markdown { body, .. } => {
            let body = body.trim();
            let blocks = imported_description(tx, workspace_id, body).await?;
            Ok((
                body.to_owned(),
                trim_comment_blocks(sanitize_blocks_for(&blocks, &policy)),
            ))
        }
    }
}

/// Whether blocks say anything: text other than whitespace, a mention, or an image or file.
fn has_content(value: &Value) -> bool {
    match value {
        Value::Array(items) => items.iter().any(has_content),
        Value::Object(map) => {
            let kind = map.get("type").and_then(Value::as_str);
            let text = map.get("text").and_then(Value::as_str);
            let url = map
                .get("props")
                .and_then(|props| props.get("url"))
                .and_then(Value::as_str);
            match kind {
                Some("text") => text.is_some_and(|text| !text.trim().is_empty()),
                Some("mention") => true,
                Some("image" | "file") if url.is_some_and(|url| !url.is_empty()) => true,
                _ => map
                    .iter()
                    .filter(|(key, _)| {
                        matches!(key.as_str(), "content" | "children" | "rows" | "cells")
                    })
                    .any(|(_, child)| has_content(child)),
            }
        }
        _ => false,
    }
}

/// Notifies members mentioned in `after` but not in `before` (`description_mentioned`); the
/// editor and people who left the workspace are skipped.
async fn notify_description_mentions(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    task_id: Id,
    before: &[Value],
    after: &[Value],
    editor: Id,
    now: TimestampMillis,
) -> Result<(), TaskError> {
    let known = mentioned_users(before);
    let added = mentioned_users(after)
        .into_keys()
        .filter(|id| !known.contains_key(id))
        .collect();
    let mut recipients = Vec::new();
    for user_id in mentionable(tx, workspace_id, added, editor).await? {
        let Flag(recent) = sqlx::query_scalar(
            "SELECT EXISTS(SELECT 1 FROM notifications WHERE task_id = $1 AND recipient_user_id = $2 \
             AND kind = 'description_mentioned' AND created_at > $3)",
        )
        .bind(task_id.to_string())
        .bind(user_id.to_string())
        .bind(now.as_millis() - DESCRIPTION_MENTION_WINDOW_MS)
        .fetch_one(&mut **tx)
        .await?;
        if !recent {
            recipients.push(user_id);
        }
    }
    if recipients.is_empty() {
        return Ok(());
    }
    notify_users(
        tx,
        workspace_id,
        editor,
        NotificationRequest {
            kind: "description_mentioned",
            task_id,
            comment_id: None,
            recipients: &recipients,
        },
        now,
    )
    .await
}

/// Writes a co-edited description: `description_json` and its markdown copy, without a version
/// bump (title, status and the other fields keep their version check). `updated_at` always moves
/// forward, also within one millisecond, so the task's [`revision`] changes with every edit.
/// With `audit`, records `task.updated` (which also tells other clients to refresh). Returns
/// whether anything changed.
#[allow(clippy::too_many_arguments)]
pub(crate) async fn project_task_description(
    tx: &mut Transaction<'_, Any>,
    task_id: Id,
    workspace_id: Id,
    blocks: &[Value],
    editor: Option<Id>,
    audit: bool,
    request_id: &str,
    now: TimestampMillis,
) -> Result<bool, TaskError> {
    let row = sqlx::query(
        "SELECT description, description_json FROM tasks WHERE id = $1 AND workspace_id = $2",
    )
    .bind(task_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut **tx)
    .await?
    .ok_or(TaskError::NotFound)?;
    let stored: Option<Vec<Value>> = row
        .get::<Option<String>, _>("description_json")
        .and_then(|json| serde_json::from_str(&json).ok());
    if stored.as_deref() == Some(blocks) {
        return Ok(false);
    }
    if let Some(editor) = editor {
        let before = match stored {
            Some(blocks) => blocks,
            None => {
                imported_description(tx, workspace_id, &row.get::<String, _>("description")).await?
            }
        };
        notify_description_mentions(tx, workspace_id, task_id, &before, blocks, editor, now)
            .await?;
    }
    let markdown = description_markdown(blocks);
    sqlx::query(
        "UPDATE tasks SET description_json = $1, description = $2, \
         updated_at = CASE WHEN updated_at < $3 THEN $3 ELSE updated_at + 1 END WHERE id = $4",
    )
    .bind(Value::Array(blocks.to_vec()).to_string())
    .bind(&markdown)
    .bind(now.as_millis())
    .bind(task_id.to_string())
    .execute(&mut **tx)
    .await?;
    if audit && let Some(editor) = editor {
        audit::record(
            tx,
            workspace_id,
            Some(editor),
            "task.updated",
            AuditOutcome::Success,
            "task",
            Some(task_id),
            request_id,
            json!({ "changes": { "description": true } }),
            now,
        )
        .await?;
    }
    Ok(true)
}

/// Who moved a record to the trash: the actor of its trash audit row. That row is written in
/// the same transaction with `occurred_at` equal to the record's `deleted_at`.
async fn deleted_by(
    pool: &sqlx::AnyPool,
    workspace_id: Id,
    (action, resource_type): (&str, &str),
    resource_id: Id,
    deleted_at: TimestampMillis,
) -> Result<Option<Id>, TaskError> {
    let actor: Option<Option<String>> = sqlx::query_scalar(
        "SELECT actor_id FROM audit_events WHERE workspace_id = $1 AND occurred_at = $2 \
         AND action = $3 AND resource_type = $4 AND resource_id = $5 ORDER BY id DESC LIMIT 1",
    )
    .bind(workspace_id.to_string())
    .bind(deleted_at.as_millis())
    .bind(action)
    .bind(resource_type)
    .bind(resource_id.to_string())
    .fetch_optional(pool)
    .await?;
    actor.flatten().map(parse_id).transpose()
}

#[allow(clippy::too_many_arguments)]
pub(super) async fn record_mutation(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    action: &str,
    resource_type: &str,
    resource_id: Id,
    request_id: &str,
    now: TimestampMillis,
) -> Result<(), TaskError> {
    audit::record(
        tx,
        workspace_id,
        Some(actor_id),
        action,
        AuditOutcome::Success,
        resource_type,
        Some(resource_id),
        request_id,
        json!({}),
        now,
    )
    .await?;
    Ok(())
}

async fn github_service_account_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    now: TimestampMillis,
) -> Result<(Id, String), TaskError> {
    // Revoking tokens never disables this account; one disabled otherwise is enabled again, as
    // the unique name allows only one.
    if let Some((id, name)) = sqlx::query_as::<_, (String, String)>(
        "UPDATE service_accounts SET disabled_at = NULL WHERE workspace_id = $1 AND lower(name) = 'github' RETURNING id, name",
    ).bind(workspace_id.to_string()).fetch_optional(&mut **tx).await? {
        return Ok((parse_id(id)?, name));
    }
    let id = Id::new_v7();
    sqlx::query("INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) VALUES ($1, $2, 'GitHub', $3, $4)")
        .bind(id.to_string()).bind(workspace_id.to_string()).bind(actor_id.to_string())
        .bind(now.as_millis()).execute(&mut **tx).await?;
    Ok((id, "GitHub".to_owned()))
}

#[allow(clippy::too_many_arguments)]
async fn record_principal_mutation(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    service_account: Option<(Id, &str)>,
    action: &str,
    resource_type: &str,
    resource_id: Id,
    request_id: &str,
    now: TimestampMillis,
) -> Result<(), TaskError> {
    if let Some((service_account_id, service_account_name)) = service_account {
        audit::record(
            tx,
            workspace_id,
            None,
            action,
            AuditOutcome::Success,
            resource_type,
            Some(resource_id),
            request_id,
            json!({
                "actor_service_account_id": service_account_id,
                "actor_service_account_name": service_account_name,
            }),
            now,
        )
        .await?;
        Ok(())
    } else {
        record_mutation(
            tx,
            workspace_id,
            actor_id,
            action,
            resource_type,
            resource_id,
            request_id,
            now,
        )
        .await
    }
}

fn is_unique_violation(result: &Result<sqlx::any::AnyQueryResult, sqlx::Error>) -> bool {
    matches!(result, Err(sqlx::Error::Database(error)) if error.is_unique_violation())
}

pub(super) fn check_version<T: Serialize>(
    expected: u64,
    current: u64,
    record: &T,
) -> Result<(), TaskError> {
    if expected == current {
        Ok(())
    } else {
        Err(TaskError::VersionConflict {
            current: Box::new(serde_json::to_value(record).map_err(|_| TaskError::Conflict)?),
        })
    }
}

pub(super) async fn project_in_tx(
    tx: &mut Transaction<'_, Any>,
    scope: ProjectScope,
    workspace_id: Id,
    project_id: Id,
    deleted: bool,
) -> Result<ProjectRecord, TaskError> {
    let row = sqlx::query(sqlx::AssertSqlSafe(format!(
        "SELECT id, workspace_id, name, COALESCE(restore_project_key, project_key) AS project_key, color, auto_close_parent, auto_close_sub_issues, private, version, deleted_at, created_at, updated_at, (SELECT updated_at FROM project_icons WHERE project_icons.project_id = projects.id) AS icon_updated_at \
         FROM projects WHERE id = $1 AND workspace_id = $2 AND (($3 = 1 AND deleted_at IS NOT NULL) OR ($4 = 0 AND deleted_at IS NULL)) AND {}",
        scope.project("projects.id")
    )))
    .bind(project_id.to_string()).bind(workspace_id.to_string()).bind(i64::from(deleted)).bind(i64::from(deleted))
    .fetch_optional(&mut **tx).await?.ok_or(TaskError::NotFound)?;
    project_from_row(row)
}

async fn status_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    status_id: Id,
) -> Result<StatusRecord, TaskError> {
    let row = sqlx::query("SELECT id, workspace_id, project_id, name, description, color, category, position, version FROM task_statuses WHERE id = $1 AND workspace_id = $2 AND project_id = $3")
        .bind(status_id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).fetch_optional(&mut **tx).await?.ok_or(TaskError::NotFound)?;
    status_from_row(row)
}

async fn label_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    project_id: Id,
    label_id: Id,
) -> Result<LabelRecord, TaskError> {
    let row = sqlx::query("SELECT id, workspace_id, project_id, name, color, version FROM labels WHERE id = $1 AND workspace_id = $2 AND project_id = $3")
        .bind(label_id.to_string()).bind(workspace_id.to_string()).bind(project_id.to_string()).fetch_optional(&mut **tx).await?.ok_or(TaskError::NotFound)?;
    label_from_row(row)
}

/// Deletes the task `task_id` forever, for the trash retention purge and [`TaskRepository::purge_task`]:
/// its attachments (their blobs, and the stored files through `attachment_file_deletions`, when
/// no other reference holds them), the duplicates it held, and through the foreign keys its
/// comments, relations, description document and the rest. Returns how many attachment
/// references and blobs went.
pub(crate) async fn purge_task_in_tx(
    tx: &mut Transaction<'_, Any>,
    task_id: &str,
    now: TimestampMillis,
) -> Result<(u64, u64), TaskError> {
    let blobs = sqlx::query(
        "SELECT DISTINCT attachment_blobs.id, attachment_blobs.storage_key \
         FROM attachment_references JOIN attachment_blobs ON attachment_blobs.id = attachment_references.blob_id \
         WHERE attachment_references.task_id = $1",
    )
    .bind(task_id)
    .fetch_all(&mut **tx)
    .await?;
    let references = sqlx::query("DELETE FROM attachment_references WHERE task_id = $1")
        .bind(task_id)
        .execute(&mut **tx)
        .await?
        .rows_affected();
    task_relations::release_duplicates_in_tx(tx, task_id, now).await?;
    sqlx::query("DELETE FROM tasks WHERE id = $1")
        .bind(task_id)
        .execute(&mut **tx)
        .await?;
    let mut blobs_purged = 0;
    for blob in blobs {
        let blob_id: String = blob.get("id");
        let held: i64 = sqlx::query_scalar(BLOB_REFERENCE_COUNT)
            .bind(&blob_id)
            .bind(&blob_id)
            .fetch_one(&mut **tx)
            .await?;
        if held == 0 {
            sqlx::query(
                "INSERT INTO attachment_file_deletions \
                 (id, path_kind, path, created_at) VALUES ($1, 'blob', $2, $3) \
                 ON CONFLICT DO NOTHING",
            )
            .bind(Id::new_v7().to_string())
            .bind(blob.get::<String, _>("storage_key"))
            .bind(now.as_millis())
            .execute(&mut **tx)
            .await?;
            blobs_purged += sqlx::query("DELETE FROM attachment_blobs WHERE id = $1")
                .bind(blob_id)
                .execute(&mut **tx)
                .await?
                .rows_affected();
        }
    }
    Ok((references, blobs_purged))
}

pub(super) async fn task_in_tx(
    tx: &mut Transaction<'_, Any>,
    scope: ProjectScope,
    workspace_id: Id,
    task_id: Id,
    deleted: bool,
) -> Result<TaskRecord, TaskError> {
    let sql = format!(
        "SELECT {} FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2 \
         AND (($3 = 1 AND tasks.deleted_at IS NOT NULL) OR ($4 = 0 AND tasks.deleted_at IS NULL)) AND ($5 = 1 OR projects.deleted_at IS NULL) AND {}",
        task_columns(connection_backend(tx), true, scope),
        scope.project("tasks.project_id")
    );
    let row = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(task_id.to_string())
        .bind(workspace_id.to_string())
        .bind(i64::from(deleted))
        .bind(i64::from(deleted))
        .bind(i64::from(deleted))
        .fetch_optional(&mut **tx)
        .await?
        .ok_or(TaskError::NotFound)?;
    task_from_row_tx(tx, row).await
}

/// A task, live or in the trash, with its project key, for an outgoing webhook event.
pub(crate) async fn webhook_task_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    task_id: Id,
) -> Result<Option<(TaskRecord, String)>, TaskError> {
    let sql = format!(
        "SELECT {}, projects.project_key AS webhook_project_key FROM tasks \
         JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1 AND tasks.workspace_id = $2",
        task_columns(connection_backend(tx), false, ProjectScope::All)
    );
    let Some(row) = sqlx::query(sqlx::AssertSqlSafe(sql))
        .bind(task_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_optional(&mut **tx)
        .await?
    else {
        return Ok(None);
    };
    let key: String = row.get("webhook_project_key");
    Ok(Some((task_from_row_tx(tx, row).await?, key)))
}

async fn comment_in_tx(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    task_id: Id,
    comment_id: Id,
    actor: &Actor,
) -> Result<CommentRecord, TaskError> {
    let row = sqlx::query("SELECT task_comments.id, task_comments.workspace_id, task_id, author_id, author_service_account_id, service_accounts.name AS author_service_account_name, parent_id, task_comments.external_id, body, body_json, task_comments.version, task_comments.created_at, task_comments.updated_at, (SELECT tasks.project_id FROM tasks WHERE tasks.id = task_comments.task_id) AS project_id FROM task_comments LEFT JOIN service_accounts ON service_accounts.id = task_comments.author_service_account_id WHERE task_comments.id = $1 AND task_comments.workspace_id = $2 AND task_id = $3")
        .bind(comment_id.to_string()).bind(workspace_id.to_string()).bind(task_id.to_string()).fetch_optional(&mut **tx).await?.ok_or(TaskError::NotFound)?;
    comment_from_row(row, actor)
}

fn project_from_row(row: sqlx::any::AnyRow) -> Result<ProjectRecord, TaskError> {
    Ok(ProjectRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        name: row.get("name"),
        key: row.get("project_key"),
        color: row.get("color"),
        auto_close_parent: row.get("auto_close_parent"),
        auto_close_sub_issues: row.get("auto_close_sub_issues"),
        private: row.get("private"),
        icon_url: project_icon_url(
            parse_id(row.get("workspace_id"))?,
            parse_id(row.get("id"))?,
            row.get("icon_updated_at"),
        ),
        version: parse_version(row.get("version"))?,
        deleted_at: row
            .get::<Option<i64>, _>("deleted_at")
            .map(TimestampMillis::from_millis),
        created_at: TimestampMillis::from_millis(row.get("created_at")),
        updated_at: TimestampMillis::from_millis(row.get("updated_at")),
    })
}

fn status_from_row(row: sqlx::any::AnyRow) -> Result<StatusRecord, TaskError> {
    Ok(StatusRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        project_id: parse_id(row.get("project_id"))?,
        name: row.get("name"),
        description: row.get("description"),
        color: row.get("color"),
        category: row.get("category"),
        position: row.get("position"),
        version: parse_version(row.get("version"))?,
    })
}

fn label_from_row(row: sqlx::any::AnyRow) -> Result<LabelRecord, TaskError> {
    Ok(LabelRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        project_id: parse_id(row.get("project_id"))?,
        name: row.get("name"),
        color: row.get("color"),
        version: parse_version(row.get("version"))?,
    })
}

async fn task_from_row(
    pool: &sqlx::AnyPool,
    row: sqlx::any::AnyRow,
) -> Result<TaskRecord, TaskError> {
    let mut task = task_from_row_without_fields(pool, row).await?;
    task.field_values = fields::values_by_task(pool, &[task.id])
        .await?
        .remove(&task.id)
        .unwrap_or_default();
    Ok(task)
}

/// [`task_from_row`] with empty `field_values`, for lists that load them in one query.
async fn task_from_row_without_fields(
    pool: &sqlx::AnyPool,
    row: sqlx::any::AnyRow,
) -> Result<TaskRecord, TaskError> {
    let id = parse_id(row.get("id"))?;
    let assignee_ids = sqlx::query_scalar::<_, String>(
        "SELECT task_assignees.user_id FROM task_assignees \
         JOIN memberships ON memberships.id = task_assignees.membership_id \
         JOIN users ON users.id = task_assignees.user_id \
         JOIN tasks ON tasks.id = task_assignees.task_id \
         WHERE task_assignees.task_id = $1 AND memberships.workspace_id = tasks.workspace_id \
         AND memberships.user_id = task_assignees.user_id AND users.suspended_at IS NULL \
         ORDER BY task_assignees.user_id",
    )
    .bind(id.to_string())
    .fetch_all(pool)
    .await?
    .into_iter()
    .map(parse_id)
    .collect::<Result<_, _>>()?;
    let label_ids = sqlx::query_scalar::<_, String>(
        "SELECT label_id FROM task_labels WHERE task_id = $1 ORDER BY label_id",
    )
    .bind(id.to_string())
    .fetch_all(pool)
    .await?
    .into_iter()
    .map(parse_id)
    .collect::<Result<_, _>>()?;
    task_record_from_row(row, id, assignee_ids, label_ids)
}

async fn task_from_row_tx(
    tx: &mut Transaction<'_, Any>,
    row: sqlx::any::AnyRow,
) -> Result<TaskRecord, TaskError> {
    let id = parse_id(row.get("id"))?;
    let assignee_ids = sqlx::query_scalar::<_, String>(
        "SELECT task_assignees.user_id FROM task_assignees \
         JOIN memberships ON memberships.id = task_assignees.membership_id \
         JOIN users ON users.id = task_assignees.user_id \
         JOIN tasks ON tasks.id = task_assignees.task_id \
         WHERE task_assignees.task_id = $1 AND memberships.workspace_id = tasks.workspace_id \
         AND memberships.user_id = task_assignees.user_id AND users.suspended_at IS NULL \
         ORDER BY task_assignees.user_id",
    )
    .bind(id.to_string())
    .fetch_all(&mut **tx)
    .await?
    .into_iter()
    .map(parse_id)
    .collect::<Result<_, _>>()?;
    let label_ids = sqlx::query_scalar::<_, String>(
        "SELECT label_id FROM task_labels WHERE task_id = $1 ORDER BY label_id",
    )
    .bind(id.to_string())
    .fetch_all(&mut **tx)
    .await?
    .into_iter()
    .map(parse_id)
    .collect::<Result<_, _>>()?;
    let mut task = task_record_from_row(row, id, assignee_ids, label_ids)?;
    task.field_values = fields::values_by_task(&mut **tx, &[id])
        .await?
        .remove(&id)
        .unwrap_or_default();
    Ok(task)
}

/// Correlated subquery rendering the live duplicate target of `task_id_sql` as a JSON object,
/// or NULL when the task is not a duplicate, its target (or target's project) is in the trash, or
/// the target's project is out of `scope`.
fn duplicate_of_subquery(backend: Backend, scope: ProjectScope, task_id_sql: &str) -> String {
    let (open, close) = json_object_sql(backend);
    let visible = scope.project("canonical.project_id");
    format!(
        "(SELECT {open}'id', canonical.id, 'project_id', canonical.project_id, 'project_key', canonical_project.project_key, 'number', canonical.number, 'title', canonical.title{close} \
         FROM task_relations AS duplicate_relation \
         JOIN tasks AS canonical ON canonical.id = duplicate_relation.related_task_id \
         JOIN projects AS canonical_project ON canonical_project.id = canonical.project_id \
         WHERE duplicate_relation.task_id = {task_id_sql} AND duplicate_relation.type = 'duplicate' \
         AND canonical.deleted_at IS NULL AND canonical_project.deleted_at IS NULL AND {visible})"
    )
}

/// Opening and closing of a `json_object(...)` call whose result decodes as TEXT on `backend`.
pub(super) fn json_object_sql(backend: Backend) -> (&'static str, &'static str) {
    match backend {
        Backend::Sqlite => ("json_object(", ")"),
        Backend::Postgres => ("json_build_object(", ")::text"),
    }
}

/// The backend `connection` talks to (for queries that only have a transaction at hand).
pub(super) fn connection_backend(connection: &sqlx::AnyConnection) -> Backend {
    if connection.backend_name() == "PostgreSQL" {
        Backend::Postgres
    } else {
        Backend::Sqlite
    }
}

/// The progress columns of milestones or cycles in `table`, whose tasks point at it through
/// `tasks.{column}`: `(select list, join)`. The query must end with `GROUP BY {table}.id`.
/// Live tasks count; cancelled and duplicate tasks count in neither number, and only the
/// completed category is done.
fn plan_progress_sql(table: &'static str, column: &'static str) -> (String, String) {
    let completed = "plan_status.category = 'completed'";
    (
        format!(
            "COUNT(plan_task.id) AS task_count, \
             CAST(COALESCE(SUM(CASE WHEN {completed} THEN 1 ELSE 0 END), 0) AS BIGINT) AS completed_count, \
             CAST(COALESCE(SUM(plan_task.estimate), 0) AS BIGINT) AS estimate_total, \
             CAST(COALESCE(SUM(CASE WHEN {completed} THEN plan_task.estimate ELSE 0 END), 0) AS BIGINT) AS estimate_completed"
        ),
        format!(
            "LEFT JOIN (tasks AS plan_task JOIN task_statuses AS plan_status \
             ON plan_status.id = plan_task.status_id AND plan_status.category NOT IN ('cancelled', 'duplicate')) \
             ON plan_task.{column} = {table}.id AND plan_task.deleted_at IS NULL"
        ),
    )
}

/// The column list every `TaskRecord` query selects (decoded by `task_record_from_row`). Lists leave
/// `description_json` out (`rich = false`, null in the record): it is several times larger than the
/// markdown and only the task view needs it. What the record says about other tasks (parent,
/// duplicate target, sub-issue counts) leaves out tasks in projects out of `scope`. `blocked` is
/// a fact about the task itself and counts every open blocker.
fn task_columns(backend: Backend, rich: bool, scope: ProjectScope) -> String {
    let visible_child = scope.project("child.project_id");
    format!(
        "tasks.id, tasks.workspace_id, tasks.project_id, tasks.status_id, tasks.number, tasks.title, \
         tasks.description, {} AS description_json, \
         COALESCE((SELECT epoch FROM task_collab_docs WHERE task_collab_docs.task_id = tasks.id), \
         (SELECT generation FROM page_collab_meta WHERE page_collab_meta.id = 1), '') AS collab_epoch, \
         tasks.source_url, tasks.priority, tasks.position, tasks.creator_id, \
         tasks.completed_at, tasks.external_id, tasks.creator_service_account_id, \
         (SELECT name FROM service_accounts WHERE id = tasks.creator_service_account_id) AS creator_service_account_name, \
         tasks.due_start_at, tasks.due_at, {} AS recurrence_json, tasks.milestone_id, tasks.cycle_id, tasks.estimate, \
         tasks.version, tasks.deleted_at, tasks.created_at, tasks.updated_at, \
         {} AS duplicate_of_json, \
         EXISTS (SELECT 1 FROM task_relations AS blocker_relation \
                 JOIN tasks AS blocker ON blocker.id = blocker_relation.task_id \
                 JOIN projects AS blocker_project ON blocker_project.id = blocker.project_id \
                 JOIN task_statuses AS blocker_status ON blocker_status.id = blocker.status_id \
                 WHERE blocker_relation.related_task_id = tasks.id AND blocker_relation.type = 'blocks' \
                 AND blocker.deleted_at IS NULL AND blocker_project.deleted_at IS NULL \
                 AND blocker_status.category NOT IN ('completed', 'cancelled', 'duplicate')) AS blocked, \
         tasks.parent_task_id, {} AS parent_json, \
         (SELECT COUNT(*) FROM tasks AS child \
          JOIN projects AS child_project ON child_project.id = child.project_id \
          WHERE child.parent_task_id = tasks.id AND child.deleted_at IS NULL \
          AND child_project.deleted_at IS NULL AND {visible_child}) AS sub_issue_count, \
         (SELECT COUNT(*) FROM tasks AS child \
          JOIN projects AS child_project ON child_project.id = child.project_id \
          JOIN task_statuses AS child_status ON child_status.id = child.status_id \
          WHERE child.parent_task_id = tasks.id AND child.deleted_at IS NULL \
          AND child_project.deleted_at IS NULL AND {visible_child} \
          AND child_status.category IN ('completed', 'cancelled', 'duplicate')) AS sub_issue_closed_count",
        if rich {
            "tasks.description_json"
        } else {
            "NULL"
        },
        {
            let (open, close) = json_object_sql(backend);
            task_recurrences::json_subquery(open, close)
        },
        duplicate_of_subquery(backend, scope, "tasks.id"),
        sub_issues::parent_subquery(backend, scope, "tasks.parent_task_id")
    )
}

/// The one rule for project keys: trimmed and upper-cased, 1 to 20 of `A-Z`, `0-9` and `_`.
/// Returns the stored form, or `None` when `value` is not a key.
#[must_use]
pub fn normalize_project_key(value: &str) -> Option<String> {
    let key = value.trim().to_ascii_uppercase();
    let valid = !key.is_empty()
        && key.len() <= 20
        && key
            .bytes()
            .all(|byte| byte.is_ascii_uppercase() || byte.is_ascii_digit() || byte == b'_');
    valid.then_some(key)
}

/// Splits a task identifier such as `eng-12` into the upper-cased project key and the number.
/// Project keys never contain `-`, so the number follows the last one.
#[must_use]
pub fn parse_task_identifier(value: &str) -> Option<(String, i64)> {
    let (key, number) = value.trim().rsplit_once('-')?;
    let key = normalize_project_key(key)?;
    if number.is_empty() || !number.bytes().all(|byte| byte.is_ascii_digit()) {
        return None;
    }
    let number = number.parse::<i64>().ok().filter(|number| *number > 0)?;
    Some((key, number))
}

pub(super) fn parse_task_ref(value: Option<String>) -> Result<Option<TaskRef>, TaskError> {
    value
        .map(|json| serde_json::from_str(&json).map_err(|_| TaskError::Conflict))
        .transpose()
}

fn task_record_from_row(
    row: sqlx::any::AnyRow,
    id: Id,
    assignee_ids: Vec<Id>,
    label_ids: Vec<Id>,
) -> Result<TaskRecord, TaskError> {
    let creator_service_account_id = row
        .get::<Option<String>, _>("creator_service_account_id")
        .map(parse_id)
        .transpose()?;
    Ok(TaskRecord {
        id,
        workspace_id: parse_id(row.get("workspace_id"))?,
        project_id: parse_id(row.get("project_id"))?,
        status_id: parse_id(row.get("status_id"))?,
        // Assigned by the `tasks_number_*` triggers, so never NULL once the insert finished.
        number: row.get::<Option<i64>, _>("number").unwrap_or_default(),
        title: row.get("title"),
        description: row.get("description"),
        description_json: row
            .get::<Option<String>, _>("description_json")
            .and_then(|json| serde_json::from_str(&json).ok()),
        collab_epoch: row.get("collab_epoch"),
        source_url: row.get("source_url"),
        priority: row.get("priority"),
        position: row.get("position"),
        creator_id: if creator_service_account_id.is_some() {
            None
        } else {
            Some(parse_id(row.get("creator_id"))?)
        },
        completed_at: row
            .get::<Option<i64>, _>("completed_at")
            .map(TimestampMillis::from_millis),
        external_id: row.get("external_id"),
        creator_service_account_id,
        creator_service_account_name: row.get("creator_service_account_name"),
        assignee_ids,
        label_ids,
        due_start_at: row
            .get::<Option<i64>, _>("due_start_at")
            .map(TimestampMillis::from_millis),
        due_at: row
            .get::<Option<i64>, _>("due_at")
            .map(TimestampMillis::from_millis),
        recurrence: task_recurrences::from_json(row.get("recurrence_json")),
        milestone_id: optional_id(row.get("milestone_id"))?,
        cycle_id: optional_id(row.get("cycle_id"))?,
        estimate: row.get("estimate"),
        version: parse_version(row.get("version"))?,
        deleted_at: row
            .get::<Option<i64>, _>("deleted_at")
            .map(TimestampMillis::from_millis),
        created_at: TimestampMillis::from_millis(row.get("created_at")),
        updated_at: TimestampMillis::from_millis(row.get("updated_at")),
        duplicate_of: parse_task_ref(row.get("duplicate_of_json"))?,
        blocked: row.get::<bool, _>("blocked"),
        parent_task_id: optional_id(row.get("parent_task_id"))?,
        parent: parse_task_ref(row.get("parent_json"))?,
        sub_issue_count: row.get("sub_issue_count"),
        sub_issue_closed_count: row.get("sub_issue_closed_count"),
        field_values: Vec::new(),
        ancestors: None,
        trashed_descendant_count: None,
    })
}

fn optional_id(value: Option<String>) -> Result<Option<Id>, TaskError> {
    value.map(parse_id).transpose()
}

fn notification_from_row(row: sqlx::any::AnyRow) -> Result<NotificationRecord, TaskError> {
    Ok(NotificationRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        recipient_user_id: parse_id(row.get("recipient_user_id"))?,
        actor_user_id: parse_id(row.get("actor_user_id"))?,
        kind: row.get("kind"),
        task_id: optional_id(row.get("task_id"))?,
        comment_id: optional_id(row.get("comment_id"))?,
        page_id: optional_id(row.get("page_id"))?,
        page_thread_id: optional_id(row.get("page_thread_id"))?,
        page_comment_id: optional_id(row.get("page_comment_id"))?,
        page_block_id: row.get("page_block_id"),
        chat_conversation_id: optional_id(row.get("chat_conversation_id"))?,
        chat_message_id: optional_id(row.get("chat_message_id"))?,
        import_source: row.get("import_source"),
        import_id: optional_id(row.get("import_id"))?,
        import_status: row.get("import_status"),
        github_repository: row.get("github_repository"),
        github_pull_number: row.get("github_pull_number"),
        github_actor_login: row.get("github_actor_login"),
        github_review_state: row.get("github_review_state"),
        chat_report_id: optional_id(row.get("chat_report_id"))?,
        drive_item_id: optional_id(row.get("drive_item_id"))?,
        drive_id: optional_id(row.get("drive_id"))?,
        drive_item_name: row.get("drive_item_name"),
        drive_item_kind: row.get("drive_item_kind"),
        drive_name: row.get("drive_name"),
        read_at: row
            .get::<Option<i64>, _>("read_at")
            .map(TimestampMillis::from_millis),
        created_at: TimestampMillis::from_millis(row.get("created_at")),
    })
}

fn comment_from_row(row: sqlx::any::AnyRow, actor: &Actor) -> Result<CommentRecord, TaskError> {
    let author_id = parse_id(row.get("author_id"))?;
    let author_service_account_id = row
        .get::<Option<String>, _>("author_service_account_id")
        .map(parse_id)
        .transpose()?;
    let member_author = author_service_account_id.is_none().then_some(author_id);
    Ok(CommentRecord {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        task_id: parse_id(row.get("task_id"))?,
        author_id,
        author_service_account_id,
        author_service_account_name: row.get("author_service_account_name"),
        can_edit: actor.can_edit_comment(member_author),
        can_delete: actor.can_delete_comment(parse_id(row.get("project_id"))?, member_author),
        parent_id: row
            .get::<Option<String>, _>("parent_id")
            .map(parse_id)
            .transpose()?,
        external_id: row.get("external_id"),
        body: row.get("body"),
        body_json: row
            .get::<Option<String>, _>("body_json")
            .and_then(|json| serde_json::from_str(&json).ok()),
        version: parse_version(row.get("version"))?,
        created_at: TimestampMillis::from_millis(row.get("created_at")),
        updated_at: TimestampMillis::from_millis(row.get("updated_at")),
    })
}

pub(super) fn parse_id(value: String) -> Result<Id, TaskError> {
    value.parse().map_err(|_| TaskError::Conflict)
}
fn parse_version(value: i64) -> Result<u64, TaskError> {
    u64::try_from(value).map_err(|_| TaskError::Conflict)
}
