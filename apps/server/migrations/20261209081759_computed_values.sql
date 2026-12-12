-- SQLite
-- Docs databases at scale (spec 5.2, 9.19): stored formula and rollup values with the sort and
-- filter keys of `page_property_values`, so the SQL engine can filter, sort and count them. Only
-- server/internal/databases/computed_store.go writes these tables; the triggers below only mark rows dirty
-- (and send a restored database back to the full pass).

-- One row per formula or rollup whose values are stored. `fingerprint` is the config the values
-- follow (storageOf in computed_deps.go); a change bumps `epoch` and clears `ready` until the job
-- `docs.computed_values` has written every row at the new epoch.
CREATE TABLE page_computed_properties (
    property_id TEXT PRIMARY KEY REFERENCES database_properties (id) ON DELETE CASCADE,
    database_id TEXT NOT NULL REFERENCES pages (id) ON DELETE CASCADE,
    fingerprint TEXT NOT NULL,
    epoch INTEGER NOT NULL,
    ready INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX page_computed_properties_database ON page_computed_properties (database_id);

-- The relations whose links feed a stored value: a change of a linked row (or of a link) marks
-- the rows on `side` (0: `page_id`, 1: `related_page_id`) of `relation_key` dirty.
CREATE TABLE page_computed_sources (
    property_id TEXT NOT NULL REFERENCES database_properties (id) ON DELETE CASCADE,
    relation_key TEXT NOT NULL,
    side INTEGER NOT NULL,
    PRIMARY KEY (relation_key, side, property_id)
);

-- A stored value: `value_json` as a read returns it (NULL: no value), `text_json` the JSON string
-- of its display text, which text rules and searches read (a list joined with ", "), and the keys
-- of `page_property_values`.
CREATE TABLE page_computed_values (
    page_id TEXT NOT NULL REFERENCES pages (id) ON DELETE CASCADE,
    property_id TEXT NOT NULL REFERENCES database_properties (id) ON DELETE CASCADE,
    value_json TEXT,
    text_json TEXT,
    num_key REAL,
    text_key TEXT,
    date_key INTEGER,
    date_end_key INTEGER,
    date_day INTEGER,
    epoch INTEGER NOT NULL,
    PRIMARY KEY (page_id, property_id)
);
CREATE INDEX page_computed_values_num_key ON page_computed_values (property_id, num_key, page_id);
CREATE INDEX page_computed_values_text_key ON page_computed_values (property_id, text_key, page_id);
CREATE INDEX page_computed_values_date_key ON page_computed_values (property_id, date_key, page_id);

-- The items of a list value (a rollup's texts), in list order; an item can repeat.
CREATE TABLE page_computed_items (
    page_id TEXT NOT NULL,
    property_id TEXT NOT NULL,
    position INTEGER NOT NULL,
    item TEXT NOT NULL,
    PRIMARY KEY (page_id, property_id, position),
    FOREIGN KEY (page_id, property_id) REFERENCES page_computed_values (page_id, property_id)
        ON DELETE CASCADE
);
CREATE INDEX page_computed_items_property ON page_computed_items (property_id, item, page_id);

-- Stored values that may be stale. Every mark bumps `generation`, so the job clears only the
-- marks it computed. No foreign keys: a purge marks rows inside its own cascade, and the job
-- drops marks of pages or properties that are gone.
CREATE TABLE page_computed_dirty (
    property_id TEXT NOT NULL,
    page_id TEXT NOT NULL,
    generation INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (property_id, page_id)
);

-- `INSERT INTO page_computed_marks` marks the stored values of the rows that link to the page and,
-- with `own = 1`, the page's own stored values (when `database_id` is its database).
-- Each mark reads the few sources first (`CROSS JOIN`), then the links of the page through an
-- index that leads with it. In its own order the planner scans every link of the relation once
-- per mark: a property delete over 50,000 rows took 192 s.
CREATE VIEW page_computed_marks (page_id, database_id, own) AS SELECT NULL, NULL, NULL WHERE 0;
CREATE TRIGGER page_computed_mark INSTEAD OF INSERT ON page_computed_marks
BEGIN
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT property_id, NEW.page_id FROM page_computed_properties
        WHERE NEW.own = 1 AND database_id = NEW.database_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT s.property_id, r.page_id FROM page_computed_sources s
        CROSS JOIN page_relations r INDEXED BY page_relations_related
        WHERE s.side = 0 AND r.property_id = s.relation_key AND r.related_page_id = NEW.page_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT s.property_id, r.related_page_id FROM page_computed_sources s
        CROSS JOIN page_relations r
        WHERE s.side = 1 AND r.property_id = s.relation_key AND r.page_id = NEW.page_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
END;

CREATE TRIGGER page_property_values_computed_insert AFTER INSERT ON page_property_values
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own)
        VALUES (NEW.page_id, (SELECT database_id FROM database_properties WHERE id = NEW.property_id), 1);
END;
CREATE TRIGGER page_property_values_computed_update AFTER UPDATE OF value_json ON page_property_values
    WHEN OLD.value_json IS NOT NEW.value_json
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own)
        VALUES (NEW.page_id, (SELECT database_id FROM database_properties WHERE id = NEW.property_id), 1);
END;
CREATE TRIGGER page_property_values_computed_delete AFTER DELETE ON page_property_values
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own)
        VALUES (OLD.page_id, (SELECT database_id FROM database_properties WHERE id = OLD.property_id), 1);
END;

-- A new row, a title change, a move into or out of a database: the row and the rows that link to
-- it. A trash or restore: the rows that link to it; a restore also sends the row's database back
-- to the job's full pass (the job drops the values of a row that is not live when it would mark
-- them, so a restored row may have none), which costs one write for a whole restored database
-- instead of one mark per row and property. No stored value reads the edit times or editors.
CREATE TRIGGER pages_computed_insert AFTER INSERT ON pages WHEN NEW.parent_id IS NOT NULL
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own) VALUES (NEW.id, NEW.parent_id, 1);
END;
CREATE TRIGGER pages_computed_update AFTER UPDATE OF title, parent_id ON pages
    WHEN OLD.title IS NOT NEW.title OR OLD.parent_id IS NOT NEW.parent_id
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own) VALUES (NEW.id, NEW.parent_id, 1);
END;
CREATE TRIGGER pages_computed_trash AFTER UPDATE OF deleted_at ON pages
    WHEN OLD.deleted_at IS NOT NEW.deleted_at
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own) VALUES (NEW.id, NEW.parent_id, 0);
    UPDATE page_computed_properties SET ready = 0
        WHERE NEW.deleted_at IS NULL AND database_id = NEW.parent_id AND ready = 1;
END;

-- A row that becomes a template, or a template that becomes a row.
CREATE TRIGGER database_templates_computed_insert AFTER INSERT ON database_templates
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own) VALUES (NEW.page_id, NEW.database_id, 1);
END;
CREATE TRIGGER database_templates_computed_delete AFTER DELETE ON database_templates
BEGIN
    INSERT INTO page_computed_marks (page_id, database_id, own) VALUES (OLD.page_id, OLD.database_id, 1);
END;

-- A link added, removed or moved marks the row on the property's side.
CREATE TRIGGER page_relations_computed_insert AFTER INSERT ON page_relations
BEGIN
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT property_id, CASE side WHEN 0 THEN NEW.page_id ELSE NEW.related_page_id END
        FROM page_computed_sources WHERE relation_key = NEW.property_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
END;
CREATE TRIGGER page_relations_computed_update AFTER UPDATE OF position ON page_relations
    WHEN OLD.position IS NOT NEW.position
BEGIN
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT property_id, CASE side WHEN 0 THEN NEW.page_id ELSE NEW.related_page_id END
        FROM page_computed_sources WHERE relation_key = NEW.property_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
END;
CREATE TRIGGER page_relations_computed_delete AFTER DELETE ON page_relations
BEGIN
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT property_id, CASE side WHEN 0 THEN OLD.page_id ELSE OLD.related_page_id END
        FROM page_computed_sources WHERE relation_key = OLD.property_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
END;
