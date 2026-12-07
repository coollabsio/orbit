package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Axum (matchit) matches a path as it is: no cleaning, no redirect. A parameter matches an empty middle segment,
// "." and "..", never an empty last one.
func TestRouterMatchesUncleanPathsAsAxum(t *testing.T) {
	r := NewRouter()
	show := func(name string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Write([]byte(name + ":" + req.PathValue("id")))
		})
	}
	r.HandleHTTP("GET /a/{id}/b", show("param"), true)
	r.HandleHTTP("GET /a/{id}", show("last"), true)
	r.HandleHTTP("GET /a/c/b", show("static"), true)
	r.Fallback(show("fallback"))
	for path, want := range map[string]string{
		"/a//b":       "param:",
		"/a/./b":      "param:.",
		"/a/../b":     "param:..",
		"/a/c/b":      "static:",
		"/a/.":        "last:.",
		"/a/":         "fallback:",
		"/a/c//b":     "fallback:",
		"//a/c/b":     "fallback:",
		"/x/./y":      "fallback:",
		"/a/%2e%2e/b": "param:..",
	} {
		req := httptest.NewRequest(http.MethodGet, "http://orbit.test"+path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("%s: %d %q, want %q", path, w.Code, w.Body.String(), want)
		}
	}
}
