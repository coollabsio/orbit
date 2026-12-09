package doc

// The editor's content policy on the server (it mirrors
// apps/web/src/features/docs/editor/content.ts): only block types of the editor schema,
// links to http(s), mailto and `/docs/<page id>`, and image/file URLs that are page files or
// absolute http(s) URLs. Applied to JSON before it becomes a collaborative document, and to the
// document itself (a member can send raw Yjs updates).
// Mentions keep only `userId` (a UUID, lowercased) and `name` (a string of at most
// MentionNameMaxChars characters); a mention without a valid `userId` becomes its `@name` text.
// Inline math keeps only `latex` (a string of at most MathLatexMaxChars characters).

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	ygo "github.com/Deln0r/ygo"
)

const (
	// MentionNameMaxChars: a mention's stored name is a display snapshot; longer names are cut.
	MentionNameMaxChars = 100
	// MathLatexMaxChars: a formula source is display text; longer sources are cut.
	MathLatexMaxChars = 2000

	mentionTag = "mention"
	mathTag    = "math"
)

// isFileBlock: blocks whose `props.url` is a page file or an external URL.
func isFileBlock(blockType string) bool { return blockType == "image" || blockType == "file" }

// isURLNoise: characters browsers strip from URLs before they parse the scheme.
func isURLNoise(c rune) bool {
	switch {
	case c <= 0x20, c >= 0x7f && c <= 0x9f, c == 0xa0, c == 0x1680, c == 0x180e,
		c >= 0x2000 && c <= 0x2029, c == 0x205f, c == 0x3000, c == 0xfeff:
		return true
	}
	return false
}

func stripNoise(value string) string {
	var out strings.Builder
	for _, c := range value {
		if !isURLNoise(c) {
			out.WriteRune(c)
		}
	}
	return out.String()
}

// IsUUID reports a UUID in the canonical dashed form (any hex case unless lowercaseOnly).
func IsUUID(value string, lowercaseOnly bool) bool {
	if len(value) != 36 {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		switch i {
		case 8, 13, 18, 23:
			if b != '-' {
				return false
			}
		default:
			if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || !lowercaseOnly && b >= 'A' && b <= 'F') {
				return false
			}
		}
	}
	return true
}

// hasPrefixFoldASCII is a prefix check with ASCII case folding only.
func hasPrefixFoldASCII(value, prefix string) bool {
	if len(value) < len(prefix) {
		return false
	}
	for i := 0; i < len(prefix); i++ {
		a, b := value[i], prefix[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

func hasSafeScheme(value string) bool {
	return hasPrefixFoldASCII(value, "http://") || hasPrefixFoldASCII(value, "https://") ||
		hasPrefixFoldASCII(value, "mailto:")
}

// isInternalPageLink: `/docs/<uuid>` exactly (any hex case), what the Notion import writes for
// links between pages.
func isInternalPageLink(value string) bool {
	id, ok := strings.CutPrefix(value, "/docs/")
	return ok && IsUUID(id, false)
}

// hasAnyScheme: `^[a-z][a-z0-9+.-]*:` (case-insensitive).
func hasAnyScheme(value string) bool {
	if value == "" || !isASCIIAlpha(value[0]) {
		return false
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		if c == ':' {
			return true
		}
		if !(isASCIIAlpha(c) || isASCIIDigit(c) || c == '+' || c == '.' || c == '-') {
			return false
		}
	}
	return false
}

// isDottedHostWithPort: `^[^:/]*\.[^:/]*:\d+(?:[/?#]|$)`, a dotted host with a port
// ("example.com:8080/x").
func isDottedHostWithPort(value string) bool {
	host, rest, ok := strings.Cut(value, ":")
	if !ok || strings.Contains(host, "/") || !strings.Contains(host, ".") {
		return false
	}
	digits := 0
	for digits < len(rest) && isASCIIDigit(rest[digits]) {
		digits++
	}
	if digits == 0 {
		return false
	}
	return digits == len(rest) || strings.IndexByte("/?#", rest[digits]) >= 0
}

// NormalizeLinkHref normalizes a link href: keeps http(s)/mailto and `/docs/<uuid>`, upgrades
// bare hosts ("example.com/x") to https, and returns false for everything else.
func NormalizeLinkHref(href string) (string, bool) {
	cleaned := stripNoise(href)
	if cleaned == "" {
		return "", false
	}
	if hasSafeScheme(cleaned) {
		return cleaned, true
	}
	if cleaned == href && isInternalPageLink(cleaned) {
		return cleaned, true
	}
	if hasAnyScheme(cleaned) && !isDottedHostWithPort(cleaned) {
		return "", false
	}
	if strings.IndexByte("/?#.\\", cleaned[0]) >= 0 {
		return "", false
	}
	host := cleaned
	if end := strings.IndexAny(cleaned, "/?#"); end >= 0 {
		host = cleaned[:end]
	}
	if !strings.Contains(host, ".") {
		return "", false
	}
	return "https://" + cleaned, true
}

// isPageFilePath: `/api/v1/workspaces/<uuid>/pages/<uuid>/files/<uuid>` (lowercase ids, what the
// server hands out).
func isPageFilePath(url string) bool {
	rest, ok := strings.CutPrefix(url, "/api/v1/workspaces/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 5 && parts[1] == "pages" && parts[3] == "files" &&
		IsUUID(parts[0], true) && IsUUID(parts[2], true) && IsUUID(parts[4], true)
}

// isTaskAttachmentPath: `/api/v1/workspaces/<workspace>/tasks/<task>/attachments/<uuid>/download`
// of a task in the policy's workspace (text copied between tasks keeps its files; every member
// may download them). policy.WorkspaceID is the canonical (lowercase) id.
func isTaskAttachmentPath(url string, policy *LinkPolicy) bool {
	rest, ok := strings.CutPrefix(url, "/api/v1/workspaces/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 6 && parts[1] == "tasks" && parts[3] == "attachments" && parts[5] == "download" &&
		parts[0] == policy.WorkspaceID && IsUUID(parts[2], true) && IsUUID(parts[4], true)
}

// IsSafeFileURL is the image/file URL policy: empty (waiting for an upload), a page file, or an
// absolute http(s) URL.
func IsSafeFileURL(url string) bool { return isSafeFileURLIn(url, nil) }

// isSafeFileURLIn is IsSafeFileURL for one document: a task accepts its own attachments instead
// of page files.
func isSafeFileURLIn(url string, policy *LinkPolicy) bool {
	var ownFile bool
	if policy != nil && policy.Kind == DocKindTask {
		ownFile = isTaskAttachmentPath(url, policy)
	} else {
		ownFile = isPageFilePath(url)
	}
	if url == "" || ownFile {
		return true
	}
	var afterScheme string
	switch {
	case hasPrefixFoldASCII(url, "http://"):
		afterScheme = url[7:]
	case hasPrefixFoldASCII(url, "https://"):
		afterScheme = url[8:]
	default:
		return false
	}
	return stripNoise(url) == url && afterScheme != "" && afterScheme[0] != '/' && afterScheme[0] != '\\'
}

// SanitizeBlocks drops blocks of unknown types, unwraps unsafe links and blanks unsafe file URLs,
// like the editor's `toEditorContent`.
func SanitizeBlocks(blocks []any) []any { return sanitizeBlocksIn(blocks, nil) }

// SanitizeBlocksFor is SanitizeBlocks under one document's policy.
func SanitizeBlocksFor(blocks []any, policy LinkPolicy) []any {
	return sanitizeBlocksIn(blocks, &policy)
}

func sanitizeBlocksIn(blocks []any, policy *LinkPolicy) []any {
	task := policy != nil && policy.Kind == DocKindTask
	known := keepKnownBlocks(blocks, task)
	out := sanitizeMath(sanitizeMentions(sanitizeLinks(known))).([]any)
	for i, block := range out {
		out[i] = sanitizeFileBlock(block, policy)
	}
	return out
}

// sanitizeTruncate keeps the first max characters (Unicode scalar values) of s.
func sanitizeTruncate(s string, max int) string {
	count := 0
	for i := range s {
		if count == max {
			return s[:i]
		}
		count++
	}
	return s
}

// sanitizeInline rewrites every object of type kind found in an array, anywhere in value
// (objects and arrays are rebuilt; other values are shared). rewrite returns the items that
// replace the object.
func sanitizeInline(value any, kind string, rewrite func(item map[string]any) []any) any {
	switch v := value.(type) {
	case []any:
		out := make([]any, 0, len(v))
		for _, item := range v {
			if object, ok := item.(map[string]any); ok && object["type"] == kind {
				out = append(out, rewrite(object)...)
				continue
			}
			out = append(out, sanitizeInline(item, kind, rewrite))
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, child := range v {
			out[key] = sanitizeInline(child, kind, rewrite)
		}
		return out
	}
	return value
}

// sanitizeMath: inline math keeps a string `latex` only. An empty source stays, so the editor can
// still open it.
func sanitizeMath(value any) any {
	return sanitizeInline(value, mathTag, func(item map[string]any) []any {
		latex, _ := getStr(get(item, "props"), "latex")
		return []any{map[string]any{
			"type":  mathTag,
			"props": map[string]any{"latex": sanitizeTruncate(latex, MathLatexMaxChars)},
		}}
	})
}

// sanitizeMentions: mentions keep `userId` (lowercased UUID) and `name` only; one without a valid
// `userId` becomes plain `@name` text (or nothing without a name).
func sanitizeMentions(value any) any {
	return sanitizeInline(value, mentionTag, func(item map[string]any) []any {
		props := get(item, "props")
		name, _ := getStr(props, "name")
		name = sanitizeTruncate(name, MentionNameMaxChars)
		if userID, ok := getStr(props, "userId"); ok && IsUUID(userID, false) {
			return []any{map[string]any{
				"type":  mentionTag,
				"props": map[string]any{"userId": strings.ToLower(userID), "name": name},
			}}
		}
		if name == "" {
			return nil
		}
		return []any{map[string]any{"type": "text", "text": "@" + name, "styles": map[string]any{}}}
	})
}

// sanitizeLinks keeps links with a safe href (normalized) and unwraps the others.
func sanitizeLinks(value any) any {
	return sanitizeInline(value, "link", func(item map[string]any) []any {
		content, ok := item["content"].([]any)
		if !ok {
			content = []any{}
		}
		content = sanitizeLinks(content).([]any)
		href, _ := getStr(item, "href")
		normalized, ok := NormalizeLinkHref(href)
		if !ok {
			return content
		}
		link := Clone(item).(map[string]any)
		link["href"] = normalized
		link["content"] = content
		return []any{link}
	})
}

// keepKnownBlocks keeps blocks of the editor schema; a task's editor has no `page` or `database`
// blocks.
func keepKnownBlocks(blocks []any, task bool) []any {
	out := []any{}
	for _, block := range blocks {
		blockType, ok := getStr(block, "type")
		if !ok {
			continue
		}
		if _, known := schemaTable.Blocks[blockType]; !known ||
			task && (blockType == "page" || blockType == "database") {
			continue
		}
		copied := Clone(block).(map[string]any)
		if kids, ok := copied["children"].([]any); ok {
			copied["children"] = keepKnownBlocks(kids, task)
		}
		out = append(out, copied)
	}
	return out
}

func sanitizeFileBlock(block any, policy *LinkPolicy) any {
	object, ok := block.(map[string]any)
	if !ok {
		return block
	}
	if blockType, _ := getStr(object, "type"); isFileBlock(blockType) {
		if props, ok := object["props"].(map[string]any); ok {
			if url, ok := props["url"].(string); !ok || !isSafeFileURLIn(url, policy) {
				props["url"] = ""
			}
		}
	}
	if kids, ok := object["children"].([]any); ok {
		for i, child := range kids {
			kids[i] = sanitizeFileBlock(child, policy)
		}
	}
	return object
}

// TrimCommentBlocks returns a comment's blocks without the empty lines around its text: empty
// paragraphs at the start and the end go (Enter), and so do line breaks and spaces at the start
// of the first block and the end of the last (Shift+Enter). Code keeps its white space. The
// web's `trimBlocks` does the same. blocks is not changed.
func TrimCommentBlocks(blocks []any) []any {
	for len(blocks) > 0 && isBlankParagraph(blocks[0]) {
		blocks = blocks[1:]
	}
	for len(blocks) > 0 && isBlankParagraph(blocks[len(blocks)-1]) {
		blocks = blocks[:len(blocks)-1]
	}
	out := append([]any{}, blocks...)
	if len(out) > 0 {
		out[0] = Clone(out[0])
		trimEdgeText(out[0], true)
	}
	if len(out) > 1 {
		out[len(out)-1] = Clone(out[len(out)-1])
	}
	if len(out) > 0 {
		trimEdgeText(out[len(out)-1], false)
	}
	return out
}

// commentText is the text of a `text` item.
func commentText(item any) (string, bool) {
	if t, _ := getStr(item, "type"); t != "text" {
		return "", false
	}
	return getStr(item, "text")
}

func isCodeText(item any) bool {
	code, ok := get(get(item, "styles"), "code").(bool)
	return ok && code
}

func isBlankParagraph(block any) bool {
	if t, _ := getStr(block, "type"); t != "paragraph" {
		return false
	}
	if kids, ok := getArray(block, "children"); ok && len(kids) > 0 {
		return false
	}
	switch content := get(block, "content").(type) {
	case nil:
		return true
	case []any:
		for _, item := range content {
			text, ok := commentText(item)
			if !ok || strings.TrimSpace(text) != "" {
				return false
			}
		}
		return true
	}
	return false
}

// trimEdgeText removes the white space at one end of a block's text (start or the end), up to
// inline code.
func trimEdgeText(block any, start bool) {
	object, ok := block.(map[string]any)
	if !ok || object["type"] == "codeBlock" {
		return
	}
	content, ok := object["content"].([]any)
	if !ok {
		return
	}
	defer func() { object["content"] = content }()
	for len(content) > 0 {
		index := len(content) - 1
		if start {
			index = 0
		}
		text, ok := commentText(content[index])
		if !ok || isCodeText(content[index]) {
			return
		}
		var trimmed string
		if start {
			trimmed = strings.TrimLeftFunc(text, unicode.IsSpace)
		} else {
			trimmed = strings.TrimRightFunc(text, unicode.IsSpace)
		}
		if trimmed != "" {
			content[index].(map[string]any)["text"] = trimmed
			return
		}
		content = append(content[:index:index], content[index+1:]...)
	}
}

// RepairDocument rewrites unsafe links and file URLs inside a live document; it returns whether
// anything changed. The caller broadcasts the resulting update like any other edit.
func RepairDocument(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) bool {
	return repairDocumentIn(txn, fragment, nil, true)
}

// RepairDocumentFor is RepairDocument under one document's policy. Mentions are always repaired;
// links and file URLs only with links (a change that names `link` or `url`), as they cost a pass
// over every text.
func RepairDocumentFor(txn *ygo.TransactionMut, fragment *ygo.XmlFragment, policy LinkPolicy, links bool) bool {
	return repairDocumentIn(txn, fragment, &policy, links)
}

func repairDocumentIn(txn *ygo.TransactionMut, fragment *ygo.XmlFragment, policy *LinkPolicy, links bool) bool {
	var elements []*ygo.XmlElement
	var texts []*ygo.XmlText
	for _, child := range children(fragment) {
		elements, texts = sanitizeCollect(child, elements, texts)
	}
	changed := repairMentions(txn, elements)
	changed = repairMath(txn, elements) || changed
	if !links {
		return changed
	}
	for _, element := range elements {
		if !isFileBlock(element.NodeName()) {
			continue
		}
		var safe bool
		switch value, kind := yAttribute(element, "url"); kind {
		case yAttrAbsent, yAttrUndefined:
			safe = true
		case yAttrValue:
			if value == nil {
				safe = true
			} else if url, ok := value.(string); ok {
				safe = isSafeFileURLIn(url, policy)
			}
		}
		if !safe {
			element.SetAttributeAny(txn, "url", "")
			changed = true
		}
	}
	for _, text := range texts {
		type fix struct {
			index, length uint64
			href          *string
		}
		var fixes []fix
		var offset uint64
		for _, chunk := range diffChunks(text) {
			if link, ok := chunk.attrs["link"]; ok {
				var href *string
				if h, ok := get(fromY(link), "href").(string); ok {
					href = &h
				}
				var normalized *string
				if href != nil {
					if n, ok := NormalizeLinkHref(*href); ok {
						normalized = &n
					}
				}
				if href == nil || normalized == nil || *normalized != *href {
					fixes = append(fixes, fix{offset, chunk.length, normalized})
				}
			}
			offset += chunk.length
		}
		for _, f := range fixes {
			var value any
			if f.href != nil {
				value = map[string]any{"href": *f.href}
			}
			_ = text.Format(txn, f.index, f.length, ygo.Attrs{"link": value})
			changed = true
		}
	}
	return changed
}

// diffChunk is one chunk of a text diff: a run of text (or one embed) with its formatting.
type diffChunk struct {
	length uint64 // UTF-16 units; 1 for an embed
	attrs  ygo.Attrs
	embed  bool
}

// diffChunks is the text diff, as yrs made it: consecutive text items with the same formatting form one
// chunk. (yrs also splits at a format marker that changes nothing; such a marker does not change
// what a repair does.)
func diffChunks(text *ygo.XmlText) []diffChunk {
	var out []diffChunk
	text.Range(func(kind ygo.ChunkKind, value any, attrs ygo.Attrs) bool {
		if kind != ygo.ChunkString {
			out = append(out, diffChunk{length: 1, attrs: attrs, embed: true})
			return true
		}
		s, _ := value.(string)
		length := utf16Len(s)
		if n := len(out); n > 0 && !out[n-1].embed && Equal(fromY(map[string]any(out[n-1].attrs)), fromY(map[string]any(attrs))) {
			out[n-1].length += length
			return true
		}
		out = append(out, diffChunk{length: length, attrs: attrs})
		return true
	})
	return out
}

type yAttrKind int

const (
	yAttrAbsent    yAttrKind = iota
	yAttrUndefined           // an undefined value
	yAttrValue               // any other Any value (value holds it; nil is null)
	yAttrOther               // not an Any value (a shared type, binary content)
)

// yAttribute reads an attribute of an element.
func yAttribute(element *ygo.XmlElement, name string) (any, yAttrKind) {
	value, ok := element.GetAttributeAny(name)
	if !ok {
		if item, present := element.Branch().Map[name]; present && !item.IsDeleted() {
			return nil, yAttrOther
		}
		return nil, yAttrAbsent
	}
	if _, undefined := value.(ygo.Undefined); undefined {
		return nil, yAttrUndefined
	}
	return value, yAttrValue
}

// attributeNames lists an element's live attribute names (sorted, so edits encode the same
// way every run).
func attributeNames(element *ygo.XmlElement) []string {
	var names []string
	for name, item := range element.Branch().Map {
		if !item.IsDeleted() {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// inlineChildren lists the element children of element with tag.
func inlineChildren(element *ygo.XmlElement, tag string) []*ygo.XmlElement {
	var out []*ygo.XmlElement
	for _, child := range children(element) {
		if child, ok := child.(*ygo.XmlElement); ok && child.NodeName() == tag {
			out = append(out, child)
		}
	}
	return out
}

// repairStringAttr drops the attributes of element not in keep and fixes the string attribute
// name: a too long one is cut to max characters, a non-string one becomes "" (missing and
// `undefined` stay).
func repairStringAttr(txn *ygo.TransactionMut, element *ygo.XmlElement, keep []string, name string, max int) bool {
	changed := false
	for _, attribute := range attributeNames(element) {
		known := false
		for _, k := range keep {
			known = known || attribute == k
		}
		if !known {
			element.RemoveAttribute(txn, attribute)
			changed = true
		}
	}
	var fixed *string
	switch value, kind := yAttribute(element, name); kind {
	case yAttrAbsent, yAttrUndefined:
	case yAttrValue:
		if s, ok := value.(string); !ok {
			empty := ""
			fixed = &empty
		} else if utf8.RuneCountInString(s) > max {
			cut := sanitizeTruncate(s, max)
			fixed = &cut
		}
	default:
		empty := ""
		fixed = &empty
	}
	if fixed != nil {
		element.SetAttributeAny(txn, name, *fixed)
		changed = true
	}
	return changed
}

// repairMentions repairs mentions in a live document: unknown attributes go, a non-string or too
// long `name` is fixed, and a mention without a valid `userId` is removed.
func repairMentions(txn *ygo.TransactionMut, elements []*ygo.XmlElement) bool {
	changed := false
	for _, element := range elements {
		var removals []uint64
		for index, child := range children(element) {
			child, ok := child.(*ygo.XmlElement)
			if !ok || child.NodeName() != mentionTag {
				continue
			}
			value, kind := yAttribute(child, "userId")
			id, isString := value.(string)
			if kind != yAttrValue || !isString || !IsUUID(id, false) {
				removals = append(removals, uint64(index))
			}
		}
		for i := len(removals) - 1; i >= 0; i-- {
			element.Delete(txn, removals[i], 1)
			changed = true
		}
		for _, child := range inlineChildren(element, mentionTag) {
			changed = repairStringAttr(txn, child, []string{"userId", "name"}, "name", MentionNameMaxChars) || changed
		}
	}
	return changed
}

// repairMath repairs inline math in a live document: unknown attributes go, and a non-string or
// too long `latex` is fixed.
func repairMath(txn *ygo.TransactionMut, elements []*ygo.XmlElement) bool {
	changed := false
	for _, element := range elements {
		for _, child := range inlineChildren(element, mathTag) {
			changed = repairStringAttr(txn, child, []string{"latex"}, "latex", MathLatexMaxChars) || changed
		}
	}
	return changed
}

// sanitizeCollect appends every element and text under node (an explicit stack: nesting is
// unbounded).
func sanitizeCollect(node any, elements []*ygo.XmlElement, texts []*ygo.XmlText) ([]*ygo.XmlElement, []*ygo.XmlText) {
	stack := []any{node}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch n := top.(type) {
		case *ygo.XmlElement:
			stack = append(stack, children(n)...)
			elements = append(elements, n)
		case *ygo.XmlText:
			texts = append(texts, n)
		}
	}
	return elements, texts
}
