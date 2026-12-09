package doc

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Golden files pin this package to the output of the Orbit 0.5.1 server (tag v0.5.1). Each file in testdata/golden is
// {"request": …, "rust": …}: an oracle request and the result of that server. With COLLAB_ORACLE set to an
// oracle binary built from it, golden() asks the oracle again and rewrites the file; without it, it reads the file.

var oracleBin = os.Getenv("COLLAB_ORACLE")

// oracle runs requests through the oracle (one JSON object per line in and out). Each
// response is {"ok": result} or {"panic": message}.
func oracle(t testing.TB, requests ...any) []map[string]any {
	t.Helper()
	if oracleBin == "" {
		t.Skip("COLLAB_ORACLE is not set")
	}
	var input bytes.Buffer
	for _, request := range requests {
		input.Write(Marshal(request))
		input.WriteByte('\n')
	}
	command := exec.Command(oracleBin)
	command.Stdin = &input
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("oracle: %v", err)
	}
	var responses []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(output), []byte("\n")) {
		value, err := Parse(line)
		if err != nil {
			t.Fatalf("oracle response %q: %v", line, err)
		}
		responses = append(responses, value.(map[string]any))
	}
	if len(responses) != len(requests) {
		t.Fatalf("oracle: %d responses for %d requests", len(responses), len(requests))
	}
	return responses
}

// golden returns the stored response ({"ok": …} or {"panic": …}) to request, from
// testdata/golden/<name>.json or, with COLLAB_ORACLE set, from the oracle (and saves it).
func golden(t testing.TB, name string, request any) map[string]any {
	t.Helper()
	path := filepath.Join("testdata", "golden", name+".json")
	if oracleBin != "" {
		response := oracle(t, request)[0]
		file := map[string]any{"request": request, "rust": response}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		var pretty bytes.Buffer
		_ = json.Indent(&pretty, Marshal(file), "", " ")
		pretty.WriteByte('\n')
		if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden %s: %v (run with COLLAB_ORACLE to create it)", name, err)
	}
	value, err := Parse(data)
	if err != nil {
		t.Fatalf("golden %s: %v", name, err)
	}
	if !Equal(get(value, "request"), roundTrip(request)) {
		t.Fatalf("golden %s: the request changed; run with COLLAB_ORACLE", name)
	}
	response, _ := getObject(value, "rust")
	return response
}

func roundTrip(value any) any {
	parsed, err := Parse(Marshal(value))
	if err != nil {
		panic(err)
	}
	return parsed
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// withoutNewIDs replaces every UUID block id that does not occur in known (the request) with
// "<new>": fresh ids are random on both sides.
func withoutNewIDs(value any, known any) any {
	knownText := string(Marshal(known))
	var replace func(any) any
	replace = func(v any) any {
		switch x := v.(type) {
		case []any:
			out := make([]any, len(x))
			for i, item := range x {
				out[i] = replace(item)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(x))
			for key, item := range x {
				if id, ok := item.(string); ok && key == "id" && uuidPattern.MatchString(id) &&
					!strings.Contains(knownText, id) {
					out[key] = "<new>"
					continue
				}
				out[key] = replace(item)
			}
			return out
		}
		return v
	}
	return replace(value)
}

// assertSame fails when got differs from want after withoutNewIDs.
func assertSame(t testing.TB, label string, request, got, want any) {
	t.Helper()
	got = withoutNewIDs(roundTrip(got), request)
	want = withoutNewIDs(want, request)
	if !Equal(got, want) {
		t.Errorf("%s differs from Rust\n go:   %s\n rust: %s", label, Marshal(got), Marshal(want))
	}
}
