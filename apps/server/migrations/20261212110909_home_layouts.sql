-- SQLite
-- Per-user Home layout (#50): { "columns": 1 | 2, "sections": [{ "id": "<section id>", "hidden": bool }] }.
-- The apps own the section ids; the server only bounds the size. Home is personal, so the row belongs to the user,
-- not to a workspace membership. Users are never hard-deleted, so the user reference needs no ON DELETE action.
CREATE TABLE user_home_layouts (
    user_id TEXT PRIMARY KEY REFERENCES users(id),
    layout_json TEXT NOT NULL CHECK (json_valid(layout_json)),
    updated_at INTEGER NOT NULL
);
