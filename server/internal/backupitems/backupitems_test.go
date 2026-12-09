package backupitems_test

// Tests of the backup item routes.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/backupitems"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var png = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89" +
	"\x00\x00\x00\rIDATx\x9cc\xf8\x0f\x00\x00\x01\x01\x00\x05\x18\xd8N\x00\x00\x00\x00IEND\xaeB`\x82")

type fixture struct {
	t           *testing.T
	database    *db.Database
	router      *httpx.Router
	attachments string
	uploads     *files.UploadService
	backups     *backup.Service
	owner       string
	ownerID     id.ID
	ws          id.ID
	project     id.ID
}

// each runs test on SQLite and, with ORBIT_TEST_POSTGRES_URL, on Postgres databases of this agent.
func each(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d10_w_bi_", func(t *testing.T, database *db.Database) {
		test(t, setup(t, database))
	})
}

// setup is the fixture: an installation admin who owns the workspace "Orbit" with its default teamspace and
// the project "General" (statuses Todo, In Progress, Done), and encrypted backups.
func setup(t *testing.T, database *db.Database) *fixture {
	root := t.TempDir()
	attachments := filepath.Join(root, "attachments")
	backups, err := backup.NewService(filepath.Join(root, "backups"), attachments, "test")
	if err != nil {
		t.Fatal(err)
	}
	key := config.AppKey{3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3}
	backups.WithAppKey(&key)
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(attachments), backups.AttachmentMutations(),
		files.DefaultUploadLimits())
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	pages.Register(router, auth, pages.NewStore(database))
	pagefiles.Register(router, auth, pagefiles.NewStore(database, uploads))
	databases.Register(router, auth, databases.NewStore(database))
	backupitems.Register(router, auth, identity.NewStore(database), backups, backupitems.NewStore(database, uploads))

	f := &fixture{t: t, database: database, router: router, attachments: attachments, uploads: uploads,
		backups: backups}
	f.ownerID = testdb.User(t, database, "owner@example.com")
	f.exec("UPDATE users SET installation_admin = 1 WHERE id = $1", f.ownerID)
	f.ws = testdb.Workspace(t, database, f.ownerID, "Orbit")
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := teamspaces.InsertDefault(ctx, tx, f.ws, f.ownerID, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.project = f.insertProject("General", "GEN")
	f.owner = testdb.Session(t, database, f.ownerID)
	return f
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) scalar(query string, args ...any) string {
	f.t.Helper()
	var value string
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return value
}

func (f *fixture) insertProject(name, key string) id.ID {
	project, now := id.New(), timestamp.Now()
	f.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#112233', $5, $6)", project, f.ws, name, key, now, now)
	for position, status := range [][2]string{{"Todo", "unstarted"}, {"In Progress", "started"}, {"Done", "completed"}} {
		f.exec("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
			"position, created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#000000', $5, $6, $7, $8)",
			id.New(), f.ws, project, status[0], status[1], position, now, now)
	}
	return project
}

func (f *fixture) do(token, method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	return response
}

// call sends body as JSON (none when nil) and decodes the response.
func (f *fixture) call(token, method, path string, body any) (int, map[string]any) {
	f.t.Helper()
	var reader io.Reader
	contentType := ""
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader, contentType = bytes.NewReader(encoded), "application/json"
	}
	response := f.do(token, method, path, contentType, reader)
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return response.Code, decoded
}

func (f *fixture) ok(method, path string, body any, status int) map[string]any {
	f.t.Helper()
	code, decoded := f.call(f.owner, method, path, body)
	if code != status {
		f.t.Fatalf("%s %s: %d %v", method, path, code, decoded)
	}
	return decoded
}

// rows is a database's rows in manual order (POST …/query; the tests hold fewer than 200).
func (f *fixture) rows(database string) []any {
	f.t.Helper()
	return f.ok("POST", f.databaseURI(database+"/query"), map[string]any{"limit": 200}, 200)["rows"].([]any)
}

func (f *fixture) pagesURI() string { return "/api/v1/workspaces/" + f.ws.String() + "/pages" }

func (f *fixture) databaseURI(path string) string {
	return "/api/v1/workspaces/" + f.ws.String() + "/databases/" + path
}

func (f *fixture) backupURI(backupID string) string {
	return "/api/v1/admin/backups/" + backupID + "/workspaces/" + f.ws.String()
}

func (f *fixture) createPage(title string, parent *string) string {
	return f.ok("POST", f.pagesURI(), map[string]any{"title": title, "parent_id": parent}, 201)["id"].(string)
}

func (f *fixture) page(pageID string) map[string]any {
	return f.ok("GET", f.pagesURI()+"/"+pageID, nil, 200)
}

func (f *fixture) updatePage(pageID string, changes map[string]any) {
	changes["expected_version"] = f.page(pageID)["version"]
	f.ok("PATCH", f.pagesURI()+"/"+pageID, changes, 200)
}

func (f *fixture) trash(pageID string) {
	f.ok("DELETE", fmt.Sprintf("%s/%s?expected_version=%v", f.pagesURI(), pageID, f.page(pageID)["version"]), nil, 204)
}

func (f *fixture) purge(pageID string) {
	f.trash(pageID)
	version := f.scalar("SELECT CAST(version AS TEXT) FROM pages WHERE id = $1", pageID)
	f.ok("DELETE", fmt.Sprintf("%s/%s/permanent?expected_version=%s", f.pagesURI(), pageID, version), nil, 204)
}

func (f *fixture) attach(pageID, name string, data []byte) string {
	f.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", name)
	part.Write(data)
	writer.Close()
	response := f.do(f.owner, "POST", f.pagesURI()+"/"+pageID+"/files", writer.FormDataContentType(), &body)
	if response.Code != 201 {
		f.t.Fatalf("upload: %d %s", response.Code, response.Body)
	}
	var decoded map[string]any
	json.Unmarshal(response.Body.Bytes(), &decoded)
	return decoded["url"].(string)
}

func (f *fixture) backup() string {
	f.t.Helper()
	snapshot, err := f.backups.Create(context.Background(), f.database)
	if err != nil {
		f.t.Fatal(err)
	}
	return snapshot.ID
}

func (f *fixture) restore(backupID string, body map[string]any) (int, map[string]any) {
	return f.call(f.owner, "POST", f.backupURI(backupID)+"/restore", body)
}

// removeBlobFile deletes the bytes of storageKey from the live attachments.
func (f *fixture) removeBlobFile(root, storageKey string) {
	f.t.Helper()
	path, err := files.NewLocalBlobStore(root).Path(storageKey)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		f.t.Fatal(err)
	}
}

// createDatabase is a database with a Priority select (options High, Low), a Done checkbox, a board view sorted
// and grouped by Priority with Done hidden, and two rows with values: (database, priority, done, high option).
func (f *fixture) createDatabase(title string) (string, string, string, string) {
	db := f.ok("POST", f.pagesURI(), map[string]any{"kind": "database", "title": title}, 201)["id"].(string)
	priority := f.ok("POST", f.databaseURI(db+"/properties"), map[string]any{"name": "Priority", "type": "select",
		"config": map[string]any{"options": []any{map[string]any{"name": "High"}, map[string]any{"name": "Low"}}}}, 201)
	priorityID := priority["id"].(string)
	high := priority["config"].(map[string]any)["options"].([]any)[0].(map[string]any)["id"].(string)
	doneID := f.ok("POST", f.databaseURI(db+"/properties"), map[string]any{"name": "Done", "type": "checkbox"},
		201)["id"].(string)
	f.ok("POST", f.databaseURI(db+"/views"), map[string]any{"name": "By priority", "type": "board", "config": map[string]any{
		"columns": []any{map[string]any{"property_id": priorityID, "width": 120, "hidden": false},
			map[string]any{"property_id": doneID, "width": 80, "hidden": true}},
		"sorts":    []any{map[string]any{"property_id": priorityID, "direction": "desc"}},
		"group_by": priorityID,
	}}, 201)
	f.ok("POST", f.databaseURI(db+"/rows"), map[string]any{"title": "First",
		"values": map[string]any{priorityID: high, doneID: true}}, 201)
	f.ok("POST", f.databaseURI(db+"/rows"), map[string]any{"title": "Second",
		"values": map[string]any{priorityID: nil, doneID: false}}, 201)
	return db, priorityID, doneID, high
}

func items(body map[string]any) []map[string]any {
	var out []map[string]any
	for _, item := range body["items"].([]any) {
		out = append(out, item.(map[string]any))
	}
	return out
}

func find(body map[string]any, title string) map[string]any {
	for _, item := range items(body) {
		if item["title"] == title {
			return item
		}
	}
	panic(fmt.Sprintf("%s is not in %v", title, body))
}

func titles(body map[string]any) []string {
	var out []string
	for _, item := range items(body) {
		out = append(out, item["title"].(string))
	}
	slices.Sort(out)
	return out
}

func expect(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func TestListsTheWorkspacesAndItemsOfABackup(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		alpha := f.createPage("Alpha plan", nil)
		f.createPage("Beta notes", &alpha)
		gamma := f.createPage("Gamma old", nil)
		f.createPage("Gamma kid", &gamma)
		f.trash(gamma)
		// A child trashed before its parent does not come back with it.
		epsilon := f.createPage("Epsilon old", nil)
		f.trash(f.createPage("Epsilon kid", &epsilon))
		f.trash(epsilon)
		now := timestamp.Now()
		f.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, version, created_at, "+
			"updated_at) SELECT $1, $2, $3, id, 'Fix login', $4, 0, $5, $6 FROM task_statuses WHERE project_id = $7 "+
			"AND name = 'Todo'", id.New(), f.ws, f.project, f.ownerID, now, now, f.project)
		backupID := f.backup()
		f.createPage("Delta later", nil)

		workspaces := f.ok("GET", "/api/v1/admin/backups/"+backupID+"/workspaces", nil, 200)
		expect(t, "workspaces", workspaces["items"], []any{map[string]any{"id": f.ws.String(), "name": "Orbit",
			"live": true}})

		itemsURI := f.backupURI(backupID) + "/items"
		pageItems := f.ok("GET", itemsURI+"?kind=page", nil, 200)
		expect(t, "page titles", titles(pageItems), []string{"Alpha plan", "Beta notes", "Epsilon kid", "Epsilon old",
			"Gamma kid", "Gamma old"})
		alphaItem := find(pageItems, "Alpha plan")
		expect(t, "alpha", []any{alphaItem["kind"], alphaItem["id"], alphaItem["child_count"], alphaItem["parent_title"],
			alphaItem["deleted"]}, []any{"page", alpha, 1, nil, false})
		if alphaItem["updated_at"].(float64) <= 0 {
			t.Fatalf("updated_at %v", alphaItem["updated_at"])
		}
		expect(t, "beta parent", find(pageItems, "Beta notes")["parent_title"], "Alpha plan")
		expect(t, "gamma", []any{find(pageItems, "Gamma old")["deleted"], find(pageItems, "Gamma old")["child_count"]},
			[]any{true, 1})
		expect(t, "epsilon children", find(pageItems, "Epsilon old")["child_count"], 0)
		expect(t, "filtered", titles(f.ok("GET", itemsURI+"?kind=page&q=ALPHA", nil, 200)), []string{"Alpha plan"})

		taskItems := f.ok("GET", itemsURI+"?kind=task&q=login", nil, 200)
		expect(t, "task titles", titles(taskItems), []string{"Fix login"})
		task := find(taskItems, "Fix login")
		expect(t, "task", []any{task["kind"], task["project_name"], task["number"], task["child_count"],
			task["parent_title"]}, []any{"task", "General", 1, 0, nil})

		code, _ := f.call(f.owner, "GET", itemsURI, nil)
		expect(t, "missing kind", code, 400)
		code, body := f.call(f.owner, "GET", "/api/v1/admin/backups/"+backupID+"/workspaces/"+id.New().String()+
			"/items?kind=page", nil)
		expect(t, "unknown workspace", []any{code, body["code"]}, []any{404, "workspace_not_found"})
		code, body = f.call(f.owner, "GET", "/api/v1/admin/backups/"+id.New().String()+"/workspaces", nil)
		expect(t, "unknown backup", []any{code, body["code"]}, []any{404, "backup_not_found"})
		code, body = f.restore(backupID, map[string]any{"kind": "page", "id": id.New().String(),
			"include_children": false})
		expect(t, "unknown item", []any{code, body["code"]}, []any{404, "item_not_found"})
		code, body = f.restore(backupID, map[string]any{"kind": "page", "id": "not-an-id"})
		expect(t, "unparsable item id", []any{code, body["code"]}, []any{404, "item_not_found"})
	})
}

func TestOnlyInstallationAdminsMayBrowseOrRestore(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		pageID := f.createPage("Secret", nil)
		backupID := f.backup()
		adminID := testdb.User(t, f.database, "admin@example.com")
		testdb.Member(t, f.database, f.ws, adminID, "admin")
		admin := testdb.Session(t, f.database, adminID)
		for _, request := range []struct {
			method, uri string
			body        map[string]any
		}{
			{"GET", "/api/v1/admin/backups/" + backupID + "/workspaces", nil},
			{"GET", f.backupURI(backupID) + "/items?kind=page", nil},
			{"POST", f.backupURI(backupID) + "/restore", map[string]any{"kind": "page", "id": pageID}},
		} {
			var body any
			if request.body != nil {
				body = request.body
			}
			code, problem := f.call(admin, request.method, request.uri, body)
			expect(t, request.uri, []any{code, problem["code"]}, []any{403, "installation_admin_required"})
			code, _ = f.call("", request.method, request.uri, body)
			expect(t, request.uri+" signed out", code, 401)
		}
		expect(t, "pages", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM pages"), "1")
	})
}

func TestAPageWithASubPageAndAFileRestoresAsACopyUnderItsLiveParent(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		parent := f.createPage("Parent", nil)
		root := f.createPage("Root", &parent)
		child := f.createPage("Child", &root)
		fileURL := f.attach(root, "pixel.png", png)
		f.updatePage(root, map[string]any{"content": []any{
			map[string]any{"type": "image", "props": map[string]any{"url": fileURL}},
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "link", "href": "/docs/" + child,
				"content": []any{map[string]any{"type": "text", "text": "child", "styles": map[string]any{}}}}}},
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text", "text": "old words",
				"styles": map[string]any{}}}},
		}, "cover_url": fileURL, "icon": "📘"})
		backupID := f.backup()
		f.updatePage(root, map[string]any{"title": "Root changed", "content": []any{}})

		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": root, "include_children": true})
		expect(t, "status", code, 201)
		newRoot := restored["id"].(string)
		expect(t, "restored", []any{restored["kind"], restored["title"], restored["path"], restored["missing_files"]},
			[]any{"page", "Root (restored)", "/docs/" + newRoot, 0})
		if newRoot == root {
			t.Fatal("the copy has the original's id")
		}
		copied := f.page(newRoot)
		expect(t, "copy", []any{copied["title"], copied["parent_id"], copied["icon"]},
			[]any{"Root (restored)", parent, "📘"})
		content := copied["content"].([]any)
		newFileURL := content[0].(map[string]any)["props"].(map[string]any)["url"].(string)
		if newFileURL == fileURL || strings.Split(newFileURL, "/")[6] != newRoot {
			t.Fatalf("file URL %s is not the copy's", newFileURL)
		}
		expect(t, "cover", copied["cover_url"], newFileURL)
		var newChild string
		for _, item := range items(f.ok("GET", f.pagesURI(), nil, 200)) {
			if item["parent_id"] == newRoot {
				expect(t, "child title", item["title"], "Child")
				newChild = item["id"].(string)
			}
		}
		if newChild == "" || newChild == child {
			t.Fatalf("no copied child: %q", newChild)
		}
		link := content[1].(map[string]any)["content"].([]any)[0].(map[string]any)
		expect(t, "link", link["href"], "/docs/"+newChild)
		expect(t, "text", content[2].(map[string]any)["content"].([]any)[0].(map[string]any)["text"], "old words")

		response := f.do(f.owner, "GET", newFileURL, "", nil)
		if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), png) {
			t.Fatalf("download: %d", response.Code)
		}
		// The copy shares the live blob.
		expect(t, "blobs", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM attachment_blobs"), "1")
		original := f.page(root)
		expect(t, "original", []any{original["title"], original["content"]}, []any{"Root changed", []any{}})
		expect(t, "child stays", f.page(child)["parent_id"], root)
		expect(t, "audit", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM audit_events WHERE "+
			"action = 'backup.item_restored' AND resource_id = $1", newRoot), "1")
	})
}

func TestAPagePurgedAfterTheBackupRestoresWithItsFileFromTheSnapshot(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		parent := f.createPage("Folder", nil)
		pageID := f.createPage("Gone", &parent)
		fileURL := f.attach(pageID, "pixel.png", png)
		f.updatePage(pageID, map[string]any{"content": []any{map[string]any{"type": "image",
			"props": map[string]any{"url": fileURL}}}})
		backupID := f.backup()
		f.purge(pageID)
		f.purge(parent)
		// Reconcile removed the unused blob from the live store too.
		storageKey := f.scalar("SELECT storage_key FROM attachment_blobs")
		f.exec("DELETE FROM attachment_blobs")
		f.removeBlobFile(f.attachments, storageKey)

		expect(t, "items", titles(f.ok("GET", f.backupURI(backupID)+"/items?kind=page&q=gone", nil, 200)),
			[]string{"Gone"})
		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": pageID})
		expect(t, "status", []any{code, restored["missing_files"]}, []any{201, 0})
		copied := f.page(restored["id"].(string))
		// The old parent is gone: the copy goes to the top level of the teamspace.
		if copied["parent_id"] != nil || copied["teamspace_id"] == nil {
			t.Fatalf("placement %v %v", copied["parent_id"], copied["teamspace_id"])
		}
		newFileURL := copied["content"].([]any)[0].(map[string]any)["props"].(map[string]any)["url"].(string)
		response := f.do(f.owner, "GET", newFileURL, "", nil)
		if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), png) {
			t.Fatalf("download: %d %s", response.Code, response.Body)
		}
	})
}

func TestADatabaseRestoresWithItsPropertiesViewsRowsAndValues(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		db, priorityID, doneID, high := f.createDatabase("Tasks")
		// A linked view block's views are the link's, not the database's.
		host := f.createPage("Host", nil)
		linked := f.ok("POST", f.databaseURI(db+"/links"), map[string]any{"host_page_id": host}, 201)
		linkedView := linked["views"].([]any)[0].(map[string]any)["id"].(string)
		linkID := linked["link"].(map[string]any)["id"].(string)
		f.ok("PATCH", f.databaseURI(db+"/views/"+linkedView+"?link_id="+linkID), map[string]any{"name": "Linked"}, 200)
		backupID := f.backup()
		f.purge(db)

		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": db})
		expect(t, "status", code, 201)
		copied := restored["id"].(string)
		expect(t, "kind", f.page(copied)["kind"], "database")
		database := f.ok("GET", f.databaseURI(copied), nil, 200)
		var names []string
		ids := map[string]string{}
		var priority map[string]any
		for _, property := range database["properties"].([]any) {
			property := property.(map[string]any)
			names = append(names, property["name"].(string)+":"+property["type"].(string))
			ids[property["name"].(string)] = property["id"].(string)
			if property["name"] == "Priority" {
				priority = property
			}
		}
		expect(t, "properties", names, []string{"Name:title", "Tags:multi_select", "Priority:select", "Done:checkbox"})
		newPriority, newDone := ids["Priority"], ids["Done"]
		if newPriority == priorityID {
			t.Fatal("the property kept its id")
		}
		expect(t, "option", priority["config"].(map[string]any)["options"].([]any)[0].(map[string]any)["id"], high)
		views := database["views"].([]any)
		var viewNames []string
		for _, view := range views {
			viewNames = append(viewNames, view.(map[string]any)["name"].(string))
		}
		expect(t, "views", viewNames, []string{"Table", "By priority"})
		board := views[1].(map[string]any)["config"].(map[string]any)
		expect(t, "group_by", board["group_by"], newPriority)
		expect(t, "sorts", board["sorts"], []any{map[string]any{"property_id": newPriority, "direction": "desc"}})
		var hidden []string
		for _, column := range board["columns"].([]any) {
			if column.(map[string]any)["hidden"] == true {
				hidden = append(hidden, column.(map[string]any)["property_id"].(string))
			}
		}
		expect(t, "hidden", hidden, []string{newDone})
		text, _ := json.Marshal(views)
		if strings.Contains(string(text), priorityID) || strings.Contains(string(text), doneID) {
			t.Fatalf("views point at the original properties: %s", text)
		}
		var rows []any
		for _, row := range f.rows(copied) {
			row := row.(map[string]any)
			rows = append(rows, []any{row["title"], row["values"]})
		}
		expect(t, "rows", rows, []any{[]any{"First", map[string]any{newPriority: high, newDone: true}},
			[]any{"Second", map[string]any{}}})
		expect(t, "row_count", database["database"].(map[string]any)["row_count"], 2)
		// Restored values and titles get their sort keys at once (spec 5.3a).
		var stale int64
		if err := f.database.Pool().QueryRowContext(context.Background(), "SELECT "+
			"(SELECT COUNT(*) FROM page_property_values v JOIN pages p ON p.id = v.page_id WHERE p.parent_id = $1 "+
			"AND (v.keys_version IS NULL OR (v.property_id = $2 AND v.text_key IS DISTINCT FROM $3))) + "+
			"(SELECT COUNT(*) FROM pages WHERE parent_id = $4 AND title_key IS DISTINCT FROM lower(title))",
			copied, newPriority, high, copied).Scan(&stale); err != nil || stale != 0 {
			t.Fatalf("%d restored values or titles without current keys: %v", stale, err)
		}
	})
}

func TestARowRestoresIntoItsLiveDatabaseWithTheValuesThatStillFit(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		db, priorityID, doneID, high := f.createDatabase("Tasks")
		first := f.rows(db)[0].(map[string]any)["id"].(string)
		backupID := f.backup()
		f.purge(first)
		f.ok("DELETE", f.databaseURI(db+"/properties/"+doneID), nil, 204)

		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": first})
		expect(t, "status", code, 201)
		page := f.page(restored["id"].(string))
		expect(t, "row", []any{page["parent_id"], page["database_id"], page["kind"]}, []any{db, db, "page"})
		rowValues := func() []any {
			var out []any
			for _, row := range f.rows(db) {
				row := row.(map[string]any)
				out = append(out, []any{row["title"], row["values"]})
			}
			return out
		}
		expect(t, "rows", rowValues(), []any{[]any{"Second", map[string]any{}},
			[]any{"First (restored)", map[string]any{priorityID: high}}})

		// A value that no longer parses against the property's current type is dropped too.
		f.ok("PATCH", f.databaseURI(db+"/properties/"+priorityID), map[string]any{"type": "number"}, 200)
		code, _ = f.restore(backupID, map[string]any{"kind": "page", "id": first})
		expect(t, "status again", code, 201)
		expect(t, "third row", rowValues()[2], []any{"First (restored)", map[string]any{}})

		// Without a live database to hold it, the row is a plain page at the top level, with no values.
		f.trash(db)
		code, restored = f.restore(backupID, map[string]any{"kind": "page", "id": first})
		expect(t, "orphan status", code, 201)
		orphan := restored["id"].(string)
		page = f.page(orphan)
		expect(t, "orphan", []any{page["parent_id"], page["database_id"]}, []any{nil, nil})
		expect(t, "orphan values", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM page_property_values "+
			"WHERE page_id = $1", orphan), "0")
	})
}

func TestARowDoesNotRestoreIntoAFullDatabase(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		db, _, _, _ := f.createDatabase("Tasks")
		first := f.rows(db)[0].(map[string]any)["id"].(string)
		backupID := f.backup()
		teamspace := f.page(db)["teamspace_id"]
		// Two rows exist; SQL fills the database to its lowered cap.
		now := timestamp.Now()
		ctx := context.Background()
		tx, err := f.database.Pool().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		databaseID, err := id.Parse(db)
		if err != nil {
			t.Fatal(err)
		}
		databases.LowerRowCap(databaseID, 20)
		for position := 2; position < 20; position++ {
			if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, "+
				"position, creator_id, updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, 'Row', $5, $6, $7, "+
				"$8, $9)", id.New(), f.ws, db, teamspace, position, f.ownerID, f.ownerID, now, now); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		code, body := f.restore(backupID, map[string]any{"kind": "page", "id": first})
		expect(t, "refused", []any{code, body["code"]}, []any{409, "database_row_limit"})
		expect(t, "rows", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM pages WHERE parent_id = $1 "+
			"AND deleted_at IS NULL", db), "20")
	})
}

func TestAFileWhoseBytesAreNowhereIsLeftOutAndCounted(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		pageID := f.createPage("Lossy", nil)
		f.attach(pageID, "pixel.png", png)
		backupID := f.backup()
		ctx := context.Background()
		snapshot, err := f.backups.Verify(ctx, backupID)
		if err != nil {
			t.Fatal(err)
		}
		storageKey := f.scalar("SELECT storage_key FROM attachment_blobs")
		f.exec("UPDATE attachment_blobs SET deleted_at = 1, sha256 = 'deleted:x', storage_key = 'deleted:x'")
		f.removeBlobFile(f.attachments, storageKey)
		// The snapshot is verified now; the cache does not check its files again.
		if _, err := f.backups.VerifiedSnapshot(ctx, backupID); err != nil {
			t.Fatal(err)
		}
		f.removeBlobFile(filepath.Join(snapshot.Path, "attachments"), storageKey)

		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": pageID})
		expect(t, "restored", []any{code, restored["missing_files"]}, []any{201, 1})
		expect(t, "files", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM page_files WHERE page_id = $1",
			restored["id"]), "0")
	})
}

func TestATaskRestoresIntoItsLiveProjectWithStatusLabelsAndFilesByName(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		memberID := testdb.User(t, f.database, "member@example.com")
		testdb.Member(t, f.database, f.ws, memberID, "member")
		now := timestamp.Now()
		bug, other := id.New(), id.New()
		for _, label := range []struct {
			id   id.ID
			name string
		}{{bug, "bug"}, {other, "other"}} {
			f.exec("INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
				"VALUES ($1, $2, $3, $4, '#ff0000', $5, $6)", label.id, f.ws, f.project, label.name, now, now)
		}
		inProgress := f.scalar("SELECT id FROM task_statuses WHERE project_id = $1 AND name = 'In Progress'", f.project)
		taskID := id.New()
		dueAt := int64(1796083200000)
		f.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, description, priority, creator_id, "+
			"due_at, version, created_at, updated_at) VALUES ($1, $2, $3, $4, 'Broken sign-in', 'Steps to reproduce', "+
			"'high', $5, $6, 0, $7, $8)", taskID, f.ws, f.project, inProgress, f.ownerID, dueAt, now, now)
		f.exec("INSERT INTO task_labels (task_id, label_id) VALUES ($1, $2)", taskID, bug)
		f.exec("INSERT INTO task_assignees (task_id, membership_id, user_id) SELECT $1, id, user_id FROM memberships "+
			"WHERE workspace_id = $2", taskID, f.ws)
		staged, err := f.uploads.Stage(ctx, f.ws, f.ownerID, "log.png", bytes.NewReader(png))
		if err != nil {
			t.Fatal(err)
		}
		reference := files.NewAttachmentReferenceFor(taskID, nil)
		if _, err := f.uploads.Finalize(ctx, staged, reference); err != nil {
			t.Fatal(err)
		}
		fileURL := fmt.Sprintf("/api/v1/workspaces/%s/tasks/%s/attachments/%s/download", f.ws, taskID, reference.ID)
		description, _ := json.Marshal([]any{
			map[string]any{"type": "paragraph", "content": []any{map[string]any{"type": "text",
				"text": "Steps to reproduce", "styles": map[string]any{}}}},
			map[string]any{"type": "image", "props": map[string]any{"url": fileURL}},
		})
		f.exec("UPDATE tasks SET description_json = $1, description = $2 WHERE id = $3", string(description),
			"Steps to reproduce\n\n!["+"log.png]("+fileURL+")", taskID)
		backupID := f.backup()
		// After the backup: the member leaves, the label is recreated (new id, same name in another case).
		f.exec("DELETE FROM task_assignees WHERE user_id = $1", memberID)
		f.exec("DELETE FROM memberships WHERE user_id = $1", memberID)
		f.exec("DELETE FROM task_labels")
		f.exec("DELETE FROM labels WHERE id = $1", bug)
		newBug := id.New()
		f.exec("INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'Bug', '#ff0000', $4, $5)", newBug, f.ws, f.project, now, now)

		code, restored := f.restore(backupID, map[string]any{"kind": "task", "id": taskID.String(),
			"include_children": false})
		expect(t, "status", code, 201)
		newID := restored["id"].(string)
		expect(t, "restored", []any{restored["kind"], restored["title"], restored["missing_files"], restored["path"]},
			[]any{"task", "Broken sign-in (restored)", 0, "/tasks/GEN-2"})
		var title, priority, statusID, descriptionText, descriptionJSON string
		var number, due int64
		if err := f.database.Pool().QueryRowContext(ctx, "SELECT title, priority, status_id, description, "+
			"description_json, number, due_at FROM tasks WHERE id = $1", newID).Scan(&title, &priority, &statusID,
			&descriptionText, &descriptionJSON, &number, &due); err != nil {
			t.Fatal(err)
		}
		expect(t, "task", []any{title, priority, statusID, number, due},
			[]any{"Broken sign-in (restored)", "high", inProgress, 2, dueAt})
		referenceID := f.scalar("SELECT id FROM attachment_references WHERE task_id = $1", newID)
		newFileURL := fmt.Sprintf("/api/v1/workspaces/%s/tasks/%s/attachments/%s/download", f.ws, newID, referenceID)
		var blocks []map[string]any
		if err := json.Unmarshal([]byte(descriptionJSON), &blocks); err != nil {
			t.Fatal(err)
		}
		expect(t, "description url", blocks[1]["props"].(map[string]any)["url"], newFileURL)
		if !strings.HasPrefix(descriptionText, "Steps to reproduce") || !strings.Contains(descriptionText, newFileURL) ||
			strings.Contains(descriptionText, taskID.String()) {
			t.Fatalf("description %q", descriptionText)
		}
		expect(t, "labels", f.scalar("SELECT label_id FROM task_labels WHERE task_id = $1", newID), newBug)
		expect(t, "label count", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM task_labels WHERE task_id = $1", newID), "1")
		expect(t, "assignees", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM task_assignees WHERE task_id = $1", newID), "1")
		expect(t, "assignee", f.scalar("SELECT user_id FROM task_assignees WHERE task_id = $1", newID), f.ownerID)
		expect(t, "shared blob", f.scalar("SELECT CAST(COUNT(DISTINCT blob_id) AS TEXT) FROM attachment_references"), "1")
		expect(t, "audit", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM audit_events WHERE "+
			"action = 'backup.item_restored' AND resource_id = $1", newID), "1")
	})
}

func TestATaskWhoseProjectIsGoneIsRefused(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		project := f.insertProject("Temp", "TMP")
		now := timestamp.Now()
		taskID := id.New()
		f.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, version, created_at, "+
			"updated_at) SELECT $1, $2, $3, id, 'Temporary', $4, 0, $5, $6 FROM task_statuses WHERE project_id = $7 "+
			"AND name = 'Todo'", taskID, f.ws, project, f.ownerID, now, now, project)
		backupID := f.backup()
		f.exec("UPDATE projects SET deleted_at = $1 WHERE id = $2", now, project)
		code, problem := f.restore(backupID, map[string]any{"kind": "task", "id": taskID.String()})
		expect(t, "refused", []any{code, problem["code"]}, []any{409, "project_missing"})
		expect(t, "tasks", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM tasks"), "1")
	})
}

// A restore commits every 200 pages or values (spec 9.13): a database of more than two batches restores every
// row once, in order, with its values and its sub-pages.
func TestALargeDatabaseRestoresEveryRowInOrder(t *testing.T) {
	each(t, func(t *testing.T, f *fixture) {
		db, priorityID, _, high := f.createDatabase("Tasks")
		teamspace := f.page(db)["teamspace_id"]
		now := timestamp.Now()
		ctx := context.Background()
		tx, err := f.database.Pool().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		const seeded = 450
		var rows []id.ID
		for i := range seeded {
			row := id.New()
			rows = append(rows, row)
			if _, err := tx.ExecContext(ctx, "INSERT INTO pages (id, workspace_id, parent_id, teamspace_id, title, "+
				"position, creator_id, updated_by, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, "+
				"$9, $10)", row, f.ws, db, teamspace, fmt.Sprintf("Row %03d", i), 1_000_000+i, f.ownerID, f.ownerID,
				now, now); err != nil {
				t.Fatal(err)
			}
			if i%2 == 0 {
				if _, err := tx.ExecContext(ctx, "INSERT INTO page_property_values (page_id, property_id, "+
					"workspace_id, value_json, updated_by, updated_at) VALUES ($1, $2, $3, $4, $5, $6)", row,
					priorityID, f.ws, `"`+high+`"`, f.ownerID, now); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		lastRow := rows[seeded-1].String()
		f.createPage("Notes of the last row", &lastRow)
		backupID := f.backup()
		f.purge(db)

		code, restored := f.restore(backupID, map[string]any{"kind": "page", "id": db})
		expect(t, "status", code, 201)
		copied := restored["id"].(string)
		var newPriority string
		for _, property := range f.ok("GET", f.databaseURI(copied), nil, 200)["properties"].([]any) {
			if property.(map[string]any)["name"] == "Priority" {
				newPriority = property.(map[string]any)["id"].(string)
			}
		}
		var got []string
		body := map[string]any{"limit": 200}
		for {
			page := f.ok("POST", f.databaseURI(copied+"/query"), body, 200)
			for _, row := range page["rows"].([]any) {
				row := row.(map[string]any)
				got = append(got, fmt.Sprint(row["title"], " ", row["values"].(map[string]any)[newPriority] == high))
			}
			next, _ := page["next_cursor"].(string)
			if next == "" {
				break
			}
			body["cursor"] = next
		}
		want := []string{"First true", "Second false"}
		for i := range seeded {
			want = append(want, fmt.Sprintf("Row %03d %v", i, i%2 == 0))
		}
		expect(t, "rows", got, want)
		expect(t, "sub-page", f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM pages WHERE title = 'Notes of the last row' "+
			"AND deleted_at IS NULL"), "1")
	})
}
