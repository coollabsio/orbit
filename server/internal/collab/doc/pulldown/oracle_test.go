package pulldown

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The tests compare Parse with pulldown-cmark 0.13.6 through a canonical string per event, the
// format of the oracle program (`pdump`): `[[event, start, end], ...]` per document.
//
//   - TestGolden checks testdata/golden.jsonl, recorded from the oracle.
//   - TestOracle runs the oracle binary named by PULLDOWN_ORACLE on the inputs of
//     testdata/golden.jsonl and, when PULLDOWN_CORPUS names a JSONL file of
//     {"md": ..., "obsidian": ...} lines, on those too. With PULLDOWN_UPDATE=1 it rewrites
//     testdata/golden.jsonl from the oracle.

const goldenPath = "testdata/golden.jsonl"

type doc struct {
	MD       string `json:"md"`
	Obsidian bool   `json:"obsidian"`
}

type goldenCase struct {
	MD       string          `json:"md"`
	Obsidian bool            `json:"obsidian"`
	Events   json.RawMessage `json:"events"`
}

func options(obsidian bool) Options {
	o := EnableTables | EnableStrikethrough | EnableTasklists
	if obsidian {
		o |= EnableWikilinks | EnableYAMLStyleMetadataBlocks
	}
	return o
}

// dump returns the canonical events of md, or the panic message.
func dump(d doc) (out []canonicalEvent, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	events, ranges := Parse(d.MD, options(d.Obsidian))
	for i, e := range events {
		out = append(out, canonicalEvent{formatEvent(e), ranges[i].Start, ranges[i].End})
	}
	return out, nil
}

type canonicalEvent struct {
	event      string
	start, end int
}

func parseCanonical(raw []byte) ([]canonicalEvent, error) {
	var rows [][3]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make([]canonicalEvent, len(rows))
	for i, r := range rows {
		out[i] = canonicalEvent{r[0].(string), int(r[1].(float64)), int(r[2].(float64))}
	}
	return out, nil
}

// diff describes the first difference between want and got, or returns "".
func diff(want, got []canonicalEvent) string {
	for i := 0; i < max(len(want), len(got)); i++ {
		var w, g canonicalEvent
		if i < len(want) {
			w = want[i]
		}
		if i < len(got) {
			g = got[i]
		}
		if w != g {
			var b strings.Builder
			fmt.Fprintf(&b, "event %d: want %s %d..%d, got %s %d..%d", i, w.event, w.start, w.end, g.event, g.start, g.end)
			for j := i + 1; j < min(i+16, max(len(want), len(got))); j++ {
				b.WriteString("\n    ")
				if j < len(want) {
					fmt.Fprintf(&b, "want %s %d..%d", want[j].event, want[j].start, want[j].end)
				}
				if j < len(got) {
					fmt.Fprintf(&b, " | got %s %d..%d", got[j].event, got[j].start, got[j].end)
				}
			}
			return b.String()
		}
	}
	return ""
}

func readGolden(t *testing.T) []goldenCase {
	t.Helper()
	data, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	var cases []goldenCase
	for line := range bytes.Lines(data) {
		var c goldenCase
		if err := json.Unmarshal(line, &c); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, c)
	}
	return cases
}

func TestGolden(t *testing.T) {
	for i, c := range readGolden(t) {
		want, err := parseCanonical(c.Events)
		if err != nil {
			t.Fatal(err)
		}
		got, err := dump(doc{c.MD, c.Obsidian})
		if err != nil {
			t.Errorf("case %d %q: %v", i, c.MD, err)
			continue
		}
		if d := diff(want, got); d != "" {
			t.Errorf("case %d %q (obsidian %v): %s", i, c.MD, c.Obsidian, d)
		}
	}
}

func runOracle(t *testing.T, oracle string, docs []doc) [][]byte {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(oracle)
	cmd.Stdin = &in
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	var lines [][]byte
	for line := range bytes.Lines(out.Bytes()) {
		lines = append(lines, bytes.TrimSuffix(line, []byte("\n")))
	}
	if len(lines) != len(docs) {
		t.Fatalf("oracle printed %d lines for %d documents", len(lines), len(docs))
	}
	return lines
}

func TestOracle(t *testing.T) {
	oracle := os.Getenv("PULLDOWN_ORACLE")
	if oracle == "" {
		t.Skip("set PULLDOWN_ORACLE to the pdump binary")
	}
	var docs []doc
	for _, c := range readGolden(t) {
		docs = append(docs, doc{c.MD, c.Obsidian})
	}
	nGolden := len(docs)
	if corpus := os.Getenv("PULLDOWN_CORPUS"); corpus != "" {
		f, err := os.Open(corpus)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		for sc.Scan() {
			var d doc
			if err := json.Unmarshal(sc.Bytes(), &d); err != nil {
				t.Fatal(err)
			}
			docs = append(docs, d)
		}
		f.Close()
	}
	outputs := runOracle(t, oracle, docs)

	failures := map[bool]int{}
	total := map[bool]int{}
	for i, d := range docs {
		total[d.Obsidian]++
		want, err := parseCanonical(outputs[i])
		if err != nil {
			t.Fatal(err)
		}
		got, err := dump(d)
		msg := ""
		if err != nil {
			msg = err.Error()
		} else {
			msg = diff(want, got)
		}
		if msg != "" {
			failures[d.Obsidian]++
			if failures[false]+failures[true] <= 20 {
				t.Errorf("doc %d %q (obsidian %v): %s", i, d.MD, d.Obsidian, msg)
			}
		}
	}
	for _, mode := range []bool{false, true} {
		t.Logf("obsidian=%v: %d/%d documents match", mode, total[mode]-failures[mode], total[mode])
	}

	if os.Getenv("PULLDOWN_UPDATE") == "1" {
		var b strings.Builder
		for i := range nGolden {
			line, err := json.Marshal(goldenCase{docs[i].MD, docs[i].Obsidian, outputs[i]})
			if err != nil {
				t.Fatal(err)
			}
			b.Write(line)
			b.WriteByte('\n')
		}
		if err := os.WriteFile(goldenPath, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// formatEvent formats an event as the oracle does.
func formatEvent(e Event) string {
	switch e.Kind {
	case EventStart:
		return "Start(" + formatTag(e.Tag) + ")"
	case EventEnd:
		return "End(" + formatTagEnd(e.Tag) + ")"
	case EventText:
		return "Text(" + quote(e.Text) + ")"
	case EventCode:
		return "Code(" + quote(e.Text) + ")"
	case EventHTML:
		return "Html(" + quote(e.Text) + ")"
	case EventInlineHTML:
		return "InlineHtml(" + quote(e.Text) + ")"
	case EventSoftBreak:
		return "SoftBreak"
	case EventHardBreak:
		return "HardBreak"
	case EventRule:
		return "Rule"
	case EventTaskListMarker:
		return fmt.Sprintf("TaskListMarker(%v)", e.Checked)
	}
	return fmt.Sprintf("Other(%d)", e.Kind)
}

var tagNames = map[TagKind]string{
	TagParagraph: "Paragraph", TagHTMLBlock: "HtmlBlock", TagItem: "Item", TagTableHead: "TableHead",
	TagTableRow: "TableRow", TagTableCell: "TableCell", TagEmphasis: "Emphasis", TagStrong: "Strong",
	TagStrikethrough: "Strikethrough", TagLink: "Link", TagImage: "Image", TagTable: "Table",
	TagCodeBlock: "CodeBlock",
}

var linkTypeNames = map[LinkType]string{
	LinkInline: "Inline", LinkReference: "Reference", LinkReferenceUnknown: "ReferenceUnknown",
	LinkCollapsed: "Collapsed", LinkCollapsedUnknown: "CollapsedUnknown", LinkShortcut: "Shortcut",
	LinkShortcutUnknown: "ShortcutUnknown", LinkAutolink: "Autolink", LinkEmail: "Email",
}

func formatTag(t Tag) string {
	switch t.Kind {
	case TagHeading:
		return fmt.Sprintf("Heading(%d)", t.Level)
	case TagBlockQuote:
		return "BlockQuote(None)"
	case TagCodeBlock:
		if t.Fenced {
			return "CodeBlock(Fenced " + quote(t.Info) + ")"
		}
		return "CodeBlock(Indented)"
	case TagList:
		if t.Ordered {
			return fmt.Sprintf("List(Some(%d))", t.Start)
		}
		return "List(None)"
	case TagTable:
		var b strings.Builder
		for _, a := range t.Alignments {
			b.WriteByte("NLCR"[a])
		}
		return "Table(" + b.String() + ")"
	case TagLink, TagImage:
		lt := linkTypeNames[t.LinkType]
		if t.LinkType == LinkWikiLink {
			lt = fmt.Sprintf("WikiLink(%v)", t.HasPothole)
		}
		return fmt.Sprintf("%s(%s %s %s %s)", tagNames[t.Kind], lt, quote(t.DestURL), quote(t.Title), quote(t.ID))
	case TagMetadataBlock:
		return "MetadataBlock(Yaml)"
	}
	return tagNames[t.Kind]
}

func formatTagEnd(t Tag) string {
	switch t.Kind {
	case TagHeading:
		return fmt.Sprintf("Heading(%d)", t.Level)
	case TagBlockQuote:
		return "BlockQuote(None)"
	case TagList:
		return fmt.Sprintf("List(%v)", t.Ordered)
	case TagMetadataBlock:
		return "MetadataBlock(Yaml)"
	}
	return tagNames[t.Kind]
}

// quote quotes s as the oracle does.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
