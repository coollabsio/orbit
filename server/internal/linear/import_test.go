package linear

// The Linear import API and jobs against a stateful fake Linear GraphQL server, on SQLite and
// Postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/importnotice"
	"github.com/coollabsio/orbit/server/internal/importpeople"
	"github.com/coollabsio/orbit/server/internal/linear/linearfake"
	"github.com/coollabsio/orbit/server/internal/mailer"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type object = map[string]any

// noon is noon UTC of a date, as the import stores Linear due dates.
func noon(daysSinceEpoch int64) int64 { return daysSinceEpoch*86_400_000 + 43_200_000 }

type harness struct {
	t           *testing.T
	database    *db.Database
	service     *Service
	fake        *linearfake.Fake
	router      *httpx.Router
	workspaceID string
	ownerID     id.ID
	memberID    id.ID
	token       string
	memberToken string
}

func newHarness(t *testing.T, database *db.Database) *harness {
	t.Helper()
	fake := linearfake.New("")
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	fake.Base = server.URL
	port, _ := strconv.Atoi(server.URL[strings.LastIndex(server.URL, ":")+1:])
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	client := DefaultClientConfig()
	client.Endpoint = server.URL + "/graphql"
	client.RequestsPerSecond = 1000
	client.MaxAttempts = 2
	client.InitialBackoff = 5 * time.Millisecond
	client.MaxBackoff = 20 * time.Millisecond
	client.LoopbackFilePort = uint16(port)
	var key [32]byte
	for i := range key {
		key[i] = 7
	}
	service := NewService(database, attachments.NewStore(database, uploads), jobs.NewJobStore(database),
		Settings{Client: client, AppKey: &key, MaxFileBytes: 1024 * 1024})
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), service)
	owner := testdb.User(t, database, "owner@example.com")
	workspaceID := testdb.Workspace(t, database, owner, "Orbit")
	member := testdb.User(t, database, "member@example.com")
	testdb.Member(t, database, workspaceID, member, "member")
	return &harness{t: t, database: database, service: service, fake: fake, router: router,
		workspaceID: workspaceID.String(), ownerID: owner, memberID: member,
		token: testdb.Session(t, database, owner), memberToken: testdb.Session(t, database, member)}
}

func (h *harness) importsURI() string {
	return "/api/v1/workspaces/" + h.workspaceID + "/imports/linear"
}

func (h *harness) call(method, uri string, body any) (int, object) {
	return h.callAs(h.token, method, uri, body)
}

func (h *harness) callAs(token, method, uri string, body any) (int, object) {
	h.t.Helper()
	var encoded []byte
	if body != nil {
		encoded, _ = json.Marshal(body)
	}
	request := httptest.NewRequest(method, uri, bytes.NewReader(encoded))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	var decoded object
	json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder.Code, decoded
}

// started creates an import, runs its scan job and starts it with these teams.
func (h *harness) started(teamIDs ...string) string {
	h.t.Helper()
	status, created := h.call("POST", h.importsURI(), object{"token": linearfake.Key})
	if status != http.StatusCreated || created["status"] != "scanning" || created["linear_user_name"] != "Ada Linear" {
		h.t.Fatalf("create %d %v", status, created)
	}
	importID := created["id"].(string)
	if err := h.service.RunScan(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	status, started := h.call("POST", h.importsURI()+"/"+importID+"/start", object{"team_ids": teamIDs})
	if status != http.StatusOK || started["status"] != "queued" {
		h.t.Fatalf("start %d %v", status, started)
	}
	return importID
}

func (h *harness) run(ctx context.Context, importID string) error {
	return h.service.RunImport(ctx, id.MustParse(importID), taskimport.JobRun{})
}

func (h *harness) view(importID string) object {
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

// rows is every row of the query, each as a list of its columns (NULL as nil).
func (h *harness) rows(query string, args ...any) [][]any {
	h.t.Helper()
	rows, err := h.database.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	out := [][]any{}
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			h.t.Fatal(err)
		}
		for i, value := range values {
			if raw, ok := value.([]byte); ok {
				values[i] = string(raw)
			}
		}
		out = append(out, values)
	}
	return out
}

func (h *harness) strings(query string, args ...any) []string {
	out := []string{}
	for _, row := range h.rows(query, args...) {
		out = append(out, fmt.Sprint(row[0]))
	}
	return out
}

func (h *harness) orbitID(importID, kind, linearID string) string {
	h.t.Helper()
	var value string
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT orbit_id FROM linear_import_items "+
		"WHERE import_id = $1 AND kind = $2 AND linear_id = $3", importID, kind, linearID).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

func (h *harness) tokenWiped(importID string) bool {
	var token []byte
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT token_ciphertext FROM linear_imports "+
		"WHERE id = $1", importID).Scan(&token); err != nil {
		h.t.Fatal(err)
	}
	return token == nil
}

// task is the imported task as a JSON object of the fields the import sets.
func (h *harness) task(taskID string) object {
	h.t.Helper()
	var (
		title, status, category, priority, projectKey, description string
		parent, sourceURL                                          *string
		dueAt, completedAt                                         *int64
	)
	if err := h.database.Pool().QueryRowContext(context.Background(), "SELECT tasks.title, task_statuses.name, "+
		"task_statuses.category, tasks.priority, tasks.parent_task_id, projects.project_key, tasks.source_url, "+
		"tasks.due_at, tasks.completed_at, tasks.description FROM tasks "+
		"JOIN task_statuses ON task_statuses.id = tasks.status_id "+
		"JOIN projects ON projects.id = tasks.project_id WHERE tasks.id = $1", taskID).Scan(&title, &status,
		&category, &priority, &parent, &projectKey, &sourceURL, &dueAt, &completedAt, &description); err != nil {
		h.t.Fatal(err)
	}
	return object{"title": title, "status": status, "category": category, "priority": priority, "parent": parent,
		"project_key": projectKey, "source_url": sourceURL, "due_at": dueAt, "completed_at": completedAt,
		"description": description,
		"assignees":   h.strings("SELECT user_id FROM task_assignees WHERE task_id = $1", taskID),
		"labels": h.strings("SELECT labels.name FROM task_labels JOIN labels ON labels.id = task_labels.label_id "+
			"WHERE task_labels.task_id = $1 ORDER BY labels.name", taskID)}
}

func (h *harness) comments(taskID string) []string {
	return h.strings("SELECT body FROM task_comments WHERE task_id = $1 ORDER BY created_at, id", taskID)
}

// files is (id, display name, size) of the task's files by name.
func (h *harness) files(taskID string) [][]any {
	return h.rows("SELECT id, display_name, byte_size FROM attachment_references WHERE task_id = $1 "+
		"ORDER BY display_name", taskID)
}

// relations is (source title, target title, type); related pairs in title order.
func (h *harness) relations(importID string) [][3]string {
	out := [][3]string{}
	for _, row := range h.rows("SELECT source.title, target.title, task_relations.type FROM task_relations "+
		"JOIN tasks AS source ON source.id = task_relations.task_id "+
		"JOIN tasks AS target ON target.id = task_relations.related_task_id "+
		"WHERE source.project_id IN (SELECT orbit_id FROM linear_import_items WHERE import_id = $1)", importID) {
		a, b, kind := row[0].(string), row[1].(string), row[2].(string)
		if kind == "related" && b < a {
			a, b = b, a
		}
		out = append(out, [3]string{a, b, kind})
	}
	slices.SortFunc(out, func(x, y [3]string) int {
		return strings.Compare(strings.Join(x[:], "\x00"), strings.Join(y[:], "\x00"))
	})
	return out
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

func eachBackend(t *testing.T, test func(t *testing.T, h *harness)) {
	testdb.EachBackendNamed(t, "go_d9b_linear_", func(t *testing.T, database *db.Database) {
		test(t, newHarness(t, database))
	})
}

func TestImportsTeamsWithStatesIssuesCommentsFilesAndRelations(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		h.fake.RateLimitStates.Store(true)
		importID := h.started("t-eng", "t-ops")
		h.run(context.Background(), importID)

		view := h.view(importID)
		same(t, "status", view["status"], "completed")
		same(t, "progress", view["progress"], object{"total": 6, "done": 6, "failed": 0, "expected": 7, "read": 6,
			"created": 6, "stage": nil})
		same(t, "waiting_until", view["waiting_until"], nil)
		same(t, "report", view["report"], object{"comments_imported": 2, "files_imported": 2, "missing_files": 1,
			"links_added": 1, "relations_linked": 4, "relations_skipped": 2, "unmatched_assignees": 1,
			"detached_sub_issues": 1, "failures": []any{}})
		if !h.tokenWiped(importID) {
			t.Fatal("key wiped on completion")
		}
		same(t, "the rate-limited query was retried", h.fake.Hits("states t-eng"), 2)

		// Projects in selection order, keyed by the team keys.
		eng, ops := h.orbitID(importID, "team", "t-eng"), h.orbitID(importID, "team", "t-ops")
		same(t, "project_ids", view["project_ids"], []string{eng, ops})
		same(t, "projects", h.rows("SELECT name, project_key FROM projects WHERE id IN ($1, $2) ORDER BY created_at, id",
			eng, ops), [][]string{{"Engineering", "ENG"}, {"Ops", "OPS"}})
		same(t, "same names (and Canceled) reuse the defaults; In Review is new",
			h.rows("SELECT name, category FROM task_statuses WHERE project_id = $1 ORDER BY position, id", eng),
			[][]string{{"Backlog", "unstarted"}, {"Todo", "unstarted"}, {"In Progress", "started"},
				{"Done", "completed"}, {"Cancelled", "cancelled"}, {"Duplicate", "duplicate"}, {"In Review", "started"}})
		same(t, "review color", h.strings("SELECT color FROM task_statuses WHERE project_id = $1 AND name = 'In Review'",
			eng), []string{"#0f783c"})
		same(t, "the trashed issue is left out", h.scalar("SELECT COUNT(*) FROM tasks WHERE project_id IN "+
			"(SELECT orbit_id FROM linear_import_items WHERE import_id = $1)", importID), 6)

		design, ship := h.orbitID(importID, "issue", "i1"), h.orbitID(importID, "issue", "i2")
		sub, opsChild := h.orbitID(importID, "issue", "i3"), h.orbitID(importID, "issue", "o1")
		designFiles := h.files(design)
		names := [][]any{}
		for _, file := range designFiles {
			names = append(names, file[1:])
		}
		same(t, "files", names, [][]any{{"diagram", len(linearfake.Notes)}, {"shot.png", len(linearfake.PNG)}})
		fileURL := func(name string) string {
			for _, file := range designFiles {
				if file[1] == name {
					return fmt.Sprintf("/api/v1/workspaces/%s/tasks/%s/attachments/%s/download", h.workspaceID, design,
						file[0])
				}
			}
			t.Fatalf("no file %s", name)
			return ""
		}
		same(t, "design", h.task(design), object{
			"title": "Design homepage", "status": "In Review", "category": "started",
			"priority": "high", "parent": nil, "project_key": "ENG",
			"source_url": "https://linear.app/acme/issue/ENG-1",
			"due_at":     noon(10), "completed_at": nil,
			"description": fmt.Sprintf("Make it **pop**\n\n![shot.png](%s)\n\n**Linear**\n\n- Issue: ENG-1\n- Project: "+
				"Launch\n\n**Links**\n\n- [PR \\#12](<https://github.com/acme/web/pull/12>)", fileURL("shot.png")),
			"assignees": []string{h.memberID.String()}, "labels": []string{"Type/Bug", "design"},
		})
		var blocks []object
		json.Unmarshal([]byte(h.strings("SELECT description_json FROM tasks WHERE id = $1", design)[0]), &blocks)
		image := slices.IndexFunc(blocks, func(block object) bool { return block["type"] == "image" })
		if image < 0 {
			t.Fatal("the upload became an image block")
		}
		same(t, "kept by the task's file policy", blocks[image]["props"].(map[string]any)["url"], fileURL("shot.png"))
		same(t, "ship", h.task(ship), object{
			"title": "Ship it", "status": "Done", "category": "completed", "priority": "urgent",
			"parent": nil, "project_key": "ENG", "source_url": "https://linear.app/acme/issue/ENG-2",
			"due_at": nil, "completed_at": 100_000,
			"description": "**Linear**\n\n- Issue: ENG-2\n- Assignee: Ghost",
			"assignees":   []string{}, "labels": []string{},
		})
		plan := func(task string) []any {
			return h.rows("SELECT task_milestones.name, task_milestones.description, task_milestones.target_at, "+
				"task_cycles.number, task_cycles.name AS cycle_name, task_cycles.starts_at, task_cycles.ends_at, "+
				"tasks.estimate FROM tasks LEFT JOIN task_milestones ON task_milestones.id = tasks.milestone_id "+
				"LEFT JOIN task_cycles ON task_cycles.id = tasks.cycle_id WHERE tasks.id = $1", task)[0]
		}
		day := int64(86_400_000)
		planned := []any{"Launch / Beta", "First beta", noon(20), 3, "Sprint 3", 4 * day, 18 * day, 3}
		same(t, "design plan", plan(design), planned)
		same(t, "2.5 points round to 3", plan(ship), planned)
		same(t, "sub plan", plan(sub), []any{nil, nil, nil, nil, nil, nil, nil, nil})
		subTask := h.task(sub)
		if !slices.Contains(strings.Split(subTask["description"].(string), "\n"), "- Cycle: 4") {
			t.Fatalf("an overlapping cycle stays in the description: %v", subTask)
		}
		same(t, "a sub-issue keeps its parent; a duplicate moves into Duplicate",
			[]any{subTask["parent"], subTask["status"]}, []any{design, "Duplicate"})
		child := h.task(opsChild)
		same(t, "a parent in another team is noted, not linked",
			[]any{child["parent"], child["project_key"], child["status"], child["description"]},
			[]any{nil, "OPS", "Todo", "**Linear**\n\n- Issue: OPS-1\n- Parent: ENG-1"})
		same(t, "Linear's Duplicate state", h.task(h.orbitID(importID, "issue", "i5"))["status"], "Cancelled")

		same(t, "comments", h.comments(design), []string{
			fmt.Sprintf("**Grace** · 2024-05-01 09:30 UTC\n\nLooks great, see [old](%s/uploads/gone)", h.fake.Base),
			fmt.Sprintf("**GitHub** · 2024-05-01 10:00 UTC · reply\n\nThanks ![d](%s)", fileURL("diagram")),
		})
		same(t, "relations", h.relations(importID), [][3]string{
			{"Design homepage", "Ship it", "blocks"},
			{"Design homepage", "Sub task", "related"},
			{"Original", "Ops child", "blocks"},
			{"Sub task", "Original", "duplicate"},
		})
		same(t, "imports notify nobody", h.scalar("SELECT COUNT(*) FROM notifications WHERE workspace_id = $1",
			h.workspaceID), 0)
		same(t, "audited", h.scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'task.created' AND "+
			"request_id LIKE $1", "linear-import-"+importID), 6)
	})
}

func TestResumesAfterARestartWithoutDuplicates(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.started("t-eng", "t-ops")
		// Shutdown while the first issue's files are downloaded.
		ctx, stop := context.WithCancel(context.Background())
		h.fake.InterruptOnDiagram(stop)
		h.run(ctx, importID)
		view := h.view(importID)
		same(t, "status", view["status"], "importing")
		if done := view["progress"].(object)["done"].(float64); done >= 6 {
			t.Fatalf("done %v", done)
		}

		// A crash right after Orbit rows were made, before their items said so.
		h.exec("UPDATE linear_import_items SET state = 'pending' WHERE import_id = $1 AND linear_id IN ('t-ops', 'i2')",
			importID)
		h.run(context.Background(), importID)

		view = h.view(importID)
		same(t, "status", view["status"], "completed")
		count := func(query string) int64 { return h.scalar(query, importID) }
		same(t, "projects", count("SELECT COUNT(*) FROM projects WHERE id IN (SELECT orbit_id FROM linear_import_items "+
			"WHERE import_id = $1)"), 2)
		same(t, "tasks", count("SELECT COUNT(*) FROM tasks WHERE project_id IN (SELECT orbit_id FROM "+
			"linear_import_items WHERE import_id = $1)"), 6)
		same(t, "statuses", count("SELECT COUNT(*) FROM task_statuses WHERE project_id IN (SELECT orbit_id FROM "+
			"linear_import_items WHERE import_id = $1 AND kind = 'team')"), 7+6)
		design := h.orbitID(importID, "issue", "i1")
		same(t, "comments", len(h.comments(design)), 2)
		same(t, "files", len(h.files(design)), 2)
		same(t, "relations", len(h.relations(importID)), 4)
		eng := h.orbitID(importID, "team", "t-eng")
		same(t, "labels", h.scalar("SELECT COUNT(*) FROM labels WHERE project_id = $1", eng), 2)
		for _, table := range []string{"task_milestones", "task_cycles"} {
			same(t, table+" are not duplicated", h.scalar("SELECT COUNT(*) FROM "+table+" WHERE project_id = $1", eng), 1)
		}
		// Issues are read page by page from the stored cursor: a team already listed is not listed again, even
		// when its item went back to pending.
		same(t, "the reset team was listed once", h.fake.Hits("issues t-ops"), 1)
		same(t, "eng listed once", h.fake.Hits("issues t-eng"), 1)
		same(t, "files_imported", view["report"].(object)["files_imported"], 2)
	})
}

func TestARevokedKeyFailsTheImportAndKeepsWhatWasImported(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.started("t-eng")
		h.fake.Revoked.Store(true)
		h.run(context.Background(), importID)
		view := h.view(importID)
		same(t, "status", view["status"], "failed")
		same(t, "error", view["error"], "The Linear API key was revoked or is no longer valid.")
		same(t, "the project stays", len(view["project_ids"].([]any)), 1)
		if !h.tokenWiped(importID) {
			t.Fatal("key kept")
		}
	})
}

func TestValidatesKeysAndSelectionsAndKeepsImportsPrivate(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		status, problem := h.call("POST", h.importsURI(), object{"token": "lin_api_wrong"})
		same(t, "wrong key", []any{status, problem["code"]}, []any{422, "linear_token_invalid"})

		status, created := h.call("POST", h.importsURI(), object{"token": linearfake.Key})
		same(t, "create", status, 201)
		importID := created["id"].(string)
		uri := h.importsURI() + "/" + importID
		status, problem = h.call("POST", uri+"/start", object{"team_ids": []string{"t-eng"}})
		same(t, "start while scanning", []any{status, problem["code"]}, []any{409, "linear_import_state_conflict"})
		if err := h.service.RunScan(context.Background(), id.MustParse(importID), taskimport.JobRun{}); err != nil {
			t.Fatal(err)
		}
		_, tree := h.call("GET", uri+"?include=tree", nil)
		same(t, "tree", tree["tree"], object{"organization": "Acme", "teams": []any{
			object{"id": "t-eng", "key": "ENG", "name": "Engineering", "issue_count": 6, "archived": false},
			object{"id": "t-ops", "key": "OPS", "name": "Ops", "issue_count": 1, "archived": false},
			object{"id": "t-old", "key": "OLD", "name": "Archive", "issue_count": 0, "archived": true},
		}, "truncated": false})
		_, light := h.call("GET", uri, nil)
		same(t, "polling leaves the tree out", light["tree"], nil)

		// Another member (the import's creator is the owner) sees nothing.
		status, _ = h.callAs(h.memberToken, "GET", uri, nil)
		same(t, "member get", status, 404)
		status, list := h.callAs(h.memberToken, "GET", h.importsURI(), nil)
		same(t, "member list", []any{status, list["items"]}, []any{200, []any{}})
		status, _ = h.callAs(h.memberToken, "POST", uri+"/cancel", nil)
		same(t, "member cancel", status, 404)
		_, list = h.call("GET", h.importsURI(), nil)
		same(t, "owner list", len(list["items"].([]any)), 1)

		for _, body := range []object{{"team_ids": []string{}}, {"team_ids": []string{"t-missing"}}} {
			status, problem := h.call("POST", uri+"/start", body)
			same(t, fmt.Sprint(body), []any{status, problem["code"]}, []any{422, "validation_failed"})
		}
		if h.tokenWiped(importID) {
			t.Fatal("key wiped early")
		}
		status, cancelled := h.call("POST", uri+"/cancel", nil)
		same(t, "cancel", []any{status, cancelled["status"]}, []any{200, "cancelled"})
		if !h.tokenWiped(importID) {
			t.Fatal("cancel wipes the key")
		}
		status, _ = h.call("POST", uri+"/cancel", nil)
		same(t, "cancel again", status, 409)
	})
}

func TestACancelledImportStopsAndKeepsWhatItMade(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID := h.started("t-eng", "t-ops")
		status, _ := h.call("POST", h.importsURI()+"/"+importID+"/cancel", nil)
		same(t, "cancel", status, 200)
		h.run(context.Background(), importID)
		view := h.view(importID)
		same(t, "status", view["status"], "cancelled")
		same(t, "project_ids", view["project_ids"], []any{})
		same(t, "the job did nothing after the cancel", h.fake.Hits("issues t-eng"), 0)
	})
}

func TestALongRateLimitQueuesTheNextRunAfterItWithoutFailing(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		h.fake.RateLimitIssues.Store(true)
		importID := h.started("t-eng")
		before := timestamp.Now().Int64()
		if err := h.run(context.Background(), importID); err != nil {
			t.Fatalf("the run ends without a job error: %v", err)
		}
		view := h.view(importID)
		same(t, "status", view["status"], "importing")
		same(t, "error", view["error"], nil)
		same(t, "stage", view["progress"].(object)["stage"], "reading")
		same(t, "expected", view["progress"].(object)["expected"], 6)
		if _, ok := view["waiting_until"].(string); !ok {
			t.Fatalf("waiting_until %v", view)
		}
		waitingUntil := h.scalar("SELECT waiting_until FROM linear_imports WHERE id = $1", importID)
		if waitingUntil < before+3_590_000 || waitingUntil > before+3_700_000 {
			t.Fatalf("waits for Linear's hour: %d", waitingUntil-before)
		}
		// the job start queued is never claimed here (the test calls the handler directly)
		same(t, "the next run is queued after the wait", h.scalar("SELECT COUNT(*) FROM jobs WHERE kind = "+
			"'linear.import' AND state = 'queued' AND available_at >= $1", before+3_590_000), 1)

		h.fake.RateLimitIssues.Store(false)
		h.run(context.Background(), importID)
		view = h.view(importID)
		progress := view["progress"].(object)
		same(t, "after", []any{view["status"], view["waiting_until"], progress["stage"], progress["done"]},
			[]any{"completed", nil, nil, progress["total"]})
	})
}

func TestReadsIssuesPageByPageAndGoesOnFromTheStoredPageAfterALongRateLimit(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		h.fake.Paged.Store(true)
		h.fake.RateLimitPageTwo.Store(true)
		importID := h.started("t-eng")
		h.run(context.Background(), importID)
		view := h.view(importID)
		progress := view["progress"].(object)
		same(t, "status", view["status"], "importing")
		same(t, "the first page is stored", progress["total"], 3)
		same(t, "its tasks are imported at once, and ENG-3 waits for its parent", progress["done"], 2)
		if _, ok := view["waiting_until"].(string); !ok {
			t.Fatalf("waiting_until %v", view)
		}

		h.fake.RateLimitPageTwo.Store(false)
		h.run(context.Background(), importID)
		view = h.view(importID)
		progress = view["progress"].(object)
		same(t, "after", []any{view["status"], progress["total"], progress["done"]}, []any{"completed", 5, 5})
		same(t, "the second run reads on from the stored cursor", h.fake.Hits("issues t-eng after start"), 1)
		same(t, "ENG-3 is under ENG-1", h.task(h.orbitID(importID, "issue", "i3"))["parent"],
			h.orbitID(importID, "issue", "i1"))
	})
}

func TestACancelledImportShowsNoStageOrWait(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		h.fake.RateLimitIssues.Store(true)
		importID := h.started("t-eng")
		h.run(context.Background(), importID)
		waiting := h.view(importID)
		same(t, "stage", waiting["progress"].(object)["stage"], "reading")
		if _, ok := waiting["waiting_until"].(string); !ok {
			t.Fatalf("waiting_until %v", waiting)
		}
		status, cancelled := h.call("POST", h.importsURI()+"/"+importID+"/cancel", nil)
		same(t, "cancelled", []any{status, cancelled["status"], cancelled["progress"].(object)["stage"],
			cancelled["waiting_until"]}, []any{200, "cancelled", nil, nil})
	})
}

func TestALongImportNotifiesItsUserOnceByInboxAndEmail(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		mail, outbox := mailer.Recording(h.database, "https://orbit.example")
		notices := importnotice.New(h.database, mail)
		importID := h.started("t-eng")
		h.run(context.Background(), importID)
		same(t, "status", h.view(importID)["status"], "completed")
		notify := func() bool {
			sent, err := notices.Notify(context.Background(), importnotice.Linear, id.MustParse(importID),
				timestamp.Now())
			if err != nil {
				t.Fatal(err)
			}
			return sent
		}
		if notify() {
			t.Fatal("an import that just started notifies nobody")
		}
		h.exec("UPDATE linear_imports SET started_at = started_at - 360000 WHERE id = $1", importID)
		if !notify() {
			t.Fatal("a six-minute import notifies its user")
		}
		if notify() {
			t.Fatal("only once")
		}
		same(t, "notifications", h.rows("SELECT kind, import_source, import_id, import_status, workspace_id FROM "+
			"notifications WHERE kind = 'import_finished'"),
			[][]string{{"import_finished", "linear", importID, "completed", h.workspaceID}})
		// the email is sent in the background
		for range 100 {
			if len(outbox.Messages()) > 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		sent := outbox.Messages()
		same(t, "one email", len(sent), 1)
		same(t, "email", []string{sent[0].To, sent[0].Subject}, []string{"owner@example.com",
			"Your Linear import is complete"})
		link := fmt.Sprintf("https://orbit.example/tasks-import/linear/%s?workspace=%s", importID, h.workspaceID)
		if !strings.Contains(sent[0].Body, ": 5 issues imported.") || !strings.Contains(sent[0].Body, link) {
			t.Fatal(sent[0].Body)
		}
	})
}

func TestACancelledImportNotifiesNobody(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		mail, outbox := mailer.Recording(h.database, "https://orbit.example")
		notices := importnotice.New(h.database, mail)
		importID := h.started("t-eng")
		status, _ := h.call("POST", h.importsURI()+"/"+importID+"/cancel", nil)
		same(t, "cancel", status, 200)
		h.exec("UPDATE linear_imports SET started_at = started_at - 360000 WHERE id = $1", importID)
		sent, err := notices.Notify(context.Background(), importnotice.Linear, id.MustParse(importID), timestamp.Now())
		if err != nil || sent || len(outbox.Messages()) > 0 {
			t.Fatalf("notified: %v %v", sent, err)
		}
	})
}

func TestMappingAnImportedPersonMovesTheirTasksInAJob(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		ctx := context.Background()
		// app wires the hook to the tasks store
		swap := hooks.SwapAssigneeInTx
		hooks.SwapAssigneeInTx = tasks.NewStore(h.database).SwapAssigneeInTx
		t.Cleanup(func() { hooks.SwapAssigneeInTx = swap })
		importID := h.started("t-eng", "t-ops")
		h.run(ctx, importID)
		workspace := id.MustParse(h.workspaceID)
		person := id.MustParse(h.strings("SELECT id FROM import_people WHERE workspace_id = $1", h.workspaceID)[0])
		task := h.strings("SELECT task_id FROM import_person_tasks WHERE person_id = $1", person)[0]
		assigned := func() int64 {
			return h.scalar("SELECT COUNT(*) FROM task_assignees WHERE user_id = $1 AND task_id = $2", h.memberID, task)
		}
		assigning := func() int64 { return h.scalar("SELECT assigning FROM import_people WHERE id = $1", person) }
		queued := func() []string {
			return h.strings("SELECT payload_json FROM jobs WHERE kind = 'import_people.assign' ORDER BY created_at, id")
		}
		member := h.memberID
		mapped, err := importpeople.SetMember(ctx, h.database, workspace, h.ownerID, person, &member, "map-1")
		if err != nil {
			t.Fatal(err)
		}
		if !mapped.Assigning || mapped.UserID == nil || *mapped.UserID != member {
			t.Fatalf("the person shows the work until the job ends: %+v", mapped)
		}
		same(t, "the request itself moves no task", assigned(), 0)
		if err := importpeople.RunAssignJob(ctx, h.database, json.RawMessage(queued()[0]), false); err != nil {
			t.Fatal(err)
		}
		same(t, "after the job", []int64{assigned(), assigning()}, []int64{1, 0})

		// unmap, then map again before the unmap's job runs: the older job stops and leaves the mark
		if _, err := importpeople.SetMember(ctx, h.database, workspace, h.ownerID, person, nil, "unmap"); err != nil {
			t.Fatal(err)
		}
		if _, err := importpeople.SetMember(ctx, h.database, workspace, h.ownerID, person, &member, "map-2"); err != nil {
			t.Fatal(err)
		}
		jobsQueued := queued()
		if err := importpeople.RunAssignJob(ctx, h.database, json.RawMessage(jobsQueued[1]), false); err != nil {
			t.Fatal(err)
		}
		same(t, "the superseded unmap moved nothing; only the latest pick's job ends the work",
			[]int64{assigned(), assigning()}, []int64{1, 1})
		if err := importpeople.RunAssignJob(ctx, h.database, json.RawMessage(jobsQueued[2]), false); err != nil {
			t.Fatal(err)
		}
		same(t, "after the latest job", []int64{assigned(), assigning()}, []int64{1, 0})
	})
}
