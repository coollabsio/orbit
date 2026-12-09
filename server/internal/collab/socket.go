package collab

// GET /api/v1/workspaces/{workspace_id}/pages/{page_id}/collab?v=1&epoch=<collab_epoch> and
// GET /api/v1/workspaces/{workspace_id}/tasks/{task_id}/collab?…: the y-sync WebSocket of a page or a task
// description (what y-websocket 3 speaks).
//
// Before the upgrade: the platform layer requires exactly one allowed Origin for any request with Upgrade
// (403), unless it carries a ticket and no cookie; then the session cookie, or the session of a valid ticket
// for this page or task without any other credential (401), and workspace membership plus a live page the user
// can see, or a live task in a live project (404, the same answer as for an unknown id). After it: v must be 1
// (4426) and epoch must be the document's collab_epoch (4409). The connection is re-checked every 15 s and
// whenever pages or tasks move, get trashed, members leave or the workspace's subscription changes (an editing
// socket of a workspace that became read-only closes with 4402).

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// denied is why a connection may not (or no longer) edit the document.
type denied int

const (
	deniedNone denied = iota
	deniedSession
	deniedForbidden
	deniedGone
	// deniedNoDocument: a database page has no body to co-edit.
	deniedNoDocument
)

func (d denied) close() closing {
	switch d {
	case deniedSession:
		return closing{CloseSession, "session ended"}
	case deniedForbidden:
		return closing{CloseForbidden, "no access"}
	default:
		return closing{CloseGone, "document not found"}
	}
}

// Socket is the handler of a document kind's co-editing socket; idParam is the path parameter of the page or
// task id ("page_id", "task_id"). Register it with HandleHTTP (undocumented).
func Socket(database *db.Database, auth *session.Authenticator, kind DocKind, idParam string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveSocket(w, r, database, auth, kind, r.PathValue("workspace_id"), r.PathValue(idParam))
	})
}

type collabQuery struct {
	v, epoch, ticket *string
}

// parseQuery reads the socket query: unknown parameters are ignored, one given twice is refused.
func parseQuery(raw string) (collabQuery, bool) {
	var q collabQuery
	values := httpx.ParseQuery(raw)
	for name, list := range values {
		var field **string
		switch name {
		case "v":
			field = &q.v
		case "epoch":
			field = &q.epoch
		case "ticket":
			field = &q.ticket
		default:
			continue
		}
		if len(list) > 1 {
			return q, false
		}
		value := list[0]
		*field = &value
	}
	return q, true
}

func plainStatus(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

func plainText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func serveSocket(w http.ResponseWriter, r *http.Request, database *db.Database, auth *session.Authenticator,
	kind DocKind, workspace, docID string) {
	query, ok := parseQuery(r.URL.RawQuery)
	if !ok {
		plainText(w, http.StatusBadRequest, "Failed to deserialize query string")
		return
	}
	if rejection := upgradeRejection(r); rejection != "" {
		plainText(w, httpx.WebSocketUpgradeStatus(rejection), rejection)
		return
	}
	ctx := r.Context()
	var s *session.Session
	switch {
	case query.ticket == nil:
		s = auth.Request(r)
	case len(r.Header.Values("Cookie")) > 0:
		// A ticket stands in for the session, so it never comes with another credential.
	default:
		if _, bearer := httpx.BearerToken(r.Header); bearer {
			break
		}
		// A ticket opens only the document it was issued for.
		now := timestamp.Now()
		if parsed, err := id.Parse(docID); err == nil {
			if sessionID, ok := hooks.VerifySocketTicket(*query.ticket, string(kind), parsed, now); ok {
				s, _ = auth.AuthenticateID(ctx, sessionID, now)
			}
		}
	}
	if s == nil {
		plainStatus(w, http.StatusUnauthorized)
		return
	}
	workspaceID, err1 := id.Parse(workspace)
	documentID, err2 := id.Parse(docID)
	if err1 != nil || err2 != nil {
		plainStatus(w, http.StatusNotFound)
		return
	}
	key := DocKey{Kind: kind, ID: documentID}
	state, err := checkAccess(ctx, database, workspaceID, key, s.ID, s.User.ID)
	if err != nil {
		slog.Warn("co-editing access check failed", "error", err.Error())
		plainStatus(w, http.StatusServiceUnavailable)
		return
	}
	switch state {
	case deniedNone:
	case deniedForbidden, deniedGone:
		// Not a member, someone else's private page, trashed or unknown: all look the same.
		plainStatus(w, http.StatusNotFound)
		return
	case deniedSession:
		plainStatus(w, http.StatusUnauthorized)
		return
	case deniedNoDocument:
		plainStatus(w, http.StatusConflict)
		return
	}
	hub := Of(database)
	upgrader := websocket.Upgrader{
		CheckOrigin: func(*http.Request) bool { return true }, // the platform layer checked it
	}
	// gorilla writes the 101 itself, so it gets the platform's headers (security headers, x-request-id) here.
	socket, err := upgrader.Upgrade(w, r, httpx.UpgradeHeader(w))
	if err != nil {
		return
	}
	// Slightly above the limit, so an oversized frame is answered with 4413 instead of a protocol error.
	socket.SetReadLimit(int64(hub.config.MaxFrameBytes + 64*1024))
	c := &connection{
		hub:         hub,
		database:    database,
		workspaceID: workspaceID,
		key:         key,
		sessionID:   s.ID,
		peer:        peer{userID: s.User.ID, name: s.User.DisplayName, readOnly: hooks.CollabReadOnly(r)},
		query:       query,
		socket:      socket,
	}
	c.serve(context.WithoutCancel(ctx))
}

// upgradeRejection is the rejection text for a request that is not a WebSocket upgrade
// (the route answers only GET).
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
		for _, part := range splitComma(value) {
			if equalFold(part, token) {
				return true
			}
		}
	}
	return false
}

func splitComma(value string) []string {
	var parts []string
	start := 0
	for i := 0; i <= len(value); i++ {
		if i == len(value) || value[i] == ',' {
			part := value[start:i]
			for len(part) > 0 && (part[0] == ' ' || part[0] == '\t') {
				part = part[1:]
			}
			for len(part) > 0 && (part[len(part)-1] == ' ' || part[len(part)-1] == '\t') {
				part = part[:len(part)-1]
			}
			parts = append(parts, part)
			start = i + 1
		}
	}
	return parts
}

func equalFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		x, y := a[i], b[i]
		if 'A' <= x && x <= 'Z' {
			x += 'a' - 'A'
		}
		if 'A' <= y && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

type connection struct {
	hub         *Hub
	database    *db.Database
	workspaceID id.ID
	key         DocKey
	sessionID   id.ID
	peer        peer
	query       collabQuery
	socket      *websocket.Conn
}

// tokenBucket allows messages per second, with one second of burst.
type tokenBucket struct {
	capacity float64
	tokens   float64
	last     time.Time
}

func newTokenBucket(perSecond int) *tokenBucket {
	capacity := float64(max(perSecond, 1))
	return &tokenBucket{capacity: capacity, tokens: capacity, last: time.Now()}
}

func (b *tokenBucket) take() bool {
	now := time.Now()
	b.tokens = min(b.tokens+now.Sub(b.last).Seconds()*b.capacity, b.capacity)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

func (c *connection) serve(ctx context.Context) {
	defer c.socket.Close()
	if c.query.v == nil || *c.query.v != ProtocolVersion {
		c.sendClose(CloseProtocol, "unsupported protocol version")
		return
	}
	j, refused := c.hub.join(ctx, c.key, c.peer)
	if refused != nil {
		c.sendClose(refused.code, refused.reason)
		return
	}
	end := c.run(ctx, j)
	c.hub.leave(j.room, j.connection, j.sub, c.peer)
	c.sendClose(end.code, end.reason)
}

type inbound struct {
	data []byte
	end  *closing
}

// run is the connection loop; it returns how to close.
func (c *connection) run(ctx context.Context, j *joined) closing {
	if c.query.epoch == nil || *c.query.epoch != j.epoch {
		return closing{CloseReset, "stale document"}
	}
	config := c.hub.config
	for _, frame := range j.greeting {
		if !c.send(websocket.BinaryMessage, frame) {
			return closing{1000, ""}
		}
	}
	var lastPong atomic.Int64
	lastPong.Store(time.Now().UnixNano())
	c.socket.SetPongHandler(func(string) error {
		lastPong.Store(time.Now().UnixNano())
		return nil
	})
	// Pings are answered by the reader (gorilla's default ping handler).
	frames := make(chan inbound)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			kind, data, err := c.socket.ReadMessage()
			var in inbound
			switch {
			case err == nil && kind == websocket.BinaryMessage:
				in.data = data
			case err == nil:
				continue // text
			default:
				in.end = readEnd(err)
			}
			select {
			case frames <- in:
			case <-stop:
				return
			}
			if in.end != nil {
				return
			}
		}
	}()
	syncBucket := newTokenBucket(config.SyncMessagesPerSecond)
	awarenessBucket := newTokenBucket(config.AwarenessMessagesPerSecond)
	budget := func(kind messageKind) bool {
		if kind == kindAwareness {
			return awarenessBucket.take()
		}
		return syncBucket.take()
	}
	owned := map[uint64]bool{}
	heartbeat := time.NewTicker(config.PingInterval)
	defer heartbeat.Stop()
	recheck := time.NewTicker(config.RecheckInterval)
	defer recheck.Stop()
	for {
		select {
		case in := <-frames:
			if in.end != nil {
				return *in.end
			}
			if len(in.data) > config.MaxFrameBytes {
				return closing{CloseTooLarge, "frame too large"}
			}
			out := c.hub.handle(ctx, j.room, j.connection, c.peer, in.data, owned, budget)
			for _, reply := range out.replies {
				if !c.send(websocket.BinaryMessage, reply) {
					return closing{1000, ""}
				}
			}
			if out.close != nil {
				return *out.close
			}
		case o := <-j.sub.ch:
			switch o.kind {
			case outFrame:
				if o.except != j.connection && !c.send(websocket.BinaryMessage, o.data) {
					return closing{1000, ""}
				}
			case outClose:
				return closing{o.code, o.reason}
			case outRevalidate:
				if end := c.denied(ctx); end != nil {
					return *end
				}
			}
		case <-j.sub.lagged:
			// Too slow to keep up: the client resyncs on reconnect.
			return closing{CloseOverloaded, "lagged"}
		case <-heartbeat.C:
			if time.Since(time.Unix(0, lastPong.Load())) > config.PingInterval*3 {
				return closing{1001, "no pong"}
			}
			if !c.send(websocket.PingMessage, nil) {
				return closing{1000, ""}
			}
		case <-recheck.C:
			if end := c.denied(ctx); end != nil {
				return *end
			}
		}
	}
}

// readEnd is how a failed read ends the connection: the client's close or a dropped connection is a normal
// end, anything else (a frame over the limit, a protocol error) is 4413.
func readEnd(err error) *closing {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &closing{1000, ""}
	}
	return &closing{CloseTooLarge, "frame too large or invalid"}
}

func (c *connection) send(kind int, data []byte) bool {
	if kind == websocket.PingMessage {
		return c.socket.WriteControl(websocket.PingMessage, data, time.Now().Add(10*time.Second)) == nil
	}
	_ = c.socket.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return c.socket.WriteMessage(kind, data) == nil
}

func (c *connection) sendClose(code int, reason string) {
	_ = c.socket.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason),
		time.Now().Add(2*time.Second))
}

// denied is how to close a connection that may no longer stay open as it is.
func (c *connection) denied(ctx context.Context) *closing {
	// A database hiccup is not a reason to drop an editor; the next check decides.
	state, err := checkAccess(ctx, c.database, c.workspaceID, c.key, c.sessionID, c.peer.userID)
	if err == nil && state != deniedNone {
		end := state.close()
		return &end
	}
	// An editing socket of a workspace that became read-only: the client reconnects, and the read-only guard
	// opens the new socket read-only.
	if !c.peer.readOnly {
		if readOnly, err := hooks.WorkspaceReadOnly(ctx, c.workspaceID); err == nil && readOnly {
			return &closing{CloseReadOnly, "workspace is read-only"}
		}
	}
	return nil
}

// checkAccess is deniedNone when the session is valid, the user is a member of the workspace and the page is
// live and visible to them (a task: live, in a live project the user sees).
func checkAccess(ctx context.Context, database *db.Database, workspaceID id.ID, key DocKey, sessionID,
	userID id.ID) (denied, error) {
	state := "(SELECT CASE WHEN deleted_at IS NOT NULL THEN 2 " +
		"WHEN teamspace_id IS NULL AND owner_id IS DISTINCT FROM $2 THEN 1 " +
		"WHEN kind = 'database' THEN 3 ELSE 0 END " +
		"FROM pages WHERE id = $4 AND workspace_id = $3)"
	if key.Kind == KindTask {
		// A task in a project the user does not see answers like one in the trash.
		state = "(SELECT CASE WHEN tasks.deleted_at IS NOT NULL OR projects.deleted_at IS NOT NULL " +
			"OR NOT " + access.UserSeesProjectSQL("tasks.project_id", "$2") + " THEN 2 ELSE 0 END " +
			"FROM tasks JOIN projects ON projects.id = tasks.project_id " +
			"WHERE tasks.id = $4 AND tasks.workspace_id = $3)"
	}
	var sessionOK, member db.Flag
	var docState *int64
	err := database.Pool().QueryRowContext(ctx,
		"SELECT "+
			"EXISTS(SELECT 1 FROM sessions JOIN users ON users.id = sessions.user_id "+
			"WHERE sessions.id = $1 AND sessions.revoked_at IS NULL AND users.suspended_at IS NULL "+
			"AND sessions.idle_expires_at > $5 AND sessions.absolute_expires_at > $5) AS session_ok, "+
			"EXISTS(SELECT 1 FROM memberships JOIN workspaces ON workspaces.id = memberships.workspace_id "+
			"WHERE memberships.user_id = $2 AND memberships.workspace_id = $3 "+
			"AND memberships.role <> 'guest' AND workspaces.deleted_at IS NULL) AS member, "+
			state+" AS doc_state",
		sessionID, userID, workspaceID, key.ID, timestamp.Now()).Scan(&sessionOK, &member, &docState)
	if err != nil {
		return deniedNone, err
	}
	switch {
	case !bool(sessionOK):
		return deniedSession, nil
	case !bool(member):
		return deniedForbidden, nil
	case docState == nil:
		return deniedGone, nil
	}
	switch *docState {
	case 0:
		return deniedNone, nil
	case 1:
		return deniedForbidden, nil
	case 3:
		return deniedNoDocument, nil
	default:
		return deniedGone, nil
	}
}
