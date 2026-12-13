package searchtext

import (
	"slices"
	"testing"
)

var testKeys = []string{"from", "in", "is"}

func TestParsesWordsPhrasesAndFilters(t *testing.T) {
	query := Parse(`from:sam "launch plan" e-mail in:`, testKeys)
	if want := []Filter{{Key: "from", Value: "sam"}}; !slices.Equal(query.Filters, want) {
		t.Errorf("filters = %v, want %v", query.Filters, want)
	}
	if want := `"launch plan" e-mail in:`; query.Text != want {
		t.Errorf("text = %q, want %q", query.Text, want)
	}
	if len(query.Terms) != 3 {
		t.Fatalf("terms = %d, want 3", len(query.Terms))
	}
	if !query.Terms[0].Exact {
		t.Error("the phrase is not exact")
	}
	for index, want := range [][]string{{"launch", "plan"}, {"e", "mail"}, {"in"}} {
		if !slices.Equal(query.Terms[index].Parts, want) {
			t.Errorf("term %d parts = %q, want %q", index, query.Terms[index].Parts, want)
		}
	}
	if !query.Terms[2].Prefix {
		t.Error("the last term is not a prefix")
	}
}

func TestUnknownKeysAndURLsStayText(t *testing.T) {
	query := Parse("https://example.com/a todo:x", testKeys)
	if len(query.Filters) != 0 {
		t.Errorf("filters = %v, want none", query.Filters)
	}
	if want := []string{"https", "example", "com", "a"}; !slices.Equal(query.Terms[0].Parts, want) {
		t.Errorf("parts = %q, want %q", query.Terms[0].Parts, want)
	}
}

func TestAFilterTheCallerRefusesStaysText(t *testing.T) {
	query := ParseWith("is:banana is:open plan", func(key, value string) bool {
		return key == "is" && value == "open"
	})
	if len(query.Filters) != 1 {
		t.Errorf("filters = %v, want one", query.Filters)
	}
	if want := []string{"is", "banana"}; !slices.Equal(query.Terms[0].Parts, want) {
		t.Errorf("parts = %q, want %q", query.Terms[0].Parts, want)
	}
	if want := "is:banana plan"; query.Text != want {
		t.Errorf("text = %q, want %q", query.Text, want)
	}
}

func TestATrailingSpaceEndsThePrefix(t *testing.T) {
	if !Parse("login", testKeys).Terms[0].Prefix {
		t.Error(`"login" is not a prefix`)
	}
	if Parse("login ", testKeys).Terms[0].Prefix {
		t.Error(`"login " is a prefix`)
	}
}

func TestAFilterAfterTheLastWordEndsThePrefix(t *testing.T) {
	for _, input := range []string{"log from:sam", `log from:"sam"`, "log -"} {
		if Parse(input, testKeys).Terms[0].Prefix {
			t.Errorf("%q: log is a prefix", input)
		}
	}
	if !Parse("from:sam log", testKeys).Terms[0].Prefix {
		t.Error(`"from:sam log": log is not a prefix`)
	}
}

func TestBuildsFTS5Expressions(t *testing.T) {
	cases := []struct {
		input   string
		mode    Mode
		columns []string
		want    string
		ok      bool
	}{
		{"invited Über", ModeAll, []string{"title", "body"}, `{title body} : (("invited" OR "invit"*) AND "uber"*)`, true},
		{`"a-b" c`, ModeAny, nil, `"a" + "b" OR "c"*`, true},
		{"!!", ModeAll, nil, "", false},
	}
	for _, c := range cases {
		got, ok := FTS5(Parse(c.input, nil), c.mode, c.columns)
		if got != c.want || ok != c.ok {
			t.Errorf("FTS5(%q) = %q, %v; want %q, %v", c.input, got, ok, c.want, c.ok)
		}
	}
}

func TestBuildsTSQueries(t *testing.T) {
	cases := []struct {
		input string
		mode  Mode
		want  string
	}{
		{"invited e-mail", ModeAll, "(invited | invit:*) & (e <-> mail:*)"},
		{"a b", ModeAny, "a | b:*"},
	}
	for _, c := range cases {
		got, ok := TSQuery(Parse(c.input, nil), c.mode)
		if got != c.want || !ok {
			t.Errorf("TSQuery(%q) = %q, %v; want %q", c.input, got, ok, c.want)
		}
	}
}

func TestScopesToAWorkspace(t *testing.T) {
	got := FTS5InWorkspace("0190F2A4-AAAA-7000-8000-000000000001", `"x"`)
	if want := `ws : "w0190f2a4aaaa70008000000000000001" AND ("x")`; got != want {
		t.Errorf("FTS5InWorkspace = %q, want %q", got, want)
	}
}

func TestTermsMatchWords(t *testing.T) {
	query := Parse("invited log", nil)
	if !query.Terms[0].MatchesWord("invitation") {
		t.Error(`"invited" does not match "invitation"`)
	}
	if query.Terms[0].MatchesWord("invoice") {
		t.Error(`"invited" matches "invoice"`)
	}
	if !query.Terms[1].MatchesWord("login") {
		t.Error(`"log" does not match "login"`)
	}
}
