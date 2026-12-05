package mimeparse

import (
	"strings"
	"unicode"
)

type addressState uint8

const (
	addrAddress addressState = iota
	addrName
	addrQuote
	addrComment
)

// addressParser parses an address header.
type addressParser struct {
	s             *stream
	tokenStart    int
	tokenEnd      int
	isTokenEmail  bool
	isTokenStart  bool
	isEscaped     bool
	lastIsEncoded bool

	nameTokens    []string
	mailTokens    []string
	commentTokens []string

	state      addressState
	stateStack []addressState

	addresses    []Addr
	groupName    *string
	groupComment *string
	result       []Group
}

func (p *addressParser) popState() addressState {
	state := p.stateStack[len(p.stateStack)-1]
	p.stateStack = p.stateStack[:len(p.stateStack)-1]
	return state
}

func (p *addressParser) addToken() {
	if p.tokenStart == 0 {
		return
	}
	token := lossy(p.s.data[p.tokenStart-1 : p.tokenEnd])
	addSpace := false
	var list *[]string
	switch p.state {
	case addrAddress:
		list = &p.mailTokens
	case addrName:
		if p.isTokenEmail {
			list = &p.mailTokens
		} else {
			addSpace = true
			list = &p.nameTokens
		}
	case addrQuote:
		list = &p.nameTokens
	case addrComment:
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

func (p *addressParser) addRFC2047(token string) {
	addSpace := !p.lastIsEncoded && p.state != addrQuote
	list := &p.nameTokens
	if p.state == addrComment {
		list = &p.commentTokens
	}
	if addSpace && len(*list) > 0 {
		*list = append(*list, " ")
	}
	*list = append(*list, token)
	p.lastIsEncoded = true
}

func concatTokens(tokens *[]string) string {
	result := strings.Join(*tokens, "")
	*tokens = (*tokens)[:0]
	return result
}

func some(s string) *string { return &s }

func (p *addressParser) addAddress() {
	hasMail := len(p.mailTokens) > 0
	hasName := len(p.nameTokens) > 0
	hasComment := len(p.commentTokens) > 0
	var addr Addr
	switch {
	case hasMail && hasName && hasComment:
		name := concatTokens(&p.nameTokens)
		comment := concatTokens(&p.commentTokens)
		addr = Addr{Name: some(name + " (" + comment + ")"), Address: some(concatTokens(&p.mailTokens))}
	case hasName && hasMail:
		addr = Addr{Name: some(concatTokens(&p.nameTokens)), Address: some(concatTokens(&p.mailTokens))}
	case hasMail && hasComment:
		addr = Addr{Name: some(concatTokens(&p.commentTokens)), Address: some(concatTokens(&p.mailTokens))}
	case hasMail:
		addr = Addr{Address: some(concatTokens(&p.mailTokens))}
	case hasName && hasComment:
		name := concatTokens(&p.nameTokens)
		comment := concatTokens(&p.commentTokens)
		if !strings.ContainsFunc(name, isRustWhitespace) {
			addr = Addr{Name: some(comment), Address: some(name)}
		} else {
			addr = Addr{Name: some(name + " (" + comment + ")")}
		}
	case hasName:
		addr = Addr{Name: some(concatTokens(&p.nameTokens))}
	case hasComment:
		addr = Addr{Name: some(concatTokens(&p.commentTokens))}
	default:
		return
	}
	p.addresses = append(p.addresses, addr)
}

func (p *addressParser) addGroupDetails() {
	if len(p.nameTokens) > 0 {
		p.groupName = some(concatTokens(&p.nameTokens))
	}
	if len(p.commentTokens) > 0 {
		p.groupComment = some(concatTokens(&p.commentTokens))
	}
	if len(p.mailTokens) > 0 {
		if p.groupName != nil {
			p.groupName = some(*p.groupName + " " + concatTokens(&p.mailTokens))
		} else {
			p.groupName = some(concatTokens(&p.mailTokens))
		}
	}
}

func (p *addressParser) addGroup() {
	hasName := p.groupName != nil
	hasComment := p.groupComment != nil
	hasAddresses := len(p.addresses) > 0
	var group Group
	switch {
	case hasName && hasAddresses && hasComment:
		group = Group{Name: some(*p.groupName + " (" + *p.groupComment + ")"), Addresses: p.addresses}
		p.groupName, p.groupComment = nil, nil
	case hasAddresses && hasName:
		group = Group{Name: p.groupName, Addresses: p.addresses}
		p.groupName = nil
	case hasAddresses:
		group = Group{Name: p.groupComment, Addresses: p.addresses}
		p.groupComment = nil
	case hasName:
		group = Group{Name: p.groupName}
		p.groupName = nil
		p.result = append(p.result, group)
		return
	default:
		return
	}
	p.addresses = nil
	p.result = append(p.result, group)
}

// parseAddress is MessageStream::parse_address.
func (s *stream) parseAddress() HeaderValue {
	p := &addressParser{s: s, isTokenStart: true, lastIsEncoded: true, state: addrName}
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch {
		case ch == '\n':
			p.addToken()
			if p.state == addrQuote {
				if s.peekNextIsSpace() {
					continue
				}
				goto done
			}
			if s.tryNextIsSpace() {
				p.isTokenStart = true
				continue
			}
			goto done
		case ch == '\\' && p.state != addrName && !p.isEscaped:
			if p.tokenStart > 0 {
				if p.state == addrQuote {
					p.tokenEnd = s.offset() - 1
				}
				p.addToken()
			}
			p.isEscaped = true
			continue
		case ch == ',' && p.state == addrName:
			p.addToken()
			p.addAddress()
			continue
		case ch == '<' && p.state == addrName:
			p.isTokenEmail = false
			p.addToken()
			p.stateStack = append(p.stateStack, addrName)
			p.state = addrAddress
			continue
		case ch == '>' && p.state == addrAddress:
			p.addToken()
			p.state = p.popState()
			continue
		case ch == '"' && !p.isEscaped:
			switch p.state {
			case addrName:
				p.stateStack = append(p.stateStack, addrName)
				p.state = addrQuote
				p.addToken()
				continue
			case addrQuote:
				p.addToken()
				p.state = p.popState()
				continue
			}
		case ch == '@' && p.state == addrName:
			p.isTokenEmail = true
		case ch == '=' && p.isTokenStart && !p.isEscaped && s.peekChar('?'):
			s.checkpoint()
			if token, ok := s.decodeRFC2047(); ok {
				p.addToken()
				p.addRFC2047(token)
				continue
			}
			s.restore()
		case ch == ' ' || ch == '\t':
			p.isTokenStart = true
			p.isEscaped = false
			if p.state == addrQuote {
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
		case ch == '(' && p.state != addrQuote && !p.isEscaped:
			p.stateStack = append(p.stateStack, p.state)
			if p.state != addrComment {
				p.addToken()
				p.state = addrComment
				p.lastIsEncoded = false
				continue
			}
		case ch == ')' && p.state == addrComment && !p.isEscaped:
			newState := p.popState()
			if p.state != newState {
				p.addToken()
				p.state = newState
				p.lastIsEncoded = false
				continue
			}
		case ch == ':' && p.state == addrName && !p.isEscaped:
			p.addGroup()
			p.addToken()
			p.addGroupDetails()
			continue
		case ch == ';' && p.state == addrName:
			p.addToken()
			p.addAddress()
			p.addGroup()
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
done:
	p.addAddress()
	if p.groupName != nil || len(p.result) > 0 {
		p.addGroup()
		return HeaderValue{Kind: ValueAddress, Address: &Address{IsGroup: true, Groups: p.result}}
	}
	if len(p.addresses) > 0 {
		return HeaderValue{Kind: ValueAddress, Address: &Address{List: p.addresses}}
	}
	return HeaderValue{}
}

// isRustWhitespace reports Unicode White_Space.
func isRustWhitespace(r rune) bool { return unicode.Is(unicode.White_Space, r) }
