-- Postgres: the same change as apps/server/migrations/20261126083723_page_title_keys.sql
-- Docs databases at scale (spec 9.12): the sort key of a page's title, by the rules of a stored
-- text value's `text_key` (`databases/cells.rs`). Every writer of `pages.title` writes it; NULL
-- (pages from before this migration or an older backup) means the job `docs.cell_keys` still has
-- to. The first index makes "has this database a row without a title key?" one probe, the second
-- "is a title key cut at 200 characters or holding a digit run over 20 digits?".
ALTER TABLE pages ADD COLUMN title_key TEXT;
CREATE INDEX pages_title_key_missing ON pages (parent_id) WHERE title_key IS NULL;
CREATE INDEX pages_title_key_lossy ON pages (parent_id)
    WHERE length(title_key) >= 200 OR title_key ~ '[0-9]{21}';
