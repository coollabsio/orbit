// Command preview serves the app's page as the app does (internal/shell: apps/web, the /api proxy, the server
// page) without a window, to test it in a browser against a local server:
//
//	go run ./cmd/preview -server http://127.0.0.1:18080 -dist ../web/dist
//
// It prints the start URL. The session token stays in memory, and window.mygo is missing, so the app-only parts
// of apps/web (lib/orbitApp.ts) stay off unless the browser adds a stub.
package main

import (
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"sync"

	"github.com/coollabsio/orbit/apps/mygo/internal/shell"
)

type memory struct {
	mu            sync.Mutex
	server, token string
}

func (m *memory) Server() string { m.mu.Lock(); defer m.mu.Unlock(); return m.server }
func (m *memory) Token() string  { m.mu.Lock(); defer m.mu.Unlock(); return m.token }
func (m *memory) SetToken(t string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.token = t
}
func (m *memory) SetServer(s string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.server, m.token = s, ""
	return nil
}

func main() {
	server := flag.String("server", "http://127.0.0.1:18080", "the Orbit server")
	listen := flag.String("listen", "127.0.0.1:18095", "the page's address")
	dist := flag.String("dist", "", "apps/web's build directory (default: the embedded one)")
	secret := flag.String("secret", "preview", "the launch secret")
	flag.Parse()

	normalized, err := shell.NormalizeServer(*server)
	if err != nil {
		log.Fatal(err)
	}
	frontend := shell.Frontend()
	if *dist != "" {
		frontend = os.DirFS(*dist)
	}
	if _, err := fs.Stat(frontend, "index.html"); err != nil {
		log.Printf("preview: no index.html in the frontend; run scripts/frontend.sh or pass -dist")
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	store := &memory{server: normalized}
	o := shell.Options{
		Host:      l.Addr().String(),
		Secret:    *secret,
		Frontend:  frontend,
		Server:    store.Server,
		SetServer: store.SetServer,
		Probe:     func(r *http.Request, s string) error { return shell.Probe(r.Context(), http.DefaultClient, s) },
		Tokens:    store,
	}
	fmt.Println(o.StartURL("/"))
	log.Fatal(http.Serve(l, shell.New(o)))
}
