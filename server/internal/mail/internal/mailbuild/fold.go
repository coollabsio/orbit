// Package mailbuild is a byte-exact copy of the output of mail-builder 1.0.0 (the golden files) for the parts that
// mail.BuildMessage uses: header folding, RFC 2047 encoded words, RFC 2231 parameters, the MIME
// tree and the automatic transfer-encoding choice.
//
// Header values must not hold CR, LF or tab: BuildMessage rejects every control character before
// a value reaches this package, so the line-break branches of mail-builder's folder are not implemented.
package mailbuild

import (
	"math"
	"math/bits"
)

// writer is mail-builder's Writer over a Vec<u8>.
type writer struct{ b []byte }

func (w *writer) str(s string)    { w.b = append(w.b, s...) }
func (w *writer) bytes(p []byte)  { w.b = append(w.b, p...) }
func (w *writer) byte(c byte)     { w.b = append(w.b, c) }
func (w *writer) escaped(c byte)  { w.b = append(w.b, '=', hexUpper[c>>4], hexUpper[c&15]) }
func satSub(a, b int) int         { return max(a-b, 0) }
func satAdd(a, b int) int         { return int(min(uint64(a)+uint64(b), math.MaxInt)) }
func isBreak(c byte) bool         { return c == ' ' || c == '\t' || c == '\r' || c == '\n' }
func lineLimit(pending uint8) int { return foldTarget - int((pending&encodedLine)>>1) }
func base64EncodedLen(n int) int  { return (n + 2) / 3 * 4 }

const hexUpper = "0123456789ABCDEF"

const (
	foldTarget        = 78
	maxEncodedWord    = 75
	encodedLineTarget = 76
	qUTF8             = "=?utf-8?Q?"
	qASCII            = "=?us-ascii?Q?"
	bUTF8             = "=?utf-8?B?"
	bOverhead         = len(bUTF8) + 2
	maxQCharLen       = 12
	maxBCharLen       = 8

	pendingNone      uint8 = 0
	pendingSpace     uint8 = 1
	pendingSemicolon uint8 = 2
	separatorMask    uint8 = 3
	encodedLine      uint8 = 4
)

// folder is mail-builder's FoldWriter: the caller writes unbreakable atoms and foldable
// separators, the folder decides where lines break.
type folder struct {
	w         *writer
	column    int
	lineStart int
	pending   uint8
}

func newFolder(w *writer, column int) *folder {
	if column >= foldTarget {
		return &folder{w: w, column: column, lineStart: 0, pending: pendingSpace}
	}
	return &folder{w: w, column: column, lineStart: column, pending: pendingNone}
}

func (f *folder) canFold() bool     { return f.column > f.lineStart }
func (f *folder) write(s string)    { f.w.str(s); f.column += len(s) }
func (f *folder) writeByte(c byte)  { f.w.byte(c); f.column++ }
func (f *folder) space()            { f.pending = f.pending&encodedLine | pendingSpace }
func (f *folder) semicolon()        { f.pending = f.pending&encodedLine | pendingSemicolon }
func (f *folder) separatorLen() int { return int(f.pending & separatorMask) }
func (f *folder) finish()           { f.w.str("\r\n") }
func (f *folder) fits(n int) bool   { return !f.canFold() || f.column+n <= lineLimit(f.pending) }
func (f *folder) certainlyFits(n int) bool {
	return f.column+f.separatorLen()+n <= lineLimit(f.pending)
}

func (f *folder) wordFits(n int) bool {
	return f.column+f.separatorLen()+n <= encodedLineTarget || (f.canFold() && n < encodedLineTarget)
}

func (f *folder) beginAtom(n int) {
	pending := f.pending
	separator := int(pending & separatorMask)
	if separator == 0 {
		return
	}
	if f.canFold() && f.column+separator+n > lineLimit(pending) {
		if separator == 2 {
			f.w.str(";\r\n ")
		} else {
			f.w.str("\r\n ")
		}
		f.pending = pendingNone
		f.column = 1
		f.lineStart = 1
	} else {
		if separator == 2 {
			f.w.str("; ")
		} else {
			f.w.byte(' ')
		}
		f.pending = pending & encodedLine
		f.column += separator
	}
}

func (f *folder) beginWord(n int) {
	f.pending |= encodedLine
	f.beginAtom(n)
	f.pending |= encodedLine
}

// keepWS writes a whitespace run (spaces only, see the package doc) or folds before it.
func (f *folder) keepWS(ws string, atomLen int) {
	if ws == "" {
		return
	}
	if f.canFold() && f.column+len(ws)+atomLen > lineLimit(f.pending) {
		if ws == " " {
			f.w.str("\r\n ")
		} else {
			f.w.str("\r\n")
			f.w.str(ws)
		}
		f.pending = pendingNone
		f.column = len(ws)
		f.lineStart = len(ws)
	} else {
		f.write(ws)
	}
}

func (f *folder) takeWordBudget(overhead, minPayload, reserve, lower, upper int, whole func() int) int {
	room := satSub(encodedLineTarget, f.column+f.separatorLen()+reserve)
	keepLine := !f.canFold() || room >= maxEncodedWord || room >= upper
	if !keepLine && room >= min(lower, overhead+minPayload) {
		need := whole()
		if need > maxEncodedWord {
			need = overhead + minPayload
		}
		keepLine = room >= need
	}
	if keepLine {
		f.beginAtom(0)
	} else {
		// Encoded words never follow a ';' (parameters use RFC 2231), so the fold is "\r\n ".
		f.w.str("\r\n ")
		f.column = 1
		f.lineStart = 1
		room = encodedLineTarget - 1 - reserve
	}
	f.pending = encodedLine
	return max(satSub(min(room, maxEncodedWord), overhead), minPayload)
}

// writeUnstructured writes value as unstructured text, folding before space runs.
func writeUnstructured(f *folder, value string) {
	if f.column+len(value) <= lineLimit(f.pending) {
		f.write(value)
		return
	}
	rest := value
	for rest != "" {
		ws := 0
		for ws < len(rest) && isBreak(rest[ws]) {
			ws++
		}
		after := rest[ws:]
		atom := 0
		for atom < len(after) && !isBreak(after[atom]) {
			atom++
		}
		if after == "" {
			f.write(rest[:ws])
			return
		}
		f.keepWS(rest[:ws], atom)
		f.write(after[:atom])
		rest = after[atom:]
	}
}

// qClass is the RFC 2047 "Q" class of a byte: 0 plain, 1 space, 2 escaped.
func qClass(c byte, phrase bool) int {
	if c == ' ' {
		return 1
	}
	if phrase {
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '!' || c == '*' || c == '+' || c == '-' || c == '/' {
			return 0
		}
		return 2
	}
	switch {
	case c == '=' || c == '?' || c == '_' || c == '\t' || c == '\r' || c == '\n' || c >= 127:
		return 2
	}
	return 0
}

func qByteLen(c byte, phrase bool) int {
	if qClass(c, phrase) == 2 {
		return 3
	}
	return 1
}

func qWholeLen(text string, maxLen int, phrase bool) int {
	if len(text) > maxLen {
		return math.MaxInt
	}
	n := 0
	for i := 0; i < len(text); i++ {
		n += qByteLen(text[i], phrase)
	}
	if n > maxLen {
		return math.MaxInt
	}
	return n
}

func utf8CharLen(c byte) int {
	if ones := bits.LeadingZeros8(^c); ones > 1 {
		return ones
	}
	return 1
}

// writeQPayload writes as much of text as fits in budget encoded bytes and returns the encoded
// length and the number of input bytes consumed.
func writeQPayload(w *writer, text string, budget int, phrase bool) (n, consumed int) {
	rest := text
	for {
		run := 0
		for run < len(rest) && qClass(rest[run], phrase) == 0 {
			run++
		}
		take := min(run, budget-n)
		if take > 0 {
			w.str(rest[:take])
			n += take
			rest = rest[take:]
		}
		if take < run || rest == "" {
			break
		}
		c := rest[0]
		chars := utf8CharLen(c)
		cost := chars * 3
		if chars == 1 {
			cost = qByteLen(c, phrase)
		}
		if n+cost > budget {
			break
		}
		chars = min(chars, len(rest))
		for i := 0; i < chars; i++ {
			// Plain bytes went out with the run above: this is a space or an escaped byte.
			if rest[i] == ' ' {
				w.byte('_')
			} else {
				w.escaped(rest[i])
			}
		}
		n += cost
		rest = rest[chars:]
	}
	return n, len(text) - len(rest)
}

// writeQWords writes text as RFC 2047 "Q" encoded words of at most 75 bytes.
func writeQWords(f *folder, text string, isASCII, phrase bool, tail string) {
	prefix := qUTF8
	if isASCII {
		prefix = qASCII
	}
	overhead := len(prefix) + 2
	maxPayload := maxEncodedWord - overhead
	rest := text
	for {
		budget := f.takeWordBudget(overhead, maxQCharLen, len(tail),
			satAdd(overhead, len(rest)), satAdd(overhead, len(rest)*3),
			func() int { return satAdd(overhead, qWholeLen(rest, maxPayload, phrase)) })
		f.write(prefix)
		n, consumed := writeQPayload(f.w, rest, budget, phrase)
		f.column += n
		f.write("?=")
		rest = rest[consumed:]
		if rest == "" {
			f.write(tail)
			return
		}
		f.space()
	}
}

func isCharBoundary(s string, i int) bool {
	return i == 0 || i >= len(s) || s[i]&0xC0 != 0x80
}

// writeBWords writes text as RFC 2047 "B" encoded words of at most 75 bytes.
func writeBWords(f *folder, text, tail string) {
	whole := bOverhead + base64EncodedLen(len(text))
	if whole <= maxEncodedWord && f.wordFits(whole+len(tail)) {
		f.beginWord(whole + len(tail))
		f.write(bUTF8)
		f.write(b64.EncodeToString([]byte(text)))
		f.write("?=")
		f.write(tail)
		return
	}
	rest := text
	for {
		whole := bOverhead + base64EncodedLen(len(rest))
		budget := f.takeWordBudget(bOverhead, maxBCharLen, len(tail), whole, whole, func() int { return whole })
		consumed := min(budget/4*3, len(rest))
		for consumed > 0 && !isCharBoundary(rest, consumed) {
			consumed--
		}
		f.write(bUTF8)
		f.write(b64.EncodeToString([]byte(rest[:consumed])))
		f.write("?=")
		rest = rest[consumed:]
		if rest == "" {
			f.write(tail)
			return
		}
		f.space()
	}
}
