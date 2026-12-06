package chat_test

// c2_world_test.go: the helpers of the c2 tests (files, emoji, stickers, safety, integrations, link previews and
// the image proxy): a world with chosen services, named users, multipart uploads and raw downloads.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// c2PNG is a 1×1 PNG.
var c2PNG = []byte("\x89\x50\x4e\x47\x0d\x0a\x1a\x0a\x00\x00\x00\x0d\x49\x48\x44\x52\x00\x00\x00\x01\x00\x00\x00\x01\x08\x04\x00\x00\x00\xb5\x1c\x0c\x02\x00\x00\x00\x0b\x49\x44\x41\x54\x78\xda\x63\x64\xf8\x0f\x00\x01\x05\x01\x01\x27\x18\xe3\x66\x00\x00\x00\x00\x49\x45\x4e\x44\xae\x42\x60\x82")

// c2GIF is a 1×1 GIF.
var c2GIF = []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff\x2c\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02\x44\x01\x00\x3b")

// c2Each runs test on SQLite and, with ORBIT_TEST_POSTGRES_URL, on Postgres databases named go_d6_c2_*.
func c2Each(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d6_c2_", test)
}

// c2World is newWorld with services set by edit (after the defaults of newWorld). The owner is named Owner.
func c2World(t *testing.T, database *db.Database, edit func(*chat.Services)) (*world, user) {
	t.Helper()
	router := httpx.NewRouter()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	services := chat.Services{PublicOrigin: "https://orbit.test", AppKey: &[32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7,
		7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}, Development: true}
	if edit != nil {
		edit(&services)
	}
	chat.Register(router, session.NewAuthenticator(database, session.SecureCookies()),
		chat.NewStore(database).WithUploads(uploads), services)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	ownerID := c2UserRow(t, database, "owner@example.com", "Owner")
	w := &world{t: t, database: database, server: server, workspace: testdb.Workspace(t, database, ownerID, "Orbit")}
	return w, user{w, ownerID, testdb.Session(t, database, ownerID)}
}

func c2UserRow(t *testing.T, database *db.Database, email, name string) id.ID {
	t.Helper()
	userID := id.New()
	c2Exec(t, database, "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, "+
		"updated_at) VALUES ($1, $2, $3, $4, '!', $5, $6)", userID, email, email, name, timestamp.Now(), timestamp.Now())
	return userID
}

// c2Join adds a user named name (email name@example.com) with role to the workspace and signs it in.
func (w *world) c2Join(name, role string) user {
	w.t.Helper()
	userID := c2UserRow(w.t, w.database, name+"@example.com", name)
	testdb.Member(w.t, w.database, w.workspace, userID, role)
	return user{w, userID, testdb.Session(w.t, w.database, userID)}
}

// c2Outsider is a signed-in user named name outside the workspace.
func (w *world) c2Outsider(name string) user {
	w.t.Helper()
	userID := c2UserRow(w.t, w.database, name+"@example.com", name)
	return user{w, userID, testdb.Session(w.t, w.database, userID)}
}

func c2Exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// c2Count is the number a SELECT COUNT(…) answers.
func c2Count(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// c2Strings is the one text column of the rows a query answers.
func c2Strings(t *testing.T, database *db.Database, query string, args ...any) []string {
	t.Helper()
	rows, err := database.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		out = append(out, value)
	}
	return out
}

// c2Upload posts content as the multipart field `file` (file name filename) to path, a path under the server
// (with its query). It returns the status and the decoded answer.
func (u user) c2Upload(path, filename string, content []byte) (int, map[string]any) {
	u.w.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	part, err := form.CreatePart(header)
	if err != nil {
		u.w.t.Fatal(err)
	}
	part.Write(content)
	form.Close()
	request, err := http.NewRequest("POST", u.w.server.URL+path, &body)
	if err != nil {
		u.w.t.Fatal(err)
	}
	request.Header.Set("Content-Type", form.FormDataContentType())
	if u.token != "" {
		request.Header.Set("Authorization", "Bearer "+u.token)
	}
	status, _, answer := c2Do(u.w.t, request)
	decoded := map[string]any{}
	if len(answer) > 0 {
		if err := json.Unmarshal(answer, &decoded); err != nil {
			decoded = map[string]any{"raw": string(answer)}
		}
	}
	return status, decoded
}

// c2File uploads a chat file (width 640, height 400); it must be created.
func (u user) c2File(name string, content []byte) map[string]any {
	u.w.t.Helper()
	status, file := u.c2Upload(u.w.path("/chat/files?width=640&height=400"), name, content)
	if status != http.StatusCreated {
		u.w.t.Fatalf("upload %s: status %d: %v", name, status, file)
	}
	return file
}

// c2Get is a GET of a path under the server with the user's session; it returns the status, the headers and the
// raw body.
func (u user) c2Get(path string) (int, http.Header, []byte) {
	u.w.t.Helper()
	request, err := http.NewRequest("GET", u.w.server.URL+path, nil)
	if err != nil {
		u.w.t.Fatal(err)
	}
	if u.token != "" {
		request.Header.Set("Authorization", "Bearer "+u.token)
	}
	return c2Do(u.w.t, request)
}

func c2Do(t *testing.T, request *http.Request) (int, http.Header, []byte) {
	t.Helper()
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, body
}

// c2Path is the path and query of an absolute URL the server answered.
func c2Path(t *testing.T, raw string) string {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.RequestURI()
}

// c2Expect fails unless the call answers want (and code, when not empty); it returns the answer.
func (u user) c2Expect(want int, code, method, rest string, body any) map[string]any {
	u.w.t.Helper()
	status, decoded := u.call(method, rest, body)
	object, _ := decoded.(map[string]any)
	if status != want {
		u.w.t.Fatalf("%s %s: status %d, want %d: %v", method, rest, status, want, decoded)
	}
	if code != "" && object["code"] != code {
		u.w.t.Fatalf("%s %s: code %v, want %s: %v", method, rest, object["code"], code, decoded)
	}
	return object
}
