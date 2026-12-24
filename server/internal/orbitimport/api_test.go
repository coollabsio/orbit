package orbitimport

// The Orbit import API tests (polling_expires_only_the_members_own_stale_imports) and the end-to-end runs: archives are uploaded through the routes or fetched from a fake
// remote Orbit, and imported by a jobs.Worker with the real handlers, on SQLite and Postgres.
//
// testdata/full-export.zip and personal-export.zip were written by Orbit 0.5.1 from a fresh SQLite database: workspace "Fixture" of ann@example.com with member bob@example.com, filled
// through the API (project Rocket Launch with fields, label, milestone, a task with an attachment, comment and time
// entry and a done sub-task; teamspace Docs Team with two pages, an image and a comment thread; a private page;
// public, private and DM conversations; a custom page), then exported with POST /exports (full) and the public
// API with a workspace:export:personal token (personal).

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

const dayMillis = 24 * 60 * 60 * 1000

// The source ids of testdata/full-export.zip.
const (
	sourceWorkspace   = "01a23ebe-8e69-7101-9bea-1f90ba89c02a"
	sourceGeneral     = "01a23ebe-8e69-7101-9bea-1f920bc1981d"
	sourceRocket      = "01a23ebe-8eb0-71f1-82c6-7ed6e3216f1c"
	sourceDocsTeam    = "01a23ebe-8eae-737a-bbfd-294a2aec6301"
	sourceGeneralTS   = "01a23ebe-8e6a-72b4-a98b-2373724ab002"
	sourceHandbook    = "01a23ebe-8ecd-7625-a3bb-2d990d45d01d"
	sourceLaunch      = "01a23ebe-8ed9-7280-b643-0dfe32906732"
	sourceSecret      = "01a23ebe-cccd-7764-ae30-d4d32da92a2c"
	sourceGeneralChat = "01a23ebe-8e69-7e29-bf0f-7c6b5d44855f"
	// sourceDM is the DM of testdata/personal-export.zip.
	sourceDM = "01a23ebf-78ca-763d-b630-1b88d98c1b5f"
)

var testAppKey = [32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}

type harness struct {
	blobs       *files.LocalBlobStore
	t           *testing.T
	database    *db.Database
	service     *Service
	router      *httpx.Router
	workspaceID id.ID
	// owner is ann@example.com, the exporter of the fixtures; bob is bob@example.com, a member.
	ownerID, bobID id.ID
	owner, bob     string
}

func eachBackend(t *testing.T, allowLocal bool, test func(t *testing.T, h *harness)) {
	testdb.EachBackendNamed(t, "go_d9a_orbit_", func(t *testing.T, database *db.Database) {
		test(t, newHarness(t, database, allowLocal))
	})
}

func newHarness(t *testing.T, database *db.Database, allowLocal bool) *harness {
	t.Helper()
	ctx := context.Background()
	limits, err := files.NewUploadLimits(1024*1024, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	blobs := files.NewLocalBlobStore(t.TempDir())
	uploads := files.NewUploadService(database, blobs,
		files.NewAttachmentMutationCoordinator(), limits)
	service := NewService(database, uploads, obsidian.NewArchiveStore(files.NewObjectStorage(), t.TempDir()),
		Settings{AppKey: &testAppKey, MaxFileBytes: 1024 * 1024, MaxArchiveBytes: 64 * 1024,
			AllowLocal: allowLocal, Version: "test"})
	owner := testdb.User(t, database, "ann@example.com")
	bob := testdb.User(t, database, "bob@example.com")
	workspaceID := testdb.Workspace(t, database, owner, "Orbit")
	testdb.Member(t, database, workspaceID, bob, "member")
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
	router := httpx.NewRouter()
	Register(router, session.NewAuthenticator(database, session.SecureCookies()), service)
	return &harness{blobs: blobs, t: t, database: database, service: service, router: router, workspaceID: workspaceID,
		ownerID: owner, bobID: bob, owner: cookie(testdb.Session(t, database, owner)),
		bob: cookie(testdb.Session(t, database, bob))}
}

func cookie(token string) string { return "__Host-orbit_session=" + token }

// worker runs orbit.fetch and orbit.import as register_jobs does, until the test ends.
func (h *harness) worker() {
	h.t.Helper()
	config, err := jobs.NewWorkerConfig(2)
	if err != nil {
		h.t.Fatal(err)
	}
	worker := jobs.NewWorker(jobs.NewJobStore(h.database), config.WithPollInterval(10*time.Millisecond))
	if err := worker.WithHandler(FetchJobKind(), h.service.FetchHandler()); err != nil {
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
			h.t.Error(err)
		}
	})
}

func (h *harness) uri(rest string) string {
	return "/api/v1/workspaces/" + h.workspaceID.String() + "/imports/orbit" + rest
}

func (h *harness) send(request *http.Request, cookie string) (int, []byte) {
	h.t.Helper()
	if cookie != "" {
		request.Header.Set("Cookie", cookie)
	}
	recorder := httptest.NewRecorder()
	h.router.ServeHTTP(recorder, request)
	return recorder.Code, recorder.Body.Bytes()
}

func (h *harness) call(cookie, method, rest string, body any) (int, []byte) {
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
	request := httptest.NewRequest(method, h.uri(rest), reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return h.send(request, cookie)
}

// upload posts data as the file field of a multipart upload.
func (h *harness) upload(cookie, field string, data []byte) (int, []byte) {
	h.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile(field, "export.zip")
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		h.t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		h.t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, h.uri("/upload"), &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return h.send(request, cookie)
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decodeView(t *testing.T, status, want int, raw []byte) OrbitImport {
	t.Helper()
	if status != want {
		t.Fatalf("status %d, want %d: %s", status, want, raw)
	}
	var view OrbitImport
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return view
}

// wait polls the import until it reaches status (with the tree once ready).
func (h *harness) wait(importID id.ID, status Status) OrbitImport {
	h.t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		code, raw := h.call(h.owner, http.MethodGet, "/"+importID.String()+"?include=tree", nil)
		view := decodeView(h.t, code, http.StatusOK, raw)
		if view.Status == status {
			return view
		}
		if view.Status == StatusFailed || view.Status == StatusCancelled || view.Status == StatusExpired ||
			time.Now().After(deadline) {
			h.t.Fatalf("import is %s, want %s: %s", view.Status, status, raw)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// importArchive uploads an archive, waits for its tree, starts it with selection and waits until it completes.
func (h *harness) importArchive(archive string, selection map[string]any) (ready, completed OrbitImport) {
	h.t.Helper()
	view := h.created(h.upload(h.owner, "file", fixture(h.t, archive)))
	ready = h.wait(view.ID, StatusReady)
	code, raw := h.call(h.owner, http.MethodPost, "/"+view.ID.String()+"/start", map[string]any{"selection": selection})
	decodeView(h.t, code, http.StatusOK, raw)
	return ready, h.wait(view.ID, StatusCompleted)
}

// created is the import of a 201 response.
func (h *harness) created(status int, raw []byte) OrbitImport {
	h.t.Helper()
	return decodeView(h.t, status, http.StatusCreated, raw)
}

func (h *harness) count(query string, args ...any) int64 {
	h.t.Helper()
	var count int64
	if err := h.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return count
}

func (h *harness) text(query string, args ...any) string {
	h.t.Helper()
	var value string
	if err := h.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		h.t.Fatalf("%s: %v", query, err)
	}
	return value
}

func fullSelection() map[string]any {
	return map[string]any{
		"project_ids":           []string{sourceGeneral, sourceRocket},
		"teamspace_ids":         []string{sourceGeneralTS, sourceDocsTeam},
		"include_private_pages": true,
		"include_custom_pages":  true,
		"channel_ids":           []string{sourceGeneralChat, sourceLaunch, sourceSecret},
	}
}

func insertImport(t *testing.T, database *db.Database, workspaceID, userID id.ID, status string,
	updatedAt int64) id.ID {
	t.Helper()
	importID := id.New()
	if _, err := database.Pool().Exec("INSERT INTO orbit_imports (id, workspace_id, user_id, status, source_kind, "+
		"created_at, updated_at) VALUES ($1, $2, $3, $4, 'upload', $5, $6)", importID, workspaceID, userID, status,
		updatedAt, updatedAt); err != nil {
		t.Fatal(err)
	}
	return importID
}

func TestPollingExpiresOnlyTheMembersOwnStaleImports(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		ctx := context.Background()
		statusOf := func(importID id.ID) string {
			return h.text("SELECT status FROM orbit_imports WHERE id = $1", importID)
		}
		other := testdb.User(t, h.database, "other@example.com")
		now := timestamp.Now().Int64()
		stale := now - 2*dayMillis
		ownReady := insertImport(t, h.database, h.workspaceID, h.ownerID, "ready", stale)
		ownStalled := insertImport(t, h.database, h.workspaceID, h.ownerID, "importing", stale)
		ownDead := insertImport(t, h.database, h.workspaceID, h.ownerID, "queued", now)
		if _, err := h.database.Pool().Exec("INSERT INTO jobs (id, kind, payload_json, state, max_attempts, "+
			"available_at, created_at, updated_at) VALUES ($1, 'orbit.import', $2, 'dead', 3, $3, $4, $5)", id.New(),
			`{"import_id":"`+ownDead.String()+`"}`, now, now, now); err != nil {
			t.Fatal(err)
		}
		othersReady := insertImport(t, h.database, h.workspaceID, other, "ready", stale)

		polled, err := h.service.Get(ctx, h.workspaceID, h.ownerID, ownReady, false)
		if err != nil {
			t.Fatal(err)
		}
		if polled.Status != StatusExpired {
			t.Errorf("polled import is %s", polled.Status)
		}
		for importID, want := range map[id.ID]string{ownStalled: "failed", ownDead: "failed", othersReady: "ready"} {
			if got := statusOf(importID); got != want {
				t.Errorf("import %s is %s, want %s", importID, got, want)
			}
		}
		if _, err := h.service.List(ctx, h.workspaceID, h.ownerID); err != nil {
			t.Fatal(err)
		}
		if got := statusOf(othersReady); got != "ready" {
			t.Errorf("the other member's import is %s after list", got)
		}
		if _, err := h.service.ExpireStale(ctx, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if got := statusOf(othersReady); got != "expired" {
			t.Errorf("the other member's import is %s after the cleanup", got)
		}
	})
}

func TestUploadedFullExportImportsEveryRecordOnce(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		h.worker()
		ready, completed := h.importArchive("full-export.zip", fullSelection())

		tree := ready.Tree
		if tree == nil || ready.Mode == nil || *ready.Mode != "full" || ready.Source.Kind != SourceUpload {
			t.Fatalf("ready import: %+v", ready)
		}
		taskCounts := map[string]uint64{}
		for _, project := range tree.Projects {
			taskCounts[project.Key] = project.TaskCount
		}
		if taskCounts["RKT"] != 2 || taskCounts["GEN"] != 0 || len(tree.Projects) != 2 {
			t.Errorf("projects: %+v", tree.Projects)
		}
		if tree.PrivatePageCount != 1 || tree.CustomPageCount != 1 || len(tree.Channels) != 3 ||
			len(tree.Teamspaces) != 2 {
			t.Errorf("tree: %+v", tree)
		}

		report := completed.Report
		// The workspace's own #general (a migration creates it) is reused, so one channel counts as existing.
		want := Created{Projects: 2, Tasks: 2, Pages: 3, Channels: 2, Messages: 3, Files: 2, CustomPages: 1}
		if report == nil || report.Created != want || report.SkippedExisting != 1 || len(report.UnmatchedUsers) != 0 ||
			len(report.Failures) != 0 || !report.MembersMustImportPrivate {
			t.Fatalf("report: %+v", report)
		}
		if completed.Progress.Done != completed.Progress.Total || completed.Progress.Failed != 0 {
			t.Errorf("progress: %+v", completed.Progress)
		}
		ws := h.workspaceID
		engine := h.text("SELECT id FROM tasks WHERE workspace_id = $1 AND title = 'Build the engine'", ws)
		fuel := h.text("SELECT id FROM tasks WHERE workspace_id = $1 AND title = 'Order fuel'", ws)
		if parent := h.text("SELECT parent_task_id FROM tasks WHERE id = $1", fuel); parent != engine {
			t.Errorf("Order fuel's parent is %s, want %s", parent, engine)
		}
		if h.count("SELECT COUNT(*) FROM task_assignees WHERE task_id = $1 AND user_id = $2", engine, h.bobID) != 1 {
			t.Error("Build the engine is not assigned to Bob")
		}
		description := h.text("SELECT description FROM tasks WHERE id = $1", engine)
		if strings.Contains(description, sourceWorkspace) ||
			!strings.Contains(description, "/api/v1/workspaces/"+ws.String()+"/tasks/"+engine+"/attachments/") {
			t.Errorf("description links: %s", description)
		}
		if h.count("SELECT COUNT(*) FROM task_comments WHERE task_id = $1 AND author_id = $2", engine,
			h.ownerID) != 1 {
			t.Error("the comment is not Ann's")
		}
		if h.count("SELECT COUNT(*) FROM task_time_entries WHERE task_id = $1 AND minutes = 90", engine) != 1 {
			t.Error("the time entry is missing")
		}
		if h.count("SELECT COUNT(*) FROM custom_pages WHERE workspace_id = $1 AND slug = 'status'", ws) != 1 {
			t.Error("the custom page is missing")
		}

		handbook := h.text("SELECT id FROM pages WHERE workspace_id = $1 AND title = 'Team handbook'", ws)
		onboarding := h.text("SELECT id FROM pages WHERE workspace_id = $1 AND title = 'Onboarding'", ws)
		if parent := h.text("SELECT parent_id FROM pages WHERE id = $1", onboarding); parent != handbook {
			t.Errorf("Onboarding's parent is %s", parent)
		}
		record, err := pages.NewStore(h.database).Get(context.Background(), ws, id.MustParse(handbook), h.ownerID)
		if err != nil {
			t.Fatal(err)
		}
		content, _ := json.Marshal(record.Content)
		if !strings.Contains(string(content), `"/docs/`+onboarding+`"`) ||
			!strings.Contains(string(content), "/api/v1/workspaces/"+ws.String()+"/pages/"+handbook+"/files/") ||
			strings.Contains(string(content), sourceWorkspace) {
			t.Errorf("handbook content: %s", content)
		}
		if h.count("SELECT COUNT(*) FROM page_threads WHERE page_id = $1 AND quote = 'Welcome'", handbook) != 1 {
			t.Error("the page thread is missing")
		}
		root := h.text("SELECT id FROM chat_messages WHERE body = 'T minus ten'")
		if h.count("SELECT COUNT(*) FROM chat_messages WHERE thread_root_id = $1 AND body = 'Copy that'", root) != 1 ||
			h.count("SELECT reply_count FROM chat_messages WHERE id = $1", root) != 1 {
			t.Error("the thread reply is missing")
		}

		// A second import of the same archive finds every record again.
		_, again := h.importArchive("full-export.zip", fullSelection())
		if again.Report.Created != (Created{}) || again.Report.SkippedExisting == 0 {
			t.Errorf("second report: %+v", again.Report)
		}
		for table, want := range map[string]int64{"tasks": 2, "task_comments": 1, "task_time_entries": 1,
			"chat_messages": 3, "page_threads": 1, "custom_pages": 1} {
			if got := h.count("SELECT COUNT(*) FROM " + table); got != want {
				t.Errorf("%s has %d rows after the second import, want %d", table, got, want)
			}
		}
		if got := h.count("SELECT COUNT(*) FROM pages WHERE workspace_id = $1 AND title <> 'Untitled'", ws); got < 3 {
			t.Errorf("%d pages", got)
		}
	})
}

func TestPersonalImportNeverWritesIntoAFullImportsRecords(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		h.worker()
		h.importArchive("full-export.zip", fullSelection())
		secretMessages := h.count("SELECT COUNT(*) FROM chat_messages m JOIN chat_conversations c " +
			"ON c.id = m.conversation_id WHERE c.name = 'secret-plans'")
		notes := h.count("SELECT COUNT(*) FROM pages WHERE title = 'My notes'")

		ready, completed := h.importArchive("personal-export.zip", map[string]any{
			"include_private_pages": true,
			"channel_ids":           []string{sourceSecret, sourceDM},
		})
		if ready.Tree == nil || len(ready.Tree.Channels) != 2 || ready.Tree.PrivatePageCount != 1 {
			t.Fatalf("personal tree: %+v", ready.Tree)
		}
		report := completed.Report
		if report.Created.Pages != 0 || report.Created.Channels != 1 || report.SkippedExisting < 2 {
			t.Errorf("personal report: %+v", report)
		}
		if got := h.count("SELECT COUNT(*) FROM chat_messages m JOIN chat_conversations c " +
			"ON c.id = m.conversation_id WHERE c.name = 'secret-plans'"); got != secretMessages {
			t.Errorf("secret-plans has %d messages, want %d", got, secretMessages)
		}
		if got := h.count("SELECT COUNT(*) FROM pages WHERE title = 'My notes'"); got != notes {
			t.Errorf("%d My notes pages, want %d", got, notes)
		}
		// The DM is a real DM of Ann and Bob; its message is written by the importer with a header.
		body := h.text("SELECT m.body FROM chat_messages m JOIN chat_conversations c ON c.id = m.conversation_id " +
			"WHERE c.kind = 'dm'")
		if !strings.HasPrefix(body, "**Ann Owner**") || !strings.HasSuffix(body, "Hi Bob, lunch?") {
			t.Errorf("DM message: %q", body)
		}
	})
}

// fakeOrbit is the other Orbit instance of a URL import: GET /me, POST /exports, GET /exports/{id} and its
// download, on the fixed test port.
func fakeOrbit(t *testing.T, archive []byte) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:24237")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/public/v1/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer orbit_export_token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"workspace": {"id": "` + sourceWorkspace + `", "name": "Fixture"},
			"workspaces": [{"scopes": ["workspace:export"]}],
			"user": {"email": "ann@example.com", "display_name": "Ann Owner"}, "service_account": null}`))
	})
	export := []byte(`{"id": "export-1", "status": "ready", "mode": "full"}`)
	mux.HandleFunc("POST /api/public/v1/exports", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id": "export-1", "status": "queued", "mode": "full"}`))
	})
	mux.HandleFunc("GET /api/public/v1/exports/export-1", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(export)
	})
	mux.HandleFunc("GET /api/public/v1/exports/export-1/download", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	})
	server := httptest.NewUnstartedServer(mux)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

func TestURLImportFetchesTheRemoteExport(t *testing.T) {
	eachBackend(t, true, func(t *testing.T, h *harness) {
		base := fakeOrbit(t, fixture(t, "full-export.zip"))
		code, raw := h.call(h.owner, http.MethodPost, "", map[string]any{"url": base, "token": "wrong"})
		if code != http.StatusUnprocessableEntity || !strings.Contains(string(raw), "orbit_token_invalid") {
			t.Fatalf("wrong token: %d %s", code, raw)
		}
		code, raw = h.call(h.bob, http.MethodPost, "", map[string]any{"url": base, "token": "orbit_export_token"})
		if code != http.StatusForbidden || !strings.Contains(string(raw), `"forbidden"`) {
			t.Fatalf("full import by a member: %d %s", code, raw)
		}
		h.worker()
		code, raw = h.call(h.owner, http.MethodPost, "", map[string]any{"url": base, "token": "orbit_export_token"})
		view := decodeView(t, code, http.StatusCreated, raw)
		if view.Source.Kind != SourceURL || view.Mode == nil || *view.Mode != "full" {
			t.Fatalf("created: %s", raw)
		}
		ready := h.wait(view.ID, StatusReady)
		if ready.Tree == nil || len(ready.Tree.Projects) != 2 {
			t.Fatalf("tree: %+v", ready.Tree)
		}
		if h.count("SELECT COUNT(*) FROM orbit_imports WHERE id = $1 AND token_ciphertext IS NULL AND "+
			"remote_export_id = 'export-1'", view.ID) != 1 {
			t.Error("the token was kept after the download")
		}
	})
}

func TestProblems(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		expect := func(name string, code int, raw []byte, status int, problem string) {
			t.Helper()
			if code != status || !strings.Contains(string(raw), `"`+problem+`"`) {
				t.Errorf("%s: %d %s, want %d %s", name, code, raw, status, problem)
			}
		}
		code, raw := h.call(h.owner, http.MethodGet, "/"+id.New().String(), nil)
		expect("unknown import", code, raw, http.StatusNotFound, "orbit_import_not_found")
		code, raw = h.call(h.owner, http.MethodGet, "/not-an-id", nil)
		expect("bad import id", code, raw, http.StatusNotFound, "orbit_import_not_found")
		code, raw = h.call(h.owner, http.MethodGet, "/"+id.New().String()+"?include=everything", nil)
		expect("bad include", code, raw, http.StatusBadRequest, "invalid_request")
		code, raw = h.call("", http.MethodGet, "", nil)
		expect("no session", code, raw, http.StatusUnauthorized, "authentication_required")
		code, raw = h.call(h.owner, http.MethodPost, "", map[string]any{"url": "http://orbit.example.com",
			"token": "orbit_token"})
		expect("http url", code, raw, http.StatusUnprocessableEntity, "orbit_url_invalid")
		code, raw = h.call(h.bob, http.MethodPost, "", map[string]any{"url": "https://orbit.example.com",
			"token": "orbit_token", "extra": true})
		expect("unknown field", code, raw, http.StatusBadRequest, "invalid_request")
		code, raw = h.upload(h.owner, "file", []byte("not a zip"))
		expect("not a zip", code, raw, http.StatusUnprocessableEntity, "orbit_format_unsupported")
		code, raw = h.upload(h.owner, "other", fixture(t, "full-export.zip"))
		expect("no file field", code, raw, http.StatusUnprocessableEntity, "orbit_format_unsupported")
		code, raw = h.upload(h.owner, "file", bytes.Repeat([]byte("x"), 65*1024))
		expect("too large", code, raw, http.StatusRequestEntityTooLarge, "orbit_export_too_large")

		// No worker runs: the upload stays scanning.
		view := h.created(h.upload(h.owner, "file", fixture(t, "full-export.zip")))
		code, raw = h.upload(h.owner, "file", fixture(t, "full-export.zip"))
		expect("second upload", code, raw, http.StatusConflict, "import_in_progress")
		code, raw = h.call(h.owner, http.MethodPost, "/"+view.ID.String()+"/start",
			map[string]any{"selection": map[string]any{"channel_ids": []string{sourceLaunch}}})
		expect("start while scanning", code, raw, http.StatusConflict, "orbit_import_state_conflict")
		code, raw = h.call(h.owner, http.MethodPost, "/"+view.ID.String()+"/start",
			map[string]any{"selection": map[string]any{"channel_ids": nil}})
		expect("null selection field", code, raw, http.StatusBadRequest, "invalid_request")
		code, raw = h.call(h.bob, http.MethodGet, "/"+view.ID.String(), nil)
		expect("another member's import", code, raw, http.StatusNotFound, "orbit_import_not_found")
		code, raw = h.call(h.owner, http.MethodPost, "/"+view.ID.String()+"/cancel", nil)
		if cancelled := decodeView(t, code, http.StatusOK, raw); cancelled.Status != StatusCancelled {
			t.Errorf("cancel: %s", raw)
		}
		code, raw = h.call(h.owner, http.MethodGet, "", nil)
		if code != http.StatusOK || !strings.HasPrefix(string(raw), `{"imports":[{"id":"`+view.ID.String()) {
			t.Errorf("list: %d %s", code, raw)
		}

		guest := testdb.User(t, h.database, "guest@example.com")
		testdb.Member(t, h.database, h.workspaceID, guest, "guest")
		code, raw = h.upload(cookie(testdb.Session(t, h.database, guest)), "file", fixture(t, "full-export.zip"))
		// A guest is no member to the import (membership::actor), as the API expects.
		expect("guest", code, raw, http.StatusNotFound, "orbit_import_not_found")
	})
}

// A cancel during a channel's messages leaves the channel not done (so it is not marked filled), with counters
// that cover the messages imported so far. Here the import row is gone, so the run stops at the first message.
func TestCancelledChannelIsNotDone(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		ctx := context.Background()
		path := t.TempDir() + "/export.zip"
		if err := os.WriteFile(path, fixture(t, "full-export.zip"), 0o600); err != nil {
			t.Fatal(err)
		}
		archive, err := OpenArchive(&obsidian.LocalArchive{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		defer archive.Close()
		var channel string
		for _, p := range archive.Paths("chat/", ".json") {
			var conversation Conversation
			if err := archive.ReadJSON(p, &conversation); err != nil {
				t.Fatal(err)
			}
			if conversation.Kind == "public" && len(conversation.Messages) > 0 {
				channel = p
				break
			}
		}
		if channel == "" {
			t.Fatal("the fixture has no public channel with messages")
		}
		r := &run{importID: id.New(), workspaceID: h.workspaceID, userID: h.ownerID,
			linkScope: linkScope(workspaceexport.ModeFull, h.ownerID), mode: workspaceexport.ModeFull,
			job: ctx, archive: archive, people: map[string]sourcePerson{}, members: map[string]id.ID{},
			unmatchedSeen: map[string]bool{}}
		it := &item{kind: "channel", path: channel, state: "pending"}
		done, err := h.service.importChannel(ctx, r, it)
		if err != nil || done {
			t.Fatalf("done %v, err %v", done, err)
		}
		var messages, counted int64
		if err := h.database.Pool().QueryRowContext(ctx, "SELECT c.message_count, (SELECT COUNT(*) FROM "+
			"chat_messages m WHERE m.conversation_id = c.id) FROM chat_conversations c WHERE c.id = $1",
			it.orbitID.String()).Scan(&counted, &messages); err != nil {
			t.Fatal(err)
		}
		if counted != messages {
			t.Fatalf("message_count %d, rows %d", counted, messages)
		}
	})
}

func TestSkippedFilesAreReported(t *testing.T) {
	eachBackend(t, false, func(t *testing.T, h *harness) {
		h.service.settings.MaxFileBytes = 1
		h.worker()
		_, completed := h.importArchive("full-export.zip", fullSelection())
		report := completed.Report
		if report.Created.Files != 0 || len(report.Failures) != 2 {
			t.Fatalf("missing file warnings %+v", report)
		}
		for _, f := range report.Failures {
			if f.Kind != "file" || f.Title == "" || f.Error == "" {
				t.Fatalf("unexpected failure %+v", f)
			}
		}
	})
}
