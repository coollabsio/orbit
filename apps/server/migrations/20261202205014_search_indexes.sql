-- SQLite
-- Unified search: one full-text index per kind of item, each with the item's workspace inside the
-- index (column `ws`, the token `w` + the workspace id without hyphens), so a search ANDs the
-- workspace into the match instead of filtering every server-wide match afterwards. `prefix`
-- indexes make the first letters typed fast.
--
-- The indexes are contentless (`content = ''`, `contentless_delete = 1`): the text stays in its
-- table, and the server computes highlights and snippets itself. Rowids must be stable through
-- VACUUM INTO (backups): chat and mail use their INTEGER PRIMARY KEY `row_id`, pages the existing
-- `page_search_rows`, and tasks and comments get rows in `search_rows`.
--
-- The triggers below index every new and changed item at once. Items written before this
-- migration are indexed by a background job in small batches (`search_fill` holds its progress
-- per source); until a source is filled, search reads the older index (`page_search`,
-- `chat_search`, `mail_search`) or, for tasks, the old text filter. A later migration drops the
-- older indexes.
CREATE TABLE search_rows (
    id INTEGER PRIMARY KEY,
    kind TEXT NOT NULL CHECK (kind IN ('task', 'task_comment', 'page_comment')),
    item_id TEXT NOT NULL,
    UNIQUE (kind, item_id)
);

CREATE TABLE search_fill (
    source TEXT PRIMARY KEY,
    -- The last key the job indexed; '' before the first batch.
    cursor TEXT NOT NULL DEFAULT '',
    done INTEGER NOT NULL DEFAULT 0 CHECK (done IN (0, 1))
);
-- A source without older items (a new installation) is filled from the start.
INSERT INTO search_fill (source, done) VALUES
    ('tasks', CASE WHEN EXISTS (SELECT 1 FROM tasks) THEN 0 ELSE 1 END),
    ('task_comments', CASE WHEN EXISTS (SELECT 1 FROM task_comments) THEN 0 ELSE 1 END),
    ('pages', CASE WHEN EXISTS (SELECT 1 FROM pages) THEN 0 ELSE 1 END),
    ('page_comments', CASE WHEN EXISTS (SELECT 1 FROM page_comments) THEN 0 ELSE 1 END),
    ('chat', CASE WHEN EXISTS (SELECT 1 FROM chat_messages) THEN 0 ELSE 1 END),
    ('mail', CASE WHEN EXISTS (SELECT 1 FROM mail_threads) THEN 0 ELSE 1 END);

CREATE VIRTUAL TABLE search_tasks USING fts5(
    ws, title, body,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);
CREATE VIRTUAL TABLE search_task_comments USING fts5(
    ws, body,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);
CREATE VIRTUAL TABLE search_pages USING fts5(
    ws, title, body, props,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);
CREATE VIRTUAL TABLE search_page_comments USING fts5(
    ws, body,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);
CREATE VIRTUAL TABLE search_chat USING fts5(
    ws, body,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);
-- Written by the server with the thread (like `mail_search`): subject, the people of its
-- messages, and the start of their text.
CREATE VIRTUAL TABLE search_mail USING fts5(
    ws, subject, people, body,
    content = '', contentless_delete = 1,
    tokenize = 'unicode61 remove_diacritics 2', prefix = '2 3'
);

-- Tasks: title and description (its markdown copy).
CREATE TRIGGER search_tasks_insert
AFTER INSERT ON tasks
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('task', NEW.id) ON CONFLICT DO NOTHING;
    INSERT INTO search_tasks (rowid, ws, title, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'task' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.title, NEW.description
    );
END;

CREATE TRIGGER search_tasks_update
AFTER UPDATE OF title, description ON tasks
WHEN NEW.title IS NOT OLD.title OR NEW.description IS NOT OLD.description
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('task', NEW.id) ON CONFLICT DO NOTHING;
    DELETE FROM search_tasks
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'task' AND item_id = NEW.id);
    INSERT INTO search_tasks (rowid, ws, title, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'task' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.title, NEW.description
    );
END;

CREATE TRIGGER search_tasks_delete
AFTER DELETE ON tasks
BEGIN
    DELETE FROM search_tasks
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'task' AND item_id = OLD.id);
    DELETE FROM search_rows WHERE kind = 'task' AND item_id = OLD.id;
END;

-- Task comments: the markdown copy of the body.
CREATE TRIGGER search_task_comments_insert
AFTER INSERT ON task_comments
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('task_comment', NEW.id) ON CONFLICT DO NOTHING;
    INSERT INTO search_task_comments (rowid, ws, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'task_comment' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.body
    );
END;

CREATE TRIGGER search_task_comments_update
AFTER UPDATE OF body ON task_comments
WHEN NEW.body IS NOT OLD.body
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('task_comment', NEW.id) ON CONFLICT DO NOTHING;
    DELETE FROM search_task_comments
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'task_comment' AND item_id = NEW.id);
    INSERT INTO search_task_comments (rowid, ws, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'task_comment' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.body
    );
END;

CREATE TRIGGER search_task_comments_delete
AFTER DELETE ON task_comments
BEGIN
    DELETE FROM search_task_comments
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'task_comment' AND item_id = OLD.id);
    DELETE FROM search_rows WHERE kind = 'task_comment' AND item_id = OLD.id;
END;

-- Page comments: the plain text of the body ('' once deleted).
CREATE TRIGGER search_page_comments_insert
AFTER INSERT ON page_comments
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('page_comment', NEW.id) ON CONFLICT DO NOTHING;
    INSERT INTO search_page_comments (rowid, ws, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'page_comment' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.body_text
    );
END;

CREATE TRIGGER search_page_comments_update
AFTER UPDATE OF body_text ON page_comments
WHEN NEW.body_text IS NOT OLD.body_text
BEGIN
    INSERT INTO search_rows (kind, item_id) VALUES ('page_comment', NEW.id) ON CONFLICT DO NOTHING;
    DELETE FROM search_page_comments
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'page_comment' AND item_id = NEW.id);
    INSERT INTO search_page_comments (rowid, ws, body) VALUES (
        (SELECT id FROM search_rows WHERE kind = 'page_comment' AND item_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''), NEW.body_text
    );
END;

CREATE TRIGGER search_page_comments_delete
AFTER DELETE ON page_comments
BEGIN
    DELETE FROM search_page_comments
    WHERE rowid = (SELECT id FROM search_rows WHERE kind = 'page_comment' AND item_id = OLD.id);
    DELETE FROM search_rows WHERE kind = 'page_comment' AND item_id = OLD.id;
END;

-- Chat messages of kind 'message', by `row_id`.
CREATE TRIGGER search_chat_insert
AFTER INSERT ON chat_messages
WHEN NEW.kind = 'message'
BEGIN
    INSERT INTO search_chat (rowid, ws, body) VALUES (
        NEW.row_id,
        'w' || replace((SELECT workspace_id FROM chat_conversations WHERE id = NEW.conversation_id), '-', ''),
        NEW.body
    );
END;

CREATE TRIGGER search_chat_update
AFTER UPDATE OF body ON chat_messages
WHEN NEW.kind = 'message' AND NEW.body IS NOT OLD.body
BEGIN
    DELETE FROM search_chat WHERE rowid = OLD.row_id;
    INSERT INTO search_chat (rowid, ws, body) VALUES (
        NEW.row_id,
        'w' || replace((SELECT workspace_id FROM chat_conversations WHERE id = NEW.conversation_id), '-', ''),
        NEW.body
    );
END;

CREATE TRIGGER search_chat_delete
AFTER DELETE ON chat_messages
WHEN OLD.kind = 'message'
BEGIN
    DELETE FROM search_chat WHERE rowid = OLD.row_id;
END;

-- Mail threads: the server writes the rows; a thread's delete (direct, or the mailbox and
-- workspace cascades) takes its row along.
CREATE TRIGGER search_mail_delete
AFTER DELETE ON mail_threads
BEGIN
    DELETE FROM search_mail WHERE rowid = OLD.row_id;
END;

-- Pages: the triggers of `page_search` (0090) write both indexes now. They own the rows of
-- `page_search_rows`, so they are recreated rather than joined by a second set.
DROP TRIGGER page_search_insert;
DROP TRIGGER page_search_update;
DROP TRIGGER page_search_delete;

CREATE TRIGGER page_search_insert
AFTER INSERT ON pages
BEGIN
    INSERT INTO page_search_rows (page_id) VALUES (NEW.id);
    INSERT INTO page_search (rowid, title, body, props)
    VALUES (
        (SELECT id FROM page_search_rows WHERE page_id = NEW.id),
        replace(replace(NEW.title, char(2), ''), char(3), ''),
        replace(replace(NEW.content_text, char(2), ''), char(3), ''),
        replace(replace(coalesce(NEW.property_text, ''), char(2), ''), char(3), '')
    );
    INSERT INTO search_pages (rowid, ws, title, body, props)
    VALUES (
        (SELECT id FROM page_search_rows WHERE page_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''),
        NEW.title, NEW.content_text, coalesce(NEW.property_text, '')
    );
END;

CREATE TRIGGER page_search_update
AFTER UPDATE OF title, content_text, property_text ON pages
WHEN NEW.title IS NOT OLD.title OR NEW.content_text IS NOT OLD.content_text
    OR NEW.property_text IS NOT OLD.property_text
BEGIN
    UPDATE page_search
    SET title = replace(replace(NEW.title, char(2), ''), char(3), ''),
        body = replace(replace(NEW.content_text, char(2), ''), char(3), ''),
        props = replace(replace(coalesce(NEW.property_text, ''), char(2), ''), char(3), '')
    WHERE rowid = (SELECT id FROM page_search_rows WHERE page_id = NEW.id);
    DELETE FROM search_pages WHERE rowid = (SELECT id FROM page_search_rows WHERE page_id = NEW.id);
    INSERT INTO search_pages (rowid, ws, title, body, props)
    VALUES (
        (SELECT id FROM page_search_rows WHERE page_id = NEW.id),
        'w' || replace(NEW.workspace_id, '-', ''),
        NEW.title, NEW.content_text, coalesce(NEW.property_text, '')
    );
END;

CREATE TRIGGER page_search_delete
AFTER DELETE ON pages
BEGIN
    DELETE FROM page_search
    WHERE rowid = (SELECT id FROM page_search_rows WHERE page_id = OLD.id);
    DELETE FROM search_pages
    WHERE rowid = (SELECT id FROM page_search_rows WHERE page_id = OLD.id);
    DELETE FROM page_search_rows WHERE page_id = OLD.id;
END;

-- What each member opened recently, for ⌘K before typing (docs keep `page_visits`). A search
-- shows only the items the member may still open; the newest 50 per member and workspace stay.
CREATE TABLE search_visits (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('task', 'conversation', 'mail')),
    item_id TEXT NOT NULL,
    visited_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX search_visits_recent ON search_visits (workspace_id, user_id, visited_at DESC);
