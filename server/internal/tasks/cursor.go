package tasks

// The opaque page cursors: the hex of a JSON object that names the query it belongs to (fingerprint) and
// the sort key of the last item of the page.

import (
	"encoding/hex"
	"strconv"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

type cursor struct {
	Version     uint8    `json:"version"`
	Fingerprint string   `json:"fingerprint"`
	Key         []string `json:"key"`
}

// finishPage cuts items (fetched with limit+1 rows) to limit, and when more are left sets the cursor of the last
// item kept (finish_page).
func finishPage[T any](items []T, limit int, fingerprint string, key func(T) []string) (Page[T], error) {
	if items == nil {
		items = []T{}
	}
	hasMore := len(items) > limit
	if hasMore {
		items = items[:limit]
	}
	page := Page[T]{Items: items}
	if hasMore && len(items) > 0 {
		next, err := encodeCursor(fingerprint, key(items[len(items)-1]))
		if err != nil {
			return Page[T]{}, err
		}
		page.NextCursor = &next
	}
	return page, nil
}

func encodeCursor(fingerprint string, key []string) (string, error) {
	if key == nil {
		key = []string{}
	}
	encoded, err := jsonx.Marshal(cursor{Version: 1, Fingerprint: fingerprint, Key: key})
	if err != nil {
		return "", ErrInvalidCursor
	}
	return hex.EncodeToString(encoded), nil
}

// decodeCursor reads a cursor: an even number of at most 8192 hex digits (each byte is two characters, and "+f" is 0x0f), then the JSON object with no other field.
func decodeCursor(value string) (cursor, error) {
	if len(value)%2 != 0 || len(value) > 8192 {
		return cursor{}, ErrInvalidCursor
	}
	decoded := make([]byte, 0, len(value)/2)
	for i := 0; i < len(value); i += 2 {
		pair := value[i : i+2]
		if pair[0] == '+' {
			pair = pair[1:]
		}
		b, err := strconv.ParseUint(pair, 16, 8)
		if err != nil {
			return cursor{}, ErrInvalidCursor
		}
		decoded = append(decoded, byte(b))
	}
	var c struct {
		Version     *uint8    `json:"version"`
		Fingerprint *string   `json:"fingerprint"`
		Key         *[]string `json:"key"`
	}
	if !utf8.Valid(decoded) || httpx.DecodeStrict(decoded, &c) != nil ||
		c.Version == nil || c.Fingerprint == nil || c.Key == nil {
		return cursor{}, ErrInvalidCursor
	}
	return cursor{Version: *c.Version, Fingerprint: *c.Fingerprint, Key: *c.Key}, nil
}

// validatedCursor is the key of a cursor of this query (fingerprint); nil without a cursor (validated_cursor).
func validatedCursor(value *string, fingerprint string) ([]string, error) {
	if value == nil {
		return nil, nil
	}
	c, err := decodeCursor(*value)
	if err != nil {
		return nil, err
	}
	if c.Version != 1 || c.Fingerprint != fingerprint {
		return nil, ErrInvalidCursor
	}
	if c.Key == nil {
		c.Key = []string{}
	}
	return c.Key, nil
}

// cursorPair is a two-part key (a sort value and the id of the last item); ok is false without a cursor
// (cursor_pair).
func cursorPair(value *string, fingerprint string) (sortValue string, lastID id.ID, ok bool, err error) {
	key, err := validatedCursor(value, fingerprint)
	if err != nil || key == nil {
		return "", id.ID{}, false, err
	}
	if len(key) != 2 {
		return "", id.ID{}, false, ErrInvalidCursor
	}
	lastID, err = id.Parse(key[1])
	if err != nil {
		return "", id.ID{}, false, ErrInvalidCursor
	}
	return key[0], lastID, true, nil
}

// cursorI64Pair is cursorPair whose sort value is an int64.
func cursorI64Pair(value *string, fingerprint string) (sortValue int64, lastID id.ID, ok bool, err error) {
	text, lastID, ok, err := cursorPair(value, fingerprint)
	if err != nil || !ok {
		return 0, id.ID{}, false, err
	}
	// ParseInt in base 10 reads an optional sign, then digits.
	sortValue, err = strconv.ParseInt(text, 10, 64)
	if err != nil {
		return 0, id.ID{}, false, ErrInvalidCursor
	}
	return sortValue, lastID, true, nil
}
