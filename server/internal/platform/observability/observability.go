// Package observability installs the process logger: slog records
// written in the line formats of tracing_subscriber, compact text in development (ORBIT_ENV=development) and
// JSON otherwise, at the level of RUST_LOG (default info), so log collectors keep working after the switch.
package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Format int

const (
	Compact Format = iota
	JSON
)

// FormatFor is the log format for orbitEnv: compact text for ORBIT_ENV=development, else JSON.
func FormatFor(orbitEnv string) Format {
	if orbitEnv == "development" {
		return Compact
	}
	return JSON
}

// Init makes slog's default logger write to stdout, like tracing_subscriber::fmt, with ANSI colors in the
// compact format unless NO_COLOR is set.
func Init(format Format) {
	h := NewHandler(os.Stdout, format, LevelFromEnv(os.Getenv("RUST_LOG")))
	h.ansi = os.Getenv("NO_COLOR") == ""
	slog.SetDefault(slog.New(h))
}

// LevelFromEnv reads the level of an EnvFilter directive list (RUST_LOG): the last bare level (trace, debug,
// info, warn, error, off), default info. A directive for an Orbit module (a target that starts with "orbit",
// such as orbit_server=debug) overrides it, as all Go log records come from Orbit code; with several, the most
// verbose wins. Directives for other targets named Rust libraries, which Go does not have, and change nothing.
func LevelFromEnv(value string) slog.Level {
	level := slog.LevelInfo
	var orbit *slog.Level
	for _, directive := range strings.Split(value, ",") {
		target, name, scoped := strings.Cut(strings.ToLower(strings.TrimSpace(directive)), "=")
		if !scoped {
			name, target = target, ""
		}
		parsed, ok := levelNamed(name)
		switch {
		case !ok:
		case !scoped:
			level = parsed
		case strings.HasPrefix(target, "orbit") && (orbit == nil || parsed < *orbit):
			orbit = &parsed
		}
	}
	if orbit != nil {
		return *orbit
	}
	return level
}

func levelNamed(name string) (slog.Level, bool) {
	switch name {
	case "trace", "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	case "off":
		return slog.LevelError + 100, true
	}
	return 0, false
}

// Handler writes one line per record.
type Handler struct {
	mu     *sync.Mutex
	out    io.Writer
	format Format
	level  slog.Level
	ansi   bool
	attrs  []slog.Attr
	groups []string
}

func NewHandler(out io.Writer, format Format, level slog.Level) *Handler {
	return &Handler{mu: &sync.Mutex{}, out: out, format: format, level: level}
}

func (h *Handler) Enabled(_ context.Context, level slog.Level) bool { return level >= h.level }

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append(append([]slog.Attr(nil), h.attrs...), qualify(h.groups, attrs)...)
	return &next
}

func (h *Handler) WithGroup(name string) slog.Handler {
	next := *h
	next.groups = append(append([]string(nil), h.groups...), name)
	return &next
}

func qualify(groups []string, attrs []slog.Attr) []slog.Attr {
	if len(groups) == 0 {
		return attrs
	}
	prefix := strings.Join(groups, ".") + "."
	out := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		out[i] = slog.Attr{Key: prefix + a.Key, Value: a.Value}
	}
	return out
}

// levelName is tracing's level text.
func levelName(level slog.Level) string {
	switch {
	case level < slog.LevelInfo:
		return "DEBUG"
	case level < slog.LevelWarn:
		return "INFO"
	case level < slog.LevelError:
		return "WARN"
	default:
		return "ERROR"
	}
}

// target is the Go package of the call site, like tracing's module path target (orbit::platform::db for
// server/internal/platform/db).
func target(pc uintptr) string {
	if pc == 0 {
		return "orbit"
	}
	fn := runtime.FuncForPC(pc)
	if fn == nil {
		return "orbit"
	}
	name := fn.Name()
	if slash := strings.LastIndex(name, "/"); slash >= 0 {
		if dot := strings.Index(name[slash:], "."); dot >= 0 {
			name = name[:slash+dot]
		}
	} else if dot := strings.Index(name, "."); dot >= 0 {
		name = name[:dot]
	}
	name = strings.TrimPrefix(name, "github.com/coollabsio/orbit/server/")
	name = strings.TrimPrefix(name, "internal/")
	return "orbit::" + strings.ReplaceAll(name, "/", "::")
}

func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	fields := append([]slog.Attr(nil), h.attrs...)
	var own []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		own = append(own, a)
		return true
	})
	fields = append(fields, qualify(h.groups, own)...)
	timestamp := r.Time.UTC().Format("2006-01-02T15:04:05.000000Z")
	var line []byte
	if h.format == JSON {
		line = h.jsonLine(timestamp, r, fields)
	} else {
		line = h.compactLine(timestamp, r, fields)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := h.out.Write(line)
	return err
}

// jsonLine is tracing_subscriber's JSON: {"timestamp","level","fields":{"message",…},"target"}.
func (h *Handler) jsonLine(timestamp string, r slog.Record, fields []slog.Attr) []byte {
	var b strings.Builder
	b.WriteString(`{"timestamp":`)
	writeJSON(&b, timestamp)
	b.WriteString(`,"level":`)
	writeJSON(&b, levelName(r.Level))
	b.WriteString(`,"fields":{"message":`)
	writeJSON(&b, r.Message)
	for _, a := range flatten("", fields) {
		b.WriteByte(',')
		writeJSON(&b, a.Key)
		b.WriteByte(':')
		writeJSON(&b, jsonValue(a.Value))
	}
	b.WriteString(`},"target":`)
	writeJSON(&b, target(r.PC))
	b.WriteString("}\n")
	return []byte(b.String())
}

// compactLine is tracing_subscriber's compact text: "<time>  INFO <target>: <message> k=v", strings quoted and
// escaped as tracing_subscriber does. With ansi, the same escape codes as tracing_subscriber.
func (h *Handler) compactLine(timestamp string, r slog.Record, fields []slog.Attr) []byte {
	paint := func(code, text string) string {
		if !h.ansi {
			return text
		}
		return "\x1b[" + code + "m" + text + "\x1b[0m"
	}
	var b strings.Builder
	level := levelName(r.Level)
	fmt.Fprintf(&b, "%s %s %s%s %s", paint("2", timestamp), paint(levelColors[level], fmt.Sprintf("%5s", level)),
		paint("2", target(r.PC)), paint("2", ":"), r.Message)
	for _, a := range flatten("", fields) {
		value := textValue(a.Value)
		if a.Value.Kind() == slog.KindString {
			value = strconv.Quote(value)
		}
		fmt.Fprintf(&b, " %s%s%s", paint("3", a.Key), paint("2", "="), value)
	}
	b.WriteByte('\n')
	return []byte(b.String())
}

var levelColors = map[string]string{"DEBUG": "34", "INFO": "32", "WARN": "33", "ERROR": "31"}

func flatten(prefix string, attrs []slog.Attr) []slog.Attr {
	var out []slog.Attr
	for _, a := range attrs {
		a.Value = a.Value.Resolve()
		if a.Equal(slog.Attr{}) {
			continue
		}
		key := a.Key
		if prefix != "" {
			key = prefix + "." + key
		}
		if a.Value.Kind() == slog.KindGroup {
			out = append(out, flatten(key, a.Value.Group())...)
			continue
		}
		out = append(out, slog.Attr{Key: key, Value: a.Value})
	}
	return out
}

func jsonValue(v slog.Value) any {
	switch v.Kind() {
	case slog.KindBool:
		return v.Bool()
	case slog.KindInt64:
		return v.Int64()
	case slog.KindUint64:
		return v.Uint64()
	case slog.KindFloat64:
		return v.Float64()
	case slog.KindDuration:
		return v.Duration().String()
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	default:
		return textValue(v)
	}
}

func textValue(v slog.Value) string {
	switch v.Kind() {
	case slog.KindTime:
		return v.Time().UTC().Format(time.RFC3339Nano)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return err.Error()
		}
	}
	return v.String()
}

func writeJSON(b *strings.Builder, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		data, _ = json.Marshal(fmt.Sprint(v))
	}
	b.Write(data)
}
