//! Stored formula and rollup values (spec 2026-11-24 sections 5.2, 9.10 and 9.12): after each
//! event that can change a value, every stored value of a usable property equals what a read
//! computes, a read that uses the stored values returns what a read that computes every value
//! returns, and a view query over the column runs on the SQL engine exactly when the values are
//! usable.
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
/// for any reader; and the reads that use stored values return what reads that compute return.
async fn assert_stored(f: &Fixture, label: &str) {
    for tz in ["UTC", "Europe/Budapest", "Pacific/Kiritimati"] {
        let mismatches = repository(f)
            .computed_value_mismatches(f.workspace_id.parse().unwrap(), tz)
            .await
            .unwrap();
        assert!(mismatches.is_empty(), "{label} ({tz}): {mismatches:#?}");
        assert_reads_compute(f, label, tz).await;
    }
}

/// The first page of `POST …/query` of `db` in `tz`, and `GET …/rows/{id}` of each of its rows.
/// Formulas and rollups that are never stored are left out: they read the clock.
async fn reads(f: &Fixture, db: &str, tz: &str) -> Value {
    let mut page = f
        .ok(
            "POST",
            &format!("databases/{db}/query"),
            Some(json!({"tz": tz, "limit": 200})),
        )
        .await;
    let stored: Vec<String> = sqlx::query_scalar(
        "SELECT property_id FROM page_computed_properties WHERE database_id = $1",
    )
    .bind(db)
    .fetch_all(f.database.pool())
    .await
    .unwrap();
    let detail = f.database(db).await;
    let unstored: Vec<String> = detail["properties"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|p| ["formula", "rollup"].contains(&p["type"].as_str().unwrap()))
        .map(|p| id_of(p).to_owned())
        .filter(|id| !stored.contains(id))
        .collect();
    let strip = |row: &mut Value| {
        for id in &unstored {
            row["values"].as_object_mut().unwrap().remove(id);
        }
    };
    let mut rows = Vec::new();
    for row in page["rows"].as_array_mut().unwrap() {
        strip(row);
        let id = row["id"].as_str().unwrap();
        let tz = tz.replace('/', "%2F");
        let mut read = f
            .ok("GET", &format!("databases/{db}/rows/{id}?tz={tz}"), None)
            .await;
        strip(&mut read["row"]);
        rows.push(read);
    }
    json!({"page": page, "rows": rows})
}

/// [`reads`] of each live database of the workspace with stored values, against the same reads
/// while its properties are not ready (so every value is computed).
async fn assert_reads_compute(f: &Fixture, label: &str, tz: &str) {
    let databases: Vec<String> = sqlx::query_scalar(
        "SELECT DISTINCT p.database_id FROM page_computed_properties p \
         JOIN pages ON pages.id = p.database_id \
         WHERE pages.workspace_id = $1 AND pages.deleted_at IS NULL ORDER BY p.database_id",
    )
    .bind(&f.workspace_id)
    .fetch_all(f.database.pool())
    .await
    .unwrap();
    for db in databases {
        let stored = reads(f, &db, tz).await;
        let ready: Vec<(String, i64)> = sqlx::query_as(
            "SELECT property_id, ready FROM page_computed_properties WHERE database_id = $1",
        )
        .bind(&db)
        .fetch_all(f.database.pool())
        .await
        .unwrap();
        set_ready(f, &db, 0).await;
        let computed = reads(f, &db, tz).await;
        for (property, ready) in ready {
            sqlx::query("UPDATE page_computed_properties SET ready = $1 WHERE property_id = $2")
                .bind(ready)
                .bind(property)
                .execute(f.database.pool())
                .await
                .unwrap();
        }
        assert_eq!(stored, computed, "{label} ({tz}): reads of {db}");
    }
}

async fn set_ready(f: &Fixture, db: &str, ready: i64) {
    sqlx::query("UPDATE page_computed_properties SET ready = $1 WHERE database_id = $2")
        .bind(ready)
        .bind(db)
        .execute(f.database.pool())
        .await
        .unwrap();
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
async fn a_formula_sort_and_a_rollup_filter_give_the_same_pages_on_both_engines() {
    let f = Fixture::new().await;
    let target = f.create_database("Orders").await;
    let amount = f.property_id(&target, "Amount", "number", None).await;
    let name = id_of(property(&f.database(&target).await, "Name")).to_owned();
    let db = f.create_database("Scores").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let orders = f
        .property_id(
            &db,
            "Orders",
            "relation",
            Some(json!({"database_id": target, "limit": "none", "two_way": false})),
        )
        .await;
    let total = rollup(&f, &db, "Total", &orders, &amount, "sum").await;
    let titles = rollup(&f, &db, "Titles", &orders, &name, "show_unique").await;
    let score = formula(&f, &db, "Score", "prop(\"N\") % 7").await;
    let mut targets = Vec::new();
    for at in 0..8 {
        targets.push(
            row(
                &f,
                &target,
                &format!("Order {at}"),
                json!({&amount: at * 3}),
            )
            .await,
        );
    }
    for at in 0..30_usize {
        let links: Vec<&String> = (0..at % 3).map(|k| &targets[(at + k * 5) % 8]).collect();
        row(
            &f,
            &db,
            &format!("Row {at}"),
            json!({&n: (at * 13) % 23, &orders: links}),
        )
        .await;
    }
    let view = id_of(
        &f.add_view(
            &db,
            "Scored",
            "table",
            Some(json!({
                "filter": {"op": "and", "children": [
                    {"property_id": total, "operator": ">", "value": 4},
                ]},
                "sorts": [
                    {"property_id": score, "direction": "desc"},
                    {"property_id": titles, "direction": "asc"},
                ],
                "calculations": {&total: "sum", &titles: "count_unique"},
            })),
        )
        .await,
    )
    .to_owned();
    job(&f).await;
    let body = json!({"view_id": view, "limit": 7});
    let pages = async || {
        let mut pages = Vec::new();
        let mut body = body.clone();
        loop {
            let (status, mut page) = f
                .call("POST", &format!("databases/{db}/query"), Some(body.clone()))
                .await;
            assert!(status.is_success(), "{status} {page}");
            let next = page["next_cursor"].take();
            pages.push(page);
            if next.is_null() {
                return pages;
            }
            body["cursor"] = next;
        }
    };
    assert_eq!(query(&f, &db, &view).await.0, "sql");
    let sql = pages().await;
    mark(&f, &score, id_of(&sql[0]["rows"][0])).await;
    assert_eq!(query(&f, &db, &view).await.0, "memory");
    let memory = pages().await;
    assert!(sql.len() > 1, "more than one page");
    assert_eq!(sql, memory, "the same pages, totals and footers");
}

async fn rollup(
    f: &Fixture,
    db: &str,
    name: &str,
    relation: &str,
    target: &str,
    function: &str,
) -> String {
    f.property_id(
        db,
        name,
        "rollup",
        Some(json!({
            "relation_property_id": relation,
            "target_property_id": target,
            "function": function,
        })),
    )
    .await
}

/// The synced relation property of a two-way relation, on the target database.
async fn synced(f: &Fixture, target: &str) -> String {
    let detail = f.database(target).await;
    detail["properties"]
        .as_array()
        .unwrap()
        .iter()
        .find(|property| property["type"] == "relation")
        .map(|property| id_of(property).to_owned())
        .unwrap()
}

#[tokio::test]
async fn rollups_and_relation_formulas_follow_their_related_rows() {
    let f = Fixture::new().await;
    let target = f.create_database("Orders").await;
    let amount = f.property_id(&target, "Amount", "number", None).await;
    let name = id_of(property(&f.database(&target).await, "Name")).to_owned();
    let main = f.create_database("Customers").await;
    let orders = f
        .property_id(
            &main,
            "Orders",
            "relation",
            Some(json!({"database_id": target, "limit": "none", "two_way": true})),
        )
        .await;
    let back = synced(&f, &target).await;
    let total = rollup(&f, &main, "Total", &orders, &amount, "sum").await;
    let titles = rollup(&f, &main, "Titles", &orders, &name, "show_original").await;
    let latest = rollup(&f, &main, "Latest", &orders, &amount, "max").await;
    let linked = formula(
        &f,
        &main,
        "Linked",
        "prop(\"Orders\").length() * 100 + prop(\"Total\")",
    )
    .await;
    let a = row(&f, &target, "Anvil", json!({&amount: 5})).await;
    let b = row(&f, &target, "Bolt", json!({&amount: 2})).await;
    let c = row(&f, &target, "Crate", json!({&amount: 9})).await;
    let x = row(&f, &main, "Xena", json!({&orders: [&a, &b]})).await;
    let y = row(&f, &main, "Yuri", json!({&orders: [&c]})).await;
    row(&f, &main, "Zoe", json!({})).await;
    let view = id_of(
        &f.add_view(
            &main,
            "Big customers",
            "table",
            Some(json!({
                "filter": {"op": "and", "children": [
                    {"property_id": total, "operator": ">=", "value": 1},
                    {"property_id": titles, "operator": "is_not_empty", "value": null},
                ]},
                "sorts": [
                    {"property_id": linked, "direction": "desc"},
                    {"property_id": titles, "direction": "asc"},
                ],
                "calculations": {&titles: "count_values", &latest: "max", &total: "sum"},
            })),
        )
        .await,
    )
    .to_owned();

    check(&f, "before the job", &main, &view, "memory").await;
    job(&f).await;
    for property in [&total, &titles, &latest, &linked] {
        assert!(usable(&f, &main, property).await, "stored after the job");
    }
    check(&f, "after the job", &main, &view, "sql").await;

    // A link of the row's own relation cell: stored in the write's transaction.
    set(&f, &main, &y, json!({&orders: [&c, &a]})).await;
    check(&f, "link a page", &main, &view, "sql").await;
    set(&f, &main, &y, json!({&orders: [&a, &c]})).await;
    check(&f, "reorder the links", &main, &view, "sql").await;
    set(&f, &main, &y, json!({&orders: [&c]})).await;
    check(&f, "unlink a page", &main, &view, "sql").await;

    // Writes of a related row mark the rows that link to it, until the job.
    set(&f, &target, &a, json!({&amount: 40})).await;
    check(&f, "edit a related value", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "edit a related value, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    rename(&f, &b, "Bracket").await;
    check(&f, "rename a related row", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "rename a related row, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    f.trash_page(&a).await;
    check(&f, "trash a related row", &main, &view, "memory").await;
    job(&f).await;
    check(&f, "trash a related row, then the job", &main, &view, "sql").await;
    f.restore_page(&a).await;
    check(&f, "restore a related row", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "restore a related row, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    set(&f, &target, &c, json!({&back: [&x, &y]})).await;
    check(&f, "link from the other side", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "link from the other side, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    row(&f, &target, "Drill", json!({&amount: 1, &back: [&x]})).await;
    check(&f, "a new related row", &main, &view, "memory").await;
    job(&f).await;
    check(&f, "a new related row, then the job", &main, &view, "sql").await;
    row(&f, &target, "Easel", json!({&amount: 3})).await;
    check(&f, "a new row that nothing links to", &main, &view, "sql").await;

    // Config changes of the rollup, the relation's target or the rolled-up property.
    patch_property(
        &f,
        &main,
        &latest,
        json!({"config": {"relation_property_id": orders, "target_property_id": amount, "function": "min"}}),
    )
    .await;
    check(&f, "change a rollup function", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "change a rollup function, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    patch_property(
        &f,
        &target,
        &amount,
        json!({"config": {"format": "percent"}}),
    )
    .await;
    check(&f, "change the rolled-up config", &main, &view, "memory").await;
    job(&f).await;
    check(
        &f,
        "change the rolled-up config, then the job",
        &main,
        &view,
        "sql",
    )
    .await;
    f.ok(
        "DELETE",
        &format!("databases/{target}/properties/{amount}"),
        None,
    )
    .await;
    job(&f).await;
    assert!(
        !usable(&f, &main, &total).await,
        "a rollup of a deleted property"
    );
    check(&f, "delete the rolled-up property", &main, &view, "memory").await;
    assert!(
        usable(&f, &main, &titles).await,
        "the other rollup stays stored"
    );
}

#[tokio::test]
async fn a_rollup_over_a_private_database_is_never_stored() {
    let f = Fixture::new().await;
    let page = f
        .create_page(json!({"kind": "database", "title": "Mine", "private": true}))
        .await;
    let target = id_of(&page).to_owned();
    let space: Option<String> = sqlx::query_scalar("SELECT teamspace_id FROM pages WHERE id = $1")
        .bind(&target)
        .fetch_one(f.database.pool())
        .await
        .unwrap();
    assert_eq!(space, None, "a private database");
    let amount = f.property_id(&target, "Amount", "number", None).await;
    let main = f.create_database("Shared").await;
    let orders = f
        .property_id(
            &main,
            "Orders",
            "relation",
            Some(json!({"database_id": target, "limit": "none", "two_way": false})),
        )
        .await;
    let total = rollup(&f, &main, "Total", &orders, &amount, "sum").await;
    let count = formula(&f, &main, "Count", "prop(\"Orders\").length()").await;
    let a = row(&f, &target, "Secret", json!({&amount: 5})).await;
    row(&f, &main, "Xena", json!({&orders: [&a]})).await;
    job(&f).await;
    for property in [&total, &count] {
        assert!(
            !usable(&f, &main, property).await,
            "{property} is not stored"
        );
        let view = id_of(
            &f.add_view(
                &main,
                property,
                "table",
                Some(json!({"sorts": [{"property_id": property, "direction": "asc"}]})),
            )
            .await,
        )
        .to_owned();
        assert_eq!(query(&f, &main, &view).await.0, "memory", "{property}");
    }
}

/// Replaces the stored value of `property` of `row`, as a value only the stored table holds.
async fn plant(f: &Fixture, property: &str, row: &str, value: &str) {
    let changed = sqlx::query(
        "UPDATE page_computed_values SET value_json = $1 WHERE property_id = $2 AND page_id = $3",
    )
    .bind(value)
    .bind(property)
    .bind(row)
    .execute(f.database.pool())
    .await
    .unwrap()
    .rows_affected();
    assert_eq!(changed, 1, "{row} has a stored value of {property}");
}

/// The value of `property` in `row`, through `POST …/query` and through `GET …/rows/{row}`.
async fn read_both(f: &Fixture, db: &str, row: &str, property: &str, tz: &str) -> (Value, Value) {
    let page = f
        .ok(
            "POST",
            &format!("databases/{db}/query"),
            Some(json!({"tz": tz, "limit": 200})),
        )
        .await;
    let listed = page["rows"]
        .as_array()
        .unwrap()
        .iter()
        .find(|candidate| candidate["id"] == row)
        .unwrap()["values"][property]
        .clone();
    let tz = tz.replace('/', "%2F");
    let single = f
        .ok("GET", &format!("databases/{db}/rows/{row}?tz={tz}"), None)
        .await["row"]["values"][property]
        .clone();
    (listed, single)
}

#[tokio::test]
async fn a_read_uses_the_stored_value_unless_its_row_is_marked() {
    let f = Fixture::new().await;
    let db = f.create_database("Tasks").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let double = formula(&f, &db, "Double", "prop(\"N\") * 2").await;
    let first = row(&f, &db, "First", json!({&n: 1})).await;
    let second = row(&f, &db, "Second", json!({&n: 2})).await;
    job(&f).await;
    assert!(usable(&f, &db, &double).await, "Double is stored");

    plant(&f, &double, &first, "999").await;
    assert_eq!(
        read_both(&f, &db, &first, &double, "UTC").await,
        (json!(999), json!(999)),
        "a current stored value is read, not computed"
    );
    mark(&f, &double, &first).await;
    assert_eq!(
        read_both(&f, &db, &first, &double, "UTC").await,
        (json!(2.0), json!(2.0)),
        "a marked row is computed"
    );
    assert_eq!(
        read_both(&f, &db, &second, &double, "UTC").await,
        (json!(4.0), json!(4.0)),
        "the other row of the property"
    );
}

#[tokio::test]
async fn a_property_that_is_not_ready_or_changed_is_computed() {
    let f = Fixture::new().await;
    let db = f.create_database("Tasks").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let double = formula(&f, &db, "Double", "prop(\"N\") * 2").await;
    let first = row(&f, &db, "First", json!({&n: 1})).await;
    job(&f).await;

    plant(&f, &double, &first, "999").await;
    set_ready(&f, &db, 0).await;
    assert_eq!(
        read_both(&f, &db, &first, &double, "UTC").await,
        (json!(2.0), json!(2.0)),
        "a property that is not ready is computed"
    );
    set_ready(&f, &db, 1).await;
    assert_eq!(
        read_both(&f, &db, &first, &double, "UTC").await,
        (json!(999), json!(999)),
        "ready again, the stored value is read"
    );
    patch_property(
        &f,
        &db,
        &double,
        json!({"config": {"expression": "prop(\"N\") * 3"}}),
    )
    .await;
    assert_eq!(
        read_both(&f, &db, &first, &double, "UTC").await,
        (json!(3.0), json!(3.0)),
        "a changed expression is computed before the job stores it"
    );
}

#[tokio::test]
async fn a_volatile_formula_is_computed_in_the_zone_of_the_read() {
    let f = Fixture::new().await;
    let db = f.create_database("Diary").await;
    let n = f.property_id(&db, "N", "number", None).await;
    let double = formula(&f, &db, "Double", "prop(\"N\") * 2").await;
    let today = formula(&f, &db, "Today", "format(today())").await;
    let entry = row(&f, &db, "Entry", json!({&n: 1})).await;
    job(&f).await;
    assert!(usable(&f, &db, &double).await, "Double is stored");
    plant(&f, &double, &entry, "999").await;

    // UTC+14 and UTC-11 are 25 hours apart: their dates always differ.
    let east = read_both(&f, &db, &entry, &today, "Pacific/Kiritimati").await;
    let west = read_both(&f, &db, &entry, &today, "Pacific/Pago_Pago").await;
    assert_eq!(east.0, east.1, "the page and the row agree");
    assert_eq!(west.0, west.1, "the page and the row agree");
    assert!(east.0.is_string(), "a date: {east:?}");
    assert_ne!(east.0, west.0, "two zones give two dates");
    assert_eq!(
        read_both(&f, &db, &entry, &double, "Pacific/Kiritimati").await,
        (json!(999), json!(999)),
        "the stored formula of the same row is read"
    );
}

/// A property delete removes its values in batches of 1,000 outside the global transaction: more
/// than two batches of plain values and of stored formula values all go.
#[tokio::test]
async fn deleting_a_property_removes_its_values_in_batches() {
    let f = Fixture::new().await;
    let db = f.create_database("Big").await;
    let points = f.property_id(&db, "Points", "number", None).await;
    let double = formula(&f, &db, "Double", "prop(\"Points\") * 2").await;
    f.seed_rows(&db, 2_100).await;
    sqlx::query(
        "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_at) \
         SELECT id, $1, workspace_id, '3', 0 FROM pages WHERE parent_id = $2",
    )
    .bind(&points)
    .bind(&db)
    .execute(f.database.pool())
    .await
    .unwrap();
    job(&f).await;
    let count = async |table: &str, property: &str| -> i64 {
        f.database
            .scalar(&format!(
                "SELECT COUNT(*) FROM {table} WHERE property_id = '{property}'"
            ))
            .await
            .unwrap()
    };
    assert_eq!(count("page_property_values", &points).await, 2_100);
    assert_eq!(count("page_computed_values", &double).await, 2_100);

    for (property, table) in [
        (&double, "page_computed_values"),
        (&points, "page_property_values"),
    ] {
        let (status, body) = f
            .call(
                "DELETE",
                &format!("databases/{db}/properties/{property}"),
                None,
            )
            .await;
        assert!(status.is_success(), "{status} {body}");
        assert_eq!(count(table, property).await, 0, "{table}");
    }
    let detail = f.ok("GET", &format!("databases/{db}"), None).await;
    let names: Vec<&str> = detail["properties"]
        .as_array()
        .unwrap()
        .iter()
        .map(|p| p["name"].as_str().unwrap())
        .collect();
    assert_eq!(names, ["Name", "Tags"]);
}
