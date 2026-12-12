package drive

import "testing"

func TestNormalizeMediaType(t *testing.T) {
	for value, want := range map[string]string{
		"text/plain":                 "text/plain",
		" Text/HTML; charset=utf-8 ": "text/html",
		"application/vnd.ms-excel":   "application/vnd.ms-excel",
		"image/svg+xml":              "image/svg+xml",
		"":                           octetStream,
		"text":                       octetStream,
		"text/":                      octetStream,
		"/plain":                     octetStream,
		"text/pl ain":                octetStream,
		"text/plain/extra":           octetStream,
		"tëxt/plain":                 octetStream,
	} {
		if got := NormalizeMediaType(value); got != want {
			t.Errorf("NormalizeMediaType(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestMediaType(t *testing.T) {
	declared := "application/pdf"
	if got := MediaType(octetStream, &declared); got != declared {
		t.Errorf("got %q", got)
	}
	if got := MediaType("image/png", &declared); got != "image/png" {
		t.Errorf("got %q", got)
	}
	if got := MediaType(octetStream, nil); got != octetStream {
		t.Errorf("got %q", got)
	}
}
