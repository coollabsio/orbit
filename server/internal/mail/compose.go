package mail

// The HTML half of message composing: sanitizing what the user writes, quoted replies, forward headers
// and the plain-text twin of an HTML body. Building the message is in compose_build.go.

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/mail/internal/sanitize"
)

var (
	// cleanHTMLBuilder is ammonia's default policy (`ammonia::clean`).
	cleanHTMLBuilder = sanitize.Default()
	// outgoingHTMLBuilder is the default policy plus `cid:` URLs.
	outgoingHTMLBuilder = sanitize.Default().AddURLSchemes("cid")
)

// CleanHTML sanitizes an HTML fragment the user wrote (a signature or a snippet): the same policy as the quoted
// original of a reply (ammonia's defaults).
func CleanHTML(html string) string {
	return cleanHTMLBuilder.Clean(html)
}

// CleanOutgoingHTML sanitizes the HTML body of a message to send (a draft, on save and again when the message is
// built): the defaults of CleanHTML (no `style`, `class`, scripts or event handlers; links and images keep only
// URLs of ammonia's default scheme list, which has `http`, `https`, `mailto`, `tel`, `ftp` and other non-script
// schemes, or relative URLs) plus `cid:` URLs, which show the message's own inline images.
func CleanOutgoingHTML(html string) string {
	return outgoingHTMLBuilder.Clean(html)
}

// QuoteReply returns the quoted original of a reply as HTML: "On {date}, {from} wrote:" and the original in a
// `blockquote`. The original HTML is sanitized again here. An originalHTML that is empty or only whitespace counts
// as none (none): the escaped originalText is quoted instead.
func QuoteReply(originalHTML, originalText, from string, date int64) string {
	var body string
	if strings.TrimSpace(originalHTML) != "" {
		body = CleanHTML(originalHTML)
	} else {
		body = strings.ReplaceAll(escapeHTML(originalText), "\n", "<br>")
	}
	return "<div class=\"orbit-quote-intro\">On " + escapeHTML(formatDate(date)) + ", " + escapeHTML(from) +
		" wrote:</div><blockquote class=\"orbit-quote\">" + body + "</blockquote>"
}

// ForwardBlock returns the header block that opens a forwarded message.
func ForwardBlock(from string, date int64, subject, to string) string {
	return "<div class=\"orbit-forward\">---------- Forwarded message ----------<br>From: " + escapeHTML(from) +
		"<br>Date: " + escapeHTML(formatDate(date)) + "<br>Subject: " + escapeHTML(subject) + "<br>To: " +
		escapeHTML(to) + "</div>"
}

func escapeHTML(value string) string {
	return htmlEscaper.Replace(value)
}

var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;")

// formatDate writes `2026-11-15 10:00 UTC`.
func formatDate(unix int64) string {
	days := floorDiv(unix, 86_400)
	secs := unix - days*86_400
	// Civil date from days since 1970-01-01 (Howard Hinnant's algorithm).
	z := days + 719_468
	era := floorDiv(z, 146_097)
	doe := z - era*146_097
	yoe := (doe - doe/1_460 + doe/36_524 - doe/146_096) / 365
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	day := doy - (153*mp+2)/5 + 1
	month := mp + 3
	if mp >= 10 {
		month = mp - 9
	}
	year := yoe + era*400
	if month <= 2 {
		year++
	}
	return fmt.Sprintf("%04d-%02d-%02d %02d:%02d UTC", year, month, day, secs/3_600, secs%3_600/60)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func decodeEntities(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	rest := text
	for {
		start := strings.IndexByte(rest, '&')
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		rest = rest[start:]
		end := strings.IndexByte(rest, ';')
		if end < 0 || end > 10 {
			out.WriteByte('&')
			rest = rest[1:]
			continue
		}
		if c, ok := decodeEntity(rest[1:end]); ok {
			out.WriteRune(c)
			rest = rest[end+1:]
		} else {
			out.WriteByte('&')
			rest = rest[1:]
		}
	}
	out.WriteString(rest)
	return out.String()
}

func decodeEntity(entity string) (rune, bool) {
	switch entity {
	case "amp":
		return '&', true
	case "lt":
		return '<', true
	case "gt":
		return '>', true
	case "quot":
		return '"', true
	case "apos":
		return '\'', true
	case "nbsp":
		return ' ', true
	}
	number, ok := strings.CutPrefix(entity, "#")
	if !ok {
		return 0, false
	}
	radix := uint64(10)
	if len(number) > 0 && (number[0] == 'x' || number[0] == 'X') {
		number, radix = number[1:], 16
	}
	code, ok := parseRustUint32(number, radix)
	if !ok || code > unicode.MaxRune || code >= 0xD800 && code <= 0xDFFF {
		return 0, false
	}
	return rune(code), true
}

// parseRustUint32 parses a uint32 in a radix: an optional `+`, then at least one digit, no overflow.
func parseRustUint32(s string, radix uint64) (uint64, bool) {
	s = strings.TrimPrefix(s, "+")
	if s == "" {
		return 0, false
	}
	var value uint64
	for i := 0; i < len(s); i++ {
		digit, ok := hexDigit(s[i])
		if !ok || uint64(digit) >= radix {
			return 0, false
		}
		value = value*radix + uint64(digit)
		if value > 0xFFFF_FFFF {
			return 0, false
		}
	}
	return value, true
}

// HTMLToText is a small HTML to text converter for the plain-text twin of a message: tags are dropped, `br` and
// block ends become line breaks, `li` becomes "- ", and the basic entities are decoded.
func HTMLToText(html string) string {
	var out strings.Builder
	rest := html
	skip := ""
	for rest != "" {
		open := strings.IndexByte(rest, '<')
		if open < 0 {
			if skip == "" {
				pushText(&out, rest)
			}
			break
		}
		if skip == "" {
			pushText(&out, rest[:open])
		}
		rest = rest[open:]
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			break
		}
		tag := strings.TrimSpace(rest[1:end])
		rest = rest[end+1:]
		closing := strings.HasPrefix(tag, "/")
		name := strings.TrimLeft(tag, "/")
		for i := 0; i < len(name); i++ {
			c := name[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
				name = name[:i]
				break
			}
		}
		name = asciiLower(name)
		if skip != "" {
			if closing && name == skip {
				skip = ""
			}
			continue
		}
		switch {
		case !closing && (name == "script" || name == "style" || name == "head"):
			skip = name
		case name == "br":
			out.WriteByte('\n')
		case name == "li" && !closing:
			if text := out.String(); text != "" && !strings.HasSuffix(text, "\n") {
				out.WriteByte('\n')
			}
			out.WriteString("- ")
		case name == "li":
			out.WriteByte('\n')
		case closing && blockTags[name]:
			out.WriteString("\n\n")
		case closing && name == "tr":
			out.WriteByte('\n')
		}
	}
	var collapsed strings.Builder
	newlines := 0
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			newlines++
			continue
		}
		if collapsed.Len() > 0 {
			collapsed.WriteByte('\n')
			if newlines > 0 {
				collapsed.WriteByte('\n')
			}
		}
		newlines = 0
		collapsed.WriteString(line)
	}
	return collapsed.String()
}

var blockTags = map[string]bool{
	"p": true, "div": true, "h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "ul": true,
	"ol": true, "blockquote": true, "table": true, "pre": true,
}

// pushText appends text with HTML whitespace rules: any run of whitespace is one space.
func pushText(out *strings.Builder, text string) {
	for _, c := range decodeEntities(text) {
		if unicode.IsSpace(c) && c != ' ' {
			if s := out.String(); s != "" && !strings.HasSuffix(s, " ") && !strings.HasSuffix(s, "\n") {
				out.WriteByte(' ')
			}
			continue
		}
		if c == ' ' {
			c = ' '
		}
		out.WriteRune(c)
	}
}
