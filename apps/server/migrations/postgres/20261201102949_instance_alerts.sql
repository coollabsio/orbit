-- Postgres: the same change as apps/server/migrations/20261201102949_instance_alerts.sql
-- Problems that the instance admins must know about (a failed certificate renewal or backup, …). One row per
-- kind: `resolved_at` is set when the problem ended or an admin dismissed it, and a new problem of the kind
-- opens the row again. `emailed_at` is set when the admins got the email for the open alert, so every server
-- sends it once.
CREATE TABLE instance_alerts (
    kind TEXT PRIMARY KEY,
    message TEXT NOT NULL,
    link TEXT NOT NULL,
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    resolved_at BIGINT,
    emailed_at BIGINT
);
