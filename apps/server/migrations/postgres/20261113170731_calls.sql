-- Postgres: the same change as apps/server/migrations/20261113170731_calls.sql
-- Voice and video calls (docs/superpowers/specs/2026-11-13-calls-design.md). The database holds the call state, so
-- any server of a cluster can answer; media goes between the devices (P2P) or through TURN.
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
    missed BIGINT NOT NULL DEFAULT 0 CHECK (missed IN (0, 1))
);
-- One open call in a conversation.
CREATE UNIQUE INDEX calls_open_conversation ON calls (conversation_id) WHERE ended_at IS NULL;
CREATE INDEX calls_open_workspace ON calls (workspace_id) WHERE ended_at IS NULL;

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

-- The chat row of a call: "started a call", then "Call · 12 min" or "Missed call". `kind` stays 'message' (its
-- CHECK cannot change in SQLite without a table rebuild); clients show a row with a call as a call row.
ALTER TABLE chat_messages ADD COLUMN call_id TEXT REFERENCES calls(id) ON DELETE SET NULL;

ALTER TABLE instance_settings ADD COLUMN calls_enabled BIGINT NOT NULL DEFAULT 1;
ALTER TABLE instance_settings ADD COLUMN calls_p2p_limit BIGINT NOT NULL DEFAULT 4;
ALTER TABLE instance_settings ADD COLUMN calls_turn_mode TEXT NOT NULL DEFAULT 'builtin';
-- External TURN: URLs separated by commas, and the shared secret (encrypted under the app key).
ALTER TABLE instance_settings ADD COLUMN calls_turn_urls TEXT;
ALTER TABLE instance_settings ADD COLUMN calls_turn_secret BYTEA;
ALTER TABLE instance_settings ADD COLUMN calls_camera_max_kbps BIGINT NOT NULL DEFAULT 2500;
ALTER TABLE instance_settings ADD COLUMN calls_screen_max_height BIGINT NOT NULL DEFAULT 1440;
ALTER TABLE instance_settings ADD COLUMN calls_screen_max_fps BIGINT NOT NULL DEFAULT 30;
