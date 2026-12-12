package search

// Indexes the items written before migration 20261202205014 into the unified search indexes, in batches of
// FillBatch items (fillBatchLarge docs or mail threads) per short transaction, resumable: search_fill keeps the
// last key of each source, and a batch writes an item's row again if a trigger already wrote it. New and changed
// items are indexed by the triggers (mail by the server), so a filled source stays complete. A source is done
// once a batch finds nothing after its cursor.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/searchindex"
)

// FillBatch is the items one transaction indexes, and fillBatchLarge the docs or mail threads: their text can
// be long, and the batch holds the global write lock while the database tokenizes it.
const (
	FillBatch      = 200
	fillBatchLarge = 50
)

// tableSource is a source that the triggers index from one table.
type tableSource struct {
	index searchindex.Index
	// from is the FROM and joins of the items, with the alias the expressions use.
	from string
	// key is the ordering key (unique, increasing for new rows).
	key string
	// integerKey: the key is an integer (row_id); otherwise text.
	integerKey bool
	// rowsKind is the kind of the search_rows rows the items need, or "" when rowid is the item's own.
	rowsKind string
	// rowid is the index rowid of an item, once its search_rows row exists.
	rowid     string
	workspace string
	// texts has one expression for each text column of the index.
	texts []string
	// only: only these items.
	only string
	// batch is the items of one transaction.
	batch int
}

var tableSources = []tableSource{
	{index: searchindex.Tasks, from: "tasks AS item", key: "item.id", rowsKind: "task",
		rowid:     "(SELECT id FROM search_rows WHERE kind = 'task' AND item_id = item.id)",
		workspace: "item.workspace_id", texts: []string{"item.title", "item.description"}, only: "1 = 1"},
	{index: searchindex.TaskComments, from: "task_comments AS item", key: "item.id", rowsKind: "task_comment",
		rowid:     "(SELECT id FROM search_rows WHERE kind = 'task_comment' AND item_id = item.id)",
		workspace: "item.workspace_id", texts: []string{"item.body"}, only: "1 = 1"},
	{index: searchindex.PageComments, from: "page_comments AS item", key: "item.id", rowsKind: "page_comment",
		rowid:     "(SELECT id FROM search_rows WHERE kind = 'page_comment' AND item_id = item.id)",
		workspace: "item.workspace_id", texts: []string{"item.body_text"}, only: "1 = 1"},
	{index: searchindex.Pages,
		from: "pages AS item JOIN page_search_rows AS page_row ON page_row.page_id = item.id", key: "item.id",
		rowid: "page_row.id", workspace: "item.workspace_id",
		texts: []string{"item.title", "item.content_text", "coalesce(item.property_text, '')"}, only: "1 = 1",
		batch: fillBatchLarge},
	{index: searchindex.Chat,
		from: "chat_messages AS item JOIN chat_conversations AS conversation " +
			"ON conversation.id = item.conversation_id", key: "item.row_id", integerKey: true,
		rowid: "item.row_id", workspace: "conversation.workspace_id", texts: []string{"item.body"},
		only: "item.kind = 'message'"},
}

// FillBatchOnce indexes the next batch of the first source that is not done. It returns how many items it
// indexed: 0 when every source is done, so a caller repeats until then.
func FillBatchOnce(ctx context.Context, database *db.Database) (int, error) {
	rows, err := database.Pool().QueryContext(ctx, "SELECT source FROM search_fill WHERE done = 0 ORDER BY source")
	if err != nil {
		return 0, err
	}
	var pending []string
	for rows.Next() {
		var source string
		if err := rows.Scan(&source); err != nil {
			rows.Close()
			return 0, err
		}
		pending = append(pending, source)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, source := range pending {
		var indexed int
		if source == "mail" {
			indexed, err = fillMail(ctx, database)
		} else if table := findTable(source); table != nil {
			indexed, err = fillTable(ctx, database, *table)
		} else {
			// A source this binary does not know (a newer server added it): leave it to that one.
			continue
		}
		if err != nil {
			return 0, err
		}
		if indexed > 0 {
			return indexed, nil
		}
	}
	return 0, nil
}

// FillAll indexes batches until every source is done.
func FillAll(ctx context.Context, database *db.Database) error {
	for {
		indexed, err := FillBatchOnce(ctx, database)
		if err != nil || indexed == 0 {
			return err
		}
	}
}

func findTable(source string) *tableSource {
	for i := range tableSources {
		if tableSources[i].index.Source == source {
			return &tableSources[i]
		}
	}
	return nil
}

// fillCursor is the cursor of source, or false when it is done.
func fillCursor(ctx context.Context, tx *sql.Tx, source string) (string, bool, error) {
	var cursor string
	err := tx.QueryRowContext(ctx, "SELECT cursor FROM search_fill WHERE source = $1 AND done = 0", source).
		Scan(&cursor)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return cursor, err == nil, err
}

// advance moves source's cursor, or marks it done when cursor is nil.
func advance(ctx context.Context, tx *sql.Tx, source string, cursor *string) error {
	var err error
	if cursor != nil {
		_, err = tx.ExecContext(ctx, "UPDATE search_fill SET cursor = $1 WHERE source = $2", *cursor, source)
	} else {
		_, err = tx.ExecContext(ctx, "UPDATE search_fill SET done = 1 WHERE source = $1", source)
	}
	return err
}

// keyValue is a key to bind: an integer key parsed, a text key as is. A key that does not parse is an error,
// so a damaged cursor stops the fill instead of skipping to the end and marking the source done.
func keyValue(table tableSource, value string) (any, error) {
	if !table.integerKey {
		return value, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("search fill %s: bad key %q: %w", table.index.Source, value, err)
	}
	return parsed, nil
}

// pushAfter appends `key > after` (nothing before the first batch, when after is nil).
func pushAfter(sql *db.SqlBuilder, table tableSource, after any) {
	if after == nil {
		return
	}
	sql.Push(" AND " + table.key + " > ").PushBind(after)
}

func fillTable(ctx context.Context, database *db.Database, table tableSource) (int, error) {
	// Several workspaces at once: the global scope (AGENTS.md write locks).
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	cursor, ok, err := fillCursor(ctx, tx, table.index.Source)
	if err != nil || !ok {
		return 0, err
	}
	// '' is the cursor before the first batch.
	var after any
	if cursor != "" {
		if after, err = keyValue(table, cursor); err != nil {
			return 0, err
		}
	}
	keyText := table.key
	if table.integerKey {
		keyText = "CAST(" + table.key + " AS TEXT)"
	}
	keys := db.NewSqlBuilder("SELECT " + keyText + " AS item_key FROM " + table.from + " WHERE " + table.only)
	pushAfter(keys, table, after)
	size := table.batch
	if size == 0 {
		size = FillBatch
	}
	keys.Push(" ORDER BY " + table.key + " LIMIT " + strconv.Itoa(size))
	rows, err := tx.QueryContext(ctx, keys.SQL(), keys.Args()...)
	if err != nil {
		return 0, err
	}
	var batch []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, key)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		if err := advance(ctx, tx, table.index.Source, nil); err != nil {
			return 0, err
		}
		return 0, tx.Commit()
	}
	last := batch[len(batch)-1]
	lastValue, err := keyValue(table, last)
	if err != nil {
		return 0, err
	}
	// The items of the batch: after the cursor, up to and including last.
	inRange := func(sql *db.SqlBuilder) {
		sql.Push(" WHERE " + table.only)
		pushAfter(sql, table, after)
		sql.Push(" AND " + table.key + " <= ").PushBind(lastValue)
	}
	exec := func(sql *db.SqlBuilder) error {
		_, err := tx.ExecContext(ctx, sql.SQL(), sql.Args()...)
		return err
	}
	if table.rowsKind != "" {
		insertRows := db.NewSqlBuilder("INSERT INTO search_rows (kind, item_id) SELECT ")
		insertRows.PushBind(table.rowsKind).Push(", " + table.key + " FROM " + table.from)
		inRange(insertRows)
		insertRows.Push(" ON CONFLICT DO NOTHING")
		if err := exec(insertRows); err != nil {
			return 0, err
		}
	}
	columns := strings.Join(table.index.Columns, ", ")
	texts := strings.Join(table.texts, ", ")
	if database.Backend() == db.Sqlite {
		remove := db.NewSqlBuilder("DELETE FROM " + table.index.Table + " WHERE rowid IN (SELECT " + table.rowid +
			" FROM " + table.from)
		inRange(remove)
		remove.Push(")")
		if err := exec(remove); err != nil {
			return 0, err
		}
		insert := db.NewSqlBuilder("INSERT INTO " + table.index.Table + " (rowid, ws, " + columns + ") SELECT " +
			table.rowid + ", 'w' || replace(" + table.workspace + ", '-', ''), " + texts + " FROM " + table.from)
		inRange(insert)
		if err := exec(insert); err != nil {
			return 0, err
		}
	} else {
		updates := make([]string, 0, len(table.index.Columns))
		for _, column := range table.index.Columns {
			updates = append(updates, column+" = EXCLUDED."+column)
		}
		insert := db.NewSqlBuilder("INSERT INTO " + table.index.Table + " (rowid, workspace_id, " + columns +
			") SELECT " + table.rowid + ", " + table.workspace + ", " + texts + " FROM " + table.from)
		inRange(insert)
		insert.Push(" ON CONFLICT (rowid) DO UPDATE SET " + strings.Join(updates, ", "))
		if err := exec(insert); err != nil {
			return 0, err
		}
	}
	if err := advance(ctx, tx, table.index.Source, &last); err != nil {
		return 0, err
	}
	return len(batch), tx.Commit()
}

// fillMail indexes mail threads: the server computes a thread's text (mailstore.IndexThread), one thread at a
// time.
func fillMail(ctx context.Context, database *db.Database) (int, error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // a no-op after Commit
	cursor, ok, err := fillCursor(ctx, tx, "mail")
	if err != nil || !ok {
		return 0, err
	}
	// '' is the cursor before the first batch; a cursor that does not parse stops the fill (see keyValue).
	after := int64(0)
	if cursor != "" {
		if after, err = strconv.ParseInt(cursor, 10, 64); err != nil {
			return 0, fmt.Errorf("search fill mail: bad key %q: %w", cursor, err)
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT row_id, id FROM mail_threads WHERE row_id > $1 ORDER BY row_id LIMIT $2",
		after, int64(fillBatchLarge))
	if err != nil {
		return 0, err
	}
	type thread struct {
		rowID int64
		id    id.ID
	}
	var threads []thread
	for rows.Next() {
		var t thread
		if err := rows.Scan(&t.rowID, &t.id); err != nil {
			rows.Close()
			return 0, err
		}
		threads = append(threads, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(threads) == 0 {
		if err := advance(ctx, tx, "mail", nil); err != nil {
			return 0, err
		}
		return 0, tx.Commit()
	}
	for _, t := range threads {
		if err := mailstore.IndexThread(ctx, tx, database.Backend(), t.id); err != nil {
			return 0, err
		}
	}
	last := strconv.FormatInt(threads[len(threads)-1].rowID, 10)
	if err := advance(ctx, tx, "mail", &last); err != nil {
		return 0, err
	}
	return len(threads), tx.Commit()
}
