package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestServesFilesAndForwardsTheAPI(t *testing.T) {
	var gotHost, gotPath string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath = r.Host, r.URL.Path
		_, _ = io.WriteString(w, "api")
	}))
	defer api.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("app"), 0o644); err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse(api.URL)
	srv := httptest.NewServer(handler(dir, target))
	defer srv.Close()

	get := func(path string) string {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	if got := get("/"); got != "app" {
		t.Errorf("/ = %q", got)
	}
	if got := get("/api/v1/auth/me"); got != "api" || gotPath != "/api/v1/auth/me" {
		t.Errorf("/api = %q at %q", got, gotPath)
	}
	if want, _ := url.Parse(srv.URL); gotHost != want.Host {
		t.Errorf("forwarded Host = %q, want the proxy's %q", gotHost, want.Host)
	}
}
