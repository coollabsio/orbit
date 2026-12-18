package session

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
)

// server is an Orbit server with one account (a@b.c / pw), optionally with 2FA.
type server struct {
	twoFactor bool
	down      bool
	tokens    map[string]bool
	loggedOut int
}

func newServer(t *testing.T) (*server, *httptest.Server) {
	s := &server{tokens: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if s.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		authed := s.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/auth/login":
			if !strings.Contains(string(body), `"password":"pw"`) {
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"status":401,"code":"invalid_credentials","detail":"Email or password is incorrect."}`)
				return
			}
			if s.twoFactor {
				_, _ = io.WriteString(w, `{"two_factor_token":"2fa"}`)
				return
			}
			s.tokens["tok"] = true
			_, _ = io.WriteString(w, `{"user":{"id":"u1","email":"a@b.c","display_name":"Ada"},"session_token":"tok"}`)
		case "POST /api/v1/auth/login/two-factor":
			if !strings.Contains(string(body), `"code":"123456"`) {
				w.WriteHeader(422)
				_, _ = io.WriteString(w, `{"status":422,"code":"invalid_code","detail":"The code is not valid."}`)
				return
			}
			s.tokens["tok2"] = true
			_, _ = io.WriteString(w, `{"user":{"id":"u1","email":"a@b.c","display_name":"Ada"},"session_token":"tok2"}`)
		case "GET /api/v1/auth/me":
			if !authed {
				w.WriteHeader(401)
				return
			}
			_, _ = io.WriteString(w, `{"id":"u1","email":"a@b.c","display_name":"Ada"}`)
		case "GET /api/v1/workspaces":
			if !authed {
				w.WriteHeader(401)
				return
			}
			_, _ = io.WriteString(w, `[{"id":"w1","name":"One"},{"id":"w2","name":"Two"}]`)
		case "POST /api/v1/auth/logout":
			s.loggedOut++
			delete(s.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
			w.WriteHeader(204)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return s, srv
}

var ctx = context.Background()

func TestFirstLaunchIsSignedOut(t *testing.T) {
	m := &Manager{Store: &MemoryStore{}, Native: true}
	if s := m.Resume(ctx, ""); s.Phase != SignedOut || s.Error != "" {
		t.Fatalf("Resume = %+v", s)
	}
}

func TestSignInSavesTokenAndChoosesFirstWorkspace(t *testing.T) {
	_, srv := newServer(t)
	store := &MemoryStore{}
	m := &Manager{Store: store, Native: true}
	step, err := m.SignIn(ctx, srv.URL+"/", " a@b.c ", "pw")
	if err != nil {
		t.Fatal(err)
	}
	s := step.State
	if s.Phase != SignedIn || s.User.DisplayName != "Ada" || len(s.Workspaces) != 2 {
		t.Fatalf("state = %+v", s)
	}
	if w, _ := s.Workspace(); w.ID != "w1" {
		t.Errorf("workspace = %s, want the first", w.ID)
	}
	if store.S.Token != "tok" || store.S.Server != srv.URL || store.S.WorkspaceID != "w1" {
		t.Errorf("saved = %+v", store.S)
	}
	if m.Token() != "tok" {
		t.Errorf("client token = %q", m.Token())
	}
}

func TestWrongPasswordShowsServerMessage(t *testing.T) {
	_, srv := newServer(t)
	m := &Manager{Store: &MemoryStore{}, Native: true}
	_, err := m.SignIn(ctx, srv.URL, "a@b.c", "nope")
	if err == nil || err.Error() != "Email or password is incorrect." {
		t.Fatalf("err = %v", err)
	}
	if _, err := m.SignIn(ctx, srv.URL, "", ""); err == nil {
		t.Fatal("empty fields were sent")
	}
	if _, err := m.SignIn(ctx, "", "a@b.c", "pw"); err == nil {
		t.Fatal("an empty server was accepted")
	}
}

func TestTwoFactor(t *testing.T) {
	srvState, srv := newServer(t)
	srvState.twoFactor = true
	m := &Manager{Store: &MemoryStore{}, Native: true}
	step, err := m.SignIn(ctx, srv.URL, "a@b.c", "pw")
	if err != nil || step.TwoFactorToken != "2fa" || step.State.Phase == SignedIn {
		t.Fatalf("step = %+v, %v", step, err)
	}
	if _, err := m.SecondFactor(ctx, srv.URL, step.TwoFactorToken, "000000"); err == nil {
		t.Fatal("a wrong code signed in")
	}
	done, err := m.SecondFactor(ctx, srv.URL, step.TwoFactorToken, "123 456")
	if err != nil || done.State.Phase != SignedIn || m.Token() != "tok2" {
		t.Fatalf("done = %+v, %v", done, err)
	}
}

func TestResumeKeepsWorkspaceAndSurvivesOffline(t *testing.T) {
	srvState, srv := newServer(t)
	srvState.tokens["tok"] = true
	store := &MemoryStore{S: Saved{Server: srv.URL, Token: "tok", WorkspaceID: "w2"}}
	m := &Manager{Store: store, Native: true}
	s := m.Resume(ctx, "")
	if s.Phase != SignedIn {
		t.Fatalf("Resume = %+v", s)
	}
	if w, _ := s.Workspace(); w.ID != "w2" {
		t.Errorf("workspace = %s, want the saved w2", w.ID)
	}

	srvState.down = true
	s = m.Resume(ctx, "")
	if s.Phase != Offline || store.S.Token != "tok" {
		t.Fatalf("a 503 must keep the session: %+v, saved %+v", s, store.S)
	}
	srvState.down = false
	if s = m.Retry(ctx, s); s.Phase != SignedIn {
		t.Fatalf("Retry = %+v", s)
	}
}

func TestRevokedSessionSignsOut(t *testing.T) {
	_, srv := newServer(t)
	store := &MemoryStore{S: Saved{Server: srv.URL, Token: "revoked"}}
	m := &Manager{Store: store, Native: true}
	s := m.Resume(ctx, "")
	if s.Phase != SignedOut || s.Error != ErrSessionEnded || store.S.Token != "" || store.S.Server != srv.URL {
		t.Fatalf("state = %+v, saved = %+v", s, store.S)
	}
}

func TestLater401RunsExpired(t *testing.T) {
	srvState, srv := newServer(t)
	m := &Manager{Store: &MemoryStore{}, Native: true}
	expired := 0
	m.Expired = func() { expired++ }
	step, err := m.SignIn(ctx, srv.URL, "a@b.c", "pw")
	if err != nil {
		t.Fatal(err)
	}
	delete(srvState.tokens, "tok") // revoked in Account → Sessions on another device
	if _, err := m.Client().Me(ctx); err == nil {
		t.Fatal("Me succeeded with a revoked token")
	}
	if expired != 1 {
		t.Fatalf("Expired ran %d times", expired)
	}
	if s := m.Expire(step.State); s.Phase != SignedOut || s.Error != ErrSessionEnded || m.Token() != "" {
		t.Fatalf("Expire = %+v", s)
	}
}

func TestSignOutForgetsTokenButKeepsServer(t *testing.T) {
	srvState, srv := newServer(t)
	store := &MemoryStore{}
	m := &Manager{Store: store, Native: true}
	step, _ := m.SignIn(ctx, srv.URL, "a@b.c", "pw")
	s := m.SignOut(ctx, step.State)
	if s.Phase != SignedOut || srvState.loggedOut != 1 || store.S.Token != "" || store.S.Server != srv.URL || store.S.Email != "a@b.c" {
		t.Fatalf("state = %+v, saved = %+v, logouts %d", s, store.S, srvState.loggedOut)
	}
}

func TestChooseWorkspace(t *testing.T) {
	store := &MemoryStore{}
	m := &Manager{Store: store}
	s := State{Phase: SignedIn, Workspaces: nil}
	s.Workspaces = append(s.Workspaces, wsOf("w1"), wsOf("w2"))
	s = m.ChooseWorkspace(s, "w2")
	if w, _ := s.Workspace(); w.ID != "w2" || store.S.WorkspaceID != "w2" {
		t.Fatalf("chosen %s, saved %+v", w.ID, store.S)
	}
	if s = m.ChooseWorkspace(s, "gone"); s.Saved.WorkspaceID != "w2" {
		t.Error("an unknown workspace was chosen")
	}
	s = m.AddWorkspace(s, wsOf("w3"))
	if w, _ := s.Workspace(); w.ID != "w3" || len(s.Workspaces) != 3 {
		t.Errorf("AddWorkspace chose %s of %d", w.ID, len(s.Workspaces))
	}
}

func TestBrowserUsesCookieAndFixedServer(t *testing.T) {
	_, srv := newServer(t)
	m := &Manager{Store: &MemoryStore{}, Native: false}
	// No cookie yet: the browser shows the sign-in screen without "session ended".
	if s := m.Resume(ctx, srv.URL); s.Phase != SignedOut || s.Error != "" || s.Saved.Server != srv.URL {
		t.Fatalf("Resume = %+v", s)
	}
}

func wsOf(id string) api.Workspace { return api.Workspace{ID: id, Name: id} }
