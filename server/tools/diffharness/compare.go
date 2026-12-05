package main

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Config lists what the comparison ignores or treats as random. See config.json.
type Config struct {
	Headers         []string `json:"headers"`          // compared by normalized value
	PresenceHeaders []string `json:"presence_headers"` // compared by presence only
	VolatileKeys    []string `json:"volatile_keys"`    // JSON keys and columns whose values are random
	IgnoreTables    []string `json:"ignore_tables"`
	IgnoreColumns   []string `json:"ignore_columns"` // "table.column" or "*.column"
	// AwarenessVolatileKeys are keys of Yjs awareness states that the server derives from random data.
	AwarenessVolatileKeys []string `json:"awareness_volatile_keys"`
}

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &cfg, nil
}

func (c *Config) ignoresTable(table string) bool { return contains(c.IgnoreTables, table) }

func (c *Config) ignoresColumn(table, column string) bool {
	return contains(c.IgnoreColumns, table+"."+column) || contains(c.IgnoreColumns, "*."+column)
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

// maxLinesPerItem caps the diff lines of one step or table, so one broken route does not bury the report.
const maxLinesPerItem = 40

// diffJSON appends one line per difference between two normalized JSON values. It tells a key that is
// missing apart from a key that is null.
func diffJSON(path string, a, b any, out *[]string) {
	if len(*out) >= maxLinesPerItem {
		return
	}
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: A=%s B=%s", orRoot(path), show(a), show(b)))
			return
		}
		keys := map[string]bool{}
		for key := range av {
			keys[key] = true
		}
		for key := range bv {
			keys[key] = true
		}
		for _, key := range sortedSet(keys) {
			child := path + "/" + key
			aValue, inA := av[key]
			bValue, inB := bv[key]
			switch {
			case !inB:
				*out = append(*out, fmt.Sprintf("%s: missing in B (A=%s)", child, show(aValue)))
			case !inA:
				*out = append(*out, fmt.Sprintf("%s: extra in B (B=%s)", child, show(bValue)))
			default:
				diffJSON(child, aValue, bValue, out)
			}
		}
	case []any:
		bv, ok := b.([]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: A=%s B=%s", orRoot(path), show(a), show(b)))
			return
		}
		if len(av) != len(bv) {
			*out = append(*out, fmt.Sprintf("%s: length A=%d B=%d", orRoot(path), len(av), len(bv)))
		}
		for i := 0; i < len(av) && i < len(bv); i++ {
			diffJSON(fmt.Sprintf("%s/%d", path, i), av[i], bv[i], out)
		}
	default:
		if show(a) != show(b) {
			*out = append(*out, fmt.Sprintf("%s: A=%s B=%s", orRoot(path), show(a), show(b)))
		}
	}
}

func orRoot(path string) string {
	if path == "" {
		return "/"
	}
	return path
}

func sortedSet(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func show(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	text := string(raw)
	if len(text) > 160 {
		text = text[:157] + "..."
	}
	return text
}

// Observation is what one side answered to one step.
type Observation struct {
	Status  int
	Header  map[string][]string // lowercased names
	Payload Payload
	Err     string
	Frames  []Payload // ws_close: frames that arrived but no ws_recv step asked for
}

// compareObservations returns the differences between two sides' answers to one step.
func compareObservations(cfg *Config, na, nb *Normalizer, a, b *Observation) []string {
	var out []string
	if a.Err != b.Err {
		out = append(out, fmt.Sprintf("error: A=%q B=%q", a.Err, b.Err))
	}
	if a.Status != b.Status {
		out = append(out, fmt.Sprintf("status: A=%d B=%d", a.Status, b.Status))
	}
	for _, name := range cfg.Headers {
		av, bv := na.normalizeHeader(name, a.Header[name]), nb.normalizeHeader(name, b.Header[name])
		if av != bv {
			out = append(out, fmt.Sprintf("header %s: A=%q B=%q", name, av, bv))
		}
	}
	for _, name := range cfg.PresenceHeaders {
		if (len(a.Header[name]) > 0) != (len(b.Header[name]) > 0) {
			out = append(out, fmt.Sprintf("header %s: present A=%t B=%t", name, len(a.Header[name]) > 0,
				len(b.Header[name]) > 0))
		}
	}
	out = append(out, comparePayloads("body", na, nb, a.Payload, b.Payload)...)
	if len(a.Frames) != len(b.Frames) {
		out = append(out, fmt.Sprintf("unread frames: A=%d B=%d", len(a.Frames), len(b.Frames)))
	}
	for i := 0; i < len(a.Frames) && i < len(b.Frames); i++ {
		out = append(out, comparePayloads(fmt.Sprintf("unread frame %d", i+1), na, nb, a.Frames[i], b.Frames[i])...)
	}
	return out
}

func comparePayloads(label string, na, nb *Normalizer, a, b Payload) []string {
	switch {
	case a.JSON != nil && b.JSON != nil:
		av, errA := decodeJSON(a.JSON)
		bv, errB := decodeJSON(b.JSON)
		if errA != nil || errB != nil {
			break
		}
		var lines []string
		diffJSON("", na.Value("", av, false), nb.Value("", bv, false), &lines)
		for i := range lines {
			lines[i] = label + " " + lines[i]
		}
		return lines
	case a.Binary != nil || b.Binary != nil:
		if a.Binary == nil || b.Binary == nil {
			return []string{fmt.Sprintf("%s: A=%s B=%s", label, clip(payloadText(na, a)), clip(payloadText(nb, b)))}
		}
		if at, bt := na.Binary(a.Binary), nb.Binary(b.Binary); at != bt {
			return []string{fmt.Sprintf("%s: binary A=%s B=%s", label, clip(at), clip(bt))}
		}
		return nil
	}
	at, bt := payloadText(na, a), payloadText(nb, b)
	if at != bt {
		if len(at) > 200 || len(bt) > 200 {
			// A long text (a CSV export): show both sides from just before the first difference.
			i := 0
			for i < len(at) && i < len(bt) && at[i] == bt[i] {
				i++
			}
			from := max(i-80, 0)
			return []string{fmt.Sprintf("%s: first difference at byte %d: A=%s B=%s", label, i, clip(at[from:]), clip(bt[from:]))}
		}
		return []string{fmt.Sprintf("%s: A=%s B=%s", label, clip(at), clip(bt))}
	}
	return nil
}

func payloadText(n *Normalizer, p Payload) string {
	switch {
	case p.JSON != nil:
		return "json:" + n.String("", string(p.JSON), false)
	case p.Text != nil:
		return "text:" + n.String("", *p.Text, false)
	case p.Binary != nil:
		return "binary:" + n.Binary(p.Binary)
	default:
		return ""
	}
}

func clip(text string) string {
	if len(text) > 200 {
		return fmt.Sprintf("%q... (%d bytes)", text[:200], len(text))
	}
	return fmt.Sprintf("%q", text)
}

// Report collects the result of one replay.
type Report struct {
	Steps     []StepReport
	NotPorted []string
	Blocked   []string // steps B could not send: a value from an earlier step it failed is missing
	Tables    []string // diff lines of the database comparison
	// Drift lists steps where A's status is not the recorded one: the base or the scenario no longer fits,
	// and a clean result says less.
	Drift []string
	// TablesDiffering counts the tables whose rows differ.
	TablesDiffering int
	Compared        int
}

// StepReport is the difference of one step.
type StepReport struct {
	Index int
	Title string
	Lines []string
}

func (r *Report) Print() {
	for _, step := range r.Steps {
		fmt.Printf("== step %d %s\n", step.Index, step.Title)
		for _, line := range step.Lines {
			fmt.Printf("   %s\n", line)
		}
	}
	for _, line := range r.Tables {
		fmt.Println(line)
	}
	if len(r.NotPorted) > 0 {
		fmt.Printf("== not ported in B (route_not_found): %d\n", len(r.NotPorted))
		for _, route := range uniqueSorted(r.NotPorted) {
			fmt.Printf("   %s\n", route)
		}
	}
	if len(r.Blocked) > 0 {
		fmt.Printf("== blocked in B by an earlier failed step: %d\n", len(r.Blocked))
		for _, line := range r.Blocked {
			fmt.Printf("   %s\n", line)
		}
	}
	if len(r.Drift) > 0 {
		fmt.Printf("== drift: %d steps where A's status is not the recorded one\n", len(r.Drift))
		for _, line := range r.Drift {
			fmt.Printf("   %s\n", line)
		}
	}
	fmt.Printf("== summary: %d steps compared, %d differ, %d not ported, %d blocked, %d tables differ\n",
		r.Compared, len(r.Steps), len(r.NotPorted), len(r.Blocked), r.TablesDiffering)
}

// ExitCode is 0 when clean, 1 for differences, 3 when the only finding is unported routes.
func (r *Report) ExitCode() int {
	switch {
	case len(r.Steps) > 0 || len(r.Tables) > 0:
		return 1
	case len(r.NotPorted) > 0 || len(r.Blocked) > 0:
		return 3
	default:
		return 0
	}
}

func uniqueSorted(items []string) []string {
	set := map[string]bool{}
	for _, item := range items {
		set[item] = true
	}
	return sortedSet(set)
}

// routeTemplate is the path with ids replaced by {id} and no query: the form --prefix matches.
func routeTemplate(path string) string {
	path, _, _ = strings.Cut(path, "?")
	return uuidPattern.ReplaceAllString(path, "{id}")
}

func matchesPrefix(prefixes []string, path string) bool {
	if len(prefixes) == 0 {
		return true
	}
	template := routeTemplate(path)
	for _, prefix := range prefixes {
		if strings.HasPrefix(template, prefix) || strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}
