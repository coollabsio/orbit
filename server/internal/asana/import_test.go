package asana

// The Asana import API and jobs against a stateful fake Asana server, on SQLite and Postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/asana/asanafake"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// noon is noon UTC of a date, as the import stores Asana dates.
func noon(daysSinceEpoch int64) int64 { return daysSinceEpoch*86_400_000 + 43_200_000 }

type object = map[string]any

type harness struct {
	t           *testing.T
	database    *db.Database
	service     *Service
	fake        *asanafake.Fake
	router      *httpx.Router
	workspaceID string
	ownerID     id.ID
	memberID    id.ID
	token       string
}

func newHarness(t *testing.T, database *db.Database) *harness {
	t.Helper()
	fake := asanafake.New("")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.Base = server.URL
	port, _ := strconv.Atoi(server.URL[strings.LastIndex(server.URL, ":")+1:])
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	client := DefaultClientConfig()
	client.Endpoint = server.URL + "/api/1.0"
	client.RequestsPerSecond = 1000
	client.MaxAttempts = 2
	client.InitialBackoff = 5 * time.Millisecond
	client.MaxBackoff = 20 * time.Millisecond
	client.LoopbackFilePort = uint16(port)
	key := [32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}
	service := NewService(database, attachments.NewStore(database, uploads), jobs.NewJobStore(database),
		Settings{Client: client, AppKey: &key, MaxFileBytes: 1024 * 1024})
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), service)
	owner := testdb.User(t, database, "owner@example.com")
	workspaceID := testdb.Workspace(t, database, owner, "Orbit")
	member := testdb.User(t, database, "member@example.com")
	testdb.Member(t, database, workspaceID, member, "member")
	return &harness{t: t, database: database, service: service, fake: fake, router: router,
		workspaceID: workspaceID.String(), ownerID: owner, memberID: member, token: testdb.Session(t, database, owner)}
}

func (h *harness) importsURI() string {
	return "/api/v1/workspaces/" + h.workspaceID + "/imports/asana"
}

func (h *harness) call(method, uri string, body any) (int, map[string]any) {
	h.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, _ := json.Marshal(body)
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, uri, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+h.token)
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	var decoded map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder.Code, decoded
}

// started creates an import, runs its scan job and starts it with these projects.
func (h *harness) started(projectGIDs ...string) string {
	h.t.Helper()
	status, created := h.call("POST", h.importsURI(), object{"token": asanafake.Token})
	if status != http.StatusCreated || created["status"] != "scanning" || created["asana_user_name"] != "Ada Asana" {
		h.t.Fatalf("create %d %v", status, created)
	}
	importID := created["id"].(string)
	if err := h.service.RunScan(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	if status, ready := h.call("GET", h.importsURI()+"/"+importID+"?include=tree", nil); status != http.StatusOK ||
		ready["status"] != "ready" {
		h.t.Fatalf("ready %d %v", status, ready)
	}
	status, started := h.call("POST", h.importsURI()+"/"+importID+"/start", object{"project_gids": projectGIDs})
	if status != http.StatusOK || started["status"] != "queued" {
		h.t.Fatalf("start %d %v", status, started)
	}
	return importID
}

func (h *harness) run(ctx context.Context, importID string) {
	h.service.RunImport(ctx, id.MustParse(importID), taskimport.JobRun{})
}

func (h *harness) view(importID string) map[string]any {
	_, view := h.call("GET", h.importsURI()+"/"+importID, nil)
	return view
}

func (h *harness) scalar(query string, args ...any) int64 {
	h.t.Helper()
	var value int64
	if err := h.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

func (h *harness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) strings(query string, args ...any) []string {
	h.t.Helper()
	rows, err := h.database.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, value)
	}
	return out
}

func (h *harness) orbitID(importID, kind, gid string) string {
	h.t.Helper()
	var value string
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT orbit_id FROM asana_import_items "+
		"WHERE import_id = $1 AND kind = $2 AND asana_gid = $3", importID, kind, gid).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

// task is the imported task as a JSON object of the fields the import sets.
func (h *harness) task(taskID string) map[string]any {
	h.t.Helper()
	var (
		title, status, category, priority, projectKey, description string
		parent, sourceURL                                          *string
		dueStartAt, dueAt, completedAt                             *int64
	)
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT tasks.title, task_statuses.name, "+
		"task_statuses.category, tasks.priority, tasks.parent_task_id, projects.project_key, tasks.source_url, "+
		"tasks.due_start_at, tasks.due_at, tasks.completed_at, tasks.description FROM tasks "+
		"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
		"JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1", taskID).Scan(&title, &status,
		&category, &priority, &parent, &projectKey, &sourceURL, &dueStartAt, &dueAt, &completedAt,
		&description); err != nil {
		h.t.Fatal(err)
	}
	return object{"title": title, "status": status, "category": category, "priority": priority, "parent": parent,
		"project_key": projectKey, "source_url": sourceURL, "due_start_at": dueStartAt, "due_at": dueAt,
		"completed_at": completedAt, "description": description,
		"assignees": h.strings("SELECT user_id FROM task_assignees WHERE task_id = $1", taskID),
		"labels": h.strings("SELECT labels.name FROM task_labels JOIN labels ON labels.id = task_labels.label_id "+
			"WHERE task_labels.task_id = $1 ORDER BY labels.name", taskID)}
}

// timeEntries is the task's time entries in worked_on order.
func (h *harness) timeEntries(taskID string) []object {
	h.t.Helper()
	rows, err := h.database.Pool().QueryContext(context.Background(), "SELECT user_id, minutes, worked_on, note, "+
		"billable, created_by, created_at FROM task_time_entries WHERE task_id = $1 ORDER BY worked_on, id", taskID)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	out := []object{}
	for rows.Next() {
		var (
			user, workedOn, note, createdBy string
			minutes, billable, createdAt    int64
		)
		if err := rows.Scan(&user, &minutes, &workedOn, &note, &billable, &createdBy, &createdAt); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, object{"user": user, "minutes": minutes, "worked_on": workedOn, "note": note,
			"billable": billable, "created_by": createdBy, "created_at": createdAt})
	}
	return out
}

// timeTracking is the names of the time tracking fields the project shows.
func (h *harness) timeTracking(projectID string) []string {
	return h.strings("SELECT task_fields.name FROM project_task_fields JOIN task_fields ON task_fields.id = "+
		"project_task_fields.field_id WHERE project_task_fields.project_id = $1 AND task_fields.kind = 'time_tracking'",
		projectID)
}

func (h *harness) comments(taskID string) []string {
	return h.strings("SELECT body FROM task_comments WHERE task_id = $1 ORDER BY created_at, id", taskID)
}

func (h *harness) tokenWiped(importID string) bool {
	var token []byte
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT token_ciphertext FROM asana_imports "+
		"WHERE id = $1", importID).Scan(&token); err != nil {
		h.t.Fatal(err)
	}
	return token == nil
}

// same compares got with want as JSON values.
func same(t *testing.T, label string, got, want any) {
	t.Helper()
	normalize := func(value any) any {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var out any
		json.Unmarshal(encoded, &out)
		return out
	}
	if g, w := normalize(got), normalize(want); !reflect.DeepEqual(g, w) {
		gotJSON, _ := json.Marshal(g)
		wantJSON, _ := json.Marshal(w)
		t.Fatalf("%s:\n got  %s\n want %s", label, gotJSON, wantJSON)
	}
}

func TestImportsProjectsWithFullTaskData(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d9b_asana_", func(t *testing.T, database *db.Database) {
		h := newHarness(t, database)
		importID := h.started("200", "201")
		h.run(context.Background(), importID)

		view := h.view(importID)
		if view["status"] != "completed" {
			t.Fatalf("import %v", view)
		}
		same(t, "progress", view["progress"], object{"total": 4, "done": 4, "failed": 0})
		report := view["report"].(map[string]any)
		same(t, "failures", report["failures"], []any{})
		delete(report, "failures")
		same(t, "report", report, object{"comments_imported": 2, "files_imported": 1, "missing_files": 0,
			"links_added": 1, "dependencies_linked": 1, "unmatched_assignees": 1, "skipped_subtasks": 0,
			"time_entries_imported": 2, "skipped_time_entries": 3})
		if hits := h.fake.Hits("/tasks/410/time_tracking_entries"); hits != 1 {
			t.Fatalf("time tracking requests of 410: %d", hits)
		}
		if !h.tokenWiped(importID) {
			t.Fatal("token kept on completion")
		}

		// Projects, in selection order, with keys from their names and statuses from sections.
		website, ops := h.orbitID(importID, "project", "200"), h.orbitID(importID, "project", "201")
		same(t, "project_ids", view["project_ids"], []string{website, ops})
		same(t, "projects", h.strings("SELECT name || ':' || project_key FROM projects WHERE id IN ($1, $2) "+
			"ORDER BY created_at, id", website, ops), []string{"Website Launch:WL", "Ops:OPS"})
		// In Progress and done reuse the defaults; To do is new.
		same(t, "statuses", h.strings("SELECT name || ':' || category FROM task_statuses WHERE project_id = $1 "+
			"ORDER BY position, id", website), []string{"Backlog:unstarted", "Todo:unstarted", "In Progress:started",
			"Done:completed", "Cancelled:cancelled", "Duplicate:duplicate", "To do:unstarted"})

		// Each Asana task once, the one in two projects under the first.
		if n := h.scalar("SELECT COUNT(*) FROM tasks WHERE project_id IN (SELECT orbit_id FROM asana_import_items "+
			"WHERE import_id = $1)", importID); n != 4 {
			t.Fatalf("%d tasks", n)
		}
		design, ship := h.orbitID(importID, "task", "400"), h.orbitID(importID, "task", "401")
		colors, opsTask := h.orbitID(importID, "task", "402"), h.orbitID(importID, "task", "410")
		same(t, "design", h.task(design), object{
			"title": "Design homepage", "status": "To do", "category": "unstarted", "priority": "high", "parent": nil,
			"project_key": "WL", "source_url": "https://app.asana.com/0/200/400", "due_start_at": noon(1),
			"due_at": noon(10), "completed_at": nil,
			"description": "Make it **pop**\n\nAlso in Asana projects: Ops\n\n**Fields**\n\n- Effort: 3\n\n" +
				"**Attachments**\n\n- [Spec](https://drive.google.com/file/d/1)\n",
			"assignees": []string{h.memberID.String()}, "labels": []string{"design"}})
		same(t, "ship", h.task(ship), object{
			"title": "Ship it", "status": "Done", "category": "completed", "priority": "none", "parent": nil,
			"project_key": "WL", "source_url": "https://app.asana.com/0/200/401", "due_start_at": nil,
			"due_at": 10_000, "completed_at": 100_000, "description": "Plain notes\n\nAsana assignee: Ghost",
			"assignees": []string{}, "labels": []string{"design"}})
		// A completed subtask keeps its parent open.
		colorsTask := h.task(colors)
		same(t, "colors", []any{colorsTask["parent"], colorsTask["status"], colorsTask["project_key"]},
			[]any{design, "Done", "WL"})
		opsView := h.task(opsTask)
		same(t, "ops task", []any{opsView["status"], opsView["project_key"]}, []any{"Backlog", "OPS"})

		same(t, "design comments", h.comments(design), []string{"**Grace** · 2024-05-01 09:30 UTC\n\nLooks *great*\n"})
		same(t, "ship comments", h.comments(ship),
			[]string{"**Ada Asana** · 2024-05-02 10:00 UTC\n\nShipped!\n\nThanks\n"})
		if n := h.scalar("SELECT COUNT(DISTINCT author_id) FROM task_comments WHERE task_id IN (SELECT orbit_id "+
			"FROM asana_import_items WHERE import_id = $1)", importID); n != 1 {
			t.Fatalf("comments written by %d authors", n)
		}

		owner := h.ownerID.String()
		same(t, "time entries", h.timeEntries(design), []object{
			{"user": owner, "minutes": 90, "worked_on": "2024-05-01", "note": "**Grace**\n\nWireframes",
				"billable": 1, "created_by": owner, "created_at": int64(1_714_586_400_000)},
			{"user": h.memberID.String(), "minutes": 30, "worked_on": "2024-05-02", "note": "", "billable": 0,
				"created_by": owner, "created_at": int64(1_714_636_800_000)},
		})
		same(t, "ops time entries", h.timeEntries(opsTask), []object{})
		// The project that got time entries shows the time tracking field.
		same(t, "time tracking", []any{h.timeTracking(website), h.timeTracking(ops)},
			[]any{[]string{"Time tracking"}, []string{}})

		same(t, "relations", h.strings("SELECT task_id || ' ' || related_task_id || ' ' || type FROM task_relations"),
			[]string{design + " " + ship + " blocks"})
		same(t, "files", h.strings("SELECT display_name || ':' || CAST(byte_size AS TEXT) FROM attachment_references "+
			"WHERE task_id = $1", design), []string{fmt.Sprintf("mock.png:%d", len(asanafake.PNG))})
		if n := h.scalar("SELECT COUNT(*) FROM notifications WHERE workspace_id = $1", h.workspaceID); n != 0 {
			t.Fatalf("imports notify nobody: %d notifications", n)
		}
		if n := h.scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'task.created' AND request_id LIKE $1",
			"asana-import-"+importID); n != 4 {
			t.Fatalf("%d task.created audit events", n)
		}
	})
}

func TestResumesAfterARestartWithoutDuplicates(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d9b_asana_", func(t *testing.T, database *db.Database) {
		h := newHarness(t, database)
		importID := h.started("200", "201")
		// Shutdown while the second task is being filled.
		ctx, cancel := context.WithCancel(context.Background())
		h.fake.InterruptOn(cancel)
		h.run(ctx, importID)
		view := h.view(importID)
		if view["status"] != "importing" || view["progress"].(map[string]any)["done"].(float64) >= 4 {
			t.Fatalf("after the shutdown %v", view)
		}

		// A crash right after an Orbit row was made, before its item said so.
		h.exec("UPDATE asana_import_items SET state = 'pending' WHERE import_id = $1 AND asana_gid IN ('200', '410')",
			importID)
		h.exec("UPDATE asana_import_items SET state = 'created' WHERE import_id = $1 AND asana_gid = '400'", importID)
		// The importer logs their own time on the task meanwhile, and the Asana entries are gone (the crash came
		// before they were written). A retry must not take the importer's own entry for an imported one.
		design := h.orbitID(importID, "task", "400")
		h.exec("DELETE FROM task_time_entries WHERE task_id = $1", design)
		h.exec("INSERT INTO task_time_entries (id, workspace_id, task_id, user_id, minutes, worked_on, note, "+
			"billable, created_by, version, created_at, updated_at) SELECT $1, workspace_id, id, $2, 15, "+
			"'2024-06-01', 'Review', 0, $3, 0, 0, 0 FROM tasks WHERE id = $4", id.New(), h.ownerID, h.ownerID, design)
		// A member renamed the time tracking field meanwhile: the retry keeps using it.
		h.exec("UPDATE task_fields SET name = 'Hours' WHERE kind = 'time_tracking'")
		h.run(context.Background(), importID)

		view = h.view(importID)
		if view["status"] != "completed" {
			t.Fatalf("import %v", view)
		}
		count := func(query string) int64 { return h.scalar(query, importID) }
		if n := count("SELECT COUNT(*) FROM projects WHERE id IN (SELECT orbit_id FROM asana_import_items " +
			"WHERE import_id = $1)"); n != 2 {
			t.Fatalf("%d projects", n)
		}
		if n := count("SELECT COUNT(*) FROM tasks WHERE project_id IN (SELECT orbit_id FROM asana_import_items " +
			"WHERE import_id = $1)"); n != 4 {
			t.Fatalf("%d tasks", n)
		}
		if n := count("SELECT COUNT(*) FROM task_statuses WHERE project_id IN (SELECT orbit_id FROM " +
			"asana_import_items WHERE import_id = $1 AND kind = 'project')"); n != 7+6 {
			t.Fatalf("%d statuses", n)
		}
		if n := len(h.comments(design)); n != 1 {
			t.Fatalf("%d comments", n)
		}
		var minutes []int64
		for _, entry := range h.timeEntries(design) {
			minutes = append(minutes, entry["minutes"].(int64))
		}
		// Both Asana entries are imported once, next to the importer's own entry.
		same(t, "minutes", minutes, []int64{90, 30, 15})
		// A retry reuses the time tracking field.
		same(t, "time tracking", h.timeTracking(h.orbitID(importID, "project", "200")), []string{"Hours"})
		if n := h.scalar("SELECT COUNT(*) FROM attachment_references WHERE task_id = $1", design); n != 1 {
			t.Fatalf("%d files", n)
		}
		if n := h.scalar("SELECT COUNT(*) FROM labels WHERE project_id = $1",
			h.orbitID(importID, "project", "200")); n != 1 {
			t.Fatalf("%d labels", n)
		}
		// The reset project was listed again.
		if hits := h.fake.Hits("/projects/200/tasks"); hits != 2 {
			t.Fatalf("%d task lists of project 200", hits)
		}
	})
}

func TestALaterImportAddsTheFilesOfATaskAnEarlierImportDidNotFill(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d9b_asana_", func(t *testing.T, database *db.Database) {
		h := newHarness(t, database)
		first := h.started("200")
		h.run(context.Background(), first)
		design := h.orbitID(first, "task", "400")
		// The earlier import made the task but has not filled it (it stopped, or a file was refused and the
		// migration of issue #197 reset it): the file is not there.
		h.exec("DELETE FROM attachment_references WHERE task_id = $1", design)
		h.exec("UPDATE asana_import_items SET state = 'created' WHERE import_id = $1 AND asana_gid = '400'", first)

		second := h.started("200")
		h.run(context.Background(), second)
		view := h.view(second)
		if view["status"] != "completed" {
			t.Fatalf("import %v", view)
		}
		if got := h.orbitID(second, "task", "400"); got != design {
			t.Fatalf("task %s, want the earlier %s", got, design)
		}
		report := view["report"].(map[string]any)
		same(t, "files", []any{report["files_imported"], report["missing_files"]}, []any{1, 0})
		same(t, "attached", h.strings("SELECT display_name FROM attachment_references WHERE task_id = $1", design),
			[]string{"mock.png"})
		if n := len(h.comments(design)); n != 1 {
			t.Fatalf("%d comments", n)
		}
	})
}

func TestARevokedTokenFailsTheImportAndKeepsWhatWasImported(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d9b_asana_", func(t *testing.T, database *db.Database) {
		h := newHarness(t, database)
		importID := h.started("200")
		h.fake.Revoked.Store(true)
		h.run(context.Background(), importID)
		view := h.view(importID)
		if view["status"] != "failed" || view["error"] != "The Asana token was revoked or is no longer valid." {
			t.Fatalf("import %v", view)
		}
		if n := len(view["project_ids"].([]any)); n != 1 {
			t.Fatalf("the project stays: %d", n)
		}
		if !h.tokenWiped(importID) {
			t.Fatal("token kept")
		}
	})
}

func TestRejectsInvalidTokensAndSelections(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d9b_asana_", func(t *testing.T, database *db.Database) {
		h := newHarness(t, database)
		status, problem := h.call("POST", h.importsURI(), object{"token": "2/wrong"})
		if status != http.StatusUnprocessableEntity || problem["code"] != "asana_token_invalid" {
			t.Fatalf("wrong token %d %v", status, problem)
		}
		status, created := h.call("POST", h.importsURI(), object{"token": asanafake.Token})
		if status != http.StatusCreated {
			t.Fatalf("create %d %v", status, created)
		}
		importID := created["id"].(string)
		status, problem = h.call("POST", h.importsURI()+"/"+importID+"/start", object{"project_gids": []string{"200"}})
		if status != http.StatusConflict || problem["code"] != "asana_import_state_conflict" {
			t.Fatalf("start while scanning %d %v", status, problem)
		}
		if err := h.service.RunScan(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
			t.Fatal(err)
		}
		_, withTree := h.call("GET", h.importsURI()+"/"+importID+"?include=tree", nil)
		same(t, "tree", withTree["tree"], jsonValue(t, `{"workspaces": [{"gid": "100", "name": "Acme", "projects": [
			{"gid": "202", "name": "Old", "archived": true, "team_gid": null, "team_name": null},
			{"gid": "201", "name": "Ops", "archived": false, "team_gid": "900", "team_name": "Eng"},
			{"gid": "200", "name": "Website Launch", "archived": false, "team_gid": "900", "team_name": "Eng"}
		]}], "truncated": false}`))
		if _, polled := h.call("GET", h.importsURI()+"/"+importID, nil); polled["tree"] != nil {
			t.Fatal("tree without include=tree")
		}
		if status, _ := h.call("GET", h.importsURI()+"/"+importID+"?include=other", nil); status != http.StatusBadRequest {
			t.Fatalf("include=other: %d", status)
		}
		for _, body := range []object{{"project_gids": []string{}}, {"project_gids": []string{"999"}}} {
			status, problem := h.call("POST", h.importsURI()+"/"+importID+"/start", body)
			if status != http.StatusUnprocessableEntity || problem["code"] != "validation_failed" {
				t.Fatalf("start %v: %d %v", body, status, problem)
			}
		}
		status, cancelled := h.call("POST", h.importsURI()+"/"+importID+"/cancel", nil)
		if status != http.StatusOK || cancelled["status"] != "cancelled" {
			t.Fatalf("cancel %d %v", status, cancelled)
		}
		if status, _ := h.call("GET", h.importsURI()+"/"+id.New().String(), nil); status != http.StatusNotFound {
			t.Fatalf("unknown import: %d", status)
		}
	})
}
