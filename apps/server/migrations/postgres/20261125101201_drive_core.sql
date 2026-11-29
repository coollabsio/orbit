-- Drive, as in ../20261125101201_drive_core.sql: drives, their item trees, shares, stars, recent views, upload
-- sessions, the `drive_shared` notice, its push setting and the instance upload limit.
CREATE TABLE drives (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('personal', 'shared')),
    owner_user_id TEXT REFERENCES users(id) ON DELETE CASCADE,
    name TEXT,
    icon TEXT,
    project_id TEXT REFERENCES projects(id) ON DELETE SET NULL,
    created_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    deleted_at BIGINT,
    version BIGINT NOT NULL DEFAULT 0,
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
    created_at BIGINT NOT NULL,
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
    byte_size BIGINT NOT NULL DEFAULT 0 CHECK (byte_size >= 0),
    status TEXT NOT NULL DEFAULT 'ready' CHECK (status IN ('ready', 'processing', 'failed')),
    created_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    updated_by TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    trashed_at BIGINT,
    trashed_by TEXT REFERENCES users(id) ON DELETE SET NULL,
    -- The item the user trashed; items trashed with it point to it.
    trashed_root_id TEXT,
    version BIGINT NOT NULL DEFAULT 0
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
    created_at BIGINT NOT NULL,
    PRIMARY KEY (item_id, user_id)
);
CREATE INDEX drive_shares_user ON drive_shares (user_id);

CREATE TABLE drive_stars (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id TEXT NOT NULL REFERENCES drive_items(id) ON DELETE CASCADE,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX drive_stars_item ON drive_stars (item_id);

CREATE TABLE drive_item_views (
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id TEXT NOT NULL REFERENCES drive_items(id) ON DELETE CASCADE,
    viewed_at BIGINT NOT NULL,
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
    size BIGINT NOT NULL CHECK (size >= 0),
    upload_offset BIGINT NOT NULL DEFAULT 0 CHECK (upload_offset >= 0),
    -- Where the bytes are staged: a file in the blob store's temporary directory, a multipart upload in the
    -- installation's bucket, or one in the workspace's own bucket.
    storage TEXT NOT NULL CHECK (storage IN ('local', 's3', 'workspace_s3')),
    staging_key TEXT NOT NULL,
    s3_upload_id TEXT,
    -- A JSON array of {n, etag} for the S3 parts uploaded so far.
    parts TEXT NOT NULL DEFAULT '[]',
    item_id TEXT REFERENCES drive_items(id) ON DELETE SET NULL,
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL,
    -- A PATCH holds the upload until this time while it writes a chunk, so two servers never write the same
    -- offset. NULL: free.
    lease_until BIGINT
);
CREATE INDEX drive_uploads_user ON drive_uploads (user_id);
CREATE INDEX drive_uploads_expiry ON drive_uploads (expires_at);
CREATE INDEX drive_uploads_drive ON drive_uploads (drive_id);
CREATE INDEX drive_uploads_parent ON drive_uploads (parent_id);
CREATE INDEX drive_uploads_item ON drive_uploads (item_id);
CREATE INDEX drive_uploads_workspace ON drive_uploads (workspace_id);

ALTER TABLE notification_prefs ADD COLUMN drive BIGINT NOT NULL DEFAULT 1 CHECK (drive IN (0, 1));
-- The largest file a member can upload to a drive (5 GB).
ALTER TABLE instance_settings ADD COLUMN drive_max_file_bytes BIGINT NOT NULL DEFAULT 5000000000
    CHECK (drive_max_file_bytes > 0);

-- Notices: a drive item shared with the recipient.
ALTER TABLE notifications ADD COLUMN drive_item_id TEXT REFERENCES drive_items(id) ON DELETE CASCADE;
CREATE INDEX notifications_drive_item ON notifications (drive_item_id);
-- Or a shared drive the recipient was added to (`drive_item_id` stays empty then).
ALTER TABLE notifications ADD COLUMN drive_id TEXT REFERENCES drives(id) ON DELETE CASCADE;
CREATE INDEX notifications_drive ON notifications (drive_id);

ALTER TABLE notifications DROP CONSTRAINT notifications_kind_check;
ALTER TABLE notifications DROP CONSTRAINT notifications_scope_check;
ALTER TABLE notifications ADD CONSTRAINT notifications_kind_check
    CHECK (kind IN ('task_assigned', 'comment_mentioned', 'description_mentioned',
                    'page_comment_mentioned', 'page_mentioned', 'chat_mentioned',
                    'import_finished', 'chat_reported', 'github_review_requested',
                    'github_review', 'github_merged', 'drive_shared'));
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
                     'github_review', 'github_merged', 'drive_shared')
            AND task_id IS NULL AND comment_id IS NULL
            AND page_id IS NULL AND page_thread_id IS NULL AND page_comment_id IS NULL
            AND page_block_id IS NULL)
    );
ALTER TABLE notifications ADD CONSTRAINT notifications_drive_check
    CHECK ((kind = 'drive_shared') = (drive_item_id IS NOT NULL OR drive_id IS NOT NULL) AND (drive_item_id IS NULL OR drive_id IS NULL));
