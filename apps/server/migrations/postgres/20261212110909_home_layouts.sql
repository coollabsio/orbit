-- Postgres: the same change as apps/server/migrations/20261212110909_home_layouts.sql
CREATE TABLE user_home_layouts (
    user_id TEXT PRIMARY KEY REFERENCES users(id),
    layout_json TEXT NOT NULL CHECK (orbit_json_valid(layout_json)),
    updated_at BIGINT NOT NULL
);
