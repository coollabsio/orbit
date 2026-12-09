// Package serdejson reads JSON with the rules of Orbit 0.5.1 (serde_json 1.0, default features), so that the mail
// package accepts and refuses exactly the payloads that older servers accepted and refused:
//
//   - A Value (serde_json::Value): strings must be valid UTF-8 without lone surrogate escapes,
//     numbers are u64, i64 or f64 (an f64 out of range is an error), objects keep the last of
//     duplicate keys, nesting is limited to 127 levels.
//   - A struct (#[derive(Deserialize)]): field names are case-sensitive, a known field twice is an
//     error, unknown fields are skipped with serde_json's lax skip (no UTF-8, surrogate or number
//     range check, no depth limit), and a JSON array fills the fields in order.
//
// encoding/json differs on each of these points (case-insensitive names, last duplicate wins,
// invalid UTF-8 replaced, null into a string ignored), so it is not used for request bodies.
package serdejson

import (
	"strconv"
	"unicode/utf8"
)

// Error is a parse error; only its presence matters for parity.
type Error struct {
	Msg    string
	Offset int
}

func (e *Error) Error() string { return "json: " + e.Msg + " at byte " + strconv.Itoa(e.Offset) }

// Decoder reads one JSON document like serde_json::Deserializer over a slice.
type Decoder struct {
	data      []byte
	pos       int
	remaining int // serde_json's remaining_depth
}

// NewDecoder starts at the beginning of data.
func NewDecoder(data []byte) *Decoder { return &Decoder{data: data, remaining: 128} }

func (d *Decoder) fail(msg string) error { return &Error{Msg: msg, Offset: d.pos} }

// skipWS skips JSON whitespace and returns the next byte without consuming it.
func (d *Decoder) skipWS() (byte, bool) {
	for d.pos < len(d.data) {
		switch c := d.data[d.pos]; c {
		case ' ', '\n', '\t', '\r':
			d.pos++
		default:
			return c, true
		}
	}
	return 0, false
}

func (d *Decoder) peekOrNull() byte {
	if d.pos < len(d.data) {
		return d.data[d.pos]
	}
	return 0
}

// End checks that only whitespace follows the value (serde_json's Deserializer::end).
func (d *Decoder) End() error {
	if _, ok := d.skipWS(); ok {
		return d.fail("trailing characters")
	}
	return nil
}

func (d *Decoder) enter() error {
	d.remaining--
	if d.remaining == 0 {
		return d.fail("recursion limit exceeded")
	}
	return nil
}

func (d *Decoder) leave() { d.remaining++ }

func (d *Decoder) parseIdent(rest string) error {
	for i := 0; i < len(rest); i++ {
		if d.pos >= len(d.data) {
			return d.fail("EOF while parsing a value")
		}
		if d.data[d.pos] != rest[i] {
			d.pos++
			return d.fail("expected ident")
		}
		d.pos++
	}
	return nil
}

// ---------------------------------------------------------------------------------- strings

// parseStr reads a string after its opening quote, as serde_json's parse_str (validating).
func (d *Decoder) parseStr() (string, error) {
	var buf []byte
	start := d.pos
	for {
		for d.pos < len(d.data) {
			c := d.data[d.pos]
			if c == '"' || c == '\\' || c < 0x20 {
				break
			}
			d.pos++
		}
		if d.pos == len(d.data) {
			return "", d.fail("EOF while parsing a string")
		}
		switch d.data[d.pos] {
		case '"':
			buf = append(buf, d.data[start:d.pos]...)
			d.pos++
			if !utf8.Valid(buf) {
				return "", d.fail("invalid unicode code point")
			}
			return string(buf), nil
		case '\\':
			buf = append(buf, d.data[start:d.pos]...)
			d.pos++
			var err error
			if buf, err = d.parseEscape(buf); err != nil {
				return "", err
			}
			start = d.pos
		default:
			d.pos++
			return "", d.fail("control character while parsing a string")
		}
	}
}

func (d *Decoder) parseEscape(buf []byte) ([]byte, error) {
	if d.pos >= len(d.data) {
		return nil, d.fail("EOF while parsing a string")
	}
	c := d.data[d.pos]
	d.pos++
	switch c {
	case '"', '\\', '/':
		return append(buf, c), nil
	case 'b':
		return append(buf, '\b'), nil
	case 'f':
		return append(buf, '\f'), nil
	case 'n':
		return append(buf, '\n'), nil
	case 'r':
		return append(buf, '\r'), nil
	case 't':
		return append(buf, '\t'), nil
	case 'u':
		n, err := d.hex4()
		if err != nil {
			return nil, err
		}
		if n >= 0xDC00 && n <= 0xDFFF {
			return nil, d.fail("lone leading surrogate in hex escape")
		}
		if n < 0xD800 || n > 0xDBFF {
			return utf8.AppendRune(buf, rune(n)), nil
		}
		if d.pos >= len(d.data) {
			return nil, d.fail("EOF while parsing a string")
		}
		if d.data[d.pos] != '\\' {
			d.pos++
			return nil, d.fail("unexpected end of hex escape")
		}
		d.pos++
		if d.pos >= len(d.data) {
			return nil, d.fail("EOF while parsing a string")
		}
		if d.data[d.pos] != 'u' {
			d.pos++
			return nil, d.fail("unexpected end of hex escape")
		}
		d.pos++
		n2, err := d.hex4()
		if err != nil {
			return nil, err
		}
		if n2 < 0xDC00 || n2 > 0xDFFF {
			return nil, d.fail("lone leading surrogate in hex escape")
		}
		r := (rune(n-0xD800)<<10 | rune(n2-0xDC00)) + 0x10000
		return utf8.AppendRune(buf, r), nil
	default:
		return nil, d.fail("invalid escape")
	}
}

func hexVal(c byte) (uint16, bool) {
	switch {
	case c >= '0' && c <= '9':
		return uint16(c - '0'), true
	case c >= 'a' && c <= 'f':
		return uint16(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return uint16(c-'A') + 10, true
	}
	return 0, false
}

func (d *Decoder) hex4() (uint16, error) {
	if len(d.data)-d.pos < 4 {
		d.pos = len(d.data)
		return 0, d.fail("EOF while parsing a string")
	}
	var n uint16
	ok := true
	for i := 0; i < 4; i++ {
		v, good := hexVal(d.data[d.pos+i])
		ok = ok && good
		n = n<<4 | v
	}
	d.pos += 4
	if !ok {
		return 0, d.fail("invalid escape")
	}
	return n, nil
}

// ignoreStr skips a string after its opening quote, as serde_json's ignore_str: control
// characters and bad escapes are errors, but neither UTF-8 nor surrogates are checked.
func (d *Decoder) ignoreStr() error {
	for {
		for d.pos < len(d.data) {
			c := d.data[d.pos]
			if c == '"' || c == '\\' || c < 0x20 {
				break
			}
			d.pos++
		}
		if d.pos == len(d.data) {
			return d.fail("EOF while parsing a string")
		}
		switch d.data[d.pos] {
		case '"':
			d.pos++
			return nil
		case '\\':
			d.pos++
			if d.pos >= len(d.data) {
				return d.fail("EOF while parsing a string")
			}
			c := d.data[d.pos]
			d.pos++
			switch c {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if _, err := d.hex4(); err != nil {
					return err
				}
			default:
				return d.fail("invalid escape")
			}
		default:
			return d.fail("control character while parsing a string")
		}
	}
}

// ---------------------------------------------------------------------------------- sequences and maps

// hasNextElement is serde_json's SeqAccess::has_next_element.
func (d *Decoder) hasNextElement(first *bool) (bool, error) {
	c, ok := d.skipWS()
	if !ok {
		return false, d.fail("EOF while parsing a list")
	}
	if c == ']' {
		return false, nil
	}
	if *first {
		*first = false
		return true, nil
	}
	if c != ',' {
		return false, d.fail("expected `,` or `]`")
	}
	d.pos++
	c, ok = d.skipWS()
	switch {
	case !ok:
		return false, d.fail("EOF while parsing a value")
	case c == ']':
		return false, d.fail("trailing comma")
	}
	return true, nil
}

func (d *Decoder) endSeq() error {
	c, ok := d.skipWS()
	switch {
	case !ok:
		return d.fail("EOF while parsing a list")
	case c == ']':
		d.pos++
		return nil
	case c == ',':
		d.pos++
		if c, ok := d.skipWS(); ok && c == ']' {
			return d.fail("trailing comma")
		}
	}
	return d.fail("trailing characters")
}

// nextKey is serde_json's MapAccess::next_key for a string key (always validated).
func (d *Decoder) nextKey(first *bool) (string, bool, error) {
	c, ok := d.skipWS()
	if !ok {
		return "", false, d.fail("EOF while parsing an object")
	}
	if c == '}' {
		return "", false, nil
	}
	if *first {
		*first = false
		if c != '"' {
			return "", false, d.fail("key must be a string")
		}
	} else {
		if c != ',' {
			return "", false, d.fail("expected `,` or `}`")
		}
		d.pos++
		c, ok = d.skipWS()
		switch {
		case !ok:
			return "", false, d.fail("EOF while parsing a value")
		case c == '}':
			return "", false, d.fail("trailing comma")
		case c != '"':
			return "", false, d.fail("key must be a string")
		}
	}
	d.pos++
	key, err := d.parseStr()
	if err != nil {
		return "", false, err
	}
	c, ok = d.skipWS()
	if !ok {
		return "", false, d.fail("EOF while parsing an object")
	}
	if c != ':' {
		return "", false, d.fail("expected `:`")
	}
	d.pos++
	return key, true, nil
}

func (d *Decoder) endMap() error {
	c, ok := d.skipWS()
	switch {
	case !ok:
		return d.fail("EOF while parsing an object")
	case c == '}':
		d.pos++
		return nil
	case c == ',':
		return d.fail("trailing comma")
	}
	return d.fail("trailing characters")
}

// ---------------------------------------------------------------------------------- typed values

// String reads a string: a JSON string, nothing else (not null).
func (d *Decoder) String() (string, error) {
	c, ok := d.skipWS()
	if !ok {
		return "", d.fail("EOF while parsing a value")
	}
	if c != '"' {
		return "", d.fail("invalid type: expected a string")
	}
	d.pos++
	return d.parseStr()
}

// Null reads a `null` for an Option (serde_json's deserialize_option): true and consumed when the
// value is null, false (nothing consumed) for any other value.
func (d *Decoder) Null() (bool, error) {
	c, ok := d.skipWS()
	if !ok || c != 'n' {
		return false, nil
	}
	d.pos++
	return true, d.parseIdent("ull")
}

// OptString reads an `Option<String>`.
func (d *Decoder) OptString() (*string, error) {
	if null, err := d.Null(); null || err != nil {
		return nil, err
	}
	s, err := d.String()
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// Strings reads a `Vec<String>`.
func (d *Decoder) Strings() ([]string, error) {
	c, ok := d.skipWS()
	if !ok {
		return nil, d.fail("EOF while parsing a value")
	}
	if c != '[' {
		return nil, d.fail("invalid type: expected a sequence")
	}
	if err := d.enter(); err != nil {
		return nil, err
	}
	d.pos++
	out := []string{}
	first := true
	for {
		more, err := d.hasNextElement(&first)
		if err != nil {
			return nil, err
		}
		if !more {
			break
		}
		s, err := d.String()
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	d.leave()
	return out, d.endSeq()
}

// Field is one field of a #[derive(Deserialize)] struct.
type Field struct {
	Name string
	// Default: #[serde(default)], the field may be missing (also from the array form).
	Default bool
	// Option: an Option<T> without a default, which may be missing from the object form only.
	Option bool
	Decode func(*Decoder) error
}

// Struct reads a derived struct from an object (unknown fields skipped, a known field twice is an
// error) or from an array (the fields in order).
func (d *Decoder) Struct(fields ...Field) error {
	c, ok := d.skipWS()
	if !ok {
		return d.fail("EOF while parsing a value")
	}
	switch c {
	case '[':
		if err := d.enter(); err != nil {
			return err
		}
		d.pos++
		first := true
		for _, field := range fields {
			more, err := d.hasNextElement(&first)
			if err != nil {
				return err
			}
			if !more {
				if field.Default {
					continue
				}
				return d.fail("invalid length")
			}
			if err := field.Decode(d); err != nil {
				return err
			}
		}
		d.leave()
		return d.endSeq()
	case '{':
		if err := d.enter(); err != nil {
			return err
		}
		d.pos++
		seen := make([]bool, len(fields))
		first := true
		for {
			key, more, err := d.nextKey(&first)
			if err != nil {
				return err
			}
			if !more {
				break
			}
			index := -1
			for i, field := range fields {
				if field.Name == key {
					index = i
					break
				}
			}
			if index < 0 {
				if err := d.IgnoreValue(); err != nil {
					return err
				}
				continue
			}
			if seen[index] {
				return d.fail("duplicate field `" + key + "`")
			}
			seen[index] = true
			if err := fields[index].Decode(d); err != nil {
				return err
			}
		}
		for i, field := range fields {
			if !seen[i] && !field.Default && !field.Option {
				return d.fail("missing field `" + field.Name + "`")
			}
		}
		d.leave()
		return d.endMap()
	}
	return d.fail("invalid type: expected a struct")
}

// IgnoreValue skips one value as serde_json's ignore_value (for IgnoredAny): the syntax is checked,
// but not UTF-8, surrogates, number ranges or depth. It keeps its own stack, so deep input cannot
// exhaust the goroutine stack.
func (d *Decoder) IgnoreValue() error {
	var stack []byte
	var enclosing byte // 0: none
	for {
		peek, ok := d.skipWS()
		if !ok {
			return d.fail("EOF while parsing a value")
		}
		var frame byte
		switch {
		case peek == 'n':
			d.pos++
			if err := d.parseIdent("ull"); err != nil {
				return err
			}
		case peek == 't':
			d.pos++
			if err := d.parseIdent("rue"); err != nil {
				return err
			}
		case peek == 'f':
			d.pos++
			if err := d.parseIdent("alse"); err != nil {
				return err
			}
		case peek == '-':
			d.pos++
			if err := d.ignoreInteger(); err != nil {
				return err
			}
		case peek >= '0' && peek <= '9':
			if err := d.ignoreInteger(); err != nil {
				return err
			}
		case peek == '"':
			d.pos++
			if err := d.ignoreStr(); err != nil {
				return err
			}
		case peek == '[' || peek == '{':
			if enclosing != 0 {
				stack = append(stack, enclosing)
				enclosing = 0
			}
			d.pos++
			frame = peek
		default:
			return d.fail("expected value")
		}

		acceptComma := false
		if frame == 0 {
			acceptComma = true
			switch {
			case enclosing != 0:
				frame, enclosing = enclosing, 0
			case len(stack) > 0:
				frame, stack = stack[len(stack)-1], stack[:len(stack)-1]
			default:
				return nil
			}
		}

	closing:
		for {
			c, ok := d.skipWS()
			switch {
			case ok && c == ',' && acceptComma:
				d.pos++
				break closing
			case ok && c == ']' && frame == '[', ok && c == '}' && frame == '{':
			case ok:
				if acceptComma {
					return d.fail("expected `,` or end")
				}
				break closing
			default:
				return d.fail("EOF while parsing a list or object")
			}
			d.pos++
			if len(stack) == 0 {
				return nil
			}
			frame, stack = stack[len(stack)-1], stack[:len(stack)-1]
			acceptComma = true
		}

		if frame == '{' {
			c, ok := d.skipWS()
			switch {
			case !ok:
				return d.fail("EOF while parsing an object")
			case c != '"':
				return d.fail("key must be a string")
			}
			d.pos++
			if err := d.ignoreStr(); err != nil {
				return err
			}
			c, ok = d.skipWS()
			switch {
			case !ok:
				return d.fail("EOF while parsing an object")
			case c != ':':
				return d.fail("expected `:`")
			}
			d.pos++
		}
		enclosing = frame
	}
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func (d *Decoder) ignoreInteger() error {
	c := d.peekOrNull()
	if d.pos < len(d.data) {
		d.pos++
	}
	switch {
	case c == '0':
		if isDigit(d.peekOrNull()) {
			return d.fail("invalid number")
		}
	case c >= '1' && c <= '9':
		for isDigit(d.peekOrNull()) {
			d.pos++
		}
	default:
		return d.fail("invalid number")
	}
	switch d.peekOrNull() {
	case '.':
		d.pos++
		digits := false
		for isDigit(d.peekOrNull()) {
			d.pos++
			digits = true
		}
		if !digits {
			return d.fail("invalid number")
		}
		if c := d.peekOrNull(); c == 'e' || c == 'E' {
			return d.ignoreExponent()
		}
	case 'e', 'E':
		return d.ignoreExponent()
	}
	return nil
}

func (d *Decoder) ignoreExponent() error {
	d.pos++
	if c := d.peekOrNull(); c == '+' || c == '-' {
		d.pos++
	}
	c := d.peekOrNull()
	if d.pos < len(d.data) {
		d.pos++
	}
	if !isDigit(c) {
		return d.fail("invalid number")
	}
	for isDigit(d.peekOrNull()) {
		d.pos++
	}
	return nil
}
