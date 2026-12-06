package chat_test

// c2_links_test.go: link previews of the URLs in messages, and outside images through /api/v1/image.
// Every site is a local test server; nothing reads a public site.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/linkpreview"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// c2LinkSites serves the pages of the link preview tests (serve_link_sites) and returns its base URL.
func c2LinkSites(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	writeJSON := func(value any) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(value)
		}
	}
	mux.HandleFunc("GET /article", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(`<html><head><title>Fallback</title>
                    <meta property="og:title" content="An article">
                    <meta property="og:description" content="What it is about.">
                    <meta property="og:image" content="https://cdn.example.com/card.png">
                    </head><body></body></html>`))
	})
	mux.HandleFunc("GET /moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/article", http.StatusTemporaryRedirect)
	})
	mux.Handle("GET /data", writeJSON(map[string]any{"title": "Not a page"}))
	mux.Handle("GET /jack/status/20", writeJSON(map[string]any{"code": 200, "tweet": map[string]any{
		"text":   "just setting up my twttr",
		"author": map[string]any{"name": "jack", "screen_name": "jack", "avatar_url": "https://pbs.twimg.com/a.jpg"},
		"likes":  3,
	}}))
	mux.Handle("GET /oembed", writeJSON(map[string]any{"title": "A video", "author_name": "A channel"}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

// c2Preview is the preview the owner gets for raw.
func (u user) c2Preview(raw string) any {
	u.w.t.Helper()
	return u.must(http.StatusOK, "GET", "/chat/link-preview?url="+url.QueryEscape(raw), nil)["preview"]
}

func TestC2AUrlInAMessageHasAPreviewForMembers(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		base := c2LinkSites(t)
		w, owner := c2World(t, database, func(s *chat.Services) {
			s.LinkPreviews = linkpreview.New(linkpreview.Config{XAPI: base, YoutubeOEmbed: base + "/oembed",
				AllowLocal: true})
		})

		// A page: its Open Graph tags, also behind a redirect.
		article, _ := owner.c2Preview(base + "/article").(map[string]any)
		a1Eq(t, "kind", article["kind"], "link")
		a1Eq(t, "title", article["title"], "An article")
		a1Eq(t, "description", article["description"], "What it is about.")
		a1Eq(t, "image", article["image_url"], "https://cdn.example.com/card.png")
		moved, _ := owner.c2Preview(base + "/moved").(map[string]any)
		a1Eq(t, "moved title", moved["title"], "An article")

		// A post on X comes from the FxTwitter API, a YouTube video from oEmbed.
		post, _ := owner.c2Preview("https://x.com/jack/status/20").(map[string]any)
		a1Eq(t, "post kind", post["kind"], "x")
		a1Eq(t, "post text", post["description"], "just setting up my twttr")
		a1Eq(t, "post handle", post["author_handle"], "jack")
		a1Eq(t, "post likes", post["likes"], float64(3))
		video, _ := owner.c2Preview("https://youtu.be/dQw4w9WgXcQ").(map[string]any)
		a1Eq(t, "video kind", video["kind"], "youtube")
		a1Eq(t, "video title", video["title"], "A video")
		a1Eq(t, "video id", video["video_id"], "dQw4w9WgXcQ")
		a1Eq(t, "video image", video["image_url"], "https://i.ytimg.com/vi/dQw4w9WgXcQ/hqdefault.jpg")

		// Nothing to show is an answer, not an error.
		for _, raw := range []string{base + "/data", base + "/missing", "javascript:alert(1)"} {
			if preview := owner.c2Preview(raw); preview != nil {
				t.Fatalf("%s: preview %v", raw, preview)
			}
		}

		// Only members of the workspace can ask.
		w.c2Outsider("outsider").c2Expect(http.StatusNotFound, "", "GET",
			"/chat/link-preview?url=https%3A%2F%2Fexample.com", nil)
		owner.c2Expect(http.StatusBadRequest, "", "GET", "/chat/link-preview", nil)
	})
}

func TestC2TheServerDoesNotReadALocalAddressForAPreview(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		base := c2LinkSites(t)
		_, owner := c2World(t, database, nil)
		for _, raw := range []string{base + "/article", "http://localhost/article"} {
			if preview := owner.c2Preview(raw); preview != nil {
				t.Fatalf("%s: preview %v", raw, preview)
			}
		}
	})
}

// c2ImageHost serves the images of the proxy test (serve_images) and returns its address (127.0.0.1:port).
func c2ImageHost(t *testing.T) string {
	t.Helper()
	mux := http.NewServeMux()
	serve := func(contentType string, body []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Write(body)
		}
	}
	mux.Handle("GET /a.png", serve("image/png", c2PNG))
	mux.Handle("GET /icon.svg", serve("image/svg+xml",
		[]byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)))
	mux.Handle("GET /page", serve("text/html", []byte("<html>hi</html>")))
	mux.Handle("GET /big.png", serve("image/png", c2Concat(c2PNG, make([]byte, 6*1024*1024-len(c2PNG)))))
	mux.HandleFunc("GET /to-localhost", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:9/a.png", http.StatusSeeOther)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func TestC2AnOutsideImageLoadsThroughOrbitForASignedInUserOnly(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		host := c2ImageHost(t)
		port := host[strings.LastIndexByte(host, ':')+1:]
		w, owner := c2World(t, database, func(s *chat.Services) {
			s.ImageProxy = imageproxy.WithTestHosts(map[string]string{"images.test": host})
		})
		image := func(path string) string { return "http://images.test:" + port + path }
		get := func(u user, raw string) (int, http.Header, []byte) {
			t.Helper()
			return u.c2Get("/api/v1/image?u=" + url.QueryEscape(raw))
		}

		status, header, body := get(owner, image("/a.png"))
		a1Eq(t, "status", status, http.StatusOK)
		if !bytes.Equal(body, c2PNG) {
			t.Fatalf("bytes %q", body)
		}
		a1Eq(t, "type", header.Get("Content-Type"), "image/png")
		a1Eq(t, "nosniff", header.Get("X-Content-Type-Options"), "nosniff")
		a1Eq(t, "csp", header.Get("Content-Security-Policy"), "default-src 'none'; sandbox")
		a1Eq(t, "cache", header.Get("Cache-Control"), "private, max-age=86400")

		// Without a session the route is not a proxy for anyone.
		status, _, _ = get(user{w: w}, image("/a.png"))
		a1Eq(t, "no session", status, http.StatusUnauthorized)

		// A target on the server's own network, also after a redirect, is refused with the same answer as a
		// failed fetch, so the status does not tell which host names are private. Only real PNG, JPEG, GIF, WebP
		// and AVIF bytes, up to 5 MB.
		for _, raw := range []string{
			"http://" + host + "/a.png",
			"http://169.254.169.254/latest/meta-data/",
			"file:///etc/passwd",
			image("/to-localhost"),
			image("/icon.svg"), image("/page"), image("/big.png"), image("/missing.png"),
		} {
			status, _, _ := get(owner, raw)
			a1Eq(t, raw, status, http.StatusBadGateway)
		}
	})
}
