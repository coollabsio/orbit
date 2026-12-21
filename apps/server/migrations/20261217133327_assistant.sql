-- SQLite
-- The built-in AI assistant: model settings, private conversations and their runs, usage, memories, uploaded
-- files, automations and undo records. Times are Unix milliseconds; flags are 0/1.

-- One row (id = 'instance'): the instance model, set by instance admins. The API key is sealed with the app key.
CREATE TABLE assistant_instance_settings (
    id TEXT PRIMARY KEY CHECK (id = 'instance'),
    provider TEXT CHECK (provider IN ('anthropic', 'openai', 'openai_compatible')),
    base_url TEXT,
    api_key BLOB,
    model TEXT,
    capabilities TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(capabilities)),
    step_cap INTEGER NOT NULL DEFAULT 25 CHECK (step_cap BETWEEN 1 AND 100),
    upload_limit_bytes INTEGER NOT NULL DEFAULT 10485760 CHECK (upload_limit_bytes > 0),
    user_runs_per_month INTEGER CHECK (user_runs_per_month >= 0),
    workspace_runs_per_month INTEGER CHECK (workspace_runs_per_month >= 0),
    updated_at INTEGER NOT NULL
);

-- A workspace's switch and its own model (provider NULL: use the instance model). runs_per_month_override is set
-- by instance admins only.
CREATE TABLE assistant_workspace_settings (
    workspace_id TEXT PRIMARY KEY REFERENCES workspaces(id) ON DELETE CASCADE,
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    provider TEXT CHECK (provider IN ('anthropic', 'openai', 'openai_compatible')),
    base_url TEXT,
    api_key BLOB,
    model TEXT,
    capabilities TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(capabilities)),
    runs_per_month_override INTEGER CHECK (runs_per_month_override >= 0),
    updated_at INTEGER NOT NULL
);

-- The member's built-in assistant credential in a workspace: its id is the token id of the assistant's
-- principal, so activity names "<member> via Orbit assistant". It has no secret.
CREATE TABLE assistant_credentials (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    disabled_at INTEGER,
    created_at INTEGER NOT NULL,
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
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    next_run_at INTEGER,
    last_run_at INTEGER,
    failures INTEGER NOT NULL DEFAULT 0 CHECK (failures >= 0),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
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
    loaded_groups TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(loaded_groups)),
    chat_conversation_id TEXT REFERENCES chat_conversations(id) ON DELETE SET NULL,
    chat_thread_root_id TEXT,
    automation_id TEXT REFERENCES assistant_automations(id) ON DELETE SET NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    deleted_at INTEGER
);
CREATE INDEX assistant_conversations_user ON assistant_conversations(workspace_id, user_id, updated_at);
CREATE INDEX assistant_conversations_chat ON assistant_conversations(chat_conversation_id, chat_thread_root_id);
-- The trash, for the purge 30 days after a delete.
CREATE INDEX assistant_conversations_trash ON assistant_conversations(deleted_at) WHERE deleted_at IS NOT NULL;

-- One AI SDK UIMessage per row; parts is its JSON parts array.
CREATE TABLE assistant_messages (
    id TEXT PRIMARY KEY,
    conversation_id TEXT NOT NULL REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq >= 0),
    role TEXT NOT NULL CHECK (role IN ('system', 'user', 'assistant')),
    parts TEXT NOT NULL CHECK (json_valid(parts)),
    created_at INTEGER NOT NULL,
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
    steps INTEGER NOT NULL DEFAULT 0 CHECK (steps >= 0),
    pending TEXT CHECK (pending IS NULL OR json_valid(pending)),
    key_source TEXT NOT NULL CHECK (key_source IN ('instance', 'workspace')),
    provider TEXT NOT NULL,
    model TEXT NOT NULL,
    error TEXT,
    -- A chat run's answer that waits for its asker (held: it shows what some readers of the channel cannot see),
    -- then where it went.
    chat_reply TEXT CHECK (chat_reply IS NULL OR chat_reply IN ('held', 'posted', 'private')),
    started_at INTEGER NOT NULL,
    -- When an answer to its approval or question last resumed the run: its clock counts from here.
    resumed_at INTEGER,
    ended_at INTEGER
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
    started_at INTEGER NOT NULL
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
    input_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    cached_tokens INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL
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
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    deleted_at INTEGER
);
CREATE INDEX assistant_memories_user ON assistant_memories(workspace_id, user_id, created_at);

-- A member's own assistant switches in a workspace. No row: the defaults (memory on).
CREATE TABLE assistant_member_settings (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    memory_enabled INTEGER NOT NULL DEFAULT 1 CHECK (memory_enabled IN (0, 1)),
    updated_at INTEGER NOT NULL,
    PRIMARY KEY (workspace_id, user_id)
);

CREATE TABLE assistant_files (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    conversation_id TEXT REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    media_type TEXT NOT NULL,
    size INTEGER NOT NULL CHECK (size >= 0),
    blob_id TEXT NOT NULL REFERENCES attachment_blobs(id) ON DELETE RESTRICT,
    extracted_text TEXT,
    created_at INTEGER NOT NULL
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
    inverse TEXT NOT NULL CHECK (json_valid(inverse)),
    expected_version INTEGER,
    used_at INTEGER,
    created_at INTEGER NOT NULL,
    UNIQUE (run_id, tool_call_id)
);

-- 'assistant' on a message that the Orbit assistant posted in chat (webhook messages keep webhook_id).
ALTER TABLE chat_messages ADD COLUMN bot_kind TEXT CHECK (bot_kind IS NULL OR bot_kind = 'assistant');

-- Inbox notices of the member's automations (kind 'assistant'): an answer, an approval or a question that waits,
-- or an automation that turned off. The kind CHECK changes, so the table is rebuilt as in 0082 (from its last
-- shape, 20261119105541_github_pull_review).
PRAGMA defer_foreign_keys = ON;

CREATE TABLE notifications_backup AS SELECT * FROM notifications;
DROP TABLE notifications;

CREATE TABLE notifications (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    recipient_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_user_id TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    kind TEXT NOT NULL
        CHECK (kind IN ('task_assigned', 'comment_mentioned', 'description_mentioned',
                        'page_comment_mentioned', 'page_mentioned', 'chat_mentioned',
                        'import_finished', 'chat_reported', 'github_review_requested',
                        'github_review', 'github_merged', 'assistant')),
    task_id TEXT REFERENCES tasks(id) ON DELETE CASCADE,
    comment_id TEXT REFERENCES task_comments(id) ON DELETE CASCADE,
    page_id TEXT REFERENCES pages(id) ON DELETE CASCADE,
    page_thread_id TEXT REFERENCES page_threads(id) ON DELETE CASCADE,
    page_comment_id TEXT REFERENCES page_comments(id) ON DELETE CASCADE,
    page_block_id TEXT CHECK (page_block_id IS NULL OR length(page_block_id) BETWEEN 1 AND 64),
    chat_conversation_id TEXT REFERENCES chat_conversations(id) ON DELETE CASCADE,
    chat_message_id TEXT REFERENCES chat_messages(id) ON DELETE CASCADE,
    dedupe_key TEXT NOT NULL UNIQUE,
    read_at INTEGER,
    created_at INTEGER NOT NULL,
    pushed_at INTEGER,
    import_source TEXT CHECK (import_source IN ('asana', 'linear', 'trello', 'notion', 'obsidian')),
    import_id TEXT,
    import_status TEXT CHECK (import_status IN ('completed', 'failed')),
    chat_report_id TEXT REFERENCES chat_message_reports(id) ON DELETE CASCADE,
    -- GitHub pull request notices: the repository (`owner/repo`), the number, who acted on GitHub (their login:
    -- they may have no Orbit account), the review's result and the comment to open.
    github_repository TEXT,
    github_pull_number INTEGER,
    github_actor_login TEXT,
    github_review_state TEXT CHECK (github_review_state IN ('approved', 'changes_requested', 'commented')),
    github_comment_id INTEGER,
    -- An automation's notice: the conversation of the run, what happened, the automation's name and a short text
    -- (the start of the answer, or why it turned off).
    assistant_conversation_id TEXT REFERENCES assistant_conversations(id) ON DELETE CASCADE,
    assistant_notice TEXT CHECK (assistant_notice IN ('answered', 'approval', 'question', 'turned_off')),
    assistant_title TEXT,
    assistant_detail TEXT,
    CHECK ((kind = 'assistant') = (assistant_notice IS NOT NULL)),
    CHECK ((assistant_notice IS NULL) = (assistant_title IS NULL)),
    CHECK ((kind LIKE 'github_%') = (github_repository IS NOT NULL)),
    CHECK ((github_repository IS NULL) = (github_pull_number IS NULL)),
    CHECK ((github_repository IS NULL) = (github_actor_login IS NULL)),
    CHECK ((kind = 'github_review') = (github_review_state IS NOT NULL)),
    CHECK ((kind = 'chat_reported') = (chat_report_id IS NOT NULL)),
    CHECK ((kind = 'chat_mentioned') = (chat_conversation_id IS NOT NULL)),
    CHECK ((kind = 'import_finished') = (import_id IS NOT NULL)),
    CHECK ((import_id IS NULL) = (import_source IS NULL) AND (import_id IS NULL) = (import_status IS NULL)),
    CHECK ((chat_conversation_id IS NULL) = (chat_message_id IS NULL)),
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
    )
);

INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, task_id,
                           comment_id, page_id, page_thread_id, page_comment_id, page_block_id,
                           chat_conversation_id, chat_message_id, dedupe_key, read_at, created_at,
                           pushed_at, import_source, import_id, import_status, chat_report_id,
                           github_repository, github_pull_number, github_actor_login, github_review_state,
                           github_comment_id)
SELECT id, workspace_id, recipient_user_id, actor_user_id, kind, task_id,
       comment_id, page_id, page_thread_id, page_comment_id, page_block_id,
       chat_conversation_id, chat_message_id, dedupe_key, read_at, created_at, pushed_at,
       import_source, import_id, import_status, chat_report_id,
       github_repository, github_pull_number, github_actor_login, github_review_state, github_comment_id
FROM notifications_backup;

DROP TABLE notifications_backup;

CREATE INDEX notifications_inbox ON notifications (
    workspace_id,
    recipient_user_id,
    created_at,
    id
);
CREATE INDEX notifications_task ON notifications (task_id);
CREATE INDEX notifications_comment ON notifications (comment_id);
CREATE INDEX notifications_page ON notifications (page_id);
CREATE INDEX notifications_page_thread ON notifications (page_thread_id);
CREATE INDEX notifications_page_comment ON notifications (page_comment_id);
CREATE INDEX notifications_recipient ON notifications (recipient_user_id);
CREATE INDEX notifications_actor ON notifications (actor_user_id);
CREATE INDEX notifications_chat_message ON notifications (chat_message_id);
-- Reading a conversation marks its unread mention notifications as read.
CREATE INDEX notifications_chat_unread ON notifications (chat_conversation_id, recipient_user_id)
    WHERE read_at IS NULL AND chat_conversation_id IS NOT NULL;
-- The 10-minute dedupe looks up the recipient's latest page mention of a page.
CREATE INDEX notifications_page_mentions ON notifications (page_id, recipient_user_id, created_at)
    WHERE kind = 'page_mentioned';

CREATE INDEX notifications_unpushed ON notifications (id) WHERE pushed_at IS NULL;
CREATE INDEX notifications_chat_report ON notifications (chat_report_id);
CREATE INDEX notifications_assistant ON notifications (assistant_conversation_id);

CREATE TRIGGER notifications_validate_scope_insert
BEFORE INSERT ON notifications
WHEN NOT EXISTS (
    SELECT 1 FROM memberships
    WHERE memberships.workspace_id = NEW.workspace_id
      AND memberships.user_id = NEW.recipient_user_id
) OR (
    NEW.task_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM tasks
        WHERE tasks.id = NEW.task_id AND tasks.workspace_id = NEW.workspace_id
    )
) OR (
    NEW.comment_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM task_comments
        WHERE task_comments.id = NEW.comment_id
          AND task_comments.task_id = NEW.task_id
          AND task_comments.workspace_id = NEW.workspace_id
    )
) OR (
    NEW.page_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM pages
        WHERE pages.id = NEW.page_id
          AND pages.workspace_id = NEW.workspace_id
          AND (pages.owner_id IS NULL OR pages.owner_id = NEW.recipient_user_id)
    )
) OR (
    NEW.chat_message_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM chat_messages
        JOIN chat_conversations ON chat_conversations.id = chat_messages.conversation_id
        WHERE chat_messages.id = NEW.chat_message_id
          AND chat_messages.conversation_id = NEW.chat_conversation_id
          AND chat_conversations.workspace_id = NEW.workspace_id
    )
) OR (
    NEW.page_comment_id IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM page_comments
        WHERE page_comments.id = NEW.page_comment_id
          AND page_comments.thread_id = NEW.page_thread_id
          AND page_comments.page_id = NEW.page_id
          AND page_comments.workspace_id = NEW.workspace_id
    )
)
BEGIN
    SELECT RAISE(ABORT, 'notification must belong to the workspace task, a page the recipient can see or a chat message');
END;
