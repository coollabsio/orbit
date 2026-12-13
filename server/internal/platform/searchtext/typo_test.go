package searchtext

import (
	"slices"
	"testing"
)

func testVocabulary() *Vocabulary {
	return VocabularyFromTexts([]string{
		"Login runbook",
		"Fix the login loop",
		"Deployment checklist",
		"Logic puzzles",
	})
}

func TestCorrectsOneEdit(t *testing.T) {
	vocabulary := testVocabulary()
	cases := []struct {
		word string
		want string
		ok   bool
	}{
		{"lgoin", "login", true},
		{"runbok", "runbook", true},
		{"login", "", false},
		{"xyzzy", "", false},
		{"lop", "", false},
	}
	for _, c := range cases {
		got, ok := vocabulary.Correct(c.word, false)
		if got != c.want || ok != c.ok {
			t.Errorf("Correct(%q) = %q, %v; want %q, %v", c.word, got, ok, c.want, c.ok)
		}
	}
}

func TestAllowsTwoEditsForLongWords(t *testing.T) {
	got, ok := testVocabulary().Correct("deploymnet", false)
	if got != "deployment" || !ok {
		t.Errorf("Correct = %q, %v; want deployment", got, ok)
	}
}

func TestAPrefixBeingTypedIsNotATypo(t *testing.T) {
	vocabulary := testVocabulary()
	if got, ok := vocabulary.Correct("deplo", true); ok {
		t.Errorf("Correct(deplo) = %q, want none", got)
	}
	if got, ok := vocabulary.Correct("dpelo", true); got != "deployment" || !ok {
		t.Errorf("Correct(dpelo) = %q, %v; want deployment", got, ok)
	}
}

func TestCorrectsAQuery(t *testing.T) {
	corrected, ok := testVocabulary().CorrectQuery(Parse("lgoin loop", nil))
	if !ok {
		t.Fatal("nothing corrected")
	}
	if want := []string{"login"}; !slices.Equal(corrected.Terms[0].Parts, want) {
		t.Errorf("term 0 = %q, want %q", corrected.Terms[0].Parts, want)
	}
	if want := []string{"loop"}; !slices.Equal(corrected.Terms[1].Parts, want) {
		t.Errorf("term 1 = %q, want %q", corrected.Terms[1].Parts, want)
	}
	if _, ok := testVocabulary().CorrectQuery(Parse("login", nil)); ok {
		t.Error(`"login" was corrected`)
	}
}
