//! Keyset pages of a database view (spec 2026-11-24 "database rows at scale", 3 and 3.1): the
//! view's filter and sorts run in memory ([`super::query`]), and a cursor holds the sort keys of
//! the last row it returned, so rows edited between pages do not shift the others. MCP and the
//! token API page their queries with the same cursor.

use std::collections::{BTreeMap, HashMap, HashSet};
use std::str::FromStr;

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use jiff::Timestamp;
use jiff::civil::Date;
use jiff::tz::TimeZone;
use orbit_platform::Id;
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::json;
use sha2::{Digest, Sha256};
use sqlx::{Any, Transaction};
use utoipa::ToSchema;

use super::agent::Names;
use super::calculate::{CalculationResult, calculation_result};
use super::cells::keys_ready;
use super::computed_deps::{Storage, storage};
use super::computed_store;
use super::planner::{
    Blocker, Facts, Plan, PlanInput, UNSTORED_FORMULA, UNSTORED_ROLLUP, facts_needed, plan,
    stand_ins,
};
use super::query::{QueryContext, Search, filter_rows, sort_page};
use super::rows::rows_among;
use super::sql_query::{self, GroupCounts, SqlKey, SqlSummary, sql_page, sql_summary};
use super::window::{DaySpan, Placement, Window, bounds, window_rows};
use super::{
    Calculation, ComputeScope, DatabaseError, DatabaseRepository, DatabaseRow, DatePoint,
    FilterGroup, FilterNode, GroupOp, MAX_SORTS, Property, PropertyKind, PropertyType, RelatedPage,
    ViewConfig, ViewSort, ViewType, Views, board, computed, gallery, links, live_row_count, open,
    views_in_tx,
};

/// Live rows above which a query that only the memory engine can run is refused: the memory
/// engine loads every row of the database.
pub const MEMORY_ENGINE_ROWS: u64 = 5_000;

const MAX_VIEW_QUERY_ROWS: usize = 200;
const DEFAULT_VIEW_QUERY_ROWS: usize = 100;
const MAX_CURSOR_CHARS: usize = 8_192;
const MAX_SEARCH_CHARS: usize = 200;
const MAX_RANGE_DAYS: i32 = 3_700;

/// What a client pages through: a view, an unsaved config, both, or neither (all rows in manual
/// order).
#[derive(Debug, Default)]
pub struct DatabaseQuery {
    /// A view of the database, or of `link` when it is set.
    pub view_id: Option<Id>,
    /// Replaces the view's saved config for this request.
    pub config: Option<ViewConfig>,
    /// Keeps the rows whose title or a shown property contains it, ignoring case.
    pub search: Option<String>,
    /// Only the rows of one board column, or of one lane of it.
    pub group: Option<BoardPick>,
    /// Calendar and timeline: only the rows that cover a day from `from` to `to` (`YYYY-MM-DD`,
    /// local days of the request's time zone, both included).
    pub range: Option<DayRange>,
    /// Calendar and timeline: only the rows that the view cannot place.
    pub undated: bool,
    pub cursor: Option<String>,
    pub limit: Option<usize>,
    /// A linked view block of the database.
    pub link: Option<Id>,
}

#[derive(Debug)]
pub struct DayRange {
    pub from: String,
    pub to: String,
}

/// The first and the last day of a timeline's bars.
#[derive(Clone, Debug, Serialize, ToSchema)]
#[schema(as = DatabaseTimelineBounds)]
pub struct TimelineBounds {
    /// The earliest start day of a bar (`YYYY-MM-DD`).
    pub start: String,
    /// The latest end day of a bar.
    pub end: String,
}

/// One column of a board view (`key`: an option id, a user id, or `None` for "No <property>"),
/// and with `lane` one lane of it (`Some(None)`: the "No <property>" lane; `None`: every lane).
#[derive(Debug, Serialize)]
pub struct BoardPick {
    pub key: Option<String>,
    pub lane: Option<Option<String>>,
}

/// A column of a board, in board order.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct BoardGroupCount {
    /// An option id, a user id, or `null` for "No <property>".
    #[schema(required = true)]
    pub key: Option<String>,
    /// Rows of the column that match the filter and the search; a row with several values
    /// counts in each of their columns.
    pub count: u64,
    /// Listed under "Hidden groups".
    pub hidden: bool,
}

/// A lane of a board, in lane order, with the board's columns holding only its rows.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct BoardLaneCount {
    /// An option id, a user id, `"true"` or `"false"` for a checkbox, or `null` for "No
    /// <property>".
    #[schema(required = true)]
    pub key: Option<String>,
    pub count: u64,
    pub hidden: bool,
    pub columns: Vec<BoardLaneColumn>,
}

#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct BoardLaneColumn {
    #[schema(required = true)]
    pub key: Option<String>,
    pub count: u64,
}

/// One page of the rows of a view.
#[derive(Clone, Debug, Serialize, ToSchema)]
pub struct DatabaseRowPage {
    pub rows: Vec<DatabaseRow>,
    /// Send it as `cursor` with the same query for the next page; `null` on the last page.
    #[schema(required = true)]
    pub next_cursor: Option<String>,
    /// Rows that match the filter and the search (and `group`, when it is set).
    pub total: u64,
    /// Board with a group property, on a request without `cursor` and `group`: its columns in
    /// board order, hidden ones included (`hide_empty_groups` leaves out the empty ones).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub groups: Option<Vec<BoardGroupCount>>,
    /// As `groups`, for a board with lanes (`sub_group_by`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lanes: Option<Vec<BoardLaneCount>>,
    /// The footer of each of the config's `calculations` (by property id), over every row that
    /// matches the filter, the search and `group`, on a request without `cursor`. The client
    /// formats `raw` (`formatCalculation` of `@orbit/database`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub calculations: Option<BTreeMap<String, CalculationResult>>,
    /// Timeline, on a request without `cursor`: the first start day and the last end day of the
    /// bars of the rows that match the filter and the search, whatever `range` and `undated` ask
    /// (absent when no row has a bar). Enough for `timelineRange` of `@orbit/database`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub bounds: Option<TimelineBounds>,
    /// The pages that a relation value of `rows` links to, by page id.
    pub related_pages: BTreeMap<String, RelatedPage>,
}

/// A cursor: the hash of the query it was made for, and the key of the last row it returned (a
/// [`super::query::RowKey`] of the memory engine or a [`SqlKey`] of the SQL engine).
#[derive(Serialize, Deserialize)]
struct Cursor<K> {
    v: String,
    k: K,
}

/// What a cursor was made for: a hash of the resolved query (SHA-256, the first 8 bytes in hex).
/// `extra` holds the other parts of a view query (its search), `null` for MCP and the token API.
pub(super) fn query_hash(
    filter: &FilterGroup,
    sorts: &[ViewSort],
    view_id: Option<Id>,
    link_id: Option<Id>,
    tz: &str,
    extra: &serde_json::Value,
) -> String {
    let input = json!({
        "filter": filter,
        "sorts": sorts,
        "view_id": view_id.map(|id| id.to_string()),
        "link_id": link_id.map(|id| id.to_string()),
        "tz": tz,
        "extra": extra,
    });
    let digest = Sha256::digest(input.to_string().as_bytes());
    digest[..8]
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

pub(super) fn encode_cursor<K: Serialize>(hash: &str, key: K) -> Result<String, DatabaseError> {
    let cursor = Cursor {
        v: hash.to_owned(),
        k: key,
    };
    let bytes = serde_json::to_vec(&cursor).map_err(|_| DatabaseError::Corrupt)?;
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

/// The row a cursor continues after; `InvalidCursor` when it does not decode or was made for
/// another query.
pub(super) fn decode_cursor<K: DeserializeOwned>(
    cursor: Option<&str>,
    hash: &str,
) -> Result<Option<K>, DatabaseError> {
    let Some(cursor) = cursor else {
        return Ok(None);
    };
    if cursor.len() > MAX_CURSOR_CHARS {
        return Err(DatabaseError::InvalidCursor);
    }
    URL_SAFE_NO_PAD
        .decode(cursor)
        .ok()
        .and_then(|bytes| serde_json::from_slice::<Cursor<K>>(&bytes).ok())
        .filter(|cursor| cursor.v == hash)
        .map(|cursor| Some(cursor.k))
        .ok_or(DatabaseError::InvalidCursor)
}

/// Who reads the rows, for the filters and sorts of a query.
pub(super) fn query_context(
    names: &Names,
    actor_id: Id,
    time_zone: TimeZone,
    related: &BTreeMap<String, RelatedPage>,
) -> QueryContext {
    QueryContext {
        user_id: actor_id,
        now: Timestamp::now(),
        time_zone,
        members: names.member_names(),
        related: related
            .iter()
            .map(|(id, page)| (id.clone(), page.title.clone()))
            .collect(),
    }
}

/// The filter and sorts of an agent query (`query_database`). With a view, `filter` must match
/// too and `sorts` replace the view's; it runs as a table.
pub(super) struct AgentTerms {
    pub filter: FilterGroup,
    pub sorts: Option<Vec<ViewSort>>,
}

impl AgentTerms {
    fn config(self, view: Option<&ViewConfig>) -> ViewConfig {
        let Some(view) = view else {
            return ViewConfig {
                filter: self.filter,
                sorts: self.sorts.unwrap_or_default(),
                ..ViewConfig::default()
            };
        };
        let filter = if self.filter.children.is_empty() {
            view.filter.clone()
        } else {
            FilterGroup {
                op: GroupOp::And,
                children: vec![
                    FilterNode::Group(view.filter.clone()),
                    FilterNode::Group(self.filter),
                ],
            }
        };
        ViewConfig {
            filter,
            sorts: self.sorts.unwrap_or_else(|| view.sorts.clone()),
            ..ViewConfig::default()
        }
    }
}

/// Why the memory engine refuses `blocker` on a database of more than [`MEMORY_ENGINE_ROWS`]:
/// [`DatabaseError::Indexing`] when the background jobs will lift it (keys, or the values of a
/// formula or rollup that is stored), else [`DatabaseError::QueryUnsupported`].
async fn too_large(
    tx: &mut Transaction<'_, Any>,
    blocker: &Blocker,
    properties: &[Property],
) -> Result<DatabaseError, DatabaseError> {
    let Some((what, id, reason)) = blocker.term() else {
        return Ok(DatabaseError::Indexing);
    };
    let Some(property) = properties.iter().find(|property| property.id == id) else {
        return Err(DatabaseError::Corrupt);
    };
    let reason = if reason == UNSTORED_FORMULA || reason == UNSTORED_ROLLUP {
        let targets = computed_store::targets(tx, properties).await?;
        match storage(property, properties, &targets) {
            Storage::Stored(_) => return Ok(DatabaseError::Indexing),
            Storage::NotStored(why) => why,
        }
    } else {
        reason
    };
    let (first, rest) = what.split_at(1);
    Ok(unsupported(format!(
        "{}{rest} \"{}\" ({reason})",
        first.to_uppercase(),
        property.name
    )))
}

/// `term`: `Sort by "Due" (calls now(), today() or a date function)`.
fn unsupported(term: String) -> DatabaseError {
    DatabaseError::QueryUnsupported {
        reason: format!("{term} is not supported in a database this large."),
    }
}

impl DatabaseRepository {
    /// One page of the rows of a view, from the SQL engine when the planner can compile every
    /// term of the request, else filtered and sorted in memory.
    pub async fn query_view(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        input: DatabaseQuery,
    ) -> Result<DatabaseRowPage, DatabaseError> {
        let names = self
            .names(scope.workspace_id, database_id, scope.actor_id)
            .await?;
        Ok(self
            .query_view_on(scope, database_id, &names, input, None)
            .await?
            .0)
    }

    /// [`Self::query_view`] and the engine that answered it, `sql` or `memory` (for tests and
    /// benchmarks).
    pub async fn query_view_engine(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        input: DatabaseQuery,
    ) -> Result<(DatabaseRowPage, &'static str), DatabaseError> {
        let names = self
            .names(scope.workspace_id, database_id, scope.actor_id)
            .await?;
        self.query_view_on(scope, database_id, &names, input, None)
            .await
    }

    /// The view query; `agent` replaces `input.config` and runs it as a table.
    pub(super) async fn query_view_on(
        &self,
        scope: &ComputeScope,
        database_id: Id,
        names: &Names,
        input: DatabaseQuery,
        agent: Option<AgentTerms>,
    ) -> Result<(DatabaseRowPage, &'static str), DatabaseError> {
        let limit = input.limit.unwrap_or(DEFAULT_VIEW_QUERY_ROWS);
        if !(1..=MAX_VIEW_QUERY_ROWS).contains(&limit) {
            return Err(DatabaseError::invalid("limit"));
        }
        let term = input.search.as_deref().map_or("", str::trim);
        if term.chars().count() > MAX_SEARCH_CHARS {
            return Err(DatabaseError::invalid("search"));
        }
        let time_zone = TimeZone::get(&scope.tz).map_err(|_| DatabaseError::invalid("tz"))?;
        let days = input.range.as_ref().map(day_span).transpose()?;
        if days.is_some() && input.undated {
            return Err(DatabaseError::invalid("range"));
        }
        let mut tx = self.database.transaction().await?;
        open(&mut tx, scope.workspace_id, database_id, scope.actor_id).await?;
        let set = match input.link {
            Some(link_id) => {
                links::require_link(&mut tx, database_id, link_id).await?;
                Views::Link(link_id)
            }
            None => Views::Own,
        };
        let views = views_in_tx(&mut tx, database_id, set, &names.properties).await?;
        let view = input
            .view_id
            .map(|view_id| {
                views
                    .iter()
                    .find(|view| view.id == view_id)
                    .ok_or(DatabaseError::ViewNotFound)
            })
            .transpose()?;
        let (view_type, config) = match (agent, input.config, view) {
            (Some(agent), _, view) => {
                (ViewType::Table, agent.config(view.map(|view| &view.config)))
            }
            (None, Some(mut config), view) => {
                let view_type = view.map_or(ViewType::Table, |view| view.view_type);
                unsaved_config(&mut config, view_type, names)?;
                (view_type, config)
            }
            (None, None, Some(view)) => (view.view_type, view.config.clone()),
            (None, None, None) => (ViewType::Table, ViewConfig::default()),
        };
        let search = Search::new(term, view_type, &config, &names.properties);
        let placement = Placement::of(view_type, &config, &names.properties);
        let window = match (days, input.undated) {
            (Some(days), _) => Some((Window::Days(days), "range")),
            (None, true) => Some((Window::Undated, "undated")),
            (None, false) => None,
        };
        let window = window
            .map(|(window, field)| {
                placement
                    .map(|placement| (placement, window))
                    .ok_or_else(|| DatabaseError::invalid(field))
            })
            .transpose()?;
        let property = |id: Option<Id>| {
            names
                .properties
                .iter()
                .find(|property| Some(property.id) == id)
        };
        let group_by = (view_type == ViewType::Board)
            .then(|| property(config.group_by))
            .flatten();
        let lane_property = group_by.and(property(config.sub_group_by));
        let calculations = footer_calculations(&config, &names.properties);
        let pick = input
            .group
            .as_ref()
            .map(|group| {
                let group_by = group_by.ok_or_else(|| DatabaseError::invalid("group"))?;
                if !is_group(group_by, group.key.as_deref()) {
                    return Err(DatabaseError::invalid("group.key"));
                }
                let lane = match (&group.lane, lane_property) {
                    (None, _) => None,
                    (Some(lane), Some(lane_property))
                        if is_group(lane_property, lane.as_deref()) =>
                    {
                        Some((lane, lane_property))
                    }
                    (Some(_), _) => return Err(DatabaseError::invalid("group.lane")),
                };
                Ok((group, group_by, lane))
            })
            .transpose()?;
        let timeline =
            placement.filter(|placement| matches!(placement, Placement::Timeline { .. }));
        let ctx = query_context(names, scope.actor_id, time_zone.clone(), &BTreeMap::new());
        // A small database keeps the memory engine's substring search (spec 9.12).
        let small_search = search.is_some()
            && live_row_count(&mut tx, scope.workspace_id, database_id).await?
                <= MEMORY_ENGINE_ROWS;
        let keys_ready =
            !small_search && keys_ready(&mut tx, self.database.backend(), database_id).await?;
        let stored = if keys_ready {
            computed_store::usable(&mut tx, database_id, &names.properties).await?
        } else {
            HashMap::new()
        };
        let planned = stand_ins(&names.properties, &stored);
        let facts = if keys_ready {
            let needed = facts_needed(&config, &planned, &calculations, timeline);
            sql_query::facts(
                &mut tx,
                self.database.backend(),
                database_id,
                &needed,
                &stored,
            )
            .await?
        } else {
            Facts::default()
        };
        let plan = if small_search {
            Plan::Memory(Blocker::SmallSearch)
        } else {
            plan(&PlanInput {
                config: &config,
                properties: &planned,
                stored: &stored,
                ctx: &ctx,
                keys_ready,
                facts: &facts,
                search: search.as_ref(),
                board: group_by.map(|group_by| (group_by, lane_property)),
                pick: input.group.as_ref(),
                window,
                timeline,
                calculations: &calculations,
            })
        };
        let hash = query_hash(
            &config.filter,
            &config.sorts,
            input.view_id,
            input.link,
            &scope.tz,
            &json!({
                "search": search.as_ref().map(Search::key),
                "group": input
                    .group
                    .as_ref()
                    .map(|group| (group, config.group_by, config.sub_group_by)),
                "window": window.map(|(placement, window)| {
                    let days = match window {
                        Window::Days(days) => Some((days.start.to_string(), days.end.to_string())),
                        Window::Undated => None,
                    };
                    (days, placement.key())
                }),
                "engine": plan.engine(),
            }),
        );
        let blocker = match plan {
            Plan::Sql(plan) => {
                let after: Option<SqlKey> = decode_cursor(input.cursor.as_deref(), &hash)?;
                if after.as_ref().is_some_and(|after| !after.fits(&plan)) {
                    return Err(DatabaseError::InvalidCursor);
                }
                let page = sql_page(
                    &mut tx,
                    self.database.backend(),
                    scope.workspace_id,
                    database_id,
                    &plan,
                    after.as_ref(),
                    limit,
                )
                .await?;
                let summary = match after {
                    Some(_) => SqlSummary::default(),
                    None => {
                        sql_summary(
                            &mut tx,
                            self.database.backend(),
                            scope.workspace_id,
                            database_id,
                            &plan,
                            page.total,
                            &time_zone,
                        )
                        .await?
                    }
                };
                let mut rows = rows_among(&mut tx, database_id, &page.ids).await?;
                let order: HashMap<Id, usize> = rows_in_order(&page.ids);
                rows.sort_by_key(|row| order.get(&row.id).copied());
                let computed =
                    computed::fill(&mut tx, scope, database_id, &names.properties, &mut rows)
                        .await?;
                gallery::fill(&mut tx, database_id, &views, &mut rows).await?;
                tx.rollback().await?;
                let (groups, lanes) = match (&summary.groups, group_by) {
                    (Some(counts), Some(group_by)) => {
                        board_counts(counts, group_by, lane_property, &config, &ctx.members)
                    }
                    _ => (None, None),
                };
                let calculations = (!summary.calculations.is_empty()).then(|| {
                    summary
                        .calculations
                        .into_iter()
                        .map(|(id, result)| (id.to_string(), result))
                        .collect()
                });
                return Ok((
                    DatabaseRowPage {
                        next_cursor: page.next.map(|key| encode_cursor(&hash, key)).transpose()?,
                        total: page.total,
                        related_pages: related_of(
                            &rows,
                            &names.properties,
                            &computed.related_pages,
                        ),
                        rows,
                        groups,
                        lanes,
                        calculations,
                        bounds: summary.bounds.map(timeline_bounds),
                    },
                    "sql",
                ));
            }
            Plan::Memory(blocker) => blocker,
        };
        if blocker != Blocker::SmallSearch
            && live_row_count(&mut tx, scope.workspace_id, database_id).await? > MEMORY_ENGINE_ROWS
        {
            let error = too_large(&mut tx, &blocker, &names.properties).await?;
            tx.rollback().await?;
            tracing::debug!(%database_id, %blocker, "view query refused on a large database");
            return Err(error);
        }
        tx.rollback().await?;
        tracing::debug!(%database_id, %blocker, "view query runs on the memory engine");
        let (_, all) = self
            .get_with_all_rows(scope, database_id, input.link)
            .await?;
        let after = decode_cursor(input.cursor.as_deref(), &hash)?;
        let ctx = query_context(names, scope.actor_id, time_zone, &all.related_pages);
        let mut rows = filter_rows(all.rows, &names.properties, &config.filter, &ctx);
        if let Some(search) = &search {
            rows.retain(|row| search.matches(row, &ctx));
        }
        let timeline_bounds = match timeline {
            Some(placement) if after.is_none() => {
                bounds(&rows, placement, &ctx.time_zone).map(timeline_bounds)
            }
            _ => None,
        };
        if let Some((placement, window)) = window {
            window_rows(&mut rows, placement, window, &ctx.time_zone);
        }
        let (mut groups, mut lanes) = (None, None);
        if let Some((group, group_by, lane)) = pick {
            rows.retain(|row| {
                board::group_ids(row, group_by).contains(&group.key)
                    && lane.is_none_or(|(lane, property)| {
                        board::group_ids(row, property).contains(lane)
                    })
            });
        } else if let (Some(group_by), None) = (group_by, &after) {
            groups = Some(
                board::group_rows(&rows, group_by, &config, &ctx.members)
                    .into_iter()
                    .map(|group| BoardGroupCount {
                        key: group.key,
                        count: group.rows.len() as u64,
                        hidden: group.hidden,
                    })
                    .collect(),
            );
            lanes = lane_property.map(|lane_property| {
                board::lane_rows(&rows, group_by, lane_property, &config, &ctx.members)
                    .into_iter()
                    .map(|lane| BoardLaneCount {
                        key: lane.group.key,
                        count: lane.group.rows.len() as u64,
                        hidden: lane.group.hidden,
                        columns: lane
                            .columns
                            .into_iter()
                            .map(|column| BoardLaneColumn {
                                key: column.key,
                                count: column.rows.len() as u64,
                            })
                            .collect(),
                    })
                    .collect()
            });
        }
        let calculations = after
            .is_none()
            .then(|| footer(&rows, &calculations, &ctx.time_zone))
            .filter(|calculations| !calculations.is_empty());
        let page = sort_page(
            rows,
            &names.properties,
            &config.sorts,
            &ctx,
            after.as_ref(),
            limit,
        );
        let related_pages = related_of(&page.rows, &names.properties, &all.related_pages);
        Ok((
            DatabaseRowPage {
                next_cursor: page.next.map(|key| encode_cursor(&hash, key)).transpose()?,
                total: page.total as u64,
                rows: page.rows,
                related_pages,
                groups,
                lanes,
                calculations,
                bounds: timeline_bounds,
            },
            "memory",
        ))
    }
}

/// The local days of a `range`: two `YYYY-MM-DD` days, `from` not after `to`, at most 3,700 days
/// apart.
fn day_span(range: &DayRange) -> Result<DaySpan, DatabaseError> {
    let day = |text: &str| match DatePoint::parse(text) {
        Some(DatePoint::Day(day)) => Date::from_str(&day).ok(),
        _ => None,
    };
    let (Some(start), Some(end)) = (day(&range.from), day(&range.to)) else {
        return Err(DatabaseError::invalid("range"));
    };
    let apart = start.until(end).map_or(i32::MAX, |span| span.get_days());
    if !(0..=MAX_RANGE_DAYS).contains(&apart) {
        return Err(DatabaseError::invalid("range"));
    }
    Ok(DaySpan { start, end })
}

/// The calculations of `config` whose property exists and fits them.
fn footer_calculations<'a>(
    config: &ViewConfig,
    properties: &'a [Property],
) -> Vec<(&'a Property, Calculation)> {
    config
        .calculations
        .iter()
        .filter_map(|(id, calculation)| {
            let property = properties.iter().find(|property| property.id == *id)?;
            calculation
                .fits(property.kind.filter_type())
                .then_some((property, *calculation))
        })
        .collect()
}

/// The result of each calculation over `rows`, by property id.
fn footer(
    rows: &[DatabaseRow],
    calculations: &[(&Property, Calculation)],
    time_zone: &TimeZone,
) -> BTreeMap<String, CalculationResult> {
    calculations
        .iter()
        .map(|(property, calculation)| {
            let result = calculation_result(rows, property, *calculation, time_zone);
            (property.id.to_string(), result)
        })
        .collect()
}

fn timeline_bounds(days: DaySpan) -> TimelineBounds {
    TimelineBounds {
        start: days.start.to_string(),
        end: days.end.to_string(),
    }
}

/// The `groups` and `lanes` of a board from the SQL engine's counts, as `group_rows` and
/// `lane_rows` list them.
pub(super) fn board_counts(
    counts: &GroupCounts,
    group_by: &Property,
    lane_property: Option<&Property>,
    config: &ViewConfig,
    members: &HashMap<Id, String>,
) -> (Option<Vec<BoardGroupCount>>, Option<Vec<BoardLaneCount>>) {
    let groups = |property, counts: &HashMap<Option<String>, u64>, order, hidden| {
        let people = counts.keys().flatten().cloned();
        let mut groups: Vec<BoardGroupCount> =
            board::ordered_groups(property, people, order, hidden, members)
                .into_iter()
                .map(|(key, hidden)| BoardGroupCount {
                    count: counts.get(&key).copied().unwrap_or_default(),
                    key,
                    hidden,
                })
                .collect();
        if config.hide_empty_groups {
            groups.retain(|group| group.count > 0);
        }
        groups
    };
    let columns = groups(
        group_by,
        &counts.columns,
        &config.group_order,
        &config.hidden_groups,
    );
    let lanes = lane_property.map(|lane_property| {
        groups(
            lane_property,
            &counts.lanes,
            &config.sub_group_order,
            &config.hidden_sub_groups,
        )
        .into_iter()
        .map(|lane| BoardLaneCount {
            columns: columns
                .iter()
                .map(|column| BoardLaneColumn {
                    key: column.key.clone(),
                    count: counts
                        .cells
                        .get(&(column.key.clone(), lane.key.clone()))
                        .copied()
                        .unwrap_or_default(),
                })
                .collect(),
            key: lane.key,
            count: lane.count,
            hidden: lane.hidden,
        })
        .collect()
    });
    (Some(columns), lanes)
}

/// Each id's place in `ids`.
fn rows_in_order(ids: &[String]) -> HashMap<Id, usize> {
    ids.iter()
        .enumerate()
        .filter_map(|(at, id)| Some((id.parse().ok()?, at)))
        .collect()
}

/// The pages of `related` that a relation value of `rows` links to.
fn related_of(
    rows: &[DatabaseRow],
    properties: &[Property],
    related: &BTreeMap<String, RelatedPage>,
) -> BTreeMap<String, RelatedPage> {
    let relations: Vec<String> = properties
        .iter()
        .filter(|property| matches!(property.kind, PropertyKind::Relation(_)))
        .map(|property| property.id.to_string())
        .collect();
    let linked: HashSet<&str> = rows
        .iter()
        .flat_map(|row| relations.iter().filter_map(|key| row.values.get(key)))
        .filter_map(|value| value.as_array())
        .flatten()
        .filter_map(|id| id.as_str())
        .collect();
    related
        .iter()
        .filter(|(id, _)| linked.contains(id.as_str()))
        .map(|(id, page)| (id.clone(), page.clone()))
        .collect()
}

/// Whether `key` names a column or lane the board can list: a group of the property, and not
/// "No <property>" for a status (a status has no such group).
fn is_group(property: &Property, key: Option<&str>) -> bool {
    board::fits(&property.kind, key)
        && !(key.is_none() && matches!(property.kind, PropertyKind::Status(_)))
}

/// A view config the client holds but has not saved: what names a deleted property or no longer
/// fits its type is dropped, as on a saved view's read, and the limits of a saved view apply.
fn unsaved_config(
    config: &mut ViewConfig,
    view_type: ViewType,
    names: &Names,
) -> Result<(), DatabaseError> {
    config.repair(view_type, &names.properties);
    config.drop_unfit_rules(&names.properties);
    if config.sorts.len() > MAX_SORTS {
        return Err(DatabaseError::invalid("config.sorts"));
    }
    let types: HashMap<Id, PropertyType> = names
        .properties
        .iter()
        .map(|property| (property.id, property.kind.filter_type()))
        .collect();
    config
        .filter
        .check("config.filter", 1, &types, &mut 0)
        .map_err(DatabaseError::invalid)
}
