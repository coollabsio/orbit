package doc

// A Markdown write onto an existing document (token API doc writes): the blocks the Markdown
// leaves unchanged stay exactly as they are, and changed blocks keep what Markdown cannot show.
//
// The current blocks are exported (BlocksToMarkdownWithSpans, with the same resolver as the
// read the client saw) and the result is compared line by line with the new Markdown. Per
// sibling group:
//   - a block whose lines are all unchanged is kept as it is (id, props, content, and for
//     blocks whose children nest inside it, its children);
//   - in a changed region, old and new blocks are paired by Markdown class (a toggle list item
//     and a bullet are both "- ", a callout and a quote both ">"). A pair keeps the old id,
//     type and the props Markdown cannot show (colors, alignment, toggles, emoji, image width),
//     takes the visible props (heading level, checked, code language, list start) and the new
//     text; inline styles Markdown cannot show (text colors) and mentions stay on the
//     unchanged start and end of the text;
//   - children that the exporter writes unindented after a paragraph or heading (a toggle
//     heading's content) go back under their parent;
//   - a new block equal to a removed one elsewhere in the group is that block, moved;
//   - blocks that write no Markdown (empty paragraphs) stay before their next kept neighbor.
//
// The result has the shape doc_to_blocks returns; callers sanitize it.

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// MaxBlocks is the most blocks (nested ones included, see BlockCount) a doc can have before
// and after a Markdown write. The Yjs reconcile inserts moved blocks by index, walking every
// deleted item the Yjs document keeps in the sibling list, so repeated large reorders of one doc get slower
// each time. The limit bounds that work, which holds only the doc's room lock, not the
// database write lock.
const MaxBlocks = 4_000

// BlockCount is the number of blocks in blocks, nested ones included, without a last empty
// paragraph: the editor keeps one at the end of a doc (an empty doc is one), Markdown does not
// show it, and a write keeps it.
func BlockCount(blocks []any) int {
	empty := func(value any) bool {
		switch v := value.(type) {
		case nil:
			return true
		case []any:
			return len(v) == 0
		case string:
			return v == ""
		}
		return false
	}
	trailing := 0
	if n := len(blocks); n > 0 {
		last := blocks[n-1]
		if exportBlockType(last) == "paragraph" && empty(get(last, "content")) && empty(get(last, "children")) {
			trailing = 1
		}
	}
	count := 0
	stack := [][]any{blocks}
	for len(stack) > 0 {
		group := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		count += len(group)
		for _, block := range group {
			if children, ok := getArray(block, "children"); ok {
				stack = append(stack, children)
			}
		}
	}
	return count - trailing
}

const (
	// maxGapCells: gaps without unique lines are compared line by line up to this many line
	// pairs.
	maxGapCells = 1 << 18
	// maxPairCells: pairs in a changed region are found by a full comparison up to this many
	// block pairs.
	maxPairCells = 1 << 16
	// pairWindow: beyond that, each old block pairs with one of this many next new blocks.
	pairWindow = 64
)

// Merge is the blocks markdown describes, reusing base (the current blocks) wherever it can.
// members name the users of new @Name mentions; resolver must be the one the client's read
// used, so unchanged blocks export to the same lines.
func Merge(base []any, markdown string, members []Member, resolver ExportLinkResolver) []any {
	oldText, oldSpans := BlocksToMarkdownWithSpans(base, resolver)
	old := mergeLines(oldText)
	updated := mergeLines(markdown)
	if slices.Equal(old, updated) {
		return cloneBlocks(base)
	}
	blocks, spans := MarkdownToBlocksWithSpans(markdown, members)
	context := mergeContext{
		oldToNew: lineDiff(old, updated),
		old:      old,
		new:      updated,
		resolver: resolver,
	}
	return context.level(base, oldSpans, blocks, spans, 1)
}

// mergeLines is the lines of a Markdown text, without trailing whitespace (a final newline
// ends the last line; the importer counts lines the same way).
func mergeLines(text string) []string {
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRightFunc(line, unicode.IsSpace)
	}
	return lines
}

// lineDiff is, for each line of a, the line of b it stays as, or -1 (a patience diff: lines
// unique on both sides anchor, the gaps between are compared the same way, then line by line
// when small). Iterative, so no input can recurse deeply.
func lineDiff(a, b []string) []int {
	out := make([]int, len(a))
	for i := range out {
		out[i] = -1
	}
	type gap struct{ a0, a1, b0, b1 int }
	work := []gap{{0, len(a), 0, len(b)}}
	for len(work) > 0 {
		g := work[len(work)-1]
		work = work[:len(work)-1]
		a0, a1, b0, b1 := g.a0, g.a1, g.b0, g.b1
		for a0 < a1 && b0 < b1 && a[a0] == b[b0] {
			out[a0] = b0
			a0++
			b0++
		}
		for a0 < a1 && b0 < b1 && a[a1-1] == b[b1-1] {
			a1--
			b1--
			out[a1] = b1
		}
		if a0 == a1 || b0 == b1 {
			continue
		}
		anchors := uniqueAnchors(a[a0:a1], b[b0:b1])
		if len(anchors) == 0 {
			if (a1-a0)*(b1-b0) <= maxGapCells {
				for _, p := range weightedLCS(a1-a0, b1-b0, func(i, j int) uint32 {
					if a[a0+i] == b[b0+j] {
						return 1
					}
					return 0
				}) {
					out[a0+p[0]] = b0 + p[1]
				}
			}
			continue
		}
		pa, pb := a0, b0
		for _, anchor := range anchors {
			i, j := a0+anchor[0], b0+anchor[1]
			out[i] = j
			work = append(work, gap{pa, i, pb, j})
			pa, pb = i+1, j+1
		}
		work = append(work, gap{pa, a1, pb, b1})
	}
	return out
}

// uniqueAnchors is the longest increasing run of lines that occur exactly once on each side.
func uniqueAnchors(a, b []string) [][2]int {
	type count struct{ inA, i, inB, j int }
	counts := map[string]*count{}
	entry := func(line string) *count {
		c, ok := counts[line]
		if !ok {
			c = &count{}
			counts[line] = c
		}
		return c
	}
	for index, line := range a {
		c := entry(line)
		c.inA++
		c.i = index
	}
	for index, line := range b {
		c := entry(line)
		c.inB++
		c.j = index
	}
	var pairs [][2]int
	for line, c := range counts {
		if line != "" && c.inA == 1 && c.inB == 1 {
			pairs = append(pairs, [2]int{c.i, c.j})
		}
	}
	sort.Slice(pairs, func(x, y int) bool {
		if pairs[x][0] != pairs[y][0] {
			return pairs[x][0] < pairs[y][0]
		}
		return pairs[x][1] < pairs[y][1]
	})
	// Patience sorting: the longest run increasing in j.
	var tails []int
	previous := make([]int, len(pairs))
	for index, pair := range pairs {
		j := pair[1]
		at := sort.Search(len(tails), func(t int) bool { return pairs[tails[t]][1] >= j })
		previous[index] = -1
		if at > 0 {
			previous[index] = tails[at-1]
		}
		if at == len(tails) {
			tails = append(tails, index)
		} else {
			tails[at] = index
		}
	}
	out := make([][2]int, 0, len(tails))
	cursor := -1
	if len(tails) > 0 {
		cursor = tails[len(tails)-1]
	}
	for cursor >= 0 {
		out = append(out, pairs[cursor])
		cursor = previous[cursor]
	}
	slices.Reverse(out)
	return out
}

// weightedLCS is the pairing with the highest total weight (0 = cannot pair) that keeps both
// orders, as index pairs.
func weightedLCS(n, m int, weight func(i, j int) uint32) [][2]int {
	width := m + 1
	table := make([]uint32, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			var pair uint32
			if w := weight(i, j); w > 0 {
				pair = table[(i+1)*width+j+1] + w
			}
			table[i*width+j] = max(pair, table[(i+1)*width+j], table[i*width+j+1])
		}
	}
	var out [][2]int
	i, j := 0, 0
	for i < n && j < m {
		w := weight(i, j)
		switch {
		case w > 0 && table[i*width+j] == table[(i+1)*width+j+1]+w:
			out = append(out, [2]int{i, j})
			i++
			j++
		case table[(i+1)*width+j] >= table[i*width+j+1]:
			i++
		default:
			j++
		}
	}
	return out
}

// normalized is the text of a line range for comparing blocks across places: each line
// without its indentation and quote markers, blank lines left out.
func normalized(lines []string, r LineRange) string {
	end := min(r.End, len(lines))
	start := min(r.Start, end)
	var out []string
	for _, line := range lines[start:end] {
		line = strings.TrimLeftFunc(line, func(c rune) bool { return c == '>' || unicode.IsSpace(c) })
		if line != "" {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// nestsChildren is whether the exporter writes the block's children inside it (indented or
// quoted) rather than unindented after it.
func nestsChildren(kind string) bool {
	switch kind {
	case "bulletListItem", "numberedListItem", "checkListItem", "toggleListItem", "quote", "callout":
		return true
	}
	return false
}

// onlyLink is the only link of a paragraph whose whole content is that link.
func onlyLink(block any) (any, bool) {
	content, ok := getArray(block, "content")
	if !ok || len(content) != 1 {
		return nil, false
	}
	link := content[0]
	if get(link, "type") == "link" && exportBlockType(block) == "paragraph" {
		return link, true
	}
	return nil, false
}

// mergeClass is what a block looks like in Markdown: blocks of one class can turn into each
// other.
func mergeClass(block any) string {
	switch kind := exportBlockType(block); kind {
	case "heading":
		return "heading"
	case "bulletListItem", "toggleListItem":
		return "bullet"
	case "numberedListItem":
		return "numbered"
	case "checkListItem":
		return "check"
	case "quote", "callout":
		return "quote"
	case "codeBlock":
		return "code"
	case "divider", "table", "image":
		return kind
	case "file", "video", "audio", "page", "database":
		return "link"
	case "paragraph":
		if _, ok := onlyLink(block); ok {
			return "link"
		}
	}
	return "paragraph"
}

// captionText is a caption the exporter writes under media: a paragraph of italic text only.
func captionText(block any) (string, bool) {
	if exportBlockType(block) != "paragraph" {
		return "", false
	}
	content, ok := getArray(block, "content")
	if !ok {
		return "", false
	}
	var text strings.Builder
	for _, item := range content {
		styles, isObject := getObject(item, "styles")
		italic := get(item, "type") == "text" && isObject && len(styles) == 1 && styles["italic"] == true
		if !italic {
			return "", false
		}
		part, ok := getStr(item, "text")
		if !ok {
			return "", false
		}
		text.WriteString(part)
	}
	if strings.TrimSpace(text.String()) == "" {
		return "", false
	}
	return text.String(), true
}

// mergePlainText is the text of inline content and of the content of its links.
func mergePlainText(content any) string {
	var out strings.Builder
	items, _ := asArray(content)
	for _, item := range items {
		if text, ok := getStr(item, "text"); ok {
			out.WriteString(text)
		}
		parts, _ := getArray(item, "content")
		for _, part := range parts {
			text, _ := getStr(part, "text")
			out.WriteString(text)
		}
	}
	return out.String()
}

// mergeUnit is an old block at one level, with the blocks the exporter writes unindented after
// it flattened into the same sequence.
type mergeUnit struct {
	block any
	span  *Span
	// path is the units this one is an unindented child of, outermost first.
	path []int
	// flat: its children are units of their own.
	flat bool
	// lines are this unit's: the block's own for a flat unit, else the whole block.
	lines LineRange
}

type fateKind int

const (
	fateRemoved fateKind = iota
	// fateInvisible writes no Markdown; stays before its next kept neighbor.
	fateInvisible
	// fateKept is unchanged or moved: kept as it is.
	fateKept
	// fatePaired is changed: merged with the new block of that index.
	fatePaired
)

type fate struct {
	kind fateKind
	new  int
}

type sourceKind int

const (
	sourceNew sourceKind = iota
	// sourceKept is the first new block of a kept unit.
	sourceKept
	sourcePaired
	// sourceUsed is taken up by a unit (further lines of a kept unit, a caption).
	sourceUsed
)

type source struct {
	kind sourceKind
	unit int
}

type mergeContext struct {
	old, new []string
	oldToNew []int
	resolver ExportLinkResolver
}

var noSpan = Span{}

// spanAt is the span of block index (blocks without one never count as unchanged).
func spanAt(spans []Span, index int) *Span {
	if index < len(spans) {
		return &spans[index]
	}
	return &noSpan
}

func flattenUnits(blocks []any, spans []Span, path []int, units *[]mergeUnit) {
	for index, block := range blocks {
		span := spanAt(spans, index)
		flat := !nestsChildren(exportBlockType(block)) && len(path) < MaxBlockDepth
		unit := len(*units)
		lines := span.Full
		if flat {
			lines = span.Head
		}
		*units = append(*units, mergeUnit{block: block, span: span, path: slices.Clone(path), flat: flat, lines: lines})
		if flat {
			children, _ := getArray(block, "children")
			flattenUnits(children, span.Children, append(slices.Clone(path), unit), units)
		}
	}
}

type mergeAnchor struct {
	unit   int
	blocks LineRange
}

type mergeItem struct {
	unit  int // -1: a new block
	block any
}

type moveKey struct {
	text, class string
}

// level merges one sibling group: old blocks with their spans in the old Markdown, new blocks
// with theirs in the new one.
func (c *mergeContext) level(old []any, oldSpans []Span, new []any, newSpans []Span, depth int) []any {
	if depth > MaxBlockDepth {
		return cloneBlocks(new)
	}
	var units []mergeUnit
	flattenUnits(old, oldSpans, nil, &units)
	newSpan := func(index int) *Span { return spanAt(newSpans, index) }
	fates := make([]fate, len(units))
	for i, unit := range units {
		if unit.lines.Empty() {
			fates[i] = fate{kind: fateInvisible}
		} else {
			fates[i] = fate{kind: fateRemoved}
		}
	}
	sources := make([]source, len(new))
	captions := map[int]int{}

	// The new blocks that have lines, in order (siblings never share lines, except the image
	// blocks the importer splits out of one paragraph).
	var placed []int
	for j := range new {
		if !newSpan(j).Full.Empty() {
			placed = append(placed, j)
		}
	}
	// Unchanged units: every line maps, in order, onto exactly the lines of new blocks.
	var anchors []mergeAnchor
	for index, unit := range units {
		if fates[index].kind == fateInvisible {
			continue
		}
		target, ok := c.mapped(unit.lines)
		if !ok {
			continue
		}
		first := sort.Search(len(placed), func(p int) bool { return newSpan(placed[p]).Full.End > target.Start })
		var covering []int
		for _, j := range placed[first:] {
			if newSpan(j).Full.Start >= target.End {
				break
			}
			covering = append(covering, j)
		}
		if len(covering) == 0 {
			continue
		}
		tiles := true
		lowest, highest := newSpan(covering[0]).Full.Start, newSpan(covering[0]).Full.End
		for _, j := range covering {
			full := newSpan(j).Full
			if full.Start < target.Start || full.End > target.End || sources[j].kind != sourceNew {
				tiles = false
			}
			lowest = min(lowest, full.Start)
			highest = max(highest, full.End)
		}
		tiles = tiles && lowest == target.Start && highest == target.End &&
			(len(anchors) == 0 || anchors[len(anchors)-1].blocks.End <= covering[0])
		if !tiles {
			continue
		}
		fates[index] = fate{kind: fateKept}
		sources[covering[0]] = source{kind: sourceKept, unit: index}
		for _, j := range covering[1:] {
			sources[j] = source{kind: sourceUsed}
		}
		anchors = append(anchors, mergeAnchor{index, LineRange{covering[0], covering[len(covering)-1] + 1}})
	}

	// Changed regions between unchanged units: pair blocks of the same class.
	oldStart, newStart := 0, 0
	for b := 0; b <= len(anchors); b++ {
		oldEnd, newEnd := len(units), len(new)
		if b < len(anchors) {
			oldEnd, newEnd = anchors[b].unit, anchors[b].blocks.Start
		}
		var gapOld, gapNew []int
		for u := oldStart; u < oldEnd; u++ {
			if fates[u].kind == fateRemoved {
				gapOld = append(gapOld, u)
			}
		}
		for j := newStart; j < newEnd; j++ {
			if sources[j].kind == sourceNew {
				gapNew = append(gapNew, j)
			}
		}
		c.pair(units, gapOld, new, gapNew, newSpans, fates, sources, captions)
		if b < len(anchors) {
			oldStart, newStart = anchors[b].unit+1, anchors[b].blocks.End
		}
	}

	// Moves: a new block with the same Markdown as a removed one is that block.
	removed := map[moveKey][]int{}
	for index := len(units) - 1; index >= 0; index-- {
		if fates[index].kind == fateRemoved {
			key := moveKey{normalized(c.old, units[index].lines), mergeClass(units[index].block)}
			removed[key] = append(removed[key], index)
		}
	}
	for j := range new {
		if sources[j].kind != sourceNew {
			continue
		}
		key := moveKey{normalized(c.new, newSpan(j).Full), mergeClass(new[j])}
		if list := removed[key]; len(list) > 0 {
			index := list[len(list)-1]
			removed[key] = list[:len(list)-1]
			fates[index] = fate{kind: fateKept}
			sources[j] = source{kind: sourceKept, unit: index}
		}
	}

	// Blocks without Markdown go before the next unit that stays.
	before := map[int][]int{}
	var waiting []int
	for index, f := range fates {
		switch f.kind {
		case fateInvisible:
			waiting = append(waiting, index)
		case fateKept, fatePaired:
			if len(waiting) > 0 {
				before[index] = waiting
				waiting = nil
			}
		}
	}

	// The new order, each item with the units it belongs under.
	var items []mergeItem
	kept := func(index int) any {
		unit := units[index]
		block := Clone(unit.block)
		if unit.flat {
			block = setKey(block, "children", []any{})
		}
		return block
	}
	for j, src := range sources {
		switch src.kind {
		case sourceNew:
			items = append(items, mergeItem{-1, Clone(new[j])})
			continue
		case sourceUsed:
			continue
		}
		unit := src.unit
		for _, invisible := range before[unit] {
			items = append(items, mergeItem{invisible, kept(invisible)})
		}
		var block any
		if src.kind == sourcePaired {
			caption, hasCaption := captions[j]
			var captionBlock any
			if hasCaption {
				captionBlock = new[caption]
			}
			block = c.paired(&units[unit], new[j], newSpan(j), captionBlock, hasCaption, depth)
		} else {
			block = kept(unit)
		}
		items = append(items, mergeItem{unit, block})
	}
	for _, index := range waiting {
		items = append(items, mergeItem{index, kept(index)})
	}
	return nestItems(units, items)
}

// mapped is the new lines that r (old lines) became, when all of them stayed, in order.
func (c *mergeContext) mapped(r LineRange) (LineRange, bool) {
	if r.Start >= len(c.oldToNew) || c.oldToNew[r.Start] < 0 {
		return LineRange{}, false
	}
	first := c.oldToNew[r.Start]
	for line := r.Start; line < r.End; line++ {
		if line >= len(c.oldToNew) || c.oldToNew[line] != first+(line-r.Start) {
			return LineRange{}, false
		}
	}
	return LineRange{first, first + r.Len()}, true
}

type pairKey struct {
	class, full, head string
}

// pair pairs the removed units and the new blocks of one changed region by class, preferring
// pairs with the same text, then the same first lines.
func (c *mergeContext) pair(units []mergeUnit, gapOld []int, new []any, gapNew []int, newSpans []Span,
	fates []fate, sources []source, captions map[int]int) {
	if len(gapOld) == 0 || len(gapNew) == 0 {
		return
	}
	// A caption paragraph under a file link belongs to the link (when a file has one).
	hasCaptions := false
	for _, u := range gapOld {
		switch exportBlockType(units[u].block) {
		case "file", "video", "audio":
			if caption, _ := getStr(get(units[u].block, "props"), "caption"); caption != "" {
				hasCaptions = true
			}
		}
	}
	candidates := make([]int, 0, len(gapNew))
	skip := -1
	for position, j := range gapNew {
		if skip == j {
			continue
		}
		candidates = append(candidates, j)
		if !hasCaptions || position+1 >= len(gapNew) {
			continue
		}
		if _, ok := onlyLink(new[j]); !ok {
			continue
		}
		if next := gapNew[position+1]; next == j+1 {
			if _, ok := captionText(new[next]); ok {
				captions[j] = next
				skip = next
			}
		}
	}
	newSpan := func(index int) *Span { return spanAt(newSpans, index) }
	oldKeys := make([]pairKey, len(gapOld))
	for i, u := range gapOld {
		unit := &units[u]
		oldKeys[i] = pairKey{mergeClass(unit.block), normalized(c.old, unit.lines), normalized(c.old, unit.span.Head)}
	}
	newKeys := make([]pairKey, len(candidates))
	for i, j := range candidates {
		newKeys[i] = pairKey{mergeClass(new[j]), normalized(c.new, newSpan(j).Full), normalized(c.new, newSpan(j).Head)}
	}
	weight := func(a, b int) uint32 {
		old, nw := oldKeys[a], newKeys[b]
		switch {
		case old.class != nw.class:
			return 0
		case old.full == nw.full:
			return 3
		case old.head == nw.head:
			return 2
		}
		return 1
	}
	var pairs [][2]int
	if len(gapOld)*len(candidates) <= maxPairCells {
		pairs = weightedLCS(len(gapOld), len(candidates), weight)
	} else {
		// Too large to compare every pair: pair in order, each with the next block of its
		// class among the following few.
		b := 0
		for a := range gapOld {
			for found := b; found < min(len(candidates), b+pairWindow); found++ {
				if weight(a, found) > 0 {
					pairs = append(pairs, [2]int{a, found})
					b = found + 1
					break
				}
			}
		}
	}
	for _, p := range pairs {
		unit, j := gapOld[p[0]], candidates[p[1]]
		fates[unit] = fate{kind: fatePaired, new: j}
		sources[j] = source{kind: sourcePaired, unit: unit}
	}
	// A caption whose link did not pair with a file is a paragraph of its own.
	for link, caption := range captions {
		file := false
		if sources[link].kind == sourcePaired {
			switch exportBlockType(units[sources[link].unit].block) {
			case "file", "video", "audio":
				file = true
			}
		}
		if file {
			sources[caption] = source{kind: sourceUsed}
		} else {
			delete(captions, link)
		}
	}
}

// paired is an old block merged with the new block it became.
func (c *mergeContext) paired(unit *mergeUnit, newBlock any, newSpan *Span, caption any, hasCaption bool, depth int) any {
	old := unit.block
	out := Clone(old)
	kind := exportBlockType(old)
	newProps := get(newBlock, "props")
	oldProps := get(old, "props")
	replaced := func() any {
		// Another kind of block now: the new block with the old id.
		return setKey(Clone(newBlock), "id", Clone(get(old, "id")))
	}
	switch kind {
	case "page", "database":
		// Kept as is while Markdown keeps its link; Markdown cannot create a database block.
		target := "pageId"
		if kind == "database" {
			target = "databaseId"
		}
		id, _ := getStr(oldProps, target)
		page, hasPage := c.resolver.Page(id)
		same := false
		if link, ok := onlyLink(newBlock); ok {
			href, hasHref := getStr(link, "href")
			same = hasHref == hasPage && (!hasHref || href == page.Href)
		}
		if !same {
			// Another link: a paragraph now (the sub-page itself is not touched).
			return replaced()
		}
	case "file", "video", "audio":
		link, ok := onlyLink(newBlock)
		if !ok {
			return replaced()
		}
		url, _ := getStr(link, "href")
		label := mergePlainText(get(link, "content"))
		oldURL, _ := getStr(oldProps, "url")
		oldName, _ := getStr(oldProps, "name")
		unnamed := oldName == "" && (label == oldURL[strings.LastIndexByte(oldURL, '/')+1:] || label == "File")
		if url != c.resolver.URL(oldURL) {
			out = setPath(out, url, "props", "url")
		}
		if !unnamed {
			out = setPath(out, label, "props", "name")
		}
		text := ""
		if hasCaption {
			text, _ = captionText(caption)
		}
		out = setPath(out, text, "props", "caption")
	case "image":
		url, _ := getStr(newProps, "url")
		oldURL, _ := getStr(oldProps, "url")
		if url != c.resolver.URL(oldURL) {
			out = setPath(out, url, "props", "url")
		}
		name, _ := getStr(newProps, "name")
		newCaption, _ := getStr(newProps, "caption")
		// The exporter writes the caption as alt text when there is no name.
		oldName, _ := getStr(oldProps, "name")
		oldCaption, _ := getStr(oldProps, "caption")
		if !(oldName == "" && name == oldCaption) {
			out = setPath(out, name, "props", "name")
		}
		out = setPath(out, newCaption, "props", "caption")
	case "codeBlock":
		language, _ := getStr(newProps, "language")
		oldLanguage, _ := getStr(oldProps, "language")
		// Plain text is written without a language.
		if !(language == "" && (oldLanguage == "" || oldLanguage == "text")) {
			out = setPath(out, language, "props", "language")
		}
		if mergePlainText(get(old, "content")) != mergePlainText(get(newBlock, "content")) {
			out = setKey(out, "content", Clone(get(newBlock, "content")))
		}
	case "table":
		out = setKey(out, "content", mergeTable(get(old, "content"), get(newBlock, "content")))
	case "divider":
	default:
		if level, ok := lookup(newProps, "level"); ok && kind == "heading" {
			out = setPath(out, Clone(level), "props", "level")
		}
		if checked, ok := lookup(newProps, "checked"); ok && kind == "checkListItem" {
			out = setPath(out, Clone(checked), "props", "checked")
		}
		if kind == "numberedListItem" {
			out = entryMut(out, "props")
			if props, ok := getObject(out, "props"); ok {
				if start, ok := lookup(newProps, "start"); ok {
					props["start"] = Clone(start)
				} else {
					delete(props, "start")
				}
			}
		}
		content := Clone(get(newBlock, "content"))
		if kind == "callout" {
			emoji, _ := getStr(oldProps, "emoji")
			content = stripEmoji(content, emoji)
		}
		out = setKey(out, "content", c.mergeInline(get(old, "content"), content))
	}
	if unit.flat {
		return setKey(out, "children", []any{})
	}
	oldChildren, _ := getArray(old, "children")
	newChildren, _ := getArray(newBlock, "children")
	return setKey(out, "children", c.level(oldChildren, unit.span.Children, newChildren, newSpan.Children, depth+1))
}

// mergeInline is new inline content that keeps the old content's start and end where they
// read the same: their invisible styles (text colors) and their mentions stay.
func (c *mergeContext) mergeInline(old, updated any) any {
	oldTokens := mergeTokens(old)
	newTokens := mergeTokens(updated)
	var names []mentionName
	for _, token := range oldTokens {
		if token.kind == tokenMention {
			names = append(names, mentionName{[]rune("@" + mentionDisplayName(c.resolver, token.value)), token.value})
		}
	}
	nameOf := func(mention any) ([]rune, bool) {
		for _, name := range names {
			if Equal(name.mention, mention) {
				return name.name, true
			}
		}
		return nil, false
	}
	// Whether the old token reads as at (forward) and how many tokens of at it takes.
	matches := func(token mergeToken, at []mergeToken) (int, bool) {
		if len(at) == 0 {
			return 0, false
		}
		switch {
		case token.kind == tokenChar && at[0].kind == tokenChar:
			return 1, token.char.readsAs(at[0].char)
		case token.kind == tokenMention && at[0].kind == tokenMention:
			return 1, Equal(get(get(token.value, "props"), "userId"), get(get(at[0].value, "props"), "userId"))
		case token.kind == tokenMention && at[0].kind == tokenChar:
			name, ok := nameOf(token.value)
			if !ok || len(at) < len(name) {
				return 0, false
			}
			for i, r := range name {
				if at[i].kind != tokenChar || at[i].char.c != r || !at[i].char.plain() {
					return 0, false
				}
			}
			return len(name), true
		}
		return 0, false
	}
	i, k := 0, 0
	for i < len(oldTokens) {
		taken, ok := matches(oldTokens[i], newTokens[k:])
		if !ok {
			break
		}
		i++
		k += taken
	}
	if i == len(oldTokens) && k == len(newTokens) {
		return Clone(old)
	}
	endOld, endNew := len(oldTokens), len(newTokens)
	for endOld > i && endNew > k {
		token := oldTokens[endOld-1]
		taken := 1
		if token.kind == tokenMention {
			if name, ok := nameOf(token.value); ok {
				taken = len(name)
			}
		}
		if endNew < k+taken {
			break
		}
		found, ok := matches(token, newTokens[endNew-taken:endNew])
		if !ok || found != taken {
			break
		}
		endOld--
		endNew -= taken
	}
	merged := slices.Clone(oldTokens[:i])
	merged = append(merged, reuseMentions(newTokens[k:endNew], names)...)
	merged = append(merged, oldTokens[endOld:]...)
	return mergeContentOf(merged)
}

type mentionName struct {
	name    []rune
	mention any
}

// nestItems puts each item under the units it belongs under, as far as they come before it in
// the new order; items of no unit go where the next unit item goes (or as deep as both
// neighbors).
func nestItems(units []mergeUnit, items []mergeItem) []any {
	nextPath := make([][]int, len(items))
	var following []int
	for index := len(items) - 1; index >= 0; index-- {
		nextPath[index] = following
		if items[index].unit >= 0 {
			following = units[items[index].unit].path
		}
	}
	root := []any{}
	type openBlock struct {
		unit  int
		block any
	}
	var open []openBlock
	closeTop := func() {
		if len(open) == 0 {
			return
		}
		block := open[len(open)-1].block
		open = open[:len(open)-1]
		if len(open) > 0 {
			open[len(open)-1].block = pushChild(open[len(open)-1].block, block)
		} else {
			root = append(root, block)
		}
	}
	for index, item := range items {
		var desired []int
		if item.unit >= 0 {
			desired = units[item.unit].path
		} else {
			for o := 0; o < len(open) && o < len(nextPath[index]) && open[o].unit == nextPath[index][o]; o++ {
				desired = append(desired, open[o].unit)
			}
		}
		for {
			prefix := len(open) <= len(desired)
			for o := 0; prefix && o < len(open); o++ {
				prefix = desired[o] == open[o].unit
			}
			if prefix {
				break
			}
			closeTop()
		}
		if item.unit >= 0 && units[item.unit].flat {
			open = append(open, openBlock{item.unit, item.block})
		} else if len(open) > 0 {
			open[len(open)-1].block = pushChild(open[len(open)-1].block, item.block)
		} else {
			root = append(root, item.block)
		}
	}
	for len(open) > 0 {
		closeTop()
	}
	return root
}

func pushChild(parent any, child any) any {
	parent = entryMut(parent, "children")
	object := parent.(map[string]any)
	if children, ok := object["children"].([]any); ok {
		object["children"] = append(children, child)
	} else {
		object["children"] = []any{child}
	}
	return parent
}

// stripEmoji drops a callout's emoji from the start of its new text (the exporter writes it
// there).
func stripEmoji(content any, emoji string) any {
	if emoji == "" {
		return content
	}
	items, ok := content.([]any)
	if !ok || len(items) == 0 || get(items[0], "type") != "text" {
		return content
	}
	first := items[0].(map[string]any)
	text, _ := getStr(first, "text")
	rest, ok := strings.CutPrefix(text, emoji)
	if !ok {
		return content
	}
	rest = strings.TrimPrefix(rest, " ")
	if rest == "" {
		return items[1:]
	}
	first["text"] = rest
	return content
}

// mergeTable is a table's new content; while the table keeps its shape (a cell spanning
// columns is written as the cell and empty cells), cells keep their props (colors, alignment,
// spans) and the table its column widths and header settings.
func mergeTable(old, updated any) any {
	oldRows, _ := getArray(old, "rows")
	newRows, _ := getArray(updated, "rows")
	if len(oldRows) != len(newRows) {
		return Clone(updated)
	}
	visible := func(content any) []string {
		var out []string
		for _, token := range mergeTokens(content) {
			switch token.kind {
			case tokenChar:
				href := "None"
				if token.char.hasHref {
					href = fmt.Sprintf("Some(%q)", token.char.href)
				}
				out = append(out, fmt.Sprintf("%c%v%s", token.char.c, token.char.visible, href))
			case tokenMention:
				out = append(out, string(Marshal(get(get(token.value, "props"), "userId"))))
			default:
				out = append(out, string(Marshal(token.value)))
			}
		}
		return out
	}
	out := entryMut(Clone(old), "rows")
	rows, _ := getArray(out, "rows")
	for r := 0; r < len(rows) && r < len(newRows); r++ {
		rows[r] = entryMut(rows[r], "cells")
		newCells, _ := getArray(newRows[r], "cells")
		cells, _ := getArray(rows[r], "cells")
		at := 0
		for _, cell := range cells {
			object, ok := cell.(map[string]any)
			if !ok {
				return Clone(updated)
			}
			span := uint64(1)
			if colspan, ok := asU64(get(get(object, "props"), "colspan")); ok {
				span = min(max(colspan, 1), 64)
			}
			if at+int(span) > len(newCells) {
				return Clone(updated)
			}
			slots := newCells[at : at+int(span)]
			for _, slot := range slots[1:] {
				if len(visible(get(slot, "content"))) > 0 {
					return Clone(updated)
				}
			}
			if !slices.Equal(visible(object["content"]), visible(get(slots[0], "content"))) {
				object["content"] = Clone(get(slots[0], "content"))
			}
			at += int(span)
		}
		if at != len(newCells) {
			return Clone(updated)
		}
	}
	return out
}

// mergeChar is one character of inline content with its styles and link.
type mergeChar struct {
	c       rune
	styles  map[string]any
	href    string
	hasHref bool
	// visible is the styles Markdown shows: bold, italic, underline, strike, code.
	visible [5]bool
}

var visibleStyles = [5]string{"bold", "italic", "underline", "strike", "code"}

func newMergeChar(c rune, styles map[string]any, href string, hasHref bool) mergeChar {
	char := mergeChar{c: c, styles: styles, href: href, hasHref: hasHref}
	for i, name := range visibleStyles {
		char.visible[i] = styles[name] == true
	}
	return char
}

func (c mergeChar) plain() bool { return !c.hasHref && c.visible == [5]bool{} }

// readsAs is whether the Markdown of c reads as other (styles of spaces do not show).
func (c mergeChar) readsAs(other mergeChar) bool {
	return c.c == other.c && c.hasHref == other.hasHref && c.href == other.href &&
		(c.visible == other.visible || (unicode.IsSpace(c.c) && c.visible[4] == other.visible[4]))
}

type tokenKind int

const (
	tokenChar tokenKind = iota
	tokenMention
	// tokenOther is inline content the converter does not know; kept as it is.
	tokenOther
)

type mergeToken struct {
	kind  tokenKind
	char  mergeChar
	value any
}

func mergeStylesOf(item any) map[string]any {
	styles, ok := getObject(item, "styles")
	if !ok {
		return map[string]any{}
	}
	return styles
}

func pushChars(out []mergeToken, text string, styles map[string]any, href string, hasHref bool) []mergeToken {
	for _, c := range text {
		out = append(out, mergeToken{kind: tokenChar, char: newMergeChar(c, styles, href, hasHref)})
	}
	return out
}

func mergeTokens(content any) []mergeToken {
	var out []mergeToken
	switch v := content.(type) {
	case string:
		out = pushChars(out, v, map[string]any{}, "", false)
	case []any:
		for _, item := range v {
			if text, ok := item.(string); ok {
				out = pushChars(out, text, map[string]any{}, "", false)
				continue
			}
			switch get(item, "type") {
			case "text":
				text, _ := getStr(item, "text")
				out = pushChars(out, text, mergeStylesOf(item), "", false)
			case "link":
				href, hasHref := getStr(item, "href")
				switch linkContent := get(item, "content").(type) {
				case string:
					out = pushChars(out, linkContent, map[string]any{}, href, hasHref)
				default:
					parts, _ := asArray(linkContent)
					for _, part := range parts {
						text, ok := getStr(part, "text")
						if !ok {
							text, _ = asStr(part)
						}
						out = pushChars(out, text, mergeStylesOf(part), href, hasHref)
					}
				}
			case "mention":
				out = append(out, mergeToken{kind: tokenMention, value: item})
			default:
				out = append(out, mergeToken{kind: tokenOther, value: item})
			}
		}
	}
	return out
}

// reuseMentions turns @Name text that names one of the old mentions back into that mention.
func reuseMentions(tokens []mergeToken, names []mentionName) []mergeToken {
	sorted := slices.Clone(names)
	sort.SliceStable(sorted, func(a, b int) bool { return len(sorted[a].name) > len(sorted[b].name) })
	alphanumericChar := func(token mergeToken) bool {
		return token.kind == tokenChar && mdIsAlphanumeric(token.char.c)
	}
	out := make([]mergeToken, 0, len(tokens))
	index := 0
scan:
	for index < len(tokens) {
		if len(out) == 0 || !alphanumericChar(out[len(out)-1]) {
			for _, name := range sorted {
				end := index + len(name.name)
				if end > len(tokens) {
					continue
				}
				fits := true
				for i, r := range name.name {
					token := tokens[index+i]
					if token.kind != tokenChar || token.char.c != r || !token.char.plain() {
						fits = false
						break
					}
				}
				if fits && end < len(tokens) && alphanumericChar(tokens[end]) {
					fits = false
				}
				if fits {
					out = append(out, mergeToken{kind: tokenMention, value: name.mention})
					index = end
					continue scan
				}
			}
		}
		out = append(out, tokens[index])
		index++
	}
	return out
}

// mergeContentOf is the inline content of tokens: runs of equal styles, links grouped, atoms
// between.
func mergeContentOf(tokens []mergeToken) any {
	out := []any{}
	run := func(c mergeChar) map[string]any {
		return map[string]any{"type": "text", "text": string(c.c), "styles": Clone(c.styles)}
	}
	appendRune := func(item any, c rune) {
		object := item.(map[string]any)
		text, _ := getStr(object, "text")
		object["text"] = text + string(c)
	}
	for _, token := range tokens {
		if token.kind != tokenChar {
			out = append(out, Clone(token.value))
			continue
		}
		c := token.char
		var last any
		if len(out) > 0 {
			last = out[len(out)-1]
		}
		if !c.hasHref {
			if last != nil && get(last, "type") == "text" && Equal(get(last, "styles"), c.styles) {
				appendRune(last, c.c)
			} else {
				out = append(out, run(c))
			}
			continue
		}
		if href, ok := getStr(last, "href"); last != nil && get(last, "type") == "link" && ok && href == c.href {
			object := last.(map[string]any)
			parts := object["content"].([]any)
			if n := len(parts); n > 0 && Equal(get(parts[n-1], "styles"), c.styles) {
				appendRune(parts[n-1], c.c)
			} else {
				object["content"] = append(parts, run(c))
			}
		} else {
			out = append(out, map[string]any{"type": "link", "href": c.href, "content": []any{run(c)}})
		}
	}
	return out
}

// entryMut indexes a JSON value with a string key, for its side effects: null becomes an
// object, a missing key is inserted as null, and any other value panics. It returns the
// (possibly new) object.
func entryMut(value any, key string) any {
	switch v := value.(type) {
	case nil:
		return map[string]any{key: nil}
	case map[string]any:
		if _, ok := v[key]; !ok {
			v[key] = nil
		}
		return v
	}
	panic(fmt.Sprintf("cannot access key %q in JSON %s", key, jsonKind(value)))
}

// setKey is `value[key] = item` on a JSON value.
func setKey(value any, key string, item any) any {
	object := entryMut(value, key).(map[string]any)
	object[key] = item
	return object
}

// setPath is `value[keys[0]][keys[1]]… = item` on a JSON value.
func setPath(value any, item any, keys ...string) any {
	if len(keys) == 1 {
		return setKey(value, keys[0], item)
	}
	object := entryMut(value, keys[0]).(map[string]any)
	object[keys[0]] = setPath(object[keys[0]], item, keys[1:]...)
	return object
}

func jsonKind(value any) string {
	switch value.(type) {
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "number"
}
