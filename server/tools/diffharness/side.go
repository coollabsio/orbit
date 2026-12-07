package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// requestHeaderSkip are recorded request headers that replay does not send: the side sets them itself.
var requestHeaderSkip = map[string]bool{"cookie": true, "host": true, "content-length": true,
	"accept-encoding": true, "connection": true, "upgrade": true, "sec-websocket-key": true,
	"sec-websocket-version": true, "sec-websocket-extensions": true, "x-request-id": true}

// Side drives one server through a scenario: its own cookies, variables and learned values.
type Side struct {
	server *Server
	origin string
	client *http.Client
	cookie map[string]string
	vars   map[string]string
	// subst maps a value the recording saw to the value this side gave at the same place.
	subst map[string]string
	conns map[string]*wsConn
	norm  *Normalizer
}

type wsConn struct {
	conn   *websocket.Conn
	frames chan Payload
}

func newSide(server *Server, scenario *Scenario, vars map[string]string, norm *Normalizer) *Side {
	ownVars := map[string]string{}
	for k, v := range vars {
		ownVars[k] = v
	}
	return &Side{server: server, origin: scenario.Origin, norm: norm, vars: ownVars,
		cookie: map[string]string{}, subst: map[string]string{}, conns: map[string]*wsConn{},
		client: &http.Client{
			Timeout:       60 * time.Second,
			Transport:     &http.Transport{DisableCompression: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}}
}

// rewrite fills in variables, then swaps recorded values for this side's values (longest first).
func (s *Side) rewrite(text string) (string, error) {
	out, err := interpolate(text, s.vars)
	if err != nil {
		return "", err
	}
	keys := make([]string, 0, len(s.subst))
	for key := range s.subst {
		if strings.Contains(out, key) {
			keys = append(keys, key)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return len(keys[i]) > len(keys[j]) })
	for _, key := range keys {
		out = strings.ReplaceAll(out, key, s.subst[key])
	}
	return out, nil
}

func (s *Side) rewritePayload(p Payload) (Payload, error) {
	switch {
	case p.JSON != nil:
		text, err := s.rewrite(string(p.JSON))
		return Payload{JSON: []byte(text)}, err
	case p.Text != nil:
		text, err := s.rewrite(*p.Text)
		return Payload{Text: &text}, err
	default:
		// Binary frames carry recorded ids too (Yjs awareness states); swap only same-length values, so
		// length prefixes stay right.
		out := p.Binary
		for recorded, actual := range s.subst {
			if len(recorded) == len(actual) && bytes.Contains(out, []byte(recorded)) {
				out = bytes.ReplaceAll(out, []byte(recorded), []byte(actual))
			}
		}
		return Payload{Binary: out}, nil
	}
}

func (s *Side) cookieHeader() string {
	names := make([]string, 0, len(s.cookie))
	for name := range s.cookie {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = name + "=" + s.cookie[name]
	}
	return strings.Join(parts, "; ")
}

// storeCookies keeps the cookies of a response. The harness talks to one origin, so Domain, Path and
// Secure do not apply; an empty value or Max-Age=0 deletes.
func (s *Side) storeCookies(header http.Header) {
	for _, cookie := range (&http.Response{Header: header}).Cookies() {
		if cookie.Value == "" || cookie.MaxAge < 0 {
			delete(s.cookie, cookie.Name)
			continue
		}
		s.cookie[cookie.Name] = cookie.Value
	}
}

func (s *Side) headers(recorded map[string]string) (http.Header, error) {
	header := http.Header{}
	for name, value := range recorded {
		if requestHeaderSkip[strings.ToLower(name)] {
			continue
		}
		rewritten, err := s.rewrite(value)
		if err != nil {
			return nil, err
		}
		header.Set(name, rewritten)
	}
	if cookie := s.cookieHeader(); cookie != "" {
		header.Set("Cookie", cookie)
	}
	return header, nil
}

// do runs one step on this side and returns what the server answered.
func (s *Side) do(step Step) *Observation {
	switch step.Kind {
	case KindHTTP:
		return s.doHTTP(step)
	case KindWSOpen:
		return s.openWS(step)
	case KindWSSend:
		return s.sendWS(step)
	case KindWSRecv:
		return s.recvWS(step)
	default:
		return s.closeWS(step)
	}
}

func (s *Side) doHTTP(step Step) *Observation {
	path, err := s.rewrite(step.Path)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	body, err := s.rewritePayload(step.Payload)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	requestBody := body.Bytes()
	if len(step.Multipart) > 0 {
		requestBody = multipartBody(step.Multipart)
	}
	request, err := http.NewRequest(step.Method, s.server.URL+path, bytes.NewReader(requestBody))
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	if request.Header, err = s.headers(step.Header); err != nil {
		return &Observation{Err: err.Error()}
	}
	if len(step.Multipart) > 0 && request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "multipart/form-data; boundary="+formBoundary)
	}
	if request.Header.Get("Content-Type") == "" && body.JSON != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Host = hostOf(s.origin)
	response, err := s.client.Do(request)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	s.storeCookies(response.Header)
	observation := &Observation{Status: response.StatusCode, Header: lowerHeader(response.Header),
		Payload: payloadOf(raw, response.Header.Get("Content-Type"))}
	s.norm.learnRequestID(response.Header.Get("X-Request-Id"))
	s.learn(step, observation)
	return observation
}

func lowerHeader(header http.Header) map[string][]string {
	out := make(map[string][]string, len(header))
	for name, values := range header {
		out[strings.ToLower(name)] = values
	}
	return out
}

// learn records the values this side gave where the recording saw other ones, and fills captures.
func (s *Side) learn(step Step, observation *Observation) {
	if step.Want != nil {
		if location := observation.Header["location"]; len(location) > 0 {
			s.learnPair(step.Want.Header["location"], location[0])
		}
		if step.Want.JSON != nil && observation.Payload.JSON != nil {
			recorded, errA := decodeJSON(step.Want.JSON)
			actual, errB := decodeJSON(observation.Payload.JSON)
			if errA == nil && errB == nil {
				s.walk(recorded, actual)
			}
		}
	}
	// Sorted, so the captured values of one step get their placeholder numbers in the same order on every run.
	for _, name := range slices.Sorted(maps.Keys(step.Capture)) {
		pointer := step.Capture[name]
		pointer, encode := strings.CutSuffix(pointer, "|base64") // `|base64` last: the captured text, base64 encoded
		// `/url|after:token=` captures the text after the marker (a token inside a link); `|before:<end>`
		// then drops the text from the end marker on (`header:content-security-policy|after:'nonce-|before:'`).
		pointer, marker, cut := strings.Cut(pointer, "|after:")
		marker, end, until := strings.Cut(marker, "|before:")
		var found any
		if header, ok := strings.CutPrefix(pointer, "header:"); ok {
			values := observation.Header[strings.ToLower(header)]
			if len(values) == 0 {
				continue
			}
			found = values[0]
		} else {
			value, err := decodeJSON(observation.Payload.JSON)
			if err != nil {
				continue
			}
			if found, ok = jsonPointer(value, pointer); !ok {
				continue
			}
		}
		if cut {
			_, rest, _ := strings.Cut(fmt.Sprint(found), marker)
			if until {
				rest, _, _ = strings.Cut(rest, end)
			}
			found = rest
		}
		if encode {
			found = base64.StdEncoding.EncodeToString([]byte(fmt.Sprint(found)))
		}
		s.vars[name] = fmt.Sprint(found)
		if text, isString := found.(string); isString && (cut || !strings.HasPrefix(pointer, "header:")) &&
			opaqueToken(text) {
			s.norm.learn(text)
		}
	}
}

func (s *Side) walk(recorded, actual any) {
	switch r := recorded.(type) {
	case map[string]any:
		if a, ok := actual.(map[string]any); ok {
			for _, key := range sortedKeys(r) {
				if other, found := a[key]; found {
					s.walk(r[key], other)
				}
			}
		}
	case []any:
		if a, ok := actual.([]any); ok {
			for i := 0; i < len(r) && i < len(a); i++ {
				s.walk(r[i], a[i])
			}
		}
	case string:
		if a, ok := actual.(string); ok {
			s.learnPair(r, a)
		}
	}
}

// embeddedToken finds tokens inside a longer text, such as the token of an invitation URL.
var embeddedToken = regexp.MustCompile(`[A-Za-z0-9_\-.~+]{16,}`)

func (s *Side) learnPair(recorded, actual string) {
	if recorded == actual {
		return
	}
	if !tokenPattern.MatchString(recorded) || !tokenPattern.MatchString(actual) {
		recordedParts, actualParts := embeddedToken.FindAllString(recorded, -1), embeddedToken.FindAllString(actual, -1)
		if len(recordedParts) == len(actualParts) {
			for i := range recordedParts {
				if tokenPattern.MatchString(recordedParts[i]) {
					s.learnPair(recordedParts[i], actualParts[i])
				}
			}
		}
		return
	}
	if _, known := s.subst[recorded]; known {
		return
	}
	s.subst[recorded] = actual
	if opaqueToken(actual) {
		s.norm.learn(actual)
	}
}

// opaqueToken reports a learned value that the comparison treats as random. Ids and times are not: both
// sides start from the same base, so their base ids and times must be equal, and new ids are UUID v7.
func opaqueToken(value string) bool {
	if uuidPattern.MatchString(value) {
		return false
	}
	if _, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return false
	}
	return tokenPattern.MatchString(value)
}

// jsonPointer resolves an RFC 6901 pointer.
func jsonPointer(value any, pointer string) (any, bool) {
	if pointer == "" {
		return value, true
	}
	for _, token := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		token = strings.ReplaceAll(strings.ReplaceAll(token, "~1", "/"), "~0", "~")
		switch v := value.(type) {
		case map[string]any:
			next, ok := v[token]
			if !ok {
				return nil, false
			}
			value = next
		case []any:
			var index int
			if _, err := fmt.Sscan(token, &index); err != nil || index < 0 || index >= len(v) {
				return nil, false
			}
			value = v[index]
		default:
			return nil, false
		}
	}
	return value, true
}

func (s *Side) openWS(step Step) *Observation {
	path, err := s.rewrite(step.Path)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	header, err := s.headers(step.Header)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	header.Del("Sec-Websocket-Protocol")
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	if protocol := step.Header["sec-websocket-protocol"]; protocol != "" {
		for _, item := range strings.Split(protocol, ",") {
			dialer.Subprotocols = append(dialer.Subprotocols, strings.TrimSpace(item))
		}
	}
	header.Set("Host", hostOf(s.origin))
	target := "ws" + strings.TrimPrefix(s.server.URL, "http") + path
	conn, response, err := dialer.Dial(target, header)
	observation := &Observation{}
	if response != nil {
		observation.Status = response.StatusCode
		observation.Header = lowerHeader(response.Header)
		if err != nil && response.Body != nil {
			raw, _ := io.ReadAll(response.Body)
			observation.Payload = payloadOf(raw, response.Header.Get("Content-Type"))
		}
	}
	if err != nil {
		if response == nil {
			observation.Err = err.Error()
		}
		return observation
	}
	ws := &wsConn{conn: conn, frames: make(chan Payload, 1024)}
	s.conns[step.Conn] = ws
	go func() {
		defer close(ws.frames)
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				var closed *websocket.CloseError
				if errors.As(err, &closed) {
					ws.frames <- closePayload(closed.Code, closed.Text)
				}
				return
			}
			if kind == websocket.BinaryMessage {
				ws.frames <- Payload{Binary: data}
			} else {
				ws.frames <- payloadOf(data, "")
			}
		}
	}()
	return observation
}

// closePayload is how a close frame from the server appears in a scenario and a report.
func closePayload(code int, reason string) Payload {
	text := fmt.Sprintf("close %d %s", code, reason)
	return Payload{Text: &text}
}

func (s *Side) sendWS(step Step) *Observation {
	ws, ok := s.conns[step.Conn]
	if !ok {
		return &Observation{Err: "connection " + step.Conn + " is not open"}
	}
	frame, err := s.rewritePayload(step.Payload)
	if err != nil {
		return &Observation{Err: err.Error()}
	}
	kind := websocket.TextMessage
	if frame.Binary != nil {
		kind = websocket.BinaryMessage
	}
	if err := ws.conn.WriteMessage(kind, frame.Bytes()); err != nil {
		return &Observation{Err: "send: " + err.Error()}
	}
	return &Observation{}
}

// frameWait is how long ws_recv waits for a server frame.
var frameWait = 3 * time.Second

func (s *Side) recvWS(step Step) *Observation {
	ws, ok := s.conns[step.Conn]
	if !ok {
		return &Observation{Err: "connection " + step.Conn + " is not open"}
	}
	select {
	case frame, open := <-ws.frames:
		if !open {
			return &Observation{Err: "connection closed"}
		}
		observation := &Observation{Payload: frame}
		if step.Want != nil && step.Want.JSON != nil && frame.JSON != nil {
			s.learn(Step{Want: step.Want}, observation)
		}
		return observation
	case <-time.After(frameWait):
		return &Observation{Err: "no frame"}
	}
}

func (s *Side) closeWS(step Step) *Observation {
	ws, ok := s.conns[step.Conn]
	if !ok {
		return &Observation{}
	}
	delete(s.conns, step.Conn)
	observation := &Observation{}
	// Frames still in flight belong to this connection: give them a moment, then report the rest.
	deadline := time.After(300 * time.Millisecond)
	_ = ws.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(time.Second))
	for {
		select {
		case frame, open := <-ws.frames:
			if !open {
				ws.conn.Close()
				return observation
			}
			if !isCloseFrame(frame) {
				observation.Frames = append(observation.Frames, frame)
			}
		case <-deadline:
			ws.conn.Close()
			return observation
		}
	}
}

func isCloseFrame(p Payload) bool { return p.Text != nil && strings.HasPrefix(*p.Text, "close ") }

func (s *Side) closeAll() {
	for name, ws := range s.conns {
		ws.conn.Close()
		delete(s.conns, name)
	}
}

func stepTitle(step Step) string {
	switch step.Kind {
	case KindHTTP:
		return fmt.Sprintf("%s %s", step.Method, routeTemplate(step.Path))
	case KindWSOpen:
		return fmt.Sprintf("ws_open %s %s", step.Conn, routeTemplate(step.Path))
	default:
		return fmt.Sprintf("%s %s", step.Kind, step.Conn)
	}
}
