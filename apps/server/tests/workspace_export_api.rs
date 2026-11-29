//! Full workspace export through the whole app: start, the `workspace.export` job, download and
//! unzip, permissions, a read-only (billing) workspace, and retention.

use std::collections::BTreeSet;
use std::io::{Cursor, Read};
use std::net::SocketAddr;
use std::time::Duration;

use axum::Router;
use axum::body::{Body, to_bytes};
use axum::extract::ConnectInfo;
use axum::http::{Request, StatusCode, header};
use orbit_platform::{
    AuthenticatedUser, BillingConfig, Config, Database, EnvironmentMode, Id, PasswordService, Plan,
    Row, Secret, TimestampMillis,
};
use orbit_server::app::App;
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::workspace_export::WorkspaceExportService;
use serde_json::{Value, json};
use tempfile::TempDir;
use tokio_util::sync::CancellationToken;
use tower::ServiceExt;

const COOKIE: &str = "orbit_session_dev";
const ORIGIN: &str = "http://127.0.0.1";
const PNG: &[u8] = b"\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82";
const DAY_MILLIS: i64 = 24 * 60 * 60 * 1000;

struct Harness {
    root: TempDir,
    /// `None` once [`Harness::serve`] runs it.
    app: Option<App>,
    exports: WorkspaceExportService,
    router: Router,
    database: Database,
    identity: IdentityRepository,
    owner: String,
    workspace_id: String,
}

impl Harness {
    /// `billing`: Orbit Cloud with the read-only guard (Stripe is never called here).
    async fn new(billing: bool) -> Self {
        let root = tempfile::tempdir().unwrap();
        let mut config = Config {
            environment: EnvironmentMode::Development,
            app_key: Some(orbit_platform::AppKey::new([1; 32])),
            ..Config::default()
        };
        config.data.database = root.path().join("data/orbit.sqlite");
        config.data.attachments = root.path().join("data/attachments");
        config.data.backups = root.path().join("backups");
        config.http.public_origin = ORIGIN.to_owned();
        if billing {
            config.billing = Some(BillingConfig::new(
                Secret::new("sk_test_export"),
                Secret::new("whsec_export"),
                vec![Plan {
                    key: "team".to_owned(),
                    price_id: "price_team".to_owned(),
                }],
            ));
        }
        let app = App::build(config, &crate::FRONTEND).await.unwrap();
        let database = app.database().clone();
        let identity = IdentityRepository::new(database.clone());
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "export-setup",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "export-setup".to_owned(),
                    email: "owner@example.com".to_owned(),
                    display_name: "Owner".to_owned(),
                    password_hash: PasswordService::default()
                        .hash("correct horse battery")
                        .unwrap(),
                    workspace_name: "Acme".to_owned(),
                    project_name: "General".to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        Self {
            root,
            router: app.router(),
            exports: app.workspace_exports().clone(),
            app: Some(app),
            database,
            identity,
            owner: setup.session.token,
            workspace_id: setup.workspace_id.to_string(),
        }
    }

    fn workspace(&self, rest: &str) -> String {
        format!("/api/v1/workspaces/{}{rest}", self.workspace_id)
    }

    fn request(&self, session: &str, method: &str, path: &str) -> axum::http::request::Builder {
        Request::builder()
            .method(method)
            .uri(path)
            .header(header::ORIGIN, ORIGIN)
            .header(header::COOKIE, format!("{COOKIE}={session}"))
            .extension(ConnectInfo(SocketAddr::from(([127, 0, 0, 1], 40_000))))
    }

    async fn send(&self, request: Request<Body>) -> (StatusCode, Vec<u8>, header::HeaderMap) {
        let response = self.router.clone().oneshot(request).await.unwrap();
        let status = response.status();
        let headers = response.headers().clone();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        (status, bytes.to_vec(), headers)
    }

    async fn call(
        &self,
        session: &str,
        method: &str,
        path: &str,
        body: Option<Value>,
    ) -> (StatusCode, Value) {
        let builder = self.request(session, method, path);
        let request = match body {
            Some(body) => builder
                .header(header::CONTENT_TYPE, "application/json")
                .body(Body::from(body.to_string())),
            None => builder.body(Body::empty()),
        }
        .unwrap();
        let (status, bytes, _) = self.send(request).await;
        (
            status,
            serde_json::from_slice(&bytes).unwrap_or(Value::Null),
        )
    }

    async fn ok(&self, session: &str, method: &str, path: &str, body: Option<Value>) -> Value {
        let (status, value) = self.call(session, method, path, body).await;
        assert!(status.is_success(), "{method} {path}: {status} {value}");
        value
    }

    async fn scalar(&self, sql: &'static str) -> String {
        sqlx::query_scalar(sql)
            .bind(&self.workspace_id)
            .fetch_one(self.database.pool())
            .await
            .unwrap()
    }

    /// A signed-in user with `role` in the workspace (`None`: not a member); returns the session.
    async fn add_user(&self, email: &str, name: &str, role: Option<&str>) -> String {
        let id = Id::new_v7();
        let now = TimestampMillis::now();
        sqlx::query(
            "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 'unused', $5, $6)",
        )
        .bind(id.to_string())
        .bind(email)
        .bind(email)
        .bind(name)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        if let Some(role) = role {
            sqlx::query(
                "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
                 VALUES ($1, $2, $3, $4, 0, $5, $6)",
            )
            .bind(Id::new_v7().to_string())
            .bind(&self.workspace_id)
            .bind(id.to_string())
            .bind(role)
            .bind(now.as_millis())
            .bind(now.as_millis())
            .execute(self.database.pool())
            .await
            .unwrap();
        }
        self.identity
            .create_session(
                &AuthenticatedUser {
                    id,
                    email: email.to_owned(),
                    display_name: name.to_owned(),
                },
                now,
            )
            .await
            .unwrap()
            .token
    }

    async fn create_task(&self, title: &str) -> String {
        let project = self
            .scalar("SELECT id FROM projects WHERE workspace_id = $1")
            .await;
        let status: String = sqlx::query_scalar(
            "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1",
        )
        .bind(&project)
        .fetch_one(self.database.pool())
        .await
        .unwrap();
        let task = self
            .ok(
                &self.owner,
                "POST",
                &self.workspace("/tasks"),
                Some(json!({"project_id": project, "status_id": status, "title": title})),
            )
            .await;
        task["task"]["id"]
            .as_str()
            .or_else(|| task["id"].as_str())
            .unwrap()
            .to_owned()
    }

    async fn attach(&self, task_id: &str, name: &str, bytes: &[u8]) {
        let boundary = "export-test-boundary";
        let mut body = format!(
            "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\n\r\n"
        )
        .into_bytes();
        body.extend_from_slice(bytes);
        body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
        let request = self
            .request(
                &self.owner,
                "POST",
                &self.workspace(&format!("/tasks/{task_id}/attachments")),
            )
            .header(
                header::CONTENT_TYPE,
                format!("multipart/form-data; boundary={boundary}"),
            )
            .body(Body::from(body))
            .unwrap();
        let (status, bytes, _) = self.send(request).await;
        assert!(
            status.is_success(),
            "{status} {}",
            String::from_utf8_lossy(&bytes)
        );
    }

    async fn create_page(&self, session: &str, body: Value) -> String {
        let page = self
            .ok(session, "POST", &self.workspace("/pages"), Some(body))
            .await;
        page["id"].as_str().unwrap().to_owned()
    }

    async fn create_channel(&self, session: &str, name: &str, kind: &str) -> String {
        let written = self
            .ok(
                session,
                "POST",
                &self.workspace("/chat/conversations"),
                Some(json!({"name": name, "kind": kind, "member_ids": []})),
            )
            .await;
        written["result"]["id"].as_str().unwrap().to_owned()
    }

    async fn post_message(&self, conversation: &str, body: Value) -> String {
        let written = self
            .ok(
                &self.owner,
                "POST",
                &self.workspace(&format!("/chat/conversations/{conversation}/messages")),
                Some(body),
            )
            .await;
        written["result"]["id"].as_str().unwrap().to_owned()
    }

    async fn start_export(&self) -> String {
        let (status, export) = self
            .call(&self.owner, "POST", &self.workspace("/exports"), None)
            .await;
        assert_eq!(status, StatusCode::ACCEPTED, "{export}");
        assert_eq!(export["status"], "queued");
        export["id"].as_str().unwrap().to_owned()
    }

    /// Runs the export's job as the worker does.
    async fn run_export(&self, id: &str) {
        self.exports
            .run(id.parse().unwrap(), &CancellationToken::new())
            .await
            .unwrap();
    }

    /// Serves the app (its background worker runs jobs); the future stops it.
    async fn serve(&mut self) -> impl std::future::Future<Output = ()> + use<> {
        let app = self.app.take().unwrap();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let shutdown = CancellationToken::new();
        let token = shutdown.clone();
        let task = tokio::spawn(async move { app.serve(listener, token).await.unwrap() });
        async move {
            shutdown.cancel();
            task.await.unwrap();
        }
    }

    async fn download(&self, session: &str, id: &str) -> (StatusCode, Vec<u8>, header::HeaderMap) {
        let request = self
            .request(
                session,
                "GET",
                &self.workspace(&format!("/exports/{id}/download")),
            )
            .body(Body::empty())
            .unwrap();
        self.send(request).await
    }
}

struct Archive(zip::ZipArchive<Cursor<Vec<u8>>>);

impl Archive {
    fn new(bytes: Vec<u8>) -> Self {
        Self(zip::ZipArchive::new(Cursor::new(bytes)).unwrap())
    }

    fn names(&self) -> BTreeSet<String> {
        self.0
            .file_names()
            .map(|name| name.unwrap().into_owned())
            .collect()
    }

    fn bytes(&mut self, name: &str) -> Vec<u8> {
        let mut file = self
            .0
            .by_name(name)
            .unwrap_or_else(|_| panic!("{name} missing"));
        let mut bytes = Vec::new();
        file.read_to_end(&mut bytes).unwrap();
        bytes
    }

    fn text(&mut self, name: &str) -> String {
        String::from_utf8(self.bytes(name)).unwrap()
    }

    fn json(&mut self, name: &str) -> Value {
        serde_json::from_slice(&self.bytes(name)).unwrap()
    }
}

#[tokio::test]
async fn an_owner_exports_tasks_pages_chat_and_files_and_downloads_one_zip() {
    let harness = Harness::new(false).await;
    let member = harness
        .add_user("mia@example.com", "Mia Member", Some("member"))
        .await;
    let stranger = harness.add_user("sam@example.com", "Sam", None).await;

    let task_id = harness.create_task("Ship the export").await;
    harness
        .ok(
            &harness.owner,
            "POST",
            &harness.workspace(&format!("/tasks/{task_id}/comments")),
            Some(json!({"body": "Looks **good**"})),
        )
        .await;
    harness.attach(&task_id, "pixel.png", PNG).await;
    let project = harness
        .scalar("SELECT id FROM projects WHERE workspace_id = $1")
        .await;
    let bot = harness
        .ok(
            &harness.owner,
            "POST",
            &harness.workspace("/api-tokens"),
            Some(json!({
                "name": "Deploy bot",
                "project_ids": [project],
                "scopes": ["tasks:write"],
                "service_account": true,
            })),
        )
        .await;
    let (status, _, _) = harness
        .send(
            Request::builder()
                .method("POST")
                .uri(format!(
                    "/api/public/v1/workspaces/{}/tasks/{task_id}/comments",
                    harness.workspace_id
                ))
                .header(
                    header::AUTHORIZATION,
                    format!("Bearer {}", bot["token"].as_str().unwrap()),
                )
                .header(header::CONTENT_TYPE, "application/json")
                .extension(ConnectInfo(SocketAddr::from(([127, 0, 0, 1], 40_000))))
                .body(Body::from(json!({"body": "Deployed"}).to_string()))
                .unwrap(),
        )
        .await;
    assert_eq!(status, StatusCode::CREATED);
    assert!(bot["service_account_id"].is_string(), "{bot}");
    let task_key = harness
        .scalar(
            "SELECT projects.project_key || '-' || CAST(tasks.number AS TEXT) FROM tasks \
             JOIN projects ON projects.id = tasks.project_id WHERE tasks.workspace_id = $1",
        )
        .await;

    let handbook = harness
        .create_page(&harness.owner, json!({"title": "Handbook"}))
        .await;
    harness
        .create_page(
            &harness.owner,
            json!({"title": "Onboarding", "parent_id": handbook}),
        )
        .await;
    harness
        .create_page(
            &harness.owner,
            json!({"title": "My notes", "private": true}),
        )
        .await;
    harness
        .create_page(&member, json!({"title": "Mia's secret", "private": true}))
        .await;
    let teamspace = harness
        .scalar("SELECT name FROM teamspaces WHERE workspace_id = $1")
        .await;

    let launch = harness
        .create_channel(&harness.owner, "launch", "public")
        .await;
    let root = harness
        .post_message(&launch, json!({"body": "Hello launch", "nonce": "n1"}))
        .await;
    harness
        .post_message(
            &launch,
            json!({"body": "First reply", "thread_root_id": root, "nonce": "n2"}),
        )
        .await;
    harness.create_channel(&member, "mia-only", "private").await;

    let (status, problem) = harness
        .call(&member, "POST", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{problem}");
    assert_eq!(problem["code"], "workspace_action_forbidden");
    let (status, problem) = harness
        .call(&stranger, "POST", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "{problem}");

    let export_id = harness.start_export().await;
    let (status, problem) = harness
        .call(&harness.owner, "POST", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::CONFLICT, "{problem}");
    assert_eq!(problem["code"], "export_in_progress");
    let (status, _, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::NOT_FOUND, "not ready yet");

    harness.run_export(&export_id).await;
    let list = harness
        .ok(&harness.owner, "GET", &harness.workspace("/exports"), None)
        .await;
    let items = list["items"].as_array().unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["id"], export_id.as_str());
    assert_eq!(items[0]["status"], "ready");
    assert_eq!(items[0]["requested_by_name"], "Owner");
    let created = items[0]["created_at"].as_str().unwrap().to_owned();
    let expires = items[0]["expires_at"].as_str().unwrap();
    let completed = items[0]["completed_at"].as_str().unwrap();
    assert!(created.as_str() <= completed && completed < expires);

    let (status, _) = harness
        .call(&member, "GET", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, _, _) = harness.download(&member, &export_id).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, _, _) = harness.download(&stranger, &export_id).await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    let (status, bytes, headers) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(headers[header::CONTENT_TYPE], "application/zip");
    assert_eq!(headers[header::CACHE_CONTROL], "no-store");
    assert_eq!(
        headers[header::CONTENT_DISPOSITION],
        format!(
            "attachment; filename=\"Acme export {}.zip\"; filename*=UTF-8''Acme%20export%20{}.zip",
            &created[..10],
            &created[..10]
        )
        .as_str()
    );
    assert_eq!(items[0]["size_bytes"].as_u64().unwrap(), bytes.len() as u64);

    let mut archive = Archive::new(bytes);
    let names = archive.names();
    let task_file = format!("tasks/{task_key}.json");
    let attachment_path = {
        let task = archive.json(&task_file);
        assert_eq!(task["title"], "Ship the export");
        assert_eq!(task["key"], task_key.as_str());
        assert_eq!(task["deleted"], false);
        assert_eq!(task["creator"]["name"], "Owner");
        assert_eq!(task["comments"].as_array().unwrap().len(), 2);
        assert_eq!(task["comments"][0]["body"], "Looks **good**");
        assert_eq!(task["comments"][0]["author"]["name"], "Owner");
        assert_eq!(task["comments"][0]["author_service_account"], Value::Null);
        // A service account's comment keeps the member it acted as, and names the account.
        assert_eq!(task["comments"][1]["body"], "Deployed");
        assert_eq!(task["comments"][1]["author"]["name"], "Owner");
        assert_eq!(
            task["comments"][1]["author_service_account"],
            json!({
                "id": bot["service_account_id"],
                "name": "Deploy bot",
            })
        );
        assert_eq!(task["attachments"][0]["name"], "pixel.png");
        assert_eq!(task["attachments"][0]["media_type"], "image/png");
        assert_eq!(task["attachments"][0]["size_bytes"], PNG.len());
        let actions: Vec<&str> = task["activity"]
            .as_array()
            .unwrap()
            .iter()
            .map(|event| event["action"].as_str().unwrap())
            .collect();
        assert!(actions.contains(&"task.created"), "{actions:?}");
        task["attachments"][0]["path"].as_str().unwrap().to_owned()
    };
    assert!(attachment_path.starts_with("files/") && attachment_path.ends_with("/pixel.png"));
    assert_eq!(archive.bytes(&attachment_path), PNG);

    let workspace = archive.json("workspace.json");
    assert_eq!(workspace["name"], "Acme");
    assert_eq!(workspace["exported_by"]["name"], "Owner");
    let members: Vec<(String, String, String)> = workspace["members"]
        .as_array()
        .unwrap()
        .iter()
        .map(|member| {
            (
                member["name"].as_str().unwrap().to_owned(),
                member["email"].as_str().unwrap().to_owned(),
                member["role"].as_str().unwrap().to_owned(),
            )
        })
        .collect();
    assert_eq!(
        members,
        vec![
            (
                "Owner".to_owned(),
                "owner@example.com".to_owned(),
                "owner".to_owned()
            ),
            (
                "Mia Member".to_owned(),
                "mia@example.com".to_owned(),
                "member".to_owned()
            ),
        ]
    );
    assert_eq!(workspace["teamspaces"][0]["name"], teamspace.as_str());
    assert_eq!(workspace["projects"][0]["name"], "General");
    assert!(
        !workspace["projects"][0]["statuses"]
            .as_array()
            .unwrap()
            .is_empty()
    );

    let handbook_md = archive.text(&format!("pages/{teamspace}/Handbook.md"));
    assert!(handbook_md.contains("# Handbook"), "{handbook_md}");
    assert!(names.contains(&format!("pages/{teamspace}/Handbook/Onboarding.md")));
    assert!(names.contains("pages/Private/My notes.md"));
    assert!(
        !names.iter().any(|name| name.contains("secret")),
        "another member's private page: {names:?}"
    );

    let channel = archive.json("chat/launch.json");
    assert_eq!(channel["kind"], "public");
    let messages = channel["messages"].as_array().unwrap();
    let hello = messages
        .iter()
        .find(|message| message["body"] == "Hello launch")
        .unwrap();
    assert_eq!(hello["author"]["name"], "Owner");
    assert_eq!(hello["replies"][0]["body"], "First reply");
    assert!(
        !names.iter().any(|name| name.contains("mia-only")),
        "a private channel the exporter is not in: {names:?}"
    );
    assert!(
        archive
            .text("README.txt")
            .contains("tasks/<KEY>-<number>.json")
    );

    let actions: Vec<String> = sqlx::query_scalar(
        "SELECT action FROM audit_events WHERE resource_type = 'workspace_export' \
         ORDER BY occurred_at, id",
    )
    .fetch_all(harness.database.pool())
    .await
    .unwrap();
    assert_eq!(
        actions,
        vec!["workspace.export_created", "workspace.export_downloaded"]
    );
}

#[tokio::test]
async fn a_read_only_workspace_still_exports_through_the_background_job() {
    let mut harness = Harness::new(true).await;
    sqlx::query("UPDATE workspaces SET billing_exempt = 0, created_at = $1, trial_started_at = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() - 30 * DAY_MILLIS)
        .bind(&harness.workspace_id)
        .execute(harness.database.pool())
        .await
        .unwrap();
    let (status, problem) = harness
        .call(
            &harness.owner,
            "POST",
            &harness.workspace("/pages"),
            Some(json!({"title": "Blocked"})),
        )
        .await;
    assert_eq!(status, StatusCode::PAYMENT_REQUIRED, "{problem}");
    assert_eq!(problem["code"], "workspace_read_only");

    let export_id = harness.start_export().await;
    let stop = harness.serve().await;
    let mut ready = false;
    for _ in 0..300 {
        let list = harness
            .ok(&harness.owner, "GET", &harness.workspace("/exports"), None)
            .await;
        if list["items"][0]["status"] == "ready" {
            ready = true;
            break;
        }
        assert_ne!(list["items"][0]["status"], "failed", "{list}");
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    assert!(ready, "the worker finished the export job");
    let (status, bytes, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::OK);
    let mut archive = Archive::new(bytes);
    assert_eq!(archive.json("workspace.json")["name"], "Acme");
    let job: String = sqlx::query_scalar("SELECT state FROM jobs WHERE kind = 'workspace.export'")
        .fetch_one(harness.database.pool())
        .await
        .unwrap();
    assert_eq!(job, "succeeded");
    stop.await;
}

#[tokio::test]
async fn only_the_requester_sees_an_export_and_leaving_or_deleting_the_account_ends_it() {
    let harness = Harness::new(false).await;
    let admin = harness
        .add_user("ada@example.com", "Ada Admin", Some("admin"))
        .await;
    let other = harness
        .add_user("otto@example.com", "Otto Admin", Some("admin"))
        .await;
    let pool = harness.database.pool().clone();
    let user_id = |email: &'static str| {
        let pool = pool.clone();
        async move {
            sqlx::query_scalar::<_, String>("SELECT id FROM users WHERE email = $1")
                .bind(email)
                .fetch_one(&pool)
                .await
                .unwrap()
        }
    };
    let archive = |id: &str| {
        harness
            .root
            .path()
            .join(format!("backups/exports/{}/{id}.zip", harness.workspace_id))
    };
    let owners = harness.start_export().await;
    harness.run_export(&owners).await;

    // The owner's archive holds the owner's private pages and chats: no other admin gets it.
    let list = harness
        .ok(&admin, "GET", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(list, json!({"items": []}));
    let (status, _, _) = harness.download(&admin, &owners).await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    let (status, export) = harness
        .call(&admin, "POST", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::ACCEPTED, "{export}");
    let admins = export["id"].as_str().unwrap().to_owned();
    harness.run_export(&admins).await;
    let (status, _, _) = harness.download(&admin, &admins).await;
    assert_eq!(status, StatusCode::OK);
    let (status, _, _) = harness.download(&harness.owner, &admins).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let list = harness
        .ok(&harness.owner, "GET", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(list["items"].as_array().unwrap().len(), 1);
    assert_eq!(list["items"][0]["id"], owners.as_str());

    let (status, export) = harness
        .call(&other, "POST", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(status, StatusCode::ACCEPTED, "{export}");
    let others = export["id"].as_str().unwrap().to_owned();
    harness.run_export(&others).await;

    // Ada leaves the workspace; Otto's account is deleted. Their exports are gone at once
    // (rows, then archives at the next retention run); the owner's stays.
    let ada = user_id("ada@example.com").await;
    let membership: String =
        sqlx::query_scalar("SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2")
            .bind(&harness.workspace_id)
            .bind(&ada)
            .fetch_one(harness.database.pool())
            .await
            .unwrap();
    let (status, problem) = harness
        .call(
            &admin,
            "DELETE",
            &harness.workspace(&format!("/members/{membership}?expected_version=0")),
            None,
        )
        .await;
    assert_eq!(status, StatusCode::NO_CONTENT, "{problem}");
    let otto: Id = user_id("otto@example.com").await.parse().unwrap();
    harness
        .identity
        .delete_account(otto, "test", TimestampMillis::now())
        .await
        .unwrap();
    let live: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM workspace_exports WHERE expires_at > $1")
            .bind(TimestampMillis::now().as_millis())
            .fetch_one(harness.database.pool())
            .await
            .unwrap();
    assert_eq!(live, 1, "only the owner's export is still served");

    harness
        .app
        .as_ref()
        .unwrap()
        .run_retention_maintenance()
        .await
        .unwrap();
    assert!(!archive(&admins).exists());
    assert!(!archive(&others).exists());
    assert!(archive(&owners).is_file());
    let rows: Vec<String> = sqlx::query_scalar("SELECT id FROM workspace_exports")
        .fetch_all(harness.database.pool())
        .await
        .unwrap();
    assert_eq!(rows, vec![owners]);
}

#[tokio::test]
async fn retention_deletes_an_expired_export_and_its_archive() {
    let harness = Harness::new(false).await;
    let export_id = harness.start_export().await;
    harness.run_export(&export_id).await;
    let archive = harness.root.path().join(format!(
        "backups/exports/{}/{export_id}.zip",
        harness.workspace_id
    ));
    assert!(
        archive.is_file(),
        "stored on the local disk under the backups directory"
    );
    let (status, _, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::OK);

    let app = harness.app.as_ref().unwrap();
    app.run_retention_maintenance().await.unwrap();
    assert!(archive.is_file(), "an unexpired export stays");

    sqlx::query("UPDATE workspace_exports SET expires_at = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis() - 1)
        .bind(&export_id)
        .execute(harness.database.pool())
        .await
        .unwrap();
    let (status, _, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(
        status,
        StatusCode::NOT_FOUND,
        "expired exports are not served"
    );
    app.run_retention_maintenance().await.unwrap();
    assert!(!archive.exists());
    let rows: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM workspace_exports")
        .fetch_one(harness.database.pool())
        .await
        .unwrap();
    assert_eq!(rows, 0);
    let list = harness
        .ok(&harness.owner, "GET", &harness.workspace("/exports"), None)
        .await;
    assert_eq!(list, json!({"items": []}));
    // A new export can start once the old one is gone.
    harness.start_export().await;
}

#[tokio::test]
async fn a_new_export_deletes_the_oldest_beyond_three_ready_ones() {
    let harness = Harness::new(false).await;
    let mut ids = Vec::new();
    for _ in 0..4 {
        let id = harness.start_export().await;
        harness.run_export(&id).await;
        ids.push(id);
    }
    let archive = |id: &str| {
        harness
            .root
            .path()
            .join(format!("backups/exports/{}/{id}.zip", harness.workspace_id))
    };
    assert!(
        !archive(&ids[0]).exists(),
        "the oldest archive is deleted at once"
    );
    let list = harness
        .ok(&harness.owner, "GET", &harness.workspace("/exports"), None)
        .await;
    let listed: Vec<&str> = list["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["id"].as_str().unwrap())
        .collect();
    assert_eq!(listed, [&ids[3], &ids[2], &ids[1]]);
    for id in &ids[1..] {
        assert!(archive(id).is_file());
    }
    let (status, _, _) = harness.download(&harness.owner, &ids[0]).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn custom_pages_go_into_a_full_export_and_an_orbit_import_brings_them_back() {
    let mut harness = Harness::new(false).await;
    harness
        .ok(
            &harness.owner,
            "PUT",
            "/api/v1/admin/settings/custom-pages",
            Some(json!({"mode": "listed", "origins": ["https://grafana.example.com"]})),
        )
        .await;
    for page in [
        json!({"slug": "deploys", "name": "Deploys", "icon": "🚀", "url": "https://grafana.example.com/d/deploys"}),
        json!({"slug": "oncall", "name": "On-call", "url": "https://grafana.example.com/oncall", "admins_only": true}),
    ] {
        harness
            .ok(
                &harness.owner,
                "POST",
                &harness.workspace("/custom-pages"),
                Some(page),
            )
            .await;
    }
    let export_id = harness.start_export().await;
    harness.run_export(&export_id).await;
    let (status, zip, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::OK);
    let exported = Archive::new(zip.clone()).json("workspace.json")["custom_pages"].clone();
    let fields: Vec<(&str, &str, bool)> = exported
        .as_array()
        .unwrap()
        .iter()
        .map(|page| {
            (
                page["slug"].as_str().unwrap(),
                page["url"].as_str().unwrap(),
                page["admins_only"].as_bool().unwrap(),
            )
        })
        .collect();
    assert_eq!(
        fields,
        [
            ("deploys", "https://grafana.example.com/d/deploys", false),
            ("oncall", "https://grafana.example.com/oncall", true),
        ]
    );
    assert_eq!(exported[0]["icon"], "🚀");

    // Another workspace already has a page at /pages/deploys: the import keeps it and adds the other.
    let target = harness
        .ok(
            &harness.owner,
            "POST",
            "/api/v1/workspaces",
            Some(json!({"name": "Target"})),
        )
        .await;
    let target = format!(
        "/api/v1/workspaces/{}",
        target["id"]
            .as_str()
            .or(target["workspace"]["id"].as_str())
            .unwrap()
    );
    harness
        .ok(
            &harness.owner,
            "POST",
            &format!("{target}/custom-pages"),
            Some(json!({"slug": "deploys", "name": "Our deploys", "url": "https://grafana.example.com/ours"})),
        )
        .await;
    let boundary = "custom-pages-import";
    let mut body = format!(
        "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"export.zip\"\r\nContent-Type: application/zip\r\n\r\n"
    )
    .into_bytes();
    body.extend_from_slice(&zip);
    body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
    let request = harness
        .request(
            &harness.owner,
            "POST",
            &format!("{target}/imports/orbit/upload"),
        )
        .header(
            header::CONTENT_TYPE,
            format!("multipart/form-data; boundary={boundary}"),
        )
        .body(Body::from(body))
        .unwrap();
    let (status, bytes, _) = harness.send(request).await;
    assert_eq!(
        status,
        StatusCode::CREATED,
        "{}",
        String::from_utf8_lossy(&bytes)
    );
    let import: Value = serde_json::from_slice(&bytes).unwrap();
    let import = format!("{target}/imports/orbit/{}", import["id"].as_str().unwrap());

    let stop = harness.serve().await;
    let wait = async |status: &str| {
        for _ in 0..300 {
            let item = harness
                .ok(
                    &harness.owner,
                    "GET",
                    &format!("{import}?include=tree"),
                    None,
                )
                .await;
            if item["status"] == status {
                return item;
            }
            assert!(
                !matches!(
                    item["status"].as_str(),
                    Some("failed" | "cancelled" | "expired")
                ),
                "{item}"
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        panic!("the import did not become {status}");
    };
    let ready = wait("ready").await;
    assert_eq!(ready["tree"]["custom_page_count"], 2, "{ready}");
    harness
        .ok(
            &harness.owner,
            "POST",
            &format!("{import}/start"),
            Some(json!({"selection": {"include_custom_pages": true}})),
        )
        .await;
    let done = wait("completed").await;
    assert_eq!(done["report"]["created"]["custom_pages"], 1, "{done}");
    let list = harness
        .ok(
            &harness.owner,
            "GET",
            &format!("{target}/custom-pages"),
            None,
        )
        .await;
    let pages: Vec<(&str, &str, bool)> = list["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|page| {
            (
                page["slug"].as_str().unwrap(),
                page["name"].as_str().unwrap(),
                page["admins_only"].as_bool().unwrap(),
            )
        })
        .collect();
    assert_eq!(
        pages,
        [
            ("oncall", "On-call", true),
            ("deploys", "Our deploys", false)
        ]
    );
    stop.await;
}

async fn user_id(database: &Database, email: &str) -> String {
    sqlx::query_scalar("SELECT id FROM users WHERE email = $1")
        .bind(email)
        .fetch_one(database.pool())
        .await
        .unwrap()
}

#[tokio::test]
async fn time_entries_round_trip_through_the_export_and_an_orbit_import() {
    let mut harness = Harness::new(false).await;
    harness
        .add_user("mia@example.com", "Mia Member", Some("member"))
        .await;
    let uma = harness
        .add_user("uma@example.com", "Uma Unmatched", Some("member"))
        .await;
    let mia_id = user_id(&harness.database, "mia@example.com").await;
    let owner_id = user_id(&harness.database, "owner@example.com").await;
    let task_id = harness.create_task("Track the time").await;
    let project = harness
        .scalar("SELECT id FROM projects WHERE workspace_id = $1")
        .await;
    let field = harness
        .ok(
            &harness.owner,
            "POST",
            &harness.workspace("/task-fields"),
            Some(json!({"name": "Time tracking", "kind": "time_tracking"})),
        )
        .await;
    harness
        .ok(
            &harness.owner,
            "PUT",
            &harness.workspace(&format!("/projects/{project}/fields")),
            Some(json!({"field_ids": [field["id"]]})),
        )
        .await;
    let entries = harness.workspace(&format!("/tasks/{task_id}/time-entries"));
    // The owner logs Mia's time; Uma logs her own.
    harness
        .ok(
            &harness.owner,
            "POST",
            &entries,
            Some(json!({
                "minutes": 90, "worked_on": "2026-11-20", "note": "Fixed **it**",
                "billable": true, "user_id": mia_id,
            })),
        )
        .await;
    harness
        .ok(
            &uma,
            "POST",
            &entries,
            Some(json!({"minutes": 30, "worked_on": "2026-11-21", "note": "Review"})),
        )
        .await;
    // Logged with a comment (`/spend`): the import links the entry to the imported comment.
    let comment = harness
        .ok(
            &harness.owner,
            "POST",
            &harness.workspace(&format!("/tasks/{task_id}/comments")),
            Some(json!({"body": "Wrote the docs",
                        "time": {"minutes": 45, "worked_on": "2026-11-22"}})),
        )
        .await;

    let export_id = harness.start_export().await;
    harness.run_export(&export_id).await;
    let (status, bytes, _) = harness.download(&harness.owner, &export_id).await;
    assert_eq!(status, StatusCode::OK);
    let mut archive = Archive::new(bytes.clone());
    let task_file = archive
        .names()
        .into_iter()
        .find(|name| name.starts_with("tasks/"))
        .unwrap();
    let task = archive.json(&task_file);
    let logged = task["time_entries"].as_array().unwrap();
    assert_eq!(logged.len(), 3, "{task}");
    assert_eq!(logged[0]["comment_id"], Value::Null);
    assert_eq!(logged[2]["comment_id"], comment["id"]);
    assert_eq!(logged[0]["user"]["name"], "Mia Member");
    assert_eq!(logged[0]["created_by"]["name"], "Owner");
    assert_eq!(logged[0]["minutes"], 90);
    assert_eq!(logged[0]["worked_on"], "2026-11-20");
    assert_eq!(logged[0]["note"], "Fixed **it**");
    assert_eq!(logged[0]["billable"], true);
    assert!(logged[0]["created_at"].is_string() && logged[0]["updated_at"].is_string());
    assert_eq!(logged[1]["user"]["name"], "Uma Unmatched");
    assert_eq!(logged[1]["billable"], false);

    // Import into a new workspace where only Mia (and the owner) are members.
    let target = harness
        .ok(
            &harness.owner,
            "POST",
            "/api/v1/workspaces",
            Some(json!({"name": "Beta"})),
        )
        .await["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let now = TimestampMillis::now().as_millis();
    sqlx::query(
        "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
         VALUES ($1, $2, $3, 'member', 0, $4, $5)",
    )
    .bind(Id::new_v7().to_string())
    .bind(&target)
    .bind(&mia_id)
    .bind(now)
    .bind(now)
    .execute(harness.database.pool())
    .await
    .unwrap();
    // Beta has its own time tracking field: the import uses it, whatever its name.
    harness
        .ok(
            &harness.owner,
            "POST",
            &format!("/api/v1/workspaces/{target}/task-fields"),
            Some(json!({"name": "Hours", "kind": "time_tracking"})),
        )
        .await;
    let stop = harness.serve().await;
    let imports = format!("/api/v1/workspaces/{target}/imports/orbit");
    let boundary = "orbit-import-boundary";
    let mut body = format!(
        "--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"export.zip\"\r\n\
         Content-Type: application/zip\r\n\r\n"
    )
    .into_bytes();
    body.extend_from_slice(&bytes);
    body.extend_from_slice(format!("\r\n--{boundary}--\r\n").as_bytes());
    let request = harness
        .request(&harness.owner, "POST", &format!("{imports}/upload"))
        .header(
            header::CONTENT_TYPE,
            format!("multipart/form-data; boundary={boundary}"),
        )
        .body(Body::from(body))
        .unwrap();
    let (status, created, _) = harness.send(request).await;
    let created: Value = serde_json::from_slice(&created).unwrap_or(Value::Null);
    assert_eq!(status, StatusCode::CREATED, "{created}");
    let import_id = created["id"].as_str().unwrap().to_owned();
    let wait_for = async |wanted: &str| -> Value {
        for _ in 0..600 {
            let import = harness
                .ok(
                    &harness.owner,
                    "GET",
                    &format!("{imports}/{import_id}?include=tree"),
                    None,
                )
                .await;
            if import["status"] == wanted {
                return import;
            }
            assert!(
                !matches!(import["status"].as_str(), Some("failed" | "cancelled")),
                "{import}"
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        panic!("the import never reached {wanted}");
    };
    let ready = wait_for("ready").await;
    let project_ids: Vec<Value> = ready["tree"]["projects"]
        .as_array()
        .unwrap()
        .iter()
        .map(|project| project["id"].clone())
        .collect();
    harness
        .ok(
            &harness.owner,
            "POST",
            &format!("{imports}/{import_id}/start"),
            Some(json!({"selection": {"project_ids": project_ids}})),
        )
        .await;
    let done = wait_for("completed").await;
    assert_eq!(done["report"]["failures"], json!([]), "{done}");
    stop.await;

    let rows = sqlx::query(
        "SELECT task_time_entries.user_id, task_time_entries.created_by, task_time_entries.minutes, \
         task_time_entries.worked_on, task_time_entries.note, task_time_entries.billable, \
         task_time_entries.created_at FROM task_time_entries \
         WHERE task_time_entries.workspace_id = $1 ORDER BY task_time_entries.worked_on",
    )
    .bind(&target)
    .fetch_all(harness.database.pool())
    .await
    .unwrap();
    let imported: Vec<(String, String, i64, String, String, i64)> = rows
        .iter()
        .map(|row| {
            (
                row.get("user_id"),
                row.get("created_by"),
                row.get("minutes"),
                row.get("worked_on"),
                row.get("note"),
                row.get("billable"),
            )
        })
        .collect();
    assert_eq!(
        imported,
        vec![
            (
                mia_id.clone(),
                owner_id.clone(),
                90,
                "2026-11-20".to_owned(),
                "Fixed **it**".to_owned(),
                1
            ),
            // Uma has no account in Beta: her time is logged on the importer, under her name.
            (
                owner_id.clone(),
                owner_id.clone(),
                30,
                "2026-11-21".to_owned(),
                "**Uma Unmatched**\n\nReview".to_owned(),
                0
            ),
            (
                owner_id.clone(),
                owner_id.clone(),
                45,
                "2026-11-22".to_owned(),
                "Wrote the docs".to_owned(),
                0
            ),
        ]
    );
    let linked: Option<String> = sqlx::query_scalar(
        "SELECT task_comments.body FROM task_time_entries \
         JOIN task_comments ON task_comments.id = task_time_entries.comment_id \
         WHERE task_time_entries.workspace_id = $1 AND task_time_entries.minutes = 45",
    )
    .bind(&target)
    .fetch_optional(harness.database.pool())
    .await
    .unwrap();
    assert!(
        linked.is_some_and(|body| body.contains("Wrote the docs")),
        "the imported entry names the imported comment"
    );
    let source_created: i64 = sqlx::query_scalar(
        "SELECT created_at FROM task_time_entries WHERE workspace_id = $1 AND minutes = 90",
    )
    .bind(&harness.workspace_id)
    .fetch_one(harness.database.pool())
    .await
    .unwrap();
    assert_eq!(rows[0].get::<i64, _>("created_at"), source_created);
    let shown: Vec<String> = sqlx::query_scalar(
        "SELECT task_fields.name FROM task_fields \
         JOIN project_task_fields ON project_task_fields.field_id = task_fields.id \
         WHERE task_fields.workspace_id = $1 AND task_fields.kind = 'time_tracking'",
    )
    .bind(&target)
    .fetch_all(harness.database.pool())
    .await
    .unwrap();
    assert_eq!(
        shown,
        ["Hours"],
        "the imported project shows Beta's time tracking field"
    );
}

/// Runs an Orbit import of `archive` into `workspace_id` as the owner, selecting every project
/// of the archive, to the end.
async fn import_archive(harness: &Harness, workspace_id: &str, archive: &[u8]) {
    use orbit_platform::{
        AttachmentMutationCoordinator, LocalBlobStore, ObjectStorage, UploadLimits, UploadService,
    };
    use orbit_server::orbit_import::{
        JobRun, OrbitImportSelection, OrbitImportService, OrbitImportSettings, OrbitImportStatus,
    };
    let owner: String =
        sqlx::query_scalar("SELECT id FROM users WHERE email = 'owner@example.com'")
            .fetch_one(harness.database.pool())
            .await
            .unwrap();
    let (workspace, owner): (Id, Id) = (workspace_id.parse().unwrap(), owner.parse().unwrap());
    let uploads = UploadService::new(
        harness.database.clone(),
        std::sync::Arc::new(LocalBlobStore::new(
            harness.root.path().join("import-blobs"),
        )),
        AttachmentMutationCoordinator::default(),
        UploadLimits::new(1024 * 1024, 4 * 1024 * 1024).unwrap(),
    );
    let service = OrbitImportService::new(
        harness.database.clone(),
        uploads,
        ObjectStorage::default(),
        harness.root.path().join("backups"),
        OrbitImportSettings {
            app_key: Some([1u8; 32]),
            max_file_bytes: 1024 * 1024,
            max_archive_bytes: 64 * 1024 * 1024,
            allow_local: false,
        },
    );
    let upload = service.prepare_upload(workspace, owner).await.unwrap();
    std::fs::write(&upload.path, archive).unwrap();
    let import = service
        .create_upload(workspace, owner, upload, archive.len() as u64)
        .await
        .unwrap();
    let job = JobRun {
        cancel: CancellationToken::new(),
        last_attempt: true,
    };
    service.run_fetch(import.id, &job).await.unwrap();
    let ready = service
        .get(workspace, owner, import.id, true)
        .await
        .unwrap();
    assert_eq!(ready.status, OrbitImportStatus::Ready, "{:?}", ready.error);
    let tree = ready.tree.unwrap();
    service
        .start(
            workspace,
            owner,
            import.id,
            OrbitImportSelection {
                project_ids: tree
                    .projects
                    .iter()
                    .map(|project| project.id.clone())
                    .collect(),
                teamspace_ids: Vec::new(),
                include_private_pages: false,
                include_custom_pages: false,
                drive_ids: Vec::new(),
                channel_ids: Vec::new(),
            },
        )
        .await
        .unwrap();
    service.run_import(import.id, &job).await.unwrap();
    let done = service
        .get(workspace, owner, import.id, false)
        .await
        .unwrap();
    assert_eq!(
        done.status,
        OrbitImportStatus::Completed,
        "{:?}",
        done.error
    );
}

/// The archive with each JSON entry passed through `edit(name, json)`.
fn rewrite_archive(bytes: &[u8], edit: impl Fn(&str, &mut Value)) -> Vec<u8> {
    use std::io::Write;
    let mut source = zip::ZipArchive::new(Cursor::new(bytes.to_vec())).unwrap();
    let mut out = zip::ZipWriter::new(Cursor::new(Vec::new()));
    for index in 0..source.len() {
        let mut entry = source.by_index(index).unwrap();
        let name = entry.name().unwrap().into_owned();
        let mut content = Vec::new();
        entry.read_to_end(&mut content).unwrap();
        if name.ends_with(".json") {
            let mut value: Value = serde_json::from_slice(&content).unwrap();
            edit(&name, &mut value);
            content = serde_json::to_vec(&value).unwrap();
        }
        out.start_file(name, zip::write::SimpleFileOptions::default())
            .unwrap();
        out.write_all(&content).unwrap();
    }
    out.finish().unwrap().into_inner()
}

/// Field name → (id, kind, options) of a workspace's gallery.
async fn gallery(database: &Database, workspace_id: &str) -> Vec<(String, String, String, Value)> {
    sqlx::query(
        "SELECT id, name, kind, options_json FROM task_fields WHERE workspace_id = $1 ORDER BY lower(name)",
    )
    .bind(workspace_id)
    .fetch_all(database.pool())
    .await
    .unwrap()
    .into_iter()
    .map(|row| {
        (
            row.get::<String, _>("name"),
            row.get::<String, _>("id"),
            row.get::<String, _>("kind"),
            serde_json::from_str(&row.get::<String, _>("options_json")).unwrap(),
        )
    })
    .collect()
}

/// (project name, field names in order) and (task title, field name, value) of a workspace.
async fn fields_in_use(
    database: &Database,
    workspace_id: &str,
) -> (Vec<(String, String)>, Vec<(String, String, Value)>) {
    let shown = sqlx::query(
        "SELECT projects.name AS project, task_fields.name AS field FROM project_task_fields \
         JOIN projects ON projects.id = project_task_fields.project_id \
         JOIN task_fields ON task_fields.id = project_task_fields.field_id \
         WHERE projects.workspace_id = $1 AND EXISTS (SELECT 1 FROM tasks \
         WHERE tasks.project_id = projects.id AND tasks.title = 'Fielded') \
         ORDER BY projects.name, project_task_fields.position",
    )
    .bind(workspace_id)
    .fetch_all(database.pool())
    .await
    .unwrap()
    .into_iter()
    .map(|row| (row.get("project"), row.get("field")))
    .collect();
    let values = sqlx::query(
        "SELECT tasks.title, task_fields.name, task_field_values.value_json FROM task_field_values \
         JOIN tasks ON tasks.id = task_field_values.task_id \
         JOIN task_fields ON task_fields.id = task_field_values.field_id \
         WHERE tasks.workspace_id = $1 ORDER BY tasks.title, lower(task_fields.name)",
    )
    .bind(workspace_id)
    .fetch_all(database.pool())
    .await
    .unwrap()
    .into_iter()
    .map(|row| {
        (
            row.get("title"),
            row.get("name"),
            serde_json::from_str(&row.get::<String, _>("value_json")).unwrap(),
        )
    })
    .collect();
    (shown, values)
}

#[tokio::test]
async fn custom_task_fields_survive_an_export_and_an_import_into_another_workspace() {
    let harness = Harness::new(false).await;
    let task = harness.create_task("Fielded").await;
    let project = harness
        .scalar("SELECT id FROM projects WHERE workspace_id = $1")
        .await;
    let source = &harness;
    let create = move |name: &str, kind: &str, options: Value| {
        let body = json!({"name": name, "kind": kind, "options": options});
        let path = source.workspace("/task-fields");
        async move { source.ok(&source.owner, "POST", &path, Some(body)).await }
    };
    let color = |name: &str| json!({"name": name, "color": "#4cb782"});
    let stage = create("Stage", "select", json!([color("Open"), color("Done")])).await;
    let tags = create(
        "Tags",
        "multi_select",
        json!([color("A"), color("B"), color("C")]),
    )
    .await;
    let mut ids = vec![stage["id"].clone(), tags["id"].clone()];
    for (name, kind) in [
        ("Points", "number"),
        ("Notes", "text"),
        ("Due day", "date"),
        ("Blocked", "checkbox"),
        ("Link", "url"),
    ] {
        ids.push(create(name, kind, json!([])).await["id"].clone());
    }
    create("Unused", "text", json!([])).await;
    harness
        .ok(
            &harness.owner,
            "PUT",
            &harness.workspace(&format!("/projects/{project}/fields")),
            Some(json!({"field_ids": ids})),
        )
        .await;
    let option = |field: &Value, index: usize| field["options"][index]["id"].clone();
    let values = [
        json!(option(&stage, 1)),
        json!([option(&tags, 2), option(&tags, 0)]),
        json!(12.5),
        json!("Some notes"),
        json!("2026-03-01"),
        json!(true),
        json!("https://example.com/a"),
    ];
    for (field, value) in ids.iter().zip(&values) {
        harness
            .ok(
                &harness.owner,
                "PUT",
                &harness.workspace(&format!("/tasks/{task}/fields/{}", field.as_str().unwrap())),
                Some(json!({"value": value})),
            )
            .await;
    }

    let export = harness.start_export().await;
    harness.run_export(&export).await;
    let (status, bytes, _) = harness.download(&harness.owner, &export).await;
    assert_eq!(status, StatusCode::OK);
    let mut archive = Archive::new(bytes.clone());
    let workspace = archive.json("workspace.json");
    let exported: Vec<&str> = workspace["task_fields"]
        .as_array()
        .unwrap()
        .iter()
        .map(|field| field["name"].as_str().unwrap())
        .collect();
    assert_eq!(
        exported,
        [
            "Blocked", "Due day", "Link", "Notes", "Points", "Stage", "Tags", "Unused"
        ]
    );
    let stage_export = workspace["task_fields"]
        .as_array()
        .unwrap()
        .iter()
        .find(|field| field["name"] == "Stage")
        .unwrap();
    assert_eq!(stage_export["kind"], "select");
    assert_eq!(stage_export["options"], stage["options"]);
    let general = workspace["projects"]
        .as_array()
        .unwrap()
        .iter()
        .find(|entry| entry["id"] == project.as_str())
        .unwrap();
    assert_eq!(general["fields"], json!(ids));
    let task_file = archive
        .names()
        .into_iter()
        .find(|name| name.starts_with("tasks/") && archive.json(name)["id"] == task.as_str())
        .unwrap();
    let field_values = archive.json(&task_file)["field_values"].clone();
    assert_eq!(field_values.as_array().unwrap().len(), 7);
    for (field, value) in ids.iter().zip(&values) {
        assert!(
            field_values
                .as_array()
                .unwrap()
                .contains(&json!({"field_id": field, "value": value})),
            "{field} = {value} in {field_values}"
        );
    }

    // The target already has "Stage" (select, with "Done" only) and a text "Points".
    let target = harness
        .ok(
            &harness.owner,
            "POST",
            "/api/v1/workspaces",
            Some(json!({"name": "Target"})),
        )
        .await["id"]
        .as_str()
        .unwrap()
        .to_owned();
    let target_path = format!("/api/v1/workspaces/{target}/task-fields");
    let existing_stage = harness
        .ok(
            &harness.owner,
            "POST",
            &target_path,
            Some(json!({"name": "stage", "kind": "select", "options": [color("Done")]})),
        )
        .await;
    harness
        .ok(
            &harness.owner,
            "POST",
            &target_path,
            Some(json!({"name": "Points", "kind": "text"})),
        )
        .await;
    import_archive(&harness, &target, &bytes).await;

    let imported = gallery(&harness.database, &target).await;
    let names: Vec<(&str, &str)> = imported
        .iter()
        .map(|(name, _, kind, _)| (name.as_str(), kind.as_str()))
        .collect();
    assert_eq!(
        names,
        [
            ("Blocked", "checkbox"),
            ("Due day", "date"),
            ("Link", "url"),
            ("Notes", "text"),
            ("Points", "text"),
            ("Points (2)", "number"),
            ("stage", "select"),
            ("Tags", "multi_select"),
            ("Unused", "text"),
        ]
    );
    let merged = imported.iter().find(|(name, ..)| name == "stage").unwrap();
    assert_eq!(
        merged.1,
        existing_stage["id"].as_str().unwrap(),
        "merged, not created"
    );
    let merged_names: Vec<&str> = merged
        .3
        .as_array()
        .unwrap()
        .iter()
        .map(|option| option["name"].as_str().unwrap())
        .collect();
    assert_eq!(merged_names, ["Done", "Open"]);
    let (shown, values_here) = fields_in_use(&harness.database, &target).await;
    let order: Vec<&str> = shown.iter().map(|(_, field)| field.as_str()).collect();
    assert_eq!(
        order,
        [
            "stage",
            "Tags",
            "Points (2)",
            "Notes",
            "Due day",
            "Blocked",
            "Link"
        ]
    );
    let option_id = |field: &str, name: &str| {
        let (_, _, _, options) = imported.iter().find(|(n, ..)| n == field).unwrap();
        options
            .as_array()
            .unwrap()
            .iter()
            .find(|option| option["name"] == name)
            .unwrap()["id"]
            .clone()
    };
    assert_eq!(
        values_here,
        [
            ("Fielded".to_owned(), "Blocked".to_owned(), json!(true)),
            (
                "Fielded".to_owned(),
                "Due day".to_owned(),
                json!("2026-03-01")
            ),
            (
                "Fielded".to_owned(),
                "Link".to_owned(),
                json!("https://example.com/a")
            ),
            (
                "Fielded".to_owned(),
                "Notes".to_owned(),
                json!("Some notes")
            ),
            ("Fielded".to_owned(), "Points (2)".to_owned(), json!(12.5)),
            (
                "Fielded".to_owned(),
                "stage".to_owned(),
                option_id("stage", "Done")
            ),
            (
                "Fielded".to_owned(),
                "Tags".to_owned(),
                json!([option_id("Tags", "C"), option_id("Tags", "A")])
            ),
        ]
    );

    // An archive written before task fields: the task still imports, without fields.
    let old = rewrite_archive(&bytes, |name, value| {
        if name == "workspace.json" {
            value.as_object_mut().unwrap().remove("task_fields");
            for project in value["projects"].as_array_mut().unwrap() {
                project.as_object_mut().unwrap().remove("fields");
            }
        } else if name.starts_with("tasks/") {
            value.as_object_mut().unwrap().remove("field_values");
        }
    });
    let old_target = harness
        .ok(
            &harness.owner,
            "POST",
            "/api/v1/workspaces",
            Some(json!({"name": "Old"})),
        )
        .await["id"]
        .as_str()
        .unwrap()
        .to_owned();
    import_archive(&harness, &old_target, &old).await;
    assert!(gallery(&harness.database, &old_target).await.is_empty());
    let titles: Vec<String> =
        sqlx::query_scalar("SELECT title FROM tasks WHERE workspace_id = $1 AND title = 'Fielded'")
            .bind(&old_target)
            .fetch_all(harness.database.pool())
            .await
            .unwrap();
    assert_eq!(titles, ["Fielded"]);

    // Malformed field data is left out; the rest imports.
    let stage_id = stage["id"].as_str().unwrap().to_owned();
    let notes_id = ids[3].as_str().unwrap().to_owned();
    let points_id = ids[2].as_str().unwrap().to_owned();
    let bad = rewrite_archive(&bytes, |name, value| {
        if name == "workspace.json" {
            let fields = value["task_fields"].as_array_mut().unwrap();
            fields.push(json!({"id": "formula", "name": "Formula", "kind": "formula"}));
            fields.push(json!({"id": 5, "kind": []}));
            fields.push(json!({"id": "blank", "name": "   ", "kind": "text"}));
            fields.push(json!("not a field"));
            for field in fields.iter_mut() {
                if field["id"] == stage_id.as_str() {
                    field["options"] = json!("nope");
                }
            }
            value["projects"][0]["fields"] = json!([stage_id, 7, "missing", notes_id]);
        } else if name.starts_with("tasks/") {
            value["field_values"] = json!([
                {"field_id": stage_id, "value": "forged-option"},
                {"field_id": points_id, "value": "not a number"},
                {"field_id": notes_id, "value": "x".repeat(5_000)},
                {"field_id": "missing", "value": 1},
                {"no": "field"},
                {"field_id": notes_id, "value": "Kept"},
            ]);
        }
    });
    let bad_target = harness
        .ok(
            &harness.owner,
            "POST",
            "/api/v1/workspaces",
            Some(json!({"name": "Bad"})),
        )
        .await["id"]
        .as_str()
        .unwrap()
        .to_owned();
    import_archive(&harness, &bad_target, &bad).await;
    let bad_gallery = gallery(&harness.database, &bad_target).await;
    let bad_names: Vec<&str> = bad_gallery.iter().map(|(name, ..)| name.as_str()).collect();
    assert_eq!(
        bad_names,
        [
            "Blocked", "Due day", "Link", "Notes", "Points", "Stage", "Tags", "Unused"
        ]
    );
    let bad_stage = bad_gallery
        .iter()
        .find(|(name, ..)| name == "Stage")
        .unwrap();
    assert_eq!(bad_stage.3, json!([]), "unreadable options are left out");
    let (shown, values_here) = fields_in_use(&harness.database, &bad_target).await;
    let order: Vec<&str> = shown.iter().map(|(_, field)| field.as_str()).collect();
    assert_eq!(order, ["Stage", "Notes"]);
    assert_eq!(
        values_here,
        [("Fielded".to_owned(), "Notes".to_owned(), json!("Kept"))]
    );
}
