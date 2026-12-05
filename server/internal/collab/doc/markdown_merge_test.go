package doc

// What the Markdown does not change stays exactly as it was, and changed blocks keep what Markdown
// cannot show.

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestTheDiffKeepsUniqueAndCommonLines(t *testing.T) {
	cases := []struct {
		a, b []string
		want []int
	}{
		{[]string{"a", "b", "", "c", "d", ""}, []string{"a", "x", "", "c", "d", "", "e"}, []int{0, -1, 2, 3, 4, 5}},
		{nil, []string{"a"}, []int{}},
		{[]string{"a", "a"}, []string{"a"}, []int{0, -1}},
	}
	for _, c := range cases {
		if got := lineDiff(c.a, c.b); !slices.Equal(got, c.want) {
			t.Errorf("diff(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func collabFixture(t testing.TB, name string) []any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(rustFixtures, "collab", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	blocks, _ := getArray(mdTestParse(t, string(data)), "expected")
	return blocks
}

func mergeKeep(base []any, markdown string) []any { return Merge(base, markdown, nil, KeepLinks{}) }

// edit is markdown with from replaced by to (exactly once).
func editOnce(t testing.TB, markdown, from, to string) string {
	t.Helper()
	if n := strings.Count(markdown, from); n != 1 {
		t.Fatalf("%q occurs %d times in %s", from, n, markdown)
	}
	return strings.Replace(markdown, from, to, 1)
}

func findBlock(blocks []any, id string) any {
	stack := slices.Clone(blocks)
	for len(stack) > 0 {
		block := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if get(block, "id") == id {
			return block
		}
		children, _ := getArray(block, "children")
		stack = append(stack, children...)
	}
	return nil
}

// outline is the ids of every block, depth first, with their depth.
func blockOutline(blocks []any) []string {
	var out []string
	var walk func([]any, int)
	walk = func(blocks []any, depth int) {
		for _, block := range blocks {
			id, _ := getStr(block, "id")
			out = append(out, fmt.Sprintf("%s@%d", id, depth))
			children, _ := getArray(block, "children")
			walk(children, depth+1)
		}
	}
	walk(blocks, 0)
	return out
}

// othersUnchanged asserts that every block of base except changed is in merged, equal to
// before (children compared by outline).
func othersUnchanged(t *testing.T, base, merged []any, changed ...string) {
	t.Helper()
	strip := func(block any) any {
		out := Clone(block).(map[string]any)
		children, _ := getArray(block, "children")
		out["children"] = strings.Join(blockOutline(children), ",")
		return out
	}
	var walk func([]any)
	walk = func(blocks []any) {
		for _, block := range blocks {
			children, _ := getArray(block, "children")
			walk(children)
			id, _ := getStr(block, "id")
			if slices.Contains(changed, id) {
				continue
			}
			found := findBlock(merged, id)
			if found == nil {
				t.Errorf("%s is gone: %s", id, Marshal(merged))
				continue
			}
			if !Equal(strip(found), strip(block)) {
				t.Errorf("%s changed:\n %s\n %s", id, Marshal(strip(found)), Marshal(strip(block)))
			}
		}
	}
	walk(base)
}

func atPath(t testing.TB, value any, path ...any) any {
	t.Helper()
	for _, step := range path {
		switch s := step.(type) {
		case string:
			value = get(value, s)
		case int:
			items, _ := asArray(value)
			if s < 0 {
				s += len(items)
			}
			if s < 0 || s >= len(items) {
				return nil
			}
			value = items[s]
		}
	}
	return value
}

func assertSameJSON(t *testing.T, label string, got any, want string) {
	t.Helper()
	if !Equal(roundTrip(got), mdTestParse(t, want)) {
		t.Errorf("%s = %s, want %s", label, Marshal(got), want)
	}
}

func TestMergeTheMarkdownOfADocumentWritesBackTheSameDocument(t *testing.T) {
	for _, name := range []string{"editor_exercise", "editor_mentions", "notion_lists", "notion_nested_page",
		"notion_table", "notion_media", "notion_callout"} {
		base := collabFixture(t, name)
		markdown := exportMD(base)
		if merged := mergeKeep(base, markdown); !Equal(merged, base) {
			t.Errorf("%s: %s", name, Marshal(merged))
		}
		// Through the full comparison too: one paragraph more at the end, the rest unchanged.
		merged := mergeKeep(base, markdown+"\nAdded at the end\n")
		var added int
		var without []any
		for _, block := range merged {
			if atPath(t, block, "content", 0, "text") == "Added at the end" {
				added++
			} else {
				without = append(without, block)
			}
		}
		if added != 1 || !Equal(without, base) {
			t.Errorf("%s: %d added, %s", name, added, Marshal(merged))
		}
	}
}

func TestMergeEditingOneParagraphKeepsItsIDPropsAndUntouchedStyles(t *testing.T) {
	base := collabFixture(t, "editor_exercise")
	merged := mergeKeep(base, editOnce(t, exportMD(base), "second line", "2nd line"))
	othersUnchanged(t, base, merged, "ex-p1")
	paragraph, old := findBlock(merged, "ex-p1"), findBlock(base, "ex-p1")
	if !Equal(get(paragraph, "props"), get(old, "props")) {
		t.Errorf("props changed")
	}
	content, _ := getArray(paragraph, "content")
	oldContent, _ := getArray(old, "content")
	// The colored runs before the edit and the links after it are the old ones.
	if !Equal(content[:6], oldContent[:6]) || !Equal(content[len(content)-4:], oldContent[len(oldContent)-4:]) {
		t.Errorf("edges changed: %s", Marshal(content))
	}
	assertSameJSON(t, "styles", atPath(t, content, 4, "styles"), `{"textColor": "red"}`)
	var text strings.Builder
	for _, item := range content {
		s, _ := getStr(item, "text")
		text.WriteString(s)
	}
	if !strings.Contains(text.String(), "2nd line 🙂 ünïcode") {
		t.Errorf("text %q", text.String())
	}
}

func TestMergeInsertedAndDeletedBlocksLeaveTheirNeighborsAlone(t *testing.T) {
	base := collabFixture(t, "editor_exercise")
	markdown := editOnce(t, exportMD(base), "## Toggle heading\n", "A new paragraph\n\n## Toggle heading\n")
	markdown = editOnce(t, markdown, "> *Quoted*\n\n", "")
	merged := mergeKeep(base, markdown)
	othersUnchanged(t, base, merged, "ex-quote")
	if findBlock(merged, "ex-quote") != nil {
		t.Errorf("ex-quote stays")
	}
	if atPath(t, merged, 0, "id") != "ex-h1" || atPath(t, merged, 2, "id") != "ex-h2" {
		t.Errorf("order %v", blockOutline(merged))
	}
	if atPath(t, merged, 1, "content", 0, "text") != "A new paragraph" {
		t.Errorf("new paragraph %s", Marshal(merged[1]))
	}
	// The new paragraph is no child of the heading before it.
	assertSameJSON(t, "heading children", atPath(t, merged, 0, "children"), `[]`)
}

func TestMergeEditedChildrenOfTogglesAndCalloutsStayWhereTheyAre(t *testing.T) {
	base := collabFixture(t, "editor_exercise")
	markdown := editOnce(t, exportMD(base), "inside", "inside, edited")
	markdown = editOnce(t, markdown, "  hidden", "  shown")
	markdown = editOnce(t, markdown, "> - nested", "> - nested and changed")
	markdown = editOnce(t, markdown, "Callout **text**", "Callout **changed**")
	merged := mergeKeep(base, markdown)
	othersUnchanged(t, base, merged, "ex-h2-c", "ex-toggle-c", "ex-callout", "ex-callout-c")
	if !slices.Equal(blockOutline(merged), blockOutline(base)) {
		t.Errorf("outline %v", blockOutline(merged))
	}
	heading := findBlock(merged, "ex-h2")
	if atPath(t, heading, "props", "isToggleable") != true || atPath(t, heading, "children", 0, "content", 0, "text") != "inside, edited" {
		t.Errorf("heading %s", Marshal(heading))
	}
	toggle := findBlock(merged, "ex-toggle")
	if atPath(t, toggle, "type") != "toggleListItem" || atPath(t, toggle, "children", 0, "content", 0, "text") != "shown" {
		t.Errorf("toggle %s", Marshal(toggle))
	}
	callout := findBlock(merged, "ex-callout")
	if atPath(t, callout, "type") != "callout" || atPath(t, callout, "props", "emoji") != "🚀" ||
		atPath(t, callout, "props", "backgroundColor") != "purple" ||
		atPath(t, callout, "children", 0, "content", 0, "text") != "nested and changed" {
		t.Errorf("callout %s", Marshal(callout))
	}
	assertSameJSON(t, "callout content", get(callout, "content"),
		`[{"type": "text", "text": "Callout ", "styles": {}}, {"type": "text", "text": "changed", "styles": {"bold": true}}]`)
}

func TestMergeVisiblePropsChangeAndInvisibleOnesStay(t *testing.T) {
	base := collabFixture(t, "editor_exercise")
	markdown := editOnce(t, exportMD(base), "  3. Numbered from three\n  4. Next", "  5. Numbered from three\n  6. Next")
	markdown = editOnce(t, markdown, "## Toggle heading", "### Toggle heading")
	markdown = editOnce(t, markdown, "- [x] Done", "- [ ] Done")
	markdown = editOnce(t, markdown, "*Caption*", "*New caption*")
	markdown = editOnce(t, markdown, "```rust", "```python")
	markdown = editOnce(t, markdown, "| Side |", "| Edge |")
	merged := mergeKeep(base, markdown)
	if !slices.Equal(blockOutline(merged), blockOutline(base)) {
		t.Errorf("outline %v", blockOutline(merged))
	}
	othersUnchanged(t, base, merged, "ex-b1-n", "ex-h2", "ex-b1-c", "ex-image", "ex-code", "ex-table")
	checks := []struct {
		got  any
		want string
	}{
		{atPath(t, findBlock(merged, "ex-b1-n"), "props", "start"), `5`},
		{atPath(t, findBlock(merged, "ex-h2"), "props", "level"), `3`},
		{atPath(t, findBlock(merged, "ex-h2"), "props", "textColor"), `"blue"`},
		{atPath(t, findBlock(merged, "ex-h2"), "props", "isToggleable"), `true`},
		{atPath(t, findBlock(merged, "ex-b1-c"), "props", "checked"), `false`},
		{atPath(t, findBlock(merged, "ex-image"), "props", "caption"), `"New caption"`},
		{atPath(t, findBlock(merged, "ex-image"), "props", "previewWidth"), `320`},
		{atPath(t, findBlock(merged, "ex-image"), "props", "textAlignment"), `"center"`},
		{atPath(t, findBlock(merged, "ex-image"), "props", "name"), `"a.png"`},
		{atPath(t, findBlock(merged, "ex-code"), "props", "language"), `"python"`},
		{atPath(t, findBlock(merged, "ex-table"), "content", "rows", 1, "cells", 0, "content", 0, "text"), `"Edge"`},
	}
	for i, check := range checks {
		assertSameJSON(t, fmt.Sprint("check ", i), check.got, check.want)
	}
	table, oldTable := findBlock(merged, "ex-table"), findBlock(base, "ex-table")
	for _, path := range [][]any{{"content", "columnWidths"}, {"content", "rows", 0}, {"content", "rows", 1, "cells", 2}} {
		if !Equal(atPath(t, table, path...), atPath(t, oldTable, path...)) {
			t.Errorf("table %v changed", path)
		}
	}
}

func TestMergeMovedBlocksKeepTheirIDAndSubPagesStaySubPages(t *testing.T) {
	base := collabFixture(t, "editor_exercise")
	markdown := editOnce(t, exportMD(base), "> *Quoted*\n\n", "") + "\n> *Quoted*\n"
	// The page link's label is the sub-page's title; another label is still that sub-page.
	page := "/docs/0199a0b0-0000-7000-8000-000000000001)"
	markdown = editOnce(t, markdown, "[Untitled]("+page, "[Renamed]("+page)
	merged := mergeKeep(base, markdown)
	othersUnchanged(t, base, merged)
	if atPath(t, merged, -1, "id") != "ex-quote" || atPath(t, findBlock(merged, "ex-page"), "type") != "page" {
		t.Errorf("merged %v", blockOutline(merged))
	}
	database := findBlock(merged, "ex-database-link")
	if get(database, "type") != "database" || !Equal(get(database, "props"), get(findBlock(base, "ex-database-link"), "props")) {
		t.Errorf("database %s", Marshal(database))
	}
}

func TestMergeMentionsStayMentionsNextToEdits(t *testing.T) {
	base := collabFixture(t, "editor_mentions")
	merged := mergeKeep(base, editOnce(t, exportMD(base), "@Bob Stone@Ann Lee", "@Bob Stone and @Ann Lee, edited"))
	var edited any
	for _, block := range merged {
		if content, ok := getArray(block, "content"); ok && len(content) >= 3 && get(content[1], "text") == " and " {
			edited = block
			break
		}
	}
	if edited == nil {
		t.Fatalf("no edited block: %s", Marshal(merged))
	}
	var old any
	for _, block := range base {
		if Equal(get(block, "id"), get(edited, "id")) {
			old = block
		}
	}
	if !Equal(atPath(t, edited, "content", 0), atPath(t, old, "content", 0)) || !Equal(atPath(t, edited, "content", 2), atPath(t, old, "content", 1)) ||
		atPath(t, edited, "content", 0, "type") != "mention" || atPath(t, edited, "content", 2, "type") != "mention" {
		t.Errorf("edited %s", Marshal(edited))
	}
}

// nesting is how deep blocks nest (1 = top level only).
func blockNesting(blocks []any) int {
	deepest := 0
	for _, entry := range blockOutline(blocks) {
		var depth int
		fmt.Sscanf(entry[strings.LastIndexByte(entry, '@')+1:], "%d", &depth)
		deepest = max(deepest, depth+1)
	}
	return deepest
}

func TestMergeDeepAndLargeDocumentsMergeQuicklyWithoutRecursingDeeply(t *testing.T) {
	if testing.Short() {
		t.Skip("large documents")
	}
	started := time.Now()
	// A list 60 levels deep: written, then written again with an edit at the bottom.
	var deep strings.Builder
	for level := range 60 {
		fmt.Fprintf(&deep, "%s- level %d\n", strings.Repeat("  ", level), level)
	}
	first := mergeKeep(nil, deep.String())
	if blockNesting(first) > MaxBlockDepth+1 {
		t.Errorf("nesting %d", blockNesting(first))
	}
	if again := mergeKeep(first, exportMD(first)); !Equal(again, first) {
		t.Errorf("deep list changed on rewrite")
	}
	edited := mergeKeep(first, strings.ReplaceAll(exportMD(first), "level 59", "level fifty-nine"))
	if !slices.Equal(blockOutline(edited)[:40], blockOutline(first)[:40]) {
		t.Errorf("deep edit moved blocks")
	}

	// 200 KB, then all of it rewritten, then one line of it edited.
	paragraphs := func(offset int, word string) string {
		var out strings.Builder
		for index := range 2000 {
			fmt.Fprintf(&out, "Paragraph %d %s\n\n", index+offset, strings.Repeat(word, 18))
		}
		return out.String()
	}
	baseMarkdown := paragraphs(0, "lorem ")
	base := mergeKeep(nil, baseMarkdown)
	merged := mergeKeep(base, paragraphs(7, "ipsum "))
	if len(merged) != 2000 || !Equal(get(merged[10], "id"), get(base[10], "id")) {
		t.Errorf("rewrite: %d blocks", len(merged))
	}
	one := mergeKeep(base, strings.ReplaceAll(baseMarkdown, "Paragraph 1000 ", "Paragraph one thousand "))
	if !slices.Equal(blockOutline(one), blockOutline(base)) || !Equal(one[1001], base[1001]) {
		t.Errorf("one edit moved blocks")
	}

	// 200 KB of one-line list items: rewritten as other items, as paragraphs, then one edit.
	items := func(word string) string {
		var out strings.Builder
		for index := range 14_000 {
			fmt.Fprintf(&out, "- %s %d\n", word, index)
		}
		return out.String()
	}
	baseMarkdown = items("item")
	base = mergeKeep(nil, baseMarkdown)
	if rewritten := mergeKeep(base, items("entry")); !Equal(get(rewritten[5], "id"), get(base[5], "id")) {
		t.Errorf("items rewrite lost ids")
	}
	if asParagraphs := mergeKeep(base, strings.ReplaceAll(baseMarkdown, "- ", "\n")); get(asParagraphs[0], "type") != "paragraph" {
		t.Errorf("not paragraphs")
	}
	one = mergeKeep(base, strings.Replace(baseMarkdown, "item 7000\n", "item seven thousand\n", 1))
	if !slices.Equal(blockOutline(one), blockOutline(base)) {
		t.Errorf("one item edit moved blocks")
	}
	// 100,000 nested quotes: read flat below the depth limit, on both sides of a merge.
	quotes := strings.Repeat("> ", 100_000) + " deep"
	first = mergeKeep(nil, quotes)
	if again := mergeKeep(first, strings.ReplaceAll(quotes, "deep", "deeper")); blockNesting(again) > MaxBlockDepth+1 {
		t.Errorf("quotes nest %d deep", blockNesting(again))
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Errorf("took %v", elapsed)
	}
}

func TestBlockCount(t *testing.T) {
	cases := []struct {
		blocks string
		want   int
	}{
		{`[]`, 0},
		{`[{"type": "paragraph"}]`, 0},
		{`[{"type": "paragraph", "content": "", "children": []}]`, 0},
		{`[{"type": "paragraph", "content": "x"}]`, 1},
		{`[{"type": "heading", "children": [{"type": "paragraph"}, {"type": "x", "children": [{}]}]}, {"type": "paragraph", "content": []}]`, 4},
	}
	for _, c := range cases {
		if got := BlockCount(mdTestBlocks(t, c.blocks)); got != c.want {
			t.Errorf("BlockCount(%s) = %d, want %d", c.blocks, got, c.want)
		}
	}
}
