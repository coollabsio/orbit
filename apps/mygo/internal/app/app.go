// Package app is the Orbit app's UI: one view tree that MyGo draws the same on the web (WebAssembly), iOS,
// Android and the desktop. Screens read the server through internal/api and keep no state of their own beyond
// what they show; the account state is internal/session's.
package app

import (
	"context"
	"errors"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
	"github.com/coollabsio/orbit/apps/mygo/internal/push"
	"github.com/coollabsio/orbit/apps/mygo/internal/session"
)

// Accent is Orbit's primary color (packages/ui tokens).
var Accent = s.Hex("#f2458f")

type Options struct {
	Store session.Store
	// Native: a bearer token (phone, desktop) instead of the browser's cookie.
	Native bool
	// FixedServer is the only server, as for the web build ("" lets the user type one).
	FixedServer string
	// DefaultServer fills in the server field of a first sign-in.
	DefaultServer string
	Version       string
	// PushSandbox: the build is signed for APNs development.
	PushSandbox bool
	// Now is the clock of dates shown ("2h ago"); time.Now when nil.
	Now func() time.Time
}

type App struct {
	o      Options
	mgr    *session.Manager
	state  *ui.Signal[session.State]
	c      *ui.Context
	router *ui.Router
	tab    *ui.Signal[int]
	// pending is a route to open once the shell shows (a tapped push before sign-in).
	pending string
}

func New(o Options) *App {
	if o.Now == nil {
		o.Now = time.Now
	}
	return &App{
		o:     o,
		mgr:   &session.Manager{Store: o.Store, Native: o.Native},
		state: ui.NewSignalFunc(session.State{Phase: session.Loading}, func(a, b session.State) bool { return false }),
		tab:   ui.NewSignal(0),
	}
}

var (
	fill  = s.Of(s.Width(s.Fill), s.Height(s.Fill))
	muted = s.TextColor(s.Palette.TextMuted)
)

// View is the window's content.
func (a *App) View() {
	a.c = ui.Current()
	a.c.SetThemes(ui.LightTheme().WithAccent(Accent), ui.DarkTheme().WithAccent(Accent))
	a.mgr.Expired = func() {
		a.c.Post(func() {
			if a.state.Peek().Phase == session.SignedIn {
				a.state.Set(a.mgr.Expire(a.state.Peek()))
			}
		})
	}
	push.Watch(a.open)
	a.run(func(ctx context.Context) func() {
		st := a.mgr.Resume(ctx, a.o.FixedServer)
		return func() { a.state.Set(st) }
	})
	ui.Box().Style(fill, s.Background(s.Palette.Background)).Children(func() {
		ui.DynamicOn(func() session.Phase { return a.state.Get().Phase }, func(p session.Phase) {
			switch p {
			case session.Loading:
				centered(func() { ui.Spinner() })
			case session.SignedOut:
				a.signIn()
			case session.Offline:
				a.offline()
			case session.SignedIn:
				ui.DynamicOn(func() string {
					w, _ := a.state.Get().Workspace()
					return w.ID
				}, func(id string) {
					if id == "" {
						a.firstWorkspace()
						return
					}
					a.shell(id)
				})
			}
		})
	})
}

// open shows an app route, as a tapped push asks.
func (a *App) open(route string) {
	if a.router != nil && a.state.Peek().Phase == session.SignedIn {
		a.router.Push(route)
		return
	}
	a.pending = route
}

// run does work off the UI goroutine; the func it returns runs back on it.
func (a *App) run(work func(ctx context.Context) func()) {
	c := a.c
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		done := work(ctx)
		cancel()
		if done != nil {
			c.Post(done)
		}
	}()
}

func (a *App) client() *api.Client { return a.mgr.Client() }

// message is an error as a sentence for the screen.
func message(err error) string {
	var p *api.Problem
	switch {
	case err == nil:
		return ""
	case errors.Is(err, api.ErrOffline):
		return "The server cannot be reached. Check the connection and try again."
	case errors.As(err, &p):
		if p.Detail != "" {
			return p.Detail
		}
		if p.Title != "" {
			return p.Title
		}
	case errors.Is(err, context.DeadlineExceeded):
		return "The server took too long to answer."
	}
	msg := err.Error()
	if msg != "" {
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	return msg
}

func centered(fn func()) {
	ui.Column().Style(fill, s.Align(s.Center), s.Justify(s.Center), s.Gap(12), s.Padding(24)).Children(fn)
}

func (a *App) offline() {
	centered(func() {
		ui.Text("Orbit is offline").Style(s.FontSize(20), s.FontWeight(600))
		ui.Text(func() string { return a.state.Get().Error }).Style(muted, s.TextAlign(s.Center), s.MaxWidth(360))
		busy := ui.NewSignal(false)
		ui.PrimaryButton("Try again").Disabled(busy).OnClick(func() {
			busy.Set(true)
			st := a.state.Peek()
			a.run(func(ctx context.Context) func() {
				next := a.mgr.Retry(ctx, st)
				return func() { busy.Set(false); a.state.Set(next) }
			})
		})
		ui.Button("Sign out").Disabled(busy).OnClick(a.signOut)
	})
}
