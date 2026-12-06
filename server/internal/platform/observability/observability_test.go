package observability

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// The JSON line has tracing_subscriber's shape, which existing log collectors parse.
func TestJSONLinesHaveTheTracingShape(t *testing.T) {
	var out bytes.Buffer
	logger := slog.New(NewHandler(&out, JSON, slog.LevelInfo))
	logger.Debug("hidden")
	logger.With("pid", 7).Warn("slow write transaction", "held_secs", 2.5, "application_name", "orbit:x:1")
	var line struct {
		Timestamp string         `json:"timestamp"`
		Level     string         `json:"level"`
		Fields    map[string]any `json:"fields"`
		Target    string         `json:"target"`
	}
	if strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("want one line, got %q", out.String())
	}
	if err := json.Unmarshal(out.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	if line.Level != "WARN" || line.Fields["message"] != "slow write transaction" || line.Fields["pid"] != 7.0 ||
		line.Fields["held_secs"] != 2.5 || line.Target != "orbit::platform::observability" ||
		len(line.Timestamp) != len("2026-12-03T22:10:14.028745Z") {
		t.Fatalf("line %s", out.String())
	}
}

func TestCompactLinesMatchTracing(t *testing.T) {
	var out bytes.Buffer
	h := NewHandler(&out, Compact, slog.LevelDebug)
	slog.New(h).Info("orbit listening", "address", "127.0.0.1:8080", "port", 8080)
	got := out.String()[len("2026-12-03T22:10:19.010049Z"):]
	want := `  INFO orbit::platform::observability: orbit listening address="127.0.0.1:8080" port=8080` + "\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if LevelFromEnv("warn") != slog.LevelWarn || LevelFromEnv("") != slog.LevelInfo || h.Enabled(context.Background(), slog.LevelDebug-1) {
		t.Fatal("levels")
	}
}

func TestRustLogOrbitDirectivesSetTheLevel(t *testing.T) {
	for value, want := range map[string]slog.Level{
		"":                                   slog.LevelInfo,
		"warn":                               slog.LevelWarn,
		"orbit_server=debug":                 slog.LevelDebug,
		"warn,orbit=debug,tower_http=off":    slog.LevelDebug,
		"orbit_mail=error,orbit_server=info": slog.LevelInfo,
		"tower_http=debug":                   slog.LevelInfo,
		"error,sqlx=debug":                   slog.LevelError,
		"orbit=nonsense":                     slog.LevelInfo,
	} {
		if got := LevelFromEnv(value); got != want {
			t.Errorf("RUST_LOG=%q: got %v, want %v", value, got, want)
		}
	}
}
