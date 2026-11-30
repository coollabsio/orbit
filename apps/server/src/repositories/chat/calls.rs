//! Calls in a conversation: who is in each call, who it rings, and its chat row. A call belongs to one
//! conversation, so its readers (members; every workspace member for a public channel) get its events on the chat
//! topic. The unkept signals of a call (rings, a replaced device, WebRTC signals) go out on the `call` topic after
//! the write ([`CallSignals`]).

use orbit_platform::{Id, Row, TimestampMillis};
use serde::Serialize;
use sqlx::AnyConnection;
use utoipa::ToSchema;

use super::conversations::join_public;
use super::messages::{CALL_ENDED_BODY, CALL_MISSED_BODY, add_call_row};
use super::{
    ChatError, ChatEvent, ChatRepository, ConversationKind, Events, Written, finish, load_access,
    load_actor, load_message, member_ids, parse_id,
};

/// How long a DM call rings.
pub const RING_MILLIS: i64 = 30_000;
/// A user starts at most this many calls in this time (joining a call is not limited).
const STARTS_PER_WINDOW: i64 = 10;
const START_WINDOW_MILLIS: i64 = 60_000;
/// A device that sends no heartbeat for this long has left.
pub const STALE_MILLIS: i64 = 30_000;

#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub conversation_id: Id,
    #[schema(value_type = String)]
    pub started_by: Id,
    pub started_at: i64,
    /// `p2p`: the devices send media to each other. `sfu`: through Orbit's SFU.
    pub route: String,
    /// Grows each time the call moves to an SFU (or another one): devices reconnect when it changes.
    pub sfu_epoch: i64,
    /// The devices in the call, in join order.
    pub participants: Vec<CallParticipantRecord>,
    /// Who a DM call rang, and what each of them did.
    pub invites: Vec<CallInviteRecord>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallParticipantRecord {
    #[schema(value_type = String)]
    pub id: Id,
    #[schema(value_type = String)]
    pub user_id: Id,
    pub joined_at: i64,
    pub muted: bool,
    pub deafened: bool,
    pub camera: bool,
    pub screen: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallInviteRecord {
    #[schema(value_type = String)]
    pub user_id: Id,
    /// `ringing`, `declined`, `missed` or `joined`.
    pub state: String,
}

/// The call of a chat row (`MessageRecord.call`).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallSummary {
    #[schema(value_type = String)]
    pub call_id: Id,
    pub started_at: i64,
    #[schema(required = true)]
    pub ended_at: Option<i64>,
    /// People who were in the call.
    pub participant_count: i64,
    /// Nobody answered a call that rang.
    pub missed: bool,
}

/// How a join may place its call: the limits, and this server's SFU if it runs one.
pub struct JoinPolicy<'a> {
    pub p2p_limit: u8,
    pub max_people: u8,
    /// Every call through the SFU (Relay mode).
    pub relay: bool,
    /// This server's id when it runs an SFU.
    pub sfu_server: Option<&'a str>,
    /// Whether a server (an SFU node) is still running.
    pub alive: &'a (dyn Fn(&str) -> bool + Send + Sync),
}

/// The unkept signals a call write causes, sent after it (topic `call`).
#[derive(Clone, Debug, Default)]
pub struct CallSignals {
    /// A DM call started: it rings these users.
    pub ring: Option<(Vec<Id>, CallRecord)>,
    /// `(user, call)`: the user's devices stop ringing.
    pub ring_stop: Vec<(Id, Id)>,
    /// `(user, call, participant)`: another device of the user took its place.
    pub replaced: Vec<(Id, Id, Id)>,
}

#[derive(Clone, Debug)]
pub struct CallJoined {
    pub call: CallRecord,
    pub participant_id: Id,
    pub signals: CallSignals,
}

/// A change of a device's state; `None` keeps it.
#[derive(Clone, Copy, Debug, Default)]
pub struct CallFlags {
    pub muted: Option<bool>,
    pub deafened: Option<bool>,
    pub camera: Option<bool>,
    pub screen: Option<bool>,
}

/// One `calls` row.
#[derive(Clone, Debug)]
pub(super) struct CallRow {
    pub(super) id: Id,
    pub(super) workspace_id: Id,
    pub(super) conversation_id: Id,
    pub(super) started_by: Id,
    pub(super) ended_at: Option<i64>,
}

impl ChatRepository {
    /// Starts the call of a conversation, or joins its open call, from one device. A public channel that the caller
    /// is not in is joined first. The caller's device in another call (or another of its devices) leaves.
    ///
    /// `rejoin` is the call a device was dropped from (a lost connection): it comes back only while that call is open,
    /// so it never starts a new one, and only while no other device of the caller is in a call.
    pub async fn join_call(
        &self,
        workspace_id: Id,
        actor_id: Id,
        conversation_id: Id,
        device_id: &str,
        rejoin: Option<Id>,
        policy: &JoinPolicy<'_>,
        now: TimestampMillis,
    ) -> Result<Written<CallJoined>, ChatError> {
        let device_id = device_id.trim();
        if device_id.is_empty() || device_id.chars().count() > 64 {
            return Err(ChatError::Invalid { field: "device_id" });
        }
        let mut tx = self.database.immediate_transaction().await?;
        let access = load_access(&mut tx, workspace_id, actor_id, conversation_id).await?;
        access.require_open()?;
        let mut events = Events::default();
        if access.member.is_none() {
            join_public(
                &mut tx,
                workspace_id,
                actor_id,
                conversation_id,
                now,
                &mut events,
            )
            .await?;
        }
        let mut signals = CallSignals::default();
        let open = open_call_id(&mut tx, conversation_id).await?;
        if rejoin.is_some() && rejoin != open {
            return Err(ChatError::NotFound);
        }
        // The caller's device in a call of this workspace leaves it (the route moved one in another workspace out
        // first). A rejoin from the same device is a new participant too: its old connections are gone.
        if let Some((participant_id, call_id, device)) =
            current_device(&mut tx, actor_id, workspace_id).await?
        {
            if rejoin.is_some() && device != device_id {
                return Err(ChatError::Conflict("You are in a call on another device."));
            }
            let settle = Some(call_id) != open;
            leave_device(
                &mut tx,
                call_id,
                participant_id,
                now,
                settle,
                &mut events,
                &mut signals,
            )
            .await?;
            if device != device_id {
                signals.replaced.push((actor_id, call_id, participant_id));
            }
        }
        let (call_id, ringing) = match open {
            Some(call_id) => (call_id, Vec::new()),
            None => {
                start_call(
                    &mut tx,
                    workspace_id,
                    conversation_id,
                    access.conversation.kind,
                    actor_id,
                    policy.relay.then_some(policy.sfu_server).flatten(),
                    now,
                    &mut events,
                )
                .await?
            }
        };
        let open_devices: i64 = sqlx::query_scalar(
            "SELECT COUNT(*) FROM call_participants WHERE call_id = $1 AND left_at IS NULL",
        )
        .bind(call_id.to_string())
        .fetch_one(&mut *tx)
        .await?;
        place_call(&mut tx, call_id, open_devices, policy).await?;
        let participant_id = Id::new_v7();
        sqlx::query(
            "INSERT INTO call_participants (id, call_id, user_id, device_id, joined_at, last_seen_at) \
             VALUES ($1, $2, $3, $4, $5, $6)",
        )
        .bind(participant_id.to_string())
        .bind(call_id.to_string())
        .bind(actor_id.to_string())
        .bind(device_id)
        .bind(now.as_millis())
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        let answered = sqlx::query(
            "UPDATE call_invites SET state = 'joined' WHERE call_id = $1 AND user_id = $2 AND state <> 'joined'",
        )
        .bind(call_id.to_string())
        .bind(actor_id.to_string())
        .execute(&mut *tx)
        .await?
        .rows_affected();
        if answered > 0 {
            signals.ring_stop.push((actor_id, call_id));
        }
        let call = call_record(&mut tx, call_id).await?;
        if !ringing.is_empty() {
            signals.ring = Some((ringing, call.clone()));
        }
        events.conversation(
            conversation_id,
            ChatEvent::CallUpdated { call: call.clone() },
        );
        finish(
            tx,
            events,
            CallJoined {
                call,
                participant_id,
                signals,
            },
        )
        .await
    }

    /// The device leaves its call; the call ends when nobody is left. Leaving twice changes nothing.
    pub async fn leave_call(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
        now: TimestampMillis,
    ) -> Result<Written<CallSignals>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        load_actor(&mut tx, workspace_id, actor_id).await?;
        let call = load_call(&mut tx, workspace_id, call_id).await?;
        let mut events = Events::default();
        let mut signals = CallSignals::default();
        if own_open_device(&mut tx, call.id, participant_id, actor_id).await? {
            leave_device(
                &mut tx,
                call.id,
                participant_id,
                now,
                true,
                &mut events,
                &mut signals,
            )
            .await?;
        } else if !own_device(&mut tx, call.id, participant_id, actor_id).await? {
            return Err(ChatError::NotFound);
        }
        finish(tx, events, signals).await
    }

    /// Mute, deafen, camera and screen of the caller's device.
    pub async fn set_call_flags(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
        flags: CallFlags,
    ) -> Result<Written<()>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        load_actor(&mut tx, workspace_id, actor_id).await?;
        let call = load_call(&mut tx, workspace_id, call_id).await?;
        if !own_open_device(&mut tx, call.id, participant_id, actor_id).await? {
            return Err(ChatError::NotFound);
        }
        let flag = |value: Option<bool>| value.map(i64::from);
        sqlx::query(
            "UPDATE call_participants SET muted = COALESCE($1, muted), deafened = COALESCE($2, deafened), \
             camera = COALESCE($3, camera), screen = COALESCE($4, screen) WHERE id = $5",
        )
        .bind(flag(flags.muted))
        .bind(flag(flags.deafened))
        .bind(flag(flags.camera))
        .bind(flag(flags.screen))
        .bind(participant_id.to_string())
        .execute(&mut *tx)
        .await?;
        let record = call_record(&mut tx, call.id).await?;
        let mut events = Events::default();
        events.conversation(
            call.conversation_id,
            ChatEvent::CallUpdated { call: record },
        );
        finish(tx, events, ()).await
    }

    /// The device is still there. `NotFound` when it is no longer in the call (it dropped out, or another device
    /// replaced it).
    pub async fn call_heartbeat(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
        now: TimestampMillis,
    ) -> Result<(), ChatError> {
        let touched = sqlx::query(
            "UPDATE call_participants SET last_seen_at = $1 WHERE id = $2 AND call_id = $3 AND user_id = $4 \
             AND left_at IS NULL AND call_id IN (SELECT id FROM calls WHERE workspace_id = $5) \
             AND EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = $5 AND w.user_id = $4)",
        )
        .bind(now.as_millis())
        .bind(participant_id.to_string())
        .bind(call_id.to_string())
        .bind(actor_id.to_string())
        .bind(workspace_id.to_string())
        .execute(self.database.pool())
        .await?
        .rows_affected();
        if touched == 0 {
            return Err(ChatError::NotFound);
        }
        Ok(())
    }

    /// The open calls in the caller's conversations.
    pub async fn open_calls(
        &self,
        workspace_id: Id,
        actor_id: Id,
    ) -> Result<Vec<CallRecord>, ChatError> {
        let mut conn = self.database.pool().acquire().await?;
        load_actor(&mut conn, workspace_id, actor_id).await?;
        let ids: Vec<String> = sqlx::query_scalar(
            "SELECT c.id FROM calls c JOIN chat_members m ON m.conversation_id = c.conversation_id \
             AND m.user_id = $2 WHERE c.workspace_id = $1 AND c.ended_at IS NULL ORDER BY c.started_at, c.id",
        )
        .bind(workspace_id.to_string())
        .bind(actor_id.to_string())
        .fetch_all(&mut *conn)
        .await?;
        let mut calls = Vec::with_capacity(ids.len());
        for id in ids {
            calls.push(call_record(&mut conn, parse_id(id)?).await?);
        }
        Ok(calls)
    }
}

/// A new call in a conversation, with its chat row. A DM call rings its other members: they are returned.
async fn start_call(
    conn: &mut AnyConnection,
    workspace_id: Id,
    conversation_id: Id,
    kind: ConversationKind,
    actor_id: Id,
    sfu_server: Option<&str>,
    now: TimestampMillis,
    events: &mut Events,
) -> Result<(Id, Vec<Id>), ChatError> {
    // Starting and leaving calls over and over would ring someone over and over.
    let started: i64 =
        sqlx::query_scalar("SELECT COUNT(*) FROM calls WHERE started_by = $1 AND started_at > $2")
            .bind(actor_id.to_string())
            .bind(now.as_millis() - START_WINDOW_MILLIS)
            .fetch_one(&mut *conn)
            .await?;
    if started >= STARTS_PER_WINDOW {
        return Err(ChatError::Conflict(
            "You started too many calls. Wait a minute, then try again.",
        ));
    }
    let call_id = Id::new_v7();
    let rings = kind == ConversationKind::Dm;
    sqlx::query(
        "INSERT INTO calls (id, workspace_id, conversation_id, started_by, started_at, ring_until, route, sfu_node) \
         VALUES ($1, $2, $3, $4, $5, $6, $7, $8)",
    )
    .bind(call_id.to_string())
    .bind(workspace_id.to_string())
    .bind(conversation_id.to_string())
    .bind(actor_id.to_string())
    .bind(now.as_millis())
    .bind(rings.then(|| now.as_millis() + RING_MILLIS))
    .bind(if sfu_server.is_some() { "sfu" } else { "p2p" })
    .bind(sfu_server)
    .execute(&mut *conn)
    .await?;
    let mut ringing = Vec::new();
    if rings {
        for user_id in member_ids(&mut *conn, conversation_id).await? {
            if user_id == actor_id {
                continue;
            }
            sqlx::query(
                "INSERT INTO call_invites (call_id, user_id, state) VALUES ($1, $2, 'ringing')",
            )
            .bind(call_id.to_string())
            .bind(user_id.to_string())
            .execute(&mut *conn)
            .await?;
            ringing.push(user_id);
        }
    }
    let row = add_call_row(conn, conversation_id, actor_id, call_id, now).await?;
    events.conversation(conversation_id, ChatEvent::MessageCreated { message: row });
    events.counted = Some(conversation_id);
    Ok((call_id, ringing))
}

/// The device leaves. With `settle`, the call ends when nobody is left in it, and changes for its readers
/// otherwise.
pub(super) async fn leave_device(
    conn: &mut AnyConnection,
    call_id: Id,
    participant_id: Id,
    now: TimestampMillis,
    settle: bool,
    events: &mut Events,
    signals: &mut CallSignals,
) -> Result<(), ChatError> {
    sqlx::query("UPDATE call_participants SET left_at = $1 WHERE id = $2 AND left_at IS NULL")
        .bind(now.as_millis())
        .bind(participant_id.to_string())
        .execute(&mut *conn)
        .await?;
    if settle {
        settle_call(conn, call_id, now, events, signals).await?;
    }
    Ok(())
}

/// After a device left or a ring ended: the call ends when nobody is in it, or when only its caller waits and
/// nobody it rang can still answer. Otherwise its readers get its new state.
pub(super) async fn settle_call(
    conn: &mut AnyConnection,
    call_id: Id,
    now: TimestampMillis,
    events: &mut Events,
    signals: &mut CallSignals,
) -> Result<(), ChatError> {
    let call = call_row(conn, call_id).await?;
    if call.ended_at.is_some() {
        return Ok(());
    }
    let record = call_record(conn, call_id).await?;
    let only_caller = record
        .participants
        .iter()
        .all(|participant| participant.user_id == call.started_by);
    let unanswered = !record.invites.is_empty()
        && record
            .invites
            .iter()
            .all(|invite| invite.state != "ringing" && invite.state != "joined");
    if record.participants.is_empty() || (only_caller && unanswered) {
        return end_call(conn, &call, now, events, signals).await;
    }
    events.conversation(
        call.conversation_id,
        ChatEvent::CallUpdated { call: record },
    );
    Ok(())
}

/// Ends a call: every device leaves, rings stop, and its chat row shows how it went.
pub(super) async fn end_call(
    conn: &mut AnyConnection,
    call: &CallRow,
    now: TimestampMillis,
    events: &mut Events,
    signals: &mut CallSignals,
) -> Result<(), ChatError> {
    let id = call.id.to_string();
    let ringing: Vec<String> = sqlx::query_scalar(
        "SELECT user_id FROM call_invites WHERE call_id = $1 AND state = 'ringing'",
    )
    .bind(&id)
    .fetch_all(&mut *conn)
    .await?;
    for user_id in ringing {
        signals.ring_stop.push((parse_id(user_id)?, call.id));
    }
    sqlx::query(
        "UPDATE call_invites SET state = 'missed' WHERE call_id = $1 AND state = 'ringing'",
    )
    .bind(&id)
    .execute(&mut *conn)
    .await?;
    let invited: i64 = sqlx::query_scalar("SELECT COUNT(*) FROM call_invites WHERE call_id = $1")
        .bind(&id)
        .fetch_one(&mut *conn)
        .await?;
    let others: i64 = sqlx::query_scalar(
        "SELECT COUNT(*) FROM call_participants WHERE call_id = $1 AND user_id <> $2",
    )
    .bind(&id)
    .bind(call.started_by.to_string())
    .fetch_one(&mut *conn)
    .await?;
    let missed = invited > 0 && others == 0;
    sqlx::query("UPDATE call_participants SET left_at = $1 WHERE call_id = $2 AND left_at IS NULL")
        .bind(now.as_millis())
        .bind(&id)
        .execute(&mut *conn)
        .await?;
    sqlx::query("UPDATE calls SET ended_at = $1, ring_until = NULL, missed = $2 WHERE id = $3")
        .bind(now.as_millis())
        .bind(i64::from(missed))
        .bind(&id)
        .execute(&mut *conn)
        .await?;
    let message_id: Option<String> =
        sqlx::query_scalar("SELECT id FROM chat_messages WHERE call_id = $1")
            .bind(&id)
            .fetch_optional(&mut *conn)
            .await?;
    if let Some(message_id) = message_id {
        sqlx::query("UPDATE chat_messages SET body = $1 WHERE id = $2")
            .bind(if missed {
                CALL_MISSED_BODY
            } else {
                CALL_ENDED_BODY
            })
            .bind(&message_id)
            .execute(&mut *conn)
            .await?;
        if let Some(message) = load_message(conn, parse_id(message_id)?).await? {
            events.conversation(call.conversation_id, ChatEvent::MessageUpdated { message });
        }
    }
    events.conversation(
        call.conversation_id,
        ChatEvent::CallEnded {
            call_id: call.id,
            conversation_id: call.conversation_id,
        },
    );
    Ok(())
}

/// Room for one more device: a peer-to-peer call past its limit moves to this server's SFU, an SFU call whose server
/// stopped moves to this one (devices reconnect on the new epoch), and a call at its most people is full.
async fn place_call(
    conn: &mut AnyConnection,
    call_id: Id,
    open_devices: i64,
    policy: &JoinPolicy<'_>,
) -> Result<(), ChatError> {
    let row = sqlx::query("SELECT route, sfu_node FROM calls WHERE id = $1")
        .bind(call_id.to_string())
        .fetch_one(&mut *conn)
        .await?;
    let route: String = row.get("route");
    let node: Option<String> = row.get("sfu_node");
    let devices = open_devices + 1;
    let full = || Err(ChatError::Conflict("The call is full."));
    let move_to = |server: &str| {
        sqlx::query("UPDATE calls SET route = 'sfu', sfu_node = $1, sfu_epoch = sfu_epoch + 1 WHERE id = $2")
            .bind(server.to_owned())
            .bind(call_id.to_string())
    };
    if route == "p2p" {
        if devices <= i64::from(policy.p2p_limit) {
            return Ok(());
        }
        let Some(server) = policy.sfu_server else {
            return full();
        };
        if devices > i64::from(policy.max_people) {
            return full();
        }
        move_to(server).execute(&mut *conn).await?;
        return Ok(());
    }
    if devices > i64::from(policy.max_people) {
        return full();
    }
    if let (Some(server), Some(node)) = (policy.sfu_server, node.as_deref())
        && node != server
        && !(policy.alive)(node)
    {
        move_to(server).execute(&mut *conn).await?;
    }
    Ok(())
}

/// The open call of a conversation.
async fn open_call_id(
    conn: &mut AnyConnection,
    conversation_id: Id,
) -> Result<Option<Id>, ChatError> {
    sqlx::query_scalar::<_, String>(
        "SELECT id FROM calls WHERE conversation_id = $1 AND ended_at IS NULL",
    )
    .bind(conversation_id.to_string())
    .fetch_optional(&mut *conn)
    .await?
    .map(parse_id)
    .transpose()
}

/// The caller's device in a call of `workspace_id`: `(participant, call, device)`.
async fn current_device(
    conn: &mut AnyConnection,
    user_id: Id,
    workspace_id: Id,
) -> Result<Option<(Id, Id, String)>, ChatError> {
    let row = sqlx::query(
        "SELECT p.id, p.call_id, p.device_id FROM call_participants p JOIN calls c ON c.id = p.call_id \
         WHERE p.user_id = $1 AND p.left_at IS NULL AND c.workspace_id = $2",
    )
    .bind(user_id.to_string())
    .bind(workspace_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    row.map(|row| {
        Ok((
            parse_id(row.get("id"))?,
            parse_id(row.get("call_id"))?,
            row.get::<String, _>("device_id"),
        ))
    })
    .transpose()
}

/// The device is the caller's, in the call, and has not left.
pub(super) async fn own_open_device(
    conn: &mut AnyConnection,
    call_id: Id,
    participant_id: Id,
    user_id: Id,
) -> Result<bool, ChatError> {
    let found: Option<String> = sqlx::query_scalar(
        "SELECT id FROM call_participants WHERE id = $1 AND call_id = $2 AND user_id = $3 AND left_at IS NULL",
    )
    .bind(participant_id.to_string())
    .bind(call_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    Ok(found.is_some())
}

/// A device of the caller in this call, also one that left.
async fn own_device(
    conn: &mut AnyConnection,
    call_id: Id,
    participant_id: Id,
    user_id: Id,
) -> Result<bool, ChatError> {
    let found: Option<String> = sqlx::query_scalar(
        "SELECT id FROM call_participants WHERE id = $1 AND call_id = $2 AND user_id = $3",
    )
    .bind(participant_id.to_string())
    .bind(call_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    Ok(found.is_some())
}

/// A call of the workspace whose conversation the caller can read.
pub(super) async fn load_call(
    conn: &mut AnyConnection,
    workspace_id: Id,
    call_id: Id,
) -> Result<CallRow, ChatError> {
    let call = call_row(conn, call_id).await?;
    if call.workspace_id != workspace_id {
        return Err(ChatError::NotFound);
    }
    Ok(call)
}

async fn call_row(conn: &mut AnyConnection, call_id: Id) -> Result<CallRow, ChatError> {
    let row = sqlx::query(
        "SELECT id, workspace_id, conversation_id, started_by, ended_at FROM calls WHERE id = $1",
    )
    .bind(call_id.to_string())
    .fetch_optional(&mut *conn)
    .await?
    .ok_or(ChatError::NotFound)?;
    Ok(CallRow {
        id: parse_id(row.get("id"))?,
        workspace_id: parse_id(row.get("workspace_id"))?,
        conversation_id: parse_id(row.get("conversation_id"))?,
        started_by: parse_id(row.get("started_by"))?,
        ended_at: row.get("ended_at"),
    })
}

pub(super) async fn call_record(
    conn: &mut AnyConnection,
    call_id: Id,
) -> Result<CallRecord, ChatError> {
    let row = sqlx::query(
        "SELECT id, conversation_id, started_by, started_at, route, sfu_epoch FROM calls WHERE id = $1",
    )
    .bind(call_id.to_string())
    .fetch_optional(&mut *conn)
    .await?
    .ok_or(ChatError::NotFound)?;
    let participants = sqlx::query(
        "SELECT id, user_id, joined_at, muted, deafened, camera, screen FROM call_participants \
         WHERE call_id = $1 AND left_at IS NULL ORDER BY joined_at, id",
    )
    .bind(call_id.to_string())
    .fetch_all(&mut *conn)
    .await?
    .iter()
    .map(|row| {
        Ok(CallParticipantRecord {
            id: parse_id(row.get("id"))?,
            user_id: parse_id(row.get("user_id"))?,
            joined_at: row.get("joined_at"),
            muted: row.get::<i64, _>("muted") == 1,
            deafened: row.get::<i64, _>("deafened") == 1,
            camera: row.get::<i64, _>("camera") == 1,
            screen: row.get::<i64, _>("screen") == 1,
        })
    })
    .collect::<Result<Vec<_>, ChatError>>()?;
    let invites =
        sqlx::query("SELECT user_id, state FROM call_invites WHERE call_id = $1 ORDER BY user_id")
            .bind(call_id.to_string())
            .fetch_all(&mut *conn)
            .await?
            .iter()
            .map(|row| {
                Ok(CallInviteRecord {
                    user_id: parse_id(row.get("user_id"))?,
                    state: row.get("state"),
                })
            })
            .collect::<Result<Vec<_>, ChatError>>()?;
    Ok(CallRecord {
        id: parse_id(row.get("id"))?,
        conversation_id: parse_id(row.get("conversation_id"))?,
        started_by: parse_id(row.get("started_by"))?,
        started_at: row.get("started_at"),
        route: row.get("route"),
        sfu_epoch: row.get("sfu_epoch"),
        participants,
        invites,
    })
}

impl ChatRepository {
    /// The caller declines a call that rings for it. A 1:1 call then ends as missed; a group DM call goes on while
    /// someone else can still answer.
    pub async fn decline_call(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        now: TimestampMillis,
    ) -> Result<Written<CallSignals>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        let call = load_call(&mut tx, workspace_id, call_id).await?;
        load_access(&mut tx, workspace_id, actor_id, call.conversation_id).await?;
        let mut events = Events::default();
        let mut signals = CallSignals::default();
        let declined = sqlx::query(
            "UPDATE call_invites SET state = 'declined' WHERE call_id = $1 AND user_id = $2 AND state = 'ringing'",
        )
        .bind(call.id.to_string())
        .bind(actor_id.to_string())
        .execute(&mut *tx)
        .await?
        .rows_affected();
        if declined > 0 {
            signals.ring_stop.push((actor_id, call.id));
            settle_call(&mut tx, call.id, now, &mut events, &mut signals).await?;
        }
        finish(tx, events, signals).await
    }

    /// Open calls that the sweeper must look at: a ring that timed out, a device with no heartbeat, or nobody in
    /// the call. `(workspace, call)`.
    pub async fn calls_to_sweep(&self, now: TimestampMillis) -> Result<Vec<(Id, Id)>, ChatError> {
        let rows = sqlx::query(sqlx::AssertSqlSafe(format!(
            "SELECT c.workspace_id, c.id FROM calls c WHERE c.ended_at IS NULL AND (c.ring_until < $1 \
             OR EXISTS (SELECT 1 FROM call_participants p WHERE p.call_id = c.id AND p.left_at IS NULL \
             AND (p.last_seen_at < $2 OR {NOT_A_MEMBER})) \
             OR NOT EXISTS (SELECT 1 FROM call_participants p WHERE p.call_id = c.id AND p.left_at IS NULL))",
        )))
        .bind(now.as_millis())
        .bind(now.as_millis() - STALE_MILLIS)
        .fetch_all(self.database.pool())
        .await?;
        rows.iter()
            .map(|row| Ok((parse_id(row.get("workspace_id"))?, parse_id(row.get("id"))?)))
            .collect()
    }

    /// Ends the rings of a call that timed out and drops the devices with no heartbeat; the call ends when that
    /// leaves nobody who can talk.
    pub async fn sweep_call(
        &self,
        call_id: Id,
        now: TimestampMillis,
    ) -> Result<Written<CallSignals>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        let call = call_row(&mut tx, call_id).await?;
        let mut events = Events::default();
        let mut signals = CallSignals::default();
        if call.ended_at.is_none() {
            let id = call.id.to_string();
            let timed_out: Vec<String> = sqlx::query_scalar(
                "SELECT i.user_id FROM call_invites i JOIN calls c ON c.id = i.call_id \
                 WHERE i.call_id = $1 AND i.state = 'ringing' AND c.ring_until < $2",
            )
            .bind(&id)
            .bind(now.as_millis())
            .fetch_all(&mut *tx)
            .await?;
            if !timed_out.is_empty() {
                sqlx::query("UPDATE call_invites SET state = 'missed' WHERE call_id = $1 AND state = 'ringing'")
                    .bind(&id)
                    .execute(&mut *tx)
                    .await?;
                for user_id in timed_out {
                    signals.ring_stop.push((parse_id(user_id)?, call.id));
                }
            }
            sqlx::query("UPDATE calls SET ring_until = NULL WHERE id = $1 AND ring_until < $2")
                .bind(&id)
                .bind(now.as_millis())
                .execute(&mut *tx)
                .await?;
            // No heartbeat for a while, or no longer a member of the workspace or the conversation.
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "UPDATE call_participants SET left_at = $1 WHERE call_id = $2 AND left_at IS NULL \
                 AND (last_seen_at < $3 OR EXISTS (SELECT 1 FROM calls c WHERE c.id = call_participants.call_id \
                 AND {NOT_A_MEMBER_OF_ROW}))",
            )))
            .bind(now.as_millis())
            .bind(&id)
            .bind(now.as_millis() - STALE_MILLIS)
            .execute(&mut *tx)
            .await?;
            settle_call(&mut tx, call.id, now, &mut events, &mut signals).await?;
        }
        finish(tx, events, signals).await
    }
}

/// A member left or was removed from a conversation: its device leaves the conversation's call.
pub(super) async fn drop_member(
    conn: &mut AnyConnection,
    conversation_id: Id,
    user_id: Id,
    now: TimestampMillis,
    events: &mut Events,
) -> Result<(), ChatError> {
    let row = sqlx::query(
        "SELECT p.id, p.call_id FROM call_participants p JOIN calls c ON c.id = p.call_id \
         WHERE c.conversation_id = $1 AND p.user_id = $2 AND p.left_at IS NULL",
    )
    .bind(conversation_id.to_string())
    .bind(user_id.to_string())
    .fetch_optional(&mut *conn)
    .await?;
    if let Some(row) = row {
        // Only DMs ring, and nobody leaves a DM: there are no rings to stop.
        let mut signals = CallSignals::default();
        leave_device(
            conn,
            parse_id(row.get("call_id"))?,
            parse_id(row.get("id"))?,
            now,
            true,
            events,
            &mut signals,
        )
        .await?;
    }
    Ok(())
}

/// A participant `p` of call `c` who left the workspace or the conversation.
const NOT_A_MEMBER: &str = "(NOT EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = c.workspace_id \
     AND w.user_id = p.user_id) OR NOT EXISTS (SELECT 1 FROM chat_members m \
     WHERE m.conversation_id = c.conversation_id AND m.user_id = p.user_id))";
/// The same for the `call_participants` row being updated.
const NOT_A_MEMBER_OF_ROW: &str = "(NOT EXISTS (SELECT 1 FROM memberships w WHERE w.workspace_id = c.workspace_id \
     AND w.user_id = call_participants.user_id) OR NOT EXISTS (SELECT 1 FROM chat_members m \
     WHERE m.conversation_id = c.conversation_id AND m.user_id = call_participants.user_id))";

/// Signals are kept this long, for a device that missed one on its socket.
pub const SIGNAL_KEEP_MILLIS: i64 = 60_000;
/// A longer payload goes out on the socket without it; the device reads it.
pub const INLINE_SIGNAL_BYTES: usize = 6000;
const MAX_SIGNAL_BYTES: usize = 65_536;

/// A WebRTC signal for one device: a session description or an ICE candidate, as JSON.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallSignalRecord {
    /// UUIDv7: read the ones after the last one a device has.
    #[schema(value_type = String)]
    pub id: Id,
    /// The participant that sent it, or `sfu` for Orbit's SFU.
    pub from: String,
    /// `description` or `candidate`.
    pub kind: String,
    /// Null on the live socket when it is longer than 6000 bytes: read it with `GET …/signals`.
    #[schema(required = true)]
    pub payload: Option<String>,
}

/// A stored signal and the user whose device it is for.
#[derive(Clone, Debug)]
pub struct SentSignal {
    pub to_user: Id,
    pub to_participant: Id,
    pub signal: CallSignalRecord,
}

impl ChatRepository {
    /// Stores a signal from the caller's device to another device of the same call.
    #[allow(clippy::too_many_arguments)]
    pub async fn send_call_signal(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        from: Id,
        to: Id,
        kind: &str,
        payload: &str,
        now: TimestampMillis,
    ) -> Result<SentSignal, ChatError> {
        if kind != "description" && kind != "candidate" {
            return Err(ChatError::Invalid { field: "kind" });
        }
        if payload.len() > MAX_SIGNAL_BYTES {
            return Err(ChatError::Invalid { field: "payload" });
        }
        let mut tx = self.database.immediate_transaction().await?;
        load_actor(&mut tx, workspace_id, actor_id).await?;
        load_call(&mut tx, workspace_id, call_id).await?;
        if !own_open_device(&mut tx, call_id, from, actor_id).await? {
            return Err(ChatError::NotFound);
        }
        let to_user: Option<String> = sqlx::query_scalar(
            "SELECT user_id FROM call_participants WHERE id = $1 AND call_id = $2 AND left_at IS NULL",
        )
        .bind(to.to_string())
        .bind(call_id.to_string())
        .fetch_optional(&mut *tx)
        .await?;
        let to_user = parse_id(to_user.ok_or(ChatError::NotFound)?)?;
        let id = Id::new_v7();
        sqlx::query(
            "INSERT INTO call_signals (id, call_id, from_participant, to_participant, kind, payload, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6, $7)",
        )
        .bind(id.to_string())
        .bind(call_id.to_string())
        .bind(from.to_string())
        .bind(to.to_string())
        .bind(kind)
        .bind(payload)
        .bind(now.as_millis())
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        Ok(SentSignal {
            to_user,
            to_participant: to,
            signal: CallSignalRecord {
                id,
                from: from.to_string(),
                kind: kind.to_owned(),
                payload: Some(payload.to_owned()),
            },
        })
    }

    /// The signals for the caller's device, after `after`, oldest first.
    pub async fn call_signals(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
        after: Option<Id>,
    ) -> Result<Vec<CallSignalRecord>, ChatError> {
        let mut conn = self.database.pool().acquire().await?;
        load_actor(&mut conn, workspace_id, actor_id).await?;
        load_call(&mut conn, workspace_id, call_id).await?;
        let owner: Option<String> = sqlx::query_scalar(
            "SELECT user_id FROM call_participants WHERE id = $1 AND call_id = $2",
        )
        .bind(participant_id.to_string())
        .bind(call_id.to_string())
        .fetch_optional(&mut *conn)
        .await?;
        if owner.as_deref() != Some(actor_id.to_string().as_str()) {
            return Err(ChatError::NotFound);
        }
        // The SFU's messages are read with the devices' signals, in one order (both ids are UUIDv7).
        let rows = sqlx::query(
            "SELECT id, from_participant, kind, payload FROM call_signals \
             WHERE to_participant = $1 AND id > $2 \
             UNION ALL SELECT id, 'sfu' AS from_participant, kind, payload FROM call_sfu_signals \
             WHERE participant_id = $1 AND direction = 'out' AND id > $2 ORDER BY id",
        )
        .bind(participant_id.to_string())
        .bind(after.map_or_else(String::new, |id| id.to_string()))
        .fetch_all(&mut *conn)
        .await?;
        rows.iter()
            .map(|row| {
                Ok(CallSignalRecord {
                    id: parse_id(row.get("id"))?,
                    from: row.get("from_participant"),
                    kind: row.get("kind"),
                    payload: Some(row.get("payload")),
                })
            })
            .collect()
    }

    /// Deletes the signals older than a minute.
    pub async fn delete_old_call_signals(&self, now: TimestampMillis) -> Result<(), ChatError> {
        for table in ["call_signals", "call_sfu_signals"] {
            sqlx::query(sqlx::AssertSqlSafe(format!(
                "DELETE FROM {table} WHERE created_at < $1"
            )))
            .bind(now.as_millis() - SIGNAL_KEEP_MILLIS)
            .execute(self.database.pool())
            .await?;
        }
        Ok(())
    }

    /// The SFU node of a call, for a signal from the caller's device `participant_id` to the SFU. `NotFound` unless
    /// the device is the caller's and in the call, and the call runs on an SFU.
    pub async fn sfu_node(
        &self,
        workspace_id: Id,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
    ) -> Result<(String, i64), ChatError> {
        let mut conn = self.database.pool().acquire().await?;
        load_actor(&mut conn, workspace_id, actor_id).await?;
        load_call(&mut conn, workspace_id, call_id).await?;
        if !own_open_device(&mut conn, call_id, participant_id, actor_id).await? {
            return Err(ChatError::NotFound);
        }
        let row = sqlx::query("SELECT route, sfu_node, sfu_epoch FROM calls WHERE id = $1")
            .bind(call_id.to_string())
            .fetch_one(&mut *conn)
            .await?;
        match (
            row.get::<String, _>("route").as_str(),
            row.get::<Option<String>, _>("sfu_node"),
        ) {
            ("sfu", Some(node)) => Ok((node, row.get("sfu_epoch"))),
            _ => Err(ChatError::Conflict("This call does not run on the SFU.")),
        }
    }

    /// Keeps a signal between a device and the SFU: `in` for the SFU's server to read, `out` for the device.
    pub async fn store_sfu_signal(
        &self,
        call_id: Id,
        participant_id: Id,
        direction: &str,
        kind: &str,
        payload: &str,
        now: TimestampMillis,
    ) -> Result<Id, ChatError> {
        if payload.len() > crate::calls::sfu::MAX_SFU_SIGNAL_BYTES {
            return Err(ChatError::Invalid { field: "payload" });
        }
        let id = Id::new_v7();
        sqlx::query(
            "INSERT INTO call_sfu_signals (id, call_id, participant_id, direction, kind, payload, created_at) \
             VALUES ($1, $2, $3, $4, $5, $6, $7)",
        )
        .bind(id.to_string())
        .bind(call_id.to_string())
        .bind(participant_id.to_string())
        .bind(direction)
        .bind(kind)
        .bind(payload)
        .bind(now.as_millis())
        .execute(self.database.pool())
        .await?;
        Ok(id)
    }

    /// The user of a device, for an SFU message to it.
    pub async fn participant_user(&self, participant_id: Id) -> Result<Option<Id>, ChatError> {
        sqlx::query_scalar::<_, String>("SELECT user_id FROM call_participants WHERE id = $1")
            .bind(participant_id.to_string())
            .fetch_optional(self.database.pool())
            .await?
            .map(parse_id)
            .transpose()
    }

    /// The signals other servers kept for the SFU of `node`, taken (deleted) as they are read, oldest first: none is
    /// skipped, whatever the order they were written in. `(call, participant, kind, payload)`.
    pub async fn take_sfu_inbox(
        &self,
        node: &str,
    ) -> Result<Vec<(Id, Id, String, String)>, ChatError> {
        let rows = sqlx::query(
            "DELETE FROM call_sfu_signals WHERE direction = 'in' AND call_id IN \
             (SELECT id FROM calls WHERE sfu_node = $1 AND ended_at IS NULL) \
             RETURNING id, call_id, participant_id, kind, payload",
        )
        .bind(node)
        .fetch_all(self.database.pool())
        .await?;
        let mut signals = rows
            .iter()
            .map(|row| {
                Ok((
                    row.get::<String, _>("id"),
                    parse_id(row.get("call_id"))?,
                    parse_id(row.get("participant_id"))?,
                    row.get::<String, _>("kind"),
                    row.get::<String, _>("payload"),
                ))
            })
            .collect::<Result<Vec<_>, ChatError>>()?;
        signals.sort_by(|a, b| a.0.cmp(&b.0));
        Ok(signals
            .into_iter()
            .map(|(_, call, participant, kind, payload)| (call, participant, kind, payload))
            .collect())
    }

    /// The open devices of every open call on the SFU of `node`.
    pub async fn sfu_open_devices(
        &self,
        node: &str,
    ) -> Result<std::collections::HashMap<Id, std::collections::HashSet<Id>>, ChatError> {
        let rows = sqlx::query(
            "SELECT c.id AS call_id, p.id AS participant_id FROM calls c \
             LEFT JOIN call_participants p ON p.call_id = c.id AND p.left_at IS NULL \
             WHERE c.sfu_node = $1 AND c.ended_at IS NULL",
        )
        .bind(node)
        .fetch_all(self.database.pool())
        .await?;
        let mut open: std::collections::HashMap<Id, std::collections::HashSet<Id>> =
            std::collections::HashMap::new();
        for row in rows {
            let devices = open.entry(parse_id(row.get("call_id"))?).or_default();
            if let Some(participant) = row.get::<Option<String>, _>("participant_id") {
                devices.insert(parse_id(participant)?);
            }
        }
        Ok(open)
    }

    /// Open calls on the SFU of another server: `(workspace, call, node)`.
    pub async fn sfu_calls_elsewhere(
        &self,
        node: &str,
    ) -> Result<Vec<(Id, Id, String)>, ChatError> {
        sqlx::query(
            "SELECT workspace_id, id, sfu_node FROM calls WHERE ended_at IS NULL AND route = 'sfu' \
             AND sfu_node IS NOT NULL AND sfu_node <> $1",
        )
        .bind(node)
        .fetch_all(self.database.pool())
        .await?
        .iter()
        .map(|row| {
            Ok((
                parse_id(row.get("workspace_id"))?,
                parse_id(row.get("id"))?,
                row.get("sfu_node"),
            ))
        })
        .collect()
    }

    /// Moves a call from the stopped SFU of `from` to the one of `to`: the devices reconnect on the new epoch.
    /// Nothing happens when another server took it first.
    pub async fn move_sfu_call(
        &self,
        call_id: Id,
        from: &str,
        to: &str,
    ) -> Result<Written<()>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        let moved = sqlx::query(
            "UPDATE calls SET sfu_node = $1, sfu_epoch = sfu_epoch + 1 \
             WHERE id = $2 AND sfu_node = $3 AND ended_at IS NULL",
        )
        .bind(to)
        .bind(call_id.to_string())
        .bind(from)
        .execute(&mut *tx)
        .await?
        .rows_affected();
        let mut events = Events::default();
        if moved > 0 {
            let call = call_record(&mut tx, call_id).await?;
            events.conversation(call.conversation_id, ChatEvent::CallUpdated { call });
        }
        finish(tx, events, ()).await
    }
}

impl ChatRepository {
    /// The caller's device in a call of another workspace: `(workspace, call, participant)`.
    pub async fn device_in_other_workspace(
        &self,
        workspace_id: Id,
        actor_id: Id,
    ) -> Result<Option<(Id, Id, Id)>, ChatError> {
        let row = sqlx::query(
            "SELECT c.workspace_id, p.call_id, p.id FROM call_participants p JOIN calls c ON c.id = p.call_id \
             WHERE p.user_id = $1 AND p.left_at IS NULL AND c.workspace_id <> $2",
        )
        .bind(actor_id.to_string())
        .bind(workspace_id.to_string())
        .fetch_optional(self.database.pool())
        .await?;
        row.map(|row| {
            Ok((
                parse_id(row.get("workspace_id"))?,
                parse_id(row.get("call_id"))?,
                parse_id(row.get("id"))?,
            ))
        })
        .transpose()
    }

    /// The caller's own device leaves its call, without a membership check: the caller may have left that
    /// workspace. Its events belong to the call's workspace.
    pub async fn drop_own_device(
        &self,
        actor_id: Id,
        call_id: Id,
        participant_id: Id,
        now: TimestampMillis,
    ) -> Result<Written<CallSignals>, ChatError> {
        let mut tx = self.database.immediate_transaction().await?;
        let mut events = Events::default();
        let mut signals = CallSignals::default();
        if own_open_device(&mut tx, call_id, participant_id, actor_id).await? {
            leave_device(
                &mut tx,
                call_id,
                participant_id,
                now,
                true,
                &mut events,
                &mut signals,
            )
            .await?;
            signals.replaced.push((actor_id, call_id, participant_id));
        }
        finish(tx, events, signals).await
    }
}
