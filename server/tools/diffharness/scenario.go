package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Scenario is one replayable session: HTTP exchanges and websocket frames in the order they happened.
type Scenario struct {
	Version     int               `json:"version"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Origin      string            `json:"origin"`
	Vars        map[string]string `json:"vars,omitempty"`
	// SetupToken is the token in the setup URL of a scenario that starts on a fresh database: replay makes a
	// fresh base with `setup-token init` and swaps the recorded token for the new one.
	SetupToken string `json:"setup_token,omitempty"`
	Steps      []Step `json:"steps"`
}

// Step kinds.
const (
	KindHTTP    = "http"
	KindWSOpen  = "ws_open"
	KindWSSend  = "ws_send"
	KindWSRecv  = "ws_recv"
	KindWSClose = "ws_close"
)

// Step is one action of a scenario. An `http` step sends a request; `ws_open` opens the websocket `conn` at
// `path`; `ws_send` sends a client frame; `ws_recv` waits for the next server frame; `ws_close` closes.
type Step struct {
	Kind    string            `json:"kind"`
	Name    string            `json:"name,omitempty"`
	Conn    string            `json:"conn,omitempty"`
	Method  string            `json:"method,omitempty"`
	Path    string            `json:"path,omitempty"`
	Header  map[string]string `json:"header,omitempty"`
	Payload                   // the request body or the client frame
	// Multipart is a multipart/form-data body (instead of the payload), sent with the boundary
	// `diffh-boundary` unless the step's header sets its own Content-Type.
	Multipart []FormPart `json:"multipart,omitempty"`
	// Capture names values of the response for later steps (`${name}`): a JSON pointer into the body
	// (`/workspaces/0/id`) or `header:<name>`. `/url|after:token=` keeps the text after the marker.
	Capture map[string]string `json:"capture,omitempty"`
	// Want is what the recording saw: the response of an `http` step, the frame of a `ws_recv` step, the
	// handshake status of a `ws_open` step. Replay learns changed values from it; it is not an assertion.
	Want *Recorded `json:"want,omitempty"`
}

// Payload is a body or a frame: JSON, other text, or binary (base64 in the file).
type Payload struct {
	JSON   json.RawMessage `json:"json,omitempty"`
	Text   *string         `json:"text,omitempty"`
	Binary []byte          `json:"binary,omitempty"`
}

// FormPart is one part of a multipart body: a field, or a file when Filename is set. The content is Text, Binary
// (base64 in the file), or Repeat copies of Text.
type FormPart struct {
	Name        string  `json:"name"`
	Filename    *string `json:"filename,omitempty"`
	ContentType string  `json:"content_type,omitempty"`
	Text        string  `json:"text,omitempty"`
	Binary      []byte  `json:"binary,omitempty"`
	Repeat      int     `json:"repeat,omitempty"`
}

const formBoundary = "diffh-boundary"

// multipartBody is the wire form of parts.
func multipartBody(parts []FormPart) []byte {
	var out bytes.Buffer
	for _, part := range parts {
		out.WriteString("--" + formBoundary + "\r\nContent-Disposition: form-data; name=\"" + part.Name + "\"")
		if part.Filename != nil {
			out.WriteString("; filename=\"" + *part.Filename + "\"")
		}
		out.WriteString("\r\n")
		if part.ContentType != "" {
			out.WriteString("Content-Type: " + part.ContentType + "\r\n")
		}
		out.WriteString("\r\n")
		if part.Repeat > 0 {
			out.WriteString(strings.Repeat(part.Text, part.Repeat))
		} else {
			out.WriteString(part.Text)
		}
		out.Write(part.Binary)
		out.WriteString("\r\n")
	}
	out.WriteString("--" + formBoundary + "--\r\n")
	return out.Bytes()
}

// Recorded is a response or frame that the recorder saw.
type Recorded struct {
	Status int               `json:"status,omitempty"`
	Header map[string]string `json:"header,omitempty"`
	Payload
}

func (p Payload) empty() bool { return p.JSON == nil && p.Text == nil && p.Binary == nil }

// Bytes returns the wire form of the payload.
func (p Payload) Bytes() []byte {
	switch {
	case p.JSON != nil:
		return p.JSON
	case p.Text != nil:
		return []byte(*p.Text)
	default:
		return p.Binary
	}
}

// payloadOf stores raw bytes as JSON when they parse as JSON, as text when they are UTF-8, else as binary.
func payloadOf(raw []byte, contentType string) Payload {
	if len(raw) == 0 {
		return Payload{}
	}
	if (contentType == "" || strings.Contains(contentType, "json")) && json.Valid(raw) {
		return Payload{JSON: compactJSON(raw)}
	}
	if isText(raw) && !strings.HasPrefix(contentType, "multipart/") {
		text := string(raw)
		return Payload{Text: &text}
	}
	return Payload{Binary: raw}
}

func compactJSON(raw []byte) json.RawMessage {
	var out bytes.Buffer
	if err := json.Compact(&out, raw); err != nil {
		return raw
	}
	return out.Bytes()
}

func isText(raw []byte) bool {
	for _, r := range string(raw) {
		if r == '�' || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') {
			return false
		}
	}
	return true
}

func loadScenario(path string) (*Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var scenario Scenario
	if err := json.Unmarshal(raw, &scenario); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if scenario.Origin == "" {
		return nil, fmt.Errorf("%s: origin is required", path)
	}
	for i, step := range scenario.Steps {
		if err := step.validate(); err != nil {
			return nil, fmt.Errorf("%s: step %d: %w", path, i+1, err)
		}
	}
	return &scenario, nil
}

func (s Step) validate() error {
	switch s.Kind {
	case KindHTTP:
		if s.Method == "" || !strings.HasPrefix(s.Path, "/") {
			return fmt.Errorf("http step needs method and a path that starts with /")
		}
	case KindWSOpen:
		if s.Conn == "" || !strings.HasPrefix(s.Path, "/") {
			return fmt.Errorf("ws_open needs conn and path")
		}
	case KindWSSend, KindWSRecv, KindWSClose:
		if s.Conn == "" {
			return fmt.Errorf("%s needs conn", s.Kind)
		}
	default:
		return fmt.Errorf("unknown kind %q", s.Kind)
	}
	return nil
}

func saveScenario(path string, scenario *Scenario) error {
	raw, err := json.MarshalIndent(scenario, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

var varPattern = regexp.MustCompile(`\$\{([A-Za-z0-9_.-]+)\}`)

// interpolate replaces `${name}` with a variable; an unknown name is an error, so a typo does not send the
// literal text.
func interpolate(text string, vars map[string]string) (string, error) {
	var missing []string
	out := varPattern.ReplaceAllStringFunc(text, func(match string) string {
		name := match[2 : len(match)-1]
		value, ok := vars[name]
		if !ok {
			missing = append(missing, name)
			return match
		}
		return value
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("unknown variable %s", strings.Join(missing, ", "))
	}
	return out, nil
}
