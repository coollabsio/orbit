package tasks

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// metaClient calls the task routes as one signed-in user, through the router.
type metaClient struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

// call sends body (a JSON value, a raw string, or nil) and returns the status and the decoded JSON.
func (c metaClient) call(method, path string, body any) (int, map[string]any) {
	c.t.Helper()
	var text string
	switch b := body.(type) {
	case nil:
	case string:
		text = b
	default:
		encoded, err := json.Marshal(b)
		if err != nil {
			c.t.Fatal(err)
		}
		text = string(encoded)
	}
	request := httptest.NewRequest(method, path, strings.NewReader(text))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	decoded := map[string]any{}
	if response.Body.Len() > 0 {
		var value any
		if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
		if object, ok := value.(map[string]any); ok {
			decoded = object
		} else {
			decoded["list"] = value
		}
	}
	return response.Code, decoded
}

// must is call that fails the test unless the status is want.
func (c metaClient) must(want int, method, path string, body any) map[string]any {
	c.t.Helper()
	status, decoded := c.call(method, path, body)
	if status != want {
		c.t.Fatalf("%s %s: %d, want %d: %v", method, path, status, want, decoded)
	}
	return decoded
}

// problem is call that fails the test unless the answer is the problem status and code.
func (c metaClient) problem(status int, code, method, path string, body any) map[string]any {
	c.t.Helper()
	got, decoded := c.call(method, path, body)
	if got != status || decoded["code"] != code {
		c.t.Fatalf("%s %s: %d %v, want %d %s", method, path, got, decoded, status, code)
	}
	return decoded
}

type metaFixture struct {
	database                                *db.Database
	ws, ownerID, memberID, adminID, guestID id.ID
	owner, member, admin, guest, outsider   metaClient
	base                                    string
}

func metaSetup(t *testing.T, database *db.Database) metaFixture {
	t.Helper()
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), NewStore(database))
	f := metaFixture{database: database, ownerID: testdb.User(t, database, "owner@example.com"),
		memberID: testdb.User(t, database, "member@example.com"), adminID: testdb.User(t, database, "admin@example.com"),
		guestID: testdb.User(t, database, "guest@example.com")}
	outsiderID := testdb.User(t, database, "outsider@example.com")
	f.ws = testdb.Workspace(t, database, f.ownerID, "Acme")
	testdb.Member(t, database, f.ws, f.memberID, "member")
	testdb.Member(t, database, f.ws, f.adminID, "admin")
	testdb.Member(t, database, f.ws, f.guestID, "guest")
	client := func(user id.ID) metaClient { return metaClient{t, router, testdb.Session(t, database, user)} }
	f.owner, f.member, f.admin, f.guest, f.outsider = client(f.ownerID), client(f.memberID), client(f.adminID),
		client(f.guestID), client(outsiderID)
	f.base = "/api/v1/workspaces/" + f.ws.String()
	return f
}

func metaItems(t *testing.T, page map[string]any) []map[string]any {
	t.Helper()
	raw, ok := page["items"].([]any)
	if !ok {
		raw, ok = page["list"].([]any)
	}
	if !ok {
		t.Fatalf("not a list: %v", page)
	}
	out := make([]map[string]any, len(raw))
	for i, item := range raw {
		out[i] = item.(map[string]any)
	}
	return out
}

func metaField[T any](t *testing.T, items []map[string]any, key string) []T {
	t.Helper()
	out := make([]T, len(items))
	for i, item := range items {
		out[i] = item[key].(T)
	}
	return out
}

// insertTask adds a task in status (no CORE route needed).
func (f metaFixture) insertTask(t *testing.T, project, status string, number int64, extra string) string {
	t.Helper()
	taskID, now := id.New(), timestamp.Now()
	exec(t, f.database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, number, creator_id, version, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, 'Task', $5, $6, 0, $7, $8)",
		taskID, f.ws, project, status, number, f.ownerID, now, now)
	if extra != "" {
		exec(t, f.database, "UPDATE tasks SET "+extra+" WHERE id = $1", taskID)
	}
	return taskID.String()
}

func statusByCategory(t *testing.T, statuses []map[string]any, category string) string {
	t.Helper()
	for _, status := range statuses {
		if status["category"] == category {
			return status["id"].(string)
		}
	}
	t.Fatalf("no %s status", category)
	return ""
}

// Keys are normalized and unique among live projects; the trash frees a key, restore refuses a taken one, and only
// owners and admins purge.
func TestProjectKeysTrashRestoreAndPurge(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.member.must(201, "POST", f.base+"/projects", map[string]any{"name": " Eng ", "key": " eng_1 ", "color": "#AABBCC"})
		if project["key"] != "ENG_1" || project["name"] != "Eng" || project["color"] != "#aabbcc" || project["private"] != false ||
			project["auto_close_parent"] != true {
			t.Fatalf("create: %v", project)
		}
		path := f.base + "/projects/" + project["id"].(string)
		statuses := metaItems(t, f.member.must(200, "GET", path+"/statuses", nil))
		if got := strings.Join(metaField[string](t, statuses, "name"), ","); got != "Backlog,Todo,In Progress,Done,Cancelled,Duplicate" {
			t.Fatalf("default statuses: %s", got)
		}
		f.owner.problem(409, "task_conflict", "POST", f.base+"/projects", map[string]any{"name": "Other", "key": "eng_1", "color": "#000000"})
		f.owner.problem(422, "validation_failed", "POST", f.base+"/projects", map[string]any{"name": "Bad", "key": "a-b", "color": "#000000"})
		// The creator manages the project; another member does not.
		other := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Ops", "key": "OPS", "color": "#000000"})
		f.member.problem(403, "task_action_forbidden", "DELETE", f.base+"/projects/"+other["id"].(string)+"?expected_version=0", nil)
		f.member.problem(409, "conflict", "DELETE", path+"?expected_version=3", nil)
		f.member.must(204, "DELETE", path+"?expected_version=0", nil)
		f.member.problem(404, "task_resource_not_found", "GET", path+"/statuses", nil)
		trash := metaItems(t, f.member.must(200, "GET", f.base+"/projects/trash", nil))
		if len(trash) != 1 || trash[0]["key"] != "ENG_1" || trash[0]["version"] != 1.0 || trash[0]["deleted_at"] == nil {
			t.Fatalf("trash: %v", trash)
		}
		trashed := f.member.must(200, "GET", f.base+"/projects/trash/"+project["id"].(string), nil)
		if trashed["deleted_by"] != f.memberID.String() || len(trashed["statuses"].([]any)) != 6 {
			t.Fatalf("trashed: %v", trashed)
		}
		// The key is free again, so a restore now conflicts.
		taken := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Again", "key": "ENG_1", "color": "#000000"})
		f.member.problem(409, "restore_conflict", "POST", path+"/restore", map[string]any{"expected_version": 1})
		f.owner.must(204, "DELETE", f.base+"/projects/"+taken["id"].(string)+"?expected_version=0", nil)
		restored := f.member.must(200, "POST", path+"/restore", map[string]any{"expected_version": 1})
		if restored["key"] != "ENG_1" || restored["version"] != 2.0 || restored["deleted_at"] != nil {
			t.Fatalf("restored: %v", restored)
		}
		// Purge: only a trashed project, and only for owners and admins.
		f.owner.problem(409, "project_not_trashed", "DELETE", path+"/permanent", nil)
		f.member.must(204, "DELETE", path+"?expected_version=2", nil)
		f.member.problem(403, "task_action_forbidden", "DELETE", path+"/permanent", nil)
		f.insertTask(t, project["id"].(string), statusByCategory(t, statuses, "started"), 1, "")
		f.admin.must(204, "DELETE", path+"/permanent", nil)
		f.owner.problem(404, "task_resource_not_found", "GET", f.base+"/projects/trash/"+project["id"].(string), nil)
		if count := countRows(t, database, "SELECT COUNT(*) FROM tasks WHERE project_id = $1", project["id"]); count != 0 {
			t.Fatalf("tasks left: %d", count)
		}
		if count := countRows(t, database, "SELECT COUNT(*) FROM audit_events WHERE action = 'project.purged' "+
			"AND metadata_json LIKE '%\"tasks\":1%'"); count != 1 {
			t.Fatalf("purge audit rows: %d", count)
		}
		f.guest.problem(404, "task_resource_not_found", "GET", f.base+"/projects", nil)
		f.outsider.problem(404, "task_resource_not_found", "GET", f.base+"/projects", nil)
	})
}

// A private project answers like a missing one to members who are not listed; listing and unlisting changes that,
// and making a project private lists whoever did it.
func TestPrivateProjectMembers(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Secret", "key": "SEC", "color": "#000000", "private": true})
		path := f.base + "/projects/" + project["id"].(string)
		members := metaItems(t, f.owner.must(200, "GET", path+"/members", nil))
		if len(members) != 1 || members[0]["user_id"] != f.ownerID.String() {
			t.Fatalf("members: %v", members)
		}
		f.member.problem(404, "task_resource_not_found", "GET", path+"/members", nil)
		if got := metaItems(t, f.member.must(200, "GET", f.base+"/projects", nil)); len(got) != 0 {
			t.Fatalf("member sees %v", got)
		}
		f.owner.problem(422, "validation_failed", "POST", path+"/members", map[string]any{"user_id": f.guestID.String()})
		f.owner.problem(422, "validation_failed", "POST", path+"/members", map[string]any{"user_id": "nope"})
		added := f.owner.must(201, "POST", path+"/members", map[string]any{"user_id": f.memberID.String()})
		again := f.owner.must(201, "POST", path+"/members", map[string]any{"user_id": f.memberID.String()})
		if added["created_at"] != again["created_at"] {
			t.Fatalf("re-add changed the row: %v %v", added, again)
		}
		if count := countRows(t, database, "SELECT COUNT(*) FROM audit_events WHERE action = 'project.member_added'"); count != 1 {
			t.Fatalf("member_added rows: %d", count)
		}
		f.member.must(200, "GET", path+"/statuses", nil)
		f.owner.must(204, "DELETE", path+"/members/"+f.memberID.String(), nil)
		f.owner.problem(404, "task_resource_not_found", "DELETE", path+"/members/"+f.memberID.String(), nil)
		f.member.problem(404, "task_resource_not_found", "GET", path+"/statuses", nil)

		open := f.member.must(201, "POST", f.base+"/projects", map[string]any{"name": "Open", "key": "OPN", "color": "#000000"})
		updated := f.member.must(200, "PATCH", f.base+"/projects/"+open["id"].(string), map[string]any{"name": "Open",
			"key": "OPN", "color": "#000000", "expected_version": 0, "private": true, "auto_close_parent": false})
		if updated["private"] != true || updated["auto_close_parent"] != false || updated["auto_close_sub_issues"] != true ||
			updated["version"] != 1.0 {
			t.Fatalf("update: %v", updated)
		}
		members = metaItems(t, f.member.must(200, "GET", f.base+"/projects/"+open["id"].(string)+"/members", nil))
		if len(members) != 1 || members[0]["user_id"] != f.memberID.String() {
			t.Fatalf("private by a member: %v", members)
		}
	})
}

// Statuses: one system-managed duplicate status, no delete while tasks use a status, and category edits move
// completed_at.
func TestStatusRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Eng", "key": "ENG", "color": "#000000"})
		path := f.base + "/projects/" + project["id"].(string) + "/statuses"
		statuses := metaItems(t, f.owner.must(200, "GET", path, nil))
		duplicate := statusByCategory(t, statuses, "duplicate")
		started := statusByCategory(t, statuses, "started")
		f.owner.problem(422, "validation_failed", "POST", path, map[string]any{"name": "Dup", "color": "#000000", "category": "duplicate"})
		created := f.owner.must(201, "POST", path, map[string]any{"name": " Review ", "color": "#ABCDEF", "category": "started"})
		if created["position"] != 6.0 || created["name"] != "Review" || created["description"] != "" {
			t.Fatalf("create: %v", created)
		}
		f.member.problem(403, "task_action_forbidden", "POST", path, map[string]any{"name": "X", "color": "#000000", "category": "started"})
		f.owner.problem(422, "validation_failed", "PATCH", path+"/"+started, map[string]any{"name": "In Progress",
			"color": "#000000", "category": "duplicate", "position": 2, "expected_version": 0})
		f.owner.problem(422, "validation_failed", "DELETE", path+"/"+duplicate+"?expected_version=0", nil)
		task := f.insertTask(t, project["id"].(string), started, 1, "")
		f.owner.problem(409, "task_conflict", "DELETE", path+"/"+started+"?expected_version=0", nil)
		// null description is refused without a write; absent keeps it.
		if status, body := f.owner.call("PATCH", path+"/"+started, map[string]any{"name": "Doing", "description": nil,
			"color": "#000000", "category": "started", "position": 2, "expected_version": 0}); status != 422 || body["detail"] != "description" {
			t.Fatalf("null description: %d %v", status, body)
		}
		f.owner.must(200, "PATCH", path+"/"+started, map[string]any{"name": "Doing", "description": "Work",
			"color": "#000000", "category": "started", "position": 2, "expected_version": 0})
		done := f.owner.must(200, "PATCH", path+"/"+started, map[string]any{"name": "Doing", "color": "#000000",
			"category": "completed", "position": 2, "expected_version": 1})
		if done["description"] != "Work" || done["version"] != 2.0 {
			t.Fatalf("patch: %v", done)
		}
		if count := countRows(t, database, "SELECT COUNT(*) FROM tasks WHERE id = $1 AND completed_at IS NOT NULL", task); count != 1 {
			t.Fatal("category change did not complete the task")
		}
		reordered := metaItems(t, f.owner.must(200, "POST", path+"/reorder", map[string]any{"items": []any{
			map[string]any{"id": created["id"], "expected_version": 0, "position": -1}}}))
		if len(reordered) != 1 || reordered[0]["position"] != -1.0 || reordered[0]["version"] != 1.0 {
			t.Fatalf("reorder: %v", reordered)
		}
		f.owner.problem(422, "validation_failed", "POST", path+"/reorder", map[string]any{"items": []any{}})
		f.owner.problem(400, "invalid_request", "POST", path+"/reorder", map[string]any{"items": []any{map[string]any{"id": created["id"]}}})
		f.owner.must(204, "DELETE", path+"/"+created["id"].(string)+"?expected_version=1", nil)
	})
}

// Labels belong to one project; the workspace list leaves out projects the reader does not see.
func TestLabelRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		open := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Eng", "key": "ENG", "color": "#000000"})
		secret := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Sec", "key": "SEC", "color": "#000000", "private": true})
		openLabels := f.base + "/projects/" + open["id"].(string) + "/labels"
		bug := f.owner.must(201, "POST", openLabels, map[string]any{"name": " Bug ", "color": "#FF0000"})
		f.owner.problem(409, "task_conflict", "POST", openLabels, map[string]any{"name": "Bug", "color": "#00ff00"})
		f.owner.must(201, "POST", f.base+"/projects/"+secret["id"].(string)+"/labels", map[string]any{"name": "Bug", "color": "#00ff00"})
		f.owner.problem(422, "validation_failed", "POST", openLabels, map[string]any{"name": strings.Repeat("x", 101), "color": "#000000"})
		if got := metaItems(t, f.owner.must(200, "GET", f.base+"/labels", nil)); len(got) != 2 {
			t.Fatalf("owner labels: %v", got)
		}
		if got := metaItems(t, f.member.must(200, "GET", f.base+"/labels", nil)); len(got) != 1 || got[0]["id"] != bug["id"] {
			t.Fatalf("member labels: %v", got)
		}
		page := f.owner.must(200, "GET", f.base+"/labels?limit=1", nil)
		next := f.owner.must(200, "GET", f.base+"/labels?limit=1&cursor="+page["next_cursor"].(string), nil)
		if len(metaItems(t, next)) != 1 || next["next_cursor"] != nil {
			t.Fatalf("second page: %v", next)
		}
		f.owner.problem(400, "invalid_cursor", "GET", openLabels+"?cursor="+page["next_cursor"].(string), nil)
		renamed := f.owner.must(200, "PATCH", openLabels+"/"+bug["id"].(string), map[string]any{"name": "Defect", "color": "#000000", "expected_version": 0})
		if renamed["name"] != "Defect" || renamed["version"] != 1.0 {
			t.Fatalf("rename: %v", renamed)
		}
		f.member.problem(403, "task_action_forbidden", "DELETE", openLabels+"/"+bug["id"].(string)+"?expected_version=1", nil)
		f.owner.must(204, "DELETE", openLabels+"/"+bug["id"].(string)+"?expected_version=1", nil)
	})
}

// Cycles may touch but not overlap, are numbered per project, and move-unfinished carries open tasks over.
func TestCyclesOverlapAndMoveUnfinished(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Eng", "key": "ENG", "color": "#000000"})
		projectID := project["id"].(string)
		path := f.base + "/projects/" + projectID + "/cycles"
		day := func(n int) string { return fmt.Sprintf("2031-01-%02dT00:00:00.000Z", n) }
		first := f.member.must(201, "POST", path, map[string]any{"name": "  ", "starts_at": day(1), "ends_at": day(8)})
		if first["number"] != 1.0 || first["name"] != nil {
			t.Fatalf("first: %v", first)
		}
		f.member.problem(409, "cycle_overlap", "POST", path, map[string]any{"starts_at": day(7), "ends_at": day(14)})
		f.member.problem(422, "validation_failed", "POST", path, map[string]any{"starts_at": day(8), "ends_at": day(8)})
		f.member.problem(409, "no_next_cycle", "POST", path+"/"+first["id"].(string)+"/move-unfinished", nil)
		second := f.member.must(201, "POST", path, map[string]any{"name": "Two", "starts_at": day(8), "ends_at": day(15)})
		if second["number"] != 2.0 {
			t.Fatalf("second: %v", second)
		}
		statuses := metaItems(t, f.owner.must(200, "GET", f.base+"/projects/"+projectID+"/statuses", nil))
		cycle := "cycle_id = '" + first["id"].(string) + "', estimate = 3"
		f.insertTask(t, projectID, statusByCategory(t, statuses, "started"), 1, cycle)
		f.insertTask(t, projectID, statusByCategory(t, statuses, "completed"), 2, cycle)
		f.insertTask(t, projectID, statusByCategory(t, statuses, "cancelled"), 3, cycle)
		listed := metaItems(t, f.member.must(200, "GET", path, nil))
		if listed[0]["task_count"] != 2.0 || listed[0]["completed_count"] != 1.0 || listed[0]["estimate_total"] != 6.0 {
			t.Fatalf("progress: %v", listed[0])
		}
		outcome := f.member.must(200, "POST", path+"/"+first["id"].(string)+"/move-unfinished", nil)
		to := outcome["to_cycle"].(map[string]any)
		if outcome["moved"] != 1.0 || to["id"] != second["id"] || to["task_count"] != 1.0 {
			t.Fatalf("move: %v", outcome)
		}
		listed = metaItems(t, f.member.must(200, "GET", path, nil))
		if listed[0]["carried_over_count"] != 1.0 || listed[0]["task_count"] != 1.0 {
			t.Fatalf("after move: %v", listed[0])
		}
		f.member.problem(409, "cycle_overlap", "PATCH", path+"/"+second["id"].(string), map[string]any{"expected_version": 0, "starts_at": day(5)})
		renamed := f.member.must(200, "PATCH", path+"/"+second["id"].(string), map[string]any{"expected_version": 0, "name": nil})
		if renamed["name"] != nil || renamed["version"] != 1.0 {
			t.Fatalf("clear name: %v", renamed)
		}
		f.member.must(204, "DELETE", path+"/"+first["id"].(string)+"?expected_version=0", nil)
		f.guest.problem(404, "task_resource_not_found", "GET", path, nil)
	})
}

// Milestones: unique names per project, reorder returns the new order, null clears.
func TestMilestonesReorderAndPatch(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Eng", "key": "ENG", "color": "#000000"})
		path := f.base + "/projects/" + project["id"].(string) + "/milestones"
		alpha := f.member.must(201, "POST", path, map[string]any{"name": "Alpha", "description": "First", "target_at": "2031-02-01T00:00:00Z"})
		beta := f.member.must(201, "POST", path, map[string]any{"name": "Beta", "description": "   "})
		if alpha["position"] != 0.0 || beta["position"] != 1.0 || beta["description"] != nil || alpha["target_at"] != "2031-02-01T00:00:00.000Z" {
			t.Fatalf("create: %v %v", alpha, beta)
		}
		f.member.problem(409, "task_conflict", "POST", path, map[string]any{"name": "Alpha"})
		ordered := metaItems(t, f.member.must(200, "POST", path+"/reorder", map[string]any{"items": []any{
			map[string]any{"id": alpha["id"], "expected_version": 0, "position": 5}}}))
		if got := metaField[string](t, ordered, "name"); strings.Join(got, ",") != "Beta,Alpha" {
			t.Fatalf("reorder: %v", got)
		}
		f.member.problem(422, "validation_failed", "POST", path+"/reorder", map[string]any{"items": []any{
			map[string]any{"id": alpha["id"], "expected_version": 1, "position": 1},
			map[string]any{"id": alpha["id"], "expected_version": 1, "position": 2}}})
		patched := f.member.must(200, "PATCH", path+"/"+alpha["id"].(string), map[string]any{"expected_version": 1, "description": nil, "target_at": nil})
		if patched["description"] != nil || patched["target_at"] != nil || patched["name"] != "Alpha" || patched["position"] != 5.0 {
			t.Fatalf("patch: %v", patched)
		}
		f.member.problem(409, "task_conflict", "PATCH", path+"/"+alpha["id"].(string), map[string]any{"expected_version": 2, "name": "Beta"})
		f.member.must(204, "DELETE", path+"/"+beta["id"].(string)+"?expected_version=0", nil)
	})
}

// Fields are a workspace gallery: one time tracking field, options keep their ids, values are checked by kind,
// only shown fields take values, and removed options drop out of values.
func TestTaskFieldGalleryAndValues(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := metaSetup(t, database)
		project := f.owner.must(201, "POST", f.base+"/projects", map[string]any{"name": "Eng", "key": "ENG", "color": "#000000"})
		projectID := project["id"].(string)
		fields := f.base + "/task-fields"
		f.guest.problem(404, "task_resource_not_found", "GET", fields, nil)
		f.member.problem(400, "invalid_request", "POST", fields, map[string]any{"name": "X", "kind": "weird"})
		f.member.problem(400, "invalid_request", "POST", fields, map[string]any{"name": "X", "kind": "select", "options": []any{map[string]any{"name": "A"}}})
		f.member.problem(422, "validation_failed", "POST", fields, map[string]any{"name": "X", "kind": "text", "options": []any{map[string]any{"name": "A", "color": "#000000"}}})
		choice := f.member.must(201, "POST", fields, map[string]any{"name": "Area", "kind": "select", "options": []any{
			map[string]any{"name": " UI ", "color": "#FF0000"}, map[string]any{"name": "API", "color": "#00ff00"}}})
		options := choice["options"].([]any)
		ui := options[0].(map[string]any)
		if ui["name"] != "UI" || ui["color"] != "#ff0000" || choice["can_manage"] != true || choice["project_count"] != 0.0 {
			t.Fatalf("create: %v", choice)
		}
		f.owner.problem(409, "task_conflict", "POST", fields, map[string]any{"name": "area", "kind": "text"})
		f.member.must(201, "POST", fields, map[string]any{"name": "Time", "kind": "time_tracking"})
		if _, body := f.owner.call("POST", fields, map[string]any{"name": "Time 2", "kind": "time_tracking"}); body["detail"] != TimeTrackingExists {
			t.Fatalf("second time tracking: %v", body)
		}
		number := f.owner.must(201, "POST", fields, map[string]any{"name": "Points", "kind": "number"})
		gallery := metaItems(t, f.admin.must(200, "GET", fields, nil))
		if got := metaField[string](t, gallery, "name"); strings.Join(got, ",") != "Area,Points,Time" {
			t.Fatalf("gallery: %v", got)
		}
		if gallery[0]["can_manage"] != true {
			t.Fatal("an admin manages every field")
		}
		f.member.problem(403, "task_action_forbidden", "PATCH", fields+"/"+number["id"].(string), map[string]any{"expected_version": 0, "name": "P"})

		statuses := metaItems(t, f.owner.must(200, "GET", f.base+"/projects/"+projectID+"/statuses", nil))
		task := f.insertTask(t, projectID, statusByCategory(t, statuses, "started"), 1, "")
		value := f.base + "/tasks/" + task + "/fields/"
		f.owner.problem(404, "task_resource_not_found", "PUT", value+choice["id"].(string), map[string]any{"value": ui["id"]})
		f.member.problem(403, "task_action_forbidden", "PUT", f.base+"/projects/"+projectID+"/fields", map[string]any{"field_ids": []any{choice["id"]}})
		f.owner.problem(422, "validation_failed", "PUT", f.base+"/projects/"+projectID+"/fields", map[string]any{"field_ids": []any{choice["id"], choice["id"]}})
		f.owner.problem(422, "validation_failed", "PUT", f.base+"/projects/"+projectID+"/fields", map[string]any{"field_ids": []any{"nope"}})
		shown := metaItems(t, f.owner.must(200, "PUT", f.base+"/projects/"+projectID+"/fields", map[string]any{"field_ids": []any{number["id"], choice["id"]}}))
		if got := metaField[string](t, shown, "name"); strings.Join(got, ",") != "Points,Area" || shown[0]["project_count"] != 1.0 {
			t.Fatalf("shown: %v", shown)
		}
		f.owner.problem(400, "invalid_request", "PUT", value+number["id"].(string), map[string]any{})
		f.owner.problem(422, "validation_failed", "PUT", value+number["id"].(string), map[string]any{"value": "12"})
		f.owner.problem(422, "validation_failed", "PUT", value+number["id"].(string), map[string]any{"value": 1e16})
		values := metaItems(t, f.member.must(200, "PUT", value+number["id"].(string), `{"value": 1.50}`))
		if len(values) != 1 || values[0]["value"] != 1.5 {
			t.Fatalf("number: %v", values)
		}
		if count := countRows(t, database, "SELECT COUNT(*) FROM task_field_values WHERE value_json = '1.5'"); count != 1 {
			t.Fatal("the number is not stored in serde's form")
		}
		f.member.must(200, "PUT", value+choice["id"].(string), map[string]any{"value": ui["id"]})
		// Dropping the option drops the value on read; keeping API by id keeps that option's id.
		api := options[1].(map[string]any)
		updated := f.member.must(200, "PATCH", fields+"/"+choice["id"].(string), map[string]any{"expected_version": 0,
			"options": []any{map[string]any{"id": api["id"], "name": "API", "color": "#00ff00"}, map[string]any{"id": "forged", "name": "Web", "color": "#0000ff"}}})
		kept := updated["options"].([]any)
		if kept[0].(map[string]any)["id"] != api["id"] || kept[1].(map[string]any)["id"] == "forged" {
			t.Fatalf("options: %v", kept)
		}
		values = metaItems(t, f.member.must(200, "GET", f.base+"/tasks/"+task+"/fields", nil))
		if len(values) != 1 || values[0]["field_id"] != number["id"] {
			t.Fatalf("values after option removal: %v", values)
		}
		values = metaItems(t, f.member.must(200, "PUT", value+number["id"].(string), map[string]any{"value": nil}))
		if len(values) != 0 {
			t.Fatalf("clear: %v", values)
		}
		f.owner.must(204, "DELETE", fields+"/"+choice["id"].(string)+"?expected_version=1", nil)
		if got := metaItems(t, f.owner.must(200, "GET", f.base+"/projects/"+projectID+"/fields", nil)); len(got) != 1 {
			t.Fatalf("project fields after delete: %v", got)
		}
	})
}

func TestCheckedValueByKind(t *testing.T) {
	options := []TaskFieldOption{{ID: "a", Name: "a", Color: "#ff0000"}, {ID: "b", Name: "b", Color: "#ff0000"}}
	parse := func(text string) any {
		value, err := doc.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	cases := []struct {
		kind   TaskFieldKind
		value  string
		stored string // "" for clear, "error" for Invalid
	}{
		{FieldText, `"  hi "`, `"hi"`}, {FieldText, `"   "`, ""}, {FieldText, `5`, "error"},
		{FieldNumber, `12.5`, `12.5`}, {FieldNumber, `1e16`, "error"}, {FieldNumber, `"12"`, "error"}, {FieldNumber, `1e3`, `1000.0`},
		{FieldDate, `"2026-02-28"`, `"2026-02-28"`}, {FieldDate, `"2026-02-30"`, "error"}, {FieldDate, `"2026-2-3"`, "error"},
		{FieldSelect, `"a"`, `"a"`}, {FieldSelect, `"c"`, "error"},
		{FieldMultiSelect, `["b","a","b"]`, `["b","a"]`}, {FieldMultiSelect, `[]`, ""}, {FieldMultiSelect, `["a","c"]`, "error"},
		{FieldCheckbox, `false`, ""}, {FieldCheckbox, `true`, `true`},
		{FieldURL, `"https://x.io/a"`, `"https://x.io/a"`}, {FieldURL, `"javascript:alert(1)"`, "error"}, {FieldURL, `null`, ""},
		{FieldURL, `"  "`, ""}, {FieldURL, `"https://x.io/a b"`, "error"},
	}
	for _, c := range cases {
		stored, ok, err := CheckedValue(c.kind, options, parse(c.value))
		var got string
		switch {
		case err != nil:
			got = "error"
		case ok:
			got = string(doc.Marshal(stored))
		}
		if got != c.stored {
			t.Errorf("%s %s: got %q, want %q", c.kind, c.value, got, c.stored)
		}
	}
	for _, value := range []any{nil, parse("30")} {
		if _, _, err := CheckedValue(FieldTimeTracking, nil, value); err == nil || err.Error() != TimeTrackingValue {
			t.Errorf("time tracking %v: %v", value, err)
		}
	}
}

func TestCheckedOptionsKeepKnownIDs(t *testing.T) {
	keep, forged := "keep", "forged"
	options, err := CheckedOptions(FieldSelect, []TaskFieldOptionInput{{ID: &keep, Name: "Kept", Color: "#00FF00"},
		{ID: &forged, Name: " New ", Color: "#00FF00"}}, []TaskFieldOption{{ID: "keep", Name: "keep", Color: "#ff0000"}})
	if err != nil || options[0].ID != "keep" || options[1].ID == "forged" || options[1].Name != "New" || options[1].Color != "#00ff00" {
		t.Fatalf("%v %v", options, err)
	}
	if _, err := CheckedOptions(FieldSelect, []TaskFieldOptionInput{{Name: "A", Color: "#000000"}, {Name: "a", Color: "#000000"}}, nil); err == nil {
		t.Fatal("duplicate names pass")
	}
	if _, err := CheckedOptions(FieldText, []TaskFieldOptionInput{{Name: "A", Color: "#000000"}}, nil); err == nil {
		t.Fatal("options on a text field pass")
	}
}
