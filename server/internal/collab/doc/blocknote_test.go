package doc

import (
	"encoding/json"
	"strconv"
	"testing"

	ygo "github.com/Deln0r/ygo"
)

func TestSchemaTableLoadsAndVersionsAreStable(t *testing.T) {
	if _, ok := Schema().Blocks["paragraph"]; !ok {
		t.Fatal("no paragraph")
	}
	if _, ok := Schema().Blocks["callout"]; !ok {
		t.Fatal("no callout")
	}
	// The value that Orbit 0.5.1 computed for the same schema file.
	if got := ConverterVersion(); got != 9170975219573642285 {
		t.Fatalf("converter version %d", got)
	}
}

func TestEmptyDocumentsBecomeOneParagraphAndUnknownTypesAreDropped(t *testing.T) {
	update := BlocksToUpdate([]any{map[string]any{"type": "video", "id": "v"}}, 7)
	d := NewDoc(0)
	if err := ygo.ApplyUpdate(d, update); err != nil {
		t.Fatal(err)
	}
	blocks := DocToBlocks(d)
	if len(blocks) != 1 || get(blocks[0], "type") != "paragraph" || !Equal(get(blocks[0], "content"), []any{}) {
		t.Fatalf("blocks %s", Marshal(blocks))
	}
}

func TestRowspansShiftAbsoluteColumns(t *testing.T) {
	rows := []any{
		map[string]any{"cells": []any{
			map[string]any{"type": "tableCell", "props": map[string]any{"rowspan": Int(2)}, "content": []any{}},
			"b", "c",
		}},
		map[string]any{"cells": []any{"e", "f"}},
	}
	columns, ok := absoluteColumns(rows)
	if !ok || len(columns) != 2 || len(columns[0]) != 3 || columns[0][2] != 2 || columns[1][0] != 1 || columns[1][1] != 2 {
		t.Fatalf("columns %v %v", columns, ok)
	}
}

// deepDoc is a document whose first block nests levels blocks deep, its innermost one a code
// block whose text sits levels elements deep.
func deepDoc(levels int) *ygo.Doc {
	d := NewDoc(0)
	txn := d.WriteTxn()
	group := pushElement(txn, ygo.XmlFragmentIn(txn, Fragment), "blockGroup")
	for level := range levels {
		container := pushElement(txn, group, "blockContainer")
		container.SetAttributeAny(txn, "id", strconv.Itoa(level))
		if level+1 == levels {
			node := pushElement(txn, container, "codeBlock")
			for range levels {
				node = pushElement(txn, node, "span")
			}
			_ = node.InsertXmlText(txn, 0).Insert(txn, 0, "deep")
		} else {
			paragraph := pushElement(txn, container, "paragraph")
			_ = paragraph.InsertXmlText(txn, 0).Insert(txn, 0, strconv.Itoa(level))
			group = pushElement(txn, container, "blockGroup")
		}
	}
	txn.Commit()
	return d
}

func tooDeep(d *ygo.Doc) bool {
	fragment := ygo.NewXmlFragment(d, Fragment)
	txn := d.ReadTxn()
	defer txn.Close()
	return TooDeep(fragment)
}

func TestDeeplyNestedDocumentsAreReadWithoutRecursing(t *testing.T) {
	const levels = 100_000
	d := deepDoc(levels)
	if !tooDeep(d) {
		t.Fatal("not too deep")
	}
	blocks := DocToBlocks(d)
	block := blocks[0]
	for range MaxBlockDepth - 1 {
		block = get(block, "children").([]any)[0]
	}
	// The blocks below the limit are kept, in order, as flat children of the last one.
	flat := get(block, "children").([]any)
	if len(flat) != levels-MaxBlockDepth {
		t.Fatalf("%d flat children", len(flat))
	}
	if get(flat[0], "id") != strconv.Itoa(MaxBlockDepth) ||
		get(get(flat[0], "content").([]any)[0], "text") != strconv.Itoa(MaxBlockDepth) {
		t.Fatalf("first flat child %s", Marshal(flat[0]))
	}
	for _, child := range flat {
		if !Equal(get(child, "children"), []any{}) {
			t.Fatal("a flat child has children")
		}
	}
	last := flat[len(flat)-1]
	if get(last, "type") != "codeBlock" || get(get(last, "content").([]any)[0], "text") != "deep" {
		t.Fatalf("last %s", Marshal(last))
	}
	// The capped blocks fit the JSON recursion limit of 128 that the old server's reader had.
	if depth := jsonDepth(blocks); depth > 128 {
		t.Fatalf("JSON nests %d levels", depth)
	}
	txn := d.WriteTxn()
	defer txn.Commit()
	if RepairDocument(txn, ygo.XmlFragmentIn(txn, Fragment)) {
		t.Fatal("repair changed a valid deep document")
	}
}

func jsonDepth(value any) int {
	deepest := 0
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			deepest = max(deepest, jsonDepth(item))
		}
	case map[string]any:
		for _, item := range v {
			deepest = max(deepest, jsonDepth(item))
		}
	default:
		return 0
	}
	return deepest + 1
}

func TestDocumentsPastTheElementDepthLimitAreTooDeep(t *testing.T) {
	// 1 + 2 * 39 + 2 + 40 = 121 elements deep, then 1 + 2 * 99 + 2 + 100 = 301.
	if tooDeep(deepDoc(40)) {
		t.Fatal("40 levels are too deep")
	}
	if !tooDeep(deepDoc(100)) {
		t.Fatal("100 levels are not too deep")
	}
}

// nestedAnyUpdate is a v1 update with one Any value nested levels arrays deep in a root named x.
func nestedAnyUpdate(levels int) []byte {
	update := []byte{1, 1, 7, 0, 8, 1, 1, 'x', 1}
	for range levels {
		update = append(update, 117, 1)
	}
	return append(update, 126, 0)
}

// chainUpdate is a v1 update of levels elements, each inside the previous one.
func chainUpdate(levels int) []byte {
	d := NewDoc(7)
	txn := d.WriteTxn()
	node := pushElement(txn, ygo.XmlFragmentIn(txn, Fragment), "a")
	for range levels - 1 {
		node = pushElement(txn, node, "a")
	}
	txn.Commit()
	return ygo.EncodeStateAsUpdate(d)
}

func TestUpdatesNestingPastTheLimitAreFoundBeforeTheDocumentReadsThem(t *testing.T) {
	var blocks []any
	if err := json.Unmarshal([]byte(`[
		{"type": "paragraph", "content": [
			{"type": "text", "text": "héllo 🙂", "styles": {"bold": true}},
			{"type": "link", "href": "https://example.com", "content": "x"},
			{"type": "mention", "props": {"userId": "u", "name": "n"}}
		], "children": [{"type": "bulletListItem", "content": "child"}]},
		{"type": "table", "content": {"type": "tableContent", "columnWidths": [100, null],
			"rows": [{"cells": [[{"type": "text", "text": "a", "styles": {}}], []]}]}},
		{"type": "codeBlock", "props": {"language": "rust"}, "content": "fn main() {}"}
	]`), &blocks); err != nil {
		t.Fatal(err)
	}
	blocks = roundTrip(blocks).([]any)
	check := func(label string, update []byte, want bool) {
		t.Helper()
		got, err := UpdateTooDeep(update)
		if err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", label, got, err, want)
		}
	}
	check("blocks", BlocksToUpdate(blocks, 7), false)
	check("chain at the limit", chainUpdate(MaxXMLDepth), false)
	check("chain past the limit", chainUpdate(MaxXMLDepth+2), true)
	// The crafted bytes are what a Yjs library reads.
	if err := ygo.ApplyUpdate(NewDoc(0), nestedAnyUpdate(3)); err != nil {
		t.Fatalf("crafted update: %v", err)
	}
	check("shallow any", nestedAnyUpdate(3), false)
	check("deep any", nestedAnyUpdate(100_000), true)
	if _, err := UpdateTooDeep([]byte{1, 1, 7, 0, 8, 1, 1}); err == nil {
		t.Error("a truncated update is not an error")
	}
}

func TestFloatsAreWrittenLikeSerdeJSON(t *testing.T) {
	for _, c := range []struct {
		in   float64
		want string
	}{
		{1, "1.0"}, {0.5, "0.5"}, {80.5, "80.5"}, {-2.25, "-2.25"}, {1e21, "1e+21"},
		{1.5e-7, "1.5e-7"}, {0.0001, "0.0001"}, {123456789012345680, "1.2345678901234568e+17"},
		{1e16, "1e+16"}, {1e15, "1000000000000000.0"},
	} {
		if got := string(Float(c.in)); got != c.want {
			t.Errorf("Float(%v) = %s, want %s", c.in, got, c.want)
		}
	}
}
