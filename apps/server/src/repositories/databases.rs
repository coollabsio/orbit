//! Docs databases (P1): a page of kind `database` holds typed properties, saved table and board
//! views and rows. A row is a page whose parent is the database page, so rows get co-editing, comments,
//! history, trash and search as pages. A row's property values live in `page_property_values`
//! (a missing row is an empty value); the `title`, `created_*` and `last_edited_*` properties store
//! nothing and read the row's page columns. Access is the database page's: whoever sees the page
//! reads and writes it. The page lock freezes properties and views, not rows or values.

use std::collections::{BTreeMap, HashMap};
use std::sync::{Mutex, OnceLock, PoisonError};

use orbit_platform::{Database, Id, TimestampMillis};
use serde::Serialize;
use serde_json::{Value, json};
use sqlx::{Any, Transaction};
use thiserror::Error;
use utoipa::ToSchema;

use super::billing::{TrialCapacityError, TrialLimitReached};
use super::pages::{PageError, PageKind, PageRecord, page_in_tx};
pub use super::task_filter::GroupOp;
use super::tasks::{TaskError, require_access_tx};
use crate::audit::{self, AuditOutcome};

mod agent;
mod agent_schema;
mod agent_views;
mod batches;
mod board;
mod buttons;
mod calculate;
mod calendar;
mod cells;
mod computed;
mod computed_deps;
mod computed_store;
mod contact;
mod copy;
mod export;
mod files;
mod forms;
mod formula;
mod gallery;
mod import;
mod links;
mod model;
mod moves;
mod planner;
mod properties;
mod query;
mod relation_import;
mod relations;
mod rollups;
mod rows;
mod schema;
mod search;
mod sql_query;
mod templates;
mod timeline;
mod unique_id;
mod values;
mod view_config;
mod view_query;
mod views;
mod window;
pub use agent::{AgentDatabase, AgentQuery, AgentRow, AgentRowPage, AgentTemplate, invalid_detail};
pub use agent_schema::AgentPropertyChanges;
pub use agent_views::{AgentPropertySpec, AgentViewChanges, AgentViewDetail, AgentViewSpec};
pub(super) use batches::{ROWS_PER_TRANSACTION, WriteBatches};
pub use buttons::{ButtonAction, ButtonConfig, ButtonPress, CreatedRow, MAX_ACTIONS};
pub use calendar::CalendarMode;
pub(super) use cells::title_key;
pub use computed::{ComputeScope, RelatedPage, is_computed};
pub(super) use computed_store::queue_if_needed as queue_computed_values;
use computed_store::store_rows as store_computed_rows;
pub use computed_store::{COMPUTED_VALUES_JOB, ComputedValuesRun, computed_values_job_kind};
pub(super) use copy::{
    DatabaseData, RowsInto, copy_database_data, retain_fitting_values, write_database_schema,
    write_row_values,
};
pub use export::{ExportDatabase, ExportRow, cell_text, is_number};
pub(super) use files::FileCopies;
pub use files::{FileRef, MAX_FILES, first_image_url};
pub use forms::{FormAccess, FormConfig, FormQuestion, FormSubmission, MAX_SUBMISSIONS_PER_HOUR};
pub use formula::{
    FormulaConfig, FormulaPreview, FormulaProblem, FormulaSample, checked as check_formula,
};
pub use gallery::{CardPreview, CardSize, RowPreview};
pub use import::{
    CsvImport, ImportColumn, ImportColumnResult, ImportResult, ImportTarget, MAX_IMPORT_COLUMNS,
};
pub use links::{DatabaseLink, LinkedViews, MAX_LINK_VIEWS, link_block, without_link_blocks};
pub(super) use links::{LinkCopy, block_links, copy_links, linked_databases};
pub use model::{
    DateConfig, DateFormat, NumberConfig, NumberFormat, OptionColor, PropertyKind, PropertyType,
    SelectOption, StatusGroup, StatusOption, TimeFormat,
};
use model::{copy_name, default_status_options, select_options};
pub(super) use moves::carry_row_values;
use properties::{insert_property, properties_ids, properties_in_tx, renumber_rows};
pub use relation_import::{ImportedRelation, ImportedRollup, ImportedSide};
pub use relations::{MAX_LINKS, RelationConfig, RelationLimit};
pub use rollups::{RollupConfig, RollupFunction};
pub(super) use rows::{RowKey, row_keys_after};
use rows::{
    children_in_tx, insert_index, parse_values, require_row, rows_in_tx, single_row, write_values,
};
pub use schema::{DatabaseSchema, SchemaProperty, SchemaView};
pub(super) use schema::{insert_schema, insert_schema_rows};
pub use search::{SEARCH_TEXT_JOB, row_search_lines, search_text_job_kind};
pub use templates::{DatabaseTemplate, NewTemplate, TemplateChanges};
pub(super) use templates::{NOT_TEMPLATE, TemplateCopy, is_template};
pub use timeline::TimelineZoom;
pub use unique_id::UniqueIdConfig;
pub(super) use unique_id::renumber_copy;
pub use values::{CellValue, Conversion, DatePoint, DateValue, accepts_value, convert};
use values::{display_text, parse_value, scalar_from_text, valid_url};
pub use view_config::{
    Calculation, FilterGroup, FilterNode, FilterOperator, FilterRule, SortDirection, ViewColumn,
    ViewConfig, ViewSort, ViewType,
};
pub use view_query::{BoardPick, DatabaseQuery, DatabaseRowPage, DayRange, MEMORY_ENGINE_ROWS};
use views::{insert_view, raw_views, views_in_tx, write_view_config};

/// Live rows a database holds at most: a safety limit for import, export and backup (spec 5.4; 50,000 since the 100,000-row gate failed, 9.14).
pub const MAX_ROWS: i64 = 50_000;
/// The problem detail of a refusal at [`MAX_ROWS`].
pub const ROW_LIMIT_DETAIL: &str = "A database holds at most 50,000 rows.";
pub const MAX_PROPERTIES: usize = 100;
pub const MAX_VIEWS: usize = 50;
pub const MAX_OPTIONS: usize = 200;
pub const MAX_CELL_ITEMS: usize = 100;
pub const MAX_SORTS: usize = 10;
pub const MAX_RULES: usize = 20;
/// Filter group levels, the root group included.
pub const MAX_FILTER_LEVELS: usize = 3;
pub const MAX_GROUP_CHILDREN: usize = 10;
pub const MAX_TEXT_CHARS: usize = 10_000;
pub const MAX_URL_CHARS: usize = 2_000;
pub const MAX_NAME_CHARS: usize = 200;
pub const MAX_TRASH_ROWS: usize = 500;
const MAX_OPTION_ID_CHARS: usize = 64;
const MIN_WIDTH: u16 = 32;
const MAX_WIDTH: u16 = 1_000;
const DEFAULT_WIDTH: u16 = 200;
const TITLE_WIDTH: u16 = 280;
const RELATIVE_DATES: [&str; 7] = [
    "today",
    "tomorrow",
    "yesterday",
    "one_week_ago",
    "one_week_from_now",
    "one_month_ago",
    "one_month_from_now",
];

/// A property as stored.
#[derive(Clone, Debug)]
pub struct Property {
    pub id: Id,
    pub name: String,
    pub kind: PropertyKind,
    pub position: i64,
}

impl Property {
    fn column(&self) -> ViewColumn {
        ViewColumn {
            property_id: self.id,
            width: if self.kind == PropertyKind::Title {
                TITLE_WIDTH
            } else {
                DEFAULT_WIDTH
            },
            hidden: false,
        }
    }

    fn output(&self) -> DatabaseProperty {
        DatabaseProperty {
            id: self.id,
            name: self.name.clone(),
            property_type: self.kind.property_type(),
            config: self.kind.config_json(),
            position: self.position,
        }
    }
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseProperty {
    #[schema(value_type = String)]
    pub id: Id,
    pub name: String,
    #[serde(rename = "type")]
    pub property_type: PropertyType,
    /// By type: `number` `{format, currency?}`; `select` and `multi_select` `{options: [{id, name,
    /// color}]}`; `status` the same with each option's `group`; `date` `{date_format,
    /// time_format}`; `{}` otherwise.
    #[schema(value_type = Object)]
    pub config: Value,
    pub position: i64,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseView {
    #[schema(value_type = String)]
    pub id: Id,
    pub name: String,
    #[serde(rename = "type")]
    pub view_type: ViewType,
    pub config: ViewConfig,
    pub position: i64,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseRow {
    #[schema(value_type = String)]
    pub id: Id,
    pub title: String,
    #[schema(required = true)]
    pub icon: Option<String>,
    /// Manual order among the rows.
    pub position: i64,
    /// The row page's version (`expected_version` of its title and icon edits).
    pub version: u64,
    #[schema(value_type = String, format = DateTime)]
    pub created_at: TimestampMillis,
    #[schema(value_type = String)]
    pub created_by: Id,
    #[schema(value_type = String, format = DateTime)]
    pub updated_at: TimestampMillis,
    #[schema(value_type = String)]
    pub updated_by: Id,
    /// The row page has body text.
    pub has_content: bool,
    /// Values by property id, stored and computed (relations, rollups); a missing property is
    /// empty.
    pub values: BTreeMap<String, Value>,
    /// Per relation property id: links of the cell to pages the reader cannot read (they are
    /// not in `values`). Absent: none.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub hidden_links: BTreeMap<String, u64>,
    /// What a gallery card shows of the row page; only when a view read with it is a gallery.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preview: Option<RowPreview>,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseHead {
    #[schema(value_type = String)]
    pub id: Id,
    pub title: String,
    #[schema(required = true)]
    pub icon: Option<String>,
    /// The page lock: properties and views are read-only, rows and values stay writable.
    pub locked: bool,
    pub row_count: u64,
}

/// A database without its rows: its properties, views and templates. Rows come from
/// `POST …/query` and `GET …/rows/{row_id}`.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseDetail {
    pub database: DatabaseHead,
    pub properties: Vec<DatabaseProperty>,
    pub views: Vec<DatabaseView>,
    /// Row templates in order (at most 20); they are not rows. Absent: none.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub templates: Vec<DatabaseTemplate>,
    /// Every page that a relation value of `templates` links to, by page id. Absent: none.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub related_pages: BTreeMap<String, RelatedPage>,
}

/// One live row with its computed values.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseRowDetail {
    pub row: DatabaseRow,
    /// Every page that a relation value of `row` links to, by page id. Absent: none.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub related_pages: BTreeMap<String, RelatedPage>,
}

/// Every live row of a database with its computed values, for the engines that filter and sort
/// in memory.
pub(super) struct AllRows {
    pub rows: Vec<DatabaseRow>,
    /// Every page that a relation value of `rows` links to, by page id.
    pub related_pages: BTreeMap<String, RelatedPage>,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DatabasePropertyUpdate)]
pub struct PropertyUpdate {
    pub property: DatabaseProperty,
    /// Values a type change converted.
    pub converted: u64,
    /// Values cleared by a type change or by removed options.
    pub cleared: u64,
}

pub enum NewProperty {
    Fresh {
        name: String,
        property_type: PropertyType,
        config: Option<Value>,
        position: Option<i64>,
    },
    /// A copy of another property with its config (new option ids) and values, placed right after
    /// it; `name` defaults to "<name> (copy)".
    Duplicate { source: Id, name: Option<String> },
}

#[derive(Default)]
pub struct PropertyChanges {
    pub name: Option<String>,
    pub property_type: Option<PropertyType>,
    pub config: Option<Value>,
    pub position: Option<i64>,
    /// Runs the change and returns its result without writing anything.
    pub dry_run: bool,
}

pub struct NewView {
    pub name: String,
    /// Ignored with `duplicate_of`: a copy keeps its source's type.
    pub view_type: ViewType,
    pub config: Option<ViewConfig>,
    pub duplicate_of: Option<Id>,
    /// A view of this linked view block; `None` is an own view of the database.
    pub link: Option<Id>,
}

#[derive(Default)]
pub struct ViewChanges {
    pub name: Option<String>,
    pub config: Option<ViewConfig>,
    pub position: Option<i64>,
    /// The view belongs to this linked view block.
    pub link: Option<Id>,
}

/// Where a row goes among the rows: last, first, or right after another row.
#[derive(Clone, Copy, Debug)]
pub enum RowPlacement {
    Last,
    First,
    After(Id),
}

pub struct NewRow {
    pub title: String,
    pub icon: Option<String>,
    pub values: Vec<(Id, Value)>,
    pub placement: RowPlacement,
}

#[derive(Debug, Error)]
pub enum DatabaseError {
    /// The database (or the row) is missing, trashed, not a database, or invisible to the caller.
    #[error("database was not found")]
    NotFound,
    #[error("database property was not found")]
    PropertyNotFound,
    #[error("database view was not found")]
    ViewNotFound,
    /// The linked view block's link is missing or belongs to another database.
    #[error("database link was not found")]
    LinkNotFound,
    #[error("database template was not found")]
    TemplateNotFound,
    /// A query cursor that does not decode or was made for another query.
    #[error("database query cursor is invalid")]
    InvalidCursor,
    #[error("database holds the most templates allowed")]
    TemplateLimit,
    #[error("database input is invalid: {field}")]
    Invalid { field: String },
    #[error("database is locked")]
    Locked,
    /// A query that only the memory engine runs, on a database with more rows than it loads.
    /// `reason` is a sentence for the user.
    #[error("database query is unsupported: {reason}")]
    QueryUnsupported { reason: String },
    /// A query of a large database that waits for its keys or stored values (the background
    /// jobs fill them, so a retry succeeds).
    #[error("database is being indexed")]
    Indexing,
    #[error("database holds the most rows allowed")]
    RowLimit,
    #[error("database holds the most properties allowed")]
    PropertyLimit,
    #[error("database holds the most views allowed")]
    ViewLimit,
    #[error("linked view holds the most views allowed")]
    LinkViewLimit,
    #[error("a database keeps at least one view")]
    LastView,
    /// The form view takes no answers (`access: closed`).
    #[error("database form is closed")]
    FormClosed,
    #[error("too many form submissions")]
    FormRateLimit,
    /// The title property cannot be deleted or change its type.
    #[error("the title property cannot change")]
    TitleProperty,
    #[error("trial limit reached")]
    TrialLimit(TrialLimitReached),
    /// A formula that does not parse or type check (422 `formula_invalid`).
    #[error("database formula is invalid: {}", .0.message)]
    FormulaInvalid(FormulaProblem),
    #[error("stored database data is invalid")]
    Corrupt,
    #[error("database repository is unavailable")]
    Unavailable(#[from] sqlx::Error),
}

impl DatabaseError {
    fn invalid(field: impl Into<String>) -> Self {
        Self::Invalid {
            field: field.into(),
        }
    }
}

impl From<PageError> for DatabaseError {
    fn from(error: PageError) -> Self {
        match error {
            PageError::Unavailable(error) => Self::Unavailable(error),
            PageError::TrialLimit(reached) => Self::TrialLimit(reached),
            PageError::NotFound => Self::NotFound,
            _ => Self::Corrupt,
        }
    }
}

impl From<TaskError> for DatabaseError {
    fn from(error: TaskError) -> Self {
        match error {
            TaskError::Unavailable(error) => Self::Unavailable(error),
            _ => Self::NotFound,
        }
    }
}

impl From<TrialCapacityError> for DatabaseError {
    fn from(error: TrialCapacityError) -> Self {
        match error {
            TrialCapacityError::Reached(reached) => Self::TrialLimit(reached),
            TrialCapacityError::Database(error) => Self::Unavailable(error),
        }
    }
}

impl From<RowCapacityError> for DatabaseError {
    fn from(error: RowCapacityError) -> Self {
        match error {
            RowCapacityError::Full => Self::RowLimit,
            RowCapacityError::Database(error) => Self::Unavailable(error),
        }
    }
}

#[derive(Debug, Error)]
pub enum RowCapacityError {
    #[error("database holds the most rows allowed")]
    Full,
    #[error(transparent)]
    Database(#[from] sqlx::Error),
}

/// Inside the write transaction that makes `adding` rows of `database_id` live (create, restore,
/// duplicate, backup restore): refuses when the database would then hold more than
/// [`MAX_ROWS`] live rows. Writers of one database hold its workspace lock or the global lock, so two of them
/// cannot pass the cap together.
pub(super) async fn ensure_row_capacity(
    tx: &mut Transaction<'_, Any>,
    database_id: Id,
    adding: i64,
) -> Result<(), RowCapacityError> {
    let live: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE parent_id = $1 AND deleted_at IS NULL \
             AND {NOT_TEMPLATE}"
    )))
    .bind(database_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    if live.saturating_add(adding) > row_cap(database_id) {
        return Err(RowCapacityError::Full);
    }
    Ok(())
}

/// Caps below [`MAX_ROWS`] for single databases: a test reaches one with a few rows instead of
/// seeding a million. Keyed by database, so tests that run at the same time do not see each other's.
static LOWER_ROW_CAPS: OnceLock<Mutex<HashMap<Id, i64>>> = OnceLock::new();

/// For tests: `database_id` holds at most `cap` live rows.
#[doc(hidden)]
pub fn lower_row_cap(database_id: Id, cap: i64) {
    LOWER_ROW_CAPS
        .get_or_init(Mutex::default)
        .lock()
        .unwrap_or_else(PoisonError::into_inner)
        .insert(database_id, cap.min(MAX_ROWS));
}

fn row_cap(database_id: Id) -> i64 {
    LOWER_ROW_CAPS
        .get()
        .and_then(|caps| {
            caps.lock()
                .unwrap_or_else(PoisonError::into_inner)
                .get(&database_id)
                .copied()
        })
        .unwrap_or(MAX_ROWS)
}

#[derive(Clone)]
pub struct DatabaseRepository {
    database: Database,
}

impl DatabaseRepository {
    #[must_use]
    pub fn new(database: Database) -> Self {
        Self { database }
    }

    /// The database with its own views, or with the views of `link` (a linked view block), with
    /// computed values in UTC.
    pub async fn get(
        &self,
        workspace_id: Id,
        database_id: Id,
        actor_id: Id,
        link: Option<Id>,
    ) -> Result<DatabaseDetail, DatabaseError> {
        let scope = ComputeScope::utc(workspace_id, actor_id);
        self.get_with(&scope, database_id, link).await
    }

    /// [`Self::get`] with the reader's scope (its time zone for the computed values of templates).
    /// Reads no row: `row_count` is a count.
    pub async fn get_with(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        link: Option<Id>,
    ) -> Result<DatabaseDetail, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        let (detail, _) = detail_in_tx(&mut tx, scope, database_id, link).await?;
        tx.rollback().await?;
        Ok(detail)
    }

    /// [`Self::get_with`] and every live row with its computed values: a full load, for the
    /// memory engines of `query_view` and `agent_query`.
    pub(super) async fn get_with_all_rows(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        link: Option<Id>,
    ) -> Result<(DatabaseDetail, AllRows), DatabaseError> {
        let mut tx = self.database.transaction().await?;
        let (detail, properties) = detail_in_tx(&mut tx, scope, database_id, link).await?;
        let mut rows = rows_in_tx(&mut tx, database_id, None).await?;
        let computed = computed::fill(&mut tx, scope, database_id, &properties, &mut rows).await?;
        gallery::fill(&mut tx, database_id, &detail.views, &mut rows).await?;
        tx.rollback().await?;
        let related_pages = computed.related_pages;
        Ok((
            detail,
            AllRows {
                rows,
                related_pages,
            },
        ))
    }

    /// One live row of the database (not a template), with its computed values in the reader's
    /// time zone and the pages its relation values link to. Access as [`Self::get_with`].
    pub async fn get_row(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        row_id: Id,
        link: Option<Id>,
    ) -> Result<DatabaseRowDetail, DatabaseError> {
        let mut tx = self.database.transaction().await?;
        open(&mut tx, scope.workspace_id, database_id, scope.actor_id).await?;
        if let Some(link_id) = link {
            links::require_link(&mut tx, database_id, link_id).await?;
        }
        let (row, related_pages) =
            rows::single_row_with_related(&mut tx, scope, database_id, row_id).await?;
        tx.rollback().await?;
        Ok(DatabaseRowDetail { row, related_pages })
    }
}

/// The head, properties, views and templates of a database the caller can read, and its
/// properties as the engines read them.
async fn detail_in_tx(
    tx: &mut Transaction<'_, Any>,
    scope: &ComputeScope,
    database_id: Id,
    link: Option<Id>,
) -> Result<(DatabaseDetail, Vec<Property>), DatabaseError> {
    let page = open(tx, scope.workspace_id, database_id, scope.actor_id).await?;
    let set = match link {
        Some(link_id) => {
            links::require_link(tx, database_id, link_id).await?;
            Views::Link(link_id)
        }
        None => Views::Own,
    };
    let properties = properties_in_tx(tx, database_id).await?;
    let mut views = views_in_tx(tx, database_id, set, &properties).await?;
    let (templates, template_computed) =
        templates::templates_in_tx(tx, scope, database_id, &properties, None).await?;
    templates::repair_defaults(&mut views, &templates);
    let row_count = live_row_count(tx, scope.workspace_id, database_id).await?;
    let detail = DatabaseDetail {
        database: DatabaseHead {
            id: page.id,
            title: page.title,
            icon: page.icon,
            locked: page.locked_at.is_some(),
            row_count,
        },
        properties: properties.iter().map(Property::output).collect(),
        views,
        templates,
        related_pages: template_computed.related_pages,
    };
    Ok((detail, properties))
}

/// How many live rows (not templates) the database holds.
async fn live_row_count(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
) -> Result<u64, DatabaseError> {
    let count: i64 = sqlx::query_scalar(sqlx::AssertSqlSafe(format!(
        "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE workspace_id = $1 AND parent_id = $2 \
             AND deleted_at IS NULL AND {NOT_TEMPLATE}"
    )))
    .bind(workspace_id.to_string())
    .bind(database_id.to_string())
    .fetch_one(&mut **tx)
    .await?;
    u64::try_from(count).map_err(|_| DatabaseError::Corrupt)
}

/// The live database page the caller can see; anything else is `NotFound`.
async fn open(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    actor_id: Id,
) -> Result<PageRecord, DatabaseError> {
    require_access_tx(tx, workspace_id, actor_id).await?;
    let page = page_in_tx(tx, workspace_id, database_id, actor_id, false).await?;
    if page.kind == PageKind::Database {
        Ok(page)
    } else {
        Err(DatabaseError::NotFound)
    }
}

/// A set of views of one database.
#[derive(Clone, Copy, Debug)]
enum Views {
    /// The database's own views (its full page and inline blocks).
    Own,
    /// The views of one linked view block.
    Link(Id),
    /// Both, for changes every view follows (a new or deleted property).
    All,
}

impl Views {
    fn link(self) -> Option<Id> {
        match self {
            Self::Link(link_id) => Some(link_id),
            Self::Own | Self::All => None,
        }
    }
}

/// The views a caller who reads the database may change: its own views when the database is
/// not locked, or a link's views when its host page is visible to the caller and not locked.
async fn writable_views(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    database_id: Id,
    actor_id: Id,
    link: Option<Id>,
) -> Result<Views, DatabaseError> {
    let page = open(tx, workspace_id, database_id, actor_id).await?;
    match link {
        None => {
            unlocked(&page)?;
            Ok(Views::Own)
        }
        Some(link_id) => {
            let host_id = links::require_link(tx, database_id, link_id).await?;
            let host = page_in_tx(tx, workspace_id, host_id, actor_id, false).await?;
            unlocked(&host)?;
            Ok(Views::Link(link_id))
        }
    }
}

/// Properties and views of a locked database are read-only.
fn unlocked(page: &PageRecord) -> Result<(), DatabaseError> {
    if page.locked_at.is_some() {
        Err(DatabaseError::Locked)
    } else {
        Ok(())
    }
}

/// Stores the formula and rollup values of `page_id` when it is a row (its title changed).
pub(super) async fn store_computed_page(
    tx: &mut Transaction<'_, Any>,
    page_id: Id,
    now: TimestampMillis,
) -> Result<(), PageError> {
    computed_store::store_page(tx, page_id, now)
        .await
        .map_err(page_error)
}

fn page_error(error: DatabaseError) -> PageError {
    match error {
        DatabaseError::Unavailable(error) => PageError::Unavailable(error),
        _ => PageError::Corrupt,
    }
}

async fn record(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    action: &str,
    database_id: Id,
    request_id: &str,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    record_with(
        tx,
        workspace_id,
        actor_id,
        action,
        database_id,
        json!({}),
        request_id,
        now,
    )
    .await
}

/// One audit event (and so one realtime event) of resource type `database` per write.
#[allow(clippy::too_many_arguments)]
async fn record_with(
    tx: &mut Transaction<'_, Any>,
    workspace_id: Id,
    actor_id: Id,
    action: &str,
    database_id: Id,
    metadata: Value,
    request_id: &str,
    now: TimestampMillis,
) -> Result<(), sqlx::Error> {
    // Every database write records its event: the stored formula and rollup values follow.
    if action.starts_with("database.property_") {
        computed_store::sync_later(tx, now).await?;
    } else if !action.starts_with("database.view_") && !action.starts_with("database.link_") {
        computed_store::queue_if_needed(tx, now).await?;
    }
    audit::record(
        tx,
        workspace_id,
        Some(actor_id),
        action,
        AuditOutcome::Success,
        "database",
        Some(database_id),
        request_id,
        metadata,
        now,
    )
    .await
}

fn parse_id(value: &str) -> Result<Id, DatabaseError> {
    value.parse().map_err(|_| DatabaseError::Corrupt)
}

#[cfg(test)]
mod row_limit_tests {
    use super::{MAX_ROWS, ROW_LIMIT_DETAIL};

    #[test]
    fn the_row_limit_detail_names_max_rows() {
        let digits: String = ROW_LIMIT_DETAIL
            .chars()
            .filter(char::is_ascii_digit)
            .collect();
        assert_eq!(digits, MAX_ROWS.to_string());
    }
}
