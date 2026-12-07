package doc

// Tests of the Markdown and Obsidian import, which are pure.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func impImport(markdown string) []any { return MarkdownToBlocks(markdown, nil) }

func impRoundTrip(markdown string) string { return exportMD(impImport(markdown)) }

// impWant fails when the value at path is not want (compared as JSON).
func impWant(t *testing.T, value any, want any, path ...any) {
	t.Helper()
	if got := atPath(t, value, path...); !Equal(roundTrip(got), roundTrip(want)) {
		t.Errorf("at %v: got %s, want %s", path, Marshal(got), Marshal(want))
	}
}

// impTexts is (text or kind or "link:href", styles or link text) of each inline item.
func impTexts(t *testing.T, block any) [][2]any {
	t.Helper()
	var out [][2]any
	content, _ := getArray(block, "content")
	for _, item := range content {
		if get(item, "type") == "link" {
			out = append(out, [2]any{"link:" + get(item, "href").(string), atPath(t, item, "content", 0, "text")})
			continue
		}
		text, ok := getStr(item, "text")
		if !ok {
			text = get(item, "type").(string)
		}
		out = append(out, [2]any{text, get(item, "styles")})
	}
	return out
}

func impHasText(t *testing.T, block any, text string, styles string) {
	t.Helper()
	want := mdTestParse(t, styles)
	for _, part := range impTexts(t, block) {
		if part[0] == text && Equal(roundTrip(part[1]), want) {
			return
		}
	}
	t.Errorf("no %q with %s in %s", text, styles, Marshal(block))
}

func TestImportParagraphWithMarks(t *testing.T) {
	blocks := impImport("**b** *i* ~~s~~ `code` [l](https://x.dev)")
	impWant(t, len(blocks), 1)
	impWant(t, blocks, "paragraph", 0, "type")
	impHasText(t, blocks[0], "b", `{"bold": true}`)
	impHasText(t, blocks[0], "i", `{"italic": true}`)
	impHasText(t, blocks[0], "s", `{"strike": true}`)
	impHasText(t, blocks[0], "code", `{"code": true}`)
	impHasText(t, blocks[0], "link:https://x.dev", `"l"`)
	if got := impRoundTrip("**b** *i* ~~s~~ `code` [l](https://x.dev)"); got != "**b** *i* ~~s~~ `code` [l](https://x.dev)\n" {
		t.Errorf("round trip: %q", got)
	}
}

func TestImportHeadingsKeepTheirLevel(t *testing.T) {
	blocks := impImport("# One\n\n#### Four")
	impWant(t, blocks, "heading", 0, "type")
	impWant(t, blocks, Int(1), 0, "props", "level")
	impWant(t, blocks, Int(4), 1, "props", "level")
	impWant(t, blocks, "Four", 1, "content", 0, "text")
}

func TestImportNestedListsAndChecks(t *testing.T) {
	blocks := impImport("- a\n  - b\n\n1. one\n\n- [x] done\n- [ ] open")
	impWant(t, blocks, "bulletListItem", 0, "type")
	impWant(t, blocks, "a", 0, "content", 0, "text")
	impWant(t, blocks, "bulletListItem", 0, "children", 0, "type")
	impWant(t, blocks, "b", 0, "children", 0, "content", 0, "text")
	impWant(t, blocks, "numberedListItem", 1, "type")
	impWant(t, blocks, "checkListItem", 2, "type")
	impWant(t, blocks, true, 2, "props", "checked")
	impWant(t, blocks, "done", 2, "content", 0, "text")
	impWant(t, blocks, false, 3, "props", "checked")
}

func TestImportQuoteCodeMermaid(t *testing.T) {
	blocks := impImport("> q\n\n```rust\nfn a() {}\n```\n\n```mermaid\ngraph TD\n```")
	impWant(t, blocks, "quote", 0, "type")
	impWant(t, blocks, "q", 0, "content", 0, "text")
	impWant(t, blocks, "codeBlock", 1, "type")
	impWant(t, blocks, "rust", 1, "props", "language")
	impWant(t, blocks, "fn a() {}", 1, "content", 0, "text")
	impWant(t, blocks, "mermaid", 2, "props", "language")
	impWant(t, blocks, "graph TD", 2, "content", 0, "text")
}

func TestImportInlineMathStaysInTheSentenceAndDisplayMathIsAFormulaBlock(t *testing.T) {
	blocks := impImport("Energy is $E=mc^2$ and costs $5 and $10. A \\$5 note.")
	impWant(t, len(blocks), 1)
	impWant(t, blocks, "Energy is ", 0, "content", 0, "text")
	impWant(t, blocks, "math", 0, "content", 1, "type")
	impWant(t, blocks, "E=mc^2", 0, "content", 1, "props", "latex")
	impWant(t, blocks, " and costs $5 and $10. A $5 note.", 0, "content", 2, "text")

	blocks = impImport("$$e=mc^2$$")
	impWant(t, blocks, "codeBlock", 0, "type")
	impWant(t, blocks, "latex", 0, "props", "language")
	impWant(t, blocks, "e=mc^2", 0, "content", 0, "text")

	impHasText(t, impImport("Use `$a$` in code.")[0], "$a$", `{"code": true}`)
	if got := impRoundTrip("Energy is $E=mc^2$."); got != "Energy is $E=mc^2$.\n" {
		t.Errorf("round trip: %q", got)
	}
}

func TestImportGFMTable(t *testing.T) {
	blocks := impImport("| a | b |\n| - | - |\n| 1 | 2 |")
	impWant(t, len(blocks), 1)
	impWant(t, blocks, "table", 0, "type")
	rows, _ := getArray(get(blocks[0], "content"), "rows")
	impWant(t, len(rows), 2)
	impWant(t, rows, "b", 0, "cells", 1, "content", 0, "text")
	impWant(t, rows, "1", 1, "cells", 0, "content", 0, "text")
}

func TestImportImageBlock(t *testing.T) {
	blocks := impImport("![alt](https://x.dev/a.png)")
	impWant(t, len(blocks), 1)
	impWant(t, blocks, "image", 0, "type")
	impWant(t, blocks, "https://x.dev/a.png", 0, "props", "url")
	impWant(t, blocks, "alt", 0, "props", "name")
	impWant(t, blocks, "", 0, "props", "caption")
}

func TestImportAnItalicParagraphAfterAnImageIsItsCaption(t *testing.T) {
	blocks := impImport("![Chart](https://x.dev/a.png)\n\n*Sales by month*\n\n*not a caption*")
	impWant(t, len(blocks), 2)
	impWant(t, blocks, "Chart", 0, "props", "name")
	impWant(t, blocks, "Sales by month", 0, "props", "caption")
	impWant(t, blocks, "paragraph", 1, "type")
	// Italic text with other styles is no caption.
	blocks = impImport("![a](https://x.dev/a.png)\n\n***bold too***")
	impWant(t, len(blocks), 2)
	impWant(t, blocks, "", 0, "props", "caption")
}

func TestImportUnderlineTagsBecomeUnderlineAndBrALineBreak(t *testing.T) {
	blocks := impImport("a <u>under *both*</u> b")
	impWant(t, impTexts(t, blocks[0]), mdTestParse(t, `[
		["a ", {}], ["under ", {"underline": true}],
		["both", {"underline": true, "italic": true}], [" b", {}]]`))
	blocks = impImport("| a<br>b |\n| - |\n| c |")
	impWant(t, blocks, "a\nb", 0, "content", "rows", 0, "cells", 0, "content", 0, "text")
	// Escaped tags stay text.
	impWant(t, impImport("\\<u>x"), "<u>x", 0, "content", 0, "text")
}

func TestImportNumberedListsKeepTheirStartOnTheFirstItem(t *testing.T) {
	blocks := impImport("5. five\n6. six")
	impWant(t, blocks, Int(5), 0, "props", "start")
	if _, ok := lookup(atPath(t, blocks, 1, "props"), "start"); ok {
		t.Errorf("second item has a start: %s", Marshal(blocks))
	}
	blocks = impImport("1. one\n2. two")
	if _, ok := lookup(atPath(t, blocks, 0, "props"), "start"); ok {
		t.Errorf("a list from 1 has a start: %s", Marshal(blocks))
	}
}

func TestImportAQuotesFirstParagraphIsItsTextAndTheRestItsChildren(t *testing.T) {
	blocks := impImport("> head\n>\n> child\n>\n> - item")
	impWant(t, len(blocks), 1)
	impWant(t, blocks, "quote", 0, "type")
	impWant(t, blocks, "head", 0, "content", 0, "text")
	children, _ := getArray(blocks[0], "children")
	impWant(t, len(children), 2)
	impWant(t, children, "paragraph", 0, "type")
	impWant(t, children, "bulletListItem", 1, "type")
}

func TestImportSpansNameTheLinesOfEachBlock(t *testing.T) {
	blocks, spans := MarkdownToBlocksWithSpans("# Title\n\ntext\nmore\n\n- a\n  - b\n\n- c\n\n> q\n>\n> r\n", nil)
	impWant(t, len(blocks), 5)
	var full []LineRange
	for _, span := range spans {
		full = append(full, span.Full)
	}
	want := []LineRange{{0, 1}, {2, 4}, {5, 7}, {8, 9}, {10, 13}}
	if len(full) != len(want) {
		t.Fatalf("spans %v", full)
	}
	for i := range want {
		if full[i] != want[i] {
			t.Errorf("span %d: %v, want %v", i, full[i], want[i])
		}
	}
	checks := []struct{ got, want LineRange }{
		{spans[2].Head, LineRange{5, 6}},
		{spans[2].Children[0].Full, LineRange{6, 7}},
		{spans[4].Head, LineRange{10, 11}},
		{spans[4].Children[0].Full, LineRange{12, 13}},
	}
	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%v, want %v", check.got, check.want)
		}
	}
}

// What the exporter writes reads back as the same Markdown (the fixtures hold every block type).
func TestImportExportedMarkdownReadsBackToTheSameMarkdown(t *testing.T) {
	paths, _ := filepath.Glob(filepath.Join(rustFixtures, "collab", "*.json"))
	checked := 0
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		blocks, ok := getArray(mdTestParse(t, string(data)), "expected")
		if !ok {
			continue
		}
		markdown := exportMD(blocks)
		expected := markdown
		if strings.HasSuffix(path, "editor_mentions.json") {
			// Known limit: bold text that starts with punctuation right after a word cannot open
			// emphasis in CommonMark, so it reads back as literal asterisks.
			expected = strings.ReplaceAll(markdown, "**, see**", "\\*\\*, see\\*\\*")
		}
		if got := impRoundTrip(markdown); got != expected {
			t.Errorf("%s:\n got:  %q\n want: %q", path, got, expected)
		}
		checked++
	}
	if checked <= 5 {
		t.Errorf("only %d fixtures", checked)
	}
}

// impAllTexts is every text in the blocks, nested ones included.
func impAllTexts(blocks []any) []string {
	var out []string
	stack := append([]any(nil), blocks...)
	for len(stack) > 0 {
		block := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		content, _ := getArray(block, "content")
		for _, item := range content {
			if text, ok := getStr(item, "text"); ok {
				out = append(out, text)
			}
		}
		children, _ := getArray(block, "children")
		stack = append(stack, children...)
	}
	return out
}

func TestImportExactMention(t *testing.T) {
	ada := newBlockID()
	blocks := MarkdownToBlocks("hi @Ada Lovelace, see this", []Member{{ada, "Ada Lovelace"}, {newBlockID(), "Ada"}})
	impWant(t, blocks, "hi ", 0, "content", 0, "text")
	impWant(t, blocks, "mention", 0, "content", 1, "type")
	impWant(t, blocks, ada, 0, "content", 1, "props", "userId")
	impWant(t, blocks, "Ada Lovelace", 0, "content", 1, "props", "name")
	impWant(t, blocks, ", see this", 0, "content", 2, "text")
}

func TestImportAmbiguousMentionStaysText(t *testing.T) {
	blocks := MarkdownToBlocks("hi @Ada", []Member{{newBlockID(), "Ada"}, {newBlockID(), "Ada"}})
	impWant(t, blocks, mdTestParse(t, `[{"type": "text", "text": "hi @Ada", "styles": {}}]`), 0, "content")
}

func TestImportMentionNeedsAWordBoundary(t *testing.T) {
	blocks := MarkdownToBlocks("@Adam", []Member{{newBlockID(), "Ada"}})
	impWant(t, blocks, "@Adam", 0, "content", 0, "text")
}

func TestImportHTMLStaysText(t *testing.T) {
	blocks := impImport("<b>x</b>")
	impWant(t, blocks, "paragraph", 0, "type")
	impWant(t, blocks, "<b>x</b>", 0, "content", 0, "text")
}

func TestImportEmptyMarkdownHasNoBlocks(t *testing.T) {
	if blocks := impImport(""); len(blocks) != 0 {
		t.Errorf("%s", Marshal(blocks))
	}
	if blocks := impImport("  \n\n"); len(blocks) != 0 {
		t.Errorf("%s", Marshal(blocks))
	}
}

// impNesting is how deep blocks nest (1 = top level only).
func impNesting(blocks []any) int {
	type entry struct {
		block any
		depth int
	}
	deepest := 0
	var stack []entry
	for _, block := range blocks {
		stack = append(stack, entry{block, 1})
	}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		deepest = max(deepest, top.depth)
		children, _ := getArray(top.block, "children")
		for _, child := range children {
			stack = append(stack, entry{child, top.depth + 1})
		}
	}
	return deepest
}

func TestImportDeeplyNestedMarkdownIsFlattened(t *testing.T) {
	blocks := impImport(strings.Repeat(">", 100_000) + " deep")
	if depth := impNesting(blocks); depth > MaxBlockDepth+1 {
		t.Errorf("quotes nest %d deep", depth)
	}
	found := false
	for _, text := range impAllTexts(blocks) {
		found = found || text == "deep"
	}
	if !found {
		t.Error("the quote's text is lost")
	}

	list := strings.Repeat("- ", 100_000) + "deep"
	blocks = impImport(list)
	if depth := impNesting(blocks); depth <= 10 || depth > MaxBlockDepth+1 {
		t.Errorf("list nests %d deep", depth)
	}
	if !strings.Contains(impRoundTrip(list), "deep") {
		t.Error("the list's text is lost")
	}

	// Shallow nesting is unchanged.
	if depth := impNesting(impImport("- a\n  - b\n    - c")); depth != 3 {
		t.Errorf("shallow list nests %d deep", depth)
	}
}

// impVault is the resolver of the Obsidian tests.
type impVault struct{}

func (impVault) Resolve(target string, _ LinkKind) LinkTarget {
	path, _, _ := strings.Cut(target, "#")
	switch path {
	case "Note", "Folder/Note", "Folder/Note.md":
		return LinkTargetPage{Href: "/docs/page-1"}
	case "img.png", "assets/img.png":
		return LinkTargetImage{URL: "/files/img"}
	case "doc.pdf":
		return LinkTargetFile{URL: "/files/pdf", Name: "doc.pdf"}
	}
	return nil
}

func impObsidian(markdown string) []any { return ObsidianToBlocks(markdown, impVault{}) }

// impInline is [kind or "link:href", text, styles] of each inline item of a block.
func impInline(t *testing.T, block any) []any {
	t.Helper()
	out := []any{}
	content, _ := getArray(block, "content")
	for _, item := range content {
		kind := get(item, "type").(string)
		if kind == "link" {
			out = append(out, []any{"link:" + get(item, "href").(string),
				atPath(t, item, "content", 0, "text"), atPath(t, item, "content", 0, "styles")})
			continue
		}
		text, _ := getStr(item, "text")
		out = append(out, []any{kind, text, get(item, "styles")})
	}
	return out
}

func impTypes(blocks []any) []any {
	out := []any{}
	for _, block := range blocks {
		out = append(out, get(block, "type"))
	}
	return out
}

func TestObsidianPlainMarkdownKeepsObsidianSyntaxAsText(t *testing.T) {
	blocks := MarkdownToBlocks("---\ntitle: x\n---\n\n[[Note]] ==hi== %%c%%\n\n> [!note] Title\n> body", nil)
	impWant(t, impTypes(blocks), []any{"divider", "heading", "paragraph", "quote"})
	impWant(t, impInline(t, blocks[2]), mdTestParse(t, `[["text", "[[Note]] ==hi== %%c%%", {}]]`))
	impWant(t, impInline(t, blocks[3]), "[!note] Title\nbody", 0, 1)
}

func TestObsidianWikilinksResolveWithAliasAndHeading(t *testing.T) {
	blocks := impObsidian("See [[Note]], [[Note#Part|the part]], [[Note#Part]] and [[Missing]].")
	impWant(t, impInline(t, blocks[0]), mdTestParse(t, `[
		["text", "See ", {}], ["link:/docs/page-1", "Note", {}], ["text", ", ", {}],
		["link:/docs/page-1", "the part", {}], ["text", ", ", {}],
		["link:/docs/page-1", "Note > Part", {}], ["text", " and Missing.", {}]]`))
}

func TestObsidianMarkdownLinksResolveRelativeTargetsOnly(t *testing.T) {
	blocks := impObsidian("[a](Folder/Note.md) [b](https://x.dev) [c](#top) [d](gone.md)")
	impWant(t, impInline(t, blocks[0]), mdTestParse(t, `[
		["link:/docs/page-1", "a", {}], ["text", " ", {}], ["link:https://x.dev", "b", {}],
		["text", " ", {}], ["link:#top", "c", {}], ["text", " d", {}]]`))
}

func TestObsidianEmbedsBecomeImageFileBlocksOrLinks(t *testing.T) {
	blocks := impObsidian("![[img.png]]\n\n![[Note]] and ![[nothing.png]]\n\n![[doc.pdf]]\n\n![alt](assets/img.png)\n\nRead [the spec](doc.pdf).")
	impWant(t, impTypes(blocks), []any{"image", "paragraph", "file", "image", "paragraph", "file"})
	impWant(t, blocks, "/files/img", 0, "props", "url")
	impWant(t, blocks, "img.png", 0, "props", "name")
	impWant(t, impInline(t, blocks[1]), mdTestParse(t, `[
		["link:/docs/page-1", "Note", {}], ["text", " and nothing.png", {}]]`))
	impWant(t, blocks, "/files/pdf", 2, "props", "url")
	impWant(t, blocks, "doc.pdf", 2, "props", "name")
	impWant(t, blocks, "alt", 3, "props", "name")
	impWant(t, impInline(t, blocks[4]), mdTestParse(t, `[["text", "Read the spec.", {}]]`))
	impWant(t, blocks, "/files/pdf", 5, "props", "url")
}

func TestObsidianCalloutsBecomeCalloutBlocks(t *testing.T) {
	blocks := impObsidian("> [!warning]- Careful now\n> First line\n>\n> Second paragraph\n\n> [!tip]\n> Body\n\n> plain quote")
	impWant(t, blocks, "callout", 0, "type")
	impWant(t, blocks, "⚠️", 0, "props", "emoji")
	impWant(t, blocks, "orange", 0, "props", "backgroundColor")
	impWant(t, impInline(t, blocks[0]), mdTestParse(t, `[["text", "Careful now", {"bold": true}]]`))
	children, _ := getArray(blocks[0], "children")
	impWant(t, len(children), 2)
	impWant(t, impInline(t, children[0]), "First line", 0, 1)
	impWant(t, impInline(t, children[1]), "Second paragraph", 0, 1)

	impWant(t, blocks, "callout", 1, "type")
	impWant(t, blocks, "🔥", 1, "props", "emoji")
	impWant(t, impInline(t, blocks[1]), "Tip", 0, 1)
	impWant(t, impInline(t, atPath(t, blocks, 1, "children", 0)), "Body", 0, 1)

	impWant(t, blocks, "quote", 2, "type")
}

func TestObsidianHighlightsCommentsAndFrontmatter(t *testing.T) {
	blocks := impObsidian("---\ntags: [a]\n---\n# Title\n\nA ==marked **bold**== end %%hidden%% and == alone\n\n%%\nblock comment\n%%\n\n`==code== %%kept%%`")
	impWant(t, blocks, "heading", 0, "type")
	impWant(t, impInline(t, blocks[1]), mdTestParse(t, `[
		["text", "A ", {}], ["text", "marked ", {"backgroundColor": "yellow"}],
		["text", "bold", {"bold": true, "backgroundColor": "yellow"}],
		["text", " end  and == alone", {}]]`))
	impWant(t, impInline(t, blocks[2]), mdTestParse(t, `[["text", "==code== %%kept%%", {"code": true}]]`))
	impWant(t, len(blocks), 3)
}

func TestObsidianListsLinkAndEmbedTargets(t *testing.T) {
	links := ObsidianLinks("[[Note#H|x]] ![[img.png]] [a](My%20Note.md) [b](https://x.dev) %%[[Hidden]]%%\n\n```\n[[InCode]]\n```")
	want := []ObsidianLink{{"Note#H", LinkKindLink}, {"img.png", LinkKindEmbed}, {"My Note.md", LinkKindLink}}
	if len(links) != len(want) {
		t.Fatalf("%v", links)
	}
	for i := range want {
		if links[i] != want[i] {
			t.Errorf("link %d: %v, want %v", i, links[i], want[i])
		}
	}
}
