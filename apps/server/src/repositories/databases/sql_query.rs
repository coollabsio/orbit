//! The SQL engine of a view query (spec 2026-11-24 "database rows at scale", 5.3): renders a
//! [`SqlPlan`] with bound values, counts the matching rows, and reads one keyset page of their
//! ids and sort keys. The caller loads those rows and their computed values.

use orbit_platform::{Backend, Id, Row, SqlBuilder};
use serde::{Deserialize, Serialize};
use sqlx::{Any, Transaction};

use std::collections::HashMap;

use jiff::Timestamp;
use jiff::tz::TimeZone;

use super::calculate::{CalculationResult, counted, date_result, numeric_result};
use super::cells::DIGITS;
use super::computed_deps::Form;
use super::planner::{
    CalcTerm, Cond, DateKey, DateOf, DateOp, Distinct, Fact, Facts, GroupKey, KeyType,
    LOSSY_TEXT_CHARS, NumberOp, Shifts, Shown, SortKey, SqlBoard, SqlBounds, SqlCalc, SqlPlan,
    TextOf, TextOp, WordsIn,
};
use super::query::Point;
use super::window::DaySpan;
use super::{Calculation, DatabaseError, NOT_TEMPLATE};
use crate::repositories::pages::{fts_query_in, pg_tsquery_in};

/// A sort key value as the SQL engine reads and binds it.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub(super) enum SqlValue {
    #[serde(rename = "f")]
    Float(f64),
    #[serde(rename = "i")]
    Int(i64),
    #[serde(rename = "t")]
    Text(String),
}

impl SqlValue {
    const fn key_type(&self) -> KeyType {
        match self {
            Self::Float(_) => KeyType::Float,
            Self::Int(_) => KeyType::Int,
            Self::Text(_) => KeyType::Text,
        }
    }

    fn bind(&self, query: &mut SqlBuilder) {
        match self {
            Self::Float(value) => query.push_bind(*value),
            Self::Int(value) => query.push_bind(*value),
            Self::Text(value) => query.push_bind(value.clone()),
        };
    }
}

/// The place of a row in the SQL engine's order: its sort keys, then `position` and `id`.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub(super) struct SqlKey {
    k: Vec<Option<SqlValue>>,
    p: i64,
    id: String,
}

impl SqlKey {
    /// Whether the key fits the sorts of `plan` (a cursor of another plan does not).
    pub(super) fn fits(&self, plan: &SqlPlan) -> bool {
        self.k.len() == plan.sorts.len()
            && self.k.iter().zip(&plan.sorts).all(|(value, sort)| {
                value
                    .as_ref()
                    .is_none_or(|value| value.key_type() == sort.key.key_type())
            })
    }
}

/// The ids of one page of rows in sort order.
#[derive(Debug)]
pub(super) struct SqlPage {
    pub ids: Vec<String>,
    pub total: u64,
    pub next: Option<SqlKey>,
}

/// One page of the rows of `database_id` that pass `plan`'s filter, at most `limit`, the first
/// one after `after`.
pub(super) async fn sql_page(
    tx: &mut Transaction<'_, Any>,
    backend: Backend,
    workspace_id: Id,
    database_id: Id,
    plan: &SqlPlan,
    after: Option<&SqlKey>,
    limit: usize,
) -> Result<SqlPage, DatabaseError> {
    let sql = Sql {
        backend,
        workspace_id,
        database_id,
        plan,
    };
    let mut count = SqlBuilder::new("SELECT CAST(COUNT(*) AS BIGINT) ");
    sql.matching_rows(&mut count, plan.filter_joins, &[], &plan.filter);
    let total: i64 = count.build().fetch_one(&mut **tx).await?.get(0);

    let mut query = sql.page_query("", after, limit);
    let mut rows = query.build().fetch_all(&mut **tx).await?;
    let more = rows.len() > limit;
    rows.truncate(limit);
    let next = match rows.last() {
        Some(last) if more => Some(SqlKey {
            k: plan
                .sorts
                .iter()
                .enumerate()
                .map(|(at, sort)| {
                    let column = format!("k{at}");
                    Ok(match sort.key.key_type() {
                        KeyType::Float => last
                            .try_get::<Option<f64>, _>(&*column)?
                            .map(SqlValue::Float),
                        KeyType::Int => {
                            last.try_get::<Option<i64>, _>(&*column)?.map(SqlValue::Int)
                        }
                        KeyType::Text => last
                            .try_get::<Option<String>, _>(&*column)?
                            .map(SqlValue::Text),
                    })
                })
                .collect::<Result<_, sqlx::Error>>()?,
            p: last.try_get("position")?,
            id: last.try_get("id")?,
        }),
        _ => None,
    };
    Ok(SqlPage {
        ids: rows
            .iter()
            .map(|row| row.try_get("id"))
            .collect::<Result<_, _>>()?,
        total: u64::try_from(total).unwrap_or_default(),
        next,
    })
}

/// Row counts of a board's groups: `None` is "No <property>".
#[derive(Debug, Default)]
pub(super) struct GroupCounts {
    pub columns: HashMap<Option<String>, u64>,
    /// The lanes, and the columns of each lane.
    pub lanes: HashMap<Option<String>, u64>,
    pub cells: HashMap<(Option<String>, Option<String>), u64>,
}

/// What the first page of a query returns besides its rows.
#[derive(Debug, Default)]
pub(super) struct SqlSummary {
    pub groups: Option<GroupCounts>,
    pub calculations: Vec<(Id, CalculationResult)>,
    pub bounds: Option<DaySpan>,
}

/// The board counts, the footer calculations (over `total` rows) and the timeline bounds of
/// `plan`.
pub(super) async fn sql_summary(
    tx: &mut Transaction<'_, Any>,
    backend: Backend,
    workspace_id: Id,
    database_id: Id,
    plan: &SqlPlan,
    total: u64,
    time_zone: &TimeZone,
) -> Result<SqlSummary, DatabaseError> {
    let sql = Sql {
        backend,
        workspace_id,
        database_id,
        plan,
    };
    let groups = match &plan.board {
        Some(board) => Some(sql.group_counts(tx, board).await?),
        None => None,
    };
    let mut calculations = Vec::new();
    for calculation in &plan.calculations {
        let result = sql.calculation(tx, calculation, total).await?;
        calculations.push((calculation.property, result));
    }
    let bounds = match &plan.bounds {
        Some(bounds) => sql.bounds(tx, bounds, time_zone).await?,
        None => None,
    };
    Ok(SqlSummary {
        groups,
        calculations,
        bounds,
    })
}

struct Sql<'a> {
    backend: Backend,
    workspace_id: Id,
    database_id: Id,
    plan: &'a SqlPlan,
}

impl Sql<'_> {
    /// The table of the value join of `property`: a stored formula or rollup has its own.
    fn values_table(&self, property: Id) -> &'static str {
        if self.plan.computed.contains(&property) {
            "page_computed_values"
        } else {
            "page_property_values"
        }
    }

    fn items_table(&self, property: Id) -> &'static str {
        if self.plan.computed.contains(&property) {
            "page_computed_items"
        } else {
            "page_property_items"
        }
    }

    /// The ids, positions and sort keys of the page after `after`, with one row more than
    /// `limit`; `prefix` goes first (`EXPLAIN`).
    fn page_query(&self, prefix: &str, after: Option<&SqlKey>, limit: usize) -> SqlBuilder {
        let mut query =
            SqlBuilder::new(format!("{prefix}SELECT q.id AS id, q.position AS position"));
        for at in 0..self.plan.sorts.len() {
            query.push(format_args!(", q.k{at} AS k{at}"));
        }
        query.push(" FROM (SELECT pages.id AS id, pages.position AS position");
        for (at, sort) in self.plan.sorts.iter().enumerate() {
            query.push(", ");
            self.sort_key(&mut query, &sort.key);
            query.push(format_args!(" AS k{at}"));
        }
        query.push(" ");
        self.filtered(&mut query);
        query.push(") q");
        if let Some(after) = after {
            query.push(" WHERE ");
            self.keyset(&mut query, after, 0);
        }
        query.push(" ORDER BY ");
        for (at, sort) in self.plan.sorts.iter().enumerate() {
            let direction = if sort.descending { " DESC" } else { "" };
            query.push(format_args!("(q.k{at} IS NULL), q.k{at}{direction}, "));
        }
        query.push("q.position, q.id LIMIT ");
        query.push_bind(i64::try_from(limit.saturating_add(1)).unwrap_or(i64::MAX));
        query
    }

    /// `FROM pages` with the first `joins` value joins and an item join `g0, g1, …` for each
    /// of `items`, and the rows of the database that pass `cond`.
    fn matching_rows(&self, query: &mut SqlBuilder, joins: usize, items: &[Id], cond: &Cond) {
        query.push("FROM pages");
        for (at, property) in self.plan.joins.iter().take(joins).enumerate() {
            query.push(format_args!(
                " LEFT JOIN {} v{at} ON v{at}.page_id = pages.id AND v{at}.property_id = ",
                self.values_table(*property)
            ));
            query.push_bind(property.to_string());
        }
        for (at, property) in items.iter().enumerate() {
            query.push(format_args!(
                " LEFT JOIN {} g{at} ON g{at}.page_id = pages.id AND g{at}.property_id = ",
                self.items_table(*property)
            ));
            query.push_bind(property.to_string());
        }
        query.push(" WHERE pages.workspace_id = ");
        query.push_bind(self.workspace_id.to_string());
        query.push(" AND pages.parent_id = ");
        query.push_bind(self.database_id.to_string());
        query.push(format_args!(
            " AND pages.deleted_at IS NULL AND {NOT_TEMPLATE} AND "
        ));
        self.cond(query, cond);
    }

    /// [`Self::matching_rows`] of the filter with every value join.
    fn filtered(&self, query: &mut SqlBuilder) {
        self.matching_rows(query, self.plan.joins.len(), &[], &self.plan.filter);
    }

    fn cond(&self, query: &mut SqlBuilder, cond: &Cond) {
        match cond {
            Cond::Const(true) => {
                query.push("1 = 1");
            }
            Cond::Const(false) => {
                query.push("1 = 0");
            }
            Cond::All(children) | Cond::Any(children) => {
                let joiner = if matches!(cond, Cond::All(_)) {
                    " AND "
                } else {
                    " OR "
                };
                query.push("(");
                for (at, child) in children.iter().enumerate() {
                    if at > 0 {
                        query.push(joiner);
                    }
                    self.cond(query, child);
                }
                query.push(")");
            }
            Cond::Text { of, op, needle } => self.text_rule(query, *of, *op, needle),
            Cond::Number { at, op, target } => {
                let key = format!("v{at}.num_key");
                let operator = match op {
                    NumberOp::Present => {
                        query.push(format_args!("{key} IS NOT NULL"));
                        return;
                    }
                    NumberOp::Ne => {
                        query.push(format_args!("({key} IS NULL OR {key} <> "));
                        query.push_bind(*target).push(")");
                        return;
                    }
                    NumberOp::Eq => "=",
                    NumberOp::Gt => ">",
                    NumberOp::Lt => "<",
                    NumberOp::Ge => ">=",
                    NumberOp::Le => "<=",
                };
                query.push(format_args!("({key} IS NOT NULL AND {key} {operator} "));
                query.push_bind(*target).push(")");
            }
            Cond::Choice {
                at,
                ids,
                default_hits,
                negate,
            } => {
                query.push(if *negate { "NOT " } else { "" });
                if ids.is_empty() {
                    query.push("(1 = 0)");
                    return;
                }
                let empty = if *default_hits {
                    "IS NULL OR"
                } else {
                    "IS NOT NULL AND"
                };
                query.push(format_args!("(v{at}.text_key {empty} v{at}.text_key IN ("));
                bind_list(query, ids);
                query.push("))");
            }
            Cond::Items {
                property,
                ids,
                negate,
            } => {
                query.push(if *negate { "NOT " } else { "" });
                if ids.is_empty() {
                    query.push("(1 = 0)");
                    return;
                }
                query.push(format_args!(
                    "EXISTS (SELECT 1 FROM {} i WHERE i.page_id = pages.id AND i.property_id = ",
                    self.items_table(*property)
                ));
                query.push_bind(property.to_string());
                query.push(" AND i.item IN (");
                bind_list(query, ids);
                query.push("))");
            }
            Cond::Author {
                column,
                ids,
                negate,
            } => {
                query.push(if *negate { "NOT " } else { "" });
                if ids.is_empty() {
                    query.push("(1 = 0)");
                    return;
                }
                query.push(format_args!("({} IN (", column.name()));
                bind_list(query, ids);
                query.push("))");
            }
            Cond::KeyNull { at, column, empty } => {
                let not = if *empty { "" } else { "NOT " };
                query.push(format_args!("v{at}.{} IS {not}NULL", column.name()));
            }
            Cond::Words { column, term } => self.words(query, *column, term),
            Cond::Shown { at, of, needle } => {
                query.push(match self.backend {
                    Backend::Sqlite => "instr(",
                    Backend::Postgres => "strpos(",
                });
                let json = |key: &str| match self.backend {
                    Backend::Sqlite => format!("json_extract(v{at}.value_json, '$.{key}')"),
                    Backend::Postgres => format!("(v{at}.value_json::jsonb ->> '{key}')"),
                };
                match of {
                    Shown::Number => {
                        query.push(format_args!("COALESCE(lower(v{at}.value_json), '')"));
                    }
                    Shown::UniqueId(prefix) => {
                        query.push("COALESCE(").push_bind(prefix.clone());
                        query.push(format_args!(" || v{at}.value_json, '')"));
                    }
                    Shown::Date => {
                        query.push(format_args!(
                            "COALESCE(lower({} || COALESCE(' → ' || {}, '')), '')",
                            json("start"),
                            json("end")
                        ));
                    }
                }
                query.push(", ").push_bind(needle.clone()).push(") > 0");
            }
            Cond::TitleEmpty(empty) => {
                query.push(if *empty {
                    "pages.title = ''"
                } else {
                    "pages.title <> ''"
                });
            }
            Cond::ItemsEmpty { property, empty } => {
                query.push(if *empty { "NOT " } else { "" });
                query.push(format_args!(
                    "EXISTS (SELECT 1 FROM {} i WHERE i.page_id = pages.id AND i.property_id = ",
                    self.items_table(*property)
                ));
                query.push_bind(property.to_string()).push(")");
            }
            Cond::Date { of, op, day } => match of {
                DateOf::Page(column) => date_rule(query, column.name(), None, *op, day.time),
                DateOf::Value(at) | DateOf::ValueEnd(at) => {
                    if *op == DateOp::Present {
                        query.push(format_args!("v{at}.date_key IS NOT NULL"));
                        return;
                    }
                    let end = format!("COALESCE(v{at}.date_end_key, v{at}.date_key)");
                    let start = match of {
                        DateOf::ValueEnd(_) => end.clone(),
                        _ => format!("v{at}.date_key"),
                    };
                    query.push(format_args!("((v{at}.date_day = 1 AND "));
                    date_rule(query, &start, Some(&end), *op, day.day);
                    query.push(format_args!(") OR (v{at}.date_day = 0 AND "));
                    date_rule(query, &start, Some(&end), *op, day.time);
                    query.push("))");
                }
            },
        }
    }

    /// The rows whose `page_search` text of `column` has the words of `term`: an FTS5 match on
    /// SQLite, a tsquery on the title (A) or property (C) lexemes on Postgres.
    fn words(&self, query: &mut SqlBuilder, column: WordsIn, term: &str) {
        let expression = match (self.backend, column) {
            (Backend::Sqlite, WordsIn::Title) => fts_query_in(term, Some("title")),
            (Backend::Sqlite, WordsIn::Props) => fts_query_in(term, Some("props")),
            (Backend::Postgres, WordsIn::Title) => pg_tsquery_in(term, "A"),
            (Backend::Postgres, WordsIn::Props) => pg_tsquery_in(term, "C"),
        };
        let Some(expression) = expression else {
            query.push("1 = 0");
            return;
        };
        query.push(
            "pages.id IN (SELECT page_search_rows.page_id FROM page_search \
             JOIN page_search_rows ON page_search_rows.id = page_search.rowid WHERE ",
        );
        query.push(match self.backend {
            Backend::Sqlite => "page_search MATCH ",
            Backend::Postgres => "page_search.search_vector @@ to_tsquery('orbit_search', ",
        });
        query.push_bind(expression);
        query.push(match self.backend {
            Backend::Sqlite => ")",
            Backend::Postgres => "))",
        });
    }

    /// The lower-case text a text rule reads, `''` for none. The stored value is the JSON
    /// string in `value_json` (the key is cut); a NUL, which neither database can hold in a
    /// text, reads as U+FFFD, and the two capitals whose lower case is ASCII only in Unicode
    /// (Kelvin sign, dotted I) are folded first, so an ASCII needle matches as `to_lowercase`.
    fn text(&self, query: &mut SqlBuilder, of: TextOf) {
        let fold = |raw: &str| {
            format!("lower(replace(replace({raw}, '\u{212A}', 'k'), '\u{130}', 'i\u{307}'))")
        };
        match of {
            TextOf::Title => {
                query.push(fold("pages.title"));
            }
            TextOf::Value(at) => {
                query.push(format_args!(
                    "(CASE WHEN v{at}.text_key IS NULL THEN '' ELSE {} END)",
                    fold(&self.stored_text(at))
                ));
            }
        }
    }

    /// The text of a stored text value: the JSON string in `value_json` (the key is cut); a
    /// NUL, which neither database can hold in a text, reads as U+FFFD.
    /// A stored formula or rollup keeps that string in `text_json`.
    fn stored_text(&self, at: usize) -> String {
        let column = if self.plan.computed.contains(&self.plan.joins[at]) {
            "text_json"
        } else {
            "value_json"
        };
        let safe =
            format!("replace(replace(v{at}.{column}, '\\\\', '\\u005c'), '\\u0000', '\\ufffd')");
        match self.backend {
            Backend::Sqlite => format!("json_extract({safe}, '$')"),
            Backend::Postgres => format!("({safe}::jsonb #>> '{{}}')"),
        }
    }

    fn text_rule(&self, query: &mut SqlBuilder, of: TextOf, op: TextOp, needle: &str) {
        let length = i64::try_from(needle.len()).unwrap_or(i64::MAX);
        match op {
            TextOp::Equals | TextOp::NotEquals => {
                self.text(query, of);
                query.push(if op == TextOp::Equals { " = " } else { " <> " });
                query.push_bind(needle.to_owned());
            }
            TextOp::Contains | TextOp::NotContains => {
                query.push(match self.backend {
                    Backend::Sqlite => "instr(",
                    Backend::Postgres => "strpos(",
                });
                self.text(query, of);
                query.push(", ").push_bind(needle.to_owned());
                query.push(if op == TextOp::Contains {
                    ") > 0"
                } else {
                    ") = 0"
                });
            }
            TextOp::StartsWith => {
                query.push("substr(");
                self.text(query, of);
                query
                    .push(", 1, CAST(")
                    .push_bind(length)
                    .push(" AS INTEGER)) = ");
                query.push_bind(needle.to_owned());
            }
            TextOp::EndsWith => {
                // Both keep the whole text when it is shorter than the needle.
                match self.backend {
                    Backend::Sqlite => {
                        query.push("substr(");
                        self.text(query, of);
                        query
                            .push(", -CAST(")
                            .push_bind(length)
                            .push(" AS INTEGER)) = ");
                    }
                    Backend::Postgres => {
                        query.push("right(");
                        self.text(query, of);
                        query
                            .push(", CAST(")
                            .push_bind(length)
                            .push(" AS INTEGER)) = ");
                    }
                }
                query.push_bind(needle.to_owned());
            }
        }
    }

    fn sort_key(&self, query: &mut SqlBuilder, key: &SortKey) {
        match key {
            SortKey::Number(at) => {
                query.push(format_args!("v{at}.num_key"));
            }
            SortKey::Text(at) => {
                query.push(format_args!("v{at}.text_key"));
            }
            SortKey::Title => {
                query.push("NULLIF(pages.title_key, '')");
            }
            SortKey::Ticked(at) => {
                query.push(format_args!(
                    "CAST(CASE WHEN v{at}.num_key IS NULL THEN 0 ELSE 1 END AS BIGINT)"
                ));
            }
            SortKey::Choice {
                at,
                options,
                default,
            } => {
                query.push(format_args!("CAST(CASE v{at}.text_key"));
                for (position, option) in options.iter().enumerate() {
                    query.push(" WHEN ").push_bind(option.clone());
                    query.push(format_args!(" THEN {position}"));
                }
                match default {
                    Some(default) => query.push(format_args!(" ELSE {default} END AS BIGINT)")),
                    None => query.push(" ELSE NULL END AS BIGINT)"),
                };
            }
            SortKey::Date { at, shifts } => {
                local_ms(query, *at, &format!("v{at}.date_key"), shifts)
            }
            SortKey::Moment(column) => {
                query.push(column.name());
            }
            SortKey::Author { column, names } => {
                query.push(format_args!("CASE {}", column.name()));
                for (id, name) in names {
                    query.push(" WHEN ").push_bind(id.clone());
                    query.push(" THEN ").push_bind(name.clone());
                }
                query.push(" ELSE NULL END");
            }
            SortKey::People { property, names } => {
                self.aggregate(query, *property, ", ", |query| {
                    query.push("CASE i.item");
                    for (id, name) in names {
                        query.push(" WHEN ").push_bind(id.clone());
                        query.push(" THEN ").push_bind(name.clone());
                    }
                    query.push(" ELSE NULL END");
                });
            }
            SortKey::Options { property, options } => {
                self.aggregate(query, *property, "", |query| {
                    query.push("CASE i.item");
                    for (position, option) in options.iter().enumerate() {
                        query.push(" WHEN ").push_bind(option.clone());
                        query.push(format_args!(" THEN '{position:03}'"));
                    }
                    query.push(" ELSE NULL END");
                });
            }
            SortKey::FileCount(property) => {
                query.push(format_args!(
                    "(SELECT CAST(NULLIF(COUNT(*), 0) AS BIGINT) FROM {} i \
                     WHERE i.page_id = pages.id AND i.property_id = ",
                    self.items_table(*property)
                ));
                query.push_bind(property.to_string()).push(")");
            }
        }
    }

    /// The texts `item` gives for the items of a row's value, in list order, joined with
    /// `separator`; `NULL` when none gives one.
    fn aggregate(
        &self,
        query: &mut SqlBuilder,
        property: Id,
        separator: &str,
        item: impl FnOnce(&mut SqlBuilder),
    ) {
        query.push(match self.backend {
            Backend::Sqlite => "(SELECT group_concat(",
            Backend::Postgres => "(SELECT string_agg(",
        });
        item(query);
        query.push(format_args!(
            ", '{separator}' ORDER BY i.position) FROM {} i \
             WHERE i.page_id = pages.id AND i.property_id = ",
            self.items_table(property)
        ));
        query.push_bind(property.to_string()).push(")");
    }

    /// The rows after `after` in the order of the sorts from `from` on, then `position` and
    /// `id`. An empty key sorts last in both directions.
    fn keyset(&self, query: &mut SqlBuilder, after: &SqlKey, from: usize) {
        let Some(sort) = self.plan.sorts.get(from) else {
            query.push("(q.position > ").push_bind(after.p);
            query.push(" OR (q.position = ").push_bind(after.p);
            query
                .push(" AND q.id > ")
                .push_bind(after.id.clone())
                .push("))");
            return;
        };
        let key = format!("q.k{from}");
        match &after.k[from] {
            None => {
                query.push(format_args!("({key} IS NULL AND "));
                self.keyset(query, after, from + 1);
                query.push(")");
            }
            Some(value) => {
                let beyond = if sort.descending { "<" } else { ">" };
                query.push(format_args!("({key} IS NULL OR {key} {beyond} "));
                value.bind(query);
                query.push(format_args!(" OR ({key} = "));
                value.bind(query);
                query.push(" AND ");
                self.keyset(query, after, from + 1);
                query.push("))");
            }
        }
    }
}

impl Sql<'_> {
    async fn group_counts(
        &self,
        tx: &mut Transaction<'_, Any>,
        board: &SqlBoard,
    ) -> Result<GroupCounts, DatabaseError> {
        let mut counts = GroupCounts::default();
        for (key, count) in self.count_by(tx, &[&board.columns]).await? {
            counts.columns.insert(key[0].clone(), count);
        }
        if let Some(lanes) = &board.lanes {
            for (key, count) in self.count_by(tx, &[lanes]).await? {
                counts.lanes.insert(key[0].clone(), count);
            }
            for (mut key, count) in self.count_by(tx, &[&board.columns, lanes]).await? {
                let lane = key.pop().flatten();
                let column = key.pop().flatten();
                counts.cells.insert((column, lane), count);
            }
        }
        Ok(counts)
    }

    /// The filtered rows per group of each of `keys`; a row is in one group per item of a
    /// multi-select or person value, else in one group.
    async fn count_by(
        &self,
        tx: &mut Transaction<'_, Any>,
        keys: &[&GroupKey],
    ) -> Result<Vec<(Vec<Option<String>>, u64)>, DatabaseError> {
        let columns: Vec<String> = (0..keys.len()).map(|at| format!("q.c{at}")).collect();
        let columns = columns.join(", ");
        let mut query = SqlBuilder::new(format!(
            "SELECT {columns}, CAST(COUNT(*) AS BIGINT) AS n FROM (SELECT "
        ));
        let mut items = Vec::new();
        for (at, key) in keys.iter().enumerate() {
            if at > 0 {
                query.push(", ");
            }
            match key {
                GroupKey::Choice {
                    at,
                    default: Some(default),
                } => {
                    query.push(format_args!("COALESCE(v{at}.text_key, "));
                    query.push_bind(default.clone()).push(")");
                }
                GroupKey::Choice { at, default: None } => {
                    query.push(format_args!("v{at}.text_key"));
                }
                GroupKey::Items(property) => {
                    query.push(format_args!("g{}.item", items.len()));
                    items.push(*property);
                }
                GroupKey::Ticked(at) => {
                    query.push(format_args!(
                        "CASE WHEN v{at}.num_key IS NULL THEN 'false' ELSE 'true' END"
                    ));
                }
            }
            query.push(format_args!(" AS c{at}"));
        }
        query.push(" ");
        self.matching_rows(&mut query, self.plan.joins.len(), &items, &self.plan.filter);
        query.push(format_args!(") q GROUP BY {columns}"));
        let rows = query.build().fetch_all(&mut **tx).await?;
        rows.iter()
            .map(|row| {
                let key = (0..keys.len())
                    .map(|at| row.try_get::<Option<String>, _>(at))
                    .collect::<Result<_, _>>()?;
                let count: i64 = row.try_get("n")?;
                Ok((key, u64::try_from(count).unwrap_or_default()))
            })
            .collect()
    }

    async fn calculation(
        &self,
        tx: &mut Transaction<'_, Any>,
        calculation: &SqlCalc,
        total: u64,
    ) -> Result<CalculationResult, DatabaseError> {
        let function = calculation.function;
        let rows = usize::try_from(total).unwrap_or(usize::MAX);
        let count = match &calculation.term {
            CalcTerm::Rows => rows,
            CalcTerm::Count(cond) => {
                let mut query = SqlBuilder::new("SELECT CAST(COUNT(*) AS BIGINT) ");
                self.filtered(&mut query);
                query.push(" AND ");
                self.cond(&mut query, cond);
                self.count(tx, query).await?
            }
            CalcTerm::Items(property) => {
                let mut query = SqlBuilder::new(format!(
                    "SELECT CAST(COUNT(*) AS BIGINT) FROM {} i \
                     WHERE i.property_id = ",
                    self.items_table(*property)
                ));
                query.push_bind(property.to_string());
                query.push(" AND i.page_id IN (SELECT pages.id ");
                self.filtered(&mut query);
                query.push(")");
                self.count(tx, query).await?
            }
            CalcTerm::Distinct(Distinct::Items(property)) => {
                let mut query = SqlBuilder::new(format!(
                    "SELECT CAST(COUNT(DISTINCT i.item) AS BIGINT) FROM {} i \
                     WHERE i.property_id = ",
                    self.items_table(*property)
                ));
                query.push_bind(property.to_string());
                query.push(" AND i.page_id IN (SELECT pages.id ");
                self.filtered(&mut query);
                query.push(")");
                self.count(tx, query).await?
            }
            CalcTerm::Distinct(Distinct::Nothing) | CalcTerm::Nothing => 0,
            CalcTerm::Distinct(distinct) => {
                let mut query =
                    SqlBuilder::new("SELECT CAST(COUNT(*) AS BIGINT) FROM (SELECT DISTINCT ");
                let present = match distinct {
                    Distinct::Text(at) => {
                        query.push(self.stored_text(*at));
                        format!("v{at}.text_key IS NOT NULL")
                    }
                    Distinct::Key { at, column } => {
                        let column = format!("v{at}.{}", column.name());
                        query.push(&column);
                        format!("{column} IS NOT NULL")
                    }
                    Distinct::Title => {
                        query.push("pages.title");
                        "pages.title <> ''".to_owned()
                    }
                    Distinct::Page(column) => {
                        query.push(column.name());
                        "1 = 1".to_owned()
                    }
                    Distinct::Status { at, default } => {
                        query.push(format_args!("COALESCE(v{at}.text_key, "));
                        query.push_bind(default.clone()).push(")");
                        "1 = 1".to_owned()
                    }
                    Distinct::Date(at) => {
                        query.push(format_args!(
                            "v{at}.date_key, v{at}.date_end_key, v{at}.date_day"
                        ));
                        format!("v{at}.date_key IS NOT NULL")
                    }
                    Distinct::Items(_) | Distinct::Nothing => unreachable!("counted above"),
                };
                query.push(" ");
                self.filtered(&mut query);
                query.push(format_args!(" AND {present}) q"));
                self.count(tx, query).await?
            }
            CalcTerm::Numbers(at) => {
                let numbers = self.numbers(tx, *at, function).await?;
                return Ok(numeric_result(function, numbers));
            }
            CalcTerm::Dates { start, end } => return self.dates(tx, function, start, end).await,
        };
        Ok(counted(function, rows, count))
    }

    async fn count(
        &self,
        tx: &mut Transaction<'_, Any>,
        mut query: SqlBuilder,
    ) -> Result<usize, DatabaseError> {
        let count: i64 = query.build().fetch_one(&mut **tx).await?.get(0);
        Ok(usize::try_from(count).unwrap_or_default())
    }

    /// The numbers `function` reads: the smallest and the largest are enough for `min`, `max`
    /// and `range`; `sum` adds them in stored row order.
    async fn numbers(
        &self,
        tx: &mut Transaction<'_, Any>,
        at: usize,
        function: Calculation,
    ) -> Result<Vec<f64>, DatabaseError> {
        let key = format!("v{at}.num_key");
        if matches!(
            function,
            Calculation::Min | Calculation::Max | Calculation::Range
        ) {
            let mut query = SqlBuilder::new(format!("SELECT MIN({key}), MAX({key}) "));
            self.filtered(&mut query);
            let row = query.build().fetch_one(&mut **tx).await?;
            let low: Option<f64> = row.try_get(0)?;
            let high: Option<f64> = row.try_get(1)?;
            return Ok(low.into_iter().chain(high).collect());
        }
        let mut query = SqlBuilder::new(format!("SELECT {key} "));
        self.filtered(&mut query);
        query.push(format_args!(
            " AND {key} IS NOT NULL ORDER BY pages.position, pages.id"
        ));
        let rows = query.build().fetch_all(&mut **tx).await?;
        Ok(rows
            .iter()
            .map(|row| row.try_get(0))
            .collect::<Result<_, _>>()?)
    }

    /// `dates` of the memory engine: the earliest start and the latest end, the first row in
    /// stored order on a tie.
    async fn dates(
        &self,
        tx: &mut Transaction<'_, Any>,
        function: Calculation,
        start: &DateKey,
        end: &DateKey,
    ) -> Result<CalculationResult, DatabaseError> {
        let earliest = self.extreme(tx, start, "").await?;
        let latest = self.extreme(tx, end, " DESC").await?;
        let days_only = match start {
            DateKey::Start { at, .. } | DateKey::End { at, .. } => {
                let mut query = SqlBuilder::new("SELECT CAST(COUNT(*) AS BIGINT) ");
                self.filtered(&mut query);
                query.push(format_args!(" AND v{at}.date_day = 0"));
                self.count(tx, query).await? == 0
            }
            DateKey::Page(_) => false,
        };
        Ok(date_result(function, earliest, latest, days_only))
    }

    /// The point of the filtered rows with the smallest (or with `" DESC"`, largest) `key`.
    async fn extreme(
        &self,
        tx: &mut Transaction<'_, Any>,
        key: &DateKey,
        direction: &str,
    ) -> Result<Option<(i64, Point)>, DatabaseError> {
        let (stored, day) = match key {
            DateKey::Start { at, .. } => (format!("v{at}.date_key"), format!("v{at}.date_day")),
            DateKey::End { at, .. } => (
                format!("COALESCE(v{at}.date_end_key, v{at}.date_key)"),
                format!("v{at}.date_day"),
            ),
            DateKey::Page(column) => (column.name().to_owned(), "0".to_owned()),
        };
        let mut query = SqlBuilder::new("SELECT ");
        date_ms(&mut query, key);
        query.push(format_args!(
            " AS ms, {stored} AS stored, CAST({day} AS BIGINT) AS day "
        ));
        self.filtered(&mut query);
        query.push(format_args!(
            " AND {stored} IS NOT NULL ORDER BY ms{direction}, pages.position, pages.id LIMIT 1"
        ));
        let Some(row) = query.build().fetch_optional(&mut **tx).await? else {
            return Ok(None);
        };
        let (ms, stored, day): (i64, i64, i64) = (
            row.try_get("ms")?,
            row.try_get("stored")?,
            row.try_get("day")?,
        );
        let at = Timestamp::from_millisecond(stored).map_err(|_| DatabaseError::Corrupt)?;
        let point = match day {
            1 => Point::Day(at.to_zoned(TimeZone::UTC).date()),
            _ => Point::Moment(at),
        };
        Ok(Some((ms, point)))
    }

    /// The local days of the first start and of the last end of the bars of the rows that pass
    /// the view's filter.
    async fn bounds(
        &self,
        tx: &mut Transaction<'_, Any>,
        bounds: &SqlBounds,
        time_zone: &TimeZone,
    ) -> Result<Option<DaySpan>, DatabaseError> {
        let mut query = SqlBuilder::new(
            "SELECT MIN(q.s) AS low, MAX(q.s) AS high, MAX(q.e) AS last FROM (SELECT ",
        );
        date_ms(&mut query, &bounds.start);
        query.push(" AS s, ");
        date_ms(&mut query, &bounds.end);
        query.push(" AS e ");
        self.matching_rows(&mut query, self.plan.joins.len(), &[], &self.plan.base);
        query.push(") q WHERE q.s IS NOT NULL");
        let row = query.build().fetch_one(&mut **tx).await?;
        let low: Option<i64> = row.try_get("low")?;
        let high: Option<i64> = row.try_get("high")?;
        let last: Option<i64> = row.try_get("last")?;
        let day = |ms: i64| {
            Timestamp::from_millisecond(ms)
                .map(|at| at.to_zoned(time_zone.clone()).date())
                .map_err(|_| DatabaseError::Corrupt)
        };
        let (Some(low), Some(high)) = (low, high) else {
            return Ok(None);
        };
        Ok(Some(DaySpan {
            start: day(low)?,
            end: day(high.max(last.unwrap_or(high)))?,
        }))
    }
}

fn bind_list(query: &mut SqlBuilder, ids: &[String]) {
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id.clone());
    }
}

/// The epoch ms of the date key `key` of value join `at`: a day at its local midnight (its UTC
/// midnight plus the shift of the last change it reaches, else the base shift), a time as it is.
fn local_ms(query: &mut SqlBuilder, at: usize, key: &str, shifts: &Shifts) {
    query.push(format_args!("CASE WHEN v{at}.date_day = 1 THEN {key} + "));
    if shifts.changes.is_empty() {
        query.push_bind(shifts.base);
    } else {
        query.push("CASE");
        for (start, shift) in shifts.changes.iter().rev() {
            query.push(format_args!(" WHEN {key} >= "));
            query.push_bind(*start).push(" THEN ").push_bind(*shift);
        }
        query.push(" ELSE ").push_bind(shifts.base).push(" END");
    }
    query.push(format_args!(" ELSE {key} END"));
}

/// The epoch ms of `key` as [`local_ms`] reads it.
fn date_ms(query: &mut SqlBuilder, key: &DateKey) {
    match key {
        DateKey::Start { at, shifts } => local_ms(query, *at, &format!("v{at}.date_key"), shifts),
        DateKey::End { at, shifts } => local_ms(
            query,
            *at,
            &format!("COALESCE(v{at}.date_end_key, v{at}.date_key)"),
            shifts,
        ),
        DateKey::Page(column) => {
            query.push(column.name());
        }
    }
}

/// `start` (and for `Is`, `end`) against the bounds `(D, D + 1)` of the rule's day.
fn date_rule(
    query: &mut SqlBuilder,
    start: &str,
    end: Option<&str>,
    op: DateOp,
    (day, next): (i64, i64),
) {
    match op {
        DateOp::Before => query.push(format_args!("{start} < ")).push_bind(day),
        DateOp::OnOrBefore => query.push(format_args!("{start} < ")).push_bind(next),
        DateOp::After => query.push(format_args!("{start} >= ")).push_bind(next),
        DateOp::OnOrAfter => query.push(format_args!("{start} >= ")).push_bind(day),
        DateOp::Is => {
            query.push(format_args!("{start} < ")).push_bind(next);
            query.push(format_args!(" AND {} >= ", end.unwrap_or(start)));
            query.push_bind(day)
        }
        DateOp::Present => query.push(format_args!("{start} IS NOT NULL")),
    };
}

/// Whether `key` (a text key column) is cut or holds a digit run over 20 digits. For
/// `pages.title_key`, the text of the `pages_title_key_lossy` index predicate.
fn lossy(backend: Backend, key: &str) -> String {
    let long_run = match backend {
        Backend::Sqlite => format!("{key} GLOB '*{}*'", "[0-9]".repeat(DIGITS + 1)),
        Backend::Postgres => format!("{key} ~ '[0-9]{{{}}}'", DIGITS + 1),
    };
    format!("length({key}) >= {LOSSY_TEXT_CHARS} OR {long_run}")
}

/// Reads the facts the planner needs about `needed` of the rows of `database_id`; the
/// properties of `computed` are stored formulas and rollups.
pub(super) async fn facts(
    tx: &mut Transaction<'_, Any>,
    backend: Backend,
    database_id: Id,
    needed: &[(Id, Fact)],
    computed: &HashMap<Id, Form>,
) -> Result<Facts, DatabaseError> {
    let mut facts = Facts::default();
    for (property, fact) in needed {
        let table = if computed.contains_key(property) {
            "page_computed_values"
        } else {
            "page_property_values"
        };
        match fact {
            Fact::LossyText | Fact::LossyTitle => {
                let mut query = SqlBuilder::new(match fact {
                    Fact::LossyTitle => format!(
                        "SELECT EXISTS (SELECT 1 FROM pages WHERE ({}) AND parent_id = ",
                        lossy(backend, "title_key")
                    ),
                    _ => format!("SELECT EXISTS (SELECT 1 FROM {table} WHERE property_id = "),
                });
                match fact {
                    Fact::LossyTitle => {
                        query.push_bind(database_id.to_string());
                        query.push(format_args!(" AND deleted_at IS NULL AND {NOT_TEMPLATE})"));
                    }
                    _ => {
                        query.push_bind(property.to_string());
                        query.push(format_args!(" AND ({}))", lossy(backend, "text_key")));
                    }
                }
                let orbit_platform::Flag(lossy) = query.build().fetch_one(&mut **tx).await?.get(0);
                if lossy {
                    facts.lossy_text.insert(*property);
                }
            }
            Fact::DateSpan | Fact::DateEndSpan => {
                let high = match fact {
                    Fact::DateEndSpan => "MAX(COALESCE(date_end_key, date_key))",
                    _ => "MAX(date_key)",
                };
                let row = sqlx::query(sqlx::AssertSqlSafe(format!(
                    "SELECT MIN(date_key) AS low, {high} AS high FROM {table} \
                     WHERE property_id = $1"
                )))
                .bind(property.to_string())
                .fetch_one(&mut **tx)
                .await?;
                if let (Some(low), Some(high)) = (row.get("low"), row.get("high")) {
                    facts.date_spans.insert(*property, (low, high));
                }
            }
        }
    }
    Ok(facts)
}

#[cfg(test)]
#[path = "sql_query_cases.rs"]
pub(super) mod cases;
