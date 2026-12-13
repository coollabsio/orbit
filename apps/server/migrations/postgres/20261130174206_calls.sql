-- Postgres: the same change as apps/server/migrations/20261130174206_calls.sql
-- Voice and video calls. The database holds the call state, so any server of a cluster can answer; media goes
-- between the devices (P2P), through TURN, or through the SFU of one server (the Relay).
CREATE TABLE calls (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    conversation_id TEXT NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    started_by TEXT NOT NULL REFERENCES users(id),
    started_at BIGINT NOT NULL,
    ended_at BIGINT,
    route TEXT NOT NULL DEFAULT 'p2p' CHECK (route IN ('p2p', 'sfu')),
    -- A DM call rings its other members until then.
    ring_until BIGINT,
    -- True when nobody but the caller ever joined a call that rang.
    missed BIGINT NOT NULL DEFAULT 0 CHECK (missed IN (0, 1)),
    -- The server whose SFU carries the call (the cluster server id), and a number that grows each time the call moves
    -- to another SFU: devices reconnect when it changes.
    sfu_node TEXT,
    sfu_epoch BIGINT NOT NULL DEFAULT 0
);
-- One open call in a conversation.
CREATE UNIQUE INDEX calls_open_conversation ON calls (conversation_id) WHERE ended_at IS NULL;
CREATE INDEX calls_open_workspace ON calls (workspace_id) WHERE ended_at IS NULL;
CREATE INDEX calls_open_sfu_node ON calls (sfu_node) WHERE ended_at IS NULL;

-- One row for each time a device joins; `left_at` is set when it leaves, drops out or is replaced.
CREATE TABLE call_participants (
    id TEXT PRIMARY KEY,
    call_id TEXT NOT NULL REFERENCES calls(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id),
    -- Made by the client: one browser tab or one app.
    device_id TEXT NOT NULL CHECK (length(device_id) BETWEEN 1 AND 64),
    joined_at BIGINT NOT NULL,
    left_at BIGINT,
    last_seen_at BIGINT NOT NULL,
    muted BIGINT NOT NULL DEFAULT 0 CHECK (muted IN (0, 1)),
    deafened BIGINT NOT NULL DEFAULT 0 CHECK (deafened IN (0, 1)),
    camera BIGINT NOT NULL DEFAULT 0 CHECK (camera IN (0, 1)),
    screen BIGINT NOT NULL DEFAULT 0 CHECK (screen IN (0, 1))
);
-- A user is in one call at a time, on one device.
CREATE UNIQUE INDEX call_participants_open_user ON call_participants (user_id) WHERE left_at IS NULL;
CREATE INDEX call_participants_call ON call_participants (call_id, joined_at);

-- Who a DM call rings, and what each of them did.
CREATE TABLE call_invites (
    call_id TEXT NOT NULL REFERENCES calls(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id),
    state TEXT NOT NULL CHECK (state IN ('ringing', 'declined', 'missed', 'joined')),
    -- Where the ring went: the user's iPhones (VoIP push) and browsers (Web Push). Its end goes only there, because a
    -- phone shows a call for every VoIP push, and a browser a notification for every push.
    voip_rang BIGINT NOT NULL DEFAULT 0 CHECK (voip_rang IN (0, 1)),
    web_rang BIGINT NOT NULL DEFAULT 0 CHECK (web_rang IN (0, 1)),
    PRIMARY KEY (call_id, user_id)
);

-- WebRTC signals between two devices of a call. Kept for a minute, so a device that missed the live signal (a long
-- one, a reconnect, a lost cluster message) can read it.
CREATE TABLE call_signals (
    -- UUIDv7: a device reads the ones after the last it has.
    id TEXT PRIMARY KEY,
    call_id TEXT NOT NULL REFERENCES calls(id) ON DELETE CASCADE,
    from_participant TEXT NOT NULL REFERENCES call_participants(id) ON DELETE CASCADE,
    to_participant TEXT NOT NULL REFERENCES call_participants(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('description', 'candidate')),
    payload TEXT NOT NULL CHECK (length(payload) <= 65536),
    created_at BIGINT NOT NULL
);
CREATE INDEX call_signals_to ON call_signals (to_participant, id);
CREATE INDEX call_signals_created ON call_signals (created_at);

-- Signals between a device and the SFU. `in`: from the device, kept for the SFU's server to read when another server
-- took the request. `out`: from the SFU, read by the device like a `call_signals` row (from `sfu`).
CREATE TABLE call_sfu_signals (
    id TEXT PRIMARY KEY,
    call_id TEXT NOT NULL REFERENCES calls(id) ON DELETE CASCADE,
    participant_id TEXT NOT NULL REFERENCES call_participants(id) ON DELETE CASCADE,
    direction TEXT NOT NULL CHECK (direction IN ('in', 'out')),
    kind TEXT NOT NULL CHECK (kind IN ('description', 'candidate')),
    -- The SFU's offers grow with the people in the call.
    payload TEXT NOT NULL CHECK (length(payload) <= 524288),
    created_at BIGINT NOT NULL
);
CREATE INDEX call_sfu_signals_read ON call_sfu_signals (participant_id, direction, id);
CREATE INDEX call_sfu_signals_call ON call_sfu_signals (call_id, direction, id);
CREATE INDEX call_sfu_signals_created ON call_sfu_signals (created_at);

-- The chat row of a call: "started a call", then "Call · 12 min" or "Missed call". `kind` stays 'message' (its
-- CHECK cannot change in SQLite without a table rebuild); clients show a row with a call as a call row.
ALTER TABLE chat_messages ADD COLUMN call_id TEXT REFERENCES calls(id) ON DELETE SET NULL;

-- iPhones that ring for calls through Apple's VoIP push (PushKit). A VoIP token is not the alert token of
-- apns_devices, and a phone registers it without the notification permission, so it has its own table with the same
-- rules: a row belongs to the session that registered it, and a token moves to whoever registers it last.
CREATE TABLE apns_voip_devices (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    token TEXT NOT NULL UNIQUE CHECK (length(token) BETWEEN 16 AND 200),
    environment TEXT NOT NULL CHECK (environment IN ('production', 'sandbox')),
    label TEXT NOT NULL CHECK (length(label) <= 120),
    created_at BIGINT NOT NULL
);
CREATE INDEX apns_voip_devices_user ON apns_voip_devices (user_id);
CREATE INDEX apns_voip_devices_session ON apns_voip_devices (session_id);

-- Android phones whose app build rings for calls (the system call screen, through Core-Telecom). Older builds get
-- alert pushes only: a call push would show them nothing.
ALTER TABLE fcm_devices ADD COLUMN rings BIGINT NOT NULL DEFAULT 0 CHECK (rings IN (0, 1));

-- Calls ring the user's browsers and phones when Orbit is not open (on by default).
ALTER TABLE notification_prefs ADD COLUMN calls BIGINT NOT NULL DEFAULT 1;

-- Calls are off until the root user turns them on in Admin → Calls (as Mail).
ALTER TABLE instance_settings ADD COLUMN calls_enabled BIGINT NOT NULL DEFAULT 0;
ALTER TABLE instance_settings ADD COLUMN calls_route TEXT NOT NULL DEFAULT 'p2p';
ALTER TABLE instance_settings ADD COLUMN calls_p2p_limit BIGINT NOT NULL DEFAULT 4;
ALTER TABLE instance_settings ADD COLUMN calls_max_people BIGINT NOT NULL DEFAULT 25;
ALTER TABLE instance_settings ADD COLUMN calls_turn_mode TEXT NOT NULL DEFAULT 'builtin';
-- External TURN: URLs separated by commas, and the shared secret (encrypted under the app key).
ALTER TABLE instance_settings ADD COLUMN calls_turn_urls TEXT;
ALTER TABLE instance_settings ADD COLUMN calls_turn_secret BYTEA;
ALTER TABLE instance_settings ADD COLUMN calls_camera_max_kbps BIGINT NOT NULL DEFAULT 2500;
ALTER TABLE instance_settings ADD COLUMN calls_screen_max_height BIGINT NOT NULL DEFAULT 1440;
ALTER TABLE instance_settings ADD COLUMN calls_screen_max_fps BIGINT NOT NULL DEFAULT 30;
