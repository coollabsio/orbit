package linkpreview

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// Tests of the previews, with fetches against a local server.

func mustURL(t *testing.T, value string) *webURL {
	t.Helper()
	parsed, ok := parseWebURL(value)
	if !ok {
		t.Fatalf("%s does not parse", value)
	}
	return parsed
}

func TestOnlyPublicHTTPTargetsOnTheDefaultPortAreRead(t *testing.T) {
	for _, allowed := range []string{"https://example.com/a?b=c", "http://example.com", "https://93.184.216.34/",
		"https://[2606:4700::1111]/", "https://example.com:443/x", "HTTPS://EXAMPLE.com"} {
		if _, ok := parseTarget(allowed, false); !ok {
			t.Errorf("%s refused", allowed)
		}
	}
	for _, refused := range []string{"ftp://example.com", "file:///etc/passwd", "https://user:secret@example.com",
		"https://user@example.com", "https://example.com:8443", "http://127.0.0.1", "http://10.0.0.5/admin",
		"http://172.16.0.1", "http://192.168.1.1", "http://169.254.169.254/latest/meta-data", "http://100.64.0.1",
		"http://0.0.0.0", "http://2130706433", "http://0x7f.1", "http://0177.0.0.1", "http://127.1",
		"http://[::1]", "http://[::ffff:127.0.0.1]", "http://[64:ff9b::7f00:1]", "http://[fd00::1]",
		"http://[fe80::1]", "not a url", "https://" + strings.Repeat("a", 2048)} {
		if target, ok := parseTarget(refused, false); ok {
			t.Errorf("%s allowed as %s", refused, target)
		}
	}
	if target, _ := parseTarget("https://example.com/a#part", false); target.String() != "https://example.com/a" {
		t.Fatalf("fragment kept: %s", target)
	}
	// Tests may name a local server on any port.
	if _, ok := parseTarget("http://127.0.0.1:8080/x", true); !ok {
		t.Fatal("local target refused with AllowLocal")
	}
}

func TestURLsSerializeLikeRustURL(t *testing.T) {
	for input, want := range map[string]string{
		"https://Example.COM":             "https://example.com/",
		"http://example.com:80/a/../b":    "http://example.com/b",
		" https://example.com/a b?c d#e ": "https://example.com/a%20b?c%20d#e",
		"https://bücher.example/":         "https://xn--bcher-kva.example/",
		"https:\\\\example.com\\a":        "https://example.com/a",
		"https://[0:0::1]":                "https://[::1]/",
		"http://0x7f.1/":                  "http://127.0.0.1/",
	} {
		if got := mustURL(t, input).String(); got != want {
			t.Errorf("%q: %s, want %s", input, got, want)
		}
	}
	base := mustURL(t, "http://example.com/blog/post?q=1#top")
	for src, want := range map[string]string{
		"icons/fav.png":            "https://example.com/blog/icons/fav.png",
		"/images/card.png":         "https://example.com/images/card.png",
		"//cdn.example/x.png":      "https://cdn.example/x.png",
		"../up.png":                "https://example.com/up.png",
		"?page=2":                  "https://example.com/blog/post?page=2",
		"http://other.example:443": "https://other.example/",
		"http:rel.png":             "https://example.com/blog/rel.png",
		"https://secure.example/a": "https://secure.example/a",
	} {
		if got, ok := httpsURL(base, src); !ok || got != want {
			t.Errorf("%q: %s %v, want %s", src, got, ok, want)
		}
	}
	for _, src := range []string{"javascript:alert(1)", "data:image/png;base64,xx", "ftp://x/y"} {
		if got, ok := httpsURL(base, src); ok {
			t.Errorf("%q became %s", src, got)
		}
	}
}

func TestPostsOnXAndYoutubeVideosAreRecognized(t *testing.T) {
	x := func(value string) string {
		path, _ := xStatusPath(mustURL(t, value))
		return path
	}
	for input, want := range map[string]string{
		"https://x.com/jack/status/20":                        "/jack/status/20",
		"https://www.twitter.com/jack/status/20/photo/1?s=20": "/jack/status/20",
		"https://x.com/i/status/20":                           "/i/status/20",
		"https://x.com/jack":                                  "",
		"https://x.com/jack/status/abc":                       "",
		"https://notx.com/jack/status/20":                     "",
	} {
		if got := x(input); got != want {
			t.Errorf("%s: %q, want %q", input, got, want)
		}
	}
	youtube := func(value string) string {
		videoID, _ := youtubeVideoID(mustURL(t, value))
		return videoID
	}
	for _, video := range []string{"https://www.youtube.com/watch?v=dQw4w9WgXcQ&t=10s",
		"https://youtu.be/dQw4w9WgXcQ?si=abc", "https://m.youtube.com/shorts/dQw4w9WgXcQ",
		"https://youtube.com/live/dQw4w9WgXcQ", "https://www.youtube.com/embed/dQw4w9WgXcQ"} {
		if got := youtube(video); got != "dQw4w9WgXcQ" {
			t.Errorf("%s: %q", video, got)
		}
	}
	for _, other := range []string{"https://www.youtube.com/@RickAstleyYT", "https://www.youtube.com/watch?v=short",
		`https://youtu.be/dQw4w9WgXc"Q`} {
		if got := youtube(other); got != "" {
			t.Errorf("%s: %q", other, got)
		}
	}
}

func TestAPageBecomesACardFromItsOpenGraphTags(t *testing.T) {
	html := `<!doctype html><html><head>
            <!-- <meta property="og:title" content="In a comment"> -->
            <script>if (a < b) document.write('<meta property="og:title" content="In a script">')</script>
            <title>The  page
              title</title>
            <META PROPERTY="og:title" CONTENT="Tom &amp; Jerry &#8212; &quot;Episode&quot; &#x31;">
            <meta content='A   description
              on two lines' name=description />
            <meta property=og:image content=/images/card.png>
            <meta name="twitter:card" content="summary_large_image">
            <meta property="og:site_name" content="Example Site">
            <link rel="stylesheet" href="/app.css">
            <link rel="shortcut icon" href="icons/fav.png">
            </head><body><meta property="og:description" content="In the body"></body></html>`
	preview := pagePreview(mustURL(t, "http://example.com/posts/1"), mustURL(t, "http://example.com/blog/post"), html)
	if preview == nil {
		t.Fatal("no preview")
	}
	got := fmt.Sprintf("%s|%s|%s|%s|%s|%s|%v|%s", preview.Kind, preview.URL, *preview.Title, *preview.Description,
		*preview.SiteName, *preview.ImageURL, preview.LargeImage, *preview.IconURL)
	want := `link|http://example.com/posts/1|Tom & Jerry — "Episode" 1|A description on two lines|Example Site|` +
		`https://example.com/images/card.png|true|https://example.com/blog/icons/fav.png`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestAPageWithoutTagsUsesItsTitleAndOneWithoutATitleGivesNothing(t *testing.T) {
	page := mustURL(t, "https://www.example.com/a")
	preview := pagePreview(page, page, "<html><title>Plain</title><p>Text</p>")
	if *preview.Title != "Plain" || *preview.SiteName != "example.com" ||
		*preview.IconURL != "https://www.example.com/favicon.ico" || preview.ImageURL != nil || preview.LargeImage {
		t.Fatalf("plain: %+v", preview)
	}
	emptyTag := `<title>Rust</title><meta property="og:title" content=""><meta name="twitter:title" content=" ">`
	if preview := pagePreview(page, page, emptyTag); *preview.Title != "Rust" {
		t.Fatalf("empty tag: %s", *preview.Title)
	}
	for html, want := range map[string]bool{
		"<html><body>No title</body></html>":      false,
		"<title>  </title>":                       false,
		`<meta property="og:title" content="Open`: true,
		"<title":             false,
		`<meta ===== "é" <<`: false,
	} {
		if got := pagePreview(page, page, html) != nil; got != want {
			t.Errorf("%q: %v", html, got)
		}
	}
}

func TestLongTextIsCutAtTheLimit(t *testing.T) {
	cut, _ := clean(strings.Repeat("é", 300), 200)
	if utf8.RuneCountInString(cut) != 200 || !strings.HasSuffix(cut, "…") {
		t.Fatalf("cut %q", cut)
	}
	for input, want := range map[string]string{
		"a &unknown; b & c":        "a &unknown; b & c",
		"&&&&é&amp&#x26;;":         "&&&&é&amp&;",
		"Heroku &amp;amp; Netlify": "Heroku & Netlify",
		"&#+65;&#xD800;&#1114112;": "A&#xD800;&#1114112;",
	} {
		if got, _ := clean(input, 50); got != want {
			t.Errorf("%q: %q, want %q", input, got, want)
		}
	}
}

func TestAPostOnXBecomesACardFromTheFxTwitterAnswer(t *testing.T) {
	var body fxResponse
	if err := json.Unmarshal([]byte(`{"code":200,"message":"OK","tweet":{"url":"https://x.com/jack/status/20","text":"line one\nline two",
            "author":{"screen_name":"jack","name":"jack","avatar_url":"https://pbs.twimg.com/a.jpg"},
            "replies":1,"retweets":2,"likes":3,"created_timestamp":1142974214,
            "media":{"photos":[{"url":"https://pbs.twimg.com/photo.jpg"}],
            "videos":[{"url":"https://video.twimg.com/1080.mp4","thumbnail_url":"https://pbs.twimg.com/poster.jpg","width":1920,"height":1080,
            "formats":[{"url":"https://video.twimg.com/pl.m3u8","container":"m3u8"},
            {"url":"https://video.twimg.com/270.mp4","bitrate":256000,"container":"mp4"},
            {"url":"https://video.twimg.com/720.mp4","bitrate":2176000,"container":"mp4"},
            {"url":"https://video.twimg.com/1080.mp4","bitrate":10368000,"container":"mp4"}]}]}}}`), &body); err != nil {
		t.Fatal(err)
	}
	p := xPreview(mustURL(t, "https://x.com/jack/status/20"), *body.Tweet)
	got := fmt.Sprintf("%s|%q|%s|%s|%s|%s|%d|%d|%d|%d|%d|%d", p.Kind, *p.Description, *p.AuthorHandle,
		*p.AuthorAvatarURL, *p.ImageURL, *p.VideoURL, *p.VideoWidth, *p.VideoHeight, *p.Replies, *p.Reposts,
		*p.Likes, *p.CreatedAt)
	want := `x|"line one\nline two"|jack|https://pbs.twimg.com/a.jpg|https://pbs.twimg.com/poster.jpg|` +
		`https://video.twimg.com/720.mp4|1920|1080|1|2|3|1142974214`
	if got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	video := func(url string) fxVideo { return fxVideo{URL: &url} }
	for input, want := range map[string]string{
		"https://video.twimg.com/a.mp4": "https://video.twimg.com/a.mp4",
		"https://evil.example/a.mp4":    "",
		"http://video.twimg.com/a.mp4":  "",
	} {
		if got, _ := xVideoURL(video(input)); got != want {
			t.Errorf("%s: %q", input, got)
		}
	}
}

func TestPreviewsAreFetchedCachedAndRedirectsAreCapped(t *testing.T) {
	hits := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		if r.Header.Get("User-Agent") != userAgent {
			t.Errorf("agent %q", r.Header.Get("User-Agent"))
		}
		switch {
		case r.URL.Path == "/page":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, `<title>Hello</title><meta property="og:image" content="/i.png">`)
		case r.URL.Path == "/image.png":
			w.Header().Set("Content-Type", "IMAGE/PNG")
		case r.URL.Path == "/data":
			w.Header().Set("Content-Type", "application/json")
		case strings.HasPrefix(r.URL.Path, "/hop"):
			var n int
			fmt.Sscanf(r.URL.Path, "/hop%d", &n)
			target := fmt.Sprintf("/hop%d", n+1)
			if n == 4 {
				target = "/page"
			}
			http.Redirect(w, r, target, http.StatusFound)
		case r.URL.Path == "/missing":
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	previewer := New(Config{XAPI: server.URL, YoutubeOEmbed: server.URL + "/oembed", AllowLocal: true})
	ctx := context.Background()
	page := previewer.Preview(ctx, server.URL+"/page#frag")
	if page == nil || *page.Title != "Hello" || page.URL != server.URL+"/page" ||
		*page.ImageURL != strings.Replace(server.URL, "http:", "https:", 1)+"/i.png" {
		t.Fatalf("page: %+v", page)
	}
	previewer.Preview(ctx, server.URL+"/page")
	if hits["/page"] != 1 {
		t.Fatalf("not cached: %d fetches", hits["/page"])
	}
	if image := previewer.Preview(ctx, server.URL+"/image.png"); image == nil || image.Kind != KindImage {
		t.Fatalf("image: %+v", image)
	}
	for _, path := range []string{"/data", "/missing"} {
		if preview := previewer.Preview(ctx, server.URL+path); preview != nil {
			t.Errorf("%s: %+v", path, preview)
		}
	}
	// Four redirects are followed; a fifth is refused (reqwest's previous() counts the first URL, like via).
	if preview := previewer.Preview(ctx, server.URL+"/hop1"); preview == nil {
		t.Fatal("four redirects refused")
	}
	if preview := previewer.Preview(ctx, server.URL+"/hop0"); preview != nil {
		t.Fatalf("five redirects followed: %+v", preview)
	}
	// Without AllowLocal the server itself is unreachable, even by name.
	public := New(DefaultConfig())
	for _, local := range []string{server.URL + "/page", "http://localhost/page"} {
		if preview := public.Preview(ctx, local); preview != nil {
			t.Errorf("%s: %+v", local, preview)
		}
	}
}
