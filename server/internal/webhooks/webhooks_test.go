package webhooks_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/webhooks"
)

var appKey = &[32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}

type fixture struct {
	t           *testing.T
	database    *db.Database
	router      *httpx.Router
	token       string
	ownerID     id.ID
	workspaceID string
	projectID   string
	statusID    string
}

func eachBackend(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d8b_wh_", func(t *testing.T, database *db.Database) {
		test(t, newFixture(t, database, false))
	})
}

// newFixture serves the task and webhook routes (development: local receivers are allowed), with task events
// captured as the server captures them.
func newFixture(t *testing.T, database *db.Database, development bool) *fixture {
	previous := hooks.CaptureTaskEvent
	hooks.CaptureTaskEvent = webhooks.Capture(database.Backend())
	t.Cleanup(func() { hooks.CaptureTaskEvent = previous })
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	tasks.Register(router, auth, tasks.NewStore(database))
	webhooks.Register(router, webhooks.NewHandlers(database, auth, appKey, development))
	ownerID := testdb.User(t, database, "owner@example.com")
	workspaceID := testdb.Workspace(t, database, ownerID, "Orbit")
	f := &fixture{t: t, database: database, router: router, token: testdb.Session(t, database, ownerID),
		ownerID: ownerID, workspaceID: workspaceID.String()}
	f.projectID, f.statusID = f.createProject("GEN")
	return f
}

func (f *fixture) call(method, path string, body any) (int, any) {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = strings.NewReader(string(encoded))
	}
	request := httptest.NewRequest(method, "/api/v1/workspaces/"+f.workspaceID+path, reader)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+f.token)
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	var decoded any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			f.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func (f *fixture) must(status int, method, path string, body any) map[string]any {
	f.t.Helper()
	code, value := f.call(method, path, body)
	if code != status {
		f.t.Fatalf("%s %s: %d %v", method, path, code, value)
	}
	object, _ := value.(map[string]any)
	return object
}

func (f *fixture) scalar(query string, args ...any) string {
	f.t.Helper()
	var value string
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatal(err)
	}
	return value
}

func (f *fixture) createProject(key string) (projectID, statusID string) {
	project := f.must(201, "POST", "/projects", map[string]any{"name": key, "key": key, "color": "#123456"})
	projectID = project["id"].(string)
	return projectID, f.scalar("SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1", projectID)
}

func (f *fixture) createTask(projectID, statusID, title string) map[string]any {
	return f.must(201, "POST", "/tasks", map[string]any{"project_id": projectID, "status_id": statusID, "title": title})
}

func (f *fixture) createWebhook(body map[string]any) map[string]any {
	return f.must(201, "POST", "/webhooks", body)
}

type delivery struct {
	eventType, resourceID, state string
	body                         map[string]any
}

// deliveries is every delivery, oldest first.
func (f *fixture) deliveries() []delivery {
	f.t.Helper()
	rows, err := f.database.Pool().Query("SELECT event_type, resource_id, state, body FROM webhook_deliveries ORDER BY created_at, id")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var all []delivery
	for rows.Next() {
		var d delivery
		var body string
		if err := rows.Scan(&d.eventType, &d.resourceID, &d.state, &body); err != nil {
			f.t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(body), &d.body); err != nil {
			f.t.Fatal(err)
		}
		all = append(all, d)
	}
	return all
}

func (f *fixture) deliveryJobs() string {
	return f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM jobs WHERE kind = 'webhook.deliver'")
}

var allEvents = []string{"task.created", "task.updated", "task.deleted"}

func get(value any, keys ...string) any {
	for _, key := range keys {
		object, _ := value.(map[string]any)
		value = object[key]
	}
	return value
}

func equalJSON(t *testing.T, what string, got any, want string) {
	t.Helper()
	var wanted any
	if err := json.Unmarshal([]byte(want), &wanted); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, wanted) {
		encoded, _ := json.Marshal(got)
		t.Fatalf("%s: got %s, want %s", what, encoded, want)
	}
}

func TestATaskMovedOutOfASelectedProjectReachesItsOldSubscribers(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		otherProject, otherStatus := f.createProject("OTHER")
		for _, project := range []string{f.projectID, otherProject} {
			f.createWebhook(map[string]any{"name": "Hook", "url": "https://hooks.example.com/orbit",
				"event_types": []string{"task.updated"}, "project_ids": []string{project}})
		}
		task := f.createTask(f.projectID, f.statusID, "Moving")
		taskID := task["id"].(string)
		f.must(200, "PATCH", "/tasks/"+taskID, map[string]any{"expected_version": task["version"],
			"project_id": otherProject, "status_id": otherStatus})

		all := f.deliveries()
		if len(all) != 2 || all[0].body["id"] != all[1].body["id"] {
			t.Fatalf("one event, two deliveries: %v", all)
		}
		var old, moved map[string]any
		for _, d := range all {
			if get(d.body, "data", "moved_out") == true {
				old = d.body
			} else {
				moved = d.body
			}
		}
		if old == nil || moved == nil {
			t.Fatalf("deliveries: %v", all)
		}
		data := old["data"].(map[string]any)
		if _, ok := get(data, "task", "version").(float64); !ok {
			t.Fatalf("version: %v", data)
		}
		data["task"].(map[string]any)["version"] = 0.0
		equalJSON(t, "moved out", data, `{"project_id":"`+f.projectID+`","moved_out":true,"task":{"id":"`+taskID+
			`","version":0},"changes":{"project":{"from":"`+f.projectID+`","to":null}}}`)
		if get(moved, "data", "project_id") != otherProject || get(moved, "data", "task", "title") != "Moving" {
			t.Fatalf("moved in: %v", moved)
		}
		equalJSON(t, "project change", get(moved, "data", "changes", "project"), `{"from":null,"to":"`+otherProject+`"}`)
		equalJSON(t, "status change", get(moved, "data", "changes", "status"), `{"from":null,"to":"`+otherStatus+`"}`)
	})
}

func TestTaskEventsOfSelectedProjectsBecomeDeliveries(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		otherProject, otherStatus := f.createProject("OTHER")
		webhook := f.createWebhook(map[string]any{"name": "Sync", "url": "https://hooks.example.com/orbit",
			"event_types": allEvents, "project_ids": []string{f.projectID}})
		if secret, _ := webhook["signing_secret"].(string); !strings.HasPrefix(secret, "whsec_") ||
			webhook["enabled"] != true {
			t.Fatalf("created: %v", webhook)
		}
		equalJSON(t, "project_ids", webhook["project_ids"], `["`+f.projectID+`"]`)
		webhookID := webhook["id"].(string)
		if read := f.must(200, "GET", "/webhooks/"+webhookID, nil); read["signing_secret"] != nil {
			t.Fatalf("the secret is shown once: %v", read)
		}

		task := f.createTask(f.projectID, f.statusID, "Watched")
		taskID := task["id"].(string)
		updated := f.must(200, "PATCH", "/tasks/"+taskID, map[string]any{"expected_version": task["version"],
			"priority": "high"})
		f.must(204, "DELETE", "/tasks/"+taskID+"?expected_version="+jsonText(updated["version"]), nil)
		f.createTask(otherProject, otherStatus, "Not watched")

		all := f.deliveries()
		var summary []string
		for _, d := range all {
			summary = append(summary, d.eventType+" "+d.resourceID+" "+d.state)
		}
		want := []string{"task.created " + taskID + " pending", "task.updated " + taskID + " pending",
			"task.deleted " + taskID + " pending"}
		if !reflect.DeepEqual(summary, want) || f.deliveryJobs() != "3" {
			t.Fatalf("deliveries: %v, jobs %s", summary, f.deliveryJobs())
		}
		created := all[0].body
		if created["type"] != "task.created" || created["schema_version"] != 1.0 ||
			created["workspace_id"] != f.workspaceID || get(created, "data", "project_id") != f.projectID ||
			get(created, "data", "task", "title") != "Watched" || get(created, "data", "task", "identifier") != "GEN-1" {
			t.Fatalf("created: %v", created)
		}
		if task, _ := get(created, "data", "task").(map[string]any); task == nil || task["parent_task_id"] != nil ||
			!hasKey(task, "parent_task_id") {
			t.Fatalf("parent_task_id: %v", created)
		}
		equalJSON(t, "resource", created["resource"], `{"type":"task","id":"`+taskID+`"}`)
		equalJSON(t, "origin", created["origin"], `{"action":"task.created"}`)
		equalJSON(t, "actor", created["actor"], `{"user_id":"`+f.ownerID.String()+
			`","api_token_id":null,"service_account_id":null,"service_account_name":null}`)
		equalJSON(t, "created changes", get(created, "data", "changes"), `{}`)
		update := all[1].body
		equalJSON(t, "updated changes", get(update, "data", "changes"), `{"priority":{"from":"none","to":"high"}}`)
		if update["id"] == created["id"] {
			t.Fatal("one event id per event")
		}
		deleted := get(all[2].body, "data", "task").(map[string]any)
		if deleted["id"] != taskID || deleted["identifier"] != "GEN-1" || deleted["title"] != nil {
			t.Fatalf("deleted: %v", deleted)
		}
		if _, ok := deleted["deleted_at"].(string); !ok {
			t.Fatalf("deleted_at: %v", deleted)
		}

		_, listed := f.call("GET", "/webhooks/"+webhookID+"/deliveries", nil)
		var states []string
		for _, d := range listed.([]any) {
			states = append(states, get(d, "event_type").(string)+" "+get(d, "state").(string))
		}
		if !reflect.DeepEqual(states, []string{"task.deleted pending", "task.updated pending", "task.created pending"}) {
			t.Fatalf("listed: %v", states)
		}
	})
}

func hasKey(object map[string]any, key string) bool {
	_, ok := object[key]
	return ok
}

func jsonText(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestDisabledSubscriptionsAndOtherEventTypesProduceNoDeliveries(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		f.createWebhook(map[string]any{"name": "Off", "url": "https://hooks.example.com/off",
			"event_types": allEvents, "project_ids": []string{f.projectID}, "enabled": false})
		f.createWebhook(map[string]any{"name": "Deletes only", "url": "https://hooks.example.com/deletes",
			"event_types": []string{"task.deleted"}, "project_ids": []string{f.projectID}})
		f.createTask(f.projectID, f.statusID, "Quiet")
		if len(f.deliveries()) != 0 || f.deliveryJobs() != "0" {
			t.Fatalf("deliveries: %v", f.deliveries())
		}
	})
}

func TestARolledBackWriteLeavesNoDelivery(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		f.createWebhook(map[string]any{"name": "Updates", "url": "https://hooks.example.com/updates",
			"event_types": []string{"task.updated"}, "project_ids": []string{f.projectID}})
		first := f.createTask(f.projectID, f.statusID, "First")
		second := f.createTask(f.projectID, f.statusID, "Second")
		// The first update is written and recorded, then the stale second one rolls both back.
		f.must(409, "POST", "/tasks/bulk", map[string]any{"updates": []any{
			map[string]any{"id": first["id"], "expected_version": first["version"], "priority": "high"},
			map[string]any{"id": second["id"], "expected_version": 99, "priority": "urgent"},
		}})
		if len(f.deliveries()) != 0 || f.deliveryJobs() != "0" {
			t.Fatalf("deliveries: %v", f.deliveries())
		}
	})
}

func TestOnlyFailedOrCancelledDeliveriesCanBeRetried(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		webhook := f.createWebhook(map[string]any{"name": "Retry", "url": "https://hooks.example.com/retry",
			"event_types": []string{"task.created"}, "project_ids": []string{f.projectID}})
		webhookID := webhook["id"].(string)
		f.createTask(f.projectID, f.statusID, "Retried")
		deliveryID := f.scalar("SELECT id FROM webhook_deliveries")
		retry := "/webhooks/" + webhookID + "/deliveries/" + deliveryID + "/retry"
		if problem := f.must(409, "POST", retry, nil); problem["code"] != "webhook_delivery_not_retryable" {
			t.Fatalf("pending: %v", problem)
		}
		f.must(200, "PATCH", "/webhooks/"+webhookID, map[string]any{"enabled": false})
		if state := f.deliveries()[0].state; state != "cancelled" {
			t.Fatalf("turning it off cancels: %s", state)
		}
		retried := f.must(200, "POST", retry, nil)
		if retried["state"] != "pending" || retried["attempt_count"] != 0.0 || f.deliveryJobs() != "2" {
			t.Fatalf("retried: %v, jobs %s", retried, f.deliveryJobs())
		}
		current := f.scalar("SELECT job_id FROM webhook_deliveries WHERE id = $1", deliveryID)
		newest := f.scalar("SELECT id FROM jobs WHERE kind = 'webhook.deliver' ORDER BY created_at DESC, id DESC LIMIT 1")
		if current != newest {
			t.Fatal("only the newest job may send it")
		}
	})
}

func TestSubscriptionsAreValidated(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		valid := func() map[string]any {
			return map[string]any{"name": "Valid", "url": "https://hooks.example.com/valid",
				"event_types": []string{"task.created"}, "project_ids": []string{f.projectID}}
		}
		for _, c := range []struct {
			field string
			value any
		}{
			{"url", "http://hooks.example.com/plain"},
			{"url", "https://127.0.0.1/local"},
			{"url", "https://intranet.local/hook"},
			{"event_types", []string{}},
			{"project_ids", []string{}},
			{"project_ids", []string{id.New().String()}},
			{"project_ids", []string{"not-an-id"}},
			{"name", "  "},
			{"name", strings.Repeat("n", 101)},
		} {
			body := valid()
			body[c.field] = c.value
			if status, problem := f.call("POST", "/webhooks", body); status != 422 || get(problem, "detail") != c.field {
				t.Fatalf("%s %v: %d %v", c.field, c.value, status, problem)
			}
		}
		for _, change := range []func(map[string]any){
			func(body map[string]any) { body["event_types"] = []string{"task.purged"} },
			func(body map[string]any) { body["project_ids"] = []any{nil} },
			func(body map[string]any) { body["enabled"] = nil },
			func(body map[string]any) { delete(body, "project_ids") },
		} {
			body := valid()
			change(body)
			if status, problem := f.call("POST", "/webhooks", body); status != 400 {
				t.Fatalf("%v: %d %v", body, status, problem)
			}
		}
		if status, list := f.call("GET", "/webhooks", nil); status != 200 || jsonText(list) != "[]" {
			t.Fatalf("list: %d %v", status, list)
		}
		// Names are trimmed, and event types and projects are stored sorted, without duplicates.
		body := valid()
		body["name"] = "  Sorted "
		body["event_types"] = []string{"task.updated", "task.created", "task.updated"}
		body["project_ids"] = []string{f.projectID, f.projectID}
		created := f.createWebhook(body)
		if created["name"] != "Sorted" || jsonText(created["event_types"]) != `["task.created","task.updated"]` ||
			jsonText(created["project_ids"]) != `["`+f.projectID+`"]` {
			t.Fatalf("created: %v", created)
		}
	})
}

// A member without integrations.manage is refused; an outsider and another workspace's webhook are not found.
func TestOnlyManagersReachWebhooks(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		webhook := f.createWebhook(map[string]any{"name": "Mine", "url": "https://hooks.example.com/mine",
			"event_types": allEvents, "project_ids": []string{f.projectID}})
		memberID := testdb.User(t, f.database, "member@example.com")
		testdb.Member(t, f.database, id.MustParse(f.workspaceID), memberID, "member")
		member := *f
		member.token = testdb.Session(t, f.database, memberID)
		if status, problem := member.call("GET", "/webhooks", nil); status != 403 ||
			get(problem, "code") != "webhook_manager_required" {
			t.Fatalf("member: %d %v", status, problem)
		}
		outsiderID := testdb.User(t, f.database, "outsider@example.com")
		otherWorkspace := testdb.Workspace(t, f.database, outsiderID, "Other")
		outsider := *f
		outsider.token = testdb.Session(t, f.database, outsiderID)
		if status, problem := outsider.call("GET", "/webhooks", nil); status != 404 ||
			get(problem, "code") != "webhook_not_found" {
			t.Fatalf("outsider: %d %v", status, problem)
		}
		outsider.workspaceID = otherWorkspace.String()
		if status, problem := outsider.call("GET", "/webhooks/"+webhook["id"].(string), nil); status != 404 ||
			get(problem, "code") != "webhook_not_found" {
			t.Fatalf("other workspace: %d %v", status, problem)
		}
		anonymous := *f
		anonymous.token = "nope"
		if status, problem := anonymous.call("POST", "/webhooks", map[string]any{"bad": 1}); status != 401 {
			t.Fatalf("the session comes before the body: %d %v", status, problem)
		}
	})
}

// The public API's caller: a personal token with webhooks:manage of the workspace, whose creator manages it.
func TestTokenCallers(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		auth := session.NewAuthenticator(f.database, session.SecureCookies())
		h := webhooks.NewHandlers(f.database, auth, appKey, false)
		workspaceID := id.MustParse(f.workspaceID)
		adminID := testdb.User(t, f.database, "admin@example.com")
		testdb.Member(t, f.database, workspaceID, adminID, "admin")
		call := func(principal *apitokens.Principal, workspace string) (int, any) {
			router := httpx.NewRouter()
			router.Handle("GET /public/{workspace_id}/webhooks", func(c *httpx.Ctx) error { return h.List(c, principal) })
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest("GET", "/public/"+workspace+"/webhooks", nil))
			var decoded any
			_ = json.Unmarshal(response.Body.Bytes(), &decoded)
			return response.Code, decoded
		}
		token := func() *apitokens.Principal {
			return &apitokens.Principal{WorkspaceID: workspaceID, ActorID: adminID, CreatorID: adminID,
				ProjectIDs: []id.ID{}, Scopes: []apitokens.Scope{apitokens.WebhooksManage}}
		}
		if status, list := call(token(), f.workspaceID); status != 200 || jsonText(list) != "[]" {
			t.Fatalf("token: %d %v", status, list)
		}
		noScope := token()
		noScope.Scopes = []apitokens.Scope{apitokens.TasksWrite}
		robot := token()
		robot.ServiceAccount = &apitokens.ServiceAccount{ID: id.New(), Name: "robot"}
		for _, principal := range []*apitokens.Principal{noScope, robot} {
			if status, problem := call(principal, f.workspaceID); status != 403 || get(problem, "code") != "insufficient_scope" {
				t.Fatalf("scope: %d %v", status, problem)
			}
		}
		// The admin owns another workspace, but the token is not of that one.
		ownWorkspace := testdb.Workspace(t, f.database, adminID, "Own")
		if status, problem := call(token(), ownWorkspace.String()); status != 404 || get(problem, "code") != "webhook_not_found" {
			t.Fatalf("another workspace: %d %v", status, problem)
		}
		if _, err := f.database.Pool().Exec("UPDATE memberships SET role = 'member' WHERE user_id = $1 AND workspace_id = $2", adminID, workspaceID); err != nil {
			t.Fatal(err)
		}
		if status, problem := call(token(), f.workspaceID); status != 403 || get(problem, "code") != "webhook_manager_required" {
			t.Fatalf("creator lost the role: %d %v", status, problem)
		}
	})
}

// receiver records the requests a local endpoint gets and answers each with the next status.
type receiver struct {
	*httptest.Server
	mu       sync.Mutex
	requests []*http.Request
	bodies   []string
	statuses []int
}

func newReceiver(t *testing.T, statuses ...int) *receiver {
	r := &receiver{statuses: statuses}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.requests = append(r.requests, request)
		r.bodies = append(r.bodies, string(body))
		status := 200
		if len(r.statuses) > 0 {
			status, r.statuses = r.statuses[0], r.statuses[1:]
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(r.Close)
	return r
}

// deliver runs the delivery's current job as attempt `attempt` of `maxAttempts`.
func (f *fixture) deliver(deliverer *webhooks.Deliverer, deliveryID string, attempt, maxAttempts uint32) error {
	return f.deliverAs(deliverer, deliveryID, f.scalar("SELECT job_id FROM webhook_deliveries WHERE id = $1", deliveryID),
		attempt, maxAttempts)
}

func (f *fixture) deliverAs(deliverer *webhooks.Deliverer, deliveryID, jobText string, attempt, maxAttempts uint32) error {
	jobID := id.MustParse(jobText)
	job := jobs.NewJob(webhooks.JobKind(), json.RawMessage(`{"delivery_id":"`+deliveryID+`"}`), 0)
	job.ID, job.MaxAttempts = jobID, maxAttempts
	return deliverer.Deliver(context.Background(), jobs.JobContext{Job: job, Claim: jobs.Claim{JobID: jobID, Attempt: attempt}})
}

func (f *fixture) deliveryRow(deliveryID string) string {
	return f.scalar("SELECT state || ' ' || CAST(attempt_count AS TEXT) || ' ' || COALESCE(CAST(last_status AS TEXT), '-') "+
		"|| ' ' || COALESCE(last_error, '-') FROM webhook_deliveries WHERE id = $1", deliveryID)
}

func TestDeliveriesAreSignedAndRetriedUntilTheLastAttempt(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d8b_wh_", func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		endpoint := newReceiver(t, 500, 204)
		webhook := f.createWebhook(map[string]any{"name": "Local", "url": endpoint.URL + "/hook",
			"event_types": allEvents, "project_ids": []string{f.projectID}})
		f.createTask(f.projectID, f.statusID, "Sent")
		deliveryID := f.scalar("SELECT id FROM webhook_deliveries")
		deliverer := webhooks.NewDeliverer(database, appKey, true)

		err := f.deliver(deliverer, deliveryID, 1, 8)
		if jobError, ok := err.(*jobs.JobError); !ok || jobError.Permanent || jobError.Message != "the endpoint answered HTTP 500" {
			t.Fatalf("500 is retried: %v", err)
		}
		if row := f.deliveryRow(deliveryID); row != "pending 1 500 http_status" {
			t.Fatalf("after 500: %s", row)
		}
		if err := f.deliver(deliverer, deliveryID, 2, 8); err != nil {
			t.Fatal(err)
		}
		if row := f.deliveryRow(deliveryID); row != "succeeded 2 204 -" {
			t.Fatalf("after 204: %s", row)
		}

		request, body := endpoint.requests[1], endpoint.bodies[1]
		stored := f.scalar("SELECT body FROM webhook_deliveries WHERE id = $1", deliveryID)
		eventID := f.scalar("SELECT event_id FROM webhook_deliveries WHERE id = $1", deliveryID)
		if body != stored || request.Header.Get("webhook-id") != eventID ||
			request.Header.Get("orbit-event-type") != "task.created" ||
			request.Header.Get("Content-Type") != "application/json" ||
			request.Header.Get("User-Agent") != "Orbit-Webhooks/1.0" || request.URL.Path != "/hook" {
			t.Fatalf("request: %v %s", request.Header, body)
		}
		key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(webhook["signing_secret"].(string), "whsec_"))
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(eventID + "." + request.Header.Get("webhook-timestamp") + "." + body))
		if want := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)); request.Header.Get("webhook-signature") != want {
			t.Fatalf("signature %s, want %s", request.Header.Get("webhook-signature"), want)
		}
		// A finished delivery is not sent again by an old job.
		if err := f.deliver(deliverer, deliveryID, 3, 8); err != nil || len(endpoint.requests) != 2 {
			t.Fatalf("again: %v, %d requests", err, len(endpoint.requests))
		}

		// A retry replaces the job: the replaced one sends nothing.
		f.createTask(f.projectID, f.statusID, "Retried")
		retried := f.scalar("SELECT id FROM webhook_deliveries WHERE state = 'pending'")
		oldJob := f.scalar("SELECT job_id FROM webhook_deliveries WHERE id = $1", retried)
		if _, err := database.Pool().Exec("UPDATE webhook_deliveries SET state = 'failed' WHERE id = $1", retried); err != nil {
			t.Fatal(err)
		}
		f.must(200, "POST", "/webhooks/"+webhook["id"].(string)+"/deliveries/"+retried+"/retry", nil)
		if err := f.deliverAs(deliverer, retried, oldJob, 1, 8); err != nil || len(endpoint.requests) != 2 ||
			f.deliveryRow(retried) != "pending 0 - -" {
			t.Fatalf("old job: %v, %d requests, %s", err, len(endpoint.requests), f.deliveryRow(retried))
		}
		if _, err := database.Pool().Exec("UPDATE webhook_deliveries SET state = 'succeeded' WHERE id = $1", retried); err != nil {
			t.Fatal(err)
		}

		f.createTask(f.projectID, f.statusID, "Last")
		last := f.scalar("SELECT id FROM webhook_deliveries WHERE state = 'pending'")
		endpoint.statuses = []int{503}
		err = f.deliver(deliverer, last, 8, 8)
		if jobError, ok := err.(*jobs.JobError); !ok || !jobError.Permanent {
			t.Fatalf("the last attempt fails: %v", err)
		}
		if row := f.deliveryRow(last); row != "failed 1 503 http_status" {
			t.Fatalf("after the last attempt: %s", row)
		}
	})
}

func TestDeliveriesStopWhenTheyMayNotBeSent(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d8b_wh_", func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		endpoint := newReceiver(t)
		webhook := f.createWebhook(map[string]any{"name": "Local", "url": endpoint.URL,
			"event_types": allEvents, "project_ids": []string{f.projectID}})
		task := f.createTask(f.projectID, f.statusID, "Blocked")

		// Outside development, a loopback address is never reached.
		first := f.scalar("SELECT id FROM webhook_deliveries")
		if err := f.deliver(webhooks.NewDeliverer(database, appKey, false), first, 1, 8); err == nil {
			t.Fatal("blocked address delivered")
		}
		if row := f.deliveryRow(first); row != "pending 1 - blocked_address" {
			t.Fatalf("blocked: %s", row)
		}
		// Without the app key it cannot sign: failed at once, no retry.
		err := f.deliver(webhooks.NewDeliverer(database, nil, true), first, 2, 8)
		if jobError, ok := err.(*jobs.JobError); !ok || !jobError.Permanent {
			t.Fatalf("no app key: %v", err)
		}
		if row := f.deliveryRow(first); row != "failed 2 - app_key_missing" {
			t.Fatalf("no app key: %s", row)
		}
		// A project that left the subscription cancels its pending deliveries at send time.
		otherProject, _ := f.createProject("OTHER")
		f.must(200, "PATCH", "/tasks/"+task["id"].(string), map[string]any{"expected_version": task["version"], "title": "Renamed"})
		pending := f.scalar("SELECT id FROM webhook_deliveries WHERE state = 'pending'")
		f.must(200, "PATCH", "/webhooks/"+webhook["id"].(string), map[string]any{"project_ids": []string{otherProject}})
		if err := f.deliver(webhooks.NewDeliverer(database, appKey, true), pending, 1, 8); err != nil {
			t.Fatal(err)
		}
		if row := f.deliveryRow(pending); row != "cancelled 0 - -" || len(endpoint.requests) != 0 {
			t.Fatalf("cancelled: %s, %d requests", row, len(endpoint.requests))
		}
	})
}

// The parent is shown only to a subscription that covers the parent's project.
func TestTheParentIsShownWhenItsProjectIsCovered(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		otherProject, otherStatus := f.createProject("OTHER")
		parent := f.createTask(otherProject, otherStatus, "Parent")
		for _, projects := range [][]string{{f.projectID}, {f.projectID, otherProject}} {
			f.createWebhook(map[string]any{"name": "Hook", "url": "https://hooks.example.com/orbit",
				"event_types": []string{"task.created"}, "project_ids": projects})
		}
		f.must(201, "POST", "/tasks", map[string]any{"project_id": f.projectID, "status_id": f.statusID,
			"title": "Child", "parent_task_id": parent["id"]})
		seen := map[any]int{}
		for _, d := range f.deliveries() {
			seen[get(d.body, "data", "task", "parent_task_id")]++
		}
		if len(seen) != 2 || seen[nil] != 1 || seen[parent["id"]] != 1 {
			t.Fatalf("parents: %v", seen)
		}
	})
}

func TestAgentSubscriptions(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		previous := hooks.CaptureAgentEvent
		hooks.CaptureAgentEvent = webhooks.CaptureAgentEvent
		t.Cleanup(func() { hooks.CaptureAgentEvent = previous })
		workspace := id.MustParse(f.workspaceID)
		agent := testdb.User(t, database, "agent@example.com")
		testdb.Member(t, database, workspace, agent, "member")
		receiver := newReceiver(t, 503, 204)
		body := map[string]any{"name": "Agent", "url": receiver.URL, "project_ids": []string{f.projectID}, "agent_id": agent, "event_types": []string{"agent.assigned", "agent.unassigned", "agent.comment", "agent.mentioned", "agent.dm", "agent.chat_mention"}}
		f.must(422, "POST", "/webhooks", body)
		if _, err := database.Pool().Exec("UPDATE users SET agent=1 WHERE id=$1", agent); err != nil {
			t.Fatal(err)
		}
		f.createWebhook(body)
		f.createTask(f.projectID, f.statusID, "unassigned")
		task := f.must(201, "POST", "/tasks", map[string]any{"title": "private content", "project_id": f.projectID, "status_id": f.statusID, "assignee_ids": []string{agent.String()}})
		taskID := id.MustParse(task["id"].(string))
		if len(f.deliveries()) != 1 {
			t.Fatalf("expected one assignment")
		}
		deliveryID := f.scalar("SELECT id FROM webhook_deliveries")
		deliverer := webhooks.NewDeliverer(database, appKey, true)
		if err := f.deliver(deliverer, deliveryID, 1, 8); err == nil {
			t.Fatal("expected retry")
		}
		if err := f.deliver(deliverer, deliveryID, 2, 8); err != nil {
			t.Fatal(err)
		}
		if len(receiver.bodies) != 2 || receiver.bodies[0] != receiver.bodies[1] || strings.Contains(receiver.bodies[0], "private content") {
			t.Fatal("unsafe or unstable retry payload")
		}
		store := tasks.NewStore(database)
		for _, author := range []id.ID{agent, f.ownerID} {
			if _, err := store.CreateComment(context.Background(), workspace, taskID, author, nil, tasks.MarkdownContent("comment", nil), "test", timestamp.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.CreateComment(context.Background(), workspace, taskID, f.ownerID, nil, tasks.MarkdownContent("hello", []id.ID{agent}), "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		task = f.must(200, "PATCH", "/tasks/"+taskID.String(), map[string]any{"expected_version": task["version"], "assignee_ids": []string{}})
		f.must(200, "PATCH", "/tasks/"+taskID.String(), map[string]any{"expected_version": task["version"], "assignee_ids": []string{agent.String()}})
		chatStore := chat.NewStore(database)
		ctx := context.Background()
		general := id.MustParse(f.scalar("SELECT id FROM chat_conversations WHERE workspace_id=$1 AND is_default=1", workspace))
		if _, err := chatStore.SendMessage(ctx, workspace, f.ownerID, chat.SendInput{ConversationID: general, Body: "<@" + agent.String() + "> hello", Nonce: "mention"}); err != nil {
			t.Fatal(err)
		}
		dm, err := chatStore.OpenDm(ctx, workspace, f.ownerID, []id.ID{agent})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = chatStore.SendMessage(ctx, workspace, f.ownerID, chat.SendInput{ConversationID: dm.Value.ID, Body: "private message", Nonce: "dm"}); err != nil {
			t.Fatal(err)
		}
		dmDelivery := f.scalar("SELECT id FROM webhook_deliveries WHERE event_type='agent.dm'")
		if err = f.deliver(deliverer, dmDelivery, 1, 8); err != nil {
			t.Fatal(err)
		}
		if len(receiver.bodies) != 3 || strings.Contains(receiver.bodies[2], "private message") {
			t.Fatal("unexpected DM delivery")
		}
		// An import assigns and unassigns without an agent signal.
		importer := store.WithImport()
		imported, err := importer.ImportTask(ctx, id.New(), workspace, f.ownerID, tasks.CreateTask{ProjectID: id.MustParse(f.projectID), StatusID: id.MustParse(f.statusID), Title: "imported", Priority: "none", AssigneeIDs: []id.ID{agent}}, tasks.ImportedTask{}, "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err = importer.UpdateTask(ctx, workspace, f.ownerID, tasks.TaskUpdate{ID: imported.ID, ExpectedVersion: imported.Version, Changes: tasks.TaskChanges{AssigneeIDs: &[]id.ID{}}}, "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, d := range f.deliveries() {
			got = append(got, d.eventType)
		}
		if strings.Join(got, ",") != "agent.assigned,agent.comment,agent.mentioned,agent.unassigned,agent.assigned,agent.chat_mention,agent.dm" {
			t.Fatalf("events: %v", got)
		}
	})
}

func TestForwardSignalsAgentInDm(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		previous := hooks.CaptureAgentEvent
		hooks.CaptureAgentEvent = webhooks.CaptureAgentEvent
		t.Cleanup(func() { hooks.CaptureAgentEvent = previous })
		workspace := id.MustParse(f.workspaceID)
		agent := testdb.User(t, database, "agent@example.com")
		testdb.Member(t, database, workspace, agent, "member")
		if _, err := database.Pool().Exec("UPDATE users SET agent=1 WHERE id=$1", agent); err != nil {
			t.Fatal(err)
		}
		f.createWebhook(map[string]any{"name": "Agent", "url": newReceiver(t, 204).URL, "project_ids": []string{f.projectID}, "agent_id": agent, "event_types": []string{"agent.dm", "agent.chat_mention"}})
		chatStore := chat.NewStore(database)
		ctx := context.Background()
		general := id.MustParse(f.scalar("SELECT id FROM chat_conversations WHERE workspace_id=$1 AND is_default=1", workspace))
		source, err := chatStore.SendMessage(ctx, workspace, f.ownerID, chat.SendInput{ConversationID: general, Body: "hello", Nonce: "source"})
		if err != nil {
			t.Fatal(err)
		}
		dm, err := chatStore.OpenDm(ctx, workspace, f.ownerID, []id.ID{agent})
		if err != nil {
			t.Fatal(err)
		}
		// A failed forward and a forward into a channel queue nothing.
		if _, err = chatStore.ForwardMessage(ctx, workspace, f.ownerID, chat.ForwardInput{MessageID: id.New(), ConversationID: dm.Value.ID, Nonce: "missing"}); !errors.Is(err, chat.ErrNotFound) {
			t.Fatalf("missing forward: %v", err)
		}
		if _, err = chatStore.ForwardMessage(ctx, workspace, f.ownerID, chat.ForwardInput{MessageID: source.Value.ID, ConversationID: general, Nonce: "channel"}); err != nil {
			t.Fatal(err)
		}
		if n := len(f.deliveries()); n != 0 {
			t.Fatalf("deliveries before the DM forward: %d", n)
		}
		forwarded, err := chatStore.ForwardMessage(ctx, workspace, f.ownerID, chat.ForwardInput{MessageID: source.Value.ID, ConversationID: dm.Value.ID, Nonce: "dm"})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.scalar("SELECT event_type || ' ' || resource_id FROM webhook_deliveries"); got != "agent.dm "+forwarded.Value.ID.String() {
			t.Fatalf("delivery: %s", got)
		}
	})
}

// An agent subscription whose agent lost access can be paused, not changed or turned on; pausing cancels its
// pending deliveries.
func TestPauseIneligibleAgentSubscription(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		previous := hooks.CaptureAgentEvent
		hooks.CaptureAgentEvent = webhooks.CaptureAgentEvent
		t.Cleanup(func() { hooks.CaptureAgentEvent = previous })
		agent := testdb.User(t, database, "agent@example.com")
		testdb.Member(t, database, id.MustParse(f.workspaceID), agent, "member")
		if _, err := database.Pool().Exec("UPDATE users SET agent=1 WHERE id=$1", agent); err != nil {
			t.Fatal(err)
		}
		webhook := f.createWebhook(map[string]any{"name": "Agent", "url": newReceiver(t).URL, "project_ids": []string{f.projectID}, "agent_id": agent, "event_types": []string{"agent.assigned"}})
		f.must(201, "POST", "/tasks", map[string]any{"title": "work", "project_id": f.projectID, "status_id": f.statusID, "assignee_ids": []string{agent.String()}})
		if _, err := database.Pool().Exec("UPDATE users SET agent=0 WHERE id=$1", agent); err != nil {
			t.Fatal(err)
		}
		path := "/webhooks/" + webhook["id"].(string)
		f.must(422, "PATCH", path, map[string]any{"name": "Renamed"})
		f.must(200, "PATCH", path, map[string]any{"enabled": false})
		f.must(422, "PATCH", path, map[string]any{"enabled": true})
		if got := f.deliveries(); len(got) != 1 || got[0].state != "cancelled" {
			t.Fatalf("deliveries: %+v", got)
		}
	})
}

// A suspended agent gets no new signals, and its queued ones are cancelled.
func TestSuspendedAgentsGetNoSignals(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database, true)
		previous := hooks.CaptureAgentEvent
		hooks.CaptureAgentEvent = webhooks.CaptureAgentEvent
		t.Cleanup(func() { hooks.CaptureAgentEvent = previous })
		ctx := context.Background()
		workspace := id.MustParse(f.workspaceID)
		agent := testdb.User(t, database, "agent@example.com")
		testdb.Member(t, database, workspace, agent, "member")
		if _, err := database.Pool().Exec("UPDATE users SET agent=1 WHERE id=$1", agent); err != nil {
			t.Fatal(err)
		}
		receiver := newReceiver(t)
		f.createWebhook(map[string]any{"name": "Agent", "url": receiver.URL, "project_ids": []string{f.projectID}, "agent_id": agent, "event_types": []string{"agent.assigned", "agent.comment", "agent.dm"}})
		task := f.must(201, "POST", "/tasks", map[string]any{"title": "task", "project_id": f.projectID, "status_id": f.statusID, "assignee_ids": []string{agent.String()}})
		chatStore := chat.NewStore(database)
		dm, err := chatStore.OpenDm(ctx, workspace, f.ownerID, []id.ID{agent})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = chatStore.SendMessage(ctx, workspace, f.ownerID, chat.SendInput{ConversationID: dm.Value.ID, Body: "queued", Nonce: "queued"}); err != nil {
			t.Fatal(err)
		}
		queued := f.scalar("SELECT id FROM webhook_deliveries WHERE event_type='agent.dm'")
		if _, err = database.Pool().Exec("UPDATE users SET suspended_at=$1 WHERE id=$2", timestamp.Now(), agent); err != nil {
			t.Fatal(err)
		}
		if err = f.deliver(webhooks.NewDeliverer(database, appKey, true), queued, 1, 8); err != nil {
			t.Fatal(err)
		}
		if row := f.deliveryRow(queued); row != "cancelled 0 - -" || len(receiver.requests) != 0 {
			t.Fatalf("suspended agent delivery: %s, %d requests", row, len(receiver.requests))
		}
		if _, err = chatStore.SendMessage(ctx, workspace, f.ownerID, chat.SendInput{ConversationID: dm.Value.ID, Body: "after", Nonce: "after"}); err != nil {
			t.Fatal(err)
		}
		taskID := id.MustParse(task["id"].(string))
		if _, err = tasks.NewStore(database).CreateComment(ctx, workspace, taskID, f.ownerID, nil, tasks.MarkdownContent("hello", nil), "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if n := len(f.deliveries()); n != 2 {
			t.Fatalf("suspended agent got new deliveries: %d", n)
		}
	})
}
