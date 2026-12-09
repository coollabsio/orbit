package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

// RecordOptions are the flags of `diffharness record`.
type RecordOptions struct {
	Out      string
	Listen   string
	Target   string // a running server; empty to start ABin on a copy of Snapshot
	Snapshot string
	ABin     string
	EnvPort  int
	Origin   string
	Name     string
	// Fresh makes the base with `setup-token init` (like `just e2e`) and writes its setup URL to SetupURLFile.
	Fresh        bool
	SetupURLFile string
	Prefixes     []string // recorded paths; others pass through unrecorded
}

// Recorder is the recording reverse proxy. Steps are appended in the order the proxy saw them complete:
// an HTTP exchange when its response is done, a frame when the proxy read it.
type Recorder struct {
	opts     RecordOptions
	target   string
	mu       sync.Mutex
	scenario *Scenario
	conns    int
	client   *http.Client
}

// passwordKeys are request body keys whose values the recording replaces with ${password}, ${password_2}, ….
var passwordKeys = regexp.MustCompile(`(?i)password`)

func record(opts RecordOptions) error {
	recorder := &Recorder{opts: opts, scenario: &Scenario{Version: 1, Name: opts.Name, Origin: opts.Origin,
		Vars: map[string]string{}},
		client: &http.Client{Transport: &http.Transport{DisableCompression: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if recorder.scenario.Name == "" {
		recorder.scenario.Name = strings.TrimSuffix(filepath.Base(opts.Out), ".json")
	}
	recorder.target = opts.Target
	if opts.Target == "" {
		server, err := startRecordTarget(opts, recorder.scenario)
		if err != nil {
			return err
		}
		defer server.Stop()
		recorder.target = server.URL
	}
	httpServer := &http.Server{Addr: opts.Listen, Handler: recorder}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-signals
		_ = httpServer.Close()
	}()
	fmt.Printf("recording %s -> %s into %s (stop with Ctrl-C)\n", opts.Listen, recorder.target, opts.Out)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return recorder.save()
}

// startRecordTarget starts the Rust server on a copy of the snapshot and keeps that copy as the scenario's
// base, so replay starts from exactly the state the recording started from.
func startRecordTarget(opts RecordOptions, scenario *Scenario) (*Server, error) {
	base := strings.TrimSuffix(opts.Out, ".json") + ".base.sqlite"
	env, err := baseEnv(opts.EnvPort)
	if err != nil {
		return nil, err
	}
	switch {
	case opts.Fresh:
		_ = os.Remove(base)
		token, setupURL, err := freshBase(opts.ABin, base, opts.Origin, env)
		if err != nil {
			return nil, err
		}
		scenario.SetupToken = token
		if opts.SetupURLFile != "" {
			if err := os.WriteFile(opts.SetupURLFile, []byte(setupURL), 0o600); err != nil {
				return nil, err
			}
		}
	case opts.Snapshot != "":
		if err := sqliteBackup(opts.Snapshot, base); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("pass --target, --snapshot or --fresh")
	}
	dir, err := os.MkdirTemp("", "diffh-record-")
	if err != nil {
		return nil, err
	}
	working := filepath.Join(dir, "orbit.sqlite")
	if err := sqliteBackup(base, working); err != nil {
		return nil, err
	}
	server, err := startServer("record", opts.ABin, dir, Store{SQLitePath: working}, env, opts.Origin)
	if err != nil {
		return nil, err
	}
	fmt.Printf("base snapshot: %s; server log: %s\n", base, server.Log)
	return server, nil
}

func (r *Recorder) append(step Step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scenario.Steps = append(r.scenario.Steps, step)
	if err := saveScenario(r.opts.Out, r.scenario); err != nil {
		fmt.Fprintf(os.Stderr, "save: %v\n", err)
	}
}

func (r *Recorder) save() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Printf("saved %d steps to %s\n", len(r.scenario.Steps), r.opts.Out)
	return saveScenario(r.opts.Out, r.scenario)
}

func (r *Recorder) recorded(path string) bool {
	for _, prefix := range r.opts.Prefixes {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func (r *Recorder) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	if websocket.IsWebSocketUpgrade(request) {
		r.proxyWS(w, request)
		return
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	upstream, err := http.NewRequest(request.Method, r.target+request.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	upstream.Header = request.Header.Clone()
	upstream.Header.Del("Accept-Encoding")
	upstream.Host = request.Host
	response, err := r.client.Do(upstream)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	for name, values := range response.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(response.StatusCode)
	// Stream with flushes, so event streams work through the proxy, and keep a copy for the scenario.
	var copied bytes.Buffer
	flusher, _ := w.(http.Flusher)
	buffer := make([]byte, 32*1024)
	for {
		n, readErr := response.Body.Read(buffer)
		if n > 0 {
			copied.Write(buffer[:n])
			_, _ = w.Write(buffer[:n])
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	if !r.recorded(request.URL.Path) {
		return
	}
	r.append(Step{Kind: KindHTTP, Method: request.Method, Path: request.URL.RequestURI(),
		Header: recordHeader(request.Header), Payload: r.redact(payloadOf(body, request.Header.Get("Content-Type"))),
		Want: &Recorded{Status: response.StatusCode, Header: responseHeader(response.Header),
			Payload: payloadOf(copied.Bytes(), response.Header.Get("Content-Type"))}})
}

// recordHeader keeps the request headers that replay sends; cookies come from replay's own jar.
func recordHeader(header http.Header) map[string]string {
	out := map[string]string{}
	for name, values := range header {
		lower := strings.ToLower(name)
		if requestHeaderSkip[lower] || lower == "authorization" || strings.HasPrefix(lower, "x-forwarded-") {
			continue
		}
		out[lower] = strings.Join(values, ", ")
	}
	return out
}

// responseHeader keeps what replay learns from (location) and what a reader of the file wants to see.
func responseHeader(header http.Header) map[string]string {
	out := map[string]string{}
	for _, name := range []string{"Content-Type", "Location"} {
		if value := header.Get(name); value != "" {
			out[strings.ToLower(name)] = value
		}
	}
	return out
}

// redact replaces each password of a JSON request body with a variable, one per distinct value. The values
// stay in the scenario's vars: recordings use dev seed and e2e credentials only. Remove them from the file
// and pass --var at replay for anything else.
func (r *Recorder) redact(p Payload) Payload {
	if p.JSON == nil {
		return p
	}
	value, err := decodeJSON(p.JSON)
	if err != nil {
		return p
	}
	object, ok := value.(map[string]any)
	if !ok {
		return p
	}
	changed := false
	for _, key := range sortedKeys(object) {
		password, isString := object[key].(string)
		if !isString || !passwordKeys.MatchString(key) {
			continue
		}
		object[key] = "${" + r.passwordVar(password) + "}"
		changed = true
	}
	if !changed {
		return p
	}
	raw, _ := json.Marshal(object)
	return Payload{JSON: raw}
}

func (r *Recorder) passwordVar(password string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, value := range r.scenario.Vars {
		if value == password && strings.HasPrefix(name, "password") {
			return name
		}
	}
	name := "password"
	for n := 2; r.scenario.Vars[name] != ""; n++ {
		name = fmt.Sprintf("password_%d", n)
	}
	r.scenario.Vars[name] = password
	return name
}

func (r *Recorder) proxyWS(w http.ResponseWriter, request *http.Request) {
	header := http.Header{}
	for name, values := range request.Header {
		if !requestHeaderSkip[strings.ToLower(name)] || strings.EqualFold(name, "cookie") {
			header[name] = values
		}
	}
	header.Del("Sec-Websocket-Protocol")
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Subprotocols: websocket.Subprotocols(request)}
	header.Set("Host", request.Host)
	target := "ws" + strings.TrimPrefix(r.target, "http") + request.URL.RequestURI()
	upstream, response, err := dialer.Dial(target, header)

	r.mu.Lock()
	r.conns++
	conn := fmt.Sprintf("ws%d", r.conns)
	r.mu.Unlock()
	record := r.recorded(request.URL.Path)
	open := Step{Kind: KindWSOpen, Conn: conn, Path: request.URL.RequestURI(), Header: recordHeader(request.Header),
		Want: &Recorded{Status: http.StatusSwitchingProtocols}}
	if protocols := websocket.Subprotocols(request); len(protocols) > 0 {
		open.Header["sec-websocket-protocol"] = strings.Join(protocols, ", ")
	}
	if err != nil {
		status := http.StatusBadGateway
		if response != nil {
			status = response.StatusCode
		}
		open.Want.Status = status
		if record {
			r.append(open)
		}
		http.Error(w, http.StatusText(status), status)
		return
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	if protocol := upstream.Subprotocol(); protocol != "" {
		upgrader.Subprotocols = []string{protocol}
	}
	client, err := upgrader.Upgrade(w, request, nil)
	if err != nil {
		upstream.Close()
		return
	}
	if record {
		r.append(open)
	}
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			if record {
				r.append(Step{Kind: KindWSClose, Conn: conn})
			}
			client.Close()
			upstream.Close()
		})
	}
	pump := func(from, to *websocket.Conn, fromServer bool) {
		defer closeBoth()
		for {
			kind, data, err := from.ReadMessage()
			if err != nil {
				var closed *websocket.CloseError
				if errors.As(err, &closed) {
					if fromServer && record {
						r.append(Step{Kind: KindWSRecv, Conn: conn, Want: &Recorded{Payload: closePayload(closed.Code, closed.Text)}})
					}
					_ = to.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closed.Code, closed.Text),
						time.Now().Add(time.Second))
				}
				return
			}
			frame := Payload{Binary: data}
			if kind == websocket.TextMessage {
				frame = payloadOf(data, "")
			}
			if record {
				if fromServer {
					r.append(Step{Kind: KindWSRecv, Conn: conn, Want: &Recorded{Payload: frame}})
				} else {
					r.append(Step{Kind: KindWSSend, Conn: conn, Payload: frame})
				}
			}
			if err := to.WriteMessage(kind, data); err != nil {
				return
			}
		}
	}
	go pump(client, upstream, false)
	pump(upstream, client, true)
}
