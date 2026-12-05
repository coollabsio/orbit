package mail

// Golden corpus of BuildMessage against golden files made by mail-builder 1.0.0 (Orbit 0.5.1).
//
// The inputs come from testdata/compose_build/gen_cases.go; do not regenerate the goldens from Go output.
//
// The boundaries are random on both sides: each distinct boundary="…" value is replaced by
// BOUNDARY1, BOUNDARY2, … in the order of first appearance. Go gets boundaries of the length of
// mail-builder's (50 bytes), so the Content-Type headers fold the same way.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

type goldenAddr struct {
	Name    *string `json:"name"`
	Address string  `json:"address"`
}

func (a goldenAddr) composed() ComposedAddress {
	c := ComposedAddress{Address: a.Address}
	if a.Name != nil {
		c.Name = *a.Name
	}
	return c
}

type goldenCase struct {
	Name     string `json:"name"`
	Composed struct {
		MessageID  string       `json:"message_id"`
		Date       int64        `json:"date"`
		From       goldenAddr   `json:"from"`
		To         []goldenAddr `json:"to"`
		Cc         []goldenAddr `json:"cc"`
		ReplyTo    *goldenAddr  `json:"reply_to"`
		Subject    string       `json:"subject"`
		InReplyTo  *string      `json:"in_reply_to"`
		References []string     `json:"references"`
		HTML       string       `json:"html"`
		Text       string       `json:"text"`
		Files      []struct {
			Filename    string `json:"filename"`
			ContentType string `json:"content_type"`
			BytesB64    string `json:"bytes_b64"`
			Kind        string `json:"kind"`
			ContentID   string `json:"content_id"`
		} `json:"files"`
		ExtraHeaders [][2]string `json:"extra_headers"`
	} `json:"composed"`
}

func (g goldenCase) composed(t *testing.T) *Composed {
	in := g.Composed
	c := &Composed{
		MessageID: in.MessageID, Date: in.Date, From: in.From.composed(), Subject: in.Subject,
		InReplyTo: in.InReplyTo, References: in.References, HTML: in.HTML, Text: in.Text,
		ExtraHeaders: in.ExtraHeaders,
	}
	for _, a := range in.To {
		c.To = append(c.To, a.composed())
	}
	for _, a := range in.Cc {
		c.Cc = append(c.Cc, a.composed())
	}
	if in.ReplyTo != nil {
		r := in.ReplyTo.composed()
		c.ReplyTo = &r
	}
	for _, f := range in.Files {
		data, err := base64.StdEncoding.DecodeString(f.BytesB64)
		if err != nil {
			t.Fatal(err)
		}
		kind := map[string]ComposedFileKind{"attachment": ComposedAttachment, "inline": ComposedInline, "message": ComposedMessage}[f.Kind]
		c.Files = append(c.Files, ComposedFile{Filename: f.Filename, ContentType: f.ContentType, Bytes: data, Kind: kind, ContentID: f.ContentID})
	}
	return c
}

var boundaryParam = regexp.MustCompile(`boundary="([^"]*)"`)

// normalizeBoundaries replaces each distinct boundary with BOUNDARYn, numbered by first appearance.
func normalizeBoundaries(raw []byte) []byte {
	var seen [][]byte
	for _, m := range boundaryParam.FindAllSubmatch(raw, -1) {
		if !containsBytes(seen, m[1]) {
			seen = append(seen, m[1])
		}
	}
	out := raw
	for i, b := range seen {
		out = bytes.ReplaceAll(out, b, fmt.Appendf(nil, "BOUNDARY%d", i+1))
	}
	return out
}

func containsBytes(list [][]byte, b []byte) bool {
	for _, x := range list {
		if bytes.Equal(x, b) {
			return true
		}
	}
	return false
}

// testBoundaries returns a boundary source with mail-builder's shape and length.
func testBoundaries() func() string {
	n := uint64(0)
	return func() string {
		n++
		return fmt.Sprintf("%016x_%016x_%016x", 0x18e0000000000000|n, n*0x9e3779b97f4a7c15|1<<63, uint64(0xa5a5a5a5a5a5a5a5))
	}
}

func TestBuildMessageGolden(t *testing.T) {
	var cases []goldenCase
	var golden []struct {
		Name       string `json:"name"`
		Message    *string
		MessageB64 *string `json:"message_b64"`
		Error      *string
	}
	for path, v := range map[string]any{"cases.json": &cases, "cases.golden.json": &golden} {
		data, err := os.ReadFile("testdata/compose_build/" + path)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, v); err != nil {
			t.Fatal(err)
		}
	}
	if len(cases) != len(golden) {
		t.Fatalf("%d cases, %d goldens: regenerate", len(cases), len(golden))
	}

	different := 0
	for i, tc := range cases {
		want := golden[i]
		if want.Name != tc.Name {
			t.Fatalf("case %d: golden %q for input %q: regenerate", i, want.Name, tc.Name)
		}
		raw, err := buildMessage(tc.composed(t), testBoundaries())
		var got, expected string
		switch {
		case err != nil:
			got = "error: " + err.Error()
		default:
			got = string(normalizeBoundaries(raw))
		}
		switch {
		case want.Error != nil:
			expected = "error: " + *want.Error
		case want.MessageB64 != nil:
			b, _ := base64.StdEncoding.DecodeString(*want.MessageB64)
			expected = string(b)
		default:
			expected = *want.Message
		}
		// The public BuildMessage, with random boundaries, gives the same normalized bytes.
		if public, err := BuildMessage(tc.composed(t)); err == nil && got != string(normalizeBoundaries(public)) {
			t.Errorf("%s: BuildMessage differs from buildMessage with test boundaries", tc.Name)
		}
		if hasBareCR(expected) {
			// mail-builder 1.0.0 writes a bare CR of a text body as it is; Go encodes it (see bareCR).
			if hasBareCR(got) {
				t.Errorf("%s: bare CR in the message: %q", tc.Name, got)
			}
			continue
		}
		if strings.Contains(expected, "\x00") {
			// mail-builder 1.0.0 writes a NUL as it is; Go encodes it (see writeEncodedBody).
			if strings.Contains(got, "\x00") {
				t.Errorf("%s: NUL in the message: %q", tc.Name, got)
			}
			continue
		}
		if got != expected {
			different++
			at := 0
			for at < len(got) && at < len(expected) && got[at] == expected[at] {
				at++
			}
			lo := max(at-120, 0)
			t.Errorf("%s: differs at byte %d\n got: %q\nwant: %q", tc.Name, at,
				got[lo:min(at+120, len(got))], expected[lo:min(at+120, len(expected))])
		}
	}
	t.Logf("%d cases, %d identical, %d different", len(cases), len(cases)-different, different)
}

func hasBareCR(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\r' && (i+1 == len(s) || s[i+1] != '\n') {
			return true
		}
	}
	return false
}
