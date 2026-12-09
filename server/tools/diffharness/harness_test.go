package main

import (
	"encoding/hex"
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
