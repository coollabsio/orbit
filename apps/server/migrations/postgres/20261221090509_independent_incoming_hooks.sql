-- Postgres: the same change as apps/server/migrations/20261221090509_independent_incoming_hooks.sql
-- An endpoint can deliver directly to tasks without a chat identity.
CREATE TABLE integration_endpoints (
    id TEXT PRIMARY KEY,
    chat_id TEXT UNIQUE REFERENCES chat_webhooks(id) ON DELETE CASCADE,
    service_account_id TEXT NOT NULL REFERENCES service_accounts(id) ON DELETE CASCADE,
    created_by TEXT NOT NULL REFERENCES users(id),
    created_at BIGINT NOT NULL,
    last_used_at BIGINT,
    revoked_at BIGINT,
    signing_key BYTEA NOT NULL,
    settings TEXT NOT NULL,
    enabled BIGINT NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
    sample TEXT,
    CHECK(chat_id IS NULL OR chat_id=id)
);
INSERT INTO integration_endpoints
SELECT i.id,i.id,i.service_account_id,w.created_by,w.created_at,w.last_used_at,w.revoked_at,i.signing_key,i.settings,i.enabled,i.sample
FROM app_incoming i JOIN chat_webhooks w ON w.id=i.id;
CREATE TABLE integration_alerts (
    id TEXT PRIMARY KEY,
    hook_id TEXT NOT NULL REFERENCES integration_endpoints(id) ON DELETE CASCADE,
    external_id TEXT NOT NULL,
    message_id TEXT UNIQUE REFERENCES chat_messages(id) ON DELETE SET NULL,
    task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL,
    title TEXT NOT NULL,
    source_url TEXT NOT NULL,
    state TEXT NOT NULL,
    decided_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at BIGINT NOT NULL,
    occurrences BIGINT NOT NULL DEFAULT 1,
    last_received_at BIGINT,
    description TEXT NOT NULL DEFAULT '',
    UNIQUE(hook_id, external_id)
);
CREATE TABLE integration_receipts (
    hook_id TEXT NOT NULL REFERENCES integration_endpoints(id) ON DELETE CASCADE,
    delivery_id TEXT NOT NULL,
    received_at BIGINT NOT NULL,
    PRIMARY KEY (hook_id,delivery_id)
);
INSERT INTO integration_alerts SELECT a.*, '' FROM app_alerts a;
INSERT INTO integration_receipts SELECT * FROM app_receipts;
DROP TABLE app_receipts;
DROP TABLE app_alerts;
DROP TABLE app_incoming;
ALTER TABLE integration_endpoints RENAME TO app_incoming;
ALTER TABLE integration_alerts RENAME TO app_alerts;
ALTER TABLE integration_receipts RENAME TO app_receipts;
CREATE INDEX app_incoming_account ON app_incoming(service_account_id);
CREATE INDEX app_alerts_activity ON app_alerts(hook_id,created_at);

CREATE VIEW app_sources AS
SELECT i.id,a.workspace_id,w.conversation_id,i.created_by,a.name,i.created_at,i.last_used_at,i.revoked_at
FROM app_incoming i JOIN service_accounts a ON i.service_account_id=a.id
LEFT JOIN chat_webhooks w ON i.chat_id=w.id
WHERE i.chat_id IS NULL OR (w.workspace_id=a.workspace_id AND w.revoked_at IS NULL);
