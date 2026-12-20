-- Postgres: the same change as apps/server/migrations/20261218095842_apns_devices_relay.sql
-- The app now registers with the push relay, which holds the APNs key. A row keeps the relay's sealed blob
-- and its device key in place of the raw token. The old rows hold raw tokens that the relay cannot use, and the
-- app registers again on each start, so they go.
DROP TABLE apns_devices;
CREATE TABLE apns_devices (
    id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    -- The relay's HMAC of the token: one row per phone, it moves to whoever registers it last.
    device_key TEXT NOT NULL UNIQUE CHECK (length(device_key) = 64),
    -- The sealed token; only the relay can open it.
    device TEXT NOT NULL CHECK (length(device) <= 2048),
    -- What the user sees in the list of devices, e.g. "iPhone · iOS 26.1".
    label TEXT NOT NULL CHECK (length(label) <= 120),
    created_at BIGINT NOT NULL
);
CREATE INDEX apns_devices_user ON apns_devices (user_id);
-- For the cascade when a session is deleted.
CREATE INDEX apns_devices_session ON apns_devices (session_id);
