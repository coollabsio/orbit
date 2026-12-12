package httpx

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
)

// Handler is the signature of every route. It writes its response through c and returns nil, or returns an
// error: an *Error becomes its problem+json response, any other error a logged 500.
type Handler func(c *Ctx) error

// Ctx is one request: the response writer, the request and what the platform middleware found out about it.
type Ctx struct {
	W    http.ResponseWriter
	R    *http.Request
	Info *RequestInfo
}

// RequestInfo is what the platform middleware puts on every request. Handlers may set Cause and FrameSources; the middleware reads them back.
type RequestInfo struct {
	RequestID string
	ClientIP  netip.Addr
	// Secure: the request arrived over HTTPS (directly or through a trusted proxy).
	Secure bool
	// Cause is the private reason of a 5xx, logged with the request ID.
	Cause string
	// FrameSources are extra CSP frame-src origins for an HTML document.
	FrameSources []string
}

type requestInfoKey struct{}

// WithRequestInfo returns r with info attached; the platform middleware calls it.
func WithRequestInfo(r *http.Request, info *RequestInfo) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestInfoKey{}, info))
}

// InfoOf is the request's info. Outside the platform middleware (unit tests) it is a fresh one with the request
// ID "unknown".
func InfoOf(r *http.Request) *RequestInfo {
	if info, ok := r.Context().Value(requestInfoKey{}).(*RequestInfo); ok {
		return info
	}
	return &RequestInfo{RequestID: "unknown"}
}

// Context is the request's context: it ends when the client goes away or the server stops.
func (c *Ctx) Context() context.Context { return c.R.Context() }

// RequestID is the request's ID, for audit rows and logs.
func (c *Ctx) RequestID() string { return c.Info.RequestID }

// Instance is the default `instance` of a problem: the request path as sent, not decoded.
func (c *Ctx) Instance() string { return rawPath(c.R) }

// Path is the path parameter name of the route pattern ({name}), percent-decoded.
func (c *Ctx) Path(name string) string { return c.R.PathValue(name) }

// JSON writes v as a JSON body with status.
func (c *Ctx) JSON(status int, v any) error {
	body, err := MarshalJSON(v)
	if err != nil {
		return Internal(err)
	}
	c.W.Header().Set("Content-Type", "application/json")
	c.W.WriteHeader(status)
	_, _ = c.W.Write(body)
	return nil
}

// OK writes v with 200.
func (c *Ctx) OK(v any) error { return c.JSON(http.StatusOK, v) }

// Created writes v with 201.
func (c *Ctx) Created(v any) error { return c.JSON(http.StatusCreated, v) }

// NoContent writes an empty 204.
func (c *Ctx) NoContent() error {
	c.W.WriteHeader(http.StatusNoContent)
	return nil
}

// Status writes an empty response with status.
func (c *Ctx) Status(status int) error {
	c.W.WriteHeader(status)
	return nil
}

// Fail writes err as the response: the problem of an *Error, else the internal problem, and records the cause
// of a 5xx for the middleware's log line.
func (c *Ctx) Fail(err error) {
	routeError := AsError(err)
	problem := routeError.problem(c.Instance(), c.Info.RequestID)
	if problem.Status >= 500 {
		if routeError.cause != nil {
			c.Info.Cause = routeError.cause.Error()
		} else {
			c.Info.Cause = routeError.Code
		}
	}
	if routeError.retryAfter > 0 {
		c.W.Header().Set("Retry-After", strconv.Itoa(routeError.retryAfter))
	}
	WriteProblem(c.W, problem)
}

// Adapt turns a Handler into an http.Handler.
func Adapt(h Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := &Ctx{W: w, R: r, Info: InfoOf(r)}
		if err := h(c); err != nil {
			c.Fail(err)
		}
	})
}

// Log is the logger of a request: the request ID is on every line.
func (c *Ctx) Log() *slog.Logger { return slog.With("request_id", c.Info.RequestID) }
