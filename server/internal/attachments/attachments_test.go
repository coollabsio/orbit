package attachments_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

var png = []byte("\x89PNG\r\n\x1a\nnot really a png")

// client calls the routes as one signed-in user, through the router (without the platform middleware).
type client struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (r response) json(t *testing.T) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(r.body, &decoded); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	return decoded
}

func (c client) do(method, path, contentType string, body io.Reader) response {
	c.t.Helper()
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("Authorization", "Bearer "+c.token)
	recorder := httptest.NewRecorder()
	c.router.ServeHTTP(recorder, request)
	return response{recorder.Code, recorder.Header(), recorder.Body.Bytes()}
}

// upload sends one file as the multipart field "file".
func (c client) upload(method, path, name string, data []byte) response {
	c.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, _ := writer.CreateFormFile("file", name)
	part.Write(data)
	writer.Close()
	return c.do(method, path, writer.FormDataContentType(), &body)
}

type fixture struct {
	database                      *db.Database
	attachmentsDir                string
	owner, admin, member, guest   client
	outsider                      client
	workspaceID, projectID        id.ID
	privateProjectID, privateTask id.ID
	task                          string // the task's path
}

func setup(t *testing.T, database *db.Database) fixture {
	t.Helper()
	dir := t.TempDir()
	mutations := files.NewAttachmentMutationCoordinator()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(dir), mutations, files.DefaultUploadLimits())
	router := httpx.NewRouter()
	attachments.Register(router, session.NewAuthenticator(database, session.SecureCookies()),
		attachments.NewStore(database, uploads))
	f := fixture{database: database, attachmentsDir: dir}
	ownerID := testdb.User(t, database, "owner@example.com")
	f.workspaceID = testdb.Workspace(t, database, ownerID, "Acme")
	as := func(email, role string) client {
		userID := testdb.User(t, database, email)
		if role != "" {
			testdb.Member(t, database, f.workspaceID, userID, role)
		}
		return client{t, router, testdb.Session(t, database, userID)}
	}
	f.owner = client{t, router, testdb.Session(t, database, ownerID)}
	f.admin, f.member, f.guest = as("admin@example.com", "admin"), as("member@example.com", "member"),
		as("guest@example.com", "guest")
	f.outsider = as("outsider@example.com", "")
	var taskID id.ID
	f.projectID, taskID = project(t, database, f.workspaceID, ownerID, "OPEN", false)
	f.privateProjectID, f.privateTask = project(t, database, f.workspaceID, ownerID, "PRIV", true)
	f.task = "/api/v1/workspaces/" + f.workspaceID.String() + "/tasks/" + taskID.String()
	return f
}

// project inserts a project with one status and one task.
func project(t *testing.T, database *db.Database, workspaceID, creator id.ID, key string, private bool) (id.ID, id.ID) {
	t.Helper()
	projectID, statusID, taskID, now := id.New(), id.New(), id.New(), timestamp.Now()
	privateFlag := int64(0)
	if private {
		privateFlag = 1
	}
	exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#112233', $5, $6, $7)", projectID, workspaceID, key, key, privateFlag, now, now)
	exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
		"position, created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
		statusID, workspaceID, projectID, now, now)
	exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 'Attachment task', $5, $6, $7)", taskID, workspaceID, projectID, statusID, creator, now, now)
	return projectID, taskID
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func items(t *testing.T, page map[string]any) []string {
	t.Helper()
	var names []string
	for _, item := range page["items"].([]any) {
		names = append(names, item.(map[string]any)["display_name"].(string))
	}
	return names
}

// Reading a comment's files is open to every member; adding or removing one follows the comment's edit rule.
func TestOnlyTheAuthorChangesTheFilesOfAComment(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		created := f.member.upload("POST", f.task+"/comments/attachments", "mine.png", png)
		if created.status != http.StatusCreated {
			t.Fatalf("attachment comment: %d %s", created.status, created.body)
		}
		body := created.json(t)
		comment := body["comment"].(map[string]any)
		if comment["body"] != "" || comment["body_json"] != nil || comment["can_edit"] != true {
			t.Fatalf("comment: %v", comment)
		}
		files := f.task + "/comments/" + comment["id"].(string) + "/attachments"
		first := body["attachments"].([]any)[0].(map[string]any)["id"].(string)
		for _, other := range []client{f.owner, f.admin} {
			if r := other.upload("POST", files, "theirs.png", png); r.status != http.StatusForbidden ||
				r.json(t)["code"] != "task_action_forbidden" {
				t.Fatalf("other's upload: %d %s", r.status, r.body)
			}
			if r := other.do("DELETE", files+"/"+first, "", nil); r.status != http.StatusForbidden {
				t.Fatalf("other's delete: %d %s", r.status, r.body)
			}
		}
		if r := f.member.upload("POST", files, "more.png", png); r.status != http.StatusCreated {
			t.Fatalf("author's upload: %d %s", r.status, r.body)
		}
		if r := f.owner.do("GET", files, "", nil); r.status != http.StatusOK || len(items(t, r.json(t))) != 2 {
			t.Fatalf("owner reads: %d %s", r.status, r.body)
		}
		if r := f.member.do("DELETE", files+"/"+first, "", nil); r.status != http.StatusNoContent {
			t.Fatalf("author's delete: %d %s", r.status, r.body)
		}
	})
}

// Lists page with a cursor of their own scope; inline files stay out of the list but download.
func TestListsPageAndLeaveOutInlineFiles(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
			if r := f.owner.upload("POST", f.task+"/attachments", name, []byte(name)); r.status != http.StatusCreated {
				t.Fatalf("upload: %d %s", r.status, r.body)
			}
		}
		inline := f.owner.upload("POST", f.task+"/attachments?inline=1", "pasted.txt", []byte("pasted"))
		first := f.member.do("GET", f.task+"/attachments?limit=2", "", nil).json(t)
		cursor, _ := first["next_cursor"].(string)
		if got := strings.Join(items(t, first), ","); got != "a.txt,b.txt" || cursor == "" {
			t.Fatalf("first page: %v", first)
		}
		second := f.member.do("GET", f.task+"/attachments?limit=2&cursor="+cursor, "", nil).json(t)
		if got := strings.Join(items(t, second), ","); got != "c.txt" || second["next_cursor"] != nil {
			t.Fatalf("second page: %v", second)
		}
		download := f.member.do("GET", f.task+"/attachments/"+inline.json(t)["id"].(string)+"/download", "", nil)
		if download.status != http.StatusOK || string(download.body) != "pasted" {
			t.Fatalf("inline download: %d %s", download.status, download.body)
		}
		comment := f.member.upload("POST", f.task+"/comments/attachments", "c.png", png).json(t)["comment"].(map[string]any)
		r := f.member.do("GET", f.task+"/comments/"+comment["id"].(string)+"/attachments?cursor="+cursor, "", nil)
		if r.status != http.StatusBadRequest || r.json(t)["code"] != "invalid_cursor" {
			t.Fatalf("task cursor on a comment: %d %s", r.status, r.body)
		}
	})
}

// Who may not see the task gets 404 before the upload body is read: a body that is not multipart is not looked at.
func TestAccessIsCheckedBeforeTheBodyAndHidden(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		private := "/api/v1/workspaces/" + f.workspaceID.String() + "/tasks/" + f.privateTask.String() + "/attachments"
		for name, c := range map[string]struct {
			client client
			path   string
		}{"outsider": {f.outsider, f.task + "/attachments"}, "guest": {f.guest, f.task + "/attachments"},
			"member, private project": {f.member, private}} {
			r := c.client.do("POST", c.path, "application/json", strings.NewReader("{}"))
			if r.status != http.StatusNotFound || r.json(t)["code"] != "attachment_not_found" {
				t.Fatalf("%s: %d %s", name, r.status, r.body)
			}
		}
		if r := f.admin.upload("POST", private, "a.txt", []byte("a")); r.status != http.StatusCreated {
			t.Fatalf("admin sees private projects: %d %s", r.status, r.body)
		}
		var pending int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM pending_uploads").Scan(&pending)
		if pending != 1 {
			t.Fatalf("refused requests staged files: %d pending uploads", pending)
		}
	})
}

// Two references share one blob; the blob is quarantined only when its last reference goes.
func TestDeletingTheLastReferenceQuarantinesTheBlob(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		first := f.owner.upload("POST", f.task+"/attachments", "one.png", png).json(t)["id"].(string)
		second := f.owner.upload("POST", f.task+"/attachments", "two.png", png).json(t)["id"].(string)
		quarantine := func() int64 {
			var until int64
			if err := database.Pool().QueryRow("SELECT quarantine_until FROM attachment_blobs").Scan(&until); err != nil {
				t.Fatal(err)
			}
			return until
		}
		before := quarantine()
		f.member.do("DELETE", f.task+"/attachments/"+first, "", nil)
		if quarantine() != before {
			t.Fatal("a blob with a reference left was quarantined again")
		}
		start := timestamp.Now().Int64()
		if r := f.member.do("DELETE", f.task+"/attachments/"+second, "", nil); r.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", r.status, r.body)
		}
		if until := quarantine(); until < start+24*60*60*1000 {
			t.Fatalf("quarantine_until %d is not a day after %d", until, start)
		}
		if r := f.member.do("DELETE", f.task+"/attachments/"+second, "", nil); r.status != http.StatusNotFound {
			t.Fatalf("second delete: %d", r.status)
		}
	})
}

// The quota counts each stored file once, so the same bytes again still fit.
func TestUploadsStayWithinTheStorageQuota(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		exec(t, database, "UPDATE instance_settings SET workspace_storage_quota_bytes = 100 WHERE id = 1")
		fill := bytes.Repeat([]byte("a"), 80)
		if r := f.owner.upload("POST", f.task+"/attachments", "a.txt", fill); r.status != http.StatusCreated {
			t.Fatalf("first: %d %s", r.status, r.body)
		}
		if r := f.owner.upload("POST", f.task+"/attachments", "again.txt", fill); r.status != http.StatusCreated {
			t.Fatalf("same bytes: %d %s", r.status, r.body)
		}
		r := f.owner.upload("POST", f.task+"/comments/attachments", "b.txt", bytes.Repeat([]byte("b"), 30))
		if r.status != http.StatusRequestEntityTooLarge || r.json(t)["code"] != "storage_quota_exceeded" {
			t.Fatalf("over the quota: %d %s", r.status, r.body)
		}
		var comments int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM task_comments").Scan(&comments)
		if comments != 0 {
			t.Fatal("a refused attachment comment was created")
		}
	})
}

// The icon is stored as a blob; a manager sets and removes it, members read it, and an icon whose file is gone
// is removed on read.
func TestProjectIconLifecycle(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		icon := "/api/v1/workspaces/" + f.workspaceID.String() + "/projects/" + f.projectID.String() + "/icon"
		if r := f.member.upload("PUT", icon, "i.png", png); r.status != http.StatusForbidden {
			t.Fatalf("member: %d %s", r.status, r.body)
		}
		if r := f.owner.upload("PUT", icon, "i.txt", []byte("text")); r.status != http.StatusUnprocessableEntity ||
			r.json(t)["instance"] != "/api/v1/workspaces/{workspace_id}/projects/{project_id}/icon" {
			t.Fatalf("not an image: %d %s", r.status, r.body)
		}
		set := f.owner.upload("PUT", icon, "i.png", png)
		url, _ := set.json(t)["icon_url"].(string)
		if set.status != http.StatusOK || !strings.HasPrefix(url, icon+"?v=") {
			t.Fatalf("set: %d %s", set.status, set.body)
		}
		got := f.member.do("GET", url, "", nil)
		if got.status != http.StatusOK || !bytes.Equal(got.body, png) || got.header.Get("Content-Type") != "image/png" ||
			got.header.Get("Cache-Control") != "private, max-age=31536000, immutable" {
			t.Fatalf("get: %d %v", got.status, got.header)
		}
		if r := f.guest.do("GET", icon, "", nil); r.status != http.StatusNotFound {
			t.Fatalf("guest: %d", r.status)
		}
		removed := f.admin.do("DELETE", icon, "", nil)
		if removed.status != http.StatusOK || removed.json(t)["icon_url"] != nil {
			t.Fatalf("remove: %d %s", removed.status, removed.body)
		}
		if r := f.member.do("GET", icon, "", nil); r.status != http.StatusNotFound {
			t.Fatalf("after remove: %d", r.status)
		}

		f.owner.upload("PUT", icon, "i.png", png)
		var key string
		database.Pool().QueryRow("SELECT b.storage_key FROM project_icons i JOIN attachment_blobs b ON b.id = i.blob_id").Scan(&key)
		if err := os.Remove(filepath.Join(f.attachmentsDir, key)); err != nil {
			t.Fatal(err)
		}
		if r := f.member.do("GET", icon, "", nil); r.status != http.StatusNotFound {
			t.Fatalf("missing file: %d", r.status)
		}
		var icons int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM project_icons").Scan(&icons)
		if icons != 0 {
			t.Fatal("the icon of a missing file stayed")
		}
	})
}
