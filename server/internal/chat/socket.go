package chat

// socket.go: GET /api/v1/workspaces/{workspace_id}/live?epoch=<epoch>&after=<seq>, the live
// socket.
//
// Before the upgrade the platform layer requires an allowed Origin. A request without a session, or from
// someone who is not a member of a live workspace, is upgraded and closed at once with 4401 or 4403: a browser
// shows an HTTP status at the handshake as close code 1006, which the client cannot tell from a network failure.
// After it the connection is checked again every 15 seconds, so a removed member, a suspended account and an
// ended session lose it. Every heartbeat the server also sends a WebSocket ping, which a browser answers on its
// own: a connection that stays silent for more than two heartbeats is closed. A server that stops closes every
// connection with 1012 (service restart); the client reconnects.
//
// The frames a client may send are {"type":"typing","conversation_id":…,"thread_root_id":…} and
// {"type":"activity","idle":…,"away":…,"absent_ms":…}: idle when the tab has had no input for a while, away when its
// window has been out of focus for a while. absent_ms (optional, with idle or away) is how long ago the user left
// the tab: the notifications the tab got since then go to the user's other devices, if they are at no other tab.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Close codes of the live socket.
const (
	closeBadMessage  = 4400
	closeSession     = 4401
	closeForbidden   = 4403
	closeRateLimited = 4429
	closeRestart     = 1012
	closeOverloaded  = 1013
)

const (
	// silence: a connection that sent nothing for this long is dead: two heartbeats and a margin.
	silence     = 60 * time.Second
	recheck     = 15 * time.Second
	sendTimeout = 5 * time.Second
	// maxFrameBytes is the largest frame a client may send.
	maxFrameBytes = 1024
	// maxAbsentMs is the largest absent_ms of an activity frame: a day.
	maxAbsentMs = 24 * 60 * 60 * 1000
	// framesPerSecond is the frames a client may send in one second. The web client sends one every 8 seconds
	// for each composer.
	framesPerSecond = 5
)

// resume is the query of the socket: the epoch of the last hello and the seq of the last event the client got.
type resume struct {
	epoch *string
	after *uint64
}

// parseResume reads the query of the socket route: pairs in order, unknown parameters ignored, a repeated
// or unparsable one is the error text.
func parseResume(raw string) (resume, string) {
	var q resume
	for _, pair := range strings.Split(raw, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		name, value = formDecode(name), formDecode(value)
		switch name {
		case "epoch":
			if q.epoch != nil {
				return q, "Failed to deserialize query string: duplicate field `epoch`"
			}
			q.epoch = &value
		case "after":
			if q.after != nil {
				return q, "Failed to deserialize query string: duplicate field `after`"
			}
			n, problem := parseU64(value)
			if problem != "" {
				return q, "Failed to deserialize query string: after: " + problem
			}
			q.after = &n
		}
	}
	return q, ""
}

// formDecode is form_urlencoded's decoding: + is a space, and a % that does not start an escape stays as it is.
func formDecode(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case c == '+':
			out.WriteByte(' ')
		case c == '%' && i+2 < len(text) && isHex(text[i+1]) && isHex(text[i+2]):
			high, _ := strconv.ParseUint(text[i+1:i+3], 16, 8)
			out.WriteByte(byte(high))
			i += 2
		default:
			out.WriteByte(c)
		}
	}
	return strings.ToValidUTF8(out.String(), "\uFFFD")
}

// parseU64 reads an unsigned 64-bit number as the old server did: an optional +, then digits; the problem is the text of an integer parse error.
func parseU64(text string) (uint64, string) {
	digits := strings.TrimPrefix(text, "+")
	switch {
	case text == "":
		return 0, "cannot parse integer from empty string"
	case digits == "":
		return 0, "invalid digit found in string"
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, "invalid digit found in string"
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, "number too large to fit in target type"
	}
	return n, ""
}

func plainText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func (h *routes) socket() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workspaceID, err := id.Parse(r.PathValue("workspace_id"))
		if err != nil {
			plainText(w, http.StatusBadRequest, "Invalid URL: "+idParseError(r.PathValue("workspace_id")))
			return
		}
		query, rejection := parseResume(r.URL.RawQuery)
		if rejection != "" {
			plainText(w, http.StatusBadRequest, rejection)
			return
		}
		if rejection := upgradeRejection(r); rejection != "" {
			plainText(w, httpx.WebSocketUpgradeStatus(rejection), rejection)
			return
		}
		ctx := context.WithoutCancel(r.Context())
		s := h.auth.Request(r)
		if s == nil {
			refuse(w, r, closeSession, "no session")
			return
		}
		// Subscribed before the check, so access that ends after it reaches the socket.
		checks, stop := h.hub.Revalidations()
		ok, err := live.Authorized(ctx, h.store.db, workspaceID, s.ID)
		switch {
		case err != nil:
			// The database could not say: the client must try again, not give up.
			stop()
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case !ok:
			stop()
			refuse(w, r, closeForbidden, "no access")
			return
		}
		socket, err := upgrader.Upgrade(w, r, httpx.UpgradeHeader(w))
		if err != nil {
			stop()
			return
		}
		socket.SetReadLimit(maxFrameBytes)
		defer stop()
		h.serveSocket(ctx, socket, workspaceID, s.ID, s.User.ID, query, checks)
	})
}

var upgrader = websocket.Upgrader{
	CheckOrigin: func(*http.Request) bool { return true }, // the platform layer checked it
}

// idParseError is the error text for a path segment that is not an Id.
func idParseError(value string) string {
	if !uuidShapeOK(value) {
		return "invalid UUID: " + uuidError(value)
	}
	if _, err := id.Parse(value); err != nil && !errors.Is(err, id.ErrNotCanonical) && !errors.Is(err, id.ErrNotVersion7) {
		return "invalid UUID: failed to parse a UUID"
	} else if err != nil {
		return err.Error()
	}
	return ""
}

// uuidShapeOK reports whether value is a UUID in a form that the old server accepted: simple, hyphenated, braced or URN.
func uuidShapeOK(value string) bool {
	hyphenated := func(s string) bool {
		if len(s) != 36 {
			return false
		}
		for i := 0; i < 36; i++ {
			switch i {
			case 8, 13, 18, 23:
				if s[i] != '-' {
					return false
				}
			default:
				if !isHex(s[i]) {
					return false
				}
			}
		}
		return true
	}
	switch {
	case len(value) == 32:
		for i := 0; i < 32; i++ {
			if !isHex(value[i]) {
				return false
			}
		}
		return true
	case len(value) == 36:
		return hyphenated(value)
	case len(value) == 38 && value[0] == '{' && value[37] == '}':
		return hyphenated(value[1:37])
	case len(value) == 45 && strings.EqualFold(value[:9], "urn:uuid:"):
		return hyphenated(value[9:])
	}
	return false
}

// uuidError is the error text for a value that is not a UUID, worded as the old server's UUID parser did.
func uuidError(value string) string {
	requested, input := "any", value
	switch {
	case len(value) == 36:
		requested = "hyphenated"
	case len(value) == 38 && value[0] == '{' && value[37] == '}':
		requested, input = "hyphenated", value[1:37]
	case len(value) == 45 && strings.EqualFold(value[:9], "urn:uuid:"):
		requested, input = "hyphenated", value[9:]
	}
	if len(input) == 0 || len(input) > 45 {
		return fmt.Sprintf("invalid length: found %d", len(input))
	}
	if !utf8.ValidString(input) {
		return "non-UTF8 input"
	}
	format, start, end := requested, 0, len(input)
	switch {
	case requested == "any" && len(input) >= 2 && input[0] == '{' && input[len(input)-1] == '}':
		format, start, end = "braced", 1, len(input)-1
	case requested == "any" && len(input) >= 9 && strings.EqualFold(input[:9], "urn:uuid:"):
		format, start = "urn", 9
	}
	hyphens := 0
	var groups [4]int
	for index, character := range input[start:end] {
		switch {
		case character < 128 && isHex(byte(character)):
		case character == '-':
			if format == "any" {
				format = "hyphenated"
			}
			if hyphens < 4 {
				groups[hyphens] = index
			}
			hyphens++
		default:
			return fmt.Sprintf("invalid character: found `%c` at %d", character, index+start)
		}
	}
	if format == "any" {
		return fmt.Sprintf("invalid length: found %d", len(input))
	}
	if hyphens != 4 {
		return fmt.Sprintf("invalid group count: expected 5, found %d", hyphens+1)
	}
	starts := [5]int{0, 9, 14, 19, 24}
	expected := [5]int{8, 4, 4, 4, 12}
	for i := 0; i < 4; i++ {
		if groups[i] != starts[i+1]-1 {
			return fmt.Sprintf("invalid group length in group %d: expected %d, found %d", i, expected[i], groups[i]-starts[i])
		}
	}
	return fmt.Sprintf("invalid group length in group 4: expected 12, found %d", len(input)-starts[4])
}

// refuse accepts the upgrade and closes the socket with code; nothing else is sent.
func refuse(w http.ResponseWriter, r *http.Request, code int, reason string) {
	socket, err := upgrader.Upgrade(w, r, httpx.UpgradeHeader(w))
	if err != nil {
		return
	}
	defer socket.Close()
	sendClose(socket, code, reason)
}

func sendClose(socket *websocket.Conn, code int, reason string) {
	var payload []byte
	if code != 0 {
		payload = websocket.FormatCloseMessage(code, reason)
	}
	_ = socket.WriteControl(websocket.CloseMessage, payload, time.Now().Add(sendTimeout))
}

// upgradeRejection is the rejection text for a request that is not a WebSocket upgrade.
func upgradeRejection(r *http.Request) string {
	switch {
	case r.Method != http.MethodGet:
		return httpx.MethodNotGetRejection
	case !headerHasToken(r.Header, "Connection", "upgrade"):
		return "Connection header did not include 'upgrade'"
	case !headerHasToken(r.Header, "Upgrade", "websocket"):
		return "`Upgrade` header did not include 'websocket'"
	case r.Header.Get("Sec-WebSocket-Version") != "13":
		return "`Sec-WebSocket-Version` header did not include '13'"
	case r.Header.Get("Sec-WebSocket-Key") == "":
		return "`Sec-WebSocket-Key` header missing"
	}
	return ""
}

func headerHasToken(header http.Header, name, token string) bool {
	for _, value := range header.Values(name) {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.Trim(part, " \t"), token) {
				return true
			}
		}
	}
	return false
}

func liveStatus(status identity.UserStatus) live.UserStatus {
	return live.UserStatus{Presence: live.Presence(status.Presence), Emoji: status.Emoji, Text: status.Text,
		ExpiresAt: status.ExpiresAt}
}

func sameStatus(a, b live.UserStatus) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

type closing struct {
	code   int
	reason string
}

func (h *routes) serveSocket(ctx context.Context, socket *websocket.Conn, workspaceID, sessionID, userID id.ID, query resume, checks <-chan *id.ID) {
	// Done at the end, after the close frame.
	done := h.hub.Serving()
	defer done()
	defer socket.Close()
	identities := identity.NewStore(h.store.db)
	// A failed read shows the member as online; the next status change corrects it.
	status := live.DefaultStatus()
	if read, err := identities.Status(ctx, userID, timestamp.Now()); err == nil {
		status = liveStatus(read)
	}
	guest := isGuest(ctx, h.store.db, workspaceID, userID)
	attached := h.hub.Connect(workspaceID, userID, guest, status)
	// A status change between the read and the connect did not reach the hub: the user had no status there yet.
	// One after the connect does, so the status is read once more.
	if read, err := identities.Status(ctx, userID, timestamp.Now()); err == nil {
		if current := liveStatus(read); !sameStatus(current, status) {
			h.hub.CorrectStatus(userID, current)
		}
	}
	// Read after the connection was added: an event after newest reaches it as a frame.
	var end *closing
	o, err := h.opening(ctx, workspaceID, userID, guest, query, attached)
	if err != nil {
		slog.Warn("live socket opening", "error", err.Error())
		end = &closing{closeOverloaded, "try again"}
	} else {
		h.hub.StartDelivery(ctx, workspaceID, o.newest)
		end = h.runSocket(ctx, socket, workspaceID, sessionID, userID, guest, attached, o, checks)
	}
	h.hub.Disconnect(workspaceID, attached.ID, userID)
	if end != nil {
		sendClose(socket, end.code, end.reason)
	} else {
		sendClose(socket, 0, "")
	}
}

// isGuest: a failed read counts as a guest: the connection then gets the fewest events.
func isGuest(ctx context.Context, database *db.Database, workspaceID, userID id.ID) bool {
	actor, err := access.ChatActor(ctx, database.Pool(), workspaceID, userID)
	return err != nil || actor == nil || actor.IsGuest()
}

// opening is what a connection gets first.
type opening struct {
	hello string
	// The events the client missed; nil when they are not all kept (the client must resync).
	replay []string
	resync bool
	// The number of the newest event when the connection opened.
	newest uint64
}

func (h *routes) opening(ctx context.Context, workspaceID, userID id.ID, guest bool, query resume, attached *live.Attached) (*opening, error) {
	pool := h.store.db.Pool()
	epoch, err := live.Epoch(ctx, pool)
	if err != nil {
		return nil, err
	}
	oldest, newest, err := live.Range(ctx, pool, workspaceID)
	if err != nil {
		return nil, err
	}
	o := &opening{newest: newest, resync: true}
	// A replay is complete only if the oldest kept event is at or before the first one the client has not seen.
	if after := query.after; after != nil && query.epoch != nil && *query.epoch == epoch && *after <= newest &&
		(*after == newest || oldest <= *after+1) {
		stored, err := live.After(ctx, pool, workspaceID, *after)
		if err != nil {
			return nil, err
		}
		var missed []string
		for _, event := range stored {
			if event.Recipients.Includes(userID, guest) {
				missed = append(missed, event.Frame)
			}
		}
		// An event was for the user when it was written; the user may have lost the conversation since (removed
		// from a private channel), and the HTTP API then hides it.
		readable := map[id.ID]struct{}{}
		if len(missed) > 0 {
			if readable, err = h.store.ReadableConversations(ctx, workspaceID, userID); err != nil {
				return nil, err
			}
		}
		o.resync = false
		for _, frame := range missed {
			conversationID, ok := conversationOf(frame)
			if !ok {
				o.replay = append(o.replay, frame)
				continue
			}
			if _, found := readable[conversationID]; found {
				o.replay = append(o.replay, frame)
			}
		}
	}
	presence := attached.Presence
	if presence == nil {
		presence = []live.Shown{}
	}
	hello, err := live.Canonical(map[string]any{"type": "hello", "epoch": epoch, "seq": newest, "presence": presence})
	if err != nil {
		return nil, err
	}
	o.hello = string(hello)
	return o, nil
}

// inbound is what the reader got from the client.
type inbound struct {
	text []byte
	pong bool
	// The connection ended (a close, a binary frame, an error).
	end bool
}

// runSocket serves one connection until it ends; it returns the close code to send, if any.
func (h *routes) runSocket(ctx context.Context, socket *websocket.Conn, workspaceID, sessionID, userID id.ID, guest bool, attached *live.Attached, o *opening, checks <-chan *id.ID) *closing {
	send := func(messageType int, data []byte) bool {
		_ = socket.SetWriteDeadline(time.Now().Add(sendTimeout))
		return socket.WriteMessage(messageType, data) == nil
	}
	if !send(websocket.TextMessage, []byte(o.hello)) {
		return nil
	}
	if o.resync {
		if !send(websocket.TextMessage, []byte(`{"type":"resync"}`)) {
			return nil
		}
	} else {
		for _, frame := range o.replay {
			if !send(websocket.TextMessage, []byte(frame)) {
				return nil
			}
		}
	}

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
	socket.SetPongHandler(func(string) error {
		deliver(inbound{pong: true})
		return nil
	})
	go func() {
		for {
			kind, data, err := socket.ReadMessage()
			if err != nil || kind != websocket.TextMessage {
				deliver(inbound{end: true})
				return
			}
			if !deliver(inbound{text: data}) {
				return
			}
		}
	}()

	heartbeat := time.NewTicker(live.Heartbeat)
	defer heartbeat.Stop()
	rechecks := time.NewTicker(recheck)
	defer rechecks.Stop()
	quiet := time.NewTimer(silence)
	defer quiet.Stop()
	allowance := framesPerSecond
	second := time.Now()
	heard := func() {
		quiet.Reset(silence)
		h.hub.Heard(workspaceID, attached.ID)
	}
	access := func() *closing {
		if ok, _ := live.Authorized(ctx, h.store.db, workspaceID, sessionID); !ok {
			return &closing{closeSession, "session or access ended"}
		}
		return nil
	}
	for {
		select {
		case <-h.hub.Stopping():
			return &closing{closeRestart, "server restarting"}
		case frame, ok := <-attached.Frames:
			if !ok {
				// The hub dropped this connection: it did not keep up.
				return &closing{closeOverloaded, "too slow"}
			}
			// The hello or the replay had it.
			if frame.Seq != 0 && frame.Seq <= o.newest {
				continue
			}
			if !send(websocket.TextMessage, []byte(frame.Text)) {
				return nil
			}
		case <-heartbeat.C:
			if !send(websocket.TextMessage, []byte(`{"type":"ping"}`)) {
				return nil
			}
			// The answer (a pong) shows that the client is still there.
			if socket.WriteControl(websocket.PingMessage, nil, time.Now().Add(sendTimeout)) != nil {
				return nil
			}
		case <-quiet.C:
			return nil
		case <-rechecks.C:
			if end := access(); end != nil {
				return end
			}
			// A guest who became a member reconnects to get the whole workspace's events.
			if isGuest(ctx, h.store.db, workspaceID, userID) != guest {
				return &closing{closeRestart, "role changed"}
			}
		case changed := <-checks:
			// A member was removed or suspended, or a session revoked: check now.
			if changed == nil || *changed == workspaceID {
				if end := access(); end != nil {
					return end
				}
			}
		case message := <-in:
			switch {
			case message.end:
				return nil
			case message.pong:
				heard()
				continue
			}
			heard()
			if time.Since(second) >= time.Second {
				second = time.Now()
				allowance = framesPerSecond
			}
			if allowance == 0 {
				return &closing{closeRateLimited, "too many frames"}
			}
			allowance--
			frame, err := parseClientFrame(message.text)
			if err != nil {
				return &closing{closeBadMessage, "unknown frame"}
			}
			if frame.activity {
				h.hub.SetIdle(workspaceID, attached.ID, userID, frame.idle)
				h.hub.SetAway(workspaceID, attached.ID, userID, frame.away)
				if (frame.idle || frame.away) && frame.absent != nil {
					held := h.hub.TakeHeld(workspaceID, attached.ID, time.Now().Add(-*frame.absent))
					if len(held) > 0 && !h.hub.Active(userID) {
						PushHeld(h.store.db, userID, sessionID, held)
					}
				}
				continue
			}
			// Someone who may not write in the conversation types for nobody.
			recipients, err := h.store.TypingRecipients(ctx, workspaceID, userID, frame.conversationID)
			if err != nil {
				continue
			}
			h.hub.Signal(workspaceID, recipients, LiveTopic, map[string]any{
				"type":            "typing",
				"conversation_id": frame.conversationID,
				"thread_root_id":  frame.threadRootID,
				"user_id":         userID,
			})
		}
	}
}

// clientFrame is a frame from the client: tag "type", snake_case names, unknown fields refused.
type clientFrame struct {
	activity       bool
	conversationID id.ID
	threadRootID   *id.ID
	idle, away     bool
	// How long ago the user left the tab.
	absent *time.Duration
}

func parseClientFrame(text []byte) (clientFrame, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(text, &fields); err != nil || fields == nil {
		return clientFrame{}, errors.New("not an object")
	}
	var kind string
	if err := json.Unmarshal(fields["type"], &kind); err != nil {
		return clientFrame{}, errors.New("no type")
	}
	delete(fields, "type")
	var frame clientFrame
	switch kind {
	case "typing":
		raw, ok := fields["conversation_id"]
		if !ok || json.Unmarshal(raw, &frame.conversationID) != nil {
			return clientFrame{}, errors.New("conversation_id")
		}
		delete(fields, "conversation_id")
		if raw, ok := fields["thread_root_id"]; ok {
			if json.Unmarshal(raw, &frame.threadRootID) != nil {
				return clientFrame{}, errors.New("thread_root_id")
			}
			delete(fields, "thread_root_id")
		}
	case "activity":
		frame.activity = true
		raw, ok := fields["idle"]
		if !ok || strictBool(raw, &frame.idle) != nil {
			return clientFrame{}, errors.New("idle")
		}
		delete(fields, "idle")
		if raw, ok := fields["away"]; ok {
			if strictBool(raw, &frame.away) != nil {
				return clientFrame{}, errors.New("away")
			}
			delete(fields, "away")
		}
		if raw, ok := fields["absent_ms"]; ok {
			var ms int64
			if string(bytes.TrimSpace(raw)) == "null" || json.Unmarshal(raw, &ms) != nil || ms < 0 || ms > maxAbsentMs {
				return clientFrame{}, errors.New("absent_ms")
			}
			absent := time.Duration(ms) * time.Millisecond
			frame.absent = &absent
			delete(fields, "absent_ms")
		}
	default:
		return clientFrame{}, errors.New("unknown type")
	}
	if len(fields) > 0 {
		return clientFrame{}, errors.New("unknown field")
	}
	return frame, nil
}

// strictBool decodes a JSON bool; null is an error.
func strictBool(raw json.RawMessage, dst *bool) error {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		*dst = true
	case "false":
		*dst = false
	default:
		return errors.New("not a bool")
	}
	return nil
}

// conversationOf is the conversation a kept chat frame shows, if any. A conversation.removed frame shows none: it
// tells a user who lost the conversation to drop it.
func conversationOf(frame string) (id.ID, bool) {
	var parsed struct {
		Event map[string]json.RawMessage `json:"event"`
	}
	if json.Unmarshal([]byte(frame), &parsed) != nil || parsed.Event == nil {
		return id.ID{}, false
	}
	event := parsed.Event
	if text(event["type"]) == "conversation.removed" {
		return id.ID{}, false
	}
	for _, candidate := range []string{
		text(event["conversation_id"]),
		text(field(event["message"], "conversation_id")),
		text(field(event["conversation"], "id")),
		text(field(event["state"], "conversation_id")),
	} {
		if parsed, err := id.Parse(candidate); err == nil {
			return parsed, true
		}
	}
	return id.ID{}, false
}

func field(raw json.RawMessage, name string) json.RawMessage {
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil {
		return nil
	}
	return object[name]
}

func text(raw json.RawMessage) string {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}
