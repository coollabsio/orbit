//! Stored formula and rollup values (spec 2026-11-24 sections 5.2 and 9.10): after each event
//! that can change a value, every stored value of a usable property equals what a read computes,
//! and a view query over the column runs on the SQL engine exactly when the values are usable.
use crate::database_fixture;

use database_fixture::{Fixture, id_of, option_id, property};
use orbit_platform::Id;
use orbit_server::repositories::databases::{ComputeScope, DatabaseQuery, DatabaseRepository};
use serde_json::{Value, json};

fn repository(f: &Fixture) -> DatabaseRepository {
    DatabaseRepository::new((*f.database).clone())
}

/// One run of `docs.computed_values`, as the worker runs it.
async fn job(f: &Fixture) {
    repository(f)
        .run_computed_values_job(&json!({}))
        .await
        .unwrap();
}

/// Every stored value of a usable property is what a read computes now, in any time zone and
/// for any reader.
async fn assert_stored(f: &Fixture, label: &str) {
    for tz in ["UTC", "Europe/Budapest", "Pacific/Kiritimati"] {
        let mismatches = repository(f)
            .computed_value_mismatches(f.workspace_id.parse().unwrap(), tz)
            .await
            .unwrap();
        assert!(mismatches.is_empty(), "{label} ({tz}): {mismatches:#?}");
    }
}

async fn usable(f: &Fixture, db: &str, property: &str) -> bool {
    repository(f)
        .computed_usable(db.parse().unwrap(), property.parse().unwrap())
        .await
        .unwrap()
}

/// The engine that answers the first page of `view`, and the page's row ids.
async fn query(f: &Fixture, db: &str, view: &str) -> (&'static str, Vec<String>) {
    let scope = ComputeScope::utc(f.workspace_id.parse().unwrap(), f.owner_id);
    let (page, engine) = repository(f)
        .query_view_engine(
            &scope,
            db.parse().unwrap(),
            DatabaseQuery {
                view_id: Some(view.parse::<Id>().unwrap()),
                limit: Some(200),
                ..DatabaseQuery::default()
            },
        )
        .await
        .unwrap();
    (
        engine,
        page.rows.iter().map(|row| row.id.to_string()).collect(),
    )
}

/// After an event: the stored values hold, and the view runs on `engine`.
async fn check(f: &Fixture, label: &str, db: &str, view: &str, engine: &str) {
    assert_stored(f, label).await;
    assert_eq!(query(f, db, view).await.0, engine, "{label}: the engine");
}

async fn formula(f: &Fixture, db: &str, name: &str, expression: &str) -> String {
    f.property_id(db, name, "formula", Some(json!({"expression": expression})))
        .await
}

async fn row(f: &Fixture, db: &str, title: &str, values: Value) -> String {
    id_of(
        &f.add_row(db, json!({"title": title, "values": values}))
            .await,
    )
    .to_owned()
}

async fn set(f: &Fixture, db: &str, row: &str, values: Value) {
    let (status, body) = f.set_values(db, row, values).await;
    assert!(status.is_success(), "{status} {body}");
}

async fn patch_property(f: &Fixture, db: &str, property: &str, body: Value) {
    f.ok(
        "PATCH",
        &format!("databases/{db}/properties/{property}"),
        Some(body),
    )
    .await;
}

async fn rename(f: &Fixture, page: &str, title: &str) {
    let version = f.page(page).await["version"].clone();
    f.ok(
        "PATCH",
        &format!("pages/{page}"),
        Some(json!({"expected_version": version, "title": title})),
    )
    .await;
}

/// A mark on one row of `property`, as a write the job has not seen leaves it.
async fn mark(f: &Fixture, property: &str, row: &str) {
    sqlx::query("INSERT INTO page_computed_dirty (property_id, page_id) VALUES ($1, $2)")
        .bind(property)
        .bind(row)
        .execute(f.database.pool())
        .await
        .unwrap();
}

#[tokio::test]
async fn stored_formulas_follow_every_write_of_their_row() {
    let f = Fixture::new().await;
    let db = f.create_database("Tasks").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let t = f.property_id(&db, "T", "text", None).await;
    let options = json!({"options": [{"name": "Low"}, {"name": "High"}]});
    let s = f.property_id(&db, "S", "select", Some(options)).await;
    let c = f.property_id(&db, "C", "checkbox", None).await;
    let detail = f.database(&db).await;
    let (low, high) = (
        option_id(property(&detail, "S"), "Low"),
        option_id(property(&detail, "S"), "High"),
    );
    let double = formula(&f, &db, "Double", "prop(\"N\") * 2").await;
    let label = formula(
        &f,
        &db,
        "Label",
        "prop(\"Name\") + \" \" + prop(\"T\") + \" \" + format(prop(\"S\"))",
    )
    .await;
    let ticked = formula(&f, &db, "Ticked", "prop(\"C\")").await;
    let first = row(
        &f,
        &db,
        "Alpha",
        json!({&n: 3, &t: "one", &s: low, &c: true}),
    )
    .await;
    let second = row(&f, &db, "Beta", json!({&n: 1, &t: "two", &s: high})).await;
    row(&f, &db, "Gamma", json!({&n: 5})).await;
    let view = id_of(
        &f.add_view(
            &db,
            "Doubled",
            "table",
            Some(json!({
                "filter": {"op": "and", "children": [
                    {"property_id": double, "operator": ">=", "value": 2},
                    {"property_id": ticked, "operator": "is", "value": false},
                ]},
                "sorts": [{"property_id": label, "direction": "desc"}],
                "calculations": {&double: "sum"},
            })),
        )
        .await,
    )
    .to_owned();

    check(&f, "before the job", &db, &view, "memory").await;
    job(&f).await;
    for property in [&double, &label, &ticked] {
        assert!(usable(&f, &db, property).await, "stored after the job");
    }
    check(&f, "after the job", &db, &view, "sql").await;

    // Writes of the row store its formulas in their own transaction.
    let delta = row(&f, &db, "Delta", json!({&n: 4, &t: "four"})).await;
    check(&f, "create a row", &db, &view, "sql").await;
    set(&f, &db, &second, json!({&n: 7, &s: low})).await;
    check(&f, "update values", &db, &view, "sql").await;
    set(&f, &db, &delta, json!({&t: null})).await;
    check(&f, "clear a value", &db, &view, "sql").await;
    rename(&f, &first, "Aleph").await;
    check(&f, "rename a row", &db, &view, "sql").await;
    f.trash_page(&delta).await;
    check(&f, "trash a row", &db, &view, "sql").await;
    f.restore_page(&delta).await;
    check(&f, "restore a row", &db, &view, "memory").await;
    job(&f).await;
    check(&f, "restore a row, then the job", &db, &view, "sql").await;
    mark(&f, &label, &first).await;
    check(&f, "a marked row", &db, &view, "memory").await;
    job(&f).await;
    check(&f, "a marked row, then the job", &db, &view, "sql").await;

    // A property no formula reads: the values stay usable.
    f.property_id(&db, "Other", "text", None).await;
    check(&f, "add another property", &db, &view, "sql").await;

    // Config changes leave the values unused until the job stores them again.
    patch_property(
        &f,
        &db,
        &double,
        json!({"config": {"expression": "prop(\"N\") * 3"}}),
    )
    .await;
    check(&f, "edit the expression", &db, &view, "memory").await;
    job(&f).await;
    check(&f, "edit the expression, then the job", &db, &view, "sql").await;
    patch_property(
        &f,
        &db,
        &s,
        json!({"config": {"options": [{"id": low, "name": "Lower"}, {"id": high, "name": "High"}]}}),
    )
    .await;
    check(&f, "rename an option", &db, &view, "memory").await;
    job(&f).await;
    check(&f, "rename an option, then the job", &db, &view, "sql").await;
    patch_property(&f, &db, &t, json!({"type": "number"})).await;
    check(&f, "change a read type", &db, &view, "memory").await;
    job(&f).await;
    check(&f, "change a read type, then the job", &db, &view, "sql").await;
    f.ok("DELETE", &format!("databases/{db}/properties/{c}"), None)
        .await;
    check(&f, "delete a read property", &db, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "delete a read property, then the job",
        &db,
        &view,
        "sql",
    )
    .await;

    // A formula that fails (it reads a deleted property) follows every property.
    f.property_id(&db, "Later", "text", None).await;
    check(
        &f,
        "add a property next to a failed formula",
        &db,
        &view,
        "memory",
    )
    .await;
}

#[tokio::test]
async fn volatile_and_reader_dependent_formulas_are_never_stored() {
    let f = Fixture::new().await;
    let db = f.create_database("Diary").await;
    let n = f.property_id(&db, "N", "number", None).await;
    f.property_id(&db, "When", "date", None).await;
    f.property_id(&db, "Who", "person", None).await;
    f.property_id(&db, "Created", "created_time", None).await;
    let never = [
        formula(&f, &db, "Now", "now()").await,
        formula(&f, &db, "Today", "format(today())").await,
        formula(&f, &db, "Year", "year(prop(\"When\"))").await,
        formula(&f, &db, "Day", "prop(\"When\")").await,
        formula(
            &f,
            &db,
            "Late",
            "dateBetween(now(), prop(\"When\"), \"days\") + prop(\"N\")",
        )
        .await,
        formula(&f, &db, "Names", "format(prop(\"Who\"))").await,
        formula(&f, &db, "Made", "format(prop(\"Created\"))").await,
    ];
    row(&f, &db, "Entry", json!({&n: 1})).await;
    job(&f).await;
    for property in &never {
        assert!(!usable(&f, &db, property).await, "{property} is not stored");
        let entries: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM page_computed_properties WHERE property_id = $1",
        )
        .bind(property)
        .fetch_one(f.database.pool())
        .await
        .unwrap();
        assert_eq!(entries, 0, "{property} has no stored state");
        let view = id_of(
            &f.add_view(
                &db,
                property,
                "table",
                Some(json!({"sorts": [{"property_id": property, "direction": "asc"}]})),
            )
            .await,
        )
        .to_owned();
        assert_eq!(query(&f, &db, &view).await.0, "memory", "{property}");
    }
}

#[tokio::test]
async fn a_formula_sort_and_filter_give_the_same_pages_on_both_engines() {
    let f = Fixture::new().await;
    let db = f.create_database("Scores").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let score = formula(&f, &db, "Score", "prop(\"N\") % 7").await;
    let tag = formula(&f, &db, "Tag", "if(prop(\"N\") > 10, \"big\", \"small\")").await;
    for at in 0..30 {
        row(&f, &db, &format!("Row {at}"), json!({&n: (at * 13) % 23})).await;
    }
    let view = id_of(
        &f.add_view(
            &db,
            "Scored",
            "table",
            Some(json!({
                "filter": {"op": "and", "children": [
                    {"property_id": tag, "operator": "equals", "value": "small"},
                ]},
                "sorts": [{"property_id": score, "direction": "desc"}],
            })),
        )
        .await,
    )
    .to_owned();
    job(&f).await;
    let (engine, sql) = query(&f, &db, &view).await;
    assert_eq!(engine, "sql");
    mark(&f, &score, &sql[0]).await;
    let (engine, memory) = query(&f, &db, &view).await;
    assert_eq!(engine, "memory");
    assert!(!sql.is_empty());
    assert_eq!(sql, memory, "the same rows in the same order");
}
