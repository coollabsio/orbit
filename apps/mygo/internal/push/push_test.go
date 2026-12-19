package push

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/apps/mygo/internal/shell"
)

type tokens string

func (t tokens) Token() string { return string(t) }
func (tokens) SetToken(string) {}

func upstream(server string) shell.Upstream {
	return shell.Upstream{Server: func() string { return server }, Tokens: tokens("tok")}
}

type fakeDevice struct {
	goos, tok string
	err       error
}

func (fakeDevice) supported() bool                         { return true }
func (d fakeDevice) os() string                            { return d.goos }
func (d fakeDevice) token(context.Context) (string, error) { return d.tok, d.err }
func (fakeDevice) label() string                           { return "Test phone" }

func TestUnconfiguredBuildDoesNotRegister(t *testing.T) {
	if Supported() || Reason() == "" {
		t.Fatal("a build without orbit_push says it supports push")
	}
	if err := Enable(context.Background(), upstream("http://127.0.0.1:1"), false); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Enable = %v, want ErrUnsupported", err)
	}
}

func server(t *testing.T, calls *[]string, orbitStatus int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		*calls = append(*calls, r.URL.Path+" "+body["token"]+body["environment"]+body["device"]+body["device_key"])
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/push/v1/devices":
			_, _ = w.Write([]byte(`{"device":"sealed","device_key":"` + strings.Repeat("ab", 32) + `"}`))
		default:
			if orbitStatus != 0 {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(orbitStatus)
				_, _ = w.Write([]byte(`{"status":503,"code":"push_not_configured","title":"Push is not configured"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"dev1","platform":"apns","label":"Test phone"}`))
		}
	}))
}

func TestIOSGoesThroughTheRelay(t *testing.T) {
	var calls []string
	srv := server(t, &calls, 0)
	defer srv.Close()
	c := upstream(srv.URL)
	if err := enable(context.Background(), c, fakeDevice{goos: "ios", tok: "apns-token"}, srv.URL, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"/push/v1/devices apns-tokensandbox", "/api/v1/push/apns sealed" + strings.Repeat("ab", 32)}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

func TestAndroidSendsTheFCMToken(t *testing.T) {
	var calls []string
	srv := server(t, &calls, 0)
	defer srv.Close()
	c := upstream(srv.URL)
	if err := enable(context.Background(), c, fakeDevice{goos: "android", tok: "fcm"}, srv.URL, false); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0] != "/api/v1/push/fcm fcm" {
		t.Fatalf("calls = %q", calls)
	}
}

func TestServerWithoutPush(t *testing.T) {
	var calls []string
	srv := server(t, &calls, 503)
	defer srv.Close()
	c := upstream(srv.URL)
	err := enable(context.Background(), c, fakeDevice{goos: "android", tok: "fcm"}, srv.URL, false)
	if !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
}

func TestDeniedPermissionStops(t *testing.T) {
	err := enable(context.Background(), upstream(""), fakeDevice{goos: "ios", err: ErrDenied}, "", false)
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("err = %v", err)
	}
}

func TestRelayAnswers(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		code   string
	}{
		{400, `{"error":"bad_request"}`, "bad_request"},
		{429, `{}`, "rate_limited"},
		{502, `{}`, "unreachable"},
		{200, `{"device":"x","device_key":"short"}`, "bad_response"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		_, err := RegisterWithRelay(context.Background(), srv.URL, "t", "production")
		srv.Close()
		var re *RelayError
		if !errors.As(err, &re) || re.Code != tc.code {
			t.Errorf("status %d: err = %v, want %s", tc.status, err, tc.code)
		}
	}
}

func TestPath(t *testing.T) {
	for in, want := range map[string]string{
		"https://orbit.example/chat/c1?thread=m1": "/chat/c1?thread=m1",
		"https://orbit.example":                   "/",
		"/tasks/t1":                               "/tasks/t1",
		"https://evil.example/tasks":              "/",
		"https://orbit.example.evil/x":            "/",
		"//evil.example/x":                        "/",
		"/\\evil.example":                         "/",
		"javascript:alert(1)":                     "/",
	} {
		if got := Path(in, "https://orbit.example"); got != want {
			t.Errorf("Path(%q) = %q, want %q", in, got, want)
		}
	}
	if got := OpenedURL([]byte(`{"aps":{},"url":"/docs/p1"}`)); got != "/docs/p1" {
		t.Errorf("ios url = %q", got)
	}
	if got := OpenedURL([]byte(`{"data":{"url":"/chat/c"}}`)); got != "/chat/c" {
		t.Errorf("android url = %q", got)
	}
}
