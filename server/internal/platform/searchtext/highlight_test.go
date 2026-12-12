package searchtext

import (
	"encoding/json"
	"slices"
	"testing"
	"unicode/utf16"
)

func TestHighlightsWordsFormsAndPrefixes(t *testing.T) {
	got := Highlight("Invitation: Login log", Parse("invited log", nil))
	if want := []Range{{0, 10}, {12, 17}, {18, 21}}; !slices.Equal(got, want) {
		t.Errorf("Highlight = %v, want %v", got, want)
	}
}

func TestHighlightsPhrasesInOrderOnly(t *testing.T) {
	got := Highlight("plan launch, launch plan", Parse(`"launch plan"`, nil))
	if want := []Range{{13, 19}, {20, 24}}; !slices.Equal(got, want) {
		t.Errorf("Highlight = %v, want %v", got, want)
	}
}

func TestCutsASnippetAroundTheMatch(t *testing.T) {
	// the emoji takes two UTF-16 units: the range counts units, as JavaScript does, not runes
	text := "one two three four five six🚀 seven eight nine ten eleven"
	snippet, ranges := Snippet(text, Parse("seven", nil), 4)
	if want := "…six🚀 seven eight nine…"; snippet != want {
		t.Fatalf("snippet = %q, want %q", snippet, want)
	}
	units := utf16.Encode([]rune(snippet))
	start, end := ranges[0][0], ranges[0][1]
	if want := (Range{7, 12}); ranges[0] != want {
		t.Errorf("range = %v, want %v", ranges[0], want)
	}
	if got := string(utf16.Decode(units[start:end])); got != "seven" {
		t.Errorf("range %v = %q, want %q", ranges[0], got, "seven")
	}
}

func TestAShortTextIsWhole(t *testing.T) {
	snippet, ranges := Snippet("Fix\nlogin", Parse("login", nil), 24)
	if want := "Fix login"; snippet != want {
		t.Errorf("snippet = %q, want %q", snippet, want)
	}
	if want := []Range{{4, 9}}; !slices.Equal(ranges, want) {
		t.Errorf("ranges = %v, want %v", ranges, want)
	}
}

// The web client reads a range as a two-number array, and an empty list as [].
func TestRangesEncodeAsArrays(t *testing.T) {
	encoded, err := json.Marshal(Highlight("Fix login", Parse("login", nil)))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[[4,9]]`; string(encoded) != want {
		t.Errorf("JSON = %s, want %s", encoded, want)
	}
	_, ranges := Snippet("", Parse("login", nil), 24)
	encoded, err = json.Marshal(ranges)
	if err != nil {
		t.Fatal(err)
	}
	if want := `[]`; string(encoded) != want {
		t.Errorf("JSON = %s, want %s", encoded, want)
	}
}
