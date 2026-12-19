// Orbit is the Orbit app for iOS, Android and the desktop: a web view of Orbit's web app (apps/web), which the app
// embeds and serves itself, connected to the Orbit server the user chose (Orbit Cloud by default). See
// internal/shell for how the page reaches the server, and README.md for how to build it.
//
//	go tool mygo dev .                     # desktop window
//	go tool mygo build -platform ios .     # needs macOS and Xcode
//	go tool mygo build -platform android . # APK
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/egoist/mygo"

	"github.com/coollabsio/orbit/apps/mygo/internal/platform"
	"github.com/coollabsio/orbit/apps/mygo/internal/push"
	"github.com/coollabsio/orbit/apps/mygo/internal/shell"
)

// version is set by release builds: -ldflags "-X main.version=1.2.3".
var version = ""

func main() {
	app := &OrbitApp{}
	mygo.Bind(app)
	if os.Getenv("MYGO_GENERATE") != "" {
		// `mygo generate` runs the program only to read its bindings.
		return
	}
	// On Linux and Windows, an orbit:// link (the sign-in's way back from the browser) starts a second instance,
	// which hands it to this one and quits.
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}
	push.Watch(app.openPush)
	mygo.App.OnOpenURL(app.openDeepLink)
	// mygo.json's urlSchemes registers orbit:// in the packages; this covers `mygo dev` and the tarball.
	if err := mygo.App.RegisterURLScheme("orbit"); err != nil {
		log.Printf("orbit: orbit:// links will not open the app: %v", err)
	}
	mygo.App.WhenReady(app.start)
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}

// OrbitApp is what the web app calls on window.mygo when it runs in the app (apps/web/src/lib/orbitApp.ts).
type OrbitApp struct {
	mu      sync.Mutex
	store   *platform.Store
	options shell.Options
	win     *mygo.Window
	pending string
}

// Info is what the web app shows about the app.
type Info struct {
	Server  string `json:"server"`
	Version string `json:"version"`
	// Web is the Orbit version of the embedded web app, "" when unknown.
	Web string `json:"web"`
	// Push is "" when this build can get push notifications, or why it cannot.
	Push string `json:"push"`
}

// Info returns the server, the app's version and whether it can get push notifications.
func (a *OrbitApp) Info() Info {
	return Info{Server: a.store.Server(), Version: appVersion(), Web: shell.WebVersion(shell.Frontend()), Push: push.Reason()}
}

// OpenBrowser opens an http(s) URL in the system's browser: the provider's sign-in page, or the server's passkey
// page, which come back to the app at orbit://auth/callback.
func (a *OrbitApp) OpenBrowser(u string) error {
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return errors.New("only web pages open in the browser")
	}
	return mygo.Shell.OpenExternal(u)
}

// EnablePush asks for permission to notify, and registers this device with the Orbit server.
func (a *OrbitApp) EnablePush(ctx context.Context) error {
	return push.Enable(ctx, shell.Upstream{Server: a.store.Server, Tokens: a.store}, mygo.IsDev())
}

func appVersion() string {
	if version != "" {
		return version
	}
	return mygo.App.Version()
}

func (a *OrbitApp) start() {
	store := platform.Load(shell.CloudServer)
	listener, err := listen(store.Port())
	if err != nil {
		log.Fatal(err)
	}
	store.SetPort(listener.Addr().(*net.TCPAddr).Port)
	options := shell.Options{
		Host:      listener.Addr().String(),
		Secret:    secret(),
		Frontend:  shell.Frontend(),
		Server:    store.Server,
		SetServer: store.SetServer,
		Probe: func(r *http.Request, server string) error {
			return shell.Probe(r.Context(), http.DefaultClient, server)
		},
		Tokens: store,
	}
	go func() {
		if err := http.Serve(listener, shell.New(options)); err != nil {
			log.Printf("orbit: the page's server stopped: %v", err)
		}
	}()

	a.mu.Lock()
	a.store, a.options = store, options
	path := a.pending
	a.pending = ""
	a.mu.Unlock()
	if path == "" {
		path = "/"
	}
	win := mygo.NewWindow(mygo.WindowOptions{
		Title:           "Orbit",
		URL:             options.StartURL(path),
		Width:           1280,
		Height:          820,
		BackgroundColor: "#0a0a0a",
		Page: mygo.PageOptions{
			UserAgentSuffix: "OrbitApp/" + appVersion(),
			TrustedOrigins:  []string{options.Origin()},
		},
	})
	page := win.Page()
	page.SetWindowOpenHandler(func(req mygo.WindowOpenRequest) *mygo.WindowOptions {
		if req.UserInitiated {
			go a.follow(req.URL)
		}
		return nil
	})
	page.OnWillNavigate(func(e *mygo.NavigateEvent) {
		if a.local(e.URL) || !leaves(e.URL) {
			return
		}
		e.PreventDefault()
		if e.UserInitiated {
			go a.follow(e.URL)
		}
	})
	a.mu.Lock()
	a.win = win
	a.mu.Unlock()
}

// listen takes the page's port of the last launch, so that the page keeps its storage, or a free one.
func listen(port int) (net.Listener, error) {
	if port > 0 {
		if l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			return l, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func secret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (a *OrbitApp) origin() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.options.Origin()
}

func (a *OrbitApp) local(u string) bool {
	origin := a.origin()
	return u == origin || strings.HasPrefix(u, origin+"/")
}

// leaves reports whether a navigation to u leaves the app for another site or app (http, mail, phone).
func leaves(u string) bool {
	for _, scheme := range []string{"http:", "https:", "mailto:", "tel:"} {
		if len(u) >= len(scheme) && strings.EqualFold(u[:len(scheme)], scheme) {
			return true
		}
	}
	return false
}

// follow shows a link the user opened: a page of the app or of the Orbit server in the app, anything else in the
// system's browser or app.
func (a *OrbitApp) follow(u string) {
	server := a.store.Server()
	switch {
	case a.local(u):
		a.show(strings.TrimPrefix(u, a.origin()))
	case u == server || strings.HasPrefix(u, server+"/"):
		a.show(push.Path(u, server))
	case leaves(u):
		if err := mygo.Shell.OpenExternal(u); err != nil {
			log.Printf("orbit: could not open %s: %v", u, err)
		}
	}
}

// show navigates the page to a path of the web app, or keeps it for the window that is not there yet.
func (a *OrbitApp) show(path string) {
	path = shell.LocalPath(path)
	a.mu.Lock()
	win, origin := a.win, a.options.Origin()
	if win == nil {
		a.pending = path
	}
	a.mu.Unlock()
	if win != nil {
		if err := win.Page().LoadURL(origin + path); err != nil {
			log.Printf("orbit: could not show %s: %v", path, err)
		}
	}
}

func (a *OrbitApp) openPush(u string) {
	a.mu.Lock()
	store := a.store
	a.mu.Unlock()
	server := ""
	if store != nil {
		server = store.Server()
	}
	a.show(push.Path(u, server))
}

// openDeepLink shows orbit://<path>, e.g. orbit://tasks/GEN-1, and finishes a sign-in at orbit://auth/callback.
func (a *OrbitApp) openDeepLink(u string) {
	if path := shell.DeepLinkPath(u); path != "" {
		a.show(path)
	}
}
