-- Postgres: the same change as apps/server/migrations/20261221084601_app_companions.sql
-- Optional assignment default. A removed agent leaves the service identity intact.
ALTER TABLE service_accounts ADD COLUMN companion_membership_id TEXT REFERENCES memberships(id) ON DELETE SET NULL;
ALTER TABLE app_alerts ADD COLUMN occurrences BIGINT NOT NULL DEFAULT 1;
ALTER TABLE app_alerts ADD COLUMN last_received_at BIGINT;
CREATE INDEX app_alerts_activity ON app_alerts(hook_id,created_at);
CREATE INDEX webhook_agent_events ON webhook_subscriptions(workspace_id,agent_id) WHERE agent_id IS NOT NULL AND enabled=1;
