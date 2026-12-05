package mail

// SPF (RFC 7208) as mail-auth 0.13.3 implements it. The record
// parser and the evaluation keep mail-auth's quirks on purpose (see the comments), so a record gets the verdict that
// Orbit 0.5.1 gave it. The `exp=` text and the report tags (`ra=`, `rp=`, `rr=`) are parsed but not evaluated:
// Orbit keeps only the result, which they do not change.

import (
	"context"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type spfQualifier uint8

const (
	spfQualPass spfQualifier = iota
	spfQualFail
	spfQualSoftFail
	spfQualNeutral
)

func (q spfQualifier) verdict() Verdict {
	switch q {
	case spfQualFail:
		return VerdictFail
	case spfQualSoftFail:
		return VerdictSoftFail
	case spfQualNeutral:
		return VerdictNeutral
	}
	return VerdictPass
}

type spfMechKind uint8

const (
	spfAll spfMechKind = iota
	spfInclude
	spfA
	spfMx
	spfPtr
	spfIP4
	spfIP6
	spfExists
)

// spfDirective is one qualifier and mechanism. The prefix lengths stand in for mail-auth's masks.
type spfDirective struct {
	qualifier spfQualifier
	kind      spfMechKind
	macro     spfMacro   // include, a, mx, ptr, exists
	addr      netip.Addr // ip4, ip6
	ip4Len    int        // ip4, a, mx
	ip6Len    int        // ip6, a, mx
}

func (d *spfDirective) needsPtr() bool {
	switch d.kind {
	case spfInclude, spfA, spfMx, spfExists:
		return d.macro.needsPtr()
	}
	return false
}

type spfRecord struct {
	directives []spfDirective
	redirect   *spfMacro
	exp        *spfMacro
}

// ---------------------------------------------------------------- macros

type spfVar uint8

const (
	spfVarSender spfVar = iota
	spfVarSenderLocalPart
	spfVarSenderDomainPart
	spfVarDomain
	spfVarIP
	spfVarValidatedDomain
	spfVarIPVersion
	spfVarHeloDomain
	spfVarSmtpIP
	spfVarHostDomain
	spfVarCurrentTime
)

type spfMacroKind uint8

const (
	spfMacroNone spfMacroKind = iota
	spfMacroLiteral
	spfMacroVariable
	spfMacroList
)

type spfMacro struct {
	kind       spfMacroKind
	literal    []byte
	letter     spfVar
	numParts   uint32
	reverse    bool
	escape     bool
	delimiters uint64
	list       []spfMacro
}

const spfDefaultDelimiters = uint64(1) << ('.' - '+')

func (m *spfMacro) needsPtr() bool {
	switch m.kind {
	case spfMacroVariable:
		return m.letter == spfVarValidatedDomain
	case spfMacroList:
		for i := range m.list {
			if m.list[i].kind == spfMacroVariable && m.list[i].letter == spfVarValidatedDomain {
				return true
			}
		}
	}
	return false
}

type spfVars struct {
	vars [11][]byte
}

func (v *spfVars) setIP(ip netip.Addr) {
	if ip.Is4() {
		b := ip.As4()
		dotted := []byte(netip.AddrFrom4(b).String())
		v.vars[spfVarIPVersion] = []byte("in-addr")
		v.vars[spfVarIP] = dotted
		v.vars[spfVarSmtpIP] = dotted
		return
	}
	b := ip.As16()
	var segments []byte
	for _, octet := range b {
		for _, nibble := range [2]byte{octet >> 4, octet & 0x0f} {
			if len(segments) > 0 {
				segments = append(segments, '.')
			}
			segments = append(segments, "0123456789abcdef"[nibble])
		}
	}
	v.vars[spfVarIPVersion] = []byte("ip6")
	v.vars[spfVarIP] = segments
	v.vars[spfVarSmtpIP] = []byte(ip.String())
}

func (v *spfVars) setSender(value []byte) {
	for pos, ch := range value {
		if ch == '@' {
			if pos > 0 {
				v.vars[spfVarSenderLocalPart] = value[:pos]
			}
			v.vars[spfVarSenderDomainPart] = value[pos+1:]
			break
		}
	}
	v.vars[spfVarSender] = value
}

func (m spfMacro) isVerbatim() bool {
	return m.numParts == 0 && !m.reverse && !m.escape && m.delimiters == spfDefaultDelimiters
}

func (m spfMacro) isDelimiter(ch byte) bool {
	offset := ch - '+'
	return offset <= '_'-'+' && m.delimiters&(uint64(1)<<offset) != 0
}

func (v *spfVars) value(letter spfVar) []byte {
	if letter == spfVarCurrentTime && len(v.vars[letter]) == 0 {
		return []byte(strconv.FormatUint(uint64(time.Now().Unix()), 10))
	}
	return v.vars[letter]
}

// appendTransformed splits the value at the delimiters, keeps the last numParts parts (reversed first when asked),
// joins them with dots and escapes them for `%{X}`.
func appendTransformed(result, value []byte, m spfMacro, fqdn bool) []byte {
	var parts [][]byte
	start := 0
	for i, ch := range value {
		if m.isDelimiter(ch) {
			parts = append(parts, value[start:i])
			start = i + 1
		}
	}
	parts = append(parts, value[start:])
	if m.reverse {
		for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
			parts[i], parts[j] = parts[j], parts[i]
		}
	}
	skipped := 0
	if m.numParts != 0 {
		skipped = len(parts) - min(len(parts), int(m.numParts))
	}
	begin := len(result)
	for pos, part := range parts[skipped:] {
		if pos > 0 {
			result = append(result, '.')
		}
		if !m.escape {
			result = append(result, part...)
			continue
		}
		for _, ch := range part {
			if isASCIIAlnum(ch) || ch == '-' || ch == '.' || ch == '_' || ch == '~' {
				result = append(result, ch)
			} else {
				result = append(result, '%', "0123456789abcdef"[ch>>4], "0123456789abcdef"[ch&0x0f])
			}
		}
	}
	if fqdn && (len(result) == begin || result[len(result)-1] != '.') {
		result = append(result, '.')
	}
	return result
}

// eval expands the macro; a missing macro is `def` (the current domain). A single verbatim variable gets no trailing
// dot, a list always does (mail-auth's behavior).
func (m *spfMacro) eval(vars *spfVars, def string, fqdn bool) string {
	switch m.kind {
	case spfMacroLiteral:
		return utf8OrEmpty(m.literal)
	case spfMacroVariable:
		value := vars.value(m.letter)
		if len(value) == 0 || m.isVerbatim() {
			return utf8OrEmpty(value)
		}
		return utf8OrEmpty(appendTransformed(nil, value, *m, fqdn))
	case spfMacroList:
		var result []byte
		for _, item := range m.list {
			if item.kind == spfMacroLiteral {
				result = append(result, item.literal...)
				continue
			}
			value := vars.value(item.letter)
			if len(value) == 0 || item.isVerbatim() {
				result = append(result, value...)
			} else {
				result = appendTransformed(result, value, item, false)
			}
		}
		if fqdn && len(result) > 0 && result[len(result)-1] != '.' {
			result = append(result, '.')
		}
		return utf8OrEmpty(result)
	}
	return def
}

func utf8OrEmpty(b []byte) string {
	if !utf8.Valid(b) {
		return ""
	}
	return string(b)
}

// ---------------------------------------------------------------- record parser

const (
	spfTermA        = uint64('a')
	spfTermPoison   = ^uint64(0)
	spfStopSpace    = ' '
	spfLastDelimOff = '_' - '+'
)

var (
	spfTermAll      = tagKey("all")
	spfTermExists   = tagKey("exists")
	spfTermExp      = tagKey("exp")
	spfTermInclude  = tagKey("include")
	spfTermIP4      = tagKey("ip4")
	spfTermIP6      = tagKey("ip6")
	spfTermMx       = tagKey("mx")
	spfTermPtr      = tagKey("ptr")
	spfTermRedirect = tagKey("redirect")
	spfTermRa       = tagKey("ra")
	spfTermRp       = tagKey("rp")
	spfTermRr       = tagKey("rr")
)

// parseSpf is `Spf::parse`: errors are maErrDNSInvalidRecordType (not an SPF record) or maErrParse.
func parseSpf(record []byte) (*spfRecord, error) {
	it := &tagIter{b: record}
	if key, ok := it.key(); !ok || key != uint64('v') || !it.matchBytes("spf1") {
		return nil, maErrDNSInvalidRecordType
	}
	if ch, ok := it.next(); ok && !isASCIISpace(ch) {
		return nil, maErrDNSInvalidRecordType
	}
	spf := &spfRecord{}
	for {
		term, qualifier, stop, ok := spfNextTerm(it)
		if !ok {
			return spf, nil
		}
		switch term {
		case spfTermA, spfTermMx:
			ip4Len, ip6Len := 32, 128
			var macro spfMacro
			switch stop {
			case ' ':
			case ':', '=':
				m, stop2, err := spfMacroString(it, false)
				if err != nil {
					return nil, err
				}
				macro = m
				if stop2 == '/' {
					if ip4Len, ip6Len, err = spfDualCidrLength(it); err != nil {
						return nil, err
					}
				} else if stop2 != ' ' {
					return nil, maErrParse
				}
			case '/':
				var err error
				if ip4Len, ip6Len, err = spfDualCidrLength(it); err != nil {
					return nil, err
				}
			default:
				return nil, maErrParse
			}
			kind := spfA
			if term == spfTermMx {
				kind = spfMx
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: kind, macro: macro, ip4Len: ip4Len, ip6Len: ip6Len})
		case spfTermAll:
			if stop != ' ' {
				return nil, maErrParse
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: spfAll})
		case spfTermInclude, spfTermExists:
			if stop != ':' {
				return nil, maErrParse
			}
			macro, stop2, err := spfMacroString(it, false)
			if err != nil {
				return nil, err
			}
			if stop2 != ' ' {
				return nil, maErrParse
			}
			kind := spfInclude
			if term == spfTermExists {
				kind = spfExists
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: kind, macro: macro})
		case spfTermIP4:
			if stop != ':' {
				return nil, maErrParse
			}
			addr, stop2, err := spfParseIP4(it)
			if err != nil {
				return nil, err
			}
			length := 32
			if stop2 == '/' {
				n, err := spfCidrLength(it)
				if err != nil {
					return nil, err
				}
				length = min(length, n)
			} else if stop2 != ' ' {
				return nil, maErrParse
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: spfIP4, addr: addr, ip4Len: length})
		case spfTermIP6:
			if stop != ':' {
				return nil, maErrParse
			}
			addr, stop2, err := spfParseIP6Addr(it)
			if err != nil {
				return nil, err
			}
			length := 128
			if stop2 == '/' {
				n, err := spfCidrLength(it)
				if err != nil {
					return nil, err
				}
				length = min(length, n)
			} else if stop2 != ' ' {
				return nil, maErrParse
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: spfIP6, addr: addr, ip6Len: length})
		case spfTermPtr:
			var macro spfMacro
			if stop == ':' {
				m, stop2, err := spfMacroString(it, false)
				if err != nil {
					return nil, err
				}
				macro, stop = m, stop2
			}
			if stop != ' ' {
				return nil, maErrParse
			}
			spf.directives = append(spf.directives, spfDirective{qualifier: qualifier, kind: spfPtr, macro: macro})
		case spfTermExp, spfTermRedirect:
			if stop != '=' {
				return nil, maErrParse
			}
			macro, stop2, err := spfMacroString(it, false)
			if err != nil {
				return nil, err
			}
			if stop2 != ' ' {
				return nil, maErrParse
			}
			if term == spfTermRedirect {
				if spf.redirect != nil {
					return nil, maErrParse
				}
				spf.redirect = &macro
			} else {
				if spf.exp != nil {
					return nil, maErrParse
				}
				spf.exp = &macro
			}
		case spfTermRa:
			spfSkipRa(it)
		case spfTermRp:
			if _, err := spfCidrLength(it); err != nil {
				return nil, err
			}
		case spfTermRr:
			if err := spfRr(it); err != nil {
				return nil, err
			}
		default:
			_, stop2, err := spfMacroString(it, false)
			if err != nil {
				return nil, err
			}
			if stop2 != ' ' {
				return nil, maErrParse
			}
		}
	}
}

// spfNextTerm reads the qualifiers and the term name. A term that starts at a stop byte ends the record silently
// (mail-auth returns None there), and an unknown name parses its value as a macro string.
func spfNextTerm(it *tagIter) (uint64, spfQualifier, byte, bool) {
	input := it.b
	pos := 0
	qualifier := spfQualPass
qualifiers:
	for pos < len(input) {
		switch input[pos] {
		case '+':
			qualifier = spfQualPass
		case '-':
			qualifier = spfQualFail
		case '~':
			qualifier = spfQualSoftFail
		case '?':
			qualifier = spfQualNeutral
		case '\t', '\n', '\x0c', '\r', ' ':
		default:
			break qualifiers
		}
		pos++
	}
	var d uint64
	shift := 0
	stop := byte(' ')
	for pos < len(input) {
		ch := input[pos]
		pos++
		var class byte
		switch {
		case ch >= 'a' && ch <= 'z':
			class = ch
		case ch >= 'A' && ch <= 'Z':
			class = ch - 'A' + 'a'
		case ch == '4' || ch == '6':
			class = ch
		case ch == ':' || ch == '=' || ch == '/':
			stop = ch
			it.b = input[pos:]
			return d, qualifier, stop, d != 0
		case ch == '\t' || ch == '\n' || ch == '\x0c' || ch == '\r' || ch == ' ':
			stop = ' '
			it.b = input[pos:]
			return d, qualifier, stop, d != 0
		default:
			d, shift = spfTermPoison, 64
			continue
		}
		if shift < 64 {
			d |= uint64(class) << shift
			shift += 8
		} else {
			d, shift = spfTermPoison, 64
		}
	}
	it.b = nil
	return d, qualifier, stop, d != 0
}

// spfMacroString reads a domain-spec. The stop byte is ' ' (whitespace or end) or '/'.
func spfMacroString(it *tagIter, isExp bool) (spfMacro, byte, error) {
	input := it.b
	pos := 0
	for {
		hit := pos
		for hit < len(input) {
			ch := input[hit]
			if isExp {
				if ch == '%' {
					break
				}
			} else if ch <= ' ' || ch == '%' || ch == '/' {
				break
			}
			hit++
		}
		if hit >= len(input) {
			it.b = nil
			return spfLiteral(input, ' ')
		}
		ch := input[hit]
		if ch == '%' {
			break
		}
		if !isExp && (ch == '/' || isASCIISpace(ch)) {
			it.b = input[hit+1:]
			stop := byte(' ')
			if ch == '/' {
				stop = '/'
			}
			return spfLiteral(input[:hit], stop)
		}
		pos = hit + 1
	}
	return spfMacroStringSlow(it, isExp)
}

func spfLiteral(literal []byte, stop byte) (spfMacro, byte, error) {
	if len(literal) == 0 {
		return spfMacro{}, 0, maErrParse
	}
	return spfMacro{kind: spfMacroLiteral, literal: append([]byte(nil), literal...)}, stop, nil
}

func spfMacroStringSlow(it *tagIter, isExp bool) (spfMacro, byte, error) {
	stop := byte(' ')
	lastIsPct := false
	var literal []byte
	var list []spfMacro
loop:
	for {
		ch, ok := it.next()
		if !ok {
			break
		}
		switch {
		case ch == '%':
			if lastIsPct {
				literal = append(literal, '%')
			} else {
				lastIsPct = true
				continue
			}
		case ch == '_' && lastIsPct:
			literal = append(literal, ' ')
		case ch == '-' && lastIsPct:
			literal = append(literal, "%20"...)
		case ch == '{' && lastIsPct:
			if len(literal) > 0 {
				list = append(list, spfMacro{kind: spfMacroLiteral, literal: literal})
				literal = nil
			}
			l, ok := it.next()
			if !ok {
				return spfMacro{}, 0, maErrParse
			}
			letter, escape, ok := spfParseVariable(l, isExp)
			if !ok {
				return spfMacro{}, 0, maErrParse
			}
			var numParts uint32
			reverse := false
			var delimiters uint64
		variable:
			for {
				c, ok := it.next()
				if !ok {
					break
				}
				switch {
				case c >= '0' && c <= '9':
					n := uint64(numParts)*10 + uint64(c-'0')
					if n > uint64(^uint32(0)) {
						n = uint64(^uint32(0))
					}
					numParts = uint32(n)
				case c == 'r' || c == 'R':
					reverse = true
				case c == '}':
					break variable
				case c == '.' || c == '-' || c == '+' || c == ',' || c == '/' || c == '_' || c == '=':
					delimiters |= uint64(1) << (c - '+')
				default:
					return spfMacro{}, 0, maErrParse
				}
			}
			if delimiters == 0 {
				delimiters = spfDefaultDelimiters
			}
			list = append(list, spfMacro{kind: spfMacroVariable, letter: letter, numParts: numParts, reverse: reverse, escape: escape, delimiters: delimiters})
		case ch == '/' && !isExp:
			stop = ch
			break loop
		default:
			if lastIsPct {
				return spfMacro{}, 0, maErrParse
			} else if !isASCIISpace(ch) || isExp {
				literal = append(literal, ch)
			} else {
				break loop
			}
		}
		lastIsPct = false
	}
	if len(literal) > 0 {
		list = append(list, spfMacro{kind: spfMacroLiteral, literal: literal})
	}
	switch len(list) {
	case 0:
		return spfMacro{}, 0, maErrParse
	case 1:
		return list[0], stop, nil
	}
	return spfMacro{kind: spfMacroList, list: list}, stop, nil
}

func spfParseVariable(ch byte, isExp bool) (spfVar, bool, bool) {
	escape := ch >= 'A' && ch <= 'Z'
	switch lowerASCII(ch) {
	case 's':
		return spfVarSender, escape, true
	case 'l':
		return spfVarSenderLocalPart, escape, true
	case 'o':
		return spfVarSenderDomainPart, escape, true
	case 'd':
		return spfVarDomain, escape, true
	case 'i':
		return spfVarIP, escape, true
	case 'p':
		return spfVarValidatedDomain, escape, true
	case 'v':
		return spfVarIPVersion, escape, true
	case 'h':
		return spfVarHeloDomain, escape, true
	}
	if isExp {
		switch lowerASCII(ch) {
		case 'c':
			return spfVarSmtpIP, escape, true
		case 'r':
			return spfVarHostDomain, escape, true
		case 't':
			return spfVarCurrentTime, escape, true
		}
	}
	return 0, false, false
}

func satU8(v int) int { return min(v, 255) }

func spfParseIP4(it *tagIter) (netip.Addr, byte, error) {
	input := it.b
	pos := 0
	stop := byte(' ')
	var ip [4]byte
	octet, group := 0, 0
	for pos < len(input) {
		ch := input[pos]
		pos++
		if ch >= '0' && ch <= '9' {
			octet = satU8(octet*10 + int(ch-'0'))
		} else if ch == '.' && group < 3 {
			ip[group] = byte(octet)
			octet = 0
			group++
		} else {
			if isASCIISpace(ch) {
				stop = ' '
			} else {
				stop = ch
			}
			break
		}
	}
	it.b = input[pos:]
	if group != 3 {
		return netip.Addr{}, 0, maErrParse
	}
	ip[3] = byte(octet)
	return netip.AddrFrom4(ip), stop, nil
}

func spfParseIP6Addr(it *tagIter) (netip.Addr, byte, error) {
	input := it.b
	addr, stop, pos, err := spfParseIP6(input)
	it.b = input[min(pos, len(input)):]
	return addr, stop, err
}

type ip6Part struct {
	hex, decimal uint16
	n            int
	isDecimal    bool
}

func (p *ip6Part) push(ch byte) bool {
	if p.n >= 4 {
		return false
	}
	if p.n == 0 {
		p.isDecimal = true
	}
	p.n++
	p.hex = p.hex<<4 | uint16(hexValue(ch))
	if ch >= '0' && ch <= '9' {
		p.decimal = p.decimal*10 + uint16(ch-'0')
	} else {
		p.isDecimal = false
	}
	return true
}

func (p *ip6Part) takeHex() uint16 {
	v := p.hex
	*p = ip6Part{}
	return v
}

func (p *ip6Part) takeOctet() (uint16, bool) {
	v, ok := p.decimal, p.isDecimal && p.decimal <= 255
	*p = ip6Part{}
	return v, ok
}

func spfParseIP6(input []byte) (netip.Addr, byte, int, error) {
	pos := 0
	stop := byte(' ')
	var ip [8]uint16
	ipPos, ip4Pos := 0, 0
	var part ip6Part
	zeroGroup := -1
	for pos < len(input) {
		ch := input[pos]
		pos++
		switch {
		case isHexDigit(ch):
			if !part.push(ch) {
				return netip.Addr{}, 0, pos, maErrParse
			}
		case ch == ':':
			if ipPos >= 8 {
				return netip.Addr{}, 0, pos, maErrParse
			}
			if part.n > 0 {
				ip[ipPos] = part.takeHex()
				ipPos++
			} else if zeroGroup == -1 {
				zeroGroup = ipPos
			} else if zeroGroup != ipPos {
				return netip.Addr{}, 0, pos, maErrParse
			}
		case ch == '.':
			if ipPos >= 8 || part.n == 0 {
				return netip.Addr{}, 0, pos, maErrParse
			}
			q, ok := part.takeOctet()
			if !ok {
				return netip.Addr{}, 0, pos, maErrParse
			}
			if ip4Pos%2 == 1 {
				ip[ipPos] = ip[ipPos]<<8 | q
				ipPos++
			} else {
				ip[ipPos] = q
			}
			ip4Pos++
		default:
			if isASCIISpace(ch) {
				stop = ' '
			} else {
				stop = ch
			}
			goto done
		}
	}
done:
	if part.n > 0 {
		if ipPos >= 8 {
			return netip.Addr{}, 0, pos, maErrParse
		}
		switch {
		case ip4Pos == 0:
			ip[ipPos] = part.takeHex()
		case ip4Pos == 3:
			q, ok := part.takeOctet()
			if !ok {
				return netip.Addr{}, 0, pos, maErrParse
			}
			ip[ipPos] = ip[ipPos]<<8 | q
		default:
			return netip.Addr{}, 0, pos, maErrParse
		}
		ipPos++
	}
	if zeroGroup != -1 && zeroGroup < ipPos {
		if ipPos > 7 {
			return netip.Addr{}, 0, pos, maErrParse
		}
		moved := append([]uint16(nil), ip[zeroGroup:ipPos]...)
		shift := 8 - ipPos
		copy(ip[zeroGroup+shift:], moved)
		for i := zeroGroup; i < zeroGroup+shift; i++ {
			ip[i] = 0
		}
	}
	if ipPos == 0 && zeroGroup == -1 {
		return netip.Addr{}, 0, pos, maErrParse
	}
	var b [16]byte
	for i, seg := range ip {
		b[2*i], b[2*i+1] = byte(seg>>8), byte(seg)
	}
	return netip.AddrFrom16(b), stop, pos, nil
}

func spfCidrLength(it *tagIter) (int, error) {
	length := 0
	for {
		ch, ok := it.next()
		if !ok {
			return length, nil
		}
		if ch >= '0' && ch <= '9' {
			length = satU8(length*10 + int(ch-'0'))
			continue
		}
		if !isASCIISpace(ch) {
			return 0, maErrParse
		}
		return length, nil
	}
}

func spfDualCidrLength(it *tagIter) (int, int, error) {
	const unset = 255
	ip4, ip6 := unset, unset
	inIP6 := false
	for {
		ch, ok := it.next()
		if !ok {
			break
		}
		if ch >= '0' && ch <= '9' {
			length := &ip4
			if inIP6 {
				length = &ip6
			}
			if *length != unset {
				*length = satU8(*length*10 + int(ch-'0'))
			} else {
				*length = int(ch - '0')
			}
			continue
		}
		if ch == '/' {
			if !inIP6 {
				inIP6 = true
			} else if ip6 != unset {
				return 0, 0, maErrParse
			}
			continue
		}
		if !isASCIISpace(ch) {
			return 0, 0, maErrParse
		}
		break
	}
	return min(ip4, 32), min(ip6, 128), nil
}

func spfRr(it *tagIter) error {
outer:
	for {
		ch, ok := it.next()
		if !ok {
			return nil
		}
		switch ch {
		case 'a', 'A':
			for range 2 {
				c, _ := it.next()
				switch c {
				case 'l', 'L':
				case ' ', '\t':
					return nil
				default:
					continue outer
				}
			}
		case 'e', 'E', 'f', 'F', 's', 'S', 'n', 'N', ':':
		default:
			if isASCIISpace(ch) {
				return nil
			} else if !isASCIIAlnum(ch) {
				return maErrParse
			}
		}
	}
}

func spfSkipRa(it *tagIter) {
	for i, ch := range it.b {
		if isASCIISpace(ch) {
			it.b = it.b[i+1:]
			return
		}
	}
	it.b = nil
}

// ---------------------------------------------------------------- evaluation

// spfLookupLimit is mail-auth's limit: ten DNS-querying terms and 20 seconds per check.
type spfLookupLimit struct {
	lookups int
	start   time.Time
}

func (l *spfLookupLimit) canLookup() bool {
	if l.lookups <= 10 && time.Since(l.start) < 20*time.Second {
		l.lookups++
		return true
	}
	return false
}

// spfHasValidLabels: a dot, a letter or digit, and no label over 63 characters.
func spfHasValidLabels(domain string) bool {
	hasDots, hasChars := false, false
	labelLen := 0
	for _, ch := range domain {
		labelLen++
		if unicode.IsLetter(ch) || unicode.IsNumber(ch) {
			hasChars = true
		} else if ch == '.' {
			hasDots = true
			labelLen = 0
		}
		if labelLen > 63 {
			return false
		}
	}
	return hasChars && hasDots
}

func spfErrResult(err error) Verdict {
	switch errKind(err) {
	case maErrDNSNXDomain, maErrDNSNoData, maErrDNSInvalidRecordType:
		return VerdictNone
	case maErrParse:
		return VerdictPermError
	}
	return VerdictTempError
}

// spfIP4Match is mail-auth's `matches_ipv4_mask` (an IPv4-mapped IPv6 client counts as its IPv4 address).
func spfIP4Match(ip, addr netip.Addr, length int) bool {
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if !ip.Is4() {
		return false
	}
	return maskedEqual(ip.AsSlice(), addr.AsSlice(), length)
}

// spfIP6Match is `matches_ipv6_mask` (an IPv4 client is compared as its IPv4-mapped IPv6 address).
func spfIP6Match(ip, addr netip.Addr, length int) bool {
	a, b := ip.As16(), addr.As16()
	return maskedEqual(a[:], b[:], length)
}

func maskedEqual(a, b []byte, length int) bool {
	for i := range a {
		bits := min(max(length-8*i, 0), 8)
		mask := byte(0xff << (8 - bits))
		if bits == 0 {
			mask = 0
		}
		if a[i]&mask != b[i]&mask {
			return false
		}
	}
	return true
}

// spfCheck is `verify_spf` for the MAIL FROM (sender set) or HELO identity (sender empty).
func (a *Authenticator) spfCheck(ctx context.Context, ip netip.Addr, helo, sender string) Verdict {
	domain := helo
	senderValue := "postmaster@" + helo
	if sender != "" {
		senderValue = sender
		if at := strings.LastIndexByte(sender, '@'); at >= 0 {
			domain = sender[at+1:]
		}
	}
	return a.checkHost(ctx, ip, domain, helo, spfHostDomain, senderValue)
}

// spfHostDomain is the `%{r}` value: RFC 7208 §7.3 allows `unknown` when the checking host has no name to give.
const spfHostDomain = "unknown"

func (a *Authenticator) checkHost(ctx context.Context, ip netip.Addr, domain, helo, hostDomain, sender string) Verdict {
	if domain == "" || len(domain) > 255 || !spfHasValidLabels(domain) {
		return VerdictNone
	}
	var vars spfVars
	hasPVar := false
	vars.setIP(ip)
	if sender != "" {
		vars.setSender([]byte(sender))
	} else {
		vars.setSender([]byte("postmaster@" + domain))
	}
	vars.vars[spfVarDomain] = []byte(domain)
	vars.vars[spfVarHostDomain] = []byte(hostDomain)
	vars.vars[spfVarHeloDomain] = []byte(helo)

	limit := spfLookupLimit{lookups: 1, start: time.Now()}
	record, err := a.lookupSpf(ctx, domain)
	if err != nil {
		return spfErrResult(err)
	}

	type frame struct {
		record *spfRecord
		pos    int
		domain string
	}
	var stack []frame
	var result *Verdict
	next := 0
	for {
		for next < len(record.directives) {
			pos := next
			directive := &record.directives[pos]
			next++
			if !hasPVar && directive.needsPtr() {
				if !limit.canLookup() {
					return VerdictPermError
				}
				if ptrs, err := a.lookupPtr(ctx, ip); err == nil && len(ptrs) > 0 {
					vars.vars[spfVarValidatedDomain] = []byte(ptrs[0])
				}
				hasPVar = true
			}

			var matches bool
			switch directive.kind {
			case spfAll:
				matches = true
			case spfIP4:
				matches = spfIP4Match(ip, directive.addr, directive.ip4Len)
			case spfIP6:
				matches = spfIP6Match(ip, directive.addr, directive.ip6Len)
			case spfA:
				if !limit.canLookup() {
					return VerdictPermError
				}
				ok, err := a.ipMatches(ctx, directive.macro.eval(&vars, domain, true), ip, directive.ip4Len, directive.ip6Len)
				if err != nil && !errKind(err).isNotFound() {
					return VerdictTempError
				}
				matches = ok
			case spfMx:
				if !limit.canLookup() {
					return VerdictPermError
				}
				records, err := a.lookupMx(ctx, directive.macro.eval(&vars, domain, true))
				if err != nil {
					if !errKind(err).isNotFound() {
						return VerdictTempError
					}
					break
				}
				num := 0
			exchanges:
				for _, mx := range records {
					for _, exchange := range mx.exchanges {
						if num > 9 {
							return VerdictPermError
						}
						num++
						ok, err := a.ipMatches(ctx, exchange, ip, directive.ip4Len, directive.ip6Len)
						if err != nil && !errKind(err).isNotFound() {
							return VerdictTempError
						}
						if ok {
							matches = true
							break exchanges
						}
					}
				}
			case spfInclude:
				if !limit.canLookup() {
					return VerdictPermError
				}
				target := directive.macro.eval(&vars, domain, true)
				included, err := a.lookupSpf(ctx, target)
				if err != nil {
					switch errKind(err) {
					case maErrDNSNXDomain, maErrDNSNoData, maErrDNSInvalidRecordType, maErrParse:
						return VerdictPermError
					}
					return VerdictTempError
				}
				stack = append(stack, frame{record: record, pos: pos, domain: domain})
				record, next = included, 0
				vars.vars[spfVarDomain] = []byte(target)
				domain = target
				continue
			case spfPtr:
				if !limit.canLookup() {
					return VerdictPermError
				}
				target := lowerString(directive.macro.eval(&vars, domain, true))
				if records, err := a.lookupPtr(ctx, ip); err == nil {
					for _, name := range records {
						if !limit.canLookup() {
							continue
						}
						if ok, err := a.ipMatches(ctx, name, ip, 32, 128); err != nil || !ok {
							continue
						}
						// mail-auth compares the PTR name with its trailing dot, so only subdomains of the
						// target match unless the target itself ends with a dot.
						prefix, found := strings.CutSuffix(strings.TrimSuffix(name, "."), target)
						matches = name == target || found && strings.HasSuffix(prefix, ".")
						if matches {
							break
						}
					}
				}
			case spfExists:
				if !limit.canLookup() {
					return VerdictPermError
				}
				ok, err := a.exists(ctx, directive.macro.eval(&vars, domain, true))
				if err != nil {
					return VerdictTempError
				}
				matches = ok
			}
			if matches {
				v := directive.qualifier.verdict()
				result = &v
				break
			}
		}

		if record.redirect != nil && result == nil {
			if !limit.canLookup() {
				return VerdictPermError
			}
			target := record.redirect.eval(&vars, domain, true)
			redirected, err := a.lookupSpf(ctx, target)
			if err != nil {
				switch errKind(err) {
				case maErrDNSNXDomain, maErrDNSNoData, maErrDNSInvalidRecordType, maErrParse:
					return VerdictPermError
				}
				return VerdictTempError
			}
			record, next = redirected, 0
			vars.vars[spfVarDomain] = []byte(target)
			domain = target
			continue
		}

		if len(stack) == 0 {
			break
		}
		prev := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		record = prev.record
		next = prev.pos + 1
		if result != nil && *result == VerdictPass {
			// An included pass ends the whole check with the include directive's qualifier.
			v := record.directives[prev.pos].qualifier.verdict()
			result = &v
			break
		}
		vars.vars[spfVarDomain] = []byte(prev.domain)
		domain = prev.domain
		result = nil
	}
	if result == nil {
		return VerdictNeutral
	}
	return *result
}

func (a *Authenticator) ipMatches(ctx context.Context, name string, ip netip.Addr, ip4Len, ip6Len int) (bool, error) {
	if ip.Is4() {
		addrs, err := a.lookupIP4(ctx, name)
		if err != nil {
			return false, err
		}
		for _, addr := range addrs {
			if spfIP4Match(ip, addr, ip4Len) {
				return true, nil
			}
		}
		return false, nil
	}
	addrs, err := a.lookupIP6(ctx, name)
	if err != nil {
		return false, err
	}
	for _, addr := range addrs {
		if spfIP6Match(ip, addr, ip6Len) {
			return true, nil
		}
	}
	return false, nil
}
