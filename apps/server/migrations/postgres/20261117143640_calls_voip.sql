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

-- Calls ring the user's browsers and iPhones when Orbit is not open (on by default).
ALTER TABLE notification_prefs ADD COLUMN calls BIGINT NOT NULL DEFAULT 1;

-- Where a ring went: the user's iPhones (VoIP push) and browsers (Web Push). Its end goes only there, because a phone
-- shows a call for every VoIP push, and a browser a notification for every push.
ALTER TABLE call_invites ADD COLUMN voip_rang BIGINT NOT NULL DEFAULT 0 CHECK (voip_rang IN (0, 1));
ALTER TABLE call_invites ADD COLUMN web_rang BIGINT NOT NULL DEFAULT 0 CHECK (web_rang IN (0, 1));
