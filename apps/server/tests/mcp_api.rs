use std::sync::Arc;

use axum::body::{Body, to_bytes};
use axum::http::{Request, StatusCode, header};
use orbit_platform::{
    HttpLimits, HttpPlatformLayer, Id, OriginPolicy, PasswordService, TestDatabase, TimestampMillis,
};
use orbit_server::mcp::{McpState, router};
use orbit_server::repositories::api_tokens::{ApiTokenRepository, ApiTokenScope};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use orbit_server::repositories::pages::revision;
use orbit_server::repositories::task_filter::{DisplayOptions, ViewState, parse_filter};
use orbit_server::repositories::tasks::{CreateTask, TaskRecord, TaskRepository};
use orbit_server::repositories::views::{ViewCreate, ViewRepository, Visibility};
use serde_json::{Value, json};
use tower::ServiceExt;

struct Fixture {
    database: TestDatabase,
    app: axum::Router,
    tokens: ApiTokenRepository,
    tasks: TaskRepository,
    user: Id,
    workspace: Id,
    project: Id,
    other_project: Id,
    token: String,
    token_id: Id,
    task: Id,
    other_task: Id,
}

impl Fixture {
    async fn new() -> Self {
        let database = TestDatabase::new().await.unwrap();
        let identity = IdentityRepository::new((*database).clone());
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "setup",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "setup".into(),
                    email: "owner@example.com".into(),
                    display_name: "Owner".into(),
                    password_hash: PasswordService::default()
                        .hash("correct horse battery")
                        .unwrap(),
                    workspace_name: "Orbit".into(),
                    project_name: "General".into(),
                },
                now,
            )
            .await
            .unwrap();
        let tasks = TaskRepository::new((*database).clone());
        let other = tasks
            .create_project(
                setup.workspace_id,
                setup.user_id,
                "Private".into(),
                "PRV".into(),
                "#ff0000".into(),
                false,
                "test",
                now,
            )
            .await
            .unwrap();
        let task = create_task(
            &tasks,
            &database,
            setup.workspace_id,
            setup.user_id,
            setup.project_id,
            "Approved task",
        )
        .await;
        let other_task = create_task(
            &tasks,
            &database,
            setup.workspace_id,
            setup.user_id,
            other.id,
            "Secret task",
        )
        .await;
        let tokens = ApiTokenRepository::new((*database).clone());
        let issued = tokens
            .create(
                setup.workspace_id,
                setup.user_id,
                "MCP".into(),
                vec![setup.project_id],
                &[ApiTokenScope::TasksRead],
                false,
                None,
                "test",
                now,
            )
            .await
            .unwrap();
        let app = router(
            McpState::new(Arc::new(tokens.clone()), Arc::new(tasks.clone())),
            "https://orbit.test",
        )
        // The app's limits: JSON bodies up to 2 MiB, so the MCP route's own limit answers first.
        .layer(
            HttpPlatformLayer::new(OriginPolicy::new("https://orbit.test")).with_limits(
                HttpLimits {
                    max_body_bytes: 100 * 1024 * 1024,
                    ..HttpLimits::default()
                },
            ),
        );
        Self {
            database,
            app,
            tokens,
            tasks,
            user: setup.user_id,
            workspace: setup.workspace_id,
            project: setup.project_id,
            other_project: other.id,
            token: issued.token,
            token_id: issued.api_token.id,
            task,
            other_task,
        }
    }

    async fn rpc(&self, method: &str, params: Value) -> Value {
        rpc(&self.app, &self.token, method, params).await
    }

    async fn tool(&self, name: &str, arguments: Value) -> Value {
        self.rpc("tools/call", json!({"name": name, "arguments": arguments}))
            .await
    }
}

async fn create_task(
    tasks: &TaskRepository,
    database: &TestDatabase,
    workspace: Id,
    user: Id,
    project: Id,
    title: &str,
) -> Id {
    let status: String = sqlx::query_scalar(
        "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1",
    )
    .bind(project.to_string())
    .fetch_one(database.pool())
    .await
    .unwrap();
    tasks
        .create_task(
            workspace,
            user,
            CreateTask {
                project_id: project,
                status_id: status.parse().unwrap(),
                title: title.into(),
                description: "Description".into(),
                description_json: None,
                source_url: None,
                priority: "none".into(),
                position: None,
                assignee_ids: vec![],
                label_ids: vec![],
                due_start_at: None,
                due_at: None,
                parent_task_id: None,
                milestone_id: None,
                cycle_id: None,
                estimate: None,
            },
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap()
        .task
        .id
}

/// The `version` that the tools show for `task` (its revision).
fn token_version(task: &TaskRecord) -> u64 {
    revision(task.version, task.updated_at)
}

fn request(token: Option<&str>, method: &str, params: Value) -> Request<Body> {
    let mut builder = Request::builder()
        .method("POST")
        .uri("/mcp")
        .header(header::HOST, "orbit.test")
        .header(header::CONTENT_TYPE, "application/json")
        .header(header::ACCEPT, "application/json, text/event-stream")
        .header("mcp-protocol-version", "2025-11-25");
    if let Some(token) = token {
        builder = builder.header(header::AUTHORIZATION, format!("Bearer {token}"));
    }
    builder
        .body(Body::from(
            json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params}).to_string(),
        ))
        .unwrap()
}

/// The names in a `tools/list` answer.
fn tool_names(listing: &Value) -> Vec<String> {
    listing["result"]["tools"]
        .as_array()
        .unwrap()
        .iter()
        .map(|tool| tool["name"].as_str().unwrap().to_owned())
        .collect()
}

async fn rpc(app: &axum::Router, token: &str, method: &str, params: Value) -> Value {
    let response = app
        .clone()
        .oneshot(request(Some(token), method, params))
        .await
        .unwrap();
    let status = response.status();
    let body = to_bytes(response.into_body(), 1024 * 1024).await.unwrap();
    assert_eq!(status, StatusCode::OK, "{}", String::from_utf8_lossy(&body));
    serde_json::from_slice(&body).unwrap()
}

#[tokio::test]
async fn task_reads_are_filtered_before_pagination_and_hide_related_projects() {
    let fixture = Fixture::new().await;
    sqlx::query("UPDATE tasks SET parent_task_id = $1 WHERE id = $2")
        .bind(fixture.other_task.to_string())
        .bind(fixture.task.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let projects = fixture.tool("list_projects", json!({})).await;
    assert_eq!(
        projects["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    assert_eq!(
        projects["result"]["structuredContent"]["items"][0]["id"],
        fixture.project.to_string()
    );
    let list = fixture.tool("list_tasks", json!({"limit": 1})).await;
    let items = list["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap();
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["id"], fixture.task.to_string());
    assert!(list["result"]["structuredContent"]["next_cursor"].is_null());
    let task = fixture
        .tool("get_task", json!({"task_id": fixture.task}))
        .await;
    assert_eq!(
        task["result"]["structuredContent"]["title"],
        "Approved task"
    );
    assert!(!task.to_string().contains("Secret task"));
    assert!(!task.to_string().contains(&fixture.other_task.to_string()));
    let denied = fixture
        .tool("get_task", json!({"task_id": fixture.other_task}))
        .await;
    assert_eq!(denied["result"]["isError"], true);
    // An identifier (`KEY-N`) names a task too; one outside the grant stays hidden.
    for (project, task) in [
        (fixture.project, fixture.task),
        (fixture.other_project, fixture.other_task),
    ] {
        let (key, number): (String, i64) = sqlx::query_as(
            "SELECT projects.project_key, tasks.number FROM tasks JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1",
        )
        .bind(task.to_string())
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
        let read = fixture
            .tool(
                "get_task",
                json!({"task_id": format!("{}-{number}", key.to_lowercase())}),
            )
            .await;
        if project == fixture.project {
            assert_eq!(read["result"]["structuredContent"]["id"], task.to_string());
            assert_eq!(read["result"]["structuredContent"]["number"], number);
        } else {
            assert_eq!(read["result"]["isError"], true);
        }
    }
    let denied = fixture
        .tool("list_tasks", json!({"project_id": fixture.other_project}))
        .await;
    assert_eq!(denied["result"]["isError"], true);
    let secret_search = fixture.tool("list_tasks", json!({"query": "Secret"})).await;
    assert!(
        secret_search["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .is_empty()
    );
}

#[tokio::test]
async fn list_tasks_with_a_view_id_lists_the_view_s_tasks_within_the_grant() {
    let fixture = Fixture::new().await;
    create_task(
        &fixture.tasks,
        &fixture.database,
        fixture.workspace,
        fixture.user,
        fixture.project,
        "Release notes",
    )
    .await;
    // The view matches "task" in both projects; the grant keeps "Secret task" out.
    let view = ViewRepository::new((*fixture.database).clone())
        .create_view(
            fixture.workspace,
            fixture.user,
            ViewCreate {
                name: "Tasks".into(),
                description: String::new(),
                icon: None,
                color: None,
                visibility: Visibility::Personal,
                state: ViewState {
                    filter: parse_filter(&json!({"op": "and", "children": [
                        {"field": "text", "operator": "contains", "value": "task"}
                    ]}))
                    .unwrap(),
                    display: DisplayOptions::default(),
                },
            },
            "test",
        )
        .await
        .unwrap();
    let list = fixture
        .tool("list_tasks", json!({"view_id": view.id}))
        .await;
    let titles: Vec<&str> = list["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|task| task["title"].as_str().unwrap())
        .collect();
    assert_eq!(titles, ["Approved task"]);
    let missing = fixture
        .tool("list_tasks", json!({"view_id": Id::new_v7()}))
        .await;
    assert_eq!(missing["result"]["isError"], true);
}

#[tokio::test]
async fn cursors_continue_only_within_the_approved_query() {
    let fixture = Fixture::new().await;
    let second = create_task(
        &fixture.tasks,
        &fixture.database,
        fixture.workspace,
        fixture.user,
        fixture.project,
        "Second task",
    )
    .await;
    let first = fixture.tool("list_tasks", json!({"limit": 1})).await;
    let cursor = first["result"]["structuredContent"]["next_cursor"]
        .as_str()
        .unwrap();
    let next = fixture
        .tool("list_tasks", json!({"limit": 1, "cursor": cursor}))
        .await;
    assert_eq!(
        next["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .len(),
        1
    );
    assert_ne!(
        first["result"]["structuredContent"]["items"][0]["id"],
        next["result"]["structuredContent"]["items"][0]["id"]
    );
    let all = fixture.tool("list_tasks", json!({})).await;
    let ids: Vec<_> = all["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["id"].as_str().unwrap())
        .collect();
    assert!(ids.contains(&fixture.task.to_string().as_str()));
    assert!(ids.contains(&second.to_string().as_str()));
    let changed = fixture
        .tool("list_tasks", json!({"query": "Second", "cursor": cursor}))
        .await;
    assert_eq!(changed["result"]["isError"], true);
    let found = fixture.tool("list_tasks", json!({"query": "Second"})).await;
    assert_eq!(
        found["result"]["structuredContent"]["items"][0]["id"],
        second.to_string()
    );
}

#[tokio::test]
async fn bearer_credentials_are_required_and_checked_on_every_request() {
    let fixture = Fixture::new().await;
    for token in [None, Some("invalid")] {
        let response = fixture
            .app
            .clone()
            .oneshot(request(token, "tools/list", json!({})))
            .await
            .unwrap();
        assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
        assert!(response.headers().contains_key(header::WWW_AUTHENTICATE));
    }
    let issued = fixture
        .tokens
        .create(
            fixture.workspace,
            fixture.user,
            "Write only".into(),
            vec![fixture.project],
            &[ApiTokenScope::TasksWrite],
            false,
            None,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let response = fixture
        .app
        .clone()
        .oneshot(request(Some(&issued.token), "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::OK);
    let listing = fixture.rpc("tools/list", json!({})).await;
    assert!(listing.get("error").is_none(), "{listing}");
    fixture
        .tokens
        .revoke(
            fixture.workspace,
            fixture.token_id,
            fixture.user,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let response = fixture
        .app
        .clone()
        .oneshot(request(Some(&fixture.token), "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn removed_membership_and_expired_tokens_stop_access() {
    let fixture = Fixture::new().await;
    sqlx::query("UPDATE api_tokens SET expires_at = 1 WHERE id = $1")
        .bind(fixture.token_id.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let response = fixture
        .app
        .clone()
        .oneshot(request(Some(&fixture.token), "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
    sqlx::query("UPDATE api_tokens SET expires_at = NULL WHERE id = $1")
        .bind(fixture.token_id.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    // Transfer ownership before removing the original owner's membership.
    let new_owner = Id::new_v7();
    let membership = Id::new_v7();
    sqlx::query("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) SELECT $1, 'new-owner@example.com', 'new-owner@example.com', 'New owner', password_hash, created_at, updated_at FROM users WHERE id = $2")
        .bind(new_owner.to_string()).bind(fixture.user.to_string())
        .execute(fixture.database.pool()).await.unwrap();
    sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'admin', 1, 1)")
        .bind(membership.to_string()).bind(fixture.workspace.to_string()).bind(new_owner.to_string())
        .execute(fixture.database.pool()).await.unwrap();
    sqlx::query("UPDATE workspaces SET owner_membership_id = $1 WHERE id = $2")
        .bind(membership.to_string())
        .bind(fixture.workspace.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    sqlx::query("DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2")
        .bind(fixture.workspace.to_string())
        .bind(fixture.user.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let response = fixture
        .app
        .clone()
        .oneshot(request(Some(&fixture.token), "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn identity_is_request_local_and_not_reused_between_connections() {
    let fixture = Fixture::new().await;
    let other = fixture
        .tokens
        .create(
            fixture.workspace,
            fixture.user,
            "Other".into(),
            vec![fixture.other_project],
            &[ApiTokenScope::TasksRead],
            false,
            None,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let (approved, private) = tokio::join!(
        rpc(
            &fixture.app,
            &fixture.token,
            "tools/call",
            json!({"name": "list_tasks", "arguments": {}})
        ),
        rpc(
            &fixture.app,
            &other.token,
            "tools/call",
            json!({"name": "list_tasks", "arguments": {}})
        ),
    );
    assert_eq!(
        approved["result"]["structuredContent"]["items"][0]["id"],
        fixture.task.to_string()
    );
    assert_eq!(
        private["result"]["structuredContent"]["items"][0]["id"],
        fixture.other_task.to_string()
    );
}

#[tokio::test]
async fn unknown_write_tools_and_invalid_inputs_do_not_change_tasks() {
    let fixture = Fixture::new().await;
    let before: i64 = sqlx::query_scalar("SELECT count(*) FROM tasks")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    let result = fixture
        .tool("create_task", json!({"title": "Not permitted"}))
        .await;
    assert!(result.get("error").is_some());
    for args in [
        json!({"limit": 0}),
        json!({"limit": 101}),
        json!({"workspace_id": fixture.workspace}),
        json!({"project_id": "bad"}),
    ] {
        let result = fixture.tool("list_tasks", args).await;
        assert!(result.get("error").is_some(), "{result}");
    }
    let after: i64 = sqlx::query_scalar("SELECT count(*) FROM tasks")
        .fetch_one(fixture.database.pool())
        .await
        .unwrap();
    assert_eq!(before, after);
}

#[tokio::test]
async fn origin_and_host_checks_do_not_block_non_browser_clients() {
    let fixture = Fixture::new().await;
    let init = fixture.rpc("initialize", json!({"protocolVersion": "2025-11-25", "capabilities": {}, "clientInfo": {"name": "test", "version": "1"}})).await;
    assert_eq!(init["result"]["serverInfo"]["name"], "orbit");
    for (name, value) in [
        (header::ORIGIN, "https://evil.test"),
        (header::HOST, "evil.test"),
    ] {
        let mut req = request(Some(&fixture.token), "tools/list", json!({}));
        req.headers_mut().insert(name, value.parse().unwrap());
        let response = fixture.app.clone().oneshot(req).await.unwrap();
        assert_eq!(response.status(), StatusCode::FORBIDDEN);
    }
    let mut req = request(Some(&fixture.token), "tools/list", json!({}));
    req.headers_mut()
        .append(header::AUTHORIZATION, "Bearer different".parse().unwrap());
    let response = fixture.app.clone().oneshot(req).await.unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn cross_workspace_and_deleted_resources_are_not_returned() {
    let fixture = Fixture::new().await;
    let workspaces = orbit_server::repositories::workspaces::WorkspaceRepository::new(
        (*fixture.database).clone(),
    );
    let other_workspace = workspaces
        .create(
            fixture.user,
            "Another workspace".into(),
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let other_project: String =
        sqlx::query_scalar("SELECT id FROM projects WHERE workspace_id = $1")
            .bind(other_workspace.id.to_string())
            .fetch_one(fixture.database.pool())
            .await
            .unwrap();
    let foreign = create_task(
        &fixture.tasks,
        &fixture.database,
        other_workspace.id,
        fixture.user,
        other_project.parse().unwrap(),
        "Foreign task",
    )
    .await;
    let result = fixture.tool("get_task", json!({"task_id": foreign})).await;
    assert_eq!(result["result"]["isError"], true);
    let result = fixture
        .tool("list_tasks", json!({"query": "Foreign"}))
        .await;
    assert!(
        result["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .is_empty()
    );
    sqlx::query("UPDATE tasks SET deleted_at = 1 WHERE id = $1")
        .bind(fixture.task.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let result = fixture
        .tool("get_task", json!({"task_id": fixture.task}))
        .await;
    assert_eq!(result["result"]["isError"], true);
    let result = fixture.tool("list_tasks", json!({})).await;
    assert!(
        result["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .is_empty()
    );
    sqlx::query("UPDATE projects SET deleted_at = 1 WHERE id = $1")
        .bind(fixture.project.to_string())
        .execute(fixture.database.pool())
        .await
        .unwrap();
    let response = fixture
        .app
        .clone()
        .oneshot(request(Some(&fixture.token), "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn mcp_route_is_mounted_in_the_application_and_rejects_oversized_bodies() {
    let root = tempfile::TempDir::new().unwrap();
    let mut config = orbit_platform::Config {
        environment: orbit_platform::EnvironmentMode::Development,
        app_key: Some(orbit_platform::AppKey::new([1; 32])),
        ..Default::default()
    };
    config.data.database = root.path().join("orbit.sqlite");
    config.data.attachments = root.path().join("attachments");
    config.data.backups = root.path().join("backups");
    let app = orbit_server::app::App::build(config, &crate::FRONTEND)
        .await
        .unwrap();
    let response = app
        .router()
        .oneshot(request(None, "tools/list", json!({})))
        .await
        .unwrap();
    assert_eq!(response.status(), StatusCode::UNAUTHORIZED);
    assert!(response.headers().contains_key(header::WWW_AUTHENTICATE));

    // The platform layer takes JSON bodies up to 2 MiB in the application (its default
    // `max_body_bytes` of 1 MiB would answer first), so the MCP limit of 1.5 MiB
    // (`MAX_REQUEST_BODY_BYTES`, raised for the upload tools) is the one that applies.
    let fixture = Fixture::new().await;
    let response = fixture
        .app
        .clone()
        .oneshot(request(
            Some(&fixture.token),
            "tools/call",
            json!({"name": "list_tasks", "arguments": {"query": "x".repeat(1600 * 1024)}}),
        ))
        .await
        .unwrap();
    let status = response.status();
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    assert_eq!(
        status,
        StatusCode::PAYLOAD_TOO_LARGE,
        "{}",
        String::from_utf8_lossy(&body)
    );
}

#[tokio::test]
async fn tools_list_includes_required_cache_fields_for_current_protocol() {
    let fixture = Fixture::new().await;
    for version in ["2026-07-28", "2025-11-25"] {
        let mut req = request(
            Some(&fixture.token),
            "tools/list",
            json!({"_meta": {"io.modelcontextprotocol/protocolVersion": version, "io.modelcontextprotocol/clientCapabilities": {}}}),
        );
        req.headers_mut()
            .insert("mcp-protocol-version", version.parse().unwrap());
        req.headers_mut()
            .insert("mcp-method", "tools/list".parse().unwrap());
        let response = fixture.app.clone().oneshot(req).await.unwrap();
        let status = response.status();
        let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        assert_eq!(status, StatusCode::OK, "{}", String::from_utf8_lossy(&body));
        let result: Value = serde_json::from_slice(&body).unwrap();
        assert_eq!(result["result"]["ttlMs"], 0, "{result}");
        assert_eq!(result["result"]["cacheScope"], "private", "{result}");
        let tools = result["result"]["tools"].as_array().unwrap();
        let names = tool_names(&result);
        for name in ["list_tasks", "list_task_fields", "get_task_field_values"] {
            assert!(names.contains(&name.to_owned()), "{names:?}");
        }
        for tool in tools {
            assert_eq!(tool["annotations"]["readOnlyHint"], true, "{tool}");
        }
    }
}

#[tokio::test]
async fn task_writes_require_scope_and_versions_and_stay_in_granted_projects() {
    let f = Fixture::new().await;
    let current = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let denied = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": token_version(&current), "title": "Changed"}),
        )
        .await;
    assert!(denied.get("error").is_some(), "{denied}");
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let updated = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": token_version(&current), "title": "Changed"}),
        )
        .await;
    assert_eq!(
        updated["result"]["structuredContent"]["title"], "Changed",
        "{updated}"
    );
    let stale = f
        .tool(
            "delete_task",
            json!({"task_id": f.task, "expected_version": token_version(&current)}),
        )
        .await;
    assert_eq!(stale["result"]["isError"], true, "{stale}");
    let secret = f
        .tasks
        .get_task(f.workspace, f.other_task, f.user)
        .await
        .unwrap();
    let denied = f
        .tool(
            "delete_task",
            json!({"task_id": f.other_task, "expected_version": token_version(&secret)}),
        )
        .await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let statuses = f
        .tool("list_task_statuses", json!({"project_id": f.project}))
        .await;
    assert!(
        !statuses["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .is_empty()
    );
    let status = current.status_id;
    let created = f
        .tool(
            "create_task",
            json!({"project_id": f.project, "status_id": status, "title": "Created by MCP"}),
        )
        .await;
    assert_eq!(
        created["result"]["structuredContent"]["title"], "Created by MCP",
        "{created}"
    );
    let id = &created["result"]["structuredContent"]["id"];
    let version = &created["result"]["structuredContent"]["version"];
    let deleted = f
        .tool(
            "delete_task",
            json!({"task_id": id, "expected_version": version}),
        )
        .await;
    assert_eq!(
        deleted["result"]["structuredContent"]["deleted"], true,
        "{deleted}"
    );
    // `permanent` deletes the task forever, also from the trash.
    let task_rows = || async {
        sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM tasks WHERE id = $1")
            .bind(id.as_str().unwrap())
            .fetch_one(f.database.pool())
            .await
            .unwrap()
    };
    assert_eq!(task_rows().await, 1, "the default delete only trashes");
    let purged = f
        .tool(
            "delete_task",
            json!({"task_id": id, "expected_version": version, "permanent": true}),
        )
        .await;
    assert_eq!(
        purged["result"]["structuredContent"]["deleted"], true,
        "{purged}"
    );
    assert_eq!(task_rows().await, 0);
    // An approved parent must not trash an unapproved child.
    sqlx::query("UPDATE tasks SET parent_task_id = $1 WHERE id = $2")
        .bind(f.task.to_string())
        .bind(f.other_task.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let current = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let denied = f
        .tool(
            "delete_task",
            json!({"task_id": f.task, "expected_version": token_version(&current)}),
        )
        .await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    assert!(
        f.tasks
            .get_task(f.workspace, f.other_task, f.user)
            .await
            .is_ok()
    );
    let denied = f.tool("update_task", json!({"task_id": f.task, "expected_version": token_version(&current), "title": "Forbidden tree write"})).await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
}

#[tokio::test]
async fn sub_issues_can_be_created_listed_moved_and_detached_within_the_grant() {
    let f = Fixture::new().await;
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let parent = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let key: String = sqlx::query_scalar("SELECT projects.project_key FROM projects WHERE id = $1")
        .bind(f.project.to_string())
        .fetch_one(f.database.pool())
        .await
        .unwrap();
    let identifier = format!("{key}-{}", parent.number);
    let created = f
        .tool(
            "create_task",
            json!({"project_id": f.project, "status_id": parent.status_id, "title": "Child", "parent_task_id": identifier}),
        )
        .await;
    let child = &created["result"]["structuredContent"];
    assert_eq!(child["parent_task_id"], f.task.to_string(), "{created}");
    assert_eq!(child["identifier"], format!("{key}-{}", parent.number + 1));
    assert!(
        child["url"]
            .as_str()
            .unwrap()
            .starts_with("https://orbit.test/tasks/")
    );
    let child_id: Id = child["id"].as_str().unwrap().parse().unwrap();
    let children = f
        .tool("list_tasks", json!({"parent_task_id": f.task}))
        .await;
    let items = children["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap();
    assert_eq!(items.len(), 1, "{children}");
    assert_eq!(items[0]["id"], child_id.to_string());
    // A parent outside the grant is neither listed nor usable.
    let hidden = f
        .tool("list_tasks", json!({"parent_task_id": f.other_task}))
        .await;
    assert_eq!(hidden["result"]["isError"], true, "{hidden}");
    let hidden = f
        .tool(
            "create_task",
            json!({"project_id": f.project, "status_id": parent.status_id, "title": "Hidden child", "parent_task_id": f.other_task}),
        )
        .await;
    assert_eq!(hidden["result"]["isError"], true, "{hidden}");
    // A task cannot move under its own sub-issue.
    let cycle = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": token_version(&parent), "parent_task_id": child_id}),
        )
        .await;
    assert_eq!(cycle["result"]["isError"], true, "{cycle}");
    assert!(cycle.to_string().contains("its own sub-issues"), "{cycle}");
    let current = f
        .tasks
        .get_task(f.workspace, child_id, f.user)
        .await
        .unwrap();
    let moved = f
        .tool(
            "update_task",
            json!({"task_id": child_id, "expected_version": token_version(&current), "parent_task_id": f.other_task}),
        )
        .await;
    assert_eq!(moved["result"]["isError"], true, "{moved}");
    let detached = f
        .tool(
            "update_task",
            json!({"task_id": child_id, "expected_version": token_version(&current), "parent_task_id": null}),
        )
        .await;
    assert!(
        detached["result"]["structuredContent"]["parent_task_id"].is_null(),
        "{detached}"
    );
    let current = f
        .tasks
        .get_task(f.workspace, child_id, f.user)
        .await
        .unwrap();
    assert!(current.parent.is_none());
    let attached = f
        .tool(
            "update_task",
            json!({"task_id": child_id, "expected_version": token_version(&current), "parent_task_id": f.task}),
        )
        .await;
    assert_eq!(
        attached["result"]["structuredContent"]["parent_task_id"],
        f.task.to_string(),
        "{attached}"
    );
}

#[tokio::test]
async fn agents_can_claim_unassign_and_comment_within_the_grant() {
    let f = Fixture::new().await;
    // get_me tells the agent which user id to assign.
    let me = f.tool("get_me", json!({})).await;
    assert_eq!(
        me["result"]["structuredContent"]["user"]["id"],
        f.user.to_string(),
        "{me}"
    );
    let members = f.tool("list_members", json!({})).await;
    assert_eq!(
        members["result"]["structuredContent"]["items"][0]["display_name"], "Owner",
        "{members}"
    );
    let labels = f
        .tool("list_labels", json!({"project_id": f.project}))
        .await;
    assert!(
        labels["result"]["structuredContent"]["items"].is_array(),
        "{labels}"
    );
    let hidden = f
        .tool("list_labels", json!({"project_id": f.other_project}))
        .await;
    assert_eq!(hidden["result"]["isError"], true, "{hidden}");
    // Writes need tasks:write.
    let denied = f
        .tool("create_comment", json!({"task_id": f.task, "body": "Hi"}))
        .await;
    assert!(denied.get("error").is_some(), "{denied}");
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let current = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let claimed = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": token_version(&current), "assignee_ids": [f.user]}),
        )
        .await;
    let claimed = &claimed["result"]["structuredContent"];
    assert_eq!(
        claimed["assignee_ids"],
        json!([f.user.to_string()]),
        "{claimed}"
    );
    // An unknown user is refused with a message that names the field.
    let stranger = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": claimed["version"], "assignee_ids": [Id::new_v7()]}),
        )
        .await;
    assert_eq!(stranger["result"]["isError"], true, "{stranger}");
    assert!(stranger.to_string().contains("assignee_ids"), "{stranger}");
    let unassigned = f
        .tool(
            "update_task",
            json!({"task_id": f.task, "expected_version": claimed["version"], "assignee_ids": []}),
        )
        .await;
    assert_eq!(
        unassigned["result"]["structuredContent"]["assignee_ids"],
        json!([]),
        "{unassigned}"
    );
    let comment = f
        .tool(
            "create_comment",
            json!({"task_id": f.task, "body": "PR opened, checks green"}),
        )
        .await;
    let comment = &comment["result"]["structuredContent"];
    assert_eq!(comment["body"], "PR opened, checks green", "{comment}");
    assert_eq!(comment["author_id"], f.user.to_string());
    assert!(comment.get("body_json").is_none(), "{comment}");
    let listed = f.tool("list_comments", json!({"task_id": f.task})).await;
    let items = listed["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap();
    assert_eq!(items.len(), 1, "{listed}");
    assert_eq!(items[0]["id"], comment["id"]);
    // Tasks outside the grant stay hidden for comments too.
    for (name, arguments) in [
        ("list_comments", json!({"task_id": f.other_task})),
        (
            "create_comment",
            json!({"task_id": f.other_task, "body": "Leak"}),
        ),
    ] {
        let hidden = f.tool(name, arguments).await;
        assert_eq!(hidden["result"]["isError"], true, "{name}: {hidden}");
    }
    let secret_comments: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM task_comments WHERE task_id = $1")
            .bind(f.other_task.to_string())
            .fetch_one(f.database.pool())
            .await
            .unwrap();
    assert_eq!(secret_comments, 0);
}

#[tokio::test]
async fn agents_set_replace_and_clear_task_labels() {
    let f = Fixture::new().await;
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let label = |project: Id, name: &str| {
        let tasks = &f.tasks;
        let name = name.to_string();
        async move {
            tasks
                .create_label(
                    f.workspace,
                    project,
                    f.user,
                    name,
                    "#ff0000".into(),
                    "test",
                    TimestampMillis::now(),
                )
                .await
                .unwrap()
                .id
                .to_string()
        }
    };
    let (bug, feature, secret) = (
        label(f.project, "Bug").await,
        label(f.project, "Feature").await,
        label(f.other_project, "Secret").await,
    );
    let listed = f
        .tool("list_labels", json!({"project_id": f.project}))
        .await;
    let names: Vec<&str> = listed["result"]["structuredContent"]["items"]
        .as_array()
        .unwrap()
        .iter()
        .map(|item| item["name"].as_str().unwrap())
        .collect();
    assert_eq!(names, ["Bug", "Feature"], "{listed}");
    let status: String = sqlx::query_scalar(
        "SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1",
    )
    .bind(f.project.to_string())
    .fetch_one(f.database.pool())
    .await
    .unwrap();
    let created = f
        .tool(
            "create_task",
            json!({"project_id": f.project, "status_id": status, "title": "Crash", "label_ids": [bug]}),
        )
        .await;
    let created = &created["result"]["structuredContent"];
    assert_eq!(created["label_ids"], json!([bug]), "{created}");
    let foreign = f
        .tool(
            "create_task",
            json!({"project_id": f.project, "status_id": status, "title": "Leak", "label_ids": [secret]}),
        )
        .await;
    assert_eq!(foreign["result"]["isError"], true, "{foreign}");
    assert!(foreign.to_string().contains("label_ids"), "{foreign}");

    let replaced = f
        .tool(
            "update_task",
            json!({"task_id": created["id"], "expected_version": created["version"], "label_ids": [feature]}),
        )
        .await;
    let replaced = &replaced["result"]["structuredContent"];
    assert_eq!(replaced["label_ids"], json!([feature]), "{replaced}");
    // A missing label_ids keeps the labels.
    let renamed = f
        .tool(
            "update_task",
            json!({"task_id": created["id"], "expected_version": replaced["version"], "title": "Crash on save"}),
        )
        .await;
    let renamed = &renamed["result"]["structuredContent"];
    assert_eq!(renamed["label_ids"], json!([feature]), "{renamed}");
    let duplicate = f
        .tool(
            "update_task",
            json!({"task_id": created["id"], "expected_version": renamed["version"], "label_ids": [bug, bug]}),
        )
        .await;
    assert_eq!(duplicate["result"]["isError"], true, "{duplicate}");
    let cleared = f
        .tool(
            "update_task",
            json!({"task_id": created["id"], "expected_version": renamed["version"], "label_ids": []}),
        )
        .await;
    assert_eq!(
        cleared["result"]["structuredContent"]["label_ids"],
        json!([]),
        "{cleared}"
    );
}

#[tokio::test]
async fn projects_can_be_created_only_by_all_projects_writers() {
    let f = Fixture::new().await;
    let create = json!({"name": "Agent tools", "key": "agt"});
    let denied = f.tool("create_project", create.clone()).await;
    assert!(
        denied.get("error").is_some(),
        "tasks:read cannot create: {denied}"
    );
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    // A token for chosen projects could not use the new project.
    let chosen = f.tool("create_project", create.clone()).await;
    assert_eq!(chosen["result"]["isError"], true, "{chosen}");
    assert!(chosen.to_string().contains("all projects"), "{chosen}");
    sqlx::query("UPDATE api_tokens SET all_projects = 1 WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let created = f.tool("create_project", create.clone()).await;
    let project = &created["result"]["structuredContent"];
    assert_eq!(project["key"], "AGT", "{created}");
    assert_eq!(project["color"], "#6366f1");
    // The next request sees the project and can put tasks in it.
    let listed = f.tool("list_projects", json!({})).await;
    assert!(
        listed["result"]["structuredContent"]["items"]
            .as_array()
            .unwrap()
            .iter()
            .any(|item| item["id"] == project["id"]),
        "{listed}"
    );
    let statuses = f
        .tool("list_task_statuses", json!({"project_id": project["id"]}))
        .await;
    let status = &statuses["result"]["structuredContent"]["items"][0]["id"];
    let task = f
        .tool(
            "create_task",
            json!({"project_id": project["id"], "status_id": status, "title": "First"}),
        )
        .await;
    assert_eq!(
        task["result"]["structuredContent"]["identifier"], "AGT-1",
        "{task}"
    );
    for (arguments, message) in [
        (create, "already exists"),
        (json!({"name": "Bad", "key": "A-B"}), "project key"),
        (json!({"name": " ", "key": "OK"}), "project name"),
        (
            json!({"name": "Bad", "key": "OK", "color": "red"}),
            "#rrggbb",
        ),
    ] {
        let refused = f.tool("create_project", arguments).await;
        assert!(
            refused.to_string().contains(message),
            "{message}: {refused}"
        );
    }
}

#[tokio::test]
async fn docs_and_chat_require_explicit_scopes_and_doc_writes_need_docs_write() {
    use orbit_platform::{
        AttachmentMutationCoordinator, LocalBlobStore, UploadLimits, UploadService,
    };
    use orbit_server::repositories::{
        chat::{ChannelCreate, ChatRepository, ConversationKind, SendInput},
        pages::{CreatePage, PageRepository, SpaceRequest},
    };
    let mut f = Fixture::new().await;
    let root = tempfile::tempdir().unwrap();
    let uploads = UploadService::new(
        (*f.database).clone(),
        Arc::new(LocalBlobStore::new(root.path().join("files"))),
        AttachmentMutationCoordinator::default(),
        UploadLimits::default(),
    );
    let pages = Arc::new(PageRepository::new((*f.database).clone()));
    let chat = Arc::new(ChatRepository::new((*f.database).clone(), uploads));
    let page = pages
        .create_page(
            f.workspace,
            f.user,
            CreatePage {
                kind: orbit_server::repositories::pages::PageKind::Page,
                parent_id: None,
                space: SpaceRequest::default(),
                title: "MCP document".into(),
                icon: None,
                position: None,
            },
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let channel = chat
        .create_channel(
            f.workspace,
            f.user,
            ChannelCreate {
                name: "mcp-channel".into(),
                topic: "".into(),
                category_id: None,
                kind: ConversationKind::Public,
                member_ids: vec![],
            },
        )
        .await
        .unwrap();
    let outsider = Id::new_v7();
    let mut tx = f.database.immediate_transaction().await.unwrap();
    sqlx::query("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ($1, 'outsider@example.com', 'outsider@example.com', 'Outsider', 'x', 1, 1)").bind(outsider.to_string()).execute(&mut *tx).await.unwrap();
    sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'member', 1, 1)").bind(Id::new_v7().to_string()).bind(f.workspace.to_string()).bind(outsider.to_string()).execute(&mut *tx).await.unwrap();
    tx.commit().await.unwrap();
    let secret_page = pages
        .create_page(
            f.workspace,
            outsider,
            CreatePage {
                kind: orbit_server::repositories::pages::PageKind::Page,
                parent_id: None,
                space: SpaceRequest {
                    private: Some(true),
                    teamspace_id: None,
                },
                title: "Hidden private document".into(),
                icon: None,
                position: None,
            },
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let secret_channel = chat
        .create_channel(
            f.workspace,
            outsider,
            ChannelCreate {
                name: "hidden-private-channel".into(),
                topic: "".into(),
                category_id: None,
                kind: ConversationKind::Private,
                member_ids: vec![],
            },
        )
        .await
        .unwrap();
    let send = |actor, conversation_id, body: &str| {
        let chat = chat.clone();
        let input = SendInput {
            conversation_id,
            thread_root_id: None,
            reply_to_id: None,
            body: body.into(),
            sticker_id: None,
            file_ids: vec![],
            online: vec![],
            also_in_channel: false,
            nonce: Id::new_v7().to_string(),
        };
        async move { chat.send_message(f.workspace, actor, input).await.unwrap() }
    };
    send(f.user, channel.value.id, "deploy pineapple tonight").await;
    send(outsider, secret_channel.value.id, "secret pineapple plan").await;
    f.app = router(
        McpState::new(Arc::new(f.tokens.clone()), Arc::new(f.tasks.clone()))
            .with_content(pages.clone(), chat),
        "https://orbit.test",
    );
    for name in ["list_docs", "list_conversations", "search_messages"] {
        let r = f.tool(name, json!({})).await;
        assert!(r.get("error").is_some(), "{r}");
    }
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read docs:read chat:read' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let docs = f.tool("list_docs", json!({})).await;
    assert!(docs.to_string().contains("MCP document"), "{docs}");
    // With project_id: the global docs and that project's teamspace, not other projects' docs.
    for (name, project) in [
        ("Approved docs", f.project),
        ("Other docs", f.other_project),
    ] {
        let teamspace = Id::new_v7();
        sqlx::query(
            "INSERT INTO teamspaces (id, workspace_id, name, position, version, project_id, created_at, updated_at) \
             VALUES ($1, $2, $3, 5, 0, $4, 1, 1)",
        )
        .bind(teamspace.to_string())
        .bind(f.workspace.to_string())
        .bind(name)
        .bind(project.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
        pages
            .create_page(
                f.workspace,
                f.user,
                CreatePage {
                    kind: orbit_server::repositories::pages::PageKind::Page,
                    parent_id: None,
                    space: SpaceRequest {
                        teamspace_id: Some(teamspace),
                        private: None,
                    },
                    title: format!("{name} page"),
                    icon: None,
                    position: None,
                },
                "test",
                TimestampMillis::now(),
            )
            .await
            .unwrap();
    }
    let all = f.tool("list_docs", json!({})).await.to_string();
    assert!(
        all.contains("Approved docs page") && all.contains("Other docs page"),
        "{all}"
    );
    let scoped = f
        .tool("list_docs", json!({"project_id": f.project}))
        .await
        .to_string();
    assert!(scoped.contains("MCP document"), "{scoped}");
    assert!(scoped.contains("Approved docs page"), "{scoped}");
    assert!(!scoped.contains("Other docs page"), "{scoped}");
    let denied = f
        .tool("list_docs", json!({"project_id": f.other_project}))
        .await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let doc = f.tool("get_doc", json!({"page_id": page.id})).await;
    assert_eq!(
        doc["result"]["structuredContent"]["title"], "MCP document",
        "{doc}"
    );
    let messages = f
        .tool(
            "list_messages",
            json!({"conversation_id": channel.value.id, "limit": 1}),
        )
        .await;
    assert!(
        messages["result"]["structuredContent"]["items"].is_array(),
        "{messages}"
    );
    let invalid = f
        .tool(
            "list_messages",
            json!({"conversation_id": channel.value.id, "limit": 101}),
        )
        .await;
    assert!(invalid.get("error").is_some(), "{invalid}");
    let chats = f.tool("list_conversations", json!({})).await;
    assert!(chats.to_string().contains("mcp-channel"), "{chats}");
    assert!(!docs.to_string().contains("Hidden private document"));
    assert!(!chats.to_string().contains("hidden-private-channel"));
    let denied = f.tool("get_doc", json!({"page_id": secret_page.id})).await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let denied = f
        .tool(
            "list_messages",
            json!({"conversation_id": secret_channel.value.id}),
        )
        .await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let found = f.tool("search_messages", json!({"query": "pineapp"})).await;
    let items = &found["result"]["structuredContent"]["items"];
    assert_eq!(items.as_array().map(Vec::len), Some(1), "{found}");
    assert_eq!(
        items[0]["message"]["body"], "deploy pineapple tonight",
        "{found}"
    );
    assert_eq!(
        items[0]["conversation_id"],
        json!(channel.value.id),
        "{found}"
    );
    let denied = f
        .tool(
            "search_messages",
            json!({"query": "pineapple", "conversation_id": secret_channel.value.id}),
        )
        .await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let invalid = f
        .tool("search_messages", json!({"query": "x".repeat(501)}))
        .await;
    assert!(invalid.get("error").is_some(), "{invalid}");
    let listing = tool_names(&f.rpc("tools/list", json!({})).await);
    assert!(
        listing.contains(&"search_messages".to_owned()),
        "{listing:?}"
    );
    assert!(!listing.contains(&"send_message".to_owned()), "{listing:?}");
    assert!(!listing.contains(&"create_doc".to_owned()), "{listing:?}");
    let denied = f.tool("get_doc", json!({"page_id": Id::new_v7()})).await;
    assert_eq!(denied["result"]["isError"], true, "{denied}");
    let refused = f.tool("create_doc", json!({"title": "x"})).await;
    assert!(refused.get("error").is_some(), "{refused}");

    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read docs:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let listing = f.rpc("tools/list", json!({})).await.to_string();
    for name in ["create_doc", "update_doc", "get_doc"] {
        assert!(listing.contains(name), "{name}: {listing}");
    }
    let created = f
        .tool(
            "create_doc",
            json!({"title": "Agent notes", "markdown": "## Findings\n\nAll good."}),
        )
        .await;
    let doc = &created["result"]["structuredContent"];
    assert_eq!(doc["title"], "Agent notes", "{created}");
    assert_eq!(doc["content"][0]["type"], "heading", "{created}");
    let updated = f
        .tool(
            "update_doc",
            json!({"page_id": doc["id"], "expected_version": doc["version"], "markdown": "Rewritten."}),
        )
        .await;
    let text = &updated["result"]["structuredContent"]["content"][0]["content"][0]["text"];
    assert_eq!(text, "Rewritten.", "{updated}");
    let read = f.tool("get_doc", json!({"page_id": doc["id"]})).await;
    let markdown = &read["result"]["structuredContent"]["markdown"];
    assert_eq!(markdown, "Rewritten.\n", "{read}");
    let stale = f
        .tool(
            "update_doc",
            json!({"page_id": doc["id"], "expected_version": doc["version"], "title": "x"}),
        )
        .await;
    assert_eq!(stale["result"]["isError"], true, "{stale}");
    assert!(stale.to_string().contains("version changed"), "{stale}");
}

#[tokio::test]
async fn writes_are_refused_in_a_read_only_cloud_workspace() {
    let f = Fixture::new().await;
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read tasks:write docs:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    // Not the exempt root workspace and past its trial, so without a subscription it is read-only.
    sqlx::query("UPDATE workspaces SET trial_started_at = 0, billing_exempt = 0 WHERE id = $1")
        .bind(f.workspace.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let _billing = orbit_server::billing::Billing::new(
        orbit_platform::BillingConfig::new(
            orbit_platform::Secret::new("sk_test_unused"),
            orbit_platform::Secret::new("whsec_unused"),
            vec![],
        ),
        (*f.database).clone(),
        "https://orbit.test",
    );
    let current = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let calls = [
        (
            "create_task",
            json!({"project_id": f.project, "status_id": current.status_id, "title": "Created"}),
        ),
        (
            "update_task",
            json!({"task_id": f.task, "expected_version": token_version(&current), "title": "Changed"}),
        ),
        (
            "delete_task",
            json!({"task_id": f.task, "expected_version": token_version(&current)}),
        ),
        ("create_doc", json!({"title": "Created"})),
    ];
    for (name, arguments) in calls {
        let refused = f.tool(name, arguments).await;
        assert_eq!(refused["result"]["isError"], true, "{name}: {refused}");
        assert!(
            refused.to_string().contains("read-only"),
            "{name}: {refused}"
        );
    }
    let after = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    assert_eq!(after.version, current.version);
    let count: i64 = sqlx::query_scalar("SELECT count(*) FROM tasks WHERE workspace_id = $1")
        .bind(f.workspace.to_string())
        .fetch_one(f.database.pool())
        .await
        .unwrap();
    assert_eq!(count, 2);
    // Reads stay open.
    let read = f.tool("get_task", json!({"task_id": f.task})).await;
    assert_eq!(
        read["result"]["structuredContent"]["title"],
        "Approved task"
    );
}

#[tokio::test]
async fn doc_and_chat_reads_report_database_errors_as_errors() {
    use orbit_platform::{
        AttachmentMutationCoordinator, LocalBlobStore, UploadLimits, UploadService,
    };
    use orbit_server::repositories::{chat::ChatRepository, pages::PageRepository};
    let mut f = Fixture::new().await;
    let root = tempfile::tempdir().unwrap();
    let uploads = UploadService::new(
        (*f.database).clone(),
        Arc::new(LocalBlobStore::new(root.path().join("files"))),
        AttachmentMutationCoordinator::default(),
        UploadLimits::default(),
    );
    f.app = router(
        McpState::new(Arc::new(f.tokens.clone()), Arc::new(f.tasks.clone())).with_content(
            Arc::new(PageRepository::new((*f.database).clone())),
            Arc::new(ChatRepository::new((*f.database).clone(), uploads)),
        ),
        "https://orbit.test",
    );
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read docs:read chat:read' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let missing = f.tool("get_doc", json!({"page_id": Id::new_v7()})).await;
    assert_eq!(missing["result"]["isError"], true, "{missing}");
    for table in ["pages", "chat_conversations"] {
        sqlx::query(sqlx::AssertSqlSafe(format!(
            "ALTER TABLE {table} RENAME TO {table}_unavailable"
        )))
        .execute(f.database.pool())
        .await
        .unwrap();
    }
    for (name, arguments) in [
        ("list_docs", json!({})),
        ("get_doc", json!({"page_id": Id::new_v7()})),
        ("list_conversations", json!({})),
    ] {
        let failed = f.tool(name, arguments).await;
        assert_eq!(failed["error"]["code"], -32603, "{name}: {failed}");
    }
}

#[tokio::test]
async fn agents_upload_doc_images_and_locked_or_hidden_docs_store_nothing() {
    use base64::Engine;
    use orbit_platform::{
        AttachmentMutationCoordinator, LocalBlobStore, UploadLimits, UploadService,
    };
    use orbit_server::repositories::{
        chat::ChatRepository,
        pages::{CreatePage, PageKind, PageRepository, SpaceRequest},
    };
    const PNG: &[u8] = b"\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82";
    let png = base64::engine::general_purpose::STANDARD.encode(PNG);
    let mut f = Fixture::new().await;
    let root = tempfile::tempdir().unwrap();
    let uploads = UploadService::new(
        (*f.database).clone(),
        Arc::new(LocalBlobStore::new(root.path().join("files"))),
        AttachmentMutationCoordinator::default(),
        UploadLimits::default(),
    );
    let pages = Arc::new(PageRepository::new((*f.database).clone()));
    f.app = router(
        McpState::new(Arc::new(f.tokens.clone()), Arc::new(f.tasks.clone()))
            .with_content(
                pages.clone(),
                Arc::new(ChatRepository::new((*f.database).clone(), uploads.clone())),
            )
            .with_uploads(uploads),
        "https://orbit.test",
    );
    sqlx::query("UPDATE api_tokens SET scopes = 'tasks:read docs:read docs:write' WHERE id = $1")
        .bind(f.token_id.to_string())
        .execute(f.database.pool())
        .await
        .unwrap();
    let files = || async {
        sqlx::query_scalar::<_, i64>("SELECT COUNT(*) FROM page_files")
            .fetch_one(f.database.pool())
            .await
            .unwrap()
    };

    let created = f.tool("create_doc", json!({"title": "Design A"})).await;
    let doc = created["result"]["structuredContent"].clone();
    let uploaded = f
        .tool(
            "upload_doc_file",
            json!({"page_id": doc["id"], "filename": "design-a.png", "content_base64": png}),
        )
        .await;
    let file = &uploaded["result"]["structuredContent"];
    assert_eq!(file["mime_type"], "image/png", "{uploaded}");
    let url = file["url"].as_str().unwrap().to_owned();
    let updated = f
        .tool(
            "update_doc",
            json!({"page_id": doc["id"], "expected_version": doc["version"], "markdown": format!("![design-a.png]({url})")}),
        )
        .await;
    let block = &updated["result"]["structuredContent"]["content"][0];
    assert_eq!(block["type"], "image", "{updated}");
    assert_eq!(block["props"]["url"], url.as_str(), "{updated}");
    assert_eq!(files().await, 1);

    // A locked doc refuses the file and stores nothing.
    pages
        .set_lock(
            f.workspace,
            doc["id"].as_str().unwrap().parse().unwrap(),
            f.user,
            true,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let locked = f
        .tool(
            "upload_doc_file",
            json!({"page_id": doc["id"], "filename": "b.png", "content_base64": png}),
        )
        .await;
    assert_eq!(locked["result"]["isError"], true, "{locked}");
    assert!(
        locked.to_string().contains("Document is locked"),
        "{locked}"
    );

    // Another member's private doc looks missing.
    let outsider = Id::new_v7();
    sqlx::query("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ($1, 'outsider@example.com', 'outsider@example.com', 'Outsider', 'x', 1, 1)").bind(outsider.to_string()).execute(f.database.pool()).await.unwrap();
    sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'member', 1, 1)").bind(Id::new_v7().to_string()).bind(f.workspace.to_string()).bind(outsider.to_string()).execute(f.database.pool()).await.unwrap();
    let secret = pages
        .create_page(
            f.workspace,
            outsider,
            CreatePage {
                kind: PageKind::Page,
                parent_id: None,
                space: SpaceRequest {
                    private: Some(true),
                    teamspace_id: None,
                },
                title: "Private".into(),
                icon: None,
                position: None,
            },
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let hidden = f
        .tool(
            "upload_doc_file",
            json!({"page_id": secret.id, "filename": "c.png", "content_base64": png}),
        )
        .await;
    assert_eq!(hidden["result"]["isError"], true, "{hidden}");

    // Over 1 MiB is refused before anything is stored.
    let big = base64::engine::general_purpose::STANDARD.encode(vec![0_u8; 1024 * 1024 + 1]);
    let oversized = f
        .tool(
            "upload_doc_file",
            json!({"page_id": doc["id"], "filename": "big.bin", "content_base64": big}),
        )
        .await;
    assert!(oversized.get("error").is_some(), "{oversized}");
    assert_eq!(files().await, 1);
}

#[tokio::test]
async fn comments_reply_and_mention_and_tasks_move_only_within_the_grant() {
    let f = Fixture::new().await;
    let target = f
        .tasks
        .create_project(
            f.workspace,
            f.user,
            "Target".into(),
            "TGT".into(),
            "#0000ff".into(),
            false,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap();
    let member = Id::new_v7();
    sqlx::query("INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ($1, 'mia@example.com', 'mia@example.com', 'Mia', 'x', 1, 1)")
        .bind(member.to_string()).execute(f.database.pool()).await.unwrap();
    sqlx::query("INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ($1, $2, $3, 'member', 1, 1)")
        .bind(Id::new_v7().to_string()).bind(f.workspace.to_string()).bind(member.to_string())
        .execute(f.database.pool()).await.unwrap();
    let token = f
        .tokens
        .create(
            f.workspace,
            f.user,
            "Mover".into(),
            vec![f.project, target.id],
            &[ApiTokenScope::TasksWrite],
            false,
            None,
            "test",
            TimestampMillis::now(),
        )
        .await
        .unwrap()
        .token;
    let tool = |name: &'static str, arguments: Value| {
        let (app, token) = (f.app.clone(), token.clone());
        async move {
            rpc(
                &app,
                &token,
                "tools/call",
                json!({"name": name, "arguments": arguments}),
            )
            .await
        }
    };

    let root = tool("create_comment", json!({"task_id": f.task, "body": "Root"})).await;
    let root_id = root["result"]["structuredContent"]["id"].clone();
    let reply = tool(
        "create_comment",
        json!({"task_id": f.task, "body": "@Mia see this", "parent_id": root_id, "mentioned_user_ids": [member]}),
    )
    .await;
    assert_eq!(
        reply["result"]["structuredContent"]["parent_id"], root_id,
        "{reply}"
    );
    let notified: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM notifications WHERE recipient_user_id = $1 AND kind = 'comment_mentioned'",
    )
    .bind(member.to_string())
    .fetch_one(f.database.pool())
    .await
    .unwrap();
    assert_eq!(notified, 1);

    let current = f.tasks.get_task(f.workspace, f.task, f.user).await.unwrap();
    let refused = tool(
        "update_task",
        json!({"task_id": f.task, "expected_version": token_version(&current), "project_id": f.other_project}),
    )
    .await;
    assert_eq!(refused["result"]["isError"], true, "{refused}");
    let moved = tool(
        "update_task",
        json!({"task_id": f.task, "expected_version": token_version(&current), "project_id": target.id}),
    )
    .await;
    assert_eq!(
        moved["result"]["structuredContent"]["project_id"],
        target.id.to_string(),
        "{moved}"
    );
}
