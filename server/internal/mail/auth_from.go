package mail

// The From addresses DMARC checks, read the way mail-auth reads them: with mail-parser 0.11's address parser. Only the address values are kept; display names matter only where mail-parser
// turns a lone name into the address (`name (comment)` without an angle address).

import (
	"strings"
	"unicode"
)

type fromState uint8

const (
	fromAddress fromState = iota
	fromName
	fromQuote
	fromComment
)

// fromStream is the byte stream over one header value, as mail-parser's `MessageStream`.
type fromStream struct {
	data       []byte
	pos        int
	restorePos int
}

func (s *fromStream) next() (byte, bool) {
	if s.pos < len(s.data) {
		ch := s.data[s.pos]
		s.pos++
		return ch, true
	}
	s.pos++
	return 0, false
}

func (s *fromStream) offset() int { return min(s.pos, len(s.data)) }

func (s *fromStream) peek() (byte, bool) {
	if s.pos < len(s.data) {
		return s.data[s.pos], true
	}
	return 0, false
}

func (s *fromStream) peekIsSpace() bool {
	ch, ok := s.peek()
	return ok && (ch == ' ' || ch == '\t')
}

func (s *fromStream) tryNextIsSpace() bool {
	if s.peekIsSpace() {
		s.next()
		return true
	}
	return false
}

type fromParser struct {
	tokenStart, tokenEnd int
	isTokenEmail         bool
	isTokenStart         bool
	isEscaped            bool
	lastIsEncoded        bool
	nameTokens           []string
	mailTokens           []string
	commentTokens        []string
	state                fromState
	stack                []fromState
	addresses            []string
}

func (p *fromParser) addToken(s *fromStream) {
	if p.tokenStart == 0 {
		return
	}
	token := lossyString(s.data[p.tokenStart-1 : p.tokenEnd])
	addSpace := false
	list := &p.mailTokens
	switch p.state {
	case fromName:
		if !p.isTokenEmail {
			addSpace = true
			list = &p.nameTokens
		}
	case fromQuote:
		list = &p.nameTokens
	case fromComment:
		addSpace = true
		list = &p.commentTokens
	}
	if addSpace && len(*list) > 0 {
		*list = append(*list, " ")
	}
	*list = append(*list, token)
	p.tokenStart = 0
	p.isTokenEmail = false
	p.isTokenStart = true
	p.isEscaped = false
	p.lastIsEncoded = false
}

func (p *fromParser) addRFC2047(token string) {
	addSpace := !p.lastIsEncoded && p.state != fromQuote
	list := &p.nameTokens
	if p.state == fromComment {
		list = &p.commentTokens
	}
	if addSpace && len(*list) > 0 {
		*list = append(*list, " ")
	}
	*list = append(*list, token)
	p.lastIsEncoded = true
}

// addAddress ends one address: the angle or bare address, else a name without spaces next to a comment.
func (p *fromParser) addAddress() {
	switch {
	case len(p.mailTokens) > 0:
		p.addresses = append(p.addresses, strings.Join(p.mailTokens, ""))
	case len(p.nameTokens) > 0 && len(p.commentTokens) > 0:
		name := strings.Join(p.nameTokens, "")
		if !strings.ContainsFunc(name, unicode.IsSpace) {
			p.addresses = append(p.addresses, name)
		}
	}
	p.nameTokens, p.mailTokens, p.commentTokens = nil, nil, nil
}

func (p *fromParser) pop() fromState {
	state := p.stack[len(p.stack)-1]
	p.stack = p.stack[:len(p.stack)-1]
	return state
}

// parseFromAddresses returns the addresses of a From field value, in order, as mail-parser finds them.
func parseFromAddresses(value []byte) []string {
	s := &fromStream{data: value}
	p := &fromParser{isTokenStart: true, lastIsEncoded: true, state: fromName}
loop:
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch {
		case ch == '\n':
			p.addToken(s)
			if p.state == fromQuote {
				if s.peekIsSpace() {
					continue
				}
				break loop
			}
			if s.tryNextIsSpace() {
				p.isTokenStart = true
				continue
			}
			break loop
		case ch == '\\' && p.state != fromName && !p.isEscaped:
			if p.tokenStart > 0 {
				if p.state == fromQuote {
					p.tokenEnd = s.offset() - 1
				}
				p.addToken(s)
			}
			p.isEscaped = true
			continue
		case ch == ',' && p.state == fromName:
			p.addToken(s)
			p.addAddress()
			continue
		case ch == '<' && p.state == fromName:
			p.isTokenEmail = false
			p.addToken(s)
			p.stack = append(p.stack, fromName)
			p.state = fromAddress
			continue
		case ch == '>' && p.state == fromAddress:
			p.addToken(s)
			p.state = p.pop()
			continue
		case ch == '"' && !p.isEscaped && p.state == fromName:
			p.stack = append(p.stack, fromName)
			p.state = fromQuote
			p.addToken(s)
			continue
		case ch == '"' && !p.isEscaped && p.state == fromQuote:
			p.addToken(s)
			p.state = p.pop()
			continue
		case ch == '"' && !p.isEscaped:
		case ch == '@' && p.state == fromName:
			p.isTokenEmail = true
		case ch == '=' && p.isTokenStart && !p.isEscaped && peekIs(s, '?'):
			s.restorePos = s.offset()
			if token, ok := decodeRFC2047Word(s); ok {
				p.addToken(s)
				p.addRFC2047(token)
				continue
			}
			s.pos = s.restorePos
		case ch == ' ' || ch == '\t':
			p.isTokenStart = true
			p.isEscaped = false
			if p.state == fromQuote {
				if p.tokenStart == 0 {
					p.tokenStart = s.offset()
					p.tokenEnd = p.tokenStart
				} else {
					p.tokenEnd = s.offset()
				}
			}
			continue
		case ch == '\r':
			continue
		case ch == '(' && p.state != fromQuote && !p.isEscaped:
			p.stack = append(p.stack, p.state)
			if p.state != fromComment {
				p.addToken(s)
				p.state = fromComment
				p.lastIsEncoded = false
				continue
			}
		case ch == ')' && p.state == fromComment && !p.isEscaped:
			newState := p.pop()
			if p.state != newState {
				p.addToken(s)
				p.state = newState
				p.lastIsEncoded = false
				continue
			}
		case ch == ':' && p.state == fromName && !p.isEscaped:
			// A group name: the tokens before the colon name the group, not an address.
			p.addToken(s)
			p.nameTokens, p.mailTokens, p.commentTokens = nil, nil, nil
			continue
		case ch == ';' && p.state == fromName:
			p.addToken(s)
			p.addAddress()
			continue
		}
		p.isEscaped = false
		p.isTokenStart = false
		if p.tokenStart == 0 {
			p.tokenStart = s.offset()
			p.tokenEnd = p.tokenStart
		} else {
			p.tokenEnd = s.offset()
		}
	}
	p.addAddress()
	return p.addresses
}

func peekIs(s *fromStream, want byte) bool {
	ch, ok := s.peek()
	return ok && ch == want
}

// decodeRFC2047Word decodes an encoded word after its `=` (mail-parser's `decode_rfc2047`). Charsets other than
// UTF-8 and Latin-1 are read as UTF-8: the text only matters when it becomes an address.
func decodeRFC2047Word(s *fromStream) (string, bool) {
	if ch, ok := s.next(); !ok || ch != '?' {
		return "", false
	}
	charsetStart := s.offset()
	charsetEnd := charsetStart
	for {
		ch, ok := s.next()
		if !ok {
			return "", false
		}
		if ch == '?' {
			if charsetEnd == charsetStart {
				charsetEnd = s.offset() - 1
			}
			if charsetEnd-charsetStart < 2 {
				return "", false
			}
			break
		}
		if ch == '*' && charsetEnd == charsetStart {
			charsetEnd = s.offset() - 1
		}
		if ch == '\n' {
			return "", false
		}
	}
	encoding, ok := s.next()
	if !ok {
		return "", false
	}
	var decoded []byte
	switch encoding {
	case 'q', 'Q', 'b', 'B':
	default:
		return "", false
	}
	if ch, ok := s.next(); !ok || ch != '?' {
		return "", false
	}
	if encoding == 'q' || encoding == 'Q' {
		decoded, ok = decodeQWord(s)
	} else {
		decoded, ok = decodeBWord(s)
	}
	if !ok {
		return "", false
	}
	charset := strings.ToLower(string(s.data[charsetStart:charsetEnd]))
	if strings.HasPrefix(charset, "iso-8859-1") || charset == "latin1" || charset == "windows-1252" {
		runes := make([]rune, len(decoded))
		for i, b := range decoded {
			runes[i] = rune(b)
		}
		return string(runes), true
	}
	return lossyString(decoded), true
}

func decodeQWord(s *fromStream) ([]byte, bool) {
	var buf []byte
	state := 0 // 0 none, 1 after '=', 2 after the first hex digit
	hex1 := 0
	for {
		ch, ok := s.next()
		if !ok {
			return nil, false
		}
		switch ch {
		case '=':
			if state != 0 {
				return nil, false
			}
			state = 1
		case '?':
			if peekIs(s, '=') {
				s.next()
				return buf, true
			}
			buf = append(buf, '?')
		case '\n':
			if !s.peekIsSpace() {
				return nil, false
			}
			for {
				s.next()
				if !s.peekIsSpace() {
					break
				}
			}
		case '_':
			buf = append(buf, ' ')
		case '\r':
		default:
			switch state {
			case 0:
				buf = append(buf, ch)
			case 1:
				if hex1 = hexValue(ch); hex1 < 0 {
					return nil, false
				}
				state = 2
			case 2:
				hex2 := hexValue(ch)
				if hex2 < 0 {
					return nil, false
				}
				buf = append(buf, byte(hex1<<4|hex2))
				state = 0
			}
		}
	}
}

func decodeBWord(s *fromStream) ([]byte, bool) {
	var buf []byte
	var chunk uint32
	count := 0
	for {
		ch, ok := s.next()
		if !ok {
			return nil, false
		}
		switch ch {
		case '=':
			switch count {
			case 2:
				buf = append(buf, byte(chunk>>4))
			case 3:
				buf = append(buf, byte(chunk>>10), byte(chunk>>2))
			}
			count = 0
		case '?':
			next, ok := s.next()
			return buf, ok && next == '='
		case '\n':
			if next, ok := s.next(); !ok || next != ' ' && next != '\t' {
				return nil, false
			}
		case ' ', '\t', '\r':
		default:
			v := base64Value(ch)
			if v < 0 {
				return nil, false
			}
			chunk = chunk<<6 | uint32(v)
			count = (count + 1) & 3
			if count == 0 {
				buf = append(buf, byte(chunk>>16), byte(chunk>>8), byte(chunk))
			}
		}
	}
}

// FromFieldCount is the number of From header fields of raw. RFC 5322 §3.6 requires exactly one; without it DMARC
// has no author domain to check.
func FromFieldCount(raw []byte) int {
	count, startPos, pos := 0, 0, 0
	for {
		scan := scanField(raw, startPos, pos)
		if scan.kind == 2 {
			return count
		}
		if scan.kind == 0 && classifyName(raw[startPos:scan.colon]) == headerFrom {
			count++
		}
		startPos, pos = scan.end, scan.end
	}
}
