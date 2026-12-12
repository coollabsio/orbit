-- Postgres: the same change as apps/server/migrations/20261209112351_computed_restore_marks_row.sql
-- Docs databases at scale (spec 9.23): a restore marks the restored row's own stored values and the rows that link
-- to it, instead of sending its whole database back to the job's full pass. The job dropped the values of the row
-- while it was in the trash, so its own marks bring them back; a view of a large database waits for the drain
-- (Retry-After 3), not for a full pass (30). A trash still marks only the rows that link to the row.
CREATE OR REPLACE FUNCTION pages_computed_trash_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM page_computed_mark(NEW.id, NEW.parent_id, NEW.deleted_at IS NULL);
    RETURN NULL;
END;
$$;
