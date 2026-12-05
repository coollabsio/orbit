package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// Routes that ServeMux calls conflicting are both served: a static segment beats a parameter at the first place
// the two routes differ.
func TestStaticSegmentsWinOverParametersLikeAxum(t *testing.T) {
	r := NewRouter()
	r.Fallback(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	answer := func(name string) Handler {
		return func(c *Ctx) error {
			_, _ = c.W.Write([]byte(name + ":" + c.Path("page_id") + ":" + c.Path("version_id")))
			return nil
		}
	}
	r.Handle("GET /pages/{page_id}/versions", answer("versions"))
	r.Handle("GET /pages/trash/{page_id}", answer("trash"))
	r.Handle("GET /pages/{page_id}/versions/{version_id}", answer("version"))
	r.Handle("POST /pages/favorites/{page_id}/move", answer("favorite"))
	r.Handle("DELETE /pages/{page_id}", answer("page"))
	cases := []struct{ method, path, want string }{
		{"GET", "/pages/abc/versions", "versions:abc:"},
		{"GET", "/pages/trash/abc", "trash:abc:"},
		{"GET", "/pages/trash/versions", "trash:versions:"},
		{"GET", "/pages/a%20b/versions", "versions:a b:"},
		{"GET", "/pages/abc/versions/v1", "version:abc:v1"},
		{"POST", "/pages/favorites/versions/move", "favorite:versions:"},
		{"GET", "/pages/favorites/versions/v1", "version:favorites:v1"},
		// net/http's server drops the body of a HEAD answer.
		{"HEAD", "/pages/trash/abc", "trash:abc:"},
		{"DELETE", "/pages/trash", "page:trash:"},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(c.method, c.path, nil))
		if w.Code != http.StatusOK || w.Body.String() != c.want {
			t.Errorf("%s %s: %d %q, want %q", c.method, c.path, w.Code, w.Body.String(), c.want)
		}
	}
	w := httptest.NewRecorder()
	r.WithAllow(r).ServeHTTP(w, httptest.NewRequest("POST", "/pages/trash/abc", nil))
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET,HEAD" {
		t.Errorf("POST trash: %d allow %q", w.Code, w.Header().Get("Allow"))
	}
}

// gorilla writes the 101 on the hijacked connection itself; with UpgradeHeader it carries the platform's headers.
func TestWebSocketUpgradeCarriesThePlatformHeaders(t *testing.T) {
	metrics := &Metrics{}
	server := httptest.NewServer(metrics.Instrument(Platform(PlatformOptions{PublicOrigin: testOrigin},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			socket, err := upgrader.Upgrade(w, r, UpgradeHeader(w))
			if err != nil {
				return
			}
			_ = socket.Close()
		}))))
	defer server.Close()
	socket, response, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/socket",
		http.Header{"Authorization": {"Bearer t"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = socket.Close()
	for _, name := range []string{"X-Request-Id", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy",
		"Content-Security-Policy"} {
		if response.Header.Get(name) == "" {
			t.Errorf("101 lacks %s: %v", name, response.Header)
		}
	}
}
