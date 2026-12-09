package fts

import (
	"strings"
	"testing"
)

func TestQueryQuotesEveryWordAndPrefixesTheLast(t *testing.T) {
	for input, want := range map[string]string{
		`a b NEAR(x y) title:foo -bar ^c`: `"a" "b" "NEAR(x" "y)" "title:foo" "-bar" "^c"*`,
		"über":                            `"über"*`,
	} {
		if got, ok := Query(input, ""); !ok || got != want {
			t.Errorf("Query(%q) = %q, want %q", input, got, want)
		}
	}
	if got, _ := Query("launch pla", "title"); got != `title : "launch" title : "pla"*` {
		t.Errorf("in a column: %q", got)
	}
	for _, blank := range []string{"", "   ", `* - : " ( ) %`, "🙂"} {
		if _, ok := Query(blank, ""); ok {
			t.Errorf("Query(%q) searches", blank)
		}
	}
}

func TestTSQuerySplitsTermsIntoPhrases(t *testing.T) {
	if got, _ := TSQuery("Foo-Bar laun", ""); got != "foo <-> bar & laun:*" {
		t.Errorf("TSQuery: %q", got)
	}
	if got, _ := TSQuery("foo-bar laun", "A"); got != "foo:A <-> bar:A & laun:*A" {
		t.Errorf("with weights: %q", got)
	}
	for _, blank := range []string{"", "   ", "* - : \" ( ) % & | !", "🙂"} {
		if _, ok := TSQuery(blank, ""); ok {
			t.Errorf("TSQuery(%q) searches", blank)
		}
	}
	if got, _ := TSQuery(strings.Repeat("w ", 40), ""); strings.Count(got, "w") != MaxTerms {
		t.Errorf("terms: %q", got)
	}
}
