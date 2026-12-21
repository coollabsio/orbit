package chat_test

// helpers_test.go: the workspace, users and HTTP and socket clients that the chat tests share.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// eachBackend runs test on SQLite and, with ORBIT_TEST_POSTGRES_URL, on a Postgres database of this agent.
func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d6_chat_", test)
}

// testAppKey encrypts the signing secrets of the tests' webhooks.
var testAppKey = [32]byte{1, 2, 3}

// world is one workspace served by the chat routes behind a real HTTP server (the live socket needs one).
type world struct {
	t         *testing.T
	database  *db.Database
	server    *httptest.Server
	workspace id.ID
}

// user is a signed-in user of the world.
type user struct {
	w     *world
	id    id.ID
	token string
}

func newWorld(t *testing.T, database *db.Database) (*world, user) {
	t.Helper()
	router := httpx.NewRouter()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	chat.Register(router, session.NewAuthenticator(database, session.SecureCookies()),
		chat.NewStore(database).WithUploads(uploads), chat.Services{PublicOrigin: "https://orbit.test", AppKey: &testAppKey, Development: true})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	ownerID := testdb.User(t, database, "owner@example.com")
	w := &world{t: t, database: database, server: server, workspace: testdb.Workspace(t, database, ownerID, "Acme")}
	return w, user{w, ownerID, testdb.Session(t, database, ownerID)}
}

// join adds a user with role (admin, member or guest) to the workspace and signs it in.
func (w *world) join(name, role string) user {
	w.t.Helper()
	userID := testdb.User(w.t, w.database, name+"@example.com")
	testdb.Member(w.t, w.database, w.workspace, userID, role)
	return user{w, userID, testdb.Session(w.t, w.database, userID)}
}

// path is a path under /api/v1/workspaces/{workspace}.
func (w *world) path(rest string) string {
	return "/api/v1/workspaces/" + w.workspace.String() + rest
}

// call sends a request under the workspace path and decodes the JSON answer (nil for an empty body).
func (u user) call(method, rest string, body any) (int, any) {
	u.w.t.Helper()
	return u.raw(method, u.w.path(rest), body)
}

func (u user) raw(method, path string, body any) (int, any) {
	u.w.t.Helper()
	var text string
	switch b := body.(type) {
	case nil:
	case string:
		text = b
	default:
		encoded, err := json.Marshal(b)
		if err != nil {
			u.w.t.Fatal(err)
		}
		text = string(encoded)
	}
	request, err := http.NewRequest(method, u.w.server.URL+path, strings.NewReader(text))
	if err != nil {
		u.w.t.Fatal(err)
	}
	if text != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if u.token != "" {
		request.Header.Set("Authorization", "Bearer "+u.token)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		u.w.t.Fatal(err)
	}
	defer response.Body.Close()
	var decoded any
	if err := json.NewDecoder(response.Body).Decode(&decoded); err != nil && err.Error() != "EOF" {
		u.w.t.Fatalf("%s %s: %v", method, path, err)
	}
	return response.StatusCode, decoded
}

// must is call that fails the test unless the status is want; it returns the body as an object.
func (u user) must(want int, method, rest string, body any) map[string]any {
	u.w.t.Helper()
	status, decoded := u.call(method, rest, body)
	if status != want {
		u.w.t.Fatalf("%s %s: status %d, want %d: %v", method, rest, status, want, decoded)
	}
	object, _ := decoded.(map[string]any)
	return object
}

// list is must for an answer that is an array.
func (u user) list(method, rest string) []map[string]any {
	u.w.t.Helper()
	status, decoded := u.call(method, rest, nil)
	if status != http.StatusOK {
		u.w.t.Fatalf("%s %s: status %d: %v", method, rest, status, decoded)
	}
	return objects(decoded)
}

func objects(value any) []map[string]any {
	var out []map[string]any
	for _, item := range value.([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

// channel creates a channel (public or private) with these other members and returns its id. Every
// workspace already has #general (a trigger makes it).
func (u user) channel(name, kind string, members ...user) string {
	u.w.t.Helper()
	ids := []string{}
	for _, m := range members {
		ids = append(ids, m.id.String())
	}
	created := u.must(http.StatusOK, "POST", "/chat/conversations",
		map[string]any{"name": name, "kind": kind, "member_ids": ids})
	return result(created)["id"].(string)
}

// dm opens the DM of the caller and these users.
func (u user) dm(with ...user) string {
	u.w.t.Helper()
	ids := []string{}
	for _, m := range with {
		ids = append(ids, m.id.String())
	}
	return result(u.must(http.StatusOK, "POST", "/chat/dms", map[string]any{"user_ids": ids}))["id"].(string)
}

var nonces int

// send posts a message and returns it; extra holds more fields of the body (thread_root_id, also_in_channel, …).
func (u user) send(conversation, body string, extra ...map[string]any) map[string]any {
	u.w.t.Helper()
	nonces++
	request := map[string]any{"body": body, "nonce": fmt.Sprintf("n%d", nonces)}
	for _, e := range extra {
		for k, v := range e {
			request[k] = v
		}
	}
	return result(u.must(http.StatusOK, "POST", "/chat/conversations/"+conversation+"/messages", request))
}

// result is the record of a write's answer ({"result":…,"events":…,"seq":…}).
func result(written map[string]any) map[string]any {
	value, _ := written["result"].(map[string]any)
	return value
}

// state is the caller's state in a conversation, from GET /chat/states.
func (u user) state(conversation string) map[string]any {
	u.w.t.Helper()
	for _, s := range u.list("GET", "/chat/states") {
		if s["conversation_id"] == conversation {
			return s
		}
	}
	return nil
}

// conversations is the ids of the caller's conversation list.
func (u user) conversations() []string {
	u.w.t.Helper()
	var out []string
	for _, c := range u.list("GET", "/chat/conversations") {
		out = append(out, c["id"].(string))
	}
	return out
}

func contains(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

// num reads a JSON number field as an int.
func num(object map[string]any, field string) int {
	value, ok := object[field].(float64)
	if !ok {
		panic(fmt.Sprintf("%s is not a number in %v", field, object))
	}
	return int(value)
}

// socket is a live socket of a user; live_test.go reads it (lvOpen).
type socket struct {
	t    *testing.T
	conn *websocket.Conn
}

// dialLive opens /live with query (may be empty). It returns the HTTP status when the upgrade failed.
func (u user) dialLive(query string) (*socket, int) {
	u.w.t.Helper()
	url := "ws" + strings.TrimPrefix(u.w.server.URL, "http") + u.w.path("/live")
	if query != "" {
		url += "?" + query
	}
	header := http.Header{}
	if u.token != "" {
		header.Set("Authorization", "Bearer "+u.token)
	}
	conn, response, err := websocket.DefaultDialer.Dial(url, header)
	if err != nil {
		if response != nil {
			return nil, response.StatusCode
		}
		u.w.t.Fatal(err)
	}
	u.w.t.Cleanup(func() { conn.Close() })
	return &socket{u.w.t, conn}, http.StatusSwitchingProtocols
}

// eventTypes is "topic event-type" of each frame.
func eventTypes(frames []map[string]any) []string {
	var out []string
	for _, f := range frames {
		event, _ := f["event"].(map[string]any)
		out = append(out, fmt.Sprint(f["topic"], " ", event["type"]))
	}
	return out
}

// assertCountersExact fails when a stored counter differs from a count of the messages it stands for (the
// check of the counters).
func assertCountersExact(t *testing.T, database *db.Database, step string) {
	t.Helper()
	ctx := context.Background()
	queries := []string{
		"SELECT m.conversation_id FROM chat_members m JOIN chat_conversations c ON c.id = m.conversation_id " +
			"JOIN (SELECT m.conversation_id, m.user_id, COUNT(x.id) AS total, " +
			"CAST(COALESCE(SUM(CASE WHEN x.mention_channel <> 0 OR x.mention_here <> 0 THEN 1 ELSE 0 END), 0) AS BIGINT) AS broadcasts " +
			"FROM chat_members m LEFT JOIN chat_messages x ON x.conversation_id = m.conversation_id " +
			"AND (x.thread_root_id IS NULL OR x.also_in_channel = 1) AND x.kind = 'message' " +
			"AND x.deleted_at IS NULL AND (x.author_id <> m.user_id OR x.webhook_id IS NOT NULL OR x.bot_kind IS NOT NULL) " +
			"AND (m.last_read_message_id IS NULL OR x.id > m.last_read_message_id) " +
			"GROUP BY m.conversation_id, m.user_id) unread " +
			"ON unread.conversation_id = m.conversation_id AND unread.user_id = m.user_id " +
			"JOIN (SELECT m.conversation_id, m.user_id, COUNT(x.message_id) AS total " +
			"FROM chat_members m LEFT JOIN chat_message_mentions x " +
			"ON x.conversation_id = m.conversation_id AND x.user_id = m.user_id AND x.in_main = 1 " +
			"AND (m.last_read_message_id IS NULL OR x.message_id > m.last_read_message_id) " +
			"GROUP BY m.conversation_id, m.user_id) mentions " +
			"ON mentions.conversation_id = m.conversation_id AND mentions.user_id = m.user_id " +
			"WHERE c.message_count - m.read_count <> unread.total " +
			"OR m.mention_count <> mentions.total OR m.broadcast_count <> unread.broadcasts",
		"SELECT root_id FROM (SELECT t.root_id, t.user_id, r.reply_count - t.read_reply_count AS stored, " +
			"(SELECT COUNT(*) FROM chat_messages x WHERE x.thread_root_id = t.root_id " +
			"AND (x.author_id <> t.user_id OR x.bot_kind IS NOT NULL) " +
			"AND (t.last_read_reply_id IS NULL OR x.id > t.last_read_reply_id)) AS unread, " +
			"t.mention_count AS stored_mentions, " +
			"(SELECT COUNT(*) FROM chat_message_mentions x WHERE x.thread_root_id = t.root_id " +
			"AND x.user_id = t.user_id " +
			"AND (t.last_read_reply_id IS NULL OR x.message_id > t.last_read_reply_id)) AS mentions, " +
			"t.following FROM chat_thread_members t JOIN chat_messages r ON r.id = t.root_id) counts " +
			"WHERE stored <> unread OR (following = 1 AND stored_mentions <> mentions)",
		"SELECT id FROM (SELECT r.id, r.reply_count, " +
			"(SELECT COUNT(*) FROM chat_messages x WHERE x.thread_root_id = r.id) AS replies " +
			"FROM chat_messages r WHERE r.thread_root_id IS NULL) counts WHERE reply_count <> replies",
	}
	for i, query := range queries {
		rows, err := database.Pool().QueryContext(ctx, query)
		if err != nil {
			t.Fatalf("after %s: counter query %d: %v", step, i, err)
		}
		var wrong []string
		for rows.Next() {
			var value string
			if err := rows.Scan(&value); err != nil {
				t.Fatal(err)
			}
			wrong = append(wrong, value)
		}
		rows.Close()
		if len(wrong) > 0 {
			t.Fatalf("after %s: counter query %d is wrong for %v", step, i, wrong)
		}
	}
}
