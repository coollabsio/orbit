package doc

// BlockNote JSON <-> Yjs (`Y.XmlFragment` in y-prosemirror's layout) for Orbit's page editor.
//
// Layout: `blockGroup > blockContainer{id} > <type>{props} [> blockGroup > ...]`; inline text is
// one XmlText per run of text nodes with marks as formatting attributes (boolean styles `{}`,
// string styles `{stringValue}`, `link {href}`), hard breaks are `hardBreak` elements, tables are
// `table > tableRow > tableHeader|tableCell{attrs} > tableParagraph`, code blocks hold plain
// text. Custom inline content without content (`mention {userId, name}`) is an element between
// the text runs, its props as attributes.
//
// The read functions (FragmentToBlocks, TooDeep) walk the document without a transaction of
// their own: call them while holding one (a ygo ReadTxn or WriteTxn of the document).

import (
	"encoding/json"
	"math"
	"reflect"
	"sort"
	"strconv"
	"unicode/utf16"

	ygo "github.com/Deln0r/ygo"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// NewDoc is a document configured like the browser's (ygo offsets are always UTF-16 code
// units). clientID 0 picks a random one of 53 bits, as yrs draws them.
func NewDoc(clientID uint64) *ygo.Doc {
	return ygo.NewDocWithOptions(ygo.Options{ClientID: clientID, ClientIDBits: 53})
}

// fromY is the JSON of a Y value; integral numbers become JSON integers
// (JavaScript has one number type, and `JSON.stringify(120)` is `120`, not `120.0`).
func fromY(value any) any {
	switch v := value.(type) {
	case nil, ygo.Undefined:
		return nil
	case bool, string:
		return v
	case int64:
		return Int(v)
	case int:
		return Int(int64(v))
	case ygo.BigInt:
		return Int(int64(v))
	case float64:
		return integralFloat(v)
	case float32:
		return integralFloat(float64(v))
	case []byte:
		out := make([]any, len(v))
		for i, b := range v {
			out[i] = Int(int64(b))
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = fromY(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = fromY(item)
		}
		return out
	case json.Number:
		if n, err := jsonx.CanonicalNumber(string(v)); err == nil {
			return n
		}
		return v
	}
	// Values ygo keeps in another form (ordered objects, raw JSON): through their JSON.
	parsed, err := Parse(Marshal(ygo.JSONValue(value)))
	if err != nil {
		return nil
	}
	return parsed
}

func integralFloat(f float64) json.Number {
	if f == math.Trunc(f) && math.Abs(f) < 9_007_199_254_740_992.0 {
		return Int(int64(f))
	}
	return Float(f)
}

// anyOf is the Y value of a JSON value (Null when it cannot be one): the Y
// value of a JSON value. yrs reads integral numbers in the safe range as integers.
func anyOf(value any) any {
	y, ok := toAny(value)
	if !ok {
		return nil
	}
	return y
}

func toAny(value any) (any, bool) {
	switch v := value.(type) {
	case nil, bool, string:
		return v, true
	case json.Number:
		if !isFloatNumber(v) {
			if i, err := strconv.ParseInt(string(v), 10, 64); err == nil {
				return i, true
			}
			if _, err := strconv.ParseUint(string(v), 10, 64); err == nil {
				// yrs: "integer outside of bounds of i64".
				return nil, false
			}
		}
		f, err := strconv.ParseFloat(string(v), 64)
		if err != nil {
			return nil, false
		}
		if f <= 9_007_199_254_740_991.0 && f > -9_007_199_254_740_991.0 && math.Trunc(f) == f {
			return int64(f), true
		}
		return f, true
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			y, ok := toAny(item)
			if !ok {
				return nil, false
			}
			out[i] = y
		}
		return out, true
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			y, ok := toAny(item)
			if !ok {
				return nil, false
			}
			out[key] = y
		}
		return out, true
	}
	return nil, false
}

// xmlParent is what XmlFragment and XmlElement share.
type xmlParent interface {
	Length() uint64
	Get(idx uint64) any
	Range(fn func(idx uint64, child any) bool)
	InsertXmlElement(txn *ygo.TransactionMut, idx uint64, nodeName string) *ygo.XmlElement
	InsertXmlText(txn *ygo.TransactionMut, idx uint64) *ygo.XmlText
	Delete(txn *ygo.TransactionMut, idx, length uint64)
}

func children(parent xmlParent) []any {
	var out []any
	parent.Range(func(_ uint64, child any) bool {
		out = append(out, child)
		return true
	})
	return out
}

func pushElement(txn *ygo.TransactionMut, parent xmlParent, tag string) *ygo.XmlElement {
	return parent.InsertXmlElement(txn, parent.Length(), tag)
}

// clear removes every child of parent.
func clear(txn *ygo.TransactionMut, parent xmlParent) {
	if n := parent.Length(); n > 0 {
		parent.Delete(txn, 0, n)
	}
}

func utf16Len(s string) uint64 { return uint64(len(utf16.Encode([]rune(s)))) }

// ---------------------------------------------------------------------------------------------
// JSON -> Y
// ---------------------------------------------------------------------------------------------

// BlocksToUpdate builds a fresh document from blocks and returns it as one v1 update (tests,
// parity goldens).
func BlocksToUpdate(blocks []any, clientID uint64) []byte {
	d := NewDoc(clientID)
	txn := d.WriteTxn()
	WriteBlocks(txn, ygo.XmlFragmentIn(txn, Fragment), blocks)
	txn.Commit()
	return ygo.EncodeStateAsUpdate(d)
}

// ReplaceBlocks replaces the whole document inside txn: connected editors receive it as an
// ordinary update.
func ReplaceBlocks(txn *ygo.TransactionMut, fragment *ygo.XmlFragment, blocks []any) {
	clear(txn, fragment)
	WriteBlocks(txn, fragment, blocks)
}

// ReconcileBlocks changes the document to blocks with small edits (restore, import, API content
// writes on a live document), so what stays the same keeps its Yjs items: comment marks, and
// the place of concurrent edits. Per sibling group, blocks are matched by id in order; a block
// that stays gets only its changed props, and changed text only its changed middle when that
// lies in one run of text (else the block's inline content is rewritten). Removed blocks are
// deleted, new and moved ones written fresh, a changed table rewritten whole. Marks outside the
// editor's styles (comment marks) are ignored when comparing and not given to new text.
func ReconcileBlocks(txn *ygo.TransactionMut, fragment *ygo.XmlFragment, blocks []any) {
	group, ok := fragment.Get(0).(*ygo.XmlElement)
	if !ok || fragment.Length() != 1 || group.NodeName() != "blockGroup" {
		ReplaceBlocks(txn, fragment, blocks)
		return
	}
	target := NormalizeBlocks(blocks)
	if !sharesIDs(group, target) {
		// Nothing stays: a fresh group (inserts into the old one would walk its deleted items).
		ReplaceBlocks(txn, fragment, target)
		return
	}
	reconcileGroup(txn, group, target, 1)
}

// sharesIDs reports whether a block of target has the id of a block of group.
func sharesIDs(group *ygo.XmlElement, target []any) bool {
	ids := map[string]bool{}
	for _, block := range target {
		if id, ok := getStr(block, "id"); ok {
			ids[id] = true
		}
	}
	for _, container := range containers(group) {
		if id, ok := attrString(container, "id"); ok && ids[id] {
			return true
		}
	}
	return false
}

// NormalizeBlocks returns blocks in the form a document built from them reads back as (props
// filled in, known types only; no blocks become one empty paragraph). Built in small documents:
// appending to a long sibling list costs a walk over it.
func NormalizeBlocks(blocks []any) []any {
	var known []any
	for _, block := range blocks {
		if knownType(block) {
			known = append(known, block)
		}
	}
	if len(known) == 0 {
		d := NewDoc(0)
		txn := d.WriteTxn()
		WriteBlocks(txn, ygo.XmlFragmentIn(txn, Fragment), nil)
		txn.Commit()
		return DocToBlocks(d)
	}
	out := make([]any, 0, len(known))
	for start := 0; start < len(known); start += 64 {
		d := NewDoc(0)
		txn := d.WriteTxn()
		group := pushElement(txn, ygo.XmlFragmentIn(txn, Fragment), "blockGroup")
		for _, block := range known[start:min(start+64, len(known))] {
			writeContainer(txn, group, block)
		}
		txn.Commit()
		out = append(out, DocToBlocks(d)...)
	}
	return out
}

func reconcileGroup(txn *ygo.TransactionMut, group *ygo.XmlElement, target []any, depth int) {
	rewrite := func() {
		clear(txn, group)
		for _, block := range target {
			writeContainer(txn, group, block)
		}
	}
	var conts []*ygo.XmlElement
	for _, child := range children(group) {
		element, ok := child.(*ygo.XmlElement)
		if !ok || element.NodeName() != "blockContainer" {
			rewrite()
			return
		}
		conts = append(conts, element)
	}
	if depth >= MaxBlockDepth {
		// Read flat below the depth limit: compare the group as a whole.
		current := []any{}
		for _, container := range conts {
			if block, ok := containerToBlock(container, depth); ok {
				current = append(current, block)
			}
		}
		if !Equal(current, target) {
			rewrite()
		}
		return
	}
	positions := map[string]int{}
	for index, block := range target {
		if id, ok := getStr(block, "id"); ok {
			if _, seen := positions[id]; !seen {
				positions[id] = index
			}
		}
	}
	taken := make([]bool, len(target))
	var candidates []pair
	for index, container := range conts {
		id, ok := attrString(container, "id")
		if !ok {
			continue
		}
		position, ok := positions[id]
		if !ok {
			continue
		}
		if !taken[position] {
			candidates = append(candidates, pair{index, position})
		}
		taken[position] = true
	}
	kept := increasingRun(candidates)
	keep := make([]bool, len(conts))
	for _, p := range kept {
		keep[p.current] = true
	}
	// Removed blocks go in runs, from the end (each removal walks the group to its index).
	end := len(conts)
	for end > 0 {
		if keep[end-1] {
			end--
			continue
		}
		start := end - 1
		for start > 0 && !keep[start-1] {
			start--
		}
		group.Delete(txn, uint64(start), uint64(end-start))
		end = start
	}
	next := 0
	at := uint64(0)
	for position, block := range target {
		if next < len(kept) && kept[next].target == position {
			reconcileContainer(txn, group, at, conts[kept[next].current], block, depth)
			next++
			at++
		} else if writeContainerAt(txn, group, at, block) {
			at++
		}
	}
}

// pair is a (current index, target index) match of one container.
type pair struct{ current, target int }

// increasingRun is the longest run of pairs (in current order) increasing in target.
func increasingRun(pairs []pair) []pair {
	var tails []int
	previous := make([]int, len(pairs))
	for index, p := range pairs {
		at := sort.Search(len(tails), func(i int) bool { return pairs[tails[i]].target >= p.target })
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
	out := make([]pair, 0, len(tails))
	for cursor := lastOr(tails, -1); cursor >= 0; cursor = previous[cursor] {
		out = append(out, pairs[cursor])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func lastOr(values []int, fallback int) int {
	if len(values) == 0 {
		return fallback
	}
	return values[len(values)-1]
}

// reconcileContainer brings the at-th container of group (which has the block's id) to block.
func reconcileContainer(
	txn *ygo.TransactionMut,
	group *ygo.XmlElement,
	at uint64,
	container *ygo.XmlElement,
	block any,
	depth int,
) {
	blockType, _ := getStr(block, "type")
	parts := children(container)
	rewrite := func() {
		group.Delete(txn, at, 1)
		writeContainerAt(txn, group, at, block)
	}
	table, known := schemaTable.Blocks[blockType]
	var content *ygo.XmlElement
	if len(parts) > 0 {
		content, _ = parts[0].(*ygo.XmlElement)
	}
	if !known || content == nil {
		rewrite()
		return
	}
	var childGroup *ygo.XmlElement
	if len(parts) > 1 {
		element, ok := parts[1].(*ygo.XmlElement)
		if !ok || len(parts) > 2 || element.NodeName() != "blockGroup" {
			rewrite()
			return
		}
		childGroup = element
	}
	if content.NodeName() == blockType {
		reconcileAttrs(txn, content, table, block)
		switch table.Content {
		case "inline":
			reconcileInline(txn, content, get(block, "content"), false)
		case "plain":
			reconcileInline(txn, content, get(block, "content"), true)
		case "table":
			wanted := Clone(get(block, "content"))
			if !Equal(tableContent(content), wanted) {
				clear(txn, content)
				writeTable(txn, content, wanted)
			}
		}
	} else {
		container.Delete(txn, 0, 1)
		writeContentNode(txn, container, blockType, table, block)
	}
	kids := knownChildren(block)
	switch {
	case childGroup != nil && len(kids) == 0:
		container.Delete(txn, 1, 1)
	case childGroup != nil:
		if sharesIDs(childGroup, kids) {
			reconcileGroup(txn, childGroup, kids, depth+1)
		} else {
			container.Delete(txn, 1, 1)
			childGroup = pushElement(txn, container, "blockGroup")
			for _, child := range kids {
				writeContainer(txn, childGroup, child)
			}
		}
	case len(kids) > 0:
		childGroup = pushElement(txn, container, "blockGroup")
		for _, child := range kids {
			writeContainer(txn, childGroup, child)
		}
	}
}

// reconcileAttrs sets the props that differ (attributes the schema does not know are left
// alone).
func reconcileAttrs(txn *ygo.TransactionMut, element *ygo.XmlElement, table BlockTable, block any) {
	props, _ := getObject(block, "props")
	for _, attrTable := range table.Attrs {
		wanted, ok := props[attrTable.Name]
		if !ok {
			wanted = attrTable.Missing.Value
		}
		current, has := attr(element, attrTable.Name)
		if wanted == nil {
			if has {
				element.RemoveAttribute(txn, attrTable.Name)
			}
		} else if !has || !Equal(current, wanted) {
			element.SetAttributeAny(txn, attrTable.Name, anyOf(wanted))
		}
	}
}

type pieceKind int

const (
	pieceChar pieceKind = iota
	pieceBreak
	pieceAtom
	pieceOther
)

// piece is one unit of inline content for comparing: a character with its editor marks, a hard
// break, an atom (mention) with its props, or something else (never equal).
type piece struct {
	kind   pieceKind
	char   rune
	styles any
	href   *string
	tag    string
	attrs  []namedValue
}

type namedValue struct {
	name  string
	value any
}

func (a piece) equal(b piece, plain bool) bool {
	if a.kind == pieceOther || b.kind == pieceOther || a.kind != b.kind {
		return false
	}
	switch a.kind {
	case pieceChar:
		if plain {
			return a.char == b.char
		}
		return a.char == b.char && Equal(a.styles, b.styles) &&
			(a.href == nil) == (b.href == nil) && (a.href == nil || *a.href == *b.href)
	case pieceAtom:
		if a.tag != b.tag || len(a.attrs) != len(b.attrs) {
			return false
		}
		for i := range a.attrs {
			if a.attrs[i].name != b.attrs[i].name || !Equal(a.attrs[i].value, b.attrs[i].value) {
				return false
			}
		}
	}
	return true
}

// place is where a character of the current content is: its text node and UTF-16 offset and
// length.
type place struct {
	node        int
	offset, len uint64
}

type wantedPiece struct {
	piece piece
	attrs ygo.Attrs // the run's attributes, nil for breaks and atoms
}

type currentPiece struct {
	piece piece
	place *place
}

func reconcileInline(txn *ygo.TransactionMut, element *ygo.XmlElement, content any, plain bool) {
	runs := inlineRuns(content, plain)
	var wanted []wantedPiece
	for _, r := range runs {
		switch r.kind {
		case runText:
			styles, href := markStyles(r.attrs)
			for _, c := range r.text {
				wanted = append(wanted, wantedPiece{piece{kind: pieceChar, char: c, styles: styles, href: href}, r.attrs})
			}
		case runBreak:
			wanted = append(wanted, wantedPiece{piece: piece{kind: pieceBreak}})
		case runInline:
			attrs := make([]namedValue, len(r.inline))
			for i, a := range r.inline {
				attrs[i] = namedValue{a.name, fromY(a.value)}
			}
			wanted = append(wanted, wantedPiece{piece: piece{kind: pieceAtom, tag: r.tag, attrs: attrs}})
		}
	}
	var texts []*ygo.XmlText
	var current []currentPiece
	for _, child := range children(element) {
		switch c := child.(type) {
		case *ygo.XmlText:
			node := len(texts)
			offset := uint64(0)
			c.Range(func(kind ygo.ChunkKind, value any, attrs ygo.Attrs) bool {
				text, ok := value.(string)
				if kind != ygo.ChunkString || !ok {
					current = append(current, currentPiece{piece: piece{kind: pieceOther}})
					return true
				}
				styles, href := markStyles(attrs)
				for _, r := range text {
					n := uint64(1)
					if r >= 0x10000 {
						n = 2
					}
					current = append(current, currentPiece{
						piece{kind: pieceChar, char: r, styles: styles, href: href},
						&place{node, offset, n},
					})
					offset += n
				}
				return true
			})
			texts = append(texts, c)
		case *ygo.XmlElement:
			if c.NodeName() == "hardBreak" && !plain {
				current = append(current, currentPiece{piece: piece{kind: pieceBreak}})
				continue
			}
			table, ok := schemaTable.Inline[c.NodeName()]
			if !ok || table.Content != "none" || plain {
				current = append(current, currentPiece{piece: piece{kind: pieceOther}})
				continue
			}
			var attrs []namedValue
			for _, attrTable := range table.Attrs {
				value, ok := attr(c, attrTable.Name)
				if !ok {
					value = Clone(attrTable.Missing.Value)
				}
				if value != nil {
					attrs = append(attrs, namedValue{attrTable.Name, value})
				}
			}
			current = append(current, currentPiece{piece: piece{kind: pieceAtom, tag: c.NodeName(), attrs: attrs}})
		default:
			current = append(current, currentPiece{piece: piece{kind: pieceOther}})
		}
	}
	prefix := 0
	for prefix < len(current) && prefix < len(wanted) && current[prefix].piece.equal(wanted[prefix].piece, plain) {
		prefix++
	}
	if prefix == len(current) && prefix == len(wanted) {
		return
	}
	suffix := 0
	for suffix < len(current)-prefix && suffix < len(wanted)-prefix &&
		current[len(current)-1-suffix].piece.equal(wanted[len(wanted)-1-suffix].piece, plain) {
		suffix++
	}
	oldMiddle := current[prefix : len(current)-suffix]
	newMiddle := wanted[prefix : len(wanted)-suffix]
	// The changed middle as one edit inside one text node, when it lies in one.
	var at *place
	switch {
	case len(oldMiddle) > 0:
		node, offset := -1, uint64(0)
		if p := oldMiddle[0].place; p != nil {
			node, offset = p.node, p.offset
		}
		inOne := oldMiddle[0].piece.kind != pieceOther
		length := uint64(0)
		for _, c := range oldMiddle {
			if c.piece.kind != pieceChar || c.place == nil || c.place.node != node {
				inOne = false
				break
			}
			length += c.place.len
		}
		if inOne {
			at = &place{node, offset, length}
		}
	case prefix > 0 && current[prefix-1].place != nil:
		p := current[prefix-1].place
		at = &place{p.node, p.offset + p.len, 0}
	case prefix < len(current) && current[prefix].place != nil:
		p := current[prefix].place
		at = &place{p.node, p.offset, 0}
	}
	onlyText := true
	for _, w := range newMiddle {
		if w.piece.kind != pieceChar || w.attrs == nil {
			onlyText = false
			break
		}
	}
	if at == nil || !onlyText {
		clear(txn, element)
		writeRuns(txn, element, runs)
		return
	}
	text := texts[at.node]
	if at.len > 0 {
		_ = text.Delete(txn, at.offset, at.len)
	}
	offset := at.offset
	for index := 0; index < len(newMiddle); {
		attrs := newMiddle[index].attrs
		var chars []rune
		for index < len(newMiddle) && newMiddle[index].piece.kind == pieceChar &&
			reflect.DeepEqual(newMiddle[index].attrs, attrs) {
			chars = append(chars, newMiddle[index].piece.char)
			index++
		}
		run := string(chars)
		// Explicit attributes: the new text gets no mark of its neighbors (comments).
		_ = text.InsertWithAttributes(txn, offset, run, cloneAttrs(attrs))
		offset += utf16Len(run)
	}
}

func cloneAttrs(attrs ygo.Attrs) ygo.Attrs {
	out := make(ygo.Attrs, len(attrs))
	for key, value := range attrs {
		out[key] = value
	}
	return out
}

// WriteBlocks appends the document to an empty fragment. Unknown block types are skipped; an
// empty document becomes one empty paragraph (an editor must never bind to an empty fragment).
func WriteBlocks(txn *ygo.TransactionMut, fragment *ygo.XmlFragment, blocks []any) {
	group := pushElement(txn, fragment, "blockGroup")
	var known []any
	for _, block := range blocks {
		if knownType(block) {
			known = append(known, block)
		}
	}
	if len(known) == 0 {
		writeContainer(txn, group, map[string]any{"type": "paragraph"})
	}
	for _, block := range known {
		writeContainer(txn, group, block)
	}
}

func knownType(block any) bool {
	blockType, ok := getStr(block, "type")
	if !ok {
		return false
	}
	_, known := schemaTable.Blocks[blockType]
	return known
}

func writeContainer(txn *ygo.TransactionMut, parent *ygo.XmlElement, block any) {
	writeContainerAt(txn, parent, parent.Length(), block)
}

// writeContainerAt inserts the block as the at-th child of parent; false for an unknown block
// type.
func writeContainerAt(txn *ygo.TransactionMut, parent *ygo.XmlElement, at uint64, block any) bool {
	blockType, ok := getStr(block, "type")
	if !ok {
		blockType = "paragraph"
	}
	table, ok := schemaTable.Blocks[blockType]
	if !ok {
		return false
	}
	container := parent.InsertXmlElement(txn, at, "blockContainer")
	id, _ := getStr(block, "id")
	if id == "" {
		id = newBlockID()
	}
	container.SetAttributeAny(txn, "id", id)
	writeContentNode(txn, container, blockType, table, block)
	if kids := knownChildren(block); len(kids) > 0 {
		group := pushElement(txn, container, "blockGroup")
		for _, child := range kids {
			writeContainer(txn, group, child)
		}
	}
	return true
}

func knownChildren(block any) []any {
	kids, _ := getArray(block, "children")
	var out []any
	for _, child := range kids {
		if knownType(child) {
			out = append(out, child)
		}
	}
	return out
}

// writeContentNode writes the block's content element (its type, props and content) as the
// container's first child.
func writeContentNode(txn *ygo.TransactionMut, container *ygo.XmlElement, blockType string, table BlockTable, block any) {
	node := container.InsertXmlElement(txn, 0, blockType)
	props, _ := getObject(block, "props")
	for _, attrTable := range table.Attrs {
		// ProseMirror fills unspecified attrs with their defaults; y-prosemirror writes every
		// attribute that is not null.
		value, ok := props[attrTable.Name]
		if !ok {
			value = attrTable.Missing.Value
		}
		if value != nil {
			node.SetAttributeAny(txn, attrTable.Name, anyOf(value))
		}
	}
	switch table.Content {
	case "inline":
		writeRuns(txn, node, inlineRuns(get(block, "content"), false))
	case "plain":
		writeRuns(txn, node, inlineRuns(get(block, "content"), true))
	case "table":
		writeTable(txn, node, get(block, "content"))
	}
}

type runKind int

const (
	runText runKind = iota
	runBreak
	runInline
)

// run is a ProseMirror inline node: text with marks, a hard break, or custom inline content
// (an atom element with its attributes, e.g. a mention).
type run struct {
	kind   runKind
	text   string
	attrs  ygo.Attrs // never nil for text: {} is "no marks", not "inherit"
	tag    string
	inline []namedValue // Y values
}

// inlineNodeRun is a custom inline content item (`{ type: "mention", props }`) as an element
// run; false for other items. PM fills unspecified attrs with their defaults, y-prosemirror
// skips null ones.
func inlineNodeRun(object map[string]any) (run, bool) {
	inlineType, ok := getStr(object, "type")
	if !ok {
		return run{}, false
	}
	table, ok := schemaTable.Inline[inlineType]
	if !ok || table.Content != "none" {
		return run{}, false
	}
	props, _ := getObject(object, "props")
	var attrs []namedValue
	for _, attrTable := range table.Attrs {
		value, ok := props[attrTable.Name]
		if !ok {
			value = attrTable.Missing.Value
		}
		if value != nil {
			attrs = append(attrs, namedValue{attrTable.Name, anyOf(value)})
		}
	}
	return run{kind: runInline, tag: inlineType, inline: attrs}, true
}

func marksOf(styles any, link *string, plain bool) ygo.Attrs {
	attrs := ygo.Attrs{}
	if plain {
		// Code blocks allow no marks.
		return attrs
	}
	if styles, ok := asObject(styles); ok {
		for name, value := range styles {
			switch schemaTable.Styles[name] {
			case "boolean":
				if value == true {
					attrs[name] = map[string]any{}
				}
			case "string":
				if s, ok := value.(string); ok && s != "" {
					attrs[name] = map[string]any{"stringValue": s}
				}
			}
		}
	}
	if link != nil {
		attrs["link"] = map[string]any{"href": *link}
	}
	return attrs
}

// pushText adds text as text and hard breaks (`\n`), except in plain blocks, which keep
// newlines as text.
func pushText(runs []run, text string, attrs ygo.Attrs, plain bool) []run {
	if plain {
		if text != "" {
			runs = append(runs, run{kind: runText, text: text, attrs: attrs})
		}
		return runs
	}
	start := 0
	for index := 0; ; index++ {
		end := start
		for end < len(text) && text[end] != '\n' {
			end++
		}
		if index > 0 {
			runs = append(runs, run{kind: runBreak})
		}
		if end > start {
			runs = append(runs, run{kind: runText, text: text[start:end], attrs: cloneAttrs(attrs)})
		}
		if end == len(text) {
			return runs
		}
		start = end + 1
	}
}

func inlineRuns(content any, plain bool) []run {
	var runs []run
	switch c := content.(type) {
	case string:
		runs = pushText(runs, c, ygo.Attrs{}, plain)
	case []any:
		for _, item := range c {
			switch v := item.(type) {
			case string:
				runs = pushText(runs, v, ygo.Attrs{}, plain)
			case map[string]any:
				if itemType, _ := getStr(v, "type"); itemType == "link" {
					href, _ := getStr(v, "href")
					var link *string
					if !plain {
						link = &href
					}
					switch inner := v["content"].(type) {
					case string:
						runs = pushText(runs, inner, marksOf(nil, link, plain), plain)
					case []any:
						for _, part := range inner {
							text, ok := getStr(part, "text")
							if !ok {
								text, _ = asStr(part)
							}
							runs = pushText(runs, text, marksOf(get(part, "styles"), link, plain), plain)
						}
					}
					continue
				}
				if _, hasText := v["text"]; hasText || plain {
					text, _ := getStr(v, "text")
					runs = pushText(runs, text, marksOf(v["styles"], nil, plain), plain)
					continue
				}
				if r, ok := inlineNodeRun(v); ok {
					runs = append(runs, r)
				}
			}
		}
	}
	return runs
}

// writeRuns follows y-prosemirror: consecutive text nodes share one Y.XmlText (formatting
// attributes = marks); other inline nodes (hard breaks) are elements between them.
func writeRuns(txn *ygo.TransactionMut, parent *ygo.XmlElement, runs []run) {
	var current *ygo.XmlText
	for _, r := range runs {
		switch r.kind {
		case runBreak:
			current = nil
			pushElement(txn, parent, "hardBreak")
		case runInline:
			current = nil
			element := pushElement(txn, parent, r.tag)
			for _, a := range r.inline {
				element.SetAttributeAny(txn, a.name, a.value)
			}
		case runText:
			if current == nil {
				current = parent.InsertXmlText(txn, parent.Length())
			}
			_ = current.InsertWithAttributes(txn, current.Length(), r.text, cloneAttrs(r.attrs))
		}
	}
}

func span(cell any, name string) int {
	value, ok := asU64(get(get(cell, "props"), name))
	if !ok || value < 1 || value > math.MaxInt32 {
		return 1
	}
	return int(value)
}

func isTableCell(cell any) bool {
	cellType, _ := getStr(cell, "type")
	return cellType == "tableCell"
}

// absoluteColumns ports BlockNote's getTableCellOccupancyGrid + getAbsoluteTableCells: the
// absolute column of every cell, accounting for row and column spans. False for a malformed
// table.
func absoluteColumns(rows []any) ([][]int, bool) {
	cells := func(row any) []any {
		c, _ := getArray(row, "cells")
		return c
	}
	spans := func(cell any) (int, int) {
		if isTableCell(cell) {
			return span(cell, "rowspan"), span(cell, "colspan")
		}
		return 1, 1
	}
	height := len(rows)
	width := 0
	for _, row := range rows {
		sum := 0
		for _, cell := range cells(row) {
			_, colspan := spans(cell)
			sum += colspan
		}
		width = max(width, sum)
	}
	grid := make([][]bool, height)
	for i := range grid {
		grid[i] = make([]bool, width)
	}
	columns := make([][]int, 0, height)
	for rowIndex, row := range rows {
		var rowColumns []int
		for colIndex, cell := range cells(row) {
			rowspan, colspan := spans(cell)
			startRow, startCol, found := 0, 0, false
		search:
			for i := rowIndex; i < height; i++ {
				for j := colIndex; j < width; j++ {
					if !grid[i][j] {
						startRow, startCol, found = i, j, true
						break search
					}
				}
			}
			if !found {
				return nil, false
			}
			for i := startRow; i < min(startRow+rowspan, height); i++ {
				for j := startCol; j < min(startCol+colspan, width); j++ {
					if grid[i][j] {
						return nil, false
					}
					grid[i][j] = true
				}
			}
			if startRow+rowspan > height || startCol+colspan > width {
				return nil, false
			}
			// BlockNote resolves a cell's position by its relative indices; only the column
			// matters.
			rowColumns = append(rowColumns, startCol)
		}
		columns = append(columns, rowColumns)
	}
	return columns, true
}

func writeTable(txn *ygo.TransactionMut, table *ygo.XmlElement, content any) {
	object, ok := asObject(content)
	if !ok {
		return
	}
	headerRows64, _ := asU64(object["headerRows"])
	headerCols64, _ := asU64(object["headerCols"])
	headerRows, headerCols := clampInt(headerRows64), clampInt(headerCols64)
	widths, _ := getArray(object, "columnWidths")
	rows, _ := getArray(object, "rows")
	absolute, valid := absoluteColumns(rows)
	// A width is used when it is a truthy number (JS `columnWidths[i] ? [w] : null`).
	widthAt := func(index int) (any, bool) {
		if index >= len(widths) {
			return nil, false
		}
		width, ok := asF64(widths[index])
		return widths[index], ok && width != 0
	}
	for r, row := range rows {
		rowElement := pushElement(txn, table, "tableRow")
		cells, _ := getArray(row, "cells")
		for c, cell := range cells {
			tag := "tableCell"
			if r < headerRows || c < headerCols {
				tag = "tableHeader"
			}
			cellElement := pushElement(txn, rowElement, tag)
			column := c
			if valid && r < len(absolute) && c < len(absolute[r]) {
				column = absolute[r][c]
			}
			var props map[string]any
			colspan := 1
			if isTableCell(cell) {
				props, _ = getObject(cell, "props")
				colspan = span(cell, "colspan")
			}
			var colwidth any
			if colspan > 1 {
				list := make([]any, colspan)
				for offset := range list {
					if column+offset < len(widths) {
						list[offset] = Clone(widths[column+offset])
					}
				}
				colwidth = list
			} else if width, ok := widthAt(column); ok {
				colwidth = []any{Clone(width)}
			}
			for _, name := range schemaTable.Cell.Attrs {
				var value any
				if name == "colwidth" {
					value = colwidth
				} else if v, ok := props[name]; ok {
					value = v
				} else {
					value = schemaTable.Cell.Defaults[name]
				}
				if value != nil {
					cellElement.SetAttributeAny(txn, name, anyOf(value))
				}
			}
			paragraph := pushElement(txn, cellElement, "tableParagraph")
			var runs []run
			switch v := cell.(type) {
			case string:
				// A string cell is one text node; its newlines are not hard breaks.
				if v != "" {
					runs = []run{{kind: runText, text: v, attrs: ygo.Attrs{}}}
				}
			case nil:
			case map[string]any:
				if isTableCell(v) {
					runs = inlineRuns(v["content"], false)
				} else {
					runs = inlineRuns(v, false)
				}
			default:
				runs = inlineRuns(v, false)
			}
			writeRuns(txn, paragraph, runs)
		}
	}
}

func clampInt(value uint64) int {
	if value > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(value)
}

// ---------------------------------------------------------------------------------------------
// Y -> JSON
// ---------------------------------------------------------------------------------------------

// FragmentToBlocks returns the document as BlockNote blocks (what `yDocToBlocks` returns).
// Never panics on foreign structure: unknown elements are skipped.
func FragmentToBlocks(fragment *ygo.XmlFragment) []any {
	group, ok := fragment.Get(0).(*ygo.XmlElement)
	if !ok {
		return []any{}
	}
	blocks := []any{}
	for _, container := range containers(group) {
		if block, ok := containerToBlock(container, 1); ok {
			blocks = append(blocks, block)
		}
	}
	return blocks
}

// TooDeep reports whether the document nests elements deeper than MaxXMLDepth.
func TooDeep(fragment *ygo.XmlFragment) bool {
	type entry struct {
		element *ygo.XmlElement
		depth   int
	}
	var stack []entry
	for _, child := range children(fragment) {
		if element, ok := child.(*ygo.XmlElement); ok {
			stack = append(stack, entry{element, 1})
		}
	}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if top.depth > MaxXMLDepth {
			return true
		}
		for _, child := range children(top.element) {
			if element, ok := child.(*ygo.XmlElement); ok {
				stack = append(stack, entry{element, top.depth + 1})
			}
		}
	}
	return false
}

// containers returns the blockContainer children of a blockGroup.
func containers(group *ygo.XmlElement) []*ygo.XmlElement {
	var out []*ygo.XmlElement
	for _, child := range children(group) {
		if element, ok := child.(*ygo.XmlElement); ok && element.NodeName() == "blockContainer" {
			out = append(out, element)
		}
	}
	return out
}

// DocToBlocks is FragmentToBlocks of a whole document (it takes a read transaction).
func DocToBlocks(d *ygo.Doc) []any {
	fragment := ygo.NewXmlFragment(d, Fragment)
	txn := d.ReadTxn()
	defer txn.Close()
	return FragmentToBlocks(fragment)
}

// attr is the JSON of an element's attribute; false when it is missing or `undefined`
// (y-prosemirror stores `undefined` attrs, e.g. numberedListItem.start, as undefined values).
func attr(element *ygo.XmlElement, name string) (any, bool) {
	value, ok := element.GetAttributeAny(name)
	if !ok {
		return nil, false
	}
	if _, undefined := value.(ygo.Undefined); undefined {
		return nil, false
	}
	return fromY(value), true
}

func attrString(element *ygo.XmlElement, name string) (string, bool) {
	value, _ := attr(element, name)
	s, ok := value.(string)
	return s, ok
}

// containerToBlock is the block of a blockContainer at nesting depth (1 = top level). Below
// MaxBlockDepth the nested blocks are read without recursion and kept as flat children.
func containerToBlock(container *ygo.XmlElement, depth int) (map[string]any, bool) {
	block, group, ok := containerParts(container)
	if !ok {
		return nil, false
	}
	kids := []any{}
	switch {
	case group != nil && depth < MaxBlockDepth:
		for _, child := range containers(group) {
			if childBlock, ok := containerToBlock(child, depth+1); ok {
				kids = append(kids, childBlock)
			}
		}
	case group != nil:
		stack := containers(group)
		reverse(stack)
		for len(stack) > 0 {
			child := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			childBlock, childGroup, ok := containerParts(child)
			if !ok {
				continue
			}
			if childGroup != nil {
				more := containers(childGroup)
				reverse(more)
				stack = append(stack, more...)
			}
			childBlock["children"] = []any{}
			kids = append(kids, childBlock)
		}
	}
	block["children"] = kids
	return block, true
}

func reverse[T any](items []T) {
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
}

// containerParts returns a container's block without `children`, and its blockGroup of nested
// blocks.
func containerParts(container *ygo.XmlElement) (map[string]any, *ygo.XmlElement, bool) {
	id, ok := attr(container, "id")
	if !ok {
		id = newBlockID()
	}
	parts := children(container)
	if len(parts) == 0 {
		return nil, nil, false
	}
	content, ok := parts[0].(*ygo.XmlElement)
	if !ok {
		return nil, nil, false
	}
	blockType := content.NodeName()
	table, ok := schemaTable.Blocks[blockType]
	if !ok {
		return nil, nil, false
	}
	props := propsOf(content, table.Attrs)
	var group *ygo.XmlElement
	if len(parts) > 1 {
		if element, ok := parts[1].(*ygo.XmlElement); ok && element.NodeName() == "blockGroup" {
			group = element
		}
	}
	block := map[string]any{"id": id, "type": blockType, "props": props}
	switch table.Content {
	case "inline":
		block["content"] = elementInlineContent(content)
	case "plain":
		if text := textContent(content); text == "" {
			block["content"] = []any{}
		} else {
			block["content"] = []any{map[string]any{"type": "text", "text": text, "styles": map[string]any{}}}
		}
	case "table":
		block["content"] = tableContent(content)
	}
	return block, group, true
}

// propsOf reads the prop attributes of a block or inline node, with PM defaults for missing
// ones (none for an attribute whose default is `undefined`).
func propsOf(element *ygo.XmlElement, attrs []AttrTable) map[string]any {
	props := map[string]any{}
	for _, attrTable := range attrs {
		if !attrTable.Prop {
			continue
		}
		if value, ok := attr(element, attrTable.Name); ok {
			props[attrTable.Name] = value
		} else if !attrTable.Missing.Undefined {
			props[attrTable.Name] = Clone(attrTable.Missing.Value)
		}
	}
	return props
}

// textContent is the text under element, in document order (an explicit stack: nesting is
// unbounded).
func textContent(element *ygo.XmlElement) string {
	var out []byte
	stack := children(element)
	reverse(stack)
	for len(stack) > 0 {
		child := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch c := child.(type) {
		case *ygo.XmlText:
			c.Range(func(kind ygo.ChunkKind, value any, _ ygo.Attrs) bool {
				if s, ok := value.(string); ok && kind == ygo.ChunkString {
					out = append(out, s...)
				}
				return true
			})
		case *ygo.XmlElement:
			more := children(c)
			reverse(more)
			stack = append(stack, more...)
		}
	}
	return string(out)
}

func appendText(node map[string]any, suffix string) {
	text, _ := getStr(node, "text")
	node["text"] = text + suffix
}

// lastRun is the last text run of a link, or the text node itself.
func lastRun(node map[string]any) (map[string]any, bool) {
	if node["type"] != "link" {
		return node, true
	}
	items, ok := getArray(node, "content")
	if !ok || len(items) == 0 {
		return nil, false
	}
	last, ok := items[len(items)-1].(map[string]any)
	return last, ok
}

// inlineNode ports nodeToCustomInlineContent for atoms: `{ type, props }` (props from the
// attributes, PM defaults for missing ones; `content` is undefined and therefore absent).
func inlineNode(element *ygo.XmlElement, table InlineTable) map[string]any {
	return map[string]any{"type": element.NodeName(), "props": propsOf(element, table.Attrs)}
}

// elementInlineContent ports contentNodeToInlineContent: merges runs with equal styles, groups link
// runs, and turns hard breaks into `\n` on the previous run. Custom inline content (mentions)
// ends the current run and is its own item.
func elementInlineContent(element *ygo.XmlElement) []any {
	content := []any{}
	var current map[string]any
	for _, child := range children(element) {
		switch c := child.(type) {
		case *ygo.XmlElement:
			if table, ok := schemaTable.Inline[c.NodeName()]; ok && table.Content == "none" {
				if current != nil {
					content = append(content, current)
					current = nil
				}
				content = append(content, inlineNode(c, table))
			} else if c.NodeName() == "hardBreak" {
				if current != nil {
					if last, ok := lastRun(current); ok {
						appendText(last, "\n")
						continue
					}
				}
				current = map[string]any{"type": "text", "text": "\n", "styles": map[string]any{}}
			}
		case *ygo.XmlText:
			c.Range(func(kind ygo.ChunkKind, value any, attrs ygo.Attrs) bool {
				text, ok := value.(string)
				if kind != ygo.ChunkString || !ok {
					return true
				}
				styles, href := markStyles(attrs)
				current = mergeRun(&content, current, text, styles, href)
				return true
			})
		}
	}
	if current != nil {
		content = append(content, current)
	}
	return content
}

// markStyles reads the editor styles and the link of a text run's formatting attributes.
func markStyles(attributes ygo.Attrs) (map[string]any, *string) {
	styles := map[string]any{}
	var href *string
	for name, value := range attributes {
		if name == "link" {
			href = nil
			if link, ok := fromY(value).(map[string]any); ok {
				if h, ok := link["href"]; ok {
					s, _ := h.(string)
					href = &s
				}
			}
			continue
		}
		switch schemaTable.Styles[name] {
		case "boolean":
			styles[name] = true
		case "string":
			var stringValue any
			if m, ok := fromY(value).(map[string]any); ok {
				stringValue = m["stringValue"]
			}
			styles[name] = stringValue
		}
	}
	return styles, href
}

func mergeRun(content *[]any, current map[string]any, text string, styles map[string]any, href *string) map[string]any {
	r := map[string]any{"type": "text", "text": text, "styles": styles}
	link := func(href string) map[string]any {
		return map[string]any{"type": "link", "href": href, "content": []any{r}}
	}
	switch {
	case current == nil && href == nil:
		return r
	case current == nil:
		return link(*href)
	case current["type"] == "text" && href == nil:
		if Equal(current["styles"], styles) {
			appendText(current, text)
			return current
		}
		*content = append(*content, current)
		return r
	case current["type"] == "text":
		*content = append(*content, current)
		return link(*href)
	case href != nil && current["href"] == *href:
		if items, ok := getArray(current, "content"); ok {
			if len(items) > 0 && Equal(get(items[len(items)-1], "styles"), styles) {
				if last, ok := items[len(items)-1].(map[string]any); ok {
					appendText(last, text)
				}
			} else {
				current["content"] = append(items, r)
			}
		}
		return current
	case href != nil:
		*content = append(*content, current)
		return link(*href)
	default:
		*content = append(*content, current)
		return r
	}
}

// tableContent ports contentNodeToTableContent.
func tableContent(table *ygo.XmlElement) map[string]any {
	widths := []any{}
	rows := []any{}
	var header [][]bool
	rowIndex := 0
	for _, rowChild := range children(table) {
		row, ok := rowChild.(*ygo.XmlElement)
		if !ok {
			continue
		}
		cells := []any{}
		var headerRow []bool
		for _, cellChild := range children(row) {
			cell, ok := cellChild.(*ygo.XmlElement)
			if !ok {
				continue
			}
			getAttr := func(name string) any {
				if value, ok := attr(cell, name); ok {
					return value
				}
				return Clone(schemaTable.Cell.Defaults[name])
			}
			if rowIndex == 0 {
				if values, ok := getAttr("colwidth").([]any); ok {
					widths = append(widths, values...)
				} else {
					n, ok := asU64(getAttr("colspan"))
					if !ok {
						n = 1
					}
					for range n {
						widths = append(widths, nil)
					}
				}
			}
			headerRow = append(headerRow, cell.NodeName() == "tableHeader")
			content := []any{}
			for _, paragraphChild := range children(cell) {
				paragraph, ok := paragraphChild.(*ygo.XmlElement)
				if !ok {
					continue
				}
				part := elementInlineContent(paragraph)
				if len(part) == 0 {
					continue
				}
				first := part[0]
				if len(content) > 0 {
					last, _ := content[len(content)-1].(map[string]any)
					if get(last, "type") == "text" && get(first, "type") == "text" &&
						Equal(get(last, "styles"), get(first, "styles")) {
						a, _ := getStr(last, "text")
						b, _ := getStr(first, "text")
						last["text"] = a + "\n" + b
						content = append(content, part[1:]...)
						continue
					}
				}
				content = append(content, part...)
			}
			cells = append(cells, map[string]any{
				"type":    "tableCell",
				"content": content,
				"props": map[string]any{
					"colspan":         getAttr("colspan"),
					"rowspan":         getAttr("rowspan"),
					"backgroundColor": getAttr("backgroundColor"),
					"textColor":       getAttr("textColor"),
					"textAlignment":   getAttr("textAlignment"),
				},
			})
		}
		header = append(header, headerRow)
		rows = append(rows, map[string]any{"cells": cells})
		rowIndex++
	}
	out := map[string]any{"type": "tableContent", "columnWidths": widths, "rows": rows}
	headerRows := 0
	for _, row := range header {
		if allTrue(row) {
			headerRows++
		}
	}
	if headerRows > 0 {
		out["headerRows"] = Int(int64(headerRows))
	}
	columns := 0
	if len(header) > 0 {
		columns = len(header[0])
	}
	headerCols := 0
	for index := range columns {
		all := true
		for _, row := range header {
			if index >= len(row) || !row[index] {
				all = false
				break
			}
		}
		if all {
			headerCols++
		}
	}
	if headerCols > 0 {
		out["headerCols"] = Int(int64(headerCols))
	}
	return out
}

func allTrue(values []bool) bool {
	for _, value := range values {
		if !value {
			return false
		}
	}
	return true
}
