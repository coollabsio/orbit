package mailbuild

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"time"
)

// Field is one header: a name and its value.
type Field struct {
	Name  string
	Value Header
}

type bodyKind int

const (
	bodyText bodyKind = iota
	bodyBinary
	bodyMultipart
)

// MimePart is one part of the MIME tree: a text, binary or multipart body and its headers.
type MimePart struct {
	headers []Field
	kind    bodyKind
	body    []byte
	parts   []MimePart
}

// NewText is a text part; it gets "charset=utf-8".
func NewText(contentType, text string) MimePart {
	ct := ContentType{Type: contentType, Attributes: [][2]string{{"charset", "utf-8"}}}
	return MimePart{headers: []Field{{"Content-Type", ct}}, kind: bodyText, body: []byte(text)}
}

// NewBinary is a part with raw bytes; contentType is written as given.
func NewBinary(contentType string, body []byte) MimePart {
	return MimePart{headers: []Field{{"Content-Type", ContentType{Type: contentType}}}, kind: bodyBinary, body: body}
}

// NewMultipart is a multipart part; the writer adds a fresh boundary.
func NewMultipart(contentType string, parts []MimePart) MimePart {
	return MimePart{headers: []Field{{"Content-Type", ContentType{Type: contentType}}}, kind: bodyMultipart, parts: parts}
}

func (p MimePart) with(name string, value Header) MimePart {
	p.headers = append(p.headers[:len(p.headers):len(p.headers)], Field{name, value})
	return p
}

// Attachment adds "Content-Disposition: attachment" with the file name.
func (p MimePart) Attachment(filename string) MimePart {
	return p.with("Content-Disposition", ContentType{Type: "attachment", Attributes: [][2]string{{"filename", filename}}})
}

// Inline adds "Content-Disposition: inline".
func (p MimePart) Inline() MimePart {
	return p.with("Content-Disposition", ContentType{Type: "inline"})
}

// Cid adds the Content-ID header; id is without angle brackets.
func (p MimePart) Cid(id string) MimePart { return p.with("Content-ID", MessageID{id}) }

// TransferEncoding sets Content-Transfer-Encoding and writes the body as is, without encoding.
func (p MimePart) TransferEncoding(value string) MimePart {
	return p.with("Content-Transfer-Encoding", Raw(value))
}

// WriteMessage writes the headers, "MIME-Version: 1.0" and the body with CRLF line endings.
// headers must hold Message-ID and Date and no MIME-Version. boundary makes each multipart
// boundary; nil uses MakeBoundary.
func WriteMessage(headers []Field, body MimePart, boundary func() string) []byte {
	if boundary == nil {
		boundary = MakeBoundary
	}
	w := &writer{}
	for _, h := range headers {
		w.str(h.Name + ": ")
		h.Value.writeHeader(w, len(h.Name)+2)
	}
	w.str("MIME-Version: 1.0\r\n")
	writePart(w, body, boundary)
	return w.b
}

func writePart(w *writer, p MimePart, boundary func() string) {
	if p.kind != bodyMultipart {
		writeLeafPart(w, p)
		return
	}
	b := boundary()
	for _, h := range p.headers {
		w.str(h.Name + ": ")
		if ct, ok := h.Value.(ContentType); ok && strings.EqualFold(h.Name, "Content-Type") {
			ct.Attributes = append(ct.Attributes[:len(ct.Attributes):len(ct.Attributes)], [2]string{"boundary", b})
			ct.writeHeader(w, 14)
		} else {
			h.Value.writeHeader(w, len(h.Name)+2)
		}
	}
	w.str("\r\n")
	for _, child := range p.parts {
		w.str("\r\n--" + b + "\r\n")
		writePart(w, child, boundary)
	}
	w.str("\r\n--" + b + "--\r\n")
}

func writeLeafPart(w *writer, p MimePart) {
	isText := p.kind == bodyText
	isAttachment := false
	isRaw := len(p.headers) == 0
	for _, h := range p.headers {
		w.str(h.Name + ": ")
		ct, isCT := h.Value.(ContentType)
		switch {
		case !isText && h.Name == "Content-Type":
			isText = isCT && strings.HasPrefix(ct.Type, "text/")
		case !isAttachment && h.Name == "Content-Disposition":
			isAttachment = isCT && ct.Type == "attachment"
		case !isRaw && h.Name == "Content-Transfer-Encoding":
			isRaw = true
		}
		h.Value.writeHeader(w, len(h.Name)+2)
	}
	switch {
	case isRaw:
		if len(p.headers) > 0 {
			w.str("\r\n")
		}
		w.bytes(p.body)
	case isText:
		writeEncodedBody(w, p.body, !isAttachment)
	default:
		w.str("Content-Transfer-Encoding: base64\r\n\r\n")
		writeBase64Wrapped(w, p.body)
	}
}

// processSeed is the per-process field of every boundary, as mail-builder's thread seed.
var processSeed = rand.Uint64() | 1

// MakeBoundary returns a unique boundary in mail-builder's shape: the time in nanoseconds, a
// random number and a per-process number, in lowercase hex and joined by "_".
func MakeBoundary() string {
	return strconv.FormatUint(uint64(time.Now().UnixNano()), 16) + "_" +
		strconv.FormatUint(rand.Uint64(), 16) + "_" + strconv.FormatUint(processSeed, 16)
}
