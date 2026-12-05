package realtime

// socket.go is the events socket route: GET /api/v1/workspaces/{workspace_id}/events?after=<sequence>.
//
// Unlike the live socket, the refusals are HTTP statuses before the upgrade: 401 without a session, 403 for
// someone who is not a member of a live workspace (also when the database cannot say). Once open, the socket
// reads the workspace's events every second and sends one coalesced frame per new range (Events), after it
// checked the session and membership again. Access is also checked every 15 seconds and at once on a
// revalidation (live.Hub.Revalidations: removals, suspensions, revoked sessions). Every 20 seconds the server
// sends a WebSocket ping; without a pong for 60 seconds the socket ends. Any frame from the client other than a
// ping or pong ends it, as does one over 1024 bytes. The socket ends with a close frame without a code.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/session"
)

const (
	// recheck is how often an idle socket checks its session and membership. Every batch of events is checked
	// before it goes out, and removals, suspensions and revoked sessions are checked at once.
	recheck     = 15 * time.Second
	pollEvery   = time.Second
	heartbeat   = 20 * time.Second
	silence     = 60 * time.Second
	sendTimeout = 5 * time.Second
)

type routes struct {
	auth     *session.Authenticator
	database *db.Database
	hub      *live.Hub
}

// Register adds the /events socket (realtime::router).
func Register(r *httpx.Router, auth *session.Authenticator, database *db.Database) {
	h := &routes{auth: auth, database: database, hub: live.Of(database)}
	r.HandleHTTP("GET /api/v1/workspaces/{workspace_id}/events", http.HandlerFunc(h.connect), true)
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true }, // the platform layer checked it
}

func (h *routes) connect(w http.ResponseWriter, r *http.Request) {
	// The checks in this order: path, query, WebSocket upgrade.
	workspaceID, err := id.Parse(r.PathValue("workspace_id"))
	if err != nil {
		httpx.PlainText(w, http.StatusBadRequest, httpx.PathIDRejection(r.PathValue("workspace_id")))
		return
	}
	after, rejection := parseCursor(r.URL.RawQuery)
	if rejection != "" {
		httpx.PlainText(w, http.StatusBadRequest, rejection)
		return
	}
	if rejection := httpx.WebSocketUpgradeRejection(r); rejection != "" {
		httpx.PlainText(w, httpx.WebSocketUpgradeStatus(rejection), rejection)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	s := h.auth.Request(r)
	if s == nil {
		emptyStatus(w, http.StatusUnauthorized)
		return
	}
	// Subscribed before the check, so access that ends after it reaches the socket.
	checks, stop := h.hub.Revalidations()
	defer stop()
	if ok, _ := live.Authorized(ctx, h.database, workspaceID, s.ID); !ok {
		emptyStatus(w, http.StatusForbidden)
		return
	}
	socket, err := upgrader.Upgrade(w, r, httpx.UpgradeHeader(w))
	if err != nil {
		return
	}
	defer socket.Close()
	h.serve(ctx, socket, workspaceID, s.ID, after, checks)
	_ = socket.WriteControl(websocket.CloseMessage, nil, time.Now().Add(sendTimeout))
}

// emptyStatus answers status with no body.
func emptyStatus(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// inbound is what the reader got from the client: a pong, or the end of the socket.
type inbound struct{ pong bool }

func (h *routes) serve(ctx context.Context, socket *websocket.Conn, workspaceID, sessionID id.ID, after *int64, checks <-chan *id.ID) {
	in := make(chan inbound)
	stop := make(chan struct{})
	defer close(stop)
	deliver := func(message inbound) bool {
		select {
		case in <- message:
			return true
		case <-stop:
			return false
		}
	}
	// gorilla answers a ping with a pong on its own, as tungstenite does.
	socket.SetPongHandler(func(string) error {
		deliver(inbound{pong: true})
		return nil
	})
	go func() {
		// Every message ends the socket, so the reader stops at the first one, whatever its size. gorilla's
		// SetReadLimit would send a close frame with 1009, which this socket does not send.
		_, _, _ = socket.NextReader()
		deliver(inbound{})
	}()
	send := func(messageType int, data []byte) bool {
		_ = socket.SetWriteDeadline(time.Now().Add(sendTimeout))
		return socket.WriteMessage(messageType, data) == nil
	}
	authorized := func() bool {
		ok, _ := live.Authorized(ctx, h.database, workspaceID, sessionID)
		return ok
	}
	// poll sends the events after the cursor, if any; false ends the socket.
	poll := func() bool {
		events, err := Replay(ctx, h.database, workspaceID, after)
		if err != nil {
			return false
		}
		sequence := parseSequence(events.Sequence)
		if sameCursor(after, sequence) && events.Kind != kindResync {
			return true
		}
		// Recheck after reading the batch, before releasing any notification.
		if !authorized() {
			return false
		}
		if events.GithubPulls, err = VisiblePulls(ctx, h.database, workspaceID, sessionID, events.GithubPulls); err != nil {
			return false
		}
		frame, _ := jsonx.Marshal(events)
		if !send(websocket.TextMessage, frame) {
			return false
		}
		after = sequence
		return true
	}
	lastPong := time.Now()
	beat := func() bool {
		return time.Since(lastPong) <= silence &&
			socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(sendTimeout)) == nil
	}
	// The first poll and ping go out now; the first recheck comes after 15 s.
	if !poll() || !beat() {
		return
	}
	ticks := time.NewTicker(pollEvery)
	defer ticks.Stop()
	rechecks := time.NewTicker(recheck)
	defer rechecks.Stop()
	beats := time.NewTicker(heartbeat)
	defer beats.Stop()
	for {
		select {
		case <-rechecks.C:
			if !authorized() {
				return
			}
		case changed := <-checks:
			if (changed == nil || *changed == workspaceID) && !authorized() {
				return
			}
		case <-ticks.C:
			if !poll() {
				return
			}
		case <-beats.C:
			if !beat() {
				return
			}
		case message := <-in:
			if !message.pong {
				return
			}
			lastPong = time.Now()
		}
	}
}

func parseSequence(text string) *int64 {
	n, problem := parseI64(text)
	if problem != "" {
		return nil
	}
	return &n
}

func sameCursor(a, b *int64) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

// parseCursor reads the query (after: an optional int64): pairs in order, unknown parameters ignored; a
// repeated or unparsable after gives the rejection text.
func parseCursor(raw string) (*int64, string) {
	var after *int64
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		if httpx.FormDecode(name) != "after" {
			continue
		}
		if after != nil {
			return nil, "Failed to deserialize query string: duplicate field `after`"
		}
		n, problem := parseI64(httpx.FormDecode(value))
		if problem != "" {
			return nil, "Failed to deserialize query string: after: " + problem
		}
		after = &n
	}
	return after, ""
}

// parseI64 parses an int64: an optional sign, then digits, read from the left (an overflow before a bad
// digit is the overflow); the problem is the error text that clients get.
func parseI64(text string) (int64, string) {
	if text == "" {
		return 0, "cannot parse integer from empty string"
	}
	digits, negative := text, false
	switch text[0] {
	case '+':
		digits = text[1:]
	case '-':
		digits, negative = text[1:], true
	}
	if digits == "" {
		return 0, "invalid digit found in string"
	}
	// The magnitude of the most negative i64 is one more than the largest positive one.
	limit := uint64(1<<63 - 1)
	if negative {
		limit++
	}
	var magnitude uint64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, "invalid digit found in string"
		}
		d := uint64(c - '0')
		if magnitude > (limit-d)/10 {
			if negative {
				return 0, "number too small to fit in target type"
			}
			return 0, "number too large to fit in target type"
		}
		magnitude = magnitude*10 + d
	}
	if negative {
		return -int64(magnitude), ""
	}
	return int64(magnitude), ""
}
