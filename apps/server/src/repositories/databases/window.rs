//! The window of a calendar or a timeline (spec 2026-11-24 "database rows at scale", 4.4): the
//! local days a row covers, as `rowSpan` of `calendar.ts` and `barOf` of `timeline.ts`.

use jiff::civil::Date;
use jiff::tz::TimeZone;
use orbit_platform::Id;

use super::query::{Cell, cell_of};
use super::{DatabaseRow, Property, ViewConfig, ViewType};

/// Local days, both included.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) struct DaySpan {
    pub start: Date,
    pub end: Date,
}

impl DaySpan {
    fn overlaps(self, other: Self) -> bool {
        self.start <= other.end && self.end >= other.start
    }
}

/// What a request keeps of a calendar or a timeline.
#[derive(Clone, Copy, Debug)]
pub(super) enum Window {
    /// The rows that cover a day of the span.
    Days(DaySpan),
    /// The rows the view cannot place.
    Undated,
}

/// The properties that place the rows of a calendar or a timeline.
#[derive(Clone, Copy)]
pub(super) enum Placement<'a> {
    Calendar(&'a Property),
    /// From the start property's start to the end property's date, or to the start property's
    /// own end when there is no end property.
    Timeline {
        start: &'a Property,
        end: Option<&'a Property>,
    },
}

impl<'a> Placement<'a> {
    /// The placement of a repaired config; `None` for another view type, or a calendar or a
    /// timeline without a date property.
    pub(super) fn of(
        view_type: ViewType,
        config: &ViewConfig,
        properties: &'a [Property],
    ) -> Option<Self> {
        let property = |id: Option<Id>| properties.iter().find(|property| Some(property.id) == id);
        match view_type {
            ViewType::Calendar => property(config.date_property_id).map(Self::Calendar),
            ViewType::Timeline => property(config.start_property_id).map(|start| Self::Timeline {
                start,
                end: property(config.end_property_id),
            }),
            _ => None,
        }
    }

    /// The property ids, for a cursor's hash.
    pub(super) fn key(self) -> (Id, Option<Id>) {
        match self {
            Self::Calendar(property) => (property.id, None),
            Self::Timeline { start, end } => (start.id, end.map(|end| end.id)),
        }
    }

    /// The local days `row` covers in `time_zone`; an end before the start is the start. `None`:
    /// the row has no date (a timeline: no start).
    pub(super) fn span(self, row: &DatabaseRow, time_zone: &TimeZone) -> Option<DaySpan> {
        let (start_property, end_property) = match self {
            Self::Calendar(property) => (property, None),
            Self::Timeline { start, end } => (start, end),
        };
        let Some(Cell::Date(start, own_end)) = cell_of(row, start_property) else {
            return None;
        };
        let end = match end_property {
            None => own_end.unwrap_or(start),
            Some(property) => match cell_of(row, property) {
                Some(Cell::Date(end, _)) => end,
                _ => start,
            },
        };
        let start = start.day(time_zone);
        Some(DaySpan {
            start,
            end: end.day(time_zone).max(start),
        })
    }
}

/// Keeps the rows that `window` asks for.
pub(super) fn window_rows(
    rows: &mut Vec<DatabaseRow>,
    placement: Placement,
    window: Window,
    time_zone: &TimeZone,
) {
    rows.retain(|row| {
        let span = placement.span(row, time_zone);
        match window {
            Window::Days(days) => span.is_some_and(|span| span.overlaps(days)),
            Window::Undated => span.is_none(),
        }
    });
}

/// The first start day and the last end day of the rows that have a span: what `timelineRange`
/// of `timeline.ts` reads of its bars.
pub(super) fn bounds(
    rows: &[DatabaseRow],
    placement: Placement,
    time_zone: &TimeZone,
) -> Option<DaySpan> {
    rows.iter()
        .filter_map(|row| placement.span(row, time_zone))
        .reduce(|bounds, span| DaySpan {
            start: bounds.start.min(span.start),
            end: bounds.end.max(span.end),
        })
}
