package mailbuild

import (
	"encoding/base64"
	"strconv"
	"unicode/utf8"
)

var b64 = base64.StdEncoding

const (
	extendedCharset   = "UTF-8''"
	maxParameterAtom  = 75
	minSectionPayload = 12
)

// encoding is mail-builder's EncodingType.
type encoding int

const (
	encodingNone encoding = iota
	encodingQuotedPrintable
	encodingBase64
)

// inlineEncodingType is mail-builder's get_encoding_type(input, is_inline = true, is_body = false):
// the choice for a header value. ascii is true when no byte is 127 or above.
func inlineEncodingType(input string) (enc encoding, ascii bool) {
	escapes, high := 0, false
	for i := 0; i < len(input); i++ {
		switch c := input[i]; {
		case c >= 127:
			escapes++
			high = true
		case c == '=' || c == '\r' || c == '\t' || c == '\n' || c == '?':
			escapes++
		}
	}
	needs := high || len(input) > 77
	if n := len(input); n > 0 && (input[n-1] == ' ' || input[n-1] == '\t') {
		needs = true
		if input[n-1] == ' ' {
			escapes++
		}
	}
	switch {
	case !needs:
		return encodingNone, !high
	case len(input)+2*escapes < scanBase64Len(len(input)):
		return encodingQuotedPrintable, !high
	default:
		return encodingBase64, !high
	}
}

// writeEncodedText writes an unstructured header value (Text), as encoded words when needed.
func writeEncodedText(f *folder, text string) {
	switch enc, ascii := inlineEncodingType(text); enc {
	case encodingBase64:
		writeBWords(f, text, "")
	case encodingQuotedPrintable:
		writeQWords(f, text, ascii, false, "")
	default:
		writeUnstructured(f, text)
	}
}

// writePhrase writes an RFC 5322 phrase: a quoted string, or encoded words.
func writePhrase(f *folder, name, tail string) {
	switch enc, ascii := inlineEncodingType(name); enc {
	case encodingBase64:
		writeBWords(f, name, tail)
	case encodingQuotedPrintable:
		writeQWords(f, name, ascii, true, tail)
	default:
		writeQuotedString(f, name, tail)
	}
}

func needsEscape(c byte) bool { return c == '\\' || c == '"' }

func hasEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		if needsEscape(s[i]) {
			return true
		}
	}
	return false
}

// quotedMetrics returns the quoted length of s (without the quotes) and whether s is written as is.
func quotedMetrics(s string) (int, bool) {
	if !hasEscape(s) {
		return len(s), true
	}
	n := 0
	for i := 0; i < len(s); i++ {
		n++
		if needsEscape(s[i]) {
			n++
		}
	}
	return n, false
}

func writeQuotedKnown(f *folder, s string, verbatim bool) {
	if verbatim {
		f.write(s)
		return
	}
	for i := 0; i < len(s); i++ {
		if needsEscape(s[i]) {
			f.writeByte('\\')
		}
		f.writeByte(s[i])
	}
}

func isWSP(c byte) bool { return c == ' ' || c == '\t' }

func writeQuotedWords(f *folder, s string, closeLen int) {
	rest := s
	for {
		ws := 0
		for ws < len(rest) && isWSP(rest[ws]) {
			ws++
		}
		after := rest[ws:]
		if after == "" {
			f.write(rest[:ws])
			return
		}
		word := 0
		for word < len(after) && !isWSP(after[word]) {
			word++
		}
		n, verbatim := quotedMetrics(after[:word])
		closing := 0
		if word == len(after) {
			closing = closeLen + 1
		}
		f.keepWS(rest[:ws], n+closing)
		writeQuotedKnown(f, after[:word], verbatim)
		rest = after[word:]
	}
}

func writeQuotedInner(f *folder, s string, n int, verbatim bool, closeLen int) {
	if f.fits(n - 1 + closeLen) {
		writeQuotedKnown(f, s, verbatim)
	} else {
		writeQuotedWords(f, s, closeLen)
	}
}

func writeQuotedString(f *folder, s, tail string) {
	if upper := len(s)*2 + 2 + len(tail); f.certainlyFits(upper) {
		f.beginAtom(upper)
		f.writeByte('"')
		writeQuotedKnown(f, s, !hasEscape(s))
		f.writeByte('"')
	} else {
		n, verbatim := quotedMetrics(s)
		n += 2
		f.beginAtom(n + len(tail))
		f.writeByte('"')
		writeQuotedInner(f, s, n, verbatim, len(tail))
		f.writeByte('"')
	}
	f.write(tail)
}

// writeParameter writes key="value", or an RFC 2231 extended parameter when the value holds a
// byte outside 0x20..0x7E. reserve is the room a following separator needs.
func writeParameter(f *folder, key, value string, reserve int) {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] >= 0x7F {
			writeExtendedParameter(f, key, value, reserve)
			return
		}
	}
	fixed := len(key) + 1 + reserve
	if upper := fixed + len(value)*2 + 2; f.certainlyFits(upper) {
		f.beginAtom(upper)
		f.write(key)
		f.write(`="`)
		writeQuotedKnown(f, value, !hasEscape(value))
	} else {
		n, verbatim := quotedMetrics(value)
		n += 2
		f.beginAtom(fixed + n)
		f.write(key)
		f.write(`="`)
		writeQuotedInner(f, value, n, verbatim, reserve)
	}
	f.writeByte('"')
}

// attributeChar reports whether RFC 2231 keeps c as is (otherwise it becomes %XX).
func attributeChar(c byte) bool {
	if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
		return true
	}
	switch c {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '{', '|', '}', '~':
		return true
	}
	return false
}

func attributeLen(c byte) int {
	if attributeChar(c) {
		return 1
	}
	return 3
}

func appendPercent(b []byte, c byte) []byte {
	if attributeChar(c) {
		return append(b, c)
	}
	return append(b, '%', hexUpper[c>>4], hexUpper[c&15])
}

func writeExtendedParameter(f *folder, key, value string, reserve int) {
	prefix := len(key) + 2 + len(extendedCharset)
	budget := satSub(maxParameterAtom, prefix+reserve)
	whole := make([]byte, 0, budget)
	fitsWhole := true
	for i := 0; i < len(value); i++ {
		if len(whole)+attributeLen(value[i]) > budget {
			fitsWhole = false
			break
		}
		whole = appendPercent(whole, value[i])
	}
	if fitsWhole {
		f.beginAtom(prefix + len(whole) + reserve)
		f.write(key)
		f.write("*=")
		f.write(extendedCharset)
		f.write(string(whole))
		return
	}

	rest := value
	for section := 0; ; section++ {
		digits := strconv.Itoa(section)
		prefix := len(key) + 3 + len(digits)
		if section == 0 {
			prefix += len(extendedCharset)
		}
		budget := max(satSub(maxParameterAtom, prefix+1), minSectionPayload)

		// Encode whole UTF-8 characters while they fit; the first one always goes in.
		var encoded []byte
		taken := 0
		for taken < len(rest) {
			_, size := utf8.DecodeRuneInString(rest[taken:])
			end := taken + size
			n := 0
			for i := taken; i < end; i++ {
				n += attributeLen(rest[i])
			}
			if len(encoded)+n > budget && taken > 0 {
				break
			}
			for i := taken; i < end; i++ {
				encoded = appendPercent(encoded, rest[i])
			}
			taken = end
		}
		tail := rest[taken:]

		if section > 0 {
			f.semicolon()
		}
		follow := 1
		if tail == "" {
			follow = reserve
		}
		f.beginAtom(prefix + len(encoded) + follow)
		f.write(key)
		f.writeByte('*')
		f.write(digits)
		f.write("*=")
		if section == 0 {
			f.write(extendedCharset)
		}
		f.write(string(encoded))
		if tail == "" {
			return
		}
		rest = tail
	}
}
