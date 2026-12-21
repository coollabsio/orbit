package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestDiffJSONTellsMissingFromNullFromExtra(t *testing.T) {
	a, _ := decodeJSON([]byte(`{"gone":1,"nulled":"x","same":[1,2]}`))
	b, _ := decodeJSON([]byte(`{"nulled":null,"same":[1,2],"added":true}`))
	var lines []string
	diffJSON("", a, b, &lines)
	want := []string{
		`/added: extra in B (B=true)`,
		`/gone: missing in B (A=1)`,
		`/nulled: A="x" B=null`,
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("got %q", lines)
	}
}

// Two servers that create the same rows give equal output, though their ids differ; a server whose later
// response points at another new id than the one it created does not.
func TestNewIDsCompareByOrderOfAppearance(t *testing.T) {
	start := time.Now()
	newID := func(n int) string {
		millis := uint64(start.UnixMilli())
		return fmt.Sprintf("%08x-%04x-7000-8000-%012x", millis>>16, millis&0xffff, n)
	}
	// Step 1 creates a task, step 2 refers to it; B refers to `referenced`.
	compare := func(created, referenced string) []string {
		na, nb := newNormalizer(start, &Config{}), newNormalizer(start, &Config{})
		var lines []string
		steps := [][2]string{
			{fmt.Sprintf(`{"id":%q,"created_at":%d}`, newID(1), start.UnixMilli()),
				fmt.Sprintf(`{"id":%q,"created_at":%d}`, created, start.UnixMilli()+5)},
			{fmt.Sprintf(`{"task_id":%q}`, newID(1)), fmt.Sprintf(`{"task_id":%q}`, referenced)},
		}
		for _, step := range steps {
			a, _ := decodeJSON([]byte(step[0]))
			b, _ := decodeJSON([]byte(step[1]))
			diffJSON("", na.Value("", a, false), nb.Value("", b, false), &lines)
		}
		return lines
	}
	if lines := compare(newID(7), newID(7)); len(lines) != 0 {
		t.Fatalf("equal behavior differs: %q", lines)
	}
	if lines := compare(newID(7), newID(8)); len(lines) != 1 {
		t.Fatalf("wrong reference: got %q", lines)
	}
}

// A next_cursor is hex of JSON with the page's last ids: two servers that agree give equal placeholders.
func TestCursorsCompareByTheirDecodedIDs(t *testing.T) {
	start := time.Now()
	newID := func(n int) string {
		millis := uint64(start.UnixMilli())
		return fmt.Sprintf("%08x-%04x-7000-8000-%012x", millis>>16, millis&0xffff, n)
	}
	cursor := func(id string) string {
		return hex.EncodeToString([]byte(fmt.Sprintf(`{"fingerprint":"f1","id":%q}`, id)))
	}
	na, nb := newNormalizer(start, &Config{}), newNormalizer(start, &Config{})
	a, b := na.String("next_cursor", cursor(newID(1)), false), nb.String("next_cursor", cursor(newID(2)), false)
	if a != b || a != `<cursor:{"fingerprint":"f1","id":"<id:1>"}>` {
		t.Fatalf("A %s, B %s", a, b)
	}
	if got := na.String("", "deadbeef", false); got != "deadbeef" {
		t.Fatalf("plain hex changed: %s", got)
	}
}

func TestSessionDescriptionsCompareByTypeAndMids(t *testing.T) {
	answer := func(ufrag string, port int, mids ...string) string {
		sdp := fmt.Sprintf("v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\ns=-\r\na=ice-ufrag:%s\r\na=group:BUNDLE", ufrag)
		for _, mid := range mids {
			sdp += " " + mid
		}
		sdp += "\r\n"
		for _, mid := range mids {
			sdp += fmt.Sprintf("m=audio %d UDP/TLS/RTP/SAVPF 111\r\na=mid:%s\r\n", port, mid)
		}
		text, _ := json.Marshal(map[string]string{"type": "answer", "sdp": sdp})
		return string(text)
	}
	na, nb := newNormalizer(time.Now(), &Config{}), newNormalizer(time.Now(), &Config{})
	a, b := na.String("payload", answer("str0m", 24301, "0", "1"), false),
		nb.String("payload", answer("pion", 24302, "0", "1"), false)
	if a != b || a != "<sdp:answer mids=0,1>" {
		t.Fatalf("A %s, B %s", a, b)
	}
	if other := nb.String("payload", answer("pion", 24302, "0"), false); other == a {
		t.Fatalf("other mids compare equal: %s", other)
	}
	withConnection := func(connection string) string {
		text, _ := json.Marshal(map[string]any{"type": "offer", "sdp": "v=0\r\na=mid:0\r\n", "connection": connection})
		return string(text)
	}
	if got := na.String("payload", withConnection("c1"), false); got != `<sdp:offer mids=0 {"connection":"c1"}>` {
		t.Fatalf("the other keys of a description are not kept: %s", got)
	}
	candidate := `{"candidate":"candidate:1 1 udp 1 127.0.0.1 24301 typ host","sdpMid":"0"}`
	if got := na.String("payload", candidate, false); got != candidate {
		t.Fatalf("a candidate changed: %s", got)
	}
}
