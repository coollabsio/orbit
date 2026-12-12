package search

import (
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
)

// A suggested filter must parse back to its value alone; a value with a quote cannot, so it is not offered.
func TestQuotedFilterValuesRoundTrip(t *testing.T) {
	for _, value := range []string{"#general", "#release notes", "ENG"} {
		token, ok := quoted(value)
		if !ok {
			t.Fatalf("quoted(%q) refused", value)
		}
		parsed := searchtext.Parse("in:"+token+" deploy", []string{"in"})
		if got, _ := parsed.Filter("in"); got != value || len(parsed.Terms) != 1 {
			t.Fatalf("in:%s deploy → filter %q, %d terms", token, got, len(parsed.Terms))
		}
	}
	if _, ok := quoted(`#a"b`); ok {
		t.Fatal(`quoted("#a\"b") offered a filter the parser cannot read`)
	}
}
