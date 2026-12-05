package mimeparse

// noEnd is usize::MAX: the decoder did not find the boundary, or the encoding is broken.
const noEnd = -1

const b64Invalid = 0x01ffffff

func appendLE(buf []byte, chunk uint32, n int) []byte {
	for i := 0; i < n; i++ {
		buf = append(buf, byte(chunk>>(8*i)))
	}
	return buf
}

// truncate is Vec::truncate(len - n) with release-build wrapping: an underflow is a no-op.
func truncate(buf []byte, n int) []byte {
	if n < 0 || n > len(buf) {
		return buf
	}
	return buf[:len(buf)-n]
}

type mimeDecoder func(s *stream, boundary []byte) (int, []byte)

// decodeBase64MIME decodes base64 in a MIME body.
func decodeBase64MIME(s *stream, boundary []byte) (int, []byte) {
	var chunk uint32
	var byteCount uint8
	buf := make([]byte, 0, s.remaining()/4*3)
	lastCh := byte('\n')
	beforeLastCh := byte(0)
	endPos := s.offset()

	s.checkpoint()
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		val := base64Map[byteCount][ch]
		if val < b64Invalid {
			byteCount = (byteCount + 1) & 3
			if byteCount == 1 {
				chunk = val
			} else {
				chunk |= val
				if byteCount == 0 {
					buf = appendLE(buf, chunk, 3)
				}
			}
		} else {
			switch ch {
			case '=':
				switch byteCount {
				case 1, 2:
					buf = appendLE(buf, chunk, 1)
					byteCount = 0
				case 3:
					buf = appendLE(buf, chunk, 2)
					byteCount = 0
				}
			case '\n':
				if lastCh == '\r' {
					endPos = s.offset() - 2
				} else {
					endPos = s.offset() - 1
				}
			case ' ', '\t', '\r':
			case '-':
				if lastCh == '-' {
					if len(boundary) > 0 && s.trySkip(boundary) {
						if beforeLastCh == '\n' {
							return endPos, buf
						}
						return s.offset() - len(boundary) - 2, buf
					}
					s.restore()
					return noEnd, nil
				}
			default:
				s.restore()
				return noEnd, nil
			}
		}
		beforeLastCh = lastCh
		lastCh = ch
	}
	if len(boundary) == 0 {
		return s.offset(), buf
	}
	s.restore()
	return noEnd, buf
}

// decodeBase64Word is decode_base64_word (the B encoding of RFC 2047).
func (s *stream) decodeBase64Word() ([]byte, bool) {
	var chunk uint32
	var byteCount uint8
	buf := make([]byte, 0, 64)
	for {
		ch, ok := s.next()
		if !ok {
			return nil, false
		}
		switch ch {
		case '=':
			switch byteCount {
			case 1, 2:
				buf = appendLE(buf, chunk, 1)
				byteCount = 0
			case 3:
				buf = appendLE(buf, chunk, 2)
				byteCount = 0
			}
		case '?':
			if next, ok := s.next(); ok && next == '=' {
				return buf, true
			}
			return nil, false
		case '\n':
			if !s.nextIsSpace() {
				return nil, false
			}
		case ' ', '\t', '\r':
		default:
			val := base64Map[byteCount][ch]
			if val >= b64Invalid {
				return nil, false
			}
			byteCount = (byteCount + 1) & 3
			if byteCount == 1 {
				chunk = val
			} else {
				chunk |= val
				if byteCount == 0 {
					buf = appendLE(buf, chunk, 3)
				}
			}
		}
	}
}

func hexValue(ch byte) int {
	switch {
	case ch >= '0' && ch <= '9':
		return int(ch - '0')
	case ch >= 'a' && ch <= 'f':
		return int(ch-'a') + 10
	case ch >= 'A' && ch <= 'F':
		return int(ch-'A') + 10
	}
	return -1
}

type qpState uint8

const (
	qpNone qpState = iota
	qpEq
	qpHex1
)

// decodeQuotedPrintableMIME decodes quoted-printable in a MIME body.
func decodeQuotedPrintableMIME(s *stream, boundary []byte) (int, []byte) {
	buf := make([]byte, 0, 128)
	state := qpNone
	hex1 := 0
	lastCh, beforeLastCh := byte(0), byte(0)
	wsCount := 0
	endPos := s.offset()
	crlf := "\n"

	s.checkpoint()
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch {
		case ch == '=':
			if state != qpNone {
				s.restore()
				return noEnd, nil
			}
			state = qpEq
		case ch == '\n':
			if lastCh == '\r' {
				endPos = s.offset() - 2
			} else {
				endPos = s.offset() - 1
			}
			if state == qpEq {
				state = qpNone
			} else {
				if wsCount > 0 {
					buf = truncate(buf, wsCount)
				}
				buf = append(buf, crlf...)
			}
			wsCount = 0
		case ch == '\r':
			crlf = "\r\n"
		case ch == '-' && len(boundary) > 0 && lastCh == '-' && s.trySkip(boundary):
			if beforeLastCh == '\n' {
				buf = truncate(buf, len(crlf)+1)
			} else {
				buf = truncate(buf, 1)
				endPos = s.offset() - len(boundary) - 2
			}
			return endPos, buf
		default:
			switch state {
			case qpNone:
				if isASCIIWhitespace(ch) {
					wsCount++
				} else {
					wsCount = 0
				}
				buf = append(buf, ch)
			case qpEq:
				hex1 = hexValue(ch)
				if hex1 != -1 {
					state = qpHex1
				} else if !isASCIIWhitespace(ch) {
					state = qpNone
					buf = append(buf, '=', ch)
					wsCount = 0
				}
			case qpHex1:
				hex2 := hexValue(ch)
				state = qpNone
				if hex2 != -1 {
					buf = append(buf, byte(hex1<<4|hex2))
				} else {
					buf = append(buf, '=', lastCh, ch)
				}
				wsCount = 0
			}
		}
		beforeLastCh = lastCh
		lastCh = ch
	}
	if len(boundary) == 0 {
		return s.offset(), buf
	}
	s.restore()
	return noEnd, buf
}

// decodeQuotedPrintableWord is decode_quoted_printable_word (the Q encoding of RFC 2047).
func (s *stream) decodeQuotedPrintableWord() ([]byte, bool) {
	buf := make([]byte, 0, 64)
	state := qpNone
	hex1 := 0
	for {
		ch, ok := s.next()
		if !ok {
			return nil, false
		}
		switch ch {
		case '=':
			if state != qpNone {
				return nil, false
			}
			state = qpEq
		case '?':
			if s.peekChar('=') {
				s.next()
				return buf, true
			}
			buf = append(buf, '?')
		case '\n':
			if !s.peekNextIsSpace() {
				return nil, false
			}
			for {
				s.next()
				if !s.peekNextIsSpace() {
					break
				}
			}
		case '_':
			buf = append(buf, ' ')
		case '\r':
		default:
			switch state {
			case qpNone:
				buf = append(buf, ch)
			case qpEq:
				hex1 = hexValue(ch)
				if hex1 == -1 {
					return nil, false
				}
				state = qpHex1
			case qpHex1:
				hex2 := hexValue(ch)
				state = qpNone
				if hex2 == -1 {
					return nil, false
				}
				buf = append(buf, byte(hex1<<4|hex2))
			}
		}
	}
}

// decodeHex decodes RFC 2231 %XX escapes.
func decodeHex(src []byte) (bool, []byte) {
	state := 0 // 0 none, 1 percent, 2 hex1
	hex1 := 0
	result := make([]byte, 0, len(src))
	for _, ch := range src {
		if ch == '%' {
			if state != 0 {
				return false, result
			}
			state = 1
			continue
		}
		switch state {
		case 0:
			result = append(result, ch)
		case 1:
			hex1 = hexValue(ch)
			if hex1 == -1 {
				return false, result
			}
			state = 2
		case 2:
			hex2 := hexValue(ch)
			state = 0
			if hex2 == -1 {
				return false, result
			}
			result = append(result, byte(hex1<<4|hex2))
		}
	}
	return true, result
}

// decodeRFC2047 decodes an RFC 2047 encoded word, called after the '=' of "=?".
func (s *stream) decodeRFC2047() (string, bool) {
	const (
		stInit = iota
		stCharset
		stEncoding
		stData
	)
	state := stInit
	charsetStart, charsetEnd := 0, 0
	var decode func() ([]byte, bool)
loop:
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch state {
		case stInit:
			if ch != '?' {
				return "", false
			}
			state = stCharset
			charsetStart = s.offset()
			charsetEnd = s.offset()
		case stCharset:
			switch {
			case ch == '?':
				if charsetEnd == charsetStart {
					charsetEnd = s.offset() - 1
				}
				if charsetEnd-charsetStart < 2 {
					return "", false
				}
				state = stEncoding
			case ch == '*' && charsetEnd == charsetStart:
				charsetEnd = s.offset() - 1
			case ch == '\n':
				return "", false
			}
		case stEncoding:
			switch ch {
			case 'q', 'Q':
				decode = s.decodeQuotedPrintableWord
			case 'b', 'B':
				decode = s.decodeBase64Word
			default:
				return "", false
			}
			state = stData
		case stData:
			if ch != '?' {
				return "", false
			}
			break loop
		}
	}
	if decode == nil {
		return "", false
	}
	bytes, ok := decode()
	if !ok {
		return "", false
	}
	if decoder := charsetDecoder(s.bytes(charsetStart, charsetEnd)); decoder != nil {
		return decoder(bytes), true
	}
	return lossy(bytes), true
}

// mimePart reads the raw bytes up to the boundary.
func mimePart(s *stream, boundary []byte) (int, []byte) {
	lastCh := byte('\n')
	beforeLastCh := byte(0)
	startPos := s.offset()
	endPos := s.offset()

	s.checkpoint()
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		if ch == '\n' {
			if lastCh == '\r' {
				endPos = s.offset() - 2
			} else {
				endPos = s.offset() - 1
			}
		} else if ch == '-' && len(boundary) > 0 && lastCh == '-' && s.trySkip(boundary) {
			if beforeLastCh != '\n' {
				endPos = s.offset() - len(boundary) - 2
			}
			return endPos, s.bytes(startPos, endPos)
		}
		beforeLastCh = lastCh
		lastCh = ch
	}
	if len(boundary) == 0 {
		return s.offset(), s.bytes(startPos, len(s.data))
	}
	s.restore()
	return noEnd, s.bytes(startPos, len(s.data))
}

func (s *stream) seekNextPart(boundary []byte) bool {
	if len(boundary) > 0 {
		lastCh := byte(0)
		s.checkpoint()
		for {
			ch, ok := s.next()
			if !ok {
				break
			}
			if ch == '-' && lastCh == '-' && s.trySkip(boundary) {
				return true
			}
			lastCh = ch
		}
		s.restore()
	}
	return false
}

func (s *stream) seekNextPartOffset(boundary []byte) (int, bool) {
	lastCh := byte('\n')
	offsetPos := s.offset()
	s.checkpoint()
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		if ch == '\n' {
			if lastCh == '\r' {
				offsetPos = s.offset() - 2
			} else {
				offsetPos = s.offset() - 1
			}
		} else if ch == '-' && lastCh == '-' && s.trySkip(boundary) {
			return offsetPos, true
		}
		lastCh = ch
	}
	s.restore()
	return 0, false
}

// seekPartEnd is seek_part_end; a nil boundary seeks to the end of the input.
func (s *stream) seekPartEnd(boundary []byte) (int, bool) {
	lastCh := byte('\n')
	beforeLastCh := byte(0)
	endPos := s.offset()
	if boundary == nil {
		s.seekEnd()
		return s.offset(), true
	}
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		if ch == '\n' {
			if lastCh == '\r' {
				endPos = s.offset() - 2
			} else {
				endPos = s.offset() - 1
			}
		} else if ch == '-' && lastCh == '-' && s.trySkip(boundary) {
			if beforeLastCh != '\n' {
				endPos = s.offset() - len(boundary) - 2
			}
			return endPos, true
		}
		beforeLastCh = lastCh
		lastCh = ch
	}
	return s.offset(), false
}

func (s *stream) isMultipartEnd() bool {
	s.checkpoint()
	first, ok := s.next()
	second, hasSecond := s.peek()
	switch {
	case ok && first == '\r' && hasSecond && second == '\n':
		s.next()
		return false
	case ok && first == '-' && hasSecond && second == '-':
		s.next()
		return true
	case ok && first == '\n':
		return false
	case ok && isASCIIWhitespace(first):
		s.skipCRLF()
		return false
	}
	s.restore()
	return false
}

func (s *stream) skipCRLF() {
	for {
		ch, ok := s.peek()
		if !ok {
			return
		}
		switch ch {
		case '\r', ' ', '\t':
			s.next()
		case '\n':
			s.next()
			return
		default:
			return
		}
	}
}
