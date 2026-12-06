package asana

// Asana rich text (html_notes, a story's html_text) to BlockNote blocks.
//
// Asana writes an XML fragment in a <body> root with a small tag set: strong, em, u, s, code, a, ul/ol/li, h1/h2,
// pre, blockquote, hr and img. Line breaks are newline characters in text. Images are dropped (Asana lists them as
// task attachments too, and the import attaches those). Anything else is kept as its text. Nesting deeper than
// maxDepth is flattened to text, so a hostile document cannot overflow the stack. The output is sanitized again by
// the task store.
//
// Blocks are JSON values: map[string]any (sorted keys when encoded), numbers as json.Number, as
// collab/doc expects.

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/taskimport"
)

const (
	// maxDepth is the element nesting the parser keeps; deeper elements become their text.
	maxDepth = 24
	// maxInputChars: rich text longer than this is cut before parsing (task descriptions hold 100,000 characters).
	maxInputChars = 200_000
)

// node is Node: text when element is false.
type node struct {
	element  bool
	text     string
	name     string
	href     *string
	children []node
}

// HTMLToBlocks converts Asana rich text to BlockNote blocks (an empty body gives no blocks).
func HTMLToBlocks(html string) []any {
	if utf8.RuneCountInString(html) > maxInputChars {
		count := 0
		for index := range html {
			if count == maxInputChars {
				html = html[:index]
				break
			}
			count++
		}
	}
	nodes := parse(html)
	if len(nodes) == 1 && nodes[0].element && nodes[0].name == "body" {
		nodes = nodes[0].children
	}
	out := []any{}
	blocks(nodes, &out)
	return out
}

// paragraph is a paragraph of inline content.
func paragraph(content []any) any {
	return block("paragraph", map[string]any{}, content, true, []any{})
}

func bullet(content []any) any {
	return block("bulletListItem", map[string]any{}, content, true, []any{})
}

func text(value string) any { return styled(value, styles{}) }

func bold(value string) any { return styled(value, styles{bold: true}) }

func link(href, label string) any {
	return map[string]any{"type": "link", "href": href, "content": []any{text(label)}}
}

func block(kind string, props map[string]any, content []any, hasContent bool, children []any) any {
	b := map[string]any{"id": id.New().String(), "type": kind, "props": props, "children": children}
	if hasContent {
		b["content"] = content
	}
	return b
}

type styles struct{ bold, italic, underline, strike, code bool }

func styled(value string, s styles) any {
	marks := map[string]any{}
	for _, mark := range []struct {
		on   bool
		name string
	}{{s.bold, "bold"}, {s.italic, "italic"}, {s.underline, "underline"}, {s.strike, "strike"}, {s.code, "code"}} {
		if mark.on {
			marks[mark.name] = true
		}
	}
	return map[string]any{"type": "text", "text": value, "styles": marks}
}

func isBlock(name string) bool {
	switch name {
	case "ul", "ol", "li", "h1", "h2", "pre", "blockquote", "hr", "body", "p":
		return true
	}
	return false
}

// blocks is the block-level conversion: runs of inline nodes become paragraphs (one per line).
func blocks(nodes []node, out *[]any) {
	lines := [][]any{{}}
	flush := func() {
		count := len(lines)
		for index, line := range lines {
			// A trailing newline before a block element is not an empty paragraph.
			if !(len(line) == 0 && index+1 == count) {
				*out = append(*out, paragraph(line))
			}
		}
		lines = [][]any{{}}
	}
	for _, n := range nodes {
		if n.element && isBlock(n.name) {
			flush()
			blockElement(n.name, n.children, out)
		} else {
			inlineLines(n, styles{}, nil, &lines)
		}
	}
	if !(len(lines) == 1 && len(lines[0]) == 0) {
		flush()
	}
}

func blockElement(name string, children []node, out *[]any) {
	switch name {
	case "h1", "h2":
		level := "2"
		if name == "h1" {
			level = "1"
		}
		*out = append(*out, block("heading", map[string]any{"level": json.Number(level)}, inline(children), true,
			[]any{}))
	case "ul", "ol":
		list(name == "ol", children, out)
	case "li":
		listItem("bulletListItem", children, out)
	case "pre":
		code := strings.TrimRight(plainText(children), "\n")
		*out = append(*out, block("codeBlock", map[string]any{"language": "text"}, []any{text(code)}, true, []any{}))
	case "blockquote":
		*out = append(*out, block("quote", map[string]any{}, inline(children), true, []any{}))
	case "hr":
		*out = append(*out, block("divider", map[string]any{}, nil, false, []any{}))
	default:
		blocks(children, out)
	}
}

func list(numbered bool, items []node, out *[]any) {
	kind := "bulletListItem"
	if numbered {
		kind = "numberedListItem"
	}
	for _, item := range items {
		switch {
		case item.element && item.name == "li":
			listItem(kind, item.children, out)
		case !item.element && taskimport.TrimSpace(item.text) == "":
			// Whitespace between items.
		default:
			blocks([]node{item}, out)
		}
	}
}

func listItem(kind string, children []node, out *[]any) {
	var nested, own []node
	for _, child := range children {
		if child.element && (child.name == "ul" || child.name == "ol") {
			nested = append(nested, child)
		} else {
			own = append(own, child)
		}
	}
	content := []any{}
	for _, n := range own {
		inlineInto(n, styles{}, nil, &content)
	}
	trimTrailingNewlines(&content)
	sublist := []any{}
	for _, n := range nested {
		list(n.name == "ol", n.children, &sublist)
	}
	*out = append(*out, block(kind, map[string]any{}, content, true, sublist))
}

func inline(nodes []node) []any {
	content := []any{}
	for _, n := range nodes {
		inlineInto(n, styles{}, nil, &content)
	}
	trimTrailingNewlines(&content)
	return content
}

func trimTrailingNewlines(content *[]any) {
	for len(*content) > 0 {
		last := (*content)[len(*content)-1].(map[string]any)
		value, ok := last["text"].(string)
		if !ok {
			return
		}
		trimmed := strings.TrimRight(value, "\n")
		if trimmed != "" {
			last["text"] = trimmed
			return
		}
		*content = (*content)[:len(*content)-1]
	}
}

// inlineInto is the inline content of one node, newlines kept in the text.
func inlineInto(n node, s styles, href *string, out *[]any) {
	if !n.element {
		if n.text != "" {
			pushText(n.text, s, href, out)
		}
		return
	}
	s = withStyle(n.name, s)
	if own := safeHref(n.href); own != nil {
		href = own
	}
	for _, child := range n.children {
		inlineInto(child, s, href, out)
	}
}

// inlineLines is the inline content of one node at block level, where a newline starts a new paragraph.
func inlineLines(n node, s styles, href *string, lines *[][]any) {
	if !n.element {
		for index, part := range strings.Split(n.text, "\n") {
			if index > 0 {
				*lines = append(*lines, []any{})
			}
			if part != "" {
				pushText(part, s, href, &(*lines)[len(*lines)-1])
			}
		}
		return
	}
	s = withStyle(n.name, s)
	if own := safeHref(n.href); own != nil {
		href = own
	}
	for _, child := range n.children {
		inlineLines(child, s, href, lines)
	}
}

func pushText(value string, s styles, href *string, out *[]any) {
	item := styled(value, s)
	if href == nil {
		*out = append(*out, item)
		return
	}
	if len(*out) > 0 {
		last := (*out)[len(*out)-1].(map[string]any)
		if last["type"] == "link" && last["href"] == *href {
			if content, ok := last["content"].([]any); ok {
				last["content"] = append(content, item)
				return
			}
		}
	}
	*out = append(*out, map[string]any{"type": "link", "href": *href, "content": []any{item}})
}

func withStyle(name string, s styles) styles {
	switch name {
	case "strong", "b":
		s.bold = true
	case "em", "i":
		s.italic = true
	case "u":
		s.underline = true
	case "s", "del", "strike":
		s.strike = true
	case "code":
		s.code = true
	}
	return s
}

func safeHref(href *string) *string {
	if href == nil {
		return nil
	}
	value := taskimport.TrimSpace(*href)
	lower := asciiLower(value)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "mailto:") {
		return &value
	}
	return nil
}

func plainText(nodes []node) string {
	var out strings.Builder
	for _, n := range nodes {
		if n.element {
			out.WriteString(plainText(n.children))
		} else {
			out.WriteString(n.text)
		}
	}
	return out.String()
}

// asciiLower lowercases ASCII letters only.
func asciiLower(value string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, value)
}

// openElement is an open element of the parser: its name, href and children. The root has no name.
type openElement struct {
	name     string
	href     *string
	children []node
}

// parse is a tolerant parser for Asana's XML subset: unknown or unbalanced tags never fail, entities are decoded,
// and only href is kept from attributes.
func parse(input string) []node {
	stack := []*openElement{{}}
	push := func(n node) {
		top := stack[len(stack)-1]
		top.children = append(top.children, n)
	}
	closeTop := func() {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		push(node{element: true, name: top.name, href: top.href, children: top.children})
	}
	rest := input
	for rest != "" {
		start := strings.IndexByte(rest, '<')
		if start < 0 {
			push(node{text: decodeEntities(rest)})
			break
		}
		if start > 0 {
			push(node{text: decodeEntities(rest[:start])})
		}
		rest = rest[start:]
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			push(node{text: decodeEntities(rest)})
			break
		}
		tag := rest[1:end]
		rest = rest[end+1:]
		if strings.HasPrefix(tag, "!") || strings.HasPrefix(tag, "?") {
			continue
		}
		if name, ok := strings.CutPrefix(tag, "/"); ok {
			name = asciiLower(taskimport.TrimSpace(name))
			index := -1
			for i := len(stack) - 1; i >= 0; i-- {
				if stack[i].name == name {
					index = i
					break
				}
			}
			if index > 0 {
				for len(stack) > index {
					closeTop()
				}
			}
			continue
		}
		selfClosing := strings.HasSuffix(tag, "/")
		tag = strings.TrimRight(tag, "/")
		nameEnd := strings.IndexFunc(tag, taskimport.IsWhitespace)
		if nameEnd < 0 {
			nameEnd = len(tag)
		}
		name := asciiLower(tag[:nameEnd])
		if name == "" {
			continue
		}
		href := attribute(tag[nameEnd:], "href")
		switch {
		case selfClosing || name == "hr" || name == "img" || name == "br":
			if name == "br" {
				push(node{text: "\n"})
			} else {
				push(node{element: true, name: name, href: href})
			}
		case len(stack) > maxDepth:
			// Too deep: keep the text, drop the structure.
		default:
			stack = append(stack, &openElement{name: name, href: href})
		}
	}
	for len(stack) > 1 {
		closeTop()
	}
	return stack[0].children
}

func attribute(attributes, wanted string) *string {
	rest := attributes
	for {
		rest = strings.TrimLeftFunc(rest, taskimport.IsWhitespace)
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			return nil
		}
		name := asciiLower(taskimport.TrimSpace(rest[:eq]))
		after := strings.TrimLeftFunc(rest[eq+1:], taskimport.IsWhitespace)
		if after == "" {
			return nil
		}
		quote := after[0]
		if quote != '"' && quote != '\'' {
			return nil
		}
		closing := strings.IndexByte(after[1:], quote)
		if closing < 0 {
			return nil
		}
		closing++
		if name == wanted {
			value := decodeEntities(after[1:closing])
			return &value
		}
		rest = after[closing+1:]
	}
}

func decodeEntities(input string) string {
	var out strings.Builder
	rest := input
	for {
		start := strings.IndexByte(rest, '&')
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		rest = rest[start:]
		if c, end, ok := entity(rest); ok {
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

// entity decodes the entity at the start of rest (which starts with &): the character and the index of its ;.
func entity(rest string) (rune, int, bool) {
	end := strings.IndexByte(rest, ';')
	if end < 0 || end > 10 {
		return 0, 0, false
	}
	name := rest[1:end]
	switch name {
	case "amp":
		return '&', end, true
	case "lt":
		return '<', end, true
	case "gt":
		return '>', end, true
	case "quot":
		return '"', end, true
	case "apos":
		return '\'', end, true
	case "nbsp":
		return ' ', end, true
	}
	var (
		code uint32
		ok   bool
	)
	if hex, found := strings.CutPrefix(name, "#x"); found {
		code, ok = parseU32(hex, 16)
	} else if hex, found := strings.CutPrefix(name, "#X"); found {
		code, ok = parseU32(hex, 16)
	}
	if !ok {
		if dec, found := strings.CutPrefix(name, "#"); found {
			code, ok = parseU32(dec, 10)
		}
	}
	// char::from_u32: no surrogates, at most U+10FFFF.
	if !ok || code > unicode.MaxRune || (code >= 0xD800 && code <= 0xDFFF) {
		return 0, 0, false
	}
	return rune(code), end, true
}

// parseU32 is u32::from_str_radix: an optional + sign, then at least one digit.
func parseU32(value string, base int) (uint32, bool) {
	value = strings.TrimPrefix(value, "+")
	if value == "" || strings.HasPrefix(value, "+") || strings.HasPrefix(value, "-") {
		return 0, false
	}
	parsed, err := strconv.ParseUint(value, base, 32)
	if err != nil {
		return 0, false
	}
	return uint32(parsed), true
}
