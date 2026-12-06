package doc

import (
	"strings"
	"testing"
	"unicode/utf8"

	ygo "github.com/Deln0r/ygo"
)

const testPage = "0199a0b0-0000-7000-8000-000000000001"

func mustBlocks(t *testing.T, text string) []any {
	t.Helper()
	blocks, err := ParseBlocks([]byte(text))
	if err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return blocks
}

func mustValue(t *testing.T, text string) any {
	t.Helper()
	value, err := Parse([]byte(text))
	if err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return value
}

func assertJSON(t *testing.T, label string, got any, want string) {
	t.Helper()
	if !Equal(roundTrip(got), mustValue(t, want)) {
		t.Errorf("%s\n got:  %s\n want: %s", label, Marshal(got), want)
	}
}

func TestCommentBlocksLoseTheEmptyLinesAroundTheirText(t *testing.T) {
	blocks := mustBlocks(t, `[
		{"type": "paragraph", "content": [], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "  ", "styles": {}}], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "\nhi", "styles": {}}], "children": []},
		{"type": "paragraph", "content": [], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "there\n", "styles": {}}, {"type": "text", "text": "\n", "styles": {}}], "children": []},
		{"type": "paragraph", "content": [], "children": []}]`)
	assertJSON(t, "trimmed", TrimCommentBlocks(blocks), `[
		{"type": "paragraph", "content": [{"type": "text", "text": "hi", "styles": {}}], "children": []},
		{"type": "paragraph", "content": [], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "there", "styles": {}}], "children": []}]`)
	blank := mustBlocks(t, `[{"type": "paragraph", "content": [], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "\n", "styles": {}}], "children": []}]`)
	assertJSON(t, "all blank", TrimCommentBlocks(blank), `[]`)
}

func TestCommentBlocksKeepCodeImagesAndNestedBlocks(t *testing.T) {
	text := `[{"type": "image", "props": {"url": "/x.png"}, "children": []},
		{"type": "paragraph", "content": [], "children": [{"type": "paragraph", "content": [{"type": "text", "text": "x", "styles": {}}], "children": []}]},
		{"type": "paragraph", "content": [{"type": "text", "text": "x  ", "styles": {"code": true}}], "children": []}]`
	assertJSON(t, "kept", TrimCommentBlocks(mustBlocks(t, text)), text)
}

func TestLinksFollowTheEditorPolicy(t *testing.T) {
	cases := []struct{ input, want string }{
		{"https://example.com/a", "https://example.com/a"},
		{"HTTP://x.y", "HTTP://x.y"},
		{"mailto:a@b.c", "mailto:a@b.c"},
		{" java\x00script:alert(1)", ""},
		{"javascript:alert(1)", ""},
		{"data:text/html,x", ""},
		{"example.com/x", "https://example.com/x"},
		{"example.com:8080/x", "https://example.com:8080/x"},
		{"localhost:3000", ""},
		{"/relative", ""},
		{"#frag", ""},
		{"", ""},
		{"noDot", ""},
		{"/docs/" + testPage, "/docs/" + testPage},
		{"/docs/" + testPage + "/x", ""},
	}
	for _, c := range cases {
		got, ok := NormalizeLinkHref(c.input)
		if ok != (c.want != "") || got != c.want {
			t.Errorf("NormalizeLinkHref(%q) = %q, %v; want %q", c.input, got, ok, c.want)
		}
	}
}

func TestFileURLsFollowTheEditorPolicy(t *testing.T) {
	file := "/api/v1/workspaces/" + testPage + "/pages/" + testPage + "/files/" + testPage
	for url, safe := range map[string]bool{
		"": true, file: true, "https://cdn.example.com/a.png": true, "http://cdn.example.com/a.png": true,
		"https:///x": false, "https://a b": false, "javascript:alert(1)": false,
		"data:image/png;base64,AA": false, "/api/v1/other": false,
	} {
		if IsSafeFileURL(url) != safe {
			t.Errorf("IsSafeFileURL(%q) = %v", url, !safe)
		}
	}
}

// repairDoc writes blocks into a fresh document, runs edit (raw edits), and returns it.
func repairDoc(t *testing.T, blocks string, edit func(*ygo.TransactionMut, *ygo.XmlFragment)) *ygo.Doc {
	t.Helper()
	d := NewDoc(0)
	txn := d.WriteTxn()
	fragment := ygo.XmlFragmentIn(txn, Fragment)
	WriteBlocks(txn, fragment, mustBlocks(t, blocks))
	if edit != nil {
		edit(txn, fragment)
	}
	txn.Commit()
	return d
}

func repair(d *ygo.Doc, policy *LinkPolicy) bool {
	txn := d.WriteTxn()
	defer txn.Commit()
	fragment := ygo.XmlFragmentIn(txn, Fragment)
	if policy != nil {
		return RepairDocumentFor(txn, fragment, *policy, true)
	}
	return RepairDocument(txn, fragment)
}

func TestLiveDocumentsAreRepairedInPlace(t *testing.T) {
	d := repairDoc(t, `[{"id": "i", "type": "image", "props": {"url": "javascript:alert(1)"}},
		{"id": "p", "type": "paragraph", "content": [
			{"type": "link", "href": "javascript:alert(1)", "content": "bad"},
			{"type": "text", "text": " ", "styles": {}},
			{"type": "link", "href": "https://ok.example", "content": "good"}]}]`, nil)
	if !repair(d, nil) {
		t.Fatal("not repaired")
	}
	blocks := DocToBlocks(d)
	assertJSON(t, "url", get(get(blocks[0], "props"), "url"), `""`)
	assertJSON(t, "content", get(blocks[1], "content"), `[
		{"type": "text", "text": "bad ", "styles": {}},
		{"type": "link", "href": "https://ok.example", "content": [{"type": "text", "text": "good", "styles": {}}]}]`)
	if repair(d, nil) {
		t.Error("a repaired document needs no further repair")
	}
}

func TestBlocksAreSanitizedLikeToEditorContent(t *testing.T) {
	sanitized := SanitizeBlocks(mustBlocks(t, `[
		{"type": "paragraph", "content": [
			{"type": "link", "href": "javascript:x", "content": [{"type": "text", "text": "bad", "styles": {}}]},
			{"type": "link", "href": "example.com", "content": [{"type": "text", "text": "ok", "styles": {}}]}
		], "children": [{"type": "video"}, {"type": "image", "props": {"url": "data:x"}}]},
		{"type": "unknown"}]`))
	if len(sanitized) != 1 {
		t.Fatalf("%s", Marshal(sanitized))
	}
	assertJSON(t, "content", get(sanitized[0], "content"), `[
		{"type": "text", "text": "bad", "styles": {}},
		{"type": "link", "href": "https://example.com", "content": [{"type": "text", "text": "ok", "styles": {}}]}]`)
	assertJSON(t, "children", get(sanitized[0], "children"), `[{"type": "image", "props": {"url": ""}}]`)
}

func TestMentionsKeepAUUIDUserAndANameOnly(t *testing.T) {
	user := "0199A0B0-0000-7000-8000-0000000000A1"
	lower := strings.ToLower(user)
	sanitized := SanitizeBlocks(mustBlocks(t, `[{"type": "paragraph", "content": [
		{"type": "mention", "props": {"userId": "`+user+`", "name": "Ann", "extra": 1}, "content": "x"},
		{"type": "mention", "props": {"userId": "not-a-uuid", "name": "Bob"}},
		{"type": "mention", "props": {"userId": 7}},
		{"type": "mention", "props": {"userId": "`+lower+`", "name": "`+strings.Repeat("n", 150)+`"}},
		{"type": "mention"}]}]`))
	content, _ := getArray(sanitized[0], "content")
	if len(content) != 3 {
		t.Fatalf("%s", Marshal(content))
	}
	assertJSON(t, "mention", content[0], `{"type": "mention", "props": {"userId": "`+lower+`", "name": "Ann"}}`)
	assertJSON(t, "text", content[1], `{"type": "text", "text": "@Bob", "styles": {}}`)
	if name, _ := getStr(get(content[2], "props"), "name"); utf8.RuneCountInString(name) != MentionNameMaxChars {
		t.Errorf("name of %d characters", utf8.RuneCountInString(name))
	}
}

func TestMathKeepsACappedLatexStringOnly(t *testing.T) {
	sanitized := SanitizeBlocks(mustBlocks(t, `[{"type": "paragraph", "content": [
		{"type": "math", "props": {"latex": "E=mc^2", "extra": 1}, "content": "x"},
		{"type": "math", "props": {"latex": 7}},
		{"type": "math"},
		{"type": "math", "props": {"latex": "`+strings.Repeat("x", MathLatexMaxChars+40)+`"}}]}]`))
	content, _ := getArray(sanitized[0], "content")
	if len(content) != 4 {
		t.Fatalf("%s", Marshal(content))
	}
	assertJSON(t, "math", content[0], `{"type": "math", "props": {"latex": "E=mc^2"}}`)
	assertJSON(t, "number", content[1], `{"type": "math", "props": {"latex": ""}}`)
	assertJSON(t, "missing", content[2], `{"type": "math", "props": {"latex": ""}}`)
	if latex, _ := getStr(get(content[3], "props"), "latex"); len(latex) != MathLatexMaxChars {
		t.Errorf("latex of %d characters", len(latex))
	}
}

func TestLiveMathDropsUnknownAttributesAndCutsALongSource(t *testing.T) {
	d := repairDoc(t, `[{"id": "p", "type": "paragraph", "content": [
		{"type": "math", "props": {"latex": "`+strings.Repeat("y", MathLatexMaxChars+8)+`"}}]}]`,
		func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			sanitizeElements(fragment, "math")[0].SetAttributeAny(txn, "extra", "no")
		})
	if !repair(d, nil) {
		t.Fatal("not repaired")
	}
	props := get(get(DocToBlocks(d)[0], "content").([]any)[0], "props")
	if latex, _ := getStr(props, "latex"); len(latex) != MathLatexMaxChars {
		t.Errorf("latex of %d characters", len(latex))
	}
	if _, ok := lookup(props, "extra"); ok {
		t.Error("extra kept")
	}
	if repair(d, nil) {
		t.Error("a repaired document needs no further repair")
	}
}

const (
	taskWorkspace = "0199a0b0-0000-7000-8000-0000000000f1"
	taskID        = "0199a0b0-0000-7000-8000-0000000000f2"
	otherID       = "0199a0b0-0000-7000-8000-0000000000f3"
)

var taskPolicy = LinkPolicy{Kind: DocKindTask, WorkspaceID: taskWorkspace, DocID: taskID}

func attachmentURL(workspace, task string) string {
	return "/api/v1/workspaces/" + workspace + "/tasks/" + task + "/attachments/" + otherID + "/download"
}

func sanitizedImageURL(t *testing.T, url string, policy LinkPolicy) any {
	t.Helper()
	sanitized := SanitizeBlocksFor([]any{map[string]any{"type": "image", "props": map[string]any{"url": url}}}, policy)
	return get(get(sanitized[0], "props"), "url")
}

func TestTaskPolicyFileURLs(t *testing.T) {
	cases := []struct {
		name, url string
		kept      bool
	}{
		{"own attachment", attachmentURL(taskWorkspace, taskID), true},
		{"another task of the workspace", attachmentURL(taskWorkspace, otherID), true},
		{"another workspace", attachmentURL(otherID, taskID), false},
		{"page file", "/api/v1/workspaces/" + taskWorkspace + "/pages/" + otherID + "/files/" + otherID, false},
	}
	for _, c := range cases {
		want := ""
		if c.kept {
			want = c.url
		}
		if got := sanitizedImageURL(t, c.url, taskPolicy); got != want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestTaskPolicyDropsPageAndDatabaseBlocks(t *testing.T) {
	sanitized := SanitizeBlocksFor(mustBlocks(t, `[
		{"type": "page", "props": {"pageId": "`+testPage+`"}},
		{"type": "database", "props": {"databaseId": "`+testPage+`", "linkId": ""}},
		{"type": "paragraph", "content": [{"type": "text", "text": "kept", "styles": {}}]}]`), taskPolicy)
	if len(sanitized) != 1 || get(sanitized[0], "type") != "paragraph" {
		t.Errorf("%s", Marshal(sanitized))
	}
}

func TestPagePolicyUnchanged(t *testing.T) {
	file := "/api/v1/workspaces/" + testPage + "/pages/" + testPage + "/files/" + testPage
	blocks := mustBlocks(t, `[{"type": "page", "props": {"pageId": "`+testPage+`"}},
		{"type": "image", "props": {"url": "`+file+`"}}, {"type": "image", "props": {"url": "javascript:x"}}]`)
	policy := LinkPolicy{Kind: DocKindPage, WorkspaceID: taskWorkspace, DocID: taskID}
	if !Equal(SanitizeBlocksFor(blocks, policy), SanitizeBlocks(blocks)) {
		t.Error("the page policy differs from no policy")
	}
}

func TestTaskPolicyRepairsLiveForeignAttachmentURL(t *testing.T) {
	own := attachmentURL(taskWorkspace, taskID)
	d := repairDoc(t, `[{"id": "a", "type": "image", "props": {"url": "`+own+`"}},
		{"id": "b", "type": "image", "props": {"url": "`+attachmentURL(otherID, taskID)+`"}}]`, nil)
	if !repair(d, &taskPolicy) {
		t.Fatal("not repaired")
	}
	blocks := DocToBlocks(d)
	if get(get(blocks[0], "props"), "url") != own || get(get(blocks[1], "props"), "url") != "" {
		t.Errorf("%s", Marshal(blocks))
	}
}

func TestLiveMentionsAreRepairedInPlace(t *testing.T) {
	user := "0199a0b0-0000-7000-8000-0000000000a1"
	d := repairDoc(t, `[{"id": "p", "type": "paragraph", "content": [
		{"type": "text", "text": "a ", "styles": {}},
		{"type": "mention", "props": {"userId": "`+user+`", "name": "Ann"}},
		{"type": "text", "text": " b", "styles": {}}]}]`,
		func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			// A raw update: a mention without a user, and one with a foreign attribute.
			paragraph := sanitizeElements(fragment, "paragraph")[0]
			bad := pushElement(txn, paragraph, "mention")
			bad.SetAttributeAny(txn, "userId", "javascript:alert(1)")
			good := sanitizeElements(fragment, "mention")[0]
			good.SetAttributeAny(txn, "onclick", "x")
			good.SetAttributeAny(txn, "name", int64(3))
		})
	if !repair(d, nil) {
		t.Fatal("not repaired")
	}
	assertJSON(t, "content", get(DocToBlocks(d)[0], "content"), `[
		{"type": "text", "text": "a ", "styles": {}},
		{"type": "mention", "props": {"userId": "`+user+`", "name": ""}},
		{"type": "text", "text": " b", "styles": {}}]`)
	if repair(d, nil) {
		t.Error("a repaired document needs no further repair")
	}
}
