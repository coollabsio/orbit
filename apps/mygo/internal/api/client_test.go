package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// fake is an Orbit server that answers every route with canned JSON and records what it was asked.
type fake struct {
	mu       sync.Mutex
	calls    []string
	bodies   map[string]string
	auth     []string
	answers  map[string]string
	statuses map[string]int
}

func newFake(t *testing.T) (*fake, *httptest.Server) {
	f := &fake{bodies: map[string]string{}, answers: map[string]string{}, statuses: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, key)
		f.bodies[key] = string(body)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		answer, ok := f.answers[key]
		status := f.statuses[key]
		f.mu.Unlock()
		if status == 0 {
			status = http.StatusOK
		}
		if !ok {
			answer = `{}`
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func TestNormalizeServer(t *testing.T) {
	for in, want := range map[string]string{
		"orbit.example.com":            "https://orbit.example.com",
		" https://Orbit.example.com/ ": "https://Orbit.example.com",
		"http://127.0.0.1:18080":       "http://127.0.0.1:18080",
		"HTTP://localhost:8888/":       "http://localhost:8888",
	} {
		got, err := NormalizeServer(in)
		if err != nil || got != want {
			t.Errorf("NormalizeServer(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "   ", "https://orbit.example.com/app", "https://x.com/?a=1"} {
		if _, err := NormalizeServer(in); err == nil {
			t.Errorf("NormalizeServer(%q) accepted a bad address", in)
		}
	}
}

func TestLoginNativeGetsTokenAndSendsItAfter(t *testing.T) {
	f, srv := newFake(t)
	f.answers["POST /api/v1/auth/login"] = `{"user":{"id":"u1","email":"a@b.c","display_name":"Ada"},"session_token":"tok-1"}`
	f.answers["GET /api/v1/auth/me"] = `{"id":"u1","email":"a@b.c","display_name":"Ada"}`
	token := ""
	c := New(srv.URL, func() string { return token })
	got, err := c.Login(context.Background(), "a@b.c", "pw", true)
	if err != nil || got.Token != "tok-1" || got.User.DisplayName != "Ada" || got.NeedsSecondFactor() {
		t.Fatalf("Login = %+v, %v", got, err)
	}
	var sent map[string]string
	_ = json.Unmarshal([]byte(f.bodies["POST /api/v1/auth/login"]), &sent)
	if sent["email"] != "a@b.c" || sent["password"] != "pw" {
		t.Errorf("login body = %v", sent)
	}
	if f.auth[0] != "" {
		t.Errorf("sign-in sent Authorization %q before having a session", f.auth[0])
	}
	token = got.Token
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.auth[1] != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want the bearer token", f.auth[1])
	}
}

func TestLoginTwoFactor(t *testing.T) {
	f, srv := newFake(t)
	f.answers["POST /api/v1/auth/login"] = `{"two_factor_token":"2fa"}`
	f.answers["POST /api/v1/auth/login/two-factor"] = `{"user":{"id":"u1"},"session_token":"tok-2"}`
	c := New(srv.URL, nil)
	step, err := c.Login(context.Background(), "a@b.c", "pw", true)
	if err != nil || !step.NeedsSecondFactor() || step.TwoFactorToken != "2fa" {
		t.Fatalf("Login = %+v, %v", step, err)
	}
	done, err := c.LoginSecondFactor(context.Background(), step.TwoFactorToken, "123456", true)
	if err != nil || done.Token != "tok-2" {
		t.Fatalf("LoginSecondFactor = %+v, %v", done, err)
	}
	if !strings.Contains(f.bodies["POST /api/v1/auth/login/two-factor"], `"code":"123456"`) {
		t.Errorf("second factor body = %s", f.bodies["POST /api/v1/auth/login/two-factor"])
	}
}

func TestLoginWithoutTokenNativeFails(t *testing.T) {
	f, srv := newFake(t)
	f.answers["POST /api/v1/auth/login"] = `{"user":{"id":"u1"}}`
	if _, err := New(srv.URL, nil).Login(context.Background(), "a", "b", true); err == nil {
		t.Fatal("a native sign-in without a token must fail")
	}
	// In a browser the cookie is the session.
	got, err := New(srv.URL, nil).Login(context.Background(), "a", "b", false)
	if err != nil || got.User.ID != "u1" || got.Token != "" {
		t.Fatalf("browser Login = %+v, %v", got, err)
	}
}

func TestProblemAndUnauthorized(t *testing.T) {
	f, srv := newFake(t)
	f.statuses["GET /api/v1/auth/me"] = 401
	f.answers["GET /api/v1/auth/me"] = `{"status":401,"code":"authentication_required","detail":"A valid session is required."}`
	f.statuses["POST /api/v1/auth/login"] = 401
	f.answers["POST /api/v1/auth/login"] = `{"status":401,"code":"invalid_credentials","detail":"Email or password is incorrect."}`
	expired := 0
	token := "t"
	c := New(srv.URL, func() string { return token })
	c.OnUnauthorized = func() { expired++ }
	_, err := c.Me(context.Background())
	if !EndsSession(err) || !IsCode(err, "authentication_required") || err.Error() != "A valid session is required." {
		t.Fatalf("Me error = %v", err)
	}
	if expired != 1 {
		t.Errorf("OnUnauthorized ran %d times, want 1", expired)
	}
	// A wrong password is a 401 without a session: it ends nothing.
	token = ""
	if _, err := c.Login(context.Background(), "a", "b", true); !IsCode(err, "invalid_credentials") {
		t.Fatalf("Login error = %v", err)
	}
	if expired != 1 {
		t.Errorf("a failed sign-in ran OnUnauthorized")
	}
}

func TestOfflineIsNotSessionEnd(t *testing.T) {
	_, srv := newFake(t)
	srv.Close()
	_, err := New(srv.URL, func() string { return "t" }).Me(context.Background())
	if !errors.Is(err, ErrOffline) || EndsSession(err) {
		t.Fatalf("error = %v, want ErrOffline that keeps the session", err)
	}
}

func TestCursorPagesAreFollowed(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RawQuery)
		if r.URL.Query().Get("cursor") == "" {
			_, _ = io.WriteString(w, `{"items":[{"id":"p1"}],"next_cursor":"c2"}`)
			return
		}
		_, _ = io.WriteString(w, `{"items":[{"id":"p2"}],"next_cursor":null}`)
	}))
	defer srv.Close()
	got, err := New(srv.URL, nil).Projects(context.Background(), "w1")
	if err != nil || len(got) != 2 || got[1].ID != "p2" {
		t.Fatalf("Projects = %+v, %v", got, err)
	}
	if len(asked) != 2 || !strings.Contains(asked[1], "cursor=c2") || !strings.Contains(asked[0], "limit=100") {
		t.Errorf("queries = %v", asked)
	}
}

func TestTaskPageReportsMore(t *testing.T) {
	f, srv := newFake(t)
	f.answers["GET /api/v1/workspaces/w1/tasks"] = `{"items":[{"id":"t1","number":3}],"next_cursor":"x"}`
	items, more, err := New(srv.URL, nil).Tasks(context.Background(), "w1", TaskQuery{View: "mine", Limit: 5})
	if err != nil || len(items) != 1 || !more {
		t.Fatalf("Tasks = %v, %v, %v", items, more, err)
	}
}

func TestUpdateTaskSendsOnlyChanges(t *testing.T) {
	f, srv := newFake(t)
	status := "s2"
	_, err := New(srv.URL, nil).UpdateTask(context.Background(), "w1", "t1", TaskChange{ExpectedVersion: 4, StatusID: &status})
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(f.bodies["PATCH /api/v1/workspaces/w1/tasks/t1"]), &sent)
	if len(sent) != 2 || sent["status_id"] != "s2" || sent["expected_version"] != float64(4) {
		t.Errorf("PATCH body = %v", sent)
	}
}

func TestSendMessageReadsResult(t *testing.T) {
	f, srv := newFake(t)
	f.answers["POST /api/v1/workspaces/w1/chat/conversations/c1/messages"] = `{"result":{"id":"m1","body":"hi"},"events":[],"seq":3}`
	m, err := New(srv.URL, nil).SendMessage(context.Background(), "w1", "c1", "hi", "n1")
	if err != nil || m.ID != "m1" {
		t.Fatalf("SendMessage = %+v, %v", m, err)
	}
	if !strings.Contains(f.bodies["POST /api/v1/workspaces/w1/chat/conversations/c1/messages"], `"nonce":"n1"`) {
		t.Error("the nonce was not sent")
	}
}

// TestRoutesAreInTheContract calls every method of the client and checks that each route it reached is an
// operation of packages/api/src/generated/openapi.json, so a renamed route fails here instead of in the app.
func TestRoutesAreInTheContract(t *testing.T) {
	data, err := os.ReadFile("../../../../packages/api/src/generated/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	type op struct {
		method string
		re     *regexp.Regexp
	}
	var ops []op
	param := regexp.MustCompile(`\\\{[^}]+\\\}`)
	for path, methods := range spec.Paths {
		re := regexp.MustCompile("^" + param.ReplaceAllString(regexp.QuoteMeta(path), `[^/]+`) + "$")
		for m := range methods {
			ops = append(ops, op{strings.ToUpper(m), re})
		}
	}

	f, srv := newFake(t)
	c := New(srv.URL, func() string { return "t" })
	ctx := context.Background()
	w, id := "w1", "x1"
	_, _ = c.AuthOptions(ctx)
	_, _ = c.Login(ctx, "a", "b", false)
	_, _ = c.LoginSecondFactor(ctx, "t", "1", false)
	_, _ = c.Me(ctx)
	_, _ = c.UpdateMe(ctx, ProfileChange{})
	_ = c.Logout(ctx)
	_, _ = c.Sessions(ctx)
	_ = c.RevokeSession(ctx, id)
	_, _ = c.Workspaces(ctx)
	_, _ = c.CreateWorkspace(ctx, "n")
	_, _ = c.Members(ctx, w)
	_, _ = c.Projects(ctx, w)
	_, _ = c.Statuses(ctx, w, id)
	_, _, _ = c.Tasks(ctx, w, TaskQuery{Limit: 1})
	_, _ = c.Task(ctx, w, id)
	_, _ = c.CreateTask(ctx, w, NewTask{})
	_, _ = c.UpdateTask(ctx, w, id, TaskChange{})
	_ = c.TrashTask(ctx, w, Task{ID: id})
	_, _ = c.Comments(ctx, w, id)
	_, _ = c.AddComment(ctx, w, id, "b")
	_, _ = c.Teamspaces(ctx, w)
	_, _ = c.Pages(ctx, w)
	_, _ = c.Page(ctx, w, id)
	_, _ = c.CreatePage(ctx, w, NewPage{})
	_, _ = c.RenamePage(ctx, w, PageSummary{ID: id}, "t")
	_, _ = c.Conversations(ctx, w)
	_, _ = c.ChatCategories(ctx, w)
	_, _ = c.ChatStates(ctx, w)
	_, _ = c.Messages(ctx, w, id, "")
	_, _ = c.SendMessage(ctx, w, id, "b", "n")
	_ = c.MarkConversationRead(ctx, w, id)
	_, _ = c.Notifications(ctx, w, true)
	_ = c.MarkNotificationRead(ctx, w, id)
	_ = c.MarkAllNotificationsRead(ctx, w)
	_, _ = c.RegisterAPNs(ctx, RelayDevice{}, "l")
	_, _ = c.RegisterFCM(ctx, "t", "l")

	if len(f.calls) < 36 {
		t.Fatalf("only %d calls were made", len(f.calls))
	}
	for _, call := range f.calls {
		method, path, _ := strings.Cut(call, " ")
		found := false
		for _, o := range ops {
			if o.method == method && o.re.MatchString(path) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s is not an operation of the OpenAPI contract", call)
		}
	}
}
