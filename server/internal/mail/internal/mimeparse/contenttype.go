package mimeparse

import (
	"sort"
	"strings"
)

type contentState uint8

const (
	ctType contentState = iota
	ctSubType
	ctAttributeName
	ctAttributeValue
	ctAttributeQuotedValue
	ctComment
)

type continuation struct {
	name     string
	position uint32
	value    string
}

// contentTypeParser parses a Content-Type or Content-Disposition value.
type contentTypeParser struct {
	s          *stream
	state      contentState
	stateStack []contentState

	cType    *string
	cSubtype *string

	attrName     *string
	attrCharset  *string
	attrPosition uint32

	values        []string
	attributes    []Attribute
	continuations []continuation

	tokenStart int
	tokenEnd   int

	isContinuation     bool
	isEncodedAttribute bool
	isEscaped          bool
	removeCRLF         bool
	isLowerCase        bool
	isTokenStart       bool
}

func (p *contentTypeParser) resetParser() {
	p.tokenStart = 0
	p.isTokenStart = true
}

func (p *contentTypeParser) addAttribute() bool {
	if p.tokenStart == 0 {
		return false
	}
	attr := lossy(p.s.data[p.tokenStart-1 : p.tokenEnd])
	if !p.isLowerCase {
		attr = asciiLower(attr)
		p.isLowerCase = true
	}
	switch p.state {
	case ctAttributeName:
		p.attrName = &attr
	case ctType:
		p.cType = &attr
	case ctSubType:
		p.cSubtype = &attr
	default:
		panic("unreachable")
	}
	p.resetParser()
	return true
}

func (p *contentTypeParser) addAttributeParameter() {
	if p.tokenStart == 0 {
		return
	}
	part := lossy(p.s.data[p.tokenStart-1 : p.tokenEnd])
	if p.attrCharset == nil {
		p.attrCharset = &part
	} else {
		name := "unknown"
		if p.attrName != nil {
			name = *p.attrName
		}
		name += "-language"
		exists := false
		for _, attribute := range p.attributes {
			if attribute.Name == name {
				exists = true
				break
			}
		}
		if !exists {
			p.attributes = append(p.attributes, Attribute{Name: name, Value: part})
		} else {
			p.values = append(p.values, "'", part)
		}
	}
	p.resetParser()
}

func (p *contentTypeParser) addPartialValue(toCurPos bool) {
	if p.tokenStart == 0 {
		return
	}
	inQuote := p.state == ctAttributeQuotedValue
	end := p.tokenEnd
	if inQuote && toCurPos {
		end = p.s.offset() - 1
	}
	p.values = append(p.values, lossy(p.s.data[p.tokenStart-1:end]))
	if !inQuote {
		p.values = append(p.values, " ")
	}
	p.resetParser()
}

func (p *contentTypeParser) addValue() {
	if p.attrName == nil {
		return
	}
	hasValues := len(p.values) > 0
	var value *string
	if p.tokenStart > 0 {
		raw := p.s.data[p.tokenStart-1 : p.tokenEnd]
		var text string
		if !p.removeCRLF {
			text = lossy(raw)
		} else {
			p.removeCRLF = false
			filtered := make([]byte, 0, len(raw))
			for _, ch := range raw {
				if ch != '\r' && ch != '\n' {
					filtered = append(filtered, ch)
				}
			}
			text = lossy(filtered)
		}
		value = &text
	} else if !hasValues {
		return
	}

	if !p.isContinuation {
		var text string
		if !hasValues {
			text = *value
		} else {
			if value != nil {
				p.values = append(p.values, *value)
			}
			text = strings.Join(p.values, "")
		}
		p.attributes = append(p.attributes, Attribute{Name: *p.attrName, Value: text})
		p.attrName = nil
	} else {
		attrName := *p.attrName
		p.attrName = nil
		var text string
		if value != nil {
			if hasValues {
				text = strings.Join(p.values, "") + *value
			} else {
				text = *value
			}
		} else {
			text = strings.Join(p.values, "")
		}

		if p.isEncodedAttribute {
			if ok, decoded := decodeHex([]byte(text)); ok {
				var decoder decoderFunc
				if p.attrCharset != nil {
					decoder = charsetDecoder([]byte(*p.attrCharset))
				}
				if decoder != nil {
					text = decoder(decoded)
				} else {
					text = lossy(decoded)
				}
			}
			p.isEncodedAttribute = false
		}

		if p.attrPosition > 0 {
			p.continuations = append(p.continuations, continuation{attrName, p.attrPosition, text})
			p.attrPosition = 0
		} else {
			p.attributes = append(p.attributes, Attribute{Name: attrName, Value: text})
		}
		p.isContinuation = false
		p.attrCharset = nil
	}

	if hasValues {
		p.values = p.values[:0]
	}
	p.resetParser()
}

func (p *contentTypeParser) addAttrPosition() bool {
	if p.tokenStart == 0 {
		return false
	}
	p.attrPosition = parseRustU32(lossy(p.s.data[p.tokenStart-1 : p.tokenEnd]))
	p.resetParser()
	return true
}

func (p *contentTypeParser) mergeContinuations() {
	sort.SliceStable(p.continuations, func(i, j int) bool {
		a, b := p.continuations[i], p.continuations[j]
		if a.name != b.name {
			return a.name < b.name
		}
		if a.position != b.position {
			return a.position < b.position
		}
		return a.value < b.value
	})
	for _, c := range p.continuations {
		found := false
		for i := range p.attributes {
			if p.attributes[i].Name == c.name {
				p.attributes[i].Value += c.value
				found = true
				break
			}
		}
		if !found {
			p.attributes = append(p.attributes, Attribute{Name: c.name, Value: c.value})
		}
	}
	p.continuations = p.continuations[:0]
}

// parseContentType is MessageStream::parse_content_type.
func (s *stream) parseContentType() HeaderValue {
	p := &contentTypeParser{s: s, state: ctType, isLowerCase: true, isTokenStart: true}
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch {
		case ch == ' ' || ch == '\t':
			p.isTokenStart = true
			if p.state == ctAttributeQuotedValue {
				if p.tokenStart == 0 {
					p.tokenStart = s.offset()
					p.tokenEnd = p.tokenStart
				} else {
					p.tokenEnd = s.offset()
				}
			}
			continue
		case ch >= 'A' && ch <= 'Z' && p.isLowerCase:
			if p.state == ctType || p.state == ctSubType || p.state == ctAttributeName {
				p.isLowerCase = false
			}
		case ch == '\n':
			nextIsSpace := s.peekNextIsSpace()
			switch p.state {
			case ctType, ctAttributeName, ctSubType:
				p.addAttribute()
			case ctAttributeValue:
				p.addValue()
			case ctAttributeQuotedValue:
				if nextIsSpace {
					s.next()
					p.removeCRLF = true
					continue
				}
				p.addValue()
			}
			if nextIsSpace {
				if p.state == ctType {
					continue
				}
				p.state = ctAttributeName
				s.next()
				p.isTokenStart = true
				continue
			}
			if len(p.continuations) > 0 {
				p.mergeContinuations()
			}
			if p.cType == nil {
				return HeaderValue{}
			}
			return HeaderValue{Kind: ValueContentType, ContentType: &ContentType{
				CType:      *p.cType,
				CSubtype:   p.cSubtype,
				Attributes: p.attributes,
			}}
		case ch == '/' && p.state == ctType:
			p.addAttribute()
			p.state = ctSubType
			continue
		case ch == ';':
			switch p.state {
			case ctType, ctSubType, ctAttributeName:
				p.addAttribute()
				p.state = ctAttributeName
				continue
			case ctAttributeValue:
				if !p.isEscaped {
					p.addValue()
					p.state = ctAttributeName
				} else {
					p.isEscaped = false
				}
				continue
			}
		case ch == '*' && p.state == ctAttributeName:
			if !p.isContinuation {
				p.isContinuation = p.addAttribute()
			} else if !p.isEncodedAttribute {
				p.addAttrPosition()
				p.isEncodedAttribute = true
			} else {
				p.resetParser()
			}
			continue
		case ch == '=':
			switch {
			case p.state == ctAttributeName:
				if !p.isContinuation {
					if !p.addAttribute() {
						continue
					}
				} else if !p.isEncodedAttribute {
					p.isEncodedAttribute = !p.addAttrPosition()
				} else {
					p.resetParser()
				}
				p.state = ctAttributeValue
				continue
			case (p.state == ctAttributeValue || p.state == ctAttributeQuotedValue) && p.isTokenStart && s.peekChar('?'):
				s.checkpoint()
				if token, ok := s.decodeRFC2047(); ok {
					p.addPartialValue(false)
					p.values = append(p.values, token)
					continue
				}
				s.restore()
			}
		case ch == '"':
			switch p.state {
			case ctAttributeValue:
				p.isTokenStart = true
				p.state = ctAttributeQuotedValue
				continue
			case ctAttributeQuotedValue:
				if !p.isEscaped {
					p.addValue()
					p.state = ctAttributeName
					continue
				}
				p.isEscaped = false
			default:
				continue
			}
		case ch == '\\':
			switch p.state {
			case ctAttributeQuotedValue, ctAttributeValue:
				if !p.isEscaped {
					p.addPartialValue(true)
					p.isEscaped = true
					continue
				}
				p.isEscaped = false
			case ctComment:
				p.isEscaped = !p.isEscaped
			default:
				continue
			}
		case ch == '\'' && p.isEncodedAttribute && !p.isEscaped &&
			(p.state == ctAttributeValue || p.state == ctAttributeQuotedValue):
			p.addAttributeParameter()
			continue
		case ch == '(' && p.state != ctAttributeQuotedValue:
			if !p.isEscaped {
				switch p.state {
				case ctType, ctAttributeName, ctSubType:
					p.addAttribute()
				case ctAttributeValue:
					p.addValue()
				}
				p.stateStack = append(p.stateStack, p.state)
				p.state = ctComment
			} else {
				p.isEscaped = false
			}
			continue
		case ch == ')' && p.state == ctComment:
			if !p.isEscaped {
				p.state = p.stateStack[len(p.stateStack)-1]
				p.stateStack = p.stateStack[:len(p.stateStack)-1]
				p.resetParser()
			} else {
				p.isEscaped = false
			}
			continue
		case ch == '\r':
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
	return HeaderValue{}
}

// parseRustU32 parses a u32 and gives 0 on error: an optional '+', then decimal digits, no overflow.
func parseRustU32(text string) uint32 {
	digits := strings.TrimPrefix(text, "+")
	if digits == "" {
		return 0
	}
	var value uint64
	for i := 0; i < len(digits); i++ {
		ch := digits[i]
		if ch < '0' || ch > '9' {
			return 0
		}
		value = value*10 + uint64(ch-'0')
		if value > 0xFFFFFFFF {
			return 0
		}
	}
	return uint32(value)
}

func asciiLower(text string) string {
	b := []byte(text)
	for i, ch := range b {
		b[i] = lowerASCII(ch)
	}
	return string(b)
}
