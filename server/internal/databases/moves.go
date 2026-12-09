package databases

// Pages moving into and out of a database (spec P2 item 8): what happens to a page's property values
// when its database changes.

import (
	"context"
	"database/sql"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// CarryRowValues runs inside the move transaction, after the page has its new parent: it carries the values of
// pageID from database from to database to (nil: not a row). A value moves when to has a property with the same
// name (case ignored) and type whose options hold it (by id or name); every other value is deleted. It refreshes
// the row's search text (NULL outside a database) and records a realtime event on each database. It returns how
// many values were deleted, counting a multi-select that keeps only some of its options.
func CarryRowValues(ctx context.Context, tx *sql.Tx, workspaceID, pageID id.ID, from, to *id.ID, actorID id.ID,
	requestID string, now timestamp.Millis) (uint64, error) {
	if (from == nil && to == nil) || (from != nil && to != nil && *from == *to) {
		return 0, nil
	}
	var source, target []Property
	var err error
	if from != nil {
		if source, err = propertiesInTx(ctx, tx, *from); err != nil {
			return 0, err
		}
	}
	if to != nil {
		if target, err = propertiesInTx(ctx, tx, *to); err != nil {
			return 0, err
		}
	}
	type stored struct{ propertyID, valueJSON string }
	var list []stored
	if err := each(ctx, tx, "SELECT property_id, value_json FROM page_property_values WHERE page_id = $1 "+
		"ORDER BY property_id", []any{pageID}, func(rows *sql.Rows) error {
		var item stored
		if err := rows.Scan(&item.propertyID, &item.valueJSON); err != nil {
			return err
		}
		list = append(list, item)
		return nil
	}); err != nil {
		return 0, err
	}
	var kept []PropertyValue
	var dropped uint64
	for _, item := range list {
		propertyID, err := parseID(item.propertyID)
		if err != nil {
			return 0, err
		}
		raw, err := decodeStored(item.valueJSON)
		if err != nil {
			return 0, err
		}
		var carried *PropertyValue
		whole := false
		if property := findProperty(source, propertyID); property != nil {
			carried, whole = carry(*property, raw, target)
		}
		switch {
		case carried != nil:
			kept = append(kept, *carried)
			if !whole {
				dropped++
			}
		default:
			dropped++
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM page_property_values WHERE page_id = $1", pageID); err != nil {
		return 0, err
	}
	// Links belong to the database's relation properties (spec 11.3): they go on both sides.
	if err := DropRowLinks(ctx, tx, pageID); err != nil {
		return 0, err
	}
	row := pageID.String()
	for _, value := range kept {
		if err := upsertValue(ctx, tx, workspaceID, row, value.PropertyID, *value.Value, actorID, now); err != nil {
			return 0, err
		}
	}
	if to != nil {
		if _, err := numberRows(ctx, tx, workspaceID, *to, target, actorID, now); err != nil {
			return 0, err
		}
		if err := refreshSearchText(ctx, tx, workspaceID, *to, target, searchOne(pageID)); err != nil {
			return 0, err
		}
	} else if _, err := tx.ExecContext(ctx, "UPDATE pages SET property_text = NULL WHERE id = $1", row); err != nil {
		return 0, err
	}
	for _, event := range []struct {
		databaseID *id.ID
		action     string
	}{{from, "database.row_removed"}, {to, "database.row_added"}} {
		if event.databaseID == nil {
			continue
		}
		if err := recordWith(ctx, tx, workspaceID, actorID, event.action, *event.databaseID,
			map[string]any{"row_id": row}, requestID, now); err != nil {
			return 0, err
		}
	}
	return dropped, nil
}

// carry is the value raw of property as a value of the matching property of target, if it has one, and whether
// all of it fits there (a multi-select can keep only some of its options).
func carry(property Property, raw any, target []Property) (*PropertyValue, bool) {
	value, err := parseValue(property.Kind, raw)
	if err != nil || value == nil {
		return nil, false
	}
	name := strings.ToLower(property.Name)
	var into *Property
	for i := range target {
		if target[i].Kind.Type == property.Kind.Type && strings.ToLower(target[i].Name) == name {
			into = &target[i]
			break
		}
	}
	if into == nil {
		return nil, false
	}
	whole := true
	switch value.Kind {
	case CellChoice:
		option, ok := optionIn(property.Kind, into.Kind, value.Text)
		if !ok {
			return nil, false
		}
		value.Text = option
	case CellChoices:
		var kept []string
		for _, choice := range value.Choices {
			if option, ok := optionIn(property.Kind, into.Kind, choice); ok {
				kept = append(kept, option)
			}
		}
		if len(kept) == 0 {
			return nil, false
		}
		whole = len(kept) == len(value.Choices)
		value.Choices = kept
	case CellUniqueID:
		// The new database numbers the row itself.
		return nil, false
	}
	value, err = parseValue(into.Kind, jsonValue(value.ToJSON()))
	if err != nil || value == nil {
		return nil, false
	}
	return &PropertyValue{PropertyID: into.ID, Value: value}, whole
}

// optionIn is the option of to for option optionID of from: the same id, else the same name.
func optionIn(from, to PropertyKind, optionID string) (string, bool) {
	if to.HasOption(optionID) {
		return optionID, true
	}
	if !from.HasOption(optionID) || !to.HasOptions() {
		return "", false
	}
	name := from.OptionName(optionID)
	for _, option := range to.Options {
		if option.Name == name {
			return option.ID, true
		}
	}
	return "", false
}
