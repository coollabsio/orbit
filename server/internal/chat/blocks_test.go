package chat

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// blocksCase is one call of the blocks API, in the form of the oracle's input (see TestBlocksMatchRustOracle).
//
//	parse     ParseBlocks(input), then the stored JSON of the blocks
//	stored    the stored JSON (input, text) read and written again
//	check     CheckMessageBlocks of the stored blocks in input
//	fallback  FallbackText(stored blocks in input, max)
//	find      FindButton(stored blocks in input, block_id, action_id), encoded
//	mrkdwn    MrkdwnToMarkdown(input, format)
type blocksCase struct {
	Name     string `json:"name,omitempty"`
	Op       string `json:"op"`
	Input    any    `json:"input"`
	Format   bool   `json:"format"`
	Max      int    `json:"max"`
	BlockID  string `json:"block_id,omitempty"`
	ActionID string `json:"action_id,omitempty"`
}

// blocksResult is {"ok": text} or {"err": text}.
type blocksResult struct {
	Ok  *string `json:"ok,omitempty"`
	Err *string `json:"err,omitempty"`
}

func (r blocksResult) String() string {
	if r.Ok != nil {
		return "ok " + *r.Ok
	}
	if r.Err != nil {
		return "err " + *r.Err
	}
	return "nothing"
}

func okResult(text string) blocksResult  { return blocksResult{Ok: &text} }
func errResult(text string) blocksResult { return blocksResult{Err: &text} }
func storedBlocks(t testing.TB, c blocksCase) []MessageBlock {
	var blocks []MessageBlock
	if err := json.Unmarshal([]byte(c.Input.(string)), &blocks); err != nil {
		t.Fatalf("%s: stored blocks do not read: %v", c.Name, err)
	}
	return blocks
}

func runBlocksCase(t testing.TB, c blocksCase) blocksResult {
	switch c.Op {
	case "parse":
		blocks, err := ParseBlocks(c.Input)
		if err != nil {
			return errResult(err.Error())
		}
		return okResult(blocksToJSON(blocks))
	case "stored":
		var blocks []MessageBlock
		if err := json.Unmarshal([]byte(c.Input.(string)), &blocks); err != nil {
			return errResult(err.Error())
		}
		return okResult(blocksToJSON(blocks))
	case "check":
		if err := CheckMessageBlocks(storedBlocks(t, c)); err != nil {
			return errResult(err.Error())
		}
		return okResult("")
	case "fallback":
		return okResult(FallbackText(storedBlocks(t, c), c.Max))
	case "find":
		button := FindButton(storedBlocks(t, c), c.BlockID, c.ActionID)
		if button == nil {
			return errResult("none")
		}
		data, err := jsonx.Marshal(button)
		if err != nil {
			t.Fatal(err)
		}
		// jsonx escapes U+2028 and U+2029 (an accepted difference of response bodies); the Orbit 0.5.1 server does not.
		raw := strings.NewReplacer(`\u202`+"8", string(rune(0x2028)), `\u202`+"9", string(rune(0x2029)))
		return okResult(raw.Replace(string(data)))
	case "mrkdwn":
		return okResult(MrkdwnToMarkdown(c.Input.(string), c.Format))
	}
	t.Fatalf("unknown op %q", c.Op)
	return blocksResult{}
}

// sameResult compares a Go result with the golden one. A stored form that does not read is an error on both sides; the
// texts differ (the old decoder named a line and column) and both map them to one "corrupt" error anyway.
func sameResult(c blocksCase, got, want blocksResult) bool {
	if c.Op == "stored" && got.Err != nil && want.Err != nil {
		return true
	}
	return got.String() == want.String()
}

func decodeBlocksCase(t testing.TB, line string) blocksCase {
	var c blocksCase
	if err := jsonx.Decode([]byte(line), &c); err != nil {
		t.Fatalf("case %s: %v", line, err)
	}
	c.Input = repeatText(c.Input)
	return c
}

var repeatPattern = regexp.MustCompile(`×(\d+)×(.)`)

// repeatText writes out every `×N×c` in the strings of value as the character c N times.
func repeatText(value any) any {
	switch value := value.(type) {
	case string:
		return repeatPattern.ReplaceAllStringFunc(value, func(match string) string {
			parts := repeatPattern.FindStringSubmatch(match)
			count, _ := strconv.Atoi(parts[1])
			return strings.Repeat(parts[2], count)
		})
	case []any:
		out := make([]any, len(value))
		for index, item := range value {
			out[index] = repeatText(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(value))
		for key, item := range value {
			out[key] = repeatText(item)
		}
		return out
	}
	return value
}

// TestBlocksMatchRust runs blocksGolden: each line is a call and the output of the Orbit 0.5.1 server for it
// (tag v0.5.1).
func TestBlocksMatchRust(t *testing.T) {
	for _, line := range blocksGolden {
		var golden struct {
			Case json.RawMessage `json:"case"`
			Want blocksResult    `json:"want"`
		}
		if err := json.Unmarshal([]byte(line), &golden); err != nil {
			t.Fatalf("golden line %s: %v", line, err)
		}
		c := decodeBlocksCase(t, string(golden.Case))
		if got := runBlocksCase(t, c); !sameResult(c, got, golden.Want) {
			t.Errorf("%s\n%s", c.Name, firstDifference(got.String(), golden.Want.String()))
		}
	}
}

// clip is at most 300 bytes of text, from about at.
func clip(text string, at int) string {
	start := max(0, at-150)
	end := min(len(text), start+300)
	return text[start:end]
}

// firstDifference shows got and want around the first byte where they differ.
func firstDifference(got, want string) string {
	at := 0
	for at < len(got) && at < len(want) && got[at] == want[at] {
		at++
	}
	return fmt.Sprintf(" got (byte %d of %d): %s\nwant (of %d): %s", at, len(got), clip(got, at), len(want), clip(want, at))
}

// TestBlocksStoredFormRoundTrips checks that every block a payload can post reads back from its stored JSON and
// encodes to the same bytes, through encoding/json as other code of the package uses it.
func TestBlocksStoredFormRoundTrips(t *testing.T) {
	for _, line := range blocksGolden {
		var golden struct {
			Case json.RawMessage `json:"case"`
			Want blocksResult    `json:"want"`
		}
		if err := json.Unmarshal([]byte(line), &golden); err != nil {
			t.Fatal(err)
		}
		c := decodeBlocksCase(t, string(golden.Case))
		if c.Op != "parse" || golden.Want.Ok == nil {
			continue
		}
		var blocks []MessageBlock
		if err := json.Unmarshal([]byte(*golden.Want.Ok), &blocks); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if got := blocksToJSON(blocks); got != *golden.Want.Ok {
			t.Errorf("%s\n got: %s\nwant: %s", c.Name, got, *golden.Want.Ok)
		}
	}
}

// TestBlocksMatchRustOracle compares Go with the Orbit 0.5.1 code on many generated calls. It runs when
// ORBIT_BLOCKS_ORACLE names the oracle: a program built from the blocks code of tag v0.5.1 that reads one blocksCase
// per line on stdin and writes one blocksResult per line. ORBIT_BLOCKS_CASES sets the number of calls.
func TestBlocksMatchRustOracle(t *testing.T) {
	oracle := os.Getenv("ORBIT_BLOCKS_ORACLE")
	if oracle == "" {
		t.Skip("ORBIT_BLOCKS_ORACLE is not set")
	}
	count := 20000
	if text := os.Getenv("ORBIT_BLOCKS_CASES"); text != "" {
		fmt.Sscan(text, &count)
	}
	generator := blocksGenerator{rand.New(rand.NewPCG(7, uint64(count)))}
	var cases []blocksCase
	for range count {
		cases = append(cases, generator.call(t))
	}
	var input strings.Builder
	for _, c := range cases {
		line, err := jsonx.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		input.Write(line)
		input.WriteByte('\n')
	}
	command := exec.Command(oracle)
	command.Stdin = strings.NewReader(input.String())
	output, err := command.Output()
	if err != nil {
		t.Fatalf("oracle: %v", err)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	scanner.Buffer(nil, 64<<20)
	failures := 0
	outcomes := map[string]int{}
	defer func() {
		t.Logf("%d calls, %d kinds of outcome", len(cases), len(outcomes))
		for outcome, count := range outcomes {
			t.Logf("%6d  %s", count, outcome)
		}
	}()
	for index := 0; scanner.Scan(); index++ {
		var want blocksResult
		if err := json.Unmarshal(scanner.Bytes(), &want); err != nil {
			t.Fatal(err)
		}
		c := cases[index]
		outcome := c.Op + " ok"
		if want.Err != nil {
			outcome = c.Op + " " + clip(strings.Map(func(r rune) rune {
				if r >= '0' && r <= '9' {
					return '#'
				}
				return r
			}, *want.Err), 0)[:min(90, len(*want.Err))]
		}
		outcomes[outcome]++
		if got := runBlocksCase(t, c); !sameResult(c, got, want) {
			line, _ := jsonx.Marshal(c)
			t.Errorf("case %s\n%s", clip(string(line), 0), firstDifference(got.String(), want.String()))
			if failures++; failures == 20 {
				t.FailNow()
			}
		}
	}
}

// blocksGenerator makes calls near the edges: valid blocks with some values replaced by values of other types,
// tricky URLs and texts, and the sequence forms the old decoder also read.
type blocksGenerator struct{ random *rand.Rand }

var generatedURLs = []string{
	"https://example.com/x.png", "http://example.com", "https:example.com", "https://", "https://exa mple.com",
	"https://[::1]/", "https://[::1", "https://[1:2:3:4:5:6:7:8]", "https://[::ffff:1.2.3.4]", "https://[1::2::3]",
	"https://1.2.3.256/", "https://0x7f.1/", "https://xn--/", "https://ünïcode.com/", "https://a@b.com",
	"https://@/x", "https://@x.com", "https://:80/", "https://a:99999/", "https://a:8a/", "https://a:/",
	"mailto:a@b.c", "mailto://x y", "mailto://user@", "mailto://:@", "mailto://h:1\\", "mailto://h:1/x",
	"mailto://[::1]", "mailto://[::1", "mailto://:5", "mailto://a^b", "mailto:", "MAILTO:x", "ftp://x",
	"javascript:alert(1)", "//x.com", "HTTPS://X.COM", " https://x.com ", "https://x.com\t/", "https://%41.com",
	"https://a%20b.com", "https://1.2.3.4.5", "https://999999999999", "https://0300.0250.0.1", "https://a..b",
	"https://exa\u00admple.com", "https://-a-.com", "https://xn--abc-.com", "https://a.b/" + strings.Repeat("p", 2040),
	"https://a.b/" + strings.Repeat("é", 2030), "https:\\\\x.com\\y", "http://x.com:65535", "http://x.com:65536",
	"https://x.com#frag", "https://x.com?q=<>", "https://例え.jp", "https://xn--r8jz45g.jp", "https://a\u200db.com",
	"https://1.2.3", "https://4294967295", "https://4294967296", "https://0x", "https://09.1", "https://a.0x1g",
	"h ttps://x.com", "1https://x.com", "https//x.com", "https://user:pass@x.com", "https://x.com:80@y.com",
}

var generatedTexts = []string{
	"", " ", "\n", "\u00a0\u3000", "x", "Hello", "Hello *bold* and ~strike~ _it_", "<https://a.b/(x)|a link> &amp; `code`",
	"<@U024BE7LH> <!here> <!channel> <#C1|general>", "0190a6e0-0000-7000-8000-000000000000", "é😀\u2028\u2029",
	"\u0301x\u200b", "a\"b\\c\td\re\u0001", strings.Repeat("a", 75), strings.Repeat("a", 76), strings.Repeat("é", 150),
	strings.Repeat("é", 151), strings.Repeat("x", 255), strings.Repeat("x", 256), strings.Repeat("y", 2000),
	strings.Repeat("y", 2001), strings.Repeat("z", 3001), strings.Repeat("w", 4001), "  padded  ", "<x>", "&lt;b&gt;",
	"*a* `*b*` ```*c*```", "\uE000 0\uE001", "#rrggbb", "#aabbcc", "#AABBCC", "#abc", "red", "#aabbcé", "b0", "a1",
}

var generatedNumbers = []string{"0", "1", "-1", "8", "9", "255", "256", "300", "-0", "1.5", "1.0", "1e16", "1e15",
	"0.00001", "1e-7", "18446744073709551615", "18446744073709551616", "-9223372036854775808", "9223372036854775808",
	"123456789012345678901234567890", "2.5e-300"}

func (g blocksGenerator) pick(n int) int        { return g.random.IntN(n) }
func (g blocksGenerator) chance(p float64) bool { return g.random.Float64() < p }

func (g blocksGenerator) text() string { return generatedTexts[g.pick(len(generatedTexts))] }
func (g blocksGenerator) url() string  { return generatedURLs[g.pick(len(generatedURLs))] }

// junk is a value of any JSON type.
func (g blocksGenerator) junk() any {
	switch g.pick(8) {
	case 0:
		return nil
	case 1:
		return g.chance(0.5)
	case 2:
		return json.Number(generatedNumbers[g.pick(len(generatedNumbers))])
	case 3:
		return g.text()
	case 4:
		return []any{}
	case 5:
		return map[string]any{}
	case 6:
		return []any{g.text()}
	default:
		return map[string]any{"type": g.text()}
	}
}

// maybe replaces a good value with junk now and then.
func (g blocksGenerator) maybe(good any) any {
	if g.chance(0.04) {
		return g.junk()
	}
	return good
}

// object builds a map from key-value pairs; a key is now and then left out, and an unknown key added.
func (g blocksGenerator) object(pairs ...any) any {
	out := map[string]any{}
	for index := 0; index < len(pairs); index += 2 {
		if g.chance(0.05) {
			continue
		}
		out[pairs[index].(string)] = g.maybe(pairs[index+1])
	}
	if g.chance(0.1) {
		out[[]string{"emoji", "zz", "aa", "verbatim"}[g.pick(4)]] = g.junk()
	}
	return g.maybe(out)
}

func (g blocksGenerator) list(n int, item func() any) any {
	out := []any{}
	for range g.pick(n + 1) {
		out = append(out, item())
	}
	return g.maybe(out)
}

func (g blocksGenerator) blockText(kinds ...string) any {
	kind := kinds[g.pick(len(kinds))]
	if g.chance(0.03) {
		return []any{kind, g.text()}
	}
	if g.chance(0.02) {
		return g.object("type", map[string]any{kind: nil}, "text", g.text())
	}
	return g.object("type", kind, "text", g.text())
}

func (g blocksGenerator) button() any {
	pairs := []any{"type", "button", "text", g.blockText("plain_text", "plain_text", "mrkdwn")}
	if g.chance(0.5) {
		pairs = append(pairs, "url", g.url())
	}
	if g.chance(0.5) {
		pairs = append(pairs, "action_id", []string{"", " ", "act", strings.Repeat("x", 256)}[g.pick(4)])
	}
	if g.chance(0.4) {
		pairs = append(pairs, "value", g.text())
	}
	if g.chance(0.4) {
		pairs = append(pairs, "style", []any{"primary", "danger", "default", 5, nil}[g.pick(5)])
	}
	return g.object(pairs...)
}

func (g blocksGenerator) inline() any {
	style := func() any {
		if g.chance(0.1) {
			return []any{true, false}
		}
		return g.object("bold", g.chance(0.5), "italic", g.chance(0.3), "code", false, "underline", true)
	}
	switch g.pick(9) {
	case 0:
		return g.object("type", "text", "text", g.text(), "style", style())
	case 1:
		return g.object("type", "link", "url", g.url(), "text", g.text(), "style", style())
	case 2:
		return g.object("type", "emoji", "name", g.text())
	case 3:
		return g.object("type", "user", "user_id", g.text())
	case 4:
		return g.object("type", "channel", "channel_id", g.text())
	case 5:
		return g.object("type", "broadcast", "range", []any{"here", "channel", "everyone", "all"}[g.pick(4)])
	case 6:
		return g.object("type", "date", "timestamp", json.Number("1"), "fallback", g.text())
	case 7:
		return g.object("type", "usergroup", "usergroup_id", "S1")
	default:
		return []any{"text", g.text()}
	}
}

func (g blocksGenerator) richElement() any {
	runs := func() any { return g.list(4, g.inline) }
	switch g.pick(6) {
	case 0:
		return g.object("type", "rich_text_list", "style", []any{"bullet", "ordered", "x"}[g.pick(3)],
			"indent", json.Number(generatedNumbers[g.pick(6)]),
			"elements", g.list(3, func() any { return g.object("type", "rich_text_section", "elements", runs()) }))
	case 1:
		return g.object("type", "rich_text_quote", "elements", runs())
	case 2:
		return g.object("type", "rich_text_preformatted", "elements", runs())
	case 3:
		return []any{[]any{"rich_text_section", json.Number("0")}[g.pick(2)], runs()}
	default:
		return g.object("type", "rich_text_section", "elements", runs())
	}
}

func (g blocksGenerator) block() any {
	switch g.pick(11) {
	case 0:
		return g.object("type", "header", "text", g.blockText("plain_text", "plain_text", "mrkdwn"), "block_id", "h")
	case 1:
		pairs := []any{"type", "section"}
		if g.chance(0.7) {
			pairs = append(pairs, "text", g.blockText("plain_text", "mrkdwn"))
		}
		if g.chance(0.5) {
			pairs = append(pairs, "fields", g.list(11, func() any { return g.blockText("plain_text", "mrkdwn") }))
		}
		if g.chance(0.4) {
			accessory := g.button()
			if g.chance(0.3) {
				accessory = g.object("type", "image", "image_url", g.url(), "alt_text", "x")
			}
			pairs = append(pairs, "accessory", accessory)
		}
		if g.chance(0.4) {
			pairs = append(pairs, "block_id", []string{"", " ", "blk", strings.Repeat("x", 256)}[g.pick(4)])
		}
		return g.object(pairs...)
	case 2:
		return g.object("type", "actions", "elements", g.list(4, func() any {
			if g.chance(0.2) {
				return g.object("type", "static_select", "placeholder", "x")
			}
			return g.button()
		}), "block_id", []string{"", "act"}[g.pick(2)])
	case 3:
		return g.object("type", "context", "elements", g.list(11, func() any {
			switch g.pick(4) {
			case 0:
				return g.object("type", "image", "image_url", g.url(), "alt_text", g.text())
			case 1:
				return g.object("type", "button", "text", "x")
			default:
				return g.object("type", []string{"plain_text", "mrkdwn"}[g.pick(2)], "text", g.text(), "emoji", true)
			}
		}))
	case 4:
		pairs := []any{"type", "image", "image_url", g.url(), "alt_text", g.text()}
		if g.chance(0.5) {
			pairs = append(pairs, "title", g.blockText("plain_text", "mrkdwn"))
		}
		return g.object(pairs...)
	case 5:
		return g.object("type", "divider", "block_id", g.junk())
	case 6:
		return g.object("type", "markdown", "text", g.text())
	case 7:
		return g.object("type", "rich_text", "elements", g.list(4, g.richElement))
	case 8:
		return g.object("type", []any{"input", "video", "attachment", nil, json.Number("1")}[g.pick(5)])
	case 9:
		return g.junk()
	default:
		return g.object("type", "rich_text", "elements", g.list(2, g.richElement))
	}
}

func (g blocksGenerator) attachment() any {
	out := map[string]any{"type": "attachment"}
	text := func(key string, value string) {
		if g.chance(0.5) {
			out[key] = value
		}
	}
	text("color", []string{"#aabbcc", "#AABBCC", "#abc", "red", "#aabbcé", "aabbcc#"}[g.pick(6)])
	for _, key := range []string{"pretext", "author_name", "title", "text", "footer", "fallback"} {
		text(key, g.text())
	}
	for _, key := range []string{"author_link", "title_link", "author_icon", "image_url", "thumb_url", "footer_icon"} {
		text(key, g.url())
	}
	if g.chance(0.5) {
		fields := []any{}
		for range g.pick(23) {
			fields = append(fields, map[string]any{"title": g.text(), "value": g.text(), "short": g.chance(0.5)})
		}
		out["fields"] = fields
	}
	if g.chance(0.3) {
		out["ts"] = json.Number([]string{"0", "-5", "1700000000"}[g.pick(3)])
	}
	return out
}

// stored is the stored JSON of generated blocks that parse, with attachments among them.
func (g blocksGenerator) stored(t testing.TB) string {
	var blocks []MessageBlock
	for len(blocks) == 0 || g.chance(0.5) {
		if g.chance(0.3) {
			var block MessageBlock
			data, _ := jsonx.Marshal(g.attachment())
			if err := json.Unmarshal(data, &block); err != nil {
				t.Fatal(err)
			}
			blocks = append(blocks, block)
			continue
		}
		parsed, err := ParseBlocks([]any{g.block()})
		if err == nil {
			blocks = append(blocks, parsed...)
		}
	}
	if g.chance(0.05) {
		for len(blocks) <= maxMessageBlocks {
			blocks = append(blocks, blocks...)
		}
	}
	return blocksToJSON(blocks)
}

func (g blocksGenerator) call(t testing.TB) blocksCase {
	switch g.pick(11) {
	case 0:
		return blocksCase{Op: "check", Input: g.stored(t)}
	case 10:
		return blocksCase{Op: "stored", Input: g.stored(t)}
	case 1:
		return blocksCase{Op: "fallback", Input: g.stored(t), Max: []int{0, 1, 5, 40, 4000}[g.pick(5)]}
	case 2:
		return blocksCase{Op: "find", Input: g.stored(t), BlockID: []string{"b0", "b1", "blk", "act"}[g.pick(4)],
			ActionID: []string{"a0", "a1", "act"}[g.pick(3)]}
	case 3:
		var parts []string
		fragments := []string{"*", "~", "_", "`", "```", "<", ">", "|", "&lt;", "&gt;", "&amp;", "@", "#", "!",
			"here", "channel", "everyone", "subteam^S1", "https://a.b/(x) y", "mailto:", "a@b.c", "\n", " ", "a",
			"é", "\uE000", "\uE001", "0", "+", "0190a6e0-0000-7000-8000-000000000000", "**", "~~", "\\", "-", "[x](y)"}
		for range g.pick(14) {
			parts = append(parts, fragments[g.pick(len(fragments))])
		}
		return blocksCase{Op: "mrkdwn", Input: strings.Join(parts, ""), Format: g.chance(0.7)}
	case 4:
		if g.chance(0.2) {
			return blocksCase{Op: "parse", Input: g.junk()}
		}
		blocks := []any{}
		for range []int{51, 50}[g.pick(2)] {
			blocks = append(blocks, map[string]any{"type": "divider"})
		}
		return blocksCase{Op: "parse", Input: blocks}
	default:
		blocks := []any{}
		for range 1 + g.pick(3) {
			blocks = append(blocks, g.block())
		}
		return blocksCase{Op: "parse", Input: blocks}
	}
}

// blocksGolden is hand-picked calls with the output of the Orbit 0.5.1 code for them, written by the oracle. In a case,
// `×N×c` stands for the character c N times (repeatText).
var blocksGolden = []string{
	`{"case":{"name":"header: stored form, extra keys dropped","op":"parse","input":[{"type":"header","text":{"type":"plain_text","text":"Deploy <done> & ok","emoji":true},"block_id":"h"}]},"want":{"ok":"[{\"type\":\"header\",\"text\":{\"type\":\"plain_text\",\"text\":\"Deploy <done> & ok\"}}]"}}`,
	"{\"case\":{\"name\":\"section: mrkdwn becomes Markdown, ids named by position\",\"op\":\"parse\",\"input\":[{\"type\":\"divider\"},{\"type\":\"section\",\"text\":{\"type\":\"mrkdwn\",\"text\":\"*Build* ~failed~ on <https://ci.example.com/run(1)|run 1> &amp; `*code*`\"},\"fields\":[{\"type\":\"mrkdwn\",\"text\":\"*Branch*\\nmain\"},{\"type\":\"plain_text\",\"text\":\"*kept*\"}],\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Open\"},\"url\":\"https://ci.example.com\",\"style\":\"primary\",\"value\":\"v\"}}]},\"want\":{\"ok\":\"[{\\\"type\\\":\\\"divider\\\"},{\\\"type\\\":\\\"section\\\",\\\"text\\\":{\\\"type\\\":\\\"mrkdwn\\\",\\\"text\\\":\\\"**Build** ~~failed~~ on [run 1](https://ci.example.com/run%281%29) & `*code*`\\\"},\\\"fields\\\":[{\\\"type\\\":\\\"mrkdwn\\\",\\\"text\\\":\\\"**Branch**\\\\nmain\\\"},{\\\"type\\\":\\\"plain_text\\\",\\\"text\\\":\\\"*kept*\\\"}],\\\"accessory\\\":{\\\"type\\\":\\\"button\\\",\\\"text\\\":{\\\"type\\\":\\\"plain_text\\\",\\\"text\\\":\\\"Open\\\"},\\\"action_id\\\":\\\"a0\\\",\\\"url\\\":\\\"https://ci.example.com\\\",\\\"value\\\":\\\"v\\\",\\\"style\\\":\\\"primary\\\"},\\\"block_id\\\":\\\"b1\\\"}]\"}}",
	`{"case":{"name":"section: blank ids are replaced, given ids kept","op":"parse","input":[{"type":"section","text":{"type":"plain_text","text":"x"},"block_id":"  ","accessory":{"type":"button","text":{"type":"plain_text","text":"Go"},"action_id":""}},{"type":"section","text":{"type":"plain_text","text":"y"},"block_id":"mine","accessory":{"type":"button","text":{"type":"plain_text","text":"Go"},"action_id":"act"}}]},"want":{"ok":"[{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"x\"},\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Go\"},\"action_id\":\"a0\"},\"block_id\":\"b0\"},{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"y\"},\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Go\"},\"action_id\":\"act\"},\"block_id\":\"mine\"}]"}}`,
	`{"case":{"name":"section: an accessory that is not a button is dropped","op":"parse","input":[{"type":"section","text":{"type":"plain_text","text":"x"},"accessory":{"type":"image","image_url":"https://x.com/a.png","alt_text":"a"}},{"type":"section","text":{"type":"plain_text","text":"y"},"accessory":null}]},"want":{"ok":"[{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"x\"},\"block_id\":\"b0\"},{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"y\"},\"block_id\":\"b1\"}]"}}`,
	`{"case":{"name":"actions: only buttons, only primary and danger styles","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"A"},"style":"default"},{"type":"static_select"},{"type":"button","text":{"type":"plain_text","text":"B"},"style":"danger","action_id":"b"},{"type":"button","text":{"type":"plain_text","text":"C"},"style":5}]}]},"want":{"ok":"[{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"A\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"B\"},\"action_id\":\"b\",\"style\":\"danger\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"C\"},\"action_id\":\"a2\"}],\"block_id\":\"b0\"}]"}}`,
	`{"case":{"name":"actions: a block without buttons is left out and keeps the index","op":"parse","input":[{"type":"actions","elements":[{"type":"datepicker"}]},{"type":"actions","elements":"x"},{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"}}]}]},"want":{"ok":"[{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Go\"},\"action_id\":\"a0\"}],\"block_id\":\"b2\"}]"}}`,
	`{"case":{"name":"context: mrkdwn converted, other element types left out","op":"parse","input":[{"type":"context","elements":[{"type":"mrkdwn","text":"*a* <@U024BE7LH|bob> <@0190a6e0-0000-7000-8000-000000000000> <!here>"},{"type":"image","image_url":"https://x.com/i.png","alt_text":"i"},{"type":"button","text":"x"},{"type":"plain_text","text":"*plain*"}]}]},"want":{"ok":"[{\"type\":\"context\",\"elements\":[{\"type\":\"mrkdwn\",\"text\":\"**a** @bob <@0190a6e0-0000-7000-8000-000000000000> <!here>\"},{\"type\":\"image\",\"image_url\":\"https://x.com/i.png\",\"alt_text\":\"i\"},{\"type\":\"plain_text\",\"text\":\"*plain*\"}]}]"}}`,
	`{"case":{"name":"image: title, https:host without slashes is https","op":"parse","input":[{"type":"image","image_url":"https:example.com/a.png","alt_text":"alt","title":{"type":"mrkdwn","text":"*t*"}}]},"want":{"ok":"[{\"type\":\"image\",\"image_url\":\"https:example.com/a.png\",\"alt_text\":\"alt\",\"title\":{\"type\":\"mrkdwn\",\"text\":\"*t*\"}}]"}}`,
	"{\"case\":{\"name\":\"divider and markdown; unknown types left out\",\"op\":\"parse\",\"input\":[{\"type\":\"divider\",\"block_id\":5},{\"type\":\"input\"},{\"type\":\"video\"},{\"type\":\"attachment\",\"text\":\"x\"},{\"text\":\"no type\"},\"junk\",{\"type\":\"markdown\",\"text\":\"**md** <x> \u2028 &\"}]},\"want\":{\"ok\":\"[{\\\"type\\\":\\\"divider\\\"},{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"**md** <x> \u2028 &\\\"}]\"}}",
	`{"case":{"name":"rich_text: runs, styles, date fallback, unknown runs left out","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"Hi ","style":{"bold":true,"italic":false,"underline":true}},{"type":"text","text":" ","style":{}},{"type":"link","url":"mailto:a@b.c"},{"type":"link","url":"https://x.com","text":"x","style":{"code":true}},{"type":"emoji","name":"tada"},{"type":"user","user_id":"u1"},{"type":"channel","channel_id":"c1"},{"type":"broadcast","range":"everyone"},{"type":"date","timestamp":1,"fallback":"Jan 1"},{"type":"date","timestamp":1},{"type":"usergroup","usergroup_id":"S1"}]},{"type":"rich_text_list","style":"ordered","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"one"}]},{"type":"rich_text_section","elements":[{"type":"date","fallback":"two"}]}]},{"type":"rich_text_quote","elements":[{"type":"text","text":"q","style":[true,false,true]}]},{"type":"rich_text_preformatted","elements":[{"type":"text","text":"\n"}]}]}]},"want":{"ok":"[{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"Hi \",\"style\":{\"bold\":true}},{\"type\":\"text\",\"text\":\" \"},{\"type\":\"link\",\"url\":\"mailto:a@b.c\"},{\"type\":\"link\",\"url\":\"https://x.com\",\"text\":\"x\",\"style\":{\"code\":true}},{\"type\":\"emoji\",\"name\":\"tada\"},{\"type\":\"user\",\"user_id\":\"u1\"},{\"type\":\"channel\",\"channel_id\":\"c1\"},{\"type\":\"broadcast\",\"range\":\"everyone\"},{\"type\":\"text\",\"text\":\"Jan 1\"}]},{\"type\":\"rich_text_list\",\"style\":\"ordered\",\"indent\":0,\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"one\"}]},{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"two\"}]}]},{\"type\":\"rich_text_quote\",\"elements\":[{\"type\":\"text\",\"text\":\"q\",\"style\":{\"bold\":true,\"strike\":true}}]},{\"type\":\"rich_text_preformatted\",\"elements\":[{\"type\":\"text\",\"text\":\"\\n\"}]}]}]"}}`,
	`{"case":{"name":"serde: a sequence reads as a struct and a tagged enum","op":"parse","input":[{"type":"header","text":["plain_text","seq"]},{"type":"rich_text","elements":[["rich_text_section",[{"type":"text","text":"a"}]],{"type":0,"elements":[]}]}]},"want":{"ok":"[{\"type\":\"header\",\"text\":{\"type\":\"plain_text\",\"text\":\"seq\"}},{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"a\"}]},{\"type\":\"rich_text_section\",\"elements\":[]}]}]"}}`,
	`{"case":{"name":"serde: a unit variant as a map of one key","op":"parse","input":[{"type":"header","text":{"type":{"plain_text":null},"text":"x"}}]},"want":{"ok":"[{\"type\":\"header\",\"text\":{\"type\":\"plain_text\",\"text\":\"x\"}}]"}}`,
	`{"case":{"name":"blocks must be an array","op":"parse","input":{"type":"header"}},"want":{"err":"blocks: must be an array"}}`,
	`{"case":{"name":"at most 50 blocks","op":"parse","input":[{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"}]},"want":{"err":"blocks: a message can have at most 50 blocks"}}`,
	`{"case":{"name":"50 blocks are allowed","op":"parse","input":[{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"},{"type":"divider"}]},"want":{"ok":"[{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"}]"}}`,
	`{"case":{"name":"header must be plain_text","op":"parse","input":[{"type":"header","text":{"type":"mrkdwn","text":"x"}}]},"want":{"err":"blocks[0].text: must be plain_text"}}`,
	"{\"case\":{\"name\":\"header must not be blank\",\"op\":\"parse\",\"input\":[{\"type\":\"header\",\"text\":{\"type\":\"plain_text\",\"text\":\" \u00a0\u3000\\n\"}}]},\"want\":{\"err\":\"blocks[0].text: must not be empty\"}}",
	`{"case":{"name":"header counts characters","op":"parse","input":[{"type":"header","text":{"type":"plain_text","text":"×150×é"}},{"type":"header","text":{"type":"plain_text","text":"×151×é"}}]},"want":{"err":"blocks[1].text: must be at most 150 characters"}}`,
	`{"case":{"name":"section needs text or fields","op":"parse","input":[{"type":"section","fields":[]}]},"want":{"err":"blocks[0]: needs text or fields"}}`,
	`{"case":{"name":"section can have 10 fields","op":"parse","input":[{"type":"section","fields":[{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"},{"type":"plain_text","text":"f"}]}]},"want":{"err":"blocks[0].fields: can have at most 10 fields"}}`,
	`{"case":{"name":"section field must not be empty","op":"parse","input":[{"type":"section","fields":[{"type":"plain_text","text":"f"},{"type":"mrkdwn","text":""}]}]},"want":{"err":"blocks[0].fields[1]: must not be empty"}}`,
	`{"case":{"name":"section text at most 3000","op":"parse","input":[{"type":"section","text":{"type":"plain_text","text":"×3001×s"}}]},"want":{"err":"blocks[0].text: must be at most 3000 characters"}}`,
	`{"case":{"name":"section block_id at most 255, checked first","op":"parse","input":[{"type":"section","block_id":"×256×b"}]},"want":{"err":"blocks[0].block_id: must be at most 255 characters"}}`,
	`{"case":{"name":"accessory text must be plain_text","op":"parse","input":[{"type":"section","text":{"type":"plain_text","text":"x"},"accessory":{"type":"button","text":{"type":"mrkdwn","text":"x"}}}]},"want":{"err":"blocks[0].accessory.text: must be plain_text"}}`,
	`{"case":{"name":"button text at most 75","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"×76×t"}}]}]},"want":{"err":"blocks[0].elements[0].text: must be at most 75 characters"}}`,
	`{"case":{"name":"button url must be http(s)","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"},"url":"ftp://x.com"}]}]},"want":{"err":"blocks[0].elements[0].url: must be an http(s) URL"}}`,
	`{"case":{"name":"button url may be http","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"},"url":"http://x.com:8080/a"}]}]},"want":{"ok":"[{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Go\"},\"action_id\":\"a0\",\"url\":\"http://x.com:8080/a\"}],\"block_id\":\"b0\"}]"}}`,
	`{"case":{"name":"button value at most 2000","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"},"value":"×2001×v"}]}]},"want":{"err":"blocks[0].elements[0].value: must be at most 2000 characters"}}`,
	`{"case":{"name":"button action_id at most 255","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"},"action_id":"×256×a"}]}]},"want":{"err":"blocks[0].elements[0].action_id: must be at most 255 characters"}}`,
	`{"case":{"name":"actions has at most 25 buttons","op":"parse","input":[{"type":"actions","elements":[{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}},{"type":"button","text":{"type":"plain_text","text":"Go"}}]}]},"want":{"err":"blocks[0].elements: must have 1 to 25 elements"}}`,
	`{"case":{"name":"context needs an element after filtering","op":"parse","input":[{"type":"context","elements":[{"type":"button"}]}]},"want":{"err":"blocks[0].elements: must have 1 to 10 elements"}}`,
	`{"case":{"name":"context has at most 10 elements","op":"parse","input":[{"type":"context","elements":[{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"},{"type":"plain_text","text":"c"}]}]},"want":{"err":"blocks[0].elements: must have 1 to 10 elements"}}`,
	`{"case":{"name":"context image must be https","op":"parse","input":[{"type":"context","elements":[{"type":"image","image_url":"http://x.com/i.png","alt_text":"i"}]}]},"want":{"err":"blocks[0].elements[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"context image needs alt text","op":"parse","input":[{"type":"context","elements":[{"type":"image","image_url":"https://x.com/i.png","alt_text":" "}]}]},"want":{"err":"blocks[0].elements[0].alt_text: must not be empty"}}`,
	`{"case":{"name":"image url must be https with a host","op":"parse","input":[{"type":"image","image_url":"https://","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"image url: forbidden host character","op":"parse","input":[{"type":"image","image_url":"https://exa mple.com/","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"image url: IPv4 out of range","op":"parse","input":[{"type":"image","image_url":"https://1.2.3.256/","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"image url: IPv6 and IDN hosts","op":"parse","input":[{"type":"image","image_url":"https://[::ffff:1.2.3.4]/a","alt_text":"a"},{"type":"image","image_url":"https://ünïcode.example/a","alt_text":"a"},{"type":"image","image_url":"HTTPS://0x7f.1:443/a","alt_text":"a"}]},"want":{"ok":"[{\"type\":\"image\",\"image_url\":\"https://[::ffff:1.2.3.4]/a\",\"alt_text\":\"a\"},{\"type\":\"image\",\"image_url\":\"https://ünïcode.example/a\",\"alt_text\":\"a\"},{\"type\":\"image\",\"image_url\":\"HTTPS://0x7f.1:443/a\",\"alt_text\":\"a\"}]"}}`,
	`{"case":{"name":"image url: bad port","op":"parse","input":[{"type":"image","image_url":"https://x.com:65536/","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"image url: port with a letter","op":"parse","input":[{"type":"image","image_url":"https://x.com:8a/","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"rich_text mailto with an empty host and no credentials","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"mailto://:@/x"}]}]}]},"want":{"ok":"[{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"link\",\"url\":\"mailto://:@/x\"}]}]}]"}}`,
	`{"case":{"name":"rich_text mailto with credentials needs a host","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"mailto://user@/x"}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].url: must be an http(s) or mailto URL"}}`,
	`{"case":{"name":"image url at most 2048 characters","op":"parse","input":[{"type":"image","image_url":"https://x.com/×2035×p","alt_text":"a"}]},"want":{"err":"blocks[0].image_url: must be an https URL"}}`,
	`{"case":{"name":"image title at most 150","op":"parse","input":[{"type":"image","image_url":"https://x.com/a","alt_text":"a","title":{"type":"plain_text","text":"×151×t"}}]},"want":{"err":"blocks[0].title: must be at most 150 characters"}}`,
	`{"case":{"name":"markdown at most 4000","op":"parse","input":[{"type":"markdown","text":"×4001×m"}]},"want":{"err":"blocks[0].text: must be at most 4000 characters"}}`,
	`{"case":{"name":"rich_text needs 1 to 50 elements","op":"parse","input":[{"type":"rich_text","elements":[]}]},"want":{"err":"blocks[0].elements: must have 1 to 50 elements"}}`,
	`{"case":{"name":"rich_text list indent 0 to 8","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_list","style":"bullet","indent":9,"elements":[{"type":"rich_text_section","elements":[]}]}]}]},"want":{"err":"blocks[0].elements[0].indent: must be 0 to 8"}}`,
	`{"case":{"name":"rich_text list needs items","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_list","style":"bullet","elements":[]}]}]},"want":{"err":"blocks[0].elements[0].elements: must have 1 to 50 items"}}`,
	`{"case":{"name":"rich_text section has at most 100 runs","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"},{"type":"text","text":"r"}]}]}]},"want":{"err":"blocks[0].elements[0].elements: can have at most 100 elements"}}`,
	`{"case":{"name":"rich_text run must not be empty","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_quote","elements":[{"type":"text","text":""}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].text: must be 1 to 4000 characters"}}`,
	`{"case":{"name":"rich_text link must be http(s) or mailto","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"javascript:alert(1)"}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].url: must be an http(s) or mailto URL"}}`,
	`{"case":{"name":"rich_text mailto link with an authority and a space fails","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"mailto://a b"}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].url: must be an http(s) or mailto URL"}}`,
	`{"case":{"name":"rich_text link text must not be blank","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"link","url":"https://x.com","text":" "}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].text: must not be empty"}}`,
	`{"case":{"name":"rich_text list item user id must not be empty","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_list","style":"bullet","elements":[{"type":"rich_text_section","elements":[{"type":"user","user_id":""}]}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].elements[0].user_id: must not be empty"}}`,
	`{"case":{"name":"rich_text emoji name at most 64","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"emoji","name":"×65×e"}]}]}]},"want":{"err":"blocks[0].elements[0].elements[0].name: must be at most 64 characters"}}`,
	"{\"case\":{\"name\":\"serde: missing field\",\"op\":\"parse\",\"input\":[{\"type\":\"header\"}]},\"want\":{\"err\":\"blocks[0]: missing field `text`\"}}",
	"{\"case\":{\"name\":\"serde: a string where a text object goes\",\"op\":\"parse\",\"input\":[{\"type\":\"header\",\"text\":\"Hello \\\"there\\\"\\ń\u00a0\"}]},\"want\":{\"err\":\"blocks[0]: invalid type: string \\\"Hello \\\\\\\"there\\\\\\\"\\\\n\\\\u{301}\\\\u{a0}\\\", expected struct BlockText\"}}",
	"{\"case\":{\"name\":\"serde: Debug escaping of a string\",\"op\":\"parse\",\"input\":[{\"type\":\"header\",\"text\":\"a\\\"b\\\\c'\\n\\t\\r\\u0000\\u0001\\u001b\u007f\u0080\u00a0é\u00ad\u200b\u200d́\u2028\u3000\ud7ff\ue000\ufeff\uffff😀\U000e0020 \u0378 ः া ﾞ \u1f1e6\"}]},\"want\":{\"err\":\"blocks[0]: invalid type: string \\\"a\\\\\\\"b\\\\\\\\c'\\\\n\\\\t\\\\r\\\\0\\\\u{1}\\\\u{1b}\\\\u{7f}\\\\u{80}\\\\u{a0}é\\\\u{ad}\\\\u{200b}\\\\u{200d}\\\\u{301}\\\\u{2028}\\\\u{3000}\\\\u{d7ff}\\\\u{e000}\\\\u{feff}\\\\u{ffff}😀\\\\u{e0020} \\\\u{378} ः \\\\u{9be} ﾞ \\\\u{1f1e}6\\\", expected struct BlockText\"}}",
	"{\"case\":{\"name\":\"serde: unknown variant of a text kind\",\"op\":\"parse\",\"input\":[{\"type\":\"header\",\"text\":{\"type\":\"bold\",\"text\":\"x\"}}]},\"want\":{\"err\":\"blocks[0]: unknown variant `bold`, expected `plain_text` or `mrkdwn`\"}}",
	"{\"case\":{\"name\":\"serde: the first bad key in sorted order wins\",\"op\":\"parse\",\"input\":[{\"type\":\"section\",\"zz\":1,\"text\":{\"type\":\"mrkdwn\",\"text\":7},\"block_id\":4}]},\"want\":{\"err\":\"blocks[0]: invalid type: integer `4`, expected a string\"}}",
	`{"case":{"name":"serde: null for a string","op":"parse","input":[{"type":"markdown","text":null}]},"want":{"err":"blocks[0]: invalid type: null, expected a string"}}`,
	"{\"case\":{\"name\":\"serde: floats as serde_json writes them\",\"op\":\"parse\",\"input\":[{\"type\":\"markdown\",\"text\":1e+16}]},\"want\":{\"err\":\"blocks[0]: invalid type: floating point `1e+16`, expected a string\"}}",
	"{\"case\":{\"name\":\"serde: small float\",\"op\":\"parse\",\"input\":[{\"type\":\"markdown\",\"text\":1.5e-07}]},\"want\":{\"err\":\"blocks[0]: invalid type: floating point `1.5e-7`, expected a string\"}}",
	"{\"case\":{\"name\":\"serde: integer beyond u64 is a float\",\"op\":\"parse\",\"input\":[{\"type\":\"markdown\",\"text\":123456789012345678901234567890}]},\"want\":{\"err\":\"blocks[0]: invalid type: floating point `1.2345678901234568e+29`, expected a string\"}}",
	`{"case":{"name":"serde: invalid length of a sequence struct","op":"parse","input":[{"type":"header","text":["plain_text"]}]},"want":{"err":"blocks[0]: invalid length 1, expected struct BlockText with 2 elements"}}`,
	`{"case":{"name":"serde: too long a sequence struct","op":"parse","input":[{"type":"header","text":["plain_text","a","b"]}]},"want":{"err":"blocks[0]: invalid length 3, expected 2 elements in sequence"}}`,
	"{\"case\":{\"name\":\"serde: variant index out of range\",\"op\":\"parse\",\"input\":[{\"type\":\"rich_text\",\"elements\":[{\"type\":9,\"elements\":[]}]}]},\"want\":{\"err\":\"blocks[0]: invalid value: integer `9`, expected variant index 0 <= i < 4\"}}",
	"{\"case\":{\"name\":\"serde: a tag that is not a name\",\"op\":\"parse\",\"input\":[{\"type\":\"rich_text\",\"elements\":[{\"type\":true}]}]},\"want\":{\"err\":\"blocks[0]: invalid type: boolean `true`, expected variant identifier\"}}",
	`{"case":{"name":"serde: a string where a tagged enum goes","op":"parse","input":[{"type":"rich_text","elements":["x"]}]},"want":{"err":"blocks[0]: invalid type: string \"x\", expected internally tagged enum RichElement"}}`,
	"{\"case\":{\"name\":\"serde: missing tag\",\"op\":\"parse\",\"input\":[{\"type\":\"rich_text\",\"elements\":[{\"elements\":[]}]}]},\"want\":{\"err\":\"blocks[0]: missing field `type`\"}}",
	"{\"case\":{\"name\":\"serde: u8 out of range\",\"op\":\"parse\",\"input\":[{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_list\",\"style\":\"bullet\",\"indent\":300,\"elements\":[]}]}]},\"want\":{\"err\":\"blocks[0]: invalid value: integer `300`, expected u8\"}}",
	`{"case":{"name":"serde: map with two keys for a unit enum","op":"parse","input":[{"type":"header","text":{"type":{"plain_text":null,"x":1},"text":"x"}}]},"want":{"err":"blocks[0]: invalid value: map, expected map with a single key"}}`,
	"{\"case\":{\"name\":\"serde: broadcast range\",\"op\":\"parse\",\"input\":[{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"broadcast\",\"range\":\"all\"}]}]}]},\"want\":{\"err\":\"blocks[0]: unknown variant `all`, expected one of `here`, `channel`, `everyone`\"}}",
	`{"case":{"name":"serde: null style","op":"parse","input":[{"type":"rich_text","elements":[{"type":"rich_text_section","elements":[{"type":"text","text":"a","style":null}]}]}]},"want":{"err":"blocks[0]: invalid type: null, expected struct TextStyle"}}`,
	`{"case":{"name":"stored: attachment reads and writes back","op":"stored","input":"[{\"type\":\"attachment\",\"color\":\"#aabbcc\",\"pretext\":\"p\",\"author_name\":\"a\",\"title\":\"t\",\"title_link\":\"https://x.com\",\"text\":\"x\",\"fields\":[{\"title\":\"f\",\"value\":\"v\",\"short\":false},{\"short\":true}],\"image_url\":\"https://x.com/i.png\",\"footer\":\"f\",\"ts\":1700000000,\"fallback\":\"fb\"},{\"type\":\"divider\"}]"},"want":{"ok":"[{\"type\":\"attachment\",\"color\":\"#aabbcc\",\"pretext\":\"p\",\"author_name\":\"a\",\"title\":\"t\",\"title_link\":\"https://x.com\",\"text\":\"x\",\"fields\":[{\"title\":\"f\",\"value\":\"v\",\"short\":false},{\"short\":true}],\"image_url\":\"https://x.com/i.png\",\"footer\":\"f\",\"ts\":1700000000,\"fallback\":\"fb\"},{\"type\":\"divider\"}]"}}`,
	"{\"case\":{\"name\":\"stored: unknown type does not read\",\"op\":\"stored\",\"input\":\"[{\\\"type\\\":\\\"video\\\"}]\"},\"want\":{\"err\":\"unknown variant `video`, expected one of `header`, `section`, `actions`, `context`, `image`, `divider`, `markdown`, `rich_text`, `attachment` at line 1 column 16\"}}",
	`{"case":{"name":"check: at most 100 blocks and attachments","op":"check","input":"[{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"},{\"type\":\"divider\"}]"},"want":{"err":"blocks: a message can have at most 100 blocks and attachments"}}`,
	`{"case":{"name":"check: attachment color","op":"check","input":"[{\"type\":\"divider\"},{\"type\":\"attachment\",\"color\":\"#abc\"}]"},"want":{"err":"attachments[1].color: must be #rrggbb"}}`,
	`{"case":{"name":"check: attachment color counts bytes","op":"check","input":"[{\"type\":\"attachment\",\"color\":\"#aabbé\"}]"},"want":{"err":"attachments[0].color: must be #rrggbb"}}`,
	`{"case":{"name":"check: attachment author_link","op":"check","input":"[{\"type\":\"attachment\",\"author_link\":\"ftp://x\"}]"},"want":{"err":"attachments[0].author_link: must be an http(s) URL"}}`,
	`{"case":{"name":"check: attachment thumb_url","op":"check","input":"[{\"type\":\"attachment\",\"thumb_url\":\"http://x.com/t.png\"}]"},"want":{"err":"attachments[0].thumb_url: must be an https URL"}}`,
	`{"case":{"name":"check: attachment fields","op":"check","input":"[{\"type\":\"attachment\",\"fields\":[{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false},{\"short\":false}]}]"},"want":{"err":"attachments[0].fields: can have at most 20 fields"}}`,
	`{"case":{"name":"check: one byte over 48 KiB of stored JSON","op":"check","input":"[{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×762×m\"}]"},"want":{"err":"blocks: must be at most 48 KiB"}}`,
	`{"case":{"name":"check: exactly 48 KiB","op":"check","input":"[{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×4000×m\"},{\"type\":\"markdown\",\"text\":\"×761×m\"}]"},"want":{"ok":""}}`,
	"{\"case\":{\"name\":\"check: U+2028 counts 3 bytes, exactly 48 KiB\",\"op\":\"check\",\"input\":\"[{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"×4000×\u2028\\\"},{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"×4000×\u2028\\\"},{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"×4000×\u2028\\\"},{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"×4000×\u2028\\\"},{\\\"type\\\":\\\"markdown\\\",\\\"text\\\":\\\"×1001×m\\\"}]\"},\"want\":{\"ok\":\"\"}}",
	`{"case":{"name":"fallback: each block's text","op":"fallback","max":4000,"input":"[{\"type\":\"header\",\"text\":{\"type\":\"plain_text\",\"text\":\"H\"}},{\"type\":\"section\",\"text\":{\"type\":\"mrkdwn\",\"text\":\"S\"},\"fields\":[{\"type\":\"plain_text\",\"text\":\"F1\"},{\"type\":\"plain_text\",\"text\":\"F2\"}]},{\"type\":\"context\",\"elements\":[{\"type\":\"image\",\"image_url\":\"https://x.com/i\",\"alt_text\":\"no\"},{\"type\":\"mrkdwn\",\"text\":\"C\"}]},{\"type\":\"image\",\"image_url\":\"https://x.com/i\",\"alt_text\":\"alt\"},{\"type\":\"image\",\"image_url\":\"https://x.com/i\",\"alt_text\":\"alt\",\"title\":{\"type\":\"plain_text\",\"text\":\"title\"}},{\"type\":\"divider\"},{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"One\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}],\"block_id\":\"b1\"},{\"type\":\"markdown\",\"text\":\"M\"},{\"type\":\"attachment\",\"pretext\":\"pre\",\"title\":\"t\"},{\"type\":\"attachment\",\"text\":\"text only\"},{\"type\":\"attachment\"},{\"type\":\"rich_text\",\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"a\"},{\"type\":\"link\",\"url\":\"https://x.com\"},{\"type\":\"emoji\",\"name\":\"e\"},{\"type\":\"user\",\"user_id\":\"u\"},{\"type\":\"channel\",\"channel_id\":\"c\"},{\"type\":\"broadcast\",\"range\":\"here\"},{\"type\":\"broadcast\",\"range\":\"everyone\"}]},{\"type\":\"rich_text_list\",\"style\":\"bullet\",\"indent\":0,\"elements\":[{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"text\",\"text\":\"one\"}]},{\"type\":\"rich_text_section\",\"elements\":[{\"type\":\"link\",\"url\":\"https://x\",\"text\":\"two\"}]}]},{\"type\":\"rich_text_quote\",\"elements\":[{\"type\":\"text\",\"text\":\"q  \\n\"}]}]}]"},"want":{"ok":"H\nS\nF1\nF2\nC\nalt\ntitle\nM\npre\ntext only\nahttps://x.com:e:<@u><#c><!here><!channel>\n- one\n- two\nq"}}`,
	`{"case":{"name":"fallback: cut to max characters","op":"fallback","max":3,"input":"[{\"type\":\"markdown\",\"text\":\"éé\"},{\"type\":\"markdown\",\"text\":\"x\"}]"},"want":{"ok":"éé\n"}}`,
	`{"case":{"name":"find: section accessory","op":"find","block_id":"b0","action_id":"a0","input":"[{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"s\"},\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Approve\"},\"action_id\":\"a0\",\"value\":\"yes\",\"style\":\"primary\"},\"block_id\":\"b0\"},{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"One\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}],\"block_id\":\"b1\"}]"},"want":{"ok":"{\"text\":{\"type\":\"plain_text\",\"text\":\"Approve\"},\"action_id\":\"a0\",\"value\":\"yes\",\"style\":\"primary\"}"}}`,
	`{"case":{"name":"find: button of an actions block","op":"find","block_id":"b1","action_id":"a1","input":"[{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"s\"},\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Approve\"},\"action_id\":\"a0\",\"value\":\"yes\",\"style\":\"primary\"},\"block_id\":\"b0\"},{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"One\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}],\"block_id\":\"b1\"}]"},"want":{"ok":"{\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}"}}`,
	`{"case":{"name":"find: wrong action id","op":"find","block_id":"b0","action_id":"a1","input":"[{\"type\":\"section\",\"text\":{\"type\":\"plain_text\",\"text\":\"s\"},\"accessory\":{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Approve\"},\"action_id\":\"a0\",\"value\":\"yes\",\"style\":\"primary\"},\"block_id\":\"b0\"},{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"One\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}],\"block_id\":\"b1\"}]"},"want":{"err":"none"}}`,
	`{"case":{"name":"find: a later block with the same id","op":"find","block_id":"b1","action_id":"late","input":"[{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"One\"},\"action_id\":\"a0\"},{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Two\"},\"action_id\":\"a1\",\"url\":\"https://x.com\"}],\"block_id\":\"b1\"},{\"type\":\"actions\",\"elements\":[{\"type\":\"button\",\"text\":{\"type\":\"plain_text\",\"text\":\"Later\"},\"action_id\":\"late\"}],\"block_id\":\"b1\"}]"},"want":{"ok":"{\"text\":{\"type\":\"plain_text\",\"text\":\"Later\"},\"action_id\":\"late\"}"}}`,
	`{"case":{"name":"mrkdwn: bold and strike double, italic stays","op":"mrkdwn","input":"*bold* _it_ ~gone~ **already** a*b*c","format":true},"want":{"ok":"**bold** _it_ ~~gone~~ **already** a*b*c"}}`,
	"{\"case\":{\"name\":\"mrkdwn: code keeps its text\",\"op\":\"mrkdwn\",\"input\":\"`*x* &lt;` and ```\\n*y* &amp;\\n``` *z*\",\"format\":true},\"want\":{\"ok\":\"`*x* <` and ```\\n*y* &\\n``` **z**\"}}",
	"{\"case\":{\"name\":\"mrkdwn: an odd backtick is not code\",\"op\":\"mrkdwn\",\"input\":\"a ` *b*\",\"format\":true},\"want\":{\"ok\":\"a ` **b**\"}}",
	`{"case":{"name":"mrkdwn: an escaped marker does not open","op":"mrkdwn","input":"a \\*not bold* \\~x~ *yes*","format":true},"want":{"ok":"a \\*not bold* \\~x~ **yes**"}}`,
	`{"case":{"name":"mrkdwn: links","op":"mrkdwn","input":"<https://x.com/a b(1)|label *x*> <https://x.com> <mailto:a@b.c|Ann> <mailto:a@b.c> <ftp://x|f>","format":true},"want":{"ok":"[label \\*x\\*](https://x.com/a%20b%281%29) <https://x.com> Ann (a@b.c) a@b.c f"}}`,
	`{"case":{"name":"mrkdwn: mentions","op":"mrkdwn","input":"<@0190a6e0-0000-7000-8000-000000000000> <#0190a6e0-0000-7000-8000-000000000000|general> <@U024BE7LH> <@U1|@bob> <#C1|general> <!here> <!channel> <!everyone> <!subteam^S1|@team> <!date^1|Jan>","format":true},"want":{"ok":"<@0190a6e0-0000-7000-8000-000000000000> <#0190a6e0-0000-7000-8000-000000000000> @U024BE7LH @bob \\#general <!here> <!channel> <!channel> @team Jan"}}`,
	`{"case":{"name":"mrkdwn: lone angle brackets and entities","op":"mrkdwn","input":"a < b > c &lt;x&gt; <b\n>","format":true},"want":{"ok":"a  b  c \\<x\\> \\<b\n>"}}`,
	`{"case":{"name":"mrkdwn: format off escapes Markdown","op":"mrkdwn","input":"*bold* [x](y) # h <https://x.com|x>","format":false},"want":{"ok":"\\*bold\\* \\[x\\](y) \\# h [x](https://x.com)"}}`,
	"{\"case\":{\"name\":\"mrkdwn: private-use marks in the text\",\"op\":\"mrkdwn\",\"input\":\"a\ue000+0\ue001 b \ue000x <https://x.com>\",\"format\":true},\"want\":{\"ok\":\"a<https://x.com> b \"}}",
	"{\"case\":{\"name\":\"mrkdwn: an unclosed mark keeps the text once\",\"op\":\"mrkdwn\",\"input\":\"<https://x.com> a\ue000b\",\"format\":true},\"want\":{\"ok\":\"<https://x.com> a\ue000b\"}}",
}

// A start mark without an end mark in the sender's text is not a token: the text stays, once.
func TestMrkdwnKeepsALoneTokenMarkOnce(t *testing.T) {
	for _, format := range []bool{true, false} {
		if got := MrkdwnToMarkdown("before after", format); got != "before after" {
			t.Errorf("format %v: %q", format, got)
		}
	}
}
