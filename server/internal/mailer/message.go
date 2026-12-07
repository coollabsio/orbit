package mailer

import (
	"encoding/base64"
	"strings"
	"time"
	"unicode/utf8"
)

// The message lettre 0.11 builds for Message::builder().from().to().subject().header(TEXT_PLAIN).body(String):
// the same headers in the same order and encodings, the body in 7bit, quoted-printable or base64 as
// email-encoding 0.4 chooses.

const maxLineLen = 76

// buildMessage returns the message bytes. fromName "" is no display name.
func buildMessage(fromName, fromAddress, to, subject, body string, now time.Time) []byte {
	var out strings.Builder
	out.WriteString("From: ")
	w := newHeaderWriter(&out, len("From: "))
	if fromName != "" {
		w.quotedString(fromName)
		w.space()
		w.writeStr("<")
	}
	w.writeStr(fromAddress)
	if fromName != "" {
		w.writeStr(">")
	}
	w.flush()
	out.WriteString("\r\nTo: ")
	out.WriteString(to)
	out.WriteString("\r\nSubject: ")
	headerValue(&out, "Subject", subject)
	out.WriteString("\r\nContent-Type: text/plain; charset=utf-8\r\n")
	encoding, encoded := encodeBody(body)
	out.WriteString("Content-Transfer-Encoding: ")
	out.WriteString(encoding)
	out.WriteString("\r\nDate: ")
	out.WriteString(now.UTC().Format("Mon, 02 Jan 2006 15:04:05") + " +0000")
	out.WriteString("\r\n\r\n")
	out.WriteString(encoded)
	return []byte(out.String())
}

// encodeBody is lettre's Body::new for a String: the encoding is chosen on the text as given (a LF counts as a
// line ending), then line endings become CRLF and the text is encoded.
func encodeBody(body string) (string, string) {
	encoding := chooseEncoding(body)
	crlf := toCRLF(body)
	switch encoding {
	case "quoted-printable":
		return encoding, quotedPrintable([]byte(crlf))
	case "base64":
		return encoding, base64Lines([]byte(crlf))
	default:
		return encoding, crlf
	}
}

func chooseEncoding(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	mustEncode := lineTooLong(s) || hasNulOrBareCR(s)
	if ascii && !mustEncode {
		return "7bit"
	}
	escaping := 0
	for i := 0; i < len(s); i++ {
		if b := s[i]; !(b == '\t' || (b >= ' ' && b <= '~')) {
			escaping++
		}
	}
	if escaping <= len(s)/3 {
		return "quoted-printable"
	}
	return "base64"
}

func lineTooLong(s string) bool {
	last := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if i-last >= maxLineLen {
				return true
			}
			last = i
		}
	}
	return len(s)-last >= maxLineLen
}

func hasNulOrBareCR(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case 0:
			return true
		case '\r':
			if i+1 >= len(s) || s[i+1] != '\n' {
				return true
			}
		}
	}
	return false
}

// toCRLF is lettre's in_place_crlf_line_endings: every LF not after a CR gets one.
func toCRLF(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' && (i == 0 || s[i-1] != '\r') {
			b.WriteByte('\r')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// base64Lines is email-encoding's body base64: lines of 76 characters joined by CRLF.
func base64Lines(b []byte) string {
	encoded := base64.StdEncoding.EncodeToString(b)
	var out strings.Builder
	for len(encoded) > maxLineLen {
		out.WriteString(encoded[:maxLineLen])
		out.WriteString("\r\n")
		encoded = encoded[maxLineLen:]
	}
	out.WriteString(encoded)
	return out.String()
}

// quotedPrintable is quoted_printable 0.5.2 encode() in text mode, limit 76.
func quotedPrintable(input []byte) string {
	const limit = maxLineLen
	result := []byte{}
	onLine, backup := 0, 0
	appendChars := func(chars string) {
		if onLine+len(chars) > limit {
			if onLine == limit {
				onLine = len(result) - backup
				result = append(result[:backup], append([]byte("=\r\n"), result[backup:]...)...)
			} else {
				result = append(result, "=\r\n"...)
				onLine = 0
			}
		}
		result = append(result, chars...)
		onLine += len(chars)
		backup = len(result) - len(chars)
	}
	trailing := func() {
		if len(result) == 0 {
			return
		}
		switch result[len(result)-1] {
		case ' ':
			onLine--
			result = result[:len(result)-1]
			appendChars("=20")
		case '\t':
			onLine--
			result = result[:len(result)-1]
			appendChars("=09")
		}
	}
	needs := func(c byte) bool { return c == '=' || !(c == '\t' || (c >= ' ' && c <= '~')) }
	const hex = "0123456789ABCDEF"
	wasCR := false
	for i := 0; i < len(input); i++ {
		b := input[i]
		if wasCR {
			if b == '\n' {
				trailing()
				result = append(result, "\r\n"...)
				onLine = 0
				wasCR = false
				continue
			}
			appendChars("=0D")
		}
		if b == '\r' {
			wasCR = true
			continue
		}
		wasCR = false
		if limit-onLine >= 3 && !needs(b) {
			run := 1
			maxRun := limit - onLine - 2
			result = append(result, b)
			for i+1 < len(input) && run < maxRun && !needs(input[i+1]) {
				run++
				i++
				result = append(result, input[i])
			}
			onLine += run
			backup = len(result)
			continue
		}
		switch {
		case b == '=':
			appendChars("=3D")
		case b == '\t' || (b >= ' ' && b <= '~'):
			appendChars(string(b))
		default:
			appendChars(string([]byte{'=', hex[b>>4], hex[b&0x0F]}))
		}
	}
	if wasCR {
		appendChars("=0D")
	} else {
		trailing()
	}
	return string(result)
}

// headerWriter is email-encoding's EmailWriter: spaces are held back, and a folding write starts a new line
// before a word that would pass 76 characters.
type headerWriter struct {
	out          *strings.Builder
	lineLen      int
	spaces       int
	canNewLine   bool
	lineIsBlank  bool
	foldingWrite bool
}

func newHeaderWriter(out *strings.Builder, lineLen int) *headerWriter {
	return &headerWriter{out: out, lineLen: lineLen, lineIsBlank: lineLen == 0}
}

func (w *headerWriter) newLine() {
	w.out.WriteString("\r\n")
	w.lineLen = 0
	w.canNewLine = false
	w.lineIsBlank = true
}

func (w *headerWriter) space() { w.spaces++ }

func (w *headerWriter) wrote(whiteSpace bool) {
	if !whiteSpace {
		w.lineIsBlank = false
	}
	if !w.lineIsBlank {
		w.canNewLine = true
	}
}

func (w *headerWriter) writeSpaces() {
	for w.spaces > 0 {
		w.out.WriteByte(' ')
		w.lineLen++
		w.spaces--
	}
}

func (w *headerWriter) flush() { w.writeSpaces() }

func isWhiteSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' && s[i] != '\t' {
			return false
		}
	}
	return true
}

// writeStr is EmailWriter::write_str (no folding).
func (w *headerWriter) writeStr(s string) {
	w.writeSpaces()
	after := strings.TrimRight(s, " ")
	w.spaces += len(s) - len(after)
	if after != "" {
		w.out.WriteString(after)
		w.lineLen += len(after)
		w.wrote(isWhiteSpace(after))
	}
}

// folding is FoldingEmailWriter::write_str.
func (w *headerWriter) folding(s string) {
	for s != "" {
		if s[0] == ' ' {
			w.spaces++
			s = s[1:]
			continue
		}
		start, end := s, ""
		if i := strings.IndexByte(s, ' '); i >= 0 {
			start, end = s[:i], s[i:]
		}
		if w.canNewLine && w.spaces >= 1 && w.lineLen+w.spaces+len(start) > maxLineLen && !isWhiteSpace(start) {
			w.newLine()
		}
		w.writeStr(start)
		s = end
	}
}

// rfc2047 is email-encoding's rfc2047::encode: base64 encoded words that fit the line.
func (w *headerWriter) rfc2047(s string) {
	const prefix, suffix = "=?utf-8?b?", "?="
	wroteWord := false
	for s != "" {
		remaining := maxLineLen - (len(prefix) + len(suffix) + w.lineLen + 2)
		if remaining < 0 {
			remaining = 0
		}
		unencoded := remaining / 4 * 3
		word := truncateToCharBoundary(s, min(unencoded, len(s)))
		if word == "" {
			if wroteWord || w.spaces >= 1 {
				w.newLine()
				if w.spaces < 1 {
					w.space()
				}
				continue
			}
			_, size := utf8.DecodeRuneInString(s)
			word = s[:size]
		}
		w.writeStr(prefix)
		w.writeStr(base64.StdEncoding.EncodeToString([]byte(word)))
		w.writeStr(suffix)
		s = s[len(word):]
		wroteWord = true
	}
}

func truncateToCharBoundary(s string, n int) string {
	for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// quotedString is email-encoding's quoted_string::encode (a display name).
func (w *headerWriter) quotedString(value string) {
	plain := func(b byte) bool { return isAlnum(b) || b == '-' || b == '_' || b == '.' }
	strategy, i := 0, 0
	for ; i < len(value) && plain(value[i]); i++ {
	}
	if i < len(value) {
		strategy = 1
		for ; i < len(value) && (plain(value[i]) || value[i] == ' '); i++ {
		}
		if i < len(value) {
			strategy = 2
			for ; i < len(value) && (plain(value[i]) || value[i] == ' ' || value[i] == '\\' || value[i] == '"'); i++ {
			}
			if i < len(value) {
				strategy = 3
			}
		}
	}
	switch strategy {
	case 0:
		w.writeStr(value)
	case 1:
		w.writeChar('"')
		w.folding(value)
		w.writeChar('"')
	case 2:
		w.writeChar('"')
		escaped := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)
		w.folding(escaped)
		w.writeChar('"')
	default:
		w.rfc2047(value)
	}
}

func (w *headerWriter) writeChar(c byte) {
	if c == ' ' {
		w.spaces++
		return
	}
	w.writeSpaces()
	w.wrote(c == '\t')
	w.out.WriteByte(c)
	w.lineLen++
}

func isAlnum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// headerValue is lettre's HeaderValueEncoder for an unstructured header: words with characters outside
// 1..=127 (less CR and LF) are collected and written as encoded words; the others fold.
func headerValue(out *strings.Builder, name, value string) {
	w := newHeaderWriter(out, len(name)+2)
	buffer := ""
	flushBuffer := func() {
		if buffer == "" {
			return
		}
		prefix := strings.TrimRight(buffer, " ")
		w.rfc2047(prefix)
		for range len(buffer) - len(prefix) {
			w.space()
		}
		buffer = ""
	}
	for _, word := range splitInclusive(value, ' ') {
		if allowedHeaderStr(word) {
			flushBuffer()
			w.folding(word)
		} else {
			buffer += word
		}
	}
	flushBuffer()
	w.flush()
}

func splitInclusive(s string, sep byte) []string {
	var parts []string
	for s != "" {
		i := strings.IndexByte(s, sep)
		if i < 0 {
			parts = append(parts, s)
			break
		}
		parts = append(parts, s[:i+1])
		s = s[i+1:]
	}
	return parts
}

func allowedHeaderStr(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 1 && c <= 9) || c == 11 || c == 12 || (c >= 14 && c <= 127)) {
			return false
		}
	}
	return true
}
