package httpx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

const testOrigin = "https://orbit.test"

func serve(t *testing.T, handler http.Handler, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, r)
	return recorder
}

func problemOf(t *testing.T, recorder *httptest.ResponseRecorder) Problem {
	t.Helper()
	if got := recorder.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Fatalf("content type %q, body %s", got, recorder.Body)
	}
	var problem Problem
	if err := json.Unmarshal(recorder.Body.Bytes(), &problem); err != nil {
		t.Fatal(err)
	}
	return problem
}

func assertSecurityHeaders(t *testing.T, header http.Header) {
	t.Helper()
	for _, name := range []string{"X-Request-Id", "Content-Security-Policy", "X-Content-Type-Options",
		"X-Frame-Options", "Cross-Origin-Opener-Policy", "Referrer-Policy", "Permissions-Policy"} {
		if header.Get(name) == "" {
			t.Errorf("missing %s", name)
		}
	}
}

var ok204 = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

func TestTrustedProxyHeaders(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("::ffff:172.16.0.0/108")}
	var got *RequestInfo
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin, TrustedProxies: proxies},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = InfoOf(r)
			for _, name := range []string{"X-Forwarded-For", "X-Forwarded-Proto", "X-Request-Id"} {
				if r.Header.Get(name) != "" {
					t.Errorf("%s reached the handler", name)
				}
			}
		}))
	for _, tc := range []struct {
		name, peer string
		headers    [][2]string
		status     int
		client     string
		secure     bool
		requestID  string
	}{
		{name: "untrusted peer ignores the headers", peer: "203.0.113.9:1",
			headers: [][2]string{{"X-Forwarded-For", "garbage"}, {"X-Forwarded-Proto", "https"}, {"X-Request-Id", "abc"}},
			status:  200, client: "203.0.113.9"},
		{name: "rightmost untrusted hop", peer: "10.0.0.1:1",
			headers: [][2]string{{"X-Forwarded-For", "198.51.100.1, 198.51.100.2"}, {"X-Forwarded-For", "10.1.1.1"},
				{"X-Forwarded-Proto", "https"}, {"X-Request-Id", "req-1"}},
			status: 200, client: "198.51.100.2", secure: true, requestID: "req-1"},
		{name: "all hops trusted: the first", peer: "10.0.0.1:1",
			headers: [][2]string{{"X-Forwarded-For", "10.9.9.9, 10.1.1.1"}}, status: 200, client: "10.9.9.9"},
		{name: "mapped peer and hop in a mapped network", peer: "[::ffff:172.16.0.5]:1",
			headers: [][2]string{{"X-Forwarded-For", "::ffff:198.51.100.7, ::ffff:172.16.0.6"}},
			status:  200, client: "198.51.100.7"},
		{name: "a request ID Orbit cannot use is replaced", peer: "10.0.0.1:1",
			headers: [][2]string{{"X-Request-Id", "has space"}}, status: 200, client: "10.0.0.1"},
		{name: "invalid hop", peer: "10.0.0.1:1", headers: [][2]string{{"X-Forwarded-For", "1.2.3.4,"}}, status: 400},
		{name: "zone in hop", peer: "10.0.0.1:1", headers: [][2]string{{"X-Forwarded-For", "fe80::1%eth0"}}, status: 400},
		{name: "conflicting proto", peer: "10.0.0.1:1",
			headers: [][2]string{{"X-Forwarded-Proto", "https"}, {"X-Forwarded-Proto", "http"}}, status: 400},
		{name: "unknown proto", peer: "10.0.0.1:1", headers: [][2]string{{"X-Forwarded-Proto", "HTTPS"}}, status: 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got = nil
			r := httptest.NewRequest(http.MethodGet, "/x", nil)
			r.RemoteAddr = tc.peer
			for _, header := range tc.headers {
				r.Header.Add(header[0], header[1])
			}
			recorder := serve(t, handler, r)
			if recorder.Code != tc.status {
				t.Fatalf("status %d", recorder.Code)
			}
			if tc.status == 400 {
				if problem := problemOf(t, recorder); problem.Code != "invalid_proxy_headers" {
					t.Fatalf("code %s", problem.Code)
				}
				assertSecurityHeaders(t, recorder.Header())
				return
			}
			if got.ClientIP.String() != tc.client || got.Secure != tc.secure {
				t.Fatalf("client %s secure %v", got.ClientIP, got.Secure)
			}
			if tc.requestID != "" && got.RequestID != tc.requestID {
				t.Fatalf("request ID %q", got.RequestID)
			}
			if tc.requestID == "" && len(got.RequestID) != 36 {
				t.Fatalf("request ID %q is not a generated one", got.RequestID)
			}
			if recorder.Header().Get("X-Request-Id") != got.RequestID {
				t.Fatal("response request ID differs")
			}
			if hsts := recorder.Header().Get("Strict-Transport-Security"); (hsts != "") != tc.secure {
				t.Fatalf("hsts %q", hsts)
			}
		})
	}
}

func TestOriginPolicy(t *testing.T) {
	policy := originPolicy{allowedOrigin: testOrigin}
	collab := "/api/v1/workspaces/w/pages/p/collab"
	for _, tc := range []struct {
		method, target string
		headers        [][2]string
		want           bool
	}{
		{"GET", "/api/v1/tasks", nil, true},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Origin", testOrigin}}, true},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Origin", testOrigin + "/"}}, false},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Origin", testOrigin}, {"Origin", testOrigin}}, false},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Origin", "https://evil.example"}}, false},
		{"POST", "/api/v1/mail/inbound/postshiba/x", nil, true},
		{"POST", "/api/v1/hooks/chat/a/b", nil, true},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Authorization", "Bearer secret"}}, true},
		{"GET", "/api/v1/live", [][2]string{{"Authorization", "bearer secret"}, {"Upgrade", "websocket"}}, true},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Authorization", "Bearer s"}, {"Cookie", "a=b"}}, false},
		{"POST", "/api/v1/workspaces/w/tasks", [][2]string{{"Authorization", "Basic abc"}}, false},
		{"POST", "/api/v1/auth/login", nil, true},
		{"POST", "/api/v1/auth/providers/google/start", nil, true},
		{"POST", "/api/v1/auth/providers/Google/start", nil, false},
		{"POST", "/api/v1/auth/login", [][2]string{{"Cookie", "s=1"}}, false},
		{"POST", "/api/v1/auth/recovery/request", nil, false},
		{"POST", "/mcp", [][2]string{{"Cookie", "s=1"}}, true},
		{"GET", collab + "?v=1&ticket=t", [][2]string{{"Upgrade", "websocket"}, {"Origin", "https://evil.example"}}, true},
		{"GET", collab + "?v=1&ticket=t", [][2]string{{"Upgrade", "websocket"}}, true},
		{"GET", collab + "?v=1&xticket=t", [][2]string{{"Upgrade", "websocket"}, {"Origin", "https://evil.example"}}, false},
		{"GET", collab + "?ticket=t", [][2]string{{"Upgrade", "websocket"}, {"Origin", "https://e.example"}, {"Cookie", "s=1"}}, false},
		{"GET", "/api/v1/live?ticket=t", [][2]string{{"Upgrade", "websocket"}, {"Origin", "https://evil.example"}}, false},
	} {
		r := httptest.NewRequest(tc.method, tc.target, nil)
		for _, header := range tc.headers {
			r.Header.Add(header[0], header[1])
		}
		if got := policy.permits(r.Method, rawPath(r), r.URL.RawQuery, r.Header); got != tc.want {
			t.Errorf("%s %s %v: %v", tc.method, tc.target, tc.headers, got)
		}
	}
}

func TestValidHTTPOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://orbit.test": true, "http://127.0.0.1:18888": true, "HTTPS://Orbit.test/": true,
		"http://[::1]:8080": true, "https://h:+80": true, "https://h:65535": true,
		"null": false, "file://": false, "https://": false, "https://h:": false, "https://h:65536": false,
		"https://u@h": false, "https://h/x": false, "https://h?": false, "https://h:1:2": false,
		"https://h%41": false, "https://[::1": false, "ws://h": false,
	} {
		if got := isValidHTTPOrigin(origin); got != want {
			t.Errorf("%q: %v", origin, got)
		}
	}
}

func TestRefusalsKeepTheirOrderAndHeaders(t *testing.T) {
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin, ContractID: "orbit-api-v1",
		RequireSecureTransport: true, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, ok204)
	request := func(method, target string, headers ...string) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		r.RemoteAddr = "10.0.0.1:1"
		r.Header.Set("X-Forwarded-Proto", "https")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Set(headers[i], headers[i+1])
		}
		return r
	}
	plain := request("GET", "/api/v1/tasks", "X-Forwarded-Proto", "http")
	for _, tc := range []struct {
		r      *http.Request
		status int
		code   string
	}{
		{plain, 400, "https_required"},
		{request("GET", "/health/ready", "X-Forwarded-Proto", "http"), 204, ""},
		{request("GET", "/.well-known/acme-challenge/t", "X-Forwarded-Proto", "http"), 204, ""},
		// Origin before contract.
		{request("POST", "/api/v1/x", "Origin", "https://evil.example", "X-Orbit-Contract", "old"), 403, "origin_forbidden"},
		{request("GET", "/api/v1/x", "X-Orbit-Contract", "old"), 409, "contract_mismatch"},
		{request("GET", "/api/v1/x", "X-Orbit-Contract", "orbit-api-v1"), 204, ""},
		{request("GET", "/"+strings.Repeat("a", 8*1024)), 413, "request_too_large"},
	} {
		recorder := serve(t, handler, tc.r)
		if recorder.Code != tc.status {
			t.Fatalf("%s: status %d", tc.r.URL, recorder.Code)
		}
		assertSecurityHeaders(t, recorder.Header())
		if tc.code != "" {
			problem := problemOf(t, recorder)
			if problem.Code != tc.code || problem.RequestID != recorder.Header().Get("X-Request-Id") ||
				problem.Instance != tc.r.URL.Path {
				t.Fatalf("problem %+v", problem)
			}
		}
	}
	// https_required is sent as not secure: no HSTS; the others are secure.
	if serve(t, handler, plain).Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS on https_required")
	}
}

func TestRateLimitRefusalAndWorkspaceCharge(t *testing.T) {
	limits := config.Default().RateLimits
	limits.GeneralPerMinute, limits.WorkspaceMultiplier = 2, 1
	status := http.StatusUnauthorized
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin, RateLimits: limits, SessionCookie: "session"},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
	call := func(host int, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/v1/workspaces/w1/tasks", nil)
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1", host)
		r.Header.Set("Cookie", "theme=dark; session="+token)
		return serve(t, handler, r)
	}
	// Refused credentials (401) never charge the workspace.
	for host := range 5 {
		if code := call(host, fmt.Sprintf("made-up-%d", host)).Code; code != 401 {
			t.Fatalf("status %d", code)
		}
	}
	status = http.StatusOK
	for host := 10; host < 12; host++ {
		if code := call(host, fmt.Sprintf("member-%d", host)).Code; code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	refused := call(20, "member-20")
	if refused.Code != 429 || problemOf(t, refused).Code != "rate_limit_exceeded" {
		t.Fatalf("status %d", refused.Code)
	}
	assertSecurityHeaders(t, refused.Header())
	var seconds int
	if _, err := fmt.Sscan(refused.Header().Get("Retry-After"), &seconds); err != nil || seconds < 1 || seconds > 60 {
		t.Fatalf("Retry-After %q", refused.Header().Get("Retry-After"))
	}
}

func TestRateLimitAggregatesIPv6ByNetworkAndChatHasThreeTimesTheBudget(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{GeneralPerMinute: 1}, "", nil)
	ctx := context.Background()
	check := func(ip, path string) bool {
		_, _, refused := limiter.check(ctx, netip.MustParseAddr(ip), "GET", path, http.Header{})
		return !refused
	}
	if !check("2001:db8:1:2::1", "/api/v1/tasks") || check("2001:db8:1:2::2", "/api/v1/tasks") {
		t.Fatal("IPv6 /64 is not one client")
	}
	chat := "/api/v1/workspaces/w/chat/conversations/c/read"
	for range 3 {
		if !check("192.0.2.1", chat) {
			t.Fatal("chat refused early")
		}
	}
	if check("192.0.2.1", chat) || !check("192.0.2.1", "/api/v1/workspaces/w/tasks") {
		t.Fatal("chat budget")
	}
}

func TestLocalTableForgetsItsQuieterHalf(t *testing.T) {
	limiter := newRateLimiter(config.RateLimitConfig{}, "", nil)
	key := func(host uint32) limitKey {
		return limitKey{subject{kind: subjectIP, ip: netip.AddrFrom4([4]byte{byte(host >> 24), byte(host >> 16),
			byte(host >> 8), byte(host)})}, classGeneral}
	}
	for host := range uint32(maxLocalEntries) {
		limiter.countLocal(key(host), 10, 1)
		if host%2 == 0 {
			limiter.countLocal(key(host), 10, 1)
		}
	}
	if !limiter.countLocal(key(1<<31), 10, 1) {
		t.Fatal("a new subject was refused")
	}
	if len(limiter.local) != maxLocalEntries/2+1 {
		t.Fatalf("%d entries", len(limiter.local))
	}
	for host := uint32(0); host < maxLocalEntries; host += 2 {
		if _, ok := limiter.local[key(host)]; !ok {
			t.Fatalf("busy subject %d forgotten", host)
		}
	}
}

func TestSharedRateLimitsHoldForEveryServer(t *testing.T) {
	database, err := db.Open(context.Background(), db.NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if _, err := database.Pool().Exec(`CREATE TABLE rate_limit_windows (bucket TEXT NOT NULL,
		window_minute INTEGER NOT NULL, hits INTEGER NOT NULL, PRIMARY KEY (bucket, window_minute))`); err != nil {
		t.Fatal(err)
	}
	limits := config.RateLimitConfig{RecoveryPerMinute: 2, GeneralPerMinute: 1}
	one, two := newRateLimiter(limits, "", database), newRateLimiter(limits, "", database)
	ctx, client := context.Background(), netip.MustParseAddr("192.0.2.1")
	permits := func(l *rateLimiter, method, path string) bool {
		_, _, refused := l.check(ctx, client, method, path, http.Header{})
		return !refused
	}
	recovery := "/api/v1/auth/recovery/request"
	if !permits(one, "POST", recovery) || !permits(two, "POST", recovery) || permits(one, "POST", recovery) ||
		permits(two, "POST", recovery) {
		t.Fatal("recovery is not counted across servers")
	}
	if !permits(one, "GET", "/api/v1/tasks") || !permits(two, "GET", "/api/v1/tasks") {
		t.Fatal("general is not counted on each server")
	}
}

func TestA500AlwaysHasTheGenericBody(t *testing.T) {
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			InfoOf(r).Cause = "database exploded"
			InfoOf(r).FrameSources = []string{"https://grafana.example.com"}
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Secret", "1")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("panic: secret stack"))
		}))
	recorder := serve(t, handler, httptest.NewRequest("GET", "/api/v1/x", nil))
	problem := problemOf(t, recorder)
	want := InternalProblem("/api/v1/x", recorder.Header().Get("X-Request-Id"))
	if recorder.Code != 500 || !reflect.DeepEqual(problem, want) || recorder.Header().Get("X-Secret") != "" {
		t.Fatalf("%d %+v %v", recorder.Code, problem, recorder.Header())
	}
	assertSecurityHeaders(t, recorder.Header())
	if strings.Contains(recorder.Header().Get("Content-Security-Policy"), "grafana") {
		t.Fatal("the replaced response kept the handler's frame sources")
	}
}

func TestHandlerHeadersAndFrameSources(t *testing.T) {
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin, CSPScriptHash: "sha256-abc",
		CSPFrameSources: []string{"https://mail.orbit.test"}},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			InfoOf(r).FrameSources = []string{"https://Grafana.example.com/", "http://bad.example"}
			if r.URL.Path == "/mail" {
				w.Header().Set("Content-Security-Policy", "sandbox")
			}
			_, _ = w.Write([]byte("hello"))
		}))
	recorder := serve(t, handler, httptest.NewRequest("GET", "/doc", nil))
	csp := recorder.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'wasm-unsafe-eval' 'sha256-abc'; ") ||
		!strings.Contains(csp, "frame-src 'self' https://mail.orbit.test https://grafana.example.com blob: ") ||
		strings.Contains(csp, "bad.example") || recorder.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("csp %q", csp)
	}
	if _, ok := recorder.Header()["Content-Type"]; ok && recorder.Header().Get("Content-Type") != "" {
		t.Fatalf("content type was sniffed: %q", recorder.Header().Get("Content-Type"))
	}
	mail := serve(t, handler, httptest.NewRequest("GET", "/mail", nil))
	if mail.Header().Get("Content-Security-Policy") != "sandbox" || mail.Header().Get("X-Frame-Options") != "" {
		t.Fatalf("handler policy %v", mail.Header())
	}
}

func TestRequestTimeout(t *testing.T) {
	limits := DefaultLimits()
	limits.RequestTimeout = 50 * time.Millisecond
	finished := make(chan error, 1)
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin, Limits: limits},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
			w.WriteHeader(http.StatusInternalServerError)
			_, err := w.Write([]byte("late"))
			finished <- err
		}))
	recorder := serve(t, handler, httptest.NewRequest("GET", "/slow", nil))
	if recorder.Code != 408 || problemOf(t, recorder).Code != "request_timeout" {
		t.Fatalf("status %d", recorder.Code)
	}
	assertSecurityHeaders(t, recorder.Header())
	if err := <-finished; !errors.Is(err, http.ErrHandlerTimeout) {
		t.Fatalf("late write: %v", err)
	}
	// Uploads and sockets have no timeout.
	for _, header := range [][2]string{{"Content-Type", "multipart/form-data; boundary=x"}, {"Upgrade", "websocket"}} {
		r := httptest.NewRequest("POST", "/api/v1/workspaces/w/chat/files", nil)
		r.Header.Set(header[0], header[1])
		if limits.requestTimeout(r, rawPath(r)) != 0 {
			t.Fatalf("%v has a timeout", header)
		}
	}
}

func TestBodyLimits(t *testing.T) {
	const mib = 1024 * 1024
	limits := DefaultLimits()
	limits.MaxBodyBytes = 100 * mib
	limits.LargeUpload = &LargeUpload{PathSuffix: "/imports/orbit/upload", MaxBytes: 5 * 1024 * mib}
	multipart := "multipart/form-data; boundary=x"
	archive := "/api/v1/workspaces/w/imports/orbit/upload"
	for _, tc := range []struct {
		path, contentType string
		length            int64
		tooLarge          bool
	}{
		{"/api/v1/x", "application/json", 3 * mib, true},
		{"/api/v1/x", "application/json", 1024, false},
		{"/api/v1/x", multipart, 3 * mib, false},
		{"/api/v1/x", " Multipart/Form-Data; boundary=x", 3 * mib, false},
		{"/api/v1/x", multipart, 200 * mib, true},
		{archive, multipart, 200 * mib, false},
		{archive, multipart, 5*1024*mib + 1, true},
		{archive, "application/json", 3 * mib, true},
	} {
		r := httptest.NewRequest("POST", tc.path, nil)
		r.Header.Set("Content-Type", tc.contentType)
		r.ContentLength = tc.length
		if got := limits.requestIsTooLarge(r, tc.path); got != tc.tooLarge {
			t.Errorf("%s %s %d: %v", tc.path, tc.contentType, tc.length, got)
		}
	}
	// The body itself is limited too: a chunked body over the JSON limit fails to read.
	handler := Platform(PlatformOptions{PublicOrigin: testOrigin},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, err := io.ReadAll(r.Body)
			var tooLarge *http.MaxBytesError
			if !errors.As(err, &tooLarge) {
				t.Errorf("read: %v", err)
			}
		}))
	r := httptest.NewRequest("POST", "/api/v1/x", strings.NewReader(strings.Repeat("a", 2*mib+1)))
	r.ContentLength = -1
	r.Header.Set("Authorization", "Bearer t")
	serve(t, handler, r)
}

func TestFlushAndHijackGoThroughTheWrappers(t *testing.T) {
	metrics := &Metrics{}
	server := httptest.NewServer(metrics.Instrument(Platform(PlatformOptions{PublicOrigin: testOrigin},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/stream" {
				_, _ = w.Write([]byte("first\n"))
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				return
			}
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n")
			_ = rw.Flush()
		}))))
	defer server.Close()
	response, err := http.Get(server.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(response.Body).ReadString('\n')
	response.Body.Close()
	// No Content-Type is sent when the handler sets none; net/http would sniff text/plain.
	if _, sniffed := response.Header["Content-Type"]; sniffed || line != "first\n" ||
		response.Header.Get("X-Request-Id") == "" {
		t.Fatalf("stream %q %v", line, response.Header)
	}
	r, _ := http.NewRequest("GET", server.URL+"/socket", nil)
	r.Header.Set("Upgrade", "x")
	r.Header.Set("Authorization", "Bearer t")
	r.Header.Set("Connection", "Upgrade")
	upgraded, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	upgraded.Body.Close()
	if upgraded.StatusCode != 101 {
		t.Fatalf("upgrade status %d", upgraded.StatusCode)
	}
	body := serve(t, metrics.Handler(), httptest.NewRequest("GET", "/metrics", nil)).Body.String()
	if !strings.Contains(body, "orbit_http_requests_total 2\n") || !strings.Contains(body, "orbit_http_requests_in_flight 0\n") {
		t.Fatalf("metrics %q", body)
	}
}
