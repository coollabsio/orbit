package doc

// BlockNote JSON (a page's stored content_json) -> GitHub-flavored Markdown.
//
// Deterministic: the same blocks and resolver answers always give the same text. Colors,
// alignment and widths are dropped; toggle headings become headings and toggle lists list
// items; a callout becomes a blockquote that starts with its emoji. Children of list items,
// quotes and callouts nest inside them; children of other blocks follow them unindented
// (Markdown has no nesting for paragraphs). Both BlockNote's full form and its shorthand
// (string content, string table cells) are accepted.

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// PageLink is where a link to a page goes and what it is called.
type PageLink struct {
	Title string
	Href  string
}

// ExportLinkResolver rewrites references while converting (links between exported pages,
// asset paths). Embed KeepLinks for the defaults of
// MemberName and DatabaseTable.
type ExportLinkResolver interface {
	// Page is the target of a `page` block; false when the page is gone or not visible
	// (rendered as "Missing page", like the editor does).
	Page(pageID string) (PageLink, bool)
	// URL is the destination for a link, image or file URL.
	URL(url string) string
	// MemberName is the current name of a mentioned member; false falls back to the name
	// stored in the mention (and to "Unknown user" without one).
	MemberName(userID string) (string, bool)
	// DatabaseTable is the rows a `database` block shows (its linked view block's first view,
	// or the database's own first view without linkID) as a Markdown table; false writes only
	// the link.
	DatabaseTable(databaseID, linkID string) (string, bool)
}

// KeepLinks keeps every URL as it is and links pages to /docs/<id> (titled "Untitled").
type KeepLinks struct{}

func (KeepLinks) Page(pageID string) (PageLink, bool) {
	if pageID == "" {
		return PageLink{}, false
	}
	return PageLink{Title: "Untitled", Href: "/docs/" + pageID}, true
}

func (KeepLinks) URL(url string) string { return url }

func (KeepLinks) MemberName(string) (string, bool) { return "", false }

func (KeepLinks) DatabaseTable(string, string) (string, bool) { return "", false }

// LineRange is a half-open range of 0-based line indexes.
type LineRange struct {
	Start, End int
}

// Len is the number of lines in the range (0 when empty).
func (r LineRange) Len() int { return max(r.End-r.Start, 0) }

// Empty reports a range without lines.
func (r LineRange) Empty() bool { return r.Start >= r.End }

// Span is where one block is in a Markdown text, in line indexes (0-based, end exclusive); it
// mirrors the block tree. Head is the block's own text (before its children), Full the block
// with its children. A block that writes nothing (an empty paragraph) has empty ranges.
type Span struct {
	Full     LineRange
	Head     LineRange
	Children []Span
}

func emptySpan(at int) Span {
	return Span{Full: LineRange{at, at}, Head: LineRange{at, at}}
}

func (s *Span) shift(by int) {
	stack := []*Span{s}
	for len(stack) > 0 {
		span := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		span.Full = LineRange{span.Full.Start + by, span.Full.End + by}
		span.Head = LineRange{span.Head.Start + by, span.Head.End + by}
		for i := range span.Children {
			stack = append(stack, &span.Children[i])
		}
	}
}

// clamp keeps every range within the first lines lines.
func (s *Span) clamp(lines int) {
	stack := []*Span{s}
	for len(stack) > 0 {
		span := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		span.Full = LineRange{min(span.Full.Start, lines), min(span.Full.End, lines)}
		span.Head = LineRange{min(span.Head.Start, lines), min(span.Head.End, lines)}
		for i := range span.Children {
			stack = append(stack, &span.Children[i])
		}
	}
}

// exportLineCount is the number of lines of a block's text (\n-separated).
func exportLineCount(text string) int {
	if text == "" {
		return 0
	}
	return strings.Count(text, "\n") + 1
}

// BlocksToMarkdown converts a block array; the result ends with one newline unless it is
// empty.
func BlocksToMarkdown(blocks []any, resolver ExportLinkResolver) string {
	text, _ := BlocksToMarkdownWithSpans(blocks, resolver)
	return text
}

// BlocksToMarkdownWithSpans is BlocksToMarkdown and where each block is in it (one Span per
// block).
func BlocksToMarkdownWithSpans(blocks []any, resolver ExportLinkResolver) (string, []Span) {
	text, spans := converter{resolver}.blocks(blocks)
	if text == "" {
		return text, spans
	}
	return text + "\n", spans
}

// EscapeLabel escapes text for use inside a Markdown link label or image alt text.
func EscapeLabel(text string) string { return escapeText(text, false) }

// EscapeCell escapes text for a Markdown table cell: | too, and line breaks become <br>.
func EscapeCell(text string) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	return strings.ReplaceAll(escapeText(text, true), "\n", "<br>")
}

// LinkDestination makes a link destination safe to put between ( and ): spaces, angle
// brackets and parentheses are percent-encoded, as are control characters.
func LinkDestination(url string) string {
	var out strings.Builder
	out.Grow(len(url))
	for _, character := range url {
		switch {
		case character == ' ':
			out.WriteString("%20")
		case character == '(':
			out.WriteString("%28")
		case character == ')':
			out.WriteString("%29")
		case character == '<':
			out.WriteString("%3C")
		case character == '>':
			out.WriteString("%3E")
		case unicode.IsControl(character):
			var buffer [4]byte
			n := utf8.EncodeRune(buffer[:], character)
			for _, b := range buffer[:n] {
				fmt.Fprintf(&out, "%%%02X", b)
			}
		default:
			out.WriteRune(character)
		}
	}
	return out.String()
}

type exportMode int

const (
	// modeBlock is paragraph-like text: newlines are hard breaks.
	modeBlock exportMode = iota
	// modeLine is headings: newlines become spaces.
	modeLine
	// modeCell is table cells: newlines become <br>, pipes are escaped.
	modeCell
)

type exportStyles struct {
	bold, italic, underline, strike, code bool
}

func exportStylesOf(value any) exportStyles {
	flag := func(name string) bool {
		f, ok := lookup(value, name)
		if !ok {
			return false
		}
		b, _ := asBool(f)
		s, _ := asStr(f)
		return b || s == "true"
	}
	return exportStyles{
		bold:      flag("bold"),
		italic:    flag("italic"),
		underline: flag("underline"),
		strike:    flag("strike"),
		code:      flag("code"),
	}
}

// exportRun is one styled run of text.
type exportRun struct {
	text   string
	styles exportStyles
}

type exportInlineKind int

const (
	exportInlineText exportInlineKind = iota
	exportInlineLink
	// exportInlineMath is LaTeX source, written as $...$ without the text escaper, so \pi stays one
	// backslash.
	exportInlineMath
)

// exportInline is one piece of inline content after merging: styled text, a link, or a
// formula.
type exportInline struct {
	kind   exportInlineKind
	text   string // the text, the link's href or the formula
	styles exportStyles
	label  []exportRun
}

// mathMarkdown is $...$ for a formula. A \ or $ in the source is written so Markdown gives it
// back: \\ becomes \, and \\$ becomes \$, which the importer reads as $.
func mathMarkdown(latex string, mode exportMode) string {
	var out strings.Builder
	out.WriteByte('$')
	for _, character := range latex {
		switch {
		case character == '\n' || character == '\r':
			out.WriteByte(' ')
		case character == '\\':
			out.WriteString(`\\`)
		case character == '$':
			out.WriteString(`\\$`)
		case character == '|' && mode == modeCell:
			out.WriteString(`\|`)
		default:
			out.WriteRune(character)
		}
	}
	out.WriteByte('$')
	return out.String()
}

type converter struct {
	resolver ExportLinkResolver
}

func exportBlockType(block any) string {
	kind, _ := getStr(block, "type")
	return kind
}

func exportProp(block any, name string) (any, bool) {
	props, ok := getObject(block, "props")
	if !ok {
		return nil, false
	}
	value, ok := props[name]
	return value, ok
}

func exportPropStr(block any, name string) string {
	value, _ := exportProp(block, name)
	s, _ := asStr(value)
	return s
}

func exportPropBool(block any, name string) bool {
	value, ok := exportProp(block, name)
	if !ok {
		return false
	}
	b, _ := asBool(value)
	s, _ := asStr(value)
	return b || s == "true"
}

func exportPropNumber(block any, name string) (int64, bool) {
	value, ok := exportProp(block, name)
	if !ok {
		return 0, false
	}
	if i, ok := asI64(value); ok {
		return i, true
	}
	if f, ok := asF64(value); ok {
		return saturatingI64(f), true
	}
	if s, ok := asStr(value); ok {
		if i, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

// saturatingI64 converts a float to int64: truncation toward zero, saturating, NaN as 0.
func saturatingI64(f float64) int64 {
	switch {
	case math.IsNaN(f):
		return 0
	case f >= math.MaxInt64:
		return math.MaxInt64
	case f <= math.MinInt64:
		return math.MinInt64
	}
	return int64(f)
}

func exportChildren(block any) []any {
	children, _ := getArray(block, "children")
	return children
}

func exportIsList(kind string) bool {
	switch kind {
	case "bulletListItem", "numberedListItem", "checkListItem", "toggleListItem":
		return true
	}
	return false
}

// exportIndent prefixes the first line with first and every later non-empty line with rest.
func exportIndent(text, first, rest string) string {
	var out strings.Builder
	out.Grow(len(text) + len(first))
	for index, line := range strings.Split(text, "\n") {
		if index > 0 {
			out.WriteByte('\n')
			if line != "" {
				out.WriteString(rest)
			}
		} else {
			out.WriteString(first)
		}
		out.WriteString(line)
	}
	return out.String()
}

// exportQuote prefixes every line with "> " (empty lines with ">"), keeping the quote
// together.
func exportQuote(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if line == "" {
			lines[i] = ">"
		} else {
			lines[i] = "> " + line
		}
	}
	return strings.Join(lines, "\n")
}

// mdIsAlphanumeric reports Unicode Alphabetic or Numeric.
func mdIsAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r)
}

// escapeText backslash-escapes Markdown punctuation. _ is only escaped where it could start or
// end emphasis (not inside words), | only in table cells.
func escapeText(text string, cell bool) string {
	characters := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	word := func(index int) bool {
		return index >= 0 && index < len(characters) && mdIsAlphanumeric(characters[index])
	}
	for index, character := range characters {
		escape := false
		switch character {
		case '\\', '`', '*', '[', ']', '<', '>', '~':
			escape = true
		case '|':
			escape = cell
		case '_':
			escape = !(word(index-1) && word(index+1))
		}
		if escape {
			out.WriteByte('\\')
		}
		out.WriteRune(character)
	}
	return out.String()
}

// escapeLineStart escapes what would make a line start a heading, list, quote, setext
// underline or rule.
func escapeLineStart(line string) string {
	trimmed := strings.TrimLeft(line, " ")
	lead := line[:len(line)-len(trimmed)]
	if trimmed == "" {
		return line
	}
	switch first := trimmed[0]; {
	case first == '#' || first == '>' || first == '=' || first == '+' || first == '-':
		return lead + `\` + trimmed
	case first >= '0' && first <= '9':
		digits := 0
		for digits < len(trimmed) && trimmed[digits] >= '0' && trimmed[digits] <= '9' {
			digits++
		}
		if digits < len(trimmed) && (trimmed[digits] == '.' || trimmed[digits] == ')') && digits <= 9 {
			return lead + trimmed[:digits] + `\` + trimmed[digits:]
		}
	}
	return line
}

// codeSpan is inline code with a backtick fence longer than any run inside.
func codeSpan(text string) string {
	fence := strings.Repeat("`", longestRun(text, '`')+1)
	if strings.HasPrefix(text, "`") || strings.HasSuffix(text, "`") ||
		(strings.HasPrefix(text, " ") && strings.HasSuffix(text, " ") && strings.TrimSpace(text) != "") {
		return fence + " " + text + " " + fence
	}
	return fence + text + fence
}

func longestRun(text string, target rune) int {
	longest, current := 0, 0
	for _, character := range text {
		if character == target {
			current++
			longest = max(longest, current)
		} else {
			current = 0
		}
	}
	return longest
}

// styled formats one styled run. Whitespace at the edges stays outside the markers
// (CommonMark does not open or close emphasis next to it).
func styled(text string, styles exportStyles, mode exportMode) string {
	core := strings.Trim(text, " \t")
	if core == "" {
		return text
	}
	start := len(text) - len(strings.TrimLeft(text, " \t"))
	lead := text[:start]
	trail := text[start+len(core):]
	var body string
	if styles.code {
		body = codeSpan(core)
	} else {
		body = escapeText(core, mode == modeCell)
	}
	if styles.underline {
		body = "<u>" + body + "</u>"
	}
	if styles.strike {
		body = "~~" + body + "~~"
	}
	if styles.italic {
		body = "*" + body + "*"
	}
	if styles.bold {
		body = "**" + body + "**"
	}
	return lead + body + trail
}

// runsMarkdown is styled runs split at newlines, joined with the mode's line break.
func runsMarkdown(runs []exportRun, mode exportMode) string {
	var out strings.Builder
	for _, run := range runs {
		for index, piece := range strings.Split(run.text, "\n") {
			if index > 0 {
				switch mode {
				case modeBlock:
					out.WriteString("\\\n")
				case modeLine:
					out.WriteString(" ")
				case modeCell:
					out.WriteString("<br>")
				}
			}
			out.WriteString(styled(piece, run.styles, mode))
		}
	}
	return out.String()
}

// pushRun appends a run, merging it into the previous one when the styles match.
func pushRun(runs []exportRun, text string, styles exportStyles) []exportRun {
	if text == "" {
		return runs
	}
	if n := len(runs); n > 0 && runs[n-1].styles == styles {
		runs[n-1].text += text
		return runs
	}
	return append(runs, exportRun{text, styles})
}

// textRuns is the text runs of inline content (content of a link: a string or text items).
func textRuns(value any) []exportRun {
	var runs []exportRun
	switch v := value.(type) {
	case string:
		runs = pushRun(runs, v, exportStyles{})
	case []any:
		for _, item := range v {
			if text, ok := item.(string); ok {
				runs = pushRun(runs, text, exportStyles{})
			} else if text, ok := getStr(item, "text"); ok {
				runs = pushRun(runs, text, exportStylesOf(get(item, "styles")))
			} else {
				// Appended as they are, not merged.
				runs = append(runs, textRuns(get(item, "content"))...)
			}
		}
	}
	return runs
}

// exportPlainText is the plain text of inline content (code blocks, labels).
func exportPlainText(value any) string {
	var out strings.Builder
	for _, run := range textRuns(value) {
		out.WriteString(run.text)
	}
	return out.String()
}

func (c converter) blocks(blocks []any) (string, []Span) {
	var out strings.Builder
	spans := make([]Span, 0, len(blocks))
	// Newlines in out: the line the next text starts on, after its separator.
	newlines := 0
	previousList := false
	previousKind := ""
	var number int64
	for _, block := range blocks {
		kind := exportBlockType(block)
		if kind == "numberedListItem" {
			if start, ok := exportPropNumber(block, "start"); ok && number == 0 {
				number = start
			} else {
				number++
			}
			if number == 0 {
				number = 1
			}
		} else {
			number = 0
		}
		text, span := c.block(block, number)
		if text == "" {
			// An empty paragraph still ends the list before it.
			previousList = false
			previousKind = ""
			at := newlines
			if out.Len() > 0 {
				at++
			}
			spans = append(spans, emptySpan(at))
			continue
		}
		list := exportIsList(kind)
		// A new numbered list that does not start at 1 cannot interrupt the item before it.
		newList := kind == "numberedListItem" && previousKind != "numberedListItem" && number != 1
		previousKind = kind
		if out.Len() > 0 {
			separator := "\n\n"
			if list && previousList && !newList {
				separator = "\n"
			}
			out.WriteString(separator)
			newlines += len(separator)
		}
		span.shift(newlines)
		spans = append(spans, span)
		newlines += strings.Count(text, "\n")
		out.WriteString(text)
		previousList = list
	}
	return out.String(), spans
}

// block is one block's text, and its span with lines counted from the block's first line.
func (c converter) block(block any, number int64) (string, Span) {
	text, span := c.blockText(block, number)
	span.clamp(exportLineCount(text))
	return text, span
}

func (c converter) blockText(block any, number int64) (string, Span) {
	kind := exportBlockType(block)
	nested := func() (string, []Span) { return c.blocks(exportChildren(block)) }
	switch kind {
	case "heading":
		level, ok := exportPropNumber(block, "level")
		if !ok {
			level = 1
		}
		level = min(max(level, 1), 6)
		text := strings.TrimSpace(c.inline(get(block, "content"), modeLine))
		head := ""
		if text != "" {
			head = strings.Repeat("#", int(level)) + " " + text
		}
		return joined(head, nested)
	case "bulletListItem", "toggleListItem":
		return c.listItem("- ", "", block)
	case "checkListItem":
		mark := "[ ] "
		if exportPropBool(block, "checked") {
			mark = "[x] "
		}
		return c.listItem("- ", mark, block)
	case "numberedListItem":
		return c.listItem(strconv.FormatInt(number, 10)+". ", "", block)
	case "quote":
		body, span := joined(c.paragraph(get(block, "content")), nested)
		if body != "" {
			body = exportQuote(body)
		}
		return body, span
	case "callout":
		emoji := strings.TrimSpace(exportPropStr(block, "emoji"))
		text := c.paragraph(get(block, "content"))
		head := text
		if emoji != "" {
			if text == "" {
				head = emoji
			} else {
				head = emoji + " " + text
			}
		}
		body, span := joined(head, nested)
		if body != "" {
			body = exportQuote(body)
		}
		return body, span
	case "codeBlock":
		code := exportPlainText(get(block, "content"))
		language := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || r == '`' {
				return -1
			}
			return r
		}, exportPropStr(block, "language"))
		if language == "text" {
			language = ""
		}
		fence := strings.Repeat("`", max(longestRun(code, '`')+1, 3))
		fenced := fence + language + "\n" + fence
		if code != "" {
			fenced = fence + language + "\n" + code + "\n" + fence
		}
		return joined(fenced, nested)
	case "divider":
		return joined("---", nested)
	case "table":
		return joined(c.table(get(block, "content")), nested)
	case "image":
		url := exportPropStr(block, "url")
		caption := strings.TrimSpace(exportPropStr(block, "caption"))
		media := ""
		if url != "" {
			alt := strings.TrimSpace(exportPropStr(block, "name"))
			if alt == "" {
				alt = caption
			}
			media = "![" + EscapeLabel(alt) + "](" + LinkDestination(c.resolver.URL(url)) + ")"
		}
		return joined(joinBlocks(media, c.caption(caption, media)), nested)
	case "file", "video", "audio":
		url := exportPropStr(block, "url")
		caption := strings.TrimSpace(exportPropStr(block, "caption"))
		link := ""
		if url != "" {
			label := strings.TrimSpace(exportPropStr(block, "name"))
			if label == "" {
				label = url[strings.LastIndexByte(url, '/')+1:]
				if label == "" {
					label = "File"
				}
			}
			link = "[" + EscapeLabel(label) + "](" + LinkDestination(c.resolver.URL(url)) + ")"
		}
		return joined(joinBlocks(link, c.caption(caption, link)), nested)
	case "page", "database":
		// A database block is a link to its database, like a sub-page.
		database := kind == "database"
		idProp := "pageId"
		if database {
			idProp = "databaseId"
		}
		pageID := exportPropStr(block, idProp)
		link := ""
		if target, ok := c.resolver.Page(pageID); ok {
			title := strings.TrimSpace(target.Title)
			if title == "" {
				title = "Untitled"
			}
			link = "[" + EscapeLabel(title) + "](" + LinkDestination(target.Href) + ")"
		} else if pageID == "" {
			link = ""
		} else if database {
			link = "*Missing database*"
		} else {
			link = "*Missing page*"
		}
		if database {
			if table, ok := c.resolver.DatabaseTable(pageID, exportPropStr(block, "linkId")); ok {
				return joined(joinBlocks(link, table), nested)
			}
		}
		return joined(link, nested)
	}
	// Paragraphs and anything unknown: the text, then the children.
	return joined(c.paragraph(get(block, "content")), nested)
}

// caption is a caption under media; only when the media itself was written.
func (c converter) caption(caption, media string) string {
	if caption == "" || media == "" {
		return ""
	}
	return "*" + escapeText(caption, false) + "*"
}

func (c converter) listItem(marker, mark string, block any) (string, Span) {
	head := mark + c.inline(get(block, "content"), modeBlock)
	if head != "" {
		head = escapeListHead(head, mark != "")
	}
	children := exportChildren(block)
	nested, spans := c.blocks(children)
	// Only a list can follow the item's text directly; anything else would continue the text
	// (CommonMark's lazy continuation lines), so a blank line goes between.
	separate := head != "" && len(children) > 0 && !interruptsParagraph(children[0])
	// The marker line holds the head, even an empty one.
	headLines := max(exportLineCount(head), 1)
	var body string
	switch {
	case nested == "":
		body = head
	case head == "":
		body = "\n" + nested
	case separate:
		body = head + "\n\n" + nested
	default:
		body = head + "\n" + nested
	}
	shift := headLines
	if separate {
		shift++
	}
	for i := range spans {
		spans[i].shift(shift)
	}
	text := strings.TrimRightFunc(exportIndent(body, marker, strings.Repeat(" ", len(marker))), unicode.IsSpace)
	lines := exportLineCount(text)
	return text, Span{
		Full:     LineRange{0, lines},
		Head:     LineRange{0, min(headLines, lines)},
		Children: spans,
	}
}

func (c converter) paragraph(content any) string {
	text := c.inline(content, modeBlock)
	if strings.TrimSpace(text) == "" {
		return ""
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = escapeLineStart(line)
	}
	return strings.Join(lines, "\n")
}

func (c converter) inline(content any, mode exportMode) string {
	var items []exportInline
	switch v := content.(type) {
	case string:
		items = append(items, exportInline{kind: exportInlineText, text: v})
	case []any:
		for _, value := range v {
			if text, ok := value.(string); ok {
				items = append(items, exportInline{kind: exportInlineText, text: text})
				continue
			}
			switch kind, _ := getStr(value, "type"); kind {
			case "math":
				latex, _ := getStr(get(value, "props"), "latex")
				if strings.TrimSpace(latex) != "" {
					items = append(items, exportInline{kind: exportInlineMath, text: latex})
				}
			case "mention":
				items = append(items, exportInline{kind: exportInlineText, text: "@" + c.mentionName(value)})
			case "link":
				href, _ := getStr(value, "href")
				items = append(items, exportInline{kind: exportInlineLink, text: href, label: textRuns(get(value, "content"))})
			default:
				if text, ok := getStr(value, "text"); ok {
					items = append(items, exportInline{kind: exportInlineText, text: text, styles: exportStylesOf(get(value, "styles"))})
				} else {
					for _, run := range textRuns(get(value, "content")) {
						items = append(items, exportInline{kind: exportInlineText, text: run.text, styles: run.styles})
					}
				}
			}
		}
	}
	var out strings.Builder
	var runs []exportRun
	for _, item := range items {
		switch item.kind {
		case exportInlineText:
			runs = pushRun(runs, item.text, item.styles)
		case exportInlineMath:
			out.WriteString(runsMarkdown(runs, mode))
			runs = runs[:0]
			out.WriteString(mathMarkdown(item.text, mode))
		case exportInlineLink:
			out.WriteString(runsMarkdown(runs, mode))
			runs = runs[:0]
			out.WriteString(c.link(item.text, item.label, mode))
		}
	}
	out.WriteString(runsMarkdown(runs, mode))
	return out.String()
}

// mentionName is a mention's name: the member's current name, else the stored one, else
// "Unknown user".
func (c converter) mentionName(mention any) string {
	return mentionDisplayName(c.resolver, mention)
}

// mentionDisplayName is the mention_name of the exporter and the merge (they are the same).
func mentionDisplayName(resolver ExportLinkResolver, mention any) string {
	props := get(mention, "props")
	userID, _ := getStr(props, "userId")
	name, ok := resolver.MemberName(userID)
	if !ok {
		name, ok = getStr(props, "name")
	}
	if !ok || strings.TrimSpace(name) == "" {
		return "Unknown user"
	}
	return name
}

func (c converter) link(href string, label []exportRun, mode exportMode) string {
	labelMode := modeLine
	if mode == modeCell {
		labelMode = modeCell
	}
	labelText := runsMarkdown(label, labelMode)
	if strings.TrimSpace(href) == "" {
		return labelText
	}
	destination := LinkDestination(c.resolver.URL(href))
	if strings.TrimSpace(labelText) == "" {
		labelText = escapeText(href, mode == modeCell)
	}
	if mode == modeCell {
		destination = strings.ReplaceAll(destination, "|", "%7C")
	}
	return "[" + labelText + "](" + destination + ")"
}

func (c converter) table(content any) string {
	rows, ok := getArray(content, "rows")
	if !ok {
		return ""
	}
	table := make([][]string, 0, len(rows))
	for _, row := range rows {
		var cells []string
		rowCells, _ := getArray(row, "cells")
		for _, cell := range rowCells {
			inline, span := cell, uint64(1)
			if object, ok := cell.(map[string]any); ok && get(object, "type") == "tableCell" {
				inline = object["content"]
				span = 1
				if colspan, ok := asU64(get(get(object, "props"), "colspan")); ok {
					span = min(max(colspan, 1), 64)
				}
			}
			cells = append(cells, strings.TrimSpace(c.inline(inline, modeCell)))
			for i := uint64(1); i < span; i++ {
				cells = append(cells, "")
			}
		}
		table = append(table, cells)
	}
	columns := 0
	for _, cells := range table {
		columns = max(columns, len(cells))
	}
	if columns == 0 {
		return ""
	}
	line := func(cells []string) string {
		parts := make([]string, columns)
		copy(parts, cells)
		return "| " + strings.Join(parts, " | ") + " |"
	}
	lines := []string{line(table[0]), "|" + strings.Repeat(" --- |", columns)}
	for _, row := range table[1:] {
		lines = append(lines, line(row))
	}
	return strings.Join(lines, "\n")
}

// interruptsParagraph is whether the block's Markdown can start right under a paragraph line:
// a list item with text, numbered from 1 (CommonMark lets no other list interrupt a
// paragraph).
func interruptsParagraph(block any) bool {
	kind := exportBlockType(block)
	if !exportIsList(kind) || strings.TrimSpace(exportPlainText(get(block, "content"))) == "" {
		return false
	}
	if kind != "numberedListItem" {
		return true
	}
	start, ok := exportPropNumber(block, "start")
	return !ok || start == 1
}

// escapeListHead keeps a list item's text from reading as a nested marker (the task box itself
// stays).
func escapeListHead(head string, hasBox bool) string {
	lines := strings.Split(head, "\n")
	for i, line := range lines {
		if i > 0 || !hasBox {
			lines[i] = escapeLineStart(line)
		}
	}
	return strings.Join(lines, "\n")
}

// joined is joinBlocks of a block's own text and its children's text, with the block's span.
func joined(head string, children func() (string, []Span)) (string, Span) {
	rest, spans := children()
	headLines := exportLineCount(head)
	offset := 0
	if head != "" {
		offset = headLines + 1
	}
	for i := range spans {
		spans[i].shift(offset)
	}
	text := joinBlocks(head, rest)
	lines := exportLineCount(text)
	return text, Span{
		Full:     LineRange{0, lines},
		Head:     LineRange{0, headLines},
		Children: spans,
	}
}

// joinBlocks joins a block's own text and its (unindented) children with a blank line.
func joinBlocks(head, rest string) string {
	switch {
	case head == "":
		return rest
	case rest == "":
		return head
	}
	return head + "\n\n" + rest
}
