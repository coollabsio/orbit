//! Runs the cases that `@orbit/database` also runs (`packages/database/cases/`, spec P3 14.4)
//! against `query_page`, so the two engines cannot drift apart.

use std::collections::{BTreeMap, HashMap};
use std::str::FromStr;

use jiff::Timestamp;
use jiff::tz::TimeZone;
use orbit_platform::{Id, TimestampMillis};
use serde_json::{Value, json};

use super::super::board::{BoardGroup, group_rows, lane_rows};
use super::super::calculate::{CalculationResult, calculation_result};
use super::super::window::{DaySpan, Placement, Window, bounds, window_rows};
use super::super::{
    Calculation, DatabaseRow, FilterGroup, Property, ViewConfig, ViewSort, ViewType,
};
use super::{QueryContext, Search, filter_rows, query_page, sort_page};

pub(in crate::repositories::databases) struct Fixture {
    pub properties: Vec<Property>,
    pub rows: Vec<DatabaseRow>,
    pub ctx: QueryContext,
    pub cases: Vec<Value>,
}

pub(in crate::repositories::databases) fn load(name: &str) -> Fixture {
    let path = format!(
        "{}/../../packages/database/cases/{name}.json",
        env!("CARGO_MANIFEST_DIR")
    );
    let file: Value = serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
    let text = |value: &Value| value.as_str().unwrap().to_owned();
    let id = |value: &Value| Id::from_str(value.as_str().unwrap()).unwrap();
    let millis = |value: &Value| {
        TimestampMillis::from_millis(
            Timestamp::from_str(value.as_str().unwrap())
                .unwrap()
                .as_millisecond(),
        )
    };
    let properties = file["properties"]
        .as_array()
        .unwrap()
        .iter()
        .map(|property| {
            Property::from_stored(
                property["id"].as_str().unwrap(),
                text(&property["name"]),
                property["type"].as_str().unwrap(),
                &property["config"].to_string(),
                property["position"].as_i64().unwrap(),
            )
            .unwrap_or_else(|_| panic!("property {property}"))
        })
        .collect();
    let rows = file["rows"]
        .as_array()
        .unwrap()
        .iter()
        .map(|row| DatabaseRow {
            id: id(&row["id"]),
            title: text(&row["title"]),
            icon: row["icon"].as_str().map(str::to_owned),
            position: row["position"].as_i64().unwrap(),
            version: row["version"].as_u64().unwrap(),
            created_at: millis(&row["created_at"]),
            created_by: id(&row["created_by"]),
            updated_at: millis(&row["updated_at"]),
            updated_by: id(&row["updated_by"]),
            has_content: row["has_content"].as_bool().unwrap(),
            values: serde_json::from_value(row["values"].clone()).unwrap(),
            hidden_links: BTreeMap::new(),
            preview: None,
        })
        .collect();
    let ctx = &file["ctx"];
    let ctx = QueryContext {
        user_id: id(&ctx["user_id"]),
        now: Timestamp::from_str(ctx["now"].as_str().unwrap()).unwrap(),
        time_zone: TimeZone::get(ctx["time_zone"].as_str().unwrap()).unwrap(),
        members: ctx["members"]
            .as_object()
            .unwrap()
            .iter()
            .map(|(member, name)| (Id::from_str(member).unwrap(), text(name)))
            .collect(),
        related: file["related_pages"]
            .as_object()
            .into_iter()
            .flatten()
            .map(|(page, related)| (page.clone(), text(&related["title"])))
            .collect::<HashMap<_, _>>(),
    };
    Fixture {
        properties,
        rows,
        ctx,
        cases: file["cases"].as_array().unwrap().clone(),
    }
}

/// Every case whose rows come out other than `expected_ids`, as `name: got [...]`.
fn failures(
    fixture: &Fixture,
    query: impl Fn(&Value) -> (FilterGroup, Vec<ViewSort>),
) -> Vec<String> {
    fixture
        .cases
        .iter()
        .filter_map(|case| {
            let (filter, sorts) = query(case);
            let got: Vec<String> = query_page(
                fixture.rows.clone(),
                &fixture.properties,
                &filter,
                &sorts,
                &fixture.ctx,
                None,
                usize::MAX,
            )
            .rows
            .iter()
            .map(|row| row.id.to_string())
            .collect();
            let expected: Vec<String> =
                serde_json::from_value(case["expected_ids"].clone()).unwrap();
            (got != expected).then(|| format!("{}: got {got:?}", case["name"]))
        })
        .collect()
}

#[test]
fn the_filter_cases_pass() {
    let fixture = load("filter");
    assert!(fixture.cases.len() > 40, "the cases load");
    let failed = failures(&fixture, |case| {
        (
            serde_json::from_value(case["filter"].clone()).unwrap(),
            Vec::new(),
        )
    });
    assert!(failed.is_empty(), "{failed:#?}");
}

#[test]
fn the_sort_cases_pass() {
    let fixture = load("sort");
    assert!(fixture.cases.len() > 10, "the cases load");
    let failed = failures(&fixture, |case| {
        (
            FilterGroup::default(),
            serde_json::from_value(case["sorts"].clone()).unwrap(),
        )
    });
    assert!(failed.is_empty(), "{failed:#?}");
}

/// As `applyView`: the repaired config's filter, then the search, then its sorts.
#[test]
fn the_search_cases_pass() {
    let fixture = load("search");
    assert!(fixture.cases.len() > 20, "the cases load");
    let failed: Vec<String> = fixture
        .cases
        .iter()
        .filter_map(|case| {
            let view_type: ViewType = serde_json::from_value(case["view"]["type"].clone()).unwrap();
            let mut config: ViewConfig =
                serde_json::from_value(case["view"]["config"].clone()).unwrap();
            config.repair(view_type, &fixture.properties);
            let mut rows = filter_rows(
                fixture.rows.clone(),
                &fixture.properties,
                &config.filter,
                &fixture.ctx,
            );
            let term = case["search"].as_str().unwrap();
            if let Some(search) = Search::new(term, view_type, &config, &fixture.properties) {
                rows.retain(|row| search.matches(row, &fixture.ctx));
            }
            let got: Vec<String> = sort_page(
                rows,
                &fixture.properties,
                &config.sorts,
                &fixture.ctx,
                None,
                usize::MAX,
            )
            .rows
            .iter()
            .map(|row| row.id.to_string())
            .collect();
            let expected: Vec<String> =
                serde_json::from_value(case["expected_ids"].clone()).unwrap();
            (got != expected).then(|| format!("{}: got {got:?}", case["name"]))
        })
        .collect();
    assert!(failed.is_empty(), "{failed:#?}");
}

/// As `groupRows` and `laneRows` of `board.ts`, on the rows in their file order.
#[test]
fn the_board_cases_pass() {
    let fixture = load("board");
    assert!(fixture.cases.len() > 8, "the cases load");
    let property = |id: &Value| {
        fixture
            .properties
            .iter()
            .find(|property| property.id.to_string() == id.as_str().unwrap())
            .unwrap()
    };
    let group = |group: &BoardGroup| {
        let ids: Vec<String> = group
            .rows
            .iter()
            .map(|&row| fixture.rows[row].id.to_string())
            .collect();
        json!({"key": group.key, "ids": ids, "hidden": group.hidden})
    };
    let failed: Vec<String> = fixture
        .cases
        .iter()
        .filter_map(|case| {
            let config: ViewConfig = serde_json::from_value(case["config"].clone()).unwrap();
            let columns = property(&case["group_by"]);
            let members = &fixture.ctx.members;
            let groups: Vec<Value> = group_rows(&fixture.rows, columns, &config, members)
                .iter()
                .map(group)
                .collect();
            let lanes: Option<Vec<Value>> = case.get("sub_group_by").map(|lane_property| {
                lane_rows(
                    &fixture.rows,
                    columns,
                    property(lane_property),
                    &config,
                    members,
                )
                .iter()
                .map(|lane| {
                    let mut value = group(&lane.group);
                    value["columns"] = lane.columns.iter().map(group).collect();
                    value
                })
                .collect()
            });
            let got = json!({"groups": groups, "lanes": lanes});
            let expected = json!({"groups": case["groups"], "lanes": case.get("lanes")});
            (got != expected).then(|| format!("{}: got {got}", case["name"]))
        })
        .collect();
    assert!(failed.is_empty(), "{failed:#?}");
}

/// As `calculationResult` of `calculate.ts`, over the case's rows (all rows when it names none).
#[test]
fn the_calculate_cases_pass() {
    let fixture = load("calculate");
    assert!(fixture.cases.len() > 40, "the cases load");
    let failed: Vec<String> = fixture
        .cases
        .iter()
        .filter_map(|case| {
            let property = fixture
                .properties
                .iter()
                .find(|property| property.id.to_string() == case["property_id"].as_str().unwrap())
                .unwrap();
            let function: Calculation =
                serde_json::from_value(case["calculation"].clone()).unwrap();
            let rows: Vec<DatabaseRow> = match case["row_ids"].as_array() {
                Some(ids) => ids
                    .iter()
                    .map(|id| {
                        fixture
                            .rows
                            .iter()
                            .find(|row| row.id.to_string() == id.as_str().unwrap())
                            .unwrap()
                            .clone()
                    })
                    .collect(),
                None => fixture.rows.clone(),
            };
            let got = calculation_result(&rows, property, function, &fixture.ctx.time_zone);
            let expected = &case["expected"];
            let expected = CalculationResult {
                raw: expected["raw"].as_f64(),
                date: expected["date"].as_str().map(str::to_owned),
                days_only: expected["days_only"].as_bool(),
            };
            (got != expected).then(|| format!("{}: got {got:?}", case["name"]))
        })
        .collect();
    assert!(failed.is_empty(), "{failed:#?}");
}

/// As `rowSpan` and `undatedRows` of `calendar.ts`, and `barOf` of `timeline.ts`, with the bounds
/// that `timelineRange` reads.
#[test]
fn the_range_cases_pass() {
    let fixture = load("range");
    assert!(fixture.cases.len() > 10, "the cases load");
    let day = |value: &Value| jiff::civil::Date::from_str(value.as_str().unwrap()).unwrap();
    let failed: Vec<String> = fixture
        .cases
        .iter()
        .filter_map(|case| {
            let view_type: ViewType = serde_json::from_value(case["view"]["type"].clone()).unwrap();
            let mut config: ViewConfig =
                serde_json::from_value(case["view"]["config"].clone()).unwrap();
            config.repair(view_type, &fixture.properties);
            let placement = Placement::of(view_type, &config, &fixture.properties).unwrap();
            let window = match case.get("range") {
                Some(range) => Window::Days(DaySpan {
                    start: day(&range["from"]),
                    end: day(&range["to"]),
                }),
                None => Window::Undated,
            };
            let tz = &fixture.ctx.time_zone;
            let mut rows = fixture.rows.clone();
            window_rows(&mut rows, placement, window, tz);
            let ids: Vec<String> = rows.iter().map(|row| row.id.to_string()).collect();
            let bounds = matches!(placement, Placement::Timeline { .. })
                .then(|| bounds(&fixture.rows, placement, tz))
                .flatten()
                .map(|days| json!({"start": days.start.to_string(), "end": days.end.to_string()}));
            let got = json!({"ids": ids, "bounds": bounds});
            let expected = json!({"ids": case["expected_ids"], "bounds": case.get("bounds")});
            (got != expected).then(|| format!("{}: got {got}", case["name"]))
        })
        .collect();
    assert!(failed.is_empty(), "{failed:#?}");
}
