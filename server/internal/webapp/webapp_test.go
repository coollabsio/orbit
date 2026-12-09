package webapp

import "testing"

func TestHTMLEntriesAreNeverCached(t *testing.T) {
	for _, name := range []string{"index.html", "pdf-embed.html", "orbit-build.json", "manifest.webmanifest"} {
		if got := cacheControl(name, false); got != "no-store" {
			t.Errorf("%s: %s", name, got)
		}
	}
	if got := cacheControl("assets/app-1a2b.js", true); got != "public, max-age=31536000, immutable" {
		t.Error(got)
	}
	if got := cacheControl("logo.svg", false); got != "public, max-age=3600" {
		t.Error(got)
	}
}
