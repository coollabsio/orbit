package mimeparse

const maxHeaderNameLen = 34

// parseHeaders is MessageStream::parse_headers with the default MessageParser (empty header map). It returns false
// at the end of the input, true after the blank line that ends the header block.
func (s *stream) parseHeaders(headers *[]Header) bool {
	for {
		for {
			ch, ok := s.peek()
			if !ok {
				return false
			}
			if ch == '\n' {
				s.next()
				return true
			}
			if !isASCIIWhitespace(ch) {
				break
			}
			s.next()
		}

		offsetField := s.offset()
		if name, ok := s.parseHeaderName(); ok {
			fromOffset := s.offset()
			value := s.parseHeaderValue(name)
			*headers = append(*headers, Header{
				Name:        name,
				Value:       value,
				OffsetField: uint32(offsetField),
				OffsetStart: uint32(fromOffset),
				OffsetEnd:   uint32(s.offset()),
			})
		} else if s.isEOF() {
			return false
		}
	}
}

func (s *stream) parseHeaderValue(name HeaderName) HeaderValue {
	switch name.ID {
	case HdrSubject, HdrComments, HdrContentDescription, HdrContentLocation, HdrContentTransferEncoding:
		return s.parseUnstructured()
	case HdrFrom, HdrTo, HdrCc, HdrBcc, HdrReplyTo, HdrSender, HdrResentTo, HdrResentFrom, HdrResentBcc,
		HdrResentCc, HdrResentSender, HdrListArchive, HdrListHelp, HdrListID, HdrListOwner, HdrListPost,
		HdrListSubscribe, HdrListUnsubscribe:
		return s.parseAddress()
	case HdrDate, HdrResentDate:
		return s.parseDate()
	case HdrMessageID, HdrReferences, HdrInReplyTo, HdrReturnPath, HdrContentID, HdrResentMessageID:
		return s.parseID()
	case HdrKeywords, HdrContentLanguage:
		return s.parseCommaSeparated()
	case HdrReceived:
		// mail-parser's Received parser reads the field with next() and try_next_is_space() only, so it stops
		// where parse_and_ignore stops; its value is never read here.
		s.parseAndIgnore()
		return HeaderValue{Kind: ValueReceived}
	case HdrContentType, HdrContentDisposition:
		return s.parseContentType()
	}
	return s.parseRaw()
}

func (s *stream) parseHeaderName() (HeaderName, bool) {
	tokenStart, tokenEnd, tokenLen := 0, 0, 0
	var header [maxHeaderNameLen]byte
loop:
	for {
		ch, ok := s.next()
		if !ok {
			break
		}
		switch {
		case ch == ':':
			if tokenStart != 0 {
				break loop
			}
		case ch == '\n':
			return HeaderName{}, false
		default:
			if !isASCIIWhitespace(ch) {
				if tokenStart == 0 {
					tokenStart = s.offset()
					tokenEnd = tokenStart
				} else {
					tokenEnd = s.offset()
				}
				if tokenLen < maxHeaderNameLen {
					header[tokenLen] = lowerASCII(ch)
				}
				tokenLen++
			}
		}
	}
	if tokenStart == 0 {
		return HeaderName{}, false
	}
	if tokenLen <= maxHeaderNameLen {
		if id, ok := headerIDs[string(header[:tokenLen])]; ok {
			return HeaderName{ID: id}, true
		}
	}
	return HeaderName{Other: lossy(s.bytes(tokenStart-1, tokenEnd))}, true
}
