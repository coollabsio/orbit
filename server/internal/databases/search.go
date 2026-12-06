package databases

import (
	"context"
	"database/sql"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Property values in docs search. pages.property_text holds a row's searchable values, one line per
// property; the page_search triggers copy it into the index. Every write that changes a value or a property's
// schema rewrites it in its own transaction.

// SearchTextBatch is how many rows one backfill transaction computes.
const SearchTextBatch = 500

// SearchLine is a (property name, text) pair.
type SearchLine struct {
	Name string
	Text string
}

// searchLines is a row's searchable values, in property order: text, URL, number, the option names of select,
// multi-select and status (a status without a value is its default option) and dates as ISO 8601. Person,
// checkbox and the computed types are left out. Line breaks become spaces.
func searchLines(properties []Property, values map[id.ID]CellValue) []SearchLine {
	var lines []SearchLine
	for _, property := range properties {
		value, ok := values[property.ID]
		var text string
		switch property.Kind.Type {
		case TypeText, TypeURL, TypeEmail, TypePhone, TypeUniqueID, TypeNumber, TypeSelect, TypeMultiSelect,
			TypeStatus, TypeDate:
			if ok {
				text = displayText(property.Kind, value)
			} else if property.Kind.Type == TypeStatus {
				found := false
				for _, option := range property.Kind.Options {
					if option.Group == GroupTodo {
						text, found = option.Name, true
						break
					}
				}
				if !found {
					continue
				}
			} else {
				continue
			}
		default:
			continue
		}
		text = strings.NewReplacer("\n", " ", "\r", " ").Replace(text)
		if text != "" {
			lines = append(lines, SearchLine{Name: property.Name, Text: text})
		}
	}
	return lines
}

// searchText is pages.property_text of a row: its search lines' text, one per line.
func searchText(properties []Property, values map[id.ID]CellValue) string {
	lines := searchLines(properties, values)
	texts := make([]string, len(lines))
	for i, line := range lines {
		texts[i] = line.Text
	}
	return strings.Join(texts, "\n")
}

// searchRows is which rows of a database to recompute: all (a schema change, trashed rows too), one row, or the
// rows not computed yet (missing, at most a batch).
type searchRows struct {
	one     *id.ID
	missing bool
}

var searchAll = searchRows{}

func searchOne(rowID id.ID) searchRows { return searchRows{one: &rowID} }

// refreshSearchText rewrites property_text of rows of databaseID from their stored values; a row whose text did
// not change is not written.
func refreshSearchText(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, properties []Property,
	rows searchRows) error {
	_, err := refreshSearchTextCount(ctx, tx, workspaceID, databaseID, properties, rows)
	return err
}

func refreshSearchTextCount(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, properties []Property,
	rows searchRows) (int, error) {
	scope := "FROM pages WHERE pages.workspace_id = $1 AND pages.parent_id = $2"
	pageSQL := "SELECT pages.id AS id, pages.property_text AS property_text " + scope
	args := []any{workspaceID, databaseID}
	switch {
	case rows.one != nil:
		pageSQL += " AND pages.id = $3"
		args = append(args, *rows.one)
	case rows.missing:
		pageSQL += " AND pages.property_text IS NULL ORDER BY pages.id LIMIT 500"
	}
	type page struct {
		id   string
		text sql.NullString
	}
	var pages []page
	if err := each(ctx, tx, pageSQL, args, func(r *sql.Rows) error {
		var p page
		if err := r.Scan(&p.id, &p.text); err != nil {
			return err
		}
		pages = append(pages, p)
		return nil
	}); err != nil {
		return 0, err
	}
	if len(pages) == 0 {
		return 0, nil
	}
	last := pages[len(pages)-1].id
	valuesSQL := "SELECT page_property_values.page_id AS page_id, page_property_values.property_id AS property_id, " +
		"page_property_values.value_json AS value_json FROM page_property_values " +
		"JOIN pages ON pages.id = page_property_values.page_id " +
		"WHERE pages.workspace_id = $1 AND pages.parent_id = $2"
	valueArgs := []any{workspaceID, databaseID}
	switch {
	case rows.one != nil:
		valuesSQL += " AND pages.id = $3"
		valueArgs = append(valueArgs, last)
	case rows.missing:
		valuesSQL += " AND pages.property_text IS NULL AND pages.id <= $3"
		valueArgs = append(valueArgs, last)
	}
	values := map[string]map[id.ID]CellValue{}
	if err := each(ctx, tx, valuesSQL, valueArgs, func(r *sql.Rows) error {
		var pageID, propertyText, valueJSON string
		if err := r.Scan(&pageID, &propertyText, &valueJSON); err != nil {
			return err
		}
		propertyID, err := parseID(propertyText)
		if err != nil {
			return err
		}
		property := findProperty(properties, propertyID)
		if property == nil {
			return nil
		}
		raw, err := decodeStored(valueJSON)
		if err != nil {
			return err
		}
		if value, err := parseValue(property.Kind, raw); err == nil && value != nil {
			if values[pageID] == nil {
				values[pageID] = map[id.ID]CellValue{}
			}
			values[pageID][propertyID] = *value
		}
		return nil
	}); err != nil {
		return 0, err
	}
	for _, p := range pages {
		text := searchText(properties, values[p.id])
		if !p.text.Valid || p.text.String != text {
			if _, err := tx.ExecContext(ctx, "UPDATE pages SET property_text = $1 WHERE id = $2", text, p.id); err != nil {
				return 0, err
			}
		}
	}
	return len(pages), nil
}

// RefreshRows computes property_text of each page in pages that is a row (others are left alone): pages that got
// their values by copy (duplicate, restore of a backup item).
func RefreshRows(ctx context.Context, tx *sql.Tx, pages []id.ID) error {
	cache := map[id.ID][]Property{}
	for _, pageID := range pages {
		var workspaceText, databaseText string
		err := tx.QueryRowContext(ctx, "SELECT pages.workspace_id AS workspace_id, parent.id AS database_id FROM pages "+
			"JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' "+
			"WHERE pages.id = $1", pageID).Scan(&workspaceText, &databaseText)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		workspaceID, err := parseID(workspaceText)
		if err != nil {
			return err
		}
		databaseID, err := parseID(databaseText)
		if err != nil {
			return err
		}
		properties, ok := cache[databaseID]
		if !ok {
			if properties, err = propertiesInTx(ctx, tx, databaseID); err != nil {
				return err
			}
			cache[databaseID] = properties
		}
		if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(pageID)); err != nil {
			return err
		}
	}
	return nil
}

// FillSearchText computes property_text of up to a batch of rows that have none, all of one database, in one
// short transaction. It returns how many rows it computed: 0 when every row has one.
func (s *Store) FillSearchText(ctx context.Context) (int, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var workspaceText, databaseText string
	err = tx.QueryRowContext(ctx, "SELECT pages.workspace_id AS workspace_id, pages.parent_id AS database_id FROM pages "+
		"JOIN pages AS parent ON parent.id = pages.parent_id AND parent.kind = 'database' "+
		"WHERE pages.property_text IS NULL LIMIT 1").Scan(&workspaceText, &databaseText)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	workspaceID, err := parseID(workspaceText)
	if err != nil {
		return 0, err
	}
	databaseID, err := parseID(databaseText)
	if err != nil {
		return 0, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return 0, err
	}
	filled, err := refreshSearchTextCount(ctx, tx, workspaceID, databaseID, properties, searchRows{missing: true})
	if err != nil {
		return 0, err
	}
	return filled, tx.Commit()
}

// RowSearchLines is the search lines of each row in rows (non-rows have none), for result snippets.
func RowSearchLines(ctx context.Context, database *db.Database, rows []id.ID) (map[id.ID][]SearchLine, error) {
	lines := map[id.ID][]SearchLine{}
	if len(rows) == 0 {
		return lines, nil
	}
	tx, err := database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	cache := map[string][]Property{}
	for _, rowID := range rows {
		var databaseText string
		err := tx.QueryRowContext(ctx, "SELECT parent.id FROM pages JOIN pages AS parent ON parent.id = pages.parent_id "+
			"AND parent.kind = 'database' WHERE pages.id = $1", rowID).Scan(&databaseText)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		properties, ok := cache[databaseText]
		if !ok {
			databaseID, err := parseID(databaseText)
			if err != nil {
				return nil, err
			}
			if properties, err = propertiesInTx(ctx, tx, databaseID); err != nil {
				return nil, err
			}
			cache[databaseText] = properties
		}
		values := map[id.ID]CellValue{}
		if err := each(ctx, tx, "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1",
			[]any{rowID}, func(r *sql.Rows) error {
				var propertyText, valueJSON string
				if err := r.Scan(&propertyText, &valueJSON); err != nil {
					return err
				}
				propertyID, err := parseID(propertyText)
				if err != nil {
					return err
				}
				property := findProperty(properties, propertyID)
				if property == nil {
					return nil
				}
				raw, err := decodeStored(valueJSON)
				if err != nil {
					return err
				}
				if value, err := parseValue(property.Kind, raw); err == nil && value != nil {
					values[propertyID] = *value
				}
				return nil
			}); err != nil {
			return nil, err
		}
		lines[rowID] = searchLines(properties, values)
	}
	return lines, tx.Commit()
}
