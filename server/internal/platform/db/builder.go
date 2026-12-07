package db

import (
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
)

// SqlBuilder builds a query with bound values for both backends and writes the placeholders as $1, $2, …: SQLite
// binds them by number too, and Postgres rejects ?.
type SqlBuilder struct {
	sql  strings.Builder
	args []any
}

func NewSqlBuilder(init string) *SqlBuilder {
	b := &SqlBuilder{}
	b.sql.WriteString(init)
	return b
}

// Push appends trusted SQL text.
func (b *SqlBuilder) Push(sql string) *SqlBuilder {
	b.sql.WriteString(sql)
	return b
}

// PushBind appends a placeholder bound to value.
func (b *SqlBuilder) PushBind(value any) *SqlBuilder {
	b.args = append(b.args, value)
	b.sql.WriteByte('$')
	b.sql.WriteString(strconv.Itoa(len(b.args)))
	return b
}

// Separated appends items with separator between them, e.g. the values of an IN (…) list.
func (b *SqlBuilder) Separated(separator string) *Separated {
	return &Separated{builder: b, separator: separator, first: true}
}

func (b *SqlBuilder) SQL() string { return b.sql.String() }

// Args are the bound values, in placeholder order.
func (b *SqlBuilder) Args() []any { return b.args }

// Separated is the list writer of SqlBuilder.Separated.
type Separated struct {
	builder   *SqlBuilder
	separator string
	first     bool
}

func (s *Separated) separate() {
	if !s.first {
		s.builder.Push(s.separator)
	}
	s.first = false
}

// Push appends trusted SQL text after a separator.
func (s *Separated) Push(sql string) *Separated {
	s.separate()
	s.builder.Push(sql)
	return s
}

// PushUnseparated appends trusted SQL text without a separator.
func (s *Separated) PushUnseparated(sql string) *Separated {
	s.builder.Push(sql)
	return s
}

// PushBind appends a bound placeholder after a separator.
func (s *Separated) PushBind(value any) *Separated {
	s.separate()
	s.builder.PushBind(value)
	return s
}

// Flag is a boolean column: Orbit stores flags as 0/1 BIGINT, while Postgres expressions such as EXISTS (…)
// return a real boolean. It scans both and binds as an i64.
type Flag bool

func (f *Flag) Scan(src any) error {
	switch v := src.(type) {
	case bool:
		*f = Flag(v)
	case int64:
		*f = v != 0
	default:
		return fmt.Errorf("cannot scan %T into a Flag", src)
	}
	return nil
}

func (f Flag) Value() (driver.Value, error) {
	if f {
		return int64(1), nil
	}
	return int64(0), nil
}
