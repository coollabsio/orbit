package httpx

import (
	"net/http"
	"strings"
	"unicode"
)

// BearerToken is the token of the request's only Authorization header when its scheme is Bearer (any case) and
// the token has no whitespace.
func BearerToken(header http.Header) (string, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, token, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "bearer") || token == "" || strings.IndexFunc(token, unicode.IsSpace) >= 0 {
		return "", false
	}
	return token, true
}
