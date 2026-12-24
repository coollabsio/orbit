package shell

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

type memTokens struct {
	mu    sync.Mutex
	token string
}

func (m *memTokens) Token() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.token
}

func (m *memTokens) SetToken(t string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.token = t
}

const secretValue = "s3cret"

type fixture struct {
	page     *httptest.Server
	upstream *httptest.Server
	tokens   *memTokens
	server   string
	seen     chan *http.Request
	client   *http.Client
	host     string
}

// newFixture serves the shell on a test server whose upstream records each request and answers with answer.
func newFixture(t *testing.T, frontend fstest.MapFS, answer http.HandlerFunc) *fixture {
	t.Helper()
	f := &fixture{tokens: &memTokens{}, seen: make(chan *http.Request, 10)}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen <- r.Clone(r.Context())
		answer(w, r)
	}))
	t.Cleanup(f.upstream.Close)
	f.server = f.upstream.URL
	var o Options
	f.page = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { New(o).ServeHTTP(w, r) }))
	f.page.Start()
	t.Cleanup(f.page.Close)
	f.host = strings.TrimPrefix(f.page.URL, "http://")
	o = Options{
		Host:      f.host,
		Secret:    secretValue,
		Frontend:  frontend,
		Server:    func() string { return f.server },
		SetServer: func(s string) error { f.server = s; f.tokens.SetToken(""); return nil },
		Probe: func(_ *http.Request, s string) error {
			if s == "https://nope.example" {
				return errors.New("https://nope.example is not an Orbit server.")
			}
			return nil
		},
		Tokens: f.tokens,
	}
	f.client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return f
}

func (f *fixture) do(t *testing.T, method, path string, body io.Reader, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, f.page.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: cookieName, Value: secretValue})
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func read(t *testing.T, resp *http.Response) string {
	t.Helper()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

var web = fstest.MapFS{
	"index.html":       {Data: []byte("<!doctype html><head><title>Orbit</title></head>")},
	"orbit-version":    {Data: []byte("0.6.0\n")},
	"assets/app-1.js":  {Data: []byte("console.log(1)")},
	"orbit-build.json": {Data: []byte(`{"revision":"r1"}`)},
}

func TestStartLetsOnlyTheAppIn(t *testing.T) {
	f := newFixture(t, web, func(http.ResponseWriter, *http.Request) {})

	resp, err := f.client.Get(f.page.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("without the cookie: %d, want 403", resp.StatusCode)
	}
	resp, _ = f.client.Get(f.page.URL + StartPath + "?k=wrong&to=/tasks")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong secret: %d, want 403", resp.StatusCode)
	}

	o := Options{Host: f.host, Secret: secretValue}
	start := o.StartURL("/tasks/GEN-1?x=1")
	resp, err = f.client.Get(start)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/tasks/GEN-1?x=1" {
		t.Fatalf("start: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	cookie := resp.Cookies()
	if len(cookie) != 1 || cookie[0].Value != secretValue || !cookie[0].HttpOnly || cookie[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie = %+v", cookie)
	}
	for _, to := range []string{"//evil.example/x", "https://evil.example", "/\\evil.example"} {
		resp, _ = f.client.Get(f.page.URL + StartPath + "?" + url.Values{"k": {secretValue}, "to": {to}}.Encode())
		if loc := resp.Header.Get("Location"); loc != "/" {
			t.Errorf("start to %q goes to %q, want /", to, loc)
		}
	}
}

func TestRefusesOtherHostsAndOrigins(t *testing.T) {
	f := newFixture(t, web, func(http.ResponseWriter, *http.Request) {})
	req, _ := http.NewRequest(http.MethodGet, f.page.URL+"/", nil)
	req.Host = "attacker.example:80"
	req.AddCookie(&http.Cookie{Name: cookieName, Value: secretValue})
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("other host: %d", resp.StatusCode)
	}
	resp = f.do(t, http.MethodPost, "/api/v1/tasks", strings.NewReader("{}"), map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("other origin: %d", resp.StatusCode)
	}
	if len(f.seen) != 0 {
		t.Fatal("a refused request reached the server")
	}
}

func TestServesTheWebApp(t *testing.T) {
	f := newFixture(t, web, func(http.ResponseWriter, *http.Request) {})
	for path, want := range map[string]string{
		"/":                 "<title>Orbit</title>",
		"/tasks/GEN-1":      "<title>Orbit</title>",
		"/assets/app-1.js":  "console.log(1)",
		"/orbit-build.json": `"r1"`,
	} {
		resp := f.do(t, http.MethodGet, path, nil, nil)
		if body := read(t, resp); resp.StatusCode != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: %d %q", path, resp.StatusCode, body)
		}
	}
	if resp := f.do(t, http.MethodGet, "/assets/missing.js", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("missing asset: %d", resp.StatusCode)
	}

	f.server = `https://orbit.example/"x`
	for _, path := range []string{"/", "/index.html", "/tasks/GEN-1"} {
		resp := f.do(t, http.MethodGet, path, nil, nil)
		want := `<meta name="orbit-app-server" content="https://orbit.example/&#34;x" /></head>`
		if body := read(t, resp); !strings.Contains(body, want) || resp.Header.Get("Cache-Control") != "no-cache" {
			t.Errorf("%s does not name the server: %q", path, body)
		}
	}
	if got := WebVersion(web); got != "0.6.0" {
		t.Errorf("WebVersion = %q", got)
	}
	if got := WebVersion(fstest.MapFS{}); got != "" {
		t.Errorf("WebVersion without the file = %q", got)
	}

	empty := newFixture(t, fstest.MapFS{".gitkeep": {}}, func(http.ResponseWriter, *http.Request) {})
	resp := empty.do(t, http.MethodGet, "/", nil, nil)
	if body := read(t, resp); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "no web app") {
		t.Fatalf("without a build: %d %q", resp.StatusCode, body)
	}
}

func TestSignsInAsANativeClient(t *testing.T) {
	f := newFixture(t, web, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/login":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"user":{"id":"u1"},"session_token":"tok-1"}`))
		case "/api/v1/auth/me":
			http.SetCookie(w, &http.Cookie{Name: "orbit_session", Value: "x"})
			_, _ = w.Write([]byte(`{"id":"u1"}`))
		case "/api/v1/auth/logout":
			w.WriteHeader(http.StatusNoContent)
		}
	})
	page := map[string]string{"Origin": "http://" + f.host, "Cookie": cookieName + "=" + secretValue + "; orbit_session=stale", "Content-Type": "application/json"}

	resp := f.do(t, http.MethodPost, "/api/v1/auth/login", strings.NewReader(`{"email":"a@b.c","password":"p"}`), page)
	body := read(t, resp)
	if resp.StatusCode != http.StatusOK || strings.Contains(body, "tok-1") || !strings.Contains(body, `"u1"`) {
		t.Fatalf("login answer: %d %q", resp.StatusCode, body)
	}
	if f.tokens.Token() != "tok-1" {
		t.Fatalf("token = %q", f.tokens.Token())
	}
	login := <-f.seen
	if login.Header.Get("Origin") != "" || login.Header.Get("Cookie") != "" || login.Header.Get("Authorization") != "" {
		t.Fatalf("login went with Origin %q, Cookie %q, Authorization %q", login.Header.Get("Origin"), login.Header.Get("Cookie"), login.Header.Get("Authorization"))
	}

	resp = f.do(t, http.MethodGet, "/api/v1/auth/me", nil, page)
	if resp.Header.Get("Set-Cookie") != "" {
		t.Fatal("the server's cookie reached the page")
	}
	me := <-f.seen
	if me.Header.Get("Authorization") != "Bearer tok-1" || me.Header.Get("Origin") != "" || me.Header.Get("Cookie") != "" {
		t.Fatalf("me went with Authorization %q, Origin %q, Cookie %q", me.Header.Get("Authorization"), me.Header.Get("Origin"), me.Header.Get("Cookie"))
	}

	f.do(t, http.MethodPost, "/api/v1/auth/logout", nil, page)
	<-f.seen
	if f.tokens.Token() != "" {
		t.Fatal("sign-out kept the token")
	}
}

func TestSignedOutPagesPostAsTheServersOrigin(t *testing.T) {
	f := newFixture(t, web, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	f.do(t, http.MethodPost, "/api/v1/auth/recovery/request", strings.NewReader(`{}`), map[string]string{"Origin": "http://" + f.host})
	if got := (<-f.seen).Header.Get("Origin"); got != f.server {
		t.Fatalf("Origin = %q, want %q", got, f.server)
	}
	f.tokens.SetToken("tok")
	f.do(t, http.MethodPost, "/api/v1/tasks", strings.NewReader(`{}`), nil)
	if r := <-f.seen; r.Header.Get("Origin") != "" || r.Header.Get("Authorization") != "Bearer tok" {
		t.Fatalf("signed in: Origin %q, Authorization %q", r.Header.Get("Origin"), r.Header.Get("Authorization"))
	}
}

func TestExpiredSessionIsForgotten(t *testing.T) {
	f := newFixture(t, web, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	f.tokens.SetToken("old")
	f.do(t, http.MethodGet, "/api/v1/auth/me", nil, nil)
	<-f.seen
	if f.tokens.Token() != "" {
		t.Fatal("a refused token was kept")
	}
}

func TestUnreachableServer(t *testing.T) {
	f := newFixture(t, web, func(http.ResponseWriter, *http.Request) {})
	f.server = "http://127.0.0.1:1"
	resp := f.do(t, http.MethodGet, "/api/v1/auth/me", nil, nil)
	var p Problem
	if resp.StatusCode != http.StatusBadGateway || json.NewDecoder(resp.Body).Decode(&p) != nil || p.Code != "server_unreachable" {
		t.Fatalf("%d %+v", resp.StatusCode, p)
	}
}

func TestWebSocketsPassThrough(t *testing.T) {
	f := newFixture(t, web, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, _ := rw.ReadString('\n')
		_, _ = rw.WriteString("echo " + line)
		_ = rw.Flush()
	})
	f.tokens.SetToken("tok")
	resp := f.do(t, http.MethodGet, "/api/v1/workspaces/w1/events", nil, map[string]string{
		"Origin": "http://" + f.host, "Connection": "Upgrade", "Upgrade": "websocket",
	})
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %d", resp.StatusCode)
	}
	r := <-f.seen
	if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Origin") != "" {
		t.Fatalf("socket went with Authorization %q, Origin %q", r.Header.Get("Authorization"), r.Header.Get("Origin"))
	}
	conn := resp.Body.(io.ReadWriteCloser)
	if _, err := conn.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || line != "echo hello\n" {
		t.Fatalf("echo = %q, %v", line, err)
	}
}

func TestServerPage(t *testing.T) {
	f := newFixture(t, web, func(http.ResponseWriter, *http.Request) {})
	f.tokens.SetToken("tok")
	before := f.server

	resp := f.do(t, http.MethodGet, ServerPath, nil, nil)
	if body := read(t, resp); !strings.Contains(body, before) || !strings.Contains(body, "Use Orbit Cloud") {
		t.Fatalf("page = %q", body)
	}
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://" + f.host}
	resp = f.do(t, http.MethodPost, ServerPath, strings.NewReader("server=nope.example"), form)
	if body := read(t, resp); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "not an Orbit server") || f.server != before {
		t.Fatalf("bad server: %d %q (server %q)", resp.StatusCode, body, f.server)
	}
	resp = f.do(t, http.MethodPost, ServerPath, strings.NewReader("server=Orbit.Example.com/"), form)
	if resp.StatusCode != http.StatusSeeOther || f.server != "https://orbit.example.com" || f.tokens.Token() != "" {
		t.Fatalf("change: %d, server %q, token %q", resp.StatusCode, f.server, f.tokens.Token())
	}
	f.do(t, http.MethodPost, ServerPath, strings.NewReader("server=x&use=cloud"), form)
	if f.server != CloudServer {
		t.Fatalf("cloud: server %q", f.server)
	}
}

func TestNormalizeServer(t *testing.T) {
	for in, want := range map[string]string{
		"orbit.example.com":        "https://orbit.example.com",
		" http://10.0.0.2:18080/ ": "http://10.0.0.2:18080",
		"HTTPS://Orbit.Example":    "https://orbit.example",
	} {
		if got, err := NormalizeServer(in); err != nil || got != want {
			t.Errorf("NormalizeServer(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "https://x.example/path", "https://u:p@x.example", "ftp://x"} {
		if got, err := NormalizeServer(in); err == nil {
			t.Errorf("NormalizeServer(%q) = %q, want an error", in, got)
		}
	}
}

func TestNativeSignInMatchesTheServer(t *testing.T) {
	for p, want := range map[string]bool{
		"/api/v1/auth/login":                  true,
		"/api/v1/auth/login/two-factor":       true,
		"/api/v1/auth/providers/github/start": true,
		"/api/v1/auth/providers/Git/start":    false,
		"/api/v1/auth/register/complete":      false,
	} {
		if nativeSignIn(p) != want {
			t.Errorf("nativeSignIn(%q) = %v", p, !want)
		}
	}
}

func TestDeepLinkPath(t *testing.T) {
	for link, want := range map[string]string{
		"orbit://auth/callback?handoff=a%2Bb&return_to=%2Ftasks": "/login/callback#handoff=a%2Bb&return_to=%2Ftasks",
		"orbit:///auth/callback?handoff=h#x":                     "/login/callback#handoff=h",
		"orbit://auth/callback":                                  "/login/callback#",
		"orbit://tasks/GEN-1":                                    "/tasks/GEN-1",
		"orbit:////evil.example/x":                               "/evil.example/x",
		"https://orbit.example/tasks":                            "",
	} {
		if got := DeepLinkPath(link); got != want {
			t.Errorf("DeepLinkPath(%q) = %q, want %q", link, got, want)
		}
	}
}
