-- Drive: personal and shared drives, their folder trees, per-item shares, stars, recent views and resumable
-- upload sessions. Also the `drive_shared` notice, its push setting and the instance upload limit.
CREATE TABLE drives (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('personal', 'shared')),
    owner_user_id TEXT REFERENCES users(id) ON DELETE CASCADE,
    name TEXT,
    icon TEXT,
    project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
    created_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    deleted_at INTEGER,
    version INTEGER NOT NULL DEFAULT 0,
    CHECK ((kind = 'personal') = (owner_user_id IS NOT NULL)),
    CHECK (project_id IS NULL OR kind = 'shared')
);
-- One live personal drive for each member of a workspace. A deleted orphan drive (kept until its purge) frees the
-- slot, so a user who is added again gets a fresh My Drive.
CREATE UNIQUE INDEX drives_personal_owner ON drives (workspace_id, owner_user_id)
    WHERE kind = 'personal' AND deleted_at IS NULL;
-- A project links to at most one live drive. A deleted shared drive (kept until its purge) frees the project.
CREATE UNIQUE INDEX drives_project ON drives (project_id) WHERE project_id IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX drives_workspace ON drives (workspace_id);

CREATE TABLE drive_members (
    drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('manager', 'editor', 'commenter', 'viewer')),
    added_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (drive_id, user_id)
);
CREATE INDEX drive_members_user ON drive_members (user_id);

CREATE TABLE drive_items (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
    parent_id TEXT REFERENCES drive_items(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('folder', 'file', 'document', 'sheet', 'slides')),
    name TEXT NOT NULL,
    -- lower(name): sibling names are unique without regard to case.
    name_key TEXT NOT NULL,
    blob_id TEXT REFERENCES attachment_blobs(id) ON DELETE RESTRICT,
    media_type TEXT,
    byte_size INTEGER NOT NULL DEFAULT 0 CHECK (byte_size >= 0),
    status TEXT NOT NULL DEFAULT 'ready' CHECK (status IN ('ready', 'processing', 'failed')),
    created_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    updated_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    trashed_at INTEGER,
    trashed_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    -- The item the user trashed; items trashed with it point to it.
    trashed_root_id TEXT,
    version INTEGER NOT NULL DEFAULT 0
);
-- Names are unique among the non-trashed items of a folder. A root item has no parent, so it is keyed on ''.
CREATE UNIQUE INDEX drive_items_sibling_name ON drive_items (drive_id, COALESCE(parent_id, ''), name_key)
    WHERE trashed_at IS NULL;
CREATE INDEX drive_items_parent ON drive_items (drive_id, parent_id);
-- The cascade and the walks down a tree look up children by their parent alone.
CREATE INDEX drive_items_child ON drive_items (parent_id);
CREATE INDEX drive_items_name ON drive_items (workspace_id, name_key);
CREATE INDEX drive_items_blob ON drive_items (blob_id) WHERE blob_id IS NOT NULL;
CREATE INDEX drive_items_trashed_root ON drive_items (trashed_root_id) WHERE trashed_root_id IS NOT NULL;

CREATE TABLE drive_shares (
    item_id TEXT NOT NULL REFERENCES drive_items(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL CHECK (role IN ('editor', 'commenter', 'viewer')),
    shared_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (item_id, user_id)
);
CREATE INDEX drive_shares_user ON drive_shares (user_id);

CREATE TABLE drive_stars (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id TEXT NOT NULL REFERENCES drive_items(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX drive_stars_item ON drive_stars (item_id);

CREATE TABLE drive_item_views (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id TEXT NOT NULL REFERENCES drive_items(id) ON DELETE CASCADE,
    viewed_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX drive_item_views_recent ON drive_item_views (user_id, viewed_at);
CREATE INDEX drive_item_views_item ON drive_item_views (item_id);

-- Resumable upload sessions.
CREATE TABLE drive_uploads (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    drive_id TEXT NOT NULL REFERENCES drives(id) ON DELETE CASCADE,
    -- The folder the file goes to (NULL: the drive's root, or a folder deleted meanwhile: the delete expires the
    -- upload, so the hourly job aborts its staging, and completing it fails).
    parent_id TEXT REFERENCES drive_items(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    declared_media_type TEXT,
    size INTEGER NOT NULL CHECK (size >= 0),
    upload_offset INTEGER NOT NULL DEFAULT 0 CHECK (upload_offset >= 0),
    -- Where the bytes are staged: a file in the blob store's temporary directory, a multipart upload in the
    -- installation's bucket, or one in the workspace's own bucket.
    storage TEXT NOT NULL CHECK (storage IN ('local', 's3', 'workspace_s3')),
    staging_key TEXT NOT NULL,
    s3_upload_id TEXT,
    -- A JSON array of {n, etag} for the S3 parts uploaded so far.
    parts TEXT NOT NULL DEFAULT '[]',
    item_id TEXT REFERENCES drive_items(id) ON DELETE SET NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    -- A PATCH holds the upload until this time while it writes a chunk, so two servers never write the same
    -- offset. NULL: free.
    lease_until INTEGER
);
CREATE INDEX drive_uploads_user ON drive_uploads (user_id);
CREATE INDEX drive_uploads_expiry ON drive_uploads (expires_at);
CREATE INDEX drive_uploads_drive ON drive_uploads (drive_id);
CREATE INDEX drive_uploads_parent ON drive_uploads (parent_id);
CREATE INDEX drive_uploads_item ON drive_uploads (item_id);
CREATE INDEX drive_uploads_workspace ON drive_uploads (workspace_id);

ALTER TABLE notification_prefs ADD COLUMN drive INTEGER NOT NULL DEFAULT 1 CHECK (drive IN (0, 1));
-- The largest file a member can upload to a drive (5 GB).
ALTER TABLE instance_settings ADD COLUMN drive_max_file_bytes INTEGER NOT NULL DEFAULT 5000000000
    CHECK (drive_max_file_bytes > 0);

-- The kind CHECK changes, so the table is rebuilt as in 20261119105541_github_pull_review (its last shape).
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
                        'github_review', 'github_merged', 'drive_shared')),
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
    -- A drive item shared with the recipient.
    drive_item_id TEXT REFERENCES drive_items(id) ON DELETE CASCADE,
    -- A shared drive the recipient was added to (`drive_item_id` stays empty then).
    drive_id TEXT REFERENCES drives(id) ON DELETE CASCADE,
    CHECK ((kind LIKE 'github_%') = (github_repository IS NOT NULL)),
    CHECK ((github_repository IS NULL) = (github_pull_number IS NULL)),
    CHECK ((github_repository IS NULL) = (github_actor_login IS NULL)),
    CHECK ((kind = 'github_review') = (github_review_state IS NOT NULL)),
    CHECK ((kind = 'drive_shared') = (drive_item_id IS NOT NULL OR drive_id IS NOT NULL)),
    CHECK (drive_item_id IS NULL OR drive_id IS NULL),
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
                     'github_review', 'github_merged', 'drive_shared')
            AND task_id IS NULL AND comment_id IS NULL
            AND page_id IS NULL AND page_thread_id IS NULL AND page_comment_id IS NULL
            AND page_block_id IS NULL)
    )
);

INSERT INTO notifications (id, workspace_id, recipient_user_id, actor_user_id, kind, task_id,
                           comment_id, page_id, page_thread_id, page_comment_id, page_block_id,
                           chat_conversation_id, chat_message_id, dedupe_key, read_at, created_at,
                           pushed_at, import_source, import_id, import_status, chat_report_id,
                           github_repository, github_pull_number, github_actor_login,
                           github_review_state, github_comment_id)
SELECT id, workspace_id, recipient_user_id, actor_user_id, kind, task_id,
       comment_id, page_id, page_thread_id, page_comment_id, page_block_id,
       chat_conversation_id, chat_message_id, dedupe_key, read_at, created_at,
       pushed_at, import_source, import_id, import_status, chat_report_id,
       github_repository, github_pull_number, github_actor_login,
       github_review_state, github_comment_id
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
CREATE INDEX notifications_drive_item ON notifications (drive_item_id);
CREATE INDEX notifications_drive ON notifications (drive_id);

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
