-- Postgres: the same change as apps/server/migrations/20261209072041_cell_keys.sql
-- Docs databases at scale (spec 5.3a, 9.17): typed sort and filter keys of a stored value, written with the
-- value by server/internal/databases/cells.go. keys_version is the version of the key rules that wrote them;
-- NULL (rows from before this migration or an older backup) means the job docs.cell_keys still has to.
ALTER TABLE page_property_values ADD COLUMN num_key DOUBLE PRECISION;
ALTER TABLE page_property_values ADD COLUMN text_key TEXT;
ALTER TABLE page_property_values ADD COLUMN date_key BIGINT;
ALTER TABLE page_property_values ADD COLUMN date_end_key BIGINT;
ALTER TABLE page_property_values ADD COLUMN date_day BIGINT;
ALTER TABLE page_property_values ADD COLUMN keys_version BIGINT;
CREATE INDEX page_property_values_num_key ON page_property_values (property_id, num_key, page_id);
CREATE INDEX page_property_values_text_key ON page_property_values (property_id, text_key, page_id);
CREATE INDEX page_property_values_date_key ON page_property_values (property_id, date_key, page_id);
CREATE INDEX page_property_values_keys_missing ON page_property_values (property_id, page_id)
    WHERE keys_version IS NULL;

-- One row per item of a multi-value cell (multi-select option, person, file), in list order. The foreign key
-- gives it the scope of its value row.
CREATE TABLE page_property_items (
    page_id TEXT NOT NULL,
    property_id TEXT NOT NULL,
    item TEXT NOT NULL,
    position BIGINT NOT NULL,
    PRIMARY KEY (page_id, property_id, item),
    FOREIGN KEY (page_id, property_id) REFERENCES page_property_values (page_id, property_id)
        ON DELETE CASCADE
);
CREATE INDEX page_property_items_property ON page_property_items (property_id, item, page_id);

-- The text key of a page's title (spec 9.12), by the rules of text_key. Every writer of pages.title writes it;
-- NULL means docs.cell_keys still has to. The index makes "has this database a row without a title key?" one
-- probe.
ALTER TABLE pages ADD COLUMN title_key TEXT;
CREATE INDEX pages_title_key_missing ON pages (parent_id) WHERE title_key IS NULL;
