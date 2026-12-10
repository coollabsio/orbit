-- Postgres: the same change as apps/server/migrations/20261209081759_computed_values.sql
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
    epoch BIGINT NOT NULL,
    ready BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX page_computed_properties_database ON page_computed_properties (database_id);

-- The relations whose links feed a stored value: a change of a linked row (or of a link) marks
-- the rows on `side` (0: `page_id`, 1: `related_page_id`) of `relation_key` dirty.
CREATE TABLE page_computed_sources (
    property_id TEXT NOT NULL REFERENCES database_properties (id) ON DELETE CASCADE,
    relation_key TEXT NOT NULL,
    side BIGINT NOT NULL,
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
    num_key DOUBLE PRECISION,
    text_key TEXT,
    date_key BIGINT,
    date_end_key BIGINT,
    date_day BIGINT,
    epoch BIGINT NOT NULL,
    PRIMARY KEY (page_id, property_id)
);
CREATE INDEX page_computed_values_num_key ON page_computed_values (property_id, num_key, page_id);
CREATE INDEX page_computed_values_text_key ON page_computed_values (property_id, text_key, page_id);
CREATE INDEX page_computed_values_date_key ON page_computed_values (property_id, date_key, page_id);

-- The items of a list value (a rollup's texts), in list order; an item can repeat.
CREATE TABLE page_computed_items (
    page_id TEXT NOT NULL,
    property_id TEXT NOT NULL,
    position BIGINT NOT NULL,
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
    generation BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (property_id, page_id)
);

-- Marks the stored values of the rows that link to the page and, with `own`, the page's own stored
-- values (when `mark_database` is its database).
CREATE FUNCTION page_computed_mark(mark_page TEXT, mark_database TEXT, own BOOLEAN) RETURNS void
LANGUAGE plpgsql AS $$
BEGIN
    IF own THEN
        INSERT INTO page_computed_dirty (property_id, page_id)
            SELECT property_id, mark_page FROM page_computed_properties WHERE database_id = mark_database
            ON CONFLICT (property_id, page_id)
            DO UPDATE SET generation = page_computed_dirty.generation + 1;
    END IF;
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT s.property_id, r.page_id FROM page_computed_sources s
        JOIN page_relations r ON r.property_id = s.relation_key AND r.related_page_id = mark_page
        WHERE s.side = 0
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT s.property_id, r.related_page_id FROM page_computed_sources s
        JOIN page_relations r ON r.property_id = s.relation_key AND r.page_id = mark_page
        WHERE s.side = 1
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
END;
$$;

CREATE FUNCTION page_property_values_computed_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM page_computed_mark(OLD.page_id,
            (SELECT database_id FROM database_properties WHERE id = OLD.property_id), TRUE);
    ELSE
        PERFORM page_computed_mark(NEW.page_id,
            (SELECT database_id FROM database_properties WHERE id = NEW.property_id), TRUE);
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER page_property_values_computed_write
    AFTER INSERT OR DELETE ON page_property_values
    FOR EACH ROW EXECUTE FUNCTION page_property_values_computed_fn();
CREATE TRIGGER page_property_values_computed_update
    AFTER UPDATE OF value_json ON page_property_values
    FOR EACH ROW WHEN (OLD.value_json IS DISTINCT FROM NEW.value_json)
    EXECUTE FUNCTION page_property_values_computed_fn();

-- A new row, a title change, a move into or out of a database: the row and the rows that link to
-- it. A trash or restore: the rows that link to it; a restore also sends the row's database back
-- to the job's full pass (the job drops the values of a row that is not live when it would mark
-- them, so a restored row may have none), which costs one write for a whole restored database
-- instead of one mark per row and property. No stored value reads the edit times or editors.
CREATE FUNCTION pages_computed_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM page_computed_mark(NEW.id, NEW.parent_id, TRUE);
    RETURN NULL;
END;
$$;
CREATE TRIGGER pages_computed_insert
    AFTER INSERT ON pages
    FOR EACH ROW WHEN (NEW.parent_id IS NOT NULL)
    EXECUTE FUNCTION pages_computed_fn();
CREATE TRIGGER pages_computed_update
    AFTER UPDATE OF title, parent_id ON pages
    FOR EACH ROW WHEN (OLD.title IS DISTINCT FROM NEW.title
        OR OLD.parent_id IS DISTINCT FROM NEW.parent_id)
    EXECUTE FUNCTION pages_computed_fn();
CREATE FUNCTION pages_computed_trash_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM page_computed_mark(NEW.id, NEW.parent_id, FALSE);
    IF NEW.deleted_at IS NULL THEN
        UPDATE page_computed_properties SET ready = 0
            WHERE database_id = NEW.parent_id AND ready = 1;
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER pages_computed_trash
    AFTER UPDATE OF deleted_at ON pages
    FOR EACH ROW WHEN (OLD.deleted_at IS DISTINCT FROM NEW.deleted_at)
    EXECUTE FUNCTION pages_computed_trash_fn();

-- A row that becomes a template, or a template that becomes a row.
CREATE FUNCTION database_templates_computed_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        PERFORM page_computed_mark(OLD.page_id, OLD.database_id, TRUE);
    ELSE
        PERFORM page_computed_mark(NEW.page_id, NEW.database_id, TRUE);
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER database_templates_computed
    AFTER INSERT OR DELETE ON database_templates
    FOR EACH ROW EXECUTE FUNCTION database_templates_computed_fn();

-- A link added, removed or moved marks the row on the property's side.
CREATE FUNCTION page_relations_computed_fn() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    link page_relations;
BEGIN
    IF TG_OP = 'DELETE' THEN
        link := OLD;
    ELSE
        link := NEW;
    END IF;
    INSERT INTO page_computed_dirty (property_id, page_id)
        SELECT property_id, CASE side WHEN 0 THEN link.page_id ELSE link.related_page_id END
        FROM page_computed_sources WHERE relation_key = link.property_id
        ON CONFLICT (property_id, page_id)
        DO UPDATE SET generation = page_computed_dirty.generation + 1;
    RETURN NULL;
END;
$$;
CREATE TRIGGER page_relations_computed_write
    AFTER INSERT OR DELETE ON page_relations
    FOR EACH ROW EXECUTE FUNCTION page_relations_computed_fn();
CREATE TRIGGER page_relations_computed_update
    AFTER UPDATE OF position ON page_relations
    FOR EACH ROW WHEN (OLD.position IS DISTINCT FROM NEW.position)
    EXECUTE FUNCTION page_relations_computed_fn();
