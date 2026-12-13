package search_test

// fixture_test.go: the workspace, users and HTTP client behind the ⌘K tests (`GET /search`), port of the
// Fixture of apps/server/tests/unified_search.rs.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// fixture is one workspace ("Orbit", owned by Olivia Owner, with the default project "General") served by the
// task, page, chat and search routes.
type fixture struct {
	t           *testing.T
	database    *db.Database
	router      *httpx.Router
	workspaceID string
	projectID   string
	statusID    string
	// owner is the owner's session cookie.
	owner string
	nonce int
}

func newFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	ctx := context.Background()
	ownerID := testdb.User(t, database, "owner@example.com")
	exec(t, database, "UPDATE users SET display_name = 'Olivia Owner' WHERE id = $1", ownerID)
	workspace, err := workspaces.NewStore(database, false).Create(ctx, ownerID, "Orbit", "test", timestamp.Now())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, database: database, workspaceID: workspace.ID.String()}
	f.projectID = f.text("SELECT id FROM projects WHERE workspace_id = $1", workspace.ID)
	f.statusID = f.text("SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1", f.projectID)
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	var key [32]byte
	for i := range key {
		key[i] = 7
	}
	auth := session.NewAuthenticator(database, session.SecureCookies())
	router := httpx.NewRouter()
	tasks.Register(router, auth, tasks.NewStore(database))
	pages.Register(router, auth, pages.NewStore(database))
	chat.Register(router, auth, chat.NewStore(database).WithUploads(uploads), chat.Services{PublicOrigin: "https://orbit.test", AppKey: &key})
	search.Register(router, auth, search.NewService(database, chat.NewStore(database).WithUploads(uploads),
		mailstore.NewStore(database, uploads, key)))
	f.router = router
	f.owner = cookie(testdb.Session(t, database, ownerID))
	return f
}

func cookie(token string) string { return "__Host-orbit_session=" + token }

func exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}

// text is the one text value of a query.
func (f *fixture) text(query string, args ...any) string {
	f.t.Helper()
	var value string
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatal(err)
	}
	return value
}

// integer is the one integer value of a query.
func (f *fixture) integer(query string, args ...any) int64 {
	f.t.Helper()
	var value int64
	if err := f.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		f.t.Fatal(err)
	}
	return value
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	exec(f.t, f.database, query, args...)
}

// call sends a request with a session cookie and decodes the JSON answer (nil when there is none).
func (f *fixture) call(cookie, method, uri string, body any) (int, any) {
	f.t.Helper()
	var text string
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		text = string(encoded)
	}
	request := httptest.NewRequest(method, uri, strings.NewReader(text))
	request.Header.Set("Cookie", cookie)
	request.Header.Set("x-orbit-csrf", "1")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	var decoded any
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		decoded = nil
	}
	return response.Code, decoded
}

func (f *fixture) uri(path string) string {
	return "/api/v1/workspaces/" + f.workspaceID + path
}

func (f *fixture) task(title, description string) string {
	f.t.Helper()
	status, task := f.call(f.owner, "POST", f.uri("/tasks"), map[string]any{
		"project_id":  f.projectID,
		"status_id":   f.statusID,
		"title":       title,
		"description": description,
	})
	if status != http.StatusCreated {
		f.t.Fatalf("create task: %d %s", status, show(task))
	}
	return get(task, "id").(string)
}

func (f *fixture) page(cookie string, body map[string]any, text string) string {
	f.t.Helper()
	status, page := f.call(cookie, "POST", f.uri("/pages"), body)
	if status != http.StatusCreated {
		f.t.Fatalf("create page: %d %s", status, show(page))
	}
	pageID := get(page, "id").(string)
	if text != "" {
		status, updated := f.call(cookie, "PATCH", f.uri("/pages/"+pageID), map[string]any{
			"expected_version": get(page, "version"),
			"content": []any{map[string]any{"type": "paragraph",
				"content": []any{map[string]any{"type": "text", "text": text}}}},
		})
		if status != http.StatusOK {
			f.t.Fatalf("update page: %d %s", status, show(updated))
		}
	}
	return pageID
}

func (f *fixture) general() string {
	f.t.Helper()
	status, list := f.call(f.owner, "GET", f.uri("/chat/conversations"), nil)
	if status != http.StatusOK {
		f.t.Fatalf("conversations: %d %s", status, show(list))
	}
	for _, conversation := range list.([]any) {
		if get(conversation, "is_default") == true {
			return get(conversation, "id").(string)
		}
	}
	f.t.Fatalf("no default channel: %s", show(list))
	return ""
}

func (f *fixture) message(conversation, body string) string {
	f.t.Helper()
	f.nonce++
	status, sent := f.call(f.owner, "POST", f.uri("/chat/conversations/"+conversation+"/messages"),
		map[string]any{"body": body, "nonce": fmt.Sprintf("n%d", f.nonce)})
	if status < 200 || status > 299 {
		f.t.Fatalf("send: %d %s", status, show(sent))
	}
	return get(sent, "result", "id").(string)
}

// member is a member (or guest) whose rows are inserted directly; it returns its session cookie.
func (f *fixture) member(name, role string) string {
	f.t.Helper()
	userID := testdb.User(f.t, f.database, name+"@example.com")
	f.exec("UPDATE users SET display_name = $1 WHERE id = $2", name, userID)
	workspaceID, err := id.Parse(f.workspaceID)
	if err != nil {
		f.t.Fatal(err)
	}
	testdb.Member(f.t, f.database, workspaceID, userID, role)
	return cookie(testdb.Session(f.t, f.database, userID))
}

func (f *fixture) searchAs(cookie, query string) any {
	f.t.Helper()
	status, results := f.call(cookie, "GET", f.uri("/search?q="+query), nil)
	if status != http.StatusOK {
		f.t.Fatalf("search %q: %d %s", query, status, show(results))
	}
	return results
}

func (f *fixture) search(query string) any {
	f.t.Helper()
	return f.searchAs(f.owner, query)
}

// get walks a decoded JSON value by object keys and array indexes; nil when a step is missing.
func get(value any, path ...any) any {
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

func show(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// hit is one result of a response: its kind and id.
type hit struct{ kind, id string }

// found is every result of a response, top results first.
func found(results any) []hit {
	item := func(item any) hit {
		kind, _ := get(item, "kind").(string)
		var value any
		switch kind {
		case "message":
			value = get(item, "message", "id")
		case "task_comment", "page_comment":
			value = get(item, "comment_id")
		case "pull":
			value = get(item, "number")
		default:
			value = get(item, "id")
		}
		text, ok := value.(string)
		if !ok {
			text = show(value)
		}
		return hit{kind, text}
	}
	all := []hit{}
	for _, value := range get(results, "top").([]any) {
		all = append(all, item(value))
	}
	for _, section := range get(results, "sections").([]any) {
		for _, value := range get(section, "items").([]any) {
			all = append(all, item(value))
		}
	}
	return all
}

func has(results any, kind, itemID string) bool {
	for _, h := range found(results) {
		if h.kind == kind && h.id == itemID {
			return true
		}
	}
	return false
}
