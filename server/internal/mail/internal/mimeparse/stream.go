package mimeparse

import (
	"strings"
	"unicode/utf8"
)

// stream is mail-parser's MessageStream: a byte cursor whose position keeps counting past the end (next() at the
// end still increments pos; offset() clamps it), with one checkpoint.
type stream struct {
	data       []byte
	pos        int
	restorePos int
}

func (s *stream) offset() int {
	if s.pos < len(s.data) {
		return s.pos
	}
	return len(s.data)
}

func (s *stream) remaining() int { return len(s.data) - s.offset() }

func (s *stream) next() (byte, bool) {
	s.pos++
	if s.pos-1 < len(s.data) {
		return s.data[s.pos-1], true
	}
	return 0, false
}

func (s *stream) peek() (byte, bool) {
	if s.pos < len(s.data) {
		return s.data[s.pos], true
	}
	return 0, false
}

func (s *stream) checkpoint() { s.restorePos = s.offset() }

func (s *stream) restore() {
	s.pos = s.restorePos
	s.restorePos = 0
}

func (s *stream) peekChar(ch byte) bool {
	next, ok := s.peek()
	return ok && next == ch
}

func (s *stream) trySkip(bytes []byte) bool {
	pos := s.offset()
	if pos+len(bytes) <= len(s.data) && string(s.data[pos:pos+len(bytes)]) == string(bytes) {
		s.pos += len(bytes)
		return true
	}
	return false
}

func (s *stream) trySkipChar(ch byte) bool {
	if s.peekChar(ch) {
		s.next()
		return true
	}
	return false
}

func (s *stream) bytes(start, end int) []byte { return getRange(s.data, start, end) }

func (s *stream) seekEnd() { s.pos = len(s.data) }

func (s *stream) nextIsSpace() bool {
	ch, ok := s.next()
	return ok && (ch == ' ' || ch == '\t')
}

func (s *stream) peekNextIsSpace() bool {
	ch, ok := s.peek()
	return ok && (ch == ' ' || ch == '\t')
}

func (s *stream) tryNextIsSpace() bool {
	if s.peekNextIsSpace() {
		s.next()
		return true
	}
	return false
}

func (s *stream) isEOF() bool { return s.pos >= len(s.data) }

// lossy is String::from_utf8_lossy: each maximal ill-formed subsequence becomes one U+FFFD (Go's own conversions
// replace per byte or per run, which differs).
func lossy(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var out strings.Builder
	out.Grow(len(b) + 8)
	for i := 0; i < len(b); {
		ch := b[i]
		if ch < 0x80 {
			out.WriteByte(ch)
			i++
			continue
		}
		width, valid := utf8Prefix(b[i:])
		if valid {
			out.Write(b[i : i+width])
		} else {
			out.WriteString("�")
		}
		i += width
	}
	return out.String()
}

// utf8Prefix is the length of the UTF-8 sequence at the start of b (a non-ASCII lead byte), or the length of its
// longest valid prefix (at least 1) when it is ill-formed (Unicode table 3-7).
func utf8Prefix(b []byte) (int, bool) {
	lead := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead == 0xE0:
		need, lo = 2, 0xA0
	case lead >= 0xE1 && lead <= 0xEC, lead == 0xEE, lead == 0xEF:
		need = 2
	case lead == 0xED:
		need, hi = 2, 0x9F
	case lead == 0xF0:
		need, lo = 3, 0x90
	case lead >= 0xF1 && lead <= 0xF3:
		need = 3
	case lead == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1, false
	}
	for k := 1; k <= need; k++ {
		if k >= len(b) || b[k] < lo || b[k] > hi {
			return k, false
		}
		lo, hi = 0x80, 0xBF
	}
	return need + 1, true
}

// Lossy is String::from_utf8_lossy.
func Lossy(b []byte) string { return lossy(b) }

func validUTF8(b []byte) bool { return utf8.Valid(b) }
