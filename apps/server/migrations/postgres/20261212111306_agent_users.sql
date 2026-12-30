-- Postgres: the same change as apps/server/migrations/20261212111306_agent_users.sql
-- An agent is an account that a workspace admin makes for an AI agent or bot: it is a member of one
-- workspace, acts through API tokens, and can never sign in.
ALTER TABLE users ADD COLUMN agent BIGINT NOT NULL DEFAULT 0 CHECK (agent IN (0, 1));
