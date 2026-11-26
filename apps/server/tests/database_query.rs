//! `POST …/databases/{id}/query`: keyset pages of a view, its filter and sorts run on the server.

use crate::database_fixture;

use axum::http::StatusCode;
use database_fixture::{Fixture, id_of, names, option_id, problem};
use orbit_server::repositories::databases::MEMORY_ENGINE_ROWS;
use serde_json::{Value, json};

/// A database with a number property "Score" and one row per score, in that manual order.
struct Scored {
    db: String,
    score: String,
}

async fn scored(fixture: &Fixture, scores: &[i64]) -> Scored {
    let db = fixture.create_database("Scores").await;
    let score = fixture.property_id(&db, "Score", "number", None).await;
    for value in scores {
        add(fixture, &db, &score, *value).await;
    }
    Scored { db, score }
}

async fn add(fixture: &Fixture, db: &str, score: &str, value: i64) -> String {
    let row = fixture
        .add_row(
            db,
            json!({"title": format!("R{value}"), "values": {score: value}}),
        )
        .await;
    id_of(&row).to_owned()
}

fn sort(score: &str, direction: &str) -> Value {
    json!([{"property_id": score, "direction": direction}])
}

async fn view(fixture: &Fixture, s: &Scored, name: &str, config: Value) -> String {
    id_of(&fixture.add_view(&s.db, name, "table", Some(config)).await).to_owned()
}

async fn query(fixture: &Fixture, db: &str, body: Value) -> (StatusCode, Value) {
    fixture
        .call("POST", &format!("databases/{db}/query"), Some(body))
        .await
}

async fn page(fixture: &Fixture, db: &str, body: Value) -> Value {
    let (status, page) = query(fixture, db, body).await;
    assert_eq!(status, StatusCode::OK, "{page}");
    page
}

#[tokio::test]
async fn a_view_pages_its_filter_and_sort_with_each_row_once() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[3, 1, 7, 5, 2, 6, 4]).await;
    let filter =
        json!({"op": "and", "children": [{"property_id": s.score, "operator": ">", "value": 1}]});
    let view_id = view(
        &fixture,
        &s,
        "Top",
        json!({"filter": filter, "sorts": sort(&s.score, "desc")}),
    )
    .await;

    let mut cursor = Value::Null;
    for expected in [["R7", "R6"], ["R5", "R4"], ["R3", "R2"]] {
        let rows = page(
            &fixture,
            &s.db,
            json!({"view_id": view_id, "limit": 2, "cursor": cursor}),
        )
        .await;
        assert_eq!(names(&rows["rows"]), expected);
        assert_eq!(rows["total"], 6);
        cursor = rows["next_cursor"].clone();
    }
    assert_eq!(cursor, Value::Null, "the last page has no next_cursor");

    let all = page(&fixture, &s.db, json!({})).await;
    assert_eq!(
        names(&all["rows"]),
        ["R3", "R1", "R7", "R5", "R2", "R6", "R4"],
        "no view: every row in manual order"
    );
    assert_eq!(
        (all["total"].clone(), all["next_cursor"].clone()),
        (json!(7), Value::Null)
    );
}

#[tokio::test]
async fn rows_added_between_pages_keep_their_place_in_the_order() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[10, 20, 30, 40]).await;
    let view_id = view(&fixture, &s, "Up", json!({"sorts": sort(&s.score, "asc")})).await;

    let first = page(&fixture, &s.db, json!({"view_id": view_id, "limit": 2})).await;
    assert_eq!(names(&first["rows"]), ["R10", "R20"]);
    add(&fixture, &s.db, &s.score, 5).await;
    add(&fixture, &s.db, &s.score, 35).await;

    let rest = page(
        &fixture,
        &s.db,
        json!({"view_id": view_id, "limit": 10, "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(
        names(&rest["rows"]),
        ["R30", "R35", "R40"],
        "the row after the cursor shows, the one before it does not repeat the first page"
    );
    assert_eq!(
        (rest["total"].clone(), rest["next_cursor"].clone()),
        (json!(6), Value::Null)
    );
}

#[tokio::test]
async fn a_cursor_of_another_query_or_garbage_is_refused() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[1, 2, 3]).await;
    let up = view(&fixture, &s, "Up", json!({"sorts": sort(&s.score, "asc")})).await;
    let down = view(
        &fixture,
        &s,
        "Down",
        json!({"sorts": sort(&s.score, "desc")}),
    )
    .await;
    let first = page(&fixture, &s.db, json!({"view_id": up, "limit": 1})).await;
    let cursor = first["next_cursor"].as_str().unwrap().to_owned();

    for body in [
        json!({"view_id": down, "cursor": cursor}),
        json!({"view_id": up, "cursor": cursor, "tz": "Europe/Budapest"}),
        json!({"view_id": up, "cursor": cursor, "config": {"sorts": sort(&s.score, "desc")}}),
        json!({"cursor": cursor}),
        json!({"view_id": up, "cursor": "nope"}),
        json!({"view_id": up, "cursor": "a".repeat(8_193)}),
    ] {
        let response = query(&fixture, &s.db, body.clone()).await;
        assert_eq!(
            problem(&response),
            (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
            "{body}"
        );
    }
    let next = page(
        &fixture,
        &s.db,
        json!({"view_id": up, "cursor": cursor, "limit": 5}),
    )
    .await;
    assert_eq!(
        names(&next["rows"]),
        ["R2", "R3"],
        "another limit continues"
    );
}

#[tokio::test]
async fn a_limit_outside_1_to_200_is_refused() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[1]).await;
    for limit in [0, 201] {
        let (status, body) = query(&fixture, &s.db, json!({"limit": limit})).await;
        assert_eq!(
            (status, body["code"].as_str(), body["detail"].as_str()),
            (
                StatusCode::UNPROCESSABLE_ENTITY,
                Some("validation_failed"),
                Some("limit")
            ),
            "{limit}"
        );
    }
    let rows = page(&fixture, &s.db, json!({"limit": 200})).await;
    assert_eq!(names(&rows["rows"]), ["R1"]);
}

#[tokio::test]
async fn an_unsaved_config_replaces_the_saved_one() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[2, 3, 1]).await;
    let up = view(&fixture, &s, "Up", json!({"sorts": sort(&s.score, "asc")})).await;
    let saved = page(&fixture, &s.db, json!({"view_id": up})).await;
    assert_eq!(names(&saved["rows"]), ["R1", "R2", "R3"]);

    let unsaved = page(
        &fixture,
        &s.db,
        json!({"view_id": up, "config": {"sorts": sort(&s.score, "desc")}}),
    )
    .await;
    assert_eq!(names(&unsaved["rows"]), ["R3", "R2", "R1"]);

    let deleted = "00000000-0000-7000-8000-000000000001";
    let local = page(
        &fixture,
        &s.db,
        json!({"config": {"sorts": [{"property_id": deleted, "direction": "asc"}, sort(&s.score, "desc")[0]],
                          "filter": {"op": "and", "children": [{"property_id": s.score, "operator": "<", "value": 3}]}},
               "limit": 1}),
    )
    .await;
    assert_eq!(
        names(&local["rows"]),
        ["R2"],
        "a config without a view: a sort on a deleted property is dropped"
    );
    let rest = page(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&s.score, "desc"),
                          "filter": {"op": "and", "children": [{"property_id": s.score, "operator": "<", "value": 3}]}},
               "cursor": local["next_cursor"]}),
    )
    .await;
    assert_eq!(
        (names(&rest["rows"]), rest["total"].clone()),
        (vec!["R1"], json!(2))
    );
}

#[tokio::test]
async fn a_linked_view_queries_its_own_views() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[1, 2]).await;
    let own_view = id_of(&fixture.database(&s.db).await["views"][0]).to_owned();
    let host = id_of(&fixture.create_page(json!({"title": "Host"})).await).to_owned();
    let linked = fixture
        .ok(
            "POST",
            &format!("databases/{}/links", s.db),
            Some(json!({"host_page_id": host})),
        )
        .await;
    let link = id_of(&linked["link"]).to_owned();
    let link_view = id_of(&linked["views"][0]).to_owned();
    fixture
        .ok(
            "PATCH",
            &format!("databases/{}/views/{link_view}?link_id={link}", s.db),
            Some(json!({"config": {"sorts": sort(&s.score, "desc")}})),
        )
        .await;

    let rows = page(
        &fixture,
        &s.db,
        json!({"view_id": link_view, "link_id": link}),
    )
    .await;
    assert_eq!(names(&rows["rows"]), ["R2", "R1"]);
    for (body, code) in [
        (
            json!({"view_id": own_view, "link_id": link}),
            "database_view_not_found",
        ),
        (json!({"view_id": link_view}), "database_view_not_found"),
        (
            json!({"link_id": "00000000-0000-7000-8000-000000000001"}),
            "database_link_not_found",
        ),
    ] {
        let response = query(&fixture, &s.db, body.clone()).await;
        assert_eq!(
            problem(&response),
            (StatusCode::NOT_FOUND, Some(code)),
            "{body}"
        );
    }
}

#[tokio::test]
async fn a_member_without_access_gets_not_found() {
    let fixture = Fixture::new().await;
    let (_, member) = fixture.add_member("member@example.com").await;
    let db = id_of(
        &fixture
            .create_page(json!({"kind": "database", "title": "Diary", "private": true}))
            .await,
    )
    .to_owned();
    fixture.add_row(&db, json!({"title": "Entry"})).await;

    let response = fixture
        .call_as(
            &member,
            "POST",
            &format!("databases/{db}/query"),
            Some(json!({})),
        )
        .await;
    assert_eq!(
        problem(&response),
        (StatusCode::NOT_FOUND, Some("page_not_found"))
    );
    let own = page(&fixture, &db, json!({})).await;
    assert_eq!(names(&own["rows"]), ["Entry"]);
}

#[tokio::test]
async fn related_pages_are_those_the_returned_rows_link_to() {
    let fixture = Fixture::new().await;
    let tasks = fixture.create_database("Tasks").await;
    let projects = fixture.create_database("Projects").await;
    let relation = id_of(
        &fixture
            .add_property(
                &tasks,
                json!({"name": "Project", "type": "relation",
                       "config": {"database_id": projects, "limit": "none", "two_way": false}}),
            )
            .await,
    )
    .to_owned();
    let apollo = id_of(&fixture.add_row(&projects, json!({"title": "Apollo"})).await).to_owned();
    let gemini = id_of(&fixture.add_row(&projects, json!({"title": "Gemini"})).await).to_owned();
    for (title, project) in [("Write", &apollo), ("Ship", &gemini)] {
        fixture
            .add_row(
                &tasks,
                json!({"title": title, "values": {&relation: [project]}}),
            )
            .await;
    }

    let first = page(&fixture, &tasks, json!({"limit": 1})).await;
    assert_eq!(names(&first["rows"]), ["Write"]);
    assert_eq!(
        first["related_pages"],
        json!({&apollo: {"title": "Apollo", "icon": null, "database_id": projects}})
    );
}

async fn titled(fixture: &Fixture, titles: &[&str]) -> String {
    let db = fixture.create_database("Fruit").await;
    for title in titles {
        fixture.add_row(&db, json!({"title": title})).await;
    }
    db
}

#[tokio::test]
async fn a_search_pages_with_its_cursor_and_refuses_the_cursor_of_another_search() {
    let fixture = Fixture::new().await;
    let db = titled(&fixture, &["Apple pie", "Banana", "apple jam", "Pineapple"]).await;

    let first = page(&fixture, &db, json!({"search": " APPLE ", "limit": 2})).await;
    assert_eq!(names(&first["rows"]), ["Apple pie", "apple jam"]);
    assert_eq!(
        first["total"], 3,
        "total counts the rows that match the search"
    );
    let cursor = first["next_cursor"].clone();
    let rest = page(
        &fixture,
        &db,
        json!({"search": "apple", "limit": 2, "cursor": cursor}),
    )
    .await;
    assert_eq!(names(&rest["rows"]), ["Pineapple"]);
    assert_eq!(rest["next_cursor"], Value::Null);

    for body in [
        json!({"search": "banana", "cursor": cursor}),
        json!({"cursor": cursor}),
    ] {
        let response = query(&fixture, &db, body.clone()).await;
        assert_eq!(
            problem(&response),
            (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
            "{body}"
        );
    }
}

#[tokio::test]
async fn a_search_matches_shown_columns_only() {
    let fixture = Fixture::new().await;
    let db = fixture.create_database("Tasks").await;
    let notes = fixture.property_id(&db, "Notes", "text", None).await;
    let priority = id_of(
        &fixture
            .add_property(
                &db,
                json!({"name": "Priority", "type": "select",
                       "config": {"options": [{"name": "Urgent", "color": "red"}]}}),
            )
            .await,
    )
    .to_owned();
    let database = fixture.database(&db).await;
    let urgent =
        database_fixture::option_id(database_fixture::property(&database, "Priority"), "Urgent");
    fixture
        .add_row(
            &db,
            json!({"title": "Ship", "values": {&notes: "secret plan", &priority: urgent}}),
        )
        .await;
    let hidden = id_of(
        &fixture
            .add_view(
                &db,
                "No notes",
                "table",
                Some(json!({"columns": [{"property_id": notes, "width": 200, "hidden": true}]})),
            )
            .await,
    )
    .to_owned();

    let all = page(&fixture, &db, json!({"search": "secret"})).await;
    assert_eq!(names(&all["rows"]), ["Ship"], "no view: every column shows");
    let none = page(
        &fixture,
        &db,
        json!({"view_id": hidden, "search": "secret"}),
    )
    .await;
    assert_eq!(
        (names(&none["rows"]), none["total"].clone()),
        (vec![], json!(0))
    );
    let option = page(&fixture, &db, json!({"view_id": hidden, "search": "urg"})).await;
    assert_eq!(
        names(&option["rows"]),
        ["Ship"],
        "a select matches its option name"
    );
}

#[tokio::test]
async fn a_search_over_200_characters_is_refused() {
    let fixture = Fixture::new().await;
    let db = titled(&fixture, &["Apple"]).await;
    let (status, body) = query(&fixture, &db, json!({"search": "a".repeat(201)})).await;
    assert_eq!(
        (status, body["code"].as_str(), body["detail"].as_str()),
        (
            StatusCode::UNPROCESSABLE_ENTITY,
            Some("validation_failed"),
            Some("search")
        )
    );
    let padded = page(
        &fixture,
        &db,
        json!({"search": format!("  {}  ", "a".repeat(200))}),
    )
    .await;
    assert_eq!(padded["total"], 0, "the limit counts the trimmed term");
}

/// A board grouped by "Priority" (High, Low; Low hidden) with "Done" lanes, and the rows Alpha
/// (High, done), Bravo (Low), Charlie (no priority) and Delta (High).
struct Board {
    db: String,
    view: String,
    high: String,
    low: String,
}

async fn board(fixture: &Fixture) -> Board {
    let db = fixture.create_database("Board").await;
    let priority = id_of(
        &fixture
            .add_property(
                &db,
                json!({"name": "Priority", "type": "select",
                       "config": {"options": [{"name": "High", "color": "red"}, {"name": "Low", "color": "gray"}]}}),
            )
            .await,
    )
    .to_owned();
    let done = fixture.property_id(&db, "Done", "checkbox", None).await;
    let database = fixture.database(&db).await;
    let property = database_fixture::property(&database, "Priority");
    let high = database_fixture::option_id(property, "High");
    let low = database_fixture::option_id(property, "Low");
    for (title, values) in [
        ("Alpha", json!({&priority: high, &done: true})),
        ("Bravo", json!({&priority: low})),
        ("Charlie", json!({})),
        ("Delta", json!({&priority: high})),
    ] {
        fixture
            .add_row(&db, json!({"title": title, "values": values}))
            .await;
    }
    let view = id_of(
        &fixture
            .add_view(
                &db,
                "Board",
                "board",
                Some(json!({"group_by": priority, "sub_group_by": done, "hidden_groups": [low]})),
            )
            .await,
    )
    .to_owned();
    Board {
        db,
        view,
        high,
        low,
    }
}

#[tokio::test]
async fn a_board_returns_its_column_and_lane_counts_on_the_first_page() {
    let fixture = Fixture::new().await;
    let b = board(&fixture).await;

    let first = page(&fixture, &b.db, json!({"view_id": b.view, "limit": 1})).await;
    assert_eq!(
        first["groups"],
        json!([
            {"key": null, "count": 1, "hidden": false},
            {"key": b.high, "count": 2, "hidden": false},
            {"key": b.low, "count": 1, "hidden": true},
        ])
    );
    assert_eq!(
        first["lanes"],
        json!([
            {"key": "false", "count": 3, "hidden": false, "columns": [
                {"key": null, "count": 1}, {"key": b.high, "count": 1}, {"key": b.low, "count": 1}]},
            {"key": "true", "count": 1, "hidden": false, "columns": [
                {"key": null, "count": 0}, {"key": b.high, "count": 1}, {"key": b.low, "count": 0}]},
        ])
    );
    let next = page(
        &fixture,
        &b.db,
        json!({"view_id": b.view, "limit": 1, "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(names(&next["rows"]), ["Bravo"]);
    assert!(
        next.get("groups").is_none() && next.get("lanes").is_none(),
        "a later page has no counts: {next}"
    );

    let searched = page(
        &fixture,
        &b.db,
        json!({"view_id": b.view, "search": "delta"}),
    )
    .await;
    assert_eq!(
        searched["groups"],
        json!([
            {"key": null, "count": 0, "hidden": false},
            {"key": b.high, "count": 1, "hidden": false},
            {"key": b.low, "count": 0, "hidden": true},
        ]),
        "counts follow the search"
    );
    let table = page(&fixture, &b.db, json!({})).await;
    assert!(table.get("groups").is_none(), "not a board: {table}");
}

#[tokio::test]
async fn a_group_request_pages_one_column_or_lane() {
    let fixture = Fixture::new().await;
    let b = board(&fixture).await;
    let high = json!({"key": b.high});

    let first = page(
        &fixture,
        &b.db,
        json!({"view_id": b.view, "group": high, "limit": 1}),
    )
    .await;
    assert_eq!(
        (names(&first["rows"]), first["total"].clone()),
        (vec!["Alpha"], json!(2))
    );
    assert!(
        first.get("groups").is_none(),
        "a column has no counts: {first}"
    );
    let rest = page(
        &fixture,
        &b.db,
        json!({"view_id": b.view, "group": high, "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(names(&rest["rows"]), ["Delta"]);
    let response = query(
        &fixture,
        &b.db,
        json!({"view_id": b.view, "group": {"key": b.low}, "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(
        problem(&response),
        (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
        "a cursor of another column"
    );

    for (group, expected) in [
        (json!({"key": null}), vec!["Charlie"]),
        (json!({"key": b.low}), vec!["Bravo"]),
        (json!({"key": b.high, "lane": "true"}), vec!["Alpha"]),
        (json!({"key": b.high, "lane": "false"}), vec!["Delta"]),
    ] {
        let rows = page(&fixture, &b.db, json!({"view_id": b.view, "group": group})).await;
        assert_eq!(names(&rows["rows"]), expected, "{group}");
    }
}

#[tokio::test]
async fn a_group_outside_a_board_or_its_groups_is_refused() {
    let fixture = Fixture::new().await;
    let b = board(&fixture).await;
    let table = id_of(&fixture.add_view(&b.db, "Table", "table", None).await).to_owned();
    for (body, field) in [
        (json!({"view_id": table, "group": {"key": b.high}}), "group"),
        (json!({"group": {"key": b.high}}), "group"),
        (
            json!({"view_id": b.view, "group": {"key": "nope"}}),
            "group.key",
        ),
        (
            json!({"view_id": b.view, "group": {"key": b.high, "lane": null}}),
            "group.lane",
        ),
    ] {
        let (status, problem) = query(&fixture, &b.db, body.clone()).await;
        assert_eq!(
            (status, problem["detail"].as_str()),
            (StatusCode::UNPROCESSABLE_ENTITY, Some(field)),
            "{body}"
        );
    }
}

#[tokio::test]
async fn the_first_page_returns_the_footer_over_every_matching_row() {
    let fixture = Fixture::new().await;
    let s = scored(&fixture, &[3, 1, 7, 5, 2, 6, 4]).await;
    let filter =
        json!({"op": "and", "children": [{"property_id": s.score, "operator": ">", "value": 1}]});
    let view_id = view(
        &fixture,
        &s,
        "Footer",
        json!({"filter": filter, "sorts": sort(&s.score, "desc"), "calculations": {&s.score: "sum"}}),
    )
    .await;

    let first = page(&fixture, &s.db, json!({"view_id": view_id, "limit": 2})).await;
    assert_eq!(
        first["calculations"],
        json!({&s.score: {"raw": 27.0}}),
        "the sum of the 6 matching rows, not of the page"
    );
    let next = page(
        &fixture,
        &s.db,
        json!({"view_id": view_id, "limit": 2, "cursor": first["next_cursor"]}),
    )
    .await;
    assert!(
        next.get("calculations").is_none(),
        "a later page has no footer: {next}"
    );

    let unsaved = page(
        &fixture,
        &s.db,
        json!({"view_id": view_id, "config": {"filter": filter, "calculations": {&s.score: "average"}}}),
    )
    .await;
    assert_eq!(unsaved["calculations"], json!({&s.score: {"raw": 4.5}}));
    for config in [json!({"calculations": {&s.score: "checked"}}), json!({})] {
        let rows = page(
            &fixture,
            &s.db,
            json!({"view_id": view_id, "config": config}),
        )
        .await;
        assert!(
            rows.get("calculations").is_none(),
            "no calculation that fits: {config}"
        );
    }
}

/// A database with the date properties "Start" and "End", a calendar by "Start", a timeline from
/// "Start" to "End", and the rows Early (Start Oct 28 to Nov 2), Mid (Start Nov 10, End Nov 12),
/// Late (Start Nov 30 23:30 UTC, Dec 1 in Budapest) and Undated (only an End).
struct Dated {
    db: String,
    calendar: String,
    timeline: String,
}

async fn dated(fixture: &Fixture) -> Dated {
    let db = fixture.create_database("Plans").await;
    let start = fixture.property_id(&db, "Start", "date", None).await;
    let end = fixture.property_id(&db, "End", "date", None).await;
    for (title, values) in [
        (
            "Early",
            json!({&start: {"start": "2026-10-28", "end": "2026-11-02"}}),
        ),
        (
            "Mid",
            json!({&start: {"start": "2026-11-10"}, &end: {"start": "2026-11-12"}}),
        ),
        ("Late", json!({&start: {"start": "2026-11-30T23:30:00Z"}})),
        ("Undated", json!({&end: {"start": "2026-11-05"}})),
    ] {
        fixture
            .add_row(&db, json!({"title": title, "values": values}))
            .await;
    }
    let calendar = fixture
        .add_view(
            &db,
            "Calendar",
            "calendar",
            Some(json!({"date_property_id": start})),
        )
        .await;
    let timeline = fixture
        .add_view(
            &db,
            "Timeline",
            "timeline",
            Some(json!({"start_property_id": start, "end_property_id": end})),
        )
        .await;
    Dated {
        db,
        calendar: id_of(&calendar).to_owned(),
        timeline: id_of(&timeline).to_owned(),
    }
}

fn november() -> Value {
    json!({"from": "2026-11-01", "to": "2026-11-30"})
}

#[tokio::test]
async fn a_calendar_returns_the_rows_of_its_window_in_the_request_zone_or_its_undated_rows() {
    let fixture = Fixture::new().await;
    let d = dated(&fixture).await;

    for (tz, expected) in [
        ("UTC", vec!["Early", "Mid", "Late"]),
        ("Europe/Budapest", vec!["Early", "Mid"]),
    ] {
        let rows = page(
            &fixture,
            &d.db,
            json!({"view_id": d.calendar, "range": november(), "tz": tz}),
        )
        .await;
        assert_eq!(names(&rows["rows"]), expected, "{tz}");
        assert!(rows.get("bounds").is_none(), "a calendar has no bounds");
    }

    let first = page(
        &fixture,
        &d.db,
        json!({"view_id": d.calendar, "range": november(), "limit": 1}),
    )
    .await;
    assert_eq!(
        (names(&first["rows"]), first["total"].clone()),
        (vec!["Early"], json!(3))
    );
    let rest = page(
        &fixture,
        &d.db,
        json!({"view_id": d.calendar, "range": november(), "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(names(&rest["rows"]), ["Mid", "Late"]);
    let other = query(
        &fixture,
        &d.db,
        json!({"view_id": d.calendar, "range": {"from": "2026-11-02", "to": "2026-11-30"},
               "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(
        problem(&other),
        (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
        "a cursor of another range"
    );

    let undated = page(
        &fixture,
        &d.db,
        json!({"view_id": d.calendar, "undated": true}),
    )
    .await;
    assert_eq!(names(&undated["rows"]), ["Undated"]);
}

#[tokio::test]
async fn a_timeline_range_returns_the_bounds_of_every_bar_on_the_first_page() {
    let fixture = Fixture::new().await;
    let d = dated(&fixture).await;
    let window = json!({"from": "2026-11-11", "to": "2026-11-30"});

    for (tz, end) in [("UTC", "2026-11-30"), ("Europe/Budapest", "2026-12-01")] {
        let rows = page(
            &fixture,
            &d.db,
            json!({"view_id": d.timeline, "range": window, "tz": tz}),
        )
        .await;
        assert_eq!(
            rows["bounds"],
            json!({"start": "2026-10-28", "end": end}),
            "{tz}: the bars of every row, not only of the window"
        );
    }
    let first = page(
        &fixture,
        &d.db,
        json!({"view_id": d.timeline, "range": window, "limit": 1}),
    )
    .await;
    assert_eq!(
        names(&first["rows"]),
        ["Mid"],
        "Early ends at its start: the end property replaces its own end"
    );
    let rest = page(
        &fixture,
        &d.db,
        json!({"view_id": d.timeline, "range": window, "limit": 1, "cursor": first["next_cursor"]}),
    )
    .await;
    assert_eq!(names(&rest["rows"]), ["Late"]);
    assert!(
        rest.get("bounds").is_none(),
        "a later page has no bounds: {rest}"
    );

    let undated = page(
        &fixture,
        &d.db,
        json!({"view_id": d.timeline, "undated": true}),
    )
    .await;
    assert_eq!(
        (names(&undated["rows"]), undated["bounds"].clone()),
        (
            vec!["Undated"],
            json!({"start": "2026-10-28", "end": "2026-11-30"})
        )
    );
}

#[tokio::test]
async fn a_range_or_undated_outside_a_dated_view_or_a_bad_range_is_refused() {
    let fixture = Fixture::new().await;
    let d = dated(&fixture).await;
    let table = id_of(&fixture.add_view(&d.db, "Table", "table", None).await).to_owned();
    let range = |from: &str, to: &str| json!({"from": from, "to": to});
    for (body, field) in [
        (json!({"view_id": table, "range": november()}), "range"),
        (json!({"range": november()}), "range"),
        (json!({"view_id": table, "undated": true}), "undated"),
        (
            json!({"view_id": d.calendar, "range": november(), "undated": true}),
            "range",
        ),
        (
            json!({"view_id": d.calendar, "range": range("2026-11-02", "2026-11-01")}),
            "range",
        ),
        (
            json!({"view_id": d.timeline, "range": range("2026-11-1", "2026-11-30")}),
            "range",
        ),
        (
            json!({"view_id": d.timeline, "range": range("2026-11-01T00:00:00Z", "2026-11-30")}),
            "range",
        ),
        (
            json!({"view_id": d.calendar, "range": range("2020-01-01", "2030-02-18")}),
            "range",
        ),
    ] {
        let (status, problem) = query(&fixture, &d.db, body.clone()).await;
        assert_eq!(
            (status, problem["detail"].as_str()),
            (StatusCode::UNPROCESSABLE_ENTITY, Some(field)),
            "{body}"
        );
    }
    let widest = page(
        &fixture,
        &d.db,
        json!({"view_id": d.calendar, "range": range("2020-01-01", "2030-02-17")}),
    )
    .await;
    assert_eq!(widest["total"], 3, "3,700 days apart is the widest range");
}

/// Marks the stored keys of the rows of `db` as written by an older key version (`ready: false`),
/// so the planner keeps every query of `db` on the memory engine, or as current again.
async fn set_keys_ready(fixture: &Fixture, db: &str, ready: bool) {
    let version = if ready { "1" } else { "NULL" };
    sqlx::query(sqlx::AssertSqlSafe(format!(
        "UPDATE page_property_values SET keys_version = {version} \
         WHERE page_id IN (SELECT id FROM pages WHERE parent_id = $1)"
    )))
    .bind(db)
    .execute(fixture.database.pool())
    .await
    .unwrap();
}

/// Every page of `body` with `limit` rows: each page's response, and the cursor of the first.
async fn all_pages(fixture: &Fixture, db: &str, body: &Value, limit: u64) -> Vec<Value> {
    let mut pages = Vec::new();
    let mut cursor = Value::Null;
    loop {
        let mut request = body.clone();
        request["limit"] = json!(limit);
        request["cursor"] = cursor;
        let rows = page(fixture, db, request).await;
        cursor = rows["next_cursor"].clone();
        pages.push(rows);
        if cursor.is_null() {
            return pages;
        }
    }
}

/// A task database with a number, select, text, date and checkbox property, and a view with
/// two sorts and three filters over them.
async fn planned(fixture: &Fixture) -> (String, Value) {
    let db = fixture.create_database("Tasks").await;
    let score = fixture.property_id(&db, "Score", "number", None).await;
    let tag = fixture
        .add_property(
            &db,
            json!({"name": "Tag", "type": "select", "config": {"options": [
                {"name": "High"}, {"name": "Low"}]}}),
        )
        .await;
    let (high, low) = (option_id(&tag, "High"), option_id(&tag, "Low"));
    let tag = id_of(&tag).to_owned();
    let note = fixture.property_id(&db, "Note", "text", None).await;
    let due = fixture.property_id(&db, "Due", "date", None).await;
    let done = fixture.property_id(&db, "Done", "checkbox", None).await;
    let rows = [
        ("A", 5, Some(&high), "ok", "2026-10-25", true),
        ("B", 3, Some(&low), "ok", "2026-10-24T22:30:00Z", false),
        ("C", 9, None, "skip me", "2026-11-01", false),
        ("D", 7, Some(&high), "Item 10", "2026-10-26T08:00:00Z", true),
        ("E", 7, Some(&high), "item 2", "2026-10-25", false),
        ("F", 1, Some(&low), "", "2025-12-31", false),
        ("G", 4, None, "x", "2026-10-25T21:59:00Z", true),
        ("H", 2, Some(&low), "ok", "2026-10-28", false),
        ("I", 8, None, "ok", "2026-10-30", true),
    ];
    for (title, points, option, text, day, ticked) in rows {
        let mut values = json!({&score: points, &note: text, &due: {"start": day}, &done: ticked});
        if let Some(option) = option {
            values[&tag] = json!(option);
        }
        fixture
            .add_row(&db, json!({"title": title, "values": values}))
            .await;
    }
    let config = json!({
        "sorts": [
            {"property_id": tag, "direction": "asc"},
            {"property_id": score, "direction": "desc"},
        ],
        "filter": {"op": "and", "children": [
            {"property_id": score, "operator": ">=", "value": 2},
            {"property_id": note, "operator": "not_contains", "value": "SKIP"},
            {"property_id": due, "operator": "on_or_after", "value": "2026-10-25"},
        ]},
    });
    let view_id = id_of(
        &fixture
            .add_view(&db, "Planned", "table", Some(config))
            .await,
    )
    .to_owned();
    (db, json!({"view_id": view_id, "tz": "Europe/Budapest"}))
}

#[tokio::test]
async fn the_sql_and_memory_engines_return_the_same_pages() {
    let fixture = Fixture::new().await;
    let (db, body) = planned(&fixture).await;

    let sql = all_pages(&fixture, &db, &body, 2).await;
    set_keys_ready(&fixture, &db, false).await;
    let memory = all_pages(&fixture, &db, &body, 2).await;
    let titles = |pages: &[Value]| -> Vec<Vec<String>> {
        pages
            .iter()
            .map(|page| {
                names(&page["rows"])
                    .iter()
                    .map(|name| (*name).to_owned())
                    .collect()
            })
            .collect()
    };
    assert_eq!(
        titles(&sql),
        [vec!["D", "E"], vec!["A", "B"], vec!["H", "I"], vec!["G"]],
        "High by score (D and E tie at 7: manual order), Low, then no Tag; B (Oct 24 22:30 UTC) \
         is on Oct 25 in Budapest, F is too low and C is skipped"
    );
    assert_eq!(titles(&sql), titles(&memory));
    for (sql, memory) in sql.iter().zip(&memory) {
        assert_eq!(sql["total"], 7);
        assert_eq!(memory["total"], 7);
        assert_eq!(
            sql["rows"], memory["rows"],
            "the same rows, value for value"
        );
        assert_eq!(sql["related_pages"], memory["related_pages"]);
    }
}

#[tokio::test]
async fn a_cursor_of_one_engine_is_refused_by_the_other() {
    let fixture = Fixture::new().await;
    let (db, body) = planned(&fixture).await;
    let mut first = body.clone();
    first["limit"] = json!(2);

    let sql_cursor = page(&fixture, &db, first.clone()).await["next_cursor"].clone();
    set_keys_ready(&fixture, &db, false).await;
    let memory_cursor = page(&fixture, &db, first.clone()).await["next_cursor"].clone();
    let mut next = first.clone();
    next["cursor"] = sql_cursor.clone();
    assert_eq!(
        problem(&query(&fixture, &db, next.clone()).await),
        (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
        "an SQL cursor on the memory engine"
    );

    set_keys_ready(&fixture, &db, true).await;
    let rows = page(&fixture, &db, next).await;
    assert_eq!(
        names(&rows["rows"]),
        ["A", "B"],
        "the SQL cursor on SQL again"
    );
    let mut next = first;
    next["cursor"] = memory_cursor;
    assert_eq!(
        problem(&query(&fixture, &db, next).await),
        (StatusCode::BAD_REQUEST, Some("invalid_cursor")),
        "a memory cursor on the SQL engine"
    );
}

#[tokio::test]
async fn a_text_sort_whose_keys_were_cut_stays_on_the_memory_engine() {
    let fixture = Fixture::new().await;
    let db = fixture.create_database("Long").await;
    let note = fixture.property_id(&db, "Note", "text", None).await;
    let long = "x".repeat(250);
    for (title, text) in [
        ("B", format!("{long}b")),
        ("A", format!("{long}a")),
        ("S", "short".into()),
    ] {
        fixture
            .add_row(&db, json!({"title": title, "values": {&note: text}}))
            .await;
    }
    let body =
        json!({"config": {"sorts": [{"property_id": note, "direction": "asc"}]}, "limit": 1});

    let first = page(&fixture, &db, body.clone()).await;
    assert_eq!(names(&first["rows"]), ["S"]);
    set_keys_ready(&fixture, &db, false).await;
    let mut next = body;
    next["cursor"] = first["next_cursor"].clone();
    next["limit"] = json!(5);
    let rest = page(&fixture, &db, next).await;
    assert_eq!(
        names(&rest["rows"]),
        ["A", "B"],
        "the texts differ after the 200 characters of their key: the memory engine made the \
         cursor, so it still pages once the keys are not ready"
    );
}

/// The response of each body on the SQL engine and on the memory engine, without the cursor
/// (its hash names the engine): asserts that the two cursors differ, so both engines ran.
async fn on_both_engines(fixture: &Fixture, db: &str, bodies: &[Value]) -> Vec<(Value, Value)> {
    let mut sql = Vec::new();
    for body in bodies {
        sql.push(page(fixture, db, body.clone()).await);
    }
    set_keys_ready(fixture, db, false).await;
    let mut pairs = Vec::new();
    for (body, mut sql) in bodies.iter().zip(sql) {
        let mut memory = page(fixture, db, body.clone()).await;
        assert_ne!(
            sql["next_cursor"], memory["next_cursor"],
            "{body}: each engine hashes its cursor"
        );
        sql["next_cursor"] = Value::Null;
        memory["next_cursor"] = Value::Null;
        pairs.push((sql, memory));
    }
    set_keys_ready(fixture, db, true).await;
    pairs
}

#[tokio::test]
async fn the_sql_and_memory_engines_return_the_same_counts_footers_and_bounds() {
    let fixture = Fixture::new().await;
    let (db, _) = planned(&fixture).await;
    let database = fixture.database(&db).await;
    let property = |name| id_of(database_fixture::property(&database, name)).to_owned();
    let (score, tag, note, due, done) = (
        property("Score"),
        property("Tag"),
        property("Note"),
        property("Due"),
        property("Done"),
    );
    let filter = json!({"op": "and", "children": [
        {"property_id": score, "operator": ">=", "value": 2}]});
    let calculations = json!({&score: "sum", &due: "earliest_date", &tag: "count_unique",
                              &note: "count_values", &done: "percent_checked"});
    let board = id_of(
        &fixture
            .add_view(
                &db,
                "Board",
                "board",
                Some(
                    json!({"group_by": tag, "sub_group_by": done, "filter": filter,
                            "calculations": calculations}),
                ),
            )
            .await,
    )
    .to_owned();
    let timeline = id_of(
        &fixture
            .add_view(
                &db,
                "Timeline",
                "timeline",
                Some(json!({"start_property_id": due, "filter": filter,
                            "calculations": {&due: "date_range"}})),
            )
            .await,
    )
    .to_owned();
    let tz = "Europe/Budapest";
    let bodies = [
        json!({"view_id": board, "tz": tz, "limit": 1}),
        json!({"view_id": board, "tz": tz, "limit": 1, "group": {"key": Value::Null, "lane": "true"}}),
        json!({"view_id": timeline, "tz": tz, "limit": 1,
               "range": {"from": "2026-10-25", "to": "2026-10-26"}}),
    ];
    let pairs = on_both_engines(&fixture, &db, &bodies).await;
    for (body, (sql, memory)) in bodies.iter().zip(&pairs) {
        assert_eq!(sql, memory, "{body}");
    }
    let (board, column, timeline) = (&pairs[0].0, &pairs[1].0, &pairs[2].0);
    assert_eq!(
        board["groups"]
            .as_array()
            .unwrap()
            .iter()
            .map(|group| group["count"].as_u64().unwrap())
            .collect::<Vec<_>>(),
        [3, 3, 2],
        "No Tag (C, G, I), High (A, D, E), Low (B, H; F is filtered out)"
    );
    assert_eq!(board["calculations"][&score]["raw"], 45.0);
    assert_eq!(board["calculations"][&tag]["raw"], 2.0);
    assert_eq!(
        (names(&column["rows"]), column["total"].clone()),
        (vec!["G"], json!(2)),
        "No Tag and done: G and I"
    );
    assert_eq!(
        (names(&timeline["rows"]), timeline["total"].clone()),
        (vec!["A"], json!(5)),
        "A, B, E and G are on Oct 25 in Budapest, D on Oct 26"
    );
    assert_eq!(
        timeline["bounds"],
        json!({"start": "2026-10-25", "end": "2026-11-01"})
    );
}

/// Two scored rows and enough seeded rows without values for more live rows than the memory
/// engine loads.
async fn large(fixture: &Fixture) -> Scored {
    let s = scored(fixture, &[1, 2]).await;
    let seeded = i64::try_from(MEMORY_ENGINE_ROWS).unwrap() - 1;
    fixture.seed_rows(&s.db, seeded).await;
    s
}

#[tokio::test]
async fn a_large_database_refuses_a_query_only_the_memory_engine_runs() {
    let fixture = Fixture::new().await;
    let s = large(&fixture).await;
    let today = fixture
        .property_id(
            &s.db,
            "Today",
            "formula",
            Some(json!({"expression": "format(today())"})),
        )
        .await;

    let sql = page(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&s.score, "desc")}, "limit": 2}),
    )
    .await;
    assert_eq!(names(&sql["rows"]), ["R2", "R1"]);
    assert_eq!(sql["total"], json!(5_001));
    let schema = fixture
        .ok("GET", &format!("databases/{}", s.db), None)
        .await;
    let title = schema["properties"]
        .as_array()
        .unwrap()
        .iter()
        .find(|property| property["type"] == "title")
        .unwrap()["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let by_title = page(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&title, "desc")}, "limit": 2}),
    )
    .await;
    assert_eq!(names(&by_title["rows"]), ["Row", "Row"]);
    let by_title = page(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&title, "asc")}, "limit": 2}),
    )
    .await;
    assert_eq!(names(&by_title["rows"]), ["R1", "R2"]);
    for (body, detail) in [
        (
            json!({"search": "R1"}),
            "Search in \"Today\" (computed values are not indexed) is not supported in a \
             database this large.",
        ),
        (
            json!({"config": {"sorts": sort(&today, "asc")}}),
            "Sort by \"Today\" (calls now(), today() or a date function) is not supported in a \
             database this large.",
        ),
    ] {
        let refused = query(&fixture, &s.db, body.clone()).await;
        assert_eq!(
            problem(&refused),
            (
                StatusCode::UNPROCESSABLE_ENTITY,
                Some("database_query_unsupported")
            ),
            "{body}"
        );
        assert_eq!(refused.1["detail"], detail, "{body}");
    }
    // The row limit is reached: one seeded row gets a long title as its writer would store it.
    sqlx::query(
        "UPDATE pages SET title = $1, title_key = $2 \
         WHERE id = (SELECT id FROM pages WHERE parent_id = $3 AND title = 'Row' LIMIT 1)",
    )
    .bind("x".repeat(250))
    .bind("x".repeat(200))
    .bind(&s.db)
    .execute(fixture.database.pool())
    .await
    .unwrap();
    let cut = query(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&title, "asc")}}),
    )
    .await;
    assert_eq!(
        problem(&cut),
        (
            StatusCode::UNPROCESSABLE_ENTITY,
            Some("database_query_unsupported")
        )
    );
    assert!(
        cut.1["detail"]
            .as_str()
            .unwrap()
            .contains("a key cut at 200 characters"),
        "{}",
        cut.1
    );
}

/// Spec 9.12: a large database searches on the SQL engine: the words of the title, and the
/// shown columns that contain the term.
#[tokio::test]
async fn a_large_database_searches_titles_and_shown_columns_by_word() {
    let fixture = Fixture::new().await;
    let s = large(&fixture).await;
    let notes = fixture.property_id(&s.db, "Notes", "text", None).await;
    let rows = page(&fixture, &s.db, json!({"search": "r1"})).await;
    assert_eq!(names(&rows["rows"]), ["R1"]);
    let r1 = rows["rows"][0]["id"].as_str().unwrap().to_owned();
    let (status, _) = fixture
        .set_values(&s.db, &r1, json!({&notes: "Zebra crossing"}))
        .await;
    assert_eq!(status, StatusCode::OK);
    let hidden = json!({"columns": [{"property_id": notes, "width": 200, "hidden": true}]});
    for (body, found) in [
        (json!({"search": "zebra cross"}), vec!["R1"]),
        (json!({"search": "ZEB"}), vec!["R1"]),
        (json!({"search": "ebra"}), vec![]),
        (json!({"search": "zebra", "config": hidden}), vec![]),
    ] {
        let rows = page(&fixture, &s.db, body.clone()).await;
        assert_eq!(names(&rows["rows"]), found, "{body}");
        assert_eq!(rows["total"], json!(found.len()), "{body}");
    }
}

#[tokio::test]
async fn a_large_database_waiting_for_keys_or_stored_values_answers_indexing() {
    let fixture = Fixture::new().await;
    let s = large(&fixture).await;
    let double = fixture
        .property_id(
            &s.db,
            "Double",
            "formula",
            Some(json!({"expression": "prop(\"Score\") * 2"})),
        )
        .await;
    let indexing = (StatusCode::SERVICE_UNAVAILABLE, Some("database_indexing"));

    let unstored = query(
        &fixture,
        &s.db,
        json!({"config": {"sorts": sort(&double, "asc")}}),
    )
    .await;
    assert_eq!(problem(&unstored), indexing, "{}", unstored.1);
    set_keys_ready(&fixture, &s.db, false).await;
    let refused = query(&fixture, &s.db, json!({})).await;
    assert_eq!(problem(&refused), indexing, "{}", refused.1);
    assert_eq!(
        refused.1["detail"],
        "This database is being indexed. Try again in a minute."
    );
}
