package taskimport

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc/pulldown"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
)

// Clamp is notion::import::clamp: at most maxChars characters and maxBytes bytes of value.
func Clamp(value string, maxChars, maxBytes int) string {
	count := 0
	for index, c := range value {
		if count >= maxChars || index+utf8.RuneLen(c) > maxBytes {
			return value[:index]
		}
		count++
	}
	return value
}

// TrimSpace trims Unicode White_Space.
func TrimSpace(value string) string { return strings.TrimFunc(value, IsWhitespace) }

// IsWhitespace is char::is_whitespace (Unicode White_Space).
func IsWhitespace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r', 0x85, 0xA0, 0x1680, 0x2028, 0x2029, 0x202F, 0x205F, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200A
}

// IsControl is char::is_control (general category Cc).
func IsControl(r rune) bool { return unicode.IsControl(r) }

// FieldValue is a (name, value) pair of WithSourceDetails.
type FieldValue struct{ Name, Value string }

// Link is a (title, url) pair of WithSourceDetails.
type Link struct{ Title, URL string }

var lineBreaks = strings.NewReplacer("\r", " ", "\n", " ")

// WithSourceDetails is with_source_details: appends what Orbit has no field for under a bold source heading
// (**Linear**), then a **Links** section, to body.
func WithSourceDetails(body, source string, fields []FieldValue, links []Link) string {
	var markdown strings.Builder
	markdown.WriteString(TrimSpace(body))
	if len(fields) > 0 {
		if markdown.Len() > 0 {
			markdown.WriteString("\n\n")
		}
		markdown.WriteString("**" + source + "**\n")
		for _, field := range fields {
			markdown.WriteString("\n- " + field.Name + ": " + EscapeMarkdown(lineBreaks.Replace(field.Value)))
		}
	}
	if len(links) > 0 {
		markdown.WriteString("\n\n**Links**\n")
		for _, link := range links {
			markdown.WriteString("\n- [" + EscapeMarkdown(lineBreaks.Replace(link.Title)) + "](<" + link.URL + ">)")
		}
	}
	return markdown.String()
}

// EscapeMarkdown is escape_markdown: escapes the characters that would turn a name into markdown formatting.
func EscapeMarkdown(value string) string {
	var out strings.Builder
	out.Grow(len(value))
	for _, c := range value {
		switch c {
		case '\\', '*', '_', '[', ']', '`', '<', '>', '#':
			out.WriteByte('\\')
		}
		out.WriteRune(c)
	}
	return out.String()
}

// MarkdownLink is one result of MarkdownLinks: a link or image destination and its text (nil when empty).
type MarkdownLink struct {
	URL  string
	Text *string
}

// MarkdownLinks is markdown_links: link and image destinations in markdown, with the link text or image alt text.
func MarkdownLinks(markdown string) []MarkdownLink {
	var links []MarkdownLink
	var open *MarkdownLink
	var text strings.Builder
	closeOpen := func() {
		if open != nil {
			if text.Len() > 0 {
				label := text.String()
				open.Text = &label
			}
			links = append(links, *open)
			open = nil
		}
	}
	events, _ := pulldown.Parse(markdown, 0)
	for _, event := range events {
		switch event.Kind {
		case pulldown.EventStart:
			if event.Tag.Kind == pulldown.TagLink || event.Tag.Kind == pulldown.TagImage {
				closeOpen()
				open = &MarkdownLink{URL: event.Tag.DestURL}
				text.Reset()
			}
		case pulldown.EventText, pulldown.EventCode:
			if open != nil {
				text.WriteString(event.Text)
			}
		case pulldown.EventEnd:
			closeOpen()
		}
	}
	return links
}

// FileURL is a (source URL, Orbit URL) pair of RewriteLinks and MentionsAny.
type FileURL struct{ From, To string }

// RewriteLinks is rewrite_links: replaces each source file URL with its Orbit attachment URL.
func RewriteLinks(markdown string, files []FileURL) string {
	for _, file := range files {
		markdown = strings.ReplaceAll(markdown, file.From, file.To)
	}
	return markdown
}

// MentionsAny is mentions_any: whether markdown contains one of the files' source URLs.
func MentionsAny(markdown string, files []FileURL) bool {
	for _, file := range files {
		if strings.Contains(markdown, file.From) {
			return true
		}
	}
	return false
}

// DispositionFileName is disposition_file_name: `attachment; filename="a.png"` → a.png (the quoted or bare form;
// not RFC 5987 filename*).
func DispositionFileName(value string) (string, bool) {
	for _, part := range strings.Split(value, ";") {
		name, ok := strings.CutPrefix(TrimSpace(part), "filename=")
		if !ok {
			continue
		}
		name = TrimSpace(strings.Trim(TrimSpace(name), `"`))
		if name != "" {
			return name, true
		}
	}
	return "", false
}

// ParseDateMillis is parse_date_millis: YYYY-MM-DD dates become 12:00 UTC of that day (Orbit due dates are
// instants), which falls on the same calendar day from UTC-11 to UTC+11.
func ParseDateMillis(value string) (int64, bool) {
	days, ok := taskfilter.ParseYMD(value)
	if !ok {
		return 0, false
	}
	return days*86_400_000 + 12*3_600_000, true
}

// ParseInstantMillis is parse_instant_millis: an RFC 3339 instant (2024-05-01T09:30:00.000Z, or with a ±HH:MM
// offset) in epoch milliseconds.
func ParseInstantMillis(value string) (int64, bool) {
	value = TrimSpace(value)
	for i := 0; i < len(value); i++ {
		if value[i] >= utf8.RuneSelf {
			return 0, false
		}
	}
	if len(value) < 20 || value[10] != 'T' {
		return 0, false
	}
	days, ok := taskfilter.ParseYMD(value[:10])
	if !ok {
		return 0, false
	}
	digits := func(part string) (int64, bool) {
		if part == "" {
			return 0, false
		}
		var n int64
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return 0, false
			}
			n = n*10 + int64(part[i]-'0')
		}
		return n, true
	}
	rest := value[11:]
	if len(rest) < 9 || rest[2] != ':' || rest[5] != ':' {
		return 0, false
	}
	hour, ok1 := digits(rest[:2])
	minute, ok2 := digits(rest[3:5])
	second, ok3 := digits(rest[6:8])
	if !ok1 || !ok2 || !ok3 || hour > 23 || minute > 59 || second > 60 {
		return 0, false
	}
	rest = rest[8:]
	var millis int64
	if fraction, ok := strings.CutPrefix(rest, "."); ok {
		end := strings.IndexFunc(fraction, func(c rune) bool { return c < '0' || c > '9' })
		if end < 0 {
			end = len(fraction)
		}
		if end == 0 {
			return 0, false
		}
		padded := fraction[:min(end, 3)]
		padded += strings.Repeat("0", 3-len(padded))
		if millis, ok = digits(padded); !ok {
			return 0, false
		}
		rest = fraction[end:]
	}
	var offsetMinutes int64
	switch {
	case rest == "Z" || rest == "z":
	case len(rest) == 6 && rest[3] == ':':
		var sign int64
		switch rest[0] {
		case '+':
			sign = 1
		case '-':
			sign = -1
		default:
			return 0, false
		}
		hours, ok1 := digits(rest[1:3])
		minutes, ok2 := digits(rest[4:6])
		if !ok1 || !ok2 {
			return 0, false
		}
		offsetMinutes = sign * (hours*60 + minutes)
	default:
		return 0, false
	}
	return days*86_400_000 + (hour*3_600+minute*60+second-offsetMinutes*60)*1_000 + millis, true
}

// DisplayInstant is display_instant: 2024-05-01T09:30:00.000Z → 2024-05-01 09:30 UTC.
func DisplayInstant(value string) string {
	if len(value) >= 16 && utf8.ValidString(value[:16]) && strings.HasSuffix(value, "Z") && value[10] == 'T' {
		return strings.Replace(value[:16], "T", " ", 1) + " UTC"
	}
	return value
}
