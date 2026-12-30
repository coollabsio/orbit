package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPagesMayUseCameraAndMicButNotADocumentWithItsOwnPolicy(t *testing.T) {
	header := http.Header{}
	addSecurityHeaders(header, true, cspSources{}, nil)
	if policy := header.Get("Permissions-Policy"); !strings.Contains(policy, "camera=(self), microphone=(self)") {
		t.Fatal(policy)
	}
	csp := header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'wasm-unsafe-eval';") || strings.Contains(csp, "'unsafe-eval'") {
		t.Fatal(csp)
	}
	header = http.Header{}
	addSecurityHeaders(header, true, cspSources{scriptHash: "sha256-x"}, nil)
	if csp := header.Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self' 'wasm-unsafe-eval' 'sha256-x';") {
		t.Fatal(csp)
	}

	header = http.Header{}
	header.Set("Content-Security-Policy", "sandbox")
	addSecurityHeaders(header, true, cspSources{}, nil)
	if policy := header.Get("Permissions-Policy"); !strings.Contains(policy, "camera=(), microphone=()") {
		t.Fatal(policy)
	}
}

func TestPhoneDeclinesRingWithoutOriginOrSession(t *testing.T) {
	policy := originPolicy{allowedOrigin: testOrigin}
	for target, want := range map[string]bool{
		"/api/v1/call-rings/c1/decline": true,
		"/api/v1/workspaces/w/tasks":    false,
	} {
		r := httptest.NewRequest("POST", target, nil)
		if got := policy.permits(r.Method, rawPath(r), r.URL.RawQuery, r.Header); got != want {
			t.Errorf("%s: %v", target, got)
		}
	}
}
