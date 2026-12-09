package databases

// The one writer of page_property_values and page_property_items (spec 5.3a, 9.17): every insert or update stores
// the value with its sort and filter keys, so the two cannot differ (TestOnlyCellsWritesValueRows). The job
// docs.cell_keys fills the keys of rows written before them.

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// keysVersion is the version of the key rules below. A change of the rules ships with a migration that sets
// keys_version (and pages.title_key) to NULL, so docs.cell_keys rewrites every key.
const keysVersion int64 = 1

const (
	// cellBatch: value rows per transaction of docs.cell_keys and per multi-row insert (12 bound values each).
	cellBatch = 200
	// itemBatch: item rows per multi-row insert (4 bound values each).
	itemBatch = 500
	// textKeyDigits: a digit run of a text key is padded on the left to this many digits. A run of sortText has
	// at most sortTextRunes digits, so every run fits and no two numbers compare by their first digit.
	textKeyDigits = sortTextRunes
)

const valueColumns = "page_id, property_id, workspace_id, value_json, updated_by, updated_at, num_key, text_key, " +
	"date_key, date_end_key, date_day, keys_version"

// cellKeys is what a stored value sorts, filters and groups by: the key columns of its page_property_values row
// (nil is NULL) and, for a multi-value cell, its page_property_items in list order. It does not depend on the
// property's config: a select or status keeps its option id, which a query orders by the config.
type cellKeys struct {
	num     *float64 // number, unique id, ticked checkbox (1)
	text    *string  // TextKey of a text, URL, email or phone; the option id of a select or status
	date    *int64   // Unix ms of a date's start: a time is its UTC time, a day its UTC midnight
	dateEnd *int64
	dateDay *int64   // 1 for a day, 0 for a time
	items   []string // multi-select option ids, person ids, file ids
}

func keysOf(value CellValue) cellKeys {
	var keys cellKeys
	switch value.Kind {
	case CellNumber:
		keys.num = &value.Number
	case CellUniqueID:
		number := float64(value.UniqueID)
		keys.num = &number
	case CellChecked:
		one := 1.0
		keys.num = &one
	case CellText, CellURL:
		text := TextKey(value.Text)
		keys.text = &text
	case CellChoice:
		keys.text = &value.Text
	case CellDate:
		start, ok := unixMillis(value.Date.Start)
		if !ok {
			return cellKeys{}
		}
		var day int64
		if !value.Date.Start.Moment {
			day = 1
		}
		keys.date, keys.dateDay = &start, &day
		if value.Date.End != nil {
			end, ok := unixMillis(*value.Date.End)
			if !ok {
				return cellKeys{}
			}
			keys.dateEnd = &end
		}
	case CellChoices:
		keys.items = value.Choices
	case CellPeople:
		keys.items = idStrings(value.People)
	case CellFiles:
		for _, file := range value.Files {
			keys.items = append(keys.items, file.FileID.String())
		}
	case CellPages:
		// Relations live in page_relations.
	}
	return keys
}

// storedKeys is the keys of a stored value_json under a property of kind; ok false when it does not parse as a
// value of that kind.
func storedKeys(kind PropertyKind, valueJSON string) (cellKeys, bool) {
	raw, err := decodeStored(valueJSON)
	if err != nil {
		return cellKeys{}, false
	}
	value, err := parseValue(kind, raw)
	if err != nil || value == nil {
		return cellKeys{}, false
	}
	return keysOf(*value), true
}

// args binds num_key, text_key, date_key, date_end_key, date_day, keys_version.
func (k cellKeys) args() []any {
	return []any{nullable(k.num), nullable(k.text), nullable(k.date), nullable(k.dateEnd), nullable(k.dateDay),
		keysVersion}
}

func nullable[T any](value *T) any {
	if value == nil {
		return nil
	}
	return *value
}

func unixMillis(point DatePoint) (int64, bool) {
	layout := time.DateOnly
	if point.Moment {
		layout = time.RFC3339Nano
	}
	at, err := time.Parse(layout, point.Text)
	if err != nil {
		return 0, false
	}
	return at.UnixMilli(), true
}

// TextKey is the stored sort key of a text (text_key, pages.title_key): sortText(text), the part the memory
// engine compares, in lower case, with each digit run written without its leading zeros and padded on the left to
// textKeyDigits digits. Byte order of two keys is compareText order of the two sortTexts, so the SQL and memory
// engines give one order. NUL becomes U+FFFD, which Postgres can store; such a text sorts as if it held U+FFFD.
func TextKey(text string) string {
	text = sortText(text)
	var key strings.Builder
	for text != "" {
		if isASCIIDigit(rune(text[0])) {
			var run string
			run, text = digitRun(text)
			run = strings.TrimLeft(run, "0")
			key.WriteString(strings.Repeat("0", textKeyDigits-len(run)))
			key.WriteString(run)
			continue
		}
		r, size := utf8.DecodeRuneInString(text)
		text = text[size:]
		if r == 0 {
			r = utf8.RuneError
		}
		key.WriteString(strings.ToLower(string(r)))
	}
	return key.String()
}

// newCell is a value row for insertCells.
type newCell struct {
	page, property string
	valueJSON      string
	keys           cellKeys
}

func newCellOf(page string, propertyID id.ID, value CellValue) newCell {
	return newCell{page: page, property: propertyID.String(), valueJSON: value.StoredJSON(), keys: keysOf(value)}
}

// upsertValue writes value (insert or replace) and stamps who changed it.
func upsertValue(ctx context.Context, tx *sql.Tx, workspaceID id.ID, row string, propertyID id.ID, value CellValue,
	actorID id.ID, now timestamp.Millis) error {
	keys := keysOf(value)
	args := append([]any{row, propertyID, workspaceID, value.StoredJSON(), actorID, now}, keys.args()...)
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_property_values ("+valueColumns+") VALUES ($1, $2, $3, $4, "+
		"$5, $6, $7, $8, $9, $10, $11, $12) ON CONFLICT (page_id, property_id) DO UPDATE SET value_json = "+
		"excluded.value_json, updated_by = excluded.updated_by, updated_at = excluded.updated_at, num_key = "+
		"excluded.num_key, text_key = excluded.text_key, date_key = excluded.date_key, date_end_key = "+
		"excluded.date_end_key, date_day = excluded.date_day, keys_version = excluded.keys_version",
		args...); err != nil {
		return err
	}
	return replaceItems(ctx, tx, row, propertyID.String(), keys.items)
}

// updateValue replaces a stored value without touching who changed it last (conversions, option removal, file
// remaps). A row without the value stays without it.
func updateValue(ctx context.Context, tx *sql.Tx, row string, propertyID id.ID, value CellValue) error {
	valueJSON := value.StoredJSON()
	return writeKeys(ctx, tx, row, propertyID.String(), &valueJSON, keysOf(value))
}

func deleteValue(ctx context.Context, tx *sql.Tx, row string, propertyID id.ID) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM page_property_values WHERE page_id = $1 AND property_id = $2", row,
		propertyID)
	return err
}

// writeKeys sets the keys (and the value, unless valueJSON is nil) of one stored value row and replaces its items.
func writeKeys(ctx context.Context, tx *sql.Tx, row, property string, valueJSON *string, keys cellKeys) error {
	query := db.NewSqlBuilder("UPDATE page_property_values SET ")
	if valueJSON != nil {
		query.Push("value_json = ").PushBind(*valueJSON).Push(", ")
	}
	columns := []string{"num_key", "text_key", "date_key", "date_end_key", "date_day", "keys_version"}
	for i, value := range keys.args() {
		if i > 0 {
			query.Push(", ")
		}
		query.Push(columns[i] + " = ").PushBind(value)
	}
	query.Push(" WHERE page_id = ").PushBind(row).Push(" AND property_id = ").PushBind(property)
	result, err := tx.ExecContext(ctx, query.SQL(), query.Args()...)
	if err != nil {
		return err
	}
	if updated, err := result.RowsAffected(); err != nil || updated == 0 {
		return err
	}
	return replaceItems(ctx, tx, row, property, keys.items)
}

// insertCells inserts new value rows (none may exist yet) and their items with multi-row statements.
func insertCells(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, now timestamp.Millis,
	cells []newCell) error {
	workspace, actor := workspaceID.String(), actorID.String()
	var items []cellItem
	for chunk := range slices.Chunk(cells, cellBatch) {
		query := db.NewSqlBuilder("INSERT INTO page_property_values (" + valueColumns + ") VALUES ")
		for i, cell := range chunk {
			if i > 0 {
				query.Push(", ")
			}
			query.Push("(").PushBind(cell.page).Push(", ").PushBind(cell.property).Push(", ").PushBind(workspace)
			query.Push(", ").PushBind(cell.valueJSON).Push(", ").PushBind(actor).Push(", ").PushBind(int64(now))
			for _, value := range cell.keys.args() {
				query.Push(", ").PushBind(value)
			}
			query.Push(")")
			for position, item := range cell.keys.items {
				items = append(items, cellItem{cell.page, cell.property, item, int64(position)})
			}
		}
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return err
		}
	}
	return insertItems(ctx, tx, items)
}

// insertStoredValues inserts value rows from stored value_json, with the keys under each property's kind in the
// transaction (copies and restores; the properties are written first). A value that does not parse gets no keys.
func insertStoredValues(ctx context.Context, tx *sql.Tx, workspaceID, actorID id.ID, now timestamp.Millis,
	values []StoredValue) error {
	kinds := map[id.ID]PropertyKind{}
	var missing []id.ID
	for _, value := range values {
		if _, ok := kinds[value.PropertyID]; !ok {
			kinds[value.PropertyID] = PropertyKind{}
			missing = append(missing, value.PropertyID)
		}
	}
	for chunk := range slices.Chunk(missing, itemBatch) {
		query := db.NewSqlBuilder("SELECT id, name, type, config_json, position FROM database_properties WHERE id IN (")
		separated := query.Separated(", ")
		for _, propertyID := range chunk {
			separated.PushBind(propertyID)
		}
		query.Push(")")
		if err := each(ctx, tx, query.SQL(), query.Args(), func(rows *sql.Rows) error {
			var propertyID, name, propertyType, config string
			var position int64
			if err := rows.Scan(&propertyID, &name, &propertyType, &config, &position); err != nil {
				return err
			}
			property, err := PropertyFromStored(propertyID, name, propertyType, config, position)
			if err != nil {
				return err
			}
			kinds[property.ID] = property.Kind
			return nil
		}); err != nil {
			return err
		}
	}
	cells := make([]newCell, len(values))
	for i, value := range values {
		keys, _ := storedKeys(kinds[value.PropertyID], value.ValueJSON)
		cells[i] = newCell{page: value.PageID.String(), property: value.PropertyID.String(),
			valueJSON: value.ValueJSON, keys: keys}
	}
	return insertCells(ctx, tx, workspaceID, actorID, now, cells)
}

// copyPageValues copies every value of from, with its keys and items, to the new page to.
func copyPageValues(ctx context.Context, tx *sql.Tx, from, to, actorID id.ID, now timestamp.Millis) error {
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_property_values ("+valueColumns+") SELECT $1, property_id, "+
		"workspace_id, value_json, $2, $3, num_key, text_key, date_key, date_end_key, date_day, keys_version "+
		"FROM page_property_values WHERE page_id = $4", to, actorID, now, from); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO page_property_items (page_id, property_id, item, position) "+
		"SELECT $1, property_id, item, position FROM page_property_items WHERE page_id = $2", to, from)
	return err
}

type cellItem struct {
	page, property, item string
	position             int64
}

func replaceItems(ctx context.Context, tx *sql.Tx, row, property string, items []string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM page_property_items WHERE page_id = $1 AND property_id = $2", row,
		property); err != nil {
		return err
	}
	list := make([]cellItem, len(items))
	for position, item := range items {
		list[position] = cellItem{row, property, item, int64(position)}
	}
	return insertItems(ctx, tx, list)
}

func insertItems(ctx context.Context, tx *sql.Tx, items []cellItem) error {
	for chunk := range slices.Chunk(items, itemBatch) {
		query := db.NewSqlBuilder("INSERT INTO page_property_items (page_id, property_id, item, position) VALUES ")
		for i, item := range chunk {
			if i > 0 {
				query.Push(", ")
			}
			query.Push("(").PushBind(item.page).Push(", ").PushBind(item.property).Push(", ").PushBind(item.item)
			query.Push(", ").PushBind(item.position).Push(")")
		}
		if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
			return err
		}
	}
	return nil
}

// keysReady is whether every value of the live rows of databaseID has keys of keysVersion and every live row a
// title key, so a query may read the keys. Both probe a partial index of the rows without keys. As
// property_id IN (…), the value probe is one index lookup per property; SQLite names the index, because
// statistics taken before the job filled the keys lead it to read each property's values instead (Rust d307d0ad:
// 85 ms at 50,000 rows, not 0.1 ms).
func keysReady(ctx context.Context, q db.Querier, backend db.Backend, databaseID id.ID) (bool, error) {
	var missing db.Flag
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM page_property_values"+
		indexedBy(backend, "page_property_values_keys_missing")+" JOIN pages ON pages.id = page_property_values.page_id "+
		"WHERE page_property_values.property_id IN (SELECT id FROM database_properties WHERE database_id = $1) "+
		"AND page_property_values.keys_version IS NULL AND pages.deleted_at IS NULL AND "+notTemplate+")",
		databaseID).Scan(&missing); err != nil || missing {
		return false, err
	}
	if err := q.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pages WHERE parent_id = $1 AND title_key IS NULL "+
		"AND deleted_at IS NULL AND "+notTemplate+")", databaseID).Scan(&missing); err != nil {
		return false, err
	}
	return !bool(missing), nil
}

// indexedBy names a partial index of the rows without keys on SQLite. Without it SQLite walks the rows that
// already have keys, so each batch of the job takes longer than the one before.
func indexedBy(backend db.Backend, index string) string {
	if backend == db.Sqlite {
		return " INDEXED BY " + index
	}
	return ""
}

// CellKeysJob writes the keys of value rows and page titles that have none (written before keys, or restored from
// an older backup), cellBatch per workspace transaction. A schedule runs it at startup, then hourly.
const CellKeysJob = "docs.cell_keys"

// CellKeysKind runs one job at a time on the cluster.
func CellKeysKind() jobs.JobKind { return jobs.NewJobKind(CellKeysJob).WithConcurrencyLimit(1) }

// RunCellKeysJob fills keys until none is missing. A rerun after a stop goes on where it stopped.
func (s *Store) RunCellKeysJob(ctx context.Context) error {
	for {
		filled, err := s.FillCellKeys(ctx)
		if err != nil || filled == 0 {
			return err
		}
	}
}

// FillCellKeys is one round of docs.cell_keys: keys for up to cellBatch value rows of one database, else title
// keys for up to cellBatch pages of one workspace. It returns how many it wrote; 0 when none is left.
func (s *Store) FillCellKeys(ctx context.Context) (int, error) {
	filled, err := s.fillValueKeys(ctx)
	if err != nil || filled > 0 {
		return filled, err
	}
	return s.fillTitleKeys(ctx)
}

func (s *Store) fillValueKeys(ctx context.Context) (int, error) {
	index := indexedBy(s.db.Backend(), "page_property_values_keys_missing")
	var workspaceText, databaseText string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT database_properties.workspace_id, database_properties.database_id "+
		"FROM page_property_values"+index+" JOIN database_properties ON database_properties.id = "+
		"page_property_values.property_id WHERE page_property_values.keys_version IS NULL LIMIT 1").
		Scan(&workspaceText, &databaseText)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	databaseID, err := parseID(databaseText)
	if err != nil {
		return 0, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	type stored struct{ page, property, valueJSON string }
	var batch []stored
	if err := each(ctx, tx, "SELECT page_property_values.page_id, page_property_values.property_id, "+
		"page_property_values.value_json FROM page_property_values"+index+" WHERE page_property_values.property_id "+
		"IN (SELECT id FROM database_properties WHERE database_id = $1) AND page_property_values.keys_version IS NULL "+
		"LIMIT $2", []any{databaseID, cellBatch}, func(rows *sql.Rows) error {
		var item stored
		if err := rows.Scan(&item.page, &item.property, &item.valueJSON); err != nil {
			return err
		}
		batch = append(batch, item)
		return nil
	}); err != nil {
		return 0, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return 0, err
	}
	kinds := make(map[string]PropertyKind, len(properties))
	for _, property := range properties {
		kinds[property.ID.String()] = property.Kind
	}
	for _, item := range batch {
		keys, ok := storedKeys(kinds[item.property], item.valueJSON)
		if !ok {
			slog.Warn("a stored database value does not parse for its property: it gets no sort key",
				"page_id", item.page, "property_id", item.property)
		}
		if err := writeKeys(ctx, tx, item.page, item.property, nil, keys); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}

func (s *Store) fillTitleKeys(ctx context.Context) (int, error) {
	index := indexedBy(s.db.Backend(), "pages_title_key_missing")
	var workspaceText string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT workspace_id FROM pages"+index+" WHERE title_key IS NULL LIMIT 1").
		Scan(&workspaceText)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceText)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	type page struct{ id, title string }
	var batch []page
	if err := each(ctx, tx, "SELECT id, title FROM pages"+index+" WHERE workspace_id = $1 AND title_key IS NULL "+
		"LIMIT $2", []any{workspaceText, cellBatch}, func(rows *sql.Rows) error {
		var item page
		if err := rows.Scan(&item.id, &item.title); err != nil {
			return err
		}
		batch = append(batch, item)
		return nil
	}); err != nil {
		return 0, err
	}
	for _, item := range batch {
		if _, err := tx.ExecContext(ctx, "UPDATE pages SET title_key = $1 WHERE id = $2 AND title = $3",
			TextKey(item.title), item.id, item.title); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit()
}
