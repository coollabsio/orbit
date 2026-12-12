package mail

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Behaviors that the golden corpus does not show: the error
// value callers compare against, limits other than the defaults, and the order of capped references.

func partsBomb(parts int) []byte {
	var raw strings.Builder
	raw.WriteString("From: a@sender.example\r\nTo: b@orbit.example\r\nSubject: bomb\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n")
	for i := 0; i < parts; i++ {
		fmt.Fprintf(&raw, "--b\r\nContent-Type: text/plain\r\n\r\npart %d\r\n", i)
	}
	raw.WriteString("--b--\r\n")
	return []byte(raw.String())
}

func TestParseErrors(t *testing.T) {
	if _, err := Parse(partsBomb(600), DefaultParseLimits()); !errors.Is(err, ParseError{Limit: "parts"}) {
		t.Errorf("parts bomb: %v", err)
	}
	limits := DefaultParseLimits()
	limits.MaxParts = 5
	if _, err := Parse(partsBomb(10), limits); err == nil || err.Error() != "the message is over the parts limit" {
		t.Errorf("parts limit 5: %v", err)
	}
	if m, err := Parse(partsBomb(3), limits); err != nil || !strings.Contains(m.BodyText, "part 0") {
		t.Errorf("3 parts under limit 5: %v", err)
	}
	if _, err := Parse(nil, DefaultParseLimits()); !errors.Is(err, ErrMalformed) || err.Error() != "the message could not be parsed" {
		t.Errorf("empty input: %v", err)
	}
}

func TestReferencesKeepRootAndNearest(t *testing.T) {
	var raw strings.Builder
	raw.WriteString("From: a@sender.example\r\nSubject: Re: long thread\r\nReferences:")
	for i := 0; i < 1000; i++ {
		fmt.Fprintf(&raw, " <id-%d@sender.example>\r\n", i)
	}
	raw.WriteString("\r\nbody\r\n")
	m, err := Parse([]byte(raw.String()), DefaultParseLimits())
	if err != nil {
		t.Fatal(err)
	}
	if len(m.References) != 100 || m.References[0] != "id-0@sender.example" ||
		m.References[1] != "id-901@sender.example" || m.References[99] != "id-999@sender.example" {
		t.Errorf("references: %d, %v ... %v", len(m.References), m.References[:2], m.References[len(m.References)-1])
	}
}

// #209: only a part the body can show through cid: (an allowed image with a Content-ID) is inline; every other part
// is listed as an attachment, `Content-Disposition: inline` too.
func TestOnlyCidImagesAreInline(t *testing.T) {
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGNgYGBgAAAABQABpfZFQAAAAABJRU5ErkJggg=="
	part := func(headers, body string) string {
		return "--b\r\n" + headers + "Content-Transfer-Encoding: base64\r\n\r\n" + body + "\r\n"
	}
	raw := "From: a@sender.example\r\nTo: b@orbit.example\r\nSubject: inline\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<p>Report <img src=\"cid:logo@x\"></p>\r\n" +
		part("Content-Type: application/pdf; name=\"report.pdf\"\r\nContent-Disposition: inline; filename=\"report.pdf\"\r\n", "JVBERi0xLjQKJSVFT0YK") +
		part("Content-Type: application/pdf\r\nContent-ID: <pdf@x>\r\nContent-Disposition: inline; filename=\"apple.pdf\"\r\n", "JVBERi0xLjQKJSVFT0YK") +
		part("Content-Type: image/png\r\nContent-Disposition: inline; filename=\"nocid.png\"\r\n", png) +
		part("Content-Type: image/png\r\nContent-ID: <photo@x>\r\nContent-Disposition: attachment; filename=\"photo.png\"\r\n", png) +
		part("Content-Type: image/png\r\nContent-ID: <logo@x>\r\nContent-Disposition: inline\r\n", png) +
		part("Content-Type: image/png\r\nContent-ID: <bare@x>\r\n", png) +
		"--b--\r\n"
	m, err := Parse([]byte(raw), DefaultParseLimits())
	if err != nil {
		t.Fatal(err)
	}
	var got []bool
	for _, attachment := range m.Attachments {
		got = append(got, attachment.Inline)
	}
	if want := []bool{false, false, false, false, true, true}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("inline flags: got %v, want %v", got, want)
	}
}
