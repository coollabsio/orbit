//! Admin → Calls (`/admin/settings/calls`, `/admin/calls/ice-test`): the root user reads and changes the call
//! settings, sees the open calls, and tests TURN from the browser.

use std::net::IpAddr;

use axum::Json;
use axum::extract::{Extension, State};
use axum::http::{HeaderMap, StatusCode, Uri};
use orbit_platform::{Id, RequestId, Row, TimestampMillis};

use serde::{Deserialize, Serialize};
use utoipa::ToSchema;

use super::ChatState;
use crate::calls::settings::{
    self, CallRoute, CallSettings, CallSettingsError, CallSettingsInput, TurnMode,
};
use crate::calls::turn::{detect_public_ip, is_private};
use crate::calls::{IceServerView, ice_servers};
use crate::task_routes::{ApiError, ApiJson, authenticate_session};

#[derive(Serialize, ToSchema)]
pub(crate) struct CallSettingsView {
    enabled: bool,
    /// 2 to 6 devices in a peer-to-peer call.
    p2p_limit: u8,
    /// `p2p`, or `relay`: every call through Orbit's SFU.
    route: CallRoute,
    /// 2 to 100 devices in a call through the SFU.
    max_people: u8,
    /// The UDP port of the SFU (`ORBIT_CALLS_SFU_PORT`).
    sfu_port: u16,
    /// Orbit's SFU runs on this server. Without it every call stays peer to peer, whatever the route.
    sfu_running: bool,
    turn_mode: TurnMode,
    turn_urls: Vec<String>,
    /// An external TURN secret is saved; it is never sent back.
    turn_secret_set: bool,
    camera_max_kbps: u32,
    screen_max_height: u32,
    screen_max_fps: u32,
    /// The address devices reach the built-in TURN server at: `ORBIT_CALLS_PUBLIC_IP`, or the default route's.
    #[schema(required = true)]
    public_ip: Option<String>,
    /// That address is private: devices outside this network cannot reach TURN.
    public_ip_private: bool,
    /// The address came from `ORBIT_CALLS_PUBLIC_IP`.
    public_ip_set: bool,
    turn_port: u16,
    /// The UDP relay ports, as `first-last`.
    relay_ports: String,
    /// The fields an `ORBIT_CALLS_*` variable sets (`enabled`, `p2p_limit`, `turn_mode`, `turn_urls`,
    /// `turn_secret`); changing one gives 409 `set_by_environment`.
    locked: Vec<String>,
    /// The open calls of every workspace.
    active: Vec<ActiveCallView>,
}

#[derive(Serialize, ToSchema)]
pub(crate) struct ActiveCallView {
    #[schema(value_type = String)]
    call_id: Id,
    workspace_name: String,
    /// The channel name; empty for a DM.
    conversation_name: String,
    /// `public`, `private` or `dm`.
    conversation_kind: String,
    participants: i64,
    route: String,
    started_at: i64,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct CallSettingsBody {
    enabled: Option<bool>,
    p2p_limit: Option<u8>,
    route: Option<CallRoute>,
    max_people: Option<u8>,
    turn_mode: Option<TurnMode>,
    turn_urls: Option<Vec<String>>,
    /// A new external TURN secret; leave it out to keep the saved one.
    turn_secret: Option<String>,
    camera_max_kbps: Option<u32>,
    /// 720, 1080, 1440 or 2160.
    screen_max_height: Option<u32>,
    screen_max_fps: Option<u32>,
}

type RequestIdExtension = Option<Extension<RequestId>>;

#[utoipa::path(get, path = "/api/v1/admin/settings/calls", responses((status = 200, body = CallSettingsView)))]
pub(crate) async fn get_call_settings(
    State(state): State<ChatState>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
) -> Result<Json<CallSettingsView>, ApiError> {
    let instance = uri.path();
    let request_id = request_id.as_ref();
    require_root(&state, &headers, instance, request_id).await?;
    view(&state, instance, request_id).await.map(Json)
}

#[utoipa::path(put, path = "/api/v1/admin/settings/calls", request_body = CallSettingsBody, responses((status = 200, body = CallSettingsView)))]
pub(crate) async fn save_call_settings(
    State(state): State<ChatState>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<CallSettingsBody>,
) -> Result<Json<CallSettingsView>, ApiError> {
    let instance = uri.path();
    let rid = request_id.as_ref();
    let actor = require_root(&state, &headers, instance, rid).await?;
    let Some(app_key) = state.app_key else {
        return Err(ApiError::new(
            StatusCode::CONFLICT,
            "app_key_missing",
            "App key missing",
            "Set ORBIT_APP_KEY to save call settings.",
            instance,
            rid,
        ));
    };
    let input = CallSettingsInput {
        enabled: body.enabled,
        p2p_limit: body.p2p_limit,
        route: body.route,
        max_people: body.max_people,
        turn_mode: body.turn_mode,
        turn_urls: body.turn_urls,
        turn_secret: body.turn_secret,
        camera_max_kbps: body.camera_max_kbps,
        screen_max_height: body.screen_max_height,
        screen_max_fps: body.screen_max_fps,
    };
    let request_value = rid.map_or("unknown", |Extension(value)| value.as_str());
    settings::save(
        state.identity.database(),
        &app_key,
        actor,
        input,
        request_value,
        TimestampMillis::now(),
    )
    .await
    .map_err(|error| match error {
        CallSettingsError::Invalid(detail) => ApiError::new(
            StatusCode::UNPROCESSABLE_ENTITY,
            "invalid_call_settings",
            "Invalid call settings",
            detail,
            instance,
            rid,
        ),
        CallSettingsError::Locked(field) => ApiError::new(
            StatusCode::CONFLICT,
            "set_by_environment",
            "Set by the environment",
            "An environment variable sets this on the server.",
            instance,
            rid,
        )
        .with_detail(format!(
            "{} sets this on the server. Change the environment variable and restart Orbit.",
            variable(field)
        )),
        CallSettingsError::Unavailable(error) => internal(instance, rid).cause(error),
    })?;
    view(&state, instance, rid).await.map(Json)
}

/// The STUN and TURN servers a device of the root user gets now: Admin tests them with a relay-only connection.
#[utoipa::path(get, path = "/api/v1/admin/calls/ice-test", responses((status = 200, body = Vec<IceServerView>)))]
pub(crate) async fn call_ice_test(
    State(state): State<ChatState>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
) -> Result<Json<Vec<IceServerView>>, ApiError> {
    let instance = uri.path();
    let rid = request_id.as_ref();
    let actor = require_root(&state, &headers, instance, rid).await?;
    let calls = settings::load(state.identity.database())
        .await
        .map_err(|error| internal(instance, rid).cause(error))?;
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |since| since.as_secs());
    Ok(Json(ice_servers(
        &calls,
        state.app_key.as_ref(),
        actor,
        now,
    )))
}

async fn view(
    state: &ChatState,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<CallSettingsView, ApiError> {
    let database = state.identity.database();
    let calls: CallSettings = settings::load(database)
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    let rows = sqlx::query(
        "SELECT c.id, w.name AS workspace_name, v.name AS conversation_name, v.kind AS conversation_kind, c.route, \
         c.started_at, CAST((SELECT COUNT(*) FROM call_participants p WHERE p.call_id = c.id AND p.left_at IS NULL) \
         AS BIGINT) AS participants FROM calls c JOIN workspaces w ON w.id = c.workspace_id \
         JOIN chat_conversations v ON v.id = c.conversation_id WHERE c.ended_at IS NULL ORDER BY c.started_at",
    )
    .fetch_all(database.pool())
    .await
    .map_err(|error| internal(instance, request_id).cause(error))?;
    let mut active = Vec::with_capacity(rows.len());
    for row in rows {
        active.push(ActiveCallView {
            call_id: row
                .get::<String, _>("id")
                .parse()
                .map_err(|_| internal(instance, request_id))?,
            workspace_name: row.get("workspace_name"),
            conversation_name: row.get("conversation_name"),
            conversation_kind: row.get("conversation_kind"),
            participants: row.get("participants"),
            route: row.get("route"),
            started_at: row.get("started_at"),
        });
    }
    let public_ip: Option<IpAddr> = calls.public_ip.or_else(detect_public_ip);
    Ok(CallSettingsView {
        enabled: calls.enabled,
        p2p_limit: calls.p2p_limit,
        route: calls.route,
        max_people: calls.max_people,
        sfu_port: calls.sfu_port,
        sfu_running: crate::calls::sfu::Sfu::of(database).is_some(),
        turn_mode: calls.turn_mode,
        turn_urls: calls.turn_urls.clone(),
        turn_secret_set: calls.turn_secret.is_some(),
        camera_max_kbps: calls.camera_max_kbps,
        screen_max_height: calls.screen_max_height,
        screen_max_fps: calls.screen_max_fps,
        public_ip: public_ip.map(|ip| ip.to_string()),
        public_ip_private: public_ip.is_some_and(is_private),
        public_ip_set: calls.public_ip.is_some(),
        turn_port: calls.turn_port,
        relay_ports: format!("{}-{}", calls.relay_ports.start(), calls.relay_ports.end()),
        locked: calls
            .locked
            .iter()
            .map(|field| (*field).to_owned())
            .collect(),
        active,
    })
}

/// The root user (installation admin).
async fn require_root(
    state: &ChatState,
    headers: &HeaderMap,
    instance: &str,
    request_id: Option<&Extension<RequestId>>,
) -> Result<Id, ApiError> {
    let session = authenticate_session(
        &state.identity,
        state.cookie_mode,
        headers,
        instance,
        request_id,
    )
    .await?;
    let admin = state
        .identity
        .is_installation_admin(session.user.id)
        .await
        .map_err(|error| internal(instance, request_id).cause(error))?;
    if !admin {
        return Err(ApiError::new(
            StatusCode::FORBIDDEN,
            "forbidden",
            "Forbidden",
            "Only the root user can change call settings.",
            instance,
            request_id,
        ));
    }
    Ok(session.user.id)
}

fn variable(field: &str) -> &'static str {
    match field {
        "enabled" => "ORBIT_CALLS_ENABLED",
        "p2p_limit" => "ORBIT_CALLS_P2P_LIMIT",
        "route" => "ORBIT_CALLS_ROUTE",
        "max_people" => "ORBIT_CALLS_MAX_PEOPLE",
        "turn_mode" => "ORBIT_CALLS_TURN",
        "turn_urls" => "ORBIT_CALLS_TURN_URLS",
        _ => "ORBIT_CALLS_TURN_SECRET",
    }
}

pub(crate) fn internal(instance: &str, request_id: Option<&Extension<RequestId>>) -> ApiError {
    ApiError::new(
        StatusCode::INTERNAL_SERVER_ERROR,
        "internal_error",
        "Internal server error",
        "An unexpected error occurred. Use the request ID when contacting support.",
        instance,
        request_id,
    )
}
