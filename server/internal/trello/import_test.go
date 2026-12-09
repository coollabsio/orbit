package trello

// The import API and jobs against a stateful fake Trello REST server, on SQLite and
// Postgres.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/trello/trellofake"
)

type harness struct {
	t                    *testing.T
	database             *db.Database
	service              *Service
	fake                 *trellofake.Fake
	router               *httpx.Router
	workspaceID          id.ID
	owner, memberSession string
	memberID             id.ID
}

func newHarness(t *testing.T, database *db.Database) *harness {
	fake := trellofake.New("")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.Base = server.URL
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	config := DefaultClientConfig()
	config.BaseURL = server.URL + "/1"
	config.RequestsPerSecond = 1000
	config.MaxAttempts = 2
	config.InitialBackoff = 5 * time.Millisecond
	config.MaxBackoff = 20 * time.Millisecond
	config.LoopbackFilePort = portOf(t, server.URL)
	appKey := [32]byte{}
	for i := range appKey {
		appKey[i] = 7
	}
	service := NewService(database, attachments.NewStore(database, uploads), jobs.NewJobStore(database),
		Settings{Client: config, AppKey: &appKey, MaxFileBytes: 1024 * 1024})
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), service)

	h := &harness{t: t, database: database, service: service, fake: fake, router: router}
	ownerID := person(t, database, "owner@example.com", "Owner")
	h.workspaceID = testdb.Workspace(t, database, ownerID, "Orbit")
	h.owner = testdb.Session(t, database, ownerID)
	h.memberID = person(t, database, "member@example.com", "Member")
	testdb.Member(t, database, h.workspaceID, h.memberID, "member")
	h.memberSession = testdb.Session(t, database, h.memberID)
	// Two members share a name, so a Trello member of that name matches neither.
	for _, email := range []string{"sam1@example.com", "sam2@example.com"} {
		testdb.Member(t, database, h.workspaceID, person(t, database, email, "Sam Twin"), "member")
	}
	return h
}

// person inserts a user with a display name (the import matches card members by it).
func person(t *testing.T, database *db.Database, email, name string) id.ID {
	t.Helper()
	userID := id.New()
	if _, err := database.Pool().ExecContext(context.Background(), "INSERT INTO users (id, email, normalized_email, "+
		"display_name, password_hash, created_at, updated_at) VALUES ($1, $2, $3, $4, '!', $5, $6)",
		userID, email, email, name, timestamp.Now(), timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	return userID
}

type object = map[string]any

func (h *harness) importsURI() string {
	return "/api/v1/workspaces/" + h.workspaceID.String() + "/imports/trello"
}

func (h *harness) call(method, uri string, body any) (int, map[string]any) {
	return h.callAs(h.owner, method, uri, body)
}

func (h *harness) callAs(sessionToken, method, uri string, body any) (int, map[string]any) {
	h.t.Helper()
	var request *http.Request
	if body != nil {
		encoded, _ := json.Marshal(body)
		request = httptest.NewRequest(method, uri, strings.NewReader(string(encoded)))
		request.Header.Set("Content-Type", "application/json")
	} else {
		request = httptest.NewRequest(method, uri, nil)
	}
	request.Header.Set("Authorization", "Bearer "+sessionToken)
	response := httptest.NewRecorder()
	h.router.ServeHTTP(response, request)
	var decoded map[string]any
	json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded
}

// scanned creates an import and runs its scan job.
func (h *harness) scanned() string {
	h.t.Helper()
	status, view := h.call("POST", h.importsURI(), object{"key": trellofake.Key, "token": trellofake.Token})
	if status != http.StatusCreated || view["status"] != "scanning" || view["trello_user_name"] != "Ada Trello" {
		h.t.Fatalf("create: %d %v", status, view)
	}
	importID := view["id"].(string)
	if err := h.service.RunScan(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	return importID
}

// started creates an import, runs its scan job and starts it with these boards.
func (h *harness) started(boardIDs ...string) string {
	h.t.Helper()
	importID := h.scanned()
	status, view := h.call("POST", h.importsURI()+"/"+importID+"/start", object{"board_ids": boardIDs})
	if status != http.StatusOK || view["status"] != "queued" {
		h.t.Fatalf("start: %d %v", status, view)
	}
	return importID
}

func (h *harness) view(importID string) map[string]any {
	_, view := h.call("GET", h.importsURI()+"/"+importID, nil)
	return view
}

// credentialsWiped is (key_ciphertext IS NULL, token_ciphertext IS NULL).
func (h *harness) credentialsWiped(importID string) [2]bool {
	var keyCiphertext, tokenCiphertext []byte
	h.scan("SELECT key_ciphertext, token_ciphertext FROM trello_imports WHERE id = $1",
		[]any{importID}, &keyCiphertext, &tokenCiphertext)
	return [2]bool{keyCiphertext == nil, tokenCiphertext == nil}
}

func (h *harness) orbitID(importID, kind, trelloID string) string {
	var orbitID string
	h.scan("SELECT orbit_id FROM trello_import_items WHERE import_id = $1 AND kind = $2 AND trello_id = $3",
		[]any{importID, kind, trelloID}, &orbitID)
	return orbitID
}

func (h *harness) scan(query string, args []any, dest ...any) {
	h.t.Helper()
	if err := h.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(dest...); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
}

// strings is the rows of a query, each row's columns joined by "|".
func (h *harness) rows(query string, args ...any) []string {
	h.t.Helper()
	rows, err := h.database.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	out := []string{}
	for rows.Next() {
		values := make([]any, len(columns))
		for i := range values {
			values[i] = new(any)
		}
		if err := rows.Scan(values...); err != nil {
			h.t.Fatal(err)
		}
		parts := make([]string, len(values))
		for i, v := range values {
			switch value := (*v.(*any)).(type) {
			case []byte:
				parts[i] = string(value)
			case nil:
				parts[i] = "NULL"
			default:
				parts[i] = fmt.Sprint(value)
			}
		}
		out = append(out, strings.Join(parts, "|"))
	}
	return out
}

func eachBackend(t *testing.T, test func(t *testing.T, h *harness)) {
	testdb.EachBackendNamed(t, "go_d9b_trello_", func(t *testing.T, database *db.Database) {
		test(t, newHarness(t, database))
	})
}

func jsonEqual(t *testing.T, label string, got any, want string) {
	t.Helper()
	encoded, _ := json.Marshal(got)
	var a, b any
	json.Unmarshal(encoded, &a)
	if err := json.Unmarshal([]byte(want), &b); err != nil {
		t.Fatalf("%s: bad want: %v", label, err)
	}
	if !reflect.DeepEqual(a, b) {
		t.Errorf("%s:\n got %s\nwant %s", label, encoded, want)
	}
}

func TestRejectsABadKeyOrTokenWithTrellosReason(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		status, problem := h.call("POST", h.importsURI(), object{"key": "wrongkey", "token": trellofake.Token})
		if status != 422 || problem["code"] != "trello_key_invalid" || problem["detail"] != "Trello rejected this "+
			"API key (invalid key). Copy the key again from the Trello Auth tab of your Power-Up." {
			t.Errorf("bad key: %d %v", status, problem)
		}
		status, problem = h.call("POST", h.importsURI(), object{"key": trellofake.Key, "token": "wrongtoken"})
		if status != 422 || problem["code"] != "trello_token_invalid" || problem["detail"] != "Trello rejected this "+
			"token (invalid token). Generate a new token for this API key and paste it." {
			t.Errorf("bad token: %d %v", status, problem)
		}
		status, problem = h.call("POST", h.importsURI(), object{"key": "has space", "token": trellofake.Token})
		if status != 422 || problem["code"] != "trello_key_invalid" {
			t.Errorf("malformed key: %d %v", status, problem)
		}
		if hits := h.fake.Hits("/1/members/me"); hits != 2 {
			t.Errorf("the format check needs no request: %d", hits)
		}
		_, list := h.call("GET", h.importsURI(), nil)
		jsonEqual(t, "nothing was stored", list["items"], `[]`)
	})
}

func TestImportsBoardsWithListsLabelsChecklistsCommentsAndFiles(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.started(trellofake.Website, trellofake.Personal)
		if err := h.service.RunImport(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
			t.Fatal(err)
		}
		view := h.view(importID)
		if view["status"] != "completed" {
			t.Fatalf("status %v", view)
		}
		jsonEqual(t, "progress", view["progress"], `{"total": 4, "done": 4, "failed": 0}`)
		jsonEqual(t, "report", view["report"], `{"comments_imported": 2, "files_imported": 1, "missing_files": 0,
			"refused_files": 0, "links_added": 1, "checklists_added": 1, "unmatched_members": 2,
			"archived_lists_skipped": 1, "archived_cards_skipped": 3, "failures": []}`)
		if wiped := h.credentialsWiped(importID); wiped != [2]bool{true, true} {
			t.Errorf("key and token wiped on completion: %v", wiped)
		}

		websiteProject := h.orbitID(importID, "board", trellofake.Website)
		personalProject := h.orbitID(importID, "board", trellofake.Personal)
		jsonEqual(t, "project_ids", view["project_ids"], fmt.Sprintf(`[%q, %q]`, websiteProject, personalProject))
		if got := h.rows("SELECT name, project_key FROM projects WHERE id IN ($1, $2) ORDER BY created_at, id",
			websiteProject, personalProject); !reflect.DeepEqual(got, []string{"Website Launch|WL", "Personal|PERS"}) {
			t.Errorf("projects %q", got)
		}
		defaults := []string{"Backlog|unstarted", "Todo|unstarted", "In Progress|started", "Done|completed",
			"Cancelled|cancelled", "Duplicate|duplicate"}
		statuses := "SELECT name, category FROM task_statuses WHERE project_id = $1 ORDER BY position, id"
		if got := h.rows(statuses, websiteProject); !reflect.DeepEqual(got, append(append([]string{}, defaults...),
			"Ideas|unstarted", "Doing|started", "Shipped|completed")) {
			t.Errorf("one status per open list in list order; the archived list is left out: %q", got)
		}
		if got := h.rows(statuses, personalProject); !reflect.DeepEqual(got, defaults) {
			t.Errorf("a list named like a default status reuses it: %q", got)
		}
		titles := "SELECT title FROM tasks WHERE project_id = $1 ORDER BY title"
		if got := h.rows(titles, websiteProject); !reflect.DeepEqual(got, []string{"Brainstorm", "Design homepage",
			"Ship it"}) {
			t.Errorf("archived cards and cards on archived lists are left out: %q", got)
		}
		if got := h.rows(titles, personalProject); !reflect.DeepEqual(got, []string{"Buy milk"}) {
			t.Errorf("personal tasks %q", got)
		}

		design := h.orbitID(importID, "card", "c1")
		files := h.rows("SELECT id, display_name, byte_size FROM attachment_references WHERE task_id = $1 "+
			"ORDER BY display_name", design)
		if len(files) != 1 || !strings.HasSuffix(files[0], fmt.Sprintf("|shot.png|%d", len(trellofake.PNG))) {
			t.Fatalf("files %q", files)
		}
		if !reflect.DeepEqual(h.fake.UploadAuth(), []string{trellofake.Authorization}) {
			t.Errorf("downloaded once with the credentials: %q", h.fake.UploadAuth())
		}
		fileURL := fmt.Sprintf("/api/v1/workspaces/%s/tasks/%s/attachments/%s/download", h.workspaceID, design,
			strings.Split(files[0], "|")[0])
		h.checkTask(design, fmt.Sprintf(`{"title": "Design homepage", "status": "Doing", "category": "started",
			"priority": "none", "project_key": "WL", "source_url": "https://trello.com/c/c1",
			"due_start_at": 86400000, "due_at": 864000000, "completed_at": null, "description": %q,
			"assignees": [%q], "labels": ["Bug|#f87168", "green|#4bce97"]}`,
			"Make it **pop**\n\n![shot.png]("+fileURL+")\n\n**Launch**\n\n- [x] Write post\n- [ ] Ship it\n\n"+
				"**Trello**\n\n- Members: Sam Twin, ghost\n- Due date: marked complete\n- Estimate: 3d\n\n**Links**\n\n"+
				"- [PR \\#12](<https://github.com/acme/web/pull/12>)", h.memberID.String()))
		var blocksJSON string
		h.scan("SELECT description_json FROM tasks WHERE id = $1", []any{design}, &blocksJSON)
		var blocks []map[string]any
		if err := json.Unmarshal([]byte(blocksJSON), &blocks); err != nil {
			t.Fatal(err)
		}
		var checked []any
		for _, block := range blocks {
			if block["type"] == "checkListItem" {
				checked = append(checked, block["props"].(map[string]any)["checked"])
			}
		}
		if !reflect.DeepEqual(checked, []any{true, false}) {
			t.Errorf("the checklist became checklist blocks: %v", checked)
		}
		if got := h.rows("SELECT body FROM task_comments WHERE task_id = $1 ORDER BY created_at, id", design); !reflect.
			DeepEqual(got, []string{"**Ada Lovelace** · 2024-05-01 09:30 UTC\n\nLooks **great**",
				"**Grace Hopper** · 2024-05-01 10:00 UTC\n\nThanks!"}) {
			t.Errorf("oldest first, each under its author: %q", got)
		}

		h.checkTask(h.orbitID(importID, "card", "c2"), fmt.Sprintf(`{"title": "Ship it", "status": "Shipped",
			"category": "completed", "priority": "none", "project_key": "WL", "source_url": "https://trello.com/c/c2",
			"due_start_at": null, "due_at": 864000000, "completed_at": 100000, "description": "",
			"assignees": [%q], "labels": []}`, h.memberID.String()))
		milk := h.rows("SELECT task_statuses.name, task_statuses.category, projects.project_key FROM tasks "+
			"JOIN task_statuses ON task_statuses.id = tasks.status_id JOIN projects ON projects.id = tasks.project_id "+
			"WHERE tasks.id = $1", h.orbitID(importID, "card", "c5"))
		if !reflect.DeepEqual(milk, []string{"Todo|unstarted|PERS"}) {
			t.Errorf("milk %q", milk)
		}
		var notifications int64
		h.scan("SELECT COUNT(*) FROM notifications WHERE workspace_id = $1", []any{h.workspaceID}, &notifications)
		if notifications != 0 {
			t.Errorf("imports notify nobody: %d", notifications)
		}
	})
}

// checkTask compares the fields the import sets on a task.
func (h *harness) checkTask(taskID, want string) {
	h.t.Helper()
	var (
		title, status, category, priority, projectKey, description string
		sourceURL                                                  *string
		dueStartAt, dueAt, completedAt                             *int64
	)
	h.scan("SELECT tasks.title, task_statuses.name, task_statuses.category, tasks.priority, projects.project_key, "+
		"tasks.source_url, tasks.due_start_at, tasks.due_at, tasks.completed_at, tasks.description FROM tasks "+
		"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
		"JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1", []any{taskID},
		&title, &status, &category, &priority, &projectKey, &sourceURL, &dueStartAt, &dueAt, &completedAt, &description)
	got := map[string]any{"title": title, "status": status, "category": category, "priority": priority,
		"project_key": projectKey, "source_url": sourceURL, "due_start_at": dueStartAt, "due_at": dueAt,
		"completed_at": completedAt, "description": description,
		"assignees": h.rows("SELECT user_id FROM task_assignees WHERE task_id = $1", taskID),
		"labels": h.rows("SELECT labels.name, labels.color FROM task_labels JOIN labels ON "+
			"labels.id = task_labels.label_id WHERE task_labels.task_id = $1 ORDER BY labels.name", taskID)}
	jsonEqual(h.t, "task "+title, got, want)
}

func TestListsTheBoardsByWorkspaceAndKeepsImportsPrivate(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.scanned()
		detail := h.importsURI() + "/" + importID
		_, scanned := h.call("GET", detail+"?include=tree", nil)
		if scanned["status"] != "ready" {
			t.Fatalf("status %v", scanned)
		}
		jsonEqual(t, "tree", scanned["tree"], fmt.Sprintf(`{"workspaces": [
			{"id": "o1", "name": "Acme", "boards": [
				{"id": %q, "name": "Website Launch", "archived": false, "card_count": 3},
				{"id": %q, "name": "Old Board", "archived": true, "card_count": null}]},
			{"id": null, "name": "Other boards", "boards": [
				{"id": %q, "name": "Personal", "archived": false, "card_count": 1}]}],
			"truncated": false}`, trellofake.Website, trellofake.OldBoard, trellofake.Personal))
		if light := h.view(importID); light["tree"] != nil {
			t.Error("polling leaves the tree out")
		}

		for _, request := range []struct {
			method, uri string
			body        any
		}{{"GET", detail, nil}, {"POST", detail + "/start", object{"board_ids": []string{trellofake.Website}}},
			{"POST", detail + "/cancel", nil}} {
			status, problem := h.callAs(h.memberSession, request.method, request.uri, request.body)
			if status != 404 || problem["code"] != "trello_import_not_found" {
				t.Errorf("%s %s: %d %v", request.method, request.uri, status, problem)
			}
		}
		status, list := h.callAs(h.memberSession, "GET", h.importsURI(), nil)
		if status != 200 {
			t.Errorf("member list %d", status)
		}
		jsonEqual(t, "member list", list["items"], `[]`)
		if _, list := h.call("GET", h.importsURI(), nil); len(list["items"].([]any)) != 1 {
			t.Errorf("owner list %v", list)
		}
		for _, body := range []any{object{"board_ids": []string{}},
			object{"board_ids": []string{"ffffffffffffffffffffffff"}}} {
			status, problem := h.call("POST", detail+"/start", body)
			if status != 422 || problem["code"] != "validation_failed" {
				t.Errorf("start %v: %d %v", body, status, problem)
			}
		}
		if wiped := h.credentialsWiped(importID); wiped != [2]bool{false, false} {
			t.Errorf("credentials %v", wiped)
		}
		status, cancelled := h.call("POST", detail+"/cancel", nil)
		if status != 200 || cancelled["status"] != "cancelled" {
			t.Errorf("cancel %d %v", status, cancelled)
		}
		if wiped := h.credentialsWiped(importID); wiped != [2]bool{true, true} {
			t.Errorf("cancel wipes the key and token: %v", wiped)
		}
		status, problem := h.call("POST", detail+"/cancel", nil)
		if status != 409 || problem["code"] != "trello_import_state_conflict" {
			t.Errorf("cancel twice %d %v", status, problem)
		}
	})
}

func TestStartWaitsForTheScan(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		status, view := h.call("POST", h.importsURI(), object{"key": trellofake.Key, "token": trellofake.Token})
		if status != 201 {
			t.Fatalf("create %d %v", status, view)
		}
		status, problem := h.call("POST", h.importsURI()+"/"+view["id"].(string)+"/start",
			object{"board_ids": []string{trellofake.Website}})
		if status != 409 || problem["code"] != "trello_import_state_conflict" {
			t.Errorf("start %d %v", status, problem)
		}
		status, problem = h.call("POST", h.importsURI(), object{"key": trellofake.Key, "token": trellofake.Token})
		if status != 409 || problem["code"] != "import_in_progress" {
			t.Errorf("second create %d %v", status, problem)
		}
	})
}

func TestACancelledImportStopsAndWipesTheCredentials(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.started(trellofake.Website, trellofake.Personal)
		status, cancelled := h.call("POST", h.importsURI()+"/"+importID+"/cancel", nil)
		if status != 200 || cancelled["status"] != "cancelled" {
			t.Fatalf("cancel %d %v", status, cancelled)
		}
		if err := h.service.RunImport(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
			t.Fatal(err)
		}
		view := h.view(importID)
		if view["status"] != "cancelled" {
			t.Errorf("status %v", view["status"])
		}
		jsonEqual(t, "project_ids", view["project_ids"], `[]`)
		if wiped := h.credentialsWiped(importID); wiped != [2]bool{true, true} {
			t.Errorf("credentials %v", wiped)
		}
		if hits := h.fake.Hits("/1/boards/" + trellofake.Website + "/lists?filter=all"); hits != 0 {
			t.Errorf("the job did nothing after the cancel: %d", hits)
		}
	})
}
