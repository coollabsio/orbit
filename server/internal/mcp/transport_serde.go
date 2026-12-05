package mcp

import (
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"
)

// This file reproduces the JSON syntax error texts that the 0.5.1 server sent
// (its parser was serde_json 1.0.151): the first value is buffered, then the
// trailing bytes are checked. Clients match these texts. The parser below
// follows that library step by step, because the error position depends on
// whether it reports at the current index (error) or one byte past it
// (peek_error).

// serdeParse checks body as the 0.5.1 server did when it buffered the first value.
// It returns end, the byte offset just after the first value, or a non-empty error text (the
// text of the parser, without the "fail to deserialize request body " prefix).
func serdeParse(body []byte) (end int, errText string) {
	p := serdeParser{s: body, depth: 128}
	if msg := p.value(); msg != "" {
		return 0, msg
	}
	return p.i, ""
}

// serdeTrailing is the trailing-bytes check after a successful parse: "" or
// "trailing characters at line L column C".
func serdeTrailing(body []byte, end int) string {
	p := serdeParser{s: body, i: end}
	if p.whitespace() {
		return p.peekError("trailing characters")
	}
	return ""
}

type serdeParser struct {
	s     []byte
	i     int
	depth int // remaining_depth: 128, the recursion limit of the 0.5.1 parser
}

// errorAt formats Error::syntax at the position of byte index i
// (SliceRead::position_of_index: 1-based line, column = bytes since the last newline).
func (p *serdeParser) errorAt(i int, code string) string {
	line, startOfLine := 1, 0
	for j := 0; j < i; j++ {
		if p.s[j] == '\n' {
			line++
			startOfLine = j + 1
		}
	}
	return fmt.Sprintf("%s at line %d column %d", code, line, i-startOfLine)
}

func (p *serdeParser) error(code string) string { return p.errorAt(p.i, code) }

func (p *serdeParser) peekError(code string) string {
	return p.errorAt(min(len(p.s), p.i+1), code)
}

func (p *serdeParser) eof() bool { return p.i >= len(p.s) }

// peekOrNull is peek_or_null: the next byte, or 0 at the end.
func (p *serdeParser) peekOrNull() byte {
	if p.eof() {
		return 0
	}
	return p.s[p.i]
}

// whitespace is parse_whitespace; it reports whether a byte follows.
func (p *serdeParser) whitespace() bool {
	for !p.eof() {
		switch p.s[p.i] {
		case ' ', '\n', '\t', '\r':
			p.i++
		default:
			return true
		}
	}
	return false
}

// value is Deserializer::deserialize_any.
func (p *serdeParser) value() string {
	if !p.whitespace() {
		return p.peekError("EOF while parsing a value")
	}
	switch c := p.s[p.i]; {
	case c == 'n':
		p.i++
		return p.ident("ull")
	case c == 't':
		p.i++
		return p.ident("rue")
	case c == 'f':
		p.i++
		return p.ident("alse")
	case c == '-':
		p.i++
		return p.integer()
	case c >= '0' && c <= '9':
		return p.integer()
	case c == '"':
		p.i++
		return p.str()
	case c == '[' || c == '{':
		p.depth--
		if p.depth == 0 {
			return p.peekError("recursion limit exceeded")
		}
		p.i++
		var msg string
		if c == '[' {
			msg = p.seq()
		} else {
			msg = p.object()
		}
		if msg != "" {
			return msg
		}
		p.depth++
		p.i++ // end_seq / end_map: the loop stopped on the closing bracket
		return ""
	default:
		return p.peekError("expected value")
	}
}

func (p *serdeParser) ident(rest string) string {
	for k := 0; k < len(rest); k++ {
		if p.eof() {
			return p.error("EOF while parsing a value")
		}
		c := p.s[p.i]
		p.i++
		if c != rest[k] {
			return p.error("expected ident")
		}
	}
	return ""
}

// seq is SeqAccess::next_element_seed driven until `]`, which it leaves unread.
func (p *serdeParser) seq() string {
	for first := true; ; first = false {
		if !p.whitespace() {
			return p.peekError("EOF while parsing a list")
		}
		switch c := p.s[p.i]; {
		case c == ']':
			return ""
		case first:
		case c == ',':
			p.i++
			if !p.whitespace() {
				return p.peekError("EOF while parsing a value")
			}
			if p.s[p.i] == ']' {
				return p.peekError("trailing comma")
			}
		default:
			return p.peekError("expected `,` or `]`")
		}
		if msg := p.value(); msg != "" {
			return msg
		}
	}
}

// object is MapAccess (next_key_seed with MapKey, then next_value_seed) driven
// until `}`, which it leaves unread.
func (p *serdeParser) object() string {
	for first := true; ; first = false {
		if !p.whitespace() {
			return p.peekError("EOF while parsing an object")
		}
		c := p.s[p.i]
		switch {
		case c == '}':
			return ""
		case first:
			if c != '"' {
				return p.peekError("key must be a string")
			}
		case c == ',':
			p.i++
			if !p.whitespace() {
				return p.peekError("EOF while parsing a value")
			}
			switch p.s[p.i] {
			case '"':
			case '}':
				return p.peekError("trailing comma")
			default:
				return p.peekError("key must be a string")
			}
		default:
			return p.peekError("expected `,` or `}`")
		}
		p.i++ // MapKey::deserialize_any eats the opening quote
		if msg := p.str(); msg != "" {
			return msg
		}
		// parse_object_colon
		if !p.whitespace() {
			return p.peekError("EOF while parsing an object")
		}
		if p.s[p.i] != ':' {
			return p.peekError("expected `:`")
		}
		p.i++
		if msg := p.value(); msg != "" {
			return msg
		}
	}
}

// str is SliceRead::parse_str after the opening quote.
func (p *serdeParser) str() string {
	var scratch []byte
	start := p.i
	for {
		for !p.eof() && p.s[p.i] != '"' && p.s[p.i] != '\\' && p.s[p.i] >= 0x20 {
			p.i++
		}
		if p.eof() {
			return p.error("EOF while parsing a string")
		}
		switch p.s[p.i] {
		case '"':
			scratch = append(scratch, p.s[start:p.i]...)
			p.i++
			if !utf8.Valid(scratch) {
				return p.error("invalid unicode code point")
			}
			return ""
		case '\\':
			scratch = append(scratch, p.s[start:p.i]...)
			p.i++
			var msg string
			if scratch, msg = p.escape(scratch); msg != "" {
				return msg
			}
			start = p.i
		default:
			p.i++
			return p.error("control character (\\u0000-\\u001F) found while parsing a string")
		}
	}
}

// escape is parse_escape after the backslash.
func (p *serdeParser) escape(scratch []byte) ([]byte, string) {
	if p.eof() {
		return scratch, p.error("EOF while parsing a string")
	}
	c := p.s[p.i]
	p.i++
	switch c {
	case '"', '\\', '/':
		return append(scratch, c), ""
	case 'b':
		return append(scratch, '\b'), ""
	case 'f':
		return append(scratch, '\f'), ""
	case 'n':
		return append(scratch, '\n'), ""
	case 'r':
		return append(scratch, '\r'), ""
	case 't':
		return append(scratch, '\t'), ""
	case 'u':
		return p.unicodeEscape(scratch)
	default:
		return scratch, p.error("invalid escape")
	}
}

// unicodeEscape is parse_unicode_escape with validate = true.
func (p *serdeParser) unicodeEscape(scratch []byte) ([]byte, string) {
	n, msg := p.hex4()
	if msg != "" {
		return scratch, msg
	}
	if n >= 0xDC00 && n <= 0xDFFF {
		return scratch, p.error("lone leading surrogate in hex escape")
	}
	if n < 0xD800 || n > 0xDBFF {
		return utf8.AppendRune(scratch, rune(n)), ""
	}
	for _, want := range []byte{'\\', 'u'} {
		if p.eof() {
			return scratch, p.error("EOF while parsing a string")
		}
		c := p.s[p.i]
		p.i++
		if c != want {
			return scratch, p.error("unexpected end of hex escape")
		}
	}
	n2, msg := p.hex4()
	if msg != "" {
		return scratch, msg
	}
	if n2 < 0xDC00 || n2 > 0xDFFF {
		return scratch, p.error("lone leading surrogate in hex escape")
	}
	r := (rune(n-0xD800)<<10 | rune(n2-0xDC00)) + 0x10000
	return utf8.AppendRune(scratch, r), ""
}

// hex4 is SliceRead::decode_hex_escape.
func (p *serdeParser) hex4() (uint16, string) {
	if len(p.s)-p.i < 4 {
		p.i = len(p.s)
		return 0, p.error("EOF while parsing a string")
	}
	var n uint16
	for _, c := range p.s[p.i : p.i+4] {
		switch {
		case c >= '0' && c <= '9':
			c -= '0'
		case c >= 'a' && c <= 'f':
			c -= 'a' - 10
		case c >= 'A' && c <= 'F':
			c -= 'A' - 10
		default:
			p.i += 4
			return 0, p.error("invalid escape")
		}
		n = n<<4 | uint16(c)
	}
	p.i += 4
	return n, ""
}

func serdeDigit(c byte) bool { return c >= '0' && c <= '9' }

// serdeOverflows checks an overflow: a*10+b > limit.
func serdeOverflows(a, b, limit uint64) bool {
	return a >= limit/10 && (a > limit/10 || b > limit%10)
}

// integer is parse_integer (parse_any_number without arbitrary_precision).
func (p *serdeParser) integer() string {
	if p.eof() {
		return p.error("EOF while parsing a value")
	}
	c := p.s[p.i]
	p.i++
	switch {
	case c == '0':
		if serdeDigit(p.peekOrNull()) {
			return p.peekError("invalid number")
		}
		return p.number(0)
	case c >= '1' && c <= '9':
		significand := uint64(c - '0')
		for serdeDigit(p.peekOrNull()) {
			digit := uint64(p.peekOrNull() - '0')
			if serdeOverflows(significand, digit, math.MaxUint64) {
				return p.longInteger(significand)
			}
			p.i++
			significand = significand*10 + digit
		}
		return p.number(significand)
	default:
		return p.error("invalid number")
	}
}

// The sign never changes whether a number is in range, so the number helpers ignore it.

func (p *serdeParser) number(significand uint64) string {
	switch p.peekOrNull() {
	case '.':
		return p.decimal(significand, 0)
	case 'e', 'E':
		return p.exponent(significand, 0)
	}
	return ""
}

func (p *serdeParser) longInteger(significand uint64) string {
	var exponent int32
	for {
		switch c := p.peekOrNull(); {
		case serdeDigit(c):
			p.i++
			exponent++
		case c == '.':
			return p.decimal(significand, exponent)
		case c == 'e' || c == 'E':
			return p.exponent(significand, exponent)
		default:
			return p.f64FromParts(significand, exponent)
		}
	}
}

func (p *serdeParser) decimal(significand uint64, exponentBefore int32) string {
	p.i++
	var exponentAfter int32
	for serdeDigit(p.peekOrNull()) {
		digit := uint64(p.peekOrNull() - '0')
		if serdeOverflows(significand, digit, math.MaxUint64) {
			// parse_decimal_overflow: ignore the remaining digits.
			for serdeDigit(p.peekOrNull()) {
				p.i++
			}
			return p.afterFraction(significand, exponentBefore+exponentAfter)
		}
		p.i++
		significand = significand*10 + digit
		exponentAfter--
	}
	if exponentAfter == 0 {
		if p.eof() {
			return p.peekError("EOF while parsing a value")
		}
		return p.peekError("invalid number")
	}
	return p.afterFraction(significand, exponentBefore+exponentAfter)
}

func (p *serdeParser) afterFraction(significand uint64, exponent int32) string {
	if c := p.peekOrNull(); c == 'e' || c == 'E' {
		return p.exponent(significand, exponent)
	}
	return p.f64FromParts(significand, exponent)
}

func (p *serdeParser) exponent(significand uint64, startingExp int32) string {
	p.i++
	positiveExp := true
	switch p.peekOrNull() {
	case '+':
		p.i++
	case '-':
		p.i++
		positiveExp = false
	}
	if p.eof() {
		return p.error("EOF while parsing a value")
	}
	c := p.s[p.i]
	p.i++
	if !serdeDigit(c) {
		return p.error("invalid number")
	}
	exp := uint64(c - '0')
	for serdeDigit(p.peekOrNull()) {
		digit := uint64(p.peekOrNull() - '0')
		p.i++
		if serdeOverflows(exp, digit, math.MaxInt32) {
			// parse_exponent_overflow
			if significand != 0 && positiveExp {
				return p.error("number out of range")
			}
			for serdeDigit(p.peekOrNull()) {
				p.i++
			}
			return ""
		}
		exp = exp*10 + digit
	}
	final := int64(startingExp)
	if positiveExp {
		final += int64(exp)
	} else {
		final -= int64(exp)
	}
	final = max(math.MinInt32, min(math.MaxInt32, final)) // saturating_add / saturating_sub
	return p.f64FromParts(significand, int32(final))
}

// serdePow10 is the power-of-ten table of the 0.5.1 parser, 1e0 through 1e308.
var serdePow10 = func() (t [309]float64) {
	for k := range t {
		t[k], _ = strconv.ParseFloat("1e"+strconv.Itoa(k), 64)
	}
	return t
}()

// f64FromParts is f64_from_parts without float_roundtrip, reduced to its
// error: a positive exponent that makes the value infinite.
func (p *serdeParser) f64FromParts(significand uint64, exponent int32) string {
	f := float64(significand)
	switch {
	case exponent < 0 || f == 0: // dividing never overflows
		return ""
	case exponent < int32(len(serdePow10)) && !math.IsInf(f*serdePow10[exponent], 0):
		return ""
	}
	return p.error("number out of range")
}
