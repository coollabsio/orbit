package realtime_test

// realtime_test.go: the events a write publishes, replay, and the /events socket over the HTTP server (its
// refusals, frames, cursor and the instant close of a removed member).

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/realtime"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d6_rt_", test)
}

// record writes one successful audit row of the workspace in its own transaction (a write's audit row).
func record(t *testing.T, database *db.Database, workspaceID id.ID, action, resource string, metadata any) {
	t.Helper()
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: action, Outcome: audit.Success,
		ResourceType: resource, RequestID: "test", Metadata: metadata, Now: timestamp.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func replay(t *testing.T, database *db.Database, workspaceID id.ID, after *int64) *realtime.Events {
	t.Helper()
	events, err := realtime.Replay(context.Background(), database, workspaceID, after)
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func cursor(n int64) *int64 { return &n }

func TestSuccessfulWorkspaceWritesHaveTransactionalOrderedNotifications(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		workspaceID := id.New()
		write := func(commit bool) {
			tx, err := database.ImmediateTransaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			for i := 0; i < 2; i++ {
				resource := id.New()
				if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: "task.updated", Outcome: audit.Success,
					ResourceType: "task", ResourceID: &resource, RequestID: "test", Now: timestamp.Now()}); err != nil {
					t.Fatal(err)
				}
			}
			// A failed write's row is no change.
			if err := audit.Record(ctx, tx, workspaceID, audit.Entry{Action: "task.updated", Outcome: audit.Failure,
				ResourceType: "task", RequestID: "test", Now: timestamp.Now()}); err != nil {
				t.Fatal(err)
			}
			if commit {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
		}
		write(true)
		write(false)
		rows, err := database.Pool().QueryContext(ctx,
			"SELECT sequence FROM outbox_events WHERE workspace_id = $1 ORDER BY sequence", workspaceID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var sequences []int64
		for rows.Next() {
			var n int64
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			sequences = append(sequences, n)
		}
		if !reflect.DeepEqual(sequences, []int64{1, 2}) {
			t.Fatalf("sequences %v, want [1 2] (the rolled back write and the failure publish nothing)", sequences)
		}
	})
}

func TestReplayResyncsExpiredInvalidAndMissingCursorsAndIsWorkspaceScoped(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		workspaceID := id.New()
		record(t, database, workspaceID, "task.updated", "task", nil)
		for _, after := range []*int64{nil, cursor(-1), cursor(2)} {
			events := replay(t, database, workspaceID, after)
			if events.Kind != "resync_required" || !events.WorkspacesChanged || !events.ProfileChanged {
				t.Fatalf("cursor %v: %+v, want a resync that marks everything", after, events)
			}
		}
		events := replay(t, database, workspaceID, cursor(0))
		if events.Kind != "workspace.changed" || events.Sequence != "1" || events.WorkspacesChanged || events.ProfileChanged {
			t.Fatalf("after 0: %+v", events)
		}
		if other := replay(t, database, id.New(), nil); other.Sequence != "0" {
			t.Fatalf("another workspace: sequence %s, want 0", other.Sequence)
		}
		// The events are gone (retention): an old cursor resyncs; the current one is still fine.
		if _, err := database.Pool().Exec("DELETE FROM outbox_events"); err != nil {
			t.Fatal(err)
		}
		if kind := replay(t, database, workspaceID, cursor(0)).Kind; kind != "resync_required" {
			t.Fatalf("after 0 with no events kept: %s", kind)
		}
		if kind := replay(t, database, workspaceID, cursor(1)).Kind; kind != "workspace.changed" {
			t.Fatalf("current cursor: %s", kind)
		}
	})
}

func TestReplayMarksWorkspaceProfileAndViewChanges(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		workspaceID := id.New()
		record(t, database, workspaceID, "task.updated", "task", nil)
		record(t, database, workspaceID, "workspace.updated", "workspace", nil)
		if !replay(t, database, workspaceID, cursor(0)).WorkspacesChanged || !replay(t, database, workspaceID, cursor(1)).WorkspacesChanged {
			t.Fatal("a range with a workspace change must mark workspaces_changed")
		}
		if current := replay(t, database, workspaceID, cursor(2)); current.WorkspacesChanged || current.ProfileChanged {
			t.Fatalf("nothing new: %+v", current)
		}
		record(t, database, workspaceID, "member.profile_updated", "user", nil)
		if profile := replay(t, database, workspaceID, cursor(2)); !profile.ProfileChanged || profile.WorkspacesChanged {
			t.Fatalf("profile change: %+v", profile)
		}

		views := id.New()
		for _, action := range []string{"saved_view.created", "saved_view.updated", "saved_view.deleted"} {
			record(t, database, views, action, "saved_view", nil)
		}
		if got := replay(t, database, views, cursor(0)); !got.ViewsOnly || got.WorkspacesChanged || got.Kind != "workspace.changed" {
			t.Fatalf("only view changes: %+v", got)
		}
		record(t, database, views, "task.updated", "task", nil)
		for i, after := range []*int64{cursor(0), cursor(3), cursor(4), nil} {
			if replay(t, database, views, after).ViewsOnly {
				t.Fatalf("cursor %d of [0 3 4 none]: views_only on a mixed, empty or resync range", i)
			}
		}
	})
}

func TestReplayNamesThePullRequestsThatChangedOnGithub(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		workspaceID := id.New()
		for _, pull := range []string{"acme/repo#12", "acme/repo#12", "acme/other#3"} {
			record(t, database, workspaceID, "github.pull.changed", "github_pull", map[string]any{"pull": pull})
		}
		events := replay(t, database, workspaceID, cursor(0))
		if !reflect.DeepEqual(events.GithubPulls, []string{"acme/other#3", "acme/repo#12"}) || !events.GithubOnly || events.ViewsOnly {
			t.Fatalf("pull changes: %+v", events)
		}
		record(t, database, workspaceID, "github.pull.changed", "task", map[string]any{})
		if replay(t, database, workspaceID, cursor(0)).GithubOnly {
			t.Fatal("a range with another change is not github_only")
		}
		latest := replay(t, database, workspaceID, cursor(4))
		if encoded, _ := json.Marshal(latest); !strings.Contains(string(encoded), `"github_pulls":[]`) {
			t.Fatalf("nothing new: %s, want an empty github_pulls", encoded)
		}
	})
}

// world is a workspace served by the /events route behind a real HTTP server.
type world struct {
	t         *testing.T
	database  *db.Database
	server    *httptest.Server
	workspace id.ID
	owner     id.ID
	token     string
}

func newWorld(t *testing.T, database *db.Database) *world {
	router := httpx.NewRouter()
	realtime.Register(router, session.NewAuthenticator(database, session.SecureCookies()), database)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	owner := testdb.User(t, database, "owner@example.com")
	return &world{t: t, database: database, server: server, workspace: testdb.Workspace(t, database, owner, "Acme"),
		owner: owner, token: testdb.Session(t, database, owner)}
}

func (w *world) url(query string) string {
	u := "ws" + strings.TrimPrefix(w.server.URL, "http") + "/api/v1/workspaces/" + w.workspace.String() + "/events"
	if query != "" {
		u += "?" + query
	}
	return u
}

// dial opens the socket with token; it returns the HTTP status and body when the upgrade is refused.
func (w *world) dial(token, query string) (*sock, int, string) {
	w.t.Helper()
	header := http.Header{}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	conn, response, err := websocket.DefaultDialer.Dial(w.url(query), header)
	if err != nil {
		if response == nil {
			w.t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		return nil, response.StatusCode, string(body)
	}
	w.t.Cleanup(func() { conn.Close() })
	s := &sock{t: w.t, conn: conn, in: make(chan received, 64)}
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				code := -1
				if closeErr, ok := err.(*websocket.CloseError); ok {
					code = closeErr.Code
				}
				s.in <- received{closed: code}
				return
			}
			s.in <- received{frame: data}
		}
	}()
	return s, http.StatusSwitchingProtocols, ""
}

type sock struct {
	t    *testing.T
	conn *websocket.Conn
	in   chan received
}

// received is a frame, or the end of the socket with its close code (1005: a close frame without a code;
// -1: no close frame).
type received struct {
	frame  []byte
	closed int
}

// next is the next frame or end within limit; nil and 0 when nothing comes.
func (s *sock) next(limit time.Duration) ([]byte, int) {
	select {
	case got := <-s.in:
		return got.frame, got.closed
	case <-time.After(limit):
		return nil, 0
	}
}

func (s *sock) event() map[string]any {
	s.t.Helper()
	frame, closed := s.next(5 * time.Second)
	if frame == nil {
		s.t.Fatalf("no frame (closed %d)", closed)
	}
	var event map[string]any
	if err := json.Unmarshal(frame, &event); err != nil {
		s.t.Fatal(err)
	}
	return event
}

func TestEventsSocketRefusesBeforeTheUpgrade(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		outsider := testdb.User(t, database, "outsider@example.com")
		suspended := testdb.User(t, database, "suspended@example.com")
		testdb.Member(t, database, w.workspace, suspended, "member")
		suspendedToken := testdb.Session(t, database, suspended)
		if _, err := database.Pool().Exec("UPDATE users SET suspended_at = $1 WHERE id = $2", timestamp.Now(), suspended); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name, token, query string
			status             int
			body               string
		}{
			{"no session", "", "", 401, ""},
			{"unknown session", "nope", "", 401, ""},
			{"not a member", testdb.Session(t, database, outsider), "", 403, ""},
			// Session authentication already refuses a suspended user.
			{"suspended", suspendedToken, "", 401, ""},
			{"bad cursor", w.token, "after=x", 400, "Failed to deserialize query string: after: invalid digit found in string"},
			{"two cursors", w.token, "after=1&after=2", 400, "Failed to deserialize query string: duplicate field `after`"},
			{"too large", w.token, "after=9223372036854775808", 400, "Failed to deserialize query string: after: number too large to fit in target type"},
		} {
			_, status, body := w.dial(c.token, c.query)
			if status != c.status || body != c.body {
				t.Errorf("%s: %d %q, want %d %q", c.name, status, body, c.status, c.body)
			}
		}
		if _, err := database.Pool().Exec("UPDATE workspaces SET deleted_at = $1 WHERE id = $2", timestamp.Now(), w.workspace); err != nil {
			t.Fatal(err)
		}
		if _, status, _ := w.dial(w.token, ""); status != 403 {
			t.Errorf("workspace in the trash: %d, want 403", status)
		}
	})
}

func TestEventsSocketSendsChangesAfterItsCursor(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		// Without a cursor: a resync at once.
		s, _, _ := w.dial(w.token, "")
		if first := s.event(); first["kind"] != "resync_required" || first["sequence"] != "0" {
			t.Fatalf("first frame %v", first)
		}
		record(t, database, w.workspace, "task.updated", "task", nil)
		changed := s.event()
		if changed["kind"] != "workspace.changed" || changed["sequence"] != "1" || changed["workspaces_changed"] != false {
			t.Fatalf("after a write: %v", changed)
		}
		// Reconnect with the current cursor: nothing; with an older one: the change.
		current, _, _ := w.dial(w.token, "after=1")
		if frame, closed := current.next(1500 * time.Millisecond); frame != nil || closed != 0 {
			t.Fatalf("current cursor: frame %s, closed %d", frame, closed)
		}
		older, _, _ := w.dial(w.token, "after=0")
		if got := older.event(); got["kind"] != "workspace.changed" || got["sequence"] != "1" {
			t.Fatalf("older cursor: %v", got)
		}
		// A frame from the client ends the socket with a close frame without a code.
		if err := current.conn.WriteMessage(websocket.TextMessage, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		if frame, closed := current.next(5 * time.Second); frame != nil || closed != websocket.CloseNoStatusReceived {
			t.Fatalf("after a client frame: frame %s, closed %d, want 1005", frame, closed)
		}
	})
}

// A removed member loses the socket at once, not at the next 15-second check (the removal calls the
// revalidation hook).
func TestARemovedMemberLosesTheEventsSocketAtOnce(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w := newWorld(t, database)
		ada := testdb.User(t, database, "ada@example.com")
		testdb.Member(t, database, w.workspace, ada, "member")
		s, status, _ := w.dial(testdb.Session(t, database, ada), "after=0")
		if status != http.StatusSwitchingProtocols {
			t.Fatalf("status %d", status)
		}
		if _, err := database.Pool().Exec("DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2", w.workspace, ada); err != nil {
			t.Fatal(err)
		}
		live.Of(database).RevalidateHere(&w.workspace)
		if frame, closed := s.next(5 * time.Second); frame != nil || closed != websocket.CloseNoStatusReceived {
			t.Fatalf("removed member: frame %s, closed %d, want the socket closed (1005)", frame, closed)
		}
	})
}
