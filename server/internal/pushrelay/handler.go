package pushrelay

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxRequestBytes = 8 << 10
	maxTitleRunes   = 200
	maxBodyRunes    = 1000
	// How long APNs keeps a call push at most: a ring lasts less than a minute.
	maxCallKeep = 2 * time.Minute
)

// Sender sends one APNs push to one device. *APNsClient implements it.
type Sender interface {
	Send(ctx context.Context, d Device, m Message) error
}

// Server is the relay HTTP API.
type Server struct {
	sealer        *Sealer
	sender        Sender
	trustProxy    bool
	ipHeader      string       // header with the client IP, or ""
	pushLimit     *rateLimiter // per device_key
	registerLimit *rateLimiter // per client IP
}

// NewServer returns the relay API for sealer and sender. The client IP for the registration limit is the IP in
// ipHeader when it holds one (CF-Connecting-IP behind Cloudflare), else the last X-Forwarded-For entry when
// trustProxy is set (the one the proxy added), else RemoteAddr.
func NewServer(sealer *Sealer, sender Sender, trustProxy bool, ipHeader string) *Server {
	return &Server{
		sealer:     sealer,
		sender:     sender,
		trustProxy: trustProxy,
		ipHeader:   ipHeader,
		// Orbit sends a push per chat message, so a busy chat needs more than a few a minute.
		pushLimit:     newRateLimiter(300, time.Hour),
		registerLimit: newRateLimiter(30, time.Minute),
	}
}

// Handler returns the routes of the relay HTTP API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /push/v1/devices", s.registerDevice)
	mux.HandleFunc("POST /push/v1/push", s.push)
	return mux
}

func (s *Server) registerDevice(w http.ResponseWriter, r *http.Request) {
	if !s.registerLimit.allow(s.clientIP(r)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	var req struct {
		Token       string      `json:"token"`
		Environment Environment `json:"environment"`
	}
	if !decode(w, r, &req) {
		return
	}
	token, ok := parseToken(req.Token)
	if !ok || !req.Environment.valid() {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	device := Device{Token: token, Environment: req.Environment}
	blob, err := s.sealer.Seal(device)
	if err != nil {
		slog.Error("push relay: seal device", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"device": blob, "device_key": s.sealer.DeviceKey(device)})
}

func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Device   string `json:"device"`
		Title    string `json:"title"`
		Body     string `json:"body"`
		ThreadID string `json:"thread_id"`
		URL      string `json:"url"`
		UserID   string `json:"user_id"`
		// A call ring or its end (a JSON object): a VoIP push to the device's VoIP token in place of an alert.
		Call json.RawMessage `json:"call"`
		// When APNs drops the call push (seconds since the epoch); at most maxCallKeep from now.
		ExpiresAt int64 `json:"expires_at"`
	}
	if !decode(w, r, &req) {
		return
	}
	device, err := s.sealer.Open(req.Device)
	if err != nil {
		// Sealed with another key (it was rotated) or never ours: the server deletes it, and the app registers again.
		writeError(w, http.StatusGone, "device_gone")
		return
	}
	message, ok := pushMessage(req.Title, req.Body, req.ThreadID, req.URL, req.UserID, req.Call, req.ExpiresAt)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request")
		return
	}
	if !s.pushLimit.allow(s.sealer.DeviceKey(device)) {
		writeError(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	err = s.sender.Send(r.Context(), device, message)
	if err == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var apnsErr *APNsError
	if !errors.As(err, &apnsErr) {
		apnsErr = &APNsError{Reason: "send failed"}
	}
	status, code := refusalAnswer(apnsErr)
	if status != http.StatusGone {
		// Status and reason only: never the token, blob, title or body.
		slog.Warn("push relay: APNs refused a push", "status", apnsErr.Status, "reason", apnsErr.Reason)
	}
	writeError(w, status, code)
}

// pushMessage is the APNs push of a request: a VoIP push when call is set, else an alert, which needs a title. ok
// is false for a request that makes no push.
func pushMessage(title, body, threadID, url, userID string, call json.RawMessage, expiresAt int64) (Message, bool) {
	if len(call) > 0 && string(call) != "null" {
		if call[0] != '{' {
			return Message{}, false
		}
		payload, ok := voipPayload(call)
		limit := time.Now().Add(maxCallKeep)
		expiration := time.Unix(expiresAt, 0)
		if expiresAt <= 0 || expiration.After(limit) {
			expiration = limit
		}
		return Message{Payload: payload, Voip: true, Expiration: expiration}, ok
	}
	if strings.TrimSpace(title) == "" {
		return Message{}, false
	}
	payload, ok := buildPayload(Notification{
		Title:    truncateRunes(title, maxTitleRunes),
		Body:     truncateRunes(body, maxBodyRunes),
		ThreadID: threadID,
		URL:      url,
		UserID:   userID,
	})
	return Message{Payload: payload, CollapseID: threadID}, ok
}

// refusalAnswer is the relay's answer to an APNs refusal: the Orbit server deletes the device on 410 and sends once
// more on 503.
func refusalAnswer(e *APNsError) (int, string) {
	switch {
	case e.Status == http.StatusGone,
		e.Status == http.StatusBadRequest && (e.Reason == "BadDeviceToken" || e.Reason == "DeviceTokenNotForTopic" || e.Reason == "Unregistered"):
		return http.StatusGone, "device_gone"
	case e.Status == 0, e.Status == http.StatusTooManyRequests, e.Status >= 500 && e.Status <= 599:
		return http.StatusServiceUnavailable, "apns_busy"
	}
	return http.StatusBadGateway, "apns_error"
}

func (s *Server) clientIP(r *http.Request) string {
	if s.ipHeader != "" {
		// A client that bypasses the proxy can set this header. It then only picks its own limit key, as a new
		// source IP would.
		if ip := net.ParseIP(strings.TrimSpace(r.Header.Get(s.ipHeader))); ip != nil {
			return ip.String()
		}
	}
	if s.trustProxy {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// decode reads a JSON body of at most maxRequestBytes into v, answering 400 on failure.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request")
		return false
	}
	return true
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
