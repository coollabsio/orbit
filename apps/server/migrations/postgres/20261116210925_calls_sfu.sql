-- Postgres: the same change as apps/server/migrations/20261116210925_calls_sfu.sql
-- Calls through Orbit's SFU (docs/superpowers/specs/2026-11-16-calls-sfu-design.md).
-- The server whose SFU carries the call (the cluster server id), and a number that grows each time the call moves
-- to another SFU: devices reconnect when it changes.
ALTER TABLE calls ADD COLUMN sfu_node TEXT;
ALTER TABLE calls ADD COLUMN sfu_epoch BIGINT NOT NULL DEFAULT 0;

ALTER TABLE instance_settings ADD COLUMN calls_route TEXT NOT NULL DEFAULT 'p2p';
ALTER TABLE instance_settings ADD COLUMN calls_max_people BIGINT NOT NULL DEFAULT 25;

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
CREATE INDEX calls_open_sfu_node ON calls (sfu_node) WHERE ended_at IS NULL;
