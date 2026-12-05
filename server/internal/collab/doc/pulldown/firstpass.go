package pulldown

// This file ports firstpass.rs of pulldown-cmark: the first pass resolves all block structure, generating a tree.
// Within a block, items are in a linear chain with potential inline markup identified.

import (
	"strings"
	"unicode/utf8"
)

// linkMaxNestedParens limits the nesting of parentheses in link destinations.
const linkMaxNestedParens = 32

// tableParseMode is the scanning mode of parseLine.
type tableParseMode uint8

const (
	// Inside a paragraph, scanning for table headers.
	tableScan tableParseMode = iota
	// Inside a table.
	tableActive
	// Inside a paragraph, not scanning for table headers.
	tableDisabled
)

// linkDef is the destination and title of a reference definition.
type linkDef struct {
	dest  string
	title string
}

type link struct {
	linkType   LinkType
	hasPothole bool
	url, title string
	id         string
}

// allocations hold the data of items that do not fit in an itemBody.
type allocations struct {
	// refdefs is keyed by the case folded label; the first definition of a label wins.
	refdefs    map[string]linkDef
	links      []link
	cows       []string
	alignments [][]Alignment
}

func (a *allocations) allocateCow(s string) int {
	a.cows = append(a.cows, s)
	return len(a.cows) - 1
}

func (a *allocations) allocateLink(l link) int {
	a.links = append(a.links, l)
	return len(a.links) - 1
}

func (a *allocations) allocateAlignment(alignment []Alignment) int {
	a.alignments = append(a.alignments, alignment)
	return len(a.alignments) - 1
}

func (a *allocations) takeCow(ix int) string {
	s := a.cows[ix]
	a.cows[ix] = ""
	return s
}

func (a *allocations) takeLink(ix int) link {
	l := a.links[ix]
	a.links[ix] = link{linkType: LinkShortcutUnknown}
	return l
}

func (a *allocations) takeAlignment(ix int) []Alignment {
	al := a.alignments[ix]
	a.alignments[ix] = nil
	return al
}

// firstPass is the state for the first parsing pass.
type firstPass struct {
	text          string
	tree          tree
	beginListItem int // -1 for none
	lastLineBlank bool
	allocs        allocations
	options       Options
	lookupTable   *[256]bool
}

// runFirstPass resolves the block structure of the document.
func runFirstPass(text string, options Options) (tree, allocations) {
	lut := specialBytes(options)
	fp := firstPass{
		text:          text,
		tree:          newTree(max(128, len(text)/32)),
		beginListItem: -1,
		allocs:        allocations{refdefs: map[string]linkDef{}},
		options:       options,
		lookupTable:   &lut,
	}
	return fp.run()
}

func (fp *firstPass) run() (tree, allocations) {
	ix := 0
	for ix < len(fp.text) {
		ix = fp.parseBlock(ix)
	}
	for fp.tree.spineLen() > 0 {
		fp.pop(ix)
	}
	return fp.tree, fp.allocs
}

// parseBlock returns the offset after the block.
func (fp *firstPass) parseBlock(startIx int) int {
	bytes := fp.text
	lineStart := newLineStart(bytes[startIx:])

	i := scanContainers(&fp.tree, &lineStart, true)
	for range fp.tree.spineLen() - i {
		fp.pop(startIx)
	}

	// Process new containers
	for {
		save := lineStart
		outerIndent := lineStart.scanSpaceUpto(4)
		if outerIndent >= 4 {
			lineStart = save
			break
		}
		containerStart := startIx + lineStart.bytesScanned()
		if ch, index, indent, ok := lineStart.scanListMarkerWithIndent(outerIndent); ok {
			afterMarkerIndex := startIx + lineStart.bytesScanned()
			fp.continueList(containerStart-outerIndent, ch, index)
			fp.tree.append(item{
				start: containerStart - outerIndent,
				end:   afterMarkerIndex, // will get updated later if item not empty
				body:  itemBody{kind: bodyListItem, count: indent},
			})
			fp.tree.push()
			if n, ok := scanBlankLine(bytes[afterMarkerIndex:]); ok {
				fp.beginListItem = afterMarkerIndex + n
				return afterMarkerIndex + n
			}
			if fp.options&EnableTasklists != 0 {
				if isChecked, ok := lineStart.scanTaskListMarker(); ok {
					taskListMarker := item{
						start: afterMarkerIndex,
						end:   startIx + lineStart.bytesScanned(),
						body:  itemBody{kind: bodyTaskListMarker, flag: isChecked},
					}
					if n, ok := scanBlankLine(bytes[taskListMarker.end:]); ok {
						end := taskListMarker.end
						fp.tree.append(taskListMarker)
						fp.beginListItem = end + n
						return end + n
					}
					lineStart.scanAllSpace()
					ix := startIx + lineStart.bytesScanned()
					return fp.parseParagraph(ix, &taskListMarker)
				}
			}
		} else if lineStart.scanBlockquoteMarker() {
			fp.finishList(startIx)
			fp.tree.append(item{
				start: containerStart,
				end:   0, // will get set later
				body:  itemBody{kind: bodyBlockQuote},
			})
			fp.tree.push()
		} else {
			lineStart = save
			break
		}
	}

	ix := startIx + lineStart.bytesScanned()

	if n, ok := scanBlankLine(bytes[ix:]); ok {
		if nodeIx := fp.tree.peekUp(); nodeIx != 0 {
			body := &fp.tree.nodes[nodeIx].item.body
			switch {
			case body.kind == bodyBlockQuote:
			case body.kind == bodyListItem && fp.beginListItem >= 0:
				fp.lastLineBlank = true
				// This is a blank list item. While the list itself can be continued no matter
				// how many blank lines there are between this one and the next one, it cannot
				// nest anything else, so its indentation should not be subtracted from the
				// line start.
				body.count = 0
			default:
				fp.lastLineBlank = true
			}
		} else {
			fp.lastLineBlank = true
		}
		return ix + n
	}

	// Save `remaining_space` here to avoid needing to backtrack `lineStart` for HTML blocks
	remainingSpace := lineStart.remainingSpace()

	indent := lineStart.scanSpaceUpto(4)
	if indent == 4 {
		fp.finishList(startIx)
		ix := startIx + lineStart.bytesScanned()
		remainingSpace := lineStart.remainingSpace()
		return fp.parseIndentedCodeBlock(ix, remainingSpace)
	}

	ix = startIx + lineStart.bytesScanned()

	// metadata blocks cannot be indented
	if indent == 0 {
		if _, ch, ok := scanMetadataBlock(bytes[ix:], fp.options&EnableYAMLStyleMetadataBlocks != 0); ok {
			fp.finishList(startIx)
			return fp.parseMetadataBlock(ix, ch)
		}
	}

	// HTML Blocks
	if bytes[ix] == '<' {
		// Types 1-5 are all detected by one function and all end with the same pattern
		if htmlEndTag, ok := getHTMLEndTag(bytes[ix+1:]); ok {
			fp.finishList(startIx)
			return fp.parseHTMLBlockType1To5(ix, htmlEndTag, remainingSpace, indent)
		}

		// Detect type 6
		if startsHTMLBlockType6(bytes[ix+1:]) {
			fp.finishList(startIx)
			return fp.parseHTMLBlockType6Or7(ix, remainingSpace, indent)
		}

		// Detect type 7
		if scanHTMLType7(bytes[ix:]) {
			fp.finishList(startIx)
			return fp.parseHTMLBlockType6Or7(ix, remainingSpace, indent)
		}
	}

	if n, _, ok := scanHrule(bytes[ix:]); ok {
		fp.finishList(startIx)
		return fp.parseHrule(n, ix)
	}

	if atxSize, ok := scanATXHeading(bytes[ix:]); ok {
		fp.finishList(startIx)
		return fp.parseATXHeading(ix, atxSize)
	}

	if n, fenceCh, ok := scanCodeFence(bytes[ix:]); ok {
		fp.finishList(startIx)
		return fp.parseFencedCodeBlock(ix, indent, fenceCh, n)
	}

	// parse refdef
	for {
		bytecount, label, def, ok := fp.parseRefdefTotal(startIx + lineStart.bytesScanned())
		if !ok {
			break
		}
		key := foldCase(label)
		if _, exists := fp.allocs.refdefs[key]; !exists {
			fp.allocs.refdefs[key] = def
		}
		containerStart := startIx + lineStart.bytesScanned()
		ix := containerStart + bytecount
		// Refdefs act as if they were contained within a paragraph, for purposes of lazy
		// continuations.
		if nl, ok := scanBlankLine(bytes[ix:]); ok {
			ix += nl
		} else {
			fp.finishList(startIx)
			return ix
		}
		if lazyLineStart, ok := fp.scanNextLineOrLazyContinuation(bytes[ix:]); ok {
			lineStart = lazyLineStart
			startIx = ix
		} else {
			fp.finishList(startIx)
			return ix
		}
	}

	ix = startIx + lineStart.bytesScanned()

	return fp.parseParagraph(ix, nil)
}

// scanNextLineOrLazyContinuation is called at the end of a line. When the next line continues
// the current paragraph-like block, it returns the lineStart of the new line.
func (fp *firstPass) scanNextLineOrLazyContinuation(bytes string) (lineStart, bool) {
	ls := newLineStart(bytes)
	treePosition := scanContainers(&fp.tree, &ls, false)
	currentContainer := treePosition == fp.tree.spineLen()
	if !ls.scanSpace(4) && fp.scanParagraphInterrupt(fp.text[len(fp.text)-len(bytes)+ls.bytesScanned():], currentContainer) {
		return lineStart{}, false
	}
	if _, blank := scanBlankLine(bytes[ls.bytesScanned():]); blank {
		return lineStart{}, false
	}
	ls.scanAllSpace()
	return ls, true
}

// parseTable returns the offset of the first line after the table. The current focus is a
// table element, and the table header matches the separator line.
func (fp *firstPass) parseTable(tableCols, headStart, bodyStart int) (int, bool) {
	// filled empty cells are limited to protect against quadratic growth
	missingEmptyCells := 0
	// parse header. this shouldn't fail because we made sure the table header is ok
	_, theadIx, ok := fp.parseTableRowInner(headStart, tableCols, &missingEmptyCells)
	if !ok {
		return 0, false
	}
	fp.tree.nodes[theadIx].item.body.kind = bodyTableHead

	// parse body
	ix := bodyStart
	for {
		nextIx, _, ok := fp.parseTableRow(ix, tableCols, &missingEmptyCells)
		if !ok {
			break
		}
		ix = nextIx
	}

	fp.pop(ix)
	return ix, true
}

// parseTableRowInner is called when containers are taken care of. It returns the bytes scanned
// and the row index.
func (fp *firstPass) parseTableRowInner(ix, rowCells int, missingEmptyCells *int) (int, treeIndex, bool) {
	// Limit to prevent a malicious input from causing a denial of service.
	const maxAutocompletedCells = 1 << 18

	bytes := fp.text
	cells := 0
	finalCellIx := 0

	oldCur := fp.tree.cur
	rowIx := fp.tree.append(item{
		start: ix,
		end:   0, // set at end of this function
		body:  itemBody{kind: bodyTableRow},
	})
	fp.tree.push()

	for {
		ix += scanCh(bytes[ix:], '|')
		startIx := ix
		ix += scanWhitespaceNoNL(bytes[ix:])

		if eolBytes, ok := scanEOL(bytes[ix:]); ok {
			ix += eolBytes
			break
		}

		cellIx := fp.tree.append(item{
			start: startIx,
			end:   ix,
			body:  itemBody{kind: bodyTableCell},
		})
		fp.tree.push()
		nextIx, _ := fp.parseLine(ix, tableActive)

		fp.tree.nodes[cellIx].item.end = nextIx
		fp.tree.pop()

		ix = nextIx
		cells++

		if cells == rowCells {
			finalCellIx = cellIx
		}
	}

	if oldCur != 0 && cells == 0 {
		fp.pop(ix)
		fp.tree.nodes[oldCur].next = 0
		return 0, 0, false
	}

	// fill empty cells if needed
	for range rowCells - cells {
		if *missingEmptyCells >= maxAutocompletedCells {
			return 0, 0, false
		}
		*missingEmptyCells++
		fp.tree.append(item{
			start: ix,
			end:   ix,
			body:  itemBody{kind: bodyTableCell},
		})
	}

	// drop excess cells
	if finalCellIx != 0 {
		fp.tree.nodes[finalCellIx].next = 0
	}

	fp.pop(ix)

	return ix, rowIx, true
}

// parseTableRow returns the first offset after the row and the tree index of the row.
func (fp *firstPass) parseTableRow(ix, rowCells int, missingEmptyCells *int) (int, treeIndex, bool) {
	bytes := fp.text
	ls := newLineStart(bytes[ix:])
	treePosition := scanContainers(&fp.tree, &ls, false)
	currentContainer := treePosition == fp.tree.spineLen()
	if !currentContainer {
		return 0, 0, false
	}
	ls.scanAllSpace()
	ix += ls.bytesScanned()
	if scanParagraphInterruptNoTable(fp.text[ix:], currentContainer, &fp.tree) {
		return 0, 0, false
	}

	return fp.parseTableRowInner(ix, rowCells, missingEmptyCells)
}

// parseParagraph returns the offset of the line start after the paragraph.
func (fp *firstPass) parseParagraph(startIx int, tasklistMarker *item) int {
	fp.finishList(startIx)
	nodeIx := fp.tree.append(item{
		start: startIx,
		end:   0, // will get set later
		body:  itemBody{kind: bodyParagraph},
	})
	fp.tree.push()

	if tasklistMarker != nil {
		fp.tree.append(*tasklistMarker)
	}

	bytes := fp.text
	ix := startIx
	for {
		scanMode := tableDisabled
		if fp.options&EnableTables != 0 && ix == startIx {
			scanMode = tableScan
		}
		nextIx, brk := fp.parseLine(ix, scanMode)

		// break out when we find a table
		if brk != nil && brk.body.kind == bodyTable {
			alignmentIx := brk.body.ix
			tableCols := len(fp.allocs.alignments[alignmentIx])
			fp.tree.nodes[nodeIx].item.body = itemBody{kind: bodyTable, ix: alignmentIx}
			// this clears out any stuff we may have appended
			fp.tree.nodes[nodeIx].child = 0
			fp.tree.pop()
			fp.tree.push()
			if ix, ok := fp.parseTable(tableCols, ix, nextIx); ok {
				return ix
			}
		}

		ix = nextIx
		ls := newLineStart(bytes[ix:])
		treePosition := scanContainers(&fp.tree, &ls, false)
		currentContainer := treePosition == fp.tree.spineLen()
		trailingBackslashPos := -1
		if brk != nil && brk.body.kind == bodyHardBreak && brk.body.flag && bytes[brk.start] == '\\' {
			trailingBackslashPos = brk.start
		}
		if !ls.scanSpace(4) {
			ixNew := ix + ls.bytesScanned()
			if currentContainer {
				if ixSetext, ok := fp.parseSetextHeading(ixNew, nodeIx, trailingBackslashPos >= 0); ok {
					if pos := trailingBackslashPos; pos >= 0 {
						fp.tree.appendText(pos, pos+1, false)
					}
					fp.pop(ixSetext)
					return ixSetext
				}
			}
			// first check for non-empty lists, then for other interrupts
			suffix := fp.text[ixNew:]
			if fp.scanParagraphInterrupt(suffix, currentContainer) {
				if pos := trailingBackslashPos; pos >= 0 {
					fp.tree.appendText(pos, pos+1, false)
				}
				break
			}
		}
		ls.scanAllSpace()
		if ls.isAtEOL() {
			if pos := trailingBackslashPos; pos >= 0 {
				fp.tree.appendText(pos, pos+1, false)
			}
			break
		}
		ix = nextIx + ls.bytesScanned()
		if brk != nil {
			fp.tree.append(*brk)
		}
	}

	fp.pop(ix)
	return ix
}

// parseSetextHeading returns the end of the setext heading on success.
func (fp *firstPass) parseSetextHeading(ix int, nodeIx treeIndex, hasTrailingContent bool) (int, bool) {
	bytes := fp.text
	n, level, ok := scanSetextHeading(bytes[ix:])
	if !ok {
		return 0, false
	}

	if curIx := fp.tree.cur; curIx != 0 {
		parentIx := fp.tree.peekUp()
		headerStart := fp.tree.nodes[parentIx].item.start
		// The parent's end might be zero at this point. Use the end position of the current
		// node (the last known child of the parent) instead.
		contentEnd := fp.tree.nodes[curIx].item.end

		// strip trailing whitespace
		newEnd := contentEnd
		if !hasTrailingContent {
			trailingWS := scanRevWhile(bytes[headerStart:contentEnd], isASCIIWhitespaceNoNL)
			newEnd = contentEnd - trailingWS
		}
		fp.tree.nodes[curIx].item.end = newEnd
	}

	fp.tree.nodes[nodeIx].item.body = itemBody{kind: bodyHeading, count: level}
	return ix + n, true
}

// parseLine parses a line of input, appending text and items to the tree. It returns the index
// after the line and an item representing the break.
func (fp *firstPass) parseLine(start int, mode tableParseMode) (int, *item) {
	bytes := fp.text
	bytesLen := len(bytes)
	pipes := 0
	lastPipeIx := start
	beginText := start
	backslashEscaped := false

	finalIx := bytesLen
	var brk *item
	breakAt := func(ix int, it *item) {
		finalIx = ix
		brk = it
	}

	ix := start
scan:
	for ; ix < bytesLen; ix++ {
		b := bytes[ix]
		if !fp.lookupTable[b] {
			continue
		}
		switch b {
		case '\n', '\r':
			if mode == tableActive {
				breakAt(ix, nil)
				break scan
			}

			i := ix
			eolBytes, _ := scanEOL(bytes[ix:])

			endIx := ix + eolBytes
			trailingBackslashes := scanRevWhile(bytes[:ix], func(b byte) bool { return b == '\\' })
			if trailingBackslashes%2 == 1 && endIx < bytesLen {
				i--
				fp.tree.appendText(beginText, i, backslashEscaped)
				backslashEscaped = false
				breakAt(endIx, &item{start: i, end: endIx, body: itemBody{kind: bodyHardBreak, flag: true}})
				break scan
			}

			if mode == tableScan && pipes > 0 {
				// check if we may be parsing a table
				nextLineIx := ix + eolBytes
				ls := newLineStart(bytes[nextLineIx:])
				if scanContainers(&fp.tree, &ls, false) == fp.tree.spineLen() {
					tableHeadIx := nextLineIx + ls.bytesScanned()
					tableHeadBytes, alignment := scanTableHead(bytes[tableHeadIx:])

					if tableHeadBytes > 0 {
						// computing header count from number of pipes
						headerCount := countHeaderCols(bytes, pipes, start, lastPipeIx)

						// make sure they match the number of columns we find in separator line
						if len(alignment) == headerCount {
							alignmentIx := fp.allocs.allocateAlignment(alignment)
							endIx := tableHeadIx + tableHeadBytes
							breakAt(endIx, &item{start: i, end: endIx, body: itemBody{kind: bodyTable, ix: alignmentIx}})
							break scan
						}
					}
				}
			}

			trailingWhitespace := scanRevWhile(bytes[:ix], isASCIIWhitespaceNoNL)
			if trailingWhitespace >= 2 {
				i -= trailingWhitespace
				fp.tree.appendText(beginText, i, backslashEscaped)
				backslashEscaped = false
				breakAt(endIx, &item{start: i, end: endIx, body: itemBody{kind: bodyHardBreak}})
				break scan
			}

			fp.tree.appendText(beginText, ix-trailingWhitespace, backslashEscaped)
			backslashEscaped = false

			breakAt(endIx, &item{start: i, end: endIx, body: itemBody{kind: bodySoftBreak}})
			break scan
		case '\\':
			if ix+1 < bytesLen && isASCIIPunctuation(bytes[ix+1]) {
				fp.tree.appendText(beginText, ix, backslashEscaped)
				if bytes[ix+1] == '`' {
					count := 1 + scanChRepeat(bytes[ix+2:], '`')
					fp.tree.append(item{
						start: ix + 1,
						end:   ix + count + 1,
						body:  itemBody{kind: bodyMaybeCode, count: count, flag: true},
					})
					beginText = ix + 1 + count
					backslashEscaped = false
					ix += count
				} else if bytes[ix+1] == '|' && mode == tableActive {
					// Backslash escaped pipes in tables aren't "real" backslash escapes: the
					// tree is built as if they were stripped out in a separate pass.
					beginText = ix + 1
					backslashEscaped = false
					ix++
				} else if ix+2 < bytesLen && bytes[ix+1] == '\\' && bytes[ix+2] == '|' && mode == tableActive {
					// To parse `\\|`, discard the backslashes and parse the `|` that follows it.
					beginText = ix + 2
					backslashEscaped = true
					ix += 2
				} else {
					beginText = ix + 1
					backslashEscaped = true
					ix++
				}
			}
		case '*', '_', '~':
			c := b
			stringSuffix := fp.text[ix:]
			count := 1 + scanChRepeat(stringSuffix[1:], c)
			canOpen := delimRunCanOpen(fp.text[start:], stringSuffix, count, ix-start, mode)
			canClose := delimRunCanClose(fp.text[start:], stringSuffix, count, ix-start, mode)
			isValidSeq := c != '~' || count <= 2

			if (canOpen || canClose) && isValidSeq {
				fp.tree.appendText(beginText, ix, backslashEscaped)
				backslashEscaped = false
				for i := range count {
					fp.tree.append(item{
						start: ix + i,
						end:   ix + i + 1,
						body:  itemBody{kind: bodyMaybeEmphasis, count: count - i, canOpen: canOpen, canClose: canClose},
					})
				}
				beginText = ix + count
			}
			ix += count - 1
		case '`':
			fp.tree.appendText(beginText, ix, backslashEscaped)
			backslashEscaped = false
			count := 1 + scanChRepeat(bytes[ix+1:], '`')
			fp.tree.append(item{
				start: ix,
				end:   ix + count,
				body:  itemBody{kind: bodyMaybeCode, count: count},
			})
			beginText = ix + count
			ix += count - 1
		case '<':
			if ix+1 < bytesLen && bytes[ix+1] == '\\' {
				continue
			}
			fp.tree.appendText(beginText, ix, backslashEscaped)
			backslashEscaped = false
			fp.tree.append(item{start: ix, end: ix + 1, body: itemBody{kind: bodyMaybeHTML}})
			beginText = ix + 1
		case '!':
			if ix+1 < bytesLen && bytes[ix+1] == '[' {
				fp.tree.appendText(beginText, ix, backslashEscaped)
				backslashEscaped = false
				fp.tree.append(item{start: ix, end: ix + 2, body: itemBody{kind: bodyMaybeImage}})
				beginText = ix + 2
				ix++
			}
		case '[':
			fp.tree.appendText(beginText, ix, backslashEscaped)
			backslashEscaped = false
			fp.tree.append(item{start: ix, end: ix + 1, body: itemBody{kind: bodyMaybeLinkOpen}})
			beginText = ix + 1
		case ']':
			fp.tree.appendText(beginText, ix, backslashEscaped)
			backslashEscaped = false
			fp.tree.append(item{start: ix, end: ix + 1, body: itemBody{kind: bodyMaybeLinkClose, flag: true}})
			beginText = ix + 1
		case '&':
			if n, value, ok := scanEntity(bytes[ix:]); ok {
				fp.tree.appendText(beginText, ix, backslashEscaped)
				backslashEscaped = false
				fp.tree.append(item{
					start: ix,
					end:   ix + n,
					body:  itemBody{kind: bodySynthesizeText, ix: fp.allocs.allocateCow(value)},
				})
				beginText = ix + n
				ix += n - 1
			}
		case '|':
			if ix != 0 && bytes[ix-1] == '\\' {
				continue
			}
			if mode == tableActive {
				breakAt(ix, nil)
				break scan
			}
			lastPipeIx = ix
			pipes++
		}
	}
	if brk == nil {
		trailingWhitespace := scanRevWhile(bytes[beginText:finalIx], isASCIIWhitespaceNoNL)
		// need to close text at eof
		fp.tree.appendText(beginText, finalIx-trailingWhitespace, backslashEscaped)
	}
	return finalIx, brk
}

// parseHTMLBlockType1To5 is called at the beginning of an HTML block of type 1 to 5. It finds
// the end of the block, adding the block and its lines to the tree. htmlEndTag must be found on
// a line to end the block.
func (fp *firstPass) parseHTMLBlockType1To5(startIx int, htmlEndTag string, remainingSpace, indent int) int {
	fp.tree.append(item{start: startIx, end: 0, body: itemBody{kind: bodyHTMLBlock}})
	fp.tree.push()

	bytes := fp.text
	ix := startIx
	var endIx int
	for {
		lineStartIx := ix
		ix += scanNextline(bytes[ix:])
		fp.appendHTMLLine(max(remainingSpace, indent), lineStartIx, ix)

		ls := newLineStart(bytes[ix:])
		nContainers := scanContainers(&fp.tree, &ls, false)
		if nContainers < fp.tree.spineLen() {
			endIx = ix
			break
		}

		if strings.Contains(fp.text[lineStartIx:ix], htmlEndTag) {
			endIx = ix
			break
		}

		nextLineIx := ix + ls.bytesScanned()
		if nextLineIx == len(fp.text) {
			endIx = nextLineIx
			break
		}
		ix = nextLineIx
		remainingSpace = ls.remainingSpace()
		indent = 0
	}
	fp.pop(endIx)
	return ix
}

// parseHTMLBlockType6Or7 is called at the beginning of an HTML block of type 6 or 7. It
// consumes lines until there is a blank line.
func (fp *firstPass) parseHTMLBlockType6Or7(startIx, remainingSpace, indent int) int {
	fp.tree.append(item{start: startIx, end: 0, body: itemBody{kind: bodyHTMLBlock}})
	fp.tree.push()

	bytes := fp.text
	ix := startIx
	var endIx int
	for {
		lineStartIx := ix
		ix += scanNextline(bytes[ix:])
		fp.appendHTMLLine(max(remainingSpace, indent), lineStartIx, ix)

		ls := newLineStart(bytes[ix:])
		nContainers := scanContainers(&fp.tree, &ls, false)
		if nContainers < fp.tree.spineLen() || ls.isAtEOL() {
			endIx = ix
			break
		}

		nextLineIx := ix + ls.bytesScanned()
		if _, blank := scanBlankLine(bytes[nextLineIx:]); nextLineIx == len(fp.text) || blank {
			endIx = nextLineIx
			break
		}
		ix = nextLineIx
		remainingSpace = ls.remainingSpace()
		indent = 0
	}
	fp.pop(endIx)
	return ix
}

func (fp *firstPass) parseIndentedCodeBlock(startIx, remainingSpace int) int {
	fp.tree.append(item{start: startIx, end: 0, body: itemBody{kind: bodyIndentCodeBlock}})
	fp.tree.push()
	bytes := fp.text
	lastNonblankChild := 0
	lastNonblankIx := 0
	endIx := 0
	fp.lastLineBlank = false

	ix := startIx
	for {
		lineStartIx := ix
		ix += scanNextline(bytes[ix:])
		fp.appendCodeText(remainingSpace, lineStartIx, ix)

		if !fp.lastLineBlank {
			lastNonblankChild = fp.tree.cur
			lastNonblankIx = ix
			endIx = ix
		}

		ls := newLineStart(bytes[ix:])
		nContainers := scanContainers(&fp.tree, &ls, false)
		if nContainers < fp.tree.spineLen() || !(ls.scanSpace(4) || ls.isAtEOL()) {
			break
		}
		nextLineIx := ix + ls.bytesScanned()
		if nextLineIx == len(fp.text) {
			break
		}
		ix = nextLineIx
		remainingSpace = ls.remainingSpace()
		_, fp.lastLineBlank = scanBlankLine(bytes[ix:])
	}

	// Trim trailing blank lines.
	if child := lastNonblankChild; child != 0 {
		fp.tree.nodes[child].next = 0
		fp.tree.nodes[child].item.end = lastNonblankIx
	}
	fp.pop(endIx)
	return ix
}

func (fp *firstPass) parseFencedCodeBlock(startIx, indent int, fenceCh byte, nFenceChar int) int {
	bytes := fp.text
	infoStart := startIx + nFenceChar
	infoStart += scanWhitespaceNoNL(bytes[infoStart:])
	ix := infoStart + scanNextline(bytes[infoStart:])
	infoEnd := ix - scanRevWhile(bytes[infoStart:ix], isASCIIWhitespace)
	infoString := unescape(fp.text[infoStart:infoEnd], fp.tree.isInTable())
	fp.tree.append(item{
		start: startIx,
		end:   0, // will get set later
		body:  itemBody{kind: bodyFencedCodeBlock, ix: fp.allocs.allocateCow(infoString)},
	})
	fp.tree.push()
	for {
		ls := newLineStart(bytes[ix:])
		nContainers := scanContainers(&fp.tree, &ls, false)
		if nContainers < fp.tree.spineLen() {
			// this line will get parsed again as not being part of the code
			fp.pop(ix)
			return ix
		}
		ls.scanSpace(indent)
		closeLineStart := ls
		if !closeLineStart.scanSpace(4 - indent) {
			closeIx := ix + closeLineStart.bytesScanned()
			if n, ok := scanClosingCodeFence(bytes[closeIx:], fenceCh, nFenceChar); ok {
				ix = closeIx + n
				fp.pop(ix)
				// try to read trailing whitespace or it will register as a completely blank line
				n, _ := scanBlankLine(bytes[ix:])
				return ix + n
			}
		}
		remainingSpace := ls.remainingSpace()
		ix += ls.bytesScanned()
		nextIx := ix + scanNextline(bytes[ix:])
		fp.appendCodeText(remainingSpace, ix, nextIx)
		ix = nextIx
	}
}

func (fp *firstPass) parseMetadataBlock(startIx int, metadataBlockCh byte) int {
	bytes := fp.text
	// 3 delimiter characters
	ix := startIx + 3 + scanNextline(bytes[startIx+3:])
	fp.tree.append(item{start: startIx, end: 0, body: itemBody{kind: bodyMetadataBlock}})
	fp.tree.push()
	for {
		ls := newLineStart(bytes[ix:])
		nContainers := scanContainers(&fp.tree, &ls, false)
		if nContainers < fp.tree.spineLen() {
			break
		}
		if _, spaces := calcIndent(bytes[ix:], 4); spaces == 0 {
			if n, ok := scanClosingMetadataBlock(bytes[ix:], metadataBlockCh); ok {
				ix += n
				break
			}
		}
		remainingSpace := ls.remainingSpace()
		ix += ls.bytesScanned()
		nextIx := ix + scanNextline(bytes[ix:])
		fp.appendCodeText(remainingSpace, ix, nextIx)
		ix = nextIx
	}

	fp.pop(ix)

	// try to read trailing whitespace or it will register as a completely blank line
	n, _ := scanBlankLine(bytes[ix:])
	return ix + n
}

func (fp *firstPass) appendCodeText(remainingSpace, start, end int) {
	if remainingSpace > 0 {
		cowIx := fp.allocs.allocateCow("   "[:remainingSpace])
		fp.tree.append(item{start: start, end: start, body: itemBody{kind: bodySynthesizeText, ix: cowIx}})
	}
	if fp.text[end-2] == '\r' {
		// Normalize CRLF to LF
		fp.tree.appendText(start, end-2, false)
		fp.tree.appendText(end-1, end, false)
	} else {
		fp.tree.appendText(start, end, false)
	}
}

// appendHTMLLine appends a line of HTML to the tree.
func (fp *firstPass) appendHTMLLine(remainingSpace, start, end int) {
	if remainingSpace > 0 {
		cowIx := fp.allocs.allocateCow("   "[:remainingSpace])
		fp.tree.append(item{start: start, end: start, body: itemBody{kind: bodySynthesizeText, ix: cowIx}})
	}
	if fp.text[end-2] == '\r' {
		// Normalize CRLF to LF
		fp.tree.append(item{start: start, end: end - 2, body: itemBody{kind: bodyHTML}})
		fp.tree.append(item{start: end - 1, end: end, body: itemBody{kind: bodyHTML}})
	} else {
		fp.tree.append(item{start: start, end: end, body: itemBody{kind: bodyHTML}})
	}
}

// pop pops a container, setting its end.
func (fp *firstPass) pop(ix int) {
	curIx := fp.tree.pop()
	fp.tree.nodes[curIx].item.end = ix
	if body := fp.tree.nodes[curIx].item.body; body.kind == bodyList && body.listFlags&listIsTight != 0 {
		surgerizeTightList(&fp.tree, curIx)
		fp.beginListItem = -1
	}
}

// finishList closes a list if it's open. It also sets the list loose if the last line was
// blank, and ends the current list if it's a lone, empty item.
func (fp *firstPass) finishList(ix int) {
	fp.finishEmptyListItem()
	if nodeIx := fp.tree.peekUp(); nodeIx != 0 {
		if fp.tree.nodes[nodeIx].item.body.kind == bodyList {
			fp.pop(ix)
		}
	}
	if fp.lastLineBlank {
		if nodeIx := fp.tree.peekGrandparent(); nodeIx != 0 {
			if body := &fp.tree.nodes[nodeIx].item.body; body.kind == bodyList {
				body.listFlags &^= listIsTight
			}
		}
		fp.lastLineBlank = false
	}
}

func (fp *firstPass) finishEmptyListItem() {
	if beginListItem := fp.beginListItem; beginListItem >= 0 {
		if fp.lastLineBlank {
			// A list item can begin with at most one blank line.
			if nodeIx := fp.tree.peekUp(); nodeIx != 0 {
				if fp.tree.nodes[nodeIx].item.body.kind == bodyListItem {
					fp.pop(beginListItem)
				}
			}
		}
	}
	fp.beginListItem = -1
}

// continueList continues an existing list or starts a new one if there's not an open list that
// matches.
func (fp *firstPass) continueList(start int, ch byte, index uint64) {
	fp.finishEmptyListItem()
	if nodeIx := fp.tree.peekUp(); nodeIx != 0 {
		if body := &fp.tree.nodes[nodeIx].item.body; body.kind == bodyList {
			if body.listChar == ch {
				if fp.lastLineBlank {
					body.listFlags &^= listIsTight
					fp.lastLineBlank = false
				}
				return
			}
		}
		fp.finishList(start)
	}
	fp.tree.append(item{
		start: start,
		end:   0, // will get set later
		body:  itemBody{kind: bodyList, listFlags: listIsTight, listChar: ch, listStart: index},
	})
	fp.tree.push()
	fp.lastLineBlank = false
}

// parseHrule parses a thematic break and returns the index of the start of the next line.
func (fp *firstPass) parseHrule(hruleSize, ix int) int {
	fp.tree.append(item{start: ix, end: ix + hruleSize, body: itemBody{kind: bodyRule}})
	return ix + hruleSize
}

// parseATXHeading parses an ATX heading and returns the index of the start of the next line.
func (fp *firstPass) parseATXHeading(start, atxLevel int) int {
	ix := start
	headingIx := fp.tree.append(item{
		start: start,
		end:   0,                        // set later
		body:  itemBody{kind: bodyRoot}, // set later
	})
	ix += atxLevel
	// next char is space or eol (guaranteed by scanATXHeading)
	bytes := fp.text
	if eolBytes, ok := scanEOL(bytes[ix:]); ok {
		fp.tree.nodes[headingIx].item.end = ix + eolBytes
		fp.tree.nodes[headingIx].item.body = itemBody{kind: bodyHeading, count: atxLevel}
		return ix + eolBytes
	}
	// skip leading spaces
	ix += scanWhitespaceNoNL(bytes[ix:])

	// now handle the header text
	headerStart := ix
	headerNodeIdx := fp.tree.push() // so that we can set the endpoint later

	lineIx, lineBrk := fp.parseLine(ix, tableDisabled)
	ix = lineIx
	// Backslash at end is actually hard line break
	if lineBrk != nil && lineBrk.body.kind == bodyHardBreak && lineBrk.body.flag {
		fp.tree.appendText(lineBrk.start, lineBrk.end, false)
	}
	end, contentEnd := ix, ix
	fp.tree.nodes[headerNodeIdx].item.end = end

	// remove trailing matter from header text
	emptyTextNode := false
	if curIx := fp.tree.cur; curIx != 0 {
		// remove closing of the ATX heading
		headerText := bytes[headerStart:contentEnd]
		limit := len(headerText) - scanRevWhile(headerText, func(b byte) bool { return b == '\n' || b == '\r' || b == ' ' })
		closer := limit - scanRevWhile(headerText[:limit], func(b byte) bool { return b == '#' })
		if closer == 0 {
			limit = closer
		} else {
			spaces := scanRevWhile(headerText[:closer], func(b byte) bool { return b == ' ' })
			if spaces > 0 {
				limit = closer - spaces
			}
		}
		// if text is only spaces, then remove them
		fp.tree.nodes[curIx].item.end = limit + headerStart

		// limit = 0 when text is empty after removing spaces
		if limit == 0 {
			emptyTextNode = true
		}
	}

	if emptyTextNode {
		fp.tree.removeNode()
	} else {
		fp.tree.pop()
	}
	fp.tree.nodes[headingIx].item.body = itemBody{kind: bodyHeading, count: atxLevel}

	return end
}

// parseRefdefLabel tries to parse a reference label, which can be interrupted by new blocks.
// On success, it returns the number of bytes of the label and the label itself.
func (fp *firstPass) parseRefdefLabel(start int) (int, string, bool) {
	return scanLinkLabelRest(fp.text[start:], func(bytes string) (int, bool) {
		ls := newLineStart(bytes)
		treePosition := scanContainers(&fp.tree, &ls, false)
		currentContainer := treePosition == fp.tree.spineLen()
		if ls.scanSpace(4) {
			return ls.bytesScanned(), true
		}
		bytesScanned := ls.bytesScanned()
		off := len(fp.text) - len(bytes) + bytesScanned
		suffix := fp.text[off:]
		if fp.scanParagraphInterrupt(suffix, currentContainer) {
			return 0, false
		}
		if _, _, setext := scanSetextHeading(suffix); currentContainer && setext {
			return 0, false
		}
		return bytesScanned, true
	}, fp.tree.isInTable())
}

// parseRefdefTotal returns the number of bytes scanned, the label and the definition.
func (fp *firstPass) parseRefdefTotal(start int) (int, string, linkDef, bool) {
	bytes := fp.text[start:]
	if len(bytes) == 0 || bytes[0] != '[' {
		return 0, "", linkDef{}, false
	}
	i, label, ok := fp.parseRefdefLabel(start + 1)
	if !ok {
		return 0, "", linkDef{}, false
	}
	i++
	if i >= len(bytes) || bytes[i] != ':' {
		return 0, "", linkDef{}, false
	}
	i++
	bytecount, def, ok := fp.scanRefdef(start + i)
	if !ok {
		return 0, "", linkDef{}, false
	}
	return bytecount + i, label, def, true
}

// scanRefdefSpace returns the new index and the number of newlines.
func (fp *firstPass) scanRefdefSpace(bytes string, i int) (int, int, bool) {
	newlines := 0
	for {
		i += scanWhitespaceNoNL(bytes[i:])
		eolBytes, ok := scanEOL(bytes[i:])
		if !ok {
			break
		}
		i += eolBytes
		newlines++
		if newlines > 1 {
			return 0, 0, false
		}
		ls := newLineStart(bytes[i:])
		treePosition := scanContainers(&fp.tree, &ls, false)
		currentContainer := treePosition == fp.tree.spineLen()
		if !ls.scanSpace(4) {
			suffix := fp.text[i+ls.bytesScanned():]
			if fp.scanParagraphInterrupt(suffix, currentContainer) {
				return 0, 0, false
			}
			if _, _, setext := scanSetextHeading(suffix); setext {
				return 0, 0, false
			}
		}
		i += ls.bytesScanned()
	}
	return i, newlines, true
}

// scanRefdefTitle returns the byte length and the title.
func (fp *firstPass) scanRefdefTitle(text string) (int, string, bool) {
	bytes := text
	if len(bytes) == 0 {
		return 0, "", false
	}
	var closingDelim byte
	switch bytes[0] {
	case '\'':
		closingDelim = '\''
	case '"':
		closingDelim = '"'
	case '(':
		closingDelim = ')'
	default:
		return 0, "", false
	}
	bytecount := 1
	linestart := 1

	var linebuf *strings.Builder

	for bytecount < len(bytes) {
		c := bytes[bytecount]
		switch {
		case c == '(' && closingDelim == ')':
			// a title in parentheses can include a ( or ) only if it is backslash-escaped.
			return 0, "", false
		case c == '\n' || c == '\r':
			// push text to line buffer, to strip the block formatting
			if linebuf == nil {
				linebuf = &strings.Builder{}
			}
			linebuf.WriteString(text[linestart:bytecount])
			linebuf.WriteByte('\n') // normalize line breaks
			// skip line break
			bytecount++
			if c == '\r' && bytecount < len(bytes) && bytes[bytecount] == '\n' {
				bytecount++
			}
			ls := newLineStart(bytes[bytecount:])
			treePosition := scanContainers(&fp.tree, &ls, false)
			currentContainer := treePosition == fp.tree.spineLen()
			if !ls.scanSpace(4) {
				suffix := text[bytecount+ls.bytesScanned():]
				if fp.scanParagraphInterrupt(suffix, currentContainer) {
					return 0, "", false
				}
				if _, _, setext := scanSetextHeading(suffix); setext {
					return 0, "", false
				}
			}
			ls.scanAllSpace()
			bytecount += ls.bytesScanned()
			linestart = bytecount
			if _, blank := scanBlankLine(bytes[bytecount:]); blank {
				// blank line - not allowed
				return 0, "", false
			}
		case c == '\\':
			bytecount++
			if bytecount < len(bytes) && bytes[bytecount] != '\r' && bytes[bytecount] != '\n' {
				bytecount++
			}
		case c == closingDelim:
			if linebuf != nil {
				linebuf.WriteString(text[linestart:bytecount])
				return bytecount + 1, linebuf.String(), true
			}
			return bytecount + 1, text[linestart:bytecount], true
		default:
			bytecount++
		}
	}
	return 0, "", false
}

// scanRefdef returns the number of bytes and the definition. The label of the reference,
// including the colon, has already been scanned.
func (fp *firstPass) scanRefdef(start int) (int, linkDef, bool) {
	bytes := fp.text

	// whitespace between label and url (including up to one newline)
	i, _, ok := fp.scanRefdefSpace(bytes, start)
	if !ok {
		return 0, linkDef{}, false
	}

	// scan link dest
	destLength, dest, ok := scanLinkDest(fp.text, i, linkMaxNestedParens)
	if !ok || destLength == 0 {
		return 0, linkDef{}, false
	}
	dest = unescape(dest, fp.tree.isInTable())
	i += destLength

	// no title
	backupLen := i - start
	backup := linkDef{dest: dest}

	// scan whitespace between dest and label
	newI, newlines, ok := fp.scanRefdefSpace(bytes, i)
	if !ok {
		return backupLen, backup, true
	}
	if i == len(fp.text) {
		newlines++
	}
	if newI == i && newlines == 0 {
		return 0, linkDef{}, false
	}
	if newlines > 1 {
		return backupLen, backup, true
	}
	i = newI

	// scan title. if this fails but newline == 1, return also a refdef without title
	if titleLength, title, ok := fp.scanRefdefTitle(fp.text[i:]); ok {
		i += titleLength
		if _, blank := scanBlankLine(bytes[i:]); blank {
			backup.title = unescape(title, fp.tree.isInTable())
			return i - start, backup, true
		}
	}
	if newlines > 0 {
		return backupLen, backup, true
	}
	return 0, linkDef{}, false
}

// scanParagraphInterrupt checks whether we should break a paragraph on the given input.
func (fp *firstPass) scanParagraphInterrupt(text string, currentContainer bool) bool {
	bytes := text
	if scanParagraphInterruptNoTable(text, currentContainer, &fp.tree) {
		return true
	}
	// pulldown-cmark allows heavy tables, that have a `|` on the header row, to interrupt
	// paragraphs.
	if fp.options&EnableTables == 0 || !strings.HasPrefix(bytes, "|") {
		return false
	}

	// Checking if something's a valid table or not requires looking at two lines.
	// First line, count unescaped pipes.
	pipes := 0
	nextLineIx := 0
	bsesc := false
	lastPipeIx := 0
	for i := 0; i < len(bytes); i++ {
		switch b := bytes[i]; {
		case b == '\\':
			bsesc = true
			continue
		case b == '|' && !bsesc:
			pipes++
			lastPipeIx = i
		case b == '\r' || b == '\n':
			n, _ := scanEOL(bytes[i:])
			nextLineIx = i + n
		}
		if nextLineIx != 0 {
			break
		}
		bsesc = false
	}

	// scanEOL can't return 0, so this can't be zero
	if nextLineIx == 0 {
		return false
	}

	// Scan the table head, and any containing items, since it's on its own line.
	ls := newLineStart(bytes[nextLineIx:])
	if scanContainers(&fp.tree, &ls, false) != fp.tree.spineLen() {
		return false
	}
	tableHeadIx := nextLineIx + ls.bytesScanned()
	tableHeadBytes, alignment := scanTableHead(bytes[tableHeadIx:])

	if tableHeadBytes == 0 {
		return false
	}

	// computing header count from number of pipes
	headerCount := countHeaderCols(bytes, pipes, 0, lastPipeIx)

	// make sure they match the number of columns we find in separator line
	return len(alignment) == headerCount
}

// countHeaderCols computes the number of header columns in a table line from the number of
// dividing pipes that aren't followed or preceded by whitespace.
func countHeaderCols(bytes string, pipes, start, lastPipeIx int) int {
	// was first pipe preceded by whitespace? if so, subtract one
	start += scanWhitespaceNoNL(bytes[start:])
	if bytes[start] == '|' {
		pipes--
	}

	// was last pipe followed by whitespace? if so, sub one
	if _, blank := scanBlankLine(bytes[lastPipeIx+1:]); blank {
		return pipes
	}
	return pipes + 1
}

// scanParagraphInterruptNoTable checks whether we should break a paragraph on the given input.
// Use firstPass.scanParagraphInterrupt in any context that allows tables to interrupt the
// paragraph.
func scanParagraphInterruptNoTable(text string, currentContainer bool, t *tree) bool {
	bytes := text
	if _, ok := scanEOL(bytes); ok {
		return true
	}
	if _, _, ok := scanHrule(bytes); ok {
		return true
	}
	if _, ok := scanATXHeading(bytes); ok {
		return true
	}
	if _, _, ok := scanCodeFence(bytes); ok {
		return true
	}
	if scanBlockquoteStart(bytes) {
		return true
	}
	if ix, delim, index, _, ok := scanListitem(bytes); ok {
		_, blank := scanBlankLine(bytes[ix:])
		// we don't allow interruption by either empty lists or numbered lists starting at an
		// index other than 1
		if !currentContainer || t.isInTable() ||
			(delim == '*' || delim == '-' || delim == '+' || index == 1) && !blank {
			return true
		}
	}
	if strings.HasPrefix(bytes, "<") {
		if _, ok := getHTMLEndTag(bytes[1:]); ok || startsHTMLBlockType6(bytes[1:]) {
			return true
		}
	}
	return false
}

// getHTMLEndTag assumes textBytes is preceded by `<`.
func getHTMLEndTag(textBytes string) (string, bool) {
	beginTags := [...]string{"pre", "style", "script", "textarea"}
	endTags := [...]string{"</pre>", "</style>", "</script>", "</textarea>"}
	for i, begTag := range beginTags {
		tagLen := len(begTag)

		if len(textBytes) < tagLen {
			// begin tags are increasing in size
			break
		}

		if !asciiEqualFold(textBytes[:tagLen], begTag) {
			continue
		}

		// Must either be the end of the line...
		if len(textBytes) == tagLen {
			return endTags[i], true
		}

		// ...or be followed by whitespace, newline, or '>'.
		s := textBytes[tagLen]
		if isASCIIWhitespace(s) || s == '>' {
			return endTags[i], true
		}
	}

	stBeginTags := [...]string{"!--", "?", "![CDATA["}
	stEndTags := [...]string{"-->", "?>", "]]>"}
	for i, begTag := range stBeginTags {
		if strings.HasPrefix(textBytes, begTag) {
			return stEndTags[i], true
		}
	}

	if len(textBytes) > 1 && textBytes[0] == '!' && isASCIIAlpha(textBytes[1]) {
		return ">", true
	}
	return "", false
}

func surgerizeTightList(t *tree, listIx treeIndex) {
	for listItem := t.nodes[listIx].child; listItem != 0; listItem = t.nodes[listItem].next {
		for n := t.nodes[listItem].child; n != 0; n = t.nodes[n].next {
			if t.nodes[n].item.body.kind == bodyParagraph {
				t.nodes[n].item.body.kind = bodyTightParagraph
			}
		}
	}
}

// delimRunCanOpen reports whether the delimiter run starting at ix of s is left-flanking, as
// defined by the CommonMark spec (and isn't intraword for _ delims). suffix is s[ix:].
func delimRunCanOpen(s, suffix string, runLen, ix int, mode tableParseMode) bool {
	if runLen >= len(suffix) {
		return false
	}
	nextChar, _ := utf8.DecodeRuneInString(suffix[runLen:])
	if isWhitespace(nextChar) {
		return false
	}
	if ix == 0 {
		return true
	}
	if mode == tableActive {
		if strings.HasSuffix(s[:ix], "|") && !strings.HasSuffix(s[:ix], `\|`) {
			return true
		}
		if nextChar == '|' {
			return false
		}
	}
	delim := suffix[0]
	// `*` and `~~` can be intraword, `_` and `~` cannot
	if delim == '*' && !isPunctuation(nextChar) {
		return true
	}
	if delim == '~' && runLen > 1 {
		return true
	}
	prevChar, _ := utf8.DecodeLastRuneInString(s[:ix])
	if delim == '~' && prevChar == '~' && !isPunctuation(nextChar) {
		return true
	}

	return isWhitespace(prevChar) || isPunctuation(prevChar)
}

// delimRunCanClose reports whether the delimiter run starting at ix of s is right-flanking, as
// defined by the CommonMark spec (and isn't intraword for _ delims).
func delimRunCanClose(s, suffix string, runLen, ix int, mode tableParseMode) bool {
	if ix == 0 {
		return false
	}
	prevChar, _ := utf8.DecodeLastRuneInString(s[:ix])
	if isWhitespace(prevChar) {
		return false
	}
	if runLen >= len(suffix) {
		return true
	}
	nextChar, _ := utf8.DecodeRuneInString(suffix[runLen:])
	if mode == tableActive {
		if strings.HasSuffix(s[:ix], "|") && !strings.HasSuffix(s[:ix], `\|`) {
			return false
		}
		if nextChar == '|' {
			return true
		}
	}
	delim := suffix[0]
	// `*` and `~~` can be intraword, `_` and `~` cannot
	if (delim == '*' || (delim == '~' && runLen > 1)) && !isPunctuation(prevChar) {
		return true
	}
	if delim == '~' && prevChar == '~' {
		return true
	}

	return isWhitespace(nextChar) || isPunctuation(nextChar)
}

// specialBytes is the set of bytes that parseLine stops at.
func specialBytes(options Options) [256]bool {
	var bytes [256]bool
	for _, b := range []byte{'\n', '\r', '*', '_', '&', '\\', '[', ']', '<', '!', '`'} {
		bytes[b] = true
	}
	if options&EnableTables != 0 {
		bytes['|'] = true
	}
	if options&EnableStrikethrough != 0 {
		bytes['~'] = true
	}
	return bytes
}

// asciiEqualFold compares two strings with ASCII case folding.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}
