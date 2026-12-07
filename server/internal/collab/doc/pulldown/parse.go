package pulldown

// This file ports parse.rs of pulldown-cmark: the inline pass and the event iterator.

// Parse returns what `Parser::new_ext(text, options).into_offset_iter()` yields: the events and
// their byte ranges in text.
func Parse(text string, options Options) ([]Event, []Range) {
	p := newParser(text, options)
	var events []Event
	var ranges []Range
	for {
		event, r, ok := p.next()
		if !ok {
			return events, ranges
		}
		events = append(events, event)
		ranges = append(ranges, r)
	}
}

// parser is the markdown event iterator.
type parser struct {
	text          string
	options       Options
	tree          tree
	allocs        allocations
	htmlScanGuard htmlScanGuard

	// linkRefExpansionLimit bounds how much text link references may copy, to avoid quadratic
	// output for many references to one long definition.
	linkRefExpansionLimit int

	// used by inline passes. store them here for reuse
	inlineStack   inlineStack
	linkStack     linkStack
	wikilinkStack linkStack
	codeDelims    codeDelims
}

func newParser(text string, options Options) *parser {
	t, allocs := runFirstPass(text, options)
	t.reset()
	return &parser{
		text:    text,
		options: options,
		tree:    t,
		allocs:  allocs,
		// always allow 100KiB
		linkRefExpansionLimit: max(len(text), 100_000),
		codeDelims:            codeDelims{inner: map[int][]treeIndex{}},
	}
}

// fetchLinkTypeURLTitle looks up a link label, enforcing linkRefExpansionLimit.
func (p *parser) fetchLinkTypeURLTitle(linkLabel string) (string, string, bool) {
	if p.linkRefExpansionLimit == 0 {
		return "", "", false
	}
	def, ok := p.allocs.refdefs[foldCase(linkLabel)]
	if !ok {
		return "", "", false
	}
	p.linkRefExpansionLimit = max(0, p.linkRefExpansionLimit-(len(def.dest)+len(def.title)))
	return def.dest, def.title, true
}

// handleInline handles inline markup. When the parser encounters any item indicating potential
// inline markup, all inline markup passes are run on the remainder of the chain.
func (p *parser) handleInline() {
	p.handleInlinePass1()
	p.handleEmphasisAndHardBreak()
}

// handleInlinePass1 handles inline HTML, code spans, and links.
func (p *parser) handleInlinePass1() {
	t := &p.tree
	cur := t.cur
	prev := 0

	blockEnd := t.nodes[t.peekUp()].item.end
	blockText := p.text[:blockEnd]

	for cur != 0 {
		curIx := cur
		switch body := t.nodes[curIx].item.body; body.kind {
		case bodyMaybeHTML:
			next := t.nodes[curIx].next
			if next != 0 {
				if ix, uri, linkType, ok := scanAutolink(blockText, t.nodes[next].item.start); ok {
					n := scanNodesToIx(t, next, ix)
					textNode := t.createNode(item{
						start: t.nodes[curIx].item.start + 1,
						end:   ix - 1,
						body:  textBody(false),
					})
					linkIx := p.allocs.allocateLink(link{linkType: linkType, url: uri})
					t.nodes[curIx].item.body = itemBody{kind: bodyLink, ix: linkIx}
					t.nodes[curIx].item.end = ix
					t.nodes[curIx].next = n
					t.nodes[curIx].child = textNode
					prev = cur
					cur = n
					if cur != 0 {
						t.nodes[cur].item.start = max(t.nodes[cur].item.start, ix)
					}
					continue
				}
				if span, ix, ok := p.scanInlineHTML(blockText, t.nodes[next].item.start); ok {
					n := scanNodesToIx(t, next, ix)
					if len(span) > 0 {
						t.nodes[curIx].item.body = itemBody{kind: bodyOwnedInlineHTML, ix: p.allocs.allocateCow(string(span))}
					} else {
						t.nodes[curIx].item.body = itemBody{kind: bodyInlineHTML}
					}
					t.nodes[curIx].item.end = ix
					t.nodes[curIx].next = n
					prev = cur
					cur = n
					if cur != 0 {
						t.nodes[cur].item.start = max(t.nodes[cur].item.start, ix)
					}
					continue
				}
			}
			t.nodes[curIx].item.body = textBody(false)
		case bodyMaybeCode:
			searchCount, precededByBackslash := body.count, body.flag
			if precededByBackslash {
				searchCount--
				if searchCount == 0 {
					t.nodes[curIx].item.body = textBody(false)
					prev = cur
					cur = t.nodes[curIx].next
					continue
				}
			}

			if p.codeDelims.isPopulated() {
				// we have previously scanned all codeblock delimiters, so we can reuse that work
				if scanIx := p.codeDelims.find(curIx, searchCount); scanIx != 0 {
					p.makeCodeSpan(curIx, scanIx, precededByBackslash)
				} else {
					t.nodes[curIx].item.body = textBody(false)
				}
			} else {
				// we haven't previously scanned all codeblock delimiters, so walk the AST
				scan := 0
				if searchCount > 0 {
					scan = t.nodes[curIx].next
				}
				for scan != 0 {
					if delim := t.nodes[scan].item.body; delim.kind == bodyMaybeCode {
						if searchCount == delim.count {
							p.makeCodeSpan(curIx, scan, precededByBackslash)
							p.codeDelims.clear()
							break
						}
						p.codeDelims.insert(delim.count, scan)
					}
					scan = t.nodes[scan].next
				}
				if scan == 0 {
					t.nodes[curIx].item.body = textBody(false)
				}
			}
		case bodyMaybeLinkOpen, bodyMaybeImage:
			t.nodes[curIx].item.body = textBody(false)
			next := t.nodes[curIx].next
			linkOpenDoubled := next != 0 && t.nodes[next].item.body.kind == bodyMaybeLinkOpen
			ty := linkStackLink
			if body.kind == bodyMaybeImage {
				ty = linkStackImage
			}
			if p.options&EnableWikilinks != 0 && linkOpenDoubled {
				p.wikilinkStack.push(linkStackEl{node: curIx, ty: ty})
			}
			p.linkStack.push(linkStackEl{node: curIx, ty: ty})
		case bodyMaybeLinkClose:
			couldBeRef := body.flag
			t.nodes[curIx].item.body = textBody(false)
			tos, hasTos := p.linkStack.pop()
			if next := t.nodes[curIx].next; p.options&EnableWikilinks != 0 && next != 0 && t.nodes[next].item.body.kind == bodyMaybeLinkClose {
				if n := p.handleWikilink(blockText, curIx, prev); n != 0 {
					prev = n
					cur = t.nodes[n].next
					continue
				}
			}
			if !hasTos {
				break
			}
			// skip rendering if already in a link, unless its an image
			if tos.ty != linkStackImage && t.nodes[t.peekUp()].item.body.kind == bodyLink {
				continue
			}
			if tos.ty == linkStackDisabled {
				continue
			}
			next := t.nodes[curIx].next
			if nextIx, url, title, ok := p.scanInlineLink(blockText, t.nodes[curIx].item.end, next); ok {
				nextNode := scanNodesToIx(t, next, nextIx)
				if prev != 0 {
					t.nodes[prev].next = 0
				}
				cur = tos.node
				curIx = tos.node
				linkIx := p.allocs.allocateLink(link{linkType: LinkInline, url: url, title: title})
				if tos.ty == linkStackImage {
					t.nodes[curIx].item.body = itemBody{kind: bodyImage, ix: linkIx}
				} else {
					t.nodes[curIx].item.body = itemBody{kind: bodyLink, ix: linkIx}
				}
				t.nodes[curIx].child = t.nodes[curIx].next
				t.nodes[curIx].next = nextNode
				t.nodes[curIx].item.end = nextIx
				if nextNode != 0 {
					t.nodes[nextNode].item.start = max(t.nodes[nextNode].item.start, nextIx)
				}

				if tos.ty == linkStackLink {
					p.disableAllLinks()
				}
				break
			}
			// ok, so its not an inline link. maybe it is a reference to a defined link?
			scanResult := scanReference(t, blockText, next)
			var nodeAfterLink treeIndex
			var linkType LinkType
			switch scanResult.kind {
			case refScanLinkLabel:
				// [label][reference]
				// Toggle reference viability of the last closing bracket, so that we can skip
				// it on future iterations in case it fails in this one.
				referenceCloseNode := scanNodesToIx(t, next, scanResult.endIx-1)
				if referenceCloseNode == 0 {
					continue
				}
				t.nodes[referenceCloseNode].item.body = itemBody{kind: bodyMaybeLinkClose, flag: false}
				nodeAfterLink = t.nodes[referenceCloseNode].next
				linkType = LinkReference
			case refScanCollapsed:
				// [reference][]
				// This reference has already been tried, and it's not valid. Skip it.
				if !couldBeRef {
					continue
				}
				nodeAfterLink = scanResult.next
				linkType = LinkCollapsed
			default:
				// [shortcut]
				if !couldBeRef {
					continue
				}
				nodeAfterLink = next
				linkType = LinkShortcut
			}

			// (label, source_ix end)
			var label string
			var end int
			var hasLabel bool
			if scanResult.kind == refScanLinkLabel {
				label, end, hasLabel = scanResult.label, scanResult.endIx, true
			} else {
				// No label? maybe it is a shortcut reference
				labelStart := t.nodes[tos.node].item.end - 1
				labelEnd := t.nodes[curIx].item.end
				if ix, l, ok := scanLinkLabel(t, p.text[labelStart:labelEnd]); ok && labelStart+ix == labelEnd {
					label, end, hasLabel = l, labelStart+ix, true
				}
			}

			id := label
			if !hasLabel {
				break
			}
			url, title, ok := p.fetchLinkTypeURLTitle(label)
			if !ok {
				break
			}
			linkIx := p.allocs.allocateLink(link{linkType: linkType, url: url, title: title, id: id})
			if tos.ty == linkStackImage {
				t.nodes[tos.node].item.body = itemBody{kind: bodyImage, ix: linkIx}
			} else {
				t.nodes[tos.node].item.body = itemBody{kind: bodyLink, ix: linkIx}
			}
			labelNode := t.nodes[tos.node].next

			// lets do some tree surgery to add the link to the tree
			// 1st: skip the label node and close node
			t.nodes[tos.node].next = nodeAfterLink

			// then, if it exists, add the label node as a child to the link node
			if labelNode != cur {
				t.nodes[tos.node].child = labelNode

				// finally: disconnect list of children
				if prev != 0 {
					t.nodes[prev].next = 0
				}
			}

			t.nodes[tos.node].item.end = end

			// set up cur so next node will be node_after_link
			cur = tos.node
			curIx = tos.node

			if tos.ty == linkStackLink {
				p.disableAllLinks()
			}
		}
		prev = cur
		cur = t.nodes[curIx].next
	}
	p.linkStack.clear()
	p.wikilinkStack.clear()
	p.codeDelims.clear()
}

// handleWikilink handles a wikilink closing delimiter. It returns the link node if a wikilink
// was found and created, else 0.
func (p *parser) handleWikilink(blockText string, curIx, prev treeIndex) treeIndex {
	t := &p.tree
	nextIx := t.nodes[curIx].next
	// this is a wikilink closing delim, try popping from the wikilink stack
	tos, ok := p.wikilinkStack.pop()
	if !ok || tos.ty == linkStackDisabled {
		return 0
	}
	// fetches the beginning of the wikilink body
	bodyNode := t.nodes[tos.node].next
	if bodyNode != 0 {
		bodyNode = t.nodes[bodyNode].next
	}
	if bodyNode == 0 {
		// skip if no next node exists, like at end of input
		return 0
	}
	startIx := t.nodes[bodyNode].item.start
	endIx := t.nodes[curIx].item.start
	// bail early in case the link is malformed: on some inputs the body can begin at or after
	// the closing delimiter.
	if endIx <= startIx {
		return 0
	}
	var hasPothole bool
	var wikiname string
	if rest, wikitext, ok := scanWikilinkPipe(blockText, startIx, endIx-startIx); ok {
		// bail early if the wikiname would be empty
		if wikitext == "" {
			return 0
		}
		// [[WikiName|rest]]
		if rest >= endIx {
			// Empty display text: create a zero-length synthetic node so the anchor has no
			// content.
			bodyNode = t.createNode(item{start: rest, end: rest, body: textBody(false)})
		} else {
			bodyNode = scanNodesToIx(t, bodyNode, rest)
			if bodyNode == 0 {
				return 0
			}
			// break node so passes can actually format the display text
			t.nodes[bodyNode].item.start = rest
		}
		hasPothole, wikiname = true, wikitext
	} else {
		wikitext := blockText[startIx:endIx]
		// bail early if the wikiname would be empty
		if wikitext == "" {
			return 0
		}
		bodyNode = t.createNode(item{start: startIx, end: endIx, body: textBody(false)})
		hasPothole, wikiname = false, wikitext
	}

	linkIx := p.allocs.allocateLink(link{linkType: LinkWikiLink, hasPothole: hasPothole, url: wikiname})
	if prev != 0 {
		t.nodes[prev].next = 0
	}
	if tos.ty == linkStackImage {
		t.nodes[tos.node].item.body = itemBody{kind: bodyImage, ix: linkIx}
	} else {
		t.nodes[tos.node].item.body = itemBody{kind: bodyLink, ix: linkIx}
	}
	t.nodes[tos.node].child = bodyNode
	t.nodes[tos.node].next = t.nodes[nextIx].next
	t.nodes[tos.node].item.end = endIx + 2
	p.disableAllLinks()
	// The deepest wikilink takes precedence: drop the enclosing `![[` too.
	p.wikilinkStack.clear()
	return tos.node
}

func (p *parser) handleEmphasisAndHardBreak() {
	t := &p.tree
	prev := 0
	cur := t.cur

	for cur != 0 {
		curIx := cur
		switch body := t.nodes[curIx].item.body; body.kind {
		case bodyMaybeEmphasis:
			count, canOpen, canClose := body.count, body.canOpen, body.canClose
			runLength := count
			c := p.text[t.nodes[curIx].item.start]
			both := canOpen && canClose
			if canClose {
				for {
					el, ok := p.inlineStack.findMatch(t, c, runLength, both)
					if !ok {
						break
					}
					// have a match!
					if prev != 0 {
						t.nodes[prev].next = 0
					}
					matchCount := min(count, el.count)
					// start, end are tree node indices
					end := curIx - 1
					start := el.start + el.count

					// work from the inside out
					for start > el.start+el.count-matchCount {
						inc := 1
						if start > el.start+el.count-matchCount+1 {
							inc = 2
						}
						var ty itemBody
						switch {
						case c == '~':
							if p.options&EnableStrikethrough != 0 {
								ty = itemBody{kind: bodyStrikethrough}
							} else {
								ty = textBody(false)
							}
						case inc == 2:
							ty = itemBody{kind: bodyStrong}
						default:
							ty = itemBody{kind: bodyEmphasis}
						}

						root := start - inc
						end += inc
						t.nodes[root].item.body = ty
						t.nodes[root].item.end = t.nodes[end].item.end
						t.nodes[root].child = start
						t.nodes[root].next = 0
						start = root
					}

					// set next for top most emph level
					prevIx := el.start + el.count - matchCount
					prev = prevIx
					cur = t.nodes[curIx+matchCount-1].next
					t.nodes[prevIx].next = cur

					if el.count > matchCount {
						p.inlineStack.push(inlineEl{
							start:     el.start,
							count:     el.count - matchCount,
							runLength: el.runLength,
							c:         el.c,
							both:      el.both,
						})
					}
					count -= matchCount
					if count == 0 {
						break
					}
					curIx = cur
				}
			}
			if count > 0 {
				if canOpen {
					p.inlineStack.push(inlineEl{start: curIx, runLength: runLength, count: count, c: c, both: both})
				} else {
					for i := range count {
						t.nodes[curIx+i].item.body = textBody(false)
					}
				}
				prevIx := curIx + count - 1
				prev = prevIx
				cur = t.nodes[prevIx].next
			}
		case bodyHardBreak:
			if body.flag && t.nodes[curIx].next == 0 {
				t.nodes[curIx].item.body = itemBody{kind: bodySynthesizeChar, char: '\\'}
			}
			prev = cur
			cur = t.nodes[curIx].next
		default:
			prev = cur
			cur = t.nodes[curIx].next
		}
	}
	p.inlineStack.popAll(t)
}

func (p *parser) disableAllLinks() {
	p.linkStack.disableAllLinks()
	p.wikilinkStack.disableAllLinks()
}

// scanInlineLink returns the next byte index, the URL and the title.
func (p *parser) scanInlineLink(underlying string, ix int, n treeIndex) (int, string, string, bool) {
	if ix >= len(underlying) || underlying[ix] != '(' {
		return 0, "", "", false
	}
	ix++

	scanSeparator := func(ix *int) {
		*ix += scanWhile(underlying[*ix:], isASCIIWhitespaceNoNL)
		if bl, ok := scanEOL(underlying[*ix:]); ok {
			*ix += bl
			*ix += skipContainerPrefixes(&p.tree, underlying[*ix:])
		}
		*ix += scanWhile(underlying[*ix:], isASCIIWhitespaceNoNL)
	}

	scanSeparator(&ix)

	destLength, dest, ok := scanLinkDest(underlying, ix, linkMaxNestedParens)
	if !ok {
		return 0, "", "", false
	}
	dest = unescape(dest, p.tree.isInTable())
	ix += destLength

	scanSeparator(&ix)

	title := ""
	if bytesScanned, t, ok := p.scanLinkTitle(underlying, ix, n); ok {
		ix += bytesScanned
		scanSeparator(&ix)
		title = t
	}
	if ix >= len(underlying) || underlying[ix] != ')' {
		return 0, "", "", false
	}
	ix++

	return ix, dest, title, true
}

// scanLinkTitle returns the bytes scanned and the title.
func (p *parser) scanLinkTitle(text string, startIx int, n treeIndex) (int, string, bool) {
	bytes := text
	if startIx >= len(bytes) {
		return 0, "", false
	}
	open := bytes[startIx]
	if open != '\'' && open != '"' && open != '(' {
		return 0, "", false
	}
	closeCh := open
	if open == '(' {
		closeCh = ')'
	}

	var title []byte
	mark := startIx + 1
	i := startIx + 1

	for i < len(bytes) {
		c := bytes[i]

		if c == closeCh {
			if mark == 1 {
				return i - startIx + 1, text[mark:i], true
			}
			title = append(title, text[mark:i]...)
			return i - startIx + 1, string(title), true
		}
		if c == open {
			return 0, "", false
		}

		if c == '\n' || c == '\r' {
			if nodeIx := scanNodesToIx(&p.tree, n, i+1); nodeIx != 0 {
				if p.tree.nodes[nodeIx].item.start > i {
					title = append(title, text[mark:i]...)
					title = append(title, '\n')
					i = p.tree.nodes[nodeIx].item.start
					mark = i
					continue
				}
			}
		}
		if c == '&' {
			if n, value, ok := scanEntity(bytes[i:]); ok {
				title = append(title, text[mark:i]...)
				title = append(title, value...)
				i += n
				mark = i
				continue
			}
		}
		if p.tree.isInTable() && c == '\\' && i+2 < len(bytes) && bytes[i+1] == '\\' && bytes[i+2] == '|' {
			// this runs if there are an even number of pipes in a table
			// if it's odd, then it gets parsed as normal
			title = append(title, text[mark:i]...)
			i += 2
			mark = i
		}
		if c == '\\' && i+1 < len(bytes) && isASCIIPunctuation(bytes[i+1]) {
			title = append(title, text[mark:i]...)
			i++
			mark = i
		}

		i++
	}

	return 0, "", false
}

// makeCodeSpan makes a code span of the matching MaybeCode items open and close.
func (p *parser) makeCodeSpan(open, closeIx treeIndex, precedingBackslash bool) {
	t := &p.tree
	spanStart := t.nodes[open].item.end
	spanEnd := t.nodes[closeIx].item.start
	var buf []byte
	hasBuf := false

	spannedText := p.text[spanStart:spanEnd]
	spannedBytes := spannedText
	startIx := 0
	ix := 0
	for ix < len(spannedBytes) {
		c := spannedBytes[ix]
		if c == '\r' || c == '\n' {
			hasBuf = true
			buf = append(buf, spannedText[startIx:ix]...)
			buf = append(buf, ' ')
			ix++
			ix += skipContainerPrefixes(t, spannedBytes[ix:])
			startIx = ix
		} else if c == '\\' && ix+1 < len(spannedBytes) && spannedBytes[ix+1] == '|' && t.isInTable() {
			hasBuf = true
			buf = append(buf, spannedText[startIx:ix]...)
			buf = append(buf, '|')
			ix += 2
			startIx = ix
		} else {
			ix++
		}
	}

	s := spannedText
	if hasBuf {
		buf = append(buf, spannedText[startIx:]...)
		s = string(buf)
	}
	opening := len(s) > 0 && s[0] == ' '
	closing := len(s) > 0 && s[len(s)-1] == ' '
	allSpaces := true
	for i := 0; i < len(s); i++ {
		if s[i] != ' ' {
			allSpaces = false
			break
		}
	}

	var cow string
	switch {
	case !allSpaces && opening && closing:
		if hasBuf {
			// the first and the last byte are spaces
			cow = s[1 : len(s)-1]
		} else {
			cow = spannedText[1:max(len(spannedText)-1, 1)]
		}
	default:
		cow = s
	}

	if precedingBackslash {
		t.nodes[open].item.body = textBody(true)
		t.nodes[open].item.end = t.nodes[open].item.start + 1
		t.nodes[open].next = closeIx
		t.nodes[closeIx].item.body = itemBody{kind: bodyCode, ix: p.allocs.allocateCow(cow)}
		t.nodes[closeIx].item.start = t.nodes[open].item.start + 1
	} else {
		t.nodes[open].item.body = itemBody{kind: bodyCode, ix: p.allocs.allocateCow(cow)}
		t.nodes[open].item.end = t.nodes[closeIx].item.end
		t.nodes[open].next = t.nodes[closeIx].next
	}
}

// scanInlineHTML returns the buffer of the inline HTML (empty when no bytes were skipped and
// the HTML is a slice of the input) and the byte offset after it.
func (p *parser) scanInlineHTML(bytes string, ix int) ([]byte, int, bool) {
	if ix >= len(bytes) {
		return nil, 0, false
	}
	switch bytes[ix] {
	case '!':
		end, ok := scanInlineHTMLComment(bytes, ix+1, &p.htmlScanGuard)
		return nil, end, ok
	case '?':
		end, ok := scanInlineHTMLProcessing(bytes, ix+1, &p.htmlScanGuard)
		return nil, end, ok
	}
	span, i, ok := scanHTMLBlockInner(
		// Subtract 1 to include the < character
		bytes[ix-1:],
		func(b string) int { return skipContainerPrefixes(&p.tree, b) },
	)
	if !ok {
		return nil, 0, false
	}
	return span, i + ix - 1, true
}

// scanContainers returns the number of containers scanned.
func scanContainers(t *tree, ls *lineStart, updateFlags bool) int {
	i := 0
	for ; i < len(t.spine); i++ {
		body := &t.nodes[t.spine[i]].item.body
		switch body.kind {
		case bodyList:
			if !updateFlags {
				continue
			}
			// Avoid quadratic behavior caused by deeply nested lists for each blank line.
			if ls.isAtEOL() {
				if body.listFlags&listLastLineEmpty != 0 && ls.remainingSpace() == 0 {
					// Finish early if we encounter multiple blank lines: every child of this
					// list will pass.
					return len(t.spine)
				}
				body.listFlags |= listLastLineEmpty
			} else {
				body.listFlags &^= listLastLineEmpty
			}
		case bodyBlockQuote:
			save := *ls
			ls.scanSpace(3)
			if !ls.scanBlockquoteMarker() {
				*ls = save
				goto rest
			}
		case bodyListItem:
			save := *ls
			if !ls.scanSpace(body.count) && !ls.isAtEOL() {
				*ls = save
				goto rest
			}
		}
	}
	return i
rest:
	// The loop of pulldown-cmark shares one iterator: the cleanup below starts after the container that
	// broke the scan.
	for _, nodeIx := range t.spine[i+1:] {
		if body := &t.nodes[nodeIx].item.body; body.kind == bodyList {
			body.listFlags &^= listLastLineEmpty
		}
	}
	return i
}

func skipContainerPrefixes(t *tree, bytes string) int {
	ls := newLineStart(bytes)
	scanContainers(t, &ls, false)
	return ls.bytesScanned()
}

type inlineEl struct {
	// offset of tree node
	start treeIndex
	// number of delimiters available for matching
	count int
	// length of the run that these delimiters came from
	runLength int
	// b'*', b'_', or b'~'
	c byte
	// can both open and close
	both bool
}

type inlineStack struct {
	stack []inlineEl
	// Lower bounds for matching indices in the stack. For example a strikethrough delimiter
	// will never match with any element in the stack with index smaller than
	// lowerBounds[tildes].
	lowerBounds [9]int
}

// Indices into the lower bounds array. "Not both" refers to delimiters that can not both open
// and close.
const (
	underscoreNotBoth = 0
	asteriskNotBoth   = 1
	asteriskBase      = 2
	tildes            = 5
	underscoreBase    = 6
)

func (s *inlineStack) popAll(t *tree) {
	for _, el := range s.stack {
		for i := range el.count {
			t.nodes[el.start+i].item.body = textBody(false)
		}
	}
	s.stack = s.stack[:0]
	s.lowerBounds = [9]int{}
}

func (s *inlineStack) getLowerbound(c byte, count int, both bool) int {
	switch c {
	case '_':
		mod3Lower := s.lowerBounds[underscoreBase+count%3]
		if both {
			return mod3Lower
		}
		return min(mod3Lower, s.lowerBounds[underscoreNotBoth])
	case '*':
		mod3Lower := s.lowerBounds[asteriskBase+count%3]
		if both {
			return mod3Lower
		}
		return min(mod3Lower, s.lowerBounds[asteriskNotBoth])
	}
	return s.lowerBounds[tildes]
}

func (s *inlineStack) setLowerbound(c byte, count int, both bool, newBound int) {
	switch c {
	case '_':
		s.lowerBounds[underscoreBase+count%3] = newBound
		if !both {
			s.lowerBounds[underscoreNotBoth] = newBound
		}
	case '*':
		s.lowerBounds[asteriskBase+count%3] = newBound
		if !both {
			s.lowerBounds[asteriskNotBoth] = newBound
		}
	default:
		s.lowerBounds[tildes] = newBound
	}
}

func (s *inlineStack) truncate(newBound int) {
	s.stack = s.stack[:newBound]
	for i := range s.lowerBounds {
		if s.lowerBounds[i] > newBound {
			s.lowerBounds[i] = newBound
		}
	}
}

func (s *inlineStack) findMatch(t *tree, c byte, runLength int, both bool) (inlineEl, bool) {
	lowerbound := min(len(s.stack), s.getLowerbound(c, runLength, both))
	matchingIx := -1
	for i := len(s.stack) - 1; i >= lowerbound; i-- {
		el := s.stack[i]
		if c == '~' && runLength != el.runLength {
			continue
		}
		if el.c == c && (!both && !el.both || (runLength+el.runLength)%3 != 0 || runLength%3 == 0) {
			matchingIx = i
			break
		}
	}

	if matchingIx < 0 {
		s.setLowerbound(c, runLength, both, len(s.stack))
		return inlineEl{}, false
	}
	matchingEl := s.stack[matchingIx]
	for _, el := range s.stack[matchingIx+1:] {
		for i := range el.count {
			t.nodes[el.start+i].item.body = textBody(false)
		}
	}
	s.truncate(matchingIx)
	return matchingEl, true
}

func (s *inlineStack) push(el inlineEl) {
	if el.c == '~' {
		s.lowerBounds[tildes] = min(s.lowerBounds[tildes], len(s.stack))
	}
	s.stack = append(s.stack, el)
}

type refScanKind uint8

const (
	refScanFailed refScanKind = iota
	// a label, and the source index of the label end
	refScanLinkLabel
	// contains the next node index
	refScanCollapsed
)

type refScan struct {
	kind  refScanKind
	label string
	endIx int
	next  treeIndex
}

// scanNodesToIx skips forward within a block to a node which spans (ends inclusive) the given
// index into the source.
func scanNodesToIx(t *tree, n treeIndex, ix int) treeIndex {
	for n != 0 && t.nodes[n].item.end <= ix {
		n = t.nodes[n].next
	}
	return n
}

// scanLinkLabel scans an inline link label, which cannot be interrupted. It returns the number
// of bytes (including brackets) and the label.
func scanLinkLabel(t *tree, text string) (int, string, bool) {
	if len(text) < 2 || text[0] != '[' {
		return 0, "", false
	}
	linebreakHandler := func(bytes string) (int, bool) { return skipContainerPrefixes(t, bytes), true }
	byteIndex, label, ok := scanLinkLabelRest(text[1:], linebreakHandler, t.isInTable())
	if !ok {
		return 0, "", false
	}
	return byteIndex + 1, label, true
}

func scanReference(t *tree, text string, cur treeIndex) refScan {
	if cur == 0 {
		return refScan{kind: refScanFailed}
	}
	start := t.nodes[cur].item.start
	tail := text[start:]

	if len(tail) >= 2 && tail[0] == '[' && tail[1] == ']' {
		closingNode := t.nodes[cur].next
		return refScan{kind: refScanCollapsed, next: t.nodes[closingNode].next}
	}
	if ix, label, ok := scanLinkLabel(t, text[start:]); ok {
		return refScan{kind: refScanLinkLabel, label: label, endIx: start + ix}
	}
	return refScan{kind: refScanFailed}
}

type linkStackTy uint8

const (
	linkStackLink linkStackTy = iota
	linkStackImage
	linkStackDisabled
)

type linkStackEl struct {
	node treeIndex
	ty   linkStackTy
}

type linkStack struct {
	inner      []linkStackEl
	disabledIx int
}

func (s *linkStack) push(el linkStackEl) {
	s.inner = append(s.inner, el)
}

func (s *linkStack) pop() (linkStackEl, bool) {
	if len(s.inner) == 0 {
		s.disabledIx = 0
		return linkStackEl{}, false
	}
	el := s.inner[len(s.inner)-1]
	s.inner = s.inner[:len(s.inner)-1]
	s.disabledIx = min(s.disabledIx, len(s.inner))
	return el, true
}

func (s *linkStack) clear() {
	s.inner = s.inner[:0]
	s.disabledIx = 0
}

func (s *linkStack) disableAllLinks() {
	for i := s.disabledIx; i < len(s.inner); i++ {
		if s.inner[i].ty == linkStackLink {
			s.inner[i].ty = linkStackDisabled
		}
	}
	s.disabledIx = len(s.inner)
}

// codeDelims tracks the tree indices of code span delimiters of each length, for amortized
// constant time lookups.
type codeDelims struct {
	inner     map[int][]treeIndex
	seenFirst bool
}

func (d *codeDelims) insert(count int, ix treeIndex) {
	if d.seenFirst {
		d.inner[count] = append(d.inner[count], ix)
	} else {
		// Skip the first insert, since that delimiter will always be an opener and not a
		// closer.
		d.seenFirst = true
	}
}

func (d *codeDelims) isPopulated() bool {
	return len(d.inner) > 0
}

func (d *codeDelims) find(openIx treeIndex, count int) treeIndex {
	for {
		q, ok := d.inner[count]
		if !ok || len(q) == 0 {
			return 0
		}
		ix := q[0]
		d.inner[count] = q[1:]
		if ix > openIx {
			return ix
		}
	}
}

func (d *codeDelims) clear() {
	clear(d.inner)
	d.seenFirst = false
}

// next returns the next event of the iteration, as `OffsetIter::next` does.
func (p *parser) next() (Event, Range, bool) {
	t := &p.tree
	if t.cur == 0 {
		ix := t.pop()
		if ix == 0 {
			return Event{}, Range{}, false
		}
		if t.nodes[ix].item.body.kind == bodyTightParagraph {
			// tight paragraphs emit nothing
			t.nextSibling(ix)
			return p.next()
		}
		tag := bodyToTagEnd(t.nodes[ix].item.body)
		t.nextSibling(ix)
		it := t.nodes[ix].item
		return Event{Kind: EventEnd, Tag: tag}, Range{it.start, it.end}, true
	}
	curIx := t.cur
	if t.nodes[curIx].item.body.kind == bodyTightParagraph {
		// tight paragraphs emit nothing
		t.push()
		curIx = t.cur
	}
	if t.nodes[curIx].item.body.isMaybeInline() {
		p.handleInline()
	}

	it := t.nodes[curIx].item
	event := p.itemToEvent(it)
	if event.Kind == EventStart {
		t.push()
	} else {
		t.nextSibling(curIx)
	}
	return event, Range{it.start, it.end}, true
}

func bodyToTagEnd(body itemBody) Tag {
	switch body.kind {
	case bodyParagraph:
		return Tag{Kind: TagParagraph}
	case bodyEmphasis:
		return Tag{Kind: TagEmphasis}
	case bodyStrong:
		return Tag{Kind: TagStrong}
	case bodyStrikethrough:
		return Tag{Kind: TagStrikethrough}
	case bodyLink:
		return Tag{Kind: TagLink}
	case bodyImage:
		return Tag{Kind: TagImage}
	case bodyHeading:
		return Tag{Kind: TagHeading, Level: body.count}
	case bodyIndentCodeBlock, bodyFencedCodeBlock:
		return Tag{Kind: TagCodeBlock}
	case bodyBlockQuote:
		return Tag{Kind: TagBlockQuote}
	case bodyHTMLBlock:
		return Tag{Kind: TagHTMLBlock}
	case bodyList:
		return Tag{Kind: TagList, Ordered: body.listChar == '.' || body.listChar == ')'}
	case bodyListItem:
		return Tag{Kind: TagItem}
	case bodyTableHead:
		return Tag{Kind: TagTableHead}
	case bodyTableCell:
		return Tag{Kind: TagTableCell}
	case bodyTableRow:
		return Tag{Kind: TagTableRow}
	case bodyTable:
		return Tag{Kind: TagTable}
	case bodyMetadataBlock:
		return Tag{Kind: TagMetadataBlock}
	}
	panic("pulldown: unexpected item body at the end of a container")
}

func (p *parser) itemToEvent(it item) Event {
	a := &p.allocs
	var tag Tag
	switch it.body.kind {
	case bodyText:
		return Event{Kind: EventText, Text: p.text[it.start:it.end]}
	case bodyCode:
		return Event{Kind: EventCode, Text: a.takeCow(it.body.ix)}
	case bodySynthesizeText:
		return Event{Kind: EventText, Text: a.takeCow(it.body.ix)}
	case bodySynthesizeChar:
		return Event{Kind: EventText, Text: string(it.body.char)}
	case bodyHTMLBlock:
		tag = Tag{Kind: TagHTMLBlock}
	case bodyHTML:
		return Event{Kind: EventHTML, Text: p.text[it.start:it.end]}
	case bodyInlineHTML:
		return Event{Kind: EventInlineHTML, Text: p.text[it.start:it.end]}
	case bodyOwnedInlineHTML:
		return Event{Kind: EventInlineHTML, Text: a.takeCow(it.body.ix)}
	case bodySoftBreak:
		return Event{Kind: EventSoftBreak}
	case bodyHardBreak:
		return Event{Kind: EventHardBreak}
	case bodyTaskListMarker:
		return Event{Kind: EventTaskListMarker, Checked: it.body.flag}
	case bodyRule:
		return Event{Kind: EventRule}
	case bodyParagraph:
		tag = Tag{Kind: TagParagraph}
	case bodyEmphasis:
		tag = Tag{Kind: TagEmphasis}
	case bodyStrong:
		tag = Tag{Kind: TagStrong}
	case bodyStrikethrough:
		tag = Tag{Kind: TagStrikethrough}
	case bodyLink, bodyImage:
		l := a.takeLink(it.body.ix)
		tag = Tag{
			Kind:       TagLink,
			LinkType:   l.linkType,
			HasPothole: l.hasPothole,
			DestURL:    l.url,
			Title:      l.title,
			ID:         l.id,
		}
		if it.body.kind == bodyImage {
			tag.Kind = TagImage
		}
	case bodyHeading:
		tag = Tag{Kind: TagHeading, Level: it.body.count}
	case bodyFencedCodeBlock:
		tag = Tag{Kind: TagCodeBlock, Fenced: true, Info: a.takeCow(it.body.ix)}
	case bodyIndentCodeBlock:
		tag = Tag{Kind: TagCodeBlock}
	case bodyBlockQuote:
		tag = Tag{Kind: TagBlockQuote}
	case bodyList:
		tag = Tag{Kind: TagList}
		if it.body.listChar == '.' || it.body.listChar == ')' {
			tag.Ordered = true
			tag.Start = it.body.listStart
		}
	case bodyListItem:
		tag = Tag{Kind: TagItem}
	case bodyTableHead:
		tag = Tag{Kind: TagTableHead}
	case bodyTableCell:
		tag = Tag{Kind: TagTableCell}
	case bodyTableRow:
		tag = Tag{Kind: TagTableRow}
	case bodyTable:
		tag = Tag{Kind: TagTable, Alignments: a.takeAlignment(it.body.ix)}
	case bodyMetadataBlock:
		tag = Tag{Kind: TagMetadataBlock}
	default:
		panic("pulldown: unexpected item body")
	}
	return Event{Kind: EventStart, Tag: tag}
}
