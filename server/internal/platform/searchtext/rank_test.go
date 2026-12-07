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
