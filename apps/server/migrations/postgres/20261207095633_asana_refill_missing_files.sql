-- Postgres: the same change as apps/server/migrations/20261207095633_asana_refill_missing_files.sql
-- Asana imports before this fix refused every file on asanausercontent.com and counted it as missing. A later
-- import of the same project marks a task as done when an earlier import filled it, so it never gets these files.
-- Mark the tasks of finished imports with missing files as created but not filled: a later import then fills them
-- again (comments, time entries and files already there are skipped) and downloads the files.
UPDATE asana_import_items SET state = 'created'
WHERE kind = 'task' AND state = 'filled' AND orbit_id IS NOT NULL AND import_id IN (
    SELECT id FROM asana_imports
    WHERE status IN ('completed', 'failed', 'cancelled', 'expired')
      AND report_json LIKE '{%'
      AND COALESCE((report_json::jsonb ->> 'missing_files')::bigint, 0) > 0
);
