package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var uuidPattern = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// tokenPattern is the shape of a value that a later request may send back: an id, a ticket, a token.
var tokenPattern = regexp.MustCompile(`^[A-Za-z0-9_\-.~+/=:]{16,}$`)

// timeWindowAfter is how far after the run a timestamp can lie and still count as made by it (session and
// invitation expiries are weeks after their creation).
const timeWindowAfter = 400 * 24 * time.Hour

// Normalizer rewrites the run-dependent parts of one side's output to stable placeholders. Every side has
// its own, so `<id:3>` on both sides means "the third new id this side showed", which equal servers agree on.
type Normalizer struct {
	start      time.Time
	volatile   map[string]bool // JSON keys whose string values are random by design
	ids        map[string]string
	values     map[string]string
	requestIDs map[string]bool
	clients    map[uint64]string // Yjs client ids of the server's documents
	// awarenessVolatile are keys of Yjs awareness states that the server derives from random data.
	awarenessVolatile map[string]bool
}

// argon2Pattern is a PHC string; its salt is random, its parameters must match (contract C4).
var argon2Pattern = regexp.MustCompile(`^(\$argon2(?:id|i|d)\$v=\d+\$[^$]+)\$[A-Za-z0-9+/]+\$[A-Za-z0-9+/]+$`)

func newNormalizer(start time.Time, cfg *Config) *Normalizer {
	volatile := map[string]bool{}
	for _, key := range cfg.VolatileKeys {
		volatile[key] = true
	}
	awareness := map[string]bool{}
	for _, key := range cfg.AwarenessVolatileKeys {
		awareness[key] = true
	}
	return &Normalizer{awarenessVolatile: awareness, start: start, volatile: volatile, ids: map[string]string{}, values: map[string]string{},
		requestIDs: map[string]bool{}, clients: map[uint64]string{}}
}

// learn marks a value as made by the run (a token or id that differs from the recording).
func (n *Normalizer) learn(value string) {
	if _, ok := n.values[value]; !ok && !n.isNewID(value) {
		n.values[value] = fmt.Sprintf("<val:%d>", len(n.values)+1)
	}
}

func (n *Normalizer) learnRequestID(id string) {
	if id != "" {
		n.requestIDs[id] = true
	}
}

// isNewID reports a UUID v7 whose embedded time is after the run started: an id this run created.
func (n *Normalizer) isNewID(value string) bool {
	if len(value) != 36 || !uuidPattern.MatchString(value) || value[14] != '7' {
		return false
	}
	millis, err := strconv.ParseInt(strings.ReplaceAll(value[:13], "-", ""), 16, 64)
	return err == nil && millis >= n.start.UnixMilli()
}

func (n *Normalizer) id(value string, dbOnly bool) string {
	if placeholder, ok := n.ids[value]; ok {
		return placeholder
	}
	if dbOnly {
		// An id the HTTP traffic never showed: its order among same-millisecond ids is random.
		return "<new-id>"
	}
	placeholder := fmt.Sprintf("<id:%d>", len(n.ids)+1)
	n.ids[value] = placeholder
	return placeholder
}

func (n *Normalizer) isRunTime(millis int64) bool {
	return millis >= n.start.UnixMilli() && millis <= time.Now().Add(timeWindowAfter).UnixMilli()
}

// String normalizes one string value; key is its JSON key or column name ("" when unknown).
func (n *Normalizer) String(key, value string, dbOnly bool) string {
	if n.requestIDs[value] {
		return "<request-id>"
	}
	if cursor, ok := n.cursor(value, dbOnly); ok {
		return cursor
	}
	if description, ok := sessionDescription(value); ok {
		return description
	}
	if placeholder, ok := n.values[value]; ok {
		return placeholder
	}
	if n.isNewID(value) {
		return n.id(value, dbOnly)
	}
	if match := argon2Pattern.FindStringSubmatch(value); match != nil {
		return match[1] + "$<salt>$<hash>"
	}
	if n.volatile[key] && value != "" {
		n.learn(value)
		return n.values[value]
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil && n.isRunTime(parsed.UnixMilli()) {
		return "<time>"
	}
	if millis, err := strconv.ParseInt(value, 10, 64); err == nil && n.isRunTime(millis) {
		return "<time>"
	}
	// Ids and tokens inside a longer text: URLs, cookies, messages.
	out := uuidPattern.ReplaceAllStringFunc(value, func(id string) string {
		if n.isNewID(id) {
			return n.id(id, dbOnly)
		}
		return id
	})
	// Times in milliseconds inside a longer text: the version in an icon URL (`icon?v=<ms>`).
	out = millisPattern.ReplaceAllStringFunc(out, func(number string) string {
		if millis, err := strconv.ParseInt(number, 10, 64); err == nil && n.isRunTime(millis) {
			return "<time>"
		}
		return number
	})
	// RFC 3339 times inside a longer text: the `occurred_at` column of the audit CSV export.
	out = rfc3339Pattern.ReplaceAllStringFunc(out, func(text string) string {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil && n.isRunTime(parsed.UnixMilli()) {
			return "<time>"
		}
		return text
	})
	for _, known := range n.sortedValues() {
		if strings.Contains(out, known) {
			out = strings.ReplaceAll(out, known, n.values[known])
		}
	}
	for id := range n.requestIDs {
		out = strings.ReplaceAll(out, id, "<request-id>")
	}
	return out
}

// sessionDescription normalizes the JSON of a WebRTC session description (a call signal's payload): the SFU of each
// server answers with its own ICE credentials, fingerprint, ports and codec lines, so of the SDP only the type and
// the mids, in order, are compared. The other keys (the SFU's `connection`) are kept. It becomes
// "<sdp:TYPE mids=0,1>", followed by the other keys as JSON when there are any.
func sessionDescription(value string) (string, bool) {
	if !strings.HasPrefix(value, "{") || !strings.Contains(value, `"sdp"`) {
		return "", false
	}
	var fields map[string]any
	if json.Unmarshal([]byte(value), &fields) != nil {
		return "", false
	}
	kind, _ := fields["type"].(string)
	sdp, ok := fields["sdp"].(string)
	if !ok {
		return "", false
	}
	switch kind {
	case "offer", "answer", "pranswer":
	default:
		return "", false
	}
	var mids []string
	for _, line := range strings.Split(sdp, "\n") {
		if mid, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "a=mid:"); ok {
			mids = append(mids, mid)
		}
	}
	out := "<sdp:" + kind + " mids=" + strings.Join(mids, ",")
	delete(fields, "type")
	delete(fields, "sdp")
	if len(fields) > 0 {
		rest, _ := json.Marshal(fields) // map keys sorted
		out += " " + string(rest)
	}
	return out + ">", true
}

// cursor normalizes a page cursor (next_cursor): lowercase hex of a JSON object with a "fingerprint" key, which
// holds the ids of the page's last row. It becomes "<cursor:JSON>" with the JSON normalized.
func (n *Normalizer) cursor(value string, dbOnly bool) (string, bool) {
	if len(value) < 2 || len(value)%2 != 0 || strings.Trim(value, "0123456789abcdef") != "" {
		return "", false
	}
	raw, err := hex.DecodeString(value)
	if err != nil {
		return "", false
	}
	decoded, err := decodeJSON(raw)
	object, isObject := decoded.(map[string]any)
	if err != nil || !isObject {
		return "", false
	}
	if _, ok := object["fingerprint"]; !ok {
		return "", false
	}
	var text strings.Builder
	encoder := json.NewEncoder(&text)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(n.Value("", object, dbOnly)); err != nil {
		return "", false
	}
	return "<cursor:" + strings.TrimSpace(text.String()) + ">", true
}

var millisPattern = regexp.MustCompile(`\b\d{13}\b`)

var rfc3339Pattern = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})`)

func (n *Normalizer) sortedValues() []string {
	keys := make([]string, 0, len(n.values))
	for key := range n.values {
		if len(key) >= 8 {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	return keys
}

// Value normalizes a decoded JSON value (numbers as json.Number).
func (n *Normalizer) Value(key string, value any, dbOnly bool) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for _, k := range sortedKeys(v) {
			// A key can be a new id too (a map by property id): it gets the id's placeholder.
			out[n.String("", k, dbOnly)] = n.Value(k, v[k], dbOnly)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = n.Value(key, item, dbOnly)
		}
		return out
	case string:
		return n.String(key, v, dbOnly)
	case json.Number:
		if n.volatile[key] { // a number that differs by design (the size of a zip)
			return "<volatile>"
		}
		if masked, ok := n.revision(key, v); ok { // zz_d8a.go
			return masked
		}
		if millis, err := v.Int64(); err == nil && n.isRunTime(millis) {
			return "<time>"
		}
		return v
	case int64:
		if n.isRunTime(v) {
			return "<time>"
		}
		return v
	default:
		return v
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func decodeJSON(raw []byte) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

// normalizeHeader gives the comparable form of a response header: cookie values and dates removed.
func (n *Normalizer) normalizeHeader(name string, values []string) string {
	switch name {
	case "set-cookie":
		out := make([]string, len(values))
		for i, cookie := range values {
			out[i] = normalizeCookie(cookie)
		}
		sort.Strings(out)
		return strings.Join(out, " | ")
	default:
		out := make([]string, len(values))
		for i, value := range values {
			out[i] = n.String(name, value, false)
		}
		return strings.Join(out, ", ")
	}
}

// normalizeCookie keeps the name and the attributes, marks whether a value is set, and drops dates.
func normalizeCookie(cookie string) string {
	parts := strings.Split(cookie, ";")
	name, value, _ := strings.Cut(strings.TrimSpace(parts[0]), "=")
	state := "<set>"
	if value == "" {
		state = "<empty>"
	}
	attrs := []string{}
	for _, part := range parts[1:] {
		attr := strings.TrimSpace(part)
		key, _, _ := strings.Cut(attr, "=")
		if strings.EqualFold(key, "expires") {
			attr = "Expires=<time>"
		}
		attrs = append(attrs, attr)
	}
	sort.Strings(attrs)
	return strings.Join(append([]string{name + "=" + state}, attrs...), "; ")
}
