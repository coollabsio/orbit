package linkpreview

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// clean is one line of text: entities decoded, white space collapsed, at most max characters.
func clean(text string, max int) (string, bool) {
	// Twice: some sites (GitHub) escape their tags two times (&amp;amp;).
	return truncate(strings.Join(strings.Fields(decodeEntities(decodeEntities(text))), " "), max)
}

// cleanLines is text that keeps its line breaks (a post).
func cleanLines(text string, max int) (string, bool) {
	return truncate(strings.TrimSpace(decodeEntities(text)), max)
}

func truncate(text string, max int) (string, bool) {
	if text == "" {
		return "", false
	}
	if utf8.RuneCountInString(text) <= max {
		return text, true
	}
	runes := []rune(text)[:max-1]
	return strings.TrimRightFunc(string(runes), unicode.IsSpace) + "…", true
}

func decodeEntities(text string) string {
	if !strings.Contains(text, "&") {
		return text
	}
	var out strings.Builder
	rest := text
	for {
		start := strings.IndexByte(rest, '&')
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		rest = rest[start:]
		// Only the next bytes are read for the ';': a page of '&' must not cost a scan to its end each time.
		window := rest[1:min(len(rest), 12)]
		if end := strings.IndexByte(window, ';'); end >= 0 {
			if character, ok := entity(rest[1 : end+1]); ok {
				out.WriteRune(character)
				rest = rest[end+2:]
				continue
			}
		}
		out.WriteByte('&')
		rest = rest[1:]
	}
	out.WriteString(rest)
	return out.String()
}

func entity(name string) (rune, bool) {
	switch name {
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
	number, ok := strings.CutPrefix(name, "#")
	if !ok {
		return 0, false
	}
	radix := 10
	if len(number) > 0 && (number[0] == 'x' || number[0] == 'X') {
		number, radix = number[1:], 16
	}
	// A number may have one leading '+'.
	number = strings.TrimPrefix(number, "+")
	if number == "" || number[0] == '+' || number[0] == '-' {
		return 0, false
	}
	code, err := strconv.ParseUint(number, radix, 32)
	if err != nil || code > unicode.MaxRune || code >= 0xD800 && code <= 0xDFFF {
		return 0, false
	}
	return rune(code), true
}

// head is the <meta>, <title> and icon <link> tags of a page (HtmlHead). It reads tags only as far as a preview
// needs: it is not an HTML parser.
type head struct {
	// property or name (lower case) to content. The first tag of a name wins.
	meta  map[string]string
	title *string
	icon  *string
}

func parseHead(html string) head {
	h := head{meta: map[string]string{}}
	rest := html
	for {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			break
		}
		rest = rest[start+1:]
		if after, ok := strings.CutPrefix(rest, "!--"); ok {
			if end := strings.Index(after, "-->"); end >= 0 {
				rest = after[end+3:]
			} else {
				rest = ""
			}
			continue
		}
		nameEnd := len(rest)
		for i := 0; i < len(rest); i++ {
			if !isASCIIAlphanumeric(rest[i]) {
				nameEnd = i
				break
			}
		}
		name := asciiOnlyLower(rest[:nameEnd])
		switch {
		case name == "body":
			return h
		case name == "meta" || name == "link":
			var attrs map[string]string
			attrs, rest = attributes(rest[nameEnd:])
			if name == "meta" {
				key, ok := attrs["property"]
				if !ok {
					key, ok = attrs["name"]
				}
				if content, hasContent := attrs["content"]; ok && hasContent {
					key = asciiOnlyLower(key)
					if _, seen := h.meta[key]; !seen {
						h.meta[key] = content
					}
				}
			} else if rel, ok := attrs["rel"]; h.icon == nil && ok && hasWord(asciiOnlyLower(rel), "icon") {
				if href, ok := attrs["href"]; ok {
					h.icon = &href
				}
			}
		case name == "title" && h.title == nil:
			open := strings.IndexByte(rest, '>')
			if open < 0 {
				return h
			}
			text := rest[open+1:]
			end := strings.Index(text, "</")
			if end < 0 {
				end = len(text)
			}
			title := text[:end]
			h.title = &title
			rest = text[end:]
		case name == "script" || name == "style":
			// The text of these can hold '<'.
			if end := findIgnoreCase(rest, "</"+name); end >= 0 {
				rest = rest[end:]
			} else {
				rest = ""
			}
		}
	}
	return h
}

// hasWord: one of the white-space separated words of text is word.
func hasWord(text, word string) bool {
	for _, field := range strings.Fields(text) {
		if field == word {
			return true
		}
	}
	return false
}

func isASCIIAlphanumeric(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// findIgnoreCase is the byte index of the lower-case pattern in text, ASCII case ignored.
func findIgnoreCase(text, pattern string) int {
	for i := 0; i+len(pattern) <= len(text); i++ {
		if asciiOnlyLower(text[i:i+len(pattern)]) == pattern {
			return i
		}
	}
	return -1
}

// asciiOnlyLower is to_ascii_lowercase.
func asciiOnlyLower(text string) string {
	b := []byte(text)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// attributes is the attributes of a tag (names in lower case) and the text after the tag.
func attributes(rest string) (map[string]string, string) {
	attrs := map[string]string{}
	for {
		rest = strings.TrimLeftFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || r == '/' })
		if rest == "" {
			return attrs, rest
		}
		if after, ok := strings.CutPrefix(rest, ">"); ok {
			return attrs, after
		}
		nameEnd := strings.IndexFunc(rest, func(r rune) bool {
			return unicode.IsSpace(r) || r == '=' || r == '>' || r == '/'
		})
		if nameEnd < 0 {
			nameEnd = len(rest)
		}
		name := asciiOnlyLower(rest[:nameEnd])
		rest = strings.TrimLeftFunc(rest[nameEnd:], unicode.IsSpace)
		value := ""
		if after, ok := strings.CutPrefix(rest, "="); ok {
			after = strings.TrimLeftFunc(after, unicode.IsSpace)
			var raw, tail string
			if after != "" && (after[0] == '"' || after[0] == '\'') {
				if end := strings.IndexByte(after[1:], after[0]); end >= 0 {
					raw, tail = after[1:end+1], after[end+2:]
				} else {
					raw, tail = after[1:], ""
				}
			} else {
				end := strings.IndexFunc(after, func(r rune) bool { return unicode.IsSpace(r) || r == '>' })
				if end < 0 {
					end = len(after)
				}
				raw, tail = after[:end], after[end:]
			}
			value, rest = raw, tail
		}
		if name == "" {
			// A character that starts no attribute: step over it.
			_, size := utf8.DecodeRuneInString(rest)
			rest = rest[size:]
		} else if _, seen := attrs[name]; !seen {
			attrs[name] = value
		}
	}
}
