package databases

// A database's rows: the store methods that create, change, trash and move them, and the queries that
// read rows and write their values.

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// NewRow is a row to create.
type NewRow struct {
	Title     string
	Icon      *string
	Values    []RawValue
	Placement RowPlacement
}

// templateUse is the template a new row is filled from, and the day "today" means.
type templateUse struct {
	ID    id.ID
	Today string
}

func (s *Store) CreateRow(ctx context.Context, workspaceID, databaseID, actorID id.ID, input NewRow, requestID string,
	now timestamp.Millis) (DatabaseRow, error) {
	return s.insertRow(ctx, id.New(), workspaceID, databaseID, actorID, input, nil, requestID, now)
}

// CreateRowWithID is CreateRow with a caller-chosen id, so a resumable job (the Notion import) can record the id
// before the row exists. Unique ID numbers in input are kept.
func (s *Store) CreateRowWithID(ctx context.Context, rowID, workspaceID, databaseID, actorID id.ID, input NewRow,
	requestID string, now timestamp.Millis) (DatabaseRow, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseRow{}, err
	}
	defer tx.Rollback()
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseRow{}, err
	}
	var numbers []UniqueNumber
	input.Values, numbers = takeImported(properties, input.Values)
	row, err := insertRowInTx(ctx, tx, rowID, workspaceID, databaseID, actorID, input, nil, requestID, now)
	if err != nil {
		return DatabaseRow{}, err
	}
	if err := keepImported(ctx, tx, workspaceID, databaseID, &row, numbers, actorID, now); err != nil {
		return DatabaseRow{}, err
	}
	return row, tx.Commit()
}

// insertRow is a new row, filled from template when given.
func (s *Store) insertRow(ctx context.Context, rowID, workspaceID, databaseID, actorID id.ID, input NewRow,
	template *templateUse, requestID string, now timestamp.Millis) (DatabaseRow, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return DatabaseRow{}, err
	}
	defer tx.Rollback()
	row, err := insertRowInTx(ctx, tx, rowID, workspaceID, databaseID, actorID, input, template, requestID, now)
	if err != nil {
		return DatabaseRow{}, err
	}
	return row, tx.Commit()
}

// insertRowInTx is insertRow inside the caller's write transaction (a button's add_row).
func insertRowInTx(ctx context.Context, tx *sql.Tx, rowID, workspaceID, databaseID, actorID id.ID, input NewRow,
	template *templateUse, requestID string, now timestamp.Millis) (DatabaseRow, error) {
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return DatabaseRow{}, err
	}
	if err := ensureRowCapacity(ctx, tx, databaseID, 1); err != nil {
		return DatabaseRow{}, err
	}
	if err := hooks.EnsureTrialCapacity(ctx, tx, workspaceID, hooks.TrialLimitPages, 1); err != nil {
		return DatabaseRow{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseRow{}, err
	}
	var filled *templateFill
	if template != nil {
		f, err := fill(ctx, tx, workspaceID, databaseID, template.ID, actorID, template.Today, properties)
		if err != nil {
			return DatabaseRow{}, err
		}
		f.apply(&input)
		filled = &f
	}
	values, err := parseValues(ctx, tx, workspaceID, properties, input.Values)
	if err != nil {
		return DatabaseRow{}, err
	}
	space := page.space(actorID)
	position, err := placeRow(ctx, tx, workspaceID, space, databaseID, rowID, input.Placement)
	if err != nil {
		return DatabaseRow{}, err
	}
	searchValues := map[id.ID]CellValue{}
	for _, value := range values {
		if value.Value != nil {
			searchValues[value.PropertyID] = *value.Value
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, owner_id, title, "+
		"icon, position, creator_id, updated_by, version, created_at, updated_at, content_json, content_text, "+
		"property_text, title_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11, $12, '[]', '', $13, $14)",
		rowID, workspaceID, databaseID, space.teamspace, space.owner, input.Title, input.Icon, position, actorID,
		actorID, now, now, searchText(properties, searchValues), TextKey(input.Title)); err != nil {
		return DatabaseRow{}, err
	}
	if filled != nil {
		copies, err := copyIntoRow(ctx, tx, workspaceID, *filled, rowID, space, actorID, requestID, now)
		if err != nil {
			return DatabaseRow{}, err
		}
		remapFileValues(values, filled.pageID, copies)
	}
	if err := checkPageFiles(ctx, tx, workspaceID, rowID, values); err != nil {
		return DatabaseRow{}, err
	}
	row := rowID.String()
	for _, value := range values {
		switch {
		case value.Value == nil:
		case value.Value.Kind == CellPages:
			if err := writeCell(ctx, tx, workspaceID, actorID, rowID, value.PropertyID, value.Value.Pages,
				now); err != nil {
				return DatabaseRow{}, err
			}
		default:
			if err := upsertValue(ctx, tx, workspaceID, row, value.PropertyID, *value.Value, actorID, now); err != nil {
				return DatabaseRow{}, err
			}
		}
	}
	numbered, err := numberRows(ctx, tx, workspaceID, databaseID, properties, actorID, now)
	if err != nil {
		return DatabaseRow{}, err
	}
	if len(numbered) > 0 {
		rows := searchAll
		if len(numbered) == 1 && numbered[0] == rowID {
			rows = searchOne(rowID)
		}
		if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, rows); err != nil {
			return DatabaseRow{}, err
		}
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.row_created", databaseID,
		map[string]any{"row_id": row}, requestID, now); err != nil {
		return DatabaseRow{}, err
	}
	if err := storeRowValues(ctx, tx, workspaceID, databaseID, []id.ID{rowID}, now); err != nil {
		return DatabaseRow{}, err
	}
	return singleRow(ctx, tx, UTCScope(workspaceID, actorID), databaseID, rowID)
}

// UpdateValues sets (or clears, with null) values of a row. Last write wins; the row's updated_* change, its
// version does not.
func (s *Store) UpdateValues(ctx context.Context, workspaceID, databaseID, rowID, actorID id.ID, input []RawValue,
	requestID string, now timestamp.Millis) (DatabaseRow, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return DatabaseRow{}, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return DatabaseRow{}, err
	}
	// A template's values are written here too (its "me" and "today" kept aside).
	children, err := childKind(ctx, tx, databaseID, rowID)
	if err != nil {
		return DatabaseRow{}, err
	}
	if children == nil {
		return DatabaseRow{}, ErrNotFound
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseRow{}, err
	}
	var placeholders []placeholder
	if *children == childTemplates {
		input, placeholders = splitPlaceholders(properties, input)
	}
	values, err := parseValues(ctx, tx, workspaceID, properties, input)
	if err != nil {
		return DatabaseRow{}, err
	}
	if err := checkPageFiles(ctx, tx, workspaceID, rowID, values); err != nil {
		return DatabaseRow{}, err
	}
	if err := writeValues(ctx, tx, workspaceID, rowID, values, actorID, now); err != nil {
		return DatabaseRow{}, err
	}
	if err := writePlaceholders(ctx, tx, rowID, placeholders, now); err != nil {
		return DatabaseRow{}, err
	}
	if err := notifyDependents(ctx, tx, workspaceID, actorID, databaseID, requestID, now); err != nil {
		return DatabaseRow{}, err
	}
	if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(rowID)); err != nil {
		return DatabaseRow{}, err
	}
	propertyIDs := make([]string, len(values))
	for i, value := range values {
		propertyIDs[i] = value.PropertyID.String()
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.values_updated", databaseID,
		map[string]any{"row_id": rowID.String(), "property_ids": propertyIDs}, requestID, now); err != nil {
		return DatabaseRow{}, err
	}
	// A template is no live row: this only queues a drain for the rows that link to it.
	if err := storeRowValues(ctx, tx, workspaceID, databaseID, []id.ID{rowID}, now); err != nil {
		return DatabaseRow{}, err
	}
	scope := UTCScope(workspaceID, actorID)
	var row DatabaseRow
	if *children == childRows {
		row, err = singleRow(ctx, tx, scope, databaseID, rowID)
	} else {
		row, err = templateRow(ctx, tx, scope, databaseID, rowID)
	}
	if err != nil {
		return DatabaseRow{}, err
	}
	return row, tx.Commit()
}

// TrashRows trashes live rows of the database, each with its sub-pages as its own trash batch (so each one
// restores on its own, back into the database). Ids that are not live rows of this database are skipped, so a
// retry converges.
func (s *Store) TrashRows(ctx context.Context, workspaceID, databaseID, actorID id.ID, rowIDsIn []id.ID,
	requestID string, now timestamp.Millis) error {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return err
	}
	space := page.space(actorID)
	liveIDs, err := rowIDs(ctx, tx, workspaceID, space, databaseID, databaseID)
	if err != nil {
		return err
	}
	var trashed int64
	for _, rowID := range rowIDsIn {
		if !slices.Contains(liveIDs, rowID) {
			continue
		}
		result, err := tx.ExecContext(ctx, "WITH RECURSIVE subtree(id) AS ( SELECT $1 UNION ALL "+
			"SELECT pages.id FROM pages JOIN subtree ON pages.parent_id = subtree.id WHERE pages.deleted_at IS NULL ) "+
			"UPDATE pages SET deleted_at = $2, trashed_with = $3, updated_by = $4, updated_at = $5, "+
			"version = version + 1 WHERE workspace_id = $6 AND deleted_at IS NULL AND id IN (SELECT id FROM subtree)",
			rowID, now, rowID, actorID, now, workspaceID)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return err
		}
		trashed += affected
	}
	if trashed == 0 {
		return tx.Rollback()
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.rows_trashed", databaseID,
		map[string]any{"pages": trashed}, requestID, now); err != nil {
		return err
	}
	if err := queueComputedIfNeeded(ctx, tx, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	collab.RevalidateDatabase(s.db, &workspaceID)
	return nil
}

// MoveRow puts a row first (after nil) or right after another row (manual order), and writes values in the same
// transaction (a board card moved to another column).
func (s *Store) MoveRow(ctx context.Context, workspaceID, databaseID, rowID, actorID id.ID, after *id.ID,
	values []RawValue, requestID string, now timestamp.Millis) (DatabaseRow, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return DatabaseRow{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return DatabaseRow{}, err
	}
	if err := requireRow(ctx, tx, databaseID, rowID); err != nil {
		return DatabaseRow{}, err
	}
	if len(values) > 0 {
		properties, err := propertiesInTx(ctx, tx, databaseID)
		if err != nil {
			return DatabaseRow{}, err
		}
		parsed, err := parseValues(ctx, tx, workspaceID, properties, values)
		if err != nil {
			return DatabaseRow{}, err
		}
		if err := writeValues(ctx, tx, workspaceID, rowID, parsed, actorID, now); err != nil {
			return DatabaseRow{}, err
		}
		if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(rowID)); err != nil {
			return DatabaseRow{}, err
		}
		if err := storeRowValues(ctx, tx, workspaceID, databaseID, []id.ID{rowID}, now); err != nil {
			return DatabaseRow{}, err
		}
	}
	position, err := placeRow(ctx, tx, workspaceID, page.space(actorID), databaseID, rowID,
		RowPlacement{First: after == nil, After: after})
	if err != nil {
		return DatabaseRow{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE pages SET position = $1 WHERE id = $2", position, rowID); err != nil {
		return DatabaseRow{}, err
	}
	if err := recordWith(ctx, tx, workspaceID, actorID, "database.row_moved", databaseID,
		map[string]any{"row_id": rowID.String()}, requestID, now); err != nil {
		return DatabaseRow{}, err
	}
	row, err := singleRow(ctx, tx, UTCScope(workspaceID, actorID), databaseID, rowID)
	if err != nil {
		return DatabaseRow{}, err
	}
	return row, tx.Commit()
}

func requireRow(ctx context.Context, tx *sql.Tx, databaseID, rowID id.ID) error {
	var one int64
	err := tx.QueryRowContext(ctx, "SELECT 1 FROM pages WHERE id = $1 AND parent_id = $2 AND deleted_at IS NULL AND "+
		notTemplate, rowID, databaseID).Scan(&one)
	if isNoRows(err) {
		return ErrNotFound
	}
	return err
}

func placementIndex(siblings []slot, placement RowPlacement) (int, error) {
	switch {
	case placement.First:
		return 0, nil
	case placement.After != nil:
		at := slices.IndexFunc(siblings, func(s slot) bool { return s.id == *placement.After })
		if at < 0 {
			return 0, fieldError("after_row_id")
		}
		return at + 1, nil
	}
	return len(siblings), nil
}

// parseValues parses each value against its property (and person ids against the members), so the write itself
// cannot fail on input. Errors name values.<property id>.
func parseValues(ctx context.Context, tx *sql.Tx, workspaceID id.ID, properties []Property,
	input []RawValue) ([]PropertyValue, error) {
	var members map[string]bool
	values := make([]PropertyValue, 0, len(input))
	for _, raw := range input {
		path := fieldError("values." + raw.PropertyID.String())
		property := findProperty(properties, raw.PropertyID)
		// Unique ID numbers are the server's.
		if property == nil || property.Kind.Type == TypeUniqueID {
			return nil, path
		}
		value, err := parseValue(property.Kind, raw.Value)
		if err != nil {
			return nil, path
		}
		// An empty relation cell still replaces its visible links.
		if property.Kind.Type == TypeRelation && value == nil {
			value = &CellValue{Kind: CellPages, Pages: []id.ID{}}
		}
		if value != nil && value.Kind == CellPeople {
			if members == nil {
				list, err := strings1(ctx, tx, "SELECT user_id FROM memberships WHERE workspace_id = $1 "+
					"AND role <> 'guest'", workspaceID)
				if err != nil {
					return nil, err
				}
				members = make(map[string]bool, len(list))
				for _, member := range list {
					members[member] = true
				}
			}
			for _, person := range value.People {
				if !members[person.String()] {
					return nil, path
				}
			}
		}
		values = append(values, PropertyValue{PropertyID: raw.PropertyID, Value: value})
	}
	return values, nil
}

// writeValues writes parsed values (nil clears) and stamps the row's updated_at and updated_by.
func writeValues(ctx context.Context, tx *sql.Tx, workspaceID, rowID id.ID, values []PropertyValue, actorID id.ID,
	now timestamp.Millis) error {
	row := rowID.String()
	for _, value := range values {
		var err error
		switch {
		case value.Value == nil:
			err = deleteValue(ctx, tx, row, value.PropertyID)
		case value.Value.Kind == CellPages:
			err = writeCell(ctx, tx, workspaceID, actorID, rowID, value.PropertyID, value.Value.Pages, now)
		default:
			err = upsertValue(ctx, tx, workspaceID, row, value.PropertyID, *value.Value, actorID, now)
		}
		if err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, "UPDATE pages SET updated_by = $1, updated_at = CASE WHEN updated_at < $2 THEN $3 "+
		"ELSE updated_at + 1 END WHERE id = $4", actorID, now, now, row)
	return err
}

// rowsInTx is the live rows in manual order (only those with an id in among, unless among is nil), with their
// stored values.
func rowsInTx(ctx context.Context, tx *sql.Tx, databaseID id.ID, among []string) ([]DatabaseRow, error) {
	return childrenInTx(ctx, tx, databaseID, childRows, among)
}

// rowIDBatch is how many row ids one query of rowsAmong binds.
const rowIDBatch = 500

// rowsAmong is rowsInTx for many ids, rowIDBatch per query; the rows come in manual order within each batch.
func rowsAmong(ctx context.Context, tx *sql.Tx, databaseID id.ID, ids []string) ([]DatabaseRow, error) {
	var rows []DatabaseRow
	for start := 0; start < len(ids); start += rowIDBatch {
		batch, err := rowsInTx(ctx, tx, databaseID, ids[start:min(start+rowIDBatch, len(ids))])
		if err != nil {
			return nil, err
		}
		rows = append(rows, batch...)
	}
	return rows, nil
}

// RowPlace is where a walk over a database's rows in manual order stands: the last row it read.
type RowPlace struct {
	Position int64
	ID       id.ID
}

// RowPlacesAfter is the next limit live rows of databaseID (of workspaceID) after after (nil: from the first), in
// manual order. One read of the pages_workspace_parent_position index.
func RowPlacesAfter(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, after *RowPlace,
	limit int) ([]RowPlace, error) {
	query := db.NewSqlBuilder("SELECT position, id FROM pages WHERE workspace_id = ").PushBind(workspaceID).
		Push(" AND parent_id = ").PushBind(databaseID).Push(" AND deleted_at IS NULL AND " + notTemplate)
	if after != nil {
		query.Push(" AND (position, id) > (").PushBind(after.Position).Push(", ").PushBind(after.ID).Push(")")
	}
	query.Push(" ORDER BY position, id LIMIT ").PushBind(int64(limit))
	var places []RowPlace
	err := each(ctx, tx, query.SQL(), query.Args(), func(r *sql.Rows) error {
		var place RowPlace
		if err := r.Scan(&place.Position, &place.ID); err != nil {
			return err
		}
		places = append(places, place)
		return nil
	})
	return places, err
}

// rowsAfter is RowPlacesAfter with the rows and their stored values, in manual order.
func rowsAfter(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, after *RowPlace,
	limit int) ([]DatabaseRow, error) {
	places, err := RowPlacesAfter(ctx, tx, workspaceID, databaseID, after, limit)
	if err != nil || len(places) == 0 {
		return nil, err
	}
	ids := make([]string, len(places))
	for i, place := range places {
		ids[i] = place.ID.String()
	}
	rows, err := rowsAmong(ctx, tx, databaseID, ids)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b DatabaseRow) int {
		return cmp.Or(cmp.Compare(a.Position, b.Position), strings.Compare(a.ID.String(), b.ID.String()))
	})
	return rows, nil
}

// childrenInTx is the live rows or templates in manual order (only those with an id in among, unless among is
// nil), with their stored values.
func childrenInTx(ctx context.Context, tx *sql.Tx, databaseID id.ID, children Children,
	among []string) ([]DatabaseRow, error) {
	if among != nil && len(among) == 0 {
		return nil, nil
	}
	scope := func(query *db.SqlBuilder) *db.SqlBuilder {
		query.PushBind(databaseID).Push(" AND pages.deleted_at IS NULL AND " + children.filter())
		if among != nil {
			query.Push(" AND pages.id IN (")
			list := query.Separated(", ")
			for _, rowID := range among {
				list.PushBind(rowID)
			}
			query.Push(")")
		}
		return query
	}
	pages := scope(db.NewSqlBuilder("SELECT id, title, icon, position, version, created_at, creator_id, " +
		"updated_at, updated_by, content_text <> '' AS has_content FROM pages WHERE pages.parent_id = ")).
		Push(" ORDER BY position, id")
	var rows []DatabaseRow
	err := each(ctx, tx, pages.SQL(), pages.Args(), func(r *sql.Rows) error {
		var row DatabaseRow
		var version int64
		if err := r.Scan(&row.ID, &row.Title, &row.Icon, &row.Position, &version, &row.CreatedAt, &row.CreatedBy,
			&row.UpdatedAt, &row.UpdatedBy, &row.HasContent); err != nil {
			return err
		}
		if version < 0 {
			return ErrCorrupt
		}
		row.Version = uint64(version)
		row.Values = map[string]any{}
		rows = append(rows, row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	values := map[string]map[string]any{}
	stored := scope(db.NewSqlBuilder("SELECT page_property_values.page_id AS page_id, " +
		"page_property_values.property_id AS property_id, page_property_values.value_json AS value_json " +
		"FROM page_property_values JOIN pages ON pages.id = page_property_values.page_id WHERE pages.parent_id = "))
	err = each(ctx, tx, stored.SQL(), stored.Args(), func(r *sql.Rows) error {
		var pageID, propertyID, text string
		if err := r.Scan(&pageID, &propertyID, &text); err != nil {
			return err
		}
		value, err := decodeStored(text)
		if err != nil {
			return err
		}
		if values[pageID] == nil {
			values[pageID] = map[string]any{}
		}
		values[pageID][propertyID] = value
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if stored, ok := values[rows[i].ID.String()]; ok {
			rows[i].Values = stored
		}
	}
	return rows, nil
}

// singleRow is one live row with its computed values (in UTC), as a write returns it.
func singleRow(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID, rowID id.ID) (DatabaseRow, error) {
	detail, err := rowDetail(ctx, tx, scope, databaseID, rowID)
	return detail.Row, err
}

// rowDetail is singleRow and the pages its relation values link to.
func rowDetail(ctx context.Context, tx *sql.Tx, scope ComputeScope, databaseID, rowID id.ID) (RowDetail, error) {
	rows, err := rowsInTx(ctx, tx, databaseID, []string{rowID.String()})
	if err != nil {
		return RowDetail{}, err
	}
	if len(rows) == 0 {
		return RowDetail{}, ErrNotFound
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return RowDetail{}, err
	}
	computed, err := computedFill(ctx, tx, scope, databaseID, properties, rows)
	if err != nil {
		return RowDetail{}, err
	}
	return RowDetail{Row: rows[0], RelatedPages: computed.RelatedPages}, nil
}
