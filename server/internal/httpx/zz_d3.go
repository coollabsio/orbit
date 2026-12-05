package httpx

// zz_d3.go (D3, tasks): the http(s) URL check that the task routes need. pages.HTTPURL is the same check; the
// tasks package cannot import pages (pages imports collab, and collab calls into tasks).

import (
	"strconv"
	"strings"
	"unicode"
)

// HTTPURL checks a URL field: at most 2048 characters, an http(s) URL with a host (a WHATWG URL parser,
// approximated), and no whitespace.
func HTTPURL(value, field string) (string, error) {
	value, err := Bounded(value, 2048, 2048, field)
	if err != nil {
		return "", err
	}
	if !validHTTPURL(value) || strings.ContainsFunc(value, unicode.IsSpace) {
		return "", Validation(field)
	}
	return value, nil
}

// validHTTPURL approximates a WHATWG URL parse for http(s): the scheme and a non-empty, valid host.
func validHTTPURL(text string) bool {
	text = strings.TrimFunc(text, func(r rune) bool { return r <= ' ' })
	scheme, rest, ok := strings.Cut(text, ":")
	if !ok {
		return false
	}
	scheme = strings.ToLower(scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	rest = strings.TrimLeft(rest, "/\\")
	authority := rest
	if end := strings.IndexAny(rest, "/?#\\"); end >= 0 {
		authority = rest[:end]
	}
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	host := authority
	if strings.HasPrefix(host, "[") {
		closing := strings.Index(host, "]")
		if closing < 0 {
			return false
		}
		port := host[closing+1:]
		if port != "" && (!strings.HasPrefix(port, ":") || !validPort(port[1:])) {
			return false
		}
		return closing > 1
	}
	if colon := strings.LastIndex(host, ":"); colon >= 0 {
		if !validPort(host[colon+1:]) {
			return false
		}
		host = host[:colon]
	}
	if host == "" {
		return false
	}
	for _, r := range host {
		if strings.ContainsRune(" #%/:<>?@[\\]^|", r) || r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validPort(port string) bool {
	if port == "" {
		return true
	}
	value, err := strconv.ParseUint(port, 10, 32)
	return err == nil && value <= 65535 && !strings.HasPrefix(port, "+")
}
