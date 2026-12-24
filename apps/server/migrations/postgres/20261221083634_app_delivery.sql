-- Postgres: the same change as apps/server/migrations/20261221083634_app_delivery.sql
-- Delivery configuration is separate from authentication. A token can expire
-- without interrupting an app's webhook, and old identities keep their IDs.
CREATE TABLE app_incoming (
    id TEXT PRIMARY KEY REFERENCES chat_webhooks(id) ON DELETE CASCADE,
    service_account_id TEXT NOT NULL REFERENCES service_accounts(id) ON DELETE CASCADE,
    signing_key BYTEA NOT NULL,
    settings TEXT NOT NULL,
    enabled BIGINT NOT NULL DEFAULT 1 CHECK(enabled IN (0,1)),
    sample TEXT
);
CREATE INDEX app_incoming_account ON app_incoming(service_account_id);
CREATE TABLE app_alerts (
    id TEXT PRIMARY KEY,
    hook_id TEXT NOT NULL REFERENCES app_incoming(id) ON DELETE CASCADE,
    external_id TEXT NOT NULL,
    message_id TEXT UNIQUE REFERENCES chat_messages(id) ON DELETE SET NULL,
    task_id TEXT REFERENCES tasks(id) ON DELETE SET NULL,
    title TEXT NOT NULL,
    source_url TEXT NOT NULL,
    state TEXT NOT NULL,
    decided_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    created_at BIGINT NOT NULL,
    UNIQUE(hook_id, external_id)
);
CREATE TABLE app_receipts (
    hook_id TEXT NOT NULL REFERENCES app_incoming(id) ON DELETE CASCADE,
    delivery_id TEXT NOT NULL,
    received_at BIGINT NOT NULL,
    PRIMARY KEY (hook_id,delivery_id)
);
ALTER TABLE webhook_subscriptions ADD COLUMN agent_id TEXT REFERENCES users(id) ON DELETE CASCADE;
ALTER TABLE webhook_subscriptions ADD COLUMN app_events TEXT;
