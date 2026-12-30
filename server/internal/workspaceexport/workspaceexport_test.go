package workspaceexport_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// Tests of the workspace export API.

type fixture struct {
	t        *testing.T
	database *db.Database
	router   *httpx.Router
	service  *workspaceexport.Service
	backups  string
	ws       id.ID
	ownerID  id.ID
	owner    string
}

func setup(t *testing.T, database *db.Database) *fixture {
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	mutations := files.NewAttachmentMutationCoordinator()
	storage := files.NewObjectStorage()
	blobs := files.NewTieredBlobStore(files.NewLocalBlobStore(t.TempDir()), storage, mutations)
	uploads := files.NewUploadService(database, blobs, mutations, files.DefaultUploadLimits())
	backups := t.TempDir()
	service := workspaceexport.NewService(database, blobs, storage, backups, "https://orbit.example", "0.5.1")
	tasks.Register(router, auth, tasks.NewStore(database))
	attachments.Register(router, auth, attachments.NewStore(database, uploads))
	pages.Register(router, auth, pages.NewStore(database))
	workspaceexport.Register(router, auth, service)
	ownerID := testdb.User(t, database, "owner@example.com")
	ws := testdb.Workspace(t, database, ownerID, "Acme")
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := teamspaces.InsertDefault(ctx, tx, ws, ownerID, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, database: database, router: router, service: service, backups: backups, ws: ws,
		ownerID: ownerID, owner: testdb.Session(t, database, ownerID)}
}

// member adds a member with role and returns its id and session token.
func (f *fixture) member(email, role string) (id.ID, string) {
	userID := testdb.User(f.t, f.database, email)
	testdb.Member(f.t, f.database, f.ws, userID, role)
	return userID, testdb.Session(f.t, f.database, userID)
}

func (f *fixture) path(rest string) string { return "/api/v1/workspaces/" + f.ws.String() + rest }

func (f *fixture) do(token, method, path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	f.t.Helper()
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

func (f *fixture) json(token, method, path, body string, status int) map[string]any {
	f.t.Helper()
	var reader io.Reader
	contentType := ""
	if body != "" {
		reader, contentType = strings.NewReader(body), "application/json"
	}
	response := f.do(token, method, path, contentType, reader)
	if response.Code != status {
		f.t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body)
	}
	var decoded map[string]any
	_ = json.Unmarshal(response.Body.Bytes(), &decoded)
	return decoded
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

// start is POST /exports as token: the new export's id.
func (f *fixture) start(token string) string {
	return f.json(token, "POST", f.path("/exports"), "", 202)["id"].(string)
}

// run runs the workspace.export job of exportID at attempt of 3.
func (f *fixture) run(exportID string, attempt uint32) error {
	payload, _ := json.Marshal(map[string]string{"export_id": exportID})
	return f.service.JobHandler()(context.Background(), jobs.JobContext{
		Job:   jobs.Job{Payload: payload, MaxAttempts: 3},
		Claim: jobs.Claim{Attempt: attempt},
	})
}

func (f *fixture) archivePath(exportID string) string {
	return filepath.Join(f.backups, "exports", f.ws.String(), exportID+".zip")
}

type archive map[string][]byte

func (f *fixture) download(token, exportID string) (*httptest.ResponseRecorder, archive) {
	f.t.Helper()
	response := f.do(token, "GET", f.path("/exports/"+exportID+"/download"), "", nil)
	if response.Code != 200 {
		return response, nil
	}
	reader, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		f.t.Fatal(err)
	}
	entries := archive{}
	for _, file := range reader.File {
		opened, _ := file.Open()
		entries[file.Name], _ = io.ReadAll(opened)
		opened.Close()
	}
	return response, entries
}

func (a archive) json(t *testing.T, name string) map[string]any {
	t.Helper()
	data, ok := a[name]
	if !ok {
		t.Fatalf("no %s in %v", name, a.names())
	}
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return value
}

func (a archive) names() []string {
	var names []string
	for name := range a {
		names = append(names, name)
	}
	return names
}

func TestExportsAreForOwnersAndAdminsAndOnlyTheRequesterSeesThem(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		_, admin := f.member("ada@example.com", "admin")
		_, member := f.member("mo@example.com", "member")
		outsider := testdb.Session(t, database, testdb.User(t, database, "out@example.com"))

		problem := f.json(member, "POST", f.path("/exports"), "", 403)
		if problem["code"] != "workspace_action_forbidden" {
			t.Fatalf("member: %v", problem)
		}
		problem = f.json(outsider, "POST", f.path("/exports"), "", 404)
		if problem["code"] != "workspace_resource_not_found" ||
			problem["instance"] != f.path("/exports") {
			t.Fatalf("outsider: %v", problem)
		}
		problem = f.json(f.owner, "GET", "/api/v1/workspaces/nope/exports", "", 404)
		if problem["code"] != "task_resource_not_found" {
			t.Fatalf("bad id: %v", problem)
		}

		created := f.json(f.owner, "POST", f.path("/exports"), "", 202)
		if created["status"] != "queued" || created["mode"] != "full" || created["size_bytes"] != nil ||
			created["requested_by_name"] == nil {
			t.Fatalf("created: %v", created)
		}
		owners := created["id"].(string)
		if problem := f.json(f.owner, "POST", f.path("/exports"), "", 409); problem["code"] != "export_in_progress" {
			t.Fatalf("second: %v", problem)
		}
		if err := f.run(owners, 1); err != nil {
			t.Fatal(err)
		}
		list := f.json(f.owner, "GET", f.path("/exports"), "", 200)["items"].([]any)
		ready := list[0].(map[string]any)
		if len(list) != 1 || ready["status"] != "ready" || ready["size_bytes"] == nil || ready["completed_at"] == nil {
			t.Fatalf("list: %v", list)
		}

		response, entries := f.download(f.owner, owners)
		if response.Code != 200 {
			t.Fatalf("download: %d %s", response.Code, response.Body)
		}
		day := dayOf(t, ready["created_at"])
		want := `attachment; filename="Acme export ` + day + `.zip"; filename*=UTF-8''Acme%20export%20` + day + `.zip`
		if got := response.Header().Get("Content-Disposition"); got != want {
			t.Fatalf("disposition %q, want %q", got, want)
		}
		if response.Header().Get("Content-Type") != "application/zip" ||
			response.Header().Get("Content-Length") != jsonNumber(ready["size_bytes"]) {
			t.Fatalf("headers: %v", response.Header())
		}
		if entries.json(t, "manifest.json")["format"] != "orbit-workspace-export" {
			t.Fatal("manifest")
		}
		if f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM audit_events WHERE action = 'workspace.export_downloaded'") != "1" {
			t.Fatal("the download is audited")
		}

		// The owner's archive holds the owner's private pages and chats: no other admin gets it.
		if items := f.json(admin, "GET", f.path("/exports"), "", 200)["items"].([]any); len(items) != 0 {
			t.Fatalf("admin list: %v", items)
		}
		if response, _ := f.download(admin, owners); response.Code != 404 {
			t.Fatalf("admin download: %d", response.Code)
		}
		admins := f.start(admin)
		if err := f.run(admins, 1); err != nil {
			t.Fatal(err)
		}
		if response, _ := f.download(f.owner, admins); response.Code != 404 {
			t.Fatalf("owner downloads the admin's: %d", response.Code)
		}
	})
}

func dayOf(t *testing.T, value any) string {
	text, _ := value.(string)
	if len(text) < 10 {
		t.Fatalf("time %v", value)
	}
	return text[:10]
}

func jsonNumber(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// seed adds a project with a task and two files (the bytes of one are gone from storage), a teamspace page, the
// owner's and Ada's private pages, and chat: a public channel (lobby) that mentions Ada, a private channel with the
// owner, a private one without, and a DM between the owner and Mo.
func (f *fixture) seed(ada, adaToken, mo string) (missing string) {
	project := f.json(f.owner, "POST", f.path("/projects"), `{"name":"Core","key":"CORE","color":"#336699"}`, 201)
	projectID := project["id"].(string)
	status := f.scalar("SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position, id LIMIT 1", projectID)
	task := f.json(f.owner, "POST", f.path("/tasks"), `{"project_id":"`+projectID+`","status_id":"`+status+
		`","title":"Ship <it> & more"}`, 201)
	taskID := task["id"].(string)
	upload := func(name, content string) string {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, _ := writer.CreateFormFile("file", name)
		part.Write([]byte(content))
		writer.Close()
		response := f.do(f.owner, "POST", f.path("/tasks/"+taskID+"/attachments"), writer.FormDataContentType(), &body)
		if response.Code != 201 {
			f.t.Fatalf("upload: %d %s", response.Code, response.Body)
		}
		var decoded map[string]any
		json.Unmarshal(response.Body.Bytes(), &decoded)
		return decoded["id"].(string)
	}
	upload("notes.txt", "hello")
	gone := upload("gone.txt", "bye")
	blobID := f.scalar("SELECT blob_id FROM attachment_references WHERE id = $1", gone)
	key := f.scalar("SELECT storage_key FROM attachment_blobs WHERE id = $1", blobID)
	f.exec("UPDATE attachment_blobs SET storage_key = $1 WHERE id = $2", key+"-missing", blobID)

	f.json(f.owner, "POST", f.path("/pages"), `{"title":"Plan"}`, 201)
	f.json(f.owner, "POST", f.path("/pages"), `{"title":"Diary","private":true}`, 201)
	f.json(adaToken, "POST", f.path("/pages"), `{"title":"Secret","private":true}`, 201)

	now := timestamp.Now()
	conversation := func(kind, name string, members ...id.ID) string {
		conversationID := id.New().String()
		var dmKey any
		if kind == "dm" {
			dmKey, name = conversationID, conversationID[:20]
		}
		f.exec("INSERT INTO chat_conversations (id, workspace_id, kind, name, created_by, created_at, updated_at, "+
			"dm_key) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)", conversationID, f.ws, kind, name, f.ownerID, now, now,
			dmKey)
		for i, member := range members {
			f.exec("INSERT INTO chat_members (conversation_id, user_id, workspace_id, notify, joined_at) "+
				"VALUES ($1, $2, $3, 'all', $4)", conversationID, member, f.ws, now.Int64()+int64(i))
		}
		return conversationID
	}
	message := func(conversationID string, author id.ID, body string) {
		f.exec("INSERT INTO chat_messages (id, conversation_id, kind, author_id, body, created_at) "+
			"VALUES ($1, $2, 'message', $3, $4, $5)", id.New(), conversationID, author, body, now)
	}
	adaID, moID := id.MustParse(ada), id.MustParse(mo)
	general := conversation("public", "lobby", f.ownerID, adaID)
	message(general, f.ownerID, "hi <@"+ada+">")
	message(conversation("private", "owners", f.ownerID), f.ownerID, "just me")
	message(conversation("private", "admins", adaID), adaID, "not for the owner")
	message(conversation("dm", "", f.ownerID, moID), moID, "psst")
	return "files/" + blobID + "/gone.txt"
}

func TestAFullExportHoldsTasksPagesChatAndFilesAsTheRequesterSeesThem(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ada, adaToken := f.member("ada@example.com", "admin")
		mo, _ := f.member("mo@example.com", "member")
		missing := f.seed(ada.String(), adaToken, mo.String())

		exportID := f.start(f.owner)
		if err := f.run(exportID, 1); err != nil {
			t.Fatal(err)
		}
		_, entries := f.download(f.owner, exportID)
		task := entries.json(t, "tasks/CORE-1.json")
		if task["title"] != "Ship <it> & more" || task["key"] != "CORE-1" {
			t.Fatalf("task: %v", task)
		}
		if !bytes.Contains(entries["tasks/CORE-1.json"], []byte(`"title": "Ship <it> & more"`)) {
			t.Fatalf("JSON is pretty and not HTML-escaped: %s", entries["tasks/CORE-1.json"])
		}
		files := task["attachments"].([]any)
		if len(files) != 2 {
			t.Fatalf("attachments: %v", files)
		}
		first := files[0].(map[string]any)["path"].(string)
		if string(entries[first]) != "hello" {
			t.Fatalf("file %s: %q", first, entries[first])
		}
		if _, ok := entries[missing]; ok {
			t.Fatal("a file gone from storage is not in the archive")
		}
		if !strings.Contains(string(entries["README.txt"]), "not in this archive):\n    "+missing+"\n") {
			t.Fatalf("README: %s", entries["README.txt"])
		}
		for _, name := range []string{"pages/General/Plan.md", "pages/General/Plan.blocknote.json",
			"pages/Private/Diary.md", "chat/lobby.json", "chat/owners.json", "chat/DM - owner@example.com, mo@example.com.json"} {
			if _, ok := entries[name]; !ok {
				t.Fatalf("no %s in %v", name, entries.names())
			}
		}
		for _, name := range []string{"pages/Private/Secret.md", "chat/admins.json"} {
			if _, ok := entries[name]; ok {
				t.Fatalf("%s is not the owner's to export", name)
			}
		}
		workspace := entries.json(t, "workspace.json")
		if len(workspace["members"].([]any)) != 3 || len(workspace["projects"].([]any)) != 1 {
			t.Fatalf("workspace.json: %v", workspace)
		}
		manifest := entries.json(t, "manifest.json")
		if manifest["mode"] != "full" || manifest["orbit_version"] != "0.5.1" ||
			manifest["exported_by"].(map[string]any)["email"] != "owner@example.com" {
			t.Fatalf("manifest: %v", manifest)
		}
	})
}

func TestAPersonalExportHoldsOnlyPrivateContentAndThePeopleInIt(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ada, adaToken := f.member("ada@example.com", "admin")
		mo, _ := f.member("mo@example.com", "member")
		f.seed(ada.String(), adaToken, mo.String())

		started, err := f.service.Start(context.Background(), f.ws, f.ownerID, workspaceexport.ModePersonal, "req")
		if err != nil {
			t.Fatal(err)
		}
		again, err := f.service.Start(context.Background(), f.ws, f.ownerID, workspaceexport.ModePersonal, "req")
		if err != nil || again.ID != started.ID {
			t.Fatalf("a retried start reuses the queued export: %v %v", again.ID, err)
		}
		if err := f.run(started.ID.String(), 1); err != nil {
			t.Fatal(err)
		}
		download, err := f.service.Download(context.Background(), f.ws, started.ID, f.ownerID,
			workspaceexport.ModePersonal, "req")
		if err != nil {
			t.Fatal(err)
		}
		defer download.Reader.Close()
		if !strings.Contains(download.FileName, "Acme personal export ") {
			t.Fatalf("name %q", download.FileName)
		}
		data, _ := io.ReadAll(download.Reader)
		reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, file := range reader.File {
			names = append(names, file.Name)
		}
		got := strings.Join(names, ",")
		for _, absent := range []string{"tasks/", "files/", "pages/General", "chat/lobby.json"} {
			if strings.Contains(got, absent) {
				t.Fatalf("%s in a personal export: %s", absent, got)
			}
		}
		if !strings.Contains(got, "pages/Private/Diary.md") || !strings.Contains(got, "chat/owners.json") {
			t.Fatalf("entries: %s", got)
		}
		var workspace map[string]any
		for _, file := range reader.File {
			if file.Name == "workspace.json" {
				opened, _ := file.Open()
				json.NewDecoder(opened).Decode(&workspace)
			}
		}
		var members []string
		for _, member := range workspace["members"].([]any) {
			members = append(members, member.(map[string]any)["email"].(string))
		}
		// Ada is only named in the public channel, which a personal export leaves out.
		if strings.Join(members, ",") != "owner@example.com,mo@example.com" {
			t.Fatalf("members: %v", members)
		}
	})
}

func TestRetentionKeepsThreeReadyExportsAndDeletesExpiredAndStalledOnes(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		var ids []string
		for range 4 {
			exportID := f.start(f.owner)
			if err := f.run(exportID, 1); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, exportID)
		}
		if _, err := os.Stat(f.archivePath(ids[0])); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the oldest archive is deleted at once")
		}
		var listed []string
		for _, item := range f.json(f.owner, "GET", f.path("/exports"), "", 200)["items"].([]any) {
			listed = append(listed, item.(map[string]any)["id"].(string))
		}
		if strings.Join(listed, ",") != strings.Join([]string{ids[3], ids[2], ids[1]}, ",") {
			t.Fatalf("listed %v of %v", listed, ids)
		}

		ctx := context.Background()
		if _, err := f.service.Expire(ctx, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.archivePath(ids[1])); err != nil {
			t.Fatal("an unexpired export stays")
		}
		f.exec("UPDATE workspace_exports SET expires_at = $1 WHERE id = $2", timestamp.Now().Int64()-1, ids[1])
		if response, _ := f.download(f.owner, ids[1]); response.Code != 404 {
			t.Fatalf("an expired export is not served: %d", response.Code)
		}
		stalled := f.start(f.owner)
		f.exec("UPDATE workspace_exports SET created_at = $1 WHERE id = $2",
			timestamp.Now().Int64()-25*60*60*1000, stalled)
		if _, err := f.service.Expire(ctx, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.archivePath(ids[1])); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the expired archive is deleted")
		}
		if got := f.scalar("SELECT CAST(COUNT(*) AS TEXT) FROM workspace_exports WHERE id IN ($1, $2)", ids[0],
			ids[1]); got != "0" {
			t.Fatalf("expired rows left: %s", got)
		}
		if got := f.scalar("SELECT status FROM workspace_exports WHERE id = $1", stalled); got != "failed" {
			t.Fatalf("stalled export: %s", got)
		}
		f.start(f.owner)
	})
}

func TestAnExportFailsOnItsLastAttemptOrWhenTheRequesterLostTheRight(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ada, adaToken := f.member("ada@example.com", "admin")
		demoted := f.start(adaToken)
		f.exec("UPDATE memberships SET role = 'member' WHERE user_id = $1", ada)
		if err := f.run(demoted, 1); err != nil {
			t.Fatal(err)
		}
		if got := f.scalar("SELECT status FROM workspace_exports WHERE id = $1", demoted); got != "failed" {
			t.Fatalf("demoted requester: %s", got)
		}

		// Storage that cannot be written: a file where the exports folder goes.
		if err := os.WriteFile(filepath.Join(f.backups, "exports"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		exportID := f.start(f.owner)
		var jobError *jobs.JobError
		if err := f.run(exportID, 1); !errors.As(err, &jobError) || jobError.Permanent {
			t.Fatalf("first attempt: %v", err)
		}
		if got := f.scalar("SELECT status FROM workspace_exports WHERE id = $1", exportID); got != "running" {
			t.Fatalf("after a retryable failure: %s", got)
		}
		if err := f.run(exportID, 3); !errors.As(err, &jobError) || !jobError.Permanent ||
			!strings.HasPrefix(jobError.Message, "workspace export storage failed: ") {
			t.Fatalf("last attempt: %v", err)
		}
		if got := f.scalar("SELECT status FROM workspace_exports WHERE id = $1", exportID); got != "failed" {
			t.Fatalf("after the last attempt: %s", got)
		}
	})
}

// Regression for issue #201: a database also writes a CSV entry, and the pages after it still get their own
// .blocknote.json.
func TestEachPageAfterADatabaseGetsItsOwnBlockNoteFile(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d10_w_exp_", func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		ids := map[string]string{}
		for _, body := range []string{`{"title":"Alpha"}`, `{"title":"Board","kind":"database"}`,
			`{"title":"Notes"}`, `{"title":"Zeta"}`} {
			page := f.json(f.owner, "POST", f.path("/pages"), body, 201)
			ids[page["title"].(string)] = page["id"].(string)
		}

		exportID := f.start(f.owner)
		if err := f.run(exportID, 1); err != nil {
			t.Fatal(err)
		}
		_, entries := f.download(f.owner, exportID)
		if _, ok := entries["pages/General/Board.csv"]; !ok {
			t.Fatalf("no database CSV in %v", entries.names())
		}
		for title, pageID := range ids {
			page := entries.json(t, "pages/General/"+title+".blocknote.json")
			if page["id"] != pageID || page["title"] != title {
				t.Fatalf("%s.blocknote.json holds %v (%v)", title, page["title"], page["id"])
			}
		}
	})
}

func TestMemberCanTransferOnlyTheirOwnPersonalZIP(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		_, member := f.member("personal@example.com", "member")
		_, guest := f.member("guest@example.com", "guest")
		personal := f.path("/exports?mode=personal")
		f.json(guest, "POST", personal, "", 404)
		f.json(member, "POST", f.path("/exports?mode=invalid"), "", 400)
		created := f.json(member, "POST", personal, "", 202)
		exportID := created["id"].(string)
		if err := f.run(exportID, 1); err != nil {
			t.Fatal(err)
		}
		if len(f.json(member, "GET", personal, "", 200)["items"].([]any)) != 1 {
			t.Fatal("missing personal export")
		}
		download := f.path("/exports/" + exportID + "/download")
		f.json(member, "GET", download, "", 403)
		f.json(f.owner, "GET", download+"?mode=personal", "", 404)
		res := f.do(member, "GET", download+"?mode=personal", "", nil)
		if res.Code != 200 || res.Header().Get("Content-Type") != "application/zip" {
			t.Fatal(res.Code)
		}
	})
}
