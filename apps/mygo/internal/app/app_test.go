package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/coollabsio/orbit/apps/mygo/internal/session"
)

// orbit is a fake Orbit server with one workspace, one project and two tasks.
type orbit struct {
	mu      sync.Mutex
	calls   []string
	patched map[string]any
}

const wsPath = "/api/v1/workspaces/w1"

func (o *orbit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.calls = append(o.calls, r.Method+" "+r.URL.Path)
	o.mu.Unlock()
	page := func(items string) string { return `{"items":` + items + `,"next_cursor":null}` }
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path != "/api/v1/auth/login" && r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"status":401,"code":"unauthorized","title":"Sign in"}`))
		return
	}
	var out string
	switch r.Method + " " + r.URL.Path {
	case "POST /api/v1/auth/login":
		var in map[string]string
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["password"] != "password" {
			w.WriteHeader(401)
			out = `{"status":401,"code":"invalid_credentials","title":"Wrong email or password","detail":"The email or password is wrong."}`
			break
		}
		out = `{"user":{"id":"u1","email":"ada@example.com","display_name":"Ada"},"session_token":"tok"}`
	case "GET /api/v1/auth/me":
		out = `{"id":"u1","email":"ada@example.com","display_name":"Ada"}`
	case "GET /api/v1/workspaces":
		out = `[{"id":"w1","name":"Acme","role":"owner"}]`
	case "GET " + wsPath + "/members":
		out = page(`[{"id":"m1","user_id":"u1","email":"ada@example.com","display_name":"Ada"}]`)
	case "GET " + wsPath + "/projects":
		out = page(`[{"id":"p1","name":"Foundation","key":"GEN"}]`)
	case "GET " + wsPath + "/projects/p1/statuses":
		out = page(`[{"id":"s1","name":"Todo","category":"unstarted"},{"id":"s2","name":"In Progress","category":"started"},{"id":"s3","name":"Done","category":"completed"}]`)
	case "GET " + wsPath + "/tasks":
		out = page(`[{"id":"t1","project_id":"p1","status_id":"s1","number":1,"title":"Write the docs","priority":"high","version":3},
			{"id":"t2","project_id":"p1","status_id":"s2","number":2,"title":"Ship the app","version":1},
			{"id":"t3","project_id":"p1","status_id":"s3","number":3,"title":"Old work","version":1}]`)
	case "GET " + wsPath + "/tasks/t1":
		out = `{"id":"t1","project_id":"p1","status_id":"s1","number":1,"title":"Write the docs","description":"Some **bold** text","priority":"high","version":3}`
	case "PATCH " + wsPath + "/tasks/t1":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		o.mu.Lock()
		o.patched = in
		o.mu.Unlock()
		out = `{"id":"t1","project_id":"p1","status_id":"s2","number":1,"title":"Write the docs","version":4}`
	case "GET " + wsPath + "/tasks/t1/comments":
		out = page(`[{"id":"c1","author_id":"u1","body":"Looks good","created_at":"2026-01-01T00:00:00Z"}]`)
	case "GET " + wsPath + "/notifications":
		out = page(`[{"id":"n1","kind":"task_assigned","actor_user_id":"u1","created_at":"2026-01-01T00:00:00Z","task_id":"t1"}]`)
	case "GET " + wsPath + "/pages":
		out = page(`[{"id":"pg1","title":"Handbook","updated_at":"2026-01-01T00:00:00Z","private":true}]`)
	case "GET " + wsPath + "/teamspaces":
		out = page(`[]`)
	default:
		w.WriteHeader(404)
		out = `{"status":404,"code":"not_found","title":"Not found"}`
	}
	_, _ = w.Write([]byte(out))
}

// settle runs frames until cond holds, as the app's requests answer on other goroutines.
func settle(t *testing.T, tt *ui.Tester, what string, cond func() bool) {
	t.Helper()
	for range 400 {
		tt.Frame()
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("never showed %s; texts: %q", what, tt.Texts())
}

// typeInto clicks the text field named label and types text.
func typeInto(t *testing.T, tt *ui.Tester, label, text string) {
	t.Helper()
	f, ok := tt.AccessByRole(ui.RoleTextField, label)
	if !ok {
		t.Fatalf("no field %q", label)
	}
	tt.ClickAt(ui.Point{X: f.Bounds.X + f.Bounds.W/2, Y: f.Bounds.Y + f.Bounds.H/2})
	tt.Frame()
	tt.Type(text)
}

func newTester(t *testing.T, saved session.Saved) (*ui.Tester, *orbit, *session.MemoryStore) {
	fake := &orbit{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	if saved.Token != "" {
		saved.Server = srv.URL
	}
	store := &session.MemoryStore{S: saved}
	a := New(Options{Store: store, Native: true, DefaultServer: srv.URL, Now: func() time.Time {
		return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	}})
	tt := ui.NewTester(a.View, 400, 800)
	t.Cleanup(tt.Close)
	return tt, fake, store
}

func TestSignInThenHome(t *testing.T) {
	tt, _, store := newTester(t, session.Saved{})
	settle(t, tt, "the sign-in form", func() bool { return tt.HasText("Sign in") })

	typeInto(t, tt, "Email", "ada@example.com")
	typeInto(t, tt, "Password", "nope")
	if err := tt.Click("Sign in"); err != nil {
		t.Fatal(err)
	}
	settle(t, tt, "the login error", func() bool { return tt.HasText("The email or password is wrong.") })

	typeInto(t, tt, "Password", "")
	for range 4 {
		tt.Key(0, ui.KeyBackspace)
	}
	tt.Type("password")
	if err := tt.Click("Sign in"); err != nil {
		t.Fatal(err)
	}
	settle(t, tt, "the home screen", func() bool { return tt.HasText("Good morning, Ada") && tt.HasText("Write the docs") })
	if store.S.Token != "tok" || store.S.WorkspaceID != "w1" {
		t.Fatalf("saved = %+v", store.S)
	}
	if tt.HasText("Old work") {
		t.Error("home lists a completed task")
	}
	if !tt.HasText("Handbook") || !tt.HasText("You were assigned a task") {
		t.Errorf("home misses pages or activity: %q", tt.Texts())
	}
}

func signedIn(t *testing.T) (*ui.Tester, *orbit) {
	tt, fake, _ := newTester(t, session.Saved{Token: "tok", WorkspaceID: "w1"})
	settle(t, tt, "the home screen", func() bool { return tt.HasText("Write the docs") })
	return tt, fake
}

func TestTasksGroupByStatus(t *testing.T) {
	tt, _ := signedIn(t)
	if err := tt.Click("Tasks"); err != nil {
		t.Fatal(err)
	}
	settle(t, tt, "the task list", func() bool { return tt.HasText("In Progress") && tt.HasText("Ship the app") })
	texts := strings.Join(tt.Texts(), "|")
	if strings.Index(texts, "In Progress") > strings.Index(texts, "Todo") {
		t.Errorf("started tasks do not come first: %s", texts)
	}
	if !strings.Contains(texts, "GEN-1") {
		t.Errorf("no task key: %s", texts)
	}
}

func TestTaskDetailAndStatusChange(t *testing.T) {
	tt, fake := signedIn(t)
	if err := tt.Click("Write the docs"); err != nil {
		t.Fatal(err)
	}
	settle(t, tt, "the task", func() bool { return tt.HasText("Looks good") && tt.HasText("bold") })
	if err := tt.Click("Status"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("In Progress"); err != nil {
		t.Fatal(err)
	}
	settle(t, tt, "the PATCH", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.patched != nil
	})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.patched["status_id"] != "s2" || fake.patched["expected_version"] != float64(3) {
		t.Errorf("patch = %v", fake.patched)
	}
	if _, ok := fake.patched["title"]; ok {
		t.Errorf("patch sends unchanged fields: %v", fake.patched)
	}
}

func TestExpiredSessionShowsSignIn(t *testing.T) {
	tt, _, store := newTester(t, session.Saved{Token: "revoked", WorkspaceID: "w1"})
	settle(t, tt, "the sign-in form", func() bool { return tt.HasText(session.ErrSessionEnded) })
	if store.S.Token != "" {
		t.Errorf("a revoked token was kept")
	}
}
