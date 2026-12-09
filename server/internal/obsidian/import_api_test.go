package obsidian

// Obsidian import API tests: upload a vault zip, scan it, import it into Docs. The harness runs the jobs by calling RunScan / RunImport directly; the worker test runs them through a
// jobs.Worker with the real handlers. testdata/vault is the test vault (wikilinks with alias and heading,
// an embedded image, frontmatter, a callout, a comment, a highlight, a folder note, a nested folder).

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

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

type obj = map[string]any

type harness struct {
	t           *testing.T
	database    *db.Database
	service     *ObsidianImportService
	router      *httpx.Router
	root        string
	workspaceID string
	ownerID     id.ID
	owner       string
}

func eachBackend(t *testing.T, test func(t *testing.T, h *harness)) {
	testdb.EachBackendNamed(t, "go_d9a_obs_", func(t *testing.T, database *db.Database) {
		test(t, newHarness(t, database))
	})
}

func newHarness(t *testing.T, database *db.Database) *harness {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	limits, err := files.NewUploadLimits(1024*1024, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(filepath.Join(root, "attachments")),
		files.NewAttachmentMutationCoordinator(), limits)
	service := NewObsidianImportService(database, pagefiles.NewStore(database, uploads), files.NewObjectStorage(),
		filepath.Join(root, "backups"), ObsidianImportSettings{MaxArchiveBytes: 64 * 1024, MaxFileBytes: 1024 * 1024})
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	Register(router, auth, service)
	pages.Register(router, auth, pages.NewStore(database))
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
	return &harness{t: t, database: database, service: service, router: router, root: root,
		workspaceID: workspaceID.String(), ownerID: owner, owner: cookie(testdb.Session(t, database, owner))}
}

func cookie(token string) string { return "__Host-orbit_session=" + token }

func (h *harness) importsURI() string {
	return "/api/v1/workspaces/" + h.workspaceID + "/imports/obsidian"
}

func (h *harness) send(request *http.Request) (int, any) {
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	var value any
	decoder := json.NewDecoder(recorder.Body)
	decoder.UseNumber()
	_ = decoder.Decode(&value)
	return recorder.Code, value
}

func (h *harness) call(cookie, method, uri string, body any) (int, any) {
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
	request.Header.Set("Cookie", cookie)
	return h.send(request)
}

func (h *harness) upload(cookie, name string, data []byte) (int, any) {
	h.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", name)
	if err != nil {
		h.t.Fatal(err)
	}
	part.Write(data)
	writer.Close()
	request := httptest.NewRequest("POST", h.importsURI(), &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("Cookie", cookie)
	return h.send(request)
}

// at walks value by object keys and array indexes; nil when a step is missing.
func at(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, _ := value.(map[string]any)
			value = object[key]
		case int:
			list, _ := value.([]any)
			if key >= len(list) {
				return nil
			}
			value = list[key]
		}
	}
	return value
}

func text(value any) string {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
	return strings.TrimSuffix(buffer.String(), "\n")
}

func expect(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func expectJSON(t *testing.T, value any, want string) {
	t.Helper()
	var decoded any
	decoder := json.NewDecoder(strings.NewReader(want))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	if text(value) != text(decoded) {
		t.Fatalf("got %s, want %s", text(value), want)
	}
}

// fixtureVault zips testdata/vault, entries sorted by path.
func fixtureVault(t *testing.T) []byte {
	t.Helper()
	var paths []string
	err := filepath.WalkDir("testdata/vault", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			paths = append(paths, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(paths)
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name, _ := filepath.Rel("testdata/vault", path)
		file, err := writer.Create(filepath.ToSlash(name))
		if err != nil {
			t.Fatal(err)
		}
		file.Write(data)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// scanned uploads a zip and runs its scan job directly.
func (h *harness) scanned(data []byte) (string, any) {
	h.t.Helper()
	status, created := h.upload(h.owner, "vault.zip", data)
	expect(h.t, status == http.StatusCreated && at(created, "status") == "scanning", "%d %s", status,
		text(created))
	importID := at(created, "id").(string)
	if err := h.service.RunScan(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	return importID, h.detail(importID, true)
}

func (h *harness) detail(importID string, tree bool) any {
	h.t.Helper()
	query := ""
	if tree {
		query = "?include=tree"
	}
	status, view := h.call(h.owner, "GET", h.importsURI()+"/"+importID+query, nil)
	expect(h.t, status == http.StatusOK, "detail %d %s", status, text(view))
	return view
}

// runImport runs the import's job as the worker does: the job row shows it running meanwhile.
func (h *harness) runImport(importID string) {
	h.t.Helper()
	setState := func(from, to string) {
		if _, err := h.database.Pool().Exec("UPDATE jobs SET state = $1 WHERE kind = 'obsidian.import' "+
			"AND state = $2 AND payload_json LIKE $3", to, from, "%"+importID+"%"); err != nil {
			h.t.Fatal(err)
		}
	}
	setState("queued", "running")
	if err := h.service.RunImport(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
		h.t.Fatal(err)
	}
	setState("running", "succeeded")
}

func (h *harness) archiveLocation(importID string) *string {
	h.t.Helper()
	var location *string
	if err := h.database.Pool().QueryRow("SELECT archive_location FROM obsidian_imports WHERE id = $1",
		importID).Scan(&location); err != nil {
		h.t.Fatal(err)
	}
	return location
}

func (h *harness) pageID(importID, path string) string {
	h.t.Helper()
	var pageID string
	if err := h.database.Pool().QueryRow("SELECT page_id FROM obsidian_import_items WHERE import_id = $1 "+
		"AND path = $2", importID, path).Scan(&pageID); err != nil {
		h.t.Fatal(err)
	}
	return pageID
}

func (h *harness) page(pageID string) any {
	h.t.Helper()
	status, page := h.call(h.owner, "GET", "/api/v1/workspaces/"+h.workspaceID+"/pages/"+pageID, nil)
	expect(h.t, status == http.StatusOK, "page %d %s", status, text(page))
	return page
}

func (h *harness) start(importID string, body any) any {
	h.t.Helper()
	status, started := h.call(h.owner, "POST", h.importsURI()+"/"+importID+"/start", body)
	expect(h.t, status == http.StatusOK, "start %d %s", status, text(started))
	return started
}

func TestImportsAVaultIntoPrivatePages(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID, ready := h.scanned(fixtureVault(t))
		expect(t, at(ready, "status") == "ready", "%s", text(ready))
		expect(t, at(ready, "file_name") == "vault.zip", "%s", text(ready))
		var nodes []string
		for _, node := range at(ready, "tree", "nodes").([]any) {
			nodes = append(nodes, fmt.Sprint(at(node, "path"), ":", at(node, "kind")))
		}
		expect(t, strings.Join(nodes, " ") == "Projects:folder Projects/Plan.md:note Inbox.md:note", "%v", nodes)
		expectJSON(t, at(ready, "tree", "attachments"), "1")
		expectJSON(t, at(ready, "tree", "unresolved_links"), "1")
		expectJSON(t, at(ready, "tree", "skipped"),
			`{"system":1,"canvas":0,"csv":0,"unreferenced":1,"too_large":0,"duplicates":0}`)

		started := h.start(importID, obj{"selection": obj{"all": true}, "destination": obj{"private": true}})
		expect(t, at(started, "status") == "queued", "%s", text(started))
		expectJSON(t, at(started, "destination"), `{"teamspace_id":null,"private":true,"parent_page_id":null}`)
		h.runImport(importID)

		view := h.detail(importID, false)
		expect(t, at(view, "status") == "completed", "%s", text(view))
		expectJSON(t, at(view, "progress"), `{"total":3,"done":3,"failed":0}`)
		expectJSON(t, at(view, "report"), `{"files_imported":1,"missing_files":0,"unresolved_links":1,`+
			`"truncated_blocks":0,"skipped_files":{"system":1,"canvas":0,"csv":0,"unreferenced":1,"too_large":0,`+
			`"duplicates":0},"unfilled_pages_trashed":0,"failures":[]}`)
		expect(t, at(view, "tree") == nil, "polling leaves the tree out")
		expect(t, len(at(view, "root_page_ids").([]any)) == 2, "%s", text(view))
		expect(t, h.archiveLocation(importID) == nil, "archive deleted")

		projects := h.page(h.pageID(importID, "Projects"))
		planID := h.pageID(importID, "Projects/Plan.md")
		inboxID := h.pageID(importID, "Inbox.md")
		expect(t, at(projects, "title") == "Projects", "%s", text(projects))
		folder := text(at(projects, "content"))
		expect(t, strings.Contains(folder, "All projects."), "%s", folder)
		expect(t, !strings.Contains(folder, "tags"), "frontmatter dropped: %s", folder)
		expect(t, strings.Contains(folder, `"href":"/docs/`+planID+`"`), "%s", folder)

		plan := h.page(planID)
		expect(t, at(plan, "title") == "Plan", "%s", text(plan))
		expect(t, at(plan, "content", 0, "type") == "callout", "%s", text(plan))
		expect(t, at(plan, "content", 0, "props", "emoji") == "⚠️", "%s", text(plan))
		expect(t, at(plan, "content", 1, "type") == "image", "%s", text(plan))
		url, _ := at(plan, "content", 1, "props", "url").(string)
		expect(t, strings.Contains(url, "/pages/"+planID+"/files/"), "%s", url)
		last := text(at(plan, "content", 2))
		expect(t, strings.Contains(last, "/docs/"+inboxID), "%s", last)
		expect(t, strings.Contains(last, "Inbox > Today"), "%s", last)
		expect(t, strings.Contains(last, "Nowhere"), "%s", last)
		expect(t, strings.Contains(last, `"backgroundColor":"yellow"`), "%s", last)

		inbox := text(at(h.page(inboxID), "content"))
		expect(t, strings.Contains(inbox, "Done.") && !strings.Contains(inbox, "secret"), "%s", inbox)

		// Each imported state is an import version in the page history.
		var versions int64
		if err := h.database.Pool().QueryRow("SELECT COUNT(*) FROM page_versions WHERE page_id = $1 "+
			"AND kind = 'import'", planID).Scan(&versions); err != nil {
			t.Fatal(err)
		}
		expect(t, versions == 1, "import versions %d", versions)
	})
}

func TestRefusesUnsafeArchivesWithAClearError(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID, failed := h.scanned(makeZip(t, zipEntry{"ok.md", []byte("ok")}, zipEntry{"../evil.md", []byte("x")}))
		expect(t, at(failed, "status") == "failed", "%s", text(failed))
		expect(t, at(failed, "error") == "The archive contains an unsafe path: ../evil.md", "%s", text(failed))
		expect(t, h.archiveLocation(importID) == nil, "archive deleted")

		status, problem := h.upload(h.owner, "notes.txt", []byte("plain text"))
		expect(t, status == http.StatusUnprocessableEntity && at(problem, "code") == "obsidian_archive_invalid",
			"%d %s", status, text(problem))

		status, problem = h.upload(h.owner, "big.zip", bytes.Repeat([]byte("P"), 128*1024))
		expect(t, status == http.StatusRequestEntityTooLarge && at(problem, "code") == "obsidian_archive_too_large",
			"%d %s", status, text(problem))

		// Neither refused upload left a file behind.
		var leftovers []string
		filepath.WalkDir(filepath.Join(h.root, "backups"), func(path string, entry fs.DirEntry, err error) error {
			if err == nil && !entry.IsDir() {
				leftovers = append(leftovers, path)
			}
			return nil
		})
		expect(t, len(leftovers) == 0, "files left: %v", leftovers)
	})
}

func TestImportsArePrivateToTheirCreatorAndCancelDeletesTheArchive(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID, ready := h.scanned(fixtureVault(t))
		expect(t, at(ready, "status") == "ready", "%s", text(ready))
		location := h.archiveLocation(importID)
		expect(t, location != nil && *location == "local", "location %v", location)

		member := testdb.User(t, h.database, "member@example.com")
		testdb.Member(t, h.database, id.MustParse(h.workspaceID), member, "member")
		memberCookie := cookie(testdb.Session(t, h.database, member))
		status, _ := h.call(memberCookie, "GET", h.importsURI()+"/"+importID, nil)
		expect(t, status == http.StatusNotFound, "member sees %d", status)

		status, cancelled := h.call(h.owner, "POST", h.importsURI()+"/"+importID+"/cancel", nil)
		expect(t, status == http.StatusOK && at(cancelled, "status") == "cancelled", "%d %s", status,
			text(cancelled))
		expect(t, h.archiveLocation(importID) == nil, "archive deleted")

		status, problem := h.call(h.owner, "POST", h.importsURI()+"/"+importID+"/start",
			obj{"selection": obj{"all": true}})
		expect(t, status == http.StatusConflict && at(problem, "code") == "obsidian_import_state_conflict",
			"%d %s", status, text(problem))
	})
}

// The API checks: one active import per member, the selection rules, the destination problems.
func TestImportProblems(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		status, _ := h.upload(h.owner, "vault.zip", fixtureVault(t))
		expect(t, status == http.StatusCreated, "upload %d", status)
		status, problem := h.upload(h.owner, "vault.zip", fixtureVault(t))
		expect(t, status == http.StatusConflict && at(problem, "code") == "import_in_progress", "%d %s", status,
			text(problem))

		importID := at(h.list(), "items", 0, "id").(string)
		if err := h.service.RunScan(context.Background(), id.MustParse(importID), JobRun{}); err != nil {
			t.Fatal(err)
		}
		uri := h.importsURI() + "/" + importID + "/start"
		for _, check := range []struct {
			body   any
			status int
			code   string
		}{
			{obj{"selection": obj{}}, 422, "validation_failed"},
			{obj{"selection": obj{"all": true, "paths": []string{"Inbox.md"}}}, 422, "validation_failed"},
			{obj{"selection": obj{"paths": []string{}}}, 422, "validation_failed"},
			{obj{"selection": obj{"paths": []string{"Nope.md"}}}, 422, "validation_failed"},
			{obj{"selection": obj{"all": true}, "destination": obj{"teamspace_id": "x"}}, 404, "teamspace_not_found"},
			{obj{"selection": obj{"all": true}, "destination": obj{"parent_page_id": id.New().String()}}, 404,
				"page_not_found"},
			{obj{"selection": obj{"all": true}, "extra": 1}, 400, "invalid_request"},
		} {
			status, problem := h.call(h.owner, "POST", uri, check.body)
			expect(t, status == check.status && at(problem, "code") == check.code, "%s: %d %s", text(check.body),
				status, text(problem))
		}
		status, problem = h.call(h.owner, "GET", h.importsURI()+"/"+importID+"?include=nodes", nil)
		expect(t, status == http.StatusBadRequest, "include %d %s", status, text(problem))
		status, problem = h.call(h.owner, "GET", h.importsURI()+"/not-an-id", nil)
		expect(t, status == http.StatusNotFound && at(problem, "code") == "obsidian_import_not_found", "%d %s",
			status, text(problem))
		status, _ = h.call("", "GET", h.importsURI(), nil)
		expect(t, status == http.StatusUnauthorized, "no session %d", status)

		// A selected note without its folder becomes a top-level page.
		started := h.start(importID, obj{"selection": obj{"paths": []string{"Projects/Plan.md"}}})
		expectJSON(t, at(started, "progress"), `{"total":1,"done":0,"failed":0}`)
		h.runImport(importID)
		view := h.detail(importID, false)
		expect(t, at(view, "status") == "completed" && len(at(view, "root_page_ids").([]any)) == 1, "%s",
			text(view))
		// The Plan page's link to Inbox stays text: Inbox was not imported.
		expectJSON(t, at(view, "report", "unresolved_links"), "2")
	})
}

func (h *harness) list() any {
	h.t.Helper()
	status, list := h.call(h.owner, "GET", h.importsURI(), nil)
	expect(h.t, status == http.StatusOK, "list %d %s", status, text(list))
	return list
}

// A ready import that is not started within 24 hours expires and its archive is deleted.
func TestExpireStaleExpiresUnstartedImportsAndDeletesTheirArchive(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID, _ := h.scanned(fixtureVault(t))
		stored := filepath.Join(h.root, "backups", "imports", h.workspaceID, importID+".zip")
		_, err := os.Stat(stored)
		expect(t, err == nil, "archive stored on disk: %v", err)
		old := timestamp.Now().Int64() - ReadyTTL.Milliseconds() - 1000
		if _, err := h.database.Pool().Exec("UPDATE obsidian_imports SET updated_at = $1 WHERE id = $2", old,
			importID); err != nil {
			t.Fatal(err)
		}
		changed, err := h.service.ExpireStale(context.Background(), timestamp.Now())
		expect(t, err == nil && changed == 1, "changed %d %v", changed, err)
		view := h.detail(importID, false)
		expect(t, at(view, "status") == "expired" &&
			at(view, "error") == "The import was not started within 24 hours.", "%s", text(view))
		_, err = os.Stat(stored)
		expect(t, os.IsNotExist(err), "archive deleted: %v", err)
	})
}

// A failed import trashes the pages pass 1 created but pass 2 never filled; a subtree with content stays.
func TestFailedImportTrashesUnfilledPages(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		importID, _ := h.scanned(fixtureVault(t))
		h.start(importID, obj{"selection": obj{"all": true}})
		// Pass 1 runs, then the archive disappears: the next run cannot read the notes and fails.
		workspaceID := id.MustParse(h.workspaceID)
		vaultPath := filepath.Join(h.root, "backups", "imports", h.workspaceID, importID+".zip")
		if _, err := h.database.Pool().Exec("UPDATE obsidian_import_items SET status = 'created', page_id = NULL "+
			"WHERE import_id = $1", importID); err != nil {
			t.Fatal(err)
		}
		items, err := h.service.loadItems(context.Background(), id.MustParse(importID))
		if err != nil {
			t.Fatal(err)
		}
		destination := pages.SpaceRequest{Private: ptr(false)}
		teamspace := h.defaultTeamspace()
		destination.TeamspaceID = &teamspace
		for index := range items {
			var parent *id.ID
			for _, other := range items {
				if items[index].parentPath != nil && other.path == *items[index].parentPath {
					parent = other.pageID
				}
			}
			if err := h.service.createItemPage(context.Background(), id.MustParse(importID), workspaceID, h.ownerID,
				&items[index], parent, nil, destination); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(vaultPath); err != nil {
			t.Fatal(err)
		}
		// Someone wrote in Plan meanwhile: its folder's subtree is kept.
		if _, err := h.database.Pool().Exec("UPDATE pages SET content_json = '[{\"type\":\"paragraph\"}]' "+
			"WHERE id = $1", h.pageID(importID, "Projects/Plan.md")); err != nil {
			t.Fatal(err)
		}
		h.runImport(importID)
		view := h.detail(importID, false)
		expect(t, at(view, "status") == "failed" && at(view, "error") == "The uploaded archive is missing.", "%s",
			text(view))
		expectJSON(t, at(view, "report", "unfilled_pages_trashed"), "1")
		expectJSON(t, at(view, "root_page_ids"), `["`+h.pageID(importID, "Projects")+`"]`)
		var live int64
		if err := h.database.Pool().QueryRow("SELECT COUNT(*) FROM pages WHERE workspace_id = $1 "+
			"AND deleted_at IS NULL", h.workspaceID).Scan(&live); err != nil {
			t.Fatal(err)
		}
		expect(t, live == 2, "live pages %d", live)
	})
}

func (h *harness) defaultTeamspace() id.ID {
	h.t.Helper()
	var raw string
	if err := h.database.Pool().QueryRow("SELECT id FROM teamspaces WHERE workspace_id = $1 LIMIT 1",
		h.workspaceID).Scan(&raw); err != nil {
		h.t.Fatal(err)
	}
	return id.MustParse(raw)
}

func TestScanAndImportThroughTheWorker(t *testing.T) {
	eachBackend(t, func(t *testing.T, h *harness) {
		config, err := jobs.NewWorkerConfig(2)
		if err != nil {
			t.Fatal(err)
		}
		worker := jobs.NewWorker(jobs.NewJobStore(h.database), config.WithPollInterval(10*time.Millisecond))
		if err := worker.WithHandler(ScanJobKind(), h.service.ScanHandler()); err != nil {
			t.Fatal(err)
		}
		if err := worker.WithHandler(ImportJobKind(), h.service.ImportHandler()); err != nil {
			t.Fatal(err)
		}
		ctx, shutdown := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		defer func() {
			shutdown()
			if err := <-done; err != nil {
				t.Errorf("worker: %v", err)
			}
		}()
		waitFor := func(importID, want string) {
			for range 500 {
				if at(h.detail(importID, false), "status") == want {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("import %s never reached %s", importID, want)
		}
		status, created := h.upload(h.owner, "vault.zip", fixtureVault(t))
		expect(t, status == http.StatusCreated, "%d %s", status, text(created))
		importID := at(created, "id").(string)
		waitFor(importID, "ready")
		var payload string
		if err := h.database.Pool().QueryRow("SELECT payload_json FROM jobs WHERE kind = 'obsidian.scan'").
			Scan(&payload); err != nil {
			t.Fatal(err)
		}
		expect(t, payload == `{"import_id":"`+importID+`"}`, "payload %s", payload)
		h.start(importID, obj{"selection": obj{"all": true}})
		waitFor(importID, "completed")
		var count int64
		if err := h.database.Pool().QueryRow("SELECT COUNT(*) FROM pages WHERE workspace_id = $1 "+
			"AND deleted_at IS NULL", h.workspaceID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		expect(t, count == 3, "pages %d", count)
	})
}
