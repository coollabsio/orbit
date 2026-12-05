package identity

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
)

// AppRedirect is the Orbit app's redirect URI for provider and passkey sign-in.
const AppRedirect = "orbit://auth/callback"

// pkceChallenge is base64url(sha256(verifier)) (RFC 7636 S256).
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// isPKCEChallenge: the shape of an S256 challenge.
func isPKCEChallenge(value string) bool {
	if len(value) != 43 {
		return false
	}
	for _, b := range []byte(value) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// startedBy: the exchange's verifier matches the challenge the flow started with.
func startedBy(verifier, clientChallenge string) bool {
	return subtle.ConstantTimeCompare([]byte(pkceChallenge(verifier)), []byte(clientChallenge)) == 1
}

// nativeRedirectAllowed: orbit://auth/callback and ORBIT_DEV_NATIVE_REDIRECTS, exactly.
func (h *routes) nativeRedirectAllowed(candidate string) bool {
	if candidate == AppRedirect {
		return true
	}
	for _, allowed := range h.NativeRedirects {
		if allowed == candidate {
			return true
		}
	}
	return false
}
