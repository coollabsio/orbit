package publicapi_test

// Tests of the planning routes: milestones, cycles, statuses and labels writes,
// moves between approved projects (single and bulk), reorders, relations, time entries, notifications and
// webhooks:manage tokens.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/publicapi"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/webhooks"
)

func eachPlanningBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d8a_b_test_", test)
}

func TestMilestonesCyclesStatusesAndLabelsCanBeWrittenAndDeleted(t *testing.T) {
	eachPlanningBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		other := f.createProject("Other", "OTH")
		writer := f.token(f.owner, []id.ID{f.project.ID}, apitokens.TasksWrite)
		reader := f.token(f.owner, []id.ID{f.project.ID}, apitokens.TasksRead)
		project := f.base + "/projects/" + f.project.ID.String()

		expect(t, reader.call("POST", project+"/milestones", `{"name":"Beta"}`), http.StatusForbidden, "")
		expect(t, writer.call("POST", f.base+"/projects/"+other.ID.String()+"/milestones", `{"name":"Beta"}`),
			http.StatusNotFound, "")
		bad := writer.call("POST", project+"/milestones", `{"name":"Beta","target_at":"next week"}`)
		expect(t, bad, http.StatusBadRequest, "")
		if detail, _ := bad.body["detail"].(string); !strings.Contains(detail, "target_at") {
			t.Fatalf("detail: %s", bad.raw)
		}
		milestone := writer.call("POST", project+"/milestones", `{"name":"Beta","target_at":"2026-12-01"}`)
		expect(t, milestone, http.StatusCreated, "")
		// A day is stored at noon UTC, as the web app stores it.
		if at, _ := milestone.body["target_at"].(string); !strings.HasPrefix(at, "2026-12-01T12:00:00") {
			t.Fatalf("target_at: %s", milestone.raw)
		}
		milestonePath := project + "/milestones/" + milestone.body["id"].(string)
		renamed := writer.call("PATCH", milestonePath,
			fmt.Sprintf(`{"expected_version":%s,"name":"GA","target_at":null}`, num(milestone.body["version"])))
		expect(t, renamed, http.StatusOK, "")
		if renamed.body["name"] != "GA" || renamed.body["target_at"] != nil {
			t.Fatalf("renamed: %s", renamed.raw)
		}
		expect(t, writer.call("DELETE", milestonePath+"?expected_version="+num(milestone.body["version"]), ""),
			http.StatusConflict, "")
		expect(t, writer.call("DELETE", milestonePath+"?expected_version="+num(renamed.body["version"]), ""),
			http.StatusNoContent, "")

		cycle := writer.call("POST", project+"/cycles", `{"starts_at":"2026-11-23","ends_at":"2026-12-07"}`)
		expect(t, cycle, http.StatusCreated, "")
		if cycle.body["number"] != float64(1) {
			t.Fatalf("cycle: %s", cycle.raw)
		}
		cyclePath := project + "/cycles/" + cycle.body["id"].(string)
		named := writer.call("PATCH", cyclePath,
			fmt.Sprintf(`{"expected_version":%s,"name":"Sprint 1"}`, num(cycle.body["version"])))
		expect(t, named, http.StatusOK, "")
		if named.body["name"] != "Sprint 1" {
			t.Fatalf("named: %s", named.raw)
		}
		expect(t, writer.call("DELETE", cyclePath+"?expected_version="+num(named.body["version"]), ""),
			http.StatusNoContent, "")

		label := writer.call("POST", project+"/labels", `{"name":"Bug"}`)
		expect(t, label, http.StatusCreated, "")
		labelPath := project + "/labels/" + label.body["id"].(string)
		// expected_version is required.
		expect(t, writer.call("DELETE", labelPath, ""), http.StatusBadRequest, "")
		expect(t, writer.call("DELETE", labelPath+"?expected_version="+num(label.body["version"]), ""),
			http.StatusNoContent, "")
		status := writer.call("POST", project+"/statuses", `{"name":"Review","category":"started"}`)
		expect(t, status, http.StatusCreated, "")
		expect(t, writer.call("DELETE", fmt.Sprintf("%s/statuses/%s?expected_version=%s", project,
			status.body["id"], num(status.body["version"])), ""), http.StatusNoContent, "")
	})
}

func TestTasksMoveOnlyBetweenApprovedProjects(t *testing.T) {
	eachPlanningBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		other := f.createProject("Other", "OTH")
		target := f.createProject("Target", "TGT")
		token := f.token(f.owner, []id.ID{f.project.ID, target.ID}, apitokens.TasksWrite)
		task := f.createTask(token, f.project.ID, "Move me")
		version := num(token.call("GET", f.base+"/tasks/"+task, "").body["version"])

		// The source and the target must both be approved: other is not.
		expect(t, token.call("PATCH", f.base+"/tasks/"+task,
			fmt.Sprintf(`{"expected_version":%s,"project_id":%q}`, version, other.ID)), http.StatusNotFound, "")
		expect(t, token.call("POST", f.base+"/tasks/bulk", fmt.Sprintf(
			`{"updates":[{"task":%q,"expected_version":%s,"project_id":%q}]}`, task, version, other.ID)),
			http.StatusNotFound, "")

		moved := token.call("PATCH", f.base+"/tasks/"+task,
			fmt.Sprintf(`{"expected_version":%s,"project_id":%q}`, version, target.ID))
		expect(t, moved, http.StatusOK, "")
		if moved.body["project_id"] != target.ID.String() ||
			!strings.HasPrefix(moved.body["identifier"].(string), "TGT-") {
			t.Fatalf("moved: %s", moved.raw)
		}

		// Bulk items move too.
		bulk := token.call("POST", f.base+"/tasks/bulk", fmt.Sprintf(
			`{"updates":[{"task":%q,"expected_version":%s,"project_id":%q}]}`, task, num(moved.body["version"]),
			f.project.ID))
		expect(t, bulk, http.StatusOK, "")
		items := bulk.body["items"].([]any)
		if items[0].(map[string]any)["project_id"] != f.project.ID.String() {
			t.Fatalf("bulk: %s", bulk.raw)
		}
		// A bulk item without expected_version is the fixed invalid input.
		expect(t, token.call("POST", f.base+"/tasks/bulk", fmt.Sprintf(`{"updates":[{"task":%q}]}`, task)),
			http.StatusBadRequest, "")
	})
}

func TestReorderRelationsAndTimeEntries(t *testing.T) {
	eachPlanningBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		writer := f.token(f.owner, nil, apitokens.TasksWrite)
		first := f.createTask(writer, f.project.ID, "First")
		second := f.createTask(writer, f.project.ID, "Second")
		one := writer.call("GET", f.base+"/tasks/"+first, "")

		reordered := writer.call("POST", f.base+"/tasks/reorder", fmt.Sprintf(
			`{"items":[{"id":%q,"expected_version":%s,"position":5000}]}`, first, num(one.body["version"])))
		expect(t, reordered, http.StatusOK, "")
		expect(t, writer.call("POST", f.base+"/tasks/reorder", `{"items":[{"id":"x"}]}`), http.StatusBadRequest, "")

		relation := writer.call("POST", f.base+"/tasks/"+first+"/relations",
			fmt.Sprintf(`{"type":"blocks","task_id":%q}`, second))
		expect(t, relation, http.StatusCreated, "")
		listed := writer.call("GET", f.base+"/tasks/"+second+"/relations", "")
		expect(t, listed, http.StatusOK, "")
		if len(listed.body["items"].([]any)) != 1 {
			t.Fatalf("relations: %s", listed.raw)
		}
		expect(t, writer.call("DELETE", f.base+"/tasks/"+first+"/relations/"+relation.body["id"].(string), ""),
			http.StatusNoContent, "")

		// Time tracking is on when the project shows the workspace's Time tracking field.
		expect(t, writer.call("POST", f.base+"/tasks/"+first+"/time-entries", `{"minutes":30}`),
			http.StatusBadRequest, "")
		store := tasks.NewStore(database)
		field, err := store.CreateTaskField(context.Background(), f.workspace, f.owner, "Time", tasks.FieldTimeTracking,
			nil, "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetProjectTaskFields(context.Background(), f.workspace, f.project.ID, f.owner,
			[]id.ID{field.ID}, "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		entry := writer.call("POST", f.base+"/tasks/"+first+"/time-entries", `{"minutes":30,"note":"Work"}`)
		expect(t, entry, http.StatusCreated, "")
		entries := writer.call("GET", f.base+"/tasks/"+first+"/time-entries", "")
		if entries.status != http.StatusOK || len(entries.body["items"].([]any)) != 1 {
			t.Fatalf("entries: %s", entries.raw)
		}
		entryPath := f.base + "/time-entries/" + entry.body["id"].(string)
		updated := writer.call("PATCH", entryPath, `{"minutes":45}`)
		expect(t, updated, http.StatusOK, "")
		if updated.body["minutes"] != float64(45) {
			t.Fatalf("updated: %s", updated.raw)
		}
		expect(t, writer.call("DELETE", entryPath, ""), http.StatusNoContent, "")
		// A service account logs time only for a user.
		robot := f.serviceToken(apitokens.TasksWrite)
		expect(t, robot.call("POST", f.base+"/tasks/"+first+"/time-entries", `{"minutes":30}`),
			http.StatusBadRequest, "")
	})
}

func TestNotificationsOfTheTokenUser(t *testing.T) {
	eachPlanningBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		writer := f.token(f.owner, nil, apitokens.TasksWrite)
		// Members may not make tokens: the recipient is an admin.
		recipient := testdb.User(t, database, "admin@example.com")
		testdb.Member(t, database, f.workspace, recipient, "admin")
		inbox := f.token(recipient, nil, apitokens.TasksWrite)
		statuses := writer.call("GET", f.base+"/projects/"+f.project.ID.String()+"/statuses", "")
		status := statuses.body["items"].([]any)[0].(map[string]any)["id"]
		expect(t, writer.call("POST", f.base+"/tasks", fmt.Sprintf(
			`{"project_id":%q,"status_id":%q,"title":"For you","assignee_ids":[%q]}`, f.project.ID, status,
			recipient)), http.StatusCreated, "")

		unread := inbox.call("GET", f.base+"/notifications?unread=true", "")
		expect(t, unread, http.StatusOK, "")
		items := unread.body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("notifications: %s", unread.raw)
		}
		notification := items[0].(map[string]any)["id"].(string)
		read := inbox.call("POST", f.base+"/notifications/"+notification+"/read", "")
		expect(t, read, http.StatusOK, "")
		if read.body["read_at"] == nil {
			t.Fatalf("read: %s", read.raw)
		}
		all := inbox.call("POST", f.base+"/notifications/read-all", "")
		if all.status != http.StatusOK || all.body["updated"] != float64(0) {
			t.Fatalf("read-all: %s", all.raw)
		}
		expect(t, inbox.call("POST", f.base+"/notifications/"+id.New().String()+"/read", ""),
			http.StatusNotFound, "")
	})
}

func TestWebhooksManageTokensRunTheWebAppsWebhookManagement(t *testing.T) {
	eachPlanningBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		var key [32]byte
		f.router = httpx.NewRouter()
		publicapi.Register(f.router, publicapi.Deps{Tokens: apitokens.NewStore(database),
			API: tokenapi.New(database, "http://orbit.test"), Webhooks: webhooks.NewHandlers(database, nil, &key, false)})
		admin := testdb.User(t, database, "admin@example.com")
		testdb.Member(t, database, f.workspace, admin, "admin")
		token := f.token(admin, []id.ID{}, apitokens.WebhooksManage)
		body := fmt.Sprintf(`{"name":"CI","url":"https://hooks.example.com/orbit","event_types":["task.created"],`+
			`"project_ids":[%q]}`, f.project.ID)

		created := token.call("POST", f.base+"/webhooks", body)
		expect(t, created, http.StatusCreated, "")
		if secret, _ := created.body["signing_secret"].(string); !strings.HasPrefix(secret, "whsec_") {
			t.Fatalf("created: %s", created.raw)
		}
		webhook := f.base + "/webhooks/" + created.body["id"].(string)
		list := token.call("GET", f.base+"/webhooks", "")
		if list.status != http.StatusOK || strings.Count(list.raw, `"id":"`) != 1 {
			t.Fatalf("list: %s", list.raw)
		}
		updated := token.call("PATCH", webhook, `{"name":"CI 2","enabled":false}`)
		if updated.status != http.StatusOK || updated.body["name"] != "CI 2" || updated.body["enabled"] != false {
			t.Fatalf("updated: %s", updated.raw)
		}
		expect(t, token.call("GET", webhook, ""), http.StatusOK, "")
		rotated := token.call("POST", webhook+"/rotate-secret", "")
		if rotated.status != http.StatusOK || rotated.body["signing_secret"] == created.body["signing_secret"] {
			t.Fatalf("rotated: %s", rotated.raw)
		}
		deliveries := token.call("GET", webhook+"/deliveries", "")
		if deliveries.status != http.StatusOK || deliveries.raw != "[]" {
			t.Fatalf("deliveries: %s", deliveries.raw)
		}
		expect(t, token.call("POST", webhook+"/deliveries/"+id.New().String()+"/retry", ""), http.StatusNotFound, "")
		// The SSRF guard of the web app still applies.
		expect(t, token.call("PATCH", webhook, `{"url":"http://127.0.0.1/internal"}`),
			http.StatusUnprocessableEntity, "")
		expect(t, token.call("DELETE", webhook, ""), http.StatusNoContent, "")

		// Without the scope: refused.
		tasksToken := f.token(admin, []id.ID{f.project.ID}, apitokens.TasksWrite)
		expect(t, tasksToken.call("GET", f.base+"/webhooks", ""), http.StatusForbidden, "insufficient_scope")
		// Another workspace in the path is not found, after the scope check.
		expect(t, token.call("GET", "/api/public/v1/workspaces/"+id.New().String()+"/webhooks", ""),
			http.StatusNotFound, "webhook_not_found")

		// A creator who stops being an admin loses it on the next call.
		if _, err := database.Pool().ExecContext(context.Background(),
			"UPDATE memberships SET role = 'member' WHERE workspace_id = $1 AND user_id = $2",
			f.workspace.String(), admin.String()); err != nil {
			t.Fatal(err)
		}
		expect(t, token.call("POST", f.base+"/webhooks", body), http.StatusForbidden, "webhook_manager_required")
	})
}
