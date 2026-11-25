//! `GET …/databases/{id}` without rows, and `GET …/databases/{id}/rows/{row_id}`: one live row
//! with its computed values and related pages.

use crate::database_fixture;

use axum::http::StatusCode;
use database_fixture::{Fixture, id_of, problem};
use serde_json::{Value, json};

/// A "Tasks" database with a number "Score", a formula "Double" (`Score * 2`) and a relation
/// "Project" to a "Projects" database; one task "Write" (score 21, linked to "Apollo").
struct Tasks {
    tasks: String,
    projects: String,
    score: String,
    double: String,
    relation: String,
    apollo: String,
    write: String,
}

async fn tasks(fixture: &Fixture) -> Tasks {
    let tasks = fixture.create_database("Tasks").await;
    let projects = fixture.create_database("Projects").await;
    let score = fixture.property_id(&tasks, "Score", "number", None).await;
    let double = id_of(
        &fixture
            .add_property(
                &tasks,
                json!({"name": "Double", "type": "formula",
                       "config": {"expression": "prop(\"Score\") * 2"}}),
            )
            .await,
    )
    .to_owned();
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
    fixture.add_row(&projects, json!({"title": "Gemini"})).await;
    let write = id_of(
        &fixture
            .add_row(
                &tasks,
                json!({"title": "Write", "values": {&score: 21, &relation: [&apollo]}}),
            )
            .await,
    )
    .to_owned();
    Tasks {
        tasks,
        projects,
        score,
        double,
        relation,
        apollo,
        write,
    }
}

async fn get_row(fixture: &Fixture, db: &str, row: &str) -> (StatusCode, Value) {
    fixture
        .call("GET", &format!("databases/{db}/rows/{row}"), None)
        .await
}

#[tokio::test]
async fn get_database_has_no_rows_but_counts_them() {
    let fixture = Fixture::new().await;
    let t = tasks(&fixture).await;
    fixture.add_row(&t.tasks, json!({"title": "Ship"})).await;
    let trashed = id_of(&fixture.add_row(&t.tasks, json!({"title": "Old"})).await).to_owned();
    fixture.trash_page(&trashed).await;

    let detail = fixture
        .ok("GET", &format!("databases/{}", t.tasks), None)
        .await;
    assert_eq!(detail.get("rows"), None);
    assert_eq!(
        detail.get("related_pages"),
        None,
        "no template links a page"
    );
    assert_eq!(detail["database"]["row_count"], 2);
}

#[tokio::test]
async fn a_row_comes_with_its_computed_values_and_related_pages() {
    let fixture = Fixture::new().await;
    let t = tasks(&fixture).await;

    let (status, body) = get_row(&fixture, &t.tasks, &t.write).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert_eq!(body["row"]["id"], t.write.as_str());
    assert_eq!(body["row"]["title"], "Write");
    assert_eq!(body["row"]["values"][&t.score], 21.0);
    assert_eq!(body["row"]["values"][&t.double], 42.0);
    assert_eq!(body["row"]["values"][&t.relation], json!([&t.apollo]));
    assert_eq!(
        body["related_pages"],
        json!({&t.apollo: {"title": "Apollo", "icon": null, "database_id": t.projects}})
    );
    let page = fixture
        .ok(
            "POST",
            &format!("databases/{}/query", t.tasks),
            Some(json!({})),
        )
        .await;
    assert_eq!(
        body["row"], page["rows"][0],
        "the row as the query returns it"
    );
}

#[tokio::test]
async fn only_a_live_row_of_the_database_is_found() {
    let fixture = Fixture::new().await;
    let t = tasks(&fixture).await;
    let trashed = id_of(&fixture.add_row(&t.tasks, json!({"title": "Old"})).await).to_owned();
    fixture.trash_page(&trashed).await;
    fixture
        .ok(
            "POST",
            &format!("databases/{}/templates", t.tasks),
            Some(json!({"name": "Weekly"})),
        )
        .await;
    let detail = fixture
        .ok("GET", &format!("databases/{}", t.tasks), None)
        .await;
    let template = id_of(&detail["templates"][0]).to_owned();

    for (row, why) in [
        (trashed.as_str(), "a trashed row"),
        (template.as_str(), "a template"),
        (t.apollo.as_str(), "a row of another database"),
        (t.tasks.as_str(), "the database itself"),
        ("00000000-0000-7000-8000-000000000001", "an unknown id"),
        ("not-an-id", "no id"),
    ] {
        let response = get_row(&fixture, &t.tasks, row).await;
        assert_eq!(
            problem(&response),
            (StatusCode::NOT_FOUND, Some("page_not_found")),
            "{why}"
        );
    }
}

#[tokio::test]
async fn a_member_without_access_gets_not_found_as_for_the_database() {
    let fixture = Fixture::new().await;
    let (_, member) = fixture.add_member("member@example.com").await;
    let db = id_of(
        &fixture
            .create_page(json!({"kind": "database", "title": "Diary", "private": true}))
            .await,
    )
    .to_owned();
    let entry = id_of(&fixture.add_row(&db, json!({"title": "Entry"})).await).to_owned();

    for path in [
        format!("databases/{db}"),
        format!("databases/{db}/rows/{entry}"),
    ] {
        let response = fixture.call_as(&member, "GET", &path, None).await;
        assert_eq!(
            problem(&response),
            (StatusCode::NOT_FOUND, Some("page_not_found")),
            "{path}"
        );
    }
    let (status, own) = get_row(&fixture, &db, &entry).await;
    assert_eq!(status, StatusCode::OK, "{own}");
    assert_eq!(own["row"]["title"], "Entry");
}

#[tokio::test]
async fn a_row_reads_through_a_link_of_its_database_only() {
    let fixture = Fixture::new().await;
    let t = tasks(&fixture).await;
    let host = id_of(&fixture.create_page(json!({"title": "Host"})).await).to_owned();
    let linked = fixture
        .ok(
            "POST",
            &format!("databases/{}/links", t.tasks),
            Some(json!({"host_page_id": host})),
        )
        .await;
    let link = id_of(&linked["link"]).to_owned();

    let through = fixture
        .ok(
            "GET",
            &format!(
                "databases/{}/rows/{}?link={link}&tz=Europe/Budapest",
                t.tasks, t.write
            ),
            None,
        )
        .await;
    assert_eq!(through["row"]["title"], "Write");
    let other = fixture
        .call(
            "GET",
            &format!(
                "databases/{}/rows/{}?link=00000000-0000-7000-8000-000000000001",
                t.tasks, t.write
            ),
            None,
        )
        .await;
    assert_eq!(
        problem(&other),
        (StatusCode::NOT_FOUND, Some("database_link_not_found"))
    );
}
