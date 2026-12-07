package mimeparse

import "strings"

// parseRaw parses a raw header value.
func (s *stream) parseRaw() HeaderValue {
	tokenStart, tokenEnd := 0, 0
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch ch {
		case '\n':
			if !s.tryNextIsSpace() {
				goto done
			}
			continue
		case ' ', '\t', '\r':
			continue
		}
		if tokenStart == 0 {
			tokenStart = s.offset()
		}
		tokenEnd = s.offset()
	}
done:
	if tokenStart > 0 {
		return HeaderValue{Kind: ValueText, Text: lossy(s.bytes(tokenStart-1, tokenEnd))}
	}
	return HeaderValue{}
}

// parseAndIgnore is parse_and_ignore.
func (s *stream) parseAndIgnore() {
	for {
		ch, ok := s.next()
		if !ok {
			return
		}
		if ch == '\n' && !s.tryNextIsSpace() {
			return
		}
	}
}

// parseUnstructured parses an unstructured header value.
func (s *stream) parseUnstructured() HeaderValue {
	tokenStart, tokenEnd := 0, 0
	var tokens []string
	lastIsEncoded := true
	addToken := func() {
		if tokenStart > 0 {
			if len(tokens) > 0 {
				tokens = append(tokens, " ")
			}
			tokens = append(tokens, lossy(s.bytes(tokenStart-1, tokenEnd)))
			tokenStart = 0
			lastIsEncoded = false
		}
	}
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch ch {
		case '\n':
			addToken()
			if !s.tryNextIsSpace() {
				switch len(tokens) {
				case 0:
					return HeaderValue{}
				case 1:
					return HeaderValue{Kind: ValueText, Text: tokens[0]}
				}
				return HeaderValue{Kind: ValueText, Text: strings.Join(tokens, "")}
			}
			continue
		case ' ', '\t', '\r':
			continue
		case '=':
			if s.peekChar('?') {
				s.checkpoint()
				if token, ok := s.decodeRFC2047(); ok {
					addToken()
					if !lastIsEncoded {
						tokens = append(tokens, " ")
					}
					tokens = append(tokens, token)
					lastIsEncoded = true
					continue
				}
				s.restore()
			}
		}
		if tokenStart == 0 {
			tokenStart = s.offset()
		}
		tokenEnd = s.offset()
	}
	return HeaderValue{}
}

// parseID parses a message ID list.
func (s *stream) parseID() HeaderValue {
	tokenStart, tokenEnd := 0, 0
	invalidStart, invalidEnd := 0, 0
	isIDPart := false
	var ids []string
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch ch {
		case '\n':
			if !s.tryNextIsSpace() {
				switch len(ids) {
				case 1:
					return HeaderValue{Kind: ValueText, Text: ids[0]}
				case 0:
					if invalidStart > 0 {
						return HeaderValue{Kind: ValueText, Text: lossy(s.bytes(invalidStart-1, invalidEnd))}
					}
					return HeaderValue{}
				}
				return HeaderValue{Kind: ValueTextList, TextList: ids}
			}
			continue
		case '<':
			isIDPart = true
			continue
		case '>':
			isIDPart = false
			if tokenStart > 0 {
				ids = append(ids, lossy(s.bytes(tokenStart-1, tokenEnd)))
				tokenStart = 0
			} else {
				continue
			}
		case ' ', '\t', '\r':
			continue
		}
		if isIDPart {
			if tokenStart == 0 {
				tokenStart = s.offset()
			}
			tokenEnd = s.offset()
		} else {
			if invalidStart == 0 {
				invalidStart = s.offset()
			}
			invalidEnd = s.offset()
		}
	}
	return HeaderValue{}
}

// parseCommaSeparated parses a comma-separated list.
func (s *stream) parseCommaSeparated() HeaderValue {
	tokenStart, tokenEnd := 0, 0
	isTokenStart := true
	var tokens, list []string
	addToken := func(addSpace bool) {
		if tokenStart > 0 {
			if len(tokens) > 0 {
				tokens = append(tokens, " ")
			}
			tokens = append(tokens, lossy(s.data[tokenStart-1:tokenEnd]))
			if addSpace {
				tokens = append(tokens, " ")
			}
			tokenStart = 0
			isTokenStart = true
		}
	}
	addTokensToList := func() {
		if len(tokens) > 0 {
			list = append(list, strings.Join(tokens, ""))
			tokens = nil
		}
	}
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch ch {
		case '\n':
			addToken(false)
			if !s.tryNextIsSpace() {
				addTokensToList()
				switch len(list) {
				case 0:
					return HeaderValue{}
				case 1:
					return HeaderValue{Kind: ValueText, Text: list[0]}
				}
				return HeaderValue{Kind: ValueTextList, TextList: list}
			}
			continue
		case ' ', '\t':
			isTokenStart = true
			continue
		case '=':
			if isTokenStart && s.peekChar('?') {
				s.checkpoint()
				if token, ok := s.decodeRFC2047(); ok {
					addToken(true)
					tokens = append(tokens, token)
					continue
				}
				s.restore()
			}
		case ',':
			addToken(false)
			addTokensToList()
			continue
		case '\r':
			continue
		}
		isTokenStart = false
		if tokenStart == 0 {
			tokenStart = s.offset()
		}
		tokenEnd = s.offset()
	}
	return HeaderValue{}
}
