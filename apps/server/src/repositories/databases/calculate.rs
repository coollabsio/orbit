//! Footer calculations (spec P2 4.3), as `calculationResult` of `@orbit/database`
//! (`calculate.ts`): the server returns the number, and the client formats it.

use std::cmp::Ordering;
use std::collections::HashSet;

use jiff::tz::TimeZone;
use serde::Serialize;
use utoipa::ToSchema;

use super::query::{Cell, Point, cell_of};
use super::{Calculation, DatabaseRow, Property};

/// A footer result before formatting.
#[derive(Clone, Debug, PartialEq, Serialize, ToSchema)]
#[schema(as = DatabaseCalculationResult)]
pub struct CalculationResult {
    /// The count, the percentage (one decimal), the number, the epoch ms of the earliest or
    /// latest date (a day counts from its local midnight), or the span of a date range in ms;
    /// `null` when there is none (the average of no values).
    #[schema(required = true)]
    pub raw: Option<f64>,
    /// Earliest and latest date: the point `raw` comes from, a day (`2026-11-05`) or a UTC time
    /// to the second (`2026-11-05T10:00:00Z`).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub date: Option<String>,
    /// Date range: no value has a time, so the span counts whole days.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub days_only: Option<bool>,
}

impl CalculationResult {
    const fn raw(raw: Option<f64>) -> Self {
        Self {
            raw,
            date: None,
            days_only: None,
        }
    }

    #[allow(clippy::cast_precision_loss, reason = "row counts stay far below 2^53")]
    const fn count(count: usize) -> Self {
        Self::raw(Some(count as f64))
    }
}

/// The number a count or percent function reads besides the row count.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Tally {
    /// Only the row count.
    Rows,
    /// The rows with a value.
    Filled,
    /// The items of the values (`count_values`).
    Values,
    /// The different items (`count_unique`).
    Unique,
}

/// What a count or percent function reads; `None` for a number or date function.
pub(super) const fn tally(function: Calculation) -> Option<Tally> {
    use Calculation as C;
    match function {
        C::CountAll => Some(Tally::Rows),
        C::CountValues => Some(Tally::Values),
        C::CountUnique => Some(Tally::Unique),
        C::CountEmpty
        | C::Unchecked
        | C::CountNotEmpty
        | C::Checked
        | C::PercentEmpty
        | C::PercentUnchecked
        | C::PercentNotEmpty
        | C::PercentChecked => Some(Tally::Filled),
        C::Sum
        | C::Average
        | C::Median
        | C::Min
        | C::Max
        | C::Range
        | C::EarliestDate
        | C::LatestDate
        | C::DateRange => None,
    }
}

/// A count or percent function over `rows` rows, of which `count` is what [`tally`] asks for.
pub(super) fn counted(function: Calculation, rows: usize, count: usize) -> CalculationResult {
    use Calculation as C;
    match function {
        C::CountEmpty | C::Unchecked => CalculationResult::count(rows - count),
        C::PercentEmpty | C::PercentUnchecked => {
            CalculationResult::raw(Some(percent(rows - count, rows)))
        }
        C::PercentNotEmpty | C::PercentChecked => {
            CalculationResult::raw(Some(percent(count, rows)))
        }
        C::CountAll => CalculationResult::count(rows),
        _ => CalculationResult::count(count),
    }
}

/// A number function over `numbers`, in stored row order.
pub(super) fn numeric_result(function: Calculation, numbers: Vec<f64>) -> CalculationResult {
    CalculationResult::raw(numeric(function, numbers))
}

/// `function` over `rows` for `property`. Empty follows the filter's rule (a status without a
/// value counts as its default option); a multi-select, person, relation or rollup list counts
/// each item.
pub(super) fn calculation_result(
    rows: &[DatabaseRow],
    property: &Property,
    function: Calculation,
    time_zone: &TimeZone,
) -> CalculationResult {
    let filled: Vec<Cell> = rows
        .iter()
        .filter_map(|row| cell_of(row, property))
        .collect();
    match tally(function) {
        Some(Tally::Rows) => counted(function, rows.len(), rows.len()),
        Some(Tally::Filled) => counted(function, rows.len(), filled.len()),
        Some(Tally::Values) => counted(
            function,
            rows.len(),
            filled.iter().map(|cell| items(cell).len()).sum(),
        ),
        Some(Tally::Unique) => counted(
            function,
            rows.len(),
            filled.iter().flat_map(items).collect::<HashSet<_>>().len(),
        ),
        None if matches!(
            function,
            Calculation::EarliestDate | Calculation::LatestDate | Calculation::DateRange
        ) =>
        {
            dates(&filled, function, time_zone)
        }
        None => {
            let numbers: Vec<f64> = filled
                .iter()
                .filter_map(|cell| match cell {
                    Cell::Number(number) => Some(*number),
                    _ => None,
                })
                .collect();
            numeric_result(function, numbers)
        }
    }
}

/// What `count_values` and `count_unique` count: each item of a list (options, people, pages,
/// rollup texts), else the value itself. A value's key is equal exactly when the JSON of its API
/// value is (`JSON.stringify(apiValue(cell))` in `calculate.ts`).
fn items(cell: &Cell) -> Vec<String> {
    match cell {
        Cell::Choices(ids) | Cell::Pages(ids) | Cell::List(ids) => ids.clone(),
        Cell::People(ids) => ids.iter().map(ToString::to_string).collect(),
        Cell::Text(text) | Cell::Choice(text) => vec![format!("s{text}")],
        // `JSON.stringify(-0)` is `0`.
        Cell::Number(number) => vec![format!("n{}", number + 0.0)],
        Cell::Checked => vec!["c".to_owned()],
        Cell::Date(start, end) => vec![format!(
            "d{}/{}",
            start.text(),
            end.map(Point::text).unwrap_or_default()
        )],
        Cell::Files(files) => vec![format!(
            "f{}",
            serde_json::to_string(files).unwrap_or_default()
        )],
    }
}

/// A share in percent with one decimal; 0 of no rows.
#[allow(clippy::cast_precision_loss, reason = "row counts stay far below 2^53")]
fn percent(part: usize, total: usize) -> f64 {
    if total == 0 {
        return 0.0;
    }
    js_round(part as f64 / total as f64 * 1000.0) / 10.0
}

fn numeric(function: Calculation, numbers: Vec<f64>) -> Option<f64> {
    if function == Calculation::Sum {
        return Some(clean(numbers.iter().fold(0.0, |sum, number| sum + number)));
    }
    if numbers.is_empty() {
        return None;
    }
    let mut sorted = numbers;
    sorted.sort_by(|a, b| a.partial_cmp(b).unwrap_or(Ordering::Equal));
    let (first, last) = (sorted[0], sorted[sorted.len() - 1]);
    #[allow(clippy::cast_precision_loss, reason = "row counts stay far below 2^53")]
    let count = sorted.len() as f64;
    Some(match function {
        Calculation::Average => {
            let sum = sorted.iter().fold(0.0, |sum, number| sum + number);
            clean(js_round(sum / count * 10_000.0) / 10_000.0)
        }
        Calculation::Median => {
            let middle = sorted.len() / 2;
            clean(if sorted.len() % 2 == 1 {
                sorted[middle]
            } else {
                (sorted[middle - 1] + sorted[middle]) / 2.0
            })
        }
        Calculation::Min => first,
        Calculation::Max => last,
        _ => clean(last - first),
    })
}

/// The earliest start, the latest end (or start), or the span between them; a day counts from
/// its local midnight in `time_zone`. On equal times the first row's point wins.
fn dates(filled: &[Cell], function: Calculation, time_zone: &TimeZone) -> CalculationResult {
    let spans: Vec<(Point, Point)> = filled
        .iter()
        .filter_map(|cell| match cell {
            Cell::Date(start, end) => Some((*start, end.unwrap_or(*start))),
            _ => None,
        })
        .collect();
    let timed = |point: Point| point.millis(time_zone).map(|millis| (millis, point));
    let earliest = spans
        .iter()
        .filter_map(|(start, _)| timed(*start))
        .reduce(|earliest, start| {
            if start.0 < earliest.0 {
                start
            } else {
                earliest
            }
        });
    let latest = spans
        .iter()
        .filter_map(|(_, end)| timed(*end))
        .reduce(|latest, end| if end.0 > latest.0 { end } else { latest });
    let days_only = spans
        .iter()
        .all(|(start, _)| matches!(start, Point::Day(_)));
    date_result(function, earliest, latest, days_only)
}

/// A date function from the earliest start and the latest end (or start) of the values, each
/// as its epoch ms and point; `days_only`: no start has a time.
pub(super) fn date_result(
    function: Calculation,
    earliest: Option<(i64, Point)>,
    latest: Option<(i64, Point)>,
    days_only: bool,
) -> CalculationResult {
    let (Some(earliest), Some(latest)) = (earliest, latest) else {
        return CalculationResult::raw(None);
    };
    #[allow(clippy::cast_precision_loss, reason = "epoch ms stay far below 2^53")]
    let at = |(millis, point): (i64, Point)| CalculationResult {
        raw: Some(millis as f64),
        date: Some(point.second_text()),
        days_only: None,
    };
    match function {
        Calculation::EarliestDate => at(earliest),
        Calculation::LatestDate => at(latest),
        #[allow(
            clippy::cast_precision_loss,
            reason = "spans in ms stay far below 2^53"
        )]
        _ => CalculationResult {
            raw: Some((latest.0 - earliest.0) as f64),
            date: None,
            days_only: Some(days_only),
        },
    }
}

/// `Math.round`: the nearest integer, a half toward positive infinity.
fn js_round(number: f64) -> f64 {
    let floor = number.floor();
    if number - floor >= 0.5 {
        floor + 1.0
    } else {
        floor
    }
}

/// `Number(number.toPrecision(15))`: drops binary noise (0.1 + 0.2 is 0.3). Rounds the exact
/// decimal value half away from zero, as `toPrecision` does (Rust's formatting rounds a tie to
/// even).
fn clean(number: f64) -> f64 {
    if number == 0.0 || !number.is_finite() {
        return number + 0.0;
    }
    let exact = format!("{:.800e}", number.abs());
    let Some((mantissa, exponent)) = exact.split_once('e') else {
        return number;
    };
    let digits = mantissa.replace('.', "");
    let (Ok(head), Ok(exponent)) = (digits[..15].parse::<u64>(), exponent.parse::<i32>()) else {
        return number;
    };
    let head = head + u64::from(digits.as_bytes()[15] >= b'5');
    let rounded: f64 = format!("{head}e{}", exponent - 14)
        .parse()
        .unwrap_or(number.abs());
    rounded.copysign(number)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn clean_rounds_a_tie_away_from_zero_as_to_precision_does() {
        assert_eq!(clean(0.1 + 0.2), 0.3);
        assert_eq!(clean(1_234_567_890_123_445.0), 1_234_567_890_123_450.0);
        assert_eq!(clean(-1_234_567_890_123_445.0), -1_234_567_890_123_450.0);
        assert_eq!(clean(10.0 / 3.0), 3.333_333_333_333_33);
    }

    #[test]
    fn js_round_takes_a_half_up() {
        assert_eq!(
            [js_round(2.5), js_round(-2.5), js_round(0.49)],
            [3.0, -2.0, 0.0]
        );
    }
}
