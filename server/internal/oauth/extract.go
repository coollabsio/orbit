package oauth

// A body or query that the OAuth routes cannot read gets a text/plain rejection. Clients match its text, which
// Orbit 0.5.1 made from its JSON and form decoders, with the path of the field. This file reads
// the four request types in the same order, so the same input gets the same status and text.

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// bodyLimit is DefaultBodyLimit::max(16 * 1024) of the OAuth router.
const bodyLimit = 16 * 1024

// rejection is a rejected request: a status and a plain text.
type rejection struct {
	status int
	text   string
}

func (r *rejection) Error() string { return r.text }

func (r *rejection) write(w http.ResponseWriter) { httpx.PlainText(w, r.status, r.text) }

// readBody reads the body up to the router's limit.
func readBody(r *http.Request) ([]byte, *rejection) {
	body, err := io.ReadAll(io.LimitReader(r.Body, bodyLimit+1))
	if err != nil || len(body) > bodyLimit {
		return nil, &rejection{http.StatusRequestEntityTooLarge, "Failed to buffer the request body: length limit exceeded"}
	}
	return body, nil
}

// jsonBody checks the content type, then reads the body.
func jsonBody(r *http.Request) ([]byte, *rejection) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !(media == "application/json" || strings.HasPrefix(media, "application/") && strings.HasSuffix(media, "+json")) {
		return nil, &rejection{http.StatusUnsupportedMediaType, "Expected request with `Content-Type: application/json`"}
	}
	return readBody(r)
}

// formPairs reads the form pairs of a POST.
func formPairs(r *http.Request) ([][2]string, *rejection) {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return nil, &rejection{http.StatusUnsupportedMediaType,
			"Form requests must have `Content-Type: application/x-www-form-urlencoded`"}
	}
	body, rej := readBody(r)
	if rej != nil {
		return nil, rej
	}
	return parsePairs(string(body)), nil
}

// parsePairs is form_urlencoded::parse.
func parsePairs(raw string) [][2]string {
	var pairs [][2]string
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		pairs = append(pairs, [2]string{httpx.FormDecode(name), httpx.FormDecode(value)})
	}
	return pairs
}

// stringFields reads a struct of string and optional string fields from pairs: unknown
// names are ignored, a known one twice is "duplicate field", the first missing required field (in declaration
// order) is "missing field". fields lists the names in declaration order; required marks the String ones.
func stringFields(pairs [][2]string, fields []string, required map[string]bool) (map[string]string, string) {
	values := map[string]string{}
	for _, pair := range pairs {
		if !contains(fields, pair[0]) {
			continue
		}
		if _, seen := values[pair[0]]; seen {
			return nil, "duplicate field `" + pair[0] + "`"
		}
		values[pair[0]] = pair[1]
	}
	for _, name := range fields {
		if _, ok := values[name]; required[name] && !ok {
			return nil, "missing field `" + name + "`"
		}
	}
	return values, ""
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------------- JSON errors

// serdeError is a JSON error with the path of the field. Its texts are those of Orbit 0.5.1.
type serdeError struct {
	msg    string
	offset int // the byte index of the reported position
	syntax bool
	path   string
}

// decoder reads one JSON document for the structs below, with the error texts of Orbit 0.5.1.
type decoder struct {
	data []byte
	pos  int
	path []string
}

func (d *decoder) pathText() string {
	var b strings.Builder
	for i, segment := range d.path {
		if i > 0 && !strings.HasPrefix(segment, "[") {
			b.WriteByte('.')
		}
		b.WriteString(segment)
	}
	return b.String()
}

// dataErr is a data error at the current position.
func (d *decoder) dataErr(msg string) *serdeError {
	return &serdeError{msg: msg, offset: d.pos, path: d.pathText()}
}

// customErr is a custom error (a missing, duplicate or unknown value): it gets the position
// of the enclosing container after trying to read its end (see placed).
func (d *decoder) customErr(msg string) *serdeError {
	return &serdeError{msg: msg, offset: -1, path: d.pathText()}
}

// placed gives an unplaced error the position after the container's closing bracket, when it comes next
// (the end of the container is read before the position is set).
func (d *decoder) placed(err *serdeError, closing byte) *serdeError {
	if err == nil || err.offset >= 0 {
		return err
	}
	if c, ok := d.skipWS(); ok && c == closing {
		d.pos++
	}
	err.offset = d.pos
	return err
}

// syntaxErr is a syntax error at the peek position.
func (d *decoder) syntaxErr(msg string) *serdeError {
	return &serdeError{msg: msg, offset: min(len(d.data), d.pos+1), syntax: true, path: d.pathText()}
}

// eofErr is an EOF error at the current position.
func (d *decoder) eofErr(what string) *serdeError {
	return &serdeError{msg: "EOF while parsing " + what, offset: d.pos, syntax: true, path: d.pathText()}
}

func (e *serdeError) placedAt(offset int) *serdeError {
	e.offset = offset
	return e
}

// text is the message as clients see it (path, message, position).
func (e *serdeError) text(data []byte) string {
	start := 0
	line := 1
	for i := 0; i < e.offset && i < len(data); i++ {
		if data[i] == '\n' {
			line++
			start = i + 1
		}
	}
	msg := e.msg
	if e.path != "" {
		msg = e.path + ": " + msg
	}
	return fmt.Sprintf("%s at line %d column %d", msg, line, e.offset-start)
}

// rejection is the rejection of the error.
func (e *serdeError) rejection(data []byte) *rejection {
	if e.syntax {
		return &rejection{http.StatusBadRequest, "Failed to parse the request body as JSON: " + e.text(data)}
	}
	return &rejection{http.StatusUnprocessableEntity,
		"Failed to deserialize the JSON body into the target type: " + e.text(data)}
}

func (d *decoder) skipWS() (byte, bool) {
	for d.pos < len(d.data) {
		switch c := d.data[d.pos]; c {
		case ' ', '\t', '\n', '\r':
			d.pos++
		default:
			return c, true
		}
	}
	return 0, false
}

// end checks the end of the document: only whitespace may follow.
func (d *decoder) end() *serdeError {
	if _, ok := d.skipWS(); ok {
		return d.syntaxErr("trailing characters")
	}
	return nil
}

// parseString reads a string after its opening quote.
func (d *decoder) parseString() (string, *serdeError) {
	var out []byte
	for {
		if d.pos >= len(d.data) {
			return "", d.eofErr("a string")
		}
		c := d.data[d.pos]
		switch {
		case c == '"':
			d.pos++
			if !utf8.Valid(out) {
				return "", d.syntaxErr("invalid unicode code point")
			}
			return string(out), nil
		case c == '\\':
			d.pos++
			if d.pos >= len(d.data) {
				return "", d.eofErr("a string")
			}
			e := d.data[d.pos]
			d.pos++
			switch e {
			case '"', '\\', '/':
				out = append(out, e)
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'u':
				r, err := d.unicodeEscape()
				if err != nil {
					return "", err
				}
				out = utf8.AppendRune(out, r)
			default:
				return "", &serdeError{msg: "invalid escape", offset: d.pos, syntax: true, path: d.pathText()}
			}
		case c < 0x20:
			d.pos++
			return "", &serdeError{msg: "control character (\\u0000-\\u001F) found while parsing a string",
				offset: d.pos, syntax: true, path: d.pathText()}
		default:
			out = append(out, c)
			d.pos++
		}
	}
}

func (d *decoder) hex4() (rune, *serdeError) {
	if d.pos+4 > len(d.data) {
		d.pos = len(d.data)
		return 0, d.eofErr("a string")
	}
	v, err := strconv.ParseUint(string(d.data[d.pos:d.pos+4]), 16, 16)
	if err != nil {
		return 0, &serdeError{msg: "invalid escape", offset: d.pos + 1, syntax: true, path: d.pathText()}
	}
	d.pos += 4
	return rune(v), nil
}

func (d *decoder) unicodeEscape() (rune, *serdeError) {
	r, err := d.hex4()
	if err != nil {
		return 0, err
	}
	if r >= 0xDC00 && r <= 0xDFFF {
		return 0, &serdeError{msg: "lone leading surrogate in hex escape", offset: d.pos, syntax: true, path: d.pathText()}
	}
	if r < 0xD800 || r > 0xDBFF {
		return r, nil
	}
	if d.pos+2 > len(d.data) || d.data[d.pos] != '\\' || d.data[d.pos+1] != 'u' {
		return 0, &serdeError{msg: "unexpected end of hex escape", offset: d.pos, syntax: true, path: d.pathText()}
	}
	d.pos += 2
	low, err := d.hex4()
	if err != nil {
		return 0, err
	}
	if low < 0xDC00 || low > 0xDFFF {
		return 0, &serdeError{msg: "lone leading surrogate in hex escape", offset: d.pos, syntax: true, path: d.pathText()}
	}
	return 0x10000 + (r-0xD800)<<10 + (low - 0xDC00), nil
}

// unexpected reads the value at the cursor for an "invalid type" error and returns its text. A map
// or sequence is not read.
func (d *decoder) unexpected() (string, *serdeError) {
	c, ok := d.skipWS()
	if !ok {
		return "", d.syntaxErr("EOF while parsing a value")
	}
	switch {
	case c == '[':
		return "sequence", nil
	case c == '{':
		return "map", nil
	case c == '"':
		d.pos++
		s, err := d.parseString()
		if err != nil {
			return "", err
		}
		return "string " + strconv.Quote(s), nil
	case c == 'n':
		return "null", d.ident("null")
	case c == 't':
		return "boolean `true`", d.ident("true")
	case c == 'f':
		return "boolean `false`", d.ident("false")
	case c == '-' || c >= '0' && c <= '9':
		return d.number()
	}
	return "", d.syntaxErr("expected value")
}

func (d *decoder) ident(word string) *serdeError {
	for i := 0; i < len(word); i++ {
		if d.pos >= len(d.data) {
			return d.eofErr("a value")
		}
		if d.data[d.pos] != word[i] {
			d.pos++
			return &serdeError{msg: "expected ident", offset: d.pos, syntax: true, path: d.pathText()}
		}
		d.pos++
	}
	return nil
}

// number reads a JSON number and returns its Unexpected text.
func (d *decoder) number() (string, *serdeError) {
	start := d.pos
	if d.data[d.pos] == '-' {
		d.pos++
	}
	digits := func() int {
		n := 0
		for d.pos < len(d.data) && d.data[d.pos] >= '0' && d.data[d.pos] <= '9' {
			d.pos++
			n++
		}
		return n
	}
	if d.pos >= len(d.data) {
		return "", d.eofErr("a value")
	}
	if digits() == 0 {
		return "", d.syntaxErr("invalid number")
	}
	float := false
	if d.pos < len(d.data) && d.data[d.pos] == '.' {
		float = true
		d.pos++
		if digits() == 0 {
			return "", d.syntaxErr("invalid number")
		}
	}
	if d.pos < len(d.data) && (d.data[d.pos] == 'e' || d.data[d.pos] == 'E') {
		float = true
		d.pos++
		if d.pos < len(d.data) && (d.data[d.pos] == '+' || d.data[d.pos] == '-') {
			d.pos++
		}
		if digits() == 0 {
			return "", d.syntaxErr("invalid number")
		}
	}
	text := string(d.data[start:d.pos])
	if !float {
		if _, err := strconv.ParseInt(text, 10, 64); err == nil {
			return "integer `" + text + "`", nil
		}
		if _, err := strconv.ParseUint(text, 10, 64); err == nil {
			return "integer `" + text + "`", nil
		}
	}
	f, _ := strconv.ParseFloat(text, 64)
	formatted := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(formatted, ".eE") {
		formatted += ".0"
	}
	return "floating point `" + formatted + "`", nil
}

// invalidType reads the value at the cursor and fails with "invalid type: …, expected <expected>".
func (d *decoder) invalidType(expected string) *serdeError {
	what, err := d.unexpected()
	if err != nil {
		return err
	}
	return d.dataErr("invalid type: " + what + ", expected " + expected)
}

// skipValue skips any value (IgnoredAny).
func (d *decoder) skipValue() *serdeError {
	c, ok := d.skipWS()
	if !ok {
		return d.syntaxErr("EOF while parsing a value")
	}
	switch c {
	case '[':
		d.pos++
		return d.seq(func(int) *serdeError { return d.skipValue() })
	case '{':
		d.pos++
		first := true
		for {
			key, more, err := d.nextKey(&first)
			if err != nil || !more {
				return err
			}
			_ = key
			if err := d.colon(); err != nil {
				return err
			}
			if err := d.skipValue(); err != nil {
				return err
			}
		}
	}
	_, err := d.unexpected()
	return err
}

// seq reads the elements of an array after its '['.
func (d *decoder) seq(element func(index int) *serdeError) *serdeError {
	for i := 0; ; i++ {
		c, ok := d.skipWS()
		if !ok {
			return d.syntaxErr("EOF while parsing a list")
		}
		if c == ']' {
			if i > 0 && d.data[d.pos-1] == ',' {
				// unreachable: a trailing comma is caught below
			}
			d.pos++
			return nil
		}
		if i > 0 {
			if c != ',' {
				return d.syntaxErr("expected `,` or `]`")
			}
			d.pos++
			c, ok = d.skipWS()
			if !ok {
				return d.syntaxErr("EOF while parsing a value")
			}
			if c == ']' {
				return d.syntaxErr("trailing comma")
			}
		}
		d.path = append(d.path, "["+strconv.Itoa(i)+"]")
		err := element(i)
		d.path = d.path[:len(d.path)-1]
		if err != nil {
			return d.placed(err, ']')
		}
	}
}

// nextKey reads the next key of an object after its '{' and the ':' after it; more is false at '}'.
func (d *decoder) nextKey(first *bool) (string, bool, *serdeError) {
	c, ok := d.skipWS()
	if !ok {
		return "", false, d.syntaxErr("EOF while parsing an object")
	}
	if c == '}' {
		if !*first {
			d.pos++
			return "", false, nil
		}
		d.pos++
		return "", false, nil
	}
	if !*first {
		if c != ',' {
			return "", false, d.syntaxErr("expected `,` or `}`")
		}
		d.pos++
		c, ok = d.skipWS()
		if !ok {
			return "", false, d.syntaxErr("EOF while parsing a value")
		}
		if c == '}' {
			return "", false, d.syntaxErr("trailing comma")
		}
	}
	*first = false
	if c != '"' {
		return "", false, d.syntaxErr("key must be a string")
	}
	d.pos++
	key, err := d.parseString()
	if err != nil {
		return "", false, err
	}
	return key, true, nil
}

// colon reads the ':' between a key and its value.
func (d *decoder) colon() *serdeError {
	c, ok := d.skipWS()
	if !ok {
		return d.syntaxErr("EOF while parsing an object")
	}
	if c != ':' {
		return d.syntaxErr("expected `:`")
	}
	d.pos++
	return nil
}

// field is one field of a derived struct. read reads its value; required: no default and not an Option.
type field struct {
	name     string
	required bool
	read     func(d *decoder) *serdeError
}

// object reads a struct from an object, or from an array. deny: an unknown field is an error.
func (d *decoder) object(name string, deny bool, fields []field) *serdeError {
	c, ok := d.skipWS()
	if !ok {
		return d.syntaxErr("EOF while parsing a value")
	}
	expected := "struct " + name
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.name
	}
	switch c {
	case '[':
		d.pos++
		return d.structSeq(expected, fields)
	case '{':
	default:
		return d.invalidType(expected)
	}
	d.pos++
	seen := map[string]bool{}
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
		for i, f := range fields {
			if f.name == key {
				index = i
			}
		}
		if index < 0 {
			if deny {
				d.path = append(d.path, key)
				err := d.dataErr("unknown field `" + key + "`, expected " + oneOf(names))
				d.path = d.path[:len(d.path)-1]
				return err
			}
			if err := d.colon(); err != nil {
				return err
			}
			if err := d.skipValue(); err != nil {
				return err
			}
			continue
		}
		if seen[key] {
			return d.placed(d.customErr("duplicate field `"+key+"`"), '}')
		}
		seen[key] = true
		if err := d.colon(); err != nil {
			return err
		}
		d.path = append(d.path, key)
		err = fields[index].read(d)
		d.path = d.path[:len(d.path)-1]
		if err != nil {
			return d.placed(err, '}')
		}
	}
	for _, f := range fields {
		if f.required && !seen[f.name] {
			return d.customErr("missing field `" + f.name + "`").placedAt(d.pos)
		}
	}
	return nil
}

// structSeq reads a struct from an array: the elements fill the fields in order.
func (d *decoder) structSeq(expected string, fields []field) *serdeError {
	count := 0
	err := d.seq(func(index int) *serdeError {
		if index >= len(fields) {
			return d.syntaxErr("trailing characters")
		}
		count++
		d.path = d.path[:len(d.path)-1]
		d.path = append(d.path, fields[index].name)
		return fields[index].read(d)
	})
	if err != nil {
		return err
	}
	if count < len(fields) && fields[count].required {
		return d.customErr(fmt.Sprintf("invalid length %d, expected %s with %d elements", count, expected, len(fields))).placedAt(d.pos)
	}
	return nil
}

func oneOf(names []string) string {
	quoted := make([]string, len(names))
	for i, name := range names {
		quoted[i] = "`" + name + "`"
	}
	if len(quoted) == 1 {
		return quoted[0]
	}
	if len(quoted) == 2 {
		return "`" + names[0] + "` or `" + names[1] + "`"
	}
	return "one of " + strings.Join(quoted, ", ")
}

// stringValue reads a String.
func (d *decoder) stringValue() (string, *serdeError) {
	c, ok := d.skipWS()
	if !ok {
		return "", d.syntaxErr("EOF while parsing a value")
	}
	if c != '"' {
		return "", d.invalidType("a string")
	}
	d.pos++
	return d.parseString()
}

// isNull reads a null for an Option.
func (d *decoder) isNull() (bool, *serdeError) {
	c, ok := d.skipWS()
	if !ok {
		return false, d.syntaxErr("EOF while parsing a value")
	}
	if c != 'n' {
		return false, nil
	}
	return true, d.ident("null")
}

func (d *decoder) optString() (*string, *serdeError) {
	if null, err := d.isNull(); err != nil || null {
		return nil, err
	}
	s, err := d.stringValue()
	return &s, err
}

func (d *decoder) boolValue() (bool, *serdeError) {
	c, ok := d.skipWS()
	if !ok {
		return false, d.syntaxErr("EOF while parsing a value")
	}
	switch c {
	case 't':
		return true, d.ident("true")
	case 'f':
		return false, d.ident("false")
	}
	return false, d.invalidType("a boolean")
}

// list reads a Vec<T> with element reading each item.
func (d *decoder) list(element func(index int) *serdeError) *serdeError {
	c, ok := d.skipWS()
	if !ok {
		return d.syntaxErr("EOF while parsing a value")
	}
	if c != '[' {
		return d.invalidType("a sequence")
	}
	d.pos++
	return d.seq(element)
}

func (d *decoder) strings() ([]string, *serdeError) {
	out := []string{}
	err := d.list(func(int) *serdeError {
		s, err := d.stringValue()
		out = append(out, s)
		return err
	})
	return out, err
}

// idValue reads an orbit_platform::Id (a string that parses as a canonical UUIDv7).
func (d *decoder) idValue() (id.ID, *serdeError) {
	s, err := d.stringValue()
	if err != nil {
		return id.ID{}, err
	}
	parsed, parseErr := id.Parse(s)
	if parseErr != nil {
		return id.ID{}, d.customErr(strings.TrimPrefix(httpx.PathIDRejection(s), "Invalid URL: "))
	}
	return parsed, nil
}

// decodeJSON runs read over the body, then checks that nothing follows.
func decodeJSON(data []byte, read func(d *decoder) *serdeError) *rejection {
	d := &decoder{data: data}
	if err := read(d); err != nil {
		return err.rejection(data)
	}
	if err := d.end(); err != nil {
		return err.rejection(data)
	}
	return nil
}
