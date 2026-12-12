-- SQLite
-- The live children of a page from the index alone: GET …/databases/{id} counts a database's rows.
CREATE INDEX pages_workspace_parent_deleted ON pages (workspace_id, parent_id, deleted_at, id);
