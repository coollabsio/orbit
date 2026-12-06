package doc

// Golden tests of BlocksToMarkdownWithSpans, Merge and BlockCount against the oracle of the Orbit 0.5.1 server (see
// golden_test.go). Made-up content only.

import (
	"fmt"
	"strings"
	"testing"
)

func spansJSON(spans []Span) []any {
	out := make([]any, len(spans))
	for i, span := range spans {
		out[i] = map[string]any{
			"full":     []any{Int(int64(span.Full.Start)), Int(int64(span.Full.End))},
			"head":     []any{Int(int64(span.Head.Start)), Int(int64(span.Head.End))},
			"children": spansJSON(span.Children),
		}
	}
	return out
}

// safeMerge reports a Go panic as a test error.
func safeMerge(t *testing.T, base []any, markdown string, members []Member) (out any) {
	t.Helper()
	defer func() {
		if message := recover(); message != nil {
			t.Errorf("Go panicked: %v", message)
			out = map[string]any{"go panic": fmt.Sprint(message)}
		}
	}()
	return Merge(base, markdown, members, KeepLinks{})
}

func goldenOK(t *testing.T, name string, request map[string]any) any {
	t.Helper()
	response := golden(t, name, request)
	if message, ok := response["panic"]; ok {
		t.Fatalf("%s: Rust panicked: %v", name, message)
	}
	if message, ok := response["error"]; ok {
		t.Fatalf("%s: oracle error: %v", name, message)
	}
	return response["ok"]
}

var exportGoldens = map[string]string{
	"headings": `[
		{"type": "heading", "props": {"level": 1}, "content": "One"},
		{"type": "heading", "props": {"level": "2"}, "content": " Two\nlines "},
		{"type": "heading", "props": {"level": 2.7}, "content": [{"type": "text", "text": "Float", "styles": {"italic": "true"}}]},
		{"type": "heading", "props": {}, "content": "No level", "children": [{"type": "paragraph", "content": "child"}]},
		{"type": "heading", "props": {"level": 0}, "content": "Zero"},
		{"type": "heading", "props": {"level": -3}, "content": "   "},
		{"type": "heading", "props": {"level": 12345678901234567890}, "content": "Huge"},
		{"type": "heading", "props": {"level": " 4 "}, "content": "#Hash"}]`,
	"lists": `[
		{"type": "bulletListItem", "content": "- dash start", "children": [
			{"type": "numberedListItem", "props": {"start": 0}, "content": "zero"},
			{"type": "numberedListItem", "content": "next"},
			{"type": "paragraph", "content": "para child"},
			{"type": "checkListItem", "props": {"checked": "true"}, "content": "# box"}]},
		{"type": "bulletListItem", "content": "", "children": [{"type": "bulletListItem", "content": "under empty"}]},
		{"type": "bulletListItem", "content": "", "children": []},
		{"type": "toggleListItem", "content": "first\n2. second line", "children": [
			{"type": "numberedListItem", "props": {"start": 7}, "content": "seven"}]},
		{"type": "numberedListItem", "props": {"start": 5}, "content": "five"},
		{"type": "numberedListItem", "props": {"start": 1}, "content": "restart ignored"},
		{"type": "bulletListItem", "content": "bullet"},
		{"type": "numberedListItem", "props": {"start": 1}, "content": "one"},
		{"type": "numberedListItem", "props": {"start": "x"}, "content": "bad start"},
		{"type": "checkListItem", "props": {"checked": false}, "content": [], "children": [{"type": "quote", "content": "q"}]},
		{"type": "bulletListItem", "content": "1234567890. long number", "children": [
			{"type": "bulletListItem", "content": "   "}]},
		{"type": "numberedListItem", "content": "x", "children": [{"type": "numberedListItem", "props": {"start": 2}, "content": "two"}]}]`,
	"quotes_callouts": `[
		{"type": "quote", "content": "", "children": []},
		{"type": "quote", "content": "> nested marker\n\nblank above", "children": [
			{"type": "quote", "content": "inner"}, {"type": "paragraph", "content": ""}, {"type": "paragraph", "content": "after"}]},
		{"type": "callout", "props": {"emoji": "  "}, "content": "no emoji"},
		{"type": "callout", "props": {"emoji": "⚠️"}, "content": ""},
		{"type": "callout", "props": {"emoji": "🔥"}, "content": "+ plus\n= eq", "children": [{"type": "codeBlock", "content": "x"}]},
		{"type": "callout", "props": {}, "content": [], "children": []}]`,
	"code_divider": `[
		{"type": "codeBlock", "props": {"language": " ja va` + "`" + ` "}, "content": "a ` + "````" + ` b"},
		{"type": "codeBlock", "props": {"language": "text"}, "content": [{"type": "text", "text": "styled", "styles": {"bold": true}}, "plain"]},
		{"type": "codeBlock", "content": "line\n\nline", "children": [{"type": "paragraph", "content": "after code"}]},
		{"type": "divider", "children": [{"type": "divider"}]}]`,
	"tables": `[
		{"type": "table", "content": {"type": "tableContent", "rows": [
			{"cells": [{"type": "tableCell", "props": {"colspan": 3}, "content": "wide"}, "x"]},
			{"cells": [{"type": "tableCell", "props": {"colspan": 0}, "content": [{"type": "math", "props": {"latex": "a|b$"}}]}, {"type": "tableCell", "content": null}]},
			{"cells": [{"type": "tableCell", "props": {"colspan": 999}, "content": "huge"}]},
			{"cells": [[{"type": "link", "href": "https://e.com/?a|b", "content": [{"type": "text", "text": "p|q\nr", "styles": {"bold": true}}]}, {"type": "link", "href": "x|y", "content": ""}]]},
			{},
			{"cells": [{"type": "notACell", "content": "obj"}, 5, null, " | pad | "]}]}},
		{"type": "table", "content": {"rows": []}},
		{"type": "table", "content": {"rows": [{"cells": []}]}},
		{"type": "table", "content": "not rows", "children": [{"type": "paragraph", "content": "after table"}]}]`,
	"marks": `[
		{"type": "paragraph", "content": [
			{"type": "text", "text": "all", "styles": {"bold": true, "italic": true, "underline": true, "strike": true}},
			{"type": "text", "text": " \tspaced\t ", "styles": {"bold": true}},
			{"type": "text", "text": "  ", "styles": {"italic": true}},
			{"type": "text", "text": "` + "``a`" + `", "styles": {"code": true, "bold": true}},
			{"type": "text", "text": " both ", "styles": {"code": true}},
			{"type": "text", "text": "   ", "styles": {"code": true}},
			{"type": "text", "text": "_a_b_ é_é 1_2 _x ক_ি", "styles": {}},
			{"type": "text", "text": "two\nlines", "styles": {"strike": true}},
			"bare string",
			{"type": "unknownInline", "content": [{"type": "text", "text": "inner", "styles": {"underline": true}}]},
			{"text": "no type", "styles": {"code": "false"}},
			42]},
		{"type": "paragraph", "content": "  # indented hash\n   12) paren\n1234567890) too long\n=== \n+\n>"},
		{"type": "paragraph", "content": "\\ ` + "`" + ` * [ ] < > ~ | !"}]`,
	"links_mentions_math": `[
		{"type": "paragraph", "content": [
			{"type": "link", "href": "https://e.com/a b(c)<d>", "content": "spaced"},
			{"type": "link", "href": "https://e.com/empty", "content": []},
			{"type": "link", "href": "  ", "content": "no href"},
			{"type": "link", "content": [{"type": "text", "text": "missing href", "styles": {"italic": true}}]},
			{"type": "link", "href": "https://e.com/[x]_y", "content": [" "]},
			{"type": "link", "href": "/two", "content": [{"type": "text", "text": "a\nb", "styles": {}}, {"type": "mention", "props": {"name": "Ignored"}}]},
			{"type": "mention", "props": {"userId": "u1"}},
			{"type": "mention", "props": {"userId": "u2", "name": "  "}},
			{"type": "mention", "props": {"name": "No Id_"}},
			{"type": "mention"},
			{"type": "math", "props": {"latex": "x\ny\r$\\\\|"}},
			{"type": "math", "props": {}},
			{"type": "math"}]},
		{"type": "heading", "props": {"level": 3}, "content": [{"type": "mention", "props": {"name": "Head"}}, {"type": "math", "props": {"latex": "|"}}, {"type": "link", "href": "/h", "content": "L\nM"}]}]`,
	"media": `[
		{"type": "image", "props": {"url": "https://e.com/i.png", "name": "  ", "caption": " The cap_ "}},
		{"type": "image", "props": {"url": "https://e.com/j.png"}},
		{"type": "image", "props": {"url": "", "caption": "orphan caption"}, "children": [{"type": "paragraph", "content": "child of image"}]},
		{"type": "file", "props": {"url": "https://e.com/dir/"}},
		{"type": "file", "props": {"url": "doc.pdf", "caption": "File cap"}},
		{"type": "video", "props": {"url": "https://e.com/v.mp4", "name": "Clip [1]", "caption": "  "}},
		{"type": "audio", "props": {"url": "https://e.com/a\u0001\u007f.mp3"}},
		{"type": "file", "props": {"caption": "no url"}},
		{"type": "page", "props": {"pageId": "0199a0b0-0000-7000-8000-000000000001"}, "children": [{"type": "paragraph", "content": "after page"}]},
		{"type": "page", "props": {"pageId": ""}},
		{"type": "page"},
		{"type": "database", "props": {"databaseId": "0199a0b0-0000-7000-8000-000000000002", "linkId": "l"}},
		{"type": "database", "props": {}}]`,
	"separators": `[
		{"type": "paragraph", "content": "p"},
		{"type": "bulletListItem", "content": "b1"},
		{"type": "bulletListItem", "content": "b2"},
		{"type": "checkListItem", "content": "c"},
		{"type": "numberedListItem", "content": "n1"},
		{"type": "numberedListItem", "content": "n2"},
		{"type": "paragraph", "content": []},
		{"type": "paragraph", "content": []},
		{"type": "numberedListItem", "props": {"start": 4}, "content": "n4"},
		{"type": "bulletListItem", "content": "b3"},
		{"type": "numberedListItem", "props": {"start": 9}, "content": "n9"},
		{"type": "paragraph", "content": []},
		{"type": "mystery", "content": "unknown"},
		"string block",
		{"type": "paragraph", "content": []}]`,
	"spans_nested": `[
		{"type": "paragraph", "content": []},
		{"type": "callout", "props": {"emoji": "🧪"}, "content": "head\nsecond", "children": [
			{"type": "bulletListItem", "content": "item", "children": [
				{"type": "paragraph", "content": ""},
				{"type": "heading", "props": {"level": 2}, "content": "deep", "children": [{"type": "paragraph", "content": "deeper"}]},
				{"type": "checkListItem", "content": "", "children": [{"type": "paragraph", "content": "x"}]}]},
			{"type": "paragraph", "content": ""}]},
		{"type": "numberedListItem", "content": "", "children": []},
		{"type": "quote", "content": "", "children": [{"type": "paragraph", "content": "only child"}]},
		{"type": "bulletListItem", "content": "a\nb", "children": [{"type": "bulletListItem", "content": "c"}]}]`,
}

func TestGoldenBlocksToMarkdown(t *testing.T) {
	for name, blocks := range exportGoldens {
		request := map[string]any{"op": "blocks_to_markdown", "blocks": mdTestParse(t, blocks)}
		want := goldenOK(t, "export_"+name, request)
		markdown, spans := BlocksToMarkdownWithSpans(mdTestBlocks(t, blocks), KeepLinks{})
		assertSame(t, name, request, map[string]any{"markdown": markdown, "spans": spansJSON(spans)}, want)
	}
}

func TestGoldenBlockCount(t *testing.T) {
	cases := map[string]string{
		"empty":            `[]`,
		"trailing":         `[{"type": "heading", "content": "h", "children": [{"type": "paragraph"}, {"type": "x", "children": [{}]}]}, {"type": "paragraph", "content": []}]`,
		"trailing_string":  `[{"type": "paragraph", "content": "", "children": null}]`,
		"not_trailing":     `[{"type": "paragraph", "content": [], "children": [{"type": "paragraph"}]}]`,
		"children_not_arr": `[{"type": "quote", "children": "x"}, {"type": "paragraph", "content": {}}]`,
	}
	for name, blocks := range cases {
		request := map[string]any{"op": "block_count", "blocks": mdTestParse(t, blocks)}
		want := goldenOK(t, "block_count_"+name, request)
		assertSame(t, name, request, Int(int64(BlockCount(mdTestBlocks(t, blocks)))), want)
	}
}

// mergeBase is a made-up document with every kind of block for the merge goldens.
const mergeBase = `[
	{"id": "h1", "type": "heading", "props": {"level": 1, "textColor": "red"}, "content": [{"type": "text", "text": "Garden plan", "styles": {}}], "children": []},
	{"id": "th", "type": "heading", "props": {"level": 2, "isToggleable": true}, "content": [{"type": "text", "text": "Toggle", "styles": {}}], "children": [
		{"id": "th-c", "type": "paragraph", "props": {}, "content": [{"type": "text", "text": "hidden under toggle", "styles": {}}], "children": []}]},
	{"id": "p1", "type": "paragraph", "props": {"backgroundColor": "yellow"}, "content": [
		{"type": "text", "text": "Plant ", "styles": {"textColor": "green"}},
		{"type": "text", "text": "tomatoes", "styles": {"bold": true}},
		{"type": "text", "text": " and beans with ", "styles": {}},
		{"type": "mention", "props": {"userId": "0199a0b0-0000-7000-8000-0000000000a1", "name": "Ann Lee"}},
		{"type": "text", "text": " today ", "styles": {"textColor": "blue"}},
		{"type": "link", "href": "https://e.com/seeds", "content": [{"type": "text", "text": "seeds", "styles": {}}]}], "children": []},
	{"id": "e1", "type": "paragraph", "props": {}, "content": [], "children": []},
	{"id": "b1", "type": "bulletListItem", "props": {}, "content": [{"type": "text", "text": "Water", "styles": {}}], "children": [
		{"id": "b1-n", "type": "numberedListItem", "props": {"start": 3}, "content": [{"type": "text", "text": "Morning", "styles": {}}], "children": []},
		{"id": "b1-c", "type": "checkListItem", "props": {"checked": true}, "content": [{"type": "text", "text": "Evening", "styles": {}}], "children": []}]},
	{"id": "tg", "type": "toggleListItem", "props": {}, "content": [{"type": "text", "text": "Tools", "styles": {}}], "children": [
		{"id": "tg-c", "type": "paragraph", "props": {}, "content": [{"type": "text", "text": "rake", "styles": {}}], "children": []}]},
	{"id": "q1", "type": "quote", "props": {}, "content": [{"type": "text", "text": "Quoted", "styles": {"italic": true}}], "children": []},
	{"id": "co", "type": "callout", "props": {"emoji": "🌱", "backgroundColor": "green"}, "content": [{"type": "text", "text": "Sprout", "styles": {}}], "children": [
		{"id": "co-c", "type": "paragraph", "props": {}, "content": [{"type": "text", "text": "inside callout", "styles": {}}], "children": []}]},
	{"id": "cb", "type": "codeBlock", "props": {"language": "text"}, "content": [{"type": "text", "text": "dig()", "styles": {}}], "children": []},
	{"id": "cb2", "type": "codeBlock", "props": {"language": "rust"}, "content": [{"type": "text", "text": "fn grow() {}", "styles": {}}], "children": []},
	{"id": "dv", "type": "divider", "props": {}, "children": []},
	{"id": "im", "type": "image", "props": {"url": "https://e.com/bed.png", "name": "", "caption": "Bed", "previewWidth": 300}, "children": []},
	{"id": "im2", "type": "image", "props": {"url": "https://e.com/row.png", "name": "row.png", "caption": ""}, "children": []},
	{"id": "fi", "type": "file", "props": {"url": "https://e.com/files/plan.pdf", "name": "", "caption": "The plan"}, "children": []},
	{"id": "fi2", "type": "video", "props": {"url": "https://e.com/v.mp4", "name": "Walkthrough", "caption": ""}, "children": []},
	{"id": "pg", "type": "page", "props": {"pageId": "0199a0b0-0000-7000-8000-000000000001"}, "children": []},
	{"id": "db", "type": "database", "props": {"databaseId": "0199a0b0-0000-7000-8000-000000000002", "linkId": "v"}, "children": []},
	{"id": "tb", "type": "table", "props": {"textColor": "default"}, "content": {"type": "tableContent", "columnWidths": [100, null, 80], "headerRows": 1, "rows": [
		{"cells": [
			{"type": "tableCell", "props": {"colspan": 2, "backgroundColor": "red"}, "content": [{"type": "text", "text": "Crop", "styles": {}}]},
			{"type": "tableCell", "props": {}, "content": [{"type": "text", "text": "Month", "styles": {}}]}]},
		{"cells": [
			{"type": "tableCell", "props": {"textColor": "blue"}, "content": [{"type": "text", "text": "Kale", "styles": {"textColor": "green"}}]},
			{"type": "tableCell", "props": {}, "content": [{"type": "text", "text": "Leaf", "styles": {}}]},
			{"type": "tableCell", "props": {}, "content": [{"type": "text", "text": "May", "styles": {}}]}]}]}, "children": []},
	{"id": "p2", "type": "paragraph", "props": {}, "content": [{"type": "text", "text": "Last words", "styles": {}}], "children": []},
	{"id": "e2", "type": "paragraph", "props": {}, "content": [], "children": []}]`

type mergeEdit struct{ from, to string }

// mergeGoldens edit the Markdown of mergeBase.
var mergeGoldens = map[string][]mergeEdit{
	"unchanged":          nil,
	"trailing_space":     {{"Last words", "Last words  "}},
	"edit_word":          {{"tomatoes", "peppers"}},
	"edit_after_mention": {{" today", " tonight"}},
	"edit_mention_text":  {{"@Ann Lee", "@Ann Lee and @Bob Stone"}},
	"delete_line":        {{"> *Quoted*\n\n", ""}},
	"insert_paragraph":   {{"## Toggle\n", "A new line\n\n## Toggle\n"}},
	"move_block":         {{"---\n\n", ""}, {"Last words\n", "Last words\n\n---\n"}},
	"heading_level":      {{"# Garden plan", "### Garden plan"}},
	"toggle_child":       {{"hidden under toggle", "shown under toggle"}},
	"list_props":         {{"  3. Morning", "  8. Morning"}, {"- [x] Evening", "- [ ] Evening"}},
	"list_to_paragraph":  {{"- Tools", "Tools"}},
	"callout_edit":       {{"> 🌱 Sprout", "> 🌱 Seedling"}, {"> inside callout", "> inside, edited"}},
	"callout_to_quote":   {{"> 🌱 Sprout", "> Sprout"}},
	"code_edits":         {{"dig()", "dig(deep)"}, {"```rust", "```go"}},
	"code_language_only": {{"```rust", "```"}},
	"image_edits":        {{"![Bed](https://e.com/bed.png)", "![Bed](https://e.com/bed2.png)"}, {"*Bed*", "*Raised bed*"}},
	"image_name":         {{"![row.png]", "![Row]"}},
	"file_edits":         {{"[plan.pdf](https://e.com/files/plan.pdf)", "[Plan v2](https://e.com/files/plan2.pdf)"}, {"*The plan*", "*New plan*"}},
	"file_caption_drop":  {{"\n\n*The plan*", ""}},
	"file_to_text":       {{"[Walkthrough](https://e.com/v.mp4)", "Walkthrough"}},
	"page_relabel":       {{"[Untitled](/docs/0199a0b0-0000-7000-8000-000000000001)", "[Renamed](/docs/0199a0b0-0000-7000-8000-000000000001)"}},
	"page_relink":        {{"[Untitled](/docs/0199a0b0-0000-7000-8000-000000000001)", "[Other](https://e.com/other)"}},
	"table_cell":         {{"| Kale |", "| Chard |"}},
	"table_span_filled":  {{"| Crop |  |", "| Crop | Kind |"}},
	"table_new_column":   {{"| Crop |  | Month |", "| Crop |  | Month | Note |"}, {"| --- | --- | --- |", "| --- | --- | --- | --- |"}},
	"table_new_row":      {{"| Kale | Leaf | May |", "| Kale | Leaf | May |\n| Leek | Stem | June |"}},
	"delete_all":         {{"", ""}},
	"rewrite_all_two":    nil,
}

func mergeMarkdown(t *testing.T, name string, base []any) string {
	t.Helper()
	markdown := BlocksToMarkdown(base, KeepLinks{})
	switch name {
	case "delete_all":
		return ""
	case "rewrite_all_two":
		return "# Fresh\n\nOnly this\n"
	}
	for _, e := range mergeGoldens[name] {
		markdown = editOnce(t, markdown, e.from, e.to)
	}
	return markdown
}

func TestGoldenMerge(t *testing.T) {
	members := []any{
		[]any{"0199a0b0-0000-7000-8000-0000000000a1", "Ann Lee"},
		[]any{"0199a0b0-0000-7000-8000-0000000000b2", "Bob Stone"},
	}
	goMembers := []Member{{"0199a0b0-0000-7000-8000-0000000000a1", "Ann Lee"}, {"0199a0b0-0000-7000-8000-0000000000b2", "Bob Stone"}}
	for name := range mergeGoldens {
		base := mdTestBlocks(t, mergeBase)
		markdown := mergeMarkdown(t, name, base)
		request := map[string]any{"op": "merge", "base": mdTestParse(t, mergeBase), "markdown": markdown, "members": members}
		want := goldenOK(t, "merge_"+name, request)
		assertSame(t, name, request, safeMerge(t, base, markdown, goMembers), want)
	}
}

// Merges that build their documents: large gaps (no unique lines, past the line-by-line and the
// pair-by-pair limits), deep nesting, and invisible blocks.
func TestGoldenMergeGenerated(t *testing.T) {
	paragraphs := func(count int, text string) []any {
		blocks := make([]any, count)
		for i := range blocks {
			blocks[i] = map[string]any{"type": "paragraph", "content": text}
		}
		return blocks
	}
	deep := func(levels int) []any {
		var block any = map[string]any{"id": fmt.Sprintf("d%d", levels), "type": "bulletListItem", "content": "leaf"}
		for level := levels - 1; level >= 0; level-- {
			block = map[string]any{"id": fmt.Sprintf("d%d", level), "type": "bulletListItem", "content": fmt.Sprint("level ", level), "children": []any{block}}
		}
		return []any{block}
	}
	toggles := func(levels int) []any {
		var block any = map[string]any{"type": "paragraph", "content": "bottom"}
		for level := levels - 1; level >= 0; level-- {
			block = map[string]any{"id": fmt.Sprintf("t%d", level), "type": "heading", "props": map[string]any{"level": Int(2)}, "content": fmt.Sprint("t", level), "children": []any{block}}
		}
		return []any{block}
	}
	cases := []struct {
		name string
		base []any
		edit func(string) string
	}{
		{"large_gap", paragraphs(260, "same"), func(string) string { return strings.Repeat("other\n\n", 260) }},
		{"gap_lcs", paragraphs(40, "same"), func(m string) string { return strings.Replace(m, "same", "first", 1) + "same\n" }},
		{"deep_list_edit", deep(52), func(m string) string { return strings.Replace(m, "leaf", "new leaf", 1) }},
		{"deep_toggles", toggles(52), func(m string) string { return strings.Replace(m, "bottom", "changed bottom", 1) }},
		{"invisible_blocks", mdTestBlocks(t, `[
			{"id": "a", "type": "paragraph", "content": []}, {"id": "b", "type": "paragraph", "content": "B"},
			{"id": "c", "type": "paragraph", "content": []}, {"id": "d", "type": "paragraph", "content": "D"},
			{"id": "e", "type": "paragraph", "content": []}, {"id": "f", "type": "paragraph", "content": []}]`),
			func(m string) string { return strings.Replace(strings.Replace(m, "B\n\n", "", 1), "D", "D2", 1) }},
		{"swap_with_children", mdTestBlocks(t, `[
			{"id": "x", "type": "heading", "props": {"level": 2}, "content": "X", "children": [{"id": "x1", "type": "paragraph", "content": "x child"}]},
			{"id": "y", "type": "heading", "props": {"level": 2}, "content": "Y", "children": [{"id": "y1", "type": "paragraph", "content": "y child"}]}]`),
			func(string) string { return "## Y\n\ny child\n\n## X\n\nx child\n" }},
	}
	for _, c := range cases {
		markdown := c.edit(BlocksToMarkdown(c.base, KeepLinks{}))
		request := map[string]any{"op": "merge", "base": roundTrip(c.base), "markdown": markdown}
		want := goldenOK(t, "merge_"+c.name, request)
		assertSame(t, c.name, request, safeMerge(t, mdTestBlocks(t, string(Marshal(c.base))), markdown, nil), want)
	}
}
