package databases

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Unique ID properties. The server numbers every row (trashed ones too) from config.next.

const maxPrefixChars = 10

// parseUniqueIdConfig parses a stored or client config; an empty prefix is none.
func parseUniqueIdConfig(config json.RawMessage) (UniqueIdConfig, error) {
	var value UniqueIdConfig
	if err := json.Unmarshal(config, &value); err != nil {
		return value, fieldError("config")
	}
	if value.Prefix != nil && *value.Prefix == "" {
		value.Prefix = nil
	}
	if value.Prefix != nil {
		prefix := *value.Prefix
		ok := utf8.RuneCountInString(prefix) <= maxPrefixChars
		for _, r := range prefix {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
				ok = false
			}
		}
		if !ok {
			return value, fieldError("config.prefix")
		}
	}
	if value.Next < 1 {
		return value, fieldError("config.next")
	}
	return value, nil
}

// uniqueIDText is PREFIX-12, or 12 without a prefix.
func uniqueIDText(kind PropertyKind, number int64) string {
	if kind.Type == TypeUniqueID && kind.UniqueID.Prefix != nil {
		return *kind.UniqueID.Prefix + "-" + strconv.FormatInt(number, 10)
	}
	return strconv.FormatInt(number, 10)
}

// keepNext is kind as a client set it, with the stored counter of current.
func keepNext(current, kind PropertyKind) PropertyKind {
	if current.Type == TypeUniqueID && kind.Type == TypeUniqueID {
		kind.UniqueID.Next = current.UniqueID.Next
	}
	return kind
}

// freshUniqueID is a new property of kind (counting from 1), unless the database has a unique
// ID already.
func freshUniqueID(properties []Property, kind PropertyKind) (PropertyKind, error) {
	if kind.Type != TypeUniqueID {
		return kind, nil
	}
	for _, property := range properties {
		if property.Kind.Type == TypeUniqueID {
			return kind, fieldError("type")
		}
	}
	kind.UniqueID.Next = 1
	return kind, nil
}

// RawValue is a property id with a raw JSON value as a client sent it (decoded with jsonx.Decode).
type RawValue struct {
	PropertyID id.ID
	Value      any
}

// UniqueNumber is a property id with a unique ID number.
type UniqueNumber struct {
	PropertyID id.ID
	Number     int64
}

// takeImported takes the unique ID numbers out of an import's values; the import keeps them.
func takeImported(properties []Property, values []RawValue) ([]RawValue, []UniqueNumber) {
	var numbers []UniqueNumber
	kept := values[:0:0]
	for _, value := range values {
		property := findProperty(properties, value.PropertyID)
		unique := property != nil && property.Kind.Type == TypeUniqueID
		if unique {
			if number, ok := asI64(value.Value); ok && number > 0 {
				numbers = append(numbers, UniqueNumber{PropertyID: value.PropertyID, Number: number})
			}
			continue
		}
		kept = append(kept, value)
	}
	return kept, numbers
}

func uniqueConfigText(config UniqueIdConfig) string {
	text, _ := marshalText(toValue(config))
	return text
}

// numberRows numbers the rows of databaseID that have no number (trashed ones too), by created_at then id,
// from the larger of next and the highest stored number + 1. It updates the property in properties and returns
// the numbered rows (their search text is stale).
func numberRows(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, properties []Property,
	actorID id.ID, now timestamp.Millis) ([]id.ID, error) {
	var property *Property
	for i := range properties {
		if properties[i].Kind.Type == TypeUniqueID {
			property = &properties[i]
			break
		}
	}
	if property == nil {
		return nil, nil
	}
	rows, err := strings1(ctx, tx, "SELECT pages.id FROM pages WHERE pages.workspace_id = $1 AND pages.parent_id = $2 "+
		"AND "+notTemplate+" AND NOT EXISTS (SELECT 1 FROM page_property_values "+
		"WHERE page_property_values.page_id = pages.id AND page_property_values.property_id = $3) "+
		"ORDER BY pages.created_at, pages.id", workspaceID, databaseID, property.ID)
	if err != nil {
		return nil, err
	}
	next, err := nextUniqueNumber(ctx, tx, property)
	if err != nil {
		return nil, err
	}
	numbered := make([]id.ID, 0, len(rows))
	for _, row := range rows {
		if err := upsertValue(ctx, tx, workspaceID, row, property.ID, CellValue{Kind: CellUniqueID, UniqueID: next},
			actorID, now); err != nil {
			return nil, err
		}
		rowID, err := parseID(row)
		if err != nil {
			return nil, err
		}
		numbered = append(numbered, rowID)
		next++
	}
	return numbered, setNextUniqueNumber(ctx, tx, property, next)
}

// nextUniqueNumber is the number the next row of the unique ID property gets: the larger of its next and the
// highest stored number + 1.
func nextUniqueNumber(ctx context.Context, tx *sql.Tx, property *Property) (int64, error) {
	var highest sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT CAST(MAX(CAST(value_json AS BIGINT)) AS BIGINT) FROM page_property_values "+
		"WHERE property_id = $1", property.ID).Scan(&highest); err != nil {
		return 0, err
	}
	next := int64(1)
	if highest.Valid {
		next = highest.Int64 + 1
	}
	return max(next, property.Kind.UniqueID.Next), nil
}

// setNextUniqueNumber stores next as the next number of the unique ID property, in property too.
func setNextUniqueNumber(ctx context.Context, tx *sql.Tx, property *Property, next int64) error {
	config := &property.Kind.UniqueID
	if next == config.Next {
		return nil
	}
	config.Next = next
	_, err := tx.ExecContext(ctx, "UPDATE database_properties SET config_json = $1 WHERE id = $2",
		uniqueConfigText(*config), property.ID)
	return err
}

// clearUniqueID drops the number of pageID (a copy or a template is not the row it came from).
func clearUniqueID(ctx context.Context, tx *sql.Tx, databaseID, pageID id.ID) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM page_property_values WHERE page_id = $1 AND property_id IN "+
		"(SELECT id FROM database_properties WHERE database_id = $2 AND type = 'unique_id')", pageID, databaseID)
	return err
}

// keepImported keeps the numbers an import brought for row (just made): the value becomes the import's, and
// next stays above it.
func keepImported(ctx context.Context, tx *sql.Tx, workspaceID, databaseID id.ID, row *DatabaseRow,
	numbers []UniqueNumber, actorID id.ID, now timestamp.Millis) error {
	if len(numbers) == 0 {
		return nil
	}
	propertyID, number := numbers[0].PropertyID, numbers[0].Number
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	property := findProperty(properties, propertyID)
	if property == nil || property.Kind.Type != TypeUniqueID {
		return nil
	}
	config := &property.Kind.UniqueID
	given := config.Next
	if value, ok := asI64(row.Values[propertyID.String()]); ok {
		given = value
	}
	config.Next = max(given, number+1)
	if _, err := tx.ExecContext(ctx, "UPDATE database_properties SET config_json = $1 WHERE id = $2",
		uniqueConfigText(*config), propertyID); err != nil {
		return err
	}
	if err := upsertValue(ctx, tx, workspaceID, row.ID.String(), propertyID,
		CellValue{Kind: CellUniqueID, UniqueID: number}, actorID, now); err != nil {
		return err
	}
	row.Values[propertyID.String()] = number
	return refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(row.ID))
}

// RenumberCopy: a copy of a row (a duplicate, a restore) stays in databaseID as a new row: it gets a new number
// instead of the copied one.
func RenumberCopy(ctx context.Context, tx *sql.Tx, workspaceID, databaseID, pageID, actorID id.ID,
	now timestamp.Millis) error {
	if err := clearUniqueID(ctx, tx, databaseID, pageID); err != nil {
		return err
	}
	properties, err := propertiesInTx(ctx, tx, databaseID)
	if err != nil {
		return err
	}
	numbered, err := numberRows(ctx, tx, workspaceID, databaseID, properties, actorID, now)
	if err != nil || len(numbered) == 0 {
		return err
	}
	return refreshSearchText(ctx, tx, workspaceID, databaseID, properties, searchOne(pageID))
}
