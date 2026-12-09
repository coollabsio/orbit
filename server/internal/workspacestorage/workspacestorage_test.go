package workspacestorage_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspacestorage"
)

type client struct {
	t      *testing.T
	router *httpx.Router
	token  string
}

func (c client) call(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	recorder := httptest.NewRecorder()
	c.router.ServeHTTP(recorder, request)
	var decoded map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder.Code, decoded
}

type fixture struct {
	owner, admin, member, guest client
	workspaceID, ownerID, task  id.ID
	base                        string
}

func setup(t *testing.T, database *db.Database) fixture {
	t.Helper()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	router := httpx.NewRouter()
	auth := session.NewAuthenticator(database, session.SecureCookies())
	key := config.AppKey{1}
	workspacestorage.Register(router, auth, workspacestorage.NewStore(database, uploads),
		workspacestorage.Services{Environment: &config.InstanceConfig{}, AppKey: &key})
	attachments.Register(router, auth, attachments.NewStore(database, uploads))
	f := fixture{ownerID: testdb.User(t, database, "owner@example.com")}
	f.workspaceID = testdb.Workspace(t, database, f.ownerID, "Acme")
	as := func(email, role string) client {
		userID := testdb.User(t, database, email)
		testdb.Member(t, database, f.workspaceID, userID, role)
		return client{t, router, testdb.Session(t, database, userID)}
	}
	f.owner = client{t, router, testdb.Session(t, database, f.ownerID)}
	f.admin, f.member, f.guest = as("admin@example.com", "admin"), as("member@example.com", "member"),
		as("guest@example.com", "guest")
	projectID, statusID, now := id.New(), id.New(), timestamp.Now()
	f.task = id.New()
	exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) "+
		"VALUES ($1, $2, 'Open', 'OPEN', '#112233', $3, $4)", projectID, f.workspaceID, now, now)
	exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
		"position, created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
		statusID, f.workspaceID, projectID, now, now)
	exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 'Attachment task', $5, $6, $7)", f.task, f.workspaceID, projectID, statusID, f.ownerID, now, now)
	f.base = "/api/v1/workspaces/" + f.workspaceID.String() + "/storage"
	return f
}

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// blob inserts a stored file of the workspace, and a task attachment of it for each name.
func (f fixture) blob(t *testing.T, database *db.Database, size int64, names ...string) id.ID {
	t.Helper()
	blobID, now := id.New(), timestamp.Now()
	exec(t, database, "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
		"quarantine_until) VALUES ($1, $2, $3, $4, $5, $6, $7)", blobID, f.workspaceID, blobID.String(), size,
		"blobs/"+blobID.String(), now, now)
	for _, name := range names {
		exec(t, database, "INSERT INTO attachment_references (id, workspace_id, task_id, owner_id, blob_id, display_name, "+
			"media_type, byte_size, created_at) VALUES ($1, $2, $3, $4, $5, $6, 'text/plain', $7, $8)",
			id.New(), f.workspaceID, f.task, f.ownerID, blobID, name, size, now)
	}
	return blobID
}

func compact(v any) string {
	encoded, _ := json.Marshal(v)
	return string(encoded)
}

// Admins see the largest files with where they are used; names in private places stay hidden, and members see
// the totals only.
func TestLargestFilesHidePrivateNames(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		f.blob(t, database, 100, "first.txt", "again.txt")
		f.blob(t, database, 2000, "big.bin")
		f.blob(t, database, 5000)
		secret := f.blob(t, database, 10000)
		exec(t, database, "INSERT INTO chat_message_files (id, workspace_id, blob_id, file_name, mime_type, size_bytes, "+
			"uploaded_by, created_at) VALUES ($1, $2, $3, 'secret.bin', 'application/octet-stream', 10000, $4, $5)",
			id.New(), f.workspaceID, secret, f.ownerID, timestamp.Now())
		status, storage := f.owner.call("GET", f.base+"?files=3&offset=1", "")
		for _, file := range storage["largest_files"].([]any) {
			delete(file.(map[string]any), "id")
		}
		want := `[{"byte_size":5000,"name":null,"uses":[]},` +
			`{"byte_size":2000,"name":"big.bin","uses":[{"kind":"task","title":"Attachment task"}]},` +
			`{"byte_size":100,"name":"again.txt","uses":[{"kind":"task","title":"Attachment task"}]}]`
		if status != http.StatusOK || compact(storage["largest_files"]) != want || storage["file_count"] != 4.0 ||
			storage["used_bytes"] != 17100.0 || storage["quota_bytes"] != 1e9 {
			t.Fatalf("owner: %d %v", status, compact(storage))
		}
		_, first := f.admin.call("GET", f.base+"?files=1", "")
		if got := compact(first["largest_files"].([]any)[0].(map[string]any)["uses"]); got != `[{"kind":"private","title":null}]` {
			t.Fatalf("private use: %s", got)
		}
		status, storage = f.member.call("GET", f.base, "")
		if status != http.StatusOK || compact(storage["largest_files"]) != "[]" || storage["file_count"] != 0.0 ||
			storage["used_bytes"] != 17100.0 {
			t.Fatalf("member: %d %v", status, storage)
		}
		if status, body := f.guest.call("GET", f.base, ""); status != http.StatusNotFound {
			t.Fatalf("guest: %d %v", status, body)
		}
	})
}

// An admin deletes a stored file: its attachments stay and say so, it stops counting, and a guest is refused like
// a member (403, a member of the workspace without the permission).
func TestAdminsDeleteAStoredFile(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		blobID := f.blob(t, database, 300, "gone.txt")
		path := f.base + "/files/" + blobID.String()
		for name, c := range map[string]client{"member": f.member, "guest": f.guest} {
			if status, body := c.call("DELETE", path, ""); status != http.StatusForbidden ||
				body["code"] != "workspace_action_forbidden" {
				t.Fatalf("%s: %d %v", name, status, body)
			}
		}
		if status, body := f.admin.call("DELETE", path, ""); status != http.StatusNoContent {
			t.Fatalf("admin: %d %v", status, body)
		}
		if status, _ := f.admin.call("DELETE", path, ""); status != http.StatusNotFound {
			t.Fatalf("again: %d", status)
		}
		attachmentsPath := "/api/v1/workspaces/" + f.workspaceID.String() + "/tasks/" + f.task.String() + "/attachments"
		_, list := f.member.call("GET", attachmentsPath, "")
		item := list["items"].([]any)[0].(map[string]any)
		if item["deleted"] != true {
			t.Fatalf("attachment: %v", item)
		}
		request := httptest.NewRequest("GET", attachmentsPath+"/"+item["id"].(string)+"/download", nil)
		request.Header.Set("Authorization", "Bearer "+f.member.token)
		recorder := httptest.NewRecorder()
		f.member.router.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusGone || recorder.Header().Get("Content-Type") != "image/svg+xml" {
			t.Fatalf("download: %d %v", recorder.Code, recorder.Header())
		}
		if _, storage := f.owner.call("GET", f.base, ""); storage["used_bytes"] != 0.0 {
			t.Fatalf("still counted: %v", storage)
		}
		var audits int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM audit_events WHERE action = 'storage_file.deleted'").Scan(&audits)
		if audits != 1 {
			t.Fatalf("%d audit rows", audits)
		}
	})
}

// Only owners and admins see the bucket settings; a bucket must be on the public internet; a removed bucket stays
// until its files moved back.
func TestWorkspaceBucket(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		bucket := f.base + "/bucket"
		if status, body := f.owner.call("GET", bucket, ""); status != http.StatusOK || body["s3"] != nil || body["checking"] != false {
			t.Fatalf("no bucket: %d %v", status, body)
		}
		if status, _ := f.member.call("GET", bucket, ""); status != http.StatusForbidden {
			t.Fatalf("member: %d", status)
		}
		if status, _ := f.guest.call("GET", bucket, ""); status != http.StatusNotFound {
			t.Fatalf("guest: %d", status)
		}
		status, body := f.owner.call("PUT", bucket, `{"endpoint":"https://10.0.0.1","bucket":"orbit","access_key_id":"k",`+
			`"secret_access_key":"s"}`)
		if status != http.StatusUnprocessableEntity ||
			body["detail"] != "endpoint: invalid object storage settings: endpoint must be an https URL on the public internet" {
			t.Fatalf("private endpoint: %d %v", status, body)
		}
		status, body = f.owner.call("PUT", bucket, `{"endpoint":"https://s3.example.com","bucket":"orbit","access_key_id":"k"}`)
		if status != http.StatusUnprocessableEntity || body["detail"] != "secret_access_key: enter the secret key." {
			t.Fatalf("no secret: %d %v", status, body)
		}
		exec(t, database, "INSERT INTO workspace_storage (workspace_id, endpoint, region, bucket, prefix, access_key_id, "+
			"secret_access_key, path_style, active, updated_at) VALUES ($1, 'https://s3.example.com', 'us-east-1', "+
			"'orbit', 'files', 'k', $2, 1, 1, $3)", f.workspaceID, []byte{1}, timestamp.Now())
		_, body = f.admin.call("GET", bucket, "")
		if compact(body) != `{"checking":true,"files_to_move":0,"move_error":null,"removing":false,`+
			`"s3":{"access_key_id":"k","bucket":"orbit","endpoint":"https://s3.example.com","path_style":true,`+
			`"prefix":"files","region":"us-east-1"}}` {
			t.Fatalf("saved: %s", compact(body))
		}
		if status, body = f.owner.call("DELETE", bucket, ""); status != http.StatusOK || body["removing"] != true {
			t.Fatalf("remove: %d %v", status, body)
		}
		f.owner.call("DELETE", bucket, "")
		var audits int64
		database.Pool().QueryRow("SELECT COUNT(*) FROM audit_events WHERE action = 'workspace.storage_removed'").Scan(&audits)
		if audits != 1 {
			t.Fatalf("%d audit rows for two removals", audits)
		}
	})
}
