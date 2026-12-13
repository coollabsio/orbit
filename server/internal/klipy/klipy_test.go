package klipy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func file(url string, width, height, size uint64) map[string]any {
	return map[string]any{"url": url, "width": width, "height": height, "size": size}
}

func fixture() map[string]any {
	return map[string]any{
		"result": true,
		"data": map[string]any{
			"data": []any{
				map[string]any{
					"id": 4211234, "slug": "happy-cat", "title": " Happy cat ", "type": "gif",
					"file": map[string]any{
						"hd": map[string]any{
							"gif":  file("https://static.klipy.com/hd.gif", 498, 280, 5_000_000),
							"webp": file("https://static.klipy.com/hd.webp", 498, 280, 900_000),
						},
						"md": map[string]any{
							"gif":  file("https://static.klipy.com/md.gif", 320, 180, 800_000),
							"webp": file("https://static.klipy.com/md.webp", 320, 180, 300_000),
							"mp4":  file("https://static.klipy.com/md.mp4", 320, 180, 100_000),
						},
						"sm": map[string]any{"gif": file("https://static.klipy.com/sm.gif", 220, 124, 200_000)},
						"xs": map[string]any{"webp": file("https://static.klipy.com/xs.webp", 90, 50, 10_000)},
					},
				},
				map[string]any{
					"id": "st-9", "title": "Wave",
					"file": map[string]any{
						"hd": map[string]any{"webp": file("https://static.klipy.com/st-hd.webp", 512, 512, 3_000_000)},
						"xs": map[string]any{"webp": file("https://static.klipy.com/st-xs.webp", 64, 64, 4_000)},
					},
				},
				map[string]any{"id": 77, "type": "ad", "file": map[string]any{
					"md": map[string]any{"gif": file("https://static.klipy.com/ad.gif", 300, 250, 1)}}},
				map[string]any{"id": 78, "title": "empty"},
				map[string]any{"id": 79, "file": map[string]any{
					"md": map[string]any{"mp4": file("https://static.klipy.com/x.mp4", 320, 180, 1)}}},
				map[string]any{"id": 80, "file": map[string]any{
					"md": map[string]any{"gif": file("https://evil.example/x.gif", 320, 180, 1)}}},
			},
			"current_page": 1, "per_page": 24, "has_next": true,
		},
	}
}

// decoded is value as encoding/json gives it back, numbers as float64.
func decoded(t *testing.T, value any) any {
	t.Helper()
	text, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(text, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestItemsGetAPreviewAndAFullSizeAndAdsAreSkipped(t *testing.T) {
	page, ok := normalizePage(decoded(t, fixture()), Gif)
	if !ok || !page.HasNext {
		t.Fatalf("%v %+v", ok, page)
	}
	want := []Item{
		{ID: "4211234", Title: "Happy cat", Kind: Gif,
			Preview: Image{URL: "https://static.klipy.com/sm.gif", Width: 220, Height: 124},
			Full:    Image{URL: "https://static.klipy.com/md.webp", Width: 320, Height: 180}},
		{ID: "st-9", Title: "Wave", Kind: Gif,
			Preview: Image{URL: "https://static.klipy.com/st-xs.webp", Width: 64, Height: 64},
			Full:    Image{URL: "https://static.klipy.com/st-hd.webp", Width: 512, Height: 512}},
	}
	if !reflect.DeepEqual(page.Items, want) {
		t.Fatalf("%+v", page.Items)
	}
}

func TestAStickerPageWithoutMdTakesTheLargestSizeUnderTheCap(t *testing.T) {
	value := map[string]any{"data": map[string]any{"data": []any{map[string]any{
		"id": "s1",
		"file": map[string]any{
			"hd": map[string]any{"webp": file("https://static.klipy.com/a.webp", 1000, 1000, 9_000_000)},
			"sm": map[string]any{"webp": file("https://static.klipy.com/b.webp", 200, 200, 100_000)},
			"lg": map[string]any{"gif": file("https://static.klipy.com/c.gif", 400, 400, 2_000_000)},
		},
	}}}}
	page, ok := normalizePage(decoded(t, value), Sticker)
	if !ok || page.HasNext || len(page.Items) != 1 {
		t.Fatalf("%v %+v", ok, page)
	}
	item := page.Items[0]
	if item.Kind != Sticker || item.Full.URL != "https://static.klipy.com/c.gif" ||
		item.Preview.URL != "https://static.klipy.com/b.webp" {
		t.Fatalf("%+v", item)
	}
}

func TestATitleWithControlCharactersStillSends(t *testing.T) {
	value := map[string]any{"data": map[string]any{"data": []any{map[string]any{
		"id": "g1", "title": "\tHappy\nDance\x00",
		"file": map[string]any{"md": map[string]any{"webp": file("https://static.klipy.com/a.webp", 320, 180, 1)}},
	}}}}
	page, ok := normalizePage(decoded(t, value), Gif)
	if !ok || len(page.Items) != 1 {
		t.Fatalf("%v %+v", ok, page)
	}
	if title := page.Items[0].Title; title != "Happy Dance" || !ValidTitle(title) {
		t.Fatalf("%q", title)
	}
}

func TestAnAnswerWithoutAListIsAPayloadError(t *testing.T) {
	for _, value := range []any{map[string]any{"data": map[string]any{}}, map[string]any{"error": "bad key"}} {
		if _, ok := normalizePage(decoded(t, value), Gif); ok {
			t.Fatalf("%v", value)
		}
	}
}

func TestOnlyHTTPSKlipyURLsAreMedia(t *testing.T) {
	if got, ok := MediaURL("https://static.klipy.com/ii/a.webp"); !ok || got != "https://static.klipy.com/ii/a.webp" {
		t.Fatal(got)
	}
	if _, ok := MediaURL("https://klipy.com/a.gif"); !ok {
		t.Fatal("klipy.com")
	}
	for _, bad := range []string{
		"https://evil.com/x.gif",
		"https://klipy.com.evil.com/x.gif",
		"https://evilklipy.com/x.gif",
		"http://static.klipy.com/x.gif",
		"https://user:pass@static.klipy.com/x.gif",
		"https://user@static.klipy.com/x.gif",
		"https://static.klipy.com:8443/x.gif",
		"https://static.klipy.com:/x.gif",
		"https://1.2.3.4/x.gif",
		"not a url",
		"https://static.klipy.com/" + strings.Repeat("a", 2048),
	} {
		if got, ok := MediaURL(bad); ok {
			t.Errorf("%s: %s", bad, got)
		}
	}
}

func TestBrowseSearchesOrListsTrendingAndKeepsTheAnswerAMinute(t *testing.T) {
	var calls atomic.Int32
	var lastPath, lastQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastPath, lastQuery = r.URL.Path, r.URL.RawQuery
		if strings.Contains(r.URL.Path, "/broken/") {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(fixture())
	}))
	defer server.Close()
	client := NewWithClient(server.URL+"/api/v1/", server.Client())
	ctx := context.Background()

	page, err := client.Browse(ctx, "key-1", Stickers, " Cat ", 2)
	if err != nil || len(page.Items) != 2 || page.Items[0].Kind != Sticker {
		t.Fatalf("%v %+v", err, page)
	}
	if lastPath != "/api/v1/key-1/stickers/search" || !strings.Contains(lastQuery, "q=Cat") ||
		!strings.Contains(lastQuery, "page=2") || !strings.Contains(lastQuery, "content_filter=medium") {
		t.Fatal(lastPath, lastQuery)
	}
	// The same search in other letters comes from the cache.
	if _, err := client.Browse(ctx, "key-1", Stickers, "cat", 2); err != nil || calls.Load() != 1 {
		t.Fatal(err, calls.Load())
	}
	if _, err := client.Browse(ctx, "key-1", Gifs, "", 1); err != nil || lastPath != "/api/v1/key-1/gifs/trending" ||
		strings.Contains(lastQuery, "q=") {
		t.Fatal(err, lastPath, lastQuery)
	}
	// An error never names the URL, which holds the key.
	_, err = client.Browse(ctx, "broken", Gifs, "dog", 1)
	if err == nil || err.Error() != "KLIPY answered with HTTP 401" || strings.Contains(err.Error(), "broken") {
		t.Fatal(err)
	}
	server.Close()
	_, err = client.Browse(ctx, "secret-key", Gifs, "bird", 1)
	if err == nil || strings.Contains(err.Error(), "secret-key") {
		t.Fatal(err)
	}
}
