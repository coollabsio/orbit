//! Calls (`/chat/conversations/{id}/call`, `/chat/calls/…`). The state of a call changes with kept chat events
//! (`call.updated`, `call.ended`); rings and replaced devices go out after the write as unkept signals on the
//! `call` topic, to every device of each user.

use axum::Json;
use axum::extract::{Path, State};
use axum::http::{HeaderMap, StatusCode, Uri};
use orbit_platform::{Id, TimestampMillis};
use serde::{Deserialize, Serialize};
use serde_json::json;
use utoipa::{IntoParams, ToSchema};

use super::{Call, ChatEvents, ChatState, ChatWrite, RequestIdExtension};
use crate::calls::settings::{self, CallRoute};
use crate::calls::sfu::{Sfu, SfuOut};
use crate::calls::{CallLimitsView, IceServerView, ice_servers};
use crate::cluster::Cluster;
use crate::push::{PushService, RingPlan};
use crate::repositories::chat::{
    CallFlags, CallRecord, CallSignalRecord, CallSignals, ChatError, INLINE_SIGNAL_BYTES,
    JoinPolicy,
};
use crate::task_routes::{ApiError, ApiJson, ApiQuery};

/// The topic of a call's unkept signals on the live socket.
pub const CALL_TOPIC: &str = "call";

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct ChatCallJoinBody {
    /// Made by the client for one browser tab or one app; at most 64 characters.
    device_id: String,
    /// The caller starts with the camera on.
    #[serde(default)]
    #[schema(required = false)]
    video: bool,
    /// The call this device was dropped from: it comes back only while that call is open (404 otherwise), and only
    /// while no other device of the caller is in a call (409).
    #[serde(default)]
    call_id: Option<String>,
}

#[derive(Serialize, ToSchema)]
pub(crate) struct CallJoinView {
    call: CallRecord,
    /// The caller's device in the call.
    #[schema(value_type = String)]
    participant_id: Id,
    /// STUN and TURN servers for `RTCPeerConnection`, with short-lived credentials.
    ice_servers: Vec<IceServerView>,
    limits: CallLimitsView,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct ChatCallLeaveBody {
    participant_id: String,
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct ChatCallFlagsBody {
    muted: Option<bool>,
    deafened: Option<bool>,
    camera: Option<bool>,
    screen: Option<bool>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/conversations/{conversation_id}/call", params(("workspace_id" = String, Path), ("conversation_id" = String, Path)), request_body = ChatCallJoinBody, responses((status = 200, body = ChatWrite<CallJoinView>)))]
pub(crate) async fn join_chat_call(
    State(state): State<ChatState>,
    Path((workspace, conversation)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<ChatCallJoinBody>,
) -> Result<Json<ChatWrite<CallJoinView>>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let conversation_id = call.id(&conversation)?;
    let rejoin = body
        .call_id
        .as_deref()
        .map(|id| call.body_id(id, "call_id"))
        .transpose()?;
    let database = state.identity.database();
    let calls = settings::load(database)
        .await
        .map_err(|error| call.problem(ChatError::Unavailable(error)))?;
    if !calls.enabled {
        return Err(call.problem(ChatError::Forbidden("Calls are turned off on this server.")));
    }
    let _ = body.video;
    // A device of the caller in a call of another workspace leaves that call first, with that workspace's events.
    let elsewhere = state
        .chat
        .device_in_other_workspace(call.workspace_id, call.actor_id)
        .await
        .map_err(|error| call.problem(error))?;
    if rejoin.is_some() && elsewhere.is_some() {
        return Err(call.problem(ChatError::Conflict("You are in a call on another device.")));
    }
    if let Some((other, old_call, participant)) = elsewhere {
        let (left, _) = state
            .publish(
                other,
                call.actor_id,
                state.chat.drop_own_device(
                    call.actor_id,
                    old_call,
                    participant,
                    TimestampMillis::now(),
                ),
            )
            .await
            .map_err(|error| call.problem(error))?;
        send_signals(&state, other, &left.value);
    }
    let cluster = Cluster::of(database);
    let sfu_server = Sfu::of(database).map(|_| cluster.server().to_owned());
    let alive = |server: &str| cluster.alive(server);
    let policy = JoinPolicy {
        p2p_limit: calls.p2p_limit,
        max_people: calls.max_people,
        relay: calls.route == CallRoute::Relay,
        sfu_server: sfu_server.as_deref(),
        alive: &alive,
    };
    let (written, seq) = state
        .publish(
            call.workspace_id,
            call.actor_id,
            state.chat.join_call(
                call.workspace_id,
                call.actor_id,
                conversation_id,
                &body.device_id,
                rejoin,
                &policy,
                TimestampMillis::now(),
            ),
        )
        .await
        .map_err(|error| call.problem(error))?;
    send_signals(&state, call.workspace_id, &written.value.signals);
    let events = written.events_for(call.actor_id);
    let joined = written.value;
    Ok(Json(ChatWrite {
        result: CallJoinView {
            call: joined.call,
            participant_id: joined.participant_id,
            ice_servers: ice_servers(&calls, state.app_key.as_ref(), call.actor_id, unix_now()),
            limits: CallLimitsView::of(&calls),
        },
        events,
        seq,
    }))
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/chat/calls", params(("workspace_id" = String, Path)), responses((status = 200, body = Vec<CallRecord>)))]
pub(crate) async fn list_chat_calls(
    State(state): State<ChatState>,
    Path(workspace): Path<String>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
) -> Result<Json<Vec<CallRecord>>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    call.read(
        state
            .chat
            .open_calls(call.workspace_id, call.actor_id)
            .await,
    )
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/leave", params(("workspace_id" = String, Path), ("call_id" = String, Path)), request_body = ChatCallLeaveBody, responses((status = 200, body = ChatEvents)))]
pub(crate) async fn leave_chat_call(
    State(state): State<ChatState>,
    Path((workspace, call_id)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<ChatCallLeaveBody>,
) -> Result<Json<ChatEvents>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let participant_id = call.body_id(&body.participant_id, "participant_id")?;
    let (written, seq) = state
        .publish(
            call.workspace_id,
            call.actor_id,
            state.chat.leave_call(
                call.workspace_id,
                call.actor_id,
                call_id,
                participant_id,
                TimestampMillis::now(),
            ),
        )
        .await
        .map_err(|error| call.problem(error))?;
    send_signals(&state, call.workspace_id, &written.value);
    if let Some(sfu) = Sfu::of(state.identity.database()) {
        sfu.leave(call_id, participant_id);
    }
    Ok(Json(ChatEvents {
        events: written.events_for(call.actor_id),
        seq,
    }))
}

#[utoipa::path(patch, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/participants/{participant_id}", params(("workspace_id" = String, Path), ("call_id" = String, Path), ("participant_id" = String, Path)), request_body = ChatCallFlagsBody, responses((status = 200, body = ChatEvents)))]
pub(crate) async fn update_chat_call_participant(
    State(state): State<ChatState>,
    Path((workspace, call_id, participant_id)): Path<(String, String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<ChatCallFlagsBody>,
) -> Result<Json<ChatEvents>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let participant_id = call.id(&participant_id)?;
    call.events(
        &state,
        state.chat.set_call_flags(
            call.workspace_id,
            call.actor_id,
            call_id,
            participant_id,
            CallFlags {
                muted: body.muted,
                deafened: body.deafened,
                camera: body.camera,
                screen: body.screen,
            },
        ),
    )
    .await
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/participants/{participant_id}/heartbeat", params(("workspace_id" = String, Path), ("call_id" = String, Path), ("participant_id" = String, Path)), responses((status = 204)))]
pub(crate) async fn chat_call_heartbeat(
    State(state): State<ChatState>,
    Path((workspace, call_id, participant_id)): Path<(String, String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
) -> Result<StatusCode, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let participant_id = call.id(&participant_id)?;
    state
        .chat
        .call_heartbeat(
            call.workspace_id,
            call.actor_id,
            call_id,
            participant_id,
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| call.problem(error))?;
    Ok(StatusCode::NO_CONTENT)
}

/// Sends the rings, ring stops and replaced devices of a call write to every device of each user.
/// Rings also go to the invitees' iPhones (VoIP push) and closed browsers (Web Push); each `call.ring` says whether
/// the user's iPhones ring (`system`), so those phones keep their in-app ring quiet.
pub(crate) fn send_signals(state: &ChatState, workspace_id: Id, signals: &CallSignals) {
    send_call_signals(state, workspace_id, signals, None);
}

/// [`send_signals`] of a write by `session`: its own phone gets no ring stop (it ended its call screen itself).
pub(crate) fn send_call_signals(
    state: &ChatState,
    workspace_id: Id,
    signals: &CallSignals,
    session: Option<Id>,
) {
    let push = PushService::of(state.identity.database());
    if let Some((users, call)) = &signals.ring {
        let (hub, push, users, call) =
            (state.hub.clone(), push.clone(), users.clone(), call.clone());
        tokio::spawn(async move {
            let pushes = push
                .call_pushes(workspace_id, &call, &users)
                .await
                .unwrap_or_else(|error| {
                    tracing::warn!(error = %error, "call ring pushes");
                    Vec::new()
                });
            let mut plans = Vec::new();
            for user_id in users {
                let plan = match pushes.iter().find(|(user, _)| *user == user_id) {
                    Some((_, ring)) => {
                        push.plan_ring(user_id, ring).await.unwrap_or_else(|error| {
                            tracing::warn!(error = %error, "call ring push");
                            None
                        })
                    }
                    None => None,
                };
                // The app's own ring first; the pushes after it.
                let ring = json!({
                    "type": "call.ring",
                    "workspace_id": workspace_id,
                    "call": call,
                    "from": call.started_by,
                    "system": plan.as_ref().is_some_and(RingPlan::system),
                });
                hub.signal_user(user_id, false, CALL_TOPIC, &ring);
                plans.extend(plan);
            }
            let sends = plans.into_iter().map(|plan| push.send_ring(plan));
            for result in futures_util::future::join_all(sends).await {
                if let Err(error) = result {
                    tracing::warn!(error = %error, "call ring push");
                }
            }
        });
    }
    for (user_id, call_id) in &signals.ring_stop {
        state.hub.signal_user(
            *user_id,
            false,
            CALL_TOPIC,
            &json!({ "type": "call.ring.stop", "call_id": call_id }),
        );
        let (push, user_id, call_id) = (push.clone(), *user_id, *call_id);
        tokio::spawn(async move {
            if let Err(error) = push
                .call_ring_stop(user_id, workspace_id, call_id, session)
                .await
            {
                tracing::warn!(error = %error, "call ring stop push");
            }
        });
    }
    for (user_id, call_id, participant_id) in &signals.replaced {
        state.hub.signal_user(
            *user_id,
            false,
            CALL_TOPIC,
            &json!({ "type": "call.replaced", "call_id": call_id, "participant_id": participant_id }),
        );
    }
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/decline", params(("workspace_id" = String, Path), ("call_id" = String, Path)), responses((status = 200, body = ChatEvents)))]
pub(crate) async fn decline_chat_call(
    State(state): State<ChatState>,
    Path((workspace, call_id)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
) -> Result<Json<ChatEvents>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let (written, seq) = state
        .publish(
            call.workspace_id,
            call.actor_id,
            state.chat.decline_call(
                call.workspace_id,
                call.actor_id,
                call_id,
                TimestampMillis::now(),
            ),
        )
        .await
        .map_err(|error| call.problem(error))?;
    send_call_signals(
        &state,
        call.workspace_id,
        &written.value,
        Some(call.session_id),
    );
    Ok(Json(ChatEvents {
        events: written.events_for(call.actor_id),
        seq,
    }))
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct RingDeclineBody {
    /// Whose ring the token declines.
    user_id: String,
    /// The `decline_token` of the ring push.
    token: String,
}

/// An Android phone declines a ring from its call screen while the app does not run, so without a session: the ring
/// push gave it a token for that user and call. 204 also when the ring was already over.
#[utoipa::path(post, path = "/api/v1/call-rings/{call_id}/decline", params(("call_id" = String, Path)), request_body = RingDeclineBody, responses((status = 204), (status = 403, description = "invalid_token", body = crate::task_routes::ProblemBody, content_type = "application/problem+json"), (status = 404, description = "not_found", body = crate::task_routes::ProblemBody, content_type = "application/problem+json")))]
pub(crate) async fn decline_call_ring(
    State(state): State<ChatState>,
    Path(call_id): Path<String>,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<RingDeclineBody>,
) -> Result<StatusCode, ApiError> {
    let instance = uri.path().to_owned();
    let request_id = request_id.as_ref();
    let refused = || {
        ApiError::new(
            StatusCode::FORBIDDEN,
            "invalid_token",
            "Invalid token",
            "This token does not decline this ring.",
            &instance,
            request_id,
        )
    };
    let (Ok(call_id), Ok(user_id)) = (call_id.parse::<Id>(), body.user_id.parse::<Id>()) else {
        return Err(refused());
    };
    let database = state.identity.database();
    if !PushService::of(database).check_decline_token(call_id, user_id, &body.token) {
        return Err(refused());
    }
    let internal =
        |error: sqlx::Error| super::call_admin::internal(&instance, request_id).cause(error);
    let Some(workspace_id) =
        sqlx::query_scalar::<_, String>("SELECT workspace_id FROM calls WHERE id = $1")
            .bind(call_id.to_string())
            .fetch_optional(database.pool())
            .await
            .map_err(internal)?
            .and_then(|id| id.parse::<Id>().ok())
    else {
        return Err(ApiError::new(
            StatusCode::NOT_FOUND,
            "not_found",
            "Not found",
            "The call does not exist.",
            &instance,
            request_id,
        ));
    };
    match state
        .publish(
            workspace_id,
            user_id,
            state
                .chat
                .decline_call(workspace_id, user_id, call_id, TimestampMillis::now()),
        )
        .await
    {
        Ok((written, _)) => send_signals(&state, workspace_id, &written.value),
        // The call ended, or the user left the conversation meanwhile: nothing rings any more.
        Err(ChatError::NotFound | ChatError::Forbidden(_)) => {}
        Err(error) => return Err(super::call_admin::internal(&instance, request_id).cause(error)),
    }
    Ok(StatusCode::NO_CONTENT)
}

/// How often the sweeper looks for rings that timed out and devices that dropped out.
const SWEEP_EVERY: std::time::Duration = std::time::Duration::from_secs(5);

/// Ends rings after 30 s, drops devices without a heartbeat for 30 s, and ends calls that nobody is in. Every
/// server runs it; each call is settled in its own transaction, so two servers that sweep together agree.
pub async fn run_call_sweeper(state: ChatState, token: tokio_util::sync::CancellationToken) {
    let mut interval = tokio::time::interval(SWEEP_EVERY);
    interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        tokio::select! {
            () = token.cancelled() => return,
            _ = interval.tick() => {}
        }
        let now = TimestampMillis::now();
        if let Err(error) = state.chat.delete_old_call_signals(now).await {
            tracing::warn!(error = %error, "old call signals");
        }
        let calls = match state.chat.calls_to_sweep(now).await {
            Ok(calls) => calls,
            Err(error) => {
                tracing::warn!(error = %error, "calls to sweep");
                continue;
            }
        };
        for (workspace_id, call_id) in calls {
            // No member did this; the sweep changes no unread counters, so the actor only fills the slot.
            match state
                .publish(workspace_id, call_id, state.chat.sweep_call(call_id, now))
                .await
            {
                Ok((written, _)) => send_signals(&state, workspace_id, &written.value),
                Err(error) => tracing::warn!(error = %error, call = %call_id, "call sweep"),
            }
        }
    }
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct ChatCallSignalBody {
    /// The caller's device.
    from: String,
    /// Another device of the same call.
    to: String,
    /// `description` or `candidate`.
    kind: String,
    /// JSON of an `RTCSessionDescriptionInit` or an `RTCIceCandidateInit`; at most 64 KiB.
    payload: String,
}

#[derive(Deserialize, IntoParams)]
#[serde(deny_unknown_fields)]
#[into_params(parameter_in = Query)]
pub(crate) struct ChatCallSignalsQuery {
    /// The caller's device.
    participant_id: String,
    /// Only signals after this signal id.
    after: Option<String>,
}

#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/signals", params(("workspace_id" = String, Path), ("call_id" = String, Path)), request_body = ChatCallSignalBody, responses((status = 204)))]
pub(crate) async fn send_chat_call_signal(
    State(state): State<ChatState>,
    Path((workspace, call_id)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<ChatCallSignalBody>,
) -> Result<StatusCode, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let from = call.body_id(&body.from, "from")?;
    let to = call.body_id(&body.to, "to")?;
    let mut sent = state
        .chat
        .send_call_signal(
            call.workspace_id,
            call.actor_id,
            call_id,
            from,
            to,
            &body.kind,
            &body.payload,
            TimestampMillis::now(),
        )
        .await
        .map_err(|error| call.problem(error))?;
    // A cluster message must stay small: a long signal goes without its payload, and the device reads it.
    if sent
        .signal
        .payload
        .as_ref()
        .is_some_and(|payload| payload.len() > INLINE_SIGNAL_BYTES)
    {
        sent.signal.payload = None;
    }
    state.hub.signal_user(
        sent.to_user,
        false,
        CALL_TOPIC,
        &json!({
            "type": "call.signal",
            "call_id": call_id,
            "to": sent.to_participant,
            "signal": sent.signal,
        }),
    );
    Ok(StatusCode::NO_CONTENT)
}

#[utoipa::path(get, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/signals", params(("workspace_id" = String, Path), ("call_id" = String, Path), ChatCallSignalsQuery), responses((status = 200, body = Vec<CallSignalRecord>)))]
pub(crate) async fn list_chat_call_signals(
    State(state): State<ChatState>,
    Path((workspace, call_id)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiQuery(query): ApiQuery<ChatCallSignalsQuery>,
) -> Result<Json<Vec<CallSignalRecord>>, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let participant_id = call.body_id(&query.participant_id, "participant_id")?;
    let after = query
        .after
        .as_deref()
        .map(|after| call.body_id(after, "after"))
        .transpose()?;
    call.read(
        state
            .chat
            .call_signals(
                call.workspace_id,
                call.actor_id,
                call_id,
                participant_id,
                after,
            )
            .await,
    )
}

fn unix_now() -> u64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |since| since.as_secs())
}

#[derive(Deserialize, ToSchema)]
#[serde(deny_unknown_fields)]
pub(crate) struct ChatCallSfuBody {
    /// The caller's device.
    from: String,
    /// `description` or `candidate`.
    kind: String,
    /// JSON of an `RTCSessionDescriptionInit` (with `screen`, the stream id of a screen share) or an
    /// `RTCIceCandidateInit`; at most 64 KiB.
    payload: String,
}

/// A signal from a device to the SFU of its call. The SFU's server takes it at once; another server keeps it for
/// that server to read.
#[utoipa::path(post, path = "/api/v1/workspaces/{workspace_id}/chat/calls/{call_id}/sfu", params(("workspace_id" = String, Path), ("call_id" = String, Path)), request_body = ChatCallSfuBody, responses((status = 204)))]
pub(crate) async fn send_chat_call_sfu_signal(
    State(state): State<ChatState>,
    Path((workspace, call_id)): Path<(String, String)>,
    headers: HeaderMap,
    uri: Uri,
    request_id: RequestIdExtension,
    ApiJson(body): ApiJson<ChatCallSfuBody>,
) -> Result<StatusCode, ApiError> {
    let call = Call::enter(&state, &headers, &uri, &workspace, &request_id).await?;
    let call_id = call.id(&call_id)?;
    let participant = call.body_id(&body.from, "from")?;
    if body.kind != "description" && body.kind != "candidate" {
        return Err(call.problem(ChatError::Invalid { field: "kind" }));
    }
    let database = state.identity.database();
    let (node, _) = state
        .chat
        .sfu_node(call.workspace_id, call.actor_id, call_id, participant)
        .await
        .map_err(|error| call.problem(error))?;
    match Sfu::of(database) {
        Some(sfu) if node == Cluster::of(database).server() => {
            if body.payload.len() > crate::calls::sfu::MAX_SFU_SIGNAL_BYTES {
                return Err(call.problem(ChatError::Invalid { field: "payload" }));
            }
            sfu.signal(call_id, participant, &body.kind, body.payload);
        }
        _ => {
            state
                .chat
                .store_sfu_signal(
                    call_id,
                    participant,
                    "in",
                    &body.kind,
                    &body.payload,
                    TimestampMillis::now(),
                )
                .await
                .map_err(|error| call.problem(error))?;
        }
    }
    Ok(StatusCode::NO_CONTENT)
}

/// How often the SFU's server reads what other servers kept for it.
const SFU_INBOX_EVERY: std::time::Duration = std::time::Duration::from_millis(100);
/// How often it checks its connections against the open devices, and takes over calls whose SFU stopped.
const SFU_RECONCILE_EVERY: std::time::Duration = std::time::Duration::from_secs(2);

/// Runs beside this server's SFU: its messages go to the devices (kept for a minute, and sent on their live
/// sockets); every 100 ms it takes the signals other servers kept for it; every 2 s it closes connections of devices
/// that left and takes over the calls of SFU servers that stopped (their devices reconnect here).
pub async fn run_sfu_service(
    state: ChatState,
    sfu: std::sync::Arc<Sfu>,
    mut out: tokio::sync::mpsc::UnboundedReceiver<SfuOut>,
    token: tokio_util::sync::CancellationToken,
) {
    let database = state.identity.database().clone();
    let cluster = Cluster::of(&database);
    let node = cluster.server().to_owned();
    let mut inbox = tokio::time::interval(SFU_INBOX_EVERY);
    inbox.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut reconcile = tokio::time::interval(SFU_RECONCILE_EVERY);
    reconcile.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    loop {
        tokio::select! {
            () = token.cancelled() => return,
            message = out.recv() => {
                let Some(message) = message else { return };
                deliver_sfu(&state, message).await;
            }
            _ = inbox.tick() => match state.chat.take_sfu_inbox(&node).await {
                Ok(signals) => {
                    for (call, participant, kind, payload) in signals {
                        sfu.signal(call, participant, &kind, payload);
                    }
                }
                Err(error) => tracing::warn!(error = %error, "SFU inbox"),
            },
            _ = reconcile.tick() => {
                match state.chat.sfu_calls_elsewhere(&node).await {
                    Ok(calls) => {
                        for (workspace, call, from) in calls {
                            if cluster.alive(&from) {
                                continue;
                            }
                            if let Err(error) = state.publish(workspace, call, state.chat.move_sfu_call(call, &from, &node)).await {
                                tracing::warn!(error = %error, call = %call, "SFU call not taken over");
                            }
                        }
                    }
                    Err(error) => tracing::warn!(error = %error, "SFU calls of stopped servers"),
                }
                match state.chat.sfu_open_devices(&node).await {
                    Ok(open) => sfu.keep(open),
                    Err(error) => tracing::warn!(error = %error, "SFU open devices"),
                }
            }
        }
    }
}

async fn deliver_sfu(state: &ChatState, message: SfuOut) {
    let stored = state
        .chat
        .store_sfu_signal(
            message.call,
            message.participant,
            "out",
            message.kind,
            &message.payload,
            TimestampMillis::now(),
        )
        .await;
    let user = state.chat.participant_user(message.participant).await;
    let (Ok(id), Ok(Some(user))) = (stored, user) else {
        tracing::warn!(call = %message.call, "SFU message not delivered");
        return;
    };
    let payload = (message.payload.len() <= INLINE_SIGNAL_BYTES).then_some(message.payload);
    state.hub.signal_user(
        user,
        false,
        CALL_TOPIC,
        &json!({
            "type": "call.signal",
            "call_id": message.call,
            "to": message.participant,
            "signal": CallSignalRecord { id, from: "sfu".to_owned(), kind: message.kind.to_owned(), payload },
        }),
    );
}
