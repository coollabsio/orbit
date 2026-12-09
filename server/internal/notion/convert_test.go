package notion

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
)

// Tests of the Notion block converter. Golden outputs live in
// testdata/convert/expected/<fixture>.json (block ids come from a counter, so they are stable). A missing golden
// is written on the first run; set UPDATE_NOTION_GOLDENS=1 to rewrite them after an intended change.

const (
	ctMappedPage     = "3c612f56-fdd0-4a30-a4d6-bda7d7426309"
	ctMappedChild    = "11111111-1111-4111-8111-111111111111"
	ctMappedDB       = "a1d8501e-1ac1-43e9-a6bd-ea9fe6c8822b"
	ctMappedRelation = "dd456007-6c66-4bba-957e-ea501dcda3a6"
	ctImgURL         = "https://prod-files-secure.s3.us-west-2.amazonaws.com/ws/img1/brocolli.jpeg?X-Amz-Signature=a"
	ctAudioURL       = "https://s3.us-west-2.amazonaws.com/secure.notion-static.com/9bc6c6e0-32b8-4d55-8c12-3ae931f43a01/sample.mp3?x=1"
	ctEmbedURL       = "https://file.notion.so/f/f/ws/html1/page.html?downloadName=page.html"
	ctCoverURL       = "https://prod-files-secure.s3.us-west-2.amazonaws.com/ws/cover/cover.png?X-Amz-Signature=c"
)

var ctFixtures = []string{
	"text_blocks", "lists", "rich_text", "mentions", "table", "columns", "synced_block", "callout", "media",
	"child_pages", "unsupported", "nested_page", "database_row",
}

const ctFixtureDir = "testdata/convert"

func ctLoad(t *testing.T, name string) (NotionPage, []BlockNode) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ctFixtureDir, name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Page   NotionPage  `json:"page"`
		Blocks []BlockNode `json:"blocks"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	return fixture.Page, fixture.Blocks
}

func ctResolver() *MapResolver {
	resolver := NewMapResolver()
	for notion, orbit := range map[string]string{
		ctMappedPage:     "01900000-0000-7000-8000-000000000001",
		ctMappedChild:    "01900000-0000-7000-8000-000000000002",
		ctMappedDB:       "01900000-0000-7000-8000-000000000003",
		ctMappedRelation: "01900000-0000-7000-8000-000000000004",
	} {
		resolver.Pages[notion] = orbit
	}
	resolver.InlineDatabases[ctMappedDB] = true
	resolver.Titles[ctMappedRelation] = "Launch project"
	resolver.Titles[ctMappedPage] = "This is a test page"
	resolver.Users["c2f20311-9e54-4d11-8c79-7398424ae41e"] = "Ada Lovelace"
	for _, file := range [][3]string{
		{ctImgURL, "/api/v1/files/img1", "brocolli.jpeg"},
		{ctAudioURL, "/api/v1/files/audio1", "sample.mp3"},
		{ctEmbedURL, "/api/v1/files/embed1", "page.html"},
		{ctCoverURL, "/api/v1/files/cover1", "cover.png"},
	} {
		resolver.Files[file[0]] = ResolvedFile{URL: file[1], Name: file[2]}
	}
	return resolver
}

func ctCounterIDs() func() string {
	counter := 0
	return func() string {
		counter++
		return fmt.Sprintf("00000000-0000-4000-8000-%012d", counter)
	}
}

func ctConvert(t *testing.T, name string) (ConvertedPage, ConvertReport) {
	t.Helper()
	page, blocks := ctLoad(t, name)
	ctx := NewConvertContext(ctResolver()).WithIDGenerator(ctCounterIDs())
	converted := ConvertPage(&page, blocks, ctx)
	return converted, ctx.IntoReport()
}

// ctValue is v as a generic JSON value would hold it (structs become objects with sorted keys).
func ctValue(t *testing.T, v any) any {
	t.Helper()
	value, err := doc.Parse(doc.Marshal(v))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func ctGolden(t *testing.T, name string) any {
	converted, report := ctConvert(t, name)
	return ctValue(t, map[string]any{
		"title":   converted.Title,
		"icon":    converted.Icon,
		"cover":   converted.Cover,
		"report":  report,
		"content": converted.Content,
	})
}

// ctPretty is the indented JSON text plus a newline.
func ctPretty(t *testing.T, value any) []byte {
	t.Helper()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func TestConvertGoldensMatch(t *testing.T) {
	update := os.Getenv("UPDATE_NOTION_GOLDENS") != ""
	for _, name := range ctFixtures {
		actual := ctGolden(t, name)
		ctAssertBlockNoteSchema(t, ctAt(actual, "content").([]any))
		path := filepath.Join(ctFixtureDir, "expected", name+".json")
		text := ctPretty(t, actual)
		expected, err := os.ReadFile(path)
		if update || os.IsNotExist(err) {
			if err := os.WriteFile(path, text, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(text, expected) {
			t.Errorf("golden mismatch for %s; rerun with UPDATE_NOTION_GOLDENS=1 if intended\n%s", name,
				ctFirstDiff(string(expected), string(text)))
		}
	}
}

func ctFirstDiff(expected, actual string) string {
	want, got := strings.Split(expected, "\n"), strings.Split(actual, "\n")
	for i := 0; i < max(len(want), len(got)); i++ {
		var w, g string
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			return fmt.Sprintf("line %d:\n  want %q\n  got  %q", i+1, w, g)
		}
	}
	return "no line differs"
}

func TestConvertIsDeterministic(t *testing.T) {
	for _, name := range ctFixtures {
		if !reflect.DeepEqual(ctGolden(t, name), ctGolden(t, name)) {
			t.Errorf("%s", name)
		}
	}
}

// ---------------------------------------------------------------- schema check

func ctPropsFor(t *testing.T, kind string) (required, optional []string) {
	t.Helper()
	defaults := []string{"textColor", "backgroundColor", "textAlignment"}
	switch kind {
	case "paragraph", "bulletListItem", "toggleListItem":
		return defaults, nil
	case "numberedListItem":
		return defaults, []string{"start"}
	case "checkListItem":
		return []string{"textColor", "backgroundColor", "textAlignment", "checked"}, nil
	case "heading":
		return []string{"textColor", "backgroundColor", "textAlignment", "level", "isToggleable"}, nil
	case "quote":
		return []string{"textColor", "backgroundColor"}, nil
	case "callout":
		return []string{"emoji", "textColor", "backgroundColor"}, nil
	case "codeBlock":
		return []string{"language"}, nil
	case "divider":
		return nil, nil
	case "table":
		return []string{"textColor"}, nil
	case "image":
		return []string{"textAlignment", "backgroundColor", "name", "url", "caption", "showPreview"},
			[]string{"previewWidth"}
	case "file":
		return []string{"backgroundColor", "name", "url", "caption"}, nil
	case "page":
		return []string{"pageId"}, nil
	case "database":
		return []string{"databaseId", "linkId"}, nil
	}
	t.Fatalf("block type %s is not in Orbit's editor schema", kind)
	return nil, nil
}

var ctColors = []string{"default", "gray", "brown", "red", "orange", "yellow", "green", "blue", "purple", "pink"}

// ctAssertBlockNoteSchema checks every block against Orbit's editor schema (BlockNote 0.55 defaults + page +
// database + callout).
func ctAssertBlockNoteSchema(t *testing.T, blocks []any) {
	t.Helper()
	ctCheckBlocks(t, blocks, map[string]bool{})
}

func ctCheckBlocks(t *testing.T, blocks []any, ids map[string]bool) {
	t.Helper()
	for _, block := range blocks {
		object, ok := block.(map[string]any)
		if !ok {
			t.Fatal("block object")
		}
		blockID, ok := object["id"].(string)
		if !ok {
			t.Fatal("block id")
		}
		if ids[blockID] {
			t.Fatalf("duplicate id %s", blockID)
		}
		ids[blockID] = true
		kind := object["type"].(string)
		props, ok := object["props"].(map[string]any)
		if !ok {
			t.Fatal("props")
		}
		required, optional := ctPropsFor(t, kind)
		for _, key := range required {
			if _, ok := props[key]; !ok {
				t.Fatalf("%s misses prop %s", kind, key)
			}
		}
		for key := range props {
			if !slices.Contains(required, key) && !slices.Contains(optional, key) {
				t.Fatalf("%s has unknown prop %s", kind, key)
			}
		}
		for _, colorKey := range []string{"textColor", "backgroundColor"} {
			if color, ok := props[colorKey]; ok && !slices.Contains(ctColors, color.(string)) {
				t.Fatalf("%s %s %v", kind, colorKey, color)
			}
		}
		if kind == "callout" && props["emoji"].(string) == "" {
			t.Fatal("callout emoji")
		}
		switch kind {
		case "paragraph", "heading", "bulletListItem", "numberedListItem", "checkListItem", "toggleListItem",
			"quote", "callout":
			content, ok := object["content"].([]any)
			if !ok {
				t.Fatal("inline content")
			}
			ctCheckInline(t, content)
		case "codeBlock":
			for _, item := range object["content"].([]any) {
				if ctAt(item, "type") != "text" || len(ctAt(item, "styles").(map[string]any)) != 0 {
					t.Fatalf("code block item %v", item)
				}
			}
		case "table":
			content := object["content"]
			if ctAt(content, "type") != "tableContent" {
				t.Fatal("tableContent")
			}
			width := len(ctAt(content, "columnWidths").([]any))
			for _, row := range ctAt(content, "rows").([]any) {
				cells := ctAt(row, "cells").([]any)
				if len(cells) != width {
					t.Fatal("row width")
				}
				for _, cell := range cells {
					if ctAt(cell, "type") != "tableCell" {
						t.Fatal("tableCell")
					}
					ctCheckInline(t, ctAt(cell, "content").([]any))
				}
			}
		default:
			if _, ok := object["content"]; ok {
				t.Fatalf("%s must not have content", kind)
			}
		}
		children, ok := object["children"].([]any)
		if !ok {
			t.Fatal("children")
		}
		ctCheckBlocks(t, children, ids)
	}
}

func ctCheckInline(t *testing.T, items []any) {
	t.Helper()
	for _, item := range items {
		switch kind := ctAt(item, "type").(string); kind {
		case "text":
			ctCheckText(t, item)
		case "link":
			href := ctAt(item, "href").(string)
			if !strings.HasPrefix(href, "https://") && !strings.HasPrefix(href, "http://") &&
				!strings.HasPrefix(href, "mailto:") && !strings.HasPrefix(href, "/docs/") {
				t.Fatalf("unexpected href %s", href)
			}
			content := ctAt(item, "content").([]any)
			if len(content) == 0 {
				t.Fatal("empty link")
			}
			for _, text := range content {
				ctCheckText(t, text)
			}
		default:
			t.Fatalf("unknown inline type %s", kind)
		}
	}
}

func ctCheckText(t *testing.T, item any) {
	t.Helper()
	if ctAt(item, "type") != "text" {
		t.Fatalf("not a text item: %v", item)
	}
	if ctAt(item, "text").(string) == "" {
		t.Fatal("empty text item")
	}
	for key, value := range ctAt(item, "styles").(map[string]any) {
		switch key {
		case "bold", "italic", "underline", "strike", "code":
			if value != true {
				t.Fatalf("style %s %v", key, value)
			}
		case "textColor", "backgroundColor":
			if !slices.Contains(ctColors[1:], value.(string)) {
				t.Fatalf("%v", value)
			}
		default:
			t.Fatalf("unknown style %s", key)
		}
	}
}

// ---------------------------------------------------------------- structure

// ctAt is value[key][index]…: string keys index objects, ints index arrays; nil when missing.
func ctAt(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, _ := value.(map[string]any)
			value = object[key]
		case int:
			items, _ := value.([]any)
			if key >= len(items) {
				return nil
			}
			value = items[key]
		}
	}
	return value
}

// ctJSON is a JSON literal as a value, for comparisons.
func ctJSON(t *testing.T, text string) any {
	t.Helper()
	value, err := doc.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func ctEqual(t *testing.T, got any, want string) {
	t.Helper()
	if !reflect.DeepEqual(ctValue(t, got), ctJSON(t, want)) {
		t.Errorf("got %s, want %s", doc.Marshal(got), want)
	}
}

func ctTypes(blocks any) []string {
	var out []string
	for _, block := range blocks.([]any) {
		out = append(out, ctAt(block, "type").(string))
	}
	return out
}

func ctTexts(content any) string {
	var out strings.Builder
	for _, item := range content.([]any) {
		if ctAt(item, "type") == "link" {
			out.WriteString(ctTexts(ctAt(item, "content")))
		} else {
			out.WriteString(ctAt(item, "text").(string))
		}
	}
	return out.String()
}

func ctTypesAre(t *testing.T, blocks any, want ...string) {
	t.Helper()
	if got := ctTypes(blocks); !slices.Equal(got, want) {
		t.Fatalf("types %v, want %v", got, want)
	}
}

func ctSame(t *testing.T, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

func TestConvertTextBlocks(t *testing.T) {
	page, report := ctConvert(t, "text_blocks")
	ctSame(t, page.Title, "Text blocks")
	ctSame(t, *page.Icon, "🥬")
	c := any(page.Content)
	ctTypesAre(t, c, "paragraph", "paragraph", "heading", "heading", "heading", "heading", "quote", "divider",
		"codeBlock", "paragraph", "codeBlock", "paragraph", "paragraph")
	ctEqual(t, ctAt(c, 1, "content"), `[]`)
	ctEqual(t, ctAt(c, 2, "props", "level"), `1`)
	ctEqual(t, ctAt(c, 3, "content", 0, "styles"), `{"textColor": "green"}`)
	ctEqual(t, ctAt(c, 4, "props", "level"), `3`)
	ctSame(t, ctAt(c, 4, "props", "isToggleable"), true)
	ctSame(t, ctAt(c, 4, "props", "backgroundColor"), "blue")
	ctSame(t, ctTexts(ctAt(c, 4, "children", 0, "content")), "Hidden under the heading")
	ctEqual(t, ctAt(c, 5, "props", "level"), `4`)
	ctEqual(t, ctAt(c, 6, "props"), `{"textColor": "gray", "backgroundColor": "default"}`)
	ctSame(t, len(ctAt(c, 6, "children").([]any)), 1)
	ctSame(t, ctAt(c, 8, "props", "language"), "javascript")
	ctSame(t, ctTexts(ctAt(c, 8, "content")), "const a = 3\nconsole.log(a)")
	ctSame(t, ctTexts(ctAt(c, 9, "content")), "Example")
	ctSame(t, ctAt(c, 10, "props", "language"), "cpp")
	ctEqual(t, ctAt(c, 11, "content", 0), `{"type": "text", "text": "e=mc^2", "styles": {"code": true}}`)
	ctSame(t, ctAt(c, 12, "props", "textColor"), "red")
	ctSame(t, report.Lossy["code_caption"], uint32(1))
	ctSame(t, report.Lossy["equation"], uint32(1))
}

func TestConvertLists(t *testing.T) {
	page, report := ctConvert(t, "lists")
	c := any(page.Content)
	ctTypesAre(t, c, "bulletListItem", "numberedListItem", "numberedListItem", "numberedListItem",
		"checkListItem", "checkListItem", "toggleListItem")
	nested := ctAt(c, 0, "children")
	ctTypesAre(t, nested, "bulletListItem", "bulletListItem")
	ctTypesAre(t, ctAt(nested, 1, "children"), "paragraph")
	ctEqual(t, ctAt(c, 1, "props", "start"), `3`)
	if _, ok := ctAt(c, 2, "props").(map[string]any)["start"]; ok {
		t.Error("start on the second numbered item")
	}
	ctSame(t, ctAt(c, 4, "props", "checked"), false)
	ctSame(t, ctAt(c, 5, "props", "checked"), true)
	ctSame(t, ctAt(c, 5, "props", "textColor"), "purple")
	ctSame(t, ctTexts(ctAt(c, 6, "children", 0, "content")), "Inside the toggle")
	ctSame(t, report.Lossy["numbered_list_format"], uint32(1))
}

func TestConvertRichTextAnnotationsColorsAndLinks(t *testing.T) {
	page, report := ctConvert(t, "rich_text")
	c := any(page.Content)
	first := ctAt(c, 0, "content")
	ctEqual(t, ctAt(first, 0, "styles"), `{"bold": true}`)
	ctEqual(t, ctAt(first, 1, "styles"), `{"italic": true}`)
	ctEqual(t, ctAt(first, 2, "styles"), `{"underline": true}`)
	ctEqual(t, ctAt(first, 3, "styles"), `{"strike": true}`)
	ctEqual(t, ctAt(first, 4, "styles"), `{"code": true}`)
	ctEqual(t, ctAt(first, 6, "styles"),
		`{"bold": true, "italic": true, "underline": true, "strike": true, "code": true, "textColor": "red"}`)
	second := ctAt(c, 1, "content")
	ctEqual(t, ctAt(second, 0, "styles"), `{"textColor": "red"}`)
	ctEqual(t, ctAt(second, 2, "styles"), `{"backgroundColor": "yellow"}`)
	ctEqual(t, ctAt(second, 4, "styles"), `{}`)
	ctEqual(t, ctAt(second, 6, "styles"), `{}`)

	var links []any
	for _, item := range ctAt(c, 2, "content").([]any) {
		if ctAt(item, "type") == "link" {
			links = append(links, item)
		}
	}
	if len(links) != 5 {
		t.Fatalf("javascript: link is dropped: %d links", len(links))
	}
	ctSame(t, ctAt(links[0], "href"), "https://developers.notion.com/")
	// Two runs of the same link merge into one link with two styled texts.
	ctSame(t, ctAt(links[1], "href"), "https://example.com/a")
	ctSame(t, len(ctAt(links[1], "content").([]any)), 2)
	ctSame(t, ctAt(links[2], "href"), "/docs/01900000-0000-7000-8000-000000000001")
	if !strings.HasPrefix(ctAt(links[3], "href").(string), "https://www.notion.so/acme/Other-") {
		t.Errorf("links[3] %v", ctAt(links[3], "href"))
	}
	ctSame(t, ctAt(links[4], "href"), "mailto:ada@example.com")
	if !strings.Contains(ctTexts(ctAt(c, 2, "content")), "bad link") {
		t.Error("bad link text")
	}
	ctSame(t, report.Lossy["unsafe_link"], uint32(1))
	ctSame(t, report.UnresolvedPageLinks, uint32(1))

	ctEqual(t, ctAt(c, 3, "content", 1), `{"type": "text", "text": "E = mc^2", "styles": {"code": true}}`)
	ctSame(t, ctAt(c, 3, "content", 2, "text"), " and line\nbreak")
}

func TestConvertMentions(t *testing.T) {
	page, report := ctConvert(t, "mentions")
	c := any(page.Content)
	pages := ctAt(c, 0, "content")
	ctSame(t, ctAt(pages, 0, "type"), "link")
	ctSame(t, ctAt(pages, 0, "href"), "/docs/01900000-0000-7000-8000-000000000001")
	ctSame(t, ctTexts(ctAt(pages, 0, "content")), "This is a test page")
	ctSame(t, ctAt(pages, 2, "href"), "https://app.notion.com/p/9f9e9d9c111142228333444455556666")
	ctSame(t, ctAt(pages, 4, "href"), "/docs/01900000-0000-7000-8000-000000000003")
	ctSame(t, ctTexts(ctAt(c, 1, "content")), "@Anonymous @Ada Lovelace @Grace Hopper")
	ctEqual(t, ctAt(c, 1, "content", 4, "styles"), `{"bold": true}`)
	third := ctTexts(ctAt(c, 2, "content"))
	if !strings.HasPrefix(third, "2022-12-16 2023-03-01 09:00 UTC → 2023-03-02 17:30 UTC ") {
		t.Error(third)
	}
	if !strings.Contains(third, "@Today") || !strings.Contains(third, ":bufo:") ||
		!strings.HasSuffix(third, "future thing") {
		t.Error(third)
	}
	ctSame(t, ctAt(c, 2, "content", 4, "type"), "link")
	ctSame(t, report.UnresolvedPageLinks, uint32(1))
	ctSame(t, report.Lossy["mention:future_mention"], uint32(1))
}

func TestConvertTables(t *testing.T) {
	page, report := ctConvert(t, "table")
	c := any(page.Content)
	ctTypesAre(t, c, "table", "table")
	content := ctAt(c, 0, "content")
	ctEqual(t, ctAt(content, "columnWidths"), `[null, null, null]`)
	ctEqual(t, ctAt(content, "headerRows"), `1`)
	if _, ok := content.(map[string]any)["headerCols"]; ok {
		t.Error("headerCols on the first table")
	}
	rows := ctAt(content, "rows")
	ctSame(t, len(rows.([]any)), 3)
	ctSame(t, ctTexts(ctAt(rows, 1, "cells", 1, "content")), "Engineer")
	ctSame(t, ctAt(rows, 1, "cells", 2, "content", 0, "type"), "link")
	// A short row is padded to the table width.
	ctEqual(t, ctAt(rows, 2, "cells", 2, "content"), `[]`)
	ctEqual(t, ctAt(c, 1, "content", "headerCols"), `1`)
	ctSame(t, report.Skipped["table_empty"], uint32(1))
}

func TestConvertColumnsAreFlattenedInOrder(t *testing.T) {
	page, report := ctConvert(t, "columns")
	c := any(page.Content)
	ctTypesAre(t, c, "paragraph", "heading", "paragraph", "bulletListItem", "paragraph")
	ctSame(t, ctTexts(ctAt(c, 2, "content")), "Left content")
	ctSame(t, report.Lossy["column_list"], uint32(1))
}

func TestConvertSyncedBlocksAreFlattened(t *testing.T) {
	page, report := ctConvert(t, "synced_block")
	c := any(page.Content)
	ctTypesAre(t, c, "callout", "callout")
	ctSame(t, ctTexts(ctAt(c, 0, "content")), "Callout in synced block")
	ctSame(t, ctAt(c, 0, "props", "emoji"), "⭐")
	ctSame(t, report.Skipped["synced_block_unavailable"], uint32(1))
}

func TestConvertCalloutsBecomeCalloutBlocks(t *testing.T) {
	page, report := ctConvert(t, "callout")
	c := any(page.Content)
	ctTypesAre(t, c, "callout", "callout", "callout", "callout")
	// Emoji icon, background color, rich text and nested children are kept.
	ctEqual(t, ctAt(c, 0, "props"), `{"emoji": "⭐", "backgroundColor": "gray", "textColor": "default"}`)
	ctSame(t, ctTexts(ctAt(c, 0, "content")), "Lacinato kale is tasty")
	ctEqual(t, ctAt(c, 0, "content", 0, "styles"), `{"bold": true}`)
	ctTypesAre(t, ctAt(c, 0, "children"), "paragraph")
	// A Notion text color is a text color; a native icon becomes the default emoji.
	ctEqual(t, ctAt(c, 1, "props"), `{"emoji": "💡", "backgroundColor": "default", "textColor": "red"}`)
	ctSame(t, ctTexts(ctAt(c, 1, "content")), "Native icon callout")
	// Custom emoji: default emoji, text unchanged.
	ctSame(t, ctAt(c, 2, "props", "emoji"), "💡")
	ctSame(t, ctAt(c, 2, "props", "backgroundColor"), "default")
	ctSame(t, ctTexts(ctAt(c, 2, "content")), "Custom emoji callout")
	// No icon at all: default emoji, not counted.
	ctEqual(t, ctAt(c, 3, "props"), `{"emoji": "💡", "backgroundColor": "blue", "textColor": "default"}`)
	ctTypesAre(t, ctAt(c, 3, "children"), "bulletListItem")
	if _, ok := report.Lossy["callout"]; ok {
		t.Error("callout counted as lossy")
	}
	ctSame(t, report.Lossy["callout_icon"], uint32(2))
}

func TestConvertMediaUsesUploadedFilesAndKeepsExternalLinks(t *testing.T) {
	page, report := ctConvert(t, "media")
	c := any(page.Content)
	ctTypesAre(t, c, "image", "paragraph", "paragraph", "paragraph", "paragraph", "paragraph", "file", "paragraph",
		"paragraph", "paragraph", "file", "paragraph")
	ctEqual(t, ctAt(c, 0, "props"), `{
		"textAlignment": "left", "backgroundColor": "default", "name": "brocolli.jpeg",
		"url": "/api/v1/files/img1", "caption": "A brocolli", "showPreview": true
	}`)
	ctSame(t, ctAt(c, 1, "content", 0, "href"), "https://website.domain/images/image.png")
	ctSame(t, ctTexts(ctAt(c, 2, "content")), "File not imported from Notion: report.pdf")
	ctSame(t, ctTexts(ctAt(c, 3, "content")), "doc.txt")
	ctSame(t, ctTexts(ctAt(c, 4, "content")), "The spec")
	ctSame(t, ctAt(c, 6, "props", "url"), "/api/v1/files/audio1")
	ctSame(t, ctTexts(ctAt(c, 7, "content")), "https://companywebsite.com")
	ctSame(t, ctAt(c, 8, "content", 0, "href"), "https://developers.notion.com")
	ctSame(t, ctTexts(ctAt(c, 8, "content")), "Notion docs")
	ctSame(t, ctAt(c, 10, "props", "url"), "/api/v1/files/embed1")
	ctSame(t, report.MissingFiles, uint32(1))
	ctSame(t, report.Lossy["audio_as_file"], uint32(1))
	ctSame(t, report.Lossy["external_image_as_link"], uint32(1))

	notionPage, blocks := ctLoad(t, "media")
	refs := CollectFileRefs(&notionPage, blocks)
	var urls []string
	for _, file := range refs {
		urls = append(urls, file.URL)
	}
	if len(urls) != 4 {
		t.Fatalf("%v", urls)
	}
	if !slices.Contains(urls, ctImgURL) || !slices.Contains(urls, ctAudioURL) || !slices.Contains(urls, ctEmbedURL) {
		t.Errorf("%v", urls)
	}
	for _, url := range urls {
		if strings.Contains(url, "website.domain") {
			t.Errorf("external file collected: %s", url)
		}
	}
	index := slices.IndexFunc(refs, func(file NotionFileRef) bool { return strings.Contains(file.URL, "report.pdf") })
	if index < 0 {
		t.Fatal("report.pdf not collected")
	}
	ctSame(t, refs[index].Source, FileSourceFile)
	if refs[index].Name == nil || *refs[index].Name != "report.pdf" {
		t.Errorf("name %v", refs[index].Name)
	}
}

func TestConvertChildPagesAndPageLinks(t *testing.T) {
	page, report := ctConvert(t, "child_pages")
	c := any(page.Content)
	ctTypesAre(t, c, "page", "paragraph", "paragraph", "database", "page", "paragraph", "page")
	ctEqual(t, ctAt(c, 0, "props"), `{"pageId": "01900000-0000-7000-8000-000000000002"}`)
	if _, ok := ctAt(c, 0).(map[string]any)["content"]; ok {
		t.Error("page block has content")
	}
	ctSame(t, ctAt(c, 1, "content", 0, "href"), "https://www.notion.so/22222222222242228222222222222222")
	ctSame(t, ctTexts(ctAt(c, 1, "content")), "Not imported")
	ctSame(t, ctTexts(ctAt(c, 2, "content")), "Untitled")
	ctEqual(t, ctAt(c, 3, "props"), `{"databaseId": "01900000-0000-7000-8000-000000000003", "linkId": ""}`)
	ctSame(t, ctAt(c, 4, "props", "pageId"), "01900000-0000-7000-8000-000000000001")
	ctSame(t, report.UnresolvedPageLinks, uint32(3))
}

func TestConvertUnsupportedBlocksAreCounted(t *testing.T) {
	page, report := ctConvert(t, "unsupported")
	c := any(page.Content)
	ctTypesAre(t, c, "paragraph", "paragraph", "paragraph", "heading", "paragraph", "heading", "paragraph")
	ctSame(t, ctTexts(ctAt(c, 0, "content")), "Kept child of a future block")
	ctSame(t, ctTexts(ctAt(c, 1, "content")), "Team Sync")
	ctSame(t, ctTexts(ctAt(c, 3, "content")), "Overview")
	if strings.Contains(string(doc.Marshal(c)), "Trashed paragraph") {
		t.Error("trashed paragraph kept")
	}
	ctSame(t, report.Skipped, map[string]uint32{
		"breadcrumb": 1, "future_block": 1, "table_of_contents": 1, "template": 1, "unsupported:button": 1,
		"unsupported:form": 1,
	})
	ctSame(t, report.Lossy["tab"], uint32(1))
	ctSame(t, report.Lossy["meeting_notes"], uint32(1))
}

func TestConvertNestedPageTitleIconCover(t *testing.T) {
	page, report := ctConvert(t, "nested_page")
	ctSame(t, page.Title, "Nested page")
	ctSame(t, *page.Icon, "🐞")
	if page.Cover == nil || page.Cover.Kind != PageCoverFile {
		t.Fatalf("%v", page.Cover)
	}
	ctSame(t, page.Cover.File.URL, ctCoverURL)
	ctSame(t, page.Cover.File.Source, FileSourceCover)
	c := any(page.Content)
	toggle := ctAt(c, 1)
	ctSame(t, ctAt(toggle, "type"), "toggleListItem")
	level4 := ctAt(toggle, "children", 0, "children", 0, "children", 0)
	ctSame(t, ctAt(level4, "type"), "quote")
	ctSame(t, ctAt(level4, "children", 0, "type"), "codeBlock")
	ctSame(t, ctAt(level4, "children", 0, "props", "language"), "sql")
	ctSame(t, ctAt(c, 2, "type"), "page")
	if !report.IsClean() {
		t.Errorf("%+v", report)
	}
}

func TestConvertDatabaseRowProperties(t *testing.T) {
	page, report := ctConvert(t, "database_row")
	ctSame(t, page.Title, "Launch checklist")
	if page.Icon != nil {
		t.Error("external icons are not emoji")
	}
	ctSame(t, page.Cover, &PageCover{Kind: PageCoverExternal, URL: "https://example.com/cover.png"})
	c := any(page.Content)
	ctTypesAre(t, c, "table", "paragraph")
	table := ctAt(c, 0, "content")
	ctEqual(t, ctAt(table, "headerCols"), `1`)
	type row struct {
		text    string
		content any
	}
	rows := map[string]row{}
	for _, item := range ctAt(table, "rows").([]any) {
		rows[ctTexts(ctAt(item, "cells", 0, "content"))] = row{
			ctTexts(ctAt(item, "cells", 1, "content")), ctAt(item, "cells", 1, "content"),
		}
	}
	ctSame(t, ctTexts(ctAt(table, "rows", 0, "cells", 0, "content")), "Name")
	for name, want := range map[string]string{
		"Name":            "Launch checklist",
		"Summary":         "Ship v1 docs",
		"Estimate":        "8",
		"Ratio":           "0.25",
		"Priority":        "High",
		"Tags":            "Backend, Import",
		"Status":          "In progress",
		"Due date":        "2026-09-15 → 2026-09-18",
		"Meeting":         "2026-09-15 09:00 (America/Los_Angeles)",
		"Owner":           "Ada Lovelace, Grace Hopper",
		"Done":            "Yes",
		"Blocked":         "No",
		"Project link":    "https://example.com/projects/launch",
		"Contact phone":   "+1 415 555 0123",
		"Projects":        "Launch project, +1 linked page",
		"Double estimate": "16",
		"Label":           "Ready",
		"Total estimate":  "8",
		"Estimates":       "8, 5",
		"Attachments":     "Project brief.pdf, Resume.pdf",
		"Created time":    "2026-09-01 09:00 UTC",
		"Created by":      "Ada Lovelace",
		"Last edited by":  "Unknown user",
		"Task ID":         "TASK-42",
		"Office":          "San Francisco",
		"Verification":    "verified until 2026-10-01 09:00 UTC",
	} {
		if got, ok := rows[name]; !ok || got.text != want {
			t.Errorf("%s: %q, want %q", name, got.text, want)
		}
	}
	ctSame(t, ctAt(rows["Contact email"].content, 0, "href"), "mailto:alex@example.com")
	ctSame(t, ctAt(rows["Projects"].content, 0, "href"), "/docs/01900000-0000-7000-8000-000000000004")
	for _, empty := range []string{
		"Empty text", "No number", "No select", "Blockers", "Broken formula", "Send update", "Future",
	} {
		if _, ok := rows[empty]; ok {
			t.Errorf("%s should be skipped", empty)
		}
	}
	ctSame(t, report.Lossy["property:future_property"], uint32(1))
	ctSame(t, report.UnresolvedPageLinks, uint32(1))
}

func TestConvertPropertiesTableIsStandaloneAndOptional(t *testing.T) {
	page, _ := ctLoad(t, "database_row")
	ctx := NewConvertContext(ctResolver())
	table, ok := DatabaseRowPropertiesTable(&page, ctx)
	if !ok {
		t.Fatal("no table")
	}
	ctSame(t, table["type"], "table")
	if len(table["id"].(string)) != 36 {
		t.Errorf("UUID block id: %v", table["id"])
	}

	plainPage, _ := ctLoad(t, "lists")
	empty := plainPage
	empty.Properties = map[string]any{}
	if _, ok := DatabaseRowPropertiesTable(&empty, ctx); ok {
		t.Error("table for a page without properties")
	}
	ctSame(t, PageTitle(&empty), "Untitled")
	ctSame(t, PageTitle(&plainPage), "Lists")
	if _, ok := PageIcon(&plainPage); ok {
		t.Error("icon")
	}
	if PageCoverOf(&plainPage) != nil {
		t.Error("cover")
	}
}

func TestConvertUserMentionsWithAMemberEmailBecomeOrbitMentions(t *testing.T) {
	page, _ := ctLoad(t, "mentions")
	var block BlockNode
	if err := json.Unmarshal([]byte(`{
		"object": "block", "id": "b0000000-0000-4000-8000-0000000000e1", "type": "paragraph",
		"has_children": false, "archived": false, "in_trash": false,
		"paragraph": {"rich_text": [
			{"type": "text", "text": {"content": "Ask ", "link": null}, "plain_text": "Ask "},
			{"type": "mention", "plain_text": "@Ada",
			 "mention": {"type": "user", "user": {"object": "user", "id": "u1", "name": "Ada",
			             "person": {"email": "Ada@Example.com"}}}},
			{"type": "mention", "plain_text": "@Grace",
			 "mention": {"type": "user", "user": {"object": "user", "id": "u2", "name": "Grace",
			             "person": {"email": "grace@elsewhere.test"}}}},
			{"type": "mention", "plain_text": "@Bot",
			 "mention": {"type": "user", "user": {"object": "user", "id": "u3", "name": "Bot"}}}
		]}
	}`), &block); err != nil {
		t.Fatal(err)
	}
	resolver := ctResolver()
	resolver.Members["ada@example.com"] = ResolvedMember{
		UserID: "01900000-0000-7000-8000-0000000000aa", Name: "Ada Orbit",
	}
	converted := ConvertPage(&page, []BlockNode{block}, NewConvertContext(resolver))
	ctEqual(t, ctAt(any(converted.Content), 0, "content"), `[
		{"type": "text", "text": "Ask ", "styles": {}},
		{"type": "mention", "props": {"userId": "01900000-0000-7000-8000-0000000000aa", "name": "Ada Orbit"}},
		{"type": "text", "text": "@Grace", "styles": {}},
		{"type": "text", "text": "@Bot", "styles": {}}
	]`)
}

func ctRowTexts(table any) [][]string {
	var out [][]string
	for _, row := range ctAt(table, "content", "rows").([]any) {
		var cells []string
		for _, cell := range ctAt(row, "cells").([]any) {
			cells = append(cells, ctTexts(ctAt(cell, "content")))
		}
		out = append(out, cells)
	}
	return out
}

func TestConvertOnlyAnInlineChildDatabaseShowsAsADatabaseBlock(t *testing.T) {
	const fullPageDB = "a1d8501e-1ac1-43e9-a6bd-ea9fe6c88200"
	const unknownDB = "a1d8501e-1ac1-43e9-a6bd-ea9fe6c88201"
	page, _ := ctLoad(t, "lists")
	childDatabase := func(notionID, title string) BlockNode {
		var node BlockNode
		raw := fmt.Sprintf(`{"object": "block", "id": %q, "type": "child_database", "has_children": false,
			"archived": false, "in_trash": false, "child_database": {"title": %q}}`, notionID, title)
		if err := json.Unmarshal([]byte(raw), &node); err != nil {
			t.Fatal(err)
		}
		return node
	}
	blocks := []BlockNode{
		childDatabase(ctMappedDB, "Inline DB"),
		childDatabase(fullPageDB, "Tasks DB (full page)"),
		childDatabase(unknownDB, "Not fetched"),
	}
	resolver := ctResolver()
	resolver.Pages[fullPageDB] = "01900000-0000-7000-8000-000000000005"
	resolver.Pages[unknownDB] = "01900000-0000-7000-8000-000000000006"
	resolver.InlineDatabases[fullPageDB] = false
	converted := ConvertPage(&page, blocks, NewConvertContext(resolver))
	c := any(converted.Content)
	ctTypesAre(t, c, "database", "page", "page")
	ctEqual(t, ctAt(c, 0, "props"), `{"databaseId": "01900000-0000-7000-8000-000000000003", "linkId": ""}`)
	ctEqual(t, ctAt(c, 1, "props"), `{"pageId": "01900000-0000-7000-8000-000000000005"}`)
	// An unknown database shows as a page link.
	ctEqual(t, ctAt(c, 2, "props"), `{"pageId": "01900000-0000-7000-8000-000000000006"}`)
}

func TestConvertRowPropertiesTableShowsPlainValuesAndCanBeLeftOut(t *testing.T) {
	page, blocks := ctLoad(t, "database_row")
	resolver := ctResolver()
	table, ok := DatabaseRowPropertiesTable(&page, NewConvertContext(resolver))
	if !ok {
		t.Fatal("no table")
	}
	rows := ctRowTexts(table)
	value := func(name string) string {
		for _, row := range rows {
			if row[0] == name {
				return row[1]
			}
		}
		return "<missing>"
	}
	ctSame(t, value("Estimate"), "8")
	ctSame(t, value("Double estimate"), "16")

	options := DefaultConvertOptions()
	options.RowProperties = false
	converted := ConvertPage(&page, blocks, NewConvertContext(resolver).WithOptions(options))
	if len(converted.Content) > 0 && ctAt(converted.Content[0], "type") == "table" {
		t.Error("a row imported into an Orbit database keeps its values there")
	}
}

// ---------------------------------------------------------------- unit tests of notion/convert

func TestConvertTruncatesLargePagesAtBlockBoundaries(t *testing.T) {
	maxContentBytes := 2_000
	options := DefaultConvertOptions()
	options.MaxContentBytes = &maxContentBytes
	counter := 0
	ctx := NewConvertContext(NewMapResolver()).WithIDGenerator(func() string {
		counter++
		return fmt.Sprintf("id-%d", counter)
	}).WithOptions(options)
	long := strings.Repeat("x", 300)
	var blocks []BlockNode
	for index := 0; index < 20; index++ {
		var node BlockNode
		raw := fmt.Sprintf(`{"id": "b%d", "type": "paragraph",
			"paragraph": {"rich_text": [{"type": "text", "plain_text": %q, "text": {"content": %q}}]}}`,
			index, long, long)
		if err := json.Unmarshal([]byte(raw), &node); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, node)
	}
	page := NotionPage{ID: "p"}
	converted := ConvertPage(&page, blocks, ctx)
	if size := len(doc.Marshal(converted.Content)); size > 2_000 {
		t.Errorf("%d", size)
	}
	if len(converted.Content) >= 20 {
		t.Errorf("%d blocks", len(converted.Content))
	}
	ctSame(t, ctAt(converted.Content[len(converted.Content)-1], "content", 0, "text"), TruncationNote)
	ctSame(t, int(ctx.Report().TruncatedBlocks), 20-(len(converted.Content)-1))
}

func TestConvertMapsCodeLanguages(t *testing.T) {
	ctSame(t, codeLanguage("plain text"), "text")
	ctSame(t, codeLanguage("C++"), "cpp")
	ctSame(t, codeLanguage("rust"), "rust")
	ctSame(t, codeLanguage("visual basic"), "vb")
}

func TestConvertMergesReports(t *testing.T) {
	total := NewConvertReport()
	one := NewConvertReport()
	one.Skipped["breadcrumb"] = 2
	one.MissingFiles = 1
	total.Merge(&one)
	total.Merge(&one)
	ctSame(t, total.Skipped["breadcrumb"], uint32(4))
	ctSame(t, total.MissingFiles, uint32(2))
	if total.IsClean() {
		t.Error("merged report is clean")
	}
	clean := NewConvertReport()
	if !clean.IsClean() {
		t.Error("default report is not clean")
	}
}

func TestConvertSplitsColors(t *testing.T) {
	for color, want := range map[string][2]string{
		"red":                {"red", ""},
		"blue_background":    {"", "blue"},
		"default":            {"", ""},
		"default_background": {"", ""},
		"teal":               {"", ""},
	} {
		textColor, background := splitColor(color)
		ctSame(t, [2]string{textColor, background}, want)
	}
}

func TestConvertFindsNotionPageIDsInLinks(t *testing.T) {
	const id = "3c612f56-fdd0-4a30-a4d6-bda7d7426309"
	for raw, want := range map[string]string{
		"/3c612f56fdd04a30a4d6bda7d7426309":                                    id,
		"https://www.notion.so/acme/Plan-3c612f56fdd04a30a4d6bda7d7426309#abc": id,
		"https://app.notion.com/p/3c612f56fdd04a30a4d6bda7d7426309":            id,
		"https://www.notion.so/db?v=1&p=3c612f56fdd04a30a4d6bda7d7426309":      id,
		"https://acme.notion.site/Plan-3c612f56fdd04a30a4d6bda7d7426309":       id,
		"https://example.com/3c612f56fdd04a30a4d6bda7d7426309":                 "",
		"https://www.notion.so/pricing":                                        "",
	} {
		got, ok := notionPageID(raw)
		if got != want || ok != (want != "") {
			t.Errorf("%s: %q %v, want %q", raw, got, ok, want)
		}
	}
}

func TestConvertFormatsTimestamps(t *testing.T) {
	ctSame(t, formatTimestamp("2026-09-01"), "2026-09-01")
	ctSame(t, formatTimestamp("2026-09-01T09:00:00.000Z"), "2026-09-01 09:00 UTC")
	ctSame(t, formatTimestamp("2026-09-15T09:00:00-07:00"), "2026-09-15 09:00 UTC-07:00")
	ctSame(t, formatTimestamp("2026-09-15T09:00:00"), "2026-09-15 09:00")
}
