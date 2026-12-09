package mail

// The HTML tests of message composing.

import (
	"strings"
	"testing"
)

func TestOutgoingHTMLKeepsCidImagesOnlySafeMarkup(t *testing.T) {
	clean := CleanOutgoingHTML("<p onclick=\"x()\" style=\"color:red\">Hi</p><img src=\"cid:logo@orbit\">" +
		"<script>alert(1)</script><a href=\"javascript:x()\">bad</a><img src=\"https://a.test/i.png\">")
	if !strings.Contains(clean, "src=\"cid:logo@orbit\"") || !strings.Contains(clean, "https://a.test/i.png") {
		t.Error(clean)
	}
	for _, needle := range []string{"onclick", "style=", "script", "javascript"} {
		if strings.Contains(clean, needle) {
			t.Errorf("%q survived in %s", needle, clean)
		}
	}
}

func TestHTMLToTextBasic(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"<p>Hi <b>there</b></p><ul><li>a</li></ul>", "Hi there\n\n- a"},
		{"a<br>b &amp; c&nbsp;&lt;d&gt;", "a\nb & c <d>"},
		{"<style>x{}</style>Hi", "Hi"},
	} {
		if got := HTMLToText(c.in); got != c.want {
			t.Errorf("HTMLToText(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
