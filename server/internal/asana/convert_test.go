package asana

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// shape is the blocks without their random ids, as plain JSON values.
func shape(t *testing.T, blocks []any) any {
	t.Helper()
	encoded, err := jsonx.Marshal(blocks)
	if err != nil {
		t.Fatal(err)
	}
	var value []any
	if err := json.Unmarshal(encoded, &value); err != nil {
		t.Fatal(err)
	}
	var strip func(blocks []any)
	strip = func(blocks []any) {
		for _, block := range blocks {
			object := block.(map[string]any)
			delete(object, "id")
			strip(object["children"].([]any))
		}
	}
	strip(value)
	return value
}

func jsonValue(t *testing.T, text string) any {
	t.Helper()
	var value any
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestConvertsTheAsanaTagSet(t *testing.T) {
	blocks := HTMLToBlocks("<body>Intro <strong>bold</strong> &amp; <a href=\"https://example.com/x\">link</a>\nSecond" +
		"<h1>Title</h1><ul><li>One<ol><li>Nested</li></ol></li><li><em>Two</em></li></ul>" +
		"<pre>let x = 1;\n</pre><blockquote>Quoted</blockquote><hr/>" +
		"<a href=\"javascript:alert(1)\">bad</a><img src=\"x\"/><unknown>kept</unknown></body>")
	want := jsonValue(t, `[
		{"type": "paragraph", "props": {}, "content": [
			{"type": "text", "text": "Intro ", "styles": {}},
			{"type": "text", "text": "bold", "styles": {"bold": true}},
			{"type": "text", "text": " & ", "styles": {}},
			{"type": "link", "href": "https://example.com/x", "content": [
				{"type": "text", "text": "link", "styles": {}}]}
		], "children": []},
		{"type": "paragraph", "props": {}, "content": [
			{"type": "text", "text": "Second", "styles": {}}], "children": []},
		{"type": "heading", "props": {"level": 1}, "content": [
			{"type": "text", "text": "Title", "styles": {}}], "children": []},
		{"type": "bulletListItem", "props": {}, "content": [
			{"type": "text", "text": "One", "styles": {}}], "children": [
			{"type": "numberedListItem", "props": {}, "content": [
				{"type": "text", "text": "Nested", "styles": {}}], "children": []}]},
		{"type": "bulletListItem", "props": {}, "content": [
			{"type": "text", "text": "Two", "styles": {"italic": true}}], "children": []},
		{"type": "codeBlock", "props": {"language": "text"}, "content": [
			{"type": "text", "text": "let x = 1;", "styles": {}}], "children": []},
		{"type": "quote", "props": {}, "content": [
			{"type": "text", "text": "Quoted", "styles": {}}], "children": []},
		{"type": "divider", "props": {}, "children": []},
		{"type": "paragraph", "props": {}, "content": [
			{"type": "text", "text": "bad", "styles": {}},
			{"type": "text", "text": "kept", "styles": {}}], "children": []}
	]`)
	if got := shape(t, blocks); !reflect.DeepEqual(got, want) {
		encoded, _ := json.Marshal(got)
		t.Fatalf("blocks %s", encoded)
	}
}

func TestDeepNestingIsFlattenedNotRecursed(t *testing.T) {
	depth := 40_000
	blocks := HTMLToBlocks("<body>" + strings.Repeat("<em>", depth) + "deep" + strings.Repeat("</em>", depth) + "</body>")
	if len(blocks) != 1 || blocks[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "deep" {
		t.Fatalf("blocks %v", blocks)
	}
}

func TestEmptyAndBrokenInput(t *testing.T) {
	if len(HTMLToBlocks("<body></body>")) != 0 || len(HTMLToBlocks("")) != 0 {
		t.Fatal("empty input gave blocks")
	}
	blocks := HTMLToBlocks("<body>a < b &bogus; <strong>open")
	if text := blocks[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]; text != "a " {
		t.Fatalf("text %q", text)
	}
	if got := decodeEntities("&#x41;&#X42;&#67;&#+68;&#xD800;&amp"); got != "ABCD&#xD800;&amp" {
		t.Fatalf("entities %q", got)
	}
}

func TestDerivesPriorities(t *testing.T) {
	task := func(value string) Task {
		return Task{CustomFields: []CustomField{{Name: ptr("priority"), DisplayValue: &value,
			EnumValue: &Named{GID: "1", Name: &value}}}}
	}
	for value, want := range map[string]string{"Critical": "urgent", "Med": "medium", "Someday": "none"} {
		if got := priority(task(value)); got != want {
			t.Errorf("%s: %s", value, got)
		}
	}
	if priority(Task{}) != "none" {
		t.Error("no field")
	}
}

func TestPlainNotesBecomeMarkdownWithExtras(t *testing.T) {
	markdown, blocks := description(Task{Notes: ptr("Line one")}, extras{
		fields: [][2]string{{"Team", "Web"}}, assignee: ptr("Grace"), otherProjects: []string{"Ops"},
		links: [][2]string{{"Spec [v2]", "https://drive.google.com/x"}},
	})
	want := "Line one\n\nAsana assignee: Grace\n\nAlso in Asana projects: Ops\n\n**Fields**\n\n- Team: Web\n\n" +
		"**Attachments**\n\n- [Spec v2](<https://drive.google.com/x>)"
	if blocks != nil || markdown != want {
		t.Fatalf("markdown %q", markdown)
	}
}

func TestStoresTasksInSerdeShape(t *testing.T) {
	var task Task
	if err := json.Unmarshal([]byte(`{"gid": "1", "unknown": true}`), &task); err != nil {
		t.Fatal(err)
	}
	want := `{"gid":"1","name":null,"notes":null,"html_notes":null,"completed":false,"completed_at":null,` +
		`"due_on":null,"due_at":null,"start_on":null,"start_at":null,"permalink_url":null,"assignee":null,"tags":[],` +
		`"custom_fields":[],"memberships":[],"num_subtasks":0}`
	if got := task.stored(); got != want {
		t.Fatalf("stored %s", got)
	}
	task.Attachments = &[]Attachment{{GID: "5", DownloadURL: ptr("https://x/?a=1&b=2"), ViewURL: ptr("https://v/?a&b")}}
	if got := task.stored(); !strings.HasSuffix(got, `"num_subtasks":0,"attachments":[{"gid":"5","name":null,`+
		`"resource_subtype":null,"size":null,"view_url":"https://v/?a&b","permanent_url":null}]}`) {
		t.Fatalf("stored %s", got)
	}
}
