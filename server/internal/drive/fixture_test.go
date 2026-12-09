package drive_test

// The shared fixture of the Drive tests (drive_fixture/mod.rs): a workspace "Orbit" with its owner ("Owner") and a
// project "General", extra members, a local blob store (and an object storage a test can point at a fake S3), and a
// router with the Drive routes (the file routes too) that takes requests as a given user.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/push"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// tuser is a signed-in user: the id and the Authorization header to send (a session token, or an API token for a
// token user).
type tuser struct {
	id   id.ID
	auth string
}

type fixture struct {
	t        *testing.T
	db       *db.Database
	store    *drive.Store
	router   *httpx.Router
	ws       id.ID
	owner    tuser
	project  id.ID
	sessions bool
	pushes   *fakeSender
	// The blob store's root (its temporary directory is blobRoot/temporary), the object storage the uploads
	// stage into, the upload service, Drive's upload service, and the mail store of Save to Drive.
	blobRoot     string
	storage      *files.ObjectStorage
	uploads      *files.UploadService
	driveUploads *drive.Uploads
	mail         *mailstore.Store
}

// mailAppKey is the key of the fixture's mail store.
var mailAppKey = [32]byte{4, 2}

func setup(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := &fixture{t: t, db: database, store: drive.NewStore(database), router: httpx.NewRouter()}
	auth := session.NewAuthenticator(database, session.SecureCookies())
	routes := drive.Register(f.router, auth, f.store, apitokens.NewStore(database))
	f.blobRoot = t.TempDir()
	f.storage = files.NewObjectStorage()
	mutations := files.NewAttachmentMutationCoordinator()
	f.uploads = files.NewUploadService(database, files.NewTieredBlobStore(files.NewLocalBlobStore(f.blobRoot),
		f.storage, mutations), mutations, files.DefaultUploadLimits())
	f.driveUploads = drive.NewUploads(f.store, f.uploads, f.storage)
	f.mail = mailstore.NewStore(database, f.uploads, mailAppKey)
	routes.RegisterFiles(f.router, f.driveUploads, drive.NewSaver(f.driveUploads, f.mail))
	// Member removal, the change to guest and account deletion run Drive's cleanup, as the app sets it.
	hooks.DriveLeaverCleanup = drive.LeaverCleanup
	hooks.DriveAccountCleanup = drive.AccountCleanup
	apitokens.Register(f.router, auth, apitokens.NewStore(database))
	// The Inbox and the notification preferences, which the share tests read and set.
	tasks.Register(f.router, auth, tasks.NewStore(database))
	// One push service per database: it sends through a fake that records the payloads.
	f.pushes = &fakeSender{}
	push.Register(f.router, auth, push.WithSender(database, f.pushes))
	ownerID := testdb.User(t, database, "owner@example.com")
	f.exec("UPDATE users SET display_name = 'Owner' WHERE id = $1", ownerID)
	f.ws = testdb.Workspace(t, database, ownerID, "Orbit")
	f.owner = tuser{ownerID, "Bearer " + testdb.Session(t, database, ownerID)}
	f.project = id.New()
	now := timestamp.Now()
	f.exec("INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, 'General', 'GEN', '#112233', 0, $3, $3)", f.project, f.ws, now)
	return f
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool().ExecContext(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *fixture) execErr(query string, args ...any) error {
	_, err := f.db.Pool().ExecContext(context.Background(), query, args...)
	return err
}

func (f *fixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (f *fixture) text(query string, args ...any) *string {
	f.t.Helper()
	var value *string
	if err := f.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return value
}

// member adds a user to the workspace with role (owner, admin, member or guest) and signs them in.
func (f *fixture) member(name, role string) tuser {
	f.t.Helper()
	email := strings.ToLower(name) + "@example.com"
	userID := testdb.User(f.t, f.db, email)
	f.exec("UPDATE users SET display_name = $1 WHERE id = $2", name, userID)
	testdb.Member(f.t, f.db, f.ws, userID, role)
	return tuser{userID, "Bearer " + testdb.Session(f.t, f.db, userID)}
}

func (f *fixture) personalDrive(owner tuser) id.ID {
	return f.insertDrive("personal", &owner.id, nil, nil)
}

func (f *fixture) sharedDrive(name string, project *id.ID) id.ID {
	return f.insertDrive("shared", nil, &name, project)
}

func (f *fixture) insertDrive(kind string, owner *id.ID, name *string, project *id.ID) id.ID {
	f.t.Helper()
	driveID := id.New()
	f.exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, name, project_id, created_by, created_at, "+
		"updated_at, version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, 0)",
		driveID, f.ws, kind, owner, name, project, f.owner.id, timestamp.Now())
	return driveID
}

func (f *fixture) driveMember(driveID id.ID, u tuser, role string) {
	f.t.Helper()
	f.exec("INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) VALUES ($1, $2, $3, $4, $5)",
		driveID, u.id, role, f.owner.id, timestamp.Now())
}

// item inserts a folder (a file when folder is false) and returns its id.
func (f *fixture) item(driveID id.ID, parent *id.ID, name string, folder bool) id.ID {
	f.t.Helper()
	itemID := id.New()
	kind := "file"
	if folder {
		kind = "folder"
	}
	f.exec("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, "+
		"updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $9, 0)",
		itemID, f.ws, driveID, parent, kind, name, drive.NameKey(name), f.owner.id, timestamp.Now())
	return itemID
}

func (f *fixture) share(itemID id.ID, u tuser, role string) {
	f.t.Helper()
	f.exec("INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ($1, $2, $3, $4, $5)",
		itemID, u.id, role, f.owner.id, timestamp.Now())
}

// tokenUser is an API token of u (an owner or admin) with scopes, as a user that do sends as a bearer.
func (f *fixture) tokenUser(u tuser, scopes ...apitokens.Scope) tuser {
	f.t.Helper()
	issued, err := apitokens.NewStore(f.db).Create(context.Background(), f.ws, u.id, "drive-"+id.New().String(),
		apitokens.Projects{}, scopes, false, nil, "test", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return tuser{u.id, "Bearer " + issued.Token}
}

// path is a session route of Drive: /api/v1/workspaces/{ws}/drive + rest.
func (f *fixture) path(rest string) string {
	return "/api/v1/workspaces/" + f.ws.String() + "/drive" + rest
}

// public is a public API route of Drive.
func (f *fixture) public(rest string) string {
	return "/api/public/v1/workspaces/" + f.ws.String() + "/drive" + rest
}

// do sends a request as u. A JSON body is sent when body is not nil; an empty response body comes back as nil.
func (f *fixture) do(method, path string, u tuser, body any) (int, js) {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request := httptest.NewRequest(method, path, reader)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if u.auth != "" {
		request.Header.Set("Authorization", u.auth)
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	var decoded any
	if recorder.Body.Len() > 0 {
		if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
			decoded = nil
		}
	}
	return recorder.Code, js{decoded}
}

// must is do that fails the test unless the status is want.
func (f *fixture) must(want int, method, path string, u tuser, body any) js {
	f.t.Helper()
	status, value := f.do(method, path, u, body)
	if status != want {
		f.t.Fatalf("%s %s: %d, want %d: %s", method, path, status, want, value)
	}
	return value
}

// actor is the workspace actor of u (guests too), for the access functions.
func (f *fixture) actor(u tuser) (*policy.Actor, bool) {
	f.t.Helper()
	actor, err := access.ChatActor(context.Background(), f.db.Pool(), f.ws, u.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return actor, actor != nil
}

// itemRole is u's role on the item ("" for none).
func (f *fixture) itemRole(u tuser, itemID id.ID) string {
	f.t.Helper()
	actor, ok := f.actor(u)
	if !ok {
		return ""
	}
	role, err := drive.RoleOnItem(context.Background(), f.db.Pool(), f.ws, actor, itemID)
	if err != nil {
		f.t.Fatal(err)
	}
	return role.String()
}

// driveRole is u's role on the drive ("" for none).
func (f *fixture) driveRole(u tuser, driveID id.ID) string {
	f.t.Helper()
	actor, ok := f.actor(u)
	if !ok {
		return ""
	}
	role, err := drive.RoleOnDrive(context.Background(), f.db.Pool(), f.ws, actor, driveID)
	if err != nil {
		f.t.Fatal(err)
	}
	return role.String()
}

func (f *fixture) shareRoot(workspaceID id.ID, u tuser, itemID id.ID) *id.ID {
	f.t.Helper()
	actor, ok := f.actor(u)
	if !ok {
		return nil
	}
	root, err := drive.ShareRoot(context.Background(), f.db.Pool(), workspaceID, actor, itemID)
	if err != nil {
		f.t.Fatal(err)
	}
	return root
}

func (f *fixture) audience(itemID id.ID) []id.ID {
	f.t.Helper()
	ids, err := drive.Audience(context.Background(), f.db.Pool(), f.ws, itemID)
	if err != nil {
		f.t.Fatal(err)
	}
	return sortedIDs(ids)
}

func (f *fixture) visible(u tuser) []id.ID {
	f.t.Helper()
	ids, err := drive.VisibleItemIDs(context.Background(), f.db.Pool(), u.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return ids
}

func sortedIDs(ids []id.ID) []id.ID {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
	return out
}

func ptr[T any](value T) *T { return &value }

// js is a decoded JSON value with lookups for the assertions.
type js struct{ v any }

// at follows keys (strings for objects, ints for arrays); a missing step gives a nil value.
func (j js) at(path ...any) js {
	v := j.v
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := v.(map[string]any)
			if !ok {
				return js{}
			}
			v = object[key]
		case int:
			array, ok := v.([]any)
			if !ok || key < 0 || key >= len(array) {
				return js{}
			}
			v = array[key]
		}
	}
	return js{v}
}

func (j js) str(path ...any) string {
	value, _ := j.at(path...).v.(string)
	return value
}

func (j js) num(path ...any) float64 {
	value, _ := j.at(path...).v.(float64)
	return value
}

func (j js) isNull(path ...any) bool { return j.at(path...).v == nil }

func (j js) list(path ...any) []js {
	array, _ := j.at(path...).v.([]any)
	out := make([]js, len(array))
	for i, value := range array {
		out[i] = js{value}
	}
	return out
}

// strs is the string field key of every element of the array at path.
func (j js) strs(key string, path ...any) []string {
	var out []string
	for _, element := range j.list(path...) {
		out = append(out, element.str(key))
	}
	return out
}

func (j js) String() string {
	encoded, _ := json.Marshal(j.v)
	return string(encoded)
}

func eachBackend(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) { test(t, setup(t, database)) })
}

func expect[T comparable](t *testing.T, got, want T, what string, args ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", fmt.Sprintf(what, args...), got, want)
	}
}

func idsOf(values ...id.ID) []id.ID { return sortedIDs(values) }
