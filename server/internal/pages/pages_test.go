package pages_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Behavior tests of pages, page options and page versions, through the router (without the platform middleware).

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

// must is call that expects status.
func (c client) must(status int, method, path, body string) object {
	c.t.Helper()
	got, decoded := c.call(method, path, body)
	if got != status {
		c.t.Fatalf("%s %s: %d %v, want %d", method, path, got, decoded, status)
	}
	return decoded
}

type fixture struct {
	database              *db.Database
	owner, member, admin  client
	ownerID, memberID     id.ID
	base                  string
	workspaceID, defaultT id.ID
}

func setup(t *testing.T, database *db.Database) *fixture {
	collab.ProjectPage = func(ctx context.Context, tx *sql.Tx, pageID, _ id.ID, blocks []any, editor *id.ID, audit bool,
		now timestamp.Millis) (bool, error) {
		return pages.ProjectCollabContent(ctx, tx, pageID, blocks, editor, audit, "collab", now)
	}
	t.Cleanup(func() {
		if hub := collab.Existing(database); hub != nil {
			hub.Shutdown(context.Background())
		}
	})
	router := httpx.NewRouter()
	pages.Register(router, session.NewAuthenticator(database, session.SecureCookies()), pages.NewStore(database))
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
	defaultTeamspace, err := teamspaces.DefaultTeamspace(ctx, database.Pool(), workspaceID)
	if err != nil || defaultTeamspace == nil {
		t.Fatal(err)
	}
	return &fixture{database: database, owner: client{t, router, testdb.Session(t, database, ownerID)},
		member: client{t, router, testdb.Session(t, database, memberID)},
		admin:  client{t, router, testdb.Session(t, database, adminID)}, ownerID: ownerID, memberID: memberID,
		base: "/api/v1/workspaces/" + workspaceID.String() + "/pages", workspaceID: workspaceID,
		defaultT: *defaultTeamspace}
}

// age moves a timestamp back so that two writes in one millisecond still have an order.
func (f *fixture) age(query string, args ...any) {
	if _, err := f.database.Pool().Exec(query, args...); err != nil {
		panic(err)
	}
}

func (f *fixture) page(p object) string { return f.base + "/" + p["id"].(string) }

func items(body object) []object {
	var list []object
	for _, item := range body["items"].([]any) {
		list = append(list, item.(object))
	}
	return list
}

func ids(list []object) string {
	var out []string
	for _, item := range list {
		key := "id"
		if _, ok := item["page_id"]; ok {
			key = "page_id"
		}
		out = append(out, item["title"].(string)+"@"+fmt.Sprint(item["position"]))
		_ = key
	}
	return strings.Join(out, ",")
}

func paragraph(text string) string {
	return `[{"id":"b1","type":"paragraph","props":{},"content":[{"type":"text","text":"` + text +
		`","styles":{}}],"children":[]}]`
}

func run(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d4_", func(t *testing.T, database *db.Database) { test(t, setup(t, database)) })
}

func TestPagesCanBeCreatedReadUpdatedAndListedInTreeOrder(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		first := f.owner.must(201, "POST", f.base, `{"title":"First"}`)
		if first["teamspace_id"] != f.defaultT.String() || first["private"] != false || first["kind"] != "page" ||
			first["version"] != 0.0 || first["position"] != 0.0 || first["collab_epoch"] == "" ||
			first["updated_by_user"].(object)["display_name"] != "owner@example.com" {
			t.Fatalf("create: %v", first)
		}
		second := f.owner.must(201, "POST", f.base, `{"title":"Second","position":0}`)
		child := f.owner.must(201, "POST", f.base, `{"title":"Child","parent_id":"`+first["id"].(string)+`","icon":"🚀"}`)
		if child["parent_id"] != first["id"] || child["icon"] != "🚀" {
			t.Fatalf("child: %v", child)
		}
		if got := ids(items(f.member.must(200, "GET", f.base, ""))); got != "Second@0,First@1,Child@0" {
			t.Fatalf("tree: %s", got)
		}
		updated := f.owner.must(200, "PATCH", f.page(first), `{"expected_version":0,"title":"Renamed","content":`+
			paragraph("hello world")+`,"cover_position":"50,12.5","full_width":true}`)
		if updated["version"] != 1.0 || updated["title"] != "Renamed" || updated["full_width"] != true ||
			updated["cover_position"] != "50,12.5" {
			t.Fatalf("update: %v", updated)
		}
		read := f.member.must(200, "GET", f.page(first), "")
		if read["title"] != "Renamed" || !strings.Contains(fmt.Sprint(read["content"]), "hello world") {
			t.Fatalf("read: %v", read)
		}
		var text string
		if err := f.database.Pool().QueryRow("SELECT content_text FROM pages WHERE id = $1", first["id"]).
			Scan(&text); err != nil || text != "hello world" {
			t.Fatalf("content_text %q %v", text, err)
		}
		for page, title := range map[any]string{first["id"]: "Renamed", child["id"]: "Child"} {
			var key string
			if err := f.database.Pool().QueryRow("SELECT title_key FROM pages WHERE id = $1", page).Scan(&key); err != nil ||
				key != databases.TextKey(title) {
				t.Fatalf("title_key of %s: %q %v", title, key, err)
			}
		}
		descendants := items(f.owner.must(200, "GET", f.page(first)+"/descendants", ""))
		if len(descendants) != 1 || descendants[0]["id"] != child["id"] {
			t.Fatalf("descendants: %v", descendants)
		}
		// A layout-only change is not an edit: the last editor stays.
		layout := f.member.must(200, "PATCH", f.page(first), `{"expected_version":1,"full_width":false}`)
		if layout["updated_by"] != f.ownerID.String() || layout["version"] != 2.0 {
			t.Fatalf("layout: %v", layout)
		}
		_ = second
	})
}

func TestPageInputIsValidated(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{}`)
		for _, c := range []struct {
			method, path, body string
			status             int
			code, detail       string
		}{
			{"POST", f.base, `{"title":"` + strings.Repeat("x", 501) + `"}`, 422, "validation_failed", "title"},
			{"POST", f.base, `{"position":-1}`, 422, "validation_failed", "position"},
			{"POST", f.base, `{"kind":"folder"}`, 400, "invalid_request", ""},
			{"POST", f.base, `{"unknown":1}`, 400, "invalid_request", ""},
			{"POST", f.base, `{"parent_id":"nope"}`, 404, "page_not_found", ""},
			{"POST", f.base, `{"teamspace_id":"nope"}`, 404, "teamspace_not_found", ""},
			{"POST", f.base, `{"private":true,"teamspace_id":"` + f.defaultT.String() + `"}`, 422, "validation_failed", "teamspace_id"},
			{"PATCH", f.page(page), `{"expected_version":0,"content":{}}`, 422, "validation_failed", "content"},
			{"PATCH", f.page(page), `{"expected_version":0,"cover_url":"ftp://x"}`, 422, "validation_failed", "cover_url"},
			{"PATCH", f.page(page), `{"expected_version":0,"cover_url":"/api/v1/workspaces/x"}`, 422, "validation_failed", "cover_url"},
			{"PATCH", f.page(page), `{"expected_version":0,"cover_position":"101,0"}`, 422, "validation_failed", "cover_position"},
			{"PATCH", f.page(page), `{"expected_version":0,"cover_position":".5,1"}`, 422, "validation_failed", "cover_position"},
			{"POST", f.page(page) + "/move", `{"expected_version":0,"position":0}`, 400, "invalid_request", ""},
			{"GET", f.base + "/recent?limit=51", "", 422, "validation_failed", "limit"},
			{"GET", f.page(page) + "/versions?limit=0", "", 422, "validation_failed", "limit"},
			{"GET", f.page(page) + "/versions/nope", "", 404, "page_version_not_found", ""},
			{"GET", f.base + "/nope", "", 404, "page_not_found", ""},
		} {
			status, body := f.owner.call(c.method, c.path, c.body)
			if status != c.status || body["code"] != c.code || (c.detail != "" && body["detail"] != c.detail) {
				t.Errorf("%s %s %s: %d %v", c.method, c.path, c.body, status, body)
			}
		}
		if status, body := f.owner.call("PATCH", f.page(page), `{"expected_version":0,"cover_url":"https://example.com/a.png"}`); status != 200 ||
			body["cover_url"] != "https://example.com/a.png" {
			t.Fatalf("cover: %d %v", status, body)
		}
		// Unauthenticated callers get 401 before anything else.
		anonymous := client{t, f.owner.router, "nope"}
		if status, _ := anonymous.call("GET", f.base, ""); status != 401 {
			t.Fatalf("anonymous: %d", status)
		}
	})
}

func TestMovesRenumberSiblingsAndRejectCycles(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		a := f.owner.must(201, "POST", f.base, `{"title":"A"}`)
		b := f.owner.must(201, "POST", f.base, `{"title":"B"}`)
		c := f.owner.must(201, "POST", f.base, `{"title":"C","parent_id":"`+a["id"].(string)+`"}`)
		moved := f.owner.must(200, "POST", f.page(b)+"/move", `{"expected_version":0,"parent_id":"`+a["id"].(string)+`","position":0}`)
		if moved["parent_id"] != a["id"] || moved["position"] != 0.0 || moved["dropped_values"] != 0.0 {
			t.Fatalf("move: %v", moved)
		}
		if got := ids(items(f.owner.must(200, "GET", f.base, ""))); got != "A@0,B@0,C@1" {
			t.Fatalf("tree: %s", got)
		}
		if _, body := f.owner.call("POST", f.page(a)+"/move", `{"expected_version":0,"parent_id":"`+c["id"].(string)+`","position":0}`); body["detail"] != "parent_id" {
			t.Fatalf("cycle: %v", body)
		}
		if _, body := f.owner.call("POST", f.page(a)+"/move", `{"expected_version":0,"parent_id":"`+a["id"].(string)+`","position":0}`); body["detail"] != "parent_id" {
			t.Fatalf("self: %v", body)
		}
		// A dry run changes nothing and keeps the version.
		dry := f.owner.must(200, "POST", f.page(c)+"/move", `{"expected_version":0,"parent_id":null,"position":0,"dry_run":true}`)
		if dry["parent_id"] != nil || dry["version"] != 0.0 {
			t.Fatalf("dry run: %v", dry)
		}
		if got := f.owner.must(200, "GET", f.page(c), ""); got["parent_id"] != a["id"] {
			t.Fatalf("after dry run: %v", got)
		}
	})
}

func TestStaleVersionsReturnConflictsWithTheCurrentPage(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"P"}`)
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":0,"title":"Q"}`)
		status, body := f.member.call("PATCH", f.page(page), `{"expected_version":0,"title":"R"}`)
		conflict, _ := body["conflict"].(object)
		if status != 409 || body["code"] != "conflict" || conflict["current_version"] != 1.0 ||
			conflict["current"].(object)["title"] != "Q" {
			t.Fatalf("conflict: %d %v", status, body)
		}
		if status, _ := f.member.call("DELETE", f.page(page)+"?expected_version=0", ""); status != 409 {
			t.Fatalf("delete conflict: %d", status)
		}
	})
}

func TestTrashTakesTheLiveSubtreeAndRestoreBringsBackThatBatch(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		root := f.owner.must(201, "POST", f.base, `{"title":"Root"}`)
		child := f.owner.must(201, "POST", f.base, `{"title":"Child","parent_id":"`+root["id"].(string)+`"}`)
		earlier := f.owner.must(201, "POST", f.base, `{"title":"Earlier","parent_id":"`+child["id"].(string)+`"}`)
		f.owner.must(204, "DELETE", f.page(earlier)+"?expected_version=0", "")
		f.age("UPDATE pages SET deleted_at = deleted_at - 1000 WHERE id = $1", earlier["id"])
		f.owner.must(204, "DELETE", f.page(root)+"?expected_version=0", "")
		if list := items(f.owner.must(200, "GET", f.base, "")); len(list) != 0 {
			t.Fatalf("live: %v", list)
		}
		trash := items(f.owner.must(200, "GET", f.base+"/trash", ""))
		if len(trash) != 2 || trash[0]["id"] != root["id"] || trash[0]["can_purge"] != true {
			t.Fatalf("trash: %v", trash)
		}
		detail := f.member.must(200, "GET", f.base+"/trash/"+root["id"].(string), "")
		if detail["deleted_by"] != f.ownerID.String() || detail["can_purge"] != false ||
			len(detail["sub_pages"].([]any)) != 1 {
			t.Fatalf("trashed page: %v", detail)
		}
		f.owner.must(404, "GET", f.page(child), "")
		restored := f.owner.must(200, "POST", f.page(root)+"/restore", `{"expected_version":1}`)
		if restored["deleted_at"] != nil || restored["version"] != 2.0 {
			t.Fatalf("restore: %v", restored)
		}
		if got := ids(items(f.owner.must(200, "GET", f.base, ""))); got != "Root@0,Child@0" {
			t.Fatalf("after restore: %s", got)
		}
		// The page trashed on its own earlier stays in the trash, and comes back at the root of its space when its
		// parent is gone... here its parent is live again, so it goes back under it.
		f.owner.must(200, "POST", f.page(earlier)+"/restore", `{"expected_version":1}`)
	})
}

func TestTrashRemovesPageBlocksLinkingToTheTrashedBatch(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		target := f.owner.must(201, "POST", f.base, `{"title":"Target"}`)
		linking := f.owner.must(201, "POST", f.base, `{"title":"Linking"}`)
		f.owner.must(200, "PATCH", f.page(linking), `{"expected_version":0,"content":[`+
			`{"id":"p","type":"page","props":{"pageId":"`+target["id"].(string)+`"},"content":[],"children":[]},`+
			`{"id":"k","type":"paragraph","props":{},"content":[{"type":"text","text":"kept","styles":{}}],"children":[]}]}`)
		f.owner.must(204, "DELETE", f.page(target)+"?expected_version=0", "")
		content := fmt.Sprint(f.owner.must(200, "GET", f.page(linking), "")["content"])
		if strings.Contains(content, target["id"].(string)) || !strings.Contains(content, "kept") {
			t.Fatalf("content: %s", content)
		}
	})
}

func TestSearchMatchesTitlesAndBodyTextOfVisiblePages(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		body := f.owner.must(201, "POST", f.base, `{"title":"Notes"}`)
		f.owner.must(200, "PATCH", f.page(body), `{"expected_version":0,"content":`+paragraph("the launch plan is ready")+`}`)
		titled := f.owner.must(201, "POST", f.base, `{"title":"Launch über alles"}`)
		f.owner.must(201, "POST", f.base, `{"title":"Launch secret","private":true}`)
		result := items(f.member.must(200, "GET", f.base+"/search?q=laun", ""))
		if len(result) != 2 || result[0]["id"] != titled["id"] || result[1]["id"] != body["id"] {
			t.Fatalf("search: %v", result)
		}
		if highlights := result[0]["title_highlights"].([]any); len(highlights) != 1 ||
			highlights[0].(object)["end"] != 6.0 {
			t.Fatalf("title highlights: %v", result[0])
		}
		if !strings.Contains(result[1]["snippet"].(string), "launch plan") {
			t.Fatalf("snippet: %v", result[1])
		}
		if result := items(f.member.must(200, "GET", f.base+"/search?q=uber", "")); len(result) != 1 {
			t.Fatalf("diacritics: %v", result)
		}
		if result := items(f.member.must(200, "GET", f.base+"/search?q=%22%20*", "")); len(result) != 0 {
			t.Fatalf("blank: %v", result)
		}
		if status, _ := f.member.call("GET", f.base+"/search?q="+strings.Repeat("x", 201), ""); status != 422 {
			t.Fatalf("long query: %d", status)
		}
	})
}

func TestPrivatePagesAreInvisibleToOtherMembers(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		private := f.member.must(201, "POST", f.base, `{"title":"Mine","private":true}`)
		if private["private"] != true || private["teamspace_id"] != nil {
			t.Fatalf("private: %v", private)
		}
		sub := f.member.must(201, "POST", f.base, `{"title":"Sub","parent_id":"`+private["id"].(string)+`"}`)
		if sub["private"] != true {
			t.Fatalf("sub: %v", sub)
		}
		f.owner.must(404, "GET", f.page(private), "")
		f.owner.must(404, "PATCH", f.page(private), `{"expected_version":0,"title":"x"}`)
		if list := items(f.owner.must(200, "GET", f.base, "")); len(list) != 0 {
			t.Fatalf("owner tree: %v", list)
		}
		if _, body := f.member.call("POST", f.base, `{"title":"x","parent_id":"`+private["id"].(string)+`","private":false}`); body["detail"] != "private" {
			t.Fatalf("contradiction: %v", body)
		}
	})
}

func TestOnlyCreatorsAndAdminsMoveTeamspacePagesIntoAPrivateSpace(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		owners := f.owner.must(201, "POST", f.base, `{"title":"Owner's"}`)
		status, body := f.member.call("POST", f.page(owners)+"/move", `{"expected_version":0,"parent_id":null,"private":true,"position":0}`)
		if status != 403 || body["code"] != "workspace_action_forbidden" {
			t.Fatalf("member: %d %v", status, body)
		}
		mine := f.member.must(201, "POST", f.base, `{"title":"Member's"}`)
		moved := f.member.must(200, "POST", f.page(mine)+"/move", `{"expected_version":0,"parent_id":null,"private":true,"position":0}`)
		if moved["private"] != true {
			t.Fatalf("own move: %v", moved)
		}
		f.admin.must(200, "POST", f.page(owners)+"/move", `{"expected_version":0,"parent_id":null,"private":true,"position":0}`)
		var count int
		if err := f.database.Pool().QueryRow("SELECT COUNT(*) FROM audit_events WHERE action = 'page.moved_to_private'").
			Scan(&count); err != nil || count != 2 {
			t.Fatalf("audit %d %v", count, err)
		}
	})
}

func TestDeleteForeverPurgesATrashedBatchByPermission(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"Gone"}`)
		f.owner.must(201, "POST", f.base, `{"title":"Sub","parent_id":"`+page["id"].(string)+`"}`)
		if status, body := f.owner.call("DELETE", f.page(page)+"/permanent?expected_version=0", ""); status != 409 ||
			body["code"] != "page_not_trashed" {
			t.Fatalf("live: %d %v", status, body)
		}
		f.owner.must(204, "DELETE", f.page(page)+"?expected_version=0", "")
		if status, body := f.member.call("DELETE", f.page(page)+"/permanent?expected_version=1", ""); status != 403 ||
			body["detail"] != "Only workspace owners and administrators may delete teamspace pages forever." {
			t.Fatalf("member: %d %v", status, body)
		}
		f.admin.must(204, "DELETE", f.page(page)+"/permanent?expected_version=1", "")
		var count int
		if err := f.database.Pool().QueryRow("SELECT COUNT(*) FROM pages").Scan(&count); err != nil || count != 0 {
			t.Fatalf("pages left: %d %v", count, err)
		}
		var metadata string
		if err := f.database.Pool().QueryRow("SELECT metadata_json FROM audit_events WHERE action = 'page.purged'").
			Scan(&metadata); err != nil || metadata != `{"pages":2}` {
			t.Fatalf("audit %s %v", metadata, err)
		}
	})
}

func TestEmptyTrashPurgesOnlyWhatTheCallerMayPurge(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		shared := f.owner.must(201, "POST", f.base, `{"title":"Shared"}`)
		private := f.member.must(201, "POST", f.base, `{"title":"Mine","private":true}`)
		f.owner.must(204, "DELETE", f.page(shared)+"?expected_version=0", "")
		f.member.must(204, "DELETE", f.page(private)+"?expected_version=0", "")
		if result := f.member.must(200, "POST", f.base+"/trash/empty", ""); result["purged"] != 1.0 {
			t.Fatalf("member: %v", result)
		}
		if result := f.owner.must(200, "POST", f.base+"/trash/empty", ""); result["purged"] != 1.0 {
			t.Fatalf("owner: %v", result)
		}
	})
}

func TestDuplicateCopiesAPageOrSubtreeAfterTheOriginal(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		original := f.owner.must(201, "POST", f.base, `{"title":"Plan"}`)
		after := f.owner.must(201, "POST", f.base, `{"title":"After"}`)
		child := f.owner.must(201, "POST", f.base, `{"title":"Child","parent_id":"`+original["id"].(string)+`"}`)
		f.owner.must(200, "PATCH", f.page(original), `{"expected_version":0,"content":[`+
			`{"id":"p","type":"page","props":{"pageId":"`+child["id"].(string)+`"},"content":[],"children":[]},`+
			`{"id":"l","type":"paragraph","props":{},"content":[{"type":"link","href":"/docs/`+after["id"].(string)+
			`","content":[{"type":"text","text":"after","styles":{}}]}],"children":[]}]}`)
		copied := f.member.must(201, "POST", f.page(original)+"/duplicate", `{"include_children":true}`)
		if copied["title"] != "Plan (copy)" || copied["position"] != 1.0 || copied["creator_id"] != f.memberID.String() {
			t.Fatalf("copy: %v", copied)
		}
		tree := items(f.owner.must(200, "GET", f.base, ""))
		if got := ids(tree); got != "Plan@0,Plan (copy)@1,After@2,Child@0,Child@0" {
			t.Fatalf("tree: %s", got)
		}
		content := fmt.Sprint(copied["content"])
		if strings.Contains(content, child["id"].(string)) || !strings.Contains(content, after["id"].(string)) {
			t.Fatalf("remap: %s", content)
		}
		bare := f.owner.must(201, "POST", f.page(after)+"/duplicate", `{}`)
		if bare["title"] != "After (copy)" {
			t.Fatalf("bare: %v", bare)
		}
	})
}

func TestFavoritesAreIdempotentOrderedAndReorderable(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		a := f.owner.must(201, "POST", f.base, `{"title":"A"}`)
		b := f.owner.must(201, "POST", f.base, `{"title":"B"}`)
		c := f.owner.must(201, "POST", f.base, `{"title":"C"}`)
		for _, p := range []object{a, b, c, a} {
			f.owner.must(200, "PUT", f.page(p)+"/favorite", "")
		}
		if got := ids(items(f.owner.must(200, "GET", f.base+"/favorites", ""))); got != "A@0,B@1,C@2" {
			t.Fatalf("favorites: %s", got)
		}
		moved := f.owner.must(200, "POST", f.base+"/favorites/"+c["id"].(string)+"/move", `{"position":0}`)
		if got := ids(items(moved)); got != "C@0,A@1,B@2" {
			t.Fatalf("moved: %s", got)
		}
		// A trashed favorite hides and returns in place on restore.
		f.owner.must(204, "DELETE", f.page(a)+"?expected_version=0", "")
		if got := ids(items(f.owner.must(200, "GET", f.base+"/favorites", ""))); got != "C@0,B@1" {
			t.Fatalf("hidden: %s", got)
		}
		f.owner.must(200, "POST", f.page(a)+"/restore", `{"expected_version":1}`)
		if got := ids(items(f.owner.must(200, "GET", f.base+"/favorites", ""))); got != "C@0,A@1,B@2" {
			t.Fatalf("restored: %s", got)
		}
		if list := items(f.member.must(200, "GET", f.base+"/favorites", "")); len(list) != 0 {
			t.Fatalf("personal: %v", list)
		}
		f.owner.must(204, "DELETE", f.page(b)+"/favorite", "")
		f.owner.must(204, "DELETE", f.page(b)+"/favorite", "")
		if status, _ := f.owner.call("POST", f.base+"/favorites/"+b["id"].(string)+"/move", `{"position":0}`); status != 404 {
			t.Fatalf("move non-favorite: %d", status)
		}
	})
}

func TestRecentPagesFollowVisits(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		a := f.owner.must(201, "POST", f.base, `{"title":"A"}`)
		b := f.owner.must(201, "POST", f.base, `{"title":"B"}`)
		f.owner.must(204, "POST", f.page(a)+"/visit", "")
		f.age("UPDATE page_visits SET visited_at = visited_at - 1000 WHERE page_id = $1", a["id"])
		f.owner.must(204, "POST", f.page(b)+"/visit", "")
		recent := items(f.owner.must(200, "GET", f.base+"/recent?limit=1", ""))
		if len(recent) != 1 || recent[0]["id"] != b["id"] || recent[0]["visited_at"] == nil {
			t.Fatalf("recent: %v", recent)
		}
	})
}

func TestLockedPagesRefuseContentWritesButNotLayout(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"Locked"}`)
		locked := f.member.must(200, "POST", f.page(page)+"/lock", `{"locked":true}`)
		if locked["version"] != 1.0 || locked["locked_by"].(object)["id"] != f.memberID.String() {
			t.Fatalf("lock: %v", locked)
		}
		if again := f.member.must(200, "POST", f.page(page)+"/lock", `{"locked":true}`); again["version"] != 1.0 {
			t.Fatalf("lock again: %v", again)
		}
		if status, body := f.owner.call("PATCH", f.page(page), `{"expected_version":1,"title":"x"}`); status != 423 ||
			body["code"] != "page_locked" {
			t.Fatalf("locked write: %d %v", status, body)
		}
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":1,"full_width":true}`)
		unlocked := f.owner.must(200, "POST", f.page(page)+"/lock", `{"locked":false}`)
		if unlocked["locked_at"] != nil || unlocked["locked_by"] != nil {
			t.Fatalf("unlock: %v", unlocked)
		}
	})
}

func TestVersionsKeepThePreviousStateAndRestoreIt(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"Doc"}`)
		// The page counts from its creation: an edit 10 minutes later stores the previous state.
		if _, err := f.database.Pool().Exec("UPDATE pages SET created_at = created_at - 700000 WHERE id = $1",
			page["id"]); err != nil {
			t.Fatal(err)
		}
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":0,"content":`+paragraph("first")+`}`)
		if _, err := f.database.Pool().Exec("UPDATE page_versions SET created_at = created_at - 700000"); err != nil {
			t.Fatal(err)
		}
		f.member.must(200, "PATCH", f.page(page), `{"expected_version":1,"title":"Doc 2","content":`+paragraph("second")+`}`)
		list := f.owner.must(200, "GET", f.page(page)+"/versions?limit=1", "")
		versions := items(list)
		if len(versions) != 1 || versions[0]["kind"] != "auto" || versions[0]["title"] != "Doc" || list["next_cursor"] == nil {
			t.Fatalf("versions: %v", list)
		}
		older := f.owner.must(200, "GET", f.page(page)+"/versions?cursor="+list["next_cursor"].(string), "")
		if len(items(older)) != 1 || older["next_cursor"] != nil {
			t.Fatalf("older: %v", older)
		}
		if status, body := f.owner.call("GET", f.page(page)+"/versions?cursor=nope", ""); status != 400 ||
			body["code"] != "invalid_cursor" {
			t.Fatalf("cursor: %d %v", status, body)
		}
		version := f.owner.must(200, "GET", f.page(page)+"/versions/"+versions[0]["id"].(string), "")
		if !strings.Contains(fmt.Sprint(version["content"]), "first") {
			t.Fatalf("version: %v", version)
		}
		restored := f.owner.must(200, "POST", f.page(page)+"/versions/"+versions[0]["id"].(string)+"/restore",
			`{"expected_version":2}`)
		if restored["title"] != "Doc" || !strings.Contains(fmt.Sprint(restored["content"]), "first") ||
			restored["version"] != 3.0 {
			t.Fatalf("restored: %v", restored)
		}
		newest := items(f.owner.must(200, "GET", f.page(page)+"/versions", ""))[0]
		if newest["kind"] != "restore" || newest["title"] != "Doc 2" ||
			newest["created_by"].(object)["id"] != f.memberID.String() {
			t.Fatalf("restore version: %v", newest)
		}
	})
}

func TestMentionsNotifyNewlyMentionedMembersOnce(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		mention := `[{"id":"m1","type":"paragraph","props":{},"content":[{"type":"mention","props":{"userId":"` +
			f.memberID.String() + `","name":"Member"}}],"children":[]}]`
		page := f.owner.must(201, "POST", f.base, `{"title":"Hi"}`)
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":0,"content":`+mention+`}`)
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":1,"content":`+paragraph("x")+`}`)
		f.owner.must(200, "PATCH", f.page(page), `{"expected_version":2,"content":`+mention+`}`)
		var count int
		var block string
		if err := f.database.Pool().QueryRow("SELECT COUNT(*), MAX(page_block_id) FROM notifications "+
			"WHERE kind = 'page_mentioned' AND recipient_user_id = $1", f.memberID).Scan(&count, &block); err != nil ||
			count != 1 || block != "m1" {
			t.Fatalf("notifications %d %q %v", count, block, err)
		}
		var text string
		if err := f.database.Pool().QueryRow("SELECT content_text FROM pages WHERE id = $1", page["id"]).Scan(&text); err != nil ||
			text != "@Member" {
			t.Fatalf("text %q %v", text, err)
		}
	})
}

func TestPagesAreIsolatedBetweenWorkspaces(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		page := f.owner.must(201, "POST", f.base, `{"title":"Here"}`)
		strangerID := testdb.User(t, f.database, "stranger@example.com")
		otherWorkspace := testdb.Workspace(t, f.database, strangerID, "Other")
		stranger := client{t, f.owner.router, testdb.Session(t, f.database, strangerID)}
		stranger.must(404, "GET", f.page(page), "")
		stranger.must(404, "GET", f.base, "")
		stranger.must(404, "GET", "/api/v1/workspaces/"+otherWorkspace.String()+"/pages/"+page["id"].(string), "")
	})
}

// Rows of a database keep sparse positions: creating, moving, trashing and restoring one row through the page
// routes writes no other row, and the rows stay in order.
func TestDatabaseRowsKeepTheirPlaceThroughThePageRoutes(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		database := f.owner.must(201, "POST", f.base, `{"title":"DB","kind":"database"}`)
		parent := `"parent_id":"` + database["id"].(string) + `"`
		rows := map[string]object{}
		for _, title := range []string{"A", "B", "C"} {
			rows[title] = f.owner.must(201, "POST", f.base, `{"title":"`+title+`",`+parent+`}`)
		}
		order := func() (string, map[string]int64) {
			t.Helper()
			result, err := f.database.Pool().Query("SELECT title, position FROM pages WHERE parent_id = $1 AND "+
				"deleted_at IS NULL ORDER BY position, id", database["id"])
			if err != nil {
				t.Fatal(err)
			}
			defer result.Close()
			var titles []string
			positions := map[string]int64{}
			for result.Next() {
				var title string
				var position int64
				if err := result.Scan(&title, &position); err != nil {
					t.Fatal(err)
				}
				titles, positions[title] = append(titles, title), position
			}
			return strings.Join(titles, ","), positions
		}
		_, before := order()
		rows["Mid"] = f.owner.must(201, "POST", f.base, `{"title":"Mid","position":1,`+parent+`}`)
		got, after := order()
		if got != "A,Mid,B,C" {
			t.Fatalf("after create: %s", got)
		}
		for title, position := range before {
			if after[title] != position {
				t.Fatalf("create moved %s from %d to %d", title, position, after[title])
			}
		}
		f.owner.must(204, "DELETE", f.page(rows["B"])+"?expected_version=0", "")
		f.owner.must(200, "POST", f.page(rows["B"])+"/restore", `{"expected_version":1}`)
		if got, _ := order(); got != "A,Mid,B,C" {
			t.Fatalf("after restore: %s", got)
		}
		f.owner.must(200, "POST", f.page(rows["C"])+"/move", `{"expected_version":0,`+parent+`,"position":0}`)
		outside := f.owner.must(201, "POST", f.base, `{"title":"P"}`)
		f.owner.must(200, "POST", f.page(outside)+"/move", `{"expected_version":0,`+parent+`,"position":0}`)
		if got, _ := order(); got != "C,A,Mid,B,P" {
			t.Fatalf("after moves: %s", got)
		}
	})
}

// A duplicate of a database with more rows than a write batch copies the database in the request and its rows in
// the docs.copy_rows job: every row in order with its values, links and sub-pages, and a link between two rows
// points at the other row's copy. A run after a stop skips the rows already copied.
func TestADuplicateOfALargeDatabaseCopiesItsRowsInAJob(t *testing.T) {
	run(t, func(t *testing.T, f *fixture) {
		databases.Register(f.owner.router, session.NewAuthenticator(f.database, session.SecureCookies()),
			databases.NewStore(f.database))
		database := f.owner.must(201, "POST", f.base, `{"title":"Tasks","kind":"database"}`)
		databaseID := database["id"].(string)
		properties := "/api/v1/workspaces/" + f.workspaceID.String() + "/databases/" + databaseID + "/properties"
		points := f.owner.must(201, "POST", properties, `{"name":"Points","type":"number"}`)["id"].(string)
		related := f.owner.must(201, "POST", properties, `{"name":"Next","type":"relation","config":`+
			`{"database_id":"`+databaseID+`","limit":"none","two_way":false}}`)["id"].(string)
		const seeded = 450
		rows := make([]id.ID, seeded)
		for i := range rows {
			rows[i] = id.New()
		}
		ctx, now := context.Background(), timestamp.Now()
		tx, err := f.database.Pool().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		exec := func(query string, args ...any) {
			t.Helper()
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		for i, row := range rows {
			content := "[]"
			if i == 0 {
				content = `[{"id":"l","type":"paragraph","props":{},"content":[{"type":"link","href":"/docs/` +
					rows[300].String() + `","content":[{"type":"text","text":"later","styles":{}}]}],"children":[]}]`
			}
			exec("INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, content_json, position, "+
				"creator_id, updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $9)",
				row, f.workspaceID, databaseID, f.defaultT, fmt.Sprintf("Row %03d", i), content, 1_000+i, f.ownerID, now)
			exec("INSERT INTO page_property_values (page_id, property_id, workspace_id, value_json, updated_by, "+
				"updated_at) VALUES ($1, $2, $3, $4, $5, $6)", row, points, f.workspaceID, fmt.Sprint(i), f.ownerID, now)
			if i > 0 {
				exec("INSERT INTO page_relations (property_id, page_id, related_page_id, workspace_id, position, "+
					"created_at) VALUES ($1, $2, $3, $4, 0, $5)", related, row, rows[i-1], f.workspaceID, now)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		f.owner.must(201, "POST", f.base, `{"title":"Notes","parent_id":"`+rows[seeded-1].String()+`"}`)

		copied := f.owner.must(201, "POST", f.page(database)+"/duplicate", `{}`)
		copyID := copied["id"].(string)
		count := func(query string, args ...any) int {
			t.Helper()
			var n int
			if err := f.database.Pool().QueryRow(query, args...).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count("SELECT COUNT(*) FROM pages WHERE parent_id = $1", copyID); n != 0 {
			t.Fatalf("the request copied %d rows", n)
		}
		var payload []byte
		if err := f.database.Pool().QueryRow("SELECT payload_json FROM jobs WHERE kind = $1",
			pages.CopyRowsJob).Scan(&payload); err != nil {
			t.Fatal(err)
		}
		store := pages.NewStore(f.database)
		if err := store.RunCopyRowsBatch(ctx, payload); err != nil {
			t.Fatal(err)
		}
		if n := count("SELECT COUNT(*) FROM pages WHERE parent_id = $1", copyID); n != pages.CopyBatch {
			t.Fatalf("one batch copied %d rows", n)
		}
		if err := store.RunCopyRowsJob(ctx, payload); err != nil {
			t.Fatal(err)
		}
		if err := store.RunCopyRowsJob(ctx, payload); err != nil {
			t.Fatal(err)
		}

		var copyPoints, copyRelated string
		if err := f.database.Pool().QueryRow("SELECT id FROM database_properties WHERE database_id = $1 AND name = "+
			"'Points'", copyID).Scan(&copyPoints); err != nil {
			t.Fatal(err)
		}
		if err := f.database.Pool().QueryRow("SELECT id FROM database_properties WHERE database_id = $1 AND name = "+
			"'Next'", copyID).Scan(&copyRelated); err != nil {
			t.Fatal(err)
		}
		result, err := f.database.Pool().Query("SELECT pages.id, pages.title, pages.content_json, "+
			"COALESCE((SELECT value_json FROM page_property_values WHERE page_id = pages.id AND property_id = $2), ''), "+
			"(SELECT COUNT(*) FROM page_relations WHERE page_id = pages.id AND property_id = $3) "+
			"FROM pages WHERE parent_id = $1 AND deleted_at IS NULL ORDER BY position, id", copyID, copyPoints,
			copyRelated)
		if err != nil {
			t.Fatal(err)
		}
		defer result.Close()
		var got, want []string
		copies := map[string]string{}
		var firstContent string
		for result.Next() {
			var rowID, title, content, value string
			var links int
			if err := result.Scan(&rowID, &title, &content, &value, &links); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprint(title, " ", value, " ", links))
			copies[title] = rowID
			if title == "Row 000" {
				firstContent = content
			}
		}
		for i := range seeded {
			want = append(want, fmt.Sprintf("Row %03d %d %d", i, i, min(1, i)))
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("copied rows (%d):\n%s", len(got), strings.Join(got, "\n"))
		}
		if !strings.Contains(firstContent, "/docs/"+copies["Row 300"]) {
			t.Fatalf("the link to a later row does not point at its copy: %s", firstContent)
		}
		if n := count("SELECT COUNT(*) FROM pages WHERE parent_id = $1 AND title = 'Notes'",
			copies[fmt.Sprintf("Row %03d", seeded-1)]); n != 1 {
			t.Fatalf("sub-pages of the last row: %d", n)
		}
	})
}
