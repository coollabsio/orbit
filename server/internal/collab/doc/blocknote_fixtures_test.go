package doc

// The converter against the BlockNote goldens in apps/server/tests/fixtures/collab (written by the web
// test collabParity.test.ts from the real editor schema), and ReconcileBlocks on them. The goldens in
// fixtures/collab/rust were made by the Orbit 0.5.1 server.

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	ygo "github.com/Deln0r/ygo"
)

var collabFixtures = filepath.Join("..", "..", "..", "testdata", "fixtures", "collab")

func readFixture(t *testing.T, path string) any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return mustValue(t, string(data))
}

// fixtureNames lists fixtures/collab/*.json by name, sorted.
func fixtureNames(t *testing.T) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(collabFixtures, "*.json"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("no fixtures in %s: %v", collabFixtures, err)
	}
	var names []string
	for _, path := range paths {
		names = append(names, strings.TrimSuffix(filepath.Base(path), ".json"))
	}
	sort.Strings(names)
	return names
}

func fixture(t *testing.T, name string) any {
	t.Helper()
	return readFixture(t, filepath.Join(collabFixtures, name+".json"))
}

func unbase64(t *testing.T, value any) []byte {
	t.Helper()
	text, _ := value.(string)
	data, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func docFrom(t *testing.T, update []byte, clientID uint64) *ygo.Doc {
	t.Helper()
	d := NewDoc(clientID)
	if err := ygo.ApplyUpdate(d, update); err != nil {
		t.Fatal(err)
	}
	return d
}

func fixtureDoc(t *testing.T, name string) *ygo.Doc {
	t.Helper()
	return docFrom(t, unbase64(t, get(fixture(t, name), "y_update")), 0)
}

// dumpNumbers makes every number a float, as the dump of the goldens does.
func dumpNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		f, _ := asF64(v)
		return Float(f)
	case []any:
		for i, item := range v {
			v[i] = dumpNumbers(item)
		}
	case map[string]any:
		for key, item := range v {
			v[key] = dumpNumbers(item)
		}
	}
	return value
}

// dump is the document's structure: element tags with their (defined) attributes, text as runs
// of {insert, attrs}. Item ids, client ids and block ids are left out. Text runs are the
// chunks of diffChunks, so a format marker that changes nothing does not count.
func dump(d *ygo.Doc) any {
	fragment := ygo.NewXmlFragment(d, Fragment)
	txn := d.ReadTxn()
	defer txn.Close()
	var node func(child any) any
	node = func(child any) any {
		switch c := child.(type) {
		case *ygo.XmlElement:
			attrs := map[string]any{}
			for _, name := range attributeNames(c) {
				switch value, kind := yAttribute(c, name); kind {
				case yAttrValue:
					attrs[name] = dumpNumbers(roundTrip(ygo.JSONValue(value)))
				case yAttrOther:
					attrs[name] = "<shared type>"
				}
			}
			kids := []any{}
			for _, grandchild := range children(c) {
				kids = append(kids, node(grandchild))
			}
			if c.NodeName() == "blockContainer" {
				return map[string]any{"tag": "blockContainer", "id": attrs["id"], "children": kids}
			}
			return map[string]any{"tag": c.NodeName(), "attrs": attrs, "children": kids}
		case *ygo.XmlText:
			runs := []any{}
			var last map[string]any
			c.Range(func(kind ygo.ChunkKind, value any, attrs ygo.Attrs) bool {
				dumped := dumpNumbers(roundTrip(ygo.JSONValue(map[string]any(attrs))))
				if kind != ygo.ChunkString {
					last = nil
					runs = append(runs, map[string]any{"insert": "<embed>", "attrs": dumped})
					return true
				}
				if last != nil && Equal(last["attrs"], dumped) {
					last["insert"] = last["insert"].(string) + value.(string)
					return true
				}
				last = map[string]any{"insert": value, "attrs": dumped}
				runs = append(runs, last)
				return true
			})
			return map[string]any{"text": runs}
		}
		return nil
	}
	out := []any{}
	for _, child := range children(fragment) {
		out = append(out, node(child))
	}
	return out
}

func TestFixturesCoverTheNotionFixturesAndTheEditorExercise(t *testing.T) {
	names := fixtureNames(t)
	notion := 0
	found := false
	for _, name := range names {
		found = found || name == "editor_exercise"
		if strings.HasPrefix(name, "notion_") {
			notion++
		}
	}
	expected, err := os.ReadDir(filepath.Join(collabFixtures, "..", "notion", "expected"))
	if err != nil {
		t.Fatal(err)
	}
	if !found || notion != len(expected) {
		t.Errorf("%v: %d notion fixtures for %d expected files", names, notion, len(expected))
	}
}

func TestBlockNoteDocumentsProjectExactlyLikeBlockNote(t *testing.T) {
	for _, name := range fixtureNames(t) {
		golden := fixture(t, name)
		d := docFrom(t, unbase64(t, get(golden, "y_update")), 99)
		if got := DocToBlocks(d); !Equal(roundTrip(got), get(golden, "expected")) {
			t.Errorf("%s: DocToBlocks(BlockNote's document) differs from yDocToBlocks\n go:   %s\n want: %s",
				name, Marshal(got), Marshal(get(golden, "expected")))
		}
	}
}

func TestGoBuiltDocumentsMatchBlockNoteStructureAndProjection(t *testing.T) {
	for _, name := range fixtureNames(t) {
		golden := fixture(t, name)
		blocks, _ := getArray(golden, "blocks")
		goDoc := docFrom(t, BlocksToUpdate(cloneBlocks(blocks), 2), 99)
		jsDoc := docFrom(t, unbase64(t, get(golden, "y_update")), 99)
		if got, want := dump(goDoc), dump(jsDoc); !Equal(got, want) {
			t.Errorf("%s: the Go-built document differs from BlockNote's\n go: %s\n js: %s", name, Marshal(got), Marshal(want))
		}
		if got := DocToBlocks(goDoc); !Equal(roundTrip(got), get(golden, "expected")) {
			t.Errorf("%s: Go round trip\n go:   %s\n want: %s", name, Marshal(got), Marshal(get(golden, "expected")))
		}
		// The update built by Orbit 0.5.1 (checked in, read by the web test) means the same document.
		stored := readFixture(t, filepath.Join(collabFixtures, "rust", name+".json"))
		rustDoc := docFrom(t, unbase64(t, get(stored, "update")), 99)
		if got, want := dump(goDoc), dump(rustDoc); !Equal(got, want) {
			t.Errorf("%s: the Go-built document differs from the Rust-built one\n go:   %s\n rust: %s", name, Marshal(got), Marshal(want))
		}
	}
}

func TestReplacingADocumentKeepsOneConsistentTree(t *testing.T) {
	d := fixtureDoc(t, "editor_exercise")
	txn := d.WriteTxn()
	ReplaceBlocks(txn, ygo.XmlFragmentIn(txn, Fragment), mustBlocks(t, `[{"id": "r1", "type": "paragraph", "content": "Replaced"}]`))
	txn.Commit()
	blocks := DocToBlocks(d)
	if len(blocks) != 1 || get(blocks[0], "id") != "r1" {
		t.Fatalf("%s", Marshal(blocks))
	}
	assertJSON(t, "content", get(blocks[0], "content"), `[{"type": "text", "text": "Replaced", "styles": {}}]`)
}

func commentKeyCount(d *ygo.Doc) int {
	return strings.Count(string(Marshal(dump(d))), `"comment--`)
}

// Comment threads anchor to text with BlockNote's `comment` mark (`comment--<hash>` attributes,
// written only by editors with comments). The server reads such documents like BlockNote (the
// marks never reach the JSON) and keeps them through a repair.
func TestCommentMarksAreInvisibleToTheProjectionAndSurviveRepair(t *testing.T) {
	golden := fixture(t, "marks/comment_marks")
	d := docFrom(t, unbase64(t, get(golden, "y_update")), 99)
	before := commentKeyCount(d)
	if before < 4 {
		t.Fatalf("%d comment keys: %s", before, Marshal(dump(d)))
	}
	if got := DocToBlocks(d); !Equal(roundTrip(got), get(golden, "expected")) {
		t.Errorf("projection: %s", Marshal(got))
	}
	if repair(d, nil) {
		t.Error("repair changed a clean document")
	}
	if after := commentKeyCount(d); after != before {
		t.Errorf("%d comment keys after the repair, %d before", after, before)
	}
	blocks, _ := getArray(golden, "blocks")
	goDoc := docFrom(t, BlocksToUpdate(cloneBlocks(blocks), 2), 99)
	if got := DocToBlocks(goDoc); !Equal(roundTrip(got), get(golden, "expected")) {
		t.Errorf("Go-built projection: %s", Marshal(got))
	}
	if n := commentKeyCount(goDoc); n != 0 {
		t.Errorf("%d comment keys in the Go-built document", n)
	}
}

// reconcileFixtureNames is fixtureNames plus the comment marks golden.
func reconcileFixtureNames(t *testing.T) []string {
	return append(fixtureNames(t), "marks/comment_marks")
}

// reconcile reconciles d to blocks; the updates it produced.
func reconcile(d *ygo.Doc, blocks []any) [][]byte {
	var updates [][]byte
	stop := d.OnUpdate(func(update []byte, _ any) { updates = append(updates, update) })
	defer stop()
	txn := d.WriteTxn()
	ReconcileBlocks(txn, ygo.XmlFragmentIn(txn, Fragment), blocks)
	txn.Commit()
	return updates
}

// canonicalBlocks is blocks as a document built from them reads back.
func canonicalBlocks(t *testing.T, blocks []any) []any {
	return DocToBlocks(docFrom(t, BlocksToUpdate(cloneBlocks(blocks), 0), 0))
}

type commentRun struct {
	text string
	keys []string
}

// comments lists every run of text with comment marks, in document order.
func comments(d *ygo.Doc) []commentRun {
	var out []commentRun
	for _, text := range dumpTexts(dump(d)) {
		runs, _ := getArray(text, "text")
		for _, r := range runs {
			insert, _ := getStr(r, "insert")
			var keys []string
			attrs, _ := getObject(r, "attrs")
			for key := range attrs {
				if strings.HasPrefix(key, "comment--") {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			if len(keys) > 0 && insert != "<embed>" {
				out = append(out, commentRun{insert, keys})
			}
		}
	}
	return out
}

func dumpTexts(value any) []any {
	var out []any
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			out = append(out, dumpTexts(item)...)
		}
	case map[string]any:
		if _, ok := v["text"]; ok {
			return []any{v}
		}
		out = dumpTexts(v["children"])
	}
	return out
}

func TestReconcilingToTheSameBlocksChangesNothing(t *testing.T) {
	for _, name := range reconcileFixtureNames(t) {
		d := fixtureDoc(t, name)
		blocks := DocToBlocks(d)
		if updates := reconcile(d, cloneBlocks(blocks)); len(updates) != 0 {
			t.Errorf("%s: %d updates", name, len(updates))
		}
		if !Equal(DocToBlocks(d), blocks) {
			t.Errorf("%s: the blocks changed", name)
		}
	}
}

// editTexts changes the first text of every block, recursively.
func editTexts(t *testing.T, blocks []any) {
	for _, block := range blocks {
		if content, ok := getArray(block, "content"); ok && len(content) > 0 && get(content[0], "type") == "text" {
			text, _ := getStr(content[0], "text")
			half := len(text) / 2
			if half < len(text) && !utf8.RuneStart(text[half]) {
				t.Fatalf("the Rust test would panic splitting %q", text)
			}
			content[0].(map[string]any)["text"] = text[:half] + "~" + text[half:]
		}
		if kids, ok := getArray(block, "children"); ok {
			editTexts(t, kids)
		}
	}
}

func TestReconcilingReachesTheTargetFromAnyDocument(t *testing.T) {
	names := reconcileFixtureNames(t)
	first, _ := getArray(fixture(t, names[0]), "expected")
	for _, name := range names {
		base := DocToBlocks(fixtureDoc(t, name))
		edited := cloneBlocks(base)
		editTexts(t, edited)
		if props, ok := getObject(edited[0], "props"); ok {
			props["textColor"] = "red"
		}
		var fewer []any
		for i := 0; i < len(base); i += 2 {
			fewer = append(fewer, Clone(base[i]))
		}
		fewer = append(fewer, mustValue(t, `{"id": "new-1", "type": "paragraph", "content": "new"}`))
		reversed := cloneBlocks(base)
		reverse(reversed)
		retyped := cloneBlocks(base)
		retyped[0].(map[string]any)["type"] = "heading"
		for index, target := range [][]any{edited, fewer, reversed, retyped, {}, cloneBlocks(first)} {
			d := fixtureDoc(t, name)
			reconcile(d, cloneBlocks(target))
			got := DocToBlocks(d)
			if len(target) == 0 {
				if len(got) != 1 {
					t.Errorf("%s #%d: %d blocks", name, index, len(got))
				}
			} else if want := canonicalBlocks(t, target); !Equal(got, want) {
				t.Errorf("%s #%d\n got:  %s\n want: %s", name, index, Marshal(got), Marshal(want))
			}
		}
	}
}

func TestEditsKeepCommentMarksOnUntouchedTextAndNewTextGetsNone(t *testing.T) {
	d := fixtureDoc(t, "marks/comment_marks")
	before := comments(d)
	if len(before) < 3 {
		t.Fatalf("%v", before)
	}
	blocks := DocToBlocks(d)
	firstRun := get(blocks[0], "content").([]any)[0].(map[string]any)
	if firstRun["text"] != "Commented text with a second overlapping thread" {
		t.Fatalf("%v", firstRun["text"])
	}
	firstRun["text"] = "Commented text with a second overlapping thread, edited"
	get(blocks[1], "content").([]any)[1].(map[string]any)["text"] = " and a new tail"
	if updates := reconcile(d, cloneBlocks(blocks)); len(updates) != 1 {
		t.Errorf("%d updates", len(updates))
	}
	if got, want := DocToBlocks(d), canonicalBlocks(t, blocks); !Equal(got, want) {
		t.Errorf("\n got:  %s\n want: %s", Marshal(got), Marshal(want))
	}
	// Every commented run is still there and commented the same; ", edited" has no comment.
	if after := comments(d); !Equal(roundTrip(commentsJSON(after)), roundTrip(commentsJSON(before))) {
		t.Errorf("comments\n after:  %v\n before: %v", after, before)
	}
}

func commentsJSON(runs []commentRun) []any {
	out := []any{}
	for _, r := range runs {
		keys := []any{}
		for _, key := range r.keys {
			keys = append(keys, key)
		}
		out = append(out, []any{r.text, keys})
	}
	return out
}

func TestConcurrentEditsInOtherBlocksSurviveAReconcile(t *testing.T) {
	expected, _ := getArray(fixture(t, "editor_exercise"), "expected")
	server := docFrom(t, BlocksToUpdate(cloneBlocks(expected), 1), 1)
	client := docFrom(t, ygo.EncodeStateAsUpdate(server), 2)
	// The client colors the last block; the server has not seen it yet.
	before := ygo.EncodeStateVector(client)
	txn := client.WriteTxn()
	group := ygo.XmlFragmentIn(txn, Fragment).Get(0).(*ygo.XmlElement)
	container := group.Get(group.Length() - 1).(*ygo.XmlElement)
	container.Get(0).(*ygo.XmlElement).SetAttribute(txn, "textColor", "green")
	txn.Commit()
	clientUpdate, err := ygo.EncodeDiff(client, before)
	if err != nil {
		t.Fatal(err)
	}
	// The server's write edits another block.
	blocks := DocToBlocks(server)
	index := -1
	for i, block := range blocks {
		if get(block, "id") == "ex-h1" {
			index = i
		}
	}
	if index < 0 {
		t.Fatal("no ex-h1 block")
	}
	blocks[index].(map[string]any)["content"] = mustValue(t, `[{"type": "text", "text": "Exercise, edited", "styles": {}}]`)
	serverUpdates := reconcile(server, blocks)
	if err := ygo.ApplyUpdate(server, clientUpdate); err != nil {
		t.Fatal(err)
	}
	for _, update := range serverUpdates {
		if err := ygo.ApplyUpdate(client, update); err != nil {
			t.Fatal(err)
		}
	}
	merged := DocToBlocks(server)
	if !Equal(DocToBlocks(client), merged) {
		t.Error("the client and the server differ")
	}
	last := merged[len(merged)-1]
	if text := get(get(merged[index], "content").([]any)[0], "text"); text != "Exercise, edited" {
		t.Errorf("text %v", text)
	}
	if get(get(last, "props"), "textColor") != "green" || get(last, "id") != "ex-last" {
		t.Errorf("last block %s", Marshal(last))
	}
}
