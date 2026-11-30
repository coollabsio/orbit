//! Voice and video calls over the real server (App + TCP listener): settings, start and join, ringing, the live
//! call events and the signals between devices.

use std::time::Duration;

use futures_util::StreamExt;
use orbit_platform::{
    AuthenticatedUser, Config, EnvironmentMode, Id, PasswordService, TimestampMillis,
};
use orbit_server::app::App;
use orbit_server::calls::settings::{self, CallSettingsError, CallSettingsInput, TurnMode};
use orbit_server::repositories::identity::{IdentityRepository, SetupRequest};
use serde_json::{Value, json};
use tempfile::TempDir;
use tokio_tungstenite::tungstenite::Message as Ws;
use tokio_tungstenite::tungstenite::client::IntoClientRequest;
use tokio_tungstenite::tungstenite::http::HeaderValue;
use tokio_util::sync::CancellationToken;

const COOKIE: &str = "orbit_session_dev";

type Socket =
    tokio_tungstenite::WebSocketStream<tokio_tungstenite::MaybeTlsStream<tokio::net::TcpStream>>;

struct Server {
    base: String,
    database: orbit_platform::Database,
    shutdown: CancellationToken,
    task: tokio::task::JoinHandle<()>,
    http: reqwest::Client,
    workspace: String,
    _root: TempDir,
}

struct User {
    id: Id,
    token: String,
}

impl Server {
    /// A server with one workspace; returns it with the workspace's owner.
    async fn start() -> (Self, User) {
        Self::start_with(|_| {}).await
    }

    /// As [`Self::start`], with a changed config (the `ORBIT_*` variables are in `config.instance`).
    async fn start_with(change: impl FnOnce(&mut Config)) -> (Self, User) {
        let root = tempfile::tempdir().unwrap();
        let mut config = Config {
            environment: EnvironmentMode::Development,
            app_key: Some(orbit_platform::AppKey::new([1; 32])),
            ..Config::default()
        };
        config.data.database = root.path().join("data/orbit.sqlite");
        config.data.attachments = root.path().join("data/attachments");
        config.data.backups = root.path().join("backups");
        config.rate_limits.general_per_minute = 100_000;
        // No SFU unless a test asks for one: the default port is shared by every test server.
        config.instance.calls.sfu = Some(false);
        change(&mut config);
        let app = App::build(config, &crate::FRONTEND).await.unwrap();
        let database = app.database().clone();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let shutdown = CancellationToken::new();
        let token = shutdown.clone();
        let task = tokio::spawn(async move {
            app.serve(listener, token).await.unwrap();
        });
        let mut server = Self {
            base,
            database,
            shutdown,
            task,
            http: reqwest::Client::new(),
            workspace: String::new(),
            _root: root,
        };
        let owner = server.setup().await;
        (server, owner)
    }

    /// Completes the setup: one workspace and its owner.
    async fn setup(&mut self) -> User {
        let identity = IdentityRepository::new(self.database.clone());
        let now = TimestampMillis::now();
        identity
            .store_setup_token(
                "calls-setup",
                TimestampMillis::from_millis(now.as_millis() + 60_000),
            )
            .await
            .unwrap();
        let setup = identity
            .complete_setup(
                SetupRequest {
                    token: "calls-setup".to_owned(),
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
        self.workspace = setup.workspace_id.to_string();
        User {
            id: setup.user_id,
            token: setup.session.token.clone(),
        }
    }

    async fn stop(self) {
        self.shutdown.cancel();
        self.task.await.unwrap();
    }

    /// A user with a session; a member of the workspace if `member`.
    async fn user(&self, name: &str, member: bool) -> User {
        let id = Id::new_v7();
        let now = TimestampMillis::now();
        let email = format!("{name}@example.com");
        sqlx::query(
            "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) \
             VALUES ($1, $2, $3, $4, 'unused', $5, $6)",
        )
        .bind(id.to_string())
        .bind(&email)
        .bind(&email)
        .bind(name)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await
        .unwrap();
        if member {
            sqlx::query(
                "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) \
                 VALUES ($1, $2, $3, 'member', 0, $4, $5)",
            )
            .bind(Id::new_v7().to_string())
            .bind(&self.workspace)
            .bind(id.to_string())
            .bind(now.as_millis())
            .bind(now.as_millis())
            .execute(self.database.pool())
            .await
            .unwrap();
        }
        let session = IdentityRepository::new(self.database.clone())
            .create_session(
                &AuthenticatedUser {
                    id,
                    email,
                    display_name: name.to_owned(),
                },
                now,
            )
            .await
            .unwrap();
        User {
            id,
            token: session.token,
        }
    }

    /// A chat API call: its status and JSON body (`null` when there is none).
    async fn request(
        &self,
        user: &User,
        method: &str,
        path: &str,
        body: Option<Value>,
    ) -> (u16, Value) {
        let mut request = self
            .http
            .request(
                method.parse().unwrap(),
                format!(
                    "{}/api/v1/workspaces/{}/chat{path}",
                    self.base, self.workspace
                ),
            )
            .header("origin", &self.base)
            .header("cookie", format!("{COOKIE}={}", user.token));
        if let Some(body) = body {
            request = request.json(&body);
        }
        let response = request.send().await.unwrap();
        let status = response.status().as_u16();
        let text = response.text().await.unwrap();
        let value = if text.is_empty() {
            Value::Null
        } else {
            serde_json::from_str(&text).unwrap_or(Value::String(text))
        };
        (status, value)
    }

    /// A chat API call that must succeed.
    async fn chat(&self, user: &User, method: &str, path: &str, body: Option<Value>) -> Value {
        let (status, value) = self.request(user, method, path, body).await;
        assert!(
            (200..300).contains(&status),
            "{method} {path}: {status} {value}"
        );
        value
    }

    async fn general(&self, user: &User) -> String {
        let conversations = self.chat(user, "GET", "/conversations", None).await;
        conversations[0]["id"].as_str().unwrap().to_owned()
    }

    /// Opens the live socket of `user`, past its `hello` and first `resync`.
    async fn client(&self, user: &User) -> Socket {
        let url = format!(
            "{}/api/v1/workspaces/{}/live",
            self.base.replacen("http", "ws", 1),
            self.workspace
        );
        let mut request = url.into_client_request().unwrap();
        request
            .headers_mut()
            .insert("origin", HeaderValue::from_str(&self.base).unwrap());
        request.headers_mut().insert(
            "cookie",
            HeaderValue::from_str(&format!("{COOKIE}={}", user.token)).unwrap(),
        );
        let (mut socket, _) = tokio_tungstenite::connect_async(request).await.unwrap();
        // The first frames wait longer: a busy test machine is slow to open the socket.
        let first = Duration::from_secs(5);
        assert_eq!(
            next_within(&mut socket, first).await.unwrap()["type"],
            "hello"
        );
        assert_eq!(
            next_within(&mut socket, first).await.unwrap()["type"],
            "resync"
        );
        socket
    }
}

/// The next JSON frame, or `None` when nothing comes for a moment.
async fn next(socket: &mut Socket) -> Option<Value> {
    next_within(socket, Duration::from_millis(400)).await
}

/// The next frame that is not a ping, if one comes within `wait`.
async fn next_within(socket: &mut Socket, wait: Duration) -> Option<Value> {
    loop {
        let message = tokio::time::timeout(wait, socket.next())
            .await
            .ok()??
            .ok()?;
        if let Ws::Text(text) = message {
            let value: Value = serde_json::from_str(&text).unwrap();
            if value["type"] != "ping" {
                return Some(value);
            }
        }
    }
}

/// The `call` frames that wait, as their events.
async fn call_frames(socket: &mut Socket) -> Vec<Value> {
    let mut seen = Vec::new();
    while let Some(frame) = next(socket).await {
        if frame["topic"] == "call" {
            seen.push(frame["event"].clone());
        }
    }
    seen
}

#[tokio::test]
async fn call_settings_defaults_and_env_override() {
    let (server, owner) = Server::start().await;
    let saved = settings::load(&server.database).await.unwrap();
    assert!(saved.enabled);
    assert_eq!(saved.p2p_limit, 4);
    assert_eq!(saved.turn_mode, TurnMode::Builtin);
    assert_eq!(
        (
            saved.camera_max_kbps,
            saved.screen_max_height,
            saved.screen_max_fps
        ),
        (2500, 1440, 30)
    );
    assert_eq!(saved.turn_port, 3478);
    assert_eq!(saved.relay_ports, 49160..=49359);
    assert!(!saved.allow_private);
    assert!(saved.locked.is_empty());

    let now = TimestampMillis::now();
    settings::save(
        &server.database,
        &[1; 32],
        owner.id,
        CallSettingsInput {
            p2p_limit: Some(5),
            camera_max_kbps: Some(1800),
            ..CallSettingsInput::default()
        },
        "calls-test",
        now,
    )
    .await
    .unwrap();
    let changed = settings::load(&server.database).await.unwrap();
    assert_eq!((changed.p2p_limit, changed.camera_max_kbps), (5, 1800));
    for input in [
        CallSettingsInput {
            p2p_limit: Some(7),
            ..CallSettingsInput::default()
        },
        CallSettingsInput {
            turn_mode: Some(TurnMode::External),
            ..CallSettingsInput::default()
        },
    ] {
        let error = settings::save(
            &server.database,
            &[1; 32],
            owner.id,
            input,
            "calls-test",
            now,
        )
        .await
        .unwrap_err();
        assert!(matches!(error, CallSettingsError::Invalid(_)), "{error:?}");
    }
    server.stop().await;

    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.p2p_limit = Some(3);
    })
    .await;
    let locked = settings::load(&server.database).await.unwrap();
    assert_eq!(locked.p2p_limit, 3);
    assert!(locked.locked.contains(&"p2p_limit"));
    let error = settings::save(
        &server.database,
        &[1; 32],
        owner.id,
        CallSettingsInput {
            p2p_limit: Some(2),
            ..CallSettingsInput::default()
        },
        "calls-test",
        TimestampMillis::now(),
    )
    .await
    .unwrap_err();
    assert!(
        matches!(error, CallSettingsError::Locked("p2p_limit")),
        "{error:?}"
    );
    server.stop().await;
}

impl Server {
    /// Starts or joins the call of `conversation` from `device`: the `CallJoinView`.
    async fn join(&self, user: &User, conversation: &str, device: &str) -> Value {
        self.chat(
            user,
            "POST",
            &format!("/conversations/{conversation}/call"),
            Some(json!({ "device_id": device, "video": false })),
        )
        .await["result"]
            .clone()
    }

    async fn try_join(&self, user: &User, conversation: &str, device: &str) -> (u16, Value) {
        self.request(
            user,
            "POST",
            &format!("/conversations/{conversation}/call"),
            Some(json!({ "device_id": device, "video": false })),
        )
        .await
    }

    async fn leave(&self, user: &User, joined: &Value) {
        let call = joined["call"]["id"].as_str().unwrap();
        self.chat(
            user,
            "POST",
            &format!("/calls/{call}/leave"),
            Some(json!({ "participant_id": joined["participant_id"] })),
        )
        .await;
    }

    async fn channel(&self, user: &User, name: &str, kind: &str, members: &[&User]) -> String {
        let ids: Vec<String> = members.iter().map(|member| member.id.to_string()).collect();
        let written = self
            .chat(
                user,
                "POST",
                "/conversations",
                Some(json!({ "name": name, "kind": kind, "member_ids": ids })),
            )
            .await;
        written["result"]["id"].as_str().unwrap().to_owned()
    }

    async fn dm(&self, user: &User, others: &[&User]) -> String {
        let ids: Vec<String> = others.iter().map(|other| other.id.to_string()).collect();
        let written = self
            .chat(user, "POST", "/dms", Some(json!({ "user_ids": ids })))
            .await;
        written["result"]["id"].as_str().unwrap().to_owned()
    }

    async fn calls(&self, user: &User) -> Vec<Value> {
        self.chat(user, "GET", "/calls", None)
            .await
            .as_array()
            .unwrap()
            .clone()
    }
}

/// The `chat` events about calls that wait on `socket`.
async fn call_events(socket: &mut Socket) -> Vec<Value> {
    let mut seen = Vec::new();
    while let Some(frame) = next(socket).await {
        let kind = frame["event"]["type"].as_str().unwrap_or_default();
        if kind.starts_with("call.") {
            seen.push(frame["event"].clone());
        }
    }
    seen
}

fn participants(call: &Value) -> Vec<String> {
    call["participants"]
        .as_array()
        .unwrap()
        .iter()
        .map(|participant| participant["user_id"].as_str().unwrap().to_owned())
        .collect()
}

#[tokio::test]
async fn start_and_join_channel_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    server
        .chat(
            &bea,
            "POST",
            &format!("/conversations/{general}/join"),
            None,
        )
        .await;
    let mut bea_socket = server.client(&bea).await;

    let started = server.join(&owner, &general, "owner-tab").await;
    assert_eq!(started["call"]["conversation_id"], general);
    assert_eq!(participants(&started["call"]), [owner.id.to_string()]);
    assert!(started["participant_id"].is_string());
    assert_eq!(started["limits"]["p2p_limit"], 4);
    let events = call_events(&mut bea_socket).await;
    assert_eq!(events.len(), 1, "{events:?}");
    assert_eq!(events[0]["type"], "call.updated");
    assert_eq!(participants(&events[0]["call"]), [owner.id.to_string()]);

    let joined = server.join(&bea, &general, "bea-tab").await;
    assert_eq!(joined["call"]["id"], started["call"]["id"]);
    assert_eq!(
        participants(&joined["call"]),
        [owner.id.to_string(), bea.id.to_string()]
    );
    let listed = server.calls(&owner).await;
    assert_eq!(listed.len(), 1);
    assert_eq!(participants(&listed[0]).len(), 2);
    server.stop().await;
}

#[tokio::test]
async fn simultaneous_start_gives_one_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let (first, second) = tokio::join!(
        server.join(&owner, &dm, "owner-tab"),
        server.join(&bea, &dm, "bea-tab")
    );
    assert_eq!(first["call"]["id"], second["call"]["id"]);
    let listed = server.calls(&owner).await;
    assert_eq!(listed.len(), 1);
    assert_eq!(participants(&listed[0]).len(), 2);
    server.stop().await;
}

#[tokio::test]
async fn second_device_replaces_first() {
    let (server, owner) = Server::start().await;
    let general = server.general(&owner).await;
    let mut socket = server.client(&owner).await;
    let laptop = server.join(&owner, &general, "laptop").await;
    let _ = next_call_signals(&mut socket).await;
    let phone = server.join(&owner, &general, "phone").await;
    assert_eq!(phone["call"]["id"], laptop["call"]["id"]);
    assert_ne!(phone["participant_id"], laptop["participant_id"]);
    assert_eq!(participants(&phone["call"]), [owner.id.to_string()]);
    let signals = next_call_signals(&mut socket).await;
    assert!(
        signals
            .iter()
            .any(|signal| signal["type"] == "call.replaced"
                && signal["participant_id"] == laptop["participant_id"]),
        "{signals:?}"
    );
    server.stop().await;
}

/// The unkept `call` signals that wait on `socket`.
async fn next_call_signals(socket: &mut Socket) -> Vec<Value> {
    call_frames(socket).await
}

#[tokio::test]
async fn joining_second_call_leaves_first() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let first = server.join(&owner, &general, "tab").await;
    let second = server.join(&owner, &dm, "tab").await;
    assert_ne!(first["call"]["id"], second["call"]["id"]);
    let listed = server.calls(&owner).await;
    assert_eq!(listed.len(), 1, "the empty channel call ended: {listed:?}");
    assert_eq!(listed[0]["conversation_id"], dm);
    server.stop().await;
}

#[tokio::test]
async fn non_member_joins_public_channel_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let channel = server.channel(&owner, "design", "public", &[&bea]).await;
    server.join(&owner, &channel, "owner-tab").await;
    let joined = server.join(&cleo, &channel, "cleo-tab").await;
    assert_eq!(participants(&joined["call"]).len(), 2);
    let listed = server.chat(&cleo, "GET", "/conversations", None).await;
    let conversation = listed
        .as_array()
        .unwrap()
        .iter()
        .find(|conversation| conversation["id"] == channel.as_str())
        .expect("cleo lists the channel")
        .clone();
    assert!(
        conversation["member_ids"]
            .as_array()
            .unwrap()
            .contains(&json!(cleo.id.to_string())),
        "cleo is a member now: {conversation}"
    );
    server.stop().await;
}

#[tokio::test]
async fn private_call_hidden_from_non_members() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let channel = server.channel(&owner, "secret", "private", &[&bea]).await;
    let mut cleo_socket = server.client(&cleo).await;
    server.join(&owner, &channel, "owner-tab").await;
    assert_eq!(server.try_join(&cleo, &channel, "cleo-tab").await.0, 404);
    assert!(call_events(&mut cleo_socket).await.is_empty());
    assert!(server.calls(&cleo).await.is_empty());
    assert_eq!(server.calls(&bea).await.len(), 1);
    server.stop().await;
}

#[tokio::test]
async fn call_full_at_p2p_limit() {
    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.p2p_limit = Some(2);
    })
    .await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let general = server.general(&owner).await;
    server.join(&owner, &general, "a").await;
    server.join(&bea, &general, "b").await;
    let (status, body) = server.try_join(&cleo, &general, "c").await;
    assert_eq!(status, 409, "{body}");
    server.stop().await;
}

#[tokio::test]
async fn only_the_owner_of_a_device_makes_it_leave() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    let path = format!("/calls/{}/leave", joined["call"]["id"].as_str().unwrap());
    let body = json!({ "participant_id": joined["participant_id"] });
    let (status, _) = server.request(&bea, "POST", &path, Some(body)).await;
    assert_eq!(status, 404);
    assert_eq!(server.calls(&owner).await.len(), 1);
    // Leaving twice changes nothing.
    server.leave(&owner, &joined).await;
    server.leave(&owner, &joined).await;
    server.stop().await;
}

#[tokio::test]
async fn last_leave_ends_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    server
        .chat(
            &bea,
            "POST",
            &format!("/conversations/{general}/join"),
            None,
        )
        .await;
    let a = server.join(&owner, &general, "a").await;
    let b = server.join(&bea, &general, "b").await;
    let mut socket = server.client(&bea).await;
    server.leave(&owner, &a).await;
    let events = call_events(&mut socket).await;
    assert_eq!(events.last().unwrap()["type"], "call.updated", "{events:?}");
    server.leave(&bea, &b).await;
    let events = call_events(&mut socket).await;
    assert_eq!(events.last().unwrap()["type"], "call.ended", "{events:?}");
    assert_eq!(events.last().unwrap()["call_id"], a["call"]["id"]);
    assert!(server.calls(&owner).await.is_empty());
    let ended: Option<i64> = sqlx::query_scalar("SELECT ended_at FROM calls WHERE id = $1")
        .bind(a["call"]["id"].as_str().unwrap())
        .fetch_one(server.database.pool())
        .await
        .unwrap();
    assert!(ended.is_some());
    server.stop().await;
}

#[tokio::test]
async fn calls_disabled() {
    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.enabled = Some(false);
    })
    .await;
    let general = server.general(&owner).await;
    assert_eq!(server.try_join(&owner, &general, "a").await.0, 403);
    server.stop().await;
}

impl Server {
    /// The chat row of the call in `conversation`.
    async fn call_row(&self, user: &User, conversation: &str) -> Value {
        let page = self
            .chat(
                user,
                "GET",
                &format!("/conversations/{conversation}/messages"),
                None,
            )
            .await;
        let rows: Vec<Value> = page["items"]
            .as_array()
            .unwrap()
            .iter()
            .filter(|message| !message["call"].is_null())
            .cloned()
            .collect();
        assert_eq!(rows.len(), 1, "one call row: {page}");
        rows[0].clone()
    }

    async fn decline(&self, user: &User, call: &str) {
        self.chat(user, "POST", &format!("/calls/{call}/decline"), None)
            .await;
    }

    /// Waits for the sweeper (every 5 s) to settle what `change` set back in time.
    async fn sweep_after(&self, sql: &'static str, id: &str) {
        sqlx::query(sql)
            .bind(TimestampMillis::now().as_millis() - 120_000)
            .bind(id)
            .execute(self.database.pool())
            .await
            .unwrap();
        tokio::time::sleep(Duration::from_millis(6_500)).await;
    }
}

#[tokio::test]
async fn dm_call_rings_and_accept_stops_ring() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let mut bea_socket = server.client(&bea).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap().to_owned();
    let signals = call_frames(&mut bea_socket).await;
    let ring = signals
        .iter()
        .find(|signal| signal["type"] == "call.ring")
        .expect("a ring");
    assert_eq!(ring["call"]["id"], call_id.as_str());
    assert_eq!(ring["from"], owner.id.to_string());
    assert_eq!(started["call"]["invites"][0]["state"], "ringing");

    let joined = server.join(&bea, &dm, "b").await;
    assert_eq!(joined["call"]["invites"][0]["state"], "joined");
    let signals = call_frames(&mut bea_socket).await;
    assert!(
        signals
            .iter()
            .any(|signal| signal["type"] == "call.ring.stop"
                && signal["call_id"] == call_id.as_str()),
        "{signals:?}"
    );
    server.stop().await;
}

#[tokio::test]
async fn dm_decline_ends_call_as_missed() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap();
    assert_eq!(
        server.call_row(&owner, &dm).await["call"]["ended_at"],
        Value::Null
    );
    server.decline(&bea, call_id).await;
    assert!(server.calls(&owner).await.is_empty());
    let row = server.call_row(&bea, &dm).await;
    assert_eq!(row["call"]["missed"], true);
    assert!(row["call"]["ended_at"].is_i64());
    assert_eq!(row["body"], "Missed call");
    server.stop().await;
}

#[tokio::test]
async fn ring_timeout_ends_1to1_as_missed() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap();
    let mut bea_socket = server.client(&bea).await;
    server
        .sweep_after("UPDATE calls SET ring_until = $1 WHERE id = $2", call_id)
        .await;
    assert!(server.calls(&owner).await.is_empty());
    assert_eq!(server.call_row(&owner, &dm).await["call"]["missed"], true);
    let signals = call_frames(&mut bea_socket).await;
    assert!(
        signals
            .iter()
            .any(|signal| signal["type"] == "call.ring.stop"),
        "{signals:?}"
    );
    server.stop().await;
}

#[tokio::test]
async fn group_dm_continues_after_one_decline() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let dm = server.dm(&owner, &[&bea, &cleo]).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap();
    server.decline(&bea, call_id).await;
    let open = server.calls(&owner).await;
    assert_eq!(open.len(), 1);
    let states: Vec<(String, String)> = open[0]["invites"]
        .as_array()
        .unwrap()
        .iter()
        .map(|invite| {
            (
                invite["user_id"].as_str().unwrap().to_owned(),
                invite["state"].as_str().unwrap().to_owned(),
            )
        })
        .collect();
    assert!(
        states.contains(&(bea.id.to_string(), "declined".to_owned())),
        "{states:?}"
    );
    assert!(
        states.contains(&(cleo.id.to_string(), "ringing".to_owned())),
        "{states:?}"
    );
    server.decline(&cleo, call_id).await;
    assert!(server.calls(&owner).await.is_empty());
    assert_eq!(server.call_row(&owner, &dm).await["call"]["missed"], true);
    server.stop().await;
}

#[tokio::test]
async fn channel_call_posts_one_row_updated_on_end() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    let a = server.join(&owner, &general, "a").await;
    let b = server.join(&bea, &general, "b").await;
    assert_eq!(
        server.call_row(&owner, &general).await["body"],
        "started a call"
    );
    server.leave(&owner, &a).await;
    server.leave(&bea, &b).await;
    let row = server.call_row(&owner, &general).await;
    assert_eq!(row["call"]["participant_count"], 2);
    assert_eq!(row["call"]["missed"], false);
    assert!(row["call"]["ended_at"].is_i64());
    assert_eq!(row["body"], "Call ended");
    let (status, _) = server
        .request(
            &owner,
            "PATCH",
            &format!("/messages/{}", row["id"].as_str().unwrap()),
            Some(json!({ "body": "edited" })),
        )
        .await;
    assert_eq!(status, 403, "a call row cannot be edited");
    server.stop().await;
}

#[tokio::test]
async fn stale_participant_removed_after_30s() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    server.join(&owner, &general, "a").await;
    let b = server.join(&bea, &general, "b").await;
    server
        .sweep_after(
            "UPDATE call_participants SET last_seen_at = $1 WHERE id = $2",
            b["participant_id"].as_str().unwrap(),
        )
        .await;
    let open = server.calls(&owner).await;
    assert_eq!(participants(&open[0]), [owner.id.to_string()]);
    let (status, _) = server
        .request(
            &bea,
            "POST",
            &format!(
                "/calls/{}/participants/{}/heartbeat",
                b["call"]["id"].as_str().unwrap(),
                b["participant_id"].as_str().unwrap()
            ),
            None,
        )
        .await;
    assert_eq!(status, 404, "a dropped device learns it from its heartbeat");
    server.stop().await;
}

#[tokio::test]
async fn removed_member_leaves_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let channel = server.channel(&owner, "secret", "private", &[&bea]).await;
    server.join(&owner, &channel, "a").await;
    server.join(&bea, &channel, "b").await;
    server
        .chat(
            &owner,
            "DELETE",
            &format!("/conversations/{channel}/members/{}", bea.id),
            None,
        )
        .await;
    let open = server.calls(&owner).await;
    assert_eq!(participants(&open[0]), [owner.id.to_string()]);
    server.stop().await;
}

impl Server {
    async fn signal(
        &self,
        user: &User,
        call: &str,
        from: &Value,
        to: &Value,
        payload: &str,
    ) -> u16 {
        self.request(
            user,
            "POST",
            &format!("/calls/{call}/signals"),
            Some(json!({ "from": from, "to": to, "kind": "description", "payload": payload })),
        )
        .await
        .0
    }

    async fn stored_signals(
        &self,
        user: &User,
        call: &str,
        participant: &Value,
        after: Option<&str>,
    ) -> (u16, Value) {
        let mut path = format!(
            "/calls/{call}/signals?participant_id={}",
            participant.as_str().unwrap()
        );
        if let Some(after) = after {
            path.push_str(&format!("&after={after}"));
        }
        self.request(user, "GET", &path, None).await
    }
}

/// Owner and bea in one channel call, with bea's socket open: `(a, b, bea socket, call id)`.
async fn two_in_a_call(
    server: &Server,
    owner: &User,
    bea: &User,
) -> (Value, Value, Socket, String) {
    let general = server.general(owner).await;
    server
        .chat(bea, "POST", &format!("/conversations/{general}/join"), None)
        .await;
    let a = server.join(owner, &general, "a").await;
    let b = server.join(bea, &general, "b").await;
    let call = a["call"]["id"].as_str().unwrap().to_owned();
    let socket = server.client(bea).await;
    (a, b, socket, call)
}

#[tokio::test]
async fn signal_reaches_target_device_only() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let (a, b, mut bea_socket, call) = two_in_a_call(&server, &owner, &bea).await;
    let mut cleo_socket = server.client(&cleo).await;
    let mut owner_socket = server.client(&owner).await;
    assert_eq!(
        server
            .signal(
                &owner,
                &call,
                &a["participant_id"],
                &b["participant_id"],
                "{\"sdp\":\"x\"}"
            )
            .await,
        204
    );
    let signals = call_frames(&mut bea_socket).await;
    let signal = signals
        .iter()
        .find(|frame| frame["type"] == "call.signal")
        .expect("bea gets it");
    assert_eq!(signal["to"], b["participant_id"]);
    assert_eq!(signal["signal"]["from"], a["participant_id"]);
    assert_eq!(signal["signal"]["payload"], "{\"sdp\":\"x\"}");
    assert!(call_frames(&mut cleo_socket).await.is_empty());
    assert!(call_frames(&mut owner_socket).await.is_empty());
    server.stop().await;
}

#[tokio::test]
async fn large_signal_sent_without_payload_and_fetched() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let (a, b, mut bea_socket, call) = two_in_a_call(&server, &owner, &bea).await;
    let big = "x".repeat(7000);
    assert_eq!(
        server
            .signal(
                &owner,
                &call,
                &a["participant_id"],
                &b["participant_id"],
                &big
            )
            .await,
        204
    );
    let signals = call_frames(&mut bea_socket).await;
    let signal = signals
        .iter()
        .find(|frame| frame["type"] == "call.signal")
        .expect("a signal");
    assert_eq!(signal["signal"]["payload"], Value::Null);
    let (status, stored) = server
        .stored_signals(&bea, &call, &b["participant_id"], None)
        .await;
    assert_eq!(status, 200);
    assert_eq!(stored[0]["payload"].as_str().unwrap().len(), 7000);
    assert_eq!(stored[0]["id"], signal["signal"]["id"]);
    let too_big = "x".repeat(70_000);
    assert_eq!(
        server
            .signal(
                &owner,
                &call,
                &a["participant_id"],
                &b["participant_id"],
                &too_big
            )
            .await,
        422
    );
    server.stop().await;
}

#[tokio::test]
async fn signals_after_cursor() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let (a, b, _socket, call) = two_in_a_call(&server, &owner, &bea).await;
    for payload in ["1", "2", "3"] {
        server
            .signal(
                &owner,
                &call,
                &a["participant_id"],
                &b["participant_id"],
                payload,
            )
            .await;
    }
    let (_, all) = server
        .stored_signals(&bea, &call, &b["participant_id"], None)
        .await;
    let payloads: Vec<&str> = all
        .as_array()
        .unwrap()
        .iter()
        .map(|signal| signal["payload"].as_str().unwrap())
        .collect();
    assert_eq!(payloads, ["1", "2", "3"]);
    let first = all[0]["id"].as_str().unwrap();
    let (_, after) = server
        .stored_signals(&bea, &call, &b["participant_id"], Some(first))
        .await;
    assert_eq!(after.as_array().unwrap().len(), 2);
    server.stop().await;
}

#[tokio::test]
async fn cannot_signal_other_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let (a, b, _socket, call) = two_in_a_call(&server, &owner, &bea).await;
    let dm = server.dm(&cleo, &[&owner]).await;
    let other = server.join(&cleo, &dm, "c").await;
    // From someone else's device, or to a device of another call.
    assert_eq!(
        server
            .signal(
                &owner,
                &call,
                &b["participant_id"],
                &a["participant_id"],
                "x"
            )
            .await,
        404
    );
    assert_eq!(
        server
            .signal(
                &owner,
                &call,
                &a["participant_id"],
                &other["participant_id"],
                "x"
            )
            .await,
        404
    );
    assert_eq!(
        server
            .signal(
                &cleo,
                other["call"]["id"].as_str().unwrap(),
                &other["participant_id"],
                &b["participant_id"],
                "x"
            )
            .await,
        404
    );
    server.stop().await;
}

#[tokio::test]
async fn cannot_read_other_participants_signals() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let (a, b, _socket, call) = two_in_a_call(&server, &owner, &bea).await;
    server
        .signal(
            &owner,
            &call,
            &a["participant_id"],
            &b["participant_id"],
            "secret",
        )
        .await;
    let (status, _) = server
        .stored_signals(&owner, &call, &b["participant_id"], None)
        .await;
    assert_eq!(status, 404);
    server.stop().await;
}

#[tokio::test]
async fn old_signals_deleted_after_60s() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let (a, b, _socket, call) = two_in_a_call(&server, &owner, &bea).await;
    server
        .signal(
            &owner,
            &call,
            &a["participant_id"],
            &b["participant_id"],
            "old",
        )
        .await;
    sqlx::query("UPDATE call_signals SET created_at = $1")
        .bind(TimestampMillis::now().as_millis() - 120_000)
        .execute(server.database.pool())
        .await
        .unwrap();
    tokio::time::sleep(Duration::from_millis(6_500)).await;
    let (_, stored) = server
        .stored_signals(&bea, &call, &b["participant_id"], None)
        .await;
    assert!(stored.as_array().unwrap().is_empty(), "{stored}");
    server.stop().await;
}

/// A free UDP port on this machine.
fn free_udp_port() -> u16 {
    std::net::UdpSocket::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port()
}

async fn allocate(port: u16, username: &str, password: &str) -> Result<(), String> {
    let conn = std::sync::Arc::new(tokio::net::UdpSocket::bind("127.0.0.1:0").await.unwrap());
    let client = turn::client::Client::new(turn::client::ClientConfig {
        stun_serv_addr: format!("127.0.0.1:{port}"),
        turn_serv_addr: format!("127.0.0.1:{port}"),
        username: username.to_owned(),
        password: password.to_owned(),
        realm: String::new(),
        software: String::new(),
        rto_in_ms: 0,
        conn,
        vnet: None,
    })
    .await
    .map_err(|error| error.to_string())?;
    client.listen().await.map_err(|error| error.to_string())?;
    let result = tokio::time::timeout(Duration::from_secs(5), client.allocate())
        .await
        .map_err(|_| "timed out".to_owned())
        .and_then(|allocated| allocated.map(|_| ()).map_err(|error| error.to_string()));
    let _ = client.close().await;
    result
}

#[tokio::test]
async fn turn_allocation_succeeds() {
    let port = free_udp_port();
    let relay = free_udp_port();
    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.turn_port = Some(port);
        config.instance.calls.public_ip = Some("127.0.0.1".parse().unwrap());
        config.instance.calls.relay_ports = Some((relay, relay));
        config.instance.calls.allow_private = Some(true);
    })
    .await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    let servers = joined["ice_servers"].as_array().unwrap();
    assert_eq!(servers[0]["urls"][0], format!("stun:127.0.0.1:{port}"));
    let turn = &servers[1];
    assert_eq!(
        turn["urls"][0],
        format!("turn:127.0.0.1:{port}?transport=udp")
    );
    let username = turn["username"].as_str().unwrap();
    let password = turn["credential"].as_str().unwrap();
    allocate(port, username, password)
        .await
        .expect("an allocation");
    assert!(
        allocate(port, username, "wrong").await.is_err(),
        "a wrong password is refused"
    );
    server.stop().await;
}

impl Server {
    async fn admin(
        &self,
        user: &User,
        method: &str,
        path: &str,
        body: Option<Value>,
    ) -> (u16, Value) {
        let mut request = self
            .http
            .request(
                method.parse().unwrap(),
                format!("{}/api/v1/admin{path}", self.base),
            )
            .header("origin", &self.base)
            .header("cookie", format!("{COOKIE}={}", user.token));
        if let Some(body) = body {
            request = request.json(&body);
        }
        let response = request.send().await.unwrap();
        let status = response.status().as_u16();
        let text = response.text().await.unwrap();
        (
            status,
            serde_json::from_str(&text).unwrap_or(Value::String(text)),
        )
    }
}

#[tokio::test]
async fn admin_reads_and_saves_call_settings() {
    let (server, owner) = Server::start().await;
    let general = server.general(&owner).await;
    server.join(&owner, &general, "a").await;
    let (status, view) = server.admin(&owner, "GET", "/settings/calls", None).await;
    assert_eq!(status, 200, "{view}");
    assert_eq!(view["enabled"], true);
    assert_eq!(view["p2p_limit"], 4);
    assert_eq!(view["turn_mode"], "builtin");
    assert_eq!(view["turn_port"], 3478);
    assert_eq!(view["relay_ports"], "49160-49359");
    assert_eq!(view["active"].as_array().unwrap().len(), 1);
    assert_eq!(view["active"][0]["conversation_name"], "general");
    assert_eq!(view["active"][0]["participants"], 1);

    let (status, saved) = server
        .admin(
            &owner,
            "PUT",
            "/settings/calls",
            Some(
                json!({ "p2p_limit": 3, "screen_max_height": 1080, "turn_mode": "external",
                         "turn_urls": ["turn:turn.example.com:3478"], "turn_secret": "shh" }),
            ),
        )
        .await;
    assert_eq!(status, 200, "{saved}");
    assert_eq!(saved["p2p_limit"], 3);
    assert_eq!(saved["screen_max_height"], 1080);
    assert_eq!(saved["turn_mode"], "external");
    assert_eq!(saved["turn_secret_set"], true);

    let (status, _) = server
        .admin(
            &owner,
            "PUT",
            "/settings/calls",
            Some(json!({ "p2p_limit": 9 })),
        )
        .await;
    assert_eq!(status, 422);

    let (status, servers) = server.admin(&owner, "GET", "/calls/ice-test", None).await;
    assert_eq!(status, 200);
    assert_eq!(servers[0]["urls"][0], "turn:turn.example.com:3478");
    server.stop().await;
}

#[tokio::test]
async fn non_root_cannot_save() {
    let (server, _owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    assert_eq!(
        server.admin(&bea, "GET", "/settings/calls", None).await.0,
        403
    );
    let (status, _) = server
        .admin(
            &bea,
            "PUT",
            "/settings/calls",
            Some(json!({ "enabled": false })),
        )
        .await;
    assert_eq!(status, 403);
    assert_eq!(
        server.admin(&bea, "GET", "/calls/ice-test", None).await.0,
        403
    );
    server.stop().await;
}

#[tokio::test]
async fn locked_field_rejected() {
    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.p2p_limit = Some(3);
    })
    .await;
    let (_, view) = server.admin(&owner, "GET", "/settings/calls", None).await;
    assert_eq!(view["locked"], json!(["p2p_limit"]));
    let (status, body) = server
        .admin(
            &owner,
            "PUT",
            "/settings/calls",
            Some(json!({ "p2p_limit": 2 })),
        )
        .await;
    assert_eq!(status, 409, "{body}");
    assert_eq!(body["code"], "set_by_environment");
    server.stop().await;
}

#[tokio::test]
async fn secret_never_returned() {
    let (server, owner) = Server::start().await;
    let (status, saved) = server
        .admin(
            &owner,
            "PUT",
            "/settings/calls",
            Some(json!({ "turn_mode": "external", "turn_urls": ["turn:t.example.com"], "turn_secret": "hunter2" })),
        )
        .await;
    assert_eq!(status, 200);
    assert!(!saved.to_string().contains("hunter2"));
    let (_, view) = server.admin(&owner, "GET", "/settings/calls", None).await;
    assert!(!view.to_string().contains("hunter2"));
    server.stop().await;
}

#[tokio::test]
async fn removed_workspace_member_leaves_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let (a, b, _socket, call) = two_in_a_call(&server, &owner, &bea).await;
    sqlx::query("DELETE FROM memberships WHERE user_id = $1")
        .bind(bea.id.to_string())
        .execute(server.database.pool())
        .await
        .unwrap();
    let heartbeat = format!(
        "/calls/{call}/participants/{}/heartbeat",
        b["participant_id"].as_str().unwrap()
    );
    assert_eq!(
        server.request(&bea, "POST", &heartbeat, None).await.0,
        404,
        "no heartbeat after removal"
    );
    assert_eq!(
        server
            .signal(&bea, &call, &b["participant_id"], &a["participant_id"], "x")
            .await,
        404,
        "no signals after removal"
    );
    tokio::time::sleep(Duration::from_millis(6_500)).await;
    let open = server.calls(&owner).await;
    assert_eq!(
        participants(&open[0]),
        [owner.id.to_string()],
        "the sweeper drops the removed member"
    );
    server.stop().await;
}

#[tokio::test]
async fn same_device_rejoin_is_a_new_participant() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    server
        .chat(
            &bea,
            "POST",
            &format!("/conversations/{general}/join"),
            None,
        )
        .await;
    let first = server.join(&owner, &general, "tab").await;
    server.join(&bea, &general, "b").await;
    let mut bea_socket = server.client(&bea).await;
    let again = server.join(&owner, &general, "tab").await;
    assert_eq!(again["call"]["id"], first["call"]["id"]);
    assert_ne!(
        again["participant_id"], first["participant_id"],
        "a reloaded tab gets a fresh participant"
    );
    let events = call_events(&mut bea_socket).await;
    let last = events.last().expect("the others learn of it");
    let ids: Vec<&str> = last["call"]["participants"]
        .as_array()
        .unwrap()
        .iter()
        .map(|participant| participant["id"].as_str().unwrap())
        .collect();
    assert!(ids.contains(&again["participant_id"].as_str().unwrap()));
    assert!(!ids.contains(&first["participant_id"].as_str().unwrap()));
    server.stop().await;
}

#[tokio::test]
async fn turn_credentials_last_a_day_and_relays_skip_own_address() {
    use orbit_server::calls::turn::refuses;
    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.public_ip = Some("203.0.113.7".parse().unwrap());
    })
    .await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    let username = joined["ice_servers"][1]["username"].as_str().unwrap();
    let expiry: i64 = username.split(':').next().unwrap().parse().unwrap();
    let now = TimestampMillis::now().as_millis() / 1000;
    assert!(
        (expiry - now - 86_400).abs() < 60,
        "a long call keeps its TURN relay: {expiry} vs {now}"
    );
    let own = "203.0.113.7".parse().unwrap();
    assert!(refuses("203.0.113.7:22".parse().unwrap(), own, None, false));
    assert!(refuses(
        "192.168.1.5:5000".parse().unwrap(),
        own,
        None,
        false
    ));
    assert!(!refuses("8.8.8.8:5000".parse().unwrap(), own, None, false));
    assert!(!refuses(
        "192.168.1.5:5000".parse().unwrap(),
        own,
        None,
        true
    ));
    // The SFU on the same address takes relayed devices on its port, and only there.
    assert!(!refuses(
        "203.0.113.7:3479".parse().unwrap(),
        own,
        Some(3479),
        false
    ));
    assert!(refuses(
        "203.0.113.7:3480".parse().unwrap(),
        own,
        Some(3479),
        false
    ));
    server.stop().await;
}

#[tokio::test]
async fn starting_calls_is_rate_limited() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    for _ in 0..10 {
        let joined = server.join(&owner, &dm, "a").await;
        server.leave(&owner, &joined).await;
    }
    let (status, body) = server.try_join(&owner, &dm, "a").await;
    assert_eq!(status, 409, "the 11th call in a minute is refused: {body}");
    // Joining a call that someone else started is not limited.
    let other = server.join(&bea, &dm, "b").await;
    assert_eq!(server.try_join(&owner, &dm, "a").await.0, 200);
    server.leave(&bea, &other).await;
    server.stop().await;
}

#[test]
fn turn_listens_on_the_family_of_its_address() {
    use orbit_server::calls::turn::listen_address;
    assert_eq!(
        listen_address("203.0.113.7".parse().unwrap(), 3478),
        "0.0.0.0:3478".parse().unwrap()
    );
    assert_eq!(
        listen_address("2001:db8::7".parse().unwrap(), 3478),
        "[::]:3478".parse().unwrap()
    );
}

#[tokio::test]
async fn sfu_settings_defaults_env_lock_and_save() {
    use orbit_server::calls::settings::CallRoute;
    let (server, owner) = Server::start().await;
    let saved = settings::load(&server.database).await.unwrap();
    assert_eq!(
        (saved.route, saved.max_people, saved.sfu_port),
        (CallRoute::P2p, 25, 3479)
    );
    let (status, view) = server
        .admin(
            &owner,
            "PUT",
            "/settings/calls",
            Some(json!({ "route": "relay", "max_people": 40 })),
        )
        .await;
    assert_eq!(status, 200, "{view}");
    assert_eq!(
        (
            view["route"].as_str(),
            view["max_people"].as_u64(),
            view["sfu_port"].as_u64()
        ),
        (Some("relay"), Some(40), Some(3479))
    );
    assert_eq!(
        server
            .admin(
                &owner,
                "PUT",
                "/settings/calls",
                Some(json!({ "max_people": 101 }))
            )
            .await
            .0,
        422
    );
    server.stop().await;

    let (server, owner) = Server::start_with(|config| {
        config.instance.calls.route = Some(orbit_platform::CallRoute::Relay);
    })
    .await;
    let (_, view) = server.admin(&owner, "GET", "/settings/calls", None).await;
    assert!(view["locked"].as_array().unwrap().contains(&json!("route")));
    assert_eq!(
        server
            .admin(
                &owner,
                "PUT",
                "/settings/calls",
                Some(json!({ "route": "p2p" }))
            )
            .await
            .0,
        409
    );
    server.stop().await;
}

/// A server with its SFU on a free localhost port.
async fn with_sfu(change: impl FnOnce(&mut Config)) -> (Server, User) {
    let port = free_udp_port();
    Server::start_with(move |config| {
        config.instance.calls.sfu = Some(true);
        config.instance.calls.sfu_port = Some(port);
        config.instance.calls.public_ip = Some("127.0.0.1".parse().unwrap());
        config.instance.calls.turn_mode = Some(orbit_platform::TurnMode::Off);
        change(config);
    })
    .await
}

#[tokio::test]
async fn relay_calls_start_on_the_sfu() {
    let (server, owner) =
        with_sfu(|config| config.instance.calls.route = Some(orbit_platform::CallRoute::Relay))
            .await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    assert_eq!(joined["call"]["route"], "sfu");
    server.stop().await;
}

#[tokio::test]
async fn p2p_call_moves_to_the_sfu_past_its_limit() {
    let (server, owner) = with_sfu(|config| config.instance.calls.p2p_limit = Some(2)).await;
    let bea = server.user("bea", true).await;
    let cleo = server.user("cleo", true).await;
    let general = server.general(&owner).await;
    server
        .chat(
            &bea,
            "POST",
            &format!("/conversations/{general}/join"),
            None,
        )
        .await;
    let first = server.join(&owner, &general, "a").await;
    assert_eq!(first["call"]["route"], "p2p");
    server.join(&bea, &general, "b").await;
    let mut bea_socket = server.client(&bea).await;
    let third = server.join(&cleo, &general, "c").await;
    assert_eq!(
        (
            third["call"]["route"].as_str(),
            third["call"]["sfu_epoch"].as_i64()
        ),
        (Some("sfu"), Some(1))
    );
    let events = call_events(&mut bea_socket).await;
    assert_eq!(
        events.last().unwrap()["call"]["route"],
        "sfu",
        "the others learn of the move: {events:?}"
    );
    server.stop().await;
}

#[tokio::test]
async fn sfu_call_is_full_at_its_most_people() {
    let (server, owner) = with_sfu(|config| {
        config.instance.calls.p2p_limit = Some(2);
        config.instance.calls.max_people = Some(3);
    })
    .await;
    let general = server.general(&owner).await;
    for name in ["b", "c"] {
        let user = server.user(name, true).await;
        server.join(&user, &general, name).await;
    }
    server.join(&owner, &general, "a").await;
    let dana = server.user("dana", true).await;
    assert_eq!(server.try_join(&dana, &general, "d").await.0, 409);
    server.stop().await;
}

#[tokio::test]
async fn a_device_signals_the_sfu_and_reads_its_answer() {
    let (server, owner) =
        with_sfu(|config| config.instance.calls.route = Some(orbit_platform::CallRoute::Relay))
            .await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    let call = joined["call"]["id"].as_str().unwrap().to_owned();
    let mut socket = server.client(&owner).await;
    let mut rtc = str0m::Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(orbit_rtc_crypto::certificate().unwrap())
        .build(std::time::Instant::now());
    let mut change = rtc.sdp_api();
    change.add_media(
        str0m::media::MediaKind::Audio,
        str0m::media::Direction::SendRecv,
        None,
        None,
        None,
    );
    let (offer, _pending) = change.apply().unwrap();
    let payload = json!({ "type": "offer", "sdp": offer.to_sdp_string() }).to_string();
    let (status, body) = server
        .request(
            &owner,
            "POST",
            &format!("/calls/{call}/sfu"),
            Some(json!({ "from": joined["participant_id"], "kind": "description", "payload": payload })),
        )
        .await;
    assert_eq!(status, 204, "{body}");
    tokio::time::sleep(Duration::from_millis(500)).await;
    let signals = call_frames(&mut socket).await;
    let signal = signals
        .iter()
        .find(|frame| frame["type"] == "call.signal")
        .expect("the SFU answers");
    assert_eq!(signal["signal"]["from"], "sfu");
    let (_, stored) = server
        .stored_signals(&owner, &call, &joined["participant_id"], None)
        .await;
    let answer: Value = serde_json::from_str(stored[0]["payload"].as_str().unwrap()).unwrap();
    assert_eq!(answer["type"], "answer");
    assert!(answer["sdp"].as_str().unwrap().contains("a=ice-lite"));
    // Another device cannot post for this one.
    let bea = server.user("bea", true).await;
    let (status, _) = server
        .request(
            &bea,
            "POST",
            &format!("/calls/{call}/sfu"),
            Some(
                json!({ "from": joined["participant_id"], "kind": "description", "payload": "{}" }),
            ),
        )
        .await;
    assert_eq!(status, 404);
    server.stop().await;
}

/// A device of a Relay call posts an offer to the SFU.
async fn offer_to_sfu(server: &Server, user: &User, call: &str, participant: &Value) {
    let mut rtc = str0m::Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(orbit_rtc_crypto::certificate().unwrap())
        .build(std::time::Instant::now());
    let mut change = rtc.sdp_api();
    change.add_media(
        str0m::media::MediaKind::Audio,
        str0m::media::Direction::SendRecv,
        None,
        None,
        None,
    );
    let (offer, _pending) = change.apply().unwrap();
    let payload = json!({ "type": "offer", "sdp": offer.to_sdp_string() }).to_string();
    let (status, body) = server
        .request(
            user,
            "POST",
            &format!("/calls/{call}/sfu"),
            Some(json!({ "from": participant, "kind": "description", "payload": payload })),
        )
        .await;
    assert_eq!(status, 204, "{body}");
}

#[tokio::test]
async fn the_sfu_closes_the_connection_of_a_device_that_left() {
    use orbit_server::calls::sfu::Sfu;
    let (server, owner) =
        with_sfu(|config| config.instance.calls.route = Some(orbit_platform::CallRoute::Relay))
            .await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    server
        .chat(
            &bea,
            "POST",
            &format!("/conversations/{general}/join"),
            None,
        )
        .await;
    let a = server.join(&owner, &general, "a").await;
    let b = server.join(&bea, &general, "b").await;
    let call = a["call"]["id"].as_str().unwrap().to_owned();
    offer_to_sfu(&server, &owner, &call, &a["participant_id"]).await;
    offer_to_sfu(&server, &bea, &call, &b["participant_id"]).await;
    let sfu = Sfu::of(&server.database).expect("the SFU runs");
    let call_id: Id = call.parse().unwrap();
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(sfu.count().await.get(&call_id), Some(&2));
    // Bea's device drops out without a Leave on this server: the 2 s check closes its connection.
    sqlx::query("UPDATE call_participants SET left_at = $1 WHERE id = $2")
        .bind(TimestampMillis::now().as_millis())
        .bind(b["participant_id"].as_str().unwrap())
        .execute(server.database.pool())
        .await
        .unwrap();
    tokio::time::sleep(Duration::from_millis(2_600)).await;
    assert_eq!(sfu.count().await.get(&call_id), Some(&1));
    server.stop().await;
}

#[tokio::test]
async fn calls_of_a_stopped_sfu_move_here_and_devices_reconnect() {
    let (server, owner) =
        with_sfu(|config| config.instance.calls.route = Some(orbit_platform::CallRoute::Relay))
            .await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "a").await;
    let call = joined["call"]["id"].as_str().unwrap().to_owned();
    let mut socket = server.client(&owner).await;
    // As after a restart: the call's SFU server is one that no longer runs.
    sqlx::query("UPDATE calls SET sfu_node = 'a-stopped-server' WHERE id = $1")
        .bind(&call)
        .execute(server.database.pool())
        .await
        .unwrap();
    tokio::time::sleep(Duration::from_millis(2_600)).await;
    let events = call_events(&mut socket).await;
    let moved = events
        .iter()
        .find(|event| event["type"] == "call.updated")
        .expect("the devices learn of the move");
    assert_eq!(
        moved["call"]["sfu_epoch"],
        joined["call"]["sfu_epoch"].as_i64().unwrap() + 1
    );
    let node: Option<String> = sqlx::query_scalar("SELECT sfu_node FROM calls WHERE id = $1")
        .bind(&call)
        .fetch_one(server.database.pool())
        .await
        .unwrap();
    assert_ne!(node.as_deref(), Some("a-stopped-server"));
    server.stop().await;
}

/// Records the pushes to iPhones.
#[derive(Default)]
struct FakeApns {
    sent: std::sync::Mutex<Vec<(String, Value)>>,
}

impl orbit_server::push::apns::ApnsSender for FakeApns {
    fn send(
        &self,
        device: orbit_server::push::apns::ApnsDevice,
        message: orbit_server::push::apns::ApnsMessage,
    ) -> futures_util::future::BoxFuture<'static, Result<(), orbit_server::push::SendError>> {
        assert_eq!(message.push_type, orbit_server::push::apns::PushType::Voip);
        let payload = serde_json::from_slice(&message.payload).unwrap();
        self.sent.lock().unwrap().push((device.token, payload));
        Box::pin(async { Ok(()) })
    }
}

impl FakeApns {
    /// The pushes sent until now: waits up to 2 s for the first one on its way, then a moment for the others.
    async fn sent(&self) -> Vec<(String, Value)> {
        for _ in 0..40 {
            if !self.sent.lock().unwrap().is_empty() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
        std::mem::take(&mut self.sent.lock().unwrap())
    }
}

impl Server {
    /// Registers an iPhone's VoIP token for `user`.
    async fn register_voip(&self, user: &User, token: &str) {
        let response = self
            .http
            .post(format!("{}/api/v1/push/voip", self.base))
            .header("origin", &self.base)
            .header("cookie", format!("{COOKIE}={}", user.token))
            .json(&json!({ "token": token, "environment": "sandbox", "label": "iPhone" }))
            .send()
            .await
            .unwrap();
        assert_eq!(response.status().as_u16(), 200);
    }
}

#[tokio::test]
async fn a_dm_call_rings_the_invitees_iphone_and_its_stop_ends_it_there() {
    let (server, owner) = Server::start().await;
    let apns = std::sync::Arc::new(FakeApns::default());
    orbit_server::push::PushService::of(&server.database).set_apns_sender(apns.clone());
    let bea = server.user("bea", true).await;
    server.register_voip(&bea, &"ab".repeat(32)).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let mut bea_socket = server.client(&bea).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap().to_owned();
    let signals = call_frames(&mut bea_socket).await;
    let ring = signals
        .iter()
        .find(|signal| signal["type"] == "call.ring")
        .expect("a ring");
    assert_eq!(
        ring["system"], true,
        "bea's iPhone rings: her app keeps its in-app ring quiet"
    );
    let sent = apns.sent().await;
    assert_eq!(sent.len(), 1);
    let orbit = &sent[0].1["orbit"];
    assert_eq!(orbit["kind"], "ring");
    assert_eq!(orbit["call_id"], call_id.as_str());
    assert_eq!(orbit["conversation_id"], dm.as_str());
    assert_eq!(orbit["caller"], "Owner");
    assert_eq!(orbit["title"], "Owner");
    assert_eq!(orbit["video"], false);
    // The caller hangs up: Bea's iPhone ends the call screen.
    server.leave(&owner, &started).await;
    let sent = apns.sent().await;
    assert_eq!(sent.len(), 1, "{sent:?}");
    assert_eq!(sent[0].1["orbit"]["kind"], "end");
    assert_eq!(sent[0].1["orbit"]["call_id"], call_id.as_str());
    assert_eq!(sent[0].1["orbit"]["reason"], "ended");
    server.stop().await;
}

#[tokio::test]
async fn a_ring_answered_on_another_device_ends_on_the_iphone_as_answered_elsewhere() {
    let (server, owner) = Server::start().await;
    let apns = std::sync::Arc::new(FakeApns::default());
    orbit_server::push::PushService::of(&server.database).set_apns_sender(apns.clone());
    let bea = server.user("bea", true).await;
    server.register_voip(&bea, &"ab".repeat(32)).await;
    let dm = server.dm(&owner, &[&bea]).await;
    server.join(&owner, &dm, "a").await;
    let ring = apns.sent().await;
    assert_eq!(ring.len(), 1);
    assert!(
        ring[0].1["orbit"].get("reason").is_none(),
        "a ring has no reason"
    );
    // Bea answers in a browser.
    server.join(&bea, &dm, "browser").await;
    let sent = apns.sent().await;
    assert_eq!(sent.len(), 1, "{sent:?}");
    assert_eq!(sent[0].1["orbit"]["reason"], "answered");
    server.stop().await;
}

#[tokio::test]
async fn the_phone_that_declined_gets_no_end_and_a_phone_that_never_rang_none_either() {
    let (server, owner) = Server::start().await;
    let apns = std::sync::Arc::new(FakeApns::default());
    orbit_server::push::PushService::of(&server.database).set_apns_sender(apns.clone());
    let bea = server.user("bea", true).await;
    server.register_voip(&bea, &"ab".repeat(32)).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap().to_owned();
    assert_eq!(apns.sent().await.len(), 1);
    // Bea declines on the call screen of that iPhone (its session): it ended the call itself.
    server.decline(&bea, &call_id).await;
    assert!(apns.sent().await.is_empty());
    // Calls off: a ring sends nothing, and so does its end.
    let response = server
        .http
        .put(format!("{}/api/v1/notification-preferences", server.base))
        .header("origin", &server.base)
        .header("cookie", format!("{COOKIE}={}", bea.token))
        .json(
            &json!({ "direct_messages": true, "chat_mentions": true, "thread_replies": true,
            "channel_messages": true, "task_assigned": true, "mentions": true, "calls": false }),
        )
        .send()
        .await
        .unwrap();
    assert_eq!(response.status().as_u16(), 200);
    let started = server.join(&owner, &dm, "a").await;
    server.leave(&owner, &started).await;
    assert!(apns.sent().await.is_empty());
    server.stop().await;
}

#[tokio::test]
async fn without_a_voip_phone_or_with_calls_off_the_in_app_ring_stays() {
    let (server, owner) = Server::start().await;
    let apns = std::sync::Arc::new(FakeApns::default());
    orbit_server::push::PushService::of(&server.database).set_apns_sender(apns.clone());
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let mut bea_socket = server.client(&bea).await;
    let started = server.join(&owner, &dm, "a").await;
    let signals = call_frames(&mut bea_socket).await;
    let ring = signals
        .iter()
        .find(|signal| signal["type"] == "call.ring")
        .expect("a ring");
    assert_eq!(ring["system"], false);
    server.leave(&owner, &started).await;
    let _ = call_frames(&mut bea_socket).await;
    // A phone, but calls turned off.
    server.register_voip(&bea, &"cd".repeat(32)).await;
    let response = server
        .http
        .put(format!("{}/api/v1/notification-preferences", server.base))
        .header("origin", &server.base)
        .header("cookie", format!("{COOKIE}={}", bea.token))
        .json(
            &json!({ "direct_messages": true, "chat_mentions": true, "thread_replies": true,
            "channel_messages": true, "task_assigned": true, "mentions": true, "calls": false }),
        )
        .send()
        .await
        .unwrap();
    assert_eq!(response.status().as_u16(), 200);
    server.join(&owner, &dm, "a").await;
    let signals = call_frames(&mut bea_socket).await;
    let ring = signals
        .iter()
        .find(|signal| signal["type"] == "call.ring")
        .expect("a ring");
    assert_eq!(ring["system"], false);
    assert!(apns.sent().await.is_empty());
    server.stop().await;
}

/// Records the pushes to Android phones.
#[derive(Default)]
struct FakeFcm {
    sent: std::sync::Mutex<Vec<(String, Value)>>,
}

impl orbit_server::push::fcm::FcmSender for FakeFcm {
    fn send(
        &self,
        device: orbit_server::push::fcm::FcmDevice,
        message: orbit_server::push::fcm::FcmMessage,
    ) -> futures_util::future::BoxFuture<'static, Result<(), orbit_server::push::SendError>> {
        self.sent.lock().unwrap().push((
            device.token.clone(),
            message.body(&device.token)["message"].clone(),
        ));
        Box::pin(async { Ok(()) })
    }
}

impl FakeFcm {
    /// The pushes sent until now: waits up to 2 s for the first one on its way, then a moment for the others.
    async fn sent(&self) -> Vec<(String, Value)> {
        for _ in 0..40 {
            if !self.sent.lock().unwrap().is_empty() {
                break;
            }
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
        tokio::time::sleep(Duration::from_millis(100)).await;
        std::mem::take(&mut self.sent.lock().unwrap())
    }
}

impl Server {
    /// Registers an Android phone's FCM token for `user`; `rings`: its app rings for calls.
    async fn register_fcm(&self, user: &User, token: &str, rings: Option<bool>) {
        let mut body = json!({ "token": token, "label": "Pixel" });
        if let Some(rings) = rings {
            body["rings"] = json!(rings);
        }
        let response = self
            .http
            .post(format!("{}/api/v1/push/fcm", self.base))
            .header("origin", &self.base)
            .header("cookie", format!("{COOKIE}={}", user.token))
            .json(&body)
            .send()
            .await
            .unwrap();
        assert_eq!(response.status().as_u16(), 200);
    }
}

#[tokio::test]
async fn a_dm_call_rings_an_android_phone_that_rings_and_not_an_older_app() {
    let (server, owner) = Server::start().await;
    let fcm = std::sync::Arc::new(FakeFcm::default());
    orbit_server::push::PushService::of(&server.database).set_fcm_sender(fcm.clone());
    let bea = server.user("bea", true).await;
    let old = format!("old:APA91b{}", "a".repeat(140));
    let new = format!("new:APA91b{}", "b".repeat(140));
    server.register_fcm(&bea, &old, None).await;
    server.register_fcm(&bea, &new, Some(true)).await;
    // The app registers again without the field (alerts): the phone still rings.
    server.register_fcm(&bea, &new, None).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let mut bea_socket = server.client(&bea).await;
    let started = server.join(&owner, &dm, "a").await;
    let call_id = started["call"]["id"].as_str().unwrap().to_owned();
    let ring = call_frames(&mut bea_socket)
        .await
        .into_iter()
        .find(|frame| frame["type"] == "call.ring")
        .expect("a ring");
    assert_eq!(ring["system"], true, "bea's Android phone rings");
    let sent = fcm.sent().await;
    assert_eq!(sent.len(), 1, "only the phone whose app rings: {sent:?}");
    let (token, message) = &sent[0];
    assert_eq!(token, &new);
    assert!(message.get("notification").is_none(), "a data message");
    assert_eq!(message["android"]["priority"], "high");
    let ttl: i64 = message["android"]["ttl"]
        .as_str()
        .unwrap()
        .trim_end_matches('s')
        .parse()
        .unwrap();
    assert!((1..=30).contains(&ttl), "kept only while it rings: {ttl}");
    let orbit: Value =
        serde_json::from_str(message["data"]["orbit_call"].as_str().unwrap()).unwrap();
    assert_eq!(orbit["kind"], "ring");
    assert_eq!(orbit["call_id"], call_id.as_str());
    assert_eq!(orbit["title"], "Owner");
    let decline_url = orbit["decline_url"].as_str().unwrap().to_owned();
    assert!(decline_url.ends_with(&format!("/api/v1/call-rings/{call_id}/decline")));
    let token = orbit["decline_token"].as_str().unwrap().to_owned();
    assert_eq!(orbit["decline_user"], bea.id.to_string());

    // The phone declines from its call screen without the app: a wrong token, or Bea's token for another user, fails.
    let decline = |user: String, token: String| {
        let http = server.http.clone();
        let url = format!("{}/api/v1/call-rings/{call_id}/decline", server.base);
        async move {
            http.post(url)
                .json(&json!({ "user_id": user, "token": token }))
                .send()
                .await
                .unwrap()
                .status()
                .as_u16()
        }
    };
    assert_eq!(decline(bea.id.to_string(), "x".repeat(43)).await, 403);
    assert_eq!(decline(owner.id.to_string(), token.clone()).await, 403);
    assert_eq!(decline(bea.id.to_string(), token.clone()).await, 204);
    // A 1:1 call that its one invitee declined ends as missed; the phones get its end.
    let calls = server.calls(&owner).await;
    assert!(
        calls.iter().all(|call| call["id"] != call_id.as_str()),
        "{calls:?}"
    );
    let ends = fcm.sent().await;
    assert_eq!(ends.len(), 1, "{ends:?}");
    let orbit: Value =
        serde_json::from_str(ends[0].1["data"]["orbit_call"].as_str().unwrap()).unwrap();
    assert_eq!(orbit["kind"], "end");
    assert_eq!(orbit["reason"], "declined");
    assert!(orbit.get("decline_token").is_none());
    // Again, now that the ring is over: nothing to do.
    assert_eq!(decline(bea.id.to_string(), token).await, 204);
    server.stop().await;
}

/// `user`'s device comes back to `call`, which it was dropped from.
async fn rejoin(
    server: &Server,
    user: &User,
    conversation: &str,
    device: &str,
    call: &Value,
) -> (u16, Value) {
    server
        .request(
            user,
            "POST",
            &format!("/conversations/{conversation}/call"),
            Some(json!({ "device_id": device, "video": false, "call_id": call })),
        )
        .await
}

#[tokio::test]
async fn a_dropped_device_comes_back_to_its_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let general = server.general(&owner).await;
    let joined = server.join(&owner, &general, "tab").await;
    server.join(&bea, &general, "b").await;
    server.leave(&owner, &joined).await;
    let call = &joined["call"]["id"];
    let (status, back) = rejoin(&server, &owner, &general, "tab", call).await;
    assert_eq!(status, 200, "{back}");
    assert_eq!(&back["result"]["call"]["id"], call);
    assert_ne!(back["result"]["participant_id"], joined["participant_id"]);
    server.stop().await;
}

#[tokio::test]
async fn a_dropped_device_never_starts_a_new_call() {
    let (server, owner) = Server::start().await;
    let bea = server.user("bea", true).await;
    let dm = server.dm(&owner, &[&bea]).await;
    let joined = server.join(&owner, &dm, "tab").await;
    server.leave(&owner, &joined).await;
    let (status, _) = rejoin(&server, &owner, &dm, "tab", &joined["call"]["id"]).await;
    assert_eq!(status, 404, "the call ended");
    assert!(server.calls(&owner).await.is_empty(), "and nobody rings");
    // Another call of the conversation is not the one it was in, either.
    server.join(&bea, &dm, "b").await;
    let (status, _) = rejoin(&server, &owner, &dm, "tab", &joined["call"]["id"]).await;
    assert_eq!(status, 404);
    server.stop().await;
}

#[tokio::test]
async fn a_dropped_device_does_not_take_the_call_from_another_device() {
    let (server, owner) = Server::start().await;
    let general = server.general(&owner).await;
    let laptop = server.join(&owner, &general, "laptop").await;
    let phone = server.join(&owner, &general, "phone").await;
    let (status, _) = rejoin(&server, &owner, &general, "laptop", &laptop["call"]["id"]).await;
    assert_eq!(status, 409);
    let listed = server.calls(&owner).await;
    assert_eq!(listed[0]["participants"][0]["id"], phone["participant_id"]);
    server.stop().await;
}
