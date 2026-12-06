package mimeparse

import (
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/traditionalchinese"
)

// mail-parser decodes the WHATWG encodings below with encoding_rs (`Encoding::new_decoder`, which sniffs a byte
// order mark first). golang.org/x/text has the same WHATWG index tables but recovers from malformed input
// differently, so the decoders here follow the algorithms of the Encoding Standard (https://encoding.spec.whatwg.org)
// as encoding_rs does, and use x/text only to look up the code point of one valid byte sequence.

// bomSniffing is encoding_rs BOM sniffing: a UTF-8, UTF-16BE or UTF-16LE byte order mark switches the decoder.
func bomSniffing(decode func([]byte) string) decoderFunc {
	return func(b []byte) string {
		switch {
		case len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF:
			return lossy(b[3:])
		case len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF:
			return whatwgUTF16(b[2:], true)
		case len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE:
			return whatwgUTF16(b[2:], false)
		}
		return decode(b)
	}
}

// whatwgUTF16 is the shared UTF-16 decoder of the Encoding Standard.
func whatwgUTF16(b []byte, bigEndian bool) string {
	var out strings.Builder
	leadSurrogate := -1
	i := 0
	for ; i+1 < len(b); i += 2 {
		unit := int(b[i])<<8 | int(b[i+1])
		if !bigEndian {
			unit = int(b[i+1])<<8 | int(b[i])
		}
		if leadSurrogate >= 0 {
			lead := leadSurrogate
			leadSurrogate = -1
			if unit >= 0xDC00 && unit <= 0xDFFF {
				out.WriteRune(rune(0x10000 + (lead-0xD800)<<10 + (unit - 0xDC00)))
				continue
			}
			// The code unit is processed again.
			out.WriteRune(utf8.RuneError)
		}
		switch {
		case unit >= 0xD800 && unit <= 0xDBFF:
			leadSurrogate = unit
		case unit >= 0xDC00 && unit <= 0xDFFF:
			out.WriteRune(utf8.RuneError)
		default:
			out.WriteRune(rune(unit))
		}
	}
	if leadSurrogate >= 0 || i < len(b) {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// lookup decodes one byte sequence with x/text: the code point when it is exactly one valid character.
func lookup(enc encoding.Encoding, seq []byte) rune {
	out, err := enc.NewDecoder().Bytes(seq)
	if err != nil {
		return -1
	}
	r, size := utf8.DecodeRune(out)
	if size != len(out) || r == utf8.RuneError {
		return -1
	}
	return r
}

// indexTable is a WHATWG index (pointer to code point, -1 for none), built once from x/text.
type indexTable struct {
	once  sync.Once
	size  int
	bytes func(pointer int) []byte
	enc   encoding.Encoding
	table []rune
}

func (t *indexTable) get(pointer int) rune {
	t.once.Do(func() {
		t.table = make([]rune, t.size)
		for p := range t.table {
			t.table[p] = lookup(t.enc, t.bytes(p))
		}
	})
	if pointer < 0 || pointer >= len(t.table) {
		return -1
	}
	return t.table[pointer]
}

var (
	// jis0208 by the Shift_JIS bytes of each pointer (rows past 94 are the NEC/IBM extensions).
	indexJIS0208 = &indexTable{size: 11280, enc: japanese.ShiftJIS, bytes: func(p int) []byte {
		lead, trail := p/188, p%188
		if lead < 0x1F {
			lead += 0x81
		} else {
			lead += 0xC1
		}
		if trail < 0x3F {
			trail += 0x40
		} else {
			trail += 0x41
		}
		return []byte{byte(lead), byte(trail)}
	}}
	indexJIS0212 = &indexTable{size: 94 * 94, enc: japanese.EUCJP, bytes: func(p int) []byte {
		return []byte{0x8F, byte(0xA1 + p/94), byte(0xA1 + p%94)}
	}}
	indexEUCKR = &indexTable{size: 126 * 190, enc: korean.EUCKR, bytes: func(p int) []byte {
		return []byte{byte(0x81 + p/190), byte(0x41 + p%190)}
	}}
	indexBig5 = &indexTable{size: 126 * 157, enc: traditionalchinese.Big5, bytes: func(p int) []byte {
		trail := p % 157
		if trail < 0x3F {
			trail += 0x40
		} else {
			trail += 0x62
		}
		return []byte{byte(0x81 + p/157), byte(trail)}
	}}
)

func isASCIIByte(b byte) bool { return b < 0x80 }

// writeOrError writes cp, or U+FFFD for -1.
func writeOrError(out *strings.Builder, cp rune) {
	if cp < 0 {
		out.WriteRune(utf8.RuneError)
	} else {
		out.WriteRune(cp)
	}
}

// whatwgShiftJIS is the Shift_JIS decoder.
func whatwgShiftJIS(b []byte) string {
	var out strings.Builder
	lead := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if lead != 0 {
			l := lead
			lead = 0
			cp := rune(-1)
			offset, leadOffset := 0x41, 0xC1
			if c < 0x7F {
				offset = 0x40
			}
			if l < 0xA0 {
				leadOffset = 0x81
			}
			if c >= 0x40 && c <= 0x7E || c >= 0x80 && c <= 0xFC {
				pointer := (l-leadOffset)*188 + int(c) - offset
				if pointer >= 8836 && pointer <= 10715 {
					out.WriteRune(rune(0xE000 - 8836 + pointer))
					continue
				}
				cp = indexJIS0208.get(pointer)
			}
			if cp >= 0 {
				out.WriteRune(cp)
				continue
			}
			if isASCIIByte(c) {
				i--
			}
			out.WriteRune(utf8.RuneError)
			continue
		}
		switch {
		case isASCIIByte(c) || c == 0x80:
			out.WriteRune(rune(c))
		case c >= 0xA1 && c <= 0xDF:
			out.WriteRune(rune(0xFF61 - 0xA1 + int(c)))
		case c >= 0x81 && c <= 0x9F || c >= 0xE0 && c <= 0xFC:
			lead = int(c)
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	if lead != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// whatwgEUCJP is the EUC-JP decoder.
func whatwgEUCJP(b []byte) string {
	var out strings.Builder
	lead := 0
	jis0212 := false
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case lead == 0x8E && c >= 0xA1 && c <= 0xDF:
			lead = 0
			out.WriteRune(rune(0xFF61 - 0xA1 + int(c)))
		case lead == 0x8F && c >= 0xA1 && c <= 0xFE:
			jis0212 = true
			lead = int(c)
		case lead != 0:
			l := lead
			lead = 0
			cp := rune(-1)
			if l >= 0xA1 && l <= 0xFE && c >= 0xA1 && c <= 0xFE {
				pointer := (l-0xA1)*94 + int(c) - 0xA1
				if jis0212 {
					cp = indexJIS0212.get(pointer)
				} else {
					cp = indexJIS0208.get(pointer)
				}
			}
			jis0212 = false
			if cp >= 0 {
				out.WriteRune(cp)
				continue
			}
			if isASCIIByte(c) {
				i--
			}
			out.WriteRune(utf8.RuneError)
		case isASCIIByte(c):
			out.WriteByte(c)
		case c == 0x8E || c == 0x8F || c >= 0xA1 && c <= 0xFE:
			lead = int(c)
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	if lead != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// whatwgEUCKR is the EUC-KR decoder.
func whatwgEUCKR(b []byte) string {
	var out strings.Builder
	lead := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if lead != 0 {
			l := lead
			lead = 0
			cp := rune(-1)
			if c >= 0x41 && c <= 0xFE {
				cp = indexEUCKR.get((l-0x81)*190 + int(c) - 0x41)
			}
			if cp >= 0 {
				out.WriteRune(cp)
				continue
			}
			if isASCIIByte(c) {
				i--
			}
			out.WriteRune(utf8.RuneError)
			continue
		}
		switch {
		case isASCIIByte(c):
			out.WriteByte(c)
		case c >= 0x81 && c <= 0xFE:
			lead = int(c)
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	if lead != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// whatwgBig5 is the Big5 decoder.
func whatwgBig5(b []byte) string {
	var out strings.Builder
	lead := 0
	for i := 0; i < len(b); i++ {
		c := b[i]
		if lead != 0 {
			l := lead
			lead = 0
			cp := rune(-1)
			offset := 0x62
			if c < 0x7F {
				offset = 0x40
			}
			if c >= 0x40 && c <= 0x7E || c >= 0xA1 && c <= 0xFE {
				pointer := (l-0x81)*157 + int(c) - offset
				switch pointer {
				case 1133:
					out.WriteString("Ê̄")
					continue
				case 1135:
					out.WriteString("Ê̌")
					continue
				case 1164:
					out.WriteString("ê̄")
					continue
				case 1166:
					out.WriteString("ê̌")
					continue
				}
				cp = indexBig5.get(pointer)
			}
			if cp >= 0 {
				out.WriteRune(cp)
				continue
			}
			if isASCIIByte(c) {
				i--
			}
			out.WriteRune(utf8.RuneError)
			continue
		}
		switch {
		case isASCIIByte(c):
			out.WriteByte(c)
		case c >= 0x81 && c <= 0xFE:
			lead = int(c)
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
	if lead != 0 {
		out.WriteRune(utf8.RuneError)
	}
	return out.String()
}

// whatwgGB18030 is the gb18030 decoder (also used for GBK, as the Encoding Standard does).
func whatwgGB18030(b []byte) string {
	var out strings.Builder
	// pending holds bytes put back into the input ("prepend"), read before b[i:].
	var pending []byte
	first, second, third := 0, 0, 0
	i := 0
	next := func() (byte, bool) {
		if len(pending) > 0 {
			c := pending[0]
			pending = pending[1:]
			return c, true
		}
		if i < len(b) {
			i++
			return b[i-1], true
		}
		return 0, false
	}
	for {
		c, ok := next()
		if !ok {
			if first != 0 || second != 0 || third != 0 {
				out.WriteRune(utf8.RuneError)
			}
			return out.String()
		}
		switch {
		case third != 0:
			if c < 0x30 || c > 0x39 {
				pending = append([]byte{byte(second), byte(third), c}, pending...)
				first, second, third = 0, 0, 0
				out.WriteRune(utf8.RuneError)
				continue
			}
			cp := gb18030FourByte(first-0x81, second-0x30, third-0x81, int(c)-0x30)
			first, second, third = 0, 0, 0
			writeOrError(&out, cp)
		case second != 0:
			if c >= 0x81 && c <= 0xFE {
				third = int(c)
				continue
			}
			pending = append([]byte{byte(second), c}, pending...)
			first, second = 0, 0
			out.WriteRune(utf8.RuneError)
		case first != 0:
			if c >= 0x30 && c <= 0x39 {
				second = int(c)
				continue
			}
			lead := first
			first = 0
			if cp := gb18030TwoByte(byte(lead-0x81), c); cp >= 0 {
				out.WriteRune(cp)
				continue
			}
			if isASCIIByte(c) {
				pending = append([]byte{c}, pending...)
			}
			out.WriteRune(utf8.RuneError)
		case isASCIIByte(c):
			out.WriteByte(c)
		case c == 0x80:
			out.WriteRune(0x20AC)
		case c >= 0x81 && c <= 0xFE:
			first = int(c)
		default:
			out.WriteRune(utf8.RuneError)
		}
	}
}

// gb18030TwoByte ports the two-byte branch of encoding_rs's gb18030 decoder, whose index (unlike x/text's)
// maps the user-defined areas to the Private Use Area and has the GB18030-2022 changes. first is the lead
// byte minus 0x81. It returns -1 when second is not a trail byte.
func gb18030TwoByte(first, second byte) rune {
	gbkTrail := func(last byte) (int, bool) {
		if t := second - 0x40; t <= 0x7E-0x40 {
			return int(t), true
		}
		if second-0x80 > last-0x80 {
			return 0, false
		}
		return int(second - 0x41), true
	}
	if first < 0x20 {
		// GBK ideographs above GB2312.
		trail, ok := gbkTrail(0xFE)
		if !ok {
			return -1
		}
		return rune(mapWithRanges(encGbkTopIdeographPointers[:], encGbkTopIdeographOffsets[:], uint16(int(first)*190+trail)))
	}
	if t := second - 0xA1; t <= 0xFE-0xA1 {
		// GB2312.
		switch {
		case first-0x2F < 0x77-0x2F:
			return rune(encGb2312Hanzi[int(first-0x2F)*94+int(t)])
		case first == 0x20:
			return rune(encGb2312Symbols[t])
		case first == 0x25 && int(t-63) < len(encGb2312SymbolsAfterGreek):
			return rune(encGb2312SymbolsAfterGreek[t-63])
		case first == 0x27 && int(t) < len(encGb2312Pinyin):
			return rune(encGb2312Pinyin[t])
		case first > 0x76:
			return rune(0xE234 + int(first-0x77)*94 + int(t))
		default:
			return rune(mapWithRanges(encGb2312OtherPointers[:len(encGb2312OtherPointers)-1],
				encGb2312OtherUnsortedOffsets[:], uint16(int(first-0x21)*94+int(t))))
		}
	}
	// GBK range on the left of GB2312.
	trail, ok := gbkTrail(0xA0)
	if !ok {
		return -1
	}
	const width = 190 - 94
	left := int(first-0x20)*width + trail
	switch ideograph := left - (0x29-0x20)*width; {
	case ideograph >= 0 && ideograph < (0x7D-0x29)*width-5:
		return rune(mapWithRanges(encGbkLeftIdeographPointers[:], encGbkLeftIdeographOffsets[:], uint16(ideograph)))
	case left < (0x29-0x20)*width:
		return rune(mapWithRanges(encGbkOtherPointers[:len(encGbkOtherPointers)-1], encGbkOtherUnsortedOffsets[:], uint16(left)))
	default:
		return rune(encGbkBottom[left-((0x7D-0x20)*width-5)])
	}
}

// gb18030FourByte ports the four-byte branch of encoding_rs's gb18030 decoder; the arguments are the bytes
// minus their range starts. It returns -1 for a pointer outside the ranges.
func gb18030FourByte(first, second, third, fourth int) rune {
	pointer := first*(10*126*10) + second*(10*126) + third*10 + fourth
	switch {
	case pointer == 7457:
		return 0xE7C7
	case pointer <= 39419:
		return rune(mapWithRanges(encGb18030RangePointers[:], encGb18030RangeOffsets[:], uint16(pointer)))
	case pointer >= 189_000 && pointer <= 1_237_575:
		return rune(pointer - 189_000 + 0x10000)
	}
	return -1
}

// mapWithRanges is encoding_rs's map_with_ranges: haystack is sorted, and a needle between two entries maps
// to the lower entry's value plus the distance.
func mapWithRanges(haystack, other []uint16, needle uint16) uint16 {
	i := sort.Search(len(haystack), func(i int) bool { return haystack[i] >= needle })
	if i < len(haystack) && haystack[i] == needle {
		return other[i]
	}
	return other[i-1] + (needle - haystack[i-1])
}

// whatwgISO2022JP is the ISO-2022-JP decoder.
func whatwgISO2022JP(b []byte) string {
	const (
		stASCII = iota
		stRoman
		stKatakana
		stLeadByte
		stTrailByte
		stEscapeStart
		stEscape
	)
	var out strings.Builder
	state, outputState := stASCII, stASCII
	lead := 0
	outputFlag := false
	var pending []int // -1 is end of input put back
	i := 0
	next := func() int {
		if len(pending) > 0 {
			c := pending[0]
			pending = pending[1:]
			return c
		}
		if i < len(b) {
			i++
			return int(b[i-1])
		}
		return -1
	}
	for {
		c := next()
		switch state {
		case stASCII, stRoman, stKatakana, stLeadByte:
			if c == 0x1B {
				state = stEscapeStart
				continue
			}
			if c < 0 {
				return out.String()
			}
			outputFlag = false
			switch {
			case state == stASCII && c <= 0x7F && c != 0x0E && c != 0x0F:
				out.WriteByte(byte(c))
			case state == stRoman && c == 0x5C:
				out.WriteRune(0xA5)
			case state == stRoman && c == 0x7E:
				out.WriteRune(0x203E)
			case state == stRoman && c <= 0x7F && c != 0x0E && c != 0x0F:
				out.WriteByte(byte(c))
			case state == stKatakana && c >= 0x21 && c <= 0x5F:
				out.WriteRune(rune(0xFF61 - 0x21 + c))
			case state == stLeadByte && c >= 0x21 && c <= 0x7E:
				lead = c
				state = stTrailByte
			default:
				out.WriteRune(utf8.RuneError)
			}
		case stTrailByte:
			switch {
			case c == 0x1B:
				state = stEscapeStart
				out.WriteRune(utf8.RuneError)
			case c >= 0x21 && c <= 0x7E:
				state = stLeadByte
				writeOrError(&out, indexJIS0208.get((lead-0x21)*94+c-0x21))
			case c < 0:
				state = stLeadByte
				pending = append([]int{c}, pending...)
				out.WriteRune(utf8.RuneError)
			default:
				state = stLeadByte
				out.WriteRune(utf8.RuneError)
			}
		case stEscapeStart:
			if c == 0x24 || c == 0x28 {
				lead = c
				state = stEscape
				continue
			}
			pending = append([]int{c}, pending...)
			outputFlag = false
			state = outputState
			out.WriteRune(utf8.RuneError)
		case stEscape:
			l := lead
			lead = 0
			newState := -1
			switch {
			case l == 0x28 && c == 0x42:
				newState = stASCII
			case l == 0x28 && c == 0x4A:
				newState = stRoman
			case l == 0x28 && c == 0x49:
				newState = stKatakana
			case l == 0x24 && (c == 0x40 || c == 0x42):
				newState = stLeadByte
			}
			if newState >= 0 {
				state, outputState = newState, newState
				output := outputFlag
				outputFlag = true
				if output {
					out.WriteRune(utf8.RuneError)
				}
				continue
			}
			pending = append([]int{l, c}, pending...)
			outputFlag = false
			state = outputState
			out.WriteRune(utf8.RuneError)
		}
	}
}

// whatwgSingleByte is a single-byte WHATWG decoder from an x/text charmap; bytes x/text leaves undefined in
// 0x80-0x9F decode to the C1 control of the same value, as in the WHATWG indexes.
func whatwgSingleByte(cm *charmap.Charmap) func([]byte) string {
	var table [128]rune
	for i := range table {
		r := cm.DecodeByte(byte(0x80 + i))
		if r == utf8.RuneError && i < 0x20 {
			r = rune(0x80 + i)
		}
		table[i] = r
	}
	return func(b []byte) string {
		var out strings.Builder
		for _, c := range b {
			if c < 0x80 {
				out.WriteByte(c)
			} else {
				out.WriteRune(table[c-0x80])
			}
		}
		return out.String()
	}
}

func whatwgXUserDefined(b []byte) string {
	var out strings.Builder
	for _, c := range b {
		if c < 0x80 {
			out.WriteByte(c)
		} else {
			out.WriteRune(rune(0xF780 + int(c) - 0x80))
		}
	}
	return out.String()
}

func whatwgReplacement(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	return "�"
}
