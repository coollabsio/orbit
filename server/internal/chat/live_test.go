package chat_test

// live_test.go: the live socket over the HTTP server: the handshake, who gets which chat
// event, typing, what a client that reconnects gets, and when the server closes a connection.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// lvSock is a live socket read by a goroutine of its own. The harness's socket.next sets a read deadline, and
// gorilla's connection is broken for good after a read times out, so a socket read with it after a quiet
// moment (drain) reports a timeout forever.
type lvSock struct {
	t    *testing.T
	conn *websocket.Conn
	in   chan lvIn
	end  *lvIn
}

// lvIn is one frame, or the end of the socket: the close code and reason (-1: ended without a close frame).
type lvIn struct {
	frame  map[string]any
	closed int
	reason string
}

// lvOpen opens /live of u with query; it fails the test unless the server upgrades the connection.
func lvOpen(u user, query string) *lvSock {
	u.w.t.Helper()
	s, status := u.dialLive(query)
	if status != http.StatusSwitchingProtocols {
		u.w.t.Fatalf("live socket of %q: status %d", u.token, status)
	}
	sock := &lvSock{t: u.w.t, conn: s.conn, in: make(chan lvIn, 1024)}
	go func() {
		for {
			kind, data, err := sock.conn.ReadMessage()
			if err != nil {
				end := lvIn{closed: -1}
				if closeErr, ok := err.(*websocket.CloseError); ok {
					end = lvIn{closed: closeErr.Code, reason: closeErr.Text}
				}
				sock.in <- end
				return
			}
			var frame map[string]any
			if kind != websocket.TextMessage || json.Unmarshal(data, &frame) != nil || frame == nil {
				frame = map[string]any{"unexpected": string(data)}
			}
			sock.in <- lvIn{frame: frame}
		}
	}()
	return sock
}

// next is the next frame other than a ping; nil and 0 when none comes within limit, nil and the close code
// when the socket ended.
func (s *lvSock) next(limit time.Duration) (map[string]any, int) {
	s.t.Helper()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		if s.end != nil {
			return nil, s.end.closed
		}
		select {
		case got := <-s.in:
			if got.frame == nil {
				s.end = &got
				continue
			}
			if got.frame["type"] != "ping" {
				return got.frame, 0
			}
		case <-timer.C:
			return nil, 0
		}
	}
}

// must is next that fails the test when no frame comes.
func (s *lvSock) must() map[string]any {
	s.t.Helper()
	frame, closed := s.next(5 * time.Second)
	if frame == nil {
		s.t.Fatalf("no frame (closed %d)", closed)
	}
	return frame
}

func (s *lvSock) hello() map[string]any {
	s.t.Helper()
	hello := s.must()
	if hello["type"] != "hello" {
		s.t.Fatalf("first frame %v, want a hello", hello)
	}
	return hello
}

// rest is every frame other than a ping that arrives until the socket is quiet, with or without a topic.
func (s *lvSock) rest() []map[string]any {
	s.t.Helper()
	var out []map[string]any
	for {
		frame, _ := s.next(400 * time.Millisecond)
		if frame == nil {
			return out
		}
		out = append(out, frame)
	}
}

// drain is the frames with a topic until the socket is quiet, without the notify signals (sent after a write's
// answer, so they have no fixed place among its events).
func (s *lvSock) drain() []map[string]any {
	s.t.Helper()
	var out []map[string]any
	for _, frame := range s.rest() {
		if topic, ok := frame["topic"].(string); ok && topic != "notify" {
			out = append(out, frame)
		}
	}
	return out
}

// closedWithin waits for the server to close the socket and returns the close code and reason; it fails the
// test when the socket does not end within limit.
func (s *lvSock) closedWithin(limit time.Duration) (int, string) {
	s.t.Helper()
	deadline := time.Now().Add(limit)
	for s.end == nil {
		left := time.Until(deadline)
		if left <= 0 {
			s.t.Fatalf("the socket did not close within %s", limit)
		}
		s.next(left)
	}
	return s.end.closed, s.end.reason
}

func (s *lvSock) send(frame map[string]any) {
	s.t.Helper()
	if err := s.conn.WriteJSON(frame); err != nil {
		s.t.Fatal(err)
	}
}

func (s *lvSock) typing(conversation string) {
	s.t.Helper()
	s.send(map[string]any{"type": "typing", "conversation_id": conversation, "thread_root_id": nil})
}

// lvClient opens a live socket of u that has read its hello and the resync of a first connection.
func lvClient(u user) (*lvSock, map[string]any) {
	u.w.t.Helper()
	s := lvOpen(u, "")
	hello := s.hello()
	if frame := s.must(); frame["type"] != "resync" {
		u.w.t.Fatalf("no resync after the hello: %v", frame)
	}
	return s, hello
}

// lvReconnect opens a live socket of u that resumes after seq of epoch, and reads its hello.
func lvReconnect(u user, epoch string, after int) *lvSock {
	u.w.t.Helper()
	s := lvOpen(u, "epoch="+url.QueryEscape(epoch)+"&after="+strconv.Itoa(after))
	s.hello()
	return s
}

// lvWrite is a chat call that must succeed (any 2xx).
func lvWrite(u user, method, rest string, body any) map[string]any {
	u.w.t.Helper()
	status, decoded := u.call(method, rest, body)
	if status < 200 || status > 299 {
		u.w.t.Fatalf("%s %s: status %d: %v", method, rest, status, decoded)
	}
	object, _ := decoded.(map[string]any)
	return object
}

func lvTypes(t *testing.T, step string, frames []map[string]any, want ...string) {
	t.Helper()
	if got := eventTypes(frames); !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", step, got, want)
	}
}

func lvEvent(frame map[string]any) map[string]any {
	event, _ := frame["event"].(map[string]any)
	return event
}

func TestLvTheHandshakeNeedsASessionAndMembership(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		outsiderID := testdb.User(t, database, "outsider@example.com")
		outsider := user{w, outsiderID, testdb.Session(t, database, outsiderID)}
		// A refused handshake is an upgrade that closes at once: a browser can read the close code, and it
		// cannot read an HTTP status.
		for _, c := range []struct {
			who  user
			code int
		}{
			{user{w: w}, 4401},
			{user{w: w, token: "nothing"}, 4401},
			{outsider, 4403},
		} {
			s := lvOpen(c.who, "")
			if frame, closed := s.next(2 * time.Second); frame != nil || closed != c.code {
				t.Fatalf("token %q: frame %v, close %d, want close %d", c.who.token, frame, closed, c.code)
			}
		}

		s, hello := lvClient(owner)
		presence, _ := hello["presence"].([]any)
		if len(presence) == 0 {
			t.Fatalf("hello without presence: %v", hello)
		}
		first, _ := presence[0].(map[string]any)
		if first["user_id"] != owner.id.String() || first["status"] != "online" {
			t.Fatalf("presence %v, want the owner online", presence)
		}
		if hello["seq"] != float64(0) {
			t.Fatalf("hello seq %v, want 0", hello["seq"])
		}

		// A frame the server does not know closes the socket.
		s.send(map[string]any{"type": "shout"})
		if code, _ := s.closedWithin(2 * time.Second); code != 4400 {
			t.Fatalf("unknown frame: close %d, want 4400", code)
		}
	})
}

func TestLvChatEventsGoToTheMembersWhoMaySeeThem(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")
		general := owner.conversations()[0]
		ownerSocket, _ := lvClient(owner)
		adaSocket, hello := lvClient(ada)
		bobSocket, _ := lvClient(bob)
		if presence, _ := hello["presence"].([]any); len(presence) != 2 {
			t.Fatalf("Ada's hello presence: %v, want the owner and Ada", hello["presence"])
		}
		// Each earlier client saw the later ones come online.
		if frames := ownerSocket.drain(); len(frames) != 2 {
			t.Fatalf("owner after two clients: %q", eventTypes(frames))
		}
		lvTypes(t, "Ada after Bob", adaSocket.drain(), "presence presence")

		// A message in a public channel: everyone gets it; the others also get their new unread count, the
		// sender gets its own state.
		message := owner.send(general, "<@"+ada.id.String()+"> hello")["id"]
		frame, closed := adaSocket.next(2 * time.Second)
		if frame["seq"] != float64(1) || frame["topic"] != "chat" || lvEvent(frame)["type"] != "message.created" {
			t.Fatalf("Ada's first frame: %v (closed %d); owner %v; bob %v", frame, closed, eventTypes(ownerSocket.rest()), eventTypes(bobSocket.rest()))
		}
		if lvEvent(frame)["message"].(map[string]any)["id"] != message {
			t.Fatalf("Ada's message: %v, want %v", frame, message)
		}
		// The mention made an inbox item: Ada's inbox is told to refresh. Bob's is not.
		inbox, _ := adaSocket.next(2 * time.Second)
		if inbox["topic"] != "inbox" || lvEvent(inbox)["type"] != "changed" {
			t.Fatalf("Ada's inbox frame: %v", inbox)
		}
		state, _ := adaSocket.next(2 * time.Second)
		if lvEvent(state)["type"] != "state.changed" {
			t.Fatalf("Ada's state frame: %v", state)
		}
		counts := lvEvent(state)["state"].(map[string]any)
		if counts["unread_count"] != float64(1) || counts["mention_count"] != float64(1) {
			t.Fatalf("Ada's state: %v, want 1 unread and 1 mention", counts)
		}
		// The server may send Ada a notify frame (she is at this tab, so no push); it is not required.
		if frame, _ := adaSocket.next(400 * time.Millisecond); frame != nil && frame["topic"] != "notify" {
			t.Fatalf("Ada got more: %v", frame)
		}
		lvTypes(t, "Bob after the message", bobSocket.drain(), "chat message.created", "chat state.changed")
		lvTypes(t, "owner after the message", ownerSocket.drain(), "chat message.created", "chat state.changed")

		// A private channel of the owner and Ada: Bob gets nothing about it.
		secret := owner.channel("secret", "private", ada)
		owner.send(secret, "Only for us")
		lvTypes(t, "Ada after the private channel", adaSocket.drain(),
			"chat conversation.changed", "chat state.changed", "chat message.created", "chat state.changed")
		lvTypes(t, "Bob after the private channel", bobSocket.drain())

		// A thread reply: the root's author follows the thread and gets its state.
		ownerSocket.drain()
		ada.send(general, "A reply", map[string]any{"thread_root_id": message})
		lvTypes(t, "owner after the reply", ownerSocket.drain(),
			"chat message.created", "chat message.updated", "chat thread.changed")
		// Bob does not follow the thread: he sees the reply and the root's new summary only.
		lvTypes(t, "Bob after the reply", bobSocket.drain(), "chat message.created", "chat message.updated")

		// Typing goes to the others who can read the conversation, and only from a member of it.
		adaSocket.drain()
		adaSocket.typing(secret)
		typing, _ := ownerSocket.next(2 * time.Second)
		if _, numbered := typing["seq"]; numbered {
			t.Fatalf("typing is numbered: %v", typing)
		}
		want := map[string]any{"type": "typing", "conversation_id": secret, "thread_root_id": nil,
			"user_id": ada.id.String()}
		if !reflect.DeepEqual(lvEvent(typing), want) {
			t.Fatalf("typing frame %v, want event %v", typing, want)
		}
		lvTypes(t, "Bob after typing in the private channel", bobSocket.drain())
		bobSocket.typing(secret)
		lvTypes(t, "owner after Bob typed in the private channel", ownerSocket.drain())
	})
}

func TestLvAClientThatReconnectsGetsWhatItMissedOrAResync(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := owner.conversations()[0]
		s, hello := lvClient(ada)
		epoch := hello["epoch"].(string)

		owner.send(general, "One")
		// Ada sees the message and her state; the owner's own state has a number she never sees.
		if frame, _ := s.next(2 * time.Second); frame["seq"] != float64(1) {
			t.Fatalf("Ada's first frame: %v, want seq 1", frame)
		}
		frame, _ := s.next(2 * time.Second)
		if frame["seq"] != float64(3) {
			t.Fatalf("Ada's state: %v, want seq 3", frame)
		}
		last := num(frame, "seq")
		s.conn.Close()
		owner.send(general, "Two")

		// Same epoch and a number the buffer still has: the missed events, no resync.
		s = lvReconnect(ada, epoch, last)
		missed, _ := s.next(2 * time.Second)
		if lvEvent(missed)["type"] != "message.created" || lvEvent(missed)["message"].(map[string]any)["body"] != "Two" {
			t.Fatalf("the missed message: %v", missed)
		}
		for _, frame := range s.rest() {
			if frame["type"] == "resync" {
				t.Fatalf("a replay with a resync: %v", frame)
			}
		}

		// Another epoch (the server restarted): fetch everything again.
		s = lvReconnect(ada, "older", 3)
		if frame, closed := s.next(2 * time.Second); frame["type"] != "resync" {
			t.Fatalf("another epoch: %v (closed %d), want a resync", frame, closed)
		}
	})
}

func TestLvAReplayLeavesOutConversationsTheUserLost(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		guest := w.join("guest", "guest")
		shared := owner.channel("with-guest", "private", guest)
		s, hello := lvClient(guest)
		epoch := hello["epoch"].(string)
		s.drain()
		last := num(hello, "seq")
		s.conn.Close()

		// Sent while the guest could read the channel, but replayed after the guest lost it.
		owner.send(shared, "Before removal")
		lvWrite(owner, "DELETE", "/chat/conversations/"+shared+"/members/"+guest.id.String(), nil)

		s = lvReconnect(guest, epoch, last)
		lvTypes(t, "the replay", s.rest(), "chat conversation.removed")
	})
}

func TestLvARemovedMemberLosesTheLiveSocketAtOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		ada := w.join("ada", "member")
		s, _ := lvClient(ada)

		// The member removal route (another package) deletes the membership and revalidates the sockets.
		if _, err := database.Pool().ExecContext(context.Background(),
			"DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2", w.workspace, ada.id); err != nil {
			t.Fatal(err)
		}
		live.Of(database).RevalidateHere(&w.workspace)

		// The socket re-checks every 15 s; the removal makes it check now.
		if code, _ := s.closedWithin(5 * time.Second); code != 4401 {
			t.Fatalf("removed member: close %d, want 4401", code)
		}
	})
}

func TestLvAServerThatStopsClosesLiveSocketsWithServiceRestart(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := newWorld(t, database)
		s, _ := lvClient(owner)
		live.Of(database).Shutdown()
		code, reason := s.closedWithin(10 * time.Second)
		if code != 1012 || reason != "server restarting" {
			t.Fatalf("close %d %q, want 1012 \"server restarting\"", code, reason)
		}
	})
}

func TestLvAGuestConnectionGetsOnlyItsOwnConversations(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		guest := w.join("guest", "guest")
		general := owner.conversations()[0]
		ownerSocket, _ := lvClient(owner)
		guestSocket, hello := lvClient(guest)
		epoch := hello["epoch"].(string)
		// No presence of the workspace's members, and none of the ones who come online later.
		if presence, ok := hello["presence"].([]any); !ok || len(presence) != 0 {
			t.Fatalf("guest's hello presence: %v, want []", hello["presence"])
		}
		ada := w.join("ada", "member")
		adaSocket, _ := lvClient(ada)
		lvTypes(t, "guest after Ada came online", guestSocket.drain())
		ownerSocket.drain()

		// Nothing of a public channel: messages, typing, categories.
		owner.send(general, "Public news")
		adaSocket.typing(general)
		lvWrite(owner, "POST", "/chat/categories", map[string]any{"name": "Projects"})
		lvTypes(t, "guest after public events", guestSocket.drain())

		// Everything of its private channel.
		shared := owner.channel("with-guest", "private", guest)
		owner.send(shared, "Hello guest")
		seen := guestSocket.drain()
		types := eventTypes(seen)
		if !slices.Contains(types, "chat message.created") {
			t.Fatalf("guest after its channel's message: %q", types)
		}
		for _, frame := range seen {
			if frame["topic"] != "chat" {
				t.Fatalf("guest got a frame of another topic: %q", types)
			}
		}
		ownerSocket.drain()
		ownerSocket.typing(shared)
		if frame, _ := guestSocket.next(2 * time.Second); lvEvent(frame)["type"] != "typing" {
			t.Fatalf("guest after typing in its channel: %v", frame)
		}

		// A replay leaves out the public events too.
		guestSocket.conn.Close()
		s := lvReconnect(guest, epoch, 0)
		var bodies []string
		for _, frame := range s.rest() {
			event := lvEvent(frame)
			if frame["type"] == "resync" || event["type"] == "categories.changed" {
				t.Fatalf("guest's replay has %v", frame)
			}
			if event["type"] == "message.created" {
				bodies = append(bodies, event["message"].(map[string]any)["body"].(string))
			}
		}
		if !slices.Equal(bodies, []string{"Hello guest"}) {
			t.Fatalf("guest's replay: messages %q, want only \"Hello guest\"", bodies)
		}
	})
}
