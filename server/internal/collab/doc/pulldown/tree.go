package pulldown

// This file ports tree.rs and the `Item` / `ItemBody` types of parse.rs of pulldown-cmark.

// itemKind is the variant of pulldown-cmark's `ItemBody`.
type itemKind uint8

const (
	// Possible inline items, resolved in the inline pass.
	bodyMaybeEmphasis itemKind = iota
	bodyMaybeCode
	bodyMaybeHTML
	bodyMaybeLinkOpen
	bodyMaybeLinkClose
	bodyMaybeImage

	// Inline items after resolution.
	bodyEmphasis
	bodyStrong
	bodyStrikethrough
	bodyCode
	bodyLink
	bodyImage
	bodyTaskListMarker

	// Also inline items.
	bodyInlineHTML
	bodyOwnedInlineHTML
	bodySynthesizeText
	bodySynthesizeChar
	bodyHTML
	bodyText
	bodySoftBreak
	bodyHardBreak

	// The dummy node at the top of the tree.
	bodyRoot

	// Block items.
	bodyParagraph
	bodyTightParagraph
	bodyRule
	bodyHeading
	bodyFencedCodeBlock
	bodyIndentCodeBlock
	bodyHTMLBlock
	bodyBlockQuote
	bodyList
	bodyListItem
	bodyMetadataBlock

	// Tables.
	bodyTable
	bodyTableHead
	bodyTableRow
	bodyTableCell
)

// List flags (`ListFlags`).
const (
	listIsTight       uint8 = 1
	listLastLineEmpty uint8 = 1 << 1
)

// itemBody is an `ItemBody`. Each variant uses only the fields its comment names.
type itemBody struct {
	kind itemKind
	// MaybeEmphasis: the repeats; MaybeCode: the number of backticks; ListItem: the indent;
	// Heading: the level.
	count int
	// MaybeEmphasis: can_open and can_close.
	canOpen, canClose bool
	// Text: backslash_escaped; MaybeCode: preceded by a backslash; MaybeLinkClose: could be a
	// reference; TaskListMarker: checked; HardBreak: is a backslash.
	flag bool
	// Code, SynthesizeText, OwnedInlineHtml, FencedCodeBlock: the CowIndex; Link, Image: the
	// LinkIndex; Table: the AlignmentIndex.
	ix int
	// SynthesizeChar: the char.
	char rune
	// List: the list character, the start index and the flags.
	listChar  byte
	listStart uint64
	listFlags uint8
}

func textBody(backslashEscaped bool) itemBody {
	return itemBody{kind: bodyText, flag: backslashEscaped}
}

func (b itemBody) isMaybeInline() bool {
	return b.kind <= bodyMaybeImage
}

func (b itemBody) isInline() bool {
	return b.kind <= bodyHardBreak
}

type item struct {
	start, end int
	body       itemBody
}

// treeIndex is a `TreeIndex`; 0 stands for `None`, as node 0 is the dummy root.
type treeIndex = int

type node struct {
	child, next treeIndex
	item        item
}

type tree struct {
	nodes []node
	spine []treeIndex // indices of nodes on path to current node
	cur   treeIndex
}

func newTree(capacity int) tree {
	nodes := make([]node, 1, capacity)
	nodes[0].item.body.kind = bodyRoot
	return tree{nodes: nodes}
}

func (t *tree) append(it item) treeIndex {
	ix := t.createNode(it)
	if t.cur != 0 {
		t.nodes[t.cur].next = ix
	} else if len(t.spine) > 0 {
		t.nodes[t.spine[len(t.spine)-1]].child = ix
	}
	t.cur = ix
	return ix
}

func (t *tree) createNode(it item) treeIndex {
	t.nodes = append(t.nodes, node{item: it})
	return len(t.nodes) - 1
}

func (t *tree) push() treeIndex {
	curIx := t.cur
	t.spine = append(t.spine, curIx)
	t.cur = t.nodes[curIx].child
	return curIx
}

func (t *tree) pop() treeIndex {
	if len(t.spine) == 0 {
		return 0
	}
	ix := t.spine[len(t.spine)-1]
	t.spine = t.spine[:len(t.spine)-1]
	t.cur = ix
	return ix
}

func (t *tree) removeNode() treeIndex {
	if len(t.spine) == 0 {
		return 0
	}
	ix := t.spine[len(t.spine)-1]
	t.spine = t.spine[:len(t.spine)-1]
	t.cur = ix
	t.nodes = t.nodes[:len(t.nodes)-1]
	t.nodes[ix].child = 0
	return ix
}

func (t *tree) peekUp() treeIndex {
	if len(t.spine) == 0 {
		return 0
	}
	return t.spine[len(t.spine)-1]
}

func (t *tree) peekGrandparent() treeIndex {
	if len(t.spine) >= 2 {
		return t.spine[len(t.spine)-2]
	}
	return 0
}

func (t *tree) isEmpty() bool {
	return len(t.nodes) <= 1
}

func (t *tree) spineLen() int {
	return len(t.spine)
}

func (t *tree) reset() {
	if t.isEmpty() {
		t.cur = 0
	} else {
		t.cur = 1
	}
	t.spine = t.spine[:0]
}

func (t *tree) nextSibling(curIx treeIndex) treeIndex {
	t.cur = t.nodes[curIx].next
	return t.cur
}

// appendText appends a text item, or extends the current one when it ends at start.
func (t *tree) appendText(start, end int, backslashEscaped bool) {
	if end > start {
		if ix := t.cur; ix != 0 {
			if t.nodes[ix].item.body.kind == bodyText && t.nodes[ix].item.end == start {
				t.nodes[ix].item.end = end
				return
			}
		}
		t.append(item{start: start, end: end, body: textBody(backslashEscaped)})
	}
}

// isInTable reports whether the current node is inside a table.
func (t *tree) isInTable() bool {
	for i := len(t.spine) - 1; i >= 0; i-- {
		body := t.nodes[t.spine[i]].item.body
		if body.kind == bodyTable {
			return true
		}
		mightBeInTable := body.isInline() || body.kind == bodyTableHead || body.kind == bodyTableRow || body.kind == bodyTableCell
		if !mightBeInTable {
			return false
		}
	}
	return false
}
