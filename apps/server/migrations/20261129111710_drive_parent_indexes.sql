-- The cascades of drive_items and the walks down a tree look up children by their parent alone. The foreign keys of
-- drive_uploads, and the sum of a workspace's open uploads, had no index either.
CREATE INDEX drive_items_child ON drive_items (parent_id);
CREATE INDEX drive_uploads_parent ON drive_uploads (parent_id);
CREATE INDEX drive_uploads_item ON drive_uploads (item_id);
CREATE INDEX drive_uploads_workspace ON drive_uploads (workspace_id);
