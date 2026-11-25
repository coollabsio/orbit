//! Which engine answers a view query (spec 2026-11-24 "database rows at scale", 3 and 5.3): the
//! SQL engine when the stored keys are complete and every term of the request has an exact SQL
//! form, else the memory engine. Planning compiles each term into a [`Cond`] or [`SortKey`] with
//! every value resolved in Rust ("me", relative dates, the request's time zone), so the SQL
//! engine only renders and binds them; the first term without an exact form is the
//! [`Blocker`].

use std::collections::{HashMap, HashSet};
use std::fmt;

use jiff::civil::Date;
use jiff::tz::TimeZone;
use jiff::{SignedDuration, Timestamp, ToSpan};
use orbit_platform::Id;

use super::cells::{TEXT_KEY_CHARS, exact_text_key};
use super::query::{Class, QueryContext, class_of, id_list, rule_day};
use super::{
    FilterGroup, FilterNode, FilterOperator, FilterRule, GroupOp, MAX_OPTIONS, Property,
    PropertyKind, SortDirection, StatusGroup, ViewConfig,
};

/// Date sorts bind one offset per change of the local midnight's UTC offset inside the span of
/// the stored dates; more than this and the memory engine sorts.
const MAX_OFFSET_CHANGES: usize = 64;
/// Members whose names a person sort binds.
const MAX_SORT_MEMBERS: usize = 500;

/// What a request asks besides its filter and sorts.
pub(super) struct PlanInput<'a> {
    pub config: &'a ViewConfig,
    pub properties: &'a [Property],
    pub ctx: &'a QueryContext,
    /// Every stored value of the database has keys of the current version.
    pub keys_ready: bool,
    pub facts: &'a Facts,
    pub search: bool,
    /// A board that returns its column counts or pages one column.
    pub board: bool,
    /// A calendar or timeline `range` or `undated`.
    pub window: bool,
    /// A timeline, whose first page returns its bounds.
    pub timeline: bool,
    /// The config has a footer calculation.
    pub calculations: bool,
}

/// What the stored keys of a sorted property hold, read before planning.
#[derive(Debug, Default)]
pub(super) struct Facts {
    /// Text properties with a key that was cut at 200 characters or holds a digit run of more
    /// than 20 digits: their key order is not `compare_text`.
    pub lossy_text: HashSet<Id>,
    /// Date properties: the smallest and largest `date_key`.
    pub date_spans: HashMap<Id, (i64, i64)>,
}

/// A fact the planner needs about a property.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Fact {
    LossyText,
    DateSpan,
}

/// The facts that the sorts of `config` need.
pub(super) fn facts_needed(config: &ViewConfig, properties: &[Property]) -> Vec<(Id, Fact)> {
    let mut needed = Vec::new();
    for sort in &config.sorts {
        let Some(property) = properties.iter().find(|p| p.id == sort.property_id) else {
            continue;
        };
        let fact = match property.kind {
            PropertyKind::Text | PropertyKind::Url | PropertyKind::Email | PropertyKind::Phone => {
                Fact::LossyText
            }
            PropertyKind::Date(_) => Fact::DateSpan,
            _ => continue,
        };
        if !needed.contains(&(property.id, fact)) {
            needed.push((property.id, fact));
        }
    }
    needed
}

#[derive(Debug)]
pub(super) enum Plan {
    Sql(SqlPlan),
    Memory(Blocker),
}

impl Plan {
    pub(super) const fn engine(&self) -> &'static str {
        match self {
            Self::Sql(_) => "sql",
            Self::Memory(_) => "memory",
        }
    }
}

/// The first term of a request that keeps it on the memory engine.
#[derive(Debug, PartialEq, Eq)]
pub(super) enum Blocker {
    KeysNotReady,
    Search,
    Board,
    Window,
    Timeline,
    Calculations,
    Filter { property: Id, reason: &'static str },
    Sort { property: Id, reason: &'static str },
}

impl fmt::Display for Blocker {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::KeysNotReady => write!(f, "some stored values have no keys yet"),
            Self::Search => write!(f, "search"),
            Self::Board => write!(f, "board groups"),
            Self::Window => write!(f, "calendar or timeline window"),
            Self::Timeline => write!(f, "timeline bounds"),
            Self::Calculations => write!(f, "footer calculations"),
            Self::Filter { property, reason } => write!(f, "filter on {property}: {reason}"),
            Self::Sort { property, reason } => write!(f, "sort by {property}: {reason}"),
        }
    }
}

/// The view query as SQL terms. Value joins `v0, v1, …` follow `joins`; the filter reads only
/// the first `filter_joins` of them.
#[derive(Debug)]
pub(super) struct SqlPlan {
    pub joins: Vec<Id>,
    pub filter_joins: usize,
    pub filter: Cond,
    pub sorts: Vec<SqlSort>,
}

/// A filter condition; none of them is ever SQL `NULL`, so `NOT` and `OR` keep the memory
/// engine's two-valued logic.
#[derive(Debug, PartialEq)]
pub(super) enum Cond {
    Const(bool),
    All(Vec<Cond>),
    Any(Vec<Cond>),
    /// The lower-case text (empty when there is none) against a lower-case ASCII needle.
    Text {
        of: TextOf,
        op: TextOp,
        needle: String,
    },
    Number {
        at: usize,
        op: NumberOp,
        target: f64,
    },
    /// A select or a status is one of `ids`; `default_hits`: a row without a value counts as
    /// the status's default option, which is one of them.
    Choice {
        at: usize,
        ids: Vec<String>,
        default_hits: bool,
        negate: bool,
    },
    /// A multi-select or person value holds one of `ids`.
    Items {
        property: Id,
        ids: Vec<String>,
        negate: bool,
    },
    /// The row's creator or last editor is one of `ids`.
    Author {
        column: PageColumn,
        ids: Vec<String>,
        negate: bool,
    },
    /// The key column of a value join is `NULL` (`empty`) or not.
    KeyNull {
        at: usize,
        column: KeyColumn,
        empty: bool,
    },
    TitleEmpty(bool),
    ItemsEmpty {
        property: Id,
        empty: bool,
    },
    Date {
        of: DateOf,
        op: DateOp,
        day: DayBounds,
    },
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum TextOf {
    Title,
    Value(usize),
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum TextOp {
    Equals,
    NotEquals,
    Contains,
    NotContains,
    StartsWith,
    EndsWith,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum NumberOp {
    Eq,
    Ne,
    Gt,
    Lt,
    Ge,
    Le,
    /// Another operator: every number passes, an empty one does not.
    Present,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum KeyColumn {
    Num,
    Text,
    Date,
}

impl KeyColumn {
    pub(super) const fn name(self) -> &'static str {
        match self {
            Self::Num => "num_key",
            Self::Text => "text_key",
            Self::Date => "date_key",
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum PageColumn {
    CreatedAt,
    UpdatedAt,
    Creator,
    Editor,
}

impl PageColumn {
    pub(super) const fn name(self) -> &'static str {
        match self {
            Self::CreatedAt => "pages.created_at",
            Self::UpdatedAt => "pages.updated_at",
            Self::Creator => "pages.creator_id",
            Self::Editor => "pages.updated_by",
        }
    }
}

/// A date value (day or time, `date_day` tells) or a page timestamp (always a time).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DateOf {
    Value(usize),
    Page(PageColumn),
}

/// How the start day (and for `Is`, the end day) of a value compares with the rule's day.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DateOp {
    Before,
    After,
    OnOrBefore,
    OnOrAfter,
    Is,
    /// Another operator: every date passes, an empty one does not.
    Present,
}

/// The rule's local day `D` as key bounds: day values compare their UTC midnight with `D` and
/// `D + 1` at UTC midnight, time values with the first instants of `D` and `D + 1` in the
/// request's zone.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct DayBounds {
    pub day: (i64, i64),
    pub time: (i64, i64),
}

#[derive(Debug)]
pub(super) struct SqlSort {
    pub key: SortKey,
    pub descending: bool,
}

/// A sort key expression; `NULL` is an empty value, which sorts last in both directions.
#[derive(Debug)]
pub(super) enum SortKey {
    Number(usize),
    Text(usize),
    /// 0 for an unticked box, 1 for a ticked one.
    Ticked(usize),
    /// The option's position; a status without a value is at `default`.
    Choice {
        at: usize,
        options: Vec<String>,
        default: Option<usize>,
    },
    /// A day value at its local midnight (UTC midnight plus the offset of the first segment
    /// whose start it reaches, else `base`), a time value as it is.
    Date {
        at: usize,
        base: i64,
        shifts: Vec<(i64, i64)>,
    },
    Moment(PageColumn),
    /// The text key of the creator's or editor's name.
    Author {
        column: PageColumn,
        names: Vec<(String, String)>,
    },
    /// The text keys of the people's names in list order, joined with ", ".
    People {
        property: Id,
        names: Vec<(String, String)>,
    },
    /// The option positions in list order, each as three digits.
    Options {
        property: Id,
        options: Vec<String>,
    },
    FileCount(Id),
}

/// What a sort key's SQL value is.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum KeyType {
    Float,
    Int,
    Text,
}

impl SortKey {
    pub(super) const fn key_type(&self) -> KeyType {
        match self {
            Self::Number(_) => KeyType::Float,
            Self::Text(_) | Self::Author { .. } | Self::People { .. } | Self::Options { .. } => {
                KeyType::Text
            }
            Self::Ticked(_)
            | Self::Choice { .. }
            | Self::Date { .. }
            | Self::Moment(_)
            | Self::FileCount(_) => KeyType::Int,
        }
    }
}

/// The engine for `input`, with the SQL terms when it is the SQL engine.
pub(super) fn plan(input: &PlanInput) -> Plan {
    match sql_plan(input) {
        Ok(plan) => Plan::Sql(plan),
        Err(blocker) => Plan::Memory(blocker),
    }
}

fn sql_plan(input: &PlanInput) -> Result<SqlPlan, Blocker> {
    let checks = [
        (input.search, Blocker::Search),
        (!input.keys_ready, Blocker::KeysNotReady),
        (input.board, Blocker::Board),
        (input.window, Blocker::Window),
        (input.timeline, Blocker::Timeline),
        (input.calculations, Blocker::Calculations),
    ];
    if let Some((_, blocker)) = checks.into_iter().find(|(blocked, _)| *blocked) {
        return Err(blocker);
    }
    let mut compiler = Compiler {
        properties: input.properties,
        ctx: input.ctx,
        facts: input.facts,
        joins: Vec::new(),
    };
    let filter = compiler.group(&input.config.filter)?;
    let filter_joins = compiler.joins.len();
    let mut sorts = Vec::new();
    for sort in &input.config.sorts {
        let Some(property) = compiler.property(sort.property_id) else {
            continue;
        };
        if let Some(key) = compiler.sort(property)? {
            sorts.push(SqlSort {
                key,
                descending: sort.direction == SortDirection::Desc,
            });
        }
    }
    Ok(SqlPlan {
        joins: compiler.joins,
        filter_joins,
        filter,
        sorts,
    })
}

struct Compiler<'a> {
    properties: &'a [Property],
    ctx: &'a QueryContext,
    facts: &'a Facts,
    joins: Vec<Id>,
}

impl<'a> Compiler<'a> {
    fn property(&self, id: Id) -> Option<&'a Property> {
        self.properties.iter().find(|property| property.id == id)
    }

    /// The value join of `property`, added on first use.
    fn at(&mut self, property: Id) -> usize {
        self.joins
            .iter()
            .position(|id| *id == property)
            .unwrap_or_else(|| {
                self.joins.push(property);
                self.joins.len() - 1
            })
    }

    fn group(&mut self, group: &FilterGroup) -> Result<Cond, Blocker> {
        if group.children.is_empty() {
            return Ok(Cond::Const(true));
        }
        let children = group
            .children
            .iter()
            .map(|child| match child {
                FilterNode::Group(group) => self.group(group),
                FilterNode::Rule(rule) => self.rule(rule),
            })
            .collect::<Result<Vec<_>, _>>()?;
        Ok(match group.op {
            GroupOp::And => Cond::All(children),
            GroupOp::Or => Cond::Any(children),
        })
    }

    /// `matches_rule` of the memory engine as a condition.
    fn rule(&mut self, rule: &FilterRule) -> Result<Cond, Blocker> {
        use FilterOperator as Op;
        let Some(property) = self.property(rule.property_id) else {
            return Ok(Cond::Const(true));
        };
        let blocked = |reason| Blocker::Filter {
            property: property.id,
            reason,
        };
        if let Some(reason) = computed(&property.kind) {
            return Err(blocked(reason));
        }
        match rule.operator {
            Op::IsEmpty => return Ok(self.empty(property, true)),
            Op::IsNotEmpty => return Ok(self.empty(property, false)),
            _ => {}
        }
        let value = &rule.value;
        if value.is_null()
            || value.as_str() == Some("")
            || value.as_array().is_some_and(Vec::is_empty)
        {
            return Ok(Cond::Const(true));
        }
        Ok(match class_of(&property.kind) {
            Class::Text => {
                let Some(needle) = value.as_str() else {
                    return Ok(Cond::Const(true));
                };
                let op = match rule.operator {
                    Op::Equals => TextOp::Equals,
                    Op::NotEquals => TextOp::NotEquals,
                    Op::Contains => TextOp::Contains,
                    Op::NotContains => TextOp::NotContains,
                    Op::StartsWith => TextOp::StartsWith,
                    Op::EndsWith => TextOp::EndsWith,
                    _ => return Ok(Cond::Const(true)),
                };
                // SQLite's `lower` only folds ASCII, and the stored text replaces a NUL: an
                // ASCII needle without NUL matches as `to_lowercase` does.
                if !needle.is_ascii() || needle.contains('\0') {
                    return Err(blocked("a text rule with a non-ASCII value"));
                }
                let of = match property.kind {
                    PropertyKind::Title => TextOf::Title,
                    _ => TextOf::Value(self.at(property.id)),
                };
                Cond::Text {
                    of,
                    op,
                    needle: needle.to_ascii_lowercase(),
                }
            }
            Class::Number => {
                let Some(target) = value.as_f64() else {
                    return Ok(Cond::Const(true));
                };
                let op = match rule.operator {
                    Op::Eq => NumberOp::Eq,
                    Op::Ne => NumberOp::Ne,
                    Op::Gt => NumberOp::Gt,
                    Op::Lt => NumberOp::Lt,
                    Op::Ge => NumberOp::Ge,
                    Op::Le => NumberOp::Le,
                    _ => NumberOp::Present,
                };
                Cond::Number {
                    at: self.at(property.id),
                    op,
                    target,
                }
            }
            Class::Choice => {
                let ids = id_list(value, self.ctx);
                let default_hits =
                    status_default(&property.kind).is_some_and(|default| ids.contains(&default));
                Cond::Choice {
                    at: self.at(property.id),
                    ids,
                    default_hits,
                    negate: rule.operator == Op::IsNot,
                }
            }
            Class::Many => {
                let ids = id_list(value, self.ctx);
                let negate = matches!(rule.operator, Op::NotContains | Op::IsNot);
                match property.kind {
                    PropertyKind::CreatedBy => Cond::Author {
                        column: PageColumn::Creator,
                        ids,
                        negate,
                    },
                    PropertyKind::LastEditedBy => Cond::Author {
                        column: PageColumn::Editor,
                        ids,
                        negate,
                    },
                    _ => Cond::Items {
                        property: property.id,
                        ids,
                        negate,
                    },
                }
            }
            Class::Checkbox => match value.as_bool() {
                Some(ticked) => Cond::KeyNull {
                    at: self.at(property.id),
                    column: KeyColumn::Num,
                    empty: !ticked,
                },
                None => Cond::Const(true),
            },
            Class::Date => {
                let Some(target) = value.as_str().and_then(|text| rule_day(text, self.ctx)) else {
                    return Ok(Cond::Const(true));
                };
                let op = match rule.operator {
                    Op::Is => DateOp::Is,
                    Op::Before => DateOp::Before,
                    Op::After => DateOp::After,
                    Op::OnOrBefore => DateOp::OnOrBefore,
                    Op::OnOrAfter => DateOp::OnOrAfter,
                    _ => DateOp::Present,
                };
                let day = day_bounds(target, &self.ctx.time_zone)
                    .ok_or_else(|| blocked("the local date steps back across the rule's day"))?;
                let of = match property.kind {
                    PropertyKind::CreatedTime => DateOf::Page(PageColumn::CreatedAt),
                    PropertyKind::LastEditedTime => DateOf::Page(PageColumn::UpdatedAt),
                    _ => DateOf::Value(self.at(property.id)),
                };
                Cond::Date { of, op, day }
            }
            Class::Inert => Cond::Const(true),
            Class::Pages => return Err(blocked("relation titles depend on the reader")),
        })
    }

    /// `is_empty` (`empty`) or `is_not_empty`: whether the row has no value.
    fn empty(&mut self, property: &Property, empty: bool) -> Cond {
        let key = |column| (column, empty);
        let (column, empty) = match &property.kind {
            PropertyKind::Title => return Cond::TitleEmpty(empty),
            PropertyKind::Status(_) if status_default(&property.kind).is_some() => {
                return Cond::Const(!empty);
            }
            PropertyKind::CreatedTime
            | PropertyKind::CreatedBy
            | PropertyKind::LastEditedTime
            | PropertyKind::LastEditedBy => return Cond::Const(!empty),
            PropertyKind::Button(_)
            | PropertyKind::Relation(_)
            | PropertyKind::Rollup(_)
            | PropertyKind::Formula(_) => return Cond::Const(empty),
            PropertyKind::MultiSelect(_) | PropertyKind::Person | PropertyKind::Files => {
                return Cond::ItemsEmpty {
                    property: property.id,
                    empty,
                };
            }
            PropertyKind::Number(_) | PropertyKind::UniqueId(_) | PropertyKind::Checkbox => {
                key(KeyColumn::Num)
            }
            PropertyKind::Date(_) => key(KeyColumn::Date),
            PropertyKind::Text
            | PropertyKind::Url
            | PropertyKind::Email
            | PropertyKind::Phone
            | PropertyKind::Select(_)
            | PropertyKind::Status(_) => key(KeyColumn::Text),
        };
        Cond::KeyNull {
            at: self.at(property.id),
            column,
            empty,
        }
    }

    /// `sort_key` of the memory engine as an SQL key; `None` for a property every row has no
    /// key for (relations, buttons), which leaves the order as it is.
    fn sort(&mut self, property: &Property) -> Result<Option<SortKey>, Blocker> {
        let blocked = |reason| Blocker::Sort {
            property: property.id,
            reason,
        };
        if let Some(reason) = computed(&property.kind) {
            return match property.kind {
                PropertyKind::Relation(_) => Ok(None),
                _ => Err(blocked(reason)),
            };
        }
        let id = property.id;
        Ok(Some(match &property.kind {
            PropertyKind::Title => return Err(blocked("titles have no sort key")),
            PropertyKind::Text | PropertyKind::Url | PropertyKind::Email | PropertyKind::Phone => {
                if self.facts.lossy_text.contains(&id) {
                    return Err(blocked(
                        "a key cut at 200 characters or a digit run over 20 digits",
                    ));
                }
                SortKey::Text(self.at(id))
            }
            PropertyKind::Number(_) | PropertyKind::UniqueId(_) => SortKey::Number(self.at(id)),
            PropertyKind::Checkbox => SortKey::Ticked(self.at(id)),
            PropertyKind::Select(_) | PropertyKind::Status(_) => {
                let options: Vec<String> = property
                    .kind
                    .options()
                    .into_iter()
                    .map(|(option, _)| option.to_owned())
                    .collect();
                let default = status_default(&property.kind)
                    .and_then(|default| options.iter().position(|id| *id == default));
                SortKey::Choice {
                    at: self.at(id),
                    options,
                    default,
                }
            }
            PropertyKind::MultiSelect(_) => SortKey::Options {
                property: id,
                options: property
                    .kind
                    .options()
                    .into_iter()
                    .map(|(option, _)| option.to_owned())
                    .collect(),
            },
            PropertyKind::Person => SortKey::People {
                property: id,
                names: self.names().ok_or_else(|| blocked("member names"))?,
            },
            PropertyKind::CreatedBy | PropertyKind::LastEditedBy => SortKey::Author {
                column: if property.kind == PropertyKind::CreatedBy {
                    PageColumn::Creator
                } else {
                    PageColumn::Editor
                },
                names: self.names().ok_or_else(|| blocked("member names"))?,
            },
            PropertyKind::Date(_) => {
                let (base, shifts) =
                    day_shifts(self.facts.date_spans.get(&id).copied(), &self.ctx.time_zone)
                        .ok_or_else(|| {
                            blocked("too many offset changes in the span of the dates")
                        })?;
                SortKey::Date {
                    at: self.at(id),
                    base,
                    shifts,
                }
            }
            PropertyKind::CreatedTime => SortKey::Moment(PageColumn::CreatedAt),
            PropertyKind::LastEditedTime => SortKey::Moment(PageColumn::UpdatedAt),
            PropertyKind::Files => SortKey::FileCount(id),
            PropertyKind::Button(_)
            | PropertyKind::Relation(_)
            | PropertyKind::Rollup(_)
            | PropertyKind::Formula(_) => return Ok(None),
        }))
    }

    /// The text key of each member with a name, by user id; `None` when a name's key does not
    /// order as `compare_text` or there are too many members to bind.
    fn names(&self) -> Option<Vec<(String, String)>> {
        let named: Vec<(&Id, &String)> = self
            .ctx
            .members
            .iter()
            .filter(|(_, name)| !name.is_empty())
            .collect();
        if named.len() > MAX_SORT_MEMBERS {
            return None;
        }
        let mut names = named
            .into_iter()
            .map(|(id, name)| Some((id.to_string(), exact_text_key(name)?)))
            .collect::<Option<Vec<_>>>()?;
        names.sort();
        Some(names)
    }
}

/// Why a computed property has no SQL form yet (step 8 stores formulas and rollups).
const fn computed(kind: &PropertyKind) -> Option<&'static str> {
    match kind {
        PropertyKind::Formula(_) => Some("formulas are not stored"),
        PropertyKind::Rollup(_) => Some("rollups are not stored"),
        PropertyKind::Relation(_) => Some("relation titles depend on the reader"),
        _ => None,
    }
}

/// The option a status without a value reads as: its first `todo` option.
fn status_default(kind: &PropertyKind) -> Option<String> {
    match kind {
        PropertyKind::Status(options) => options
            .iter()
            .find(|option| option.group == StatusGroup::Todo)
            .map(|option| option.id.clone()),
        _ => None,
    }
}

/// Every option position fits three digits.
const _: () = assert!(MAX_OPTIONS <= 1_000);
/// A stored text key of this length may have been cut.
pub(super) const LOSSY_TEXT_CHARS: usize = TEXT_KEY_CHARS;

fn utc_midnight(day: Date) -> Option<i64> {
    day.to_zoned(TimeZone::UTC)
        .ok()
        .map(|zoned| zoned.timestamp().as_millisecond())
}

/// The first instant of the local day `day`, as the memory engine counts a day (jiff picks the
/// end of a gap and the first of two folded times); `None` when the zone's clock steps back
/// across a midnight near it, so that the instants of one local day are not one interval.
fn day_start(day: Date, time_zone: &TimeZone) -> Option<i64> {
    let start = day.to_zoned(time_zone.clone()).ok()?.timestamp();
    let near = SignedDuration::from_hours(50);
    let from = start.checked_sub(near).ok()?;
    let until = start.checked_add(near).ok()?;
    let date = |at: Timestamp| at.to_zoned(time_zone.clone()).date();
    for transition in time_zone.following(from) {
        let at = transition.timestamp();
        if at > until {
            break;
        }
        let before = at.checked_sub(SignedDuration::from_secs(1)).ok()?;
        if date(at) < date(before) {
            return None;
        }
    }
    Some(start.as_millisecond())
}

/// The key bounds of the local day `day`; `None` where a day of the zone is not one interval.
pub(super) fn day_bounds(day: Date, time_zone: &TimeZone) -> Option<DayBounds> {
    let next = day.checked_add(1.day()).ok()?;
    Some(DayBounds {
        day: (utc_midnight(day)?, utc_midnight(next)?),
        time: (day_start(day, time_zone)?, day_start(next, time_zone)?),
    })
}

/// How far a day value's local midnight is from its UTC midnight, over the days of `span`
/// (`date_key` of the stored values): the shift of the first day, and each later day where it
/// changes with its new shift. `None` when it changes more than [`MAX_OFFSET_CHANGES`] times.
fn day_shifts(span: Option<(i64, i64)>, time_zone: &TimeZone) -> Option<(i64, Vec<(i64, i64)>)> {
    let Some((low, high)) = span else {
        return Some((0, Vec::new()));
    };
    let day_of = |millis: i64| {
        Timestamp::from_millisecond(millis)
            .ok()
            .map(|at| at.to_zoned(TimeZone::UTC).date())
    };
    let (first, last) = (day_of(low)?, day_of(high)?);
    let shift = |day: Date| -> Option<i64> {
        let local = day
            .to_zoned(time_zone.clone())
            .ok()?
            .timestamp()
            .as_millisecond();
        Some(local - utc_midnight(day)?)
    };
    let base = shift(first)?;
    let mut changes: Vec<(i64, i64)> = Vec::new();
    let from = first
        .to_zoned(TimeZone::UTC)
        .ok()?
        .timestamp()
        .checked_sub(SignedDuration::from_hours(72))
        .ok()?;
    let until = last
        .to_zoned(TimeZone::UTC)
        .ok()?
        .timestamp()
        .checked_add(SignedDuration::from_hours(72))
        .ok()?;
    for transition in time_zone.following(from) {
        let at = transition.timestamp();
        if at > until {
            break;
        }
        let local = at.to_zoned(time_zone.clone()).date();
        for offset in -1..=2 {
            let Ok(day) = local.checked_add(offset.days()) else {
                continue;
            };
            if day <= first || day > last {
                continue;
            }
            let previous = day.checked_sub(1.day()).ok()?;
            let (now, before) = (shift(day)?, shift(previous)?);
            let start = utc_midnight(day)?;
            if now != before && !changes.iter().any(|(at, _)| *at == start) {
                changes.push((start, now));
            }
        }
        if changes.len() > MAX_OFFSET_CHANGES {
            return None;
        }
    }
    changes.sort_unstable();
    Some((base, changes))
}

#[cfg(test)]
mod tests {
    use std::str::FromStr;

    use super::*;

    fn zone(name: &str) -> TimeZone {
        TimeZone::get(name).unwrap()
    }

    fn day(text: &str) -> Date {
        Date::from_str(text).unwrap()
    }

    fn millis(text: &str) -> i64 {
        Timestamp::from_str(text).unwrap().as_millisecond()
    }

    #[test]
    fn a_local_day_is_bounded_by_its_first_instants() {
        let bounds = day_bounds(day("2026-10-25"), &zone("Europe/Budapest")).unwrap();
        assert_eq!(
            bounds,
            DayBounds {
                day: (
                    millis("2026-10-25T00:00:00Z"),
                    millis("2026-10-26T00:00:00Z")
                ),
                time: (
                    millis("2026-10-24T22:00:00Z"),
                    millis("2026-10-25T23:00:00Z")
                ),
            },
            "the day the clock falls back lasts 25 hours"
        );
    }

    #[test]
    fn a_midnight_in_a_gap_starts_the_day_at_the_end_of_the_gap() {
        // Santiago springs forward at 00:00 → 01:00 (2026-09-06).
        let bounds = day_bounds(day("2026-09-06"), &zone("America/Santiago")).unwrap();
        assert_eq!(bounds.time.0, millis("2026-09-06T04:00:00Z"));
    }

    #[test]
    fn day_shifts_follow_the_offset_of_each_local_midnight() {
        let budapest = zone("Europe/Budapest");
        let span = (
            millis("2026-03-01T00:00:00Z"),
            millis("2026-12-01T00:00:00Z"),
        );
        let (base, shifts) = day_shifts(Some(span), &budapest).unwrap();
        assert_eq!(base, -3_600_000, "CET midnight is 23:00 UTC");
        assert_eq!(
            shifts,
            vec![
                (millis("2026-03-30T00:00:00Z"), -7_200_000),
                (millis("2026-10-26T00:00:00Z"), -3_600_000),
            ]
        );
        assert_eq!(day_shifts(Some(span), &TimeZone::UTC).unwrap(), (0, vec![]));
    }
}
