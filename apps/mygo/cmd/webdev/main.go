// Webdev serves the web build of the MyGo app and forwards /api to an Orbit server, so the app and the API share
// one origin: the browser then sends Orbit's session cookie, and the server's Origin check passes. Start the Orbit
// server with --origin set to this server's address.
//
//	go tool mygo build -platform web -o build apps/mygo
//	go run ./apps/mygo/cmd/webdev -dir apps/mygo/build/web -api http://127.0.0.1:18080 -listen 127.0.0.1:18090
package main

import (
	"flag"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

func main() {
	dir := flag.String("dir", "build/web", "the web build's directory")
	apiURL := flag.String("api", "http://127.0.0.1:18080", "the Orbit server")
	listen := flag.String("listen", "127.0.0.1:18090", "address to serve on")
	flag.Parse()
	target, err := url.Parse(*apiURL)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(http.ListenAndServe(*listen, handler(*dir, target)))
}

func handler(dir string, api *url.URL) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(api)
	// The Orbit server checks Origin against its public origin, which is this server's: keep the Host the browser
	// sent, so the forwarded request looks like the one the browser made.
	director := proxy.Director
	proxy.Director = func(r *http.Request) {
		host := r.Host
		director(r)
		r.Host = host
		r.Header.Set("X-Forwarded-Host", host)
	}
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			proxy.ServeHTTP(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".wasm") {
			w.Header().Set("Content-Type", "application/wasm")
		}
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}
