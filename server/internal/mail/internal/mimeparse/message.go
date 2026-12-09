package mimeparse

import (
	"strings"
	"unicode/utf8"
)

// maxNestedEncoded is MAX_NESTED_ENCODED: how deep transfer-encoded message/rfc822 parts are parsed.
const maxNestedEncoded = 3

type mimeType uint8

const (
	mimeMultipartMixed mimeType = iota
	mimeMultipartAlternative
	mimeMultipartRelated
	mimeMultipartDigest
	mimeTextPlain
	mimeTextHTML
	mimeTextOther
	mimeInline
	mimeMessage
	mimeOther
)

// mimeTypeOf gives (is_multipart, is_inline, is_text, type).
func mimeTypeOf(contentType *ContentType, parent mimeType) (bool, bool, bool, mimeType) {
	if contentType == nil {
		if parent == mimeMultipartDigest {
			return false, false, false, mimeMessage
		}
		return false, true, true, mimeTextPlain
	}
	subtype := ""
	hasSubtype := contentType.CSubtype != nil
	if hasSubtype {
		subtype = *contentType.CSubtype
	}
	switch contentType.CType {
	case "multipart":
		kind := mimeOther
		if hasSubtype {
			switch subtype {
			case "mixed":
				kind = mimeMultipartMixed
			case "alternative":
				kind = mimeMultipartAlternative
			case "related":
				kind = mimeMultipartRelated
			case "digest":
				kind = mimeMultipartDigest
			}
		}
		return true, false, false, kind
	case "text":
		if hasSubtype && subtype == "plain" {
			return false, true, true, mimeTextPlain
		}
		if hasSubtype && subtype == "html" {
			return false, true, true, mimeTextHTML
		}
		return false, false, true, mimeTextOther
	case "image", "audio", "video":
		return false, true, false, mimeInline
	case "message":
		if hasSubtype && (subtype == "rfc822" || subtype == "global") {
			return false, false, false, mimeMessage
		}
	}
	return false, false, false, mimeOther
}

type parserState struct {
	mimeType      mimeType
	mimeBoundary  []byte // nil is None; a boundary is never empty
	inAlternative bool
	parts         int
	htmlParts     int
	textParts     int
	needHTMLBody  bool
	needTextBody  bool
	partID        uint32
	subPartIDs    []uint32
	offsetHeader  int
	offsetBody    int
	offsetEnd     int
}

type stackEntry struct {
	state   parserState
	message *Message // nil is None
}

// Parse is MessageParser::default().parse: nil when the input has no header at all.
func Parse(raw []byte) *Message {
	return parse(raw, maxNestedEncoded)
}

func parse(raw []byte, depth int) *Message {
	s := &stream{data: raw}
	message := &Message{}
	state := parserState{mimeType: mimeMessage, needTextBody: true, needHTMLBody: true}
	var stack []stackEntry
	var partHeaders []Header

outer:
	for {
		state.offsetHeader = s.offset()
		if !s.parseHeaders(&partHeaders) {
			break
		}
		state.offsetBody = s.offset()
		state.parts++
		state.subPartIDs = append(state.subPartIDs, uint32(len(message.Parts)))

		var contentType *ContentType
		if value := HeaderValueOf(partHeaders, HeaderName{ID: HdrContentType}); value != nil {
			contentType = value.AsContentType()
		}
		isMultipart, isInline, isText, mt := mimeTypeOf(contentType, state.mimeType)

		if isMultipart {
			if boundary, ok := contentType.Attribute("boundary"); ok {
				if s.seekNextPart([]byte(boundary)) {
					newState := parserState{
						inAlternative: state.inAlternative || mt == mimeMultipartAlternative,
						mimeType:      mt,
						mimeBoundary:  []byte(boundary),
						htmlParts:     len(message.HTMLBody),
						textParts:     len(message.TextBody),
						needHTMLBody:  state.needHTMLBody,
						needTextBody:  state.needTextBody,
						partID:        uint32(len(message.Parts)),
					}
					message.Parts = append(message.Parts, Part{
						Headers:      partHeaders,
						OffsetHeader: uint32(state.offsetHeader),
						OffsetBody:   uint32(state.offsetBody),
					})
					partHeaders = nil
					stack = append(stack, stackEntry{state: state})
					state = newState
					s.skipCRLF()
					continue
				}
				mt = mimeTextOther
				isText = true
			}
		}

		encoding, decode := EncodingNone, mimeDecoder(mimePart)
		if value := HeaderValueOf(partHeaders, HeaderName{ID: HdrContentTransferEncoding}); value != nil &&
			value.Kind == ValueText {
			if equalFoldASCII(value.Text, "base64") {
				encoding, decode = EncodingBase64, decodeBase64MIME
			} else if equalFoldASCII(value.Text, "quoted-printable") {
				encoding, decode = EncodingQuotedPrintable, decodeQuotedPrintableMIME
			}
		}

		if mt == mimeMessage && encoding == EncodingNone {
			newState := parserState{
				mimeType:     mimeMessage,
				mimeBoundary: state.mimeBoundary,
				needHTMLBody: true,
				needTextBody: true,
				partID:       uint32(len(message.Parts)),
			}
			state.mimeBoundary = nil
			message.Attachments = append(message.Attachments, uint32(len(message.Parts)))
			message.Parts = append(message.Parts, Part{
				Headers:      partHeaders,
				Encoding:     encoding,
				OffsetHeader: uint32(state.offsetHeader),
				OffsetBody:   uint32(state.offsetBody),
			})
			partHeaders = nil
			stack = append(stack, stackEntry{state: state, message: message})
			message = &Message{}
			state = newState
			continue
		}

		offsetEnd, bytes := decode(s, state.mimeBoundary)

		// Attempt to recover the contents of an invalid message.
		isEncodingProblem := offsetEnd == noEnd
		if isEncodingProblem {
			encoding = EncodingNone
			if mt != mimeTextPlain {
				mt = mimeTextOther
			}
			isInline = false
			isText = true
			end, found := s.seekPartEnd(state.mimeBoundary)
			state.offsetEnd = end
			bytes = s.data[state.offsetBody:state.offsetEnd]
			if !found {
				state.mimeBoundary = nil
			}
		} else {
			state.offsetEnd = offsetEnd
		}

		var body Body
		if mt != mimeMessage {
			if isInline {
				disposition := HeaderValueOf(partHeaders, HeaderName{ID: HdrContentDisposition})
				isAttachment := disposition != nil && disposition.AsContentType() != nil &&
					disposition.AsContentType().IsAttachment()
				isInline = !isAttachment && (state.parts == 1 || state.mimeType != mimeMultipartRelated &&
					(mt == mimeInline || contentType == nil || !contentType.HasAttribute("name")))
			}
			// A message of a single text/plain part is text even with encoding problems (malformed/018.eml).
			isInline = isInline || state.parts == 1 && state.mimeType == mimeMessage && mt == mimeTextPlain &&
				isEncodingProblem

			addToHTML, addToText := false, false
			if state.mimeType == mimeMultipartAlternative {
				switch mt {
				case mimeTextHTML:
					addToHTML = true
				case mimeTextPlain:
					addToText = true
				}
			} else if isInline {
				if state.inAlternative && (state.needTextBody || state.needHTMLBody) {
					switch mt {
					case mimeTextHTML:
						state.needTextBody = false
					case mimeTextPlain:
						state.needHTMLBody = false
					}
				}
				addToHTML, addToText = state.needHTMLBody, state.needTextBody
			}
			partID := uint32(len(message.Parts))
			if addToHTML {
				message.HTMLBody = append(message.HTMLBody, partID)
			}
			if addToText {
				message.TextBody = append(message.TextBody, partID)
			}

			if isText {
				var decoder decoderFunc
				if contentType != nil {
					if charset, ok := contentType.Attribute("charset"); ok {
						decoder = charsetDecoder([]byte(charset))
					}
				}
				var text string
				if decoder != nil {
					text = decoder(bytes)
				} else {
					text = lossy(bytes)
				}
				isHTML := mt == mimeTextHTML
				if !addToHTML && isHTML || !addToText && !isHTML {
					message.Attachments = append(message.Attachments, partID)
				}
				if isHTML {
					body = Body{Kind: BodyHTML, Text: text}
				} else {
					body = Body{Kind: BodyText, Text: text}
				}
			} else {
				message.Attachments = append(message.Attachments, partID)
				if !isInline {
					body = Body{Kind: BodyBinary, Bytes: bytes}
				} else {
					body = Body{Kind: BodyInlineBinary, Bytes: bytes}
				}
			}
		} else {
			message.Attachments = append(message.Attachments, uint32(len(message.Parts)))
			var nested *Message
			if depth != 0 {
				nested = parse(bytes, depth-1)
			}
			if nested != nil {
				nested.Raw = bytes
				body = Body{Kind: BodyMessage, Message: nested}
			} else {
				isEncodingProblem = true
				body = Body{Kind: BodyBinary, Bytes: bytes}
			}
		}

		message.Parts = append(message.Parts, Part{
			Headers:           partHeaders,
			Encoding:          encoding,
			IsEncodingProblem: isEncodingProblem,
			Body:              body,
			OffsetHeader:      uint32(state.offsetHeader),
			OffsetBody:        uint32(state.offsetBody),
			OffsetEnd:         uint32(state.offsetEnd),
		})
		partHeaders = nil

		if state.mimeBoundary == nil {
			if s.offset() >= len(s.data) {
				break outer
			}
			continue
		}

		// Currently processing a MIME part.
		for {
			if state.mimeType == mimeMessage {
				// Finished a nested message: restore the parent message from the stack.
				if len(stack) == 0 {
					break outer
				}
				prev := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if prev.message == nil {
					break outer
				}
				offsetEnd := s.offset()
				if b := state.mimeBoundary; b != nil {
					pos := max(s.offset()-(len(b)+2), 0)
					if pos >= 2 && pos-2 < len(s.data) && s.data[pos-2] == '\r' {
						offsetEnd = pos - 2
					} else {
						offsetEnd = pos - 1
					}
				}
				message.Raw = raw
				prevMessage := prev.message
				if int(state.partID) < len(prevMessage.Parts) {
					part := &prevMessage.Parts[state.partID]
					part.OffsetEnd = uint32(offsetEnd)
					if len(message.Parts) == 0 {
						part.IsEncodingProblem = true
						part.Body = Body{Kind: BodyText, Text: lossy(getRange(raw, int(part.OffsetBody), offsetEnd))}
					} else {
						part.Body = Body{Kind: BodyMessage, Message: message}
					}
				}
				message = prevMessage
				prev.state.mimeBoundary = state.mimeBoundary
				state = prev.state
			}

			if !s.isMultipartEnd() {
				// The headers of the next part come next.
				continue outer
			}

			// End of the MIME part.
			if state.mimeType == mimeMultipartAlternative && state.needHTMLBody && state.needTextBody {
				// Found an HTML part only.
				if state.textParts == len(message.TextBody) && state.htmlParts != len(message.HTMLBody) {
					message.TextBody = append(message.TextBody, message.HTMLBody[state.htmlParts:]...)
				}
				// Found a text part only.
				if state.htmlParts == len(message.HTMLBody) && state.textParts != len(message.TextBody) {
					message.HTMLBody = append(message.HTMLBody, message.TextBody[state.textParts:]...)
				}
			}

			if int(state.partID) >= len(message.Parts) {
				break outer
			}
			part := &message.Parts[state.partID]
			// Add the substructure to the parent part.
			if len(state.subPartIDs) != 1 || state.subPartIDs[0] != 0 {
				part.Body = Body{Kind: BodyMultipart, SubParts: state.subPartIDs}
				state.subPartIDs = nil
			}
			if len(stack) > 0 {
				prev := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				state = prev.state
				if state.mimeBoundary != nil {
					// The ancestor has a MIME boundary: seek it.
					if offset, ok := s.seekNextPartOffset(state.mimeBoundary); ok {
						part.OffsetEnd = uint32(offset)
						continue
					}
				}
			}
			// This part has no boundary: update its end offset.
			part.OffsetEnd = uint32(s.offset())
			break outer
		}
	}

	// A corrupted MIME message: recover whatever is possible.
	for len(stack) > 0 {
		prev := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if prev.message != nil {
			message.Raw = raw
			if int(state.partID) < len(prev.message.Parts) {
				part := &prev.message.Parts[state.partID]
				part.OffsetEnd = uint32(s.offset())
				if len(message.Parts) == 0 {
					part.IsEncodingProblem = true
					part.Body = Body{Kind: BodyText, Text: recoverNestedText(raw, int(part.OffsetBody), s.offset(), state.mimeBoundary)}
				} else {
					part.Body = Body{Kind: BodyMessage, Message: message}
				}
			}
			message = prev.message
		} else if int(state.partID) < len(message.Parts) {
			part := &message.Parts[state.partID]
			part.OffsetEnd = uint32(s.offset())
			if len(state.subPartIDs) != 1 || state.subPartIDs[0] != 0 {
				part.Body = Body{Kind: BodyMultipart, SubParts: state.subPartIDs}
			}
		}
		state = prev.state
	}

	message.Raw = raw
	if len(message.Parts) > 0 {
		message.Parts[0].OffsetEnd = uint32(len(raw))
		return message
	}
	if len(partHeaders) > 0 {
		// A message without a body.
		message.Parts = append(message.Parts, Part{
			Headers:           partHeaders,
			IsEncodingProblem: true,
			Body:              Body{Kind: BodyText},
			OffsetBody:        uint32(len(raw)),
			OffsetEnd:         uint32(len(raw)),
		})
		return message
	}
	return nil
}

// recoverNestedText is the text of an empty nested message cut off by the end of the input: the raw body without
// the last boundary when it is valid UTF-8, else the raw body read lossily.
func recoverNestedText(raw []byte, start, end int, boundary []byte) string {
	rawText := getRange(raw, start, end)
	valid := start >= 0 && end >= start && end <= len(raw)
	if valid && utf8.Valid(rawText) && boundary != nil && utf8.Valid(boundary) {
		text := string(rawText)
		if i := strings.LastIndex(text, string(boundary)); i >= 0 {
			if before, ok := strings.CutSuffix(text[:i], "--"); ok {
				before = strings.TrimSuffix(before, "\n")
				return strings.TrimSuffix(before, "\r")
			}
		}
	}
	return lossy(rawText)
}
