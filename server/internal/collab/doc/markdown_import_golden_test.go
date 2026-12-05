package doc

// Golden tests of MarkdownToBlocksWithSpans, ObsidianToBlocks and ObsidianLinks against the
// oracle of the Orbit 0.5.1 server (see golden_test.go): one small input per branch of the importer. Made-up
// content only.

import (
	"strings"
	"testing"
)

var impGoldenMembers = []Member{
	{"01a0d778-64cb-7422-a4df-c7eae7996001", "Ada Lovelace"},
	{"01a0d778-64cb-7422-a4df-c7eae7996002", "Ada"},
	{"01a0d778-64cb-7422-a4df-c7eae7996003", "Bob"},
	{"01a0d778-64cb-7422-a4df-c7eae7996004", "Cy"},
	{"01a0d778-64cb-7422-a4df-c7eae7996005", "Cy"},
	{"01a0d778-64cb-7422-a4df-c7eae7996006", "Zoë Ünal"},
}

// impGoldenLinks is the oracle's resolver map: target -> {"page": {href}} | {"image": {url}} |
// {"file": {url, name}}.
var impGoldenLinks = map[string]any{
	"Note":             map[string]any{"page": map[string]any{"href": "/docs/note"}},
	"Note#Part":        map[string]any{"page": map[string]any{"href": "/docs/note#part"}},
	"Folder/Note.md":   map[string]any{"page": map[string]any{"href": "/docs/folder-note"}},
	"My Note.md":       map[string]any{"page": map[string]any{"href": "/docs/my-note"}},
	"pic.png":          map[string]any{"image": map[string]any{"url": "/files/pic"}},
	"assets/pic.png":   map[string]any{"image": map[string]any{"url": "/files/assets-pic"}},
	"doc.pdf":          map[string]any{"file": map[string]any{"url": "/files/doc", "name": "Doc file.pdf"}},
	"sheet.csv#ignore": map[string]any{"file": map[string]any{"url": "/files/sheet", "name": "sheet.csv"}},
}

type impLinkMap map[string]any

func (links impLinkMap) Resolve(target string, _ LinkKind) LinkTarget {
	value, ok := links[target]
	if !ok {
		return nil
	}
	field := func(v any, key string) string { s, _ := getStr(v, key); return s }
	if page, ok := lookup(value, "page"); ok {
		return LinkTargetPage{Href: field(page, "href")}
	}
	if image, ok := lookup(value, "image"); ok {
		return LinkTargetImage{URL: field(image, "url")}
	}
	if file, ok := lookup(value, "file"); ok {
		return LinkTargetFile{URL: field(file, "url"), Name: field(file, "name")}
	}
	return nil
}

var impMarkdownGoldens = map[string]string{
	"headings":     "# One\n## Two *it*\n###### Six\n####### seven\n\nSetext\n===\n\nSub\n---\n\n#\n",
	"marks":        "**b** *i* ~~s~~ ~t~ `c` ***bi*** a <u>u *both*</u> <U>up</U> x<br>y <br/> <br /> <span>s</span>\\\nhard  \nsoft\nend\n",
	"links":        "[a](/x \"T\") [b][r] [c][] [r] <https://auto.example> <me@mail.example> [*em* `c`](u) ![](e.png)\n\n[r]: https://ref.example\n",
	"lists":        "- a\n- b\n  - nested\n    1. deep\n\n3. three\n4. four\n\n0. zero\n\n1. one\n* star\n+ plus\n",
	"tasks":        "- [ ] open\n- [x] done\n* [X] upper\n\n- [ ] loose\n\n  more\n\n1. [x] numbered\n- [ ]\n- [x] ![i](i.png) after\n",
	"items":        "- text\n  > quote child\n  lazy\n- ![a](a.png)\n- # heading item\n- ```\n  code\n  ```\n-\n  late\n",
	"tables":       "| a | *b* |\n|:-|-:|\n| 1 | ![i](x.png) y |\n| only |\n| 1 | 2 | 3 |\n\n|x|\n|-|\n",
	"code":         "```rust extra words\nfn x() {}\n```\n\n    indented\n      more\n\n~~~\n~~~\n\n````\n```\n````\n\n```\ntrailing\n\n```\n",
	"quotes":       "> quote **b**\n>\n> - child\n\n> > nested\n> > two\n\n> - first is a list\n\n>\n\n> # heading\n> text\n",
	"math":         "$x^2$ and $ no $ and $no $ and \\$5 and $a\\$b$ $$ and $\n$ end\n\n$$E=mc^2$$\n\n$$ a $$ b $$\n\n $$  spaced  $$ \n\n$$$$\n\n`$c$` *$i$*\n\n$$x$$ more\n",
	"captions":     "![Alt](https://x.example/a.png)\n\n*A caption*\n\n![b](b.png)\n*same paragraph*\n\n![c](c.png)\n\n***bold italic***\n\n![d](d.png)\n\n*   *\n\ntext ![e](e.png) after\n\n*not a caption*\n\n> ![q](q.png)\n>\n> *quoted caption*\n",
	"mentions":     "Hi @Ada and @Ada Lovelace, mail@Ada, (@Bob) @Cy @Zoë Ünal! @Adam @Bob's `@Bob` **@Ada** @@Ada @ Ada é@Bob 1@Bob\n",
	"html":         "<div>\nblock\n</div>\n\n<!-- comment -->\n\ntext <!-- inline --> end <b>x</b>\n\n<details>\n\ninside\n\n</details>\n\n<?php x ?>\n\n<custom a=\"b\">\n",
	"rules":        "a\n\n---\n\n***\n___\n- - -\nb\n",
	"crlf":         "# T\r\n\r\n- a\r\n- b\r\n\r\n> q\r\n>\r\n> r\r\n\r\n```\r\ncode\r\n```\r\n",
	"unicode":      "Ünïcödé 日本語 🎉 **ß**\n\n- ✓ émoji\n\n# Ελληνικά\u00a0nbsp\n",
	"empty":        "  \n\n\t\n",
	"spans":        "> a\n>\n> b\n>\n\n- x\n\n  y\n\n  - z\n\n\n\n| t |\n|---|\n| 1 |\n\n\n",
	"unsupported":  "[^1]\n\n[^1]: note\n\n[r]: /u\n\n[ref][r] *open [x](y) **b**\n",
	"metadata_off": "---\ntitle: x\n---\n\n[[Note]] ==hi== %%c%%\n\n> [!note] Title\n> body\n",
}

func TestGoldenMarkdownToBlocks(t *testing.T) {
	members := []any{}
	for _, member := range impGoldenMembers {
		members = append(members, []any{member.ID, member.Name})
	}
	run := func(name, markdown string) {
		request := map[string]any{"op": "markdown_to_blocks", "markdown": markdown, "members": members}
		want := goldenOK(t, "import_"+name, request)
		blocks, spans := MarkdownToBlocksWithSpans(markdown, impGoldenMembers)
		got := map[string]any{"blocks": blocks, "spans": spansJSON(spans)}
		assertSame(t, name, request, got, want)
	}
	for name, markdown := range impMarkdownGoldens {
		t.Run(name, func(t *testing.T) { run(name, markdown) })
	}
	t.Run("depth", func(t *testing.T) {
		// Past MaxBlockDepth a block's text becomes flat paragraphs: here a quote inside a list
		// item at depth 50.
		run("depth", strings.Repeat(">", 49)+" - a **b**\n"+strings.Repeat(">", 49)+"   > c *d* [l](u)\n"+
			strings.Repeat(">", 49)+"   > - e\n"+strings.Repeat(">", 49)+"   f\n")
	})
}

var impObsidianGoldens = map[string]string{
	"wikilinks":   "See [[Note]], [[Note#Part|the part]], [[Note#Part]], [[#Only]], [[Gone]], [[Gone#H|al]], [[ ]] and **[[Note]]**.\n",
	"embeds":      "![[pic.png]] ![[doc.pdf]] ![[Note]] ![[missing.png]] ![alt](assets/pic.png) ![](assets/pic.png) ![x](https://remote.example/x.png) ![](missing.png)\n\ntext ![[pic.png|ignored]] after\n",
	"file_links":  "See [[pic.png]] and [[doc.pdf|the doc]] and [rel](Folder/Note.md) [sp](My%20Note.md) [ext](https://x.example) [abs](/a) [frag](#h) [sheet](sheet.csv#ignore) [none](gone.md)\n",
	"callouts":    "> [!note] Title\n> body\n\n> [!WARNING]-\n> folded\n\n> [!faq]+ **Bold** q\n> line2\n>\n> para\n\n> [!unknown]\n\n> [!bad kind] x\n\n> [!x-y_z] t\n\n> [!tip]\n\n> plain\n\n> [!info] *it* [[Note]]\n> more @Ada\n",
	"highlights":  "==mark== and ==half\n\n**==b==** ==a **b** c== [==l==](https://x.example) `==c==`\n\n==one== ==two== ==\n",
	"comments":    "a %%hidden%% b\n%%\nmulti\n%%\n```\n%%kept%%\n```\n`%%code%%` %%open\nstill hidden\n%% shown\n",
	"frontmatter": "---\ntitle: x\ntags: [a]\n---\n# After\n\n---\nnot: meta\n---\n",
	"captions":    "![[pic.png]]\n\n*Embed caption*\n\n[[doc.pdf]]\n\n*not after a file*\n",
	"no_resolve":  "plain $x$ text @Ada\n",
}

func TestGoldenObsidianToBlocks(t *testing.T) {
	for name, markdown := range impObsidianGoldens {
		t.Run(name, func(t *testing.T) {
			request := map[string]any{"op": "obsidian_to_blocks", "markdown": markdown, "links": impGoldenLinks}
			want := goldenOK(t, "obsidian_"+name, request)
			assertSame(t, name, request, ObsidianToBlocks(markdown, impLinkMap(impGoldenLinks)), want)
		})
	}
}

func TestGoldenObsidianLinks(t *testing.T) {
	markdown := "[[Note#H|x]] ![[pic.png]] [a](My%20Note.md) [b](https://x.example) [c](mailto:a@b.example) " +
		"[d](C:/win) [e](%C3%A9t%C3%A9.md) [f](bad%ZZ%e2%82.md) [g](a+b-c.d:x) [h](1x:y) %%[[Hidden]]%% [[ ]]\n\n" +
		"```\n[[InCode]]\n```\n\n![alt](assets/pic.png) ![r](https://r.example/x.png)\n"
	request := map[string]any{"op": "obsidian_links", "markdown": markdown}
	want := goldenOK(t, "obsidian_links", request)
	got := []any{}
	for _, link := range ObsidianLinks(markdown) {
		kind := "link"
		if link.Kind == LinkKindEmbed {
			kind = "embed"
		}
		got = append(got, []any{link.Target, kind})
	}
	assertSame(t, "obsidian_links", request, got, want)
}
