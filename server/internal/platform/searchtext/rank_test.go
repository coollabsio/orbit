package searchtext

import "testing"

func tierOf(query, title, body string) Tier {
	return Rank(Parse(query, nil), title, []string{body}, false).Tier
}

func TestOrdersTiers(t *testing.T) {
	cases := []struct {
		query, title, body string
		want               Tier
	}{
		{"login runbook", "Login runbook", "", TierExact},
		{"login run", "Login runbook", "", TierTitlePrefix},
		{"runbook login", "Login runbook", "", TierTitleAll},
		{"login cookie", "Login runbook", "reset the cookie", TierAll},
		{"login session", "Login runbook", "reset the cookie", TierPartial},
	}
	for _, c := range cases {
		if got := tierOf(c.query, c.title, c.body); got != c.want {
			t.Errorf("tier(%q, %q, %q) = %v, want %v", c.query, c.title, c.body, got, c.want)
		}
	}
}

func TestWordFormsCountButExactWordsWin(t *testing.T) {
	query := Parse("invited ", nil)
	exact := Rank(query, "Invited people", nil, false)
	form := Rank(query, "Invitation list", nil, false)
	if form.Tier != TierTitleAll {
		t.Errorf("form tier = %v, want TitleAll", form.Tier)
	}
	if got := exact.Compare(form); got >= 0 {
		t.Errorf("exact.Compare(form) = %d, want < 0", got)
	}
}

func TestPhraseStaysInsideOneText(t *testing.T) {
	query := Parse(`"test beta" gamma`, nil)
	// a person named Gamma: the email ends in "test", the job title is "beta"; no text holds "test beta"
	split := Rank(query, "Gamma", []string{"person@example.test", "beta"}, false)
	if split.Tier != TierPartial || split.Matched != 1 {
		t.Errorf("split = %+v, want Partial with 1 word", split)
	}
	// separate words still match in different texts
	words := Rank(Parse("example beta", nil), "Gamma", []string{"person@example.test", "beta"}, false)
	if words.Tier != TierAll {
		t.Errorf("words tier = %v, want All", words.Tier)
	}
	whole := Rank(query, "Gamma", []string{"person@example.test", "test beta"}, false)
	if whole.Tier != TierAll {
		t.Errorf("whole tier = %v, want All", whole.Tier)
	}
}
