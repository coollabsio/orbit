// Package timestamp is a UTC time with millisecond precision, stored as BIGINT milliseconds and sent as RFC 3339
// text with milliseconds and a Z.
package timestamp

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Millis is milliseconds since the Unix epoch.
type Millis int64

const layout = "2006-01-02T15:04:05.000Z07:00"

func Now() Millis { return Millis(time.Now().UnixMilli()) }

func FromMillis(ms int64) Millis { return Millis(ms) }

func (m Millis) Int64() int64 { return int64(m) }

func (m Millis) Time() time.Time { return time.UnixMilli(int64(m)).UTC() }

// String is the RFC 3339 form, e.g. 2026-12-03T10:00:00.000Z.
func (m Millis) String() string { return m.Time().Format(layout) }

func (m Millis) MarshalJSON() ([]byte, error) {
	t := m.Time()
	if t.Year() < 0 || t.Year() > 9999 {
		return nil, errors.New("timestamp is outside the RFC 3339 range")
	}
	return json.Marshal(t.Format(layout))
}

// UnmarshalJSON accepts RFC 3339 text with at most millisecond precision.
func (m *Millis) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	parsed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return err
	}
	if parsed.Nanosecond()%1_000_000 != 0 {
		return errors.New("timestamp has precision finer than milliseconds")
	}
	*m = Millis(parsed.UnixMilli())
	return nil
}

func (m Millis) Value() (driver.Value, error) { return int64(m), nil }

func (m *Millis) Scan(src any) error {
	switch v := src.(type) {
	case int64:
		*m = Millis(v)
	default:
		return fmt.Errorf("cannot scan %T into a timestamp.Millis", src)
	}
	return nil
}
