// Package webapp serves the embedded web app: it checks the build manifest against the API
// contract and the CSP hash of the inline bootstrap script, serves files with their cache headers, and answers
// every other GET with index.html (single-page app). Unknown /api paths and other methods get route_not_found.
package webapp

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
)

var (
	ErrMissingManifest = errors.New("embedded frontend build manifest is missing")
	ErrInvalidManifest = errors.New("embedded frontend build manifest is invalid")
	ErrMissingIndex    = errors.New("embedded frontend index is missing")
	ErrCSPHashMismatch = errors.New("embedded frontend bootstrap CSP hash does not match index.html")
)

// Assets is a verified web build.
type Assets struct {
	files         fs.FS
	cspScriptHash string
	// FrameSources, when set, gives the extra CSP frame-src origins of the HTML document for a request: the
	// custom pages the signed-in user sees. Set by the custom pages
	// package (D2); an error is logged and the document is served without them.
	FrameSources func(r *http.Request) ([]string, error)
}

// Verified checks the build in files (StaticAssets::verified).
func Verified(files fs.FS, expectedContract string) (*Assets, error) {
	manifestBytes, err := fs.ReadFile(files, "orbit-build.json")
	if err != nil {
		return nil, ErrMissingManifest
	}
	var manifest struct {
		Contract      *string `json:"contract"`
		CSPScriptHash *string `json:"csp_script_hash"`
	}
	if json.Unmarshal(manifestBytes, &manifest) != nil || manifest.Contract == nil || manifest.CSPScriptHash == nil {
		return nil, ErrInvalidManifest
	}
	if *manifest.Contract != expectedContract {
		return nil, fmt.Errorf("embedded frontend expects API contract %s, but server provides %s",
			*manifest.Contract, expectedContract)
	}
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		return nil, ErrMissingIndex
	}
	hash, ok := inlineScriptHash(index)
	if !ok || hash != *manifest.CSPScriptHash {
		return nil, ErrCSPHashMismatch
	}
	return &Assets{files: files, cspScriptHash: hash}, nil
}

// CSPScriptHash is the 'sha256-…' source of the inline bootstrap script.
func (a *Assets) CSPScriptHash() string { return a.cspScriptHash }

func inlineScriptHash(index []byte) (string, bool) {
	text := string(index)
	start := strings.Index(text, "<script>")
	if start < 0 {
		return "", false
	}
	rest := text[start+len("<script>"):]
	end := strings.Index(rest, "</script>")
	if end < 0 {
		return "", false
	}
	sum := sha256.Sum256([]byte(rest[:end]))
	return "sha256-" + base64.StdEncoding.EncodeToString(sum[:]), true
}

// Index serves index.html; the router registers it as GET /.
func (a *Assets) Index() http.Handler { return http.HandlerFunc(a.serveIndex) }

// ServeHTTP is the router's fallback: every path without a route.
func (a *Assets) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/api" || strings.HasPrefix(p, "/api/") || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		notFound(w, r)
		return
	}
	assetPath := strings.TrimLeft(p, "/")
	if assetPath != "" && a.serveFile(w, r, assetPath, strings.HasPrefix(assetPath, "assets/")) {
		return
	}
	if last := assetPath[strings.LastIndex(assetPath, "/")+1:]; strings.Contains(last, ".") {
		notFound(w, r)
		return
	}
	a.serveIndex(w, r)
}

func (a *Assets) serveIndex(w http.ResponseWriter, r *http.Request) {
	if !a.serveFile(w, r, "index.html", false) {
		panic("webapp: verified frontend has no index.html")
	}
}

func (a *Assets) serveFile(w http.ResponseWriter, r *http.Request, name string, immutable bool) bool {
	if !fs.ValidPath(name) {
		return false
	}
	body, err := fs.ReadFile(a.files, name)
	if err != nil {
		return false
	}
	cache := cacheControl(name, immutable)
	contentType := contentTypeOf(name)
	if strings.HasPrefix(contentType, "text/html") && a.FrameSources != nil {
		sources, err := a.FrameSources(r)
		if err != nil {
			slog.Warn("custom page origins for the app document", "error", err, "request_id", httpx.InfoOf(r).RequestID)
		} else {
			httpx.InfoOf(r).FrameSources = sources
		}
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cache)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return true
}

// cacheControl is the `Cache-Control` of an embedded file. The HTML entry points and the manifests name hashed
// assets, so a cached copy would load files that a new deploy removed.
func cacheControl(name string, immutable bool) string {
	switch {
	case name == "index.html" || name == "pdf-embed.html" || name == "orbit-build.json" ||
		name == "manifest.webmanifest":
		return "no-store"
	case immutable:
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=3600"
}

// contentTypes are the types to send where Go's table differs or has none.
var contentTypes = map[string]string{
	".html":        "text/html; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".mjs":         "application/javascript",
	".json":        "application/json",
	".webmanifest": "application/manifest+json",
	".svg":         "image/svg+xml",
	".png":         "image/png",
	".ttf":         "font/ttf",
	".woff":        "application/font-woff",
	".woff2":       "font/woff2",
}

func contentTypeOf(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if t, ok := contentTypes[ext]; ok {
		return t
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

func notFound(w http.ResponseWriter, r *http.Request) {
	httpx.WriteProblem(w, httpx.NewProblem(http.StatusNotFound, "route_not_found", "Route not found",
		"The requested route does not exist.", r.URL.Path, httpx.InfoOf(r).RequestID))
}
