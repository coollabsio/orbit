// Command importmock serves the fake Linear, Asana and Trello APIs of the import tests (linearfake, asanafake,
// trellofake) on one loopback port, for live checks of the importers. Point the Go server at it with
// ORBIT_DEV_IMPORT_MOCK=<port> (development only; see taskimport.DevMockPort).
//
//	go run ./server/tools/importmock -listen 127.0.0.1:24241
//
// Each source is served under its prefix (/linear/, /asana/, /trello/), file downloads included. The keys the
// fakes accept: Linear linearfake.Key, Asana asanafake.Token, Trello trellofake.Key with trellofake.Token.
package main

import (
	"flag"
	"log"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/asana/asanafake"
	"github.com/coollabsio/orbit/server/internal/linear/linearfake"
	"github.com/coollabsio/orbit/server/internal/trello/trellofake"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:24241", "address to listen on")
	flag.Parse()
	base := "http://" + *listen
	mux := http.NewServeMux()
	for prefix, handler := range map[string]http.Handler{
		"/linear": linearfake.New(base + "/linear"),
		"/asana":  asanafake.New(base + "/asana"),
		"/trello": trellofake.New(base + "/trello"),
	} {
		mux.Handle(prefix+"/", logged(prefix, http.StripPrefix(prefix, handler)))
	}
	log.Printf("importmock listening on %s; keys: linear %s, asana %s, trello %s / %s", *listen, linearfake.Key,
		asanafake.Token, trellofake.Key, trellofake.Token)
	log.Fatal(http.ListenAndServe(*listen, mux))
}

func logged(prefix string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("%s %s %s", strings.Trim(prefix, "/"), r.Method, r.URL.RequestURI())
		next.ServeHTTP(w, r)
	})
}
