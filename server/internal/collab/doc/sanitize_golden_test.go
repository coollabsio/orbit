package doc

// Golden tests of the content policy (sanitize.go) against the oracle of the Orbit 0.5.1 server (see golden_test.go).
// Made-up content only.

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	ygo "github.com/Deln0r/ygo"
)

const (
	sanitizeWorkspace = "0199a0b0-0000-7000-8000-00000000aaaa"
	sanitizeDoc       = "0199a0b0-0000-7000-8000-00000000bbbb"
	sanitizeOther     = "0199a0b0-0000-7000-8000-00000000cccc"
	sanitizeUser      = "0199a0b0-0000-7000-8000-0000000000a1"
)

var sanitizeHrefs = []string{
	"https://example.com/a", "HTTP://x.y", "HtTpS://x.y/p?q#f", "mailto:a@b.c", "MAILTO:A@B.C",
	" https://x.y ", "\u00a0https://x.y", "https://x\u200b.y", "java\x00script:alert(1)",
	" java\tscript:alert(1)", "javascript:alert(1)", "JaVaScRiPt:x", "data:text/html,x",
	"vbscript:x", "ftp://x.y", "file:///etc/passwd", "example.com/x", "example.com",
	"www.example.com?q=1", "example.com:8080/x", "example.com:8080", "example.com:8080?x",
	"example.com:80a", "example.com:/x", "a.b:12#f", "localhost:3000", "a/b.c:1",
	"/relative", "//evil.com", "#frag", "?q=1", "./x.y", "..", "\\\\evil.com", "", " ", "\u3000",
	"noDot", "no-dot/x.y", "x.y/a/b", "1.2.3.4", "1.2.3.4:5", "ä.com", "\ufeffexample.com",
	"/docs/" + sanitizeDoc, "/docs/" + strings.ToUpper(sanitizeDoc), "/docs/" + sanitizeDoc + "/x",
	"/docs/not-a-uuid", " /docs/" + sanitizeDoc, "/docs/" + sanitizeDoc + "\u200b", "http:", "https:x",
	"mailto:", "tel:123", "c:\\x.y", "a+b.c:1", "a+b:x.y",
}

func policyJSON(kind DocKind, workspace string) map[string]any {
	return map[string]any{"kind": string(kind), "workspace_id": workspace, "doc_id": sanitizeDoc}
}

func linkPolicy(kind DocKind, workspace string) LinkPolicy {
	return LinkPolicy{Kind: kind, WorkspaceID: workspace, DocID: sanitizeDoc}
}

func TestGoldenNormalizeLinkHref(t *testing.T) {
	for i, href := range sanitizeHrefs {
		request := map[string]any{"op": "normalize_link_href", "href": href}
		want := goldenOK(t, fmt.Sprintf("sanitize_href_%02d", i), request)
		var got any
		if normalized, ok := NormalizeLinkHref(href); ok {
			got = normalized
		}
		assertSame(t, fmt.Sprintf("href %q", href), request, got, want)
	}
}

func sanitizeFileURLs(workspace string) []string {
	page := "/api/v1/workspaces/" + sanitizeWorkspace + "/pages/" + sanitizeDoc + "/files/" + sanitizeUser
	attachment := "/api/v1/workspaces/" + workspace + "/tasks/" + sanitizeOther + "/attachments/" + sanitizeUser + "/download"
	return []string{
		"", page, strings.ToUpper(page), page + "/x", page + "?x", strings.Replace(page, "/pages/", "/tasks/", 1),
		attachment, strings.Replace(attachment, workspace, sanitizeOther, 1),
		strings.Replace(attachment, workspace, strings.ToUpper(workspace), 1),
		strings.TrimSuffix(attachment, "/download"), attachment + "/x",
		strings.Replace(attachment, sanitizeOther, "not-a-uuid", 1),
		"https://cdn.example.com/a.png", "HTTP://cdn.example.com/a.png", "http://x", "https://", "http:///x",
		"https:///x", "https:\\\\x", "https://a b", " https://a.b", "https://a.b\u200b", "javascript:alert(1)",
		"data:image/png;base64,AA", "/api/v1/other", "cdn.example.com/a.png", "ftp://x.y/a",
	}
}

func TestGoldenIsSafeFileURL(t *testing.T) {
	for i, url := range sanitizeFileURLs(sanitizeWorkspace) {
		request := map[string]any{"op": "is_safe_file_url", "url": url}
		want := goldenOK(t, fmt.Sprintf("sanitize_file_url_%02d", i), request)
		assertSame(t, fmt.Sprintf("url %q", url), request, IsSafeFileURL(url), want)
	}
}

func TestGoldenIsUUID(t *testing.T) {
	values := []string{
		sanitizeUser, strings.ToUpper(sanitizeUser), "0199A0b0-0000-7000-8000-0000000000a1", "",
		strings.Replace(sanitizeUser, "-", "", 1) + "0", sanitizeUser + "0", "g199a0b0-0000-7000-8000-0000000000a1",
		"0199a0b0_0000-7000-8000-0000000000a1", "0199a0b0-0000-7000-8000-0000000000ä",
	}
	for i, value := range values {
		for _, lower := range []bool{false, true} {
			request := map[string]any{"op": "is_uuid", "value": value, "lowercase_only": lower}
			want := goldenOK(t, fmt.Sprintf("sanitize_uuid_%02d_%t", i, lower), request)
			assertSame(t, fmt.Sprintf("uuid %q %t", value, lower), request, IsUUID(value, lower), want)
		}
	}
}

// sanitizeLinksParagraph is a paragraph with one link per href (the link's text names it).
func sanitizeLinksParagraph() any {
	content := []any{}
	for i, href := range sanitizeHrefs {
		content = append(content, map[string]any{
			"type": "link", "href": href,
			"content": []any{map[string]any{"type": "text", "text": fmt.Sprint(i), "styles": map[string]any{"bold": true}}},
		})
	}
	return map[string]any{"type": "paragraph", "content": content}
}

// sanitizeFileBlocks is one image or file block per URL, nested under a paragraph too.
func sanitizeFileBlocks(workspace string) []any {
	var blocks []any
	for i, url := range sanitizeFileURLs(workspace) {
		kind := "image"
		if i%2 == 1 {
			kind = "file"
		}
		blocks = append(blocks, map[string]any{"type": kind, "props": map[string]any{"url": url, "name": fmt.Sprint(i)}})
	}
	return blocks
}

var sanitizeBlockGoldens = map[string]string{
	"unknown": `[
		{"type": "unknown"}, {"type": 3}, {"id": "no-type"}, "text", 4, null, [],
		{"type": "page", "props": {"pageId": "` + sanitizeDoc + `"}},
		{"type": "database", "props": {"databaseId": "` + sanitizeDoc + `", "linkId": ""}},
		{"type": "paragraph", "content": "kept", "children": [
			{"type": "video"}, {"type": "page", "props": {"pageId": "x"}},
			{"type": "bulletListItem", "content": [], "children": [{"type": "nope"}, {"type": "codeBlock", "content": "c"}]}
		]},
		{"type": "toggleListItem", "children": "not an array"},
		{"type": "table", "content": {"type": "tableContent", "rows": [{"cells": [[{"type": "link", "href": "javascript:x", "content": "cell"}]]}]}}
	]`,
	"mentions": `[{"type": "paragraph", "content": [
		{"type": "mention", "props": {"userId": "0199A0B0-0000-7000-8000-0000000000A1", "name": "Ann", "extra": 1}, "content": "x"},
		{"type": "mention", "props": {"userId": "not-a-uuid", "name": "Bob"}},
		{"type": "mention", "props": {"userId": 7}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "` + strings.Repeat("ñ", 150) + `"}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": 5}},
		{"type": "mention", "props": "bad", "content": "y"},
		{"type": "mention", "props": {"name": "` + strings.Repeat("é", 120) + `"}},
		{"type": "mention"},
		{"type": "link", "href": "https://x.y", "content": [{"type": "mention", "props": {"userId": "bad", "name": "Cy"}}]},
		"loose", 3
	], "props": {"note": [{"type": "mention", "props": {"userId": "bad", "name": "Dee"}}]},
	"children": [{"type": "paragraph", "content": [{"type": "mention", "props": {"userId": "x", "name": ""}}]}]}]`,
	"math": `[{"type": "paragraph", "content": [
		{"type": "math", "props": {"latex": "E=mc^2", "extra": 1}, "content": "x"},
		{"type": "math", "props": {"latex": 7}},
		{"type": "math"},
		{"type": "math", "props": {"latex": "` + strings.Repeat("∑", 2040) + `"}},
		{"type": "link", "href": "x.y", "content": [{"type": "math", "props": {"latex": null}}]}
	], "children": [{"type": "heading", "content": [{"type": "math", "props": "x"}]}]}]`,
	"links_nested": `[{"type": "paragraph", "content": [
		{"type": "link", "href": "javascript:x", "content": [
			{"type": "link", "href": "example.com", "content": [{"type": "text", "text": "inner", "styles": {}}]},
			{"type": "text", "text": "outer", "styles": {}}]},
		{"type": "link", "content": [{"type": "text", "text": "no href", "styles": {}}]},
		{"type": "link", "href": 5, "content": "string content"},
		{"type": "link", "href": "https://ok.example", "content": "string content kept", "extra": {"type": "link", "href": "javascript:y"}},
		{"type": "link", "href": "https://ok.example"}
	]}]`,
}

func TestGoldenSanitizeBlocks(t *testing.T) {
	policies := []struct {
		name     string
		policy   map[string]any
		goPolicy *LinkPolicy
	}{
		{"none", nil, nil},
		{"page", policyJSON(DocKindPage, sanitizeWorkspace), ptr(linkPolicy(DocKindPage, sanitizeWorkspace))},
		{"task", policyJSON(DocKindTask, sanitizeWorkspace), ptr(linkPolicy(DocKindTask, sanitizeWorkspace))},
	}
	cases := map[string][]any{
		"links": {sanitizeLinksParagraph()},
		"files": append(sanitizeFileBlocks(sanitizeWorkspace),
			map[string]any{"type": "paragraph", "children": sanitizeFileBlocks(sanitizeWorkspace)[:8]},
			map[string]any{"type": "image", "props": map[string]any{"url": Int(5)}},
			map[string]any{"type": "image", "props": map[string]any{"name": "no url"}},
			map[string]any{"type": "file", "props": "not an object"},
			map[string]any{"type": "image"},
		),
	}
	for name, text := range sanitizeBlockGoldens {
		blocks, err := ParseBlocks([]byte(text))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cases[name] = blocks
	}
	for name, blocks := range cases {
		for _, p := range policies {
			request := map[string]any{"op": "sanitize_blocks", "blocks": blocks}
			if p.policy != nil {
				request = map[string]any{"op": "sanitize_blocks_for", "blocks": blocks, "policy": p.policy}
			}
			want := goldenOK(t, "sanitize_blocks_"+name+"_"+p.name, request)
			input := roundTrip(blocks).([]any)
			before := Marshal(input)
			var got []any
			if p.goPolicy == nil {
				got = SanitizeBlocks(input)
			} else {
				got = SanitizeBlocksFor(input, *p.goPolicy)
			}
			assertSame(t, name+" "+p.name, request, got, want)
			if string(Marshal(input)) != string(before) {
				t.Errorf("%s %s: the input changed", name, p.name)
			}
		}
	}
}

func ptr[T any](value T) *T { return &value }

var trimGoldens = map[string]string{
	"edges": `[
		{"type": "paragraph", "content": [], "children": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "  ", "styles": {}}]},
		{"type": "paragraph"},
		{"type": "paragraph", "content": null},
		{"type": "paragraph", "content": [{"type": "text", "text": "\n\u00a0\u3000hi ", "styles": {"bold": true}}]},
		{"type": "paragraph", "content": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "there\n", "styles": {}}, {"type": "text", "text": "\n", "styles": {}}, {"type": "text", "text": " \t", "styles": {}}]},
		{"type": "paragraph", "content": [{"type": "text", "text": "\n", "styles": {}}]}
	]`,
	"all_blank": `[{"type": "paragraph"}, {"type": "paragraph", "content": [{"type": "text", "text": "\n", "styles": {}}]}]`,
	"not_blank": `[
		{"type": "paragraph", "content": "a string"},
		{"type": "paragraph", "content": [{"type": "mention", "props": {"userId": "x"}}]},
		{"type": "paragraph", "content": [{"type": "text", "text": 5}]},
		{"type": "paragraph", "children": [{"type": "paragraph"}]},
		{"type": "paragraph", "content": [], "children": "x"},
		{"type": "heading", "content": []},
		{"type": "paragraph", "content": [{"type": "text", "text": "  x  ", "styles": {}}]}
	]`,
	"code": `[
		{"type": "codeBlock", "content": [{"type": "text", "text": "  x  ", "styles": {}}]},
		{"type": "paragraph", "content": [{"type": "text", "text": "  ", "styles": {}}, {"type": "text", "text": " c ", "styles": {"code": true}}, {"type": "text", "text": " d ", "styles": {}}]},
		{"type": "paragraph", "content": [{"type": "text", "text": " e ", "styles": {"code": "true"}}, {"type": "link", "href": "https://x.y", "content": " f "}]},
		{"type": "codeBlock", "content": [{"type": "text", "text": "  y  ", "styles": {}}]}
	]`,
	"single":            `[{"type": "paragraph", "content": [{"type": "text", "text": "  ", "styles": {}}, {"type": "text", "text": " one ", "styles": {}}, {"type": "text", "text": "\n", "styles": {}}]}]`,
	"single_blank_text": `[{"type": "image", "props": {"url": "/x.png"}}, {"type": "paragraph", "content": [{"type": "text", "text": "x", "styles": {}}], "children": [{"type": "paragraph"}]}, {"type": "paragraph", "content": [{"type": "text", "text": "  ", "styles": {}}, {"type": "text", "text": "  ", "styles": {}}], "children": [{"type": "paragraph"}]}]`,
	"non_objects":       `[3, "x", {"type": "paragraph", "content": {"text": " a "}}]`,
	"empty":             `[]`,
}

func TestGoldenTrimCommentBlocks(t *testing.T) {
	for name, text := range trimGoldens {
		blocks, err := ParseBlocks([]byte(text))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		request := map[string]any{"op": "trim_comment_blocks", "blocks": blocks}
		want := goldenOK(t, "sanitize_trim_"+name, request)
		input := roundTrip(blocks).([]any)
		before := Marshal(input)
		assertSame(t, "trim "+name, request, TrimCommentBlocks(input), want)
		if string(Marshal(input)) != string(before) {
			t.Errorf("trim %s: the input changed", name)
		}
	}
}

// sanitizeElements lists the elements of the document with tag, in document order.
func sanitizeElements(fragment *ygo.XmlFragment, tag string) []*ygo.XmlElement {
	var out []*ygo.XmlElement
	var walk func(parent xmlParent)
	walk = func(parent xmlParent) {
		for _, child := range children(parent) {
			if element, ok := child.(*ygo.XmlElement); ok {
				if element.NodeName() == tag {
					out = append(out, element)
				}
				walk(element)
			}
		}
	}
	walk(fragment)
	return out
}

func sanitizeTexts(fragment *ygo.XmlFragment) []*ygo.XmlText {
	var out []*ygo.XmlText
	var walk func(parent xmlParent)
	walk = func(parent xmlParent) {
		for _, child := range children(parent) {
			switch c := child.(type) {
			case *ygo.XmlElement:
				walk(c)
			case *ygo.XmlText:
				out = append(out, c)
			}
		}
	}
	walk(fragment)
	return out
}

// repairCase is a document written from blocks, then changed by edit (raw Yjs edits a member
// could send).
type repairCase struct {
	blocks string
	edit   func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment)
}

var longName = strings.Repeat("ñ", 130)

var repairCases = map[string]repairCase{
	"links": {blocks: `[{"id": "p", "type": "paragraph", "content": [
		{"type": "link", "href": "javascript:alert(1)", "content": "bad"},
		{"type": "text", "text": " 😀 ", "styles": {}},
		{"type": "link", "href": "https://ok.example", "content": "good"},
		{"type": "link", "href": "example.com/x", "content": [{"type": "text", "text": "bare", "styles": {"bold": true}}]},
		{"type": "link", "href": " https://noise.example", "content": "noise"},
		{"type": "link", "href": "/docs/` + sanitizeDoc + `", "content": "page"},
		{"type": "link", "href": "HTTP://Upper.example", "content": "upper"},
		{"type": "link", "href": "", "content": "empty"}
	]}, {"id": "q", "type": "heading", "content": [{"type": "link", "href": "data:x", "content": "h"}],
		"children": [{"id": "r", "type": "paragraph", "content": [{"type": "link", "href": "vbscript:x", "content": "deep"}]}]},
	{"id": "c", "type": "codeBlock", "content": "code"},
	{"id": "t", "type": "table", "content": {"type": "tableContent", "rows": [{"cells": [[{"type": "link", "href": "javascript:x", "content": "cell"}]]}]}}]`,
		edit: func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			texts := sanitizeTexts(fragment)
			// A link that is not a map, a map without href, a numeric href, and an embed before them.
			text := texts[0]
			_ = text.InsertEmbed(txn, 0, map[string]any{"x": int64(1)})
			_ = text.InsertWithAttributes(txn, text.Length(), "s", ygo.Attrs{"link": "https://x.y"})
			_ = text.InsertWithAttributes(txn, text.Length(), "m", ygo.Attrs{"link": map[string]any{"other": "x"}})
			_ = text.InsertWithAttributes(txn, text.Length(), "n", ygo.Attrs{"link": map[string]any{"href": int64(5)}})
			_ = text.InsertWithAttributes(txn, text.Length(), "o", ygo.Attrs{"link": map[string]any{"href": "https://a.b", "target": "_blank"}})
			_ = text.InsertWithAttributes(txn, text.Length(), "z", ygo.Attrs{"link": map[string]any{"href": "https://a.b"}, "bold": map[string]any{}})
			// Two runs of one bad link with a redundant marker between them.
			_ = text.InsertWithAttributes(txn, text.Length(), "r1", ygo.Attrs{"link": map[string]any{"href": "javascript:r"}})
			_ = text.Format(txn, text.Length()-1, 1, ygo.Attrs{"link": map[string]any{"href": "javascript:r"}})
			_ = text.InsertWithAttributes(txn, text.Length(), "r2", ygo.Attrs{"link": map[string]any{"href": "javascript:r"}})
		},
	},
	"files": {blocks: `[
		{"id": "a", "type": "image", "props": {"url": "javascript:alert(1)"}},
		{"id": "b", "type": "image", "props": {"url": "https://cdn.example/a.png"}},
		{"id": "c", "type": "file", "props": {"url": "/api/v1/workspaces/` + sanitizeWorkspace + `/pages/` + sanitizeDoc + `/files/` + sanitizeUser + `"}},
		{"id": "d", "type": "file", "props": {"url": "/api/v1/workspaces/` + sanitizeWorkspace + `/tasks/` + sanitizeDoc + `/attachments/` + sanitizeUser + `/download"}},
		{"id": "e", "type": "image", "props": {"url": "/api/v1/workspaces/` + sanitizeOther + `/tasks/` + sanitizeDoc + `/attachments/` + sanitizeUser + `/download"}},
		{"id": "f", "type": "image", "props": {"url": ""}},
		{"id": "g", "type": "image", "props": {"url": "x"}},
		{"id": "h", "type": "image", "props": {"url": "y"}},
		{"id": "i", "type": "file", "props": {"url": "z"}},
		{"id": "j", "type": "file", "props": {"url": "w"}},
		{"id": "k", "type": "paragraph", "content": "p", "children": [{"id": "l", "type": "image", "props": {"url": "data:x"}}]},
		{"id": "m", "type": "video", "props": {"url": "javascript:x"}}
	]`,
		edit: func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			images := sanitizeElements(fragment, "image")
			files := sanitizeElements(fragment, "file")
			images[3].SetAttributeAny(txn, "url", int64(5))
			images[4].SetAttributeAny(txn, "url", nil)
			files[2].SetAttributeAny(txn, "url", ygo.Undefined{})
			files[3].RemoveAttribute(txn, "url")
		},
	},
	"mentions": {blocks: `[{"id": "p", "type": "paragraph", "content": [
		{"type": "text", "text": "a ", "styles": {}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "Ann"}},
		{"type": "mention", "props": {"userId": "` + strings.ToUpper(sanitizeUser) + `", "name": "Upper"}},
		{"type": "mention", "props": {"userId": "not-a-uuid", "name": "Bob"}},
		{"type": "text", "text": " b ", "styles": {}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "` + longName + `"}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "x"}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "y"}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "z"}},
		{"type": "mention", "props": {"name": "no user"}},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "` + strings.Repeat("n", 100) + `"}}
	], "children": [{"id": "q", "type": "paragraph", "content": [{"type": "mention", "props": {"userId": "x", "name": "Deep"}}]}]}]`,
		edit: func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			mentions := sanitizeElements(fragment, "mention")
			mentions[0].SetAttributeAny(txn, "onclick", "x")
			mentions[0].SetAttributeAny(txn, "data", int64(1))
			mentions[0].SetAttributeAny(txn, "name", int64(3))
			mentions[5].SetAttributeAny(txn, "name", nil)
			mentions[6].SetAttributeAny(txn, "name", ygo.Undefined{})
			mentions[7].RemoveAttribute(txn, "name")
			mentions[8].SetAttributeAny(txn, "userId", int64(1))
			mentions[9].RemoveAttribute(txn, "userId")
			// A mention outside a paragraph (a member can put one anywhere).
			heading := pushElement(txn, children(fragment)[0].(*ygo.XmlElement), "mention")
			heading.SetAttributeAny(txn, "userId", "bad")
		},
	},
	"math": {blocks: `[{"id": "p", "type": "paragraph", "content": [
		{"type": "math", "props": {"latex": "E=mc^2"}},
		{"type": "math", "props": {"latex": "` + strings.Repeat("∑", 2010) + `"}},
		{"type": "math", "props": {"latex": "a"}},
		{"type": "math", "props": {"latex": "b"}},
		{"type": "math", "props": {"latex": "c"}},
		{"type": "math", "props": {"latex": "` + strings.Repeat("x", 2000) + `"}}
	]}]`,
		edit: func(txn *ygo.TransactionMut, fragment *ygo.XmlFragment) {
			formulas := sanitizeElements(fragment, "math")
			formulas[0].SetAttributeAny(txn, "extra", "no")
			formulas[0].SetAttributeAny(txn, "userId", sanitizeUser)
			formulas[2].SetAttributeAny(txn, "latex", int64(7))
			formulas[3].SetAttributeAny(txn, "latex", nil)
			formulas[4].SetAttributeAny(txn, "latex", ygo.Undefined{})
		},
	},
	"clean": {blocks: `[{"id": "p", "type": "paragraph", "content": [
		{"type": "link", "href": "https://ok.example", "content": "ok"},
		{"type": "mention", "props": {"userId": "` + sanitizeUser + `", "name": "Ann"}},
		{"type": "math", "props": {"latex": "x"}}
	]}, {"id": "i", "type": "image", "props": {"url": "https://cdn.example/a.png"}}]`},
}

// repairInGo applies update to a fresh document, repairs it, and returns the blocks, whether it
// changed, and the full state.
func repairInGo(t *testing.T, update []byte, policy *LinkPolicy, links bool) ([]any, bool, []byte) {
	t.Helper()
	d := NewDoc(1)
	if err := ygo.ApplyUpdate(d, update); err != nil {
		t.Fatalf("apply: %v", err)
	}
	txn := d.WriteTxn()
	fragment := ygo.XmlFragmentIn(txn, Fragment)
	var changed bool
	if policy == nil {
		changed = RepairDocument(txn, fragment)
	} else {
		changed = RepairDocumentFor(txn, fragment, *policy, links)
	}
	txn.Commit()
	return DocToBlocks(d), changed, ygo.EncodeStateAsUpdate(d)
}

func repairCaseUpdate(t *testing.T, c repairCase) []byte {
	t.Helper()
	blocks, err := ParseBlocks([]byte(c.blocks))
	if err != nil {
		t.Fatal(err)
	}
	d := NewDoc(7)
	txn := d.WriteTxn()
	fragment := ygo.XmlFragmentIn(txn, Fragment)
	WriteBlocks(txn, fragment, blocks)
	txn.Commit()
	if c.edit != nil {
		txn = d.WriteTxn()
		c.edit(txn, ygo.XmlFragmentIn(txn, Fragment))
		txn.Commit()
	}
	return ygo.EncodeStateAsUpdate(d)
}

func TestGoldenRepairDocument(t *testing.T) {
	variants := []struct {
		name   string
		policy *LinkPolicy
		links  bool
	}{
		{"none", nil, true},
		{"page", ptr(linkPolicy(DocKindPage, sanitizeWorkspace)), true},
		{"task", ptr(linkPolicy(DocKindTask, sanitizeWorkspace)), true},
		{"task_nolinks", ptr(linkPolicy(DocKindTask, sanitizeWorkspace)), false},
	}
	for name, c := range repairCases {
		update := repairCaseUpdate(t, c)
		encoded := base64.StdEncoding.EncodeToString(update)
		for _, v := range variants {
			label := "repair_" + name + "_" + v.name
			request := map[string]any{"op": "repair_document", "updates": []any{encoded}}
			if v.policy != nil {
				request["policy"] = policyJSON(v.policy.Kind, v.policy.WorkspaceID)
				request["links"] = v.links
			}
			want := goldenOK(t, "sanitize_"+label, request)
			blocks, changed, full := repairInGo(t, update, v.policy, v.links)
			assertSame(t, label+" blocks", request, blocks, get(want, "blocks"))
			assertSame(t, label+" changed", request, changed, get(want, "changed"))
			// yrs reads the Go edit the same way.
			readRequest := map[string]any{"op": "doc_to_blocks", "updates": []any{base64.StdEncoding.EncodeToString(full)}}
			assertSame(t, label+" read by yrs", readRequest, blocks, goldenOK(t, "sanitize_"+label+"_yrs", readRequest))
			// A repaired document needs no further repair.
			if _, again, _ := repairInGo(t, full, v.policy, v.links); again {
				t.Errorf("%s: a second repair changed the document", label)
			}
		}
	}
}
