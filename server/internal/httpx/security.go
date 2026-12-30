package httpx

import (
	"net/http"
	"net/netip"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// originPolicy is the same-origin browser policy and the trusted reverse-proxy networks.
type originPolicy struct {
	allowedOrigin      string
	allowAnyHTTPOrigin bool
	trustedProxies     []netip.Prefix
}

func (p *originPolicy) isTrustedIP(ip netip.Addr) bool {
	// Peers and hops are canonical IPv4, but a network can be written as ::ffff:a.b.c.d/n.
	for _, network := range p.trustedProxies {
		if network.Contains(ip) || (ip.Is4() && network.Contains(netip.AddrFrom16(ip.As16()))) {
			return true
		}
	}
	return false
}

// permits is whether a request may reach the handlers. path is the raw path, query the raw query.
func (p *originPolicy) permits(method, path, query string, header http.Header) bool {
	switch path {
	case "/api/public/v1/integrations/discord/events", "/api/v1/integrations/github/webhook",
		"/api/v1/billing/stripe/webhook", "/oauth/register", "/oauth/token", "/oauth/revoke":
		// Machine-to-machine: the secret in the path is the credential, and no cookie is read.
		return true
	}
	if strings.HasPrefix(path, "/api/v1/hooks/chat/") {
		return true
	}
	if strings.HasPrefix(path, "/api/v1/call-rings/") {
		// An Android phone declines a ring from its call screen while the app is not running: the token in the body
		// is the credential, and no cookie is read.
		return true
	}
	if strings.HasPrefix(path, "/api/v1/mail/inbound/") || strings.HasPrefix(path, "/api/v1/mail/events/") {
		// Webhooks from servers (inbound mail, send route events): no Origin, and the handler checks their signature.
		return true
	}
	upgrade := len(header.Values("Upgrade")) > 0
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		if !upgrade {
			return true
		}
	}
	if isTicketSocket(method, path, query, header) {
		return true
	}
	origins := header.Values("Origin")
	if len(origins) == 0 {
		// Browsers send Origin on every POST and WebSocket upgrade, so a request without one is not a browser.
		// Without cookies it carries no ambient authority to forge: MCP clients and native apps send a bearer
		// secret, and native sign-in sends a password.
		if path == "/mcp" {
			return true
		}
		if len(header.Values("Cookie")) > 0 {
			return false
		}
		_, bearer := BearerToken(header)
		return bearer || (method == http.MethodPost && isNativeSignIn(path))
	}
	origin := origins[0]
	if len(origins) > 1 || !visibleASCII(origin) || !isValidHTTPOrigin(origin) {
		return false
	}
	return p.allowAnyHTTPOrigin || origin == p.allowedOrigin
}

// isNativeSignIn: the sign-in POSTs a native app sends before it has a session.
func isNativeSignIn(path string) bool {
	switch path {
	case "/api/v1/auth/login", "/api/v1/auth/login/two-factor", "/api/v1/auth/providers/exchange",
		"/api/v1/auth/providers/link", "/api/v1/auth/passkey/app/start":
		return true
	}
	rest, ok := strings.CutPrefix(path, "/api/v1/auth/providers/")
	if !ok {
		return false
	}
	provider, ok := strings.CutSuffix(rest, "/start")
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

// isTicketSocket: a co-editing socket opened with a socket ticket and no cookie, from any or no Origin. The ticket
// is a short-lived secret the page obtained with the session; the socket verifies it.
func isTicketSocket(method, path, query string, header http.Header) bool {
	if method != http.MethodGet || len(header.Values("Upgrade")) == 0 || len(header.Values("Cookie")) > 0 ||
		!strings.HasSuffix(path, "/collab") {
		return false
	}
	for pair := range strings.SplitSeq(query, "&") {
		if strings.HasPrefix(pair, "ticket=") {
			return true
		}
	}
	return false
}

// isValidHTTPOrigin accepts an origin of the form `scheme://authority[/]`: an http or https
// scheme (any case), a host, an optional numeric port, no credentials, no path other than "/" and no query.
func isValidHTTPOrigin(origin string) bool {
	var rest string
	switch {
	case len(origin) >= 7 && strings.EqualFold(origin[:7], "http://"):
		rest = origin[7:]
	case len(origin) >= 8 && strings.EqualFold(origin[:8], "https://"):
		rest = origin[8:]
	default:
		return false
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	tail, _, _ = strings.Cut(tail, "#")
	if authority == "" || (tail != "" && tail != "/") {
		return false
	}
	for i := 0; i < len(authority); i++ {
		b := authority[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' ||
			strings.IndexByte("!$&'()*+,-.:;=[]_~", b) >= 0) {
			return false // also '@' (credentials) and '%'
		}
	}
	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		closing := strings.IndexByte(authority, ']')
		if closing < 0 {
			return false
		}
		host, port = authority[:closing+1], authority[closing+1:]
		if strings.ContainsAny(host[1:], "[") || strings.ContainsAny(port, "[]") {
			return false
		}
	} else if strings.ContainsAny(authority, "[]") {
		return false
	} else if colon := strings.IndexByte(authority, ':'); colon >= 0 {
		host, port = authority[:colon], authority[colon:]
	}
	if host == "" {
		return false
	}
	if port == "" {
		return true
	}
	digits, ok := strings.CutPrefix(port, ":")
	digits = strings.TrimPrefix(digits, "+") // A leading + is accepted, as earlier Orbit servers did.
	if !ok || digits == "" || len(digits) > 5 {
		return false
	}
	value := 0
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
		value = value*10 + int(digits[i]-'0')
	}
	return value <= 65535
}

// inspected is what the proxy policy tells about a request.
type inspected struct {
	requestID string
	clientIP  netip.Addr
	secure    bool
}

// inspectRequest applies the trusted proxy headers; false when a trusted proxy sent invalid ones.
func (p *originPolicy) inspectRequest(header http.Header, peer netip.Addr) (inspected, bool) {
	result := inspected{requestID: id.New().String(), clientIP: netip.IPv4Unspecified()}
	if peer.IsValid() {
		result.clientIP = peer
	}
	// The listener is plain TCP: only a trusted proxy can say the request came over HTTPS.
	if !peer.IsValid() || !p.isTrustedIP(peer) {
		return result, true
	}
	chain, ok := forwardedFor(header)
	if !ok {
		return result, false
	}
	if len(chain) > 0 {
		result.clientIP = chain[0]
		for i := len(chain) - 1; i >= 0; i-- {
			if !p.isTrustedIP(chain[i]) {
				result.clientIP = chain[i]
				break
			}
		}
	}
	// Proxies pass the client's X-Request-Id on unchanged, so it is untrusted input: a value Orbit cannot use
	// gets a server-generated ID instead of failing the request (issue #52).
	if values := header.Values("X-Request-Id"); len(values) > 0 && allEqual(values) && visibleASCII(values[0]) &&
		validRequestID(values[0]) {
		result.requestID = values[0]
	}
	secure, set, ok := forwardedTransport(header)
	if !ok {
		return result, false
	}
	if set {
		result.secure = secure
	}
	return result, true
}

func allEqual(values []string) bool {
	for _, value := range values[1:] {
		if value != values[0] {
			return false
		}
	}
	return true
}

// validRequestID reports whether a trusted proxy's request ID header can be used as the request ID: 1 to 128
// characters of letters, digits and "-._:/".
func validRequestID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("-._:/", b) >= 0) {
			return false
		}
	}
	return true
}

func forwardedFor(header http.Header) ([]netip.Addr, bool) {
	var chain []netip.Addr
	for _, value := range header.Values("X-Forwarded-For") {
		if !visibleASCII(value) {
			return nil, false
		}
		for hop := range strings.SplitSeq(value, ",") {
			ip, err := netip.ParseAddr(strings.TrimSpace(hop))
			if err != nil || ip.Zone() != "" {
				return nil, false
			}
			// A dual-stack proxy writes IPv4 hops as ::ffff:a.b.c.d.
			chain = append(chain, ip.Unmap())
		}
	}
	return chain, true
}

// forwardedTransport is the X-Forwarded-Proto transport: set is false without the header, ok is false when a value
// is unknown or the values disagree.
func forwardedTransport(header http.Header) (secure, set, ok bool) {
	for _, value := range header.Values("X-Forwarded-Proto") {
		if !visibleASCII(value) {
			return false, false, false
		}
		for candidate := range strings.SplitSeq(value, ",") {
			var https bool
			switch strings.TrimSpace(candidate) {
			case "https", "wss":
				https = true
			case "http", "ws":
			default:
				return false, false, false
			}
			if set && https != secure {
				return false, false, false
			}
			secure, set = https, true
		}
	}
	return secure, set, true
}

// stripForwardingHeaders is header without the proxy headers that inspectRequest read.
func stripForwardingHeaders(header http.Header) http.Header {
	if header["X-Request-Id"] == nil && header["X-Forwarded-For"] == nil && header["X-Forwarded-Proto"] == nil {
		return header
	}
	header = header.Clone()
	header.Del("X-Request-Id")
	header.Del("X-Forwarded-For")
	header.Del("X-Forwarded-Proto")
	return header
}

// maxCustomFrameSourceBytes is the most bytes that custom page origins (RequestInfo.FrameSources) add to frame-src.
// A workspace admin chooses them, so the limit keeps the header small enough for every proxy.
const maxCustomFrameSourceBytes = 2048

// cspSources are the sources the app's own policy adds for this server.
type cspSources struct {
	scriptHash   string
	frameSources []string
}

func addSecurityHeaders(header http.Header, secure bool, csp cspSources, custom []string) {
	// 'wasm-unsafe-eval' compiles WebAssembly only (not JavaScript eval): the noise filter of calls needs it, and
	// without it the filtered microphone is silent.
	scriptSource := "script-src 'self' 'wasm-unsafe-eval'; "
	if csp.scriptHash != "" {
		scriptSource = "script-src 'self' 'wasm-unsafe-eval' '" + csp.scriptHash + "'; "
	}
	var frameSource strings.Builder
	for _, origin := range csp.frameSources {
		frameSource.WriteString(" " + origin)
	}
	customBytes := 0
	for _, value := range custom {
		origin, ok := config.FrameOrigin(value)
		if !ok {
			continue
		}
		customBytes += len(origin) + 1
		if customBytes > maxCustomFrameSourceBytes {
			break
		}
		frameSource.WriteString(" " + origin)
	}
	// A handler that sets its own policy keeps it (the sandboxed mail view document).
	_, handlerPolicy := header["Content-Security-Policy"]
	if !handlerPolicy {
		header.Set("Content-Security-Policy", "default-src 'self'; "+scriptSource+
			"style-src 'self' 'sha256-47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU='; style-src-attr 'unsafe-inline'; "+
			"img-src 'self' data: blob: https:; frame-src 'self'"+frameSource.String()+
			" blob: https://www.youtube-nocookie.com https://player.vimeo.com; media-src 'self' https:; "+
			"frame-ancestors 'none'; object-src 'none'; base-uri 'none'; form-action 'self' https://github.com")
	}
	header.Set("X-Content-Type-Options", "nosniff")
	if !handlerPolicy {
		header.Set("X-Frame-Options", "DENY")
	}
	header.Set("Cross-Origin-Opener-Policy", "same-origin")
	if _, ok := header["Referrer-Policy"]; !ok {
		header.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	}
	// Orbit's own pages use the camera and microphone in calls; no frame gets them. A document with its own policy
	// (the sandboxed mail view) has no calls.
	if handlerPolicy {
		header.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=()")
	} else {
		header.Set("Permissions-Policy", "camera=(self), microphone=(self), geolocation=(), payment=()")
	}
	if secure {
		header.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
}
