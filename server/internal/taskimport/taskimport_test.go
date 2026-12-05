package taskimport

import (
	"reflect"
	"testing"
	"time"
)

func TestParsesDatesAndInstants(t *testing.T) {
	check := func(got int64, ok bool, want int64, wantOK bool) {
		t.Helper()
		if ok != wantOK || (ok && got != want) {
			t.Fatalf("got %d %v, want %d %v", got, ok, want, wantOK)
		}
	}
	v, ok := ParseDateMillis("1970-01-02")
	check(v, ok, 86_400_000+43_200_000, true)
	v, ok = ParseDateMillis("2024-02-30")
	check(v, ok, 0, false)
	v, ok = ParseInstantMillis("1970-01-01T00:00:01.250Z")
	check(v, ok, 1_250, true)
	v, ok = ParseInstantMillis("1970-01-01T01:00:00+01:00")
	check(v, ok, 0, true)
	v, ok = ParseInstantMillis("1970-01-01T00:00:00.5Z")
	check(v, ok, 500, true)
	v, ok = ParseInstantMillis("1970-01-01 00:00:00Z")
	check(v, ok, 0, false)
	v, ok = ParseInstantMillis("1970-01-01T00:00:00")
	check(v, ok, 0, false)
	if got := DisplayInstant("2024-05-01T09:30:00.000Z"); got != "2024-05-01 09:30 UTC" {
		t.Fatal(got)
	}
}

func TestDerivesProjectKeysAndCategories(t *testing.T) {
	for name, want := range map[string]string{"Marketing launch 2025": "ML2", "Roadmap": "ROAD", "Équipe": "QUIP", "日本": "ASANA"} {
		if got := ProjectKeyBase(name, "ASANA"); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	if ColumnCategory("Shipped", 3) != "completed" || ColumnCategory("To do", 0) != "unstarted" || ColumnCategory("Doing", 1) != "started" {
		t.Fatal("categories")
	}
}

func TestWritesSourceDetails(t *testing.T) {
	got := WithSourceDetails("Body", "Linear", []FieldValue{{"Cycle", "Sprint *3*"}},
		[]Link{{"PR #1", "https://github.com/a/b/pull/1"}})
	want := "Body\n\n**Linear**\n\n- Cycle: Sprint \\*3\\*\n\n**Links**\n\n- [PR \\#1](<https://github.com/a/b/pull/1>)"
	if got != want {
		t.Fatalf("%q", got)
	}
	if got := WithSourceDetails(" Body ", "Trello", nil, nil); got != "Body" {
		t.Fatal(got)
	}
}

func TestFindsAndRewritesFileLinks(t *testing.T) {
	markdown := "See ![shot.png](https://uploads.linear.app/o/a/b) and [spec](https://uploads.linear.app/o/c/d), [site](https://example.com)."
	text := func(s string) *string { return &s }
	want := []MarkdownLink{{"https://uploads.linear.app/o/a/b", text("shot.png")},
		{"https://uploads.linear.app/o/c/d", text("spec")}, {"https://example.com", text("site")}}
	if got := MarkdownLinks(markdown); !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if got := RewriteLinks(markdown, []FileURL{{"https://uploads.linear.app/o/a/b", "/files/1"}}); got !=
		"See ![shot.png](/files/1) and [spec](https://uploads.linear.app/o/c/d), [site](https://example.com)." {
		t.Fatal(got)
	}
	if name, ok := DispositionFileName(`attachment; filename="spec v2.pdf"`); !ok || name != "spec v2.pdf" {
		t.Fatal(name)
	}
}

func TestReadsRetryAfterAndBacksOff(t *testing.T) {
	if d, ok := ParseRetryAfter("2"); !ok || d != 2*time.Second {
		t.Fatal(d)
	}
	if _, ok := ParseRetryAfter("Wed, 21 Oct 2015 07:28:00 GMT"); ok {
		t.Fatal("date")
	}
	initial, maximum := 500*time.Millisecond, 3*time.Second
	if Backoff(initial, maximum, 1) != 500*time.Millisecond || Backoff(initial, maximum, 3) != 2*time.Second ||
		Backoff(initial, maximum, 9) != 3*time.Second {
		t.Fatal("backoff")
	}
}
