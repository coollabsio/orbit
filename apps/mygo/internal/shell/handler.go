// Package shell serves Orbit's web app (apps/web) to the app's web view, and forwards its API calls to the Orbit
// server the user chose.
//
// The page loads from a loopback origin (http://127.0.0.1:<port>) that only the app's web view can use: the first
// URL carries a secret of this launch, which becomes an HttpOnly cookie, and every other request needs it. Thus the
// page reaches /api and its WebSockets on its own origin, as on the web, and apps/web needs no API base URL.
//
// Towards the server the shell is a native client, as the Expo app is: it sends no Origin and no cookie, signs in
// with the server's native sign-in (which answers with a `session_token` instead of a cookie), keeps the token in
// the system's keychain and adds it as a bearer token to every API call. So the server's ORBIT_PUBLIC_ORIGIN check
// needs no change, and the page never sees the token.
package shell

import (
	"bytes"
	"crypto/subtle"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// Tokens holds the session token of the server the app uses.
type Tokens interface {
	Token() string
	SetToken(token string)
}

// Options configure the handler.
type Options struct {
	// Host is the page's host, "127.0.0.1:<port>". Requests for another host are refused (DNS rebinding).
	Host string
	// Secret is this launch's secret: StartURL carries it, and the cookie it becomes lets the page in.
	Secret string
	// Frontend is the built apps/web (its dist directory).
	Frontend fs.FS
	// Server is the origin of the Orbit server, e.g. https://app.orbit.so.
	Server func() string
	// SetServer saves a new server; the session of the old one ends.
	SetServer func(server string) error
	// Probe checks that a server the user typed is an Orbit server.
	Probe  func(r *http.Request, server string) error
	Tokens Tokens
	// Transport reaches the server (tests replace it).
	Transport http.RoundTripper
}

const (
	cookieName = "orbit_app"
	// StartPath turns the launch secret into the page's cookie.
	StartPath = "/__orbit/start"
	// ServerPath is the shell's own page to choose the server.
	ServerPath = "/__orbit/server"
)

// Origin is the page's origin.
func (o *Options) Origin() string { return "http://" + o.Host }

// StartURL is the first URL of the web view: it lets the page in, then shows path.
func (o *Options) StartURL(path string) string {
	return o.Origin() + StartPath + "?" + url.Values{"k": {o.Secret}, "to": {LocalPath(path)}}.Encode()
}

// LocalPath keeps a path of the page's own origin, and turns anything else into "/".
func LocalPath(p string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") || strings.ContainsAny(p, "\t\r\n") {
		return "/"
	}
	u, err := url.Parse(p)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return p
}

// AuthCallback is where the system's browser sends the user back after a provider or passkey sign-in, with a
// one-time handoff that only the page that started can trade (the server's identity.AppRedirect).
const AuthCallback = "orbit://auth/callback"

// DeepLinkPath is the page's path for an orbit:// URL: the auth callback becomes the web app's /login/callback with
// the handoff in the fragment (as the server's web redirect puts it), orbit://<path> becomes /<path>. Anything else
// is "".
func DeepLinkPath(u string) string {
	rest, ok := strings.CutPrefix(u, "orbit://")
	if !ok {
		return ""
	}
	if route, query, _ := strings.Cut(rest, "?"); strings.Trim(route, "/") == "auth/callback" {
		query, _, _ = strings.Cut(query, "#")
		return "/login/callback#" + query
	}
	return LocalPath("/" + strings.TrimLeft(rest, "/"))
}

type handler struct {
	o     Options
	proxy *httputil.ReverseProxy
}

// New returns the handler of the page's origin.
func New(o Options) http.Handler {
	h := &handler{o: o}
	h.proxy = &httputil.ReverseProxy{
		Rewrite:        h.rewrite,
		ModifyResponse: h.modifyResponse,
		ErrorHandler:   unreachable,
		Transport:      o.Transport,
	}
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != h.o.Host {
		http.Error(w, "Unknown host.", http.StatusMisdirectedRequest)
		return
	}
	if r.URL.Path == StartPath {
		h.start(w, r)
		return
	}
	if c, err := r.Cookie(cookieName); err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(h.o.Secret)) != 1 {
		http.Error(w, "Open Orbit from the Orbit app.", http.StatusForbidden)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.o.Origin() {
		http.Error(w, "Cross-origin request refused.", http.StatusForbidden)
		return
	}
	switch {
	case r.URL.Path == ServerPath:
		h.serverPage(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		h.proxy.ServeHTTP(w, r)
	default:
		h.frontend(w, r)
	}
}

func (h *handler) start(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("k")), []byte(h.o.Secret)) != 1 {
		http.Error(w, "Open Orbit from the Orbit app.", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: h.o.Secret, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, LocalPath(r.URL.Query().Get("to")), http.StatusSeeOther)
}

// nativeSignIn are the sign-in POSTs the server takes from a native client, without Origin; it answers them with
// a session token instead of a cookie. Keep it the same as isNativeSignIn in server/internal/httpx/security.go.
func nativeSignIn(p string) bool {
	switch p {
	case "/api/v1/auth/login", "/api/v1/auth/login/two-factor", "/api/v1/auth/providers/exchange",
		"/api/v1/auth/providers/link", "/api/v1/auth/passkey/app/start":
		return true
	}
	provider, ok := strings.CutPrefix(p, "/api/v1/auth/providers/")
	if !ok {
		return false
	}
	provider, ok = strings.CutSuffix(provider, "/start")
	if !ok || provider == "" {
		return false
	}
	for i := 0; i < len(provider); i++ {
		if provider[i] < 'a' || provider[i] > 'z' {
			return false
		}
	}
	return true
}

func (h *handler) rewrite(pr *httputil.ProxyRequest) {
	server, _ := url.Parse(h.o.Server())
	pr.SetURL(server)
	out := pr.Out
	out.Header.Del("Cookie")
	out.Header.Del("Referer")
	out.Header.Del("Authorization")
	out.Header.Del("Origin")
	if out.Method == http.MethodPost && strings.HasPrefix(out.URL.Path, "/api/v1/auth/") {
		out.Header.Del("Accept-Encoding") // takeToken reads the answer
	}
	if token := h.o.Tokens.Token(); token != "" {
		out.Header.Set("Authorization", "Bearer "+token)
		return
	}
	// Signed out, the server takes only sign-in POSTs from a native client. Other POSTs of the signed-out pages
	// (sign-up, recovery, accepting an invitation) go as from the server's own origin: the proxy forwards no
	// cookie, so the Origin check that guards cookies has nothing to protect here.
	if !safeMethod(out.Method) && !nativeSignIn(out.URL.Path) {
		out.Header.Set("Origin", h.o.Server())
	}
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

func (h *handler) modifyResponse(resp *http.Response) error {
	resp.Header.Del("Set-Cookie")
	req := resp.Request
	switch {
	case req.Method == http.MethodPost && strings.HasPrefix(req.URL.Path, "/api/v1/auth/") && resp.StatusCode == http.StatusOK &&
		strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json"):
		return h.takeToken(resp)
	case req.Method == http.MethodPost && req.URL.Path == "/api/v1/auth/logout" && resp.StatusCode < 500:
		h.o.Tokens.SetToken("")
	case req.Method == http.MethodGet && req.URL.Path == "/api/v1/auth/me" && resp.StatusCode == http.StatusUnauthorized:
		h.o.Tokens.SetToken("")
	}
	return nil
}

// takeToken keeps the session token of a sign-in answer and leaves it out of what the page reads.
func (h *handler) takeToken(resp *http.Response) error {
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return err
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(data, &body) == nil {
		var token string
		if raw, ok := body["session_token"]; ok && json.Unmarshal(raw, &token) == nil && token != "" {
			h.o.Tokens.SetToken(token)
			delete(body, "session_token")
			if out, err := json.Marshal(body); err == nil {
				data = out
			}
		}
	}
	resp.Body = io.NopCloser(bytes.NewReader(data))
	resp.ContentLength = int64(len(data))
	resp.Header.Set("Content-Length", strconv.Itoa(len(data)))
	return nil
}

func unreachable(w http.ResponseWriter, _ *http.Request, _ error) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(Problem{Status: http.StatusBadGateway, Code: "server_unreachable", Title: "The Orbit server could not be reached."})
}

// frontend serves apps/web's files; a path without an extension that matches no file is a route of the web app
// and gets index.html.
func (h *handler) frontend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	if _, err := fs.Stat(h.o.Frontend, "index.html"); err != nil {
		http.Error(w, "This build of Orbit has no web app: build apps/web before the app (see apps/mygo/README.md).", http.StatusServiceUnavailable)
		return
	}
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	if st, err := fs.Stat(h.o.Frontend, name); err != nil || st.IsDir() {
		if path.Ext(name) != "" {
			http.NotFound(w, r)
			return
		}
		name = "index.html"
	}
	if name == "index.html" {
		h.index(w, r)
		return
	}
	if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeFileFS(w, r, h.o.Frontend, name)
}

// ServerMeta names the meta tag of index.html that tells the page the server's origin, which links it copies or
// shares use (apps/web/src/lib/orbitApp.ts).
const ServerMeta = "orbit-app-server"

// index is index.html with the server's origin in a meta tag.
func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	page, err := fs.ReadFile(h.o.Frontend, "index.html")
	if err != nil {
		http.Error(w, "The web app could not be read.", http.StatusInternalServerError)
		return
	}
	meta := `<meta name="` + ServerMeta + `" content="` + html.EscapeString(h.o.Server()) + `" />`
	page = bytes.Replace(page, []byte("</head>"), []byte(meta+"</head>"), 1)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(page)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(page)
	}
}
