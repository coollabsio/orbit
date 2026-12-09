package pagecomments_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pagecomments"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type object = map[string]any

type client struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c client) call(method, path, body string) (int, object) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	var decoded object
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func (c client) must(status int, method, path, body string) object {
	c.t.Helper()
	got, decoded := c.call(method, path, body)
	if got != status {
		c.t.Fatalf("%s %s: %d %v, want %d", method, path, got, decoded, status)
	}
	return decoded
}

type fixture struct {
	database                          *db.Database
	owner, member, admin              client
	ownerID, memberID, adminID        id.ID
	pagesBase, teamspacePage, private string
}

func setup(t *testing.T, database *db.Database) *fixture {
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	pages.Register(router, auth, pages.NewStore(database))
	pagecomments.Register(router, auth, pagecomments.NewStore(database))
	ownerID := testdb.User(t, database, "owner@example.com")
	memberID := testdb.User(t, database, "member@example.com")
	adminID := testdb.User(t, database, "admin@example.com")
	workspaceID := testdb.Workspace(t, database, ownerID, "Acme")
	testdb.Member(t, database, workspaceID, memberID, "member")
	testdb.Member(t, database, workspaceID, adminID, "admin")
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := teamspaces.InsertDefault(ctx, tx, workspaceID, ownerID, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f := &fixture{database: database, owner: client{t, router, testdb.Session(t, database, ownerID)},
		member: client{t, router, testdb.Session(t, database, memberID)},
		admin:  client{t, router, testdb.Session(t, database, adminID)}, ownerID: ownerID, memberID: memberID,
		adminID: adminID, pagesBase: "/api/v1/workspaces/" + workspaceID.String() + "/pages"}
	f.teamspacePage = f.pagesBase + "/" + f.owner.must(201, "POST", f.pagesBase, `{"title":"Shared"}`)["id"].(string)
	f.private = f.pagesBase + "/" + f.owner.must(201, "POST", f.pagesBase, `{"title":"Mine","private":true}`)["id"].(string)
	return f
}

func text(value string) string {
	return `[{"type":"paragraph","content":[{"type":"text","text":"` + value + `","styles":{}}]}]`
}

func mention(userID id.ID, name string) string {
	return `[{"type":"paragraph","content":[{"type":"text","text":"hi ","styles":{}},` +
		`{"type":"mention","props":{"userId":"` + userID.String() + `","name":"` + name + `"}}]}]`
}

func (f *fixture) count(query string, args ...any) int {
	var n int
	if err := f.database.Pool().QueryRow(query, args...).Scan(&n); err != nil {
		panic(err)
	}
	return n
}

func run(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d4_", func(t *testing.T, database *db.Database) { test(t, setup(t, database)) })
}

func TestThreadsAndRepliesAreVisibleToEveryoneWhoSeesThePage(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		threads := f.teamspacePage + "/threads"
		thread := f.member.must(201, "POST", threads, `{"body":`+text("Looks good")+`,"quote":"  the plan  "}`)
		comments := thread["comments"].([]any)
		first := comments[0].(object)
		if thread["quote"] != "the plan" || thread["resolved"] != false || thread["version"] != 0.0 ||
			len(comments) != 1 || first["body_text"] != "Looks good" || first["author_id"] != f.memberID.String() ||
			fmt.Sprint(first["mentioned_user_ids"]) != "[]" {
			t.Fatalf("thread: %v", thread)
		}
		path := threads + "/" + thread["id"].(string)
		reply := f.owner.must(201, "POST", path+"/comments", `{"body":`+text("Thanks")+`}`)
		if reply["thread_id"] != thread["id"] || reply["edited_at"] != nil {
			t.Fatalf("reply: %v", reply)
		}
		resolved := f.owner.must(200, "POST", path+"/resolve", "")
		if resolved["resolved"] != true || resolved["resolved_by"] != f.ownerID.String() || resolved["version"] != 2.0 {
			t.Fatalf("resolve: %v", resolved)
		}
		if again := f.member.must(200, "POST", path+"/resolve", ""); again["version"] != 2.0 {
			t.Fatalf("resolve again: %v", again)
		}
		f.member.must(201, "POST", path+"/comments", `{"body":`+text("Resolved threads take replies")+`}`)
		reopened := f.member.must(200, "POST", path+"/reopen", "")
		if reopened["resolved"] != false || reopened["resolved_at"] != nil || reopened["resolved_by"] != nil {
			t.Fatalf("reopen: %v", reopened)
		}
		list := f.admin.must(200, "GET", threads, "")["items"].([]any)
		if len(list) != 1 || len(list[0].(object)["comments"].([]any)) != 3 {
			t.Fatalf("list: %v", list)
		}
		if n := f.count("SELECT COUNT(*) FROM audit_events WHERE action IN ('page.thread_created', " +
			"'page.comment_created', 'page.thread_resolved', 'page.thread_reopened')"); n != 5 {
			t.Fatalf("audit rows: %d", n)
		}
	})
}

func TestHiddenPagesAndBadIdsAnswerPageNotFound(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		thread := f.owner.must(201, "POST", f.private+"/threads", `{"body":`+text("note to self")+`}`)
		for _, c := range []struct{ method, path, body string }{
			{"GET", f.private + "/threads", ""},
			{"POST", f.private + "/threads", `{"body":` + text("x") + `}`},
			{"POST", f.private + "/threads/" + thread["id"].(string) + "/resolve", ""},
			{"POST", f.teamspacePage + "/threads/nope/resolve", ""},
			{"GET", f.pagesBase + "/nope/threads", ""},
		} {
			if status, body := f.member.call(c.method, c.path, c.body); status != 404 || body["code"] != "page_not_found" {
				t.Errorf("%s %s: %d %v", c.method, c.path, status, body)
			}
		}
		unknown := id.New().String()
		if status, body := f.member.call("POST", f.teamspacePage+"/threads/"+unknown+"/resolve", ""); status != 404 ||
			body["code"] != "page_comment_not_found" {
			t.Fatalf("unknown thread: %d %v", status, body)
		}
		// The thread of another page is unknown here.
		if status, _ := f.owner.call("POST", f.teamspacePage+"/threads/"+thread["id"].(string)+"/resolve", ""); status != 404 {
			t.Fatalf("other page's thread: %d", status)
		}
		f.owner.must(204, "DELETE", f.private+"?expected_version=0", "")
		f.owner.must(404, "GET", f.private+"/threads", "")
	})
}

func TestCommentInputIsValidated(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		threads := f.teamspacePage + "/threads"
		for _, c := range []struct {
			body, code, detail string
			status             int
		}{
			{`{"body":[]}`, "validation_failed", "body", 422},
			{`{"body":null}`, "validation_failed", "body", 422},
			{`{"body":` + text("   ") + `}`, "validation_failed", "body", 422},
			{`{"body":[{"type":"paragraph","content":[{"type":"mention","props":{"userId":"nope"}}]}]}`,
				"validation_failed", "mentions", 422},
			{`{"body":` + text(strings.Repeat("x", 10_001)) + `}`, "validation_failed", "body", 422},
			{`{}`, "invalid_request", "", 400},
			{`{"body":` + text("x") + `,"quote":null}`, "invalid_request", "", 400},
			{`{"body":` + text("x") + `,"extra":1}`, "invalid_request", "", 400},
		} {
			status, body := f.member.call("POST", threads, c.body)
			if status != c.status || body["code"] != c.code || (c.detail != "" && body["detail"] != c.detail) {
				t.Errorf("%.80s: %d %v", c.body, status, body)
			}
		}
		if status, body := f.member.call("POST", threads, `{"body":"`+strings.Repeat("x", 130*1024)+`"}`); status != 413 {
			t.Fatalf("too large: %d %v", status, body)
		}
		long := f.member.must(201, "POST", threads, `{"body":`+text("q")+`,"quote":"`+strings.Repeat("é", 1_200)+`"}`)
		if quote := long["quote"].(string); len([]rune(quote)) != 1_000 {
			t.Fatalf("quote kept %d characters", len([]rune(quote)))
		}
	})
}

func TestOnlyAuthorsEditOrDeleteTheirComments(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		threads := f.teamspacePage + "/threads"
		thread := f.member.must(201, "POST", threads, `{"body":`+text("first")+`}`)
		path := threads + "/" + thread["id"].(string)
		comment := path + "/comments/" + thread["comments"].([]any)[0].(object)["id"].(string)
		if status, body := f.owner.call("PATCH", comment, `{"body":`+text("hijack")+`}`); status != 403 ||
			body["code"] != "page_comment_forbidden" {
			t.Fatalf("other's edit: %d %v", status, body)
		}
		edited := f.member.must(200, "PATCH", comment, `{"body":`+text("first, edited")+`}`)
		if edited["body_text"] != "first, edited" || edited["edited_at"] == nil {
			t.Fatalf("edit: %v", edited)
		}
		f.owner.must(403, "DELETE", comment, "")
		reply := f.owner.must(201, "POST", path+"/comments", `{"body":`+text("reply")+`}`)
		// The placeholder keeps its place; the thread stays while a live comment is left.
		f.member.must(204, "DELETE", comment, "")
		f.member.must(404, "DELETE", comment, "")
		listed := f.member.must(200, "GET", threads, "")["items"].([]any)[0].(object)["comments"].([]any)
		gone := listed[0].(object)
		if len(listed) != 2 || gone["deleted_at"] == nil || gone["body_text"] != "" || fmt.Sprint(gone["body"]) != "[]" {
			t.Fatalf("placeholder: %v", listed)
		}
		f.owner.must(204, "DELETE", path+"/comments/"+reply["id"].(string), "")
		if n := f.count("SELECT COUNT(*) FROM page_threads"); n != 0 {
			t.Fatalf("threads left: %d", n)
		}
	})
}

func TestThreadCreatorsDeleteThreadsWithoutRepliesAndModeratorsAlways(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		threads := f.teamspacePage + "/threads"
		thread := f.member.must(201, "POST", threads, `{"body":`+text("mine")+`}`)
		path := threads + "/" + thread["id"].(string)
		f.member.must(201, "POST", path+"/comments", `{"body":`+text("my own reply")+`}`)
		f.owner.must(201, "POST", path+"/comments", `{"body":`+text("someone else")+`}`)
		if status, body := f.member.call("DELETE", path, ""); status != 409 || body["code"] != "page_thread_has_replies" {
			t.Fatalf("with replies: %d %v", status, body)
		}
		other := f.owner.must(201, "POST", threads, `{"body":`+text("owner's")+`}`)
		// The workspace owner moderates comments; a plain member may not delete someone else's thread.
		if status, _ := f.member.call("DELETE", threads+"/"+other["id"].(string), ""); status != 403 {
			t.Fatalf("member deletes other's thread: %d", status)
		}
		f.admin.must(204, "DELETE", path, "")
		solo := f.member.must(201, "POST", threads, `{"body":`+text("solo")+`}`)
		f.member.must(204, "DELETE", threads+"/"+solo["id"].(string), "")
		if n := f.count("SELECT COUNT(*) FROM page_comments"); n != 1 {
			t.Fatalf("comments left: %d", n)
		}
	})
}

func TestMentionsNotifyVisibleMembersOnce(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		threads := f.teamspacePage + "/threads"
		thread := f.owner.must(201, "POST", threads, `{"body":`+mention(f.memberID, "Member")+`}`)
		first := thread["comments"].([]any)[0].(object)
		if first["body_text"] != "hi @Member" || fmt.Sprint(first["mentioned_user_ids"]) != "["+f.memberID.String()+"]" {
			t.Fatalf("mention: %v", first)
		}
		comment := threads + "/" + thread["id"].(string) + "/comments/" + first["id"].(string)
		// Editing keeps the old mention: no second notification. Mentioning yourself never notifies.
		f.owner.must(200, "PATCH", comment, `{"body":`+mention(f.memberID, "M")+`}`)
		f.owner.must(200, "PATCH", comment, `{"body":`+mention(f.ownerID, "Me")+`}`)
		f.owner.must(200, "PATCH", comment, `{"body":`+mention(f.memberID, "M")+`}`)
		// A mention that goes and comes back hits the comment's dedupe key: still one notification.
		if n := f.count("SELECT COUNT(*) FROM notifications WHERE kind = 'page_comment_mentioned' "+
			"AND recipient_user_id = $1", f.memberID); n != 1 {
			t.Fatalf("notifications for member: %d", n)
		}
		if n := f.count("SELECT COUNT(*) FROM notifications WHERE recipient_user_id = $1", f.ownerID); n != 0 {
			t.Fatalf("self mention notified: %d", n)
		}
		// On a private page only its owner can be mentioned.
		private := f.owner.must(201, "POST", f.private+"/threads", `{"body":`+mention(f.memberID, "Member")+`}`)
		if ids := private["comments"].([]any)[0].(object)["mentioned_user_ids"].([]any); len(ids) != 0 {
			t.Fatalf("private mention: %v", ids)
		}
		// Deleting the comment drops its notifications.
		f.owner.must(204, "DELETE", comment, "")
		if n := f.count("SELECT COUNT(*) FROM notifications WHERE page_comment_id = $1", first["id"]); n != 0 {
			t.Fatalf("notifications kept: %d", n)
		}
	})
}

func TestBodiesKeepParagraphTextLinksAndMentionsOnly(t *testing.T) {
	user := id.New()
	value, err := doc.Parse([]byte(`[
		{"id": "a", "type": "paragraph", "props": {"textColor": "default", "evil": "<x>"},
		 "content": [
			{"type": "text", "text": "Hi ", "styles": {"bold": true, "textColor": "red"}},
			{"type": "mention", "props": {"userId": "` + user.String() + `", "name": "Ann"}},
			{"type": "link", "href": "javascript:alert(1)", "content": [{"type": "text", "text": " x", "styles": {}}]},
			{"type": "link", "href": "https://example.com", "content": [{"type": "text", "text": " y", "styles": {}}]},
			{"type": "image", "props": {}}
		 ],
		 "children": [{"type": "paragraph", "content": "nested"}]},
		{"type": "heading", "content": [{"type": "text", "text": "dropped"}]}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	body, err := pagecomments.ParseBody(value)
	if err != nil {
		t.Fatal(err)
	}
	if body.Text() != "Hi @Ann x y" || !reflect.DeepEqual(body.Mentions(), []id.ID{user}) {
		t.Fatalf("text %q mentions %v", body.Text(), body.Mentions())
	}
	want := `[{"children":[],"content":[{"styles":{"bold":true},"text":"Hi ","type":"text"},` +
		`{"props":{"name":"Ann","userId":"` + user.String() + `"},"type":"mention"},` +
		`{"styles":{},"text":" x","type":"text"},` +
		`{"content":[{"styles":{},"text":" y","type":"text"}],"href":"https://example.com","type":"link"}],` +
		`"id":"a","props":{"textColor":"default"},"type":"paragraph"}]`
	if got := string(doc.Marshal(pagecomments.Blocks(body))); got != want {
		t.Fatalf("blocks\n got %s\nwant %s", got, want)
	}
}

func TestEmptyOrMalformedBodiesAreInvalid(t *testing.T) {
	for _, raw := range []string{
		`[]`, `{}`,
		`[{"type": "paragraph", "content": []}]`,
		`[{"type": "paragraph", "content": [{"type": "text", "text": "   "}]}]`,
		`[{"type": "paragraph", "content": [{"type": "mention", "props": {"userId": "nope"}}]}]`,
	} {
		value, err := doc.Parse([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pagecomments.ParseBody(value); err == nil {
			t.Errorf("%s was accepted", raw)
		}
	}
}
