//! Sort and filter keys of stored values (spec 2026-11-24 section 5.3a): every write path stores
//! the keys of its value, and the `docs.cell_keys` job fills the keys that are missing.
use crate::database_fixture;

use database_fixture::{
    Fixture, assert_cell_keys, cell_key_mismatches, id_of, option_id, property,
};
use orbit_platform::Row;
use orbit_server::repositories::databases::DatabaseRepository;
use serde_json::json;

type Keys = (
    Option<f64>,
    Option<String>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
    Option<i64>,
);

async fn keys(fixture: &Fixture, row: &str, property: &str) -> Keys {
    let stored = sqlx::query(
        "SELECT num_key, text_key, date_key, date_end_key, date_day, keys_version \
         FROM page_property_values WHERE page_id = $1 AND property_id = $2",
    )
    .bind(row)
    .bind(property)
    .fetch_one(fixture.database.pool())
    .await
    .unwrap();
    (
        stored.get("num_key"),
        stored.get("text_key"),
        stored.get("date_key"),
        stored.get("date_end_key"),
        stored.get("date_day"),
        stored.get("keys_version"),
    )
}

async fn items(fixture: &Fixture, row: &str, property: &str) -> Vec<String> {
    sqlx::query_scalar(
        "SELECT item FROM page_property_items WHERE page_id = $1 AND property_id = $2 \
         ORDER BY position",
    )
    .bind(row)
    .bind(property)
    .fetch_all(fixture.database.pool())
    .await
    .unwrap()
}

struct Columns {
    text: String,
    /// The "AI" option of `stage`.
    stage_ai: String,
    score: String,
    stage: String,
    tags: String,
    due: String,
    owner: String,
    done: String,
    site: String,
}

async fn columns(f: &Fixture, db: &str) -> (Columns, String, String) {
    let options = json!({"options": [{"name": "Rust"}, {"name": "AI"}]});
    let stage = f
        .add_property(
            db,
            json!({"name": "Stage", "type": "select", "config": options}),
        )
        .await;
    let tags = f
        .add_property(
            db,
            json!({"name": "Tags", "type": "multi_select", "config": options}),
        )
        .await;
    let columns = Columns {
        stage_ai: option_id(&stage, "AI"),
        text: f.property_id(db, "Notes", "text", None).await,
        score: f.property_id(db, "Score", "number", None).await,
        stage: id_of(&stage).to_owned(),
        tags: id_of(&tags).to_owned(),
        due: f.property_id(db, "Due", "date", None).await,
        owner: f.property_id(db, "Owner", "person", None).await,
        done: f.property_id(db, "Done", "checkbox", None).await,
        site: f.property_id(db, "Site", "url", None).await,
    };
    (columns, option_id(&tags, "Rust"), option_id(&tags, "AI"))
}

#[tokio::test]
async fn every_write_path_stores_the_keys_of_its_value() {
    let f = Fixture::new().await;
    let check = async |label: &str| assert_cell_keys(&f.database, &f.workspace_id, label).await;
    let db = f.create_database("Keys").await;
    let (c, rust, ai) = columns(&f, &db).await;
    let owner = f.owner_id.to_string();
    let row = id_of(
        &f.add_row(
            &db,
            json!({"title": "A", "values": {
                &c.text: "Item 2", &c.score: 7.5, &c.stage: c.stage_ai, &c.tags: [ai, rust],
                &c.due: {"start": "2026-11-09", "end": "2026-11-10"}, &c.owner: [owner],
                &c.done: true, &c.site: "https://Orbit.test/v10",
            }}),
        )
        .await,
    )
    .to_owned();
    check("row create").await;
    let none = (None, None, None, None, None, Some(1));
    assert_eq!(
        keys(&f, &row, &c.text).await,
        (
            None,
            Some("item 00000000000000000002".into()),
            None,
            None,
            None,
            Some(1)
        )
    );
    assert_eq!(
        keys(&f, &row, &c.score).await,
        (Some(7.5), None, None, None, None, Some(1))
    );
    assert_eq!(
        keys(&f, &row, &c.stage).await,
        (None, Some(c.stage_ai.clone()), None, None, None, Some(1))
    );
    assert_eq!(keys(&f, &row, &c.tags).await, none);
    assert_eq!(items(&f, &row, &c.tags).await, [ai.clone(), rust.clone()]);
    assert_eq!(
        keys(&f, &row, &c.due).await,
        (
            None,
            None,
            Some(1_794_182_400_000),
            Some(1_794_268_800_000),
            Some(1),
            Some(1)
        )
    );
    assert_eq!(
        items(&f, &row, &c.owner).await,
        std::slice::from_ref(&owner)
    );
    assert_eq!(
        keys(&f, &row, &c.done).await,
        (Some(1.0), None, None, None, None, Some(1))
    );
    assert_eq!(
        keys(&f, &row, &c.site).await,
        (
            None,
            Some("https://orbit.test/v00000000000000000010".into()),
            None,
            None,
            None,
            Some(1)
        )
    );

    let (status, body) = f
        .set_values(
            &db,
            &row,
            json!({&c.tags: [rust], &c.due: {"start": "2026-11-09T14:00:00Z"}, &c.score: 3}),
        )
        .await;
    assert!(status.is_success(), "{body}");
    check("row values").await;
    assert_eq!(items(&f, &row, &c.tags).await, std::slice::from_ref(&rust));
    assert_eq!(
        keys(&f, &row, &c.due).await,
        (None, None, Some(1_794_232_800_000), None, Some(0), Some(1))
    );

    // Removing "Rust" clears the row's tags and its items.
    f.ok(
        "PATCH",
        &format!("databases/{db}/properties/{}", c.tags),
        Some(json!({"config": {"options": [{"id": ai, "name": "AI"}]}})),
    )
    .await;
    check("option removal").await;
    assert_eq!(items(&f, &row, &c.tags).await, Vec::<String>::new());
    let (status, body) = f.set_values(&db, &row, json!({&c.tags: [ai]})).await;
    assert!(status.is_success(), "{body}");

    // number → text and multi-select → select rewrite the keys under the new type.
    for (property, kind) in [(&c.score, "text"), (&c.tags, "select")] {
        f.ok(
            "PATCH",
            &format!("databases/{db}/properties/{property}"),
            Some(json!({"type": kind})),
        )
        .await;
        check(&format!("type change to {kind}")).await;
    }
    assert_eq!(
        keys(&f, &row, &c.score).await,
        (
            None,
            Some("00000000000000000003".into()),
            None,
            None,
            None,
            Some(1)
        )
    );
    assert_eq!(items(&f, &row, &c.tags).await, Vec::<String>::new());

    let template = f
        .ok(
            "POST",
            &format!("databases/{db}/templates"),
            Some(json!({"name": "Like A", "from_row_id": row})),
        )
        .await;
    check("template from a row").await;
    f.add_row(
        &db,
        json!({"title": "Templated", "template_id": id_of(&template)}),
    )
    .await;
    check("row from a template").await;

    f.ok(
        "POST",
        &format!("pages/{row}/duplicate"),
        Some(json!({"include_children": false})),
    )
    .await;
    check("row duplicate").await;
    f.ok("POST", &format!("pages/{db}/duplicate"), Some(json!({})))
        .await;
    check("database duplicate").await;

    let title = id_of(property(&f.database(&db).await, "Name")).to_owned();
    f.ok(
        "POST",
        &format!("databases/{db}/import"),
        Some(json!({
            "columns": [{"name": "Name", "target": {"property_id": title}},
                        {"name": "Notes", "target": {"property_id": c.text}},
                        {"name": "Done", "target": {"property_id": c.done}}],
            "rows": [["Imported", "Imported 10", "true"]],
        })),
    )
    .await;
    check("csv import").await;

    f.add_property(&db, json!({"name": "Key", "type": "unique_id"}))
        .await;
    check("unique id numbering").await;
}

#[tokio::test]
async fn the_job_fills_missing_keys_and_readiness_follows() {
    let f = Fixture::new().await;
    let db = f.create_database("Backfill").await;
    let (c, rust, ai) = columns(&f, &db).await;
    let mut rows = Vec::new();
    for at in 0..5 {
        let row = f
            .add_row(
                &db,
                json!({"title": format!("Row {at}"), "values": {
                    &c.text: format!("Item {at}"), &c.score: at, &c.tags: [&rust, &ai],
                    &c.due: {"start": "2026-11-09"},
                }}),
            )
            .await;
        rows.push(id_of(&row).to_owned());
    }
    let repository = DatabaseRepository::new((*f.database).clone());
    let database = db.parse().unwrap();
    assert!(repository.cell_keys_ready(database).await.unwrap());

    // As a row written before keys: no keys, no items, no version.
    sqlx::query(
        "UPDATE page_property_values SET num_key = NULL, text_key = NULL, date_key = NULL, \
         date_end_key = NULL, date_day = NULL, keys_version = NULL WHERE page_id <> $1",
    )
    .bind(&rows[0])
    .execute(f.database.pool())
    .await
    .unwrap();
    sqlx::query("DELETE FROM page_property_items")
        .execute(f.database.pool())
        .await
        .unwrap();
    // A select value whose option is gone (it cannot parse): it gets no key, once.
    sqlx::query(
        "UPDATE page_property_values SET value_json = '\"gone\"', keys_version = NULL \
         WHERE page_id = $1 AND property_id = $2",
    )
    .bind(&rows[0])
    .bind(&c.tags)
    .execute(f.database.pool())
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_at) \
         VALUES ($1, $2, $3, $4, 0)",
    )
    .bind(&rows[0])
    .bind(&c.stage)
    .bind(&f.workspace_id)
    .bind(json!("gone").to_string())
    .execute(f.database.pool())
    .await
    .unwrap();
    assert!(!repository.cell_keys_ready(database).await.unwrap());
    let missing = cell_key_mismatches(&f.database, &f.workspace_id).await;
    assert_eq!(missing.len(), 18, "{missing:#?}");

    let mut written = Vec::new();
    loop {
        let count = repository.fill_cell_keys().await.unwrap();
        if count == 0 {
            break;
        }
        written.push(count);
    }
    assert_eq!(written, [18], "one batch, the rows of one database");
    assert_cell_keys(&f.database, &f.workspace_id, "after the job").await;
    assert!(repository.cell_keys_ready(database).await.unwrap());
    assert_eq!(
        keys(&f, &rows[0], &c.stage).await,
        (None, None, None, None, None, Some(1)),
        "a value that does not parse is written without keys"
    );
    assert_eq!(
        items(&f, &rows[3], &c.tags).await,
        [rust.clone(), ai.clone()]
    );
    assert_eq!(
        repository.fill_cell_keys().await.unwrap(),
        0,
        "nothing left"
    );

    // Only live rows count.
    f.trash_page(&rows[1]).await;
    sqlx::query("UPDATE page_property_values SET keys_version = NULL WHERE page_id = $1")
        .bind(&rows[1])
        .execute(f.database.pool())
        .await
        .unwrap();
    assert!(repository.cell_keys_ready(database).await.unwrap());
}

/// Spec 9.12: the title writers store `pages.title_key`, and the job fills the keys of pages
/// written before them; until then the database is not ready.
#[tokio::test]
async fn title_keys_follow_the_title_and_the_job_fills_them() {
    let f = Fixture::new().await;
    let db = f.create_database("Titles").await;
    let row = id_of(&f.add_row(&db, json!({"title": "Item 2"})).await).to_owned();
    let title_key = async |page: &str| -> Option<String> {
        sqlx::query_scalar("SELECT title_key FROM pages WHERE id = $1")
            .bind(page)
            .fetch_one(f.database.pool())
            .await
            .unwrap()
    };
    assert_eq!(
        title_key(&row).await.as_deref(),
        Some("item 00000000000000000002")
    );
    let version = f.page(&row).await["version"].as_u64().unwrap();
    f.ok(
        "PATCH",
        &format!("pages/{row}"),
        Some(json!({"expected_version": version, "title": "Ünïcode 10"})),
    )
    .await;
    assert_eq!(
        title_key(&row).await.as_deref(),
        Some("ünïcode 00000000000000000010")
    );
    let copy = id_of(
        &f.ok("POST", &format!("pages/{row}/duplicate"), Some(json!({})))
            .await,
    )
    .to_owned();
    let copied: String = sqlx::query_scalar("SELECT title FROM pages WHERE id = $1")
        .bind(&copy)
        .fetch_one(f.database.pool())
        .await
        .unwrap();
    assert_eq!(
        title_key(&copy).await,
        Some(copied.to_lowercase().replace("10", "00000000000000000010"))
    );

    let repository = DatabaseRepository::new((*f.database).clone());
    let database = db.parse().unwrap();
    assert!(repository.cell_keys_ready(database).await.unwrap());
    sqlx::query("UPDATE pages SET title_key = NULL")
        .execute(f.database.pool())
        .await
        .unwrap();
    assert!(!repository.cell_keys_ready(database).await.unwrap());
    while repository.fill_cell_keys().await.unwrap() > 0 {}
    assert!(repository.cell_keys_ready(database).await.unwrap());
    assert_eq!(
        title_key(&row).await.as_deref(),
        Some("ünïcode 00000000000000000010")
    );
    assert_eq!(title_key(&db).await.as_deref(), Some("titles"));
}

/// Prints the plans of the readiness check and of the job's queries on a database with many
/// value rows (spec 5.3a: readiness is an index lookup).
/// `PLAN_ROWS=50000 cargo nextest run -p orbit-server --test it plans_of_the_key_queries --run-ignored only --no-capture`
#[tokio::test]
#[ignore = "prints query plans"]
async fn plans_of_the_key_queries() {
    let count: i64 = std::env::var("PLAN_ROWS").map_or(20_000, |rows| rows.parse().unwrap());
    let f = Fixture::new().await;
    let ready = f.create_database("Keyed").await;
    let backlog = f.create_database("Backlog").await;
    let mut properties = Vec::new();
    for (db, rows) in [(&ready, count), (&backlog, 200)] {
        f.seed_rows(db, rows).await;
        for name in ["A", "B", "C", "D", "E"] {
            let property = f.property_id(db, name, "number", None).await;
            let version = if *db == ready { "1" } else { "NULL" };
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, \
                 updated_at, num_key, keys_version) SELECT id, $1, workspace_id, '1', 0, 1, {version} \
                 FROM pages WHERE parent_id = $2"
            )))
            .bind(&property)
            .bind(db.as_str())
            .execute(f.database.pool())
            .await
            .unwrap();
            properties.push(property);
        }
    }
    f.database.execute("ANALYZE").await.unwrap();
    let explain = if orbit_platform::testing_postgres() {
        "EXPLAIN ANALYZE"
    } else {
        "EXPLAIN QUERY PLAN"
    };
    let keys_ready = |db: &str| {
        format!(
            "SELECT EXISTS (SELECT 1 FROM page_property_values \
             JOIN pages ON pages.id = page_property_values.page_id \
             WHERE page_property_values.property_id IN \
             (SELECT id FROM database_properties WHERE database_id = '{db}') \
             AND page_property_values.keys_version IS NULL AND pages.deleted_at IS NULL \
             AND NOT EXISTS (SELECT 1 FROM database_templates WHERE database_templates.page_id = pages.id))"
        )
    };
    let queries = [
        ("keys_ready (ready database)", keys_ready(&ready)),
        ("keys_ready (database with a backlog)", keys_ready(&backlog)),
        (
            "job: next database",
            "SELECT database_properties.workspace_id, database_properties.database_id \
             FROM page_property_values JOIN database_properties \
             ON database_properties.id = page_property_values.property_id \
             WHERE page_property_values.keys_version IS NULL LIMIT 1"
                .to_owned(),
        ),
        (
            "job: batch",
            format!(
                "SELECT page_property_values.page_id, page_property_values.property_id, \
                 page_property_values.value_json FROM page_property_values \
                 WHERE page_property_values.property_id IN \
                 (SELECT id FROM database_properties WHERE database_id = '{backlog}') \
                 AND page_property_values.keys_version IS NULL LIMIT 200"
            ),
        ),
    ];
    println!("{} value rows", count * 5 + 1000);
    for (label, sql) in queries {
        let rows = sqlx::query(sqlx::AssertSqlSafe(format!("{explain} {sql}")))
            .fetch_all(f.database.pool())
            .await
            .unwrap();
        println!("{label}:");
        for row in rows {
            let line: String = if orbit_platform::testing_postgres() {
                row.get(0)
            } else {
                row.get("detail")
            };
            println!("  {line}");
        }
    }
}
