package doc

// Goldens over the collab and Notion fixtures, plus one focused case per block type.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

var rustFixtures = filepath.Join("..", "..", "..", "testdata", "fixtures")

func mdTestParse(t testing.TB, text string) any {
	t.Helper()
	value, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("parse %s: %v", text, err)
	}
	return value
}

func mdTestBlocks(t testing.TB, text string) []any {
	t.Helper()
	blocks, ok := mdTestParse(t, text).([]any)
	if !ok {
		t.Fatalf("not an array: %s", text)
	}
	return blocks
}

func exportMD(blocks []any) string { return BlocksToMarkdown(blocks, KeepLinks{}) }

// jsonFixtures reads every *.json file of dir, sorted by name.
func exportJSONFixtures(t testing.TB, dir string) map[string]any {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no fixtures in %s: %v", dir, err)
	}
	sort.Strings(paths)
	out := map[string]any{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[strings.TrimSuffix(filepath.Base(path), ".json")] = mdTestParse(t, string(data))
	}
	return out
}

func checkExportGolden(t *testing.T, name, actual string) {
	t.Helper()
	expected, err := os.ReadFile(filepath.Join(rustFixtures, "export", name+".md"))
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	if actual != string(expected) {
		t.Errorf("golden %s differs\n go:   %q\n rust: %q", name, actual, expected)
	}
}

func TestExportCollabFixturesMatchGoldensInBothBlockForms(t *testing.T) {
	for name, fixture := range exportJSONFixtures(t, filepath.Join(rustFixtures, "collab")) {
		short, _ := getArray(fixture, "blocks")
		full, _ := getArray(fixture, "expected")
		if exportMD(short) != exportMD(full) {
			t.Errorf("%s: shorthand and full blocks convert differently", name)
		}
		checkExportGolden(t, "collab_"+name, exportMD(full))
	}
}

func TestExportNotionImportFixturesMatchGoldens(t *testing.T) {
	for name, fixture := range exportJSONFixtures(t, filepath.Join(rustFixtures, "notion", "expected")) {
		blocks, _ := getArray(fixture, "content")
		checkExportGolden(t, "notion_"+name, exportMD(blocks))
	}
}

func TestExportCases(t *testing.T) {
	cases := []struct {
		name, blocks, want string
	}{
		{"headings keep levels and toggle headings become headings", `[
			{"type": "heading", "props": {"level": 1}, "content": "One"},
			{"type": "heading", "props": {"level": 3, "isToggleable": true}, "content": "Three",
			 "children": [{"type": "paragraph", "content": "inside"}]},
			{"type": "heading", "props": {"level": 9}, "content": "Clamped"},
			{"type": "heading", "props": {"level": 2}, "content": []}]`,
			"# One\n\n### Three\n\ninside\n\n###### Clamped\n"},
		{"quotes callouts code and dividers", `[
			{"type": "quote", "content": "said\nand more", "children": [
				{"type": "paragraph", "content": "child"}]},
			{"type": "callout", "props": {"emoji": "💡"}, "content": [{"type": "text", "text": "Tip", "styles": {"bold": true}}],
			 "children": [{"type": "bulletListItem", "content": "nested"}]},
			{"type": "codeBlock", "props": {"language": "rust"}, "content": "let a = \"` + "```" + `\";"},
			{"type": "codeBlock", "props": {"language": "text"}, "content": ""},
			{"type": "divider"}]`,
			"> said\\\n> and more\n>\n> child\n\n> 💡 **Tip**\n>\n> - nested\n\n````rust\nlet a = \"```\";\n````\n\n```\n```\n\n---\n"},
		{"tables escape pipes span columns and break lines", `[{
			"type": "table",
			"content": {"type": "tableContent", "rows": [
				{"cells": ["A|B", {"type": "tableCell", "props": {"colspan": 2}, "content": [{"type": "text", "text": "wide", "styles": {"italic": true}}]}]},
				{"cells": [[{"type": "text", "text": "x\ny", "styles": {}}], "", [{"type": "link", "href": "https://e.com/a|b", "content": "l"}]]}]}}]`,
			"| A\\|B | *wide* |  |\n| --- | --- | --- |\n| x<br>y |  | [l](https://e.com/a%7Cb) |\n"},
		{"inline styles escape and keep edge spaces outside markers", `[
			{"type": "paragraph", "content": [
				{"type": "text", "text": "a ", "styles": {}},
				{"type": "text", "text": "bold ", "styles": {"bold": true, "textColor": "red"}},
				{"type": "text", "text": "it", "styles": {"italic": true}},
				{"type": "text", "text": " ", "styles": {}},
				{"type": "text", "text": "gone", "styles": {"strike": true}},
				{"type": "text", "text": " ", "styles": {}},
				{"type": "text", "text": "u", "styles": {"underline": true}},
				{"type": "text", "text": " ` + "`tick`" + ` ", "styles": {"code": true}},
				{"type": "text", "text": "*not* [x] <b> snake_case _y_ ~z~", "styles": {}}]},
			{"type": "paragraph", "content": "# not a heading\n1. not a list\n- nor this"}]`,
			"a **bold** *it* ~~gone~~ <u>u</u> `` `tick` `` \\*not\\* \\[x\\] \\<b\\> snake_case \\_y\\_ \\~z\\~\n\n\\# not a heading\\\n1\\. not a list\\\n\\- nor this\n"},
		{"empty document", `[]`, ""},
		{"empty paragraph", `[{"type": "paragraph", "content": []}]`, ""},
		{"unknown blocks", `[{"type": "mystery", "content": "kept", "children": [{"type": "paragraph", "content": "too"}]}]`,
			"kept\n\ntoo\n"},
		{"inline math exports as dollars", `[{"type": "paragraph", "content": [
			{"type": "text", "text": "Energy is ", "styles": {}},
			{"type": "math", "props": {"latex": "E=mc^2"}},
			{"type": "text", "text": " and ", "styles": {}},
			{"type": "math", "props": {"latex": "a$b"}},
			{"type": "text", "text": " ", "styles": {}},
			{"type": "math", "props": {"latex": "\\pi"}},
			{"type": "math", "props": {"latex": "  "}}]}]`,
			"Energy is $E=mc^2$ and $a\\\\$b$ $\\\\pi$\n"},
	}
	for _, c := range cases {
		if got := exportMD(mdTestBlocks(t, c.blocks)); got != c.want {
			t.Errorf("%s\n got:  %q\n want: %q", c.name, got, c.want)
		}
	}
}

// listsMarkdown is the document of lists_nest_number_and_check.
const listsBlocks = `[
	{"type": "bulletListItem", "content": "a", "children": [
		{"type": "bulletListItem", "content": "a.1"},
		{"type": "numberedListItem", "content": "a.n"}]},
	{"type": "bulletListItem", "content": "b"},
	{"type": "numberedListItem", "props": {"start": 3}, "content": "three"},
	{"type": "numberedListItem", "content": "four", "children": [
		{"type": "checkListItem", "props": {"checked": true}, "content": "done"}]},
	{"type": "paragraph", "content": ""},
	{"type": "numberedListItem", "content": "restart"},
	{"type": "checkListItem", "props": {"checked": false}, "content": "todo"},
	{"type": "toggleListItem", "content": "toggle", "children": [
		{"type": "paragraph", "content": "hidden"}]}]`

func TestExportListsNestNumberAndCheck(t *testing.T) {
	text := exportMD(mdTestBlocks(t, listsBlocks))
	// A list numbered from 3 and an item's paragraph child would otherwise continue the text
	// above them (CommonMark's lazy continuation), so a blank line goes before them.
	want := "- a\n  - a.1\n  1. a.n\n- b\n\n3. three\n4. four\n   - [x] done\n\n1. restart\n- [ ] todo\n- toggle\n\n  hidden\n"
	if text != want {
		t.Fatalf("got %q", text)
	}
}

// The round trips through the importer (lists that nest, number and check, and inline math as dollars).
func TestExportReadsBackThroughTheImporter(t *testing.T) {
	text := exportMD(mdTestBlocks(t, listsBlocks))
	blocks, _ := MarkdownToBlocksWithSpans(text, nil)
	// It reads back as written, except that an empty paragraph between two numbered lists is
	// invisible (the second list continues the first).
	if got, want := exportMD(blocks), strings.Replace(text, "\n\n1. restart", "\n5. restart", 1); got != want {
		t.Errorf("lists read back as %q, want %q", got, want)
	}
	math := exportMD(mdTestBlocks(t, `[{"type": "paragraph", "content": [
		{"type": "math", "props": {"latex": "E=mc^2"}},
		{"type": "text", "text": " and ", "styles": {}},
		{"type": "math", "props": {"latex": "a$b"}},
		{"type": "text", "text": " ", "styles": {}},
		{"type": "math", "props": {"latex": "\\pi"}}]}]`))
	blocks, _ = MarkdownToBlocksWithSpans(math, nil)
	content, _ := getArray(blocks[0], "content")
	for index, want := range map[int]string{0: "E=mc^2", 2: "a$b", 4: `\pi`} {
		if latex, _ := getStr(get(content[index], "props"), "latex"); latex != want {
			t.Errorf("formula %d reads back as %q, want %q", index, latex, want)
		}
	}
}

type testLinks struct{ KeepLinks }

func (testLinks) Page(pageID string) (PageLink, bool) {
	if pageID != "known" {
		return PageLink{}, false
	}
	return PageLink{Title: "Child [1]", Href: "Parent/Child page.md"}, true
}

func (testLinks) URL(url string) string { return strings.ReplaceAll(url, "/files/", "/assets/") }

func TestExportMediaPageAndDatabaseBlocksUseTheResolver(t *testing.T) {
	blocks := mdTestBlocks(t, `[
		{"type": "image", "props": {"url": "/p/files/a.png", "name": "a.png", "caption": "The *cap*"}},
		{"type": "image", "props": {"url": ""}},
		{"type": "file", "props": {"url": "https://e.com/r (1).pdf"}},
		{"type": "page", "props": {"pageId": "known"}},
		{"type": "page", "props": {"pageId": "gone"}},
		{"type": "database", "props": {"databaseId": "known", "linkId": "l"}},
		{"type": "database", "props": {"databaseId": "gone", "linkId": ""}},
		{"type": "paragraph", "content": [{"type": "link", "href": "/files/x", "content": [{"type": "text", "text": "see", "styles": {"code": true}}]}]}]`)
	want := "![a.png](/p/assets/a.png)\n\n*The \\*cap\\**\n\n[r (1).pdf](https://e.com/r%20%281%29.pdf)\n\n[Child \\[1\\]](Parent/Child%20page.md)\n\n*Missing page*\n\n[Child \\[1\\]](Parent/Child%20page.md)\n\n*Missing database*\n\n[`see`](/assets/x)\n"
	if got := BlocksToMarkdown(blocks, testLinks{}); got != want {
		t.Errorf("got %q", got)
	}
}

type testMembers struct{ KeepLinks }

func (testMembers) Page(string) (PageLink, bool) { return PageLink{}, false }

func (testMembers) MemberName(userID string) (string, bool) {
	return "Ann Renamed", userID == "0199a0b0-0000-7000-8000-0000000000a1"
}

func TestExportMentionsRenderAsAtNamesWithLiveNamesFirst(t *testing.T) {
	blocks := mdTestBlocks(t, `[
		{"type": "paragraph", "content": [
			{"type": "text", "text": "Hi ", "styles": {}},
			{"type": "mention", "props": {"userId": "0199a0b0-0000-7000-8000-0000000000a1", "name": "Ann Lee"}},
			{"type": "text", "text": " and ", "styles": {}},
			{"type": "mention", "props": {"userId": "0199a0b0-0000-7000-8000-0000000000b2", "name": "Bob_Stone"}},
			{"type": "mention", "props": {"userId": "0199a0b0-0000-7000-8000-0000000000c3", "name": ""}}]},
		{"type": "table", "content": {"type": "tableContent", "rows": [
			{"cells": [[{"type": "mention", "props": {"userId": "x", "name": "Cell|Name"}}]]}]}}]`)
	if got, want := exportMD(blocks), "Hi @Ann Lee and @Bob_Stone@Unknown user\n\n| @Cell\\|Name |\n| --- |\n"; got != want {
		t.Errorf("KeepLinks: got %q", got)
	}
	if got, want := BlocksToMarkdown(blocks, testMembers{}), "Hi @Ann Renamed and @Bob_Stone@Unknown user\n\n| @Cell\\|Name |\n| --- |\n"; got != want {
		t.Errorf("members: got %q", got)
	}
}

// Each block's span names its lines: its own text (Head) and its children, nested or not.
func TestExportSpansNameTheLinesOfEveryBlock(t *testing.T) {
	blocks := mdTestBlocks(t, `[
		{"type": "heading", "props": {"level": 2}, "content": "Title", "children": [
			{"type": "paragraph", "content": "under the title"}]},
		{"type": "paragraph", "content": ""},
		{"type": "bulletListItem", "content": "item", "children": [
			{"type": "bulletListItem", "content": "nested"},
			{"type": "paragraph", "content": "note"}]},
		{"type": "callout", "props": {"emoji": "💡"}, "content": "tip", "children": [
			{"type": "paragraph", "content": "more"}]},
		{"type": "image", "props": {"url": "https://x.dev/a.png", "caption": "cap"}}]`)
	text, spans := BlocksToMarkdownWithSpans(blocks, KeepLinks{})
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	at := func(r LineRange) string { return strings.Join(lines[r.Start:r.End], "\n") }
	if len(spans) != 5 {
		t.Fatalf("%d spans", len(spans))
	}
	checks := []struct{ got, want string }{
		{at(spans[0].Head), "## Title"},
		{at(spans[0].Children[0].Full), "under the title"},
		{at(spans[0].Full), "## Title\n\nunder the title"},
		{at(spans[2].Head), "- item"},
		{at(spans[2].Children[0].Full), "  - nested"},
		{at(spans[2].Children[1].Full), "  note"},
		{at(spans[3].Head), "> 💡 tip"},
		{at(spans[3].Children[0].Full), "> more"},
		{at(spans[4].Full), "![cap](https://x.dev/a.png)\n\n*cap*"},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("span text %q, want %q", check.got, check.want)
		}
	}
	if !spans[1].Full.Empty() {
		t.Errorf("empty paragraph span %v", spans[1].Full)
	}
	if spans[4].Full.End != len(lines) {
		t.Errorf("last span ends at %d of %d lines", spans[4].Full.End, len(lines))
	}
}

func TestEscapeHelpers(t *testing.T) {
	if got := EscapeCell("a|b\r\nc\rd_e"); got != `a\|b<br>c<br>d_e` {
		t.Errorf("EscapeCell %q", got)
	}
	if got := EscapeLabel("[x] _y"); got != `\[x\] \_y` {
		t.Errorf("EscapeLabel %q", got)
	}
	if got := LinkDestination("a b(<>)\x7f\u0085é"); got != "a%20b%28%3C%3E%29%7F%C2%85é" {
		t.Errorf("LinkDestination %q", got)
	}
}
