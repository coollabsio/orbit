package httpx

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// PlatformOptions configure the platform middleware.
type PlatformOptions struct {
	PublicOrigin string
	// Development: any http(s) Origin is allowed.
	AllowAnyHTTPOrigin bool
	TrustedProxies     []netip.Prefix
	// The x-orbit-contract value a client must send, when it sends one; empty skips the check.
	ContractID string
	// The zero value means DefaultLimits.
	Limits Limits
	// The zero value means the defaults of config.Default.
	RateLimits config.RateLimitConfig
	// The session cookie's name: each session is counted against its own limits too.
	SessionCookie string
	// Counts the sensitive endpoint classes in the database, for every server; nil counts in this process only.
	Database      *db.Database
	CSPScriptHash string
	// Origins the app may frame (the mail content origin).
	CSPFrameSources        []string
	RequireSecureTransport bool
}

// acmeChallengePrefix: HTTP-01 challenge answers are served without HTTPS in production (RFC 8555 §8.3).
const acmeChallengePrefix = "/.well-known/acme-challenge/"

// isHealthPath: the health probes are served without HTTPS in production, so `orbit healthcheck` works whatever
// the bind address and the trusted proxies are.
func isHealthPath(path string) bool { return path == "/health/live" || path == "/health/ready" }

type platform struct {
	next           http.Handler
	policy         originPolicy
	limits         Limits
	contractID     string
	csp            cspSources
	rateLimiter    *rateLimiter
	secureRequired bool
}

// Platform wraps next with Orbit's request identity, proxy, origin, contract, rate limit, size and time limits, and
// response policy: every response gets x-request-id and the security headers, and a 500 always has the generic
// internal problem body. next finds the request's RequestInfo with InfoOf.
func Platform(opts PlatformOptions, next http.Handler) http.Handler {
	limits := opts.Limits
	if limits == (Limits{}) {
		limits = DefaultLimits()
	}
	rateLimits := opts.RateLimits
	if rateLimits == (config.RateLimitConfig{}) {
		rateLimits = config.Default().RateLimits
	}
	return &platform{
		next: next,
		policy: originPolicy{allowedOrigin: opts.PublicOrigin, allowAnyHTTPOrigin: opts.AllowAnyHTTPOrigin,
			trustedProxies: opts.TrustedProxies},
		limits:         limits,
		contractID:     opts.ContractID,
		csp:            cspSources{scriptHash: opts.CSPScriptHash, frameSources: opts.CSPFrameSources},
		rateLimiter:    newRateLimiter(rateLimits, opts.SessionCookie, opts.Database),
		secureRequired: opts.RequireSecureTransport,
	}
}

func (p *platform) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := rawPath(r)
	inspected, ok := p.policy.inspectRequest(r.Header, peerOf(r))
	if !ok {
		p.refuse(w, NewProblem(http.StatusBadRequest, "invalid_proxy_headers", "Invalid proxy headers",
			"A trusted proxy supplied invalid forwarding headers.", path, id.New().String()), false, "")
		return
	}
	requestID, secure := inspected.requestID, inspected.secure
	if p.secureRequired && !secure && !strings.HasPrefix(path, acmeChallengePrefix) && !isHealthPath(path) {
		p.refuse(w, NewProblem(http.StatusBadRequest, "https_required", "HTTPS required",
			"Production requests must arrive through the configured HTTPS proxy boundary.", path, requestID), false, "")
		return
	}
	if !p.policy.permits(r.Method, path, r.URL.RawQuery, r.Header) {
		p.refuse(w, NewProblem(http.StatusForbidden, "origin_forbidden", "Forbidden origin",
			"The request origin is not allowed.", path, requestID), secure, "")
		return
	}
	if contract := r.Header.Values("X-Orbit-Contract"); p.contractID != "" && len(contract) > 0 &&
		contract[0] != p.contractID {
		p.refuse(w, NewProblem(http.StatusConflict, "contract_mismatch", "API contract mismatch",
			"The client contract is not supported by this server. Refresh or update the client.", path, requestID),
			secure, "")
		return
	}
	charge, retryAfter, refused := p.rateLimiter.check(r.Context(), inspected.clientIP, r.Method, path, r.Header)
	if refused {
		p.refuse(w, NewProblem(http.StatusTooManyRequests, "rate_limit_exceeded", "Rate limit exceeded",
			"Too many requests were made to this endpoint class.", path, requestID), secure,
			strconv.FormatInt(retryAfter, 10))
		return
	}
	if p.limits.requestIsTooLarge(r, path) {
		p.refuse(w, NewProblem(http.StatusRequestEntityTooLarge, "request_too_large", "Request too large",
			"The request exceeds the configured limit.", path, requestID), secure, "")
		return
	}

	info := &RequestInfo{RequestID: requestID, ClientIP: inspected.clientIP, Secure: secure}
	pw := &platformWriter{w: w, p: p, info: info, instance: path, header: make(http.Header)}
	if charge != nil {
		pw.charge = charge
		pw.chargeContext = context.WithoutCancel(r.Context())
	}
	ctx := r.Context()
	if timeout := p.limits.requestTimeout(r, path); timeout > 0 {
		// The deadline holds until the response starts. The handler's context ends
		// only after the 408 is sent, so a handler that stops on it cannot answer first.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer := time.AfterFunc(timeout, func() {
			if pw.timeOut(r.Method, timeout) {
				cancel()
			}
		})
		defer timer.Stop()
	}
	defer pw.close()

	inner := WithRequestInfo(r.WithContext(ctx), info)
	if inner.Body != nil && inner.Body != http.NoBody {
		// The body stays lazy, so route authentication runs before an upload is read.
		inner.Body = http.MaxBytesReader(w, inner.Body, p.limits.bodyLimit(r, path))
	}
	inner.Header = stripForwardingHeaders(r.Header)

	slog.Debug("http request", "request_id", requestID, "method", r.Method, "path", path)
	p.next.ServeHTTP(pw, inner)
	pw.finish()

	status, timedOut := pw.result()
	if timedOut || status < 500 {
		return
	}
	cause := info.Cause
	if cause == "" {
		cause = "not recorded"
	}
	// A 500 is a bug or an outage; a 502, 503 or 504 (an upstream or a busy resource) is a warning.
	level := slog.LevelWarn
	if status == http.StatusInternalServerError {
		level = slog.LevelError
	}
	slog.Log(context.Background(), level, "http request failed", "request_id", requestID, "method", r.Method,
		"path", path, "status", status, "cause", cause)
}

// peerOf is the connection's peer address, canonical (a dual-stack listener gives IPv4 peers as ::ffff:a.b.c.d).
func peerOf(r *http.Request) netip.Addr {
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return addrPort.Addr().WithZone("").Unmap()
}

// refuse answers a request the middleware stops before the handlers.
func (p *platform) refuse(w http.ResponseWriter, problem Problem, secure bool, retryAfter string) {
	header := w.Header()
	if retryAfter != "" {
		header.Set("Retry-After", retryAfter)
	}
	p.writeProblem(w, problem, secure)
}

// writeProblem writes problem with the request ID and security headers.
func (p *platform) writeProblem(w http.ResponseWriter, problem Problem, secure bool) {
	header := w.Header()
	header.Set("Content-Type", "application/problem+json")
	header.Set("X-Request-Id", problem.RequestID)
	addSecurityHeaders(header, secure, p.csp, nil)
	w.WriteHeader(problem.Status)
	body, _ := MarshalJSON(problem)
	_, _ = w.Write(body)
}

type writerState uint8

const (
	// Nothing sent yet; the handler's headers are kept in platformWriter.header.
	statePending writerState = iota
	// The handler's response goes through.
	stateWritten
	// The handler answered 500: the generic internal problem was sent instead, the handler's body is dropped.
	stateReplaced
	// The request timed out: the 408 was sent, the handler's response is dropped.
	stateTimedOut
	stateHijacked
	// The handler panicked before it wrote anything.
	stateClosed
)

// platformWriter is the response writer the handlers get. It adds the request ID and security headers when the
// response starts, replaces a 500, and lets the request timer answer 408 while the handler has not written. The
// timer runs on another goroutine, so the state is behind mu, and the handler's headers stay in a map of their
// own until the response starts.
type platformWriter struct {
	w        http.ResponseWriter
	p        *platform
	info     *RequestInfo
	instance string

	charge        *workspaceCharge
	chargeContext context.Context

	mu     sync.Mutex
	state  writerState
	status int
	header http.Header
}

func (pw *platformWriter) Header() http.Header {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	if pw.state == stateWritten {
		return pw.w.Header()
	}
	return pw.header
}

func (pw *platformWriter) WriteHeader(status int) {
	pw.mu.Lock()
	charge := pw.state == statePending && pw.start(status)
	pw.mu.Unlock()
	if charge {
		pw.p.rateLimiter.charge(pw.chargeContext, pw.charge)
	}
}

// start sends the handler's status and headers; mu is held. It reports whether the workspace is to be charged.
func (pw *platformWriter) start(status int) bool {
	pw.status = status
	if status == http.StatusInternalServerError {
		pw.state = stateReplaced
		pw.p.writeProblem(pw.w, InternalProblem(pw.instance, pw.info.RequestID), pw.info.Secure)
		return false
	}
	pw.state = stateWritten
	header := pw.w.Header()
	for name, values := range pw.header {
		header[name] = values
	}
	// A response without a Content-Type gets none: net/http would sniff one.
	if _, ok := header["Content-Type"]; !ok {
		header["Content-Type"] = nil
	}
	header.Set("X-Request-Id", pw.info.RequestID)
	addSecurityHeaders(header, pw.info.Secure, pw.p.csp, pw.info.FrameSources)
	pw.w.WriteHeader(status)
	return pw.charge != nil && chargeApplies(status)
}

// startImplicit starts a 200 when the handler writes a body or flushes without a status, as net/http does.
func (pw *platformWriter) startImplicit() writerState {
	pw.mu.Lock()
	charge := pw.state == statePending && pw.start(http.StatusOK)
	state := pw.state
	pw.mu.Unlock()
	if charge {
		pw.p.rateLimiter.charge(pw.chargeContext, pw.charge)
	}
	return state
}

func (pw *platformWriter) Write(body []byte) (int, error) {
	switch pw.startImplicit() {
	case stateWritten:
		return pw.w.Write(body)
	case stateReplaced:
		return len(body), nil
	case stateHijacked:
		return 0, http.ErrHijacked
	default:
		return 0, http.ErrHandlerTimeout
	}
}

// ReadFrom keeps net/http's sendfile path for file downloads.
func (pw *platformWriter) ReadFrom(src io.Reader) (int64, error) {
	switch pw.startImplicit() {
	case stateWritten:
		if readerFrom, ok := pw.w.(io.ReaderFrom); ok {
			return readerFrom.ReadFrom(src)
		}
		return io.Copy(struct{ io.Writer }{pw.w}, src)
	case stateReplaced:
		return io.Copy(io.Discard, src)
	case stateHijacked:
		return 0, http.ErrHijacked
	default:
		return 0, http.ErrHandlerTimeout
	}
}

func (pw *platformWriter) FlushError() error {
	if pw.startImplicit() != stateWritten {
		return nil
	}
	return http.NewResponseController(pw.w).Flush()
}

func (pw *platformWriter) Flush() { _ = pw.FlushError() }

// Hijack hands the connection to a WebSocket. A hijack before any response counts as the 101 of the upgrade.
func (pw *platformWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	pw.mu.Lock()
	state := pw.state
	if state != statePending && state != stateWritten {
		pw.mu.Unlock()
		return nil, nil, errors.New("httpx: the response was already sent")
	}
	conn, rw, err := http.NewResponseController(pw.w).Hijack()
	charge := false
	if err == nil {
		pw.state = stateHijacked
		if state == statePending {
			pw.status = http.StatusSwitchingProtocols
			charge = pw.charge != nil
		}
	}
	pw.mu.Unlock()
	if charge {
		pw.p.rateLimiter.charge(pw.chargeContext, pw.charge)
	}
	return conn, rw, err
}

// Unwrap lets http.ResponseController reach the connection's deadlines.
func (pw *platformWriter) Unwrap() http.ResponseWriter { return pw.w }

// timeOut answers 408 when the handler has not started its response, and reports whether it did. It runs on the
// timer's goroutine.
func (pw *platformWriter) timeOut(method string, timeout time.Duration) bool {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	if pw.state != statePending {
		return false
	}
	pw.state = stateTimedOut
	slog.Warn("request timed out", "request_id", pw.info.RequestID, "method", method, "path", pw.instance,
		"timeout", timeout)
	pw.p.writeProblem(pw.w, NewProblem(http.StatusRequestTimeout, "request_timeout", "Request timed out",
		"The request took too long. Try again.", pw.instance, pw.info.RequestID), pw.info.Secure)
	_ = http.NewResponseController(pw.w).Flush()
	return true
}

// finish starts the 200 of a handler that returned without writing.
func (pw *platformWriter) finish() { pw.startImplicit() }

// close keeps the timer from writing after ServeHTTP returns (also when the handler panicked).
func (pw *platformWriter) close() {
	pw.mu.Lock()
	if pw.state == statePending {
		pw.state = stateClosed
	}
	pw.mu.Unlock()
}

// result is the handler's status and whether the request timed out instead.
func (pw *platformWriter) result() (int, bool) {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	return pw.status, pw.state == stateTimedOut
}
