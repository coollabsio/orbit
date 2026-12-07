// Package id is Orbit's persistent identifier: a UUIDv7, stored and sent as its
// canonical lowercase text.
package id

import (
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ID is a time-ordered identifier. The zero value is not a valid ID; use New or Parse.
type ID uuid.UUID

var (
	ErrNotCanonical = errors.New("ID must use the canonical lowercase UUID representation")
	ErrNotVersion7  = errors.New("ID must be a UUIDv7")
)

// New makes a UUIDv7 for now.
func New() ID {
	u, err := uuid.NewV7()
	if err != nil {
		panic(fmt.Sprintf("uuid v7: %v", err))
	}
	return ID(u)
}

// Parse accepts only the canonical lowercase form of a UUIDv7.
func Parse(value string) (ID, error) {
	u, err := uuid.Parse(value)
	if err != nil {
		return ID{}, fmt.Errorf("invalid UUID: %w", err)
	}
	if u.String() != value {
		return ID{}, ErrNotCanonical
	}
	if u.Version() != 7 || u.Variant() != uuid.RFC4122 {
		return ID{}, ErrNotVersion7
	}
	return ID(u), nil
}

// MustParse is Parse for trusted text such as constants in tests.
func MustParse(value string) ID {
	parsed, err := Parse(value)
	if err != nil {
		panic(err)
	}
	return parsed
}

func (i ID) String() string { return uuid.UUID(i).String() }

func (i ID) IsZero() bool { return i == ID{} }

// Bytes is the 16 bytes of the identifier.
func (i ID) Bytes() [16]byte { return [16]byte(i) }

func (i ID) MarshalText() ([]byte, error) { return []byte(i.String()), nil }

func (i *ID) UnmarshalText(text []byte) error {
	parsed, err := Parse(string(text))
	if err != nil {
		return err
	}
	*i = parsed
	return nil
}

// Value binds the ID as TEXT.
func (i ID) Value() (driver.Value, error) { return i.String(), nil }

// Scan reads a TEXT column. A stored value that does not parse is an error.
func (i *ID) Scan(src any) error {
	switch v := src.(type) {
	case string:
		return i.UnmarshalText([]byte(v))
	case []byte:
		return i.UnmarshalText(v)
	default:
		return fmt.Errorf("cannot scan %T into an id.ID", src)
	}
}

// Ptr is an optional ID column or field: nil for NULL.
func Ptr(i ID) *ID { return &i }
