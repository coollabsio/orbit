package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// RoutesOptions are the flags of `diffharness routes`.
type RoutesOptions struct {
	OpenAPI    string
	AURL, BURL string // running servers; empty to start ABin and BBin on copies of Snapshot
	ABin, BBin string
	Snapshot   string
	EnvPort    int
	Origin     string
	Prefixes   []string
	ShowPorted bool
}

var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// probeID is a well-formed id that names nothing: probes reach the route, not a row.
const probeID = "01900000-0000-7000-8000-000000000000"

// routes asks both servers every route of the OpenAPI file without a session. A route that B answers with
// route_not_found while A does not is "not ported"; any other change of status or problem code is a
// difference.
func routes(opts RoutesOptions) (int, error) {
	raw, err := os.ReadFile(opts.OpenAPI)
	if err != nil {
		return 2, err
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		return 2, err
	}
	aURL, bURL := opts.AURL, opts.BURL
	if aURL == "" || bURL == "" {
		servers, stop, err := startPair(opts)
		defer stop()
		if err != nil {
			return 2, err
		}
		aURL, bURL = servers[0].URL, servers[1].URL
	}
	type probe struct{ method, path string }
	var probes []probe
	for path, methods := range spec.Paths {
		if !matchesPrefix(opts.Prefixes, path) {
			continue
		}
		for method := range methods {
			switch method {
			case "get", "post", "put", "patch", "delete":
				probes = append(probes, probe{strings.ToUpper(method), path})
			}
		}
	}
	sort.Slice(probes, func(i, j int) bool {
		if probes[i].path != probes[j].path {
			return probes[i].path < probes[j].path
		}
		return probes[i].method < probes[j].method
	})
	client := &http.Client{Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var notPorted, ported, differ []string
	for _, p := range probes {
		url := pathParam.ReplaceAllString(p.path, probeID)
		a := probeRoute(client, aURL, p.method, url, opts.Origin)
		b := probeRoute(client, bURL, p.method, url, opts.Origin)
		title := p.method + " " + p.path
		switch {
		case b.code == "route_not_found" && a.code != "route_not_found":
			notPorted = append(notPorted, title)
		case a != b:
			differ = append(differ, fmt.Sprintf("%s: A=%d %s B=%d %s", title, a.status, a.code, b.status, b.code))
		default:
			ported = append(ported, title)
		}
	}
	for _, line := range differ {
		fmt.Println("differ  ", line)
	}
	if opts.ShowPorted {
		for _, line := range ported {
			fmt.Println("ported  ", line)
		}
	}
	for _, line := range notPorted {
		fmt.Println("missing ", line)
	}
	fmt.Printf("== routes: %d probed, %d same, %d differ, %d not ported\n", len(probes), len(ported), len(differ),
		len(notPorted))
	switch {
	case len(differ) > 0:
		return 1, nil
	case len(notPorted) > 0:
		return 3, nil
	}
	return 0, nil
}

type probeResult struct {
	status int
	code   string
}

func probeRoute(client *http.Client, base, method, path, origin string) probeResult {
	var body io.Reader
	if method != "GET" && method != "DELETE" {
		body = strings.NewReader("{}")
	}
	request, err := http.NewRequest(method, base+path, body)
	if err != nil {
		return probeResult{code: "harness: " + err.Error()}
	}
	request.Host = hostOf(origin)
	request.Header.Set("Origin", origin)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return probeResult{code: "transport error"}
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var problem struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(raw, &problem)
	return probeResult{status: response.StatusCode, code: problem.Code}
}

func startPair(opts RoutesOptions) ([2]*Server, func(), error) {
	var servers [2]*Server
	stop := func() {
		for _, server := range servers {
			if server != nil {
				server.Stop()
			}
		}
	}
	env, err := baseEnv(opts.EnvPort)
	if err != nil {
		return servers, stop, err
	}
	dir, err := os.MkdirTemp("", "diffh-routes-")
	if err != nil {
		return servers, stop, err
	}
	stopServers := stop
	stop = func() { stopServers(); os.RemoveAll(dir) }
	errs := [2]error{}
	var wait sync.WaitGroup
	for i, bin := range []string{opts.ABin, opts.BBin} {
		sideDir := filepath.Join(dir, string(rune('a'+i)))
		if err := os.MkdirAll(sideDir, 0o755); err != nil {
			return servers, stop, err
		}
		store := Store{SQLitePath: filepath.Join(sideDir, "orbit.sqlite")}
		if err := sqliteBackup(opts.Snapshot, store.SQLitePath); err != nil {
			return servers, stop, err
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			servers[i], errs[i] = startServer(strings.ToUpper(string(rune('a'+i))), bin, sideDir, store, env, opts.Origin)
		}()
	}
	wait.Wait()
	for _, err := range errs {
		if err != nil {
			return servers, stop, err
		}
	}
	return servers, stop, nil
}
