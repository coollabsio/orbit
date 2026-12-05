package pulldown

// This file ports scanners.rs, linklabel.rs and puncttable.rs of pulldown-cmark.

import (
	"strings"
	"unicode/utf8"
)

// sorted for binary search
var htmlTags = [...]string{
	"address", "article", "aside", "base", "basefont", "blockquote", "body", "caption", "center",
	"col", "colgroup", "dd", "details", "dialog", "dir", "div", "dl", "dt", "fieldset",
	"figcaption", "figure", "footer", "form", "frame", "frameset", "h1", "h2", "h3", "h4", "h5",
	"h6", "head", "header", "hr", "html", "iframe", "legend", "li", "link", "main", "menu",
	"menuitem", "nav", "noframes", "ol", "optgroup", "option", "p", "param", "search", "section",
	"summary", "table", "tbody", "td", "tfoot", "th", "thead", "title", "tr", "track", "ul",
}

// lineStart is the analysis of the beginning of a line, including indentation and container
// markers. It is a value: copy it to save and restore a position.
type lineStart struct {
	bytes string
	ix    int
	// The index in bytes after the last tab we scanned.
	tabStart int
	// The number of spaces logically remaining of a partly scanned tab.
	spacesRemaining int
	// No thematic breaks can occur before this offset.
	minHruleOffset int
}

func newLineStart(bytes string) lineStart {
	return lineStart{bytes: bytes}
}

// scanSpace tries to scan a number of spaces and reports whether all were consumed. It consumes
// some spaces even if not successful.
func (l *lineStart) scanSpace(nSpace int) bool {
	return l.scanSpaceInner(nSpace) == 0
}

// scanSpaceUpto scans spaces up to a maximum and returns the number scanned.
func (l *lineStart) scanSpaceUpto(nSpace int) int {
	return nSpace - l.scanSpaceInner(nSpace)
}

// scanSpaceInner returns the unused remainder of spaces.
func (l *lineStart) scanSpaceInner(nSpace int) int {
	nFromRemaining := min(l.spacesRemaining, nSpace)
	l.spacesRemaining -= nFromRemaining
	nSpace -= nFromRemaining

	for nSpace > 0 && l.ix < len(l.bytes) {
		switch l.bytes[l.ix] {
		case ' ':
			l.ix++
			nSpace--
		case '\t':
			spaces := 4 - (l.ix-l.tabStart)%4
			l.ix++
			l.tabStart = l.ix
			n := min(spaces, nSpace)
			nSpace -= n
			l.spacesRemaining = spaces - n
		default:
			return nSpace
		}
	}
	return nSpace
}

// scanAllSpace scans all spaces and tabs.
func (l *lineStart) scanAllSpace() {
	l.spacesRemaining = 0
	for l.ix < len(l.bytes) && (l.bytes[l.ix] == ' ' || l.bytes[l.ix] == '\t') {
		l.ix++
	}
}

// isAtEOL reports whether we're at end of line (includes end of file).
func (l *lineStart) isAtEOL() bool {
	return l.ix >= len(l.bytes) || l.bytes[l.ix] == '\r' || l.bytes[l.ix] == '\n'
}

func (l *lineStart) scanCh(c byte) bool {
	if l.ix < len(l.bytes) && l.bytes[l.ix] == c {
		l.ix++
		return true
	}
	return false
}

func (l *lineStart) scanBlockquoteMarker() bool {
	if l.scanCh('>') {
		l.scanSpace(1)
		return true
	}
	return false
}

// scanListMarkerWithIndent scans a list marker. It returns the character, the start index and
// the indent in spaces.
func (l *lineStart) scanListMarkerWithIndent(indent int) (byte, uint64, int, bool) {
	save := *l
	if l.ix < len(l.bytes) {
		c := l.bytes[l.ix]
		if c == '-' || c == '+' || c == '*' {
			if l.ix >= l.minHruleOffset {
				// there could be an hrule here
				if _, minOffset, ok := scanHrule(l.bytes[l.ix:]); !ok {
					l.minHruleOffset = minOffset
				} else {
					*l = save
					return 0, 0, 0, false
				}
			}
			l.ix++
			if l.scanSpace(1) || l.isAtEOL() {
				return l.finishListMarker(c, 0, indent+2)
			}
		} else if isDigit(c) {
			startIx := l.ix
			ix := l.ix + 1
			val := uint64(c - '0')
			for ix < len(l.bytes) && ix-startIx < 10 {
				c := l.bytes[ix]
				ix++
				if isDigit(c) {
					val = val*10 + uint64(c-'0')
				} else if c == ')' || c == '.' {
					l.ix = ix
					if l.scanSpace(1) || l.isAtEOL() {
						return l.finishListMarker(c, val, indent+1+ix-startIx)
					}
					break
				} else {
					break
				}
			}
		}
	}
	*l = save
	return 0, 0, 0, false
}

func (l *lineStart) finishListMarker(c byte, start uint64, indent int) (byte, uint64, int, bool) {
	save := *l

	// skip the rest of the line if it's blank
	if _, ok := scanBlankLine(l.bytes[l.ix:]); ok {
		return c, start, indent, true
	}

	postIndent := l.scanSpaceUpto(4)
	if postIndent < 4 {
		indent += postIndent
	} else {
		*l = save
	}
	return c, start, indent, true
}

// scanTaskListMarker returns (is_checked, true) when a task list marker was found. It resets
// itself to the original state otherwise.
func (l *lineStart) scanTaskListMarker() (bool, bool) {
	save := *l
	l.scanSpaceUpto(3)

	if !l.scanCh('[') {
		*l = save
		return false, false
	}
	var isChecked bool
	switch {
	case l.ix < len(l.bytes) && isASCIIWhitespaceNoNL(l.bytes[l.ix]):
		l.ix++
		isChecked = false
	case l.ix < len(l.bytes) && (l.bytes[l.ix] == 'x' || l.bytes[l.ix] == 'X'):
		l.ix++
		isChecked = true
	default:
		*l = save
		return false, false
	}
	if !l.scanCh(']') {
		*l = save
		return false, false
	}
	if !(l.ix < len(l.bytes) && isASCIIWhitespace(l.bytes[l.ix])) {
		*l = save
		return false, false
	}
	return isChecked, true
}

func (l *lineStart) bytesScanned() int {
	return l.ix
}

func (l *lineStart) remainingSpace() int {
	return l.spacesRemaining
}

func isASCIIWhitespace(c byte) bool {
	return (c >= 0x09 && c <= 0x0d) || c == ' '
}

func isASCIIWhitespaceNoNL(c byte) bool {
	return c == '\t' || c == 0x0b || c == 0x0c || c == ' '
}

// isRustASCIIWhitespace is the ASCII whitespace of pulldown-cmark, which excludes 0x0b.
func isRustASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == 0x0c || c == '\r'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIAlphanumeric(c byte) bool {
	return isDigit(c) || isASCIIAlpha(c)
}

func isASCIILetterDigitDash(c byte) bool {
	return c == '-' || isASCIIAlphanumeric(c)
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}

func isValidUnquotedAttrValueChar(c byte) bool {
	switch c {
	case '\'', '"', ' ', '=', '>', '<', '`', '\n', '\r':
		return false
	}
	return true
}

func isASCIIPunctuation(c byte) bool {
	return c < 128 && punctMasksASCII[c/16]&(1<<(c&15)) != 0
}

// isPunctuation is pulldown-cmark's CommonMark punctuation test, from its own table.
func isPunctuation(c rune) bool {
	cp := uint32(c)
	if cp < 128 {
		return isASCIIPunctuation(byte(cp))
	}
	if cp > 0x1FBCA {
		return false
	}
	high := uint16(cp / 16)
	lo, hi := 0, len(punctTab)
	for lo < hi {
		mid := (lo + hi) / 2
		switch {
		case punctTab[mid] == high:
			return punctMasks[mid]&(1<<(cp&15)) != 0
		case punctTab[mid] < high:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return false
}

// isWhitespace is the Unicode White_Space property.
func isWhitespace(c rune) bool {
	switch c {
	case '\t', '\n', 0x0b, 0x0c, '\r', ' ', 0x85, 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return c >= 0x2000 && c <= 0x200a
}

// scanCh scans a single character.
func scanCh(data string, c byte) int {
	if len(data) > 0 && data[0] == c {
		return 1
	}
	return 0
}

func scanWhile(data string, f func(byte) bool) int {
	i := 0
	for i < len(data) && f(data[i]) {
		i++
	}
	return i
}

func scanRevWhile(data string, f func(byte) bool) int {
	i := len(data)
	for i > 0 && f(data[i-1]) {
		i--
	}
	return len(data) - i
}

func scanChRepeat(data string, c byte) int {
	i := 0
	for i < len(data) && data[i] == c {
		i++
	}
	return i
}

// scanWhitespaceNoNL scans ASCII whitespace only.
func scanWhitespaceNoNL(data string) int {
	return scanWhile(data, isASCIIWhitespaceNoNL)
}

func scanAttrValueChars(data string) int {
	return scanWhile(data, isValidUnquotedAttrValueChar)
}

// scanEOL returns the length of the line ending at the start of bytes; the end of the input
// counts as a line ending of length 0.
func scanEOL(bytes string) (int, bool) {
	switch {
	case len(bytes) == 0:
		return 0, true
	case bytes[0] == '\n':
		return 1, true
	case bytes[0] == '\r' && len(bytes) > 1 && bytes[1] == '\n':
		return 2, true
	case bytes[0] == '\r':
		return 1, true
	}
	return 0, false
}

func scanBlankLine(bytes string) (int, bool) {
	i := scanWhitespaceNoNL(bytes)
	n, ok := scanEOL(bytes[i:])
	if !ok {
		return 0, false
	}
	return i + n, true
}

func scanNextline(bytes string) int {
	if x := strings.IndexByte(bytes, '\n'); x >= 0 {
		return x + 1
	}
	return len(bytes)
}

// scanClosingCodeFence returns the end byte of a closing code fence.
func scanClosingCodeFence(bytes string, fenceChar byte, nFenceChar int) (int, bool) {
	if len(bytes) == 0 {
		return 0, true
	}
	i := 0
	numFenceCharsFound := scanChRepeat(bytes[i:], fenceChar)
	if numFenceCharsFound < nFenceChar {
		return 0, false
	}
	i += numFenceCharsFound
	i += scanChRepeat(bytes[i:], ' ')
	_, ok := scanEOL(bytes[i:])
	return i, ok
}

// scanClosingMetadataBlock returns the end byte of a closing metadata block.
func scanClosingMetadataBlock(bytes string, fenceChar byte) (int, bool) {
	i := 0
	numFenceCharsFound := scanChRepeat(bytes[i:], fenceChar)
	if numFenceCharsFound != 3 {
		// if YAML style metadata block the closing character can also be `.`
		if fenceChar != '-' {
			return 0, false
		}
		numFenceCharsFound = scanChRepeat(bytes[i:], '.')
		if numFenceCharsFound != 3 {
			return 0, false
		}
	}
	i += numFenceCharsFound
	i += scanChRepeat(bytes[i:], ' ')
	_, ok := scanEOL(bytes[i:])
	return i, ok
}

// calcIndent returns the number of bytes and the number of spaces.
func calcIndent(text string, max int) (int, int) {
	spaces := 0
	offset := 0
	for i := 0; i < len(text); i++ {
		offset = i
		b := text[i]
		if b == ' ' {
			spaces++
			if spaces == max {
				break
			}
		} else if b == '\t' {
			newSpaces := spaces + 4 - (spaces & 3)
			if newSpaces > max {
				break
			}
			spaces = newSpaces
		} else {
			break
		}
	}
	return offset, spaces
}

// scanHrule scans a thematic break. On success it returns the size of the line including the
// trailing newline; on failure, the offset before which no thematic break can appear.
func scanHrule(bytes string) (size, minOffset int, ok bool) {
	if len(bytes) < 3 {
		return 0, 0, false
	}
	c := bytes[0]
	if !(c == '*' || c == '-' || c == '_') {
		return 0, 0, false
	}
	n := 0
	i := 0
	for i < len(bytes) {
		b := bytes[i]
		if b == '\n' || b == '\r' {
			eol, _ := scanEOL(bytes[i:])
			i += eol
			break
		} else if b == c {
			n++
		} else if b != ' ' && b != '\t' {
			return 0, i, false
		}
		i++
	}
	if n >= 3 {
		return i, 0, true
	}
	return 0, i, false
}

// scanATXHeading returns the level of an ATX heading opening sequence.
func scanATXHeading(data string) (int, bool) {
	level := scanChRepeat(data, '#')
	if level < len(data) && !isASCIIWhitespace(data[level]) {
		return 0, false
	}
	if level >= 1 && level <= 6 {
		return level, true
	}
	return 0, false
}

// scanSetextHeading scans a setext heading underline; it returns the number of bytes in the
// line (including the trailing newline) and the level.
func scanSetextHeading(data string) (int, int, bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	c := data[0]
	var level int
	switch c {
	case '=':
		level = 1
	case '-':
		level = 2
	default:
		return 0, 0, false
	}
	i := 1 + scanChRepeat(data[1:], c)
	n, ok := scanBlankLine(data[i:])
	if !ok {
		return 0, 0, false
	}
	return i + n, level, true
}

// scanTableHead returns the number of bytes in the line (including the trailing newline) and
// the column alignments.
func scanTableHead(data string) (int, []Alignment) {
	i, spaces := calcIndent(data, 4)
	if spaces > 3 || i == len(data) {
		return 0, nil
	}
	var cols []Alignment
	activeCol := AlignNone
	startCol := true
	foundPipe := false
	foundHyphen := false
	foundHyphenInCol := false
	if data[i] == '|' {
		i++
		foundPipe = true
	}
	for range len(data) - i {
		if n, ok := scanEOL(data[i:]); ok {
			i += n
			break
		}
		switch data[i] {
		case ' ':
		case ':':
			switch {
			case startCol && activeCol == AlignNone:
				activeCol = AlignLeft
			case !startCol && activeCol == AlignLeft:
				activeCol = AlignCenter
			case !startCol && activeCol == AlignNone:
				activeCol = AlignRight
			}
			startCol = false
		case '-':
			startCol = false
			foundHyphen = true
			foundHyphenInCol = true
		case '|':
			startCol = true
			foundPipe = true
			cols = append(cols, activeCol)
			activeCol = AlignNone
			if !foundHyphenInCol {
				// It isn't a table head if it has back-to-back pipes.
				return 0, nil
			}
			foundHyphenInCol = false
		default:
			// It isn't a table head if it has characters outside the allowed set.
			return 0, nil
		}
		i++
	}

	if !startCol {
		cols = append(cols, activeCol)
	}
	if !foundPipe || !foundHyphen {
		return 0, nil
	}
	return i, cols
}

// scanCodeFence returns the number of bytes scanned and the fence character.
func scanCodeFence(data string) (int, byte, bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	c := data[0]
	if !(c == '`' || c == '~') {
		return 0, 0, false
	}
	i := 1 + scanChRepeat(data[1:], c)
	if i >= 3 {
		if c == '`' {
			suffix := data[i:]
			nextLine := i + scanNextline(suffix)
			if strings.IndexByte(suffix[:nextLine-i], '`') >= 0 {
				return 0, 0, false
			}
		}
		return i, c, true
	}
	return 0, 0, false
}

// scanMetadataBlock returns the number of delimiter bytes and the delimiter character of a YAML
// style metadata block. The block must be closed, cannot be empty, and its first line cannot be
// blank.
func scanMetadataBlock(data string, yamlStyleEnabled bool) (int, byte, bool) {
	if !yamlStyleEnabled || len(data) == 0 {
		return 0, 0, false
	}
	c := data[0]
	if c != '-' {
		return 0, 0, false
	}
	i := 1 + scanChRepeat(data[1:], c)
	// Only trailing spaces after the delimiters in the line
	nextLine := scanNextline(data[i:])
	for _, b := range []byte(data[i : i+nextLine]) {
		if !isRustASCIIWhitespace(b) {
			return 0, 0, false
		}
	}
	if i != 3 {
		return 0, 0, false
	}
	// Search the closing sequence
	j := i
	firstLine := true
	for j < len(data) {
		j += scanNextline(data[j:])
		_, closed := scanClosingMetadataBlock(data[j:], c)
		if firstLine {
			if _, blank := scanBlankLine(data[j:]); closed || blank {
				return 0, 0, false
			}
			firstLine = false
		}
		if closed {
			return i, c, true
		}
	}
	return 0, 0, false
}

func scanBlockquoteStart(data string) bool {
	return len(data) > 0 && data[0] == '>'
}

// scanListitem returns the number of bytes scanned, the delimiter, the start index and the
// indent.
func scanListitem(bytes string) (int, byte, int, int, bool) {
	if len(bytes) == 0 {
		return 0, 0, 0, 0, false
	}
	c := bytes[0]
	var w, start int
	switch {
	case c == '-' || c == '+' || c == '*':
		w, start = 1, 0
	case isDigit(c):
		length, s := parseDecimal(bytes, 9)
		if length >= len(bytes) {
			return 0, 0, 0, 0, false
		}
		c = bytes[length]
		if !(c == '.' || c == ')') {
			return 0, 0, 0, 0, false
		}
		w, start = length+1, s
	default:
		return 0, 0, 0, 0, false
	}
	postn, postindent := calcIndent(bytes[w:], 5)
	if postindent == 0 {
		if _, ok := scanEOL(bytes[w:]); !ok {
			return 0, 0, 0, 0, false
		}
		postindent++
	} else if postindent > 4 {
		postn = 1
		postindent = 1
	}
	if _, ok := scanBlankLine(bytes[w:]); ok {
		postn = 0
		postindent = 1
	}
	return w + postn, c, start, w + postindent, true
}

// parseDecimal returns the number of bytes and the parsed decimal.
func parseDecimal(bytes string, limit int) (int, int) {
	count, acc := 0, 0
	for count < len(bytes) && count < limit && isDigit(bytes[count]) {
		acc = acc*10 + int(bytes[count]-'0')
		count++
	}
	return count, acc
}

// parseHex returns the number of bytes and the parsed hex number.
func parseHex(bytes string, limit int) (int, int) {
	count, acc := 0, 0
	for count < len(bytes) && count < limit {
		c := bytes[count]
		var digit int
		if isDigit(c) {
			digit = int(c - '0')
		} else {
			c |= 0x20
			if c < 'a' || c > 'f' {
				break
			}
			digit = int(c-'a') + 10
		}
		acc = acc*16 + digit
		count++
	}
	return count, acc
}

func charFromCodepoint(input int) rune {
	if input == 0 || input > utf8.MaxRune || (input >= 0xD800 && input <= 0xDFFF) {
		return utf8.RuneError
	}
	return rune(input)
}

// scanEntity scans an entity at bytes[0] == '&'. It returns the number of bytes and the value.
func scanEntity(bytes string) (int, string, bool) {
	end := 1
	if end < len(bytes) && bytes[end] == '#' {
		end++
		var bytecount, codepoint int
		if end < len(bytes) && (bytes[end]|0x20) == 'x' {
			end++
			bytecount, codepoint = parseHex(bytes[end:], 6)
		} else {
			bytecount, codepoint = parseDecimal(bytes[end:], 7)
		}
		end += bytecount
		if bytecount == 0 || end >= len(bytes) || bytes[end] != ';' {
			return 0, "", false
		}
		return end + 1, string(charFromCodepoint(codepoint)), true
	}
	end += scanWhile(bytes[end:], isASCIIAlphanumeric)
	if end < len(bytes) && bytes[end] == ';' {
		if value, ok := entities[bytes[1:end]]; ok {
			return end + 1, value, true
		}
	}
	return 0, "", false
}

// scanWikilinkPipe finds a `|` in data[startIx:startIx+len]; it returns the index after it and
// the text before it.
func scanWikilinkPipe(data string, startIx, length int) (int, string, bool) {
	endIx := min(startIx+length, len(data))
	for i := startIx; i < endIx; i++ {
		if data[i] == '|' {
			return i + 1, data[startIx:i], true
		}
	}
	return 0, "", false
}

// scanLinkDest returns the length and the raw (still escaped) destination.
func scanLinkDest(data string, startIx, maxNext int) (int, string, bool) {
	bytes := data[startIx:]
	i := scanCh(bytes, '<')

	if i != 0 {
		// pointy links
		for i < len(bytes) {
			switch bytes[i] {
			case '\n', '\r', '<':
				return 0, "", false
			case '>':
				return i + 1, data[startIx+1 : startIx+i], true
			case '\\':
				if i+1 < len(bytes) && isASCIIPunctuation(bytes[i+1]) {
					i++
				}
			}
			i++
		}
		return 0, "", false
	}
	// non-pointy links
	nest := 0
loop:
	for i < len(bytes) {
		switch b := bytes[i]; {
		case b <= 0x20:
			break loop
		case b == '(':
			if nest > maxNext {
				return 0, "", false
			}
			nest++
		case b == ')':
			if nest == 0 {
				break loop
			}
			nest--
		case b == '\\':
			if i+1 < len(bytes) && isASCIIPunctuation(bytes[i+1]) {
				i++
			}
		}
		i++
	}
	if nest != 0 {
		return 0, "", false
	}
	return i, data[startIx : startIx+i], true
}

// newlineHandler returns the number of container prefix bytes to skip at the start of a line.
type newlineHandler func(bytes string) int

func scanAttributeName(data string) (int, bool) {
	if len(data) == 0 {
		return 0, false
	}
	c := data[0]
	if isASCIIAlpha(c) || c == '_' || c == ':' {
		return 1 + scanWhile(data[1:], func(c byte) bool {
			return isASCIIAlphanumeric(c) || c == '_' || c == '.' || c == ':' || c == '-'
		}), true
	}
	return 0, false
}

// scanAttribute returns the index immediately following the attribute.
func scanAttribute(data string, ix int, handler newlineHandler, buffer *[]byte, bufferIx *int) (int, bool) {
	n, ok := scanAttributeName(data[ix:])
	if !ok {
		return 0, false
	}
	ix += n
	ixAfterAttribute := ix
	ix, ok = scanWhitespaceWithNewlineHandlerWithoutBuffer(data, ix, handler)
	if !ok {
		return 0, false
	}
	if ix < len(data) && data[ix] == '=' {
		ix, ok = scanWhitespaceWithNewlineHandler(data, ixAfterAttribute, handler, buffer, bufferIx)
		if !ok {
			return 0, false
		}
		ix++
		ix, ok = scanWhitespaceWithNewlineHandler(data, ix, handler, buffer, bufferIx)
		if !ok {
			return 0, false
		}
		return scanAttributeValue(data, ix, handler, buffer, bufferIx)
	}
	// Leave whitespace for next attribute.
	return ixAfterAttribute, true
}

// scanWhitespaceWithNewlineHandler scans whitespace and newlines. When bytes are skipped, all
// preceding non-skipped bytes are pushed to the buffer.
func scanWhitespaceWithNewlineHandler(data string, i int, handler newlineHandler, buffer *[]byte, bufferIx *int) (int, bool) {
	for i < len(data) {
		if !isASCIIWhitespace(data[i]) {
			return i, true
		}
		if eolBytes, ok := scanEOL(data[i:]); ok {
			if handler == nil {
				return 0, false
			}
			i += eolBytes
			skippedBytes := handler(data[i:])
			if skippedBytes > 0 {
				*buffer = append(*buffer, data[*bufferIx:i]...)
				*bufferIx = i + skippedBytes
			}
			i += skippedBytes
		} else {
			i++
		}
	}
	return i, true
}

func scanWhitespaceWithNewlineHandlerWithoutBuffer(data string, i int, handler newlineHandler) (int, bool) {
	for i < len(data) {
		if !isASCIIWhitespace(data[i]) {
			return i, true
		}
		if eolBytes, ok := scanEOL(data[i:]); ok {
			if handler == nil {
				return 0, false
			}
			i += eolBytes
			i += handler(data[i:])
		} else {
			i++
		}
	}
	return i, true
}

// scanAttributeValue returns the index immediately following the attribute value.
func scanAttributeValue(data string, i int, handler newlineHandler, buffer *[]byte, bufferIx *int) (int, bool) {
	if i >= len(data) {
		return 0, false
	}
	switch b := data[i]; b {
	case '"', '\'':
		i++
		for i < len(data) {
			if data[i] == b {
				return i + 1, true
			}
			if eolBytes, ok := scanEOL(data[i:]); ok {
				if handler == nil {
					return 0, false
				}
				i += eolBytes
				skippedBytes := handler(data[i:])
				if skippedBytes > 0 {
					*buffer = append(*buffer, data[*bufferIx:i]...)
					*bufferIx = i + skippedBytes
				}
				i += skippedBytes
			} else {
				i++
			}
		}
		return 0, false
	case ' ', '=', '>', '<', '`', '\n', '\r':
		return 0, false
	default:
		// unquoted attribute value
		i += scanAttrValueChars(data[i:])
	}
	return i, true
}

// unescape removes backslash escapes and resolves entities.
func unescape(input string, isInTable bool) string {
	var result strings.Builder
	mark := 0
	i := 0
	for i < len(input) {
		switch {
		// Tables are special, because they're parsed as-if the tables were parsed in a
		// discrete pass, changing `\|` to `|`, and then passing the changed string to the
		// inline parser.
		case isInTable && strings.HasPrefix(input[i:], `\\|`):
			// even number of `\`s before pipe
			result.WriteString(input[mark:i])
			mark = i + 2
			i += 3
		case input[i] == '\\' && i+1 < len(input) && isASCIIPunctuation(input[i+1]):
			result.WriteString(input[mark:i])
			mark = i + 1
			i += 2
		case input[i] == '&':
			if n, value, ok := scanEntity(input[i:]); ok {
				result.WriteString(input[mark:i])
				result.WriteString(value)
				i += n
				mark = i
			} else {
				i++
			}
		case input[i] == '\r':
			result.WriteString(input[mark:i])
			i++
			mark = i
		default:
			i++
		}
	}
	if mark == 0 {
		return input
	}
	result.WriteString(input[mark:])
	return result.String()
}

// startsHTMLBlockType6 assumes data is preceded by `<`.
func startsHTMLBlockType6(data string) bool {
	i := scanCh(data, '/')
	tail := data[i:]
	n := scanWhile(tail, isASCIIAlphanumeric)
	if !isHTMLTag(tail[:n]) {
		return false
	}
	// Starting condition says the next byte must be either a space, a tab, the end of the line,
	// the string >, or the string />
	tail = tail[n:]
	return len(tail) == 0 || tail[0] == ' ' || tail[0] == '\t' || tail[0] == '\r' ||
		tail[0] == '\n' || tail[0] == '>' || strings.HasPrefix(tail, "/>")
}

func isHTMLTag(tag string) bool {
	lo, hi := 0, len(htmlTags)
	for lo < hi {
		mid := (lo + hi) / 2
		switch c := compareTag(htmlTags[mid], tag); {
		case c == 0:
			return true
		case c < 0:
			lo = mid + 1
		default:
			hi = mid
		}
	}
	return false
}

// compareTag compares a lower case probe with a tag, case insensitively.
func compareTag(probe, tag string) int {
	for i := 0; i < len(probe) && i < len(tag); i++ {
		a, b := probe[i], tag[i]|0x20
		if a != b {
			if a < b {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(probe) < len(tag):
		return -1
	case len(probe) > len(tag):
		return 1
	}
	return 0
}

// scanHTMLType7 assumes that data starts with `<` and returns the index directly after the
// HTML tag.
func scanHTMLType7(data string) bool {
	// Block type html does not allow for newlines, so we do not pass a newline handler.
	_, i, ok := scanHTMLBlockInner(data, nil)
	if !ok {
		return false
	}
	_, ok = scanBlankLine(data[i:])
	return ok
}

// scanHTMLBlockInner assumes that data starts with `<`. It returns the HTML (only when some
// bytes were skipped, because the HTML spans several lines of a container) and the number of
// bytes scanned.
func scanHTMLBlockInner(data string, handler newlineHandler) ([]byte, int, bool) {
	var buffer []byte
	lastBufIndex := 0

	closeTagBytes := scanCh(data[1:], '/')
	l := scanWhile(data[1+closeTagBytes:], isASCIIAlpha)
	if l == 0 {
		return nil, 0, false
	}
	i := 1 + closeTagBytes + l
	i += scanWhile(data[i:], isASCIILetterDigitDash)

	if closeTagBytes == 0 {
		for {
			oldI := i
			for {
				i += scanWhitespaceNoNL(data[i:])
				eolBytes, ok := scanEOL(data[i:])
				if !ok {
					break
				}
				if eolBytes == 0 || handler == nil {
					return nil, 0, false
				}
				i += eolBytes
				skippedBytes := handler(data[i:])
				if skippedBytes > 0 {
					buffer = append(buffer, data[lastBufIndex:i]...)
					i += skippedBytes
					lastBufIndex = i
				}
			}
			if i < len(data) && (data[i] == '/' || data[i] == '>') {
				break
			}
			if oldI == i {
				// No whitespace, which is mandatory.
				return nil, 0, false
			}
			var ok bool
			i, ok = scanAttribute(data, i, handler, &buffer, &lastBufIndex)
			if !ok {
				return nil, 0, false
			}
		}
	}

	i += scanWhitespaceNoNL(data[i:])

	if closeTagBytes == 0 {
		i += scanCh(data[i:], '/')
	}

	if i >= len(data) || data[i] != '>' {
		return nil, 0, false
	}
	i++
	if len(buffer) > 0 {
		buffer = append(buffer, data[lastBufIndex:i]...)
	}
	return buffer, i, true
}

// scanAutolink returns the next byte offset, the URI and the link type.
func scanAutolink(text string, startIx int) (int, string, LinkType, bool) {
	if n, uri, ok := scanURI(text, startIx); ok {
		return n, uri, LinkAutolink, true
	}
	if n, uri, ok := scanEmail(text, startIx); ok {
		return n, uri, LinkEmail, true
	}
	return 0, "", 0, false
}

func scanURI(text string, startIx int) (int, string, bool) {
	bytes := text[startIx:]

	// scheme's first byte must be an ascii letter
	if len(bytes) == 0 || !isASCIIAlpha(bytes[0]) {
		return 0, "", false
	}

	i := 1
	for i < len(bytes) {
		c := bytes[i]
		i++
		if isASCIIAlphanumeric(c) || c == '.' || c == '-' || c == '+' {
			continue
		}
		if c == ':' {
			break
		}
		return 0, "", false
	}

	// scheme length must be between 2 and 32 characters long. scheme must be followed by colon
	if i < 3 || i > 33 {
		return 0, "", false
	}

	for i < len(bytes) {
		switch b := bytes[i]; {
		case b == '>':
			return startIx + i + 1, text[startIx : startIx+i], true
		case b <= ' ' || b == '<':
			return 0, "", false
		}
		i++
	}
	return 0, "", false
}

func scanEmail(text string, startIx int) (int, string, bool) {
	bytes := text[startIx:]
	i := 0

	for i < len(bytes) {
		c := bytes[i]
		i++
		if isASCIIAlphanumeric(c) || strings.IndexByte(".!#$%&'*+/=?^_`{|}~-", c) >= 0 {
			continue
		}
		if c == '@' && i > 1 {
			break
		}
		return 0, "", false
	}

	for {
		labelStartIx := i
		freshLabel := true

		for i < len(bytes) {
			c := bytes[i]
			if isASCIIAlphanumeric(c) {
			} else if c == '-' && freshLabel {
				return 0, "", false
			} else if c != '-' {
				break
			}
			freshLabel = false
			i++
		}

		if i == labelStartIx || i-labelStartIx > 63 || bytes[i-1] == '-' {
			return 0, "", false
		}

		if i >= len(bytes) || bytes[i] != '.' {
			break
		}
		i++
	}

	if i >= len(bytes) || bytes[i] != '>' {
		return 0, "", false
	}
	return startIx + i + 1, text[startIx : startIx+i], true
}

// htmlScanGuard records, for each kind of inline HTML, the index before which a scan always
// fails.
type htmlScanGuard struct {
	cdata, processing, declaration, comment int
}

// scanInlineHTMLComment scans a comment, declaration, or CDATA section, with the initial "<!"
// already consumed. It returns the byte offset on match.
func scanInlineHTMLComment(bytes string, ix int, guard *htmlScanGuard) (int, bool) {
	if ix >= len(bytes) {
		return 0, false
	}
	c := bytes[ix]
	ix++
	switch {
	case c == '-' && ix > guard.comment:
		// HTML comment needs two hyphens after the !.
		if ix >= len(bytes) {
			return 0, false
		}
		if bytes[ix] != '-' {
			return 0, false
		}
		// Point the cursor at the second hyphen, so that the loop covers `<!-->`.
		ix--
		for {
			x := strings.IndexByte(bytes[ix:], '-')
			if x < 0 {
				return 0, false
			}
			ix += x + 1
			guard.comment = ix
			if strings.HasPrefix(bytes[ix:], "->") {
				return ix + 2, true
			}
		}
	case c == '[' && strings.HasPrefix(bytes[ix:], "CDATA[") && ix > guard.cdata:
		ix += len("CDATA[")
		if x := strings.IndexByte(bytes[ix:], ']'); x >= 0 {
			ix += x
		} else {
			ix = len(bytes)
		}
		closeBrackets := scanChRepeat(bytes[ix:], ']')
		ix += closeBrackets
		if closeBrackets == 0 || ix >= len(bytes) || bytes[ix] != '>' {
			guard.cdata = ix
			return 0, false
		}
		return ix + 1, true
	case isASCIIAlpha(c) && ix > guard.declaration:
		if x := strings.IndexByte(bytes[ix:], '>'); x >= 0 {
			return ix + x + 1, true
		}
		guard.declaration = len(bytes)
		return 0, false
	}
	return 0, false
}

// scanInlineHTMLProcessing scans a processing directive, with the initial "<?" already
// consumed. It returns the next byte offset on success.
func scanInlineHTMLProcessing(bytes string, ix int, guard *htmlScanGuard) (int, bool) {
	if ix <= guard.processing {
		return 0, false
	}
	for {
		offset := strings.IndexByte(bytes[ix:], '?')
		if offset < 0 {
			break
		}
		ix += offset + 1
		if ix < len(bytes) && bytes[ix] == '>' {
			return ix + 1, true
		}
	}
	guard.processing = ix
	return 0, false
}

// scanLinkLabelRest scans a link label after its `[`. It returns the number of bytes scanned
// (including the closing `]`) and the label with its whitespace normalized. linebreakHandler
// returns the number of container bytes to skip after a line break, or false to stop.
func scanLinkLabelRest(text string, linebreakHandler func(bytes string) (int, bool), isInTable bool) (int, string, bool) {
	bytes := text
	ix := 0
	onlyWhiteSpace := true
	codepoints := 0
	var label strings.Builder
	mark := 0

	for {
		if codepoints >= 1000 {
			return 0, "", false
		}
		if ix >= len(bytes) {
			return 0, "", false
		}
		b := bytes[ix]
		switch {
		case b == '[':
			return 0, "", false
		case b == ']':
			goto done
		case b == '|' && isInTable && ix != 0 && bytes[ix-1] == '\\':
			label.WriteString(text[mark : ix-1])
			label.WriteByte('|')
			ix++
			onlyWhiteSpace = false
			mark = ix
		case b == '\\' && isInTable && ix+1 < len(bytes) && bytes[ix+1] == '|':
			label.WriteString(text[mark:ix])
			label.WriteByte('|')
			ix += 2
			codepoints++
			onlyWhiteSpace = false
			mark = ix
		case b == '\\' && ix+1 >= len(bytes):
			return 0, "", false
		case b == '\\' && isASCIIPunctuation(bytes[ix+1]):
			ix += 2
			codepoints += 2
			onlyWhiteSpace = false
		case isASCIIWhitespace(b):
			whitespaces := 0
			linebreaks := 0
			whitespaceStart := ix
			for ix < len(bytes) && isASCIIWhitespace(bytes[ix]) {
				if eolBytes, ok := scanEOL(bytes[ix:]); ok {
					linebreaks++
					if linebreaks > 1 {
						return 0, "", false
					}
					ix += eolBytes
					skip, ok := linebreakHandler(bytes[ix:])
					if !ok {
						return 0, "", false
					}
					ix += skip
					whitespaces += 2 // indicate that we need to replace
				} else {
					if bytes[ix] == ' ' {
						whitespaces++
					} else {
						whitespaces += 2
					}
					ix++
				}
			}
			if whitespaces > 1 {
				label.WriteString(text[mark:whitespaceStart])
				label.WriteByte(' ')
				mark = ix
				codepoints += ix - whitespaceStart
			} else {
				codepoints++
			}
		default:
			onlyWhiteSpace = false
			ix++
			if b&0b1000_0000 != 0 {
				codepoints++
			}
		}
	}
done:
	if onlyWhiteSpace {
		return 0, "", false
	}
	const asciiWS = " \r\n\t"
	if mark == 0 {
		return ix + 1, strings.Trim(text[:ix], asciiWS), true
	}
	label.WriteString(text[mark:ix])
	return ix + 1, strings.Trim(label.String(), asciiWS), true
}

// foldCase is the key of a link label: unicase's full Unicode case folding.
func foldCase(s string) string {
	var b strings.Builder
	for _, c := range s {
		if f, ok := caseFolds[c]; ok {
			b.WriteString(f)
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}
