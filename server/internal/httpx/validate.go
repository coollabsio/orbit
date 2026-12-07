package httpx

import (
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// The input checks that the routes share. Lengths count Unicode scalar values (runes) and bytes.

// Bounded is value when it has at most maxChars characters and maxBytes bytes, else the 422 of field.
func Bounded(value string, maxChars, maxBytes int, field string) (string, error) {
	if utf8.RuneCountInString(value) > maxChars || len(value) > maxBytes {
		return "", Validation(field)
	}
	return value, nil
}

// Text is value trimmed, when it is not empty and fits the bounds, else the 422 of field.
func Text(value string, maxChars, maxBytes int, field string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", Validation(field)
	}
	return Bounded(value, maxChars, maxBytes, field)
}

// ParseID parses a path or body identifier; a value that is not a canonical UUIDv7 gets notFound (the route's
// own not-found problem).
func ParseID(value string, notFound *Error) (id.ID, error) {
	parsed, err := id.Parse(value)
	if err != nil {
		return id.ID{}, notFound
	}
	return parsed, nil
}
