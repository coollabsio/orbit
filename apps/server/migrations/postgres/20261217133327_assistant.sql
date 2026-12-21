-- Postgres: the same change as apps/server/migrations/20261217133327_assistant.sql
-- The built-in AI assistant: model settings, private conversations and their runs, usage, memories, uploaded
-- files, automations and undo records. Times are Unix milliseconds; flags are 0/1.

-- One row (id = 'instance'): the instance model, set by instance admins. The API key is sealed with the app key.
CREATE TABLE assistant_instance_settings (
    id TEXT PRIMARY KEY CHECK (id = 'instance'),
    provider TEXT CHECK (provider IN ('anthropic', 'openai', 'openai_compatible')),
    base_url TEXT,
    api_key BYTEA,
    model TEXT,
    capabilities TEXT NOT NULL DEFAULT '{}' CHECK (orbit_json_valid(capabilities)),
    step_cap BIGINT NOT NULL DEFAULT 25 CHECK (step_cap BETWEEN 1 AND 100),
    upload_limit_bytes BIGINT NOT NULL DEFAULT 10485760 CHECK (upload_limit_bytes > 0),
    user_runs_per_month BIGINT CHECK (user_runs_per_month >= 0),
    workspace_runs_per_month BIGINT CHECK (workspace_runs_per_month >= 0),
    updated_at BIGINT NOT NULL
);

-- A workspace's switch and its own model (provider NULL: use the instance model). runs_per_month_override is set
-- by instance admins only.
CREATE TABLE assistant_workspace_settings (
    workspace_id TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    enabled BIGINT NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    provider TEXT CHECK (provider IN ('anthropic', 'openai', 'openai_compatible')),
    base_url TEXT,
    api_key BYTEA,
    model TEXT,
    capabilities TEXT NOT NULL DEFAULT '{}' CHECK (orbit_json_valid(capabilities)),
    runs_per_month_override BIGINT CHECK (runs_per_month_override >= 0),
    updated_at BIGINT NOT NULL
);

-- The member's built-in assistant credential in a workspace: its id is the token id of the assistant's
-- principal, so activity names "<member> via Orbit assistant". It has no secret.
CREATE TABLE assistant_credentials (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    disabled_at BIGINT,
    created_at BIGINT NOT NULL,
    UNIQUE (workspace_id, user_id)
);

CREATE TABLE assistant_automations (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    instruction TEXT NOT NULL,
    cron TEXT NOT NULL,
    timezone TEXT NOT NULL,
    enabled BIGINT NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    next_run_at BIGINT,
    last_run_at BIGINT,
    failures BIGINT NOT NULL DEFAULT 0 CHECK (failures >= 0),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL
);
CREATE INDEX assistant_automations_due ON assistant_automations(enabled, next_run_at);
CREATE INDEX assistant_automations_user ON assistant_automations(workspace_id, user_id);

-- A conversation is private to its user. A chat run links it to the chat thread; an automation run to its
-- automation.
CREATE TABLE assistant_conversations (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    loaded_groups TEXT NOT NULL DEFAULT '[]' CHECK (orbit_json_valid(loaded_groups)),
    chat_conversation_id TEXT REFERENCES chat_conversations(id) ON DELETE SET NULL,
    chat_thread_root_id TEXT,
    automation_id TEXT REFERENCES assistant_automations(id) ON DELETE SET NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    deleted_at BIGINT
);
CREATE INDEX assistant_conversations_user ON assistant_conversations(workspace_id, user_id, updated_at);
CREATE INDEX assistant_conversations_chat ON assistant_conversations(chat_conversation_id, chat_thread_root_id);
-- The trash, for the purge 30 days after a delete.
CREATE INDEX assistant_conversations_trash ON assistant_conversations(deleted_at) WHERE deleted_at IS NOT NULL;

-- One AI SDK UIMessage per row; parts is its JSON parts array.
CREATE TABLE assistant_messages (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    seq BIGINT NOT NULL CHECK (seq >= 0),
    role TEXT NOT NULL CHECK (role IN ('system', 'user', 'assistant')),
    parts TEXT NOT NULL CHECK (orbit_json_valid(parts)),
    created_at BIGINT NOT NULL,
    UNIQUE (conversation_id, seq)
);

CREATE TABLE assistant_runs (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    origin TEXT NOT NULL CHECK (origin IN ('panel', 'chat', 'automation')),
    status TEXT NOT NULL CHECK (status IN ('running', 'awaiting_approval', 'awaiting_input', 'done', 'failed',
        'interrupted', 'cancelled')),
    server_id TEXT NOT NULL,
    steps BIGINT NOT NULL DEFAULT 0 CHECK (steps >= 0),
    pending TEXT CHECK (pending IS NULL OR orbit_json_valid(pending)),
    key_source TEXT NOT NULL CHECK (key_source IN ('instance', 'workspace')),
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    error TEXT,
    -- A chat run's answer that waits for its asker (held: it shows what some readers of the channel cannot see),
    -- then where it went.
    chat_reply TEXT CHECK (chat_reply IS NULL OR chat_reply IN ('held', 'posted', 'private')),
    started_at BIGINT NOT NULL,
    -- When an answer to its approval or question last resumed the run: its clock counts from here.
    resumed_at BIGINT,
    ended_at BIGINT
);
CREATE INDEX assistant_runs_conversation ON assistant_runs(conversation_id, status);
CREATE INDEX assistant_runs_status ON assistant_runs(status, server_id);

-- The monthly quota's count: one row per run, kept when its conversation (and so the run) is deleted or its member
-- leaves, so neither gives messages back. No reference to users: a deleted account's runs still count for the
-- workspace.
CREATE TABLE assistant_quota_runs (
    run_id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL,
    key_source TEXT NOT NULL CHECK (key_source IN ('instance', 'workspace')),
    started_at BIGINT NOT NULL
);
CREATE INDEX assistant_quota_runs_workspace ON assistant_quota_runs(workspace_id, started_at);
CREATE INDEX assistant_quota_runs_user ON assistant_quota_runs(workspace_id, user_id, started_at);

-- One row per model call.
CREATE TABLE assistant_usage (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    run_id TEXT REFERENCES assistant_runs(id) ON DELETE SET NULL,
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    key_source TEXT NOT NULL CHECK (key_source IN ('instance', 'workspace')),
    input_tokens BIGINT NOT NULL DEFAULT 0,
    output_tokens BIGINT NOT NULL DEFAULT 0,
    cached_tokens BIGINT NOT NULL DEFAULT 0,
    created_at BIGINT NOT NULL
);
CREATE INDEX assistant_usage_workspace ON assistant_usage(workspace_id, created_at);
CREATE INDEX assistant_usage_user ON assistant_usage(workspace_id, user_id, created_at);

CREATE TABLE assistant_memories (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    content TEXT NOT NULL CHECK (length(content) BETWEEN 1 AND 300),
    source TEXT NOT NULL CHECK (source IN ('user', 'assistant')),
    conversation_id TEXT REFERENCES assistant_conversations(id) ON DELETE SET NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    deleted_at BIGINT
);
CREATE INDEX assistant_memories_user ON assistant_memories(workspace_id, user_id, created_at);

-- A member's own assistant switches in a workspace. No row: the defaults (memory on).
CREATE TABLE assistant_member_settings (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    memory_enabled BIGINT NOT NULL DEFAULT 1 CHECK (memory_enabled IN (0, 1)),
    updated_at BIGINT NOT NULL,
    PRIMARY KEY (workspace_id, user_id)
);

CREATE TABLE assistant_files (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    conversation_id TEXT REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    media_type TEXT NOT NULL,
    size BIGINT NOT NULL CHECK (size >= 0),
    blob_id TEXT NOT NULL REFERENCES attachment_blobs(id) ON DELETE RESTRICT,
    extracted_text TEXT,
    created_at BIGINT NOT NULL
);
CREATE INDEX assistant_files_conversation ON assistant_files(conversation_id);
CREATE INDEX assistant_files_blob ON assistant_files(blob_id);
CREATE INDEX assistant_files_owner ON assistant_files(workspace_id, user_id);

-- The inverse of an ordinary write, for Undo; used once.
CREATE TABLE assistant_undo (
    id TEXT PRIMARY KEY,
    run_id TEXT NOT NULL REFERENCES assistant_runs(id) ON DELETE CASCADE,
    tool_call_id TEXT NOT NULL,
    tool TEXT NOT NULL,
    inverse TEXT NOT NULL CHECK (orbit_json_valid(inverse)),
    expected_version BIGINT,
    used_at BIGINT,
    created_at BIGINT NOT NULL,
    UNIQUE (run_id, tool_call_id)
);

-- 'assistant' on a message that the Orbit assistant posted in chat (webhook messages keep webhook_id).
ALTER TABLE chat_messages ADD COLUMN bot_kind TEXT CHECK (bot_kind IS NULL OR bot_kind = 'assistant');

-- Inbox notices of the member's automations (kind 'assistant'): an answer, an approval or a question that waits,
-- or an automation that turned off.
ALTER TABLE notifications ADD COLUMN assistant_conversation_id TEXT REFERENCES assistant_conversations(id) ON DELETE CASCADE;
ALTER TABLE notifications ADD COLUMN assistant_notice TEXT
    CHECK (assistant_notice IN ('answered', 'approval', 'question', 'turned_off'));
ALTER TABLE notifications ADD COLUMN assistant_title TEXT;
ALTER TABLE notifications ADD COLUMN assistant_detail TEXT;
CREATE INDEX notifications_assistant ON notifications (assistant_conversation_id);

ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications DROP CONSTRAINT notifications_scope_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check
    CHECK (kind IN ('task_assigned', 'comment_mentioned', 'description_mentioned',
                    'page_comment_mentioned', 'page_mentioned', 'chat_mentioned',
                    'import_finished', 'chat_reported', 'github_review_requested',
                    'github_review', 'github_merged', 'assistant'));
ALTER TABLE notifications ADD CONSTRAINT notifications_scope_check
    CHECK (
        (kind IN ('task_assigned', 'comment_mentioned', 'description_mentioned')
            AND task_id IS NOT NULL
            AND page_id IS NULL AND page_thread_id IS NULL AND page_comment_id IS NULL
            AND page_block_id IS NULL)
        OR (kind = 'page_comment_mentioned'
            AND task_id IS NULL AND comment_id IS NULL
            AND page_id IS NOT NULL AND page_thread_id IS NOT NULL AND page_comment_id IS NOT NULL
            AND page_block_id IS NULL)
        OR (kind = 'page_mentioned'
            AND task_id IS NULL AND comment_id IS NULL
            AND page_id IS NOT NULL AND page_thread_id IS NULL AND page_comment_id IS NULL)
        OR (kind IN ('chat_mentioned', 'import_finished', 'chat_reported', 'github_review_requested',
                     'github_review', 'github_merged', 'assistant')
            AND task_id IS NULL AND comment_id IS NULL
            AND page_id IS NULL AND page_thread_id IS NULL AND page_comment_id IS NULL
            AND page_block_id IS NULL)
    );
ALTER TABLE notifications ADD CONSTRAINT notifications_assistant_check
    CHECK (
        ((kind = 'assistant') = (assistant_notice IS NOT NULL))
        AND ((assistant_notice IS NULL) = (assistant_title IS NULL))
    );
