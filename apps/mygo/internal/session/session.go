// Package session is the app's account state: which server it talks to, the saved session, the signed-in user and
// the workspace chosen. It has no UI; the views keep its State in a signal and call its steps off the main thread.
//
// The rules are the Expo app's (apps/mobile/src/session-context.tsx): a saved session is checked with `/auth/me` at
// launch; a 401 ends it, while a network error or a 5xx keeps it ("offline", with Retry); a 401 on any later request
// ends it too ("Your session ended. Sign in again.").
package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
)

// Saved is what the app keeps between launches. Token is the bearer token of native builds; in a browser it is
// empty and the session is the server's cookie.
type Saved struct {
	Server      string `json:"server"`
	Token       string `json:"-"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Email       string `json:"email,omitempty"`
}

// Store keeps Saved. Native builds put the token in the system keychain and the rest in preferences.
type Store interface {
	Load() (Saved, error)
	Save(Saved) error
}

type Phase int

const (
	Loading Phase = iota
	SignedOut
	// Offline: the saved session could not be checked; it is kept, and Retry checks it again.
	Offline
	SignedIn
)

func (p Phase) String() string {
	return [...]string{"loading", "signed out", "offline", "signed in"}[p]
}

// State is one value of the account state. Steps return a new State and never change the one they got.
type State struct {
	Phase Phase
	// Error is shown on the sign-in screen (SignedOut) or the offline screen.
	Error      string
	Saved      Saved
	User       api.User
	Workspaces []api.Workspace
}

// Workspace is the chosen workspace: the saved one if the user still has it, else the first.
func (s State) Workspace() (api.Workspace, bool) {
	for _, w := range s.Workspaces {
		if w.ID == s.Saved.WorkspaceID {
			return w, true
		}
	}
	if len(s.Workspaces) > 0 {
		return s.Workspaces[0], true
	}
	return api.Workspace{}, false
}

// ErrSessionEnded is the message after the server refused a session that was working.
const ErrSessionEnded = "Your session ended. Sign in again."

// Manager runs the steps. Native is whether the app is a native build (bearer token) or runs in a browser
// (cookie). Client is the one the views use: it sends the current token, and Expired runs after a 401.
type Manager struct {
	Store  Store
	Native bool

	token  atomic.Value
	client *api.Client
	// Expired runs (on the client's goroutine) after the server refused the open session.
	Expired func()
}

// Token is the open session's bearer token, or "".
func (m *Manager) Token() string {
	t, _ := m.token.Load().(string)
	return t
}

func (m *Manager) setToken(t string) { m.token.Store(t) }

// Client returns the client of the open server, or nil before one is known.
func (m *Manager) Client() *api.Client { return m.client }

func (m *Manager) open(server, token string) *api.Client {
	m.setToken(token)
	c := api.New(server, m.Token)
	c.OnUnauthorized = func() {
		if m.Expired != nil {
			m.Expired()
		}
	}
	m.client = c
	return c
}

// Resume opens the saved session at launch. fixedServer, when set, is the only server (the web build, served by
// the Orbit server it talks to).
func (m *Manager) Resume(ctx context.Context, fixedServer string) State {
	saved, err := m.Store.Load()
	if err != nil {
		saved = Saved{}
	}
	if fixedServer != "" {
		saved.Server = fixedServer
	}
	if saved.Server == "" || (m.Native && saved.Token == "") {
		if saved.Server != "" {
			m.open(saved.Server, "")
		}
		return State{Phase: SignedOut, Saved: saved}
	}
	return m.check(ctx, saved)
}

// Retry checks the session of an Offline state again.
func (m *Manager) Retry(ctx context.Context, s State) State { return m.check(ctx, s.Saved) }

func (m *Manager) check(ctx context.Context, saved Saved) State {
	c := m.open(saved.Server, saved.Token)
	user, err := c.Me(ctx)
	if err != nil {
		if api.EndsSession(err) {
			saved.Token = ""
			_ = m.Store.Save(saved)
			m.setToken("")
			// a browser that never signed in has no cookie: that is no ended session
			msg := ErrSessionEnded
			if !m.Native {
				msg = ""
			}
			return State{Phase: SignedOut, Saved: saved, Error: msg}
		}
		return State{Phase: Offline, Saved: saved, Error: err.Error()}
	}
	return m.signedIn(ctx, saved, user)
}

func (m *Manager) signedIn(ctx context.Context, saved Saved, user api.User) State {
	workspaces, err := m.client.Workspaces(ctx)
	if err != nil {
		if api.EndsSession(err) {
			return State{Phase: SignedOut, Saved: saved, Error: ErrSessionEnded}
		}
		return State{Phase: Offline, Saved: saved, Error: err.Error()}
	}
	saved.Email = user.Email
	s := State{Phase: SignedIn, Saved: saved, User: user, Workspaces: workspaces}
	if w, ok := s.Workspace(); ok {
		s.Saved.WorkspaceID = w.ID
	}
	_ = m.Store.Save(s.Saved)
	return s
}

// Step is the result of a sign-in step: the next state, or a second factor to ask for.
type Step struct {
	State          State
	TwoFactorToken string
}

// SignIn signs in with a password at server (as typed: `orbit.example.com`).
func (m *Manager) SignIn(ctx context.Context, server, email, password string) (Step, error) {
	origin, err := api.NormalizeServer(server)
	if err != nil {
		return Step{}, err
	}
	email = strings.TrimSpace(email)
	if email == "" || password == "" {
		return Step{}, errors.New("Enter your email and password.")
	}
	c := m.open(origin, "")
	res, err := c.Login(ctx, email, password, m.Native)
	if err != nil {
		return Step{}, err
	}
	return m.finish(ctx, origin, res)
}

// SecondFactor finishes a sign-in that asked for an authenticator code.
func (m *Manager) SecondFactor(ctx context.Context, server, twoFactorToken, code string) (Step, error) {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	if code == "" {
		return Step{}, errors.New("Enter the code of your authenticator app.")
	}
	origin, err := api.NormalizeServer(server)
	if err != nil {
		return Step{}, err
	}
	c := m.open(origin, "")
	res, err := c.LoginSecondFactor(ctx, twoFactorToken, code, m.Native)
	if err != nil {
		return Step{}, err
	}
	return m.finish(ctx, origin, res)
}

func (m *Manager) finish(ctx context.Context, origin string, res api.SignIn) (Step, error) {
	if res.NeedsSecondFactor() {
		return Step{TwoFactorToken: res.TwoFactorToken}, nil
	}
	prev, _ := m.Store.Load()
	saved := Saved{Server: origin, Token: res.Token}
	if prev.Server == origin {
		saved.WorkspaceID = prev.WorkspaceID
	}
	m.setToken(res.Token)
	if err := m.Store.Save(saved); err != nil {
		return Step{}, err
	}
	s := m.signedIn(ctx, saved, res.User)
	if s.Phase != SignedIn {
		return Step{}, errors.New(s.Error)
	}
	return Step{State: s}, nil
}

// SignOut ends the session on the server (best effort: offline, it is still forgotten here).
func (m *Manager) SignOut(ctx context.Context, s State) State {
	if m.client != nil {
		_ = m.client.Logout(ctx)
	}
	saved := Saved{Server: s.Saved.Server, Email: s.Saved.Email}
	_ = m.Store.Save(saved)
	m.setToken("")
	return State{Phase: SignedOut, Saved: saved}
}

// Expire is the state after the server refused the open session.
func (m *Manager) Expire(s State) State {
	saved := s.Saved
	saved.Token = ""
	_ = m.Store.Save(saved)
	m.setToken("")
	return State{Phase: SignedOut, Saved: saved, Error: ErrSessionEnded}
}

// ChooseWorkspace remembers the workspace the user picked.
func (m *Manager) ChooseWorkspace(s State, id string) State {
	if !slices.ContainsFunc(s.Workspaces, func(w api.Workspace) bool { return w.ID == id }) {
		return s
	}
	s.Saved.WorkspaceID = id
	_ = m.Store.Save(s.Saved)
	return s
}

// AddWorkspace adds a workspace the user created and chooses it.
func (m *Manager) AddWorkspace(s State, w api.Workspace) State {
	s.Workspaces = append(slices.Clone(s.Workspaces), w)
	return m.ChooseWorkspace(s, w.ID)
}

// MemoryStore is a Store in memory, for tests and for builds with nowhere to keep it.
type MemoryStore struct{ S Saved }

func (m *MemoryStore) Load() (Saved, error) { return m.S, nil }
func (m *MemoryStore) Save(s Saved) error   { m.S = s; return nil }
