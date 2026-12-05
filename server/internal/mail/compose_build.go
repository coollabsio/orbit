package mail

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/mailbuild"
)

// maxReferences is the most IDs a References header keeps.
const maxReferences = 20

// ComposedAddress is a mailbox of a message to send. An empty Name writes the bare address.
type ComposedAddress struct {
	Name    string
	Address string
}

// ComposedFileKind says how a file goes into the message.
type ComposedFileKind int

const (
	// ComposedAttachment is a file attachment.
	ComposedAttachment ComposedFileKind = iota
	// ComposedInline is shown inside the HTML body through cid:{ContentID}.
	ComposedInline
	// ComposedMessage is a whole message sent as message/rfc822.
	ComposedMessage
)

// ComposedFile is a file of a message to send. ContentID is used only by ComposedInline.
type ComposedFile struct {
	Filename    string
	ContentType string
	Bytes       []byte
	Kind        ComposedFileKind
	ContentID   string
}

// Composed is a message to send. There is no Bcc field: blind recipients only go into the SMTP
// envelope.
type Composed struct {
	// MessageID is with angle brackets.
	MessageID string
	// Date is in Unix seconds.
	Date    int64
	From    ComposedAddress
	To      []ComposedAddress
	Cc      []ComposedAddress
	ReplyTo *ComposedAddress
	Subject string
	// InReplyTo is with angle brackets.
	InReplyTo *string
	// References are with angle brackets.
	References   []string
	HTML         string
	Text         string
	Files        []ComposedFile
	ExtraHeaders [][2]string
}

// ComposeError is the error of BuildMessage. Field names the header that holds a line break or a
// control character; an empty Field is the "could not be written" error, which BuildMessage never
// returns (it writes to memory) but which keeps the error texts of Orbit 0.5.1.
type ComposeError struct {
	Field string
}

func (e *ComposeError) Error() string {
	if e.Field == "" {
		return "the message could not be written"
	}
	return "the " + e.Field + " header holds a line break or a control character"
}

// reservedHeaders are the headers the builder or the signer owns: an extra header may not set them.
var reservedHeaders = []string{
	"Bcc", "From", "To", "Cc", "Subject", "Date", "Message-ID", "In-Reply-To", "References",
	"Reply-To", "MIME-Version", "Content-Type", "Content-Transfer-Encoding", "DKIM-Signature",
	"Sender", "Return-Path",
}

func invalid(field string) error { return &ComposeError{Field: field} }

// clean refuses a value with a control character (Unicode Cc, as char::is_control of Orbit 0.5.1).
func clean(value, field string) error {
	for _, r := range value {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return invalid(field)
		}
	}
	return nil
}

func address(value ComposedAddress, field string) (mailbuild.Address, error) {
	if err := clean(value.Address, field); err != nil {
		return mailbuild.Address{}, err
	}
	if err := clean(value.Name, field); err != nil {
		return mailbuild.Address{}, err
	}
	local, domain, ok := strings.Cut(value.Address, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") ||
		strings.ContainsAny(value.Address, "<>, ") {
		return mailbuild.Address{}, invalid(field)
	}
	return mailbuild.Address{Name: value.Name, Email: value.Address}, nil
}

func addressList(values []ComposedAddress, field string) (mailbuild.AddressList, error) {
	list := make(mailbuild.AddressList, 0, len(values))
	for _, v := range values {
		a, err := address(v, field)
		if err != nil {
			return nil, err
		}
		list = append(list, a)
	}
	return list, nil
}

// bareID strips the angle brackets: the builder adds its own.
func bareID(value, field string) (string, error) {
	if err := clean(value, field); err != nil {
		return "", err
	}
	id := strings.TrimRight(strings.TrimLeft(strings.TrimSpace(value), "<"), ">")
	if id == "" || strings.ContainsAny(id, "<> ") {
		return "", invalid(field)
	}
	return id, nil
}

func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// fitsSMTPData reports whether b can be written unencoded as SMTP message data: no NUL and no line over 998 octets
// (RFC 5322 section 2.1.1, RFC 5321 section 4.5.3.1.6).
func fitsSMTPData(b []byte) bool {
	line := 0
	for _, c := range b {
		if c == 0 {
			return false
		}
		if c == '\n' {
			line = 0
		} else if line++; line > 998 {
			return false
		}
	}
	return true
}

func filePart(file ComposedFile) (mailbuild.MimePart, error) {
	if err := clean(file.Filename, "filename"); err != nil {
		return mailbuild.MimePart{}, err
	}
	if err := clean(file.ContentType, "content type"); err != nil {
		return mailbuild.MimePart{}, err
	}
	bytes := file.Bytes
	if file.Kind == ComposedMessage {
		// A message/rfc822 part is written as it is, so its line ends must already be CRLF.
		bytes = mailbuild.CRLFLines(bytes)
	}
	part := mailbuild.NewBinary(file.ContentType, bytes)
	switch file.Kind {
	case ComposedInline:
		id, err := bareID(file.ContentID, "content id")
		if err != nil {
			return mailbuild.MimePart{}, err
		}
		return part.Inline().Cid(id), nil
	case ComposedMessage:
		if !fitsSMTPData(bytes) {
			// A line over 998 octets or a NUL cannot go through SMTP as it is (Gmail answers 552 5.6.0): base64
			// carries the bytes, which a mail client reads the same way.
			return part.Attachment(file.Filename), nil
		}
		// RFC 2046 section 5.2.1: message/rfc822 may only use 7bit, 8bit or binary.
		encoding := "8bit"
		if isASCII(bytes) {
			encoding = "7bit"
		}
		part = part.TransferEncoding(encoding)
	}
	return part.Attachment(file.Filename), nil
}

// BuildMessage builds the RFC 5322 message with CRLF line endings: multipart/alternative text and
// HTML, wrapped in multipart/related when there are inline files and in multipart/mixed when
// there are attachments. Without To and Cc (only Bcc recipients) the To header is the empty group
// "undisclosed-recipients:;". The output is byte for byte the one of Orbit 0.5.1, except for
// the random multipart boundaries.
func BuildMessage(c *Composed) ([]byte, error) {
	return buildMessage(c, nil)
}

// buildMessage is BuildMessage with the boundary source of the tests (nil for random boundaries).
func buildMessage(c *Composed, boundary func() string) ([]byte, error) {
	if err := clean(c.Subject, "subject"); err != nil {
		return nil, err
	}
	messageID, err := bareID(c.MessageID, "message id")
	if err != nil {
		return nil, err
	}
	from, err := address(c.From, "from")
	if err != nil {
		return nil, err
	}
	headers := []mailbuild.Field{
		{Name: "Message-ID", Value: mailbuild.MessageID{messageID}},
		{Name: "Date", Value: mailbuild.Date(c.Date)},
		{Name: "From", Value: from},
		{Name: "Subject", Value: mailbuild.Text(c.Subject)},
	}
	if len(c.To) > 0 {
		to, err := addressList(c.To, "to")
		if err != nil {
			return nil, err
		}
		headers = append(headers, mailbuild.Field{Name: "To", Value: to})
	} else if len(c.Cc) == 0 {
		// Only blind recipients (RFC 5322 section 3.6.3): an empty group names nobody.
		headers = append(headers, mailbuild.Field{Name: "To", Value: mailbuild.Raw("undisclosed-recipients:;")})
	}
	if len(c.Cc) > 0 {
		cc, err := addressList(c.Cc, "cc")
		if err != nil {
			return nil, err
		}
		headers = append(headers, mailbuild.Field{Name: "Cc", Value: cc})
	}
	if c.ReplyTo != nil {
		replyTo, err := address(*c.ReplyTo, "reply-to")
		if err != nil {
			return nil, err
		}
		headers = append(headers, mailbuild.Field{Name: "Reply-To", Value: replyTo})
	}
	if c.InReplyTo != nil {
		parent, err := bareID(*c.InReplyTo, "in-reply-to")
		if err != nil {
			return nil, err
		}
		headers = append(headers, mailbuild.Field{Name: "In-Reply-To", Value: mailbuild.MessageID{parent}})
	}
	if len(c.References) > 0 {
		ids := make(mailbuild.MessageID, 0, len(c.References))
		for _, ref := range c.References {
			id, err := bareID(ref, "references")
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		headers = append(headers, mailbuild.Field{Name: "References", Value: ids})
	}
	for _, h := range c.ExtraHeaders {
		name, value := h[0], h[1]
		if !validHeaderName(name) {
			return nil, invalid("extra_headers")
		}
		for _, reserved := range reservedHeaders {
			if strings.EqualFold(reserved, name) {
				return nil, invalid("extra_headers")
			}
		}
		if err := clean(value, "extra_headers"); err != nil {
			return nil, err
		}
		headers = append(headers, mailbuild.Field{Name: name, Value: mailbuild.Raw(value)})
	}

	var related, mixed []mailbuild.MimePart
	for _, file := range c.Files {
		part, err := filePart(file)
		if err != nil {
			return nil, err
		}
		if file.Kind == ComposedInline {
			related = append(related, part)
		} else {
			mixed = append(mixed, part)
		}
	}

	html := mailbuild.NewText("text/html", c.HTML)
	if len(related) > 0 {
		html = mailbuild.NewMultipart("multipart/related", append([]mailbuild.MimePart{html}, related...))
	}
	body := mailbuild.NewMultipart("multipart/alternative", []mailbuild.MimePart{mailbuild.NewText("text/plain", c.Text), html})
	if len(mixed) > 0 {
		body = mailbuild.NewMultipart("multipart/mixed", append([]mailbuild.MimePart{body}, mixed...))
	}
	return mailbuild.WriteMessage(headers, body, boundary), nil
}

// validHeaderName is a non-empty run of printable ASCII without ':'.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x21 || name[i] > 0x7e || name[i] == ':' {
			return false
		}
	}
	return true
}

// NewMessageID is a fresh Message-ID with angle brackets: 128 random bits in lowercase hex.
func NewMessageID(domain string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (it panics when the OS has no entropy)
	return "<" + hex.EncodeToString(b[:]) + "@" + domain + ">"
}

// TrimReferences is the References of a reply: the parent's references and then the parent, at
// most 20 IDs. Over the limit it keeps the first ID and the last 19.
func TrimReferences(parentRefs []string, parentID string) []string {
	all := append([]string(nil), parentRefs...)
	if len(all) == 0 || all[len(all)-1] != parentID {
		all = append(all, parentID)
	}
	if len(all) > maxReferences {
		all = append(all[:1], all[len(all)-(maxReferences-1):]...)
	}
	return all
}
