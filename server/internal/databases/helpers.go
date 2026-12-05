package databases

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// each runs query and calls scan for every row.
func each(ctx context.Context, q db.Querier, query string, args []any, scan func(rows *sql.Rows) error) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// strings1 is a query of one text column.
func strings1(ctx context.Context, q db.Querier, query string, args ...any) ([]string, error) {
	var out []string
	err := each(ctx, q, query, args, func(rows *sql.Rows) error {
		var value string
		if err := rows.Scan(&value); err != nil {
			return err
		}
		out = append(out, value)
		return nil
	})
	return out, err
}

// ids1 is a query of one id column.
func ids1(ctx context.Context, q db.Querier, query string, args ...any) ([]id.ID, error) {
	texts, err := strings1(ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	out := make([]id.ID, 0, len(texts))
	for _, text := range texts {
		parsed, err := parseID(text)
		if err != nil {
			return nil, err
		}
		out = append(out, parsed)
	}
	return out, nil
}

// decodeStored parses a stored JSON text as a JSON value; bad JSON is ErrCorrupt.
func decodeStored(text string) (any, error) {
	var value any
	if err := jsonx.Decode([]byte(text), &value); err != nil {
		return nil, ErrCorrupt
	}
	return value, nil
}

// marshalText is the JSON text of v.
func marshalText(v any) (string, error) {
	text, err := jsonx.Marshal(v)
	if err != nil {
		return "", ErrCorrupt
	}
	return string(text), nil
}

// renumberPages sets position = index for each page id.
func renumberPages(ctx context.Context, tx *sql.Tx, ids []id.ID) error {
	for position, pageID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE pages SET position = $1 WHERE id = $2 AND position <> $3",
			int64(position), pageID, int64(position)); err != nil {
			return err
		}
	}
	return nil
}

// renumberRows sets position to the index for each id of a database's properties or views.
func renumberRows(ctx context.Context, tx *sql.Tx, table string, ids []id.ID) error {
	for position, rowID := range ids {
		if _, err := tx.ExecContext(ctx, "UPDATE "+table+" SET position = $1 WHERE id = $2 AND position <> $3",
			int64(position), rowID, int64(position)); err != nil {
			return err
		}
	}
	return nil
}

func propertiesIDs(properties []Property) []id.ID {
	out := make([]id.ID, len(properties))
	for i, property := range properties {
		out[i] = property.ID
	}
	return out
}

// insertIndex: position clamped to 0..len; nil appends.
func insertIndex(position *int64, length int) int {
	if position == nil {
		return length
	}
	p := *position
	if p < 0 {
		p = 0
	}
	if p > int64(length) {
		return length
	}
	return int(p)
}

func findProperty(properties []Property, propertyID id.ID) *Property {
	for i := range properties {
		if properties[i].ID == propertyID {
			return &properties[i]
		}
	}
	return nil
}

func insertAt[T any](list []T, index int, value T) []T {
	list = append(list, value)
	copy(list[index+1:], list[index:])
	list[index] = value
	return list
}

func removeAt[T any](list []T, index int) []T {
	return append(list[:index:index], list[index+1:]...)
}
