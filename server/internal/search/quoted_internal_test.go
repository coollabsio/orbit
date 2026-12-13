package search

import (
	"context"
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

// A word inside a filter value is not offered as a filter of its own; the same word alone is.
func TestSuggestionsSkipWordsInsideFilterValues(t *testing.T) {
	ctx := context.Background()
	for _, input := range []string{`subject:"yesterday"`, `subject:"last week" deploy`, "subject:yesterday", `from:"my tasks"`} {
		if got := suggest(ctx, asker{tasks: true}, input); len(got) != 0 {
			t.Fatalf("%s → %v", input, got)
		}
	}
	got := suggest(ctx, asker{}, `subject:"report" yesterday`)
	if len(got) != 1 || got[0].Label != "Yesterday" || got[0].Replace.Start != 17 || got[0].Replace.End != 26 {
		t.Fatalf("standalone yesterday → %v", got)
	}
}
