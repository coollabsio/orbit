package searchtext

import (
	"slices"
	"testing"
)

func TestFoldsCaseAndDiacritics(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Über Café", "uber cafe"},
		{"ÅNGSTRÖM", "angstrom"},
	}
	for _, c := range cases {
		if got := Fold(c.text); got != c.want {
			t.Errorf("Fold(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestSplitsWordsWithUTF16Offsets(t *testing.T) {
	tokens := Tokens("e-mail 😀 Résumé_v2")
	var words []string
	for _, token := range tokens {
		words = append(words, token.Folded)
	}
	if want := []string{"e", "mail", "resume", "v2"}; !slices.Equal(words, want) {
		t.Fatalf("words = %q, want %q", words, want)
	}
	// the emoji is two UTF-16 units
	if got := [2]uint32{tokens[2].Start, tokens[2].End}; got != [2]uint32{10, 16} {
		t.Errorf("resume at %v, want [10 16]", got)
	}
}

func TestStemsOnlyUsefulWords(t *testing.T) {
	cases := []struct {
		word string
		want string
		ok   bool
	}{
		{"invited", "invit", true},
		{"invitations", "invit", true},
		{"used", "", false},
		{"login", "", false},
		{"v2", "", false},
	}
	for _, c := range cases {
		got, ok := Stem(c.word)
		if got != c.want || ok != c.ok {
			t.Errorf("Stem(%q) = %q, %v; want %q, %v", c.word, got, ok, c.want, c.ok)
		}
	}
}
