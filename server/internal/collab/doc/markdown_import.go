package doc

// Markdown -> BlockNote blocks, for text that exists only as markdown:
// task descriptions written before the rich editor, REST writes that
// send markdown, and GitHub issue bodies.
//
// Paragraphs, headings, emphasis, strike, underline (`<u>`), inline code, links, bullet /
// numbered / check lists (nested, with their start number), quotes (the first paragraph is the
// quote, the rest its children), fenced code, GFM tables, images (an italic-only paragraph right
// after an image is its caption) and rules map to their blocks: what the markdown export writes
// reads back. `@Name` becomes a mention when exactly one member has that display name. `$...$`
// becomes an inline formula, and a paragraph that is only `$$...$$` becomes a Math code block.
// Anything else (HTML) stays as its text. Callers sanitize the result.
//
// ObsidianToBlocks reads Obsidian notes with the same reader: `[[wikilinks]]` and `![[embeds]]`
// (and relative markdown links and images) go through a LinkResolver, `> [!type] Title`
// callouts become `callout` blocks, `==highlight==` a yellow background, `%%comments%%` and
// YAML frontmatter are dropped.

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc/pulldown"
)

// importSource is where the reader saw a block, as a byte range of the input; removed by the
// Yjs round trip (NormalizeBlocks).
const importSource = "__source"

// LinkKind says whether a link or embed is written as a link (`[[x]]`, `[t](x)`) or an embed
// (`![[x]]`, `![t](x)`).
type LinkKind uint8

const (
	LinkKindLink LinkKind = iota
	LinkKindEmbed
)

// LinkTarget is what a link or embed target of an Obsidian note points to in Orbit: a
// LinkTargetPage, LinkTargetImage or LinkTargetFile.
type LinkTarget interface{ isLinkTarget() }

// LinkTargetPage is an imported page: a link to Href. An embedded note is a link too (no
// transclusion).
type LinkTargetPage struct{ Href string }

// LinkTargetImage is an image file: an image block (after the link's text, for a link).
type LinkTargetImage struct{ URL string }

// LinkTargetFile is any other file: a file block named Name (after the link's text, for a
// link).
type LinkTargetFile struct{ URL, Name string }

func (LinkTargetPage) isLinkTarget()  {}
func (LinkTargetImage) isLinkTarget() {}
func (LinkTargetFile) isLinkTarget()  {}

// LinkResolver resolves the local targets of an Obsidian note. target is a wikilink target as
// written (`Note`, `Note#Heading`, `Folder/Note`, `image.png`) or a relative markdown link,
// percent decoded (`Folder/My Note.md`). nil leaves the link as its text.
type LinkResolver interface {
	Resolve(target string, kind LinkKind) LinkTarget
}

// ObsidianLink is one local link or embed target of an Obsidian note.
type ObsidianLink struct {
	Target string
	Kind   LinkKind
}

// MarkdownToBlocks converts markdown into BlockNote blocks; members are the workspace members
// a `@Name` can mention.
func MarkdownToBlocks(markdown string, members []Member) []any {
	blocks, _ := MarkdownToBlocksWithSpans(markdown, members)
	return blocks
}

// MarkdownToBlocksWithSpans is MarkdownToBlocks and the lines each block was read from (one
// Span per block, trailing blank lines left out).
func MarkdownToBlocksWithSpans(markdown string, members []Member) ([]any, []Span) {
	return importRead(markdown, members, nil)
}

// ObsidianToBlocks converts an Obsidian note into BlockNote blocks (see the file comment).
func ObsidianToBlocks(markdown string, resolver LinkResolver) []any {
	blocks, _ := importRead(stripComments(markdown), nil, resolver)
	return blocks
}

// ObsidianLinks lists the local link and embed targets of an Obsidian note, in order, as
// ObsidianToBlocks passes them to its resolver.
func ObsidianLinks(markdown string) []ObsidianLink {
	events, _ := pulldown.Parse(stripComments(markdown), parserOptions(true))
	out := []ObsidianLink{}
	for _, event := range events {
		if event.Kind != pulldown.EventStart {
			continue
		}
		var kind LinkKind
		switch event.Tag.Kind {
		case pulldown.TagLink:
			kind = LinkKindLink
		case pulldown.TagImage:
			kind = LinkKindEmbed
		default:
			continue
		}
		if target, ok := localTarget(event.Tag.DestURL, event.Tag.LinkType); ok {
			out = append(out, ObsidianLink{Target: target, Kind: kind})
		}
	}
	return out
}

func parserOptions(obsidian bool) pulldown.Options {
	options := pulldown.EnableTables | pulldown.EnableStrikethrough | pulldown.EnableTasklists
	if obsidian {
		options |= pulldown.EnableWikilinks | pulldown.EnableYAMLStyleMetadataBlocks
	}
	return options
}

// localTarget is the resolver target of a link: wikilinks as written, relative markdown links
// percent decoded. false for links that leave the vault (a scheme, `/…`, `#…`).
func localTarget(url string, linkType pulldown.LinkType) (string, bool) {
	if linkType == pulldown.LinkWikiLink {
		return url, strings.TrimSpace(url) != ""
	}
	scheme := false
	if name, _, found := strings.Cut(url, ":"); found && name != "" && isASCIIAlpha(name[0]) {
		scheme = true
		for _, c := range name {
			if !(c < utf8.RuneSelf && (isASCIIAlpha(byte(c)) || isASCIIDigit(byte(c)) || c == '+' || c == '-' || c == '.')) {
				scheme = false
				break
			}
		}
	}
	if url == "" || scheme || strings.HasPrefix(url, "/") || strings.HasPrefix(url, "#") {
		return "", false
	}
	return decodeUTF8Lossy(percentDecode(url)), true
}

func isASCIIAlpha(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// percentDecode decodes `%XX` sequences as the old server did; a `%` without two
// hex digits stays.
func percentDecode(text string) string {
	if !strings.Contains(text, "%") {
		return text
	}
	hex := func(c byte) (byte, bool) {
		switch {
		case isASCIIDigit(c):
			return c - '0', true
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			return c | 0x20 - 'a' + 10, true
		}
		return 0, false
	}
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '%' && i+2 < len(text) {
			high, okHigh := hex(text[i+1])
			low, okLow := hex(text[i+2])
			if okHigh && okLow {
				out = append(out, high<<4|low)
				i += 2
				continue
			}
		}
		out = append(out, text[i])
	}
	return string(out)
}

// decodeUTF8Lossy replaces invalid UTF-8: each maximal invalid subpart becomes one
// U+FFFD (Go's strings.ToValidUTF8 would join neighbouring invalid parts into one).
func decodeUTF8Lossy(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	cont := func(i int, low, high byte) bool { return i < len(text) && text[i] >= low && text[i] <= high }
	var out strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if r != utf8.RuneError || size > 1 {
			out.WriteString(text[i : i+size])
			i += size
			continue
		}
		// The invalid part: the longest prefix of a well-formed sequence, at least one byte.
		first := text[i]
		n := 1
		switch {
		case first >= 0xC2 && first <= 0xDF:
		case first >= 0xE0 && first <= 0xEF:
			low, high := byte(0x80), byte(0xBF)
			if first == 0xE0 {
				low = 0xA0
			} else if first == 0xED {
				high = 0x9F
			}
			if cont(i+1, low, high) {
				n = 2
			}
		case first >= 0xF0 && first <= 0xF4:
			low, high := byte(0x80), byte(0xBF)
			if first == 0xF0 {
				low = 0x90
			} else if first == 0xF4 {
				high = 0x8F
			}
			if cont(i+1, low, high) {
				n = 2
				if cont(i+2, 0x80, 0xBF) {
					n = 3
				}
			}
		}
		out.WriteString("�")
		i += n
	}
	return out.String()
}

// wikilinkLabel is how Obsidian shows a wikilink without an alias: `Note#Heading` as
// `Note > Heading`.
func wikilinkLabel(target string) string {
	parts := []string{}
	for _, part := range strings.Split(target, "#") {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " > ")
}

// stripComments removes `%%comments%%` (inline or across lines) outside code.
func stripComments(markdown string) string {
	if !strings.Contains(markdown, "%%") {
		return markdown
	}
	var out strings.Builder
	out.Grow(len(markdown))
	fence := ""
	comment := false
	for _, line := range strings.SplitAfter(markdown, "\n") {
		if line == "" {
			continue
		}
		trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
		if !comment {
			if fence != "" {
				if strings.HasPrefix(trimmed, fence) {
					fence = ""
				}
				out.WriteString(line)
				continue
			}
			if open := fenceOpen(trimmed); open != "" {
				fence = open
				out.WriteString(line)
				continue
			}
		}
		code := false
		rest := line
		for rest != "" {
			if !comment && strings.HasPrefix(rest, "`") {
				code = !code
			}
			if !code && strings.HasPrefix(rest, "%%") {
				comment = !comment
				rest = rest[2:]
				continue
			}
			_, size := utf8.DecodeRuneInString(rest)
			if !comment {
				out.WriteString(rest[:size])
			}
			rest = rest[size:]
		}
	}
	return out.String()
}

func fenceOpen(trimmed string) string {
	for _, open := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, open) {
			return open
		}
	}
	return ""
}

func importRead(markdown string, members []Member, obsidian LinkResolver) ([]any, []Span) {
	events, ranges := pulldown.Parse(markdown, parserOptions(obsidian != nil))
	reader := importReader{events: events, ranges: ranges, members: members, obsidian: obsidian}
	blocks := reader.blocks(nil)
	if len(blocks) == 0 {
		return []any{}, []Span{}
	}
	blocks = attachCaptions(blocks, 0)
	sources := map[string]pulldown.Range{}
	collectSources(blocks, sources)
	// A round trip through a Yjs document fills every prop with the schema default.
	blocks = NormalizeBlocks(blocks)
	lines := newImportLines(markdown)
	return blocks, spansOf(blocks, sources, lines)
}

// importLines are the line starts of the input, to turn byte ranges into line ranges.
type importLines struct {
	text   []string
	starts []int
}

func newImportLines(markdown string) importLines {
	starts := []int{0}
	for at := 0; at < len(markdown); at++ {
		if markdown[at] == '\n' {
			starts = append(starts, at+1)
		}
	}
	return importLines{text: strings.Split(markdown, "\n"), starts: starts}
}

func (l importLines) line(byteAt int) int {
	return max(sort.Search(len(l.starts), func(i int) bool { return l.starts[i] > byteAt })-1, 0)
}

// rangeOf is the lines of bytes, without blank lines at the end.
func (l importLines) rangeOf(bytes pulldown.Range) LineRange {
	if bytes.End <= bytes.Start {
		at := l.line(bytes.Start)
		return LineRange{at, at}
	}
	start := l.line(bytes.Start)
	end := l.line(bytes.End-1) + 1
	for end > start && l.blank(end-1) {
		end--
	}
	return LineRange{start, end}
}

// blank reports whether a line is empty but for quote markers and spaces.
func (l importLines) blank(line int) bool {
	if line < 0 || line >= len(l.text) {
		return true
	}
	return strings.TrimFunc(l.text[line], func(c rune) bool { return c == '>' || unicode.IsSpace(c) }) == ""
}

// collectSources records the byte range each block (by id) was read from.
func collectSources(blocks []any, out map[string]pulldown.Range) {
	stack := append([]any(nil), blocks...)
	for len(stack) > 0 {
		block := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if id, ok := getStr(block, "id"); ok {
			if source, ok := getArray(block, importSource); ok && len(source) == 2 {
				start, _ := asU64(source[0])
				end, _ := asU64(source[1])
				out[id] = pulldown.Range{Start: int(start), End: int(end)}
			}
		}
		if children, ok := getArray(block, "children"); ok {
			stack = append(stack, children...)
		}
	}
}

// spansOf is the spans of blocks (as read back from the Yjs document, at most MaxBlockDepth
// deep).
func spansOf(blocks []any, sources map[string]pulldown.Range, lines importLines) []Span {
	out := make([]Span, 0, len(blocks))
	for _, block := range blocks {
		full := LineRange{}
		if id, ok := getStr(block, "id"); ok {
			if bytes, ok := sources[id]; ok {
				full = lines.rangeOf(bytes)
			}
		}
		childBlocks, _ := getArray(block, "children")
		children := spansOf(childBlocks, sources, lines)
		headEnd := -1
		for _, child := range children {
			if child.Full.Start > full.Start && (headEnd < 0 || child.Full.Start < headEnd) {
				headEnd = child.Full.Start
			}
		}
		if headEnd < 0 {
			headEnd = full.End
		}
		head := LineRange{full.Start, min(headEnd, full.End)}
		for head.End > head.Start && lines.blank(head.End-1) {
			head.End--
		}
		out = append(out, Span{Full: full, Head: head, Children: children})
	}
	return out
}

// attachCaptions makes an italic-only paragraph right after an image the image's caption (as
// exported).
func attachCaptions(blocks []any, depth int) []any {
	if depth > MaxBlockDepth+1 {
		return blocks
	}
	for index := 0; index < len(blocks); index++ {
		block := blocks[index].(map[string]any)
		if children, ok := block["children"].([]any); ok {
			block["children"] = attachCaptions(children, depth+1)
		}
		if index+1 >= len(blocks) || block["type"] != "image" {
			continue
		}
		caption, ok := italicText(blocks[index+1])
		if !ok {
			continue
		}
		next := blocks[index+1].(map[string]any)
		blocks = append(blocks[:index+1], blocks[index+2:]...)
		block["props"].(map[string]any)["caption"] = caption
		nextSource, _ := next[importSource].([]any)
		if source, ok := block[importSource].([]any); ok && len(nextSource) > 1 && len(source) == 2 {
			source[1] = nextSource[1]
		}
	}
	return blocks
}

// italicText is the text of a paragraph whose whole content is italic text (and nothing else).
func italicText(block any) (string, bool) {
	if get(block, "type") != "paragraph" {
		return "", false
	}
	if children, ok := getArray(block, "children"); ok && len(children) > 0 {
		return "", false
	}
	content, ok := getArray(block, "content")
	if !ok {
		return "", false
	}
	var text strings.Builder
	for _, item := range content {
		styles, isObject := getObject(item, "styles")
		if get(item, "type") != "text" || !isObject || len(styles) != 1 || styles["italic"] != true {
			return "", false
		}
		value, ok := getStr(item, "text")
		if !ok {
			return "", false
		}
		text.WriteString(value)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", false
	}
	return text.String(), true
}

// importInlineKind tells inline content while reading: text and links, or a block lifted out
// of the text.
type importInlineKind uint8

const (
	inlineContent importInlineKind = iota
	// inlineBlock is an image (or an Obsidian file) block lifted out of the text.
	inlineBlock
	// inlineAfter is the file block of an Obsidian link to a file, placed after the paragraph.
	inlineAfter
)

type importInline struct {
	kind  importInlineKind
	value map[string]any
}

type importReader struct {
	events []pulldown.Event
	// ranges is the byte range of each event.
	ranges []pulldown.Range
	index  int
	// depth counts the blocks being read around the current one; see flat.
	depth   int
	members []Member
	// obsidian is set for Obsidian notes.
	obsidian LinkResolver
}

// pendingLink is a link being read: href is unset for an unresolved link or a link to a file
// (its text stays), label replaces its text (a wikilink without alias), block is the image or
// file block a link to a file adds after the text.
type pendingLink struct {
	href     string
	hasHref  bool
	label    string
	hasLabel bool
	block    map[string]any
	content  []any
}

func importBlock(kind string, props map[string]any, content, children []any) map[string]any {
	return map[string]any{
		"id":       newBlockID(),
		"type":     kind,
		"props":    props,
		"content":  nonNil(content),
		"children": nonNil(children),
	}
}

func nonNil(items []any) []any {
	if items == nil {
		return []any{}
	}
	return items
}

// importText is a text piece; it copies styles, so pieces never share a styles map.
func importText(value string, styles map[string]any) map[string]any {
	copied := make(map[string]any, len(styles))
	for key, style := range styles {
		copied[key] = style
	}
	return map[string]any{"type": "text", "text": value, "styles": copied}
}

func isPlainText(item any) bool {
	if get(item, "type") != "text" {
		return false
	}
	_, code := lookup(get(item, "styles"), "code")
	return !code
}

func stylesOf(item any) map[string]any {
	styles, _ := getObject(item, "styles")
	return styles
}

// displayFormula is the formula of a paragraph whose only text is `$$...$$` (without the
// dollars).
func displayFormula(run []any) (string, bool) {
	if len(run) != 1 || !isPlainText(run[0]) {
		return "", false
	}
	value, ok := getStr(run[0], "text")
	if !ok {
		return "", false
	}
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "$$") || !strings.HasSuffix(value[2:], "$$") {
		return "", false
	}
	latex := strings.TrimSpace(value[2 : len(value)-2])
	if latex == "" || strings.Contains(latex, "$$") {
		return "", false
	}
	return latex, true
}

// inlineMath splits `$...$` out of plain text. A dollar with a space beside it, or no closer,
// stays text. `\$` is a dollar sign.
func inlineMath(content []any) []any {
	out := make([]any, 0, len(content))
	for _, item := range content {
		value, ok := getStr(item, "text")
		if !ok || !isPlainText(item) {
			out = append(out, item)
			continue
		}
		out = append(out, splitMath(value, stylesOf(item))...)
	}
	return out
}

func splitMath(value string, styles map[string]any) []any {
	chars := []rune(value)
	var out []any
	var plain strings.Builder
	for index := 0; index < len(chars); {
		if chars[index] == '\\' && index+1 < len(chars) && chars[index+1] == '$' {
			plain.WriteRune('$')
			index += 2
			continue
		}
		if chars[index] == '$' {
			if latex, next, ok := readFormula(chars, index); ok {
				if plain.Len() > 0 {
					out = append(out, importText(plain.String(), styles))
					plain.Reset()
				}
				out = append(out, map[string]any{"type": "math", "props": map[string]any{"latex": latex}})
				index = next
				continue
			}
		}
		plain.WriteRune(chars[index])
		index++
	}
	if plain.Len() > 0 {
		out = append(out, importText(plain.String(), styles))
	}
	return out
}

// readFormula is the formula that starts at start (`$`), and the index after its closing `$`.
func readFormula(chars []rune, start int) (string, int, bool) {
	index := start + 1
	if index >= len(chars) || unicode.IsSpace(chars[index]) {
		return "", 0, false
	}
	var latex []rune
	for index < len(chars) {
		if chars[index] == '\n' {
			return "", 0, false
		}
		if chars[index] == '\\' && index+1 < len(chars) && chars[index+1] == '$' {
			latex = append(latex, '$')
			index += 2
			continue
		}
		if chars[index] == '$' {
			if len(latex) == 0 || unicode.IsSpace(latex[len(latex)-1]) {
				return "", 0, false
			}
			return string(latex), index + 1, true
		}
		latex = append(latex, chars[index])
		index++
	}
	return "", 0, false
}

// sameEnd reports whether event ends a tag of kind end.
func sameEnd(event pulldown.Event, end *pulldown.TagKind) bool {
	return event.Kind == pulldown.EventEnd && end != nil && event.Tag.Kind == *end
}

func (r *importReader) next() (pulldown.Event, bool) {
	if r.index >= len(r.events) {
		r.index++
		return pulldown.Event{}, false
	}
	event := r.events[r.index]
	r.index++
	return event, true
}

func (r *importReader) peek() (pulldown.Event, bool) {
	if r.index >= len(r.events) {
		return pulldown.Event{}, false
	}
	return r.events[r.index], true
}

// blocks reads blocks until the end of a tag of kind end (or the end of the input).
func (r *importReader) blocks(end *pulldown.TagKind) []any {
	out := []any{}
	for {
		event, ok := r.next()
		if !ok {
			break
		}
		switch event.Kind {
		case pulldown.EventEnd:
			if sameEnd(event, end) {
				return out
			}
		case pulldown.EventStart:
			out = r.block(event.Tag, out)
		case pulldown.EventRule:
			divider := importBlock("divider", map[string]any{}, nil, nil)
			divider[importSource] = r.source()
			out = append(out, divider)
		case pulldown.EventText, pulldown.EventHTML, pulldown.EventInlineHTML:
			first := len(out)
			out = pushParagraph(out, strings.TrimRight(event.Text, "\n"))
			for _, paragraph := range out[first:] {
				paragraph.(map[string]any)[importSource] = r.source()
			}
		}
	}
	return out
}

// source is the byte range of the event just read.
func (r *importReader) source() []any {
	at := pulldown.Range{}
	if r.index >= 1 && r.index-1 < len(r.ranges) {
		at = r.ranges[r.index-1]
	}
	return []any{Int(int64(at.Start)), Int(int64(at.End))}
}

func (r *importReader) block(tag pulldown.Tag, out []any) []any {
	source := r.source()
	first := len(out)
	if r.depth >= MaxBlockDepth {
		out = r.flat(out)
	} else {
		r.depth++
		out = r.readBlock(tag, out)
		r.depth--
	}
	for _, block := range out[first:] {
		block := block.(map[string]any)
		if _, ok := block[importSource]; !ok {
			block[importSource] = cloneSource(source)
		}
	}
	return out
}

func cloneSource(source []any) []any { return append([]any(nil), source...) }

// flat reads a block nested deeper than MaxBlockDepth (markdown has no nesting limit) without
// recursion: its text becomes plain paragraphs at this depth.
func (r *importReader) flat(out []any) []any {
	inline := func(kind pulldown.TagKind) bool {
		switch kind {
		case pulldown.TagEmphasis, pulldown.TagStrong, pulldown.TagStrikethrough, pulldown.TagLink, pulldown.TagImage:
			return true
		}
		return false
	}
	open := 1
	var paragraph strings.Builder
	for {
		event, ok := r.next()
		if !ok {
			break
		}
		switch event.Kind {
		case pulldown.EventStart:
			open++
		case pulldown.EventEnd:
			open--
		case pulldown.EventText, pulldown.EventCode, pulldown.EventHTML, pulldown.EventInlineHTML:
			paragraph.WriteString(event.Text)
			continue
		case pulldown.EventSoftBreak, pulldown.EventHardBreak:
			paragraph.WriteByte('\n')
			continue
		default:
			continue
		}
		if !inline(event.Tag.Kind) {
			out = pushParagraph(out, strings.TrimRight(paragraph.String(), "\n"))
			paragraph.Reset()
		}
		if open == 0 {
			break
		}
	}
	return pushParagraph(out, strings.TrimRight(paragraph.String(), "\n"))
}

func tagKind(kind pulldown.TagKind) *pulldown.TagKind { return &kind }

func (r *importReader) readBlock(tag pulldown.Tag, out []any) []any {
	switch tag.Kind {
	case pulldown.TagParagraph:
		inline := r.inline(pulldown.TagParagraph)
		return r.pushInline("paragraph", map[string]any{}, inline, out)
	case pulldown.TagHeading:
		inline := r.inline(pulldown.TagHeading)
		return r.pushInline("heading", map[string]any{"level": Int(int64(tag.Level))}, inline, out)
	case pulldown.TagBlockQuote:
		// As exported: the first paragraph is the quote's text, the rest its children.
		inner := r.blocks(tagKind(pulldown.TagBlockQuote))
		if r.obsidian != nil {
			if callout, ok := importCallout(inner); ok {
				return append(out, callout)
			}
		}
		content := []any{}
		if len(inner) > 0 && get(inner[0], "type") == "paragraph" {
			content = importContentOf(inner[0])
			inner = inner[1:]
		}
		return append(out, importBlock("quote", map[string]any{}, content, inner))
	case pulldown.TagCodeBlock:
		language := ""
		if tag.Fenced {
			if words := strings.Fields(tag.Info); len(words) > 0 {
				language = words[0]
			}
		}
		var code strings.Builder
		for {
			event, ok := r.next()
			if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagCodeBlock) {
				break
			}
			if event.Kind == pulldown.EventText {
				code.WriteString(event.Text)
			}
		}
		text := strings.TrimSuffix(code.String(), "\n")
		content := []any{}
		if text != "" {
			content = []any{importText(text, nil)}
		}
		return append(out, importBlock("codeBlock", map[string]any{"language": language}, content, nil))
	case pulldown.TagList:
		kind := "bulletListItem"
		if tag.Ordered {
			kind = "numberedListItem"
		}
		first := true
		for {
			event, ok := r.next()
			if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagList) {
				break
			}
			if event.Kind != pulldown.EventStart || event.Tag.Kind != pulldown.TagItem {
				continue
			}
			item := r.item(kind)
			// A list that does not start at 1 keeps its number on its first item.
			if tag.Ordered && tag.Start != 1 && first && item["type"] == "numberedListItem" {
				item["props"].(map[string]any)["start"] = Int(int64(tag.Start))
			}
			first = false
			out = append(out, item)
		}
		return out
	case pulldown.TagTable:
		return append(out, r.table())
	case pulldown.TagMetadataBlock:
		// YAML frontmatter (only parsed for Obsidian notes) is not page content.
		for {
			event, ok := r.next()
			if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagMetadataBlock) {
				break
			}
		}
		return out
	case pulldown.TagHTMLBlock:
		var html strings.Builder
		for {
			event, ok := r.next()
			if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagHTMLBlock) {
				break
			}
			if event.Kind == pulldown.EventHTML || event.Kind == pulldown.EventText {
				html.WriteString(event.Text)
			}
		}
		return pushParagraph(out, strings.TrimRight(html.String(), "\n"))
	default:
		// Unsupported containers: keep their blocks.
		return append(out, r.blocks(tagKind(tag.Kind))...)
	}
}

// item reads one list item: its first text is the item's content, nested blocks are its
// children.
func (r *importReader) item(kind string) map[string]any {
	source := r.source()
	checked, hasChecked := false, false
	var inline []importInline
	children := []any{}
	hasContent := false
	for {
		event, ok := r.peek()
		if !ok {
			break
		}
		if event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagItem {
			r.index++
			break
		}
		switch {
		case event.Kind == pulldown.EventTaskListMarker:
			r.index++
			checked, hasChecked = event.Checked, true
		case event.Kind == pulldown.EventStart && event.Tag.Kind == pulldown.TagParagraph && !hasContent && len(children) == 0:
			r.index++
			// In a loose list the task box is inside the item's paragraph.
			if marker, ok := r.peek(); ok && marker.Kind == pulldown.EventTaskListMarker {
				checked, hasChecked = marker.Checked, true
				r.index++
			}
			inline = r.inline(pulldown.TagParagraph)
			hasContent = true
		case event.Kind == pulldown.EventStart && isBlockTag(event.Tag.Kind):
			r.index++
			children = r.block(event.Tag, children)
		case !hasContent && len(children) == 0:
			// inline stops before the item's nested blocks or its end.
			inline = r.inline(pulldown.TagItem)
			hasContent = true
		default:
			r.index++
		}
	}
	content, images := r.splitImages(inline)
	children = append(images, children...)
	var item map[string]any
	if hasChecked {
		item = importBlock("checkListItem", map[string]any{"checked": checked}, content, children)
	} else {
		item = importBlock(kind, map[string]any{}, content, children)
	}
	item[importSource] = source
	return item
}

func (r *importReader) table() map[string]any {
	rows := []any{}
	cells := []any{}
	for {
		event, ok := r.next()
		if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagTable) {
			break
		}
		switch {
		case event.Kind == pulldown.EventStart && event.Tag.Kind == pulldown.TagTableCell:
			inline := r.inline(pulldown.TagTableCell)
			content, _ := r.splitImages(inline)
			cells = append(cells, map[string]any{"type": "tableCell", "props": map[string]any{}, "content": content})
		case event.Kind == pulldown.EventEnd && (event.Tag.Kind == pulldown.TagTableHead || event.Tag.Kind == pulldown.TagTableRow):
			rows = append(rows, map[string]any{"cells": cells})
			cells = []any{}
		}
	}
	columns := 0
	for _, row := range rows {
		if rowCells, ok := getArray(row, "cells"); ok {
			columns = max(columns, len(rowCells))
		}
	}
	content := map[string]any{
		"type":         "tableContent",
		"columnWidths": make([]any, columns),
		"headerRows":   Int(1),
		"rows":         rows,
	}
	return map[string]any{
		"id":       newBlockID(),
		"type":     "table",
		"props":    map[string]any{},
		"content":  content,
		"children": []any{},
	}
}

// inline reads inline content until the end of a tag of kind end; for a list item it also
// stops before a nested block.
func (r *importReader) inline(end pulldown.TagKind) []importInline {
	var out []importInline
	styles := map[string]any{}
	var link *pendingLink
	for {
		event, ok := r.peek()
		if !ok {
			break
		}
		if end == pulldown.TagItem && event.Kind == pulldown.EventStart && isBlockTag(event.Tag.Kind) {
			break
		}
		r.index++
		var piece map[string]any
		switch event.Kind {
		case pulldown.EventEnd:
			if event.Tag.Kind == end {
				if end == pulldown.TagItem {
					r.index--
				}
				return out
			}
			switch event.Tag.Kind {
			case pulldown.TagEmphasis:
				delete(styles, "italic")
			case pulldown.TagStrong:
				delete(styles, "bold")
			case pulldown.TagStrikethrough:
				delete(styles, "strike")
			case pulldown.TagLink:
				if link != nil {
					pending := link
					link = nil
					content := pending.content
					if pending.hasLabel {
						content = []any{importText(pending.label, styles)}
					}
					if pending.hasHref {
						out = append(out, importInline{inlineContent, map[string]any{
							"type": "link", "href": pending.href, "content": importMerge(content),
						}})
					} else {
						for _, item := range content {
							out = append(out, importInline{inlineContent, item.(map[string]any)})
						}
					}
					if pending.block != nil {
						out = append(out, importInline{inlineAfter, pending.block})
					}
				}
			}
		case pulldown.EventInlineHTML:
			switch asciiLower(strings.TrimSpace(event.Text)) {
			// What the exporter writes for underline and for line breaks in table cells.
			case "<u>":
				styles["underline"] = true
			case "</u>":
				delete(styles, "underline")
			case "<br>", "<br/>", "<br />":
				piece = importText("\n", styles)
			default:
				piece = importText(event.Text, styles)
			}
		case pulldown.EventText, pulldown.EventHTML:
			piece = importText(event.Text, styles)
		case pulldown.EventCode:
			piece = importText(event.Text, styles)
			piece["styles"].(map[string]any)["code"] = true
		case pulldown.EventSoftBreak, pulldown.EventHardBreak:
			piece = importText("\n", styles)
		case pulldown.EventStart:
			switch event.Tag.Kind {
			case pulldown.TagEmphasis:
				styles["italic"] = true
			case pulldown.TagStrong:
				styles["bold"] = true
			case pulldown.TagStrikethrough:
				styles["strike"] = true
			case pulldown.TagLink:
				pending := r.pendingLink(event.Tag.DestURL, event.Tag)
				link = &pending
			case pulldown.TagImage:
				alt := r.imageAlt()
				if _, local := localTarget(event.Tag.DestURL, event.Tag.LinkType); r.obsidian != nil && local {
					out = append(out, r.embed(event.Tag.DestURL, event.Tag, alt, styles))
				} else {
					out = append(out, importInline{inlineBlock, importImage(event.Tag.DestURL, alt)})
				}
			}
		}
		if piece != nil {
			if link != nil {
				link.content = append(link.content, piece)
			} else {
				out = append(out, importInline{inlineContent, piece})
			}
		}
	}
	return out
}

// imageAlt reads an image's text up to its end.
func (r *importReader) imageAlt() string {
	var alt strings.Builder
	for {
		event, ok := r.next()
		if !ok || (event.Kind == pulldown.EventEnd && event.Tag.Kind == pulldown.TagImage) {
			break
		}
		if event.Kind == pulldown.EventText || event.Kind == pulldown.EventCode {
			alt.WriteString(event.Text)
		}
	}
	return alt.String()
}

func asciiLower(text string) string {
	out := []byte(text)
	for i, c := range out {
		if c >= 'A' && c <= 'Z' {
			out[i] = c + ('a' - 'A')
		}
	}
	return string(out)
}

// pendingLink is a link as written, or for an Obsidian note with its local target resolved.
func (r *importReader) pendingLink(url string, tag pulldown.Tag) pendingLink {
	target, local := "", false
	if r.obsidian != nil {
		target, local = localTarget(url, tag.LinkType)
	}
	if !local {
		return pendingLink{href: url, hasHref: true}
	}
	link := pendingLink{}
	switch resolved := r.obsidian.Resolve(target, LinkKindLink).(type) {
	case LinkTargetPage:
		link.href, link.hasHref = resolved.Href, true
	case LinkTargetImage:
		link.block = importImage(resolved.URL, fileName(target))
	case LinkTargetFile:
		link.block = importFile(resolved.URL, resolved.Name)
	}
	if tag.LinkType == pulldown.LinkWikiLink && !tag.HasPothole {
		link.label, link.hasLabel = wikilinkLabel(target), true
	}
	return link
}

// embed is an Obsidian embed (`![[x]]`, `![alt](x)`): an image or file block for a file, a link
// for a note, its text when it does not resolve.
func (r *importReader) embed(url string, tag pulldown.Tag, alt string, styles map[string]any) importInline {
	wiki := tag.LinkType == pulldown.LinkWikiLink
	target, _ := localTarget(url, tag.LinkType)
	name := fileName(target)
	switch resolved := r.obsidian.Resolve(target, LinkKindEmbed).(type) {
	case LinkTargetImage:
		if !wiki && alt != "" {
			name = alt
		}
		return importInline{inlineBlock, importImage(resolved.URL, name)}
	case LinkTargetFile:
		return importInline{inlineBlock, importFile(resolved.URL, resolved.Name)}
	case LinkTargetPage:
		return importInline{inlineContent, map[string]any{
			"type": "link", "href": resolved.Href,
			"content": []any{importText(wikilinkLabel(target), styles)},
		}}
	}
	if wiki {
		return importInline{inlineContent, importText(wikilinkLabel(target), styles)}
	}
	if alt == "" {
		return importInline{inlineContent, importText(name, styles)}
	}
	return importInline{inlineContent, importText(alt, styles)}
}

// splitImages splits inline content into the block's content and the image blocks found
// inside it.
func (r *importReader) splitImages(inline []importInline) ([]any, []any) {
	content := []any{}
	images := []any{}
	for _, piece := range inline {
		if piece.kind == inlineContent {
			content = append(content, piece.value)
		} else {
			images = append(images, piece.value)
		}
	}
	return r.finish(content), images
}

// finish joins text, finds mentions, and for Obsidian notes `==highlights==`.
func (r *importReader) finish(content []any) []any {
	content = inlineMath(r.mentions(importMerge(content)))
	if r.obsidian != nil {
		return highlights(content)
	}
	return content
}

// pushInline pushes a paragraph or heading; images inside it become image blocks around it, in
// order.
func (r *importReader) pushInline(kind string, props map[string]any, inline []importInline, out []any) []any {
	var run []any
	flush := func() {
		if kind == "paragraph" {
			if latex, ok := displayFormula(run); ok {
				out = append(out, importBlock("codeBlock", map[string]any{"language": "latex"},
					[]any{importText(latex, nil)}, nil))
				run = nil
				return
			}
		}
		content := r.finish(run)
		run = nil
		if len(content) > 0 {
			out = append(out, importBlock(kind, Clone(props).(map[string]any), content, nil))
		}
	}
	var after []any
	for _, piece := range inline {
		switch piece.kind {
		case inlineContent:
			run = append(run, piece.value)
		case inlineBlock:
			flush()
			out = append(out, piece.value)
		case inlineAfter:
			after = append(after, piece.value)
		}
	}
	flush()
	return append(out, after...)
}

// mentions turns `@Name` in plain text into a mention when exactly one member has that name.
func (r *importReader) mentions(content []any) []any {
	if len(r.members) == 0 {
		return content
	}
	out := make([]any, 0, len(content))
	for _, item := range content {
		value, ok := getStr(item, "text")
		if !ok || !isPlainText(item) {
			out = append(out, item)
			continue
		}
		styles := stylesOf(item)
		rest := value
		var before strings.Builder
		for {
			at := strings.IndexByte(rest, '@')
			if at < 0 {
				break
			}
			last, _ := utf8.DecodeLastRuneInString(rest[:at])
			if at == 0 {
				last, _ = utf8.DecodeLastRuneInString(before.String())
			}
			boundary := (at == 0 && before.Len() == 0) || !mdIsAlphanumeric(last)
			after := rest[at+1:]
			member, found := r.member(after)
			if found && boundary {
				before.WriteString(rest[:at])
				if before.Len() > 0 {
					out = append(out, importText(before.String(), styles))
				}
				before.Reset()
				out = append(out, map[string]any{
					"type":  "mention",
					"props": map[string]any{"userId": member.ID, "name": member.Name},
				})
				rest = after[len(member.Name):]
				continue
			}
			before.WriteString(rest[:at+1])
			rest = after
		}
		before.WriteString(rest)
		if before.Len() > 0 {
			out = append(out, importText(before.String(), styles))
		}
	}
	return out
}

// member is the member whose name starts text (longest name first), unless two members share
// it.
func (r *importReader) member(text string) (Member, bool) {
	fits := func(name string) bool {
		if name == "" || !strings.HasPrefix(text, name) {
			return false
		}
		next, size := utf8.DecodeRuneInString(text[len(name):])
		return size == 0 || !mdIsAlphanumeric(next)
	}
	longest := -1
	for _, member := range r.members {
		if fits(member.Name) {
			longest = max(longest, len(member.Name))
		}
	}
	if longest < 0 {
		return Member{}, false
	}
	var found []Member
	for _, member := range r.members {
		if len(member.Name) == longest && fits(member.Name) {
			found = append(found, member)
		}
	}
	if len(found) != 1 {
		return Member{}, false
	}
	return found[0], true
}

func isBlockTag(kind pulldown.TagKind) bool {
	switch kind {
	case pulldown.TagParagraph, pulldown.TagHeading, pulldown.TagBlockQuote, pulldown.TagCodeBlock,
		pulldown.TagList, pulldown.TagTable, pulldown.TagHTMLBlock:
		return true
	}
	return false
}

// importImage is an image; its alt text is its name (a caption is the paragraph after it, see
// attachCaptions).
func importImage(url, alt string) map[string]any {
	return importBlock("image", map[string]any{"url": url, "name": alt}, nil, nil)
}

// highlights turns `==text==` in plain text into a yellow background, across style runs of the
// same block. An unpaired `==` stays as text.
func highlights(content []any) []any {
	markers := 0
	for _, item := range content {
		if value, ok := getStr(item, "text"); ok && isPlainText(item) {
			markers += strings.Count(value, "==")
		}
	}
	toggles := markers - markers%2
	on := false
	out := make([]any, 0, len(content))
	for _, item := range content {
		object := item.(map[string]any)
		if object["type"] == "link" {
			inner, _ := object["content"].([]any)
			object["content"] = highlights(append([]any(nil), inner...))
		}
		value, isText := object["text"].(string)
		if !isText || !isPlainText(object) || toggles == 0 {
			if on && object["type"] == "text" {
				styles, ok := object["styles"].(map[string]any)
				if !ok {
					styles = map[string]any{}
				}
				styles = Clone(styles).(map[string]any)
				styles["backgroundColor"] = "yellow"
				object["styles"] = styles
			}
			out = append(out, object)
			continue
		}
		styles := stylesOf(object)
		for index, piece := range strings.Split(value, "==") {
			if index > 0 {
				if toggles > 0 {
					toggles--
					on = !on
				} else {
					piece = "==" + piece
				}
			}
			if piece == "" {
				continue
			}
			text := importText(piece, styles)
			if on {
				text["styles"].(map[string]any)["backgroundColor"] = "yellow"
			}
			out = append(out, text)
		}
	}
	return importMerge(out)
}

// calloutStyle is the (emoji, background color) of an Obsidian callout type and its aliases.
func calloutStyle(kind string) (string, string) {
	switch kind {
	case "note":
		return "✏️", "blue"
	case "abstract", "summary", "tldr":
		return "📋", "blue"
	case "info":
		return "ℹ️", "blue"
	case "todo":
		return "☑️", "blue"
	case "tip", "hint", "important":
		return "🔥", "green"
	case "success", "check", "done":
		return "✅", "green"
	case "question", "help", "faq":
		return "❓", "yellow"
	case "warning", "caution", "attention":
		return "⚠️", "orange"
	case "failure", "fail", "missing":
		return "❌", "red"
	case "danger", "error":
		return "⚡", "red"
	case "bug":
		return "🐞", "red"
	case "example":
		return "📝", "purple"
	case "quote", "cite":
		return "💬", "gray"
	}
	return "💡", "gray"
}

// importCallout reads an Obsidian callout (`> [!type]± Title` on the quote's first line) from
// the quote's blocks: the title (or the type's name) is the callout's text, the rest its
// children.
func importCallout(inner []any) (map[string]any, bool) {
	if len(inner) == 0 || get(inner[0], "type") != "paragraph" {
		return nil, false
	}
	content := importContentOf(inner[0])
	if len(content) == 0 {
		return nil, false
	}
	head, ok := getStr(content[0], "text")
	if !ok {
		return nil, false
	}
	marker, ok := strings.CutPrefix(head, "[!")
	if !ok {
		return nil, false
	}
	close := strings.IndexByte(marker, ']')
	if close < 0 {
		return nil, false
	}
	kind := rustToLower(strings.TrimSpace(marker[:close]))
	if kind == "" {
		return nil, false
	}
	for _, c := range kind {
		if !mdIsAlphanumeric(c) && c != '-' && c != '_' {
			return nil, false
		}
	}
	after := strings.TrimLeft(strings.TrimLeft(marker[close+1:], "-+"), " ")
	content[0].(map[string]any)["text"] = after
	// The title runs to the first line break; the rest of the paragraph is the body.
	var title, body []any
	inBody := false
	for _, item := range content {
		if inBody {
			body = append(body, item)
			continue
		}
		value, isText := getStr(item, "text")
		before, rest, split := strings.Cut(value, "\n")
		if isText && split && get(item, "type") == "text" {
			head := Clone(item).(map[string]any)
			head["text"] = before
			title = append(title, head)
			tail := Clone(item).(map[string]any)
			tail["text"] = rest
			body = append(body, tail)
			inBody = true
			continue
		}
		title = append(title, item)
	}
	keep := func(items []any) []any {
		kept := []any{}
		for _, item := range items {
			if get(item, "type") != "text" {
				kept = append(kept, item)
			} else if text, ok := getStr(item, "text"); ok && text != "" {
				kept = append(kept, item)
			}
		}
		return kept
	}
	title, body = keep(title), keep(body)
	blankTitle := true
	for _, item := range title {
		text, ok := getStr(item, "text")
		if !ok || strings.TrimSpace(text) != "" {
			blankTitle = false
			break
		}
	}
	if blankTitle {
		name := []rune(kind)
		if len(name) > 0 && name[0] >= 'a' && name[0] <= 'z' {
			name[0] -= 'a' - 'A'
		}
		title = []any{importText(string(name), nil)}
	}
	for _, item := range title {
		object := item.(map[string]any)
		if object["type"] == "text" {
			styles, ok := object["styles"].(map[string]any)
			if !ok {
				styles = map[string]any{}
			}
			styles = Clone(styles).(map[string]any)
			styles["bold"] = true
			object["styles"] = styles
		}
	}
	first := inner[0].(map[string]any)
	children := []any{}
	if len(body) > 0 {
		paragraph := importBlock("paragraph", map[string]any{}, importMerge(body), nil)
		paragraph[importSource] = first[importSource]
		children = append(children, paragraph)
	}
	children = append(children, inner[1:]...)
	emoji, color := calloutStyle(kind)
	callout := importBlock("callout", map[string]any{"emoji": emoji, "backgroundColor": color}, importMerge(title), children)
	return callout, true
}

// rustToLower is Go's ToLower but for a final sigma, which
// it writes as ς at the end of a word.
func rustToLower(text string) string {
	lower := strings.ToLower(text)
	if !strings.ContainsRune(text, 'Σ') {
		return lower
	}
	source := []rune(text)
	out := []rune(lower)
	if len(source) != len(out) {
		return lower
	}
	for i, c := range source {
		if c != 'Σ' {
			continue
		}
		cased := func(r rune) bool { return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r) }
		ignorable := func(r rune) bool { return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk) }
		before := false
		for j := i - 1; j >= 0; j-- {
			if ignorable(source[j]) {
				continue
			}
			before = cased(source[j])
			break
		}
		after := false
		for j := i + 1; j < len(source); j++ {
			if ignorable(source[j]) {
				continue
			}
			after = cased(source[j])
			break
		}
		if before && !after {
			out[i] = 'ς'
		}
	}
	return string(out)
}

// importFile is a file (any type but an image) attached to the page.
func importFile(url, name string) map[string]any {
	return importBlock("file", map[string]any{"url": url, "name": name}, nil, nil)
}

// fileName is the file name of a link target, without folders and `#heading`.
func fileName(target string) string {
	path, _, _ := strings.Cut(target, "#")
	return path[strings.LastIndexByte(path, '/')+1:]
}

// importContentOf is a copy of a block's inline content.
func importContentOf(block any) []any {
	content, ok := getArray(block, "content")
	if !ok {
		return []any{}
	}
	return Clone(content).([]any)
}

func pushParagraph(out []any, value string) []any {
	if strings.TrimSpace(value) == "" {
		return out
	}
	return append(out, importBlock("paragraph", map[string]any{}, []any{importText(value, nil)}, nil))
}

// importMerge joins neighbouring text pieces with the same styles.
func importMerge(content []any) []any {
	out := make([]any, 0, len(content))
	for _, item := range content {
		if len(out) > 0 {
			last := out[len(out)-1].(map[string]any)
			if last["type"] == "text" && get(item, "type") == "text" && Equal(last["styles"], get(item, "styles")) {
				joined, _ := last["text"].(string)
				more, _ := getStr(item, "text")
				merged := make(map[string]any, len(last))
				for key, value := range last {
					merged[key] = value
				}
				merged["text"] = joined + more
				out[len(out)-1] = merged
				continue
			}
		}
		out = append(out, item)
	}
	return out
}
