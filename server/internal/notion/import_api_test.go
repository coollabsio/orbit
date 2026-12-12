package notion

// Tests of the Notion import API and jobs against a stateful fake Notion
// server (import_api_fake_test.go). The harness runs the scan and import jobs by calling
// RunScan / RunImport directly, and the worker tests run them through a jobs.Worker with the real handlers.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type importHarness struct {
	t           *testing.T
	database    *db.Database
	service     *NotionImportService
	pageFiles   *pagefiles.Store
	fake        *iaFake
	router      *httpx.Router
	workspaceID string
	ownerID     id.ID
	owner       string // the owner's session cookie
}

var iaAppKey = [32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}

// eachImportBackend runs test on SQLite and Postgres with a harness (the database fixture when withDatabases).
func eachImportBackend(t *testing.T, withDatabases bool, test func(t *testing.T, h *importHarness)) {
	testdb.EachBackendNamed(t, "go_d9a_notion_", func(t *testing.T, database *db.Database) {
		test(t, newImportHarness(t, database, withDatabases))
	})
}

func newImportHarness(t *testing.T, database *db.Database, withDatabases bool) *importHarness {
	t.Helper()
	ctx := context.Background()
	fake := serveFake(t, withDatabases)
	limits, err := files.NewUploadLimits(1024*1024, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), limits)
	h := &importHarness{t: t, database: database, fake: fake, pageFiles: pagefiles.NewStore(database, uploads)}
	h.withKey(&iaAppKey)
	owner := testdb.User(t, database, "owner@example.com")
	workspaceID := testdb.Workspace(t, database, owner, "Orbit")
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := teamspaces.InsertDefault(ctx, tx, workspaceID, owner, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	h.workspaceID, h.ownerID, h.owner = workspaceID.String(), owner, iaCookie(testdb.Session(t, database, owner))
	return h
}

// withKey rebuilds the service and the router with this app key.
func (h *importHarness) withKey(appKey *[32]byte) {
	client := DefaultNotionClientConfig()
	client.BaseURL = h.fake.base
	client.RequestsPerSecond = 1000
	client.MaxAttempts = 2
	client.InitialBackoff = 5 * time.Millisecond
	client.MaxBackoff = 20 * time.Millisecond
	client.LoopbackFilePort = h.fake.port()
	h.service = NewNotionImportService(h.database, h.pageFiles,
		NotionImportSettings{Client: client, AppKey: appKey, MaxFileBytes: 1024 * 1024})
	h.router = httpx.NewRouter()
	auth := session.NewAuthenticator(h.database, session.SecureCookies())
	Register(h.router, auth, h.service)
	pages.Register(h.router, auth, pages.NewStore(h.database))
	databases.Register(h.router, auth, databases.NewStore(h.database))
	pagefiles.Register(h.router, auth, h.pageFiles)
}

func iaCookie(token string) string { return "__Host-orbit_session=" + token }

func (h *importHarness) importsURI() string {
	return "/api/v1/workspaces/" + h.workspaceID + "/imports/notion"
}

func (h *importHarness) callRaw(cookie, method, uri string, body any) (int, []byte) {
	h.t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	request := httptest.NewRequest(method, uri, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		request.Header.Set("Cookie", cookie)
	}
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.Bytes()
}

// call decodes the response keeping numbers as their JSON text, so 3 and 3.0 stay apart.
func (h *importHarness) call(cookie, method, uri string, body any) (int, any) {
	h.t.Helper()
	status, raw := h.callRaw(cookie, method, uri, body)
	return status, iaDecode(raw)
}

func iaDecode(raw []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return nil
	}
	return value
}

// iaAt walks value by object keys and array indexes; nil when a step is missing.
func iaAt(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				return nil
			}
			value = object[key]
		case int:
			list, ok := value.([]any)
			if !ok || key >= len(list) {
				return nil
			}
			value = list[key]
		}
	}
	return value
}

func iaText(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// iaSame fails unless value equals the JSON want, numbers compared by their text (3 ≠ 3.0).
func iaSame(t *testing.T, value any, want string, context ...any) {
	t.Helper()
	if got, expected := iaText(value), iaText(iaDecode([]byte(want))); got != expected {
		t.Fatalf("%s\ngot  %s\nwant %s", fmt.Sprint(context...), got, expected)
	}
}

func iaList(value any) []any {
	list, _ := value.([]any)
	return list
}

func iaQuote(text string) string { return iaText(text) }

func (h *importHarness) addMember(email string) (id.ID, string) {
	userID := testdb.User(h.t, h.database, email)
	workspaceID, _ := id.Parse(h.workspaceID)
	testdb.Member(h.t, h.database, workspaceID, userID, "member")
	return userID, iaCookie(testdb.Session(h.t, h.database, userID))
}

// scanned creates an import and runs its scan job directly.
func (h *importHarness) scanned(cookie string) string {
	h.t.Helper()
	status, created := h.call(cookie, "POST", h.importsURI(), obj{"token": iaToken})
	if status != http.StatusCreated || iaAt(created, "status") != "scanning" {
		h.t.Fatalf("create %d %s", status, iaText(created))
	}
	importID := iaAt(created, "id").(string)
	if err := h.service.RunScan(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	return importID
}

func (h *importHarness) start(cookie, importID string, body any) (int, any) {
	h.t.Helper()
	return h.call(cookie, "POST", h.importsURI()+"/"+importID+"/start", body)
}

// runImport runs the import's job as the worker does: the job row shows it running meanwhile.
func (h *importHarness) runImport(importID string) {
	h.t.Helper()
	setState := func(from, to string) {
		h.exec("UPDATE jobs SET state = $1 WHERE kind = 'notion.import' AND state = $2 AND payload_json LIKE $3",
			to, from, "%"+importID+"%")
	}
	setState("queued", "running")
	if err := h.service.RunImport(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	setState("running", "succeeded")
}

// interruptedImport runs the import job with a context that a shutdown ends during the request counted under
// key; the run must fail (the job is retried).
func (h *importHarness) interruptedImport(importID, key string, lastAttempt bool) {
	h.t.Helper()
	ctx, shutdown := context.WithCancel(context.Background())
	defer shutdown()
	h.fake.onChildren(key, shutdown)
	if err := h.service.RunImport(ctx, id.MustParse(importID), JobRun{LastAttempt: lastAttempt}); err == nil {
		h.t.Fatal("an interrupted import run succeeded")
	}
}

func (h *importHarness) detail(cookie, importID string) any {
	h.t.Helper()
	status, view := h.call(cookie, "GET", h.importsURI()+"/"+importID, nil)
	if status != http.StatusOK {
		h.t.Fatalf("detail %d %s", status, iaText(view))
	}
	return view
}

// detailWithTree is the detail with ?include=tree (the chooser's one-off request).
func (h *importHarness) detailWithTree(cookie, importID string) any {
	h.t.Helper()
	status, view := h.call(cookie, "GET", h.importsURI()+"/"+importID+"?include=tree", nil)
	if status != http.StatusOK {
		h.t.Fatalf("detail %d %s", status, iaText(view))
	}
	return view
}

func (h *importHarness) exec(query string, args ...any) {
	h.t.Helper()
	if _, err := h.database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		h.t.Fatal(err)
	}
}

func (h *importHarness) scalar(query string, args ...any) int64 {
	h.t.Helper()
	var value int64
	if err := h.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatal(err)
	}
	return value
}

func (h *importHarness) strings(query string, args ...any) []string {
	h.t.Helper()
	rows, err := h.database.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			h.t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatal(err)
	}
	return values
}

func (h *importHarness) tokenStored(importID string) bool {
	return h.scalar("SELECT COUNT(*) FROM notion_imports WHERE id = $1 AND token_ciphertext IS NOT NULL",
		importID) == 1
}

func (h *importHarness) page(cookie, pageID string) (int, any) {
	h.t.Helper()
	return h.call(cookie, "GET", "/api/v1/workspaces/"+h.workspaceID+"/pages/"+pageID, nil)
}

// orbitID is the Orbit page id of an imported Notion page.
func (h *importHarness) orbitID(importID, notionID string) string {
	h.t.Helper()
	ids := h.strings("SELECT page_id FROM notion_import_items WHERE import_id = $1 AND notion_id = $2",
		importID, notionID)
	if len(ids) != 1 {
		h.t.Fatalf("no page for %s: %v", notionID, ids)
	}
	return ids[0]
}

func (h *importHarness) pageCount() int64 {
	return h.scalar("SELECT COUNT(*) FROM pages WHERE deleted_at IS NULL")
}

func (h *importHarness) pageDeletedAudits() int64 {
	return h.scalar("SELECT COUNT(*) FROM audit_events WHERE action = 'page.deleted'")
}

// databaseDetail is GET …/databases/{id} as the owner, with its rows (POST …/query; the tests hold fewer than
// 200) as "rows".
func (h *importHarness) databaseDetail(database string) any {
	h.t.Helper()
	uri := "/api/v1/workspaces/" + h.workspaceID + "/databases/" + database
	status, detail := h.call(h.owner, "GET", uri, nil)
	if status != http.StatusOK {
		h.t.Fatalf("database %d %s", status, iaText(detail))
	}
	status, page := h.call(h.owner, "POST", uri+"/query", map[string]any{"limit": 200})
	if status != http.StatusOK {
		h.t.Fatalf("database rows %d %s", status, iaText(page))
	}
	detail.(map[string]any)["rows"] = iaAt(page, "rows")
	return detail
}

func (h *importHarness) childrenTitles(parent string) []string {
	return h.strings("SELECT title FROM pages WHERE parent_id = $1 ORDER BY position, id", parent)
}

func (h *importHarness) pageFilesOf(pageID string) int64 {
	return h.scalar("SELECT COUNT(*) FROM page_files WHERE page_id = $1", pageID)
}

// worker runs the scan and import jobs as register_jobs does, until the test ends.
func (h *importHarness) worker() {
	h.t.Helper()
	config, err := jobs.NewWorkerConfig(2)
	if err != nil {
		h.t.Fatal(err)
	}
	worker := jobs.NewWorker(jobs.NewJobStore(h.database), config.WithPollInterval(10*time.Millisecond))
	if err := worker.WithHandler(ScanJobKind(), h.service.ScanHandler()); err != nil {
		h.t.Fatal(err)
	}
	if err := worker.WithHandler(ImportJobKind(), h.service.ImportHandler()); err != nil {
		h.t.Fatal(err)
	}
	ctx, shutdown := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	h.t.Cleanup(func() {
		shutdown()
		if err := <-done; err != nil {
			h.t.Errorf("worker: %v", err)
		}
	})
}

func (h *importHarness) waitFor(importID, status string) {
	h.t.Helper()
	for range 500 {
		if iaAt(h.detail(h.owner, importID), "status") == status {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatalf("import %s never reached %s", importID, status)
}

func iaExpect(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func iaStatus(t *testing.T, got, want int, body any) {
	t.Helper()
	if got != want {
		t.Fatalf("status %d, want %d: %s", got, want, iaText(body))
	}
}

func iaStrings(t *testing.T, got []string, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestImportCreateValidatesTokenAndRequiresAppKey(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		status, problem := h.call(h.owner, "POST", h.importsURI(), obj{"token": "ntn_wrong"})
		iaStatus(t, status, http.StatusUnprocessableEntity, problem)
		iaSame(t, iaAt(problem, "code"), `"notion_token_invalid"`)
		status, problem = h.call(h.owner, "POST", h.importsURI(), obj{"token": "has space"})
		iaStatus(t, status, http.StatusUnprocessableEntity, problem)
		iaSame(t, iaAt(problem, "code"), `"notion_token_invalid"`)
		status, problem = h.call("", "POST", h.importsURI(), obj{"token": iaToken})
		iaStatus(t, status, http.StatusUnauthorized, problem)

		h.withKey(nil)
		status, problem = h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		iaStatus(t, status, http.StatusConflict, problem)
		iaSame(t, iaAt(problem, "code"), `"app_key_missing"`)
	})
}

func TestImportScanBuildsTheTreeAndNeverExposesTheToken(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		status, raw := h.callRaw(h.owner, "GET", h.importsURI()+"/"+importID+"?include=tree", nil)
		iaStatus(t, status, http.StatusOK, string(raw))
		iaExpect(t, !strings.Contains(string(raw), iaToken) && !strings.Contains(string(raw), "token"),
			"the detail shows the token: %s", raw)
		view := iaDecode(raw)
		iaSame(t, iaAt(view, "status"), `"ready"`)
		iaSame(t, iaAt(view, "notion_workspace_name"), `"Acme Notion"`)
		iaExpect(t, h.tokenStored(importID), "the token is gone")
		nodes := iaList(iaAt(view, "tree", "nodes"))
		var summary []any
		for _, node := range nodes {
			summary = append(summary, []any{iaAt(node, "title"), iaAt(node, "kind"), iaAt(node, "parent_id"),
				iaAt(node, "child_count")})
		}
		// Nested pages, block parents, a database with rows, and an orphan at the root.
		iaSame(t, summary, `[["Handbook","page",null,2],["Alpha","page","`+iaHandbook+`",1],
			["In toggle","page","`+iaAlpha+`",0],["Beta","page","`+iaHandbook+`",1],
			["Tasks","database","`+iaBeta+`",2],["Row one","page","`+iaDatabase+`",0],
			["Row two","page","`+iaDatabase+`",0],["Orphan","page",null,0]]`, "tree")
		iaSame(t, iaAt(nodes, 0, "icon"), `"📘"`)
		iaSame(t, iaAt(nodes, 4, "icon"), `"✅"`)
		iaSame(t, iaAt(view, "tree", "truncated"), `false`)

		status, list := h.call(h.owner, "GET", h.importsURI(), nil)
		iaStatus(t, status, http.StatusOK, list)
		iaExpect(t, len(iaList(iaAt(list, "items"))) == 1, "list %s", iaText(list))
		iaSame(t, iaAt(list, "items", 0, "tree"), `null`)
	})
}

func TestImportDetailLeavesTheTreeOutUnlessAsked(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)

		// Polling gets the light detail: status and progress, no tree.
		light := h.detail(h.owner, importID)
		iaSame(t, iaAt(light, "status"), `"ready"`)
		iaSame(t, iaAt(light, "tree"), `null`)

		full := h.detailWithTree(h.owner, importID)
		iaSame(t, iaAt(full, "status"), `"ready"`)
		iaExpect(t, len(iaList(iaAt(full, "tree", "nodes"))) == 8, "nodes %s", iaText(iaAt(full, "tree")))
		iaSame(t, iaAt(full, "tree", "truncated"), `false`)
		full.(map[string]any)["tree"] = nil
		iaSame(t, full, iaText(light), "only the tree differs")

		// Unknown include values are rejected instead of silently ignored.
		for _, query := range []string{"include=trees", "include_tree=true"} {
			status, problem := h.call(h.owner, "GET", h.importsURI()+"/"+importID+"?"+query, nil)
			iaStatus(t, status, http.StatusBadRequest, problem)
			iaSame(t, iaAt(problem, "code"), `"invalid_request"`, query)
		}

		// Another member cannot see it with the flag either.
		_, member := h.addMember("member@example.com")
		status, body := h.call(member, "GET", h.importsURI()+"/"+importID+"?include=tree", nil)
		iaStatus(t, status, http.StatusNotFound, body)
	})
}

func TestImportAllCreatesPagesWithContentFilesLinksAndOrder(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		status, view := h.start(h.owner, importID, obj{"selection": obj{"all": true}, "destination": obj{}})
		iaStatus(t, status, http.StatusOK, view)
		iaSame(t, iaAt(view, "status"), `"queued"`)
		iaSame(t, iaAt(view, "progress", "total"), `8`)
		h.runImport(importID)

		view = h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`, iaText(view))
		iaSame(t, iaAt(view, "progress"), `{"total": 8, "done": 8, "failed": 0}`)
		iaExpect(t, !h.tokenStored(importID), "the token is deleted at the end")
		iaSame(t, iaAt(view, "destination", "private"), `false`)
		_, isString := iaAt(view, "destination", "teamspace_id").(string)
		iaExpect(t, isString, "destination %s", iaText(iaAt(view, "destination")))

		handbook, orphan := h.orbitID(importID, iaHandbook), h.orbitID(importID, iaOrphan)
		iaSame(t, iaAt(view, "root_page_ids"), iaText([]string{handbook, orphan}))
		iaExpect(t, h.pageCount() == 8, "pages %d", h.pageCount())

		// Child order follows the child_page blocks (Beta first), not creation time.
		iaStrings(t, h.childrenTitles(handbook), "Beta", "Alpha")
		alpha := h.orbitID(importID, iaAlpha)
		iaStrings(t, h.childrenTitles(alpha), "In toggle")
		tasks := h.orbitID(importID, iaDatabase)
		iaStrings(t, h.childrenTitles(tasks), "Row one", "Row two")

		status, page := h.page(h.owner, handbook)
		iaStatus(t, status, http.StatusOK, page)
		iaSame(t, iaAt(page, "title"), `"Handbook"`)
		iaSame(t, iaAt(page, "icon"), `"📘"`)
		_, isString = iaAt(page, "teamspace_id").(string)
		iaExpect(t, isString, "teamspace_id %v", iaAt(page, "teamspace_id"))
		filesPrefix := "/api/v1/workspaces/" + h.workspaceID + "/pages/" + handbook + "/files/"
		cover, _ := iaAt(page, "cover_url").(string)
		iaExpect(t, strings.HasPrefix(cover, filesPrefix), "cover %q", cover)
		content := iaList(iaAt(page, "content"))
		var types []string
		for _, block := range content {
			types = append(types, iaAt(block, "type").(string))
		}
		iaStrings(t, types, "paragraph", "page", "page", "image", "paragraph")
		beta := h.orbitID(importID, iaBeta)
		iaSame(t, iaAt(content, 1, "props", "pageId"), iaQuote(beta))
		iaSame(t, iaAt(content, 2, "props", "pageId"), iaQuote(alpha))
		imageURL, _ := iaAt(content, 3, "props", "url").(string)
		iaExpect(t, strings.HasPrefix(imageURL, filesPrefix), "image %q", imageURL)
		iaExpect(t, strings.Contains(iaText(content[4]), "https://www.notion.so/"),
			"links outside the import stay Notion links: %s", iaText(content[4]))

		status, bytes := h.callRaw(h.owner, "GET", imageURL, nil)
		iaStatus(t, status, http.StatusOK, string(bytes))
		iaExpect(t, string(bytes) == string(iaPNG), "image bytes %q", bytes)

		_, alphaPage := h.page(h.owner, alpha)
		iaExpect(t, strings.Contains(iaText(iaAt(alphaPage, "content")), "/docs/"+handbook),
			"page mentions are rewritten: %s", iaText(iaAt(alphaPage, "content")))

		_, tasksPage := h.page(h.owner, tasks)
		iaSame(t, iaAt(tasksPage, "title"), `"Tasks"`)
		iaSame(t, iaAt(tasksPage, "kind"), `"database"`)
		database := h.databaseDetail(tasks)
		rowOne := h.orbitID(importID, iaRowOne)
		var rows []string
		for _, row := range iaList(iaAt(database, "rows")) {
			rows = append(rows, iaAt(row, "id").(string))
		}
		iaStrings(t, rows, rowOne, h.orbitID(importID, iaRowTwo))
		statusProperty := iaAt(database, "properties", 1)
		iaSame(t, iaAt(statusProperty, "name"), `"Status"`)
		done := iaAt(statusProperty, "config", "options", 0, "id")
		iaSame(t, iaAt(database, "rows", 0, "values", iaAt(statusProperty, "id").(string)), iaText(done))
		_, betaPage := h.page(h.owner, beta)
		iaSame(t, iaAt(betaPage, "content", 0, "type"), `"database"`)
		// The inline database block shows the database's own views.
		iaSame(t, iaAt(betaPage, "content", 0, "props"), `{"databaseId": `+iaQuote(tasks)+`, "linkId": ""}`)
		_, rowPage := h.page(h.owner, rowOne)
		// The values live in the database, not in a table on the row page.
		iaSame(t, iaAt(rowPage, "content", 0, "type"), `"paragraph"`)

		report := iaAt(view, "report")
		iaSame(t, iaAt(report, "databases_imported"), `1`)
		iaSame(t, iaAt(report, "files_imported"), `2`)
		iaSame(t, iaAt(report, "missing_files"), `0`)
		unresolved, _ := iaAt(report, "unresolved_page_links").(json.Number).Int64()
		iaExpect(t, unresolved >= 1, "unresolved_page_links %d", unresolved)
		iaSame(t, iaAt(report, "failures"), `[]`)
		iaSame(t, iaAt(report, "previously_imported"), `0`)

		// A second import of the same pages creates copies and reports them.
		second := h.scanned(h.owner)
		status, started := h.start(h.owner, second, obj{"selection": obj{"notion_ids": []string{iaOrphan}}})
		iaStatus(t, status, http.StatusOK, started)
		iaSame(t, iaAt(started, "report", "previously_imported"), `1`)
	})
}

func TestImportSubsetImportsSelectedPagesWithDescendantsIntoPrivateSpace(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		_, member := h.addMember("member@example.com")
		importID := h.scanned(member)
		status, view := h.start(member, importID, obj{
			"selection":   obj{"notion_ids": []string{strings.ReplaceAll(iaBeta, "-", "")}},
			"destination": obj{"private": true}})
		iaStatus(t, status, http.StatusOK, view)
		iaSame(t, iaAt(view, "progress", "total"), `4`)
		h.runImport(importID)
		view = h.detail(member, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`)
		iaSame(t, iaAt(view, "destination", "private"), `true`)
		beta := h.orbitID(importID, iaBeta)
		iaSame(t, iaAt(view, "root_page_ids"), iaText([]string{beta}))
		iaStrings(t, h.strings("SELECT title FROM pages ORDER BY created_at, id"), "Beta", "Tasks", "Row one",
			"Row two")

		status, page := h.page(member, beta)
		iaStatus(t, status, http.StatusOK, page)
		iaSame(t, iaAt(page, "private"), `true`)
		status, page = h.page(h.owner, beta)
		// Another member cannot see a private import.
		iaStatus(t, status, http.StatusNotFound, page)
	})
}

func TestImportsAreVisibleOnlyToTheirCreator(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		_, member := h.addMember("member@example.com")
		importID := h.scanned(member)
		detail := h.importsURI() + "/" + importID
		status, problem := h.call(h.owner, "GET", detail, nil)
		// Not even the workspace owner.
		iaStatus(t, status, http.StatusNotFound, problem)
		iaSame(t, iaAt(problem, "code"), `"notion_import_not_found"`)
		status, problem = h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		iaStatus(t, status, http.StatusNotFound, problem)
		status, problem = h.call(h.owner, "POST", detail+"/cancel", nil)
		iaStatus(t, status, http.StatusNotFound, problem)
		_, list := h.call(h.owner, "GET", h.importsURI(), nil)
		iaSame(t, iaAt(list, "items"), `[]`)
		status, problem = h.call(member, "GET", "/api/v1/workspaces/not-an-id/imports/notion", nil)
		iaStatus(t, status, http.StatusNotFound, problem)
		iaSame(t, iaAt(h.detail(member, importID), "status"), `"ready"`)
	})
}

func TestImportStartValidatesSelectionDestinationAndState(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		_, member := h.addMember("member@example.com")
		importID := h.scanned(h.owner)

		status, problem := h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		// A new scan replaces an unstarted one.
		iaStatus(t, status, http.StatusCreated, problem)
		iaSame(t, iaAt(h.detail(h.owner, importID), "status"), `"cancelled"`)
		iaExpect(t, !h.tokenStored(importID), "the replaced scan keeps its token")
		status, problem = h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		// One active import per member.
		iaStatus(t, status, http.StatusConflict, problem)
		iaSame(t, iaAt(problem, "code"), `"import_in_progress"`)
		active := h.strings("SELECT id FROM notion_imports WHERE status = 'scanning'")[0]
		if err := h.service.RunScan(context.Background(), id.MustParse(active), JobRun{}); err != nil {
			t.Fatal(err)
		}

		for _, c := range []struct {
			body   obj
			status int
			code   string
		}{
			{obj{"selection": obj{"notion_ids": []string{"a0000000-0000-4000-8000-000000000999"}}}, 422,
				"validation_failed"},
			{obj{"selection": obj{"notion_ids": []string{}}}, 422, "validation_failed"},
			{obj{"selection": obj{"all": true, "notion_ids": []string{iaHandbook}}}, 422, "validation_failed"},
			{obj{"selection": obj{"all": true}, "destination": obj{"private": true,
				"teamspace_id": id.New().String()}}, 422, "validation_failed"},
			{obj{"selection": obj{"all": true}, "destination": obj{"teamspace_id": id.New().String()}}, 404,
				"teamspace_not_found"},
			{obj{"selection": obj{"all": true}, "destination": obj{"parent_page_id": id.New().String()}}, 404,
				"page_not_found"},
		} {
			status, problem := h.start(h.owner, active, c.body)
			iaExpect(t, status == c.status, "%s: %d %s", iaText(c.body), status, iaText(problem))
			iaSame(t, iaAt(problem, "code"), iaQuote(c.code), iaText(c.body))
		}

		// Another member's private page is not a valid destination.
		status, privatePage := h.call(member, "POST", "/api/v1/workspaces/"+h.workspaceID+"/pages",
			obj{"title": "Mine", "private": true})
		iaStatus(t, status, http.StatusCreated, privatePage)
		status, problem = h.start(h.owner, active, obj{"selection": obj{"all": true},
			"destination": obj{"parent_page_id": iaAt(privatePage, "id")}})
		iaStatus(t, status, http.StatusNotFound, problem)
		iaSame(t, iaAt(problem, "code"), `"page_not_found"`)

		// Under an own page: roots become its sub-pages.
		_, parent := h.call(h.owner, "POST", "/api/v1/workspaces/"+h.workspaceID+"/pages", obj{"title": "Imported"})
		parentID := iaAt(parent, "id").(string)
		status, started := h.start(h.owner, active, obj{"selection": obj{"notion_ids": []string{iaOrphan}},
			"destination": obj{"parent_page_id": parentID}})
		iaStatus(t, status, http.StatusOK, started)
		iaSame(t, iaAt(started, "destination", "parent_page_id"), iaQuote(parentID))
		status, problem = h.start(h.owner, active, obj{"selection": obj{"all": true}})
		iaStatus(t, status, http.StatusConflict, problem)
		iaSame(t, iaAt(problem, "code"), `"notion_import_state_conflict"`)
		h.runImport(active)
		iaStrings(t, h.childrenTitles(parentID), "Orphan")
	})
}

func TestImportCancelStopsARunningImportAndDeletesTheToken(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		status, view := h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		iaStatus(t, status, http.StatusOK, view)
		workspaceID := id.MustParse(h.workspaceID)
		h.fake.onChildren(iaHandbook, func() {
			if _, err := h.service.Cancel(context.Background(), workspaceID, h.ownerID,
				id.MustParse(importID)); err != nil {
				t.Error(err)
			}
		})
		h.runImport(importID)
		view = h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"cancelled"`)
		iaSame(t, iaAt(view, "progress", "done"), `1`, "the page in flight finishes, then the import stops")
		iaExpect(t, !h.tokenStored(importID), "the token stays")
		iaExpect(t, h.fake.hitsOf(iaAlpha) == 0, "Alpha was fetched")
		// Only the filled Handbook stays; the 7 empty pages pass 1 created go to the trash.
		iaExpect(t, h.pageCount() == 1, "pages %d", h.pageCount())
		iaSame(t, iaAt(view, "report", "unfilled_pages_trashed"), `7`)
		iaExpect(t, len(iaList(iaAt(view, "root_page_ids"))) == 1, "roots %s", iaText(iaAt(view, "root_page_ids")))
		status, page := h.page(h.owner, h.orbitID(importID, iaHandbook))
		iaStatus(t, status, http.StatusOK, page)
		iaExpect(t, h.pageDeletedAudits() == 3, "audits %d, want 3 (Alpha, Beta, Orphan)", h.pageDeletedAudits())
		status, problem := h.call(h.owner, "POST", h.importsURI()+"/"+importID+"/cancel", nil)
		iaStatus(t, status, http.StatusConflict, problem)
		iaSame(t, iaAt(problem, "code"), `"notion_import_state_conflict"`)

		// Cancel before the job runs: nothing is created.
		other := h.scanned(h.owner)
		pages := h.pageCount()
		h.start(h.owner, other, obj{"selection": obj{"all": true}})
		status, cancelled := h.call(h.owner, "POST", h.importsURI()+"/"+other+"/cancel", nil)
		iaStatus(t, status, http.StatusOK, cancelled)
		iaSame(t, iaAt(cancelled, "status"), `"cancelled"`)
		h.runImport(other)
		iaExpect(t, h.pageCount() == pages, "pages %d, want %d", h.pageCount(), pages)
		iaSame(t, iaAt(h.detail(h.owner, other), "report", "unfilled_pages_trashed"), `0`)
	})
}

func TestImportCancellingAnImportWaitingForARetryTrashesItsUnfilledPagesAtOnce(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		h.interruptedImport(importID, iaBeta, false)
		iaExpect(t, h.pageCount() == 8, "pages %d", h.pageCount())
		// A member moves one of their pages under an unfilled page: that subtree is kept.
		orphan := h.orbitID(importID, iaOrphan)
		status, own := h.call(h.owner, "POST", "/api/v1/workspaces/"+h.workspaceID+"/pages",
			obj{"parent_id": orphan, "title": "Mine"})
		iaStatus(t, status, http.StatusCreated, own)

		status, view := h.call(h.owner, "POST", h.importsURI()+"/"+importID+"/cancel", nil)
		iaStatus(t, status, http.StatusOK, view)
		iaSame(t, iaAt(view, "status"), `"cancelled"`)
		iaSame(t, iaAt(view, "report", "unfilled_pages_trashed"), `3`,
			"Tasks and its two rows; Orphan holds a page of the member")
		// Handbook, Alpha, In toggle, Beta (filled), Orphan and Mine stay.
		iaExpect(t, h.pageCount() == 6, "pages %d", h.pageCount())
		status, page := h.page(h.owner, orphan)
		iaStatus(t, status, http.StatusOK, page)

		// The job runs again later, sees the cancellation and changes nothing.
		h.runImport(importID)
		iaExpect(t, h.pageCount() == 6, "pages %d", h.pageCount())
		iaSame(t, iaAt(h.detail(h.owner, importID), "report", "unfilled_pages_trashed"), `3`)
	})
}

func TestImportResumesAfterACrashWithoutDuplicates(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		// A shutdown leaves the job to be retried.
		h.interruptedImport(importID, iaBeta, false)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"importing"`)
		iaSame(t, iaAt(view, "progress", "done"), `4`, "Handbook, Alpha, In toggle and Beta are done")
		iaExpect(t, h.tokenStored(importID), "the token is gone")
		iaExpect(t, h.pageCount() == 8, "pages %d", h.pageCount())

		// A crash between creating a page and recording it: the page exists, the item is pending.
		h.exec("UPDATE notion_import_items SET status = 'pending' WHERE import_id = $1 AND notion_id = $2",
			importID, iaOrphan)

		h.runImport(importID)
		view = h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`)
		iaSame(t, iaAt(view, "progress"), `{"total": 8, "done": 8, "failed": 0}`)
		iaExpect(t, h.pageCount() == 8, "no page is created twice: %d", h.pageCount())
		iaExpect(t, h.fake.hitsOf(iaHandbook) == 1, "finished pages are not fetched again: %d",
			h.fake.hitsOf(iaHandbook))
		iaExpect(t, h.fake.hitsOf(iaOrphan) == 1, "Orphan fetched %d times", h.fake.hitsOf(iaOrphan))
		iaExpect(t, !h.tokenStored(importID), "the token stays")
	})
}

func TestImportARevokedTokenFailsTheImportAndPageErrorsAreReported(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		// A page that disappeared from Notion is recorded; the import continues.
		h.exec("UPDATE notion_import_items SET notion_id = $1 WHERE import_id = $2 AND notion_id = $3",
			"f0000000-0000-4000-8000-000000000001", importID, iaOrphan)
		h.runImport(importID)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`)
		iaSame(t, iaAt(view, "progress", "failed"), `1`)
		iaSame(t, iaAt(view, "report", "failures", 0, "title"), `"Orphan"`)

		second := h.scanned(h.owner)
		h.start(h.owner, second, obj{"selection": obj{"all": true}})
		before := h.pageCount()
		h.fake.revoked.Store(true)
		h.runImport(second)
		view = h.detail(h.owner, second)
		iaSame(t, iaAt(view, "status"), `"failed"`)
		message, _ := iaAt(view, "error").(string)
		iaExpect(t, strings.Contains(message, "revoked"), "error %q", message)
		iaExpect(t, !h.tokenStored(second), "the token stays")
		// Pass 1 stops at the database (it reads Notion); the 4 pages it created before are empty and go to the
		// trash, the first import's stay.
		iaSame(t, iaAt(view, "report", "unfilled_pages_trashed"), `4`)
		iaSame(t, iaAt(view, "root_page_ids"), `[]`)
		iaExpect(t, h.pageCount() == before, "pages %d, want %d", h.pageCount(), before)
		status, trash := h.call(h.owner, "GET", "/api/v1/workspaces/"+h.workspaceID+"/pages/trash", nil)
		iaStatus(t, status, http.StatusOK, trash)
		iaExpect(t, len(iaList(iaAt(trash, "items"))) == 1,
			"one trash entry per top-level page (Handbook; Orphan was not created): %s", iaText(trash))
	})
}

func TestImportUnstartedScansExpireAfterADay(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.exec("UPDATE notion_imports SET updated_at = $1 WHERE id = $2",
			timestamp.Now().Int64()-25*60*60*1000, importID)
		iaSame(t, iaAt(h.detail(h.owner, importID), "status"), `"expired"`)
		iaExpect(t, !h.tokenStored(importID), "the token stays")
		status, problem := h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		iaStatus(t, status, http.StatusConflict, problem)
	})
}

func TestImportJobsScanAndImportThroughTheWorker(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		h.worker()
		status, created := h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		iaStatus(t, status, http.StatusCreated, created)
		importID := iaAt(created, "id").(string)
		h.waitFor(importID, "ready")
		payload := h.strings("SELECT payload_json FROM jobs WHERE kind = 'notion.scan'")[0]
		iaExpect(t, !strings.Contains(payload, iaToken), "job payloads carry only the import id: %s", payload)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		h.waitFor(importID, "completed")
		iaExpect(t, h.pageCount() == 8, "pages %d", h.pageCount())
	})
}

func TestImportScanStopsListingAtTheCapAndMarksTheTreeTruncated(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		h.fake.endless.Store(true)
		importID := h.scanned(h.owner)
		view := h.detailWithTree(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"ready"`)
		iaSame(t, iaAt(view, "tree", "truncated"), `true`)
		iaExpect(t, len(iaList(iaAt(view, "tree", "nodes"))) == 5000, "nodes %d",
			len(iaList(iaAt(view, "tree", "nodes"))))
		iaExpect(t, h.fake.hitsOf("search") == 55,
			"listing stops at 5,500 results instead of following the cursor forever: %d", h.fake.hitsOf("search"))
	})
}

func TestImportCancellingAScanStopsItsListingPromptly(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		h.fake.endless.Store(true)
		status, created := h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		iaStatus(t, status, http.StatusCreated, created)
		importID := iaAt(created, "id").(string)
		workspaceID := id.MustParse(h.workspaceID)
		h.fake.onChildren("search:3", func() {
			if _, err := h.service.Cancel(context.Background(), workspaceID, h.ownerID,
				id.MustParse(importID)); err != nil {
				t.Error(err)
			}
		})
		if err := h.service.RunScan(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
			t.Fatal(err)
		}
		iaExpect(t, h.fake.hitsOf("search") == 4, "no request after the cancel: %d", h.fake.hitsOf("search"))
		view := h.detailWithTree(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"cancelled"`)
		iaSame(t, iaAt(view, "tree"), `null`)
		iaExpect(t, !h.tokenStored(importID), "the token stays")

		// A shutdown mid-scan leaves the scan to resume.
		_, second := h.call(h.owner, "POST", h.importsURI(), obj{"token": iaToken})
		secondID := iaAt(second, "id").(string)
		ctx, shutdown := context.WithCancel(context.Background())
		defer shutdown()
		h.fake.onChildren("search:2", shutdown)
		iaExpect(t, h.service.RunScan(ctx, id.MustParse(secondID), JobRun{LastAttempt: true}) != nil,
			"an interrupted scan succeeded")
		iaSame(t, iaAt(h.detail(h.owner, secondID), "status"), `"scanning"`)
		iaExpect(t, h.tokenStored(secondID), "the token is gone")
	})
}

func TestImportAShutdownOnTheLastAttemptDoesNotFailTheImport(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		h.interruptedImport(importID, iaAlpha, true)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"importing"`)
		iaSame(t, iaAt(view, "progress", "done"), `2`)
		iaExpect(t, h.tokenStored(importID), "the token is gone")
		h.runImport(importID)
		iaSame(t, iaAt(h.detail(h.owner, importID), "status"), `"completed"`)
	})
}

func TestImportADeadImportJobFailsTheImportAndDeletesTheTokenAtOnce(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		// Pages exist, some filled; then the job's lease expires on its final attempt (a crash).
		h.interruptedImport(importID, iaBeta, false)
		h.exec("UPDATE jobs SET state = 'succeeded' WHERE kind = 'notion.scan'")
		h.exec("UPDATE jobs SET state = 'dead', dead_at = 1 WHERE kind = 'notion.import'")
		iaExpect(t, h.tokenStored(importID), "the token is gone")

		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"failed"`)
		iaExpect(t, !h.tokenStored(importID), "the token stays")
		iaSame(t, iaAt(view, "report", "unfilled_pages_trashed"), `4`, "Tasks, its rows and Orphan")
		iaExpect(t, h.pageCount() == 4, "pages %d", h.pageCount())
	})
}

func TestImportAnExhaustedJobFailsTheImportWhenItsLastAttemptEnds(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		// Four attempts are already spent; Notion is down for the fifth.
		h.exec("UPDATE jobs SET attempt_count = 4 WHERE kind = 'notion.import'")
		h.fake.unavail.Store(true)
		h.worker()
		h.waitFor(importID, "failed")
		iaExpect(t, !h.tokenStored(importID), "the token stays")
		view := h.detail(h.owner, importID)
		message, _ := iaAt(view, "error").(string)
		iaExpect(t, strings.Contains(message, "503"), "%s", iaText(view))
		// The handler fails the import before it returns; the worker records the dead job after.
		live := int64(-1)
		for range 500 {
			live = h.scalar("SELECT COUNT(*) FROM jobs WHERE kind = 'notion.import' AND state IN ('queued', 'running')")
			if live == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		iaExpect(t, live == 0, "live jobs %d", live)
	})
}

func TestImportARetriedPageDoesNotAttachItsFilesTwice(t *testing.T) {
	eachImportBackend(t, false, func(t *testing.T, h *importHarness) {
		importID := h.scanned(h.owner)
		h.start(h.owner, importID, obj{"selection": obj{"all": true}})
		h.interruptedImport(importID, iaAlpha, false)
		handbook := h.orbitID(importID, iaHandbook)
		iaExpect(t, h.pageFilesOf(handbook) == 2, "cover and image: %d", h.pageFilesOf(handbook))
		// A crash after Handbook's files were attached but before it was marked done.
		h.exec("UPDATE notion_import_items SET status = 'created' WHERE import_id = $1 AND notion_id = $2",
			importID, iaHandbook)

		h.runImport(importID)
		view := h.detail(h.owner, importID)
		iaSame(t, iaAt(view, "status"), `"completed"`)
		iaExpect(t, h.fake.hitsOf(iaHandbook) == 2, "Handbook was filled again: %d", h.fake.hitsOf(iaHandbook))
		iaExpect(t, h.pageFilesOf(handbook) == 2, "its files were reused: %d", h.pageFilesOf(handbook))
		iaSame(t, iaAt(view, "report", "files_imported"), `2`)
		_, page := h.page(h.owner, handbook)
		image, _ := iaAt(page, "content", 3, "props", "url").(string)
		status, body := h.callRaw(h.owner, "GET", image, nil)
		iaStatus(t, status, http.StatusOK, string(body))
	})
}
