package mail

// Golden parity tests for Parse, PartBytes, ParseDsn, the bounce tokens, NormalizeSubject, Snippet and SniffImage
// against golden files made by Orbit 0.5.1 (tag v0.5.1). Inputs and goldens live in testdata/parse. The goldens
// must not be regenerated from Go output. To make new inputs:
//
//	go run server/internal/mail/testdata/parse/gen_corpus.go   # inputs
//	(gunzip the corpus first; afterwards:) gzip -9n server/internal/mail/testdata/parse/*.eml server/internal/mail/testdata/parse/*.golden.json
//
// One intended change from 0.5.1: an attachment is inline only when it is an allowed image with a Content-ID (#209);
// the goldens of seven inline parts without one were edited by hand to `"inline": false`.
//
// The corpus is stored gzipped (it is about 21 MB raw, mostly part bombs); readParseTestdata reads either form.

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail/internal/mimeparse"
)

const parseTestdata = "testdata/parse"

func goldenBlob(b []byte) any {
	sum := sha256.Sum256(b)
	return map[string]any{"sha256": hex.EncodeToString(sum[:]), "len": len(b)}
}

func goldenMailbox(m *Mailbox) any {
	if m == nil {
		return nil
	}
	return map[string]any{"name": m.Name, "address": m.Address}
}

func goldenMailboxes(list []Mailbox) []any {
	out := []any{}
	for i := range list {
		out = append(out, goldenMailbox(&list[i]))
	}
	return out
}

func goldenStrings(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

func goldenAddrs(list []mimeparse.Addr) []any {
	out := []any{}
	for _, a := range list {
		out = append(out, map[string]any{"name": a.Name, "address": a.Address})
	}
	return out
}

func goldenHeaderValue(h *mimeparse.Header) any {
	v := &h.Value
	if h.Name.ID == mimeparse.HdrReceived {
		return "received"
	}
	switch v.Kind {
	case mimeparse.ValueText:
		return map[string]any{"text": v.Text}
	case mimeparse.ValueTextList:
		return map[string]any{"list": v.TextList}
	case mimeparse.ValueAddress:
		if !v.Address.IsGroup {
			return map[string]any{"addr": goldenAddrs(v.Address.List)}
		}
		groups := []any{}
		for _, g := range v.Address.Groups {
			groups = append(groups, map[string]any{"name": g.Name, "addresses": goldenAddrs(g.Addresses)})
		}
		return map[string]any{"groups": groups}
	case mimeparse.ValueDateTime:
		d := v.DateTime
		return map[string]any{"date": []any{d.Year, d.Month, d.Day, d.Hour, d.Minute, d.Second, d.TzBeforeGMT,
			d.TzHour, d.TzMinute}}
	case mimeparse.ValueContentType:
		ct := v.ContentType
		var attrs any
		if len(ct.Attributes) > 0 {
			list := []any{}
			for _, a := range ct.Attributes {
				list = append(list, []string{a.Name, a.Value})
			}
			attrs = list
		}
		return map[string]any{"ct": map[string]any{"type": ct.CType, "subtype": ct.CSubtype, "attrs": attrs}}
	case mimeparse.ValueReceived:
		return "received"
	}
	return "empty"
}

func goldenIDs(ids []uint32) []uint32 {
	if ids == nil {
		return []uint32{}
	}
	return ids
}

func goldenDump(m *mimeparse.Message) any {
	parts := []any{}
	for i := range m.Parts {
		part := &m.Parts[i]
		var body any
		switch part.Body.Kind {
		case mimeparse.BodyText:
			body = map[string]any{"text": goldenBlob([]byte(part.Body.Text))}
		case mimeparse.BodyHTML:
			body = map[string]any{"html": goldenBlob([]byte(part.Body.Text))}
		case mimeparse.BodyBinary:
			body = map[string]any{"binary": goldenBlob(part.Body.Bytes)}
		case mimeparse.BodyInlineBinary:
			body = map[string]any{"inline": goldenBlob(part.Body.Bytes)}
		case mimeparse.BodyMessage:
			body = map[string]any{"message": goldenDump(part.Body.Message)}
		case mimeparse.BodyMultipart:
			body = map[string]any{"multipart": goldenIDs(part.Body.SubParts)}
		}
		headers := []any{}
		for j := range part.Headers {
			h := &part.Headers[j]
			headers = append(headers, []any{h.OffsetField, h.OffsetStart, h.OffsetEnd, goldenHeaderValue(h)})
		}
		parts = append(parts, map[string]any{
			"headers":  headers,
			"encoding": uint8(part.Encoding),
			"problem":  part.IsEncodingProblem,
			"offsets":  []uint32{part.OffsetHeader, part.OffsetBody, part.OffsetEnd},
			"body":     body,
		})
	}
	return map[string]any{
		"html_body":   goldenIDs(m.HTMLBody),
		"text_body":   goldenIDs(m.TextBody),
		"attachments": goldenIDs(m.Attachments),
		"parts":       parts,
	}
}

var dsnActionNames = map[DsnAction]string{DsnFailed: "failed", DsnDelayed: "delayed", DsnDelivered: "delivered",
	DsnOther: "other"}

func goldenEmlCase(raw []byte) map[string]any {
	var parsed any
	if m, err := Parse(raw, DefaultParseLimits()); err != nil {
		parsed = map[string]any{"err": err.Error()}
	} else {
		attachments := []any{}
		for _, a := range m.Attachments {
			attachments = append(attachments, map[string]any{
				"part_id": a.PartID, "filename": a.Filename, "declared_type": a.DeclaredType,
				"sniffed_type": a.SniffedType, "size": a.Size, "content_id": a.ContentID, "inline": a.Inline,
			})
		}
		parsed = map[string]any{"ok": map[string]any{
			"message_id":         m.MessageID,
			"in_reply_to":        goldenStrings(m.InReplyTo),
			"references":         goldenStrings(m.References),
			"from":               goldenMailbox(m.From),
			"sender":             goldenMailbox(m.Sender),
			"reply_to":           goldenMailboxes(m.ReplyTo),
			"to":                 goldenMailboxes(m.To),
			"cc":                 goldenMailboxes(m.Cc),
			"subject":            m.Subject,
			"normalized_subject": m.NormalizedSubject,
			"sent_at":            m.SentAt,
			"body_text":          m.BodyText,
			"html_part":          m.HTMLPart,
			"attachments":        attachments,
			"snippet":            m.Snippet,
		}}
	}
	message := mimeparse.Parse(raw)
	count := 0
	if message != nil {
		count = len(message.Parts)
	}
	parts := []any{}
	for id := 0; id <= count; id++ {
		if b, ok := PartBytes(raw, uint32(id)); ok {
			parts = append(parts, goldenBlob(b))
		} else {
			parts = append(parts, nil)
		}
	}
	var dsn any
	if list, ok := ParseDsn(raw); ok {
		out := []any{}
		for _, r := range list {
			out = append(out, map[string]any{"address": r.Address, "original": r.Original,
				"action": dsnActionNames[r.Action], "status": r.Status, "diagnostic": r.Diagnostic})
		}
		dsn = out
	}
	var dump any
	if message != nil {
		dump = goldenDump(message)
	}
	return map[string]any{"parse": parsed, "parts": parts, "dsn": dsn, "mp": dump}
}

// normalizeJSON round-trips a value through JSON so Go and golden outputs compare as plain JSON values.
func normalizeJSON(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// jsonDiff is the path of the first difference between two JSON values, or "".
func jsonDiff(path string, want, got any) string {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s: want %v, got %v", path, want, got)
		}
		keys := make([]string, 0, len(w))
		for k := range w {
			keys = append(keys, k)
		}
		for k := range g {
			if _, ok := w[k]; !ok {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			if d := jsonDiff(path+"."+k, w[k], g[k]); d != "" {
				return d
			}
		}
		return ""
	case []any:
		g, ok := got.([]any)
		if !ok {
			return fmt.Sprintf("%s: want %v, got %v", path, want, got)
		}
		for i := 0; i < len(w) && i < len(g); i++ {
			if d := jsonDiff(fmt.Sprintf("%s[%d]", path, i), w[i], g[i]); d != "" {
				return d
			}
		}
		if len(w) != len(g) {
			return fmt.Sprintf("%s: want %d items, got %d", path, len(w), len(g))
		}
		return ""
	}
	if !reflect.DeepEqual(want, got) {
		return fmt.Sprintf("%s: want %q, got %q", path, fmt.Sprint(want), fmt.Sprint(got))
	}
	return ""
}

// readParseTestdata reads path, or path.gz decompressed when path does not exist.
func readParseTestdata(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		return data, err
	}
	file, err := os.Open(path + ".gz")
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}

func readGolden(t *testing.T, name string) any {
	t.Helper()
	data, err := readParseTestdata(filepath.Join(parseTestdata, name))
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestParseGolden compares every message of the corpus field by field (parse, part bytes, DSN, and the internal
// part tree of the MIME parser) and lists every case that differs.
func TestParseGolden(t *testing.T) {
	names, err := filepath.Glob(filepath.Join(parseTestdata, "*.eml.gz"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no corpus: %v", err)
	}
	same := map[string]int{}
	for _, path := range names {
		path = strings.TrimSuffix(path, ".gz")
		raw, err := readParseTestdata(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(path)
		want := readGolden(t, strings.TrimSuffix(name, ".eml")+".golden.json").(map[string]any)
		got := normalizeJSON(t, goldenEmlCase(raw)).(map[string]any)
		for _, key := range []string{"parse", "parts", "dsn", "mp"} {
			if d := jsonDiff(key, want[key], got[key]); d != "" {
				t.Errorf("%s: %s", name, d)
			} else {
				same[key]++
			}
		}
	}
	t.Logf("%d cases; identical: parse %d, parts %d, dsn %d, mp %d", len(names), same["parse"], same["parts"],
		same["dsn"], same["mp"])
}

func TestBounceGolden(t *testing.T) {
	var cases struct {
		LocalPart []struct {
			Name           string `json:"name"`
			RecipientIDHex string `json:"recipient_id_hex"`
			KeyHex         string `json:"key_hex"`
		} `json:"local_part"`
		ParseLocalPart []struct {
			Name   string `json:"name"`
			Local  string `json:"local"`
			KeyHex string `json:"key_hex"`
		} `json:"parse_local_part"`
		IsHard []string `json:"is_hard"`
	}
	data, err := os.ReadFile(filepath.Join(parseTestdata, "bounce_cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	key := func(text string) (out [32]byte) {
		b, _ := hex.DecodeString(text)
		copy(out[:], b)
		return out
	}
	localPart := []any{}
	for _, c := range cases.LocalPart {
		var id [16]byte
		b, _ := hex.DecodeString(c.RecipientIDHex)
		copy(id[:], b)
		localPart = append(localPart, map[string]any{"name": c.Name, "local": BounceLocalPart(id, key(c.KeyHex))})
	}
	parseLocal := []any{}
	for _, c := range cases.ParseLocalPart {
		var idHex any
		if id, ok := ParseBounceLocalPart(c.Local, key(c.KeyHex)); ok {
			idHex = hex.EncodeToString(id[:])
		}
		parseLocal = append(parseLocal, map[string]any{"name": c.Name, "id_hex": idHex})
	}
	hard := []any{}
	for _, status := range cases.IsHard {
		hard = append(hard, IsHard(status))
	}
	got := normalizeJSON(t, map[string]any{"local_part": localPart, "parse_local_part": parseLocal, "is_hard": hard})
	if d := jsonDiff("bounce", readGolden(t, "bounce_cases.golden.json"), got); d != "" {
		t.Error(d)
	}
}

func TestStringsGolden(t *testing.T) {
	var cases struct {
		NormalizeSubject []string `json:"normalize_subject"`
		Snippet          []string `json:"snippet"`
		SniffImage       []string `json:"sniff_image_b64"`
	}
	data, err := os.ReadFile(filepath.Join(parseTestdata, "strings_cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	want := readGolden(t, "strings_cases.golden.json").(map[string]any)
	check := func(key string, inputs []string, fn func(string) any) {
		expected := want[key].([]any)
		for i, input := range inputs {
			got := normalizeJSON(t, fn(input))
			if !reflect.DeepEqual(expected[i], got) {
				t.Errorf("%s(%q): want %v, got %v", key, input, expected[i], got)
			}
		}
	}
	check("normalize_subject", cases.NormalizeSubject, func(s string) any { return NormalizeSubject(s) })
	check("snippet", cases.Snippet, func(s string) any { return Snippet(s) })
	check("sniff_image", cases.SniffImage, func(s string) any {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		if kind, ok := SniffImage(b); ok {
			return kind
		}
		return nil
	})
}
