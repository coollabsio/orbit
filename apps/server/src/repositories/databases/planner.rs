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

use super::calculate::{Tally, tally};
use super::cells::{TEXT_KEY_CHARS, exact_text_key};
use super::computed_deps::Form;
use super::query::{Class, QueryContext, Search, class_of, id_list, rule_day};
use super::window::{Placement, Window};
use super::{
    BoardPick, Calculation, DateConfig, FilterGroup, FilterNode, FilterOperator, FilterRule,
    GroupOp, MAX_OPTIONS, NumberConfig, Property, PropertyKind, SortDirection, StatusGroup,
    ViewConfig,
};

/// Date sorts bind one offset per change of the local midnight's UTC offset inside the span of
/// the stored dates; more than this and the memory engine sorts.
const MAX_OFFSET_CHANGES: usize = 64;
/// Members whose names a person sort binds.
const MAX_SORT_MEMBERS: usize = 500;

/// What a request asks besides its filter and sorts.
pub(super) struct PlanInput<'a> {
    pub config: &'a ViewConfig,
    /// The database's properties, a stored formula or rollup as its [`stand_ins`] kind.
    pub properties: &'a [Property],
    /// The formulas and rollups whose stored values are usable (`computed_store::usable`).
    pub stored: &'a HashMap<Id, Form>,
    pub ctx: &'a QueryContext,
    /// Every stored value of the database has keys of the current version.
    pub keys_ready: bool,
    pub facts: &'a Facts,
    pub search: Option<&'a Search<'a>>,
    /// A board: the property of its columns, and of its lanes.
    pub board: Option<(&'a Property, Option<&'a Property>)>,
    /// One column of the board (`key`), and one lane of it (`lane`), checked against `board`.
    pub pick: Option<&'a BoardPick>,
    /// A calendar or timeline `range` or `undated`.
    pub window: Option<(Placement<'a>, Window)>,
    /// A timeline, whose first page returns its bounds.
    pub timeline: Option<Placement<'a>>,
    /// The footer calculations whose property fits them.
    pub calculations: &'a [(&'a Property, Calculation)],
}

/// What the stored keys of a sorted property hold, read before planning.
#[derive(Debug, Default)]
pub(super) struct Facts {
    /// Text properties (and the title) with a key that was cut at 200 characters or holds a
    /// digit run of more than 20 digits: their key order is not `compare_text`.
    pub lossy_text: HashSet<Id>,
    /// Date properties: the smallest and largest `date_key`.
    pub date_spans: HashMap<Id, (i64, i64)>,
}

/// A fact the planner needs about a property.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Fact {
    LossyText,
    /// [`Fact::LossyText`] of the titles (`pages.title_key`).
    LossyTitle,
    /// The span of the start keys.
    DateSpan,
    /// The span of the start and end keys.
    DateEndSpan,
}

/// The facts that the sorts, the footer calculations and the timeline bounds of a request need.
pub(super) fn facts_needed(
    config: &ViewConfig,
    properties: &[Property],
    calculations: &[(&Property, Calculation)],
    timeline: Option<Placement>,
) -> Vec<(Id, Fact)> {
    let mut needed: Vec<(Id, Fact)> = Vec::new();
    let mut need = |property: &Property, fact: Fact| {
        let fact = match (property.kind.clone(), fact) {
            (
                PropertyKind::Text | PropertyKind::Url | PropertyKind::Email | PropertyKind::Phone,
                Fact::LossyText,
            )
            | (PropertyKind::Date(_), Fact::DateSpan | Fact::DateEndSpan) => fact,
            (PropertyKind::Title, Fact::LossyText) => Fact::LossyTitle,
            _ => return,
        };
        match needed.iter_mut().find(|(id, _)| *id == property.id) {
            Some((_, held)) if fact == Fact::DateEndSpan => *held = fact,
            Some(_) => {}
            None => needed.push((property.id, fact)),
        }
    };
    for sort in &config.sorts {
        if let Some(property) = properties.iter().find(|p| p.id == sort.property_id) {
            need(property, Fact::LossyText);
            need(property, Fact::DateSpan);
        }
    }
    for (property, function) in calculations {
        if matches!(
            function,
            Calculation::EarliestDate | Calculation::LatestDate | Calculation::DateRange
        ) {
            need(property, Fact::DateEndSpan);
        }
    }
    if let Some(Placement::Timeline { start, end }) = timeline {
        need(start, Fact::DateEndSpan);
        if let Some(end) = end {
            need(end, Fact::DateEndSpan);
        }
    }
    needed
}

#[derive(Debug)]
pub(super) enum Plan {
    Sql(Box<SqlPlan>),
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
    /// A search of a database of at most `MEMORY_ENGINE_ROWS` rows: the memory engine matches
    /// substrings of every shown column, the SQL engine word prefixes (spec 9.12).
    SmallSearch,
    Search {
        property: Id,
        reason: &'static str,
    },
    Filter {
        property: Id,
        reason: &'static str,
    },
    Sort {
        property: Id,
        reason: &'static str,
    },
    Board {
        property: Id,
        reason: &'static str,
    },
    Window {
        property: Id,
        reason: &'static str,
    },
    Calculation {
        property: Id,
        reason: &'static str,
    },
}

impl Blocker {
    /// The kind of term, its property and why it has no SQL form (`None`: keys, or a small
    /// database's search).
    pub(super) const fn term(&self) -> Option<(&'static str, Id, &'static str)> {
        match *self {
            Self::KeysNotReady | Self::SmallSearch => None,
            Self::Search { property, reason } => Some(("search in", property, reason)),
            Self::Filter { property, reason } => Some(("filter on", property, reason)),
            Self::Sort { property, reason } => Some(("sort by", property, reason)),
            Self::Board { property, reason } => Some(("group by", property, reason)),
            Self::Window { property, reason } => Some(("dates of", property, reason)),
            Self::Calculation { property, reason } => Some(("calculation of", property, reason)),
        }
    }
}

impl fmt::Display for Blocker {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match (self, self.term()) {
            (_, Some((what, property, reason))) => write!(f, "{what} {property}: {reason}"),
            (Self::KeysNotReady, None) => write!(f, "some stored values have no keys yet"),
            (_, None) => write!(f, "a search of a small database"),
        }
    }
}

/// `properties` with each stored formula or rollup of `stored` as the stored kind whose keys
/// read as its values do in the memory engine: a number, a checkbox, a text or a date. A rollup
/// list is a text (its items joined with ", "), and its count functions read its items.
pub(super) fn stand_ins(properties: &[Property], stored: &HashMap<Id, Form>) -> Vec<Property> {
    properties
        .iter()
        .map(|property| match stored.get(&property.id) {
            Some(form) => Property {
                kind: match form {
                    Form::Number => PropertyKind::Number(NumberConfig::default()),
                    Form::Checkbox => PropertyKind::Checkbox,
                    Form::Text | Form::TextList => PropertyKind::Text,
                    Form::Date => PropertyKind::Date(DateConfig::default()),
                },
                ..property.clone()
            },
            None => property.clone(),
        })
        .collect()
}

/// The view query as SQL terms. Value joins `v0, v1, …` follow `joins`; the filter reads only
/// the first `filter_joins` of them.
#[derive(Debug)]
pub(super) struct SqlPlan {
    pub joins: Vec<Id>,
    /// Stored formulas and rollups: their joins and items read `page_computed_values` and
    /// `page_computed_items`.
    pub computed: HashSet<Id>,
    pub filter_joins: usize,
    /// The view's filter: the rows whose timeline bounds the first page returns.
    pub base: Cond,
    /// The filter with the window and the board pick: the rows of the pages, the total and the
    /// footer.
    pub filter: Cond,
    pub sorts: Vec<SqlSort>,
    pub board: Option<SqlBoard>,
    pub calculations: Vec<SqlCalc>,
    pub bounds: Option<SqlBounds>,
}

/// The groups a row of a board is in, as an SQL text (`NULL`: "No <property>").
#[derive(Debug)]
pub(super) enum GroupKey {
    /// The option of a select or status; a status without a value is in `default`.
    Choice { at: usize, default: Option<String> },
    /// One group per item of a multi-select or person value.
    Items(Id),
    /// `"true"` or `"false"`.
    Ticked(usize),
}

#[derive(Debug)]
pub(super) struct SqlBoard {
    pub columns: GroupKey,
    pub lanes: Option<GroupKey>,
}

#[derive(Debug)]
pub(super) struct SqlCalc {
    pub property: Id,
    pub function: Calculation,
    pub term: CalcTerm,
}

/// What a footer calculation reads.
#[derive(Debug)]
pub(super) enum CalcTerm {
    /// The rows that pass the filter.
    Rows,
    /// The rows that also pass this condition.
    Count(Cond),
    /// The items of the values.
    Items(Id),
    Distinct(Distinct),
    /// The numbers in stored row order.
    Numbers(usize),
    /// The earliest start and latest end of the values.
    Dates {
        start: DateKey,
        end: DateKey,
    },
    /// A number or date function on a property whose values are no numbers or dates.
    Nothing,
}

/// The different items `count_unique` counts: equal exactly when their API value is.
#[derive(Debug)]
pub(super) enum Distinct {
    /// The stored text of a text, URL, email or phone value.
    Text(usize),
    /// A key column of a value join.
    Key {
        at: usize,
        column: KeyColumn,
    },
    Title,
    Page(PageColumn),
    Status {
        at: usize,
        default: String,
    },
    Items(Id),
    /// Start, end and kind of a date value.
    Date(usize),
    Nothing,
}

/// A date point of a row as SQL: its epoch ms (a day at its local midnight), and the key and
/// `date_day` flag it is read back from.
#[derive(Debug)]
pub(super) enum DateKey {
    /// The start of a date value.
    Start {
        at: usize,
        shifts: Shifts,
    },
    /// The end of a date value, else its start.
    End {
        at: usize,
        shifts: Shifts,
    },
    Page(PageColumn),
}

/// How far a day's local midnight is from its UTC midnight, from the first day of the span on,
/// and from each later day where it changes.
#[derive(Debug, Default)]
pub(super) struct Shifts {
    pub base: i64,
    pub changes: Vec<(i64, i64)>,
}

/// The first start and the last end of the bars of a timeline.
#[derive(Debug)]
pub(super) struct SqlBounds {
    pub start: DateKey,
    /// The end property's start (`NULL`: the bar ends at its start), or the start's own end.
    pub end: DateKey,
}

/// A filter condition; none of them is ever SQL `NULL`, so `NOT` and `OR` keep the memory
/// engine's two-valued logic.
#[derive(Clone, Debug, PartialEq)]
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
    /// The words of a search term (each a whole word, the last a prefix) are in the row's
    /// `page_search` text of `column`; a term without a letter or digit matches nothing.
    Words {
        column: WordsIn,
        term: String,
    },
    /// The lower-case display text of a shown number, unique id or date contains `needle`.
    Shown {
        at: usize,
        of: Shown,
        needle: String,
    },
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

/// A column of the `page_search` index.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum WordsIn {
    Title,
    /// `pages.property_text`: the row's text, URL, number, option and date values.
    Props,
}

/// The display text of a shown value as `query::search_text` writes it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum Shown {
    /// The JSON number of `value_json` (`3.0` where the memory engine reads `3`).
    Number,
    /// The lower-case prefix with its `-` (empty without a prefix), then the number.
    UniqueId(String),
    /// `start` or `start → end`.
    Date,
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
    /// The end of a date value, else its start.
    ValueEnd(usize),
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
    /// `pages.title_key`; an empty title has none.
    Title,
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
        shifts: Shifts,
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
            Self::Text(_)
            | Self::Title
            | Self::Author { .. }
            | Self::People { .. }
            | Self::Options { .. } => KeyType::Text,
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
        Ok(plan) => Plan::Sql(Box::new(plan)),
        Err(blocker) => Plan::Memory(blocker),
    }
}

fn sql_plan(input: &PlanInput) -> Result<SqlPlan, Blocker> {
    if !input.keys_ready {
        return Err(Blocker::KeysNotReady);
    }
    let mut compiler = Compiler {
        properties: input.properties,
        stored: input.stored,
        ctx: input.ctx,
        facts: input.facts,
        joins: Vec::new(),
    };
    let base = compiler.group(&input.config.filter)?;
    let base = match input.search {
        Some(search) => Cond::All(vec![base, compiler.search(search)?]),
        None => base,
    };
    let mut filter = vec![base.clone()];
    if let Some((placement, window)) = input.window {
        filter.push(compiler.window(placement, window)?);
    }
    if let (Some(pick), Some((columns, lanes))) = (input.pick, input.board) {
        filter.push(compiler.pick(columns, pick.key.as_deref()));
        if let (Some(lane), Some(lanes)) = (&pick.lane, lanes) {
            filter.push(compiler.pick(lanes, lane.as_deref()));
        }
    }
    let filter = match filter.len() {
        1 => base.clone(),
        _ => Cond::All(filter),
    };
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
    // One column of the board has no group counts.
    let board = input
        .board
        .filter(|_| input.pick.is_none())
        .map(|(columns, lanes)| {
            Ok::<_, Blocker>(SqlBoard {
                columns: compiler.group_key(columns)?,
                lanes: lanes.map(|lanes| compiler.group_key(lanes)).transpose()?,
            })
        })
        .transpose()?;
    let calculations = input
        .calculations
        .iter()
        .map(|(property, function)| {
            let property = compiler.property(property.id).unwrap_or(property);
            Ok(SqlCalc {
                property: property.id,
                function: *function,
                term: compiler.calculation(property, *function)?,
            })
        })
        .collect::<Result<_, Blocker>>()?;
    let bounds = match input.timeline {
        Some(placement) => Some(compiler.bounds(placement)?),
        None => None,
    };
    Ok(SqlPlan {
        joins: compiler.joins,
        computed: input.stored.keys().copied().collect(),
        filter_joins,
        base,
        filter,
        sorts,
        board,
        calculations,
        bounds,
    })
}

struct Compiler<'a> {
    properties: &'a [Property],
    stored: &'a HashMap<Id, Form>,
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

    /// The rows a search keeps (spec 9.12): a title with the term's words, a shown text,
    /// number, unique id or date that contains the term and whose row has its words in
    /// `property_text`, or a shown option or member whose name contains the term.
    fn search(&mut self, search: &Search) -> Result<Cond, Blocker> {
        let term = search.term();
        let needle = || term.to_owned();
        let named = |names: Vec<(String, &str)>| -> Vec<String> {
            names
                .into_iter()
                .filter(|(_, name)| name.to_lowercase().contains(term))
                .map(|(id, _)| id)
                .collect()
        };
        let options = |kind: &PropertyKind| {
            named(
                kind.options()
                    .into_iter()
                    .map(|(id, name)| (id.to_owned(), name))
                    .collect(),
            )
        };
        let members = named(
            self.ctx
                .members
                .iter()
                .map(|(id, name)| (id.to_string(), name.as_str()))
                .collect(),
        );
        let mut any = vec![Cond::Words {
            column: WordsIn::Title,
            term: needle(),
        }];
        let mut shown = Vec::new();
        for property in search.properties() {
            let id = property.id;
            let blocked = |reason| Blocker::Search {
                property: id,
                reason,
            };
            let of = match &property.kind {
                PropertyKind::Title | PropertyKind::Button(_) => continue,
                PropertyKind::Text
                | PropertyKind::Url
                | PropertyKind::Email
                | PropertyKind::Phone => {
                    shown.push(Cond::Text {
                        of: TextOf::Value(self.at(id)),
                        op: TextOp::Contains,
                        needle: needle(),
                    });
                    continue;
                }
                PropertyKind::Number(_) => Shown::Number,
                PropertyKind::UniqueId(config) => Shown::UniqueId(
                    config
                        .prefix
                        .as_ref()
                        .map_or_else(String::new, |prefix| format!("{}-", prefix.to_lowercase())),
                ),
                PropertyKind::Date(_) => Shown::Date,
                PropertyKind::Select(_) | PropertyKind::Status(_) => {
                    let ids = options(&property.kind);
                    if !ids.is_empty() {
                        any.push(Cond::Choice {
                            at: self.at(id),
                            default_hits: status_default(&property.kind)
                                .is_some_and(|default| ids.contains(&default)),
                            ids,
                            negate: false,
                        });
                    }
                    continue;
                }
                PropertyKind::MultiSelect(_) | PropertyKind::Person => {
                    let ids = match property.kind {
                        PropertyKind::Person => members.clone(),
                        _ => options(&property.kind),
                    };
                    if !ids.is_empty() {
                        any.push(Cond::Items {
                            property: id,
                            ids,
                            negate: false,
                        });
                    }
                    continue;
                }
                PropertyKind::CreatedBy | PropertyKind::LastEditedBy => {
                    if !members.is_empty() {
                        any.push(Cond::Author {
                            column: if property.kind == PropertyKind::CreatedBy {
                                PageColumn::Creator
                            } else {
                                PageColumn::Editor
                            },
                            ids: members.clone(),
                            negate: false,
                        });
                    }
                    continue;
                }
                PropertyKind::Checkbox => {
                    if "true".contains(term) {
                        any.push(Cond::KeyNull {
                            at: self.at(id),
                            column: KeyColumn::Num,
                            empty: false,
                        });
                    }
                    continue;
                }
                PropertyKind::Relation(_) => {
                    return Err(blocked("relation titles depend on the reader"));
                }
                PropertyKind::Files => return Err(blocked("file names are not indexed")),
                PropertyKind::Formula(_) | PropertyKind::Rollup(_) => {
                    return Err(blocked("computed values are not indexed"));
                }
                PropertyKind::CreatedTime | PropertyKind::LastEditedTime => {
                    return Err(blocked("times are not indexed"));
                }
            };
            shown.push(Cond::Shown {
                at: self.at(id),
                of,
                needle: needle(),
            });
        }
        if !shown.is_empty() {
            any.push(Cond::All(vec![
                Cond::Words {
                    column: WordsIn::Props,
                    term: needle(),
                },
                Cond::Any(shown),
            ]));
        }
        Ok(Cond::Any(any))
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
            PropertyKind::Title
            | PropertyKind::Text
            | PropertyKind::Url
            | PropertyKind::Email
            | PropertyKind::Phone => {
                if self.facts.lossy_text.contains(&id) {
                    return Err(blocked(
                        "a key cut at 200 characters or a digit run over 20 digits",
                    ));
                }
                match property.kind {
                    PropertyKind::Title => SortKey::Title,
                    _ => SortKey::Text(self.at(id)),
                }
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
            PropertyKind::Date(_) => SortKey::Date {
                at: self.at(id),
                shifts: self.shifts(id).ok_or_else(|| blocked(MANY_SHIFTS))?,
            },
            PropertyKind::CreatedTime => SortKey::Moment(PageColumn::CreatedAt),
            PropertyKind::LastEditedTime => SortKey::Moment(PageColumn::UpdatedAt),
            PropertyKind::Files => SortKey::FileCount(id),
            PropertyKind::Button(_)
            | PropertyKind::Relation(_)
            | PropertyKind::Rollup(_)
            | PropertyKind::Formula(_) => return Ok(None),
        }))
    }

    fn shifts(&self, property: Id) -> Option<Shifts> {
        day_shifts(
            self.facts.date_spans.get(&property).copied(),
            &self.ctx.time_zone,
        )
        .map(|(base, changes)| Shifts { base, changes })
    }

    /// The rows in the group `key` of `property` (`group_ids` of the board). A stored value
    /// never names a deleted option (`remove_missing_options`).
    fn pick(&mut self, property: &Property, key: Option<&str>) -> Cond {
        let at = self.at(property.id);
        match (&property.kind, key) {
            (PropertyKind::Checkbox, key) => Cond::KeyNull {
                at,
                column: KeyColumn::Num,
                empty: key != Some("true"),
            },
            (PropertyKind::MultiSelect(_) | PropertyKind::Person, Some(key)) => Cond::Items {
                property: property.id,
                ids: vec![key.to_owned()],
                negate: false,
            },
            (PropertyKind::MultiSelect(_) | PropertyKind::Person, None) => Cond::ItemsEmpty {
                property: property.id,
                empty: true,
            },
            (kind, Some(key)) => Cond::Choice {
                at,
                ids: vec![key.to_owned()],
                default_hits: status_default(kind).as_deref() == Some(key),
                negate: false,
            },
            // A status has no "No <status>" group (`is_group`).
            (_, None) => Cond::KeyNull {
                at,
                column: KeyColumn::Text,
                empty: true,
            },
        }
    }

    fn group_key(&mut self, property: &Property) -> Result<GroupKey, Blocker> {
        Ok(match &property.kind {
            PropertyKind::Select(_) | PropertyKind::Status(_) => GroupKey::Choice {
                at: self.at(property.id),
                default: status_default(&property.kind),
            },
            PropertyKind::MultiSelect(_) | PropertyKind::Person => GroupKey::Items(property.id),
            PropertyKind::Checkbox => GroupKey::Ticked(self.at(property.id)),
            _ => {
                return Err(Blocker::Board {
                    property: property.id,
                    reason: "not a group property",
                });
            }
        })
    }

    /// Where a row's span starts, and where it ends (`Placement::span`): at the end property's
    /// start, at the start's own end, or at the start; an end before the start is the start.
    fn span_of(&mut self, placement: Placement) -> Result<(DateOf, DateOf), Blocker> {
        let (start, end) = match placement {
            Placement::Calendar(property) => (property, None),
            Placement::Timeline { start, end } => (start, end),
        };
        let start_of = self.date_of(start)?;
        let end_of = match (end, start_of) {
            (Some(end), _) => self.date_of(end)?,
            (None, DateOf::Value(at)) => DateOf::ValueEnd(at),
            (None, start_of) => start_of,
        };
        Ok((start_of, end_of))
    }

    fn date_of(&mut self, property: &Property) -> Result<DateOf, Blocker> {
        Ok(match property.kind {
            PropertyKind::Date(_) => DateOf::Value(self.at(property.id)),
            PropertyKind::CreatedTime => DateOf::Page(PageColumn::CreatedAt),
            PropertyKind::LastEditedTime => DateOf::Page(PageColumn::UpdatedAt),
            _ => {
                return Err(Blocker::Window {
                    property: property.id,
                    reason: "not a stored date",
                });
            }
        })
    }

    /// The rows `window` keeps: a span that overlaps its days, or no span. A span ends on the
    /// later of its end day and its start day.
    fn window(&mut self, placement: Placement, window: Window) -> Result<Cond, Blocker> {
        let (start, end) = self.span_of(placement)?;
        let property = match placement {
            Placement::Calendar(property)
            | Placement::Timeline {
                start: property, ..
            } => property.id,
        };
        let days = match window {
            Window::Undated => {
                return Ok(match start {
                    DateOf::Value(at) | DateOf::ValueEnd(at) => Cond::KeyNull {
                        at,
                        column: KeyColumn::Date,
                        empty: true,
                    },
                    DateOf::Page(_) => Cond::Const(false),
                });
            }
            Window::Days(days) => days,
        };
        let blocked = || Blocker::Window {
            property,
            reason: "the local date steps back across a day of the window",
        };
        let first = day_bounds(days.start, &self.ctx.time_zone).ok_or_else(blocked)?;
        let last = day_bounds(days.end, &self.ctx.time_zone).ok_or_else(blocked)?;
        let on_or_after = |of| Cond::Date {
            of,
            op: DateOp::OnOrAfter,
            day: first,
        };
        Ok(Cond::All(vec![
            Cond::Date {
                of: start,
                op: DateOp::OnOrBefore,
                day: last,
            },
            Cond::Any(vec![on_or_after(end), on_or_after(start)]),
        ]))
    }

    fn date_key(&mut self, of: DateOf, property: Id) -> Result<DateKey, Blocker> {
        let shifts = self.shifts(property).ok_or(Blocker::Window {
            property,
            reason: MANY_SHIFTS,
        });
        Ok(match of {
            DateOf::Value(at) => DateKey::Start {
                at,
                shifts: shifts?,
            },
            DateOf::ValueEnd(at) => DateKey::End {
                at,
                shifts: shifts?,
            },
            DateOf::Page(column) => DateKey::Page(column),
        })
    }

    /// The first start and the last end of the bars, which turn into local days in Rust: the
    /// local date must not step back anywhere in the span of the dates.
    fn bounds(&mut self, placement: Placement) -> Result<SqlBounds, Blocker> {
        let (start, end) = match placement {
            Placement::Calendar(property) => (property, None),
            Placement::Timeline { start, end } => (start, end),
        };
        let (start_of, end_of) = self.span_of(placement)?;
        for property in [Some(start), end].into_iter().flatten() {
            // A page time is set by the server, after 1970 and before now.
            let span = match property.kind {
                PropertyKind::Date(_) => self.facts.date_spans.get(&property.id).copied(),
                _ => Some((0, self.ctx.now.as_millisecond())),
            };
            if !local_dates_ascend(span, &self.ctx.time_zone) {
                return Err(Blocker::Window {
                    property: property.id,
                    reason: "the local date steps back in the span of the dates",
                });
            }
        }
        let end_property = end.unwrap_or(start).id;
        Ok(SqlBounds {
            start: self.date_key(start_of, start.id)?,
            end: self.date_key(end_of, end_property)?,
        })
    }

    /// The SQL form of `function` over `property`, as `calculation_result` reads it.
    fn calculation(
        &mut self,
        property: &Property,
        function: Calculation,
    ) -> Result<CalcTerm, Blocker> {
        if let Some(reason) = computed(&property.kind) {
            return Err(Blocker::Calculation {
                property: property.id,
                reason,
            });
        }
        let id = property.id;
        let many = matches!(
            property.kind,
            PropertyKind::MultiSelect(_) | PropertyKind::Person
        );
        let key = |at, column| Distinct::Key { at, column };
        let list = self.stored.get(&id) == Some(&Form::TextList);
        Ok(match tally(function) {
            Some(Tally::Rows) => CalcTerm::Rows,
            Some(Tally::Values) if list => CalcTerm::Items(id),
            Some(Tally::Unique) if list => CalcTerm::Distinct(Distinct::Items(id)),
            Some(Tally::Values) if many => CalcTerm::Items(id),
            Some(Tally::Filled | Tally::Values) => CalcTerm::Count(self.empty(property, false)),
            Some(Tally::Unique) => CalcTerm::Distinct(match &property.kind {
                PropertyKind::Title => Distinct::Title,
                PropertyKind::Text
                | PropertyKind::Url
                | PropertyKind::Email
                | PropertyKind::Phone => Distinct::Text(self.at(id)),
                PropertyKind::Files => {
                    return Err(Blocker::Calculation {
                        property: id,
                        reason: "files are unique by their whole list",
                    });
                }
                PropertyKind::Number(_) | PropertyKind::UniqueId(_) | PropertyKind::Checkbox => {
                    key(self.at(id), KeyColumn::Num)
                }
                PropertyKind::Status(_) if let Some(default) = status_default(&property.kind) => {
                    Distinct::Status {
                        at: self.at(id),
                        default,
                    }
                }
                PropertyKind::Select(_) | PropertyKind::Status(_) => {
                    key(self.at(id), KeyColumn::Text)
                }
                PropertyKind::MultiSelect(_) | PropertyKind::Person => Distinct::Items(id),
                PropertyKind::Date(_) => Distinct::Date(self.at(id)),
                PropertyKind::CreatedTime => Distinct::Page(PageColumn::CreatedAt),
                PropertyKind::LastEditedTime => Distinct::Page(PageColumn::UpdatedAt),
                PropertyKind::CreatedBy => Distinct::Page(PageColumn::Creator),
                PropertyKind::LastEditedBy => Distinct::Page(PageColumn::Editor),
                PropertyKind::Button(_)
                | PropertyKind::Relation(_)
                | PropertyKind::Rollup(_)
                | PropertyKind::Formula(_) => Distinct::Nothing,
            }),
            None if matches!(
                function,
                Calculation::EarliestDate | Calculation::LatestDate | Calculation::DateRange
            ) =>
            {
                match property.kind {
                    PropertyKind::Date(_) => {
                        let at = self.at(id);
                        let blocked = || Blocker::Calculation {
                            property: id,
                            reason: MANY_SHIFTS,
                        };
                        CalcTerm::Dates {
                            start: DateKey::Start {
                                at,
                                shifts: self.shifts(id).ok_or_else(blocked)?,
                            },
                            end: DateKey::End {
                                at,
                                shifts: self.shifts(id).ok_or_else(blocked)?,
                            },
                        }
                    }
                    PropertyKind::CreatedTime => CalcTerm::Dates {
                        start: DateKey::Page(PageColumn::CreatedAt),
                        end: DateKey::Page(PageColumn::CreatedAt),
                    },
                    PropertyKind::LastEditedTime => CalcTerm::Dates {
                        start: DateKey::Page(PageColumn::UpdatedAt),
                        end: DateKey::Page(PageColumn::UpdatedAt),
                    },
                    _ => CalcTerm::Nothing,
                }
            }
            None => match property.kind {
                PropertyKind::Number(_) | PropertyKind::UniqueId(_) => {
                    CalcTerm::Numbers(self.at(id))
                }
                _ => CalcTerm::Nothing,
            },
        })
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

pub(super) const UNSTORED_FORMULA: &str = "a formula without usable stored values";
pub(super) const UNSTORED_ROLLUP: &str = "a rollup without usable stored values";

/// Why a computed property has no SQL form: a formula or rollup that is not in
/// [`PlanInput::stored`] (it reaches the compiler as its [`stand_ins`] kind when it is).
const fn computed(kind: &PropertyKind) -> Option<&'static str> {
    match kind {
        PropertyKind::Formula(_) => Some(UNSTORED_FORMULA),
        PropertyKind::Rollup(_) => Some(UNSTORED_ROLLUP),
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

const MANY_SHIFTS: &str = "too many offset changes in the span of the dates";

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

/// Whether the zone's local date never steps back (a clock set back across a midnight) within
/// `span` (epoch ms).
fn local_dates_ascend(span: Option<(i64, i64)>, time_zone: &TimeZone) -> bool {
    let Some((low, high)) = span else {
        return true;
    };
    let near = SignedDuration::from_hours(50);
    let (Ok(from), Ok(until)) = (
        Timestamp::from_millisecond(low).and_then(|at| at.checked_sub(near)),
        Timestamp::from_millisecond(high).and_then(|at| at.checked_add(near)),
    ) else {
        return false;
    };
    let date = |at: Timestamp| at.to_zoned(time_zone.clone()).date();
    for transition in time_zone.following(from) {
        let at = transition.timestamp();
        if at > until {
            return true;
        }
        match at.checked_sub(SignedDuration::from_secs(1)) {
            Ok(before) if date(at) >= date(before) => {}
            _ => return false,
        }
    }
    true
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
