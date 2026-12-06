// Package mimeparse parses MIME messages for the mail package: the message parser, the header field parsers, the
// transfer and charset decoders and html_to_text. The database stores a flat part index, so the parser must split
// a message into the same parts in the same order as the parser of Orbit 0.5.1 (mail-parser 0.11.9, Apache-2.0 OR
// MIT), and the code follows that parser function by function.
package mimeparse

// Encoding is the Content-Transfer-Encoding the parser decoded.
type Encoding uint8

const (
	EncodingNone Encoding = iota
	EncodingQuotedPrintable
	EncodingBase64
)

// BodyKind names the variant of a part body (mail-parser's PartType).
type BodyKind uint8

const (
	// BodyMultipart is the zero value, like PartType's default (an empty multipart).
	BodyMultipart BodyKind = iota
	BodyText
	BodyHTML
	BodyBinary
	BodyInlineBinary
	BodyMessage
)

// Body is a part body: Text for BodyText and BodyHTML, Bytes for the binary kinds, Message for BodyMessage and
// SubParts for BodyMultipart.
type Body struct {
	Kind     BodyKind
	Text     string
	Bytes    []byte
	Message  *Message
	SubParts []uint32
}

// Message is a parsed message: every MIME part in one flat list, and the ids of the body parts.
type Message struct {
	HTMLBody    []uint32
	TextBody    []uint32
	Attachments []uint32
	Parts       []Part
	// Raw is the input the offsets point into. For a nested message that was not transfer-encoded, it is the
	// outer message.
	Raw []byte
}

// Part is one MIME part.
type Part struct {
	Headers           []Header
	IsEncodingProblem bool
	Body              Body
	Encoding          Encoding
	OffsetHeader      uint32
	OffsetBody        uint32
	OffsetEnd         uint32
}

// Header is one parsed header field.
type Header struct {
	Name        HeaderName
	Value       HeaderValue
	OffsetField uint32
	OffsetStart uint32
	OffsetEnd   uint32
}

// HeaderName is a known header (ID > 0) or another one (ID 0, Other holds the name as written).
type HeaderName struct {
	ID    uint8
	Other string
}

// Known header names. Only the headers that pick a field parser or that callers read are listed; every other
// header is parsed as raw text in mail-parser too, so it can stay "other".
const (
	_ uint8 = iota
	HdrSubject
	HdrFrom
	HdrTo
	HdrCc
	HdrDate
	HdrBcc
	HdrReplyTo
	HdrSender
	HdrComments
	HdrInReplyTo
	HdrKeywords
	HdrReceived
	HdrMessageID
	HdrReferences
	HdrReturnPath
	HdrMimeVersion
	HdrContentDescription
	HdrContentID
	HdrContentLanguage
	HdrContentLocation
	HdrContentTransferEncoding
	HdrContentType
	HdrContentDisposition
	HdrResentTo
	HdrResentFrom
	HdrResentBcc
	HdrResentCc
	HdrResentSender
	HdrResentDate
	HdrResentMessageID
	HdrListArchive
	HdrListHelp
	HdrListID
	HdrListOwner
	HdrListPost
	HdrListSubscribe
	HdrListUnsubscribe
)

var headerIDs = map[string]uint8{
	"subject": HdrSubject, "from": HdrFrom, "to": HdrTo, "cc": HdrCc, "date": HdrDate, "bcc": HdrBcc,
	"reply-to": HdrReplyTo, "sender": HdrSender, "comments": HdrComments, "in-reply-to": HdrInReplyTo,
	"keywords": HdrKeywords, "received": HdrReceived, "message-id": HdrMessageID, "references": HdrReferences,
	"return-path": HdrReturnPath, "mime-version": HdrMimeVersion, "content-description": HdrContentDescription,
	"content-id": HdrContentID, "content-language": HdrContentLanguage, "content-location": HdrContentLocation,
	"content-transfer-encoding": HdrContentTransferEncoding, "content-type": HdrContentType,
	"content-disposition": HdrContentDisposition, "resent-to": HdrResentTo, "resent-from": HdrResentFrom,
	"resent-bcc": HdrResentBcc, "resent-cc": HdrResentCc, "resent-sender": HdrResentSender,
	"resent-date": HdrResentDate, "resent-message-id": HdrResentMessageID, "list-archive": HdrListArchive,
	"list-help": HdrListHelp, "list-id": HdrListID, "list-owner": HdrListOwner, "list-post": HdrListPost,
	"list-subscribe": HdrListSubscribe, "list-unsubscribe": HdrListUnsubscribe,
}

// ParseHeaderName is HeaderName::parse: a name made of letters, digits, '-' and '_', or false.
func ParseHeaderName(name string) (HeaderName, bool) {
	if name == "" {
		return HeaderName{}, false
	}
	lower := make([]byte, 0, len(name))
	for i := 0; i < len(name); i++ {
		ch := name[i]
		switch {
		case ch >= 'A' && ch <= 'Z':
			lower = append(lower, ch+32)
		case ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9', ch == '-', ch == '_':
			lower = append(lower, ch)
		default:
			return HeaderName{}, false
		}
	}
	if id, ok := headerIDs[string(lower)]; ok {
		return HeaderName{ID: id}, true
	}
	return HeaderName{Other: name}, true
}

// Equal compares like mail-parser: known names by id, other names ASCII case-insensitively.
func (n HeaderName) Equal(other HeaderName) bool {
	if n.ID == 0 || other.ID == 0 {
		return n.ID == 0 && other.ID == 0 && equalFoldASCII(n.Other, other.Other)
	}
	return n.ID == other.ID
}

// ValueKind names the variant of a header value.
type ValueKind uint8

const (
	ValueEmpty ValueKind = iota
	ValueText
	ValueTextList
	ValueAddress
	ValueDateTime
	ValueContentType
	ValueReceived
)

// HeaderValue is a parsed header value (mail-parser's HeaderValue).
type HeaderValue struct {
	Kind        ValueKind
	Text        string
	TextList    []string
	Address     *Address
	DateTime    DateTime
	ContentType *ContentType
}

// AsText is the text, or the last entry of a text list.
func (v *HeaderValue) AsText() (string, bool) {
	switch v.Kind {
	case ValueText:
		return v.Text, true
	case ValueTextList:
		if len(v.TextList) > 0 {
			return v.TextList[len(v.TextList)-1], true
		}
	}
	return "", false
}

// AsContentType is the content type, or nil.
func (v *HeaderValue) AsContentType() *ContentType {
	if v.Kind == ValueContentType {
		return v.ContentType
	}
	return nil
}

// Address is a list of addresses (Group false) or a list of groups.
type Address struct {
	IsGroup bool
	List    []Addr
	Groups  []Group
}

// Iter is every address, group members included.
func (a *Address) Iter() []Addr {
	if !a.IsGroup {
		return a.List
	}
	var all []Addr
	for _, group := range a.Groups {
		all = append(all, group.Addresses...)
	}
	return all
}

// Addr is one address; nil fields are absent.
type Addr struct {
	Name    *string
	Address *string
}

// Group is a named group of addresses.
type Group struct {
	Name      *string
	Addresses []Addr
}

// ContentType is a Content-Type or Content-Disposition value.
type ContentType struct {
	CType      string
	CSubtype   *string
	Attributes []Attribute
}

// Attribute is one parameter.
type Attribute struct {
	Name  string
	Value string
}

// Attribute is the value of the first parameter with this (lowercase) name.
func (c *ContentType) Attribute(name string) (string, bool) {
	for _, attribute := range c.Attributes {
		if attribute.Name == name {
			return attribute.Value, true
		}
	}
	return "", false
}

// HasAttribute reports whether a parameter with this name exists.
func (c *ContentType) HasAttribute(name string) bool {
	_, ok := c.Attribute(name)
	return ok
}

// IsAttachment is a disposition of `attachment`.
func (c *ContentType) IsAttachment() bool { return equalFoldASCII(c.CType, "attachment") }

// IsInline is a disposition of `inline`.
func (c *ContentType) IsInline() bool { return equalFoldASCII(c.CType, "inline") }

// DateTime is a parsed date.
type DateTime struct {
	Year        uint16
	Month       uint8
	Day         uint8
	Hour        uint8
	Minute      uint8
	Second      uint8
	TzBeforeGMT bool
	TzHour      uint8
	TzMinute    uint8
}

// IsValid is DateTime::is_valid.
func (d DateTime) IsValid() bool {
	return d.TzHour <= 23 && d.Year >= 1900 && d.Year <= 3000 && d.TzMinute <= 59 && d.Month >= 1 &&
		d.Month <= 12 && d.Day >= 1 && d.Day <= 31 && d.Hour <= 23 && d.Minute <= 59 && d.Second <= 59
}

// Timestamp is DateTime::to_timestamp (Unix seconds).
func (d DateTime) Timestamp() int64 {
	sign := int64(-1)
	if d.TzBeforeGMT {
		sign = 1
	}
	return d.timestampLocal() + (int64(d.TzHour)*3600+int64(d.TzMinute)*60)*sign
}

func (d DateTime) timestampLocal() int64 {
	month := uint32(d.Month)
	const yearBase = 4800
	mAdj := month - 3 // wraps like wrapping_sub
	carry := int64(0)
	if mAdj > month {
		carry = 1
	}
	adjust := uint32(0)
	if carry > 0 {
		adjust = 12
	}
	yAdj := int64(d.Year) + yearBase - carry
	monthDays := ((mAdj+adjust)*62719 + 769) / 2048
	leapDays := yAdj/4 - yAdj/100 + yAdj/400
	return (yAdj*365+leapDays+int64(monthDays)+(int64(d.Day)-1)-2472632)*86400 +
		int64(d.Hour)*3600 + int64(d.Minute)*60 + int64(d.Second)
}

// HeaderValueOf is GetHeader::header_value: the value of the last header with this name.
func HeaderValueOf(headers []Header, name HeaderName) *HeaderValue {
	for i := len(headers) - 1; i >= 0; i-- {
		if headers[i].Name.Equal(name) {
			return &headers[i].Value
		}
	}
	return nil
}

// ContentType is MimeHeaders::content_type.
func (p *Part) ContentType() *ContentType {
	if value := HeaderValueOf(p.Headers, HeaderName{ID: HdrContentType}); value != nil {
		return value.AsContentType()
	}
	return nil
}

// ContentDisposition is MimeHeaders::content_disposition.
func (p *Part) ContentDisposition() *ContentType {
	if value := HeaderValueOf(p.Headers, HeaderName{ID: HdrContentDisposition}); value != nil {
		return value.AsContentType()
	}
	return nil
}

// ContentID is MimeHeaders::content_id.
func (p *Part) ContentID() (string, bool) {
	if value := HeaderValueOf(p.Headers, HeaderName{ID: HdrContentID}); value != nil {
		return value.AsText()
	}
	return "", false
}

// AttachmentName is the disposition's filename, else the content type's name.
func (p *Part) AttachmentName() (string, bool) {
	if disposition := p.ContentDisposition(); disposition != nil {
		if name, ok := disposition.Attribute("filename"); ok {
			return name, true
		}
	}
	if contentType := p.ContentType(); contentType != nil {
		return contentType.Attribute("name")
	}
	return "", false
}

// Contents is MessagePart::contents.
func (p *Part) Contents() []byte {
	switch p.Body.Kind {
	case BodyText, BodyHTML:
		return []byte(p.Body.Text)
	case BodyBinary, BodyInlineBinary:
		return p.Body.Bytes
	case BodyMessage:
		return p.Body.Message.RawMessage()
	}
	return nil
}

// TextContents is MessagePart::text_contents.
func (p *Part) TextContents() (string, bool) {
	switch p.Body.Kind {
	case BodyText, BodyHTML:
		return p.Body.Text, true
	case BodyBinary, BodyInlineBinary:
		if validUTF8(p.Body.Bytes) {
			return string(p.Body.Bytes), true
		}
	case BodyMessage:
		raw := p.Body.Message.RawMessage()
		if validUTF8(raw) {
			return string(raw), true
		}
	}
	return "", false
}

// RawMessage is Message::raw_message: the bytes of the root part.
func (m *Message) RawMessage() []byte {
	part := &m.Parts[0]
	return getRange(m.Raw, int(part.OffsetHeader), int(part.OffsetEnd))
}

// Header is the value of the last top-level header with this name.
func (m *Message) Header(name HeaderName) *HeaderValue {
	return HeaderValueOf(m.Parts[0].Headers, name)
}

// Part is the part with this id, or nil.
func (m *Message) Part(id uint32) *Part {
	if int(id) < len(m.Parts) {
		return &m.Parts[id]
	}
	return nil
}

// BodyText is Message::body_text: the text body at this position, HTML converted to text.
func (m *Message) BodyText(pos int) (string, bool) {
	if pos >= len(m.TextBody) {
		return "", false
	}
	part := m.Part(m.TextBody[pos])
	if part == nil {
		return "", false
	}
	switch part.Body.Kind {
	case BodyText:
		return part.Body.Text, true
	case BodyHTML:
		return HTMLToText(part.Body.Text), true
	}
	return "", false
}

// getRange is `slice.get(start..end).unwrap_or_default()`.
func getRange(data []byte, start, end int) []byte {
	if start < 0 || end < start || end > len(data) {
		return nil
	}
	return data[start:end]
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(ch byte) byte {
	if ch >= 'A' && ch <= 'Z' {
		return ch + 32
	}
	return ch
}

// isASCIIWhitespace is u8::is_ascii_whitespace (no vertical tab).
func isASCIIWhitespace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\f' || ch == '\r'
}
