package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// writesClient calls the task routes as one signed-in user (token "" sends no session).
type writesClient struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c writesClient) call(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	status, raw := c.raw(method, path, body)
	var decoded map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &decoded); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return status, decoded
}

func (c writesClient) raw(method, path, body string) (int, []byte) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	response := httptest.NewRecorder()
	c.router.ServeHTTP(response, request)
	return response.Code, response.Body.Bytes()
}

// writesEnv is the foundation fixture behind the task routes, with a guest (who sees no project), a suspended
// member and someone outside the workspace.
type writesEnv struct {
	database                        *db.Database
	f                               fixture
	owner, member, guest, outsider  writesClient
	anonymous                       writesClient
	guestID, suspendedID, outsideID id.ID
	base                            string
}

func writesSetup(t *testing.T, database *db.Database) writesEnv {
	t.Helper()
	f := setup(t, database)
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), NewStore(database))
	e := writesEnv{database: database, f: f, base: "/api/v1/workspaces/" + f.ws.String() + "/tasks"}
	e.guestID = testdb.User(t, database, "guest@example.com")
	testdb.Member(t, database, f.ws, e.guestID, "guest")
	e.suspendedID = testdb.User(t, database, "suspended@example.com")
	testdb.Member(t, database, f.ws, e.suspendedID, "member")
	exec(t, database, "UPDATE users SET suspended_at = $1 WHERE id = $2", timestamp.Now(), e.suspendedID)
	e.outsideID = testdb.User(t, database, "outsider@example.com")
	client := func(userID id.ID) writesClient {
		return writesClient{t, router, testdb.Session(t, database, userID)}
	}
	e.owner, e.member, e.guest, e.outsider = client(f.owner), client(f.member), client(e.guestID), client(e.outsideID)
	e.anonymous = writesClient{t, router, ""}
	return e
}

// create posts a task in the fixture's project and open status with the extra fields of body (JSON members).
func (e writesEnv) create(t *testing.T, extra string) map[string]any {
	t.Helper()
	status, task := e.owner.call("POST", e.base, e.createBody("Task", extra))
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, task)
	}
	return task
}

func (e writesEnv) createBody(title, extra string) string {
	body := fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":%q`, e.f.project, e.f.open, title)
	if extra != "" {
		body += "," + extra
	}
	return body + "}"
}

// auditRows is the metadata of the audit rows of action about resourceID, oldest first.
func (e writesEnv) auditRows(t *testing.T, action string, resourceID any) []map[string]any {
	t.Helper()
	rows, err := e.database.Pool().QueryContext(context.Background(), "SELECT metadata_json FROM audit_events "+
		"WHERE action = $1 AND resource_id = $2 ORDER BY id", action, fmt.Sprint(resourceID))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var found []map[string]any
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			t.Fatal(err)
		}
		var metadata map[string]any
		if err := json.Unmarshal([]byte(text), &metadata); err != nil {
			t.Fatal(err)
		}
		found = append(found, metadata)
	}
	return found
}

func (e writesEnv) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func jsonText(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func TestWritesCreateTask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		status, raw := e.owner.raw("POST", e.base, e.createBody("  Ship release  ", fmt.Sprintf(
			`"assignee_ids":[%q],"label_ids":[%q],"estimate":3,"due_start_at":"2029-12-30T00:00:00Z",`+
				`"due_at":"2030-01-02T12:30:00Z","source_url":"https://example.com/issues/1"`, f.member, f.label)))
		if status != http.StatusCreated {
			t.Fatalf("create: %d %s", status, raw)
		}
		// TaskRecord's fields in order, then auto_closed; no ancestors.
		keys := jsonKeys(t, raw)
		if keys[0] != "id" || keys[len(keys)-1] != "auto_closed" || keys[len(keys)-2] != "field_values" ||
			slices.Contains(keys, "ancestors") || slices.Contains(keys, "trashed_descendant_count") {
			t.Errorf("keys: %v", keys)
		}
		var task map[string]any
		if err := json.Unmarshal(raw, &task); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"title": `"Ship release"`, "priority": `"none"`, "number": "5", "version": "0", "position": "1",
			"estimate": "3", "due_start_at": `"2029-12-30T00:00:00.000Z"`, "due_at": `"2030-01-02T12:30:00.000Z"`,
			"assignee_ids": `["` + f.member.String() + `"]`, "label_ids": `["` + f.label.String() + `"]`,
			"creator_id": `"` + f.owner.String() + `"`, "auto_closed": "[]", "description_json": "null",
			"source_url": `"https://example.com/issues/1"`,
		}
		for key, value := range want {
			if got := jsonText(t, task[key]); got != value {
				t.Errorf("%s = %s, want %s", key, got, value)
			}
		}
		taskID := task["id"].(string)
		if n := e.count(t, "SELECT COUNT(*) FROM notifications WHERE task_id = $1 AND kind = 'task_assigned' "+
			"AND recipient_user_id = $2 AND actor_user_id = $3", taskID, f.member, f.owner); n != 1 {
			t.Errorf("assignment notifications: %d", n)
		}
		if rows := e.auditRows(t, "task.created", taskID); len(rows) != 1 || len(rows[0]) != 0 {
			t.Errorf("task.created audit: %v", rows)
		}
		// Assigning yourself notifies nobody.
		self := e.create(t, fmt.Sprintf(`"assignee_ids":[%q]`, f.owner))
		if n := e.count(t, "SELECT COUNT(*) FROM notifications WHERE task_id = $1", self["id"]); n != 0 {
			t.Errorf("self assignment notified: %d", n)
		}
		// A markdown description is stored as blocks, and its mention notifies.
		described := e.create(t, `"description":"Hello"`)
		if described["description"] != "Hello" || jsonText(t, described["description_json"]) == "null" {
			t.Errorf("markdown description: %v %v", described["description"], described["description_json"])
		}
		blocks := e.create(t, `"description_json":[{"type":"paragraph","content":[{"type":"text","text":"Rich","styles":{}}]}]`)
		if blocks["description"] != "Rich\n" {
			t.Errorf("description_json markdown copy: %v", blocks["description"])
		}
	})
}

func TestWritesCreateRejections(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		otherProject, otherLabel := id.New(), id.New()
		now := timestamp.Now()
		exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
			"VALUES ($1, $2, 'Other', 'OTH', '#112233', $3, $4)", otherProject, f.ws, now, now)
		exec(t, database, "INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'Other', '#ff0000', $4, $5)", otherLabel, f.ws, otherProject, now, now)
		milestone := id.New()
		exec(t, database, "INSERT INTO task_milestones (id, workspace_id, project_id, name, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'M1', $4, $5)", milestone, f.ws, otherProject, now, now)
		cases := []struct {
			name   string
			client writesClient
			body   string
			status int
			code   string
			detail string
		}{
			{"no session", e.anonymous, e.createBody("x", ""), 401, "", ""},
			{"unknown field", e.owner, e.createBody("x", `"colour":"red"`), 400, "invalid_request", ""},
			{"bad body before session", e.anonymous, `{"title":"x"}`, 400, "invalid_request", ""},
			{"null assignees", e.owner, e.createBody("x", `"assignee_ids":null`), 400, "invalid_request", ""},
			{"bad project id", e.owner, `{"project_id":"nope","status_id":"x","title":"x"}`, 404, "task_resource_not_found", ""},
			{"outsider", e.outsider, e.createBody("x", ""), 404, "task_resource_not_found", ""},
			{"guest sees no project", e.guest, e.createBody("x", ""), 404, "task_resource_not_found", ""},
			{"status of another project", e.owner, fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":"x"}`,
				otherProject, f.open), 404, "task_resource_not_found", ""},
			{"blank title", e.owner, e.createBody("   ", ""), 422, "validation_failed", "title"},
			{"priority", e.owner, e.createBody("x", `"priority":"huge"`), 422, "validation_failed", "priority"},
			{"source url", e.owner, e.createBody("x", `"source_url":"javascript:alert(1)"`), 422, "validation_failed", "source_url"},
			{"both descriptions", e.owner, e.createBody("x", `"description":"a","description_json":[]`), 422,
				"validation_failed", "description_json"},
			{"start after end", e.owner, e.createBody("x", `"due_start_at":"2030-01-03T00:00:00Z","due_at":"2030-01-02T00:00:00Z"`),
				422, "validation_failed", "due_start_at"},
			{"start without end", e.owner, e.createBody("x", `"due_start_at":"2030-01-03T00:00:00Z"`), 422,
				"validation_failed", "due_start_at"},
			{"estimate too large", e.owner, e.createBody("x", `"estimate":1001`), 422, "validation_failed", "estimate"},
			{"negative estimate", e.owner, e.createBody("x", `"estimate":-1`), 422, "validation_failed", "estimate"},
			{"guest assignee", e.owner, e.createBody("x", fmt.Sprintf(`"assignee_ids":[%q]`, e.guestID)), 422,
				"validation_failed", "assignee_ids"},
			{"suspended assignee", e.owner, e.createBody("x", fmt.Sprintf(`"assignee_ids":[%q]`, e.suspendedID)), 422,
				"validation_failed", "assignee_ids"},
			{"outside assignee", e.owner, e.createBody("x", fmt.Sprintf(`"assignee_ids":[%q]`, e.outsideID)), 422,
				"validation_failed", "assignee_ids"},
			{"twice assigned", e.owner, e.createBody("x", fmt.Sprintf(`"assignee_ids":[%q,%q]`, f.member, f.member)), 422,
				"validation_failed", "assignee_ids"},
			{"foreign label", e.owner, e.createBody("x", fmt.Sprintf(`"label_ids":[%q]`, otherLabel)), 422,
				"validation_failed", "label_ids"},
			{"foreign milestone", e.owner, e.createBody("x", fmt.Sprintf(`"milestone_id":%q`, milestone)), 422,
				"validation_failed", "milestone_id"},
			{"missing parent", e.owner, e.createBody("x", fmt.Sprintf(`"parent_task_id":%q`, id.New())), 422,
				"parent_invalid", ""},
		}
		for _, c := range cases {
			status, body := c.client.call("POST", e.base, c.body)
			if status != c.status || c.code != "" && body["code"] != c.code || c.detail != "" && body["detail"] != c.detail {
				t.Errorf("%s: %d %v", c.name, status, body)
			}
		}
		if n := e.count(t, "SELECT COUNT(*) FROM tasks WHERE workspace_id = $1", f.ws); n != 4 {
			t.Errorf("rejected creates wrote tasks: %d", n)
		}
	})
}

func TestWritesUpdateTask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		task := e.create(t, `"due_start_at":"2029-12-30T00:00:00Z","due_at":"2030-01-02T00:00:00Z"`)
		taskID := task["id"].(string)
		path := e.base + "/" + taskID
		status, updated := e.owner.call("PATCH", path, `{"expected_version":0,"title":"Second title","priority":"high",`+
			`"due_at":"2030-01-03T12:30:00Z","estimate":5}`)
		if status != 200 || updated["title"] != "Second title" || updated["version"] != 1.0 || updated["estimate"] != 5.0 ||
			jsonText(t, updated["auto_closed"]) != "[]" {
			t.Fatalf("patch: %d %v", status, updated)
		}
		// Unchanged fields (status, assignees, labels, description) are left out of the activity.
		rows := e.auditRows(t, "task.updated", taskID)
		if len(rows) != 1 || jsonText(t, rows[0]) != `{"changes":{"due":{"end":"2030-01-03T12:30:00.000Z",`+
			`"start":"2029-12-30T00:00:00.000Z"},"estimate":{"from":null,"to":5},"priority":{"from":"none","to":"high"},`+
			`"title":{"from":"Task","to":"Second title"}}}` {
			t.Errorf("activity: %v", rows)
		}
		// A stale version answers the current record.
		status, stale := e.owner.call("PATCH", path, `{"expected_version":0,"title":"Lost"}`)
		conflict, _ := stale["conflict"].(map[string]any)
		current, _ := conflict["current"].(map[string]any)
		if status != 409 || stale["code"] != "conflict" || conflict["current_version"] != 1.0 ||
			current["title"] != "Second title" || current["description"] == nil {
			t.Errorf("stale: %d %v", status, stale)
		}
		// Clearing the due date clears its start too; null clears the other nullable fields.
		status, cleared := e.owner.call("PATCH", path, `{"expected_version":1,"due_at":null,"estimate":null,"source_url":null}`)
		if status != 200 || cleared["due_at"] != nil || cleared["due_start_at"] != nil || cleared["estimate"] != nil ||
			cleared["version"] != 2.0 {
			t.Errorf("clear: %d %v", status, cleared)
		}
		for _, c := range []struct{ body, detail string }{
			{`{"expected_version":2,"source_url":"javascript:alert(1)"}`, "source_url"},
			{`{"expected_version":2,"estimate":1001}`, "estimate"},
			{`{"expected_version":2,"title":" "}`, "title"},
			{`{"expected_version":2,"description":"a","description_json":[]}`, "description_json"},
			{`{"expected_version":2,"due_start_at":"2030-01-01T00:00:00Z"}`, "due_start_at"},
			{fmt.Sprintf(`{"expected_version":2,"assignee_ids":[%q]}`, e.guestID), "assignee_ids"},
			{fmt.Sprintf(`{"expected_version":2,"label_ids":[%q,%q]}`, f.label, f.label), "label_ids"},
			{`{"expected_version":2,"recurrence":{"frequency":"daily","interval":0,"base":"due"}}`, "recurrence"},
		} {
			if status, body := e.owner.call("PATCH", path, c.body); status != 422 || body["detail"] != c.detail {
				t.Errorf("%s: %d %v", c.body, status, body)
			}
		}
		for _, body := range []string{`{"title":"x"}`, `{"expected_version":-1}`, `{"expected_version":2,"estimate":1.5}`,
			`{"expected_version":2,"recurrence":{"frequency":"hourly","interval":1,"base":"due"}}`,
			`{"expected_version":2,"recurrence":{"frequency":"daily","interval":1}}`,
			`{"expected_version":2,"recurrence":{"frequency":"daily","interval":1,"base":"due","extra":1}}`,
			`{"expected_version":2,"assignee_ids":null,"x":1}`} {
			if status, resp := e.owner.call("PATCH", path, body); status != 400 {
				t.Errorf("%s: %d %v", body, status, resp)
			}
		}
		if status, _ := e.owner.call("PATCH", e.base+"/nope", `{"expected_version":2}`); status != 404 {
			t.Errorf("bad path id: %d", status)
		}
		if status, _ := e.outsider.call("PATCH", path, `{"expected_version":2}`); status != 404 {
			t.Errorf("outsider: %d", status)
		}
		// Assigning notifies the new assignees only; the description's markdown copy follows description_json.
		status, assigned := e.owner.call("PATCH", path, fmt.Sprintf(`{"expected_version":2,"assignee_ids":[%q],`+
			`"description_json":[{"type":"paragraph","content":[{"type":"text","text":"Rich","styles":{}}]}]}`, f.member))
		if status != 200 || assigned["description"] != "Rich\n" {
			t.Fatalf("assign: %d %v", status, assigned)
		}
		if n := e.count(t, "SELECT COUNT(*) FROM notifications WHERE task_id = $1 AND recipient_user_id = $2",
			taskID, f.member); n != 1 {
			t.Errorf("assignment notifications: %d", n)
		}
		if rows := e.auditRows(t, "task.updated", taskID); jsonText(t, rows[len(rows)-1]["changes"]) !=
			`{"assignees":{"added":["`+f.member.String()+`"],"removed":[]},"description":true}` {
			t.Errorf("assign activity: %v", rows[len(rows)-1])
		}
	})
}

// A task synced with a GitHub issue keeps GitHub's title and description and stays in its project; other fields
// change.
func TestWritesGithubLinkedTask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		exec(t, database, "INSERT INTO github_issue_links (workspace_id, repository, issue_number, task_id) "+
			"VALUES ($1, 'acme/app', 7, $2)", f.ws, f.c)
		path := e.base + "/" + f.c.String()
		for body, code := range map[string]string{
			`{"expected_version":3,"title":"Mine"}`:                           "github_content_read_only",
			`{"expected_version":3,"description":"Mine"}`:                     "github_content_read_only",
			`{"expected_version":3,"project_id":"` + id.New().String() + `"}`: "github_linked_move",
		} {
			if status, resp := e.owner.call("PATCH", path, body); status != 409 || resp["code"] != code {
				t.Errorf("%s: %d %v", body, status, resp)
			}
		}
		if status, resp := e.owner.call("PATCH", path, `{"expected_version":3,"priority":"high"}`); status != 200 {
			t.Errorf("priority: %d %v", status, resp)
		}
	})
}

// Nobody is assigned to a task of a private project they do not see; an assignee from before the project became
// private stays.
func TestWritesPrivateProjectAssignees(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		exec(t, database, "UPDATE projects SET private = 1 WHERE id = $1", f.project)
		third := testdb.User(t, database, "third@example.com")
		testdb.Member(t, database, f.ws, third, "member")
		path := e.base + "/" + f.b.String()
		body := fmt.Sprintf(`{"expected_version":3,"assignee_ids":[%q,%q]}`, f.member, third)
		if status, resp := e.owner.call("PATCH", path, body); status != 422 || resp["detail"] != "assignee_ids" {
			t.Errorf("new assignee without access: %d %v", status, resp)
		}
		// f.member was assigned before; re-sending the list keeps them.
		status, resp := e.owner.call("PATCH", path, fmt.Sprintf(`{"expected_version":3,"assignee_ids":[%q],"priority":"low"}`, f.member))
		if status != 200 || jsonText(t, resp["assignee_ids"]) != `["`+f.member.String()+`"]` {
			t.Errorf("kept assignee: %d %v", status, resp)
		}
		exec(t, database, "INSERT INTO project_members (project_id, workspace_id, user_id, created_at) VALUES ($1, $2, $3, $4)",
			f.project, f.ws, third, timestamp.Now())
		if status, resp := e.owner.call("PATCH", path, fmt.Sprintf(`{"expected_version":4,"assignee_ids":[%q,%q]}`,
			f.member, third)); status != 200 {
			t.Errorf("project member: %d %v", status, resp)
		}
	})
}

// A task that moves to another project takes the matching status and labels, keeps a milestone of the same
// name, leaves its cycle, goes to the end of its column and gets the target project's next number.
func TestWritesProjectMove(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		now := timestamp.Now()
		target, started, unstarted, bug := id.New(), id.New(), id.New(), id.New()
		exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
			"VALUES ($1, $2, 'Ops', 'OPS', '#112233', $3, $4)", target, f.ws, now, now)
		for i, status := range []struct {
			id             id.ID
			name, category string
		}{{started, "started", "started"}, {unstarted, "Unstarted", "unstarted"}} {
			exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, "+
				"category, position, created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#000000', $5, $6, $7, $8)",
				status.id, f.ws, target, status.name, status.category, i, now, now)
		}
		exec(t, database, "INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'bug', '#ff0000', $4, $5)", bug, f.ws, target, now, now)
		sourceMilestone, targetMilestone, cycle := id.New(), id.New(), id.New()
		for project, milestone := range map[id.ID]id.ID{f.project: sourceMilestone, target: targetMilestone} {
			exec(t, database, "INSERT INTO task_milestones (id, workspace_id, project_id, name, created_at, updated_at) "+
				"VALUES ($1, $2, $3, 'Launch', $4, $5)", milestone, f.ws, project, now, now)
		}
		exec(t, database, "INSERT INTO task_cycles (id, workspace_id, project_id, number, starts_at, ends_at, created_at, "+
			"updated_at) VALUES ($1, $2, $3, 1, $4, $5, $6, $7)", cycle, f.ws, f.project, now, now+1000, now, now)
		task := e.create(t, fmt.Sprintf(`"label_ids":[%q],"milestone_id":%q,"cycle_id":%q`, f.label, sourceMilestone, cycle))
		exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, position, "+
			"version, created_at, updated_at) VALUES ($1, $2, $3, $4, 'There', $5, 7, 0, $6, $7)",
			id.New(), f.ws, target, unstarted, f.owner, now, now)
		path := e.base + "/" + task["id"].(string)
		status, moved := e.owner.call("PATCH", path, fmt.Sprintf(`{"expected_version":0,"project_id":%q}`, target))
		if status != 200 {
			t.Fatalf("move: %d %v", status, moved)
		}
		want := map[string]string{
			"project_id": `"` + target.String() + `"`, "status_id": `"` + unstarted.String() + `"`,
			"label_ids": `["` + bug.String() + `"]`, "milestone_id": `"` + targetMilestone.String() + `"`,
			"cycle_id": "null", "position": "8", "number": "2",
		}
		for key, value := range want {
			if got := jsonText(t, moved[key]); got != value {
				t.Errorf("%s = %s, want %s", key, got, value)
			}
		}
		// The status follows the move unless the PATCH names one; a status of another project is not found.
		if status, resp := e.owner.call("PATCH", path, fmt.Sprintf(`{"expected_version":1,"status_id":%q}`, f.open)); status != 404 {
			t.Errorf("foreign status: %d %v", status, resp)
		}
		if status, resp := e.member.call("PATCH", path, fmt.Sprintf(`{"expected_version":1,"project_id":%q}`, id.New())); status != 404 {
			t.Errorf("missing project: %d %v", status, resp)
		}
		rows := e.auditRows(t, "task.updated", task["id"])
		changes := rows[len(rows)-1]["changes"].(map[string]any)
		if jsonText(t, changes["project"]) != `{"from":"`+f.project.String()+`","to":"`+target.String()+`"}` ||
			changes["status"] == nil || changes["labels"] == nil || changes["milestone"] == nil || changes["cycle"] == nil {
			t.Errorf("move activity: %v", changes)
		}
	})
}

func TestWritesBulkUpdates(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		path := e.base + "/bulk"
		item := func(taskID id.ID, version int, extra string) string {
			return fmt.Sprintf(`{"id":%q,"expected_version":%d%s}`, taskID, version, extra)
		}
		status, resp := e.owner.call("POST", path, `{"updates":[`+item(f.d, 3, `,"priority":"high"`)+","+
			item(f.c, 3, `,"title":"Renamed"`)+`]}`)
		items, _ := resp["items"].([]any)
		if status != 200 || len(items) != 2 || items[0].(map[string]any)["id"] != f.d.String() ||
			items[1].(map[string]any)["title"] != "Renamed" || resp["next_cursor"] != nil ||
			jsonText(t, resp["auto_closed"]) != "[]" {
			t.Fatalf("bulk: %d %v", status, resp)
		}
		if rows := e.auditRows(t, "task.bulk_updated", f.ws); len(rows) != 1 {
			t.Errorf("bulk audit: %v", rows)
		}
		for _, taskID := range []id.ID{f.c, f.d} {
			if rows := e.auditRows(t, "task.updated", taskID); len(rows) != 1 {
				t.Errorf("task.updated of %s: %v", taskID, rows)
			}
		}
		// All or nothing: the stale second item leaves the first unchanged.
		status, resp = e.owner.call("POST", path, `{"updates":[`+item(f.d, 4, `,"priority":"low"`)+","+
			item(f.c, 3, `,"title":"Lost"`)+`]}`)
		if status != 409 || resp["code"] != "conflict" {
			t.Errorf("stale item: %d %v", status, resp)
		}
		if n := e.count(t, "SELECT version FROM tasks WHERE id = $1", f.d); n != 4 {
			t.Errorf("first item written: version %d", n)
		}
		cases := []struct {
			client writesClient
			body   string
			status int
			detail string
		}{
			{e.owner, `{"updates":[]}`, 422, "updates"},
			{e.owner, `{"updates":[` + item(f.d, 4, "") + "," + item(f.d, 4, "") + `]}`, 422, "updates"},
			{e.owner, `{"updates":[{"id":"nope","expected_version":4}]}`, 404, ""},
			{e.anonymous, `{"updates":[{"id":"x"}]}`, 400, ""},
			{e.anonymous, `{"updates":[{"id":"x","expected_version":0,"description_json":[]}]}`, 400, ""},
			{e.anonymous, `{"updates":[null]}`, 400, ""},
			{e.anonymous, `{"updates":[` + item(f.d, 4, "") + `]}`, 401, ""},
			{e.owner, `{"updates":[` + item(f.d, 4, `,"title":" "`) + `]}`, 422, "title"},
		}
		for _, c := range cases {
			if status, resp := c.client.call("POST", path, c.body); status != c.status || c.detail != "" && resp["detail"] != c.detail {
				t.Errorf("%s: %d %v", c.body, status, resp)
			}
		}
		var many []string
		for range 101 {
			many = append(many, item(id.New(), 0, ""))
		}
		if status, resp := e.owner.call("POST", path, `{"updates":[`+strings.Join(many, ",")+`]}`); status != 422 ||
			resp["detail"] != "updates" {
			t.Errorf("101 items: %d %v", status, resp)
		}
	})
}

func TestWritesReorder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		path := e.base + "/reorder"
		status, resp := e.owner.call("POST", path, fmt.Sprintf(`{"items":[{"id":%q,"expected_version":3,"position":9},`+
			`{"id":%q,"expected_version":3,"position":8}]}`, f.d, f.c))
		items, _ := resp["items"].([]any)
		if status != 200 || len(items) != 2 || items[0].(map[string]any)["position"] != 9.0 ||
			items[1].(map[string]any)["position"] != 8.0 || resp["next_cursor"] != nil {
			t.Fatalf("reorder: %d %v", status, resp)
		}
		// A reorder alone changes nothing the task's activity shows.
		if len(e.auditRows(t, "task.reordered", f.ws)) != 1 || len(e.auditRows(t, "task.updated", f.d)) != 0 {
			t.Errorf("reorder audit")
		}
		status, resp = e.owner.call("POST", path, fmt.Sprintf(`{"items":[{"id":%q,"expected_version":4,"position":1},`+
			`{"id":%q,"expected_version":3,"position":2}]}`, f.d, f.c))
		if status != 409 || e.count(t, "SELECT position FROM tasks WHERE id = $1", f.d) != 9 {
			t.Errorf("stale reorder: %d %v", status, resp)
		}
		for body, want := range map[string]int{
			`{"items":[]}`: 422, `{"items":[{"id":"x","position":1}]}`: 400,
			fmt.Sprintf(`{"items":[{"id":%q,"expected_version":4,"position":1},{"id":%q,"expected_version":4,"position":2}]}`,
				f.d, f.d): 422,
		} {
			if status, resp := e.owner.call("POST", path, body); status != want {
				t.Errorf("%s: %d %v", body, status, resp)
			}
		}
	})
}
