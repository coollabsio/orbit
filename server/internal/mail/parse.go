package mail

// MIME parsing with caps, thread headers, address lists, text body and the attachment list.
//
// Parsing uses internal/mimeparse, which follows mail-parser 0.11.9, which flattens every MIME part of a message into
// one list; a part is named by its index in that list (part id). Nested message/rfc822 parts keep their own list,
// so only top-level indexes are part ids. The ids are stored in the database, so they must stay as mail-parser
// numbers them.

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail/internal/mimeparse"
)

// ParseLimits are the caps checked while parsing. The header caps are checked on the raw bytes before the MIME
// parser runs; part count and depth are counted on the parsed tree before anything is mapped.
type ParseLimits struct {
	// MaxHeaderBytes is the size of the top-level header block.
	MaxHeaderBytes int
	// MaxHeaders is the number of header fields in the top-level header block, and in each part.
	MaxHeaders int
	// MaxParts counts MIME parts, nested messages included.
	MaxParts int
	// MaxDepth is the MIME nesting (multiparts and nested messages).
	MaxDepth int
	// MaxReferences is the number of IDs kept from References; longer lists keep the first ID and the newest ones.
	MaxReferences int
}

// DefaultParseLimits are the caps the server uses.
func DefaultParseLimits() ParseLimits {
	return ParseLimits{
		MaxHeaderBytes: 256 * 1024,
		MaxHeaders:     1000,
		MaxParts:       500,
		MaxDepth:       20,
		MaxReferences:  100,
	}
}

// ParseError is a message Parse refuses. Limit names the cap that was hit (`header_bytes`, `headers`, `parts` or
// `depth`); an empty Limit is ErrMalformed.
type ParseError struct {
	Limit string
}

// ErrMalformed: the bytes are not a message at all; the caller keeps them as plain text.
var ErrMalformed = ParseError{}

func (e ParseError) Error() string {
	if e.Limit != "" {
		return "the message is over the " + e.Limit + " limit"
	}
	return "the message could not be parsed"
}

// Mailbox is a display name and an address as written in a header (the address is lowercased).
type Mailbox struct {
	Name    *string
	Address string
}

// AttachmentInfo is one attachment or inline part. Its bytes come from the raw message through PartID (PartBytes).
type AttachmentInfo struct {
	PartID   uint32
	Filename *string
	// DeclaredType is the lowercase `type/subtype` from Content-Type.
	DeclaredType string
	// SniffedType is set only for the allowed inline image types (SniffImage).
	SniffedType *string
	// Size is the decoded size in bytes.
	Size uint64
	// ContentID is Content-ID without angle brackets.
	ContentID *string
	// Inline: the body shows the part through `cid:` (an allowed image type with a Content-ID, not marked as an
	// attachment), so it is left out of the attachment list.
	Inline bool
}

// ParsedMessage is what the server stores of a message.
type ParsedMessage struct {
	// MessageID is Message-ID without angle brackets.
	MessageID *string
	InReplyTo []string
	// References has at most ParseLimits.MaxReferences IDs.
	References []string
	From       *Mailbox
	Sender     *Mailbox
	ReplyTo    []Mailbox
	To         []Mailbox
	Cc         []Mailbox
	// Subject is the decoded subject (RFC 2047), trimmed.
	Subject string
	// NormalizedSubject is NormalizeSubject of Subject.
	NormalizedSubject string
	// SentAt is Date as Unix seconds, when it is valid.
	SentAt *int64
	// BodyText is the text bodies, or the HTML body as text when there is no text part.
	BodyText string
	// HTMLPart is the part id of the HTML body.
	HTMLPart    *uint32
	Attachments []AttachmentInfo
	// Snippet is the first 200 characters of BodyText, whitespace collapsed.
	Snippet string
}

const snippetChars = 200

// Parse parses a raw message. On a ParseError the caller stores the message as plain text with a warning.
func Parse(raw []byte, limits ParseLimits) (*ParsedMessage, error) {
	if err := checkHeaderBlock(raw, limits); err != nil {
		return nil, err
	}
	message := mimeparse.Parse(raw)
	if message == nil || len(message.Parts) == 0 {
		return nil, ErrMalformed
	}
	if err := checkTree(message, limits); err != nil {
		return nil, err
	}

	subject := ""
	if value := message.Header(mimeparse.HeaderName{ID: mimeparse.HdrSubject}); value != nil {
		subject, _ = value.AsText()
	}
	subject = strings.TrimSpace(subject)
	text := parsedBodyText(message)
	// A multipart whose boundary never appears comes back as one unnamed text part listed as an attachment; show it
	// as the body instead.
	root := &message.Parts[0]
	_, rootHasName := root.AttachmentName()
	rootIsBody := text == "" && len(message.HTMLBody) == 0 && !rootHasName && root.Body.Kind == mimeparse.BodyText
	if rootIsBody {
		if contents, ok := root.TextContents(); ok {
			text = contents
		}
	}
	var htmlPart *uint32
	for _, id := range message.HTMLBody {
		if part := message.Part(id); part != nil && part.Body.Kind == mimeparse.BodyHTML {
			htmlPart = &id
			break
		}
	}
	var attachments []AttachmentInfo
	for _, id := range message.Attachments {
		if rootIsBody && id == 0 {
			continue
		}
		if info, ok := attachmentInfo(message, raw, id); ok {
			attachments = append(attachments, info)
		}
	}

	parsed := &ParsedMessage{
		InReplyTo:         headerIDs(message, mimeparse.HdrInReplyTo),
		References:        capReferences(headerIDs(message, mimeparse.HdrReferences), limits.MaxReferences),
		ReplyTo:           headerMailboxes(message, mimeparse.HdrReplyTo),
		To:                headerMailboxes(message, mimeparse.HdrTo),
		Cc:                headerMailboxes(message, mimeparse.HdrCc),
		Subject:           subject,
		NormalizedSubject: NormalizeSubject(subject),
		Snippet:           Snippet(text),
		BodyText:          text,
		HTMLPart:          htmlPart,
		Attachments:       attachments,
	}
	if value := message.Header(mimeparse.HeaderName{ID: mimeparse.HdrMessageID}); value != nil {
		if id, ok := value.AsText(); ok {
			parsed.MessageID = &id
		}
	}
	if list := headerMailboxes(message, mimeparse.HdrFrom); len(list) > 0 {
		parsed.From = &list[0]
	}
	if list := headerMailboxes(message, mimeparse.HdrSender); len(list) > 0 {
		parsed.Sender = &list[0]
	}
	if value := message.Header(mimeparse.HeaderName{ID: mimeparse.HdrDate}); value != nil &&
		value.Kind == mimeparse.ValueDateTime && value.DateTime.IsValid() {
		sentAt := value.DateTime.Timestamp()
		parsed.SentAt = &sentAt
	}
	return parsed, nil
}

// PartBytes is the decoded body of one top-level part, or false for an unknown id or a multipart container. Text
// parts come back as UTF-8.
func PartBytes(raw []byte, partID uint32) ([]byte, bool) {
	limits := DefaultParseLimits()
	if checkHeaderBlock(raw, limits) != nil {
		return nil, false
	}
	message := mimeparse.Parse(raw)
	if message == nil || checkTree(message, limits) != nil {
		return nil, false
	}
	part := message.Part(partID)
	if part == nil || part.Body.Kind == mimeparse.BodyMultipart {
		return nil, false
	}
	return partContents(part, raw), true
}

// NormalizeSubject strips `Re:`, `Fwd:`, `Fw:`, `AW:` and `SV:` (also `Re[2]:`) repeatedly, keeps `[tag]` prefixes,
// collapses whitespace and lowercases. Used to match replies to threads.
func NormalizeSubject(subject string) string {
	var tags []string
	rest := strings.TrimLeftFunc(subject, unicode.IsSpace)
	for {
		if strings.HasPrefix(rest, "[") {
			if end := strings.IndexByte(rest, ']'); end >= 0 {
				tags = append(tags, rest[:end+1])
				rest = strings.TrimLeftFunc(rest[end+1:], unicode.IsSpace)
				continue
			}
		}
		after, ok := stripReplyPrefix(rest)
		if !ok {
			break
		}
		rest = strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	joined := strings.Join(tags, " ")
	if rest != "" {
		if joined != "" {
			joined += " "
		}
		joined += rest
	}
	return parseToLowercase(collapseWhitespace(joined))
}

// SniffImage is the MIME type for the magic bytes of PNG, JPEG, GIF, WebP and AVIF. Every other type, SVG
// included, is false.
func SniffImage(bytes []byte) (string, bool) {
	s := string(bytes)
	switch {
	case strings.HasPrefix(s, "\x89PNG\r\n\x1a\n"):
		return "image/png", true
	case strings.HasPrefix(s, "\xff\xd8\xff"):
		return "image/jpeg", true
	case strings.HasPrefix(s, "GIF87a"), strings.HasPrefix(s, "GIF89a"):
		return "image/gif", true
	case len(bytes) >= 12 && strings.HasPrefix(s, "RIFF") && s[8:12] == "WEBP":
		return "image/webp", true
	case isAvif(bytes):
		return "image/avif", true
	}
	return "", false
}

// isAvif: an ISO BMFF `ftyp` box whose major or compatible brands include `avif` or `avis`.
func isAvif(bytes []byte) bool {
	if len(bytes) < 16 || string(bytes[4:8]) != "ftyp" {
		return false
	}
	boxLen := int(uint32(bytes[0])<<24 | uint32(bytes[1])<<16 | uint32(bytes[2])<<8 | uint32(bytes[3]))
	end := min(max(boxLen, 16), 256, len(bytes))
	isBrand := func(brand []byte) bool { return string(brand) == "avif" || string(brand) == "avis" }
	// Major brand at 8..12, minor version at 12..16, then compatible brands.
	if isBrand(bytes[8:12]) {
		return true
	}
	for i := 16; i+4 <= end; i += 4 {
		if isBrand(bytes[i : i+4]) {
			return true
		}
	}
	return false
}

func stripReplyPrefix(subject string) (string, bool) {
	wordLen := 0
	for wordLen < len(subject) && isParseASCIIAlpha(subject[wordLen]) {
		wordLen++
	}
	word := subject[:wordLen]
	known := false
	for _, prefix := range []string{"re", "fwd", "fw", "aw", "sv"} {
		if strings.EqualFold(word, prefix) {
			known = true
			break
		}
	}
	if !known {
		return "", false
	}
	rest := subject[wordLen:]
	// `Re[2]:` and `Re(2):` counters.
	for _, pair := range [][2]byte{{'[', ']'}, {'(', ')'}} {
		if strings.HasPrefix(rest, string(pair[0])) {
			inner := rest[1:]
			if end := strings.IndexByte(inner, pair[1]); end >= 0 && isParseASCIIDigits(inner[:end]) {
				rest = inner[end+1:]
				break
			}
		}
	}
	return strings.CutPrefix(strings.TrimLeft(rest, " \t"), ":")
}

func isParseASCIIAlpha(ch byte) bool { return ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' }

func isParseASCIIDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func collapseWhitespace(text string) string { return strings.Join(strings.Fields(text), " ") }

// Snippet is the first 200 characters of a body, whitespace collapsed.
func Snippet(bodyText string) string {
	var snippet strings.Builder
	chars := 0
	for _, word := range strings.Fields(bodyText) {
		if chars >= snippetChars {
			break
		}
		if snippet.Len() > 0 {
			snippet.WriteByte(' ')
			chars++
		}
		for _, character := range word {
			if chars >= snippetChars {
				break
			}
			snippet.WriteRune(character)
			chars++
		}
	}
	return strings.TrimRightFunc(snippet.String(), unicode.IsSpace)
}

// checkHeaderBlock checks the size and field count of the top-level header block on the raw bytes.
func checkHeaderBlock(raw []byte, limits ParseLimits) error {
	window := raw[:min(len(raw), limits.MaxHeaderBytes+1)]
	fields := 0
	position := 0
	for position < len(window) {
		offset := bytes.IndexByte(window[position:], '\n')
		if offset < 0 {
			// The header block runs past the window.
			break
		}
		lineEnd := position + offset
		line := window[position:lineEnd]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
		if len(line) == 0 {
			return nil
		}
		if line[0] != ' ' && line[0] != '\t' {
			fields++
			if fields > limits.MaxHeaders {
				return ParseError{Limit: "headers"}
			}
		}
		position = lineEnd + 1
	}
	if len(raw) > limits.MaxHeaderBytes {
		return ParseError{Limit: "header_bytes"}
	}
	return nil
}

// checkTree counts the parts and nesting of the parsed tree, iteratively and (last child first, the order of Orbit 0.5.1),
// so the first cap hit is the same.
func checkTree(message *mimeparse.Message, limits ParseLimits) error {
	type entry struct {
		owner  *mimeparse.Message
		partID uint32
		depth  int
	}
	parts := 0
	stack := []entry{{message, 0, 0}}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if top.depth > limits.MaxDepth {
			return ParseError{Limit: "depth"}
		}
		part := top.owner.Part(top.partID)
		if part == nil {
			continue
		}
		parts++
		if parts > limits.MaxParts {
			return ParseError{Limit: "parts"}
		}
		if len(part.Headers) > limits.MaxHeaders {
			return ParseError{Limit: "headers"}
		}
		switch part.Body.Kind {
		case mimeparse.BodyMultipart:
			for _, child := range part.Body.SubParts {
				stack = append(stack, entry{top.owner, child, top.depth + 1})
			}
		case mimeparse.BodyMessage:
			stack = append(stack, entry{part.Body.Message, 0, top.depth + 1})
		}
	}
	return nil
}

func parsedBodyText(message *mimeparse.Message) string {
	var text strings.Builder
	for index := range message.TextBody {
		body, ok := message.BodyText(index)
		if !ok || strings.TrimSpace(body) == "" {
			continue
		}
		if text.Len() > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(body)
	}
	return text.String()
}

func attachmentInfo(message *mimeparse.Message, raw []byte, partID uint32) (AttachmentInfo, bool) {
	part := message.Part(partID)
	if part == nil {
		return AttachmentInfo{}, false
	}
	var declaredType string
	if contentType := part.ContentType(); contentType != nil {
		declaredType = contentType.CType
		if contentType.CSubtype != nil {
			declaredType += "/" + *contentType.CSubtype
		}
		declaredType = parseASCIILower(declaredType)
	} else {
		switch part.Body.Kind {
		case mimeparse.BodyMessage:
			declaredType = "message/rfc822"
		case mimeparse.BodyText:
			declaredType = "text/plain"
		case mimeparse.BodyHTML:
			declaredType = "text/html"
		default:
			declaredType = "application/octet-stream"
		}
	}
	contents := partContents(part, raw)
	info := AttachmentInfo{PartID: partID, DeclaredType: declaredType, Size: uint64(len(contents))}
	if kind := part.Body.Kind; kind == mimeparse.BodyBinary || kind == mimeparse.BodyInlineBinary {
		if sniffed, ok := SniffImage(contents); ok {
			info.SniffedType = &sniffed
		}
	}
	if id, ok := part.ContentID(); ok {
		id = strings.TrimRight(strings.TrimLeft(strings.TrimSpace(id), "<"), ">")
		if id != "" {
			info.ContentID = &id
		}
	}
	// Only a part the body can show through `cid:` is inline: an allowed image with a Content-ID that is not marked
	// as an attachment. Any other part, `Content-Disposition: inline` too, goes to the attachment list (RFC 2183
	// makes inline a display hint), else nothing would show it (#209).
	if info.ContentID != nil && info.SniffedType != nil {
		disposition := part.ContentDisposition()
		info.Inline = disposition == nil || disposition.IsInline()
	}
	if name, ok := part.AttachmentName(); ok {
		if name = strings.TrimSpace(name); name != "" {
			info.Filename = &name
		}
	}
	return info, true
}

// partContents is the decoded part bytes. A nested message that was not transfer-encoded carries the whole outer
// message as its raw input, so its bytes are sliced from the raw input by offset instead.
func partContents(part *mimeparse.Part, raw []byte) []byte {
	if part.Body.Kind == mimeparse.BodyMessage && part.Encoding == mimeparse.EncodingNone {
		start := int(part.OffsetBody)
		end := min(int(part.OffsetEnd), len(raw))
		if start > end {
			return nil
		}
		return raw[start:end]
	}
	return part.Contents()
}

func headerIDs(message *mimeparse.Message, id uint8) []string {
	value := message.Header(mimeparse.HeaderName{ID: id})
	if value == nil {
		return nil
	}
	switch value.Kind {
	case mimeparse.ValueText:
		return []string{value.Text}
	case mimeparse.ValueTextList:
		return append([]string(nil), value.TextList...)
	}
	return nil
}

// capReferences keeps the thread root (first ID) and the newest max-1 IDs.
func capReferences(references []string, max int) []string {
	if len(references) <= max {
		return references
	}
	if max == 0 {
		return nil
	}
	dropUntil := len(references) - (max - 1)
	return append(references[:1:1], references[dropUntil:]...)
}

func headerMailboxes(message *mimeparse.Message, id uint8) []Mailbox {
	value := message.Header(mimeparse.HeaderName{ID: id})
	if value == nil || value.Kind != mimeparse.ValueAddress {
		return nil
	}
	var list []Mailbox
	for _, addr := range value.Address.Iter() {
		if addr.Address == nil {
			continue
		}
		address := strings.TrimSpace(*addr.Address)
		if address == "" {
			continue
		}
		mailbox := Mailbox{Address: parseToLowercase(address)}
		if addr.Name != nil {
			if name := collapseWhitespace(*addr.Name); name != "" {
				mailbox.Name = &name
			}
		}
		list = append(list, mailbox)
	}
	return list
}

func parseASCIILower(s string) string {
	b := []byte(s)
	for i, ch := range b {
		if ch >= 'A' && ch <= 'Z' {
			b[i] = ch + 32
		}
	}
	return string(b)
}

// parseToLowercase is Unicode lower-casing: Go's strings.ToLower, plus the two rules that Go does
// not apply: U+0130 becomes "i̇", and a capital sigma at the end of a word becomes a final sigma.
func parseToLowercase(s string) string {
	if !strings.ContainsAny(s, "İΣ") {
		return strings.ToLower(s)
	}
	var out strings.Builder
	for i, r := range s {
		switch r {
		case 'İ':
			out.WriteString("i̇")
		case 'Σ':
			if casedBefore(s[:i]) && !casedAfter(s[i+len("Σ"):]) {
				out.WriteRune('ς')
			} else {
				out.WriteRune('σ')
			}
		default:
			out.WriteRune(unicode.ToLower(r))
		}
	}
	return out.String()
}

// casedBefore and casedAfter: skipping case-ignorable characters, is the next one cased (Unicode Final_Sigma)?
func casedBefore(s string) bool {
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		if !isCaseIgnorable(r) {
			return isCased(r)
		}
		s = s[:len(s)-size]
	}
	return false
}

func casedAfter(s string) bool {
	for _, r := range s {
		if !isCaseIgnorable(r) {
			return isCased(r)
		}
	}
	return false
}

func isCased(r rune) bool {
	return unicode.In(r, unicode.Lu, unicode.Ll, unicode.Lt, unicode.Other_Lowercase, unicode.Other_Uppercase)
}

func isCaseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', '·', '·', '՟', '״', '‘', '’', '․', '‧',
		'︓', '﹒', '﹕', '＇', '．', '：':
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}
