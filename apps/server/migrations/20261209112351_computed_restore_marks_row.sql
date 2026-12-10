-- SQLite
-- Docs databases at scale (spec 9.23): a restore marks the restored row's own stored values and the rows that link
-- to it, instead of sending its whole database back to the job's full pass. The job dropped the values of the row
-- while it was in the trash, so its own marks bring them back; a view of a large database waits for the drain
-- (Retry-After 3), not for a full pass (30). A trash still marks only the rows that link to the row.
DROP TRIGGER pages_computed_trash;
CREATE TRIGGER pages_computed_trash AFTER UPDATE OF deleted_at ON pages
    WHEN OLD.deleted_at IS NOT NEW.deleted_at
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own)
        VALUES (NEW.id, NEW.parent_id, CASE WHEN NEW.deleted_at IS NULL THEN 1 ELSE 0 END);
END;
