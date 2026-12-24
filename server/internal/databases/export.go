package databases

// Database export (markdown table, property list and CSV): what a
// page export reads of a database and how it writes it.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ExportDatabase is a database a page export shows. The export package's Database interface has its methods.
type ExportDatabase struct {
	Properties []Property
	// The first of the database's own views.
	View *DatabaseView
	// The first view of each requested linked view block.
	LinkViews map[id.ID]DatabaseView
	// Live rows in manual order.
	Rows []ExportRow
}

type ExportRow struct {
	ID        id.ID
	Title     string
	CreatedAt timestamp.Millis
	CreatedBy id.ID
	UpdatedAt timestamp.Millis
	UpdatedBy id.ID
	Values    map[id.ID]CellValue
	// Display text of computed cells (relations: titles the actor can read; rollups and formulas).
	Computed map[id.ID]string
}

// ExportData reads the databases in wanted (database id → the linked view blocks
// whose first view is needed), read for scope. The caller checked that the actor sees them; ids that are not
// live databases are left out.
func ExportData(ctx context.Context, database *db.Database, wanted map[id.ID]map[id.ID]bool,
	scope ComputeScope) (map[id.ID]*ExportDatabase, error) {
	out := make(map[id.ID]*ExportDatabase, len(wanted))
	if len(wanted) == 0 {
		return out, nil
	}
	tx, err := database.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// The batches below read one snapshot (SQLite's read transaction already does).
	if database.Backend() == db.Postgres {
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
			return nil, err
		}
	}
	for databaseID, links := range wanted {
		exported, err := exportOne(ctx, tx, scope, databaseID, links)
		if err != nil {
			return nil, err
		}
		if exported != nil {
			out[databaseID] = exported
		}
	}
	return out, nil
}

func exportOne(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID,
	links map[id.ID]bool) (*ExportDatabase, error) {
	var workspaceID id.ID
	err := tx.QueryRowContext(ctx, "SELECT workspace_id FROM pages WHERE id = $1 AND kind = 'database' "+
		"AND deleted_at IS NULL", databaseID).Scan(&workspaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return nil, err
	}
	// The view with the lowest position; the first of equals, as min_by_key.
	first := func(set viewSet) (*DatabaseView, error) {
		views, err := viewsInTx(ctx, tx, databaseID, set, properties)
		if err != nil || len(views) == 0 {
			return nil, err
		}
		best := views[0]
		for _, view := range views[1:] {
			if view.Position < best.Position {
				best = view
			}
		}
		return &best, nil
	}
	exported := &ExportDatabase{Properties: properties, LinkViews: map[id.ID]DatabaseView{}, Rows: []ExportRow{}}
	if exported.View, err = first(ownViews); err != nil {
		return nil, err
	}
	for link := range links {
		view, err := first(linkViews(link))
		if err != nil {
			return nil, err
		}
		if view != nil {
			exported.LinkViews[link] = *view
		}
	}
	// The stored rows and computed values of one batch at a time; only the export text of the others.
	var after *RowPlace
	for {
		rows, err := rowsAfter(ctx, tx, workspaceID, databaseID, after, exportBatch)
		if err != nil || len(rows) == 0 {
			return exported, err
		}
		computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			exported.Rows = append(exported.Rows, ExportRow{ID: row.ID, Title: row.Title, CreatedAt: row.CreatedAt,
				CreatedBy: row.CreatedBy, UpdatedAt: row.UpdatedAt, UpdatedBy: row.UpdatedBy,
				Values: exportValues(properties, row.Values), Computed: computedText(properties, row.Values, computed)})
		}
		if len(rows) < exportBatch {
			return exported, nil
		}
		last := rows[len(rows)-1]
		after = &RowPlace{Position: last.Position, ID: last.ID}
	}
}

// exportBatch is how many rows an export reads and computes at a time.
const exportBatch = 2_000

// computedText is the export text of the computed cells of a row.
func computedText(properties []Property, values map[string]any, computed Computed) map[id.ID]string {
	out := map[id.ID]string{}
	for _, property := range properties {
		value, ok := values[property.ID.String()]
		switch property.Kind.Type {
		case TypeRelation:
			out[property.ID] = relationTitles(value, computed.RelatedPages)
		case TypeFormula:
			if text, isText := value.(string); isText {
				out[property.ID] = text
			} else if n, numeric := asF64(value); numeric {
				out[property.ID] = numberText(n)
			} else if ok && value != nil {
				// Keep structured results such as date ranges and lists as readable JSON.
				out[property.ID] = string(doc.Marshal(value))
			}
		case TypeRollup:
			if ok {
				out[property.ID] = rollupText(property.Kind.Rollup, value)
			}
		}
	}
	return out
}

// exportValues is the stored values parsed under their properties; values that no longer fit are left out.
func exportValues(properties []Property, values map[string]any) map[id.ID]CellValue {
	out := map[id.ID]CellValue{}
	for _, property := range properties {
		raw, ok := values[property.ID.String()]
		if !ok {
			continue
		}
		if value, err := parseValue(property.Kind, raw); err == nil && value != nil {
			out[property.ID] = *value
		}
	}
	return out
}

// viewProperties is the properties a view shows, in order: a table's visible columns (properties the config does
// not name yet come last, as clients show them), a board's, a calendar's or a gallery's title and card
// properties.
func (d *ExportDatabase) viewProperties(view DatabaseView) []Property {
	byID := make(map[id.ID]Property, len(d.Properties))
	for _, property := range d.Properties {
		byID[property.ID] = property
	}
	var out []Property
	switch view.Type {
	case ViewBoard, ViewCalendar, ViewGallery:
		for _, property := range d.Properties {
			if property.Kind.Type == TypeTitle {
				out = append(out, property)
				break
			}
		}
		for _, propertyID := range view.Config.CardProperties {
			if property, ok := byID[propertyID]; ok {
				out = append(out, property)
			}
		}
		return out
	}
	named := make(map[id.ID]bool, len(view.Config.Columns))
	for _, column := range view.Config.Columns {
		named[column.PropertyID] = true
		if property, ok := byID[column.PropertyID]; ok && !column.Hidden {
			out = append(out, property)
		}
	}
	for _, property := range d.Properties {
		if !named[property.ID] {
			out = append(out, property)
		}
	}
	return out
}

// ExportCellText is cell_text: a value as an export writes it, the display text in a fixed format for machines.
// Numbers as stored, dates as ISO 8601 (start/end for a range), option and member names joined with ", ", a
// checkbox as true or false; a status without a value is its first todo option, and the computed properties
// read the row's page.
func ExportCellText(property Property, row ExportRow, members map[id.ID]string) string {
	names := func(ids []id.ID) string {
		var parts []string
		for _, memberID := range ids {
			if name := members[memberID]; name != "" {
				parts = append(parts, name)
			}
		}
		return strings.Join(parts, ", ")
	}
	switch property.Kind.Type {
	case TypeTitle:
		return row.Title
	case TypeRelation, TypeRollup, TypeFormula:
		return row.Computed[property.ID]
	case TypeCreatedTime:
		return row.CreatedAt.String()
	case TypeLastEditedTime:
		return row.UpdatedAt.String()
	case TypeCreatedBy:
		return names([]id.ID{row.CreatedBy})
	case TypeLastEditedBy:
		return names([]id.ID{row.UpdatedBy})
	case TypeCheckbox:
		if _, ok := row.Values[property.ID]; ok {
			return "true"
		}
		return "false"
	}
	value, ok := row.Values[property.ID]
	switch {
	case ok && value.Kind == CellPeople:
		return names(value.People)
	case ok:
		return displayText(property.Kind, value)
	case property.Kind.Type == TypeStatus:
		for _, option := range property.Kind.Options {
			if option.Group == GroupTodo {
				return option.Name
			}
		}
	}
	return ""
}

// Table is markdown_table: the rows under the properties of the database's first view (link nil) or of the
// first view of the linked view block link, titles linked to rowLink; false when there is no such view.
func (d *ExportDatabase) Table(link *id.ID, members map[id.ID]string, rowLink func(id.ID) string) (string, bool) {
	view := d.View
	if link != nil {
		linked, ok := d.LinkViews[*link]
		if !ok {
			return "", false
		}
		view = &linked
	}
	if view == nil {
		return "", false
	}
	properties := d.viewProperties(*view)
	if len(properties) == 0 {
		return "", true
	}
	header := make([]string, len(properties))
	for i, property := range properties {
		header[i] = doc.EscapeCell(property.Name)
	}
	lines := []string{"| " + strings.Join(header, " | ") + " |", "|" + strings.Repeat(" --- |", len(properties))}
	cells := make([]string, len(properties))
	for _, row := range d.Rows {
		for i, property := range properties {
			if property.Kind.Type == TypeTitle {
				label := strings.TrimSpace(row.Title)
				if label == "" {
					label = "Untitled"
				}
				cells[i] = "[" + doc.EscapeCell(label) + "](" + doc.LinkDestination(rowLink(row.ID)) + ")"
			} else {
				cells[i] = doc.EscapeCell(ExportCellText(property, row, members))
			}
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
	}
	return strings.Join(lines, "\n"), true
}

// PropertyList is property_list: a row's values as a list, one line per property in property order (the title
// and empty values are left out); false when rowID is not one of the rows.
func (d *ExportDatabase) PropertyList(rowID id.ID, members map[id.ID]string) (string, bool) {
	for _, row := range d.Rows {
		if row.ID != rowID {
			continue
		}
		var lines []string
		for _, property := range d.Properties {
			if property.Kind.Type == TypeTitle {
				continue
			}
			text := strings.NewReplacer("\r", " ", "\n", " ").Replace(ExportCellText(property, row, members))
			text = strings.TrimFunc(text, isRustWhitespace)
			if text != "" {
				lines = append(lines, "- **"+doc.EscapeLabel(property.Name)+":** "+doc.EscapeLabel(text))
			}
		}
		return strings.Join(lines, "\n"), true
	}
	return "", false
}

// CSV is database_csv over every property: RFC 4180, UTF-8 with a BOM, CRLF line ends, a header row of property
// names, and a leading ' on text cells a spreadsheet app would run as a formula.
func (d *ExportDatabase) CSV(members map[id.ID]string) string {
	records := make([][]string, 0, len(d.Rows)+1)
	header := make([]string, len(d.Properties))
	for i, property := range d.Properties {
		header[i] = guardCell(property.Name, false)
	}
	records = append(records, header)
	for _, row := range d.Rows {
		record := make([]string, len(d.Properties))
		for i, property := range d.Properties {
			record[i] = guardCell(ExportCellText(property, row, members), property.Kind.Type == TypeNumber)
		}
		records = append(records, record)
	}
	return toCSV(records)
}

// guardCell: text with a leading ' when it starts with =, +, -, @, tab or CR and is not a number.
func guardCell(text string, number bool) string {
	if !number && text != "" && strings.ContainsRune("=+-@\t\r", rune(text[0])) {
		return "'" + text
	}
	return text
}

// toCSV is records as CSV text; a field is quoted when it holds ", ",", ";" or a line break.
func toCSV(records [][]string) string {
	var out strings.Builder
	out.WriteString("\xef\xbb\xbf")
	for _, record := range records {
		for i, text := range record {
			if i > 0 {
				out.WriteByte(',')
			}
			if strings.ContainsAny(text, "\",;\r\n") {
				out.WriteString(`"` + strings.ReplaceAll(text, `"`, `""`) + `"`)
			} else {
				out.WriteString(text)
			}
		}
		out.WriteString("\r\n")
	}
	return out.String()
}
