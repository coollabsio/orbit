//! The SQL engine of a view query (spec 2026-11-24 "database rows at scale", 5.3): renders a
//! [`SqlPlan`] with bound values, counts the matching rows, and reads one keyset page of their
//! ids and sort keys. The caller loads those rows and their computed values.

use orbit_platform::{Backend, Id, Row, SqlBuilder};
use serde::{Deserialize, Serialize};
use sqlx::{Any, Transaction};

use super::cells::DIGITS;
use super::planner::{
    Cond, DateOf, DateOp, Fact, Facts, KeyType, LOSSY_TEXT_CHARS, NumberOp, SortKey, SqlPlan,
    TextOf, TextOp,
};
use super::{DatabaseError, NOT_TEMPLATE};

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
    let sql = Sql { backend, plan };
    let mut count = SqlBuilder::new("SELECT CAST(COUNT(*) AS BIGINT) ");
    sql.matching_rows(&mut count, workspace_id, database_id, plan.filter_joins);
    let total: i64 = count.build().fetch_one(&mut **tx).await?.get(0);

    let mut query = SqlBuilder::new("SELECT q.id AS id, q.position AS position");
    for at in 0..plan.sorts.len() {
        query.push(format_args!(", q.k{at} AS k{at}"));
    }
    query.push(" FROM (SELECT pages.id AS id, pages.position AS position");
    for (at, sort) in plan.sorts.iter().enumerate() {
        query.push(", ");
        sql.sort_key(&mut query, &sort.key);
        query.push(format_args!(" AS k{at}"));
    }
    query.push(" ");
    sql.matching_rows(&mut query, workspace_id, database_id, plan.joins.len());
    query.push(") q");
    if let Some(after) = after {
        query.push(" WHERE ");
        sql.keyset(&mut query, after, 0);
    }
    query.push(" ORDER BY ");
    for (at, sort) in plan.sorts.iter().enumerate() {
        let direction = if sort.descending { " DESC" } else { "" };
        query.push(format_args!("(q.k{at} IS NULL), q.k{at}{direction}, "));
    }
    query.push("q.position, q.id LIMIT ");
    query.push_bind(i64::try_from(limit.saturating_add(1)).unwrap_or(i64::MAX));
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

struct Sql<'a> {
    backend: Backend,
    plan: &'a SqlPlan,
}

impl Sql<'_> {
    /// `FROM pages` with the first `joins` value joins, and the rows of the database that pass
    /// the filter.
    fn matching_rows(
        &self,
        query: &mut SqlBuilder,
        workspace_id: Id,
        database_id: Id,
        joins: usize,
    ) {
        query.push("FROM pages");
        for (at, property) in self.plan.joins.iter().take(joins).enumerate() {
            query.push(format_args!(
                " LEFT JOIN page_property_values v{at} ON v{at}.page_id = pages.id AND v{at}.property_id = "
            ));
            query.push_bind(property.to_string());
        }
        query.push(" WHERE pages.workspace_id = ");
        query.push_bind(workspace_id.to_string());
        query.push(" AND pages.parent_id = ");
        query.push_bind(database_id.to_string());
        query.push(format_args!(
            " AND pages.deleted_at IS NULL AND {NOT_TEMPLATE} AND "
        ));
        self.cond(query, &self.plan.filter);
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
                query.push(
                    "EXISTS (SELECT 1 FROM page_property_items i WHERE i.page_id = pages.id \
                     AND i.property_id = ",
                );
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
            Cond::TitleEmpty(empty) => {
                query.push(if *empty {
                    "pages.title = ''"
                } else {
                    "pages.title <> ''"
                });
            }
            Cond::ItemsEmpty { property, empty } => {
                query.push(if *empty { "NOT " } else { "" });
                query.push(
                    "EXISTS (SELECT 1 FROM page_property_items i WHERE i.page_id = pages.id \
                     AND i.property_id = ",
                );
                query.push_bind(property.to_string()).push(")");
            }
            Cond::Date { of, op, day } => match of {
                DateOf::Page(column) => date_rule(query, column.name(), None, *op, day.time),
                DateOf::Value(at) => {
                    if *op == DateOp::Present {
                        query.push(format_args!("v{at}.date_key IS NOT NULL"));
                        return;
                    }
                    let (start, end) = (
                        format!("v{at}.date_key"),
                        format!("COALESCE(v{at}.date_end_key, v{at}.date_key)"),
                    );
                    query.push(format_args!("((v{at}.date_day = 1 AND "));
                    date_rule(query, &start, Some(&end), *op, day.day);
                    query.push(format_args!(") OR (v{at}.date_day = 0 AND "));
                    date_rule(query, &start, Some(&end), *op, day.time);
                    query.push("))");
                }
            },
        }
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
                let safe = format!(
                    "replace(replace(v{at}.value_json, '\\\\', '\\u005c'), '\\u0000', '\\ufffd')"
                );
                let raw = match self.backend {
                    Backend::Sqlite => format!("json_extract({safe}, '$')"),
                    Backend::Postgres => format!("({safe}::jsonb #>> '{{}}')"),
                };
                query.push(format_args!(
                    "(CASE WHEN v{at}.text_key IS NULL THEN '' ELSE {} END)",
                    fold(&raw)
                ));
            }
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
            SortKey::Date { at, base, shifts } => {
                query.push(format_args!(
                    "CASE WHEN v{at}.date_day = 1 THEN v{at}.date_key + "
                ));
                if shifts.is_empty() {
                    query.push_bind(*base);
                } else {
                    query.push("CASE");
                    for (start, shift) in shifts.iter().rev() {
                        query.push(format_args!(" WHEN v{at}.date_key >= "));
                        query.push_bind(*start).push(" THEN ").push_bind(*shift);
                    }
                    query.push(" ELSE ").push_bind(*base).push(" END");
                }
                query.push(format_args!(" ELSE v{at}.date_key END"));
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
                query.push(
                    "(SELECT CAST(NULLIF(COUNT(*), 0) AS BIGINT) FROM page_property_items i \
                     WHERE i.page_id = pages.id AND i.property_id = ",
                );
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
            ", '{separator}' ORDER BY i.position) FROM page_property_items i \
             WHERE i.page_id = pages.id AND i.property_id = "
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

fn bind_list(query: &mut SqlBuilder, ids: &[String]) {
    let mut list = query.separated(", ");
    for id in ids {
        list.push_bind(id.clone());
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

/// Reads the facts the planner needs about `needed`.
pub(super) async fn facts(
    tx: &mut Transaction<'_, Any>,
    backend: Backend,
    needed: &[(Id, Fact)],
) -> Result<Facts, DatabaseError> {
    let mut facts = Facts::default();
    for (property, fact) in needed {
        match fact {
            Fact::LossyText => {
                let long_run = match backend {
                    Backend::Sqlite => format!("text_key GLOB '*{}*'", "[0-9]".repeat(DIGITS + 1)),
                    Backend::Postgres => {
                        format!("text_key ~ '[0-9]{{{}}}'", DIGITS + 1)
                    }
                };
                let mut query = SqlBuilder::new(
                    "SELECT EXISTS (SELECT 1 FROM page_property_values WHERE property_id = ",
                );
                query.push_bind(property.to_string());
                query.push(format_args!(
                    " AND (length(text_key) >= {LOSSY_TEXT_CHARS} OR {long_run}))"
                ));
                let orbit_platform::Flag(lossy) = query.build().fetch_one(&mut **tx).await?.get(0);
                if lossy {
                    facts.lossy_text.insert(*property);
                }
            }
            Fact::DateSpan => {
                let row = sqlx::query(
                    "SELECT MIN(date_key) AS low, MAX(date_key) AS high FROM page_property_values \
                     WHERE property_id = $1",
                )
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
