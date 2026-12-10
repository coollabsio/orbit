package databases

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// The store methods that create, change, convert and delete properties, and the queries that read
// and write them.

// NewProperty is a fresh property, or (Duplicate set) a copy of another property with its config (new option
// ids) and values, placed right after it; Name defaults to "<name> (copy)".
type NewProperty struct {
	Duplicate *id.ID
	Name      *string
	Type      PropertyType
	Config    json.RawMessage
	Position  *int64
}

// PropertyChanges of an update; nil fields stay.
type PropertyChanges struct {
	Name     *string
	Type     *PropertyType
	Config   json.RawMessage
	Position *int64
	// DryRun runs the change and returns its result without writing anything.
	DryRun bool
}

// Properties is the database's properties in order (the schema without views and rows).
func (s *Store) Properties(ctx context.Context, workspaceID, databaseID, actorID id.ID) ([]Property, error) {
	tx, err := s.db.Transaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := open(ctx, tx, workspaceID, databaseID, actorID); err != nil {
		return nil, err
	}
	return propertiesInTx(ctx, tx, databaseID)
}

func (s *Store) CreateProperty(ctx context.Context, workspaceID, databaseID, actorID id.ID, input NewProperty,
	requestID string, now timestamp.Millis) (DatabaseProperty, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return DatabaseProperty{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return DatabaseProperty{}, err
	}
	if err := unlocked(page); err != nil {
		return DatabaseProperty{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return DatabaseProperty{}, err
	}
	if len(properties) >= MaxProperties {
		return DatabaseProperty{}, ErrPropertyLimit
	}
	var property Property
	var index int
	var original *Property
	var optionIDs map[string]string
	if input.Duplicate == nil {
		if input.Type == TypeTitle {
			return DatabaseProperty{}, fieldError("type")
		}
		kind, err := ParseKind(input.Type, input.Config)
		if err != nil {
			return DatabaseProperty{}, err
		}
		if kind, err = freshUniqueID(properties, kind); err != nil {
			return DatabaseProperty{}, err
		}
		property = Property{ID: id.New(), Name: *input.Name, Kind: kind}
		scope := UTCScope(workspaceID, actorID)
		if err := relationsCheck(ctx, tx, scope, databaseID, properties, &property); err != nil {
			return DatabaseProperty{}, err
		}
		if property, err = formulaChecked(properties, property); err != nil {
			return DatabaseProperty{}, err
		}
		index = insertIndex(input.Position, len(properties))
	} else {
		at := -1
		for i, p := range properties {
			if p.ID == *input.Duplicate {
				at = i
			}
		}
		if at < 0 {
			return DatabaseProperty{}, fieldError("duplicate_of")
		}
		source := properties[at]
		if source.Kind.Type == TypeTitle || source.Kind.Type == TypeUniqueID {
			return DatabaseProperty{}, fieldError("duplicate_of")
		}
		var kind PropertyKind
		kind, optionIDs = source.Kind.WithNewOptionIDs()
		// A copied relation is one-way and starts without links.
		kind = copiedKind(kind, map[id.ID]id.ID{})
		name := copyName(source.Name)
		if input.Name != nil {
			name = *input.Name
		}
		property = Property{ID: id.New(), Name: name, Kind: kind}
		if property, err = formulaChecked(properties, property); err != nil {
			return DatabaseProperty{}, err
		}
		index = at + 1
		original = &source
	}
	if err := insertProperty(ctx, tx, workspaceID, databaseID, property, now); err != nil {
		return DatabaseProperty{}, err
	}
	properties = insertAt(properties, index, property)
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return DatabaseProperty{}, err
	}
	if original != nil {
		values, err := storedValues(ctx, tx, *original)
		if err != nil {
			return DatabaseProperty{}, err
		}
		for _, value := range values {
			if err := upsertValue(ctx, tx, workspaceID, value.Row, property.ID, value.Value.withOptionIDs(optionIDs),
				actorID, now); err != nil {
				return DatabaseProperty{}, err
			}
		}
	}
	if _, err := numberRows(ctx, tx, workspaceID, databaseID, properties, actorID, now); err != nil {
		return DatabaseProperty{}, err
	}
	views, err := rawViews(ctx, tx, databaseID, allViews)
	if err != nil {
		return DatabaseProperty{}, err
	}
	for _, view := range views {
		columns := view.Config.Columns
		at := -1
		if original != nil {
			for i, column := range columns {
				if column.PropertyID == original.ID {
					at = i
					break
				}
			}
		}
		if at >= 0 {
			column := columns[at]
			column.PropertyID = property.ID
			columns = insertAt(columns, at+1, column)
		} else {
			columns = append(columns, property.column())
		}
		view.Config.Columns = columns
		if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
			return DatabaseProperty{}, err
		}
	}
	// A copy brings values, and a new status shows its default option on every row.
	if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchAll); err != nil {
		return DatabaseProperty{}, err
	}
	scope := UTCScope(workspaceID, actorID)
	kind, err := syncPair(ctx, tx, scope, databaseID, page.Title, properties[index], nil, requestID, now)
	if err != nil {
		return DatabaseProperty{}, err
	}
	properties[index].Kind = kind
	if err := record(ctx, tx, workspaceID, actorID, "database.property_created", databaseID, requestID, now); err != nil {
		return DatabaseProperty{}, err
	}
	if err := queueComputedIn(ctx, tx, computedPayload{DatabaseID: &databaseID}, now); err != nil {
		return DatabaseProperty{}, err
	}
	if err := tx.Commit(); err != nil {
		return DatabaseProperty{}, err
	}
	out := properties[index].Output()
	out.Position = int64(index)
	return out, nil
}

func (s *Store) UpdateProperty(ctx context.Context, workspaceID, databaseID, propertyID, actorID id.ID,
	changes PropertyChanges, requestID string, now timestamp.Millis) (PropertyUpdate, error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return PropertyUpdate{}, err
	}
	defer tx.Rollback()
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return PropertyUpdate{}, err
	}
	if err := unlocked(page); err != nil {
		return PropertyUpdate{}, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return PropertyUpdate{}, err
	}
	index := -1
	for i, p := range properties {
		if p.ID == propertyID {
			index = i
		}
	}
	if index < 0 {
		return PropertyUpdate{}, ErrPropertyNotFound
	}
	current := properties[index]
	var typeChange *PropertyType
	if changes.Type != nil && *changes.Type != current.Kind.Type {
		typeChange = changes.Type
	}
	var converted, cleared uint64
	var kind PropertyKind
	switch {
	case typeChange != nil && current.Kind.Type == TypeTitle:
		return PropertyUpdate{}, ErrTitleProperty
	case typeChange != nil && (*typeChange == TypeRelation || *typeChange == TypeRollup):
		// Both need a config: create such a property instead.
		return PropertyUpdate{}, fieldError("type")
	case typeChange != nil && *typeChange == TypeTitle:
		return PropertyUpdate{}, fieldError("type")
	case typeChange != nil && *typeChange == TypeUniqueID && hasUniqueID(properties):
		return PropertyUpdate{}, fieldError("type")
	case typeChange != nil && *typeChange == TypeFormula && changes.Config != nil:
		// A formula stores no values, so its expression can come with the type change.
		values, err := storedValues(ctx, tx, current)
		if err != nil {
			return PropertyUpdate{}, err
		}
		for _, value := range values {
			cleared++
			if err := deleteValue(ctx, tx, value.Row, propertyID); err != nil {
				return PropertyUpdate{}, err
			}
		}
		if kind, err = ParseKind(TypeFormula, changes.Config); err != nil {
			return PropertyUpdate{}, err
		}
	case typeChange != nil && changes.Config != nil:
		// A type change derives the new config; set it in a second request.
		return PropertyUpdate{}, fieldError("config")
	case typeChange != nil:
		if err := detach(ctx, tx, current, false); err != nil {
			return PropertyUpdate{}, err
		}
		values, err := storedValues(ctx, tx, current)
		if err != nil {
			return PropertyUpdate{}, err
		}
		conversion := Convert(current.Kind, *typeChange, values)
		for _, value := range conversion.Values {
			if value.Value != nil {
				converted++
				if err := updateValue(ctx, tx, value.Row, propertyID, *value.Value); err != nil {
					return PropertyUpdate{}, err
				}
			} else {
				cleared++
				if err := deleteValue(ctx, tx, value.Row, propertyID); err != nil {
					return PropertyUpdate{}, err
				}
			}
		}
		kind = conversion.Kind
	case changes.Config != nil:
		next, err := ParseKind(current.Kind.Type, changes.Config)
		if err != nil {
			return PropertyUpdate{}, err
		}
		changed := current
		changed.Kind = keepNext(current.Kind, next)
		if err := relationsCheck(ctx, tx, UTCScope(workspaceID, actorID), databaseID, properties, &changed); err != nil {
			return PropertyUpdate{}, err
		}
		kind = changed.Kind
		if cleared, err = removeMissingOptions(ctx, tx, current, kind); err != nil {
			return PropertyUpdate{}, err
		}
	default:
		kind = current.Kind
	}
	property := current
	if changes.Name != nil {
		property.Name = *changes.Name
	}
	property.Kind = kind
	others := make([]Property, 0, len(properties))
	for _, other := range properties {
		if other.ID != propertyID {
			others = append(others, other)
		}
	}
	if property, err = formulaChecked(others, property); err != nil {
		return PropertyUpdate{}, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE database_properties SET name = $1, type = $2, config_json = $3, "+
		"updated_at = $4 WHERE id = $5", property.Name, string(property.Kind.Type), property.Kind.ConfigText(), now,
		propertyID); err != nil {
		return PropertyUpdate{}, err
	}
	if current.Kind.Type == TypeRelation && typeChange == nil && changes.Config != nil {
		previous := current.Kind.Relation
		kind, err := syncPair(ctx, tx, UTCScope(workspaceID, actorID), databaseID, page.Title, property, &previous,
			requestID, now)
		if err != nil {
			return PropertyUpdate{}, err
		}
		property.Kind = kind
	}
	properties = removeAt(properties, index)
	position := changes.Position
	if position == nil {
		at := int64(index)
		position = &at
	}
	index = insertIndex(position, len(properties))
	properties = insertAt(properties, index, property)
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return PropertyUpdate{}, err
	}
	if err := refreshTypes(ctx, tx, properties, now); err != nil {
		return PropertyUpdate{}, err
	}
	if typeChange != nil && *typeChange == TypeUniqueID {
		if _, err := numberRows(ctx, tx, workspaceID, databaseID, properties, actorID, now); err != nil {
			return PropertyUpdate{}, err
		}
	}
	out := properties[index].Output()
	out.Position = int64(index)
	update := PropertyUpdate{Property: out, Converted: converted, Cleared: cleared}
	if changes.DryRun {
		// Nothing is kept, so nothing is audited and no realtime event goes out.
		return update, nil
	}
	// A rename of the property itself changes no searchable text.
	if typeChange != nil || changes.Config != nil {
		if err := refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchAll); err != nil {
			return PropertyUpdate{}, err
		}
	}
	if err := record(ctx, tx, workspaceID, actorID, "database.property_updated", databaseID, requestID, now); err != nil {
		return PropertyUpdate{}, err
	}
	if err := queueComputedIn(ctx, tx, computedPayload{DatabaseID: &databaseID}, now); err != nil {
		return PropertyUpdate{}, err
	}
	return update, tx.Commit()
}

func hasUniqueID(properties []Property) bool {
	for _, property := range properties {
		if property.Kind.Type == TypeUniqueID {
			return true
		}
	}
	return false
}

// propertyValueBatch is how many values of a deleted property one transaction deletes.
const propertyValueBatch = 1_000

// DeleteProperty deletes a property and its values. The values go first, propertyValueBatch per workspace
// transaction, so no transaction holds the write lock for long; a retry after a stop deletes the rest.
func (s *Store) DeleteProperty(ctx context.Context, workspaceID, databaseID, propertyID, actorID id.ID,
	requestID string, now timestamp.Millis) error {
	check, err := s.db.Transaction(ctx)
	if err != nil {
		return err
	}
	properties, index, err := deletableProperty(ctx, check, workspaceID, databaseID, propertyID, actorID)
	check.Rollback()
	if err != nil {
		return err
	}
	// The values go before the final check: a delete refused below (the database got locked, a race) leaves the
	// property without its values.
	if err := s.deletePropertyValues(ctx, workspaceID, properties[index]); err != nil {
		return err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	properties, index, err = deletableProperty(ctx, tx, workspaceID, databaseID, propertyID, actorID)
	if err != nil {
		return err
	}
	if err := detach(ctx, tx, properties[index], true); err != nil {
		return err
	}
	// Values written since the batches go by cascade.
	if _, err := tx.ExecContext(ctx, "DELETE FROM database_properties WHERE id = $1", propertyID); err != nil {
		return err
	}
	properties = removeAt(properties, index)
	if err := refreshTypes(ctx, tx, properties, now); err != nil {
		return err
	}
	if err := renumberRows(ctx, tx, "database_properties", propertiesIDs(properties)); err != nil {
		return err
	}
	if err := refreshSearchTextLater(ctx, tx, workspaceID, databaseID, now); err != nil {
		return err
	}
	views, err := rawViews(ctx, tx, databaseID, allViews)
	if err != nil {
		return err
	}
	for _, view := range views {
		before, _ := marshalText(view.Config)
		view.Config.repair(view.Type, properties)
		after, _ := marshalText(view.Config)
		if before != after {
			if err := writeViewConfig(ctx, tx, view.ID, view.Config, now); err != nil {
				return err
			}
		}
	}
	if err := record(ctx, tx, workspaceID, actorID, "database.property_deleted", databaseID, requestID, now); err != nil {
		return err
	}
	if err := queueComputedIn(ctx, tx, computedPayload{DatabaseID: &databaseID}, now); err != nil {
		return err
	}
	return tx.Commit()
}

// deletableProperty is the database's properties and the index of propertyID, when the actor may delete it.
func deletableProperty(ctx context.Context, tx *sql.Tx, workspaceID, databaseID, propertyID,
	actorID id.ID) ([]Property, int, error) {
	page, err := open(ctx, tx, workspaceID, databaseID, actorID)
	if err != nil {
		return nil, 0, err
	}
	if err := unlocked(page); err != nil {
		return nil, 0, err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return nil, 0, err
	}
	index := slices.IndexFunc(properties, func(p Property) bool { return p.ID == propertyID })
	if index < 0 {
		return nil, 0, ErrPropertyNotFound
	}
	if properties[index].Kind.Type == TypeTitle {
		return nil, 0, ErrTitleProperty
	}
	return properties, index, nil
}

// deletePropertyValues deletes the values and links of a property, propertyValueBatch per transaction. The links
// of a two-way relation's primary side stay: the delete hands them to the synced property.
func (s *Store) deletePropertyValues(ctx context.Context, workspaceID id.ID, property Property) error {
	tables := []string{"page_property_values"}
	if relation := property.Kind.Relation; property.Kind.Type == TypeRelation &&
		!(relation.Primary && relation.SyncedPropertyID != nil) {
		tables = append(tables, "page_relations")
	}
	if property.Kind.Type == TypeFormula || property.Kind.Type == TypeRollup {
		// Without its entry no read uses the values while they go.
		if err := s.dropComputedEntry(ctx, workspaceID, property.ID); err != nil {
			return err
		}
		tables = append(tables, "page_computed_values")
	}
	for _, table := range tables {
		// The search text of a row that loses a value is cleared, so the hourly fill rewrites it even when the
		// search text job that the delete queues never finishes.
		clearText := table == "page_property_values" && inSearchText(property.Kind.Type)
		for deleted := propertyValueBatch; deleted == propertyValueBatch; {
			var err error
			if deleted, err = s.deletePropertyBatch(ctx, workspaceID, table, property.ID, clearText); err != nil {
				return err
			}
		}
	}
	return nil
}

// deletePropertyBatch deletes the rows of propertyID from table for up to propertyValueBatch pages in one
// transaction, and returns how many rows it read (a page with several links repeats). It reads the pages first
// and then deletes them by key: one DELETE … IN (SELECT … LIMIT n) made Postgres scan every remaining value of the
// property in each batch. With clearText it sets the search text of those pages to NULL.
func (s *Store) deletePropertyBatch(ctx context.Context, workspaceID id.ID, table string, propertyID id.ID,
	clearText bool) (int, error) {
	tx, err := s.db.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var pages []string
	if err := each(ctx, tx, "SELECT page_id FROM "+table+" WHERE property_id = $1 LIMIT $2",
		[]any{propertyID, int64(propertyValueBatch)}, func(r *sql.Rows) error {
			var page string
			err := r.Scan(&page)
			pages = append(pages, page)
			return err
		}); err != nil {
		return 0, err
	}
	if len(pages) == 0 {
		return 0, nil
	}
	query := db.NewSqlBuilder("DELETE FROM " + table + " WHERE property_id = ").PushBind(propertyID).
		Push(" AND page_id IN (")
	list := query.Separated(", ")
	for _, page := range pages {
		list.PushBind(page)
	}
	query.Push(")")
	if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
		return 0, err
	}
	if clearText {
		clear := db.NewSqlBuilder("UPDATE pages SET property_text = NULL WHERE id IN (")
		list := clear.Separated(", ")
		for _, page := range pages {
			list.PushBind(page)
		}
		clear.Push(")")
		if _, err := tx.ExecContext(ctx, clear.SQL(), clear.Args()...); err != nil {
			return 0, err
		}
	}
	return len(pages), tx.Commit()
}

// storedValues is every stored value of a property (live and trashed rows), parsed under its kind.
func storedValues(ctx context.Context, tx *sql.Tx, property Property) ([]RowValue, error) {
	var out []RowValue
	err := each(ctx, tx, "SELECT page_id, value_json FROM page_property_values WHERE property_id = $1 ORDER BY page_id",
		[]any{property.ID}, func(r *sql.Rows) error {
			var pageID, valueJSON string
			if err := r.Scan(&pageID, &valueJSON); err != nil {
				return err
			}
			raw, err := decodeStored(valueJSON)
			if err != nil {
				return err
			}
			value, err := parseValue(property.Kind, raw)
			if err != nil || value == nil {
				return ErrCorrupt
			}
			out = append(out, RowValue{Row: pageID, Value: value})
			return nil
		})
	return out, err
}

// removeMissingOptions removes option ids that next no longer has from the values; it returns how many values
// were cleared.
func removeMissingOptions(ctx context.Context, tx *sql.Tx, current Property, next PropertyKind) (uint64, error) {
	removed := false
	if current.Kind.HasOptions() {
		for _, option := range current.Kind.Options {
			if !next.HasOption(option.ID) {
				removed = true
			}
		}
	}
	if !removed {
		return 0, nil
	}
	values, err := storedValues(ctx, tx, current)
	if err != nil {
		return 0, err
	}
	var cleared uint64
	for _, stored := range values {
		value := *stored.Value
		var nextValue *CellValue
		changed := false
		switch value.Kind {
		case CellChoice:
			if next.HasOption(value.Text) {
				nextValue = &value
			}
		case CellChoices:
			var kept []string
			for _, choice := range value.Choices {
				if next.HasOption(choice) {
					kept = append(kept, choice)
				}
			}
			if len(kept) > 0 {
				nextValue = &CellValue{Kind: CellChoices, Choices: kept}
				changed = len(kept) != len(value.Choices)
			}
		default:
			nextValue = &value
		}
		switch {
		case nextValue == nil:
			cleared++
			if err := deleteValue(ctx, tx, stored.Row, current.ID); err != nil {
				return 0, err
			}
		case changed:
			if err := updateValue(ctx, tx, stored.Row, current.ID, *nextValue); err != nil {
				return 0, err
			}
		}
	}
	return cleared, nil
}

// propertiesInTx is the database's properties in order.
func propertiesInTx(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, databaseID id.ID) ([]Property, error) {
	var out []Property
	rows, err := q.QueryContext(ctx, "SELECT id, name, type, config_json, position FROM database_properties "+
		"WHERE database_id = $1 ORDER BY position, id", databaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var propertyID, name, propertyType, config string
		var position int64
		if err := rows.Scan(&propertyID, &name, &propertyType, &config, &position); err != nil {
			return nil, err
		}
		property, err := PropertyFromStored(propertyID, name, propertyType, config, position)
		if err != nil {
			return nil, err
		}
		out = append(out, property)
	}
	return out, rows.Err()
}

// PropertyFromStored is a property from its database_properties columns.
func PropertyFromStored(propertyID, name, propertyType, configJSON string, position int64) (Property, error) {
	t, ok := ParsePropertyType(propertyType)
	if !ok {
		return Property{}, ErrCorrupt
	}
	if !json.Valid([]byte(configJSON)) {
		return Property{}, ErrCorrupt
	}
	parsedID, err := parseID(propertyID)
	if err != nil {
		return Property{}, err
	}
	kind, err := ParseKind(t, json.RawMessage(configJSON))
	if err != nil {
		return Property{}, ErrCorrupt
	}
	return Property{ID: parsedID, Name: name, Kind: kind, Position: position}, nil
}

func insertProperty(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, property Property,
	now timestamp.Millis) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO database_properties (id, workspace_id, database_id, name, type, "+
		"config_json, position, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
		property.ID, workspaceID, databaseID, property.Name, string(property.Kind.Type), property.Kind.ConfigText(),
		property.Position, now, now)
	return err
}
