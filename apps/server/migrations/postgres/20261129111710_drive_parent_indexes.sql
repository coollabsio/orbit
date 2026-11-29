-- Postgres: the same change as apps/server/migrations/20261129111710_drive_parent_indexes.sql
CREATE INDEX drive_items_child ON drive_items (parent_id);
CREATE INDEX drive_uploads_parent ON drive_uploads (parent_id);
CREATE INDEX drive_uploads_item ON drive_uploads (item_id);
CREATE INDEX drive_uploads_workspace ON drive_uploads (workspace_id);
