package databases

// Row templates (spec P2 item 5, D-P2-5). A template is a hidden child page of its database, listed
// in database_templates: its body is edited with the normal editor and its values are normal
// page_property_values, so it is a row in every way but one: every query that reads the rows of a database leaves
// it out with notTemplate. The placeholders "me" (a person value adds whoever makes the row) and "today" (a date)
// are kept in placeholders_json, so stored values stay valid row values; reads put them back into values in the
// shape clients send.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const MaxTemplates = 20

const (
	placeholderMe    = "me"
	placeholderToday = "today"
)

// Children: which child pages of a database a query reads.
type Children int

const (
	childRows Children = iota
	childTemplates
)

func (c Children) filter() string {
	if c == childTemplates {
		return isTemplate
	}
	return notTemplate
}

// placeholders is the stored placeholders: property id → "me" or "today" (sorted keys).
type placeholders map[string]string

// placeholder is a property's new placeholder after a write ("" clears it).
type placeholder struct {
	propertyID id.ID
	value      string
}

// DatabaseTemplate is a row template: a hidden page of the database whose title, icon, values and body fill a
// new row. The row's position orders the templates, and its values hold "me" in a person value and
// {"start": "today", "end": null} as a date where the template uses them (the name comes first, then the row).
type DatabaseTemplate struct {
	Name string `json:"name"`
	DatabaseRow
}

// storedTemplate is a template as database_templates stores it.
type storedTemplate struct {
	pageID       id.ID
	name         string
	position     int64
	placeholders placeholders
}

// TemplateCopy is a database_templates row to copy with its page (duplicate, backup restore).
type TemplateCopy struct {
	PageID           id.ID
	DatabaseID       id.ID
	Name             string
	Position         int64
	PlaceholdersJSON string
}

// templateFill is what a template gives a new row.
type templateFill struct {
	pageID  id.ID
	title   string
	icon    *string
	content []any
	// values that still fit their property, placeholders resolved, in property id order.
	values []RawValue
}

// apply puts the template under the row input: values sent in the request win, and an empty title or a missing
// icon takes the template's.
func (f templateFill) apply(input *NewRow) {
	sent := map[id.ID]bool{}
	for _, value := range input.Values {
		sent[value.PropertyID] = true
	}
	var values []RawValue
	for _, value := range f.values {
		if !sent[value.PropertyID] {
			values = append(values, value)
		}
	}
	input.Values = append(values, input.Values...)
	if input.Title == "" {
		input.Title = f.title
	}
	if input.Icon == nil {
		input.Icon = f.icon
	}
}

func parsePlaceholders(text string) (placeholders, error) {
	var raw map[string]string
	if err := json.Unmarshal([]byte(text), &raw); err != nil || raw == nil {
		return nil, ErrCorrupt
	}
	out := placeholders{}
	for key, value := range raw {
		if _, err := id.Parse(key); err != nil || (value != placeholderMe && value != placeholderToday) {
			return nil, ErrCorrupt
		}
		out[key] = value
	}
	return out, nil
}

// storedTemplates is the live templates of a database in order (one with only).
func storedTemplates(ctx context.Context, tx *sql.Tx, databaseID id.ID, only *id.ID) ([]storedTemplate, error) {
	args := []any{databaseID}
	narrow := ""
	if only != nil {
		narrow = " AND database_templates.page_id = $2"
		args = append(args, *only)
	}
	var out []storedTemplate
	err := each(ctx, tx, "SELECT database_templates.page_id AS page_id, database_templates.name AS name, "+
		"database_templates.position AS position, database_templates.placeholders_json AS placeholders_json "+
		"FROM database_templates JOIN pages ON pages.id = database_templates.page_id "+
		"WHERE database_templates.database_id = $1 AND pages.deleted_at IS NULL"+narrow+
		" ORDER BY database_templates.position, database_templates.page_id", args, func(rows *sql.Rows) error {
		var template storedTemplate
		var pageID, text string
		if err := rows.Scan(&pageID, &template.name, &template.position, &text); err != nil {
			return err
		}
		var err error
		if template.pageID, err = parseID(pageID); err != nil {
			return err
		}
		if template.placeholders, err = parsePlaceholders(text); err != nil {
			return err
		}
		out = append(out, template)
		return nil
	})
	return out, err
}

// templatesInTx is the templates as clients see them (one with only), with their computed values, and the related
// pages of their relation cells.
func templatesInTx(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID id.ID, properties []Property,
	only *id.ID) ([]DatabaseTemplate, Computed, error) {
	stored, err := storedTemplates(ctx, tx, databaseID, only)
	if err != nil {
		return nil, Computed{}, err
	}
	rows, err := childrenInTx(ctx, tx, databaseID, childTemplates, only)
	if err != nil {
		return nil, Computed{}, err
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
	if err != nil {
		return nil, Computed{}, err
	}
	pages := make(map[id.ID]DatabaseRow, len(rows))
	for _, row := range rows {
		pages[row.ID] = row
	}
	templates := []DatabaseTemplate{}
	for _, template := range stored {
		row, ok := pages[template.pageID]
		if !ok {
			continue
		}
		delete(pages, template.pageID)
		row.Position = template.position
		withPlaceholders(row.Values, template.placeholders, properties)
		templates = append(templates, DatabaseTemplate{Name: template.name, DatabaseRow: row})
	}
	return templates, computed, nil
}

func singleTemplate(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID,
	templateID id.ID) (DatabaseTemplate, error) {
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	templates, _, err := templatesInTx(ctx, tx, scope, databaseID, properties, &templateID)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	if len(templates) == 0 {
		return DatabaseTemplate{}, ErrTemplateNotFound
	}
	return templates[len(templates)-1], nil
}

// templateRow is the template page as a row, for the value routes.
func templateRow(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID, templateID id.ID) (DatabaseRow, error) {
	template, err := singleTemplate(ctx, tx, scope, databaseID, templateID)
	return template.DatabaseRow, err
}

// withPlaceholders puts the placeholders into values as clients send them.
func withPlaceholders(values map[string]any, stored placeholders, properties []Property) {
	for key, value := range stored {
		propertyID, err := id.Parse(key)
		if err != nil {
			continue
		}
		property := findProperty(properties, propertyID)
		if property == nil {
			continue
		}
		switch {
		case value == placeholderMe && property.Kind.Type == TypePerson:
			current, ok := values[key]
			if !ok {
				current = []any{}
			}
			if list, ok := current.([]any); ok {
				values[key] = append([]any{placeholderMe}, list...)
			} else {
				values[key] = current
			}
		case value == placeholderToday && property.Kind.Type == TypeDate:
			values[key] = map[string]any{"start": placeholderToday, "end": nil}
		}
	}
}

// childKind is whether a live child page of the database is a row or a template (nil: neither).
func childKind(ctx context.Context, tx *sql.Tx, databaseID, pageID id.ID) (*Children, error) {
	var template int64
	err := tx.QueryRowContext(ctx, "SELECT CASE WHEN "+isTemplate+" THEN 1 ELSE 0 END FROM pages "+
		"WHERE id = $1 AND parent_id = $2 AND deleted_at IS NULL", pageID, databaseID).Scan(&template)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	kind := childRows
	if template == 1 {
		kind = childTemplates
	}
	return &kind, nil
}

// IsTemplate is whether pageID is a template of any database (a page move refuses it).
func IsTemplate(ctx context.Context, tx *sql.Tx, pageID id.ID) (bool, error) {
	var one int64
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM database_templates WHERE page_id = $1", pageID).Scan(&one)
	if isNoRows(err) {
		return false, nil
	}
	return err == nil, err
}

// rowIDs is the ids of the database's live rows in manual order, without exclude (and without templates).
func rowIDs(ctx context.Context, tx *sql.Tx, workspaceID id.ID, space pageSpace, databaseID, exclude id.ID) ([]id.ID, error) {
	// The query binds the space columns to IS NOT DISTINCT FROM; pgx cannot type a NULL parameter there, so the NULL
	// side is written as IS NULL.
	args := []any{workspaceID, databaseID, exclude}
	where := "workspace_id = $1 AND parent_id = $2 AND deleted_at IS NULL AND id <> $3"
	if space.teamspace != nil {
		where += " AND teamspace_id = $4 AND owner_id IS NULL"
		args = append(args, *space.teamspace)
	} else {
		where += " AND teamspace_id IS NULL AND owner_id = $4"
		args = append(args, *space.owner)
	}
	return ids1(ctx, tx, "SELECT id FROM pages WHERE "+where+" AND "+notTemplate+" ORDER BY position, id", args...)
}

// splitPlaceholders takes the placeholders out of a template write: "me" in a person value and "today" (or
// {"start": "today"}) as a date. It returns the values to store and, for each person and date property written,
// its new placeholder ("" clears it).
func splitPlaceholders(properties []Property, input []RawValue) ([]RawValue, []placeholder) {
	var changes []placeholder
	values := make([]RawValue, len(input))
	for i, value := range input {
		values[i] = value
		property := findProperty(properties, value.PropertyID)
		if property == nil {
			continue
		}
		switch property.Kind.Type {
		case TypePerson:
			list, isList := value.Value.([]any)
			me := isList && slices.Contains(list, any(placeholderMe))
			change := placeholder{propertyID: value.PropertyID}
			if me {
				change.value = placeholderMe
				rest := []any{}
				for _, item := range list {
					if item != placeholderMe {
						rest = append(rest, item)
					}
				}
				values[i].Value = rest
			}
			changes = append(changes, change)
		case TypeDate:
			today := value.Value == placeholderToday
			if object, ok := value.Value.(map[string]any); ok && object["start"] == placeholderToday &&
				object["end"] == nil {
				today = true
				for key := range object {
					if key != "start" && key != "end" {
						today = false
					}
				}
			}
			change := placeholder{propertyID: value.PropertyID}
			if today {
				change.value = placeholderToday
				values[i].Value = nil
			}
			changes = append(changes, change)
		}
	}
	return values, changes
}

// writePlaceholders applies placeholder changes from splitPlaceholders.
func writePlaceholders(ctx context.Context, tx *sql.Tx, templateID id.ID, changes []placeholder,
	now timestamp.Millis) error {
	if len(changes) == 0 {
		return nil
	}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT placeholders_json FROM database_templates WHERE page_id = $1",
		templateID).Scan(&current); err != nil {
		return err
	}
	stored, err := parsePlaceholders(current)
	if err != nil {
		return err
	}
	for _, change := range changes {
		if change.value != "" {
			stored[change.propertyID.String()] = change.value
		} else {
			delete(stored, change.propertyID.String())
		}
	}
	text, err := marshalText(map[string]string(stored))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE database_templates SET placeholders_json = $1, updated_at = $2 "+
		"WHERE page_id = $3", text, now, templateID)
	return err
}

func memberIDs(ctx context.Context, tx *sql.Tx, workspaceID id.ID) (map[string]bool, error) {
	list, err := strings1(ctx, tx, "SELECT user_id FROM memberships WHERE workspace_id = $1 AND role <> 'guest'",
		workspaceID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(list))
	for _, member := range list {
		out[member] = true
	}
	return out, nil
}

// fill is what the template templateID gives a row that actorID makes on today (YYYY-MM-DD): its title, icon
// and body, and the values that still fit their property (a removed option or member drops out), with "me" and
// "today" resolved.
func fill(ctx context.Context, tx *sql.Tx, workspaceID, databaseID, templateID, actorID id.ID, today string,
	properties []Property) (templateFill, error) {
	templates, err := storedTemplates(ctx, tx, databaseID, &templateID)
	if err != nil {
		return templateFill{}, err
	}
	if len(templates) == 0 {
		return templateFill{}, fieldError("template_id")
	}
	template := templates[len(templates)-1]
	f := templateFill{pageID: templateID}
	var contentJSON string
	if err := tx.QueryRowContext(ctx, "SELECT title, icon, content_json FROM pages WHERE id = $1", templateID).
		Scan(&f.title, &f.icon, &contentJSON); err != nil {
		return templateFill{}, err
	}
	if f.content, err = decodeBlocks(contentJSON); err != nil {
		return templateFill{}, err
	}
	members, err := memberIDs(ctx, tx, workspaceID)
	if err != nil {
		return templateFill{}, err
	}
	type stored struct{ propertyID, valueJSON string }
	var list []stored
	if err := each(ctx, tx, "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1 "+
		"ORDER BY property_id", []any{templateID}, func(rows *sql.Rows) error {
		var item stored
		if err := rows.Scan(&item.propertyID, &item.valueJSON); err != nil {
			return err
		}
		list = append(list, item)
		return nil
	}); err != nil {
		return templateFill{}, err
	}
	values := map[id.ID]any{}
	for _, item := range list {
		propertyID, err := parseID(item.propertyID)
		if err != nil {
			return templateFill{}, err
		}
		property := findProperty(properties, propertyID)
		// A row gets its own number.
		if property == nil || property.Kind.Type == TypeUniqueID {
			continue
		}
		raw, err := decodeStored(item.valueJSON)
		if err != nil {
			return templateFill{}, err
		}
		value, err := parseValue(property.Kind, raw)
		if err != nil || value == nil {
			continue
		}
		out := jsonValue(value.ToJSON())
		if ids, ok := out.([]any); ok && property.Kind.Type == TypePerson {
			kept := []any{}
			for _, item := range ids {
				if text, ok := item.(string); ok && members[text] {
					kept = append(kept, item)
				}
			}
			out = kept
		}
		values[propertyID] = out
	}
	relationValues, err := templateValues(ctx, tx, actorID, properties, templateID)
	if err != nil {
		return templateFill{}, err
	}
	for _, value := range relationValues {
		values[value.PropertyID] = value.Value
	}
	for key, kind := range template.placeholders {
		propertyID, err := id.Parse(key)
		if err != nil {
			continue
		}
		property := findProperty(properties, propertyID)
		if property == nil {
			continue
		}
		switch {
		case kind == placeholderMe && property.Kind.Type == TypePerson && members[actorID.String()]:
			current, ok := values[propertyID]
			if !ok {
				current = []any{}
			}
			if list, ok := current.([]any); ok && !slices.Contains(list, any(actorID.String())) {
				current = append([]any{actorID.String()}, list...)
			}
			values[propertyID] = current
		case kind == placeholderToday && property.Kind.Type == TypeDate:
			values[propertyID] = map[string]any{"start": today, "end": nil}
		}
	}
	keys := make([]id.ID, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b id.ID) int { return compareStrings(a.String(), b.String()) })
	for _, key := range keys {
		f.values = append(f.values, RawValue{PropertyID: key, Value: values[key]})
	}
	return f, nil
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// decodeBlocks is a stored content_json: a JSON array of blocks.
func decodeBlocks(text string) ([]any, error) {
	value, err := decodeStored(text)
	if err != nil {
		return nil, err
	}
	blocks, ok := value.([]any)
	if !ok {
		return nil, ErrCorrupt
	}
	return blocks, nil
}

// copyIntoRow writes the body and the live sub-pages of template f into the new row rowID in space, as a
// duplicate does; the sub-pages are pages of the row, not rows. It returns the template's copied files.
func copyIntoRow(ctx context.Context, tx *sql.Tx, workspaceID id.ID, f templateFill, rowID id.ID, space pageSpace,
	actorID id.ID, requestID string, now timestamp.Millis) (FileCopies, error) {
	if hooks.CopyTemplateIntoRow == nil {
		return copyBody(ctx, tx, workspaceID, f.pageID, f.content, map[id.ID]id.ID{f.pageID: rowID}, actorID, now)
	}
	copies, err := hooks.CopyTemplateIntoRow(ctx, tx, workspaceID, f.pageID, f.content, rowID, space.teamspace,
		space.owner, actorID, requestID, now)
	return FileCopies(copies), err
}

// copyBody writes the body of sourceID (content, flushed by the caller) into its copy in pages, as a duplicate
// does (pages' copy_body through hooks.CopyPageBody). It returns the copied files.
func copyBody(ctx context.Context, tx *sql.Tx, workspaceID, sourceID id.ID, content []any, pages map[id.ID]id.ID,
	actorID id.ID, now timestamp.Millis) (FileCopies, error) {
	if hooks.CopyPageBody != nil {
		copies, err := hooks.CopyPageBody(ctx, tx, workspaceID, sourceID, content, pages, actorID, now)
		return FileCopies(copies), err
	}
	text, err := marshalText(nonNil(content))
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE pages SET content_json = $1 WHERE id = $2", text, pages[sourceID])
	return FileCopies{}, err
}

// retainDefault drops a default template that is not a live template of the database.
func retainDefault(ctx context.Context, tx *sql.Tx, databaseID id.ID, config *ViewConfig) error {
	if config.DefaultTemplateID == nil {
		return nil
	}
	templates, err := storedTemplates(ctx, tx, databaseID, config.DefaultTemplateID)
	if err != nil {
		return err
	}
	if len(templates) == 0 {
		config.DefaultTemplateID = nil
	}
	return nil
}

// repairDefaults is the read-time repair: a view's default template that is gone reads as null.
func repairDefaults(views []DatabaseView, templates []DatabaseTemplate) {
	for i := range views {
		templateID := views[i].Config.DefaultTemplateID
		if templateID != nil && !slices.ContainsFunc(templates, func(t DatabaseTemplate) bool {
			return t.ID == *templateID
		}) {
			views[i].Config.DefaultTemplateID = nil
		}
	}
}

// loadTemplateCopies is the templates of databases, for a copy (duplicate) of them.
func loadTemplateCopies(ctx context.Context, tx *sql.Tx, databases []id.ID) ([]TemplateCopy, error) {
	var copies []TemplateCopy
	for _, databaseID := range databases {
		if err := each(ctx, tx, "SELECT page_id, name, position, placeholders_json FROM database_templates "+
			"WHERE database_id = $1 ORDER BY position, page_id", []any{databaseID}, func(rows *sql.Rows) error {
			copy := TemplateCopy{DatabaseID: databaseID}
			var pageID string
			if err := rows.Scan(&pageID, &copy.Name, &copy.Position, &copy.PlaceholdersJSON); err != nil {
				return err
			}
			var err error
			copy.PageID, err = parseID(pageID)
			copies = append(copies, copy)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return copies, nil
}

// writeTemplateCopies writes templates for copies (pages: original id → copy id): a template stays a template
// only when its database was copied with it; on its own, its copy is a row. The placeholders follow the copied
// properties.
func writeTemplateCopies(ctx context.Context, tx *sql.Tx, workspaceID id.ID, templates []TemplateCopy,
	pages, propertyIDs map[id.ID]id.ID, now timestamp.Millis) error {
	for _, template := range templates {
		page, okPage := pages[template.PageID]
		database, okDatabase := pages[template.DatabaseID]
		if !okPage || !okDatabase {
			continue
		}
		stored, err := parsePlaceholders(template.PlaceholdersJSON)
		if err != nil {
			return err
		}
		moved := map[string]string{}
		for key, value := range stored {
			if propertyID, err := id.Parse(key); err == nil {
				if copy, ok := propertyIDs[propertyID]; ok {
					key = copy.String()
				}
			}
			moved[key] = value
		}
		text, err := marshalText(moved)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO database_templates (page_id, workspace_id, database_id, name, "+
			"placeholders_json, position, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", page,
			workspaceID, database, template.Name, text, template.Position, now, now); err != nil {
			return err
		}
	}
	return nil
}

// remapDefault moves a view config's default template to its copy.
func remapDefault(config *ViewConfig, pages map[id.ID]id.ID) {
	if config.DefaultTemplateID == nil {
		return
	}
	if copy, ok := pages[*config.DefaultTemplateID]; ok {
		config.DefaultTemplateID = &copy
	} else {
		config.DefaultTemplateID = nil
	}
}

// NewTemplate is a template to create.
type NewTemplate struct {
	// Name: 1 to 200 characters.
	Name string
	// From: a live row or template of the database whose title, icon, values and body the template copies.
	From *id.ID
}

// TemplateChanges is a template update.
type TemplateChanges struct {
	Name     *string
	Position *int64
}

// CreateRowFromTemplate is a new row filled from a template: its title, icon, values and body (see
// templateFill.apply). today (YYYY-MM-DD, the caller's local day) is what "today" means; the UTC day when nil.
func (s *Store) CreateRowFromTemplate(ctx context.Context, workspaceID, databaseID, actorID id.ID, input NewRow,
	templateID id.ID, today *string, requestID string, now timestamp.Millis) (DatabaseRow, error) {
	day := utcToday(now)
	if today != nil {
		point, ok := ParseDatePoint(*today)
		if !ok || point.Moment {
			return DatabaseRow{}, fieldError("today")
		}
		day = point.Text
	}
	flushPage(ctx, s, templateID)
	return s.insertRow(ctx, id.New(), workspaceID, databaseID, actorID, input, &templateUse{ID: templateID,
		Today: day}, requestID, now)
}

func (s *Store) CreateTemplate(ctx context.Context, workspaceID, databaseID, actorID id.ID, input NewTemplate,
	requestID string, now timestamp.Millis) (DatabaseTemplate, error) {
	if input.From != nil {
		flushPage(ctx, s, *input.From)
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	existing, err := storedTemplates(ctx, tx, databaseID, nil)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	if len(existing) >= MaxTemplates {
		return DatabaseTemplate{}, ErrTemplateLimit
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, 1); err != nil {
		return DatabaseTemplate{}, err
	}
	var sourceKind Children
	var title string
	var icon *string
	var content []any
	if input.From != nil {
		kind, err := childKind(ctx, tx, databaseID, *input.From)
		if err != nil {
			return DatabaseTemplate{}, err
		}
		if kind == nil {
			return DatabaseTemplate{}, fieldError("from_row_id")
		}
		sourceKind = *kind
		var contentJSON string
		if err := tx.QueryRowContext(ctx, "SELECT title, icon, content_json FROM pages WHERE id = $1", *input.From).
			Scan(&title, &icon, &contentJSON); err != nil {
			return DatabaseTemplate{}, err
		}
		if content, err = decodeBlocks(contentJSON); err != nil {
			return DatabaseTemplate{}, err
		}
	}
	templateID := id.New()
	space := page.space(actorID)
	if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, "+
		"icon, position, creator_id, updated_by, version, created_at, updated_at, content_json, content_text, "+
		"property_text) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9, 0, $10, $11, '[]', '', '')", templateID,
		workspaceID, databaseID, space.teamspace, space.owner, title, icon, actorID, actorID, now, now); err != nil {
		return DatabaseTemplate{}, err
	}
	placeholdersJSON := "{}"
	if input.From != nil && sourceKind == childTemplates {
		if err := tx.QueryRowContext(ctx, "SELECT placeholders_json FROM database_templates WHERE page_id = $1",
			*input.From).Scan(&placeholdersJSON); err != nil {
			return DatabaseTemplate{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO database_templates (page_id, workspace_id, database_id, name, "+
		"placeholders_json, position, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", templateID,
		workspaceID, databaseID, input.Name, placeholdersJSON, int64(len(existing)), now, now); err != nil {
		return DatabaseTemplate{}, err
	}
	if input.From != nil {
		from := *input.From
		if _, err := tx.ExecContext(ctx, "INSERT INTO page_property_values (page_id, property_id, workspace_id, "+
			"value_json, updated_by, updated_at) SELECT $1, property_id, workspace_id, value_json, $2, $3 "+
			"FROM page_property_values WHERE page_id = $4", templateID, actorID, now, from); err != nil {
			return DatabaseTemplate{}, err
		}
		copies, err := copyBody(ctx, tx, workspaceID, from, content, map[id.ID]id.ID{from: templateID}, actorID, now)
		if err != nil {
			return DatabaseTemplate{}, err
		}
		if err := remapPage(ctx, tx, templateID, from, copies); err != nil {
			return DatabaseTemplate{}, err
		}
		if err := clearUniqueID(ctx, tx, databaseID, templateID); err != nil {
			return DatabaseTemplate{}, err
		}
		properties, err := propertiesInTx(ctx, tx, databaseID)
		if err != nil {
			return DatabaseTemplate{}, err
		}
		if err := copyPageLinks(ctx, tx, properties, from, templateID, now); err != nil {
			return DatabaseTemplate{}, err
		}
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.template_created", databaseID,
		map[string]any{"template_id": templateID.String()}, requestID, now); err != nil {
		return DatabaseTemplate{}, err
	}
	template, err := singleTemplate(ctx, tx, UTCScope(workspaceID, actorID), databaseID, templateID)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	return template, tx.Commit()
}

// UpdateTemplate renames a template or moves it among the templates.
func (s *Store) UpdateTemplate(ctx context.Context, workspaceID, databaseID, templateID, actorID id.ID,
	changes TemplateChanges, requestID string, now timestamp.Millis) (DatabaseTemplate, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return DatabaseTemplate{}, err
	}
	templates, err := storedTemplates(ctx, tx, databaseID, nil)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	var rest []id.ID
	found := false
	for _, template := range templates {
		if template.pageID == templateID {
			found = true
		} else {
			rest = append(rest, template.pageID)
		}
	}
	if !found {
		return DatabaseTemplate{}, ErrTemplateNotFound
	}
	if changes.Name != nil {
		if _, err := tx.ExecContext(ctx, "UPDATE database_templates SET name = $1, updated_at = $2 WHERE page_id = $3",
			*changes.Name, now, templateID); err != nil {
			return DatabaseTemplate{}, err
		}
	}
	if changes.Position != nil {
		ids := slices.Insert(rest, insertIndex(changes.Position, len(rest)), templateID)
		if err := renumberTemplates(ctx, tx, ids); err != nil {
			return DatabaseTemplate{}, err
		}
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.template_updated", databaseID,
		map[string]any{"template_id": templateID.String()}, requestID, now); err != nil {
		return DatabaseTemplate{}, err
	}
	template, err := singleTemplate(ctx, tx, UTCScope(workspaceID, actorID), databaseID, templateID)
	if err != nil {
		return DatabaseTemplate{}, err
	}
	return template, tx.Commit()
}

// DeleteTemplate deletes a template page with its sub-pages for good (no trash); views that used it as their
// default go back to an empty row.
func (s *Store) DeleteTemplate(ctx context.Context, workspaceID, databaseID, templateID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return err
	}
	templates, err := storedTemplates(ctx, tx, databaseID, nil)
	if err != nil {
		return err
	}
	var rest []id.ID
	found := false
	for _, template := range templates {
		if template.pageID == templateID {
			found = true
		} else {
			rest = append(rest, template.pageID)
		}
	}
	if !found {
		return ErrTemplateNotFound
	}
	subtree, err := strings1(ctx, tx, "WITH RECURSIVE subtree(id) AS ( SELECT $1 UNION ALL "+
		"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id ) SELECT id FROM subtree",
		templateID.String())
	if err != nil {
		return err
	}
	// Children first, so no page is left pointing at a deleted parent mid-way.
	for i := len(subtree) - 1; i >= 0; i-- {
		if _, err := tx.ExecContext(ctx, "DELETE FROM pages WHERE id = $1", subtree[i]); err != nil {
			return err
		}
	}
	if err := renumberTemplates(ctx, tx, rest); err != nil {
		return err
	}
	views, err := rawViews(ctx, tx, databaseID, allViews)
	if err != nil {
		return err
	}
	for _, view := range views {
		if view.Config.DefaultTemplateID != nil && *view.Config.DefaultTemplateID == templateID {
			view.Config.DefaultTemplateID = nil
			if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
				return err
			}
		}
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.template_deleted", databaseID,
		map[string]any{"template_id": templateID.String()}, requestID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	collab.RevalidateDatabase(s.db, &workspaceID)
	return nil
}

func renumberTemplates(ctx context.Context, tx *sql.Tx, ids []id.ID) error {
	for position, pageID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE database_templates SET position = $1 WHERE page_id = $2 "+
			"AND position <> $3", int64(position), pageID, int64(position)); err != nil {
			return err
		}
	}
	return nil
}

// utcToday is today's UTC day, for rows made without the client's today.
func utcToday(now timestamp.Millis) string {
	millis := int64(now)
	days := millis / 86_400_000
	if millis%86_400_000 < 0 {
		days--
	}
	t := time.Unix(days*86_400, 0).UTC()
	return fmt.Sprintf("%04d-%02d-%02d", t.Year(), int(t.Month()), t.Day())
}

// flushPage writes an open document's edits to content_json, so a copy reads them.
func flushPage(ctx context.Context, s *Store, pageID id.ID) {
	if hub := collab.Existing(s.db); hub != nil {
		hub.FlushPage(ctx, pageID)
	}
}
