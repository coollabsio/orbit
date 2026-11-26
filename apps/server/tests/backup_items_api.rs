use crate::database_fixture::with_rows;
use orbit_server::repositories::databases::lower_row_cap;

use std::sync::Arc;

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_platform::{
    AuthenticatedUser, BackupService, Id, LocalBlobStore, NewAttachmentReference, PasswordService,
    TestDatabase, TimestampMillis, UploadLimits, UploadService,
};
use orbit_server::auth_routes::CookieMode;
use orbit_server::backup_item_routes::{BackupItemState, backup_item_router};
use orbit_server::database_routes::{DatabaseState, database_router};
use orbit_server::page_file_routes::{PageFileState, page_file_router};
use orbit_server::page_routes::{PageState, page_router};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::repositories::page_files::PageFileRepository;
use orbit_server::task_routes::{TaskState, task_router};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use tower::ServiceExt;

const PNG: &[u8] = b"\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82";

struct Fixture {
    root: tempfile::TempDir,
    database: TestDatabase,
    identity: Arc<IdentityRepository>,
    uploads: UploadService,
    backups: BackupService,
    app: axum::Router,
    workspace_id: String,
    project_id: String,
    owner_id: Id,
    owner_cookie: String,
}

impl Fixture {
    /// Backups are encrypted with the app key, as on a real server.
    async fn new() -> Self {
        Self::with_app_key(Some(APP_KEY)).await
    }

    async fn with_app_key(app_key: Option<[u8; 32]>) -> Self {
        let root = tempfile::tempdir().unwrap();
        let database = TestDatabase::new().await.unwrap();
        let identity = Arc::new(IdentityRepository::new((*database).clone()));
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "operator-secret",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "operator-secret".to_owned(),
                    email: "owner@example.com".to_owned(),
                    display_name: "Owner".to_owned(),
                    password_hash: PasswordService::default()
                        .hash("correct horse battery")
                        .unwrap(),
                    workspace_name: "Orbit".to_owned(),
                    project_name: "General".to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        let attachments = root.path().join("attachments");
        let backups =
            BackupService::new(root.path().join("backups"), &attachments).with_app_key(app_key);
        let uploads = UploadService::new(
            (*database).clone(),
            Arc::new(LocalBlobStore::new(&attachments)),
            backups.attachment_mutations(),
            UploadLimits::default(),
        );
        let cookie_mode = CookieMode::secure();
        let app = page_router(PageState::new(Arc::clone(&identity), cookie_mode))
            .merge(page_file_router(PageFileState::new(
                Arc::clone(&identity),
                uploads.clone(),
                cookie_mode,
            )))
            .merge(task_router(TaskState::new(
                Arc::clone(&identity),
                cookie_mode,
            )))
            .merge(backup_item_router(BackupItemState::new(
                Arc::clone(&identity),
                Some(backups.clone()),
                uploads.clone(),
                cookie_mode,
            )))
            .merge(database_router(DatabaseState::new(
                Arc::clone(&identity),
                cookie_mode,
            )));
        Self {
            root,
            database,
            identity,
            uploads,
            backups,
            app,
            workspace_id: setup.workspace_id.to_string(),
            project_id: setup.project_id.to_string(),
            owner_id: setup.user_id,
            owner_cookie: format!("__Host-orbit_session={}", setup.session.token),
        }
    }

    async fn request(
        &self,
        cookie: &str,
        method: &str,
        uri: &str,
        body: Option<Value>,
    ) -> (StatusCode, Vec<u8>) {
        let builder = Request::builder()
            .method(method)
            .uri(uri)
            .header(header::COOKIE, cookie);
        let request = match body {
            Some(value) => builder
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(value.to_string())),
            None => builder.body(Body::empty()),
        }
        .unwrap();
        let response = self.app.clone().oneshot(request).await.unwrap();
        let status = response.status();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        (status, bytes.to_vec())
    }

    async fn call(&self, method: &str, uri: &str, body: Option<Value>) -> (StatusCode, Value) {
        self.call_as(&self.owner_cookie, method, uri, body).await
    }

    async fn call_as(
        &self,
        cookie: &str,
        method: &str,
        uri: &str,
        body: Option<Value>,
    ) -> (StatusCode, Value) {
        let (status, bytes) = self.request(cookie, method, uri, body).await;
        let value = serde_json::from_slice(&bytes).unwrap_or(Value::Null);
        (status, value)
    }

    fn pages_uri(&self) -> String {
        format!("/api/v1/workspaces/{}/pages", self.workspace_id)
    }

    fn database_uri(&self, path: &str) -> String {
        format!("/api/v1/workspaces/{}/databases/{path}", self.workspace_id)
    }

    /// `GET databases/{database}` with its rows added, see [`with_rows`].
    async fn database_detail(&self, database: &str) -> Value {
        let detail = self.database_ok("GET", database, None).await;
        let path = format!("{database}/query");
        with_rows(detail, |body| self.database_ok("POST", &path, Some(body))).await
    }

    /// A database call that must succeed; returns the body.
    async fn database_ok(&self, method: &str, path: &str, body: Option<Value>) -> Value {
        let (status, value) = self.call(method, &self.database_uri(path), body).await;
        assert!(status.is_success(), "{method} {path}: {status} {value}");
        value
    }

    /// A database with a `Priority` select (options `High`, `Low`), a `Done` checkbox, a second
    /// table view sorted and grouped by `Priority` with `Done` hidden, and two rows with values.
    /// Returns `(database id, priority id, done id, high option id)`.
    async fn create_database(&self, title: &str) -> (String, String, String, String) {
        let (status, page) = self
            .call(
                "POST",
                &self.pages_uri(),
                Some(json!({"kind": "database", "title": title})),
            )
            .await;
        assert_eq!(status, StatusCode::CREATED, "{page}");
        let db = page["id"].as_str().unwrap().to_owned();
        let priority = self
            .database_ok(
                "POST",
                &format!("{db}/properties"),
                Some(json!({"name": "Priority", "type": "select", "config": {"options": [{"name": "High"}, {"name": "Low"}]}})),
            )
            .await;
        let priority_id = priority["id"].as_str().unwrap().to_owned();
        let high = priority["config"]["options"][0]["id"]
            .as_str()
            .unwrap()
            .to_owned();
        let done = self
            .database_ok(
                "POST",
                &format!("{db}/properties"),
                Some(json!({"name": "Done", "type": "checkbox"})),
            )
            .await;
        let done_id = done["id"].as_str().unwrap().to_owned();
        self.database_ok(
            "POST",
            &format!("{db}/views"),
            Some(json!({"name": "By priority", "type": "board", "config": {
                "columns": [{"property_id": priority_id, "width": 120, "hidden": false}, {"property_id": done_id, "width": 80, "hidden": true}],
                "sorts": [{"property_id": priority_id, "direction": "desc"}],
                "group_by": priority_id,
            }})),
        )
        .await;
        for (title, values) in [
            ("First", json!({&priority_id: high, &done_id: true})),
            ("Second", json!({&priority_id: null, &done_id: false})),
        ] {
            self.database_ok(
                "POST",
                &format!("{db}/rows"),
                Some(json!({"title": title, "values": values})),
            )
            .await;
        }
        (db, priority_id, done_id, high)
    }

    fn backup_uri(&self, backup: &str) -> String {
        format!(
            "/api/v1/admin/backups/{backup}/workspaces/{}",
            self.workspace_id
        )
    }

    async fn create_page(&self, title: &str, parent: Option<&str>) -> String {
        let (status, page) = self
            .call(
                "POST",
                &self.pages_uri(),
                Some(json!({"title": title, "parent_id": parent})),
            )
            .await;
        assert_eq!(status, StatusCode::CREATED, "{page}");
        page["id"].as_str().unwrap().to_owned()
    }

    async fn page(&self, id: &str) -> Value {
        let (status, page) = self
            .call("GET", &format!("{}/{id}", self.pages_uri()), None)
            .await;
        assert_eq!(status, StatusCode::OK, "{page}");
        page
    }

    async fn update_page(&self, id: &str, changes: Value) {
        let mut body = changes;
        body["expected_version"] = self.page(id).await["version"].clone();
        let (status, page) = self
            .call("PATCH", &format!("{}/{id}", self.pages_uri()), Some(body))
            .await;
        assert_eq!(status, StatusCode::OK, "{page}");
    }

    async fn attach(&self, page: &str, name: &str, bytes: &[u8]) -> String {
        PageFileRepository::new((*self.database).clone(), self.uploads.clone())
            .create_from_bytes(
                self.workspace_id.parse().unwrap(),
                page.parse().unwrap(),
                self.owner_id,
                name,
                bytes,
                "test",
            )
            .await
            .unwrap()
            .url
    }

    async fn trash(&self, id: &str) {
        let version = self.page(id).await["version"].clone();
        let (status, body) = self
            .call(
                "DELETE",
                &format!("{}/{id}?expected_version={version}", self.pages_uri()),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    }

    async fn purge(&self, id: &str) {
        self.trash(id).await;
        let version: i64 = sqlx::query_scalar("SELECT version FROM pages WHERE id = $1")
            .bind(id)
            .fetch_one(self.database.pool())
            .await
            .unwrap();
        let (status, body) = self
            .call(
                "DELETE",
                &format!(
                    "{}/{id}/permanent?expected_version={version}",
                    self.pages_uri()
                ),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::NO_CONTENT, "{body}");
    }

    async fn status_id(&self, project: &str, name: &str) -> String {
        sqlx::query_scalar("SELECT id FROM task_statuses WHERE project_id = $1 AND name = $2")
            .bind(project)
            .bind(name)
            .fetch_one(self.database.pool())
            .await
            .unwrap()
    }

    async fn create_task(&self, project: &str, body: Value) -> Value {
        let mut body = body;
        body["project_id"] = json!(project);
        if body.get("status_id").is_none() {
            body["status_id"] = json!(self.status_id(project, "Todo").await);
        }
        let (status, task) = self
            .call(
                "POST",
                &format!("/api/v1/workspaces/{}/tasks", self.workspace_id),
                Some(body),
            )
            .await;
        assert_eq!(status, StatusCode::CREATED, "{task}");
        task
    }

    async fn backup(&self) -> String {
        self.backups.create(&self.database).await.unwrap().id
    }

    async fn restore(&self, backup: &str, body: Value) -> (StatusCode, Value) {
        self.call(
            "POST",
            &format!("{}/restore", self.backup_uri(backup)),
            Some(body),
        )
        .await
    }

    async fn add_member(&self, email: &str, admin: bool) -> (Id, String) {
        let id = Id::new_v7();
        let now = TimestampMillis::now();
        sqlx::query(
            "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) \
             VALUES ($1, $2, $3, 'Member', 'unused', $4, $5)",
        )
        .bind(id.to_string())
        .bind(email)
        .bind(email)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        sqlx::query(
            "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 0, $5, $6)",
        )
        .bind(Id::new_v7().to_string())
        .bind(&self.workspace_id)
        .bind(id.to_string())
        .bind(if admin { "admin" } else { "member" })
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        let session = self
            .identity
            .create_session(
                &AuthenticatedUser {
                    id,
                    email: email.to_owned(),
                    display_name: "Member".to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        (id, format!("__Host-orbit_session={}", session.token))
    }

    async fn audit_count(&self, resource: &str) -> i64 {
        sqlx::query_scalar(
            "SELECT COUNT(*) FROM audit_events WHERE action = 'backup.item_restored' AND resource_id = $1",
        )
        .bind(resource)
        .fetch_one(self.database.pool())
        .await
        .unwrap()
    }
}

const APP_KEY: [u8; 32] = [3; 32];

fn find<'a>(items: &'a Value, title: &str) -> &'a Value {
    items["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|item| item["title"] == title)
        .unwrap_or_else(|| panic!("{title} is not in {items}"))
}

fn titles(items: &Value) -> Vec<String> {
    let mut titles: Vec<String> = items["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["title"].as_str().unwrap().to_owned())
        .collect();
    titles.sort();
    titles
}

/// The id in a page file URL `/api/v1/workspaces/{ws}/pages/{page}/files/{file}`: `(page, file)`.
fn file_parts(url: &str) -> (String, String) {
    let parts: Vec<&str> = url.split('/').collect();
    (parts[6].to_owned(), parts[8].to_owned())
}

#[tokio::test]
async fn lists_the_workspaces_and_items_of_a_backup() {
    let fixture = Fixture::new().await;
    let alpha = fixture.create_page("Alpha plan", None).await;
    fixture.create_page("Beta notes", Some(&alpha)).await;
    let gamma = fixture.create_page("Gamma old", None).await;
    fixture.trash(&gamma).await;
    fixture
        .create_task(&fixture.project_id, json!({"title": "Fix login"}))
        .await;
    let backup = fixture.backup().await;
    let snapshot = fixture.backups.verify(&backup).await.unwrap();
    assert!(
        snapshot.manifest.encryption.is_some(),
        "the fixture's backups are encrypted"
    );
    fixture.create_page("Delta later", None).await;

    let (status, workspaces) = fixture
        .call(
            "GET",
            &format!("/api/v1/admin/backups/{backup}/workspaces"),
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{workspaces}");
    assert_eq!(
        workspaces["items"],
        json!([{"id": fixture.workspace_id, "name": "Orbit", "live": true}])
    );

    let items_uri = format!("{}/items", fixture.backup_uri(&backup));
    let (status, pages) = fixture
        .call("GET", &format!("{items_uri}?kind=page"), None)
        .await;
    assert_eq!(status, StatusCode::OK, "{pages}");
    assert_eq!(titles(&pages), ["Alpha plan", "Beta notes", "Gamma old"]);
    let alpha_item = find(&pages, "Alpha plan");
    assert_eq!(alpha_item["kind"], "page");
    assert_eq!(alpha_item["id"], alpha.as_str());
    assert_eq!(alpha_item["child_count"], 1);
    assert_eq!(alpha_item["parent_title"], Value::Null);
    assert_eq!(alpha_item["deleted"], false);
    assert!(alpha_item["updated_at"].as_i64().unwrap() > 0);
    assert_eq!(find(&pages, "Beta notes")["parent_title"], "Alpha plan");
    assert_eq!(find(&pages, "Gamma old")["deleted"], true);

    let (_, filtered) = fixture
        .call("GET", &format!("{items_uri}?kind=page&q=ALPHA"), None)
        .await;
    assert_eq!(titles(&filtered), ["Alpha plan"]);

    let (status, tasks) = fixture
        .call("GET", &format!("{items_uri}?kind=task&q=login"), None)
        .await;
    assert_eq!(status, StatusCode::OK, "{tasks}");
    assert_eq!(titles(&tasks), ["Fix login"]);
    let task = find(&tasks, "Fix login");
    assert_eq!(task["kind"], "task");
    assert_eq!(task["project_name"], "General");
    assert_eq!(task["number"], 1);
    assert_eq!(task["child_count"], 0);
    assert_eq!(task["parent_title"], Value::Null);

    let (status, missing_kind) = fixture.call("GET", &items_uri, None).await;
    assert_eq!(status, StatusCode::BAD_REQUEST, "{missing_kind}");
    let unknown_workspace = format!(
        "/api/v1/admin/backups/{backup}/workspaces/{}/items?kind=page",
        Id::new_v7()
    );
    let (status, body) = fixture.call("GET", &unknown_workspace, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(body["code"], "workspace_not_found");
    let unknown_backup = format!("/api/v1/admin/backups/{}/workspaces", Id::new_v7());
    let (status, body) = fixture.call("GET", &unknown_backup, None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(body["code"], "backup_not_found");
    let (status, body) = fixture
        .restore(
            &backup,
            json!({"kind": "page", "id": Id::new_v7().to_string(), "include_children": false}),
        )
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    assert_eq!(body["code"], "item_not_found");
}

#[tokio::test]
async fn only_installation_admins_may_browse_or_restore() {
    let fixture = Fixture::new().await;
    let page = fixture.create_page("Secret", None).await;
    let backup = fixture.backup().await;
    let (_, admin_cookie) = fixture.add_member("admin@example.com", true).await;
    for (method, uri, body) in [
        (
            "GET",
            format!("/api/v1/admin/backups/{backup}/workspaces"),
            None,
        ),
        (
            "GET",
            format!("{}/items?kind=page", fixture.backup_uri(&backup)),
            None,
        ),
        (
            "POST",
            format!("{}/restore", fixture.backup_uri(&backup)),
            Some(json!({"kind": "page", "id": page, "include_children": false})),
        ),
    ] {
        let (status, problem) = fixture
            .call_as(&admin_cookie, method, &uri, body.clone())
            .await;
        assert_eq!(status, StatusCode::FORBIDDEN, "{uri}");
        assert_eq!(problem["code"], "installation_admin_required");
        let (status, _) = fixture.call_as("", method, &uri, body).await;
        assert_eq!(status, StatusCode::UNAUTHORIZED, "{uri}");
    }
    let pages: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM pages")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(pages, 1);
}

#[tokio::test]
async fn a_page_with_a_sub_page_and_a_file_restores_as_a_copy_under_its_live_parent() {
    let fixture = Fixture::new().await;
    let parent = fixture.create_page("Parent", None).await;
    let root = fixture.create_page("Root", Some(&parent)).await;
    let child = fixture.create_page("Child", Some(&root)).await;
    let file_url = fixture.attach(&root, "pixel.png", PNG).await;
    let content = json!([
        {"type": "image", "props": {"url": file_url}},
        {"type": "paragraph", "content": [
            {"type": "link", "href": format!("/docs/{child}"), "content": [{"type": "text", "text": "child", "styles": {}}]}
        ]},
        {"type": "paragraph", "content": [{"type": "text", "text": "old words", "styles": {}}]}
    ]);
    fixture
        .update_page(
            &root,
            json!({"content": content, "cover_url": file_url, "icon": "📘"}),
        )
        .await;
    let backup = fixture.backup().await;
    fixture
        .update_page(&root, json!({"title": "Root changed", "content": []}))
        .await;

    let (status, restored) = fixture
        .restore(
            &backup,
            json!({"kind": "page", "id": root, "include_children": true}),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let new_root = restored["id"].as_str().unwrap().to_owned();
    assert_ne!(new_root, root);
    assert_eq!(restored["kind"], "page");
    assert_eq!(restored["title"], "Root (restored)");
    assert_eq!(restored["path"], format!("/docs/{new_root}"));
    assert_eq!(restored["missing_files"], 0);

    let copy = fixture.page(&new_root).await;
    assert_eq!(copy["title"], "Root (restored)");
    assert_eq!(copy["parent_id"], parent.as_str());
    assert_eq!(copy["icon"], "📘");
    let new_file_url = copy["content"][0]["props"]["url"]
        .as_str()
        .unwrap()
        .to_owned();
    assert_ne!(new_file_url, file_url);
    let (file_page, _) = file_parts(&new_file_url);
    assert_eq!(file_page, new_root);
    assert_eq!(copy["cover_url"], new_file_url.as_str());
    assert_eq!(copy["content"][2]["content"][0]["text"], "old words");

    let (status, pages) = fixture.call("GET", &fixture.pages_uri(), None).await;
    assert_eq!(status, StatusCode::OK);
    let new_child = pages["items"]
        .as_array()
        .unwrap()
        .iter()
        .find(|page| page["parent_id"] == new_root.as_str())
        .unwrap();
    assert_eq!(new_child["title"], "Child");
    let new_child = new_child["id"].as_str().unwrap();
    assert_ne!(new_child, child);
    assert_eq!(
        copy["content"][1]["content"][0]["href"],
        format!("/docs/{new_child}")
    );

    let (status, bytes) = fixture
        .request(&fixture.owner_cookie, "GET", &new_file_url, None)
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(bytes, PNG);
    // The copy shares the live blob.
    let blobs: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM attachment_blobs")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(blobs, 1);

    let original = fixture.page(&root).await;
    assert_eq!(original["title"], "Root changed");
    assert_eq!(original["content"], json!([]));
    assert_eq!(fixture.page(&child).await["parent_id"], root.as_str());
    assert_eq!(fixture.audit_count(&new_root).await, 1);
}

#[tokio::test]
async fn a_page_purged_after_the_backup_restores_with_its_file_from_the_snapshot() {
    let fixture = Fixture::new().await;
    let parent = fixture.create_page("Folder", None).await;
    let page = fixture.create_page("Gone", Some(&parent)).await;
    let file_url = fixture.attach(&page, "pixel.png", PNG).await;
    fixture
        .update_page(
            &page,
            json!({"content": [{"type": "image", "props": {"url": file_url}}]}),
        )
        .await;
    let backup = fixture.backup().await;
    fixture.purge(&page).await;
    fixture.purge(&parent).await;
    // Reconcile removed the unused blob from the live store too.
    let storage_key: String = sqlx::query_scalar("SELECT storage_key FROM attachment_blobs")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM attachment_blobs")
        .execute(fixture.database.pool())
        .await
        .unwrap();
    std::fs::remove_file(fixture.root.path().join("attachments").join(&storage_key)).unwrap();

    let (status, items) = fixture
        .call(
            "GET",
            &format!("{}/items?kind=page&q=gone", fixture.backup_uri(&backup)),
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(titles(&items), ["Gone"]);

    let (status, restored) = fixture
        .restore(
            &backup,
            json!({"kind": "page", "id": page, "include_children": false}),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    assert_eq!(restored["missing_files"], 0);
    let copy = fixture.page(restored["id"].as_str().unwrap()).await;
    // The old parent is gone: the copy goes to the top level of the teamspace.
    assert_eq!(copy["parent_id"], Value::Null);
    assert!(copy["teamspace_id"].is_string());
    let new_file_url = copy["content"][0]["props"]["url"].as_str().unwrap();
    let (status, bytes) = fixture
        .request(&fixture.owner_cookie, "GET", new_file_url, None)
        .await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(bytes, PNG);
}

#[tokio::test]
async fn a_database_restores_with_its_properties_views_rows_and_values() {
    let fixture = Fixture::new().await;
    let (db, priority_id, done_id, high) = fixture.create_database("Tasks").await;
    // A linked view block's views are the link's, not the database's.
    let host = fixture.create_page("Host", None).await;
    let linked = fixture
        .database_ok(
            "POST",
            &format!("{db}/links"),
            Some(json!({"host_page_id": host})),
        )
        .await;
    fixture
        .database_ok(
            "PATCH",
            &format!(
                "{db}/views/{}?link_id={}",
                linked["views"][0]["id"].as_str().unwrap(),
                linked["link"]["id"].as_str().unwrap()
            ),
            Some(json!({"name": "Linked"})),
        )
        .await;
    let backup = fixture.backup().await;
    fixture.purge(&db).await;

    let (status, restored) = fixture
        .restore(&backup, json!({"kind": "page", "id": db}))
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let copy = restored["id"].as_str().unwrap().to_owned();
    assert_eq!(fixture.page(&copy).await["kind"], "database");
    let database = fixture.database_detail(&copy).await;
    let properties = database["properties"].as_array().unwrap();
    let by_name = |name: &str| {
        properties
            .iter()
            .find(|property| property["name"] == name)
            .unwrap_or_else(|| panic!("no property {name}: {database}"))
    };
    assert_eq!(
        properties
            .iter()
            .map(|property| (
                property["name"].as_str().unwrap(),
                property["type"].as_str().unwrap()
            ))
            .collect::<Vec<_>>(),
        [
            ("Name", "title"),
            ("Tags", "multi_select"),
            ("Priority", "select"),
            ("Done", "checkbox")
        ]
    );
    let new_priority = by_name("Priority")["id"].as_str().unwrap().to_owned();
    let new_done = by_name("Done")["id"].as_str().unwrap().to_owned();
    assert_ne!(new_priority, priority_id);
    assert_eq!(
        by_name("Priority")["config"]["options"][0],
        json!({"id": high, "name": "High", "color": by_name("Priority")["config"]["options"][0]["color"]})
    );
    let views = database["views"].as_array().unwrap();
    assert_eq!(
        views
            .iter()
            .map(|view| view["name"].as_str().unwrap())
            .collect::<Vec<_>>(),
        ["Table", "By priority"]
    );
    let board = &views[1]["config"];
    assert_eq!(board["group_by"], new_priority);
    assert_eq!(
        board["sorts"],
        json!([{"property_id": new_priority, "direction": "desc"}])
    );
    let hidden: Vec<&str> = board["columns"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|column| column["hidden"] == true)
        .map(|column| column["property_id"].as_str().unwrap())
        .collect();
    assert_eq!(hidden, [new_done.as_str()]);
    let views_text = Value::Array(views.clone()).to_string();
    assert!(
        !views_text.contains(&priority_id) && !views_text.contains(&done_id),
        "{views_text}"
    );
    let rows = database["rows"].as_array().unwrap();
    assert_eq!(
        rows.iter()
            .map(|row| (row["title"].as_str().unwrap(), row["values"].clone()))
            .collect::<Vec<_>>(),
        [
            ("First", json!({&new_priority: high, &new_done: true})),
            ("Second", json!({})),
        ]
    );
    assert_eq!(database["database"]["row_count"], 2);
    crate::database_fixture::assert_cell_keys(
        &fixture.database,
        &fixture.workspace_id,
        "database restore",
    )
    .await;
}

#[tokio::test]
async fn a_row_restores_into_its_live_database_with_the_values_that_still_fit() {
    let fixture = Fixture::new().await;
    let (db, priority_id, done_id, high) = fixture.create_database("Tasks").await;
    let database = fixture.database_detail(&db).await;
    let first = database["rows"][0]["id"].as_str().unwrap().to_owned();
    let backup = fixture.backup().await;
    fixture.purge(&first).await;
    fixture
        .database_ok("DELETE", &format!("{db}/properties/{done_id}"), None)
        .await;

    let (status, restored) = fixture
        .restore(&backup, json!({"kind": "page", "id": first}))
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let copy = restored["id"].as_str().unwrap().to_owned();
    let page = fixture.page(&copy).await;
    assert_eq!(
        (
            page["parent_id"].as_str(),
            page["database_id"].as_str(),
            page["kind"].as_str()
        ),
        (Some(db.as_str()), Some(db.as_str()), Some("page"))
    );
    let database = fixture.database_detail(&db).await;
    let rows = database["rows"].as_array().unwrap();
    assert_eq!(
        rows.iter()
            .map(|row| (row["title"].as_str().unwrap(), row["values"].clone()))
            .collect::<Vec<_>>(),
        [
            ("Second", json!({})),
            ("First (restored)", json!({&priority_id: high})),
        ]
    );

    // A value that no longer parses against the property's current type is dropped too.
    fixture
        .database_ok(
            "PATCH",
            &format!("{db}/properties/{priority_id}"),
            Some(json!({"type": "number"})),
        )
        .await;
    let (status, restored) = fixture
        .restore(&backup, json!({"kind": "page", "id": first}))
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let database = fixture.database_detail(&db).await;
    assert_eq!(database["rows"][2]["values"], json!({}));

    // Without a live database to hold it, the row is a plain page at the top level, with no values.
    fixture.trash(&db).await;
    let (status, restored) = fixture
        .restore(&backup, json!({"kind": "page", "id": first}))
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let orphan = restored["id"].as_str().unwrap().to_owned();
    let page = fixture.page(&orphan).await;
    assert_eq!(
        (page["parent_id"].as_str(), page["database_id"].as_str()),
        (None, None)
    );
    let values: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM page_property_values WHERE page_id = $1")
            .bind(&orphan)
            .fetch_one(fixture.database.pool())
            .await
            .unwrap();
    assert_eq!(values, 0);
    crate::database_fixture::assert_cell_keys(
        &fixture.database,
        &fixture.workspace_id,
        "row restore",
    )
    .await;
}

#[tokio::test]
async fn a_row_does_not_restore_into_a_full_database() {
    let fixture = Fixture::new().await;
    let (db, ..) = fixture.create_database("Tasks").await;
    let database = fixture.database_detail(&db).await;
    let first = database["rows"][0]["id"].as_str().unwrap().to_owned();
    let backup = fixture.backup().await;
    let teamspace = fixture.page(&db).await["teamspace_id"]
        .as_str()
        .unwrap()
        .to_owned();
    // Two rows exist; SQL fills the database to its cap.
    lower_row_cap(db.parse().unwrap(), 5);
    let now = TimestampMillis::now().as_millis();
    let mut tx = fixture.database.pool().begin().await.unwrap();
    for position in 2..5_i64 {
        sqlx::query(
            "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, position, creator_id, updated_by, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 'Row', $5, $6, $7, $8, $9)",
        )
        .bind(Id::new_v7().to_string())
        .bind(&fixture.workspace_id)
        .bind(&db)
        .bind(&teamspace)
        .bind(position)
        .bind(fixture.owner_id.to_string())
        .bind(fixture.owner_id.to_string())
        .bind(now)
        .bind(now)
        .execute(&mut *tx)
        .await
        .unwrap();
    }
    tx.commit().await.unwrap();

    let (status, body) = fixture
        .restore(&backup, json!({"kind": "page", "id": first}))
        .await;
    assert_eq!(
        (status, body["code"].as_str()),
        (StatusCode::CONFLICT, Some("database_row_limit")),
        "{body}"
    );
    let live: i64 = sqlx::query_scalar(
        "SELECT CAST(COUNT(*) AS BIGINT) FROM pages WHERE parent_id = $1 AND deleted_at IS NULL",
    )
    .bind(&db)
    .fetch_one(fixture.database.pool())
    .await
    .unwrap();
    assert_eq!(live, 5);
}

#[tokio::test]
async fn a_file_whose_bytes_are_nowhere_is_left_out_and_counted() {
    let fixture = Fixture::new().await;
    let page = fixture.create_page("Lossy", None).await;
    fixture.attach(&page, "pixel.png", PNG).await;
    let backup = fixture.backup().await;
    let snapshot = fixture.backups.verify(&backup).await.unwrap();
    let storage_key: String = sqlx::query_scalar("SELECT storage_key FROM attachment_blobs")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    sqlx::query("UPDATE attachment_blobs SET deleted_at = 1, sha256 = 'deleted:x', storage_key = 'deleted:x'")
        .execute(fixture.database.pool())
        .await
        .unwrap();
    std::fs::remove_file(fixture.root.path().join("attachments").join(&storage_key)).unwrap();
    // The snapshot was verified above; the cache does not check its files again.
    let _ = fixture.backups.verified_snapshot(&backup).await.unwrap();
    std::fs::remove_file(snapshot.path.join("attachments").join(&storage_key)).unwrap();

    let (status, restored) = fixture
        .restore(
            &backup,
            json!({"kind": "page", "id": page, "include_children": false}),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    assert_eq!(restored["missing_files"], 1);
    let files: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM page_files WHERE page_id = $1")
        .bind(restored["id"].as_str().unwrap())
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(files, 0);
}

#[tokio::test]
async fn a_task_restores_into_its_live_project_with_status_labels_and_files_by_name() {
    let fixture = Fixture::new().await;
    let workspace_id: Id = fixture.workspace_id.parse().unwrap();
    let (member, _) = fixture.add_member("member@example.com", false).await;
    let labels_uri = format!(
        "/api/v1/workspaces/{}/projects/{}/labels",
        fixture.workspace_id, fixture.project_id
    );
    let (status, bug) = fixture
        .call(
            "POST",
            &labels_uri,
            Some(json!({"name": "bug", "color": "#ff0000"})),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{bug}");
    let (_, other) = fixture
        .call(
            "POST",
            &labels_uri,
            Some(json!({"name": "other", "color": "#00ff00"})),
        )
        .await;
    let task = fixture
        .create_task(
            &fixture.project_id,
            json!({
                "title": "Broken sign-in",
                "description": "Steps to reproduce",
                "priority": "high",
                "status_id": fixture.status_id(&fixture.project_id, "In Progress").await,
                "label_ids": [bug["id"]],
                "assignee_ids": [fixture.owner_id, member],
                "due_at": "2026-12-01T00:00:00Z"
            }),
        )
        .await;
    let task_id: Id = task["id"].as_str().unwrap().parse().unwrap();
    let staged = fixture
        .uploads
        .stage(workspace_id, fixture.owner_id, "log.png", PNG)
        .await
        .unwrap();
    let reference = NewAttachmentReference::new(task_id, None);
    let file_url = format!(
        "/api/v1/workspaces/{workspace_id}/tasks/{task_id}/attachments/{}/download",
        reference.id
    );
    fixture.uploads.finalize(&staged, reference).await.unwrap();
    let (status, task) = fixture
        .call(
            "PATCH",
            &format!("/api/v1/workspaces/{}/tasks/{task_id}", fixture.workspace_id),
            Some(json!({
                "expected_version": task["version"],
                "description_json": [
                    {"type": "paragraph", "content": [{"type": "text", "text": "Steps to reproduce", "styles": {}}]},
                    {"type": "image", "props": {"url": file_url}}
                ]
            })),
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{task}");
    let backup = fixture.backup().await;
    // After the backup: the member leaves, the label is recreated (new id, same name).
    sqlx::query("DELETE FROM memberships WHERE user_id = $1")
        .bind(member.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM task_labels")
        .execute(fixture.database.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM labels WHERE id = $1")
        .bind(bug["id"].as_str().unwrap())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let (_, bug) = fixture
        .call(
            "POST",
            &labels_uri,
            Some(json!({"name": "Bug", "color": "#ff0000"})),
        )
        .await;

    let (status, restored) = fixture
        .restore(
            &backup,
            json!({"kind": "task", "id": task_id.to_string(), "include_children": false}),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    assert_eq!(restored["kind"], "task");
    assert_eq!(restored["title"], "Broken sign-in (restored)");
    assert_eq!(restored["missing_files"], 0);
    let new_id = restored["id"].as_str().unwrap();
    let key: String = sqlx::query_scalar("SELECT project_key FROM projects WHERE id = $1")
        .bind(&fixture.project_id)
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(restored["path"], format!("/tasks/{key}-2"));

    let (status, copy) = fixture
        .call(
            "GET",
            &format!("/api/v1/workspaces/{}/tasks/{new_id}", fixture.workspace_id),
            None,
        )
        .await;
    assert_eq!(status, StatusCode::OK, "{copy}");
    assert_eq!(copy["title"], "Broken sign-in (restored)");
    assert_eq!(copy["number"], 2);
    assert_eq!(copy["priority"], "high");
    let (reference_id,): (String,) =
        sqlx::query_as("SELECT id FROM attachment_references WHERE task_id = $1")
            .bind(new_id)
            .fetch_one(fixture.database.pool())
            .await
            .unwrap();
    let new_file_url = format!(
        "/api/v1/workspaces/{workspace_id}/tasks/{new_id}/attachments/{reference_id}/download"
    );
    assert_eq!(
        copy["description_json"][0]["content"][0]["text"],
        "Steps to reproduce"
    );
    assert_eq!(
        copy["description_json"][1]["props"]["url"],
        new_file_url.as_str()
    );
    let description = copy["description"].as_str().unwrap();
    assert!(
        description.starts_with("Steps to reproduce"),
        "{description}"
    );
    assert!(description.contains(&new_file_url), "{description}");
    assert!(!description.contains(&task_id.to_string()), "{description}");
    assert_eq!(
        copy["status_id"],
        fixture
            .status_id(&fixture.project_id, "In Progress")
            .await
            .as_str()
    );
    assert_eq!(copy["label_ids"], json!([bug["id"]]));
    assert_ne!(copy["label_ids"], json!([other["id"]]));
    assert_eq!(copy["assignee_ids"], json!([fixture.owner_id.to_string()]));
    assert_eq!(copy["due_at"], task["due_at"]);
    let (blob, original_blob): (String, String) = sqlx::query_as(
        "SELECT copy.blob_id, original.blob_id FROM attachment_references copy \
         JOIN attachment_references original ON original.task_id = $2 WHERE copy.task_id = $1",
    )
    .bind(new_id)
    .bind(task_id.to_string())
    .fetch_one(fixture.database.pool())
    .await
    .unwrap();
    assert_eq!(blob, original_blob);
    assert_eq!(fixture.audit_count(new_id).await, 1);
}

#[tokio::test]
async fn a_task_whose_project_is_gone_is_refused() {
    let fixture = Fixture::new().await;
    let (status, project) = fixture
        .call(
            "POST",
            &format!("/api/v1/workspaces/{}/projects", fixture.workspace_id),
            Some(json!({"name": "Temp", "key": "TMP", "color": "#abcdef"})),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED, "{project}");
    let project_id = project["id"].as_str().unwrap();
    let task = fixture
        .create_task(project_id, json!({"title": "Temporary"}))
        .await;
    let backup = fixture.backup().await;
    sqlx::query("UPDATE projects SET deleted_at = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis())
        .bind(project_id)
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let tasks_before: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM tasks")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();

    let (status, problem) = fixture
        .restore(
            &backup,
            json!({"kind": "task", "id": task["id"], "include_children": false}),
        )
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{problem}");
    assert_eq!(problem["code"], "project_missing");
    let tasks_after: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM tasks")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(tasks_after, tasks_before);
}

#[tokio::test]
async fn postgres_snapshots_are_read_compressed_and_as_legacy_plain_copy_files() {
    if !orbit_platform::testing_postgres() {
        // Only Postgres snapshots hold `COPY` files.
        return;
    }
    // older backups (plain `.copy` files) were not encrypted
    let fixture = Fixture::with_app_key(None).await;
    let page = fixture
        .create_page("Tab\there \\ \"quoted\"\nline", None)
        .await;
    let content = json!([{"type": "paragraph", "content": [{"type": "text", "text": "é\t\\N", "styles": {}}]}]);
    fixture
        .update_page(&page, json!({"content": content}))
        .await;

    let compressed = fixture.backup().await;
    let snapshot = fixture.backups.verify(&compressed).await.unwrap();
    assert!(snapshot.path.join("database/pages.copy.zst").is_file());
    let legacy = fixture.backup().await;
    let snapshot = fixture.backups.verify(&legacy).await.unwrap();
    let mut manifest = snapshot.manifest.clone();
    for file in &mut manifest.files {
        let Some(plain) = file.path.strip_suffix(".zst") else {
            continue;
        };
        let path = snapshot.path.join(&file.path);
        let contents = zstd::decode_all(std::fs::File::open(&path).unwrap()).unwrap();
        std::fs::remove_file(&path).unwrap();
        std::fs::write(snapshot.path.join(plain), &contents).unwrap();
        file.path = plain.to_owned();
        file.sha256 = format!("{:x}", Sha256::digest(&contents));
        file.byte_size = contents.len() as u64;
    }
    std::fs::write(
        snapshot.path.join("manifest.json"),
        serde_json::to_vec(&manifest).unwrap(),
    )
    .unwrap();
    assert!(snapshot.path.join("database/pages.copy").is_file());

    for backup in [compressed, legacy] {
        let (status, items) = fixture
            .call(
                "GET",
                &format!("{}/items?kind=page", fixture.backup_uri(&backup)),
                None,
            )
            .await;
        assert_eq!(status, StatusCode::OK, "{items}");
        assert_eq!(titles(&items), ["Tab\there \\ \"quoted\"\nline"]);
        let (status, restored) = fixture
            .restore(
                &backup,
                json!({"kind": "page", "id": page, "include_children": false}),
            )
            .await;
        assert_eq!(status, StatusCode::CREATED, "{restored}");
        let copy = fixture.page(restored["id"].as_str().unwrap()).await;
        assert_eq!(copy["title"], "Tab\there \\ \"quoted\"\nline (restored)");
        assert_eq!(copy["content"], content);
    }
}

/// 452 rows are more than one write transaction of 200 pages: the restored copy has every row
/// once, in order, with its value and its sub-page.
#[tokio::test]
async fn a_large_database_restores_every_row_in_order() {
    let fixture = Fixture::new().await;
    let (db, priority_id, _, high) = fixture.create_database("Big").await;
    let pool = fixture.database.pool();
    crate::database_fixture::seed_rows(
        &fixture.database,
        &fixture.workspace_id,
        fixture.owner_id,
        &db,
        450,
    )
    .await;
    sqlx::query(
        "UPDATE pages SET title = 'Row ' || CAST(position AS TEXT), \
         position = 100000000 - position WHERE parent_id = $1 AND title = 'Row'",
    )
    .bind(&db)
    .execute(pool)
    .await
    .unwrap();
    sqlx::query(
        "INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, \
         updated_by, updated_at) SELECT id, $1, workspace_id, $2, creator_id, updated_at \
         FROM pages WHERE parent_id = $3 AND title LIKE 'Row %' AND CAST(position AS BIGINT) % 2 = 0",
    )
    .bind(&priority_id)
    .bind(json!(high).to_string())
    .bind(&db)
    .execute(pool)
    .await
    .unwrap();
    let row_300: String =
        sqlx::query_scalar("SELECT id FROM pages WHERE parent_id = $1 AND title = 'Row 300'")
            .bind(&db)
            .fetch_one(pool)
            .await
            .unwrap();
    fixture.create_page("Sub", Some(&row_300)).await;
    let rows_of = |parent: String, property: String| async move {
        sqlx::query_as::<_, (String, Option<String>)>(
            "SELECT pages.title, page_property_values.value_json FROM pages \
             LEFT JOIN page_property_values ON page_property_values.page_id = pages.id \
             AND page_property_values.property_id = $2 \
             WHERE pages.parent_id = $1 AND pages.deleted_at IS NULL ORDER BY pages.position, pages.id",
        )
        .bind(parent)
        .bind(property)
        .fetch_all(pool)
        .await
        .unwrap()
    };
    let mut expected = vec![
        ("First".to_owned(), Some(json!(high).to_string())),
        ("Second".to_owned(), None),
    ];
    expected.extend((0..450).rev().map(|index| {
        (
            format!("Row {index}"),
            (index % 2 == 0).then(|| json!(high).to_string()),
        )
    }));
    assert_eq!(rows_of(db.clone(), priority_id.clone()).await, expected);
    let backup = fixture.backup().await;

    let (status, restored) = fixture
        .restore(&backup, json!({"kind": "page", "id": db}))
        .await;
    assert_eq!(status, StatusCode::CREATED, "{restored}");
    let copy = restored["id"].as_str().unwrap().to_owned();
    let copied_priority = fixture.database_detail(&copy).await["properties"]
        .as_array()
        .unwrap()
        .iter()
        .find(|property| property["name"] == "Priority")
        .unwrap()["id"]
        .as_str()
        .unwrap()
        .to_owned();
    assert_eq!(rows_of(copy.clone(), copied_priority).await, expected);
    let copied_300: String =
        sqlx::query_scalar("SELECT id FROM pages WHERE parent_id = $1 AND title = 'Row 300'")
            .bind(&copy)
            .fetch_one(pool)
            .await
            .unwrap();
    assert_eq!(
        rows_of(copied_300, String::new()).await,
        [("Sub".to_owned(), None)]
    );
}
