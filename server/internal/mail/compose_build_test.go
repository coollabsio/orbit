package mail

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func composeBase() *Composed {
	return &Composed{
		MessageID: "<m1@orbit.test>",
		Date:      1_794_000_000,
		From:      ComposedAddress{Name: "Ann", Address: "ann@orbit.test"},
		To:        []ComposedAddress{{Address: "bob@example.com"}},
		Subject:   "Hello",
		HTML:      "<p>Hi <b>there</b></p>",
		Text:      "Hi there",
	}
}

func TestTrimReferencesKeepsFirstAndLast19(t *testing.T) {
	var refs []string
	for i := 0; i < 40; i++ {
		refs = append(refs, fmt.Sprintf("<r%d@x>", i))
	}
	out := TrimReferences(refs, "<parent@x>")
	if len(out) != 20 || out[0] != "<r0@x>" || out[1] != "<r22@x>" || out[19] != "<parent@x>" {
		t.Fatalf("got %v", out)
	}
	if got := TrimReferences([]string{"<a@x>"}, "<p@x>"); !slices.Equal(got, []string{"<a@x>", "<p@x>"}) {
		t.Fatalf("got %v", got)
	}
	// The parent is not repeated when it already ends the list, and the input is not changed.
	in := []string{"<a@x>", "<p@x>"}
	if got := TrimReferences(in, "<p@x>"); !slices.Equal(got, in) {
		t.Fatalf("got %v", got)
	}
	if got := TrimReferences(nil, "<p@x>"); !slices.Equal(got, []string{"<p@x>"}) {
		t.Fatalf("got %v", got)
	}
	if refs[1] != "<r1@x>" {
		t.Fatal("TrimReferences changed its input")
	}
}

func TestNewMessageIDShape(t *testing.T) {
	id := NewMessageID("orbit.test")
	if !regexp.MustCompile(`^<[0-9a-f]{32}@orbit\.test>$`).MatchString(id) {
		t.Fatalf("got %q", id)
	}
	if id == NewMessageID("orbit.test") {
		t.Fatal("two calls gave the same ID")
	}
}

func TestBuildMessageErrors(t *testing.T) {
	c := composeBase()
	c.Subject = "a\r\nBcc: x@y"
	_, err := BuildMessage(c)
	var composeErr *ComposeError
	if !errors.As(err, &composeErr) || composeErr.Field != "subject" ||
		err.Error() != "the subject header holds a line break or a control character" {
		t.Fatalf("got %v", err)
	}
	if got := (&ComposeError{}).Error(); got != "the message could not be written" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildMessageBoundaries(t *testing.T) {
	c := composeBase()
	c.Files = []ComposedFile{
		{Filename: "a.pdf", ContentType: "application/pdf", Bytes: []byte{1}, Kind: ComposedAttachment},
		{Filename: "i.png", ContentType: "image/png", Bytes: []byte{2}, Kind: ComposedInline, ContentID: "i1"},
	}
	first, err := BuildMessage(c)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := BuildMessage(c)
	pattern := regexp.MustCompile(`boundary="([0-9a-f]+_[0-9a-f]+_[0-9a-f]+)"`)
	var all []string
	for _, raw := range [][]byte{first, second} {
		if strings.Contains(strings.ReplaceAll(string(raw), "\r\n", ""), "\n") {
			t.Fatal("bare LF in the message")
		}
		for _, m := range pattern.FindAllStringSubmatch(string(raw), -1) {
			all = append(all, m[1])
		}
	}
	slices.Sort(all)
	if len(all) != 6 || len(slices.Compact(all)) != 6 {
		t.Fatalf("want 6 distinct boundaries (mixed, alternative, related in two messages), got %v", all)
	}
}

// Regression: a forwarded original stored with LF-only lines bounced with "552 5.6.0 message data must use CRLF".
func TestBuildMessageForwardedMessageUsesCRLF(t *testing.T) {
	c := composeBase()
	c.Files = []ComposedFile{{
		Filename:    "original.eml",
		ContentType: "message/rfc822",
		Bytes:       []byte("Subject: Old\nFrom: a@example.com\r\n\nline one\rline two\n"),
		Kind:        ComposedMessage,
	}}
	raw, err := BuildMessage(c)
	if err != nil {
		t.Fatal(err)
	}
	assertCRLFOnly(t, raw)
	if !strings.Contains(string(raw), "Subject: Old\r\nFrom: a@example.com\r\n\r\nline one\r\nline two\r\n") {
		t.Fatalf("forwarded message not kept: %q", raw)
	}
}

// A reply quotes the original text with "\n" turned into "<br>", so an original with CRLF lines leaves bare CRs in
// the HTML. Gmail refuses a message with a bare CR (552 5.6.0); the CR is sent quoted-printable encoded instead.
func TestBuildMessageReplyQuoteHasNoBareCR(t *testing.T) {
	c := composeBase()
	c.HTML = "<p>Sure</p>" + QuoteReply("", "Dear Sir,\r\n\r\nI hope this finds you well.", "Zinab", 1_794_000_000)
	c.Text = "Sure\n\n> Dear Sir,\r\n> I hope\rend"
	raw, err := BuildMessage(c)
	if err != nil {
		t.Fatal(err)
	}
	assertCRLFOnly(t, raw)
	if !strings.Contains(string(raw), "Dear Sir,=0D<br>=0D<br>I hope") {
		t.Fatalf("quoted CR not encoded: %q", raw)
	}
}

func assertCRLFOnly(t *testing.T, raw []byte) {
	t.Helper()
	for i, b := range raw {
		if b == '\n' && (i == 0 || raw[i-1] != '\r') {
			t.Fatalf("bare LF at %d: %q", i, raw[max(0, i-20):i+1])
		}
		if b == '\r' && (i+1 == len(raw) || raw[i+1] != '\n') {
			t.Fatalf("bare CR at %d: %q", i, raw[max(0, i-20):min(len(raw), i+2)])
		}
	}
}

// SMTP message data has no NUL and no line over 998 octets (RFC 5322 sections 2.1.1 and 3.5); Gmail refuses it.
func TestBuildMessageHasNoNulAndNoLongLine(t *testing.T) {
	c := composeBase()
	c.HTML = "<p>a\x00b</p>"
	c.Text = "a\x00b"
	c.Files = []ComposedFile{
		{Filename: "long.eml", ContentType: "message/rfc822", Kind: ComposedMessage,
			Bytes: []byte("From: a@b.test\r\n\r\n" + strings.Repeat("x", 3000) + "\r\n")},
		{Filename: "nul.eml", ContentType: "message/rfc822", Kind: ComposedMessage, Bytes: []byte("From: a@b.test\r\n\r\na\x00b\r\n")},
		{Filename: "ok.eml", ContentType: "message/rfc822", Kind: ComposedMessage, Bytes: []byte("From: a@b.test\r\n\r\nhi\r\n")},
	}
	raw, err := BuildMessage(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "\x00") {
		t.Errorf("NUL in the message")
	}
	for _, line := range strings.Split(string(raw), "\r\n") {
		if len(line) > 998 {
			t.Fatalf("a line of %d octets", len(line))
		}
	}
	if got := strings.Count(string(raw), "\r\n\r\nFrom: a@b.test\r\n\r\nhi\r\n"); got != 1 {
		t.Errorf("the short message is attached as it is: %d", got)
	}
}
