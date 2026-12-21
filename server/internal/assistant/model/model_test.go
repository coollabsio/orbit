package model

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
)

// Recorded provider answers: a little text, then one call of list_tasks with {"query":"overdue"}.
const anthropicToolStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1,"cache_read_input_tokens":4}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Looking"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"list_tasks","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"overdue\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":20}}

event: message_stop
data: {"type":"message_stop"}

`

const openAIToolStream = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Looking"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"list_tasks","arguments":""}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"query\":\"overdue\"}"}}]},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":20,"total_tokens":32}}

data: [DONE]

`

const openAITextStream = `data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"I cannot call tools."},"finish_reason":null}]}

data: {"id":"c2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`

func sseServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":{"type":"error","message":"refused"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

var listTasks = Tool{Name: "list_tasks", Description: "List tasks.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`)}

func userMessage(t *testing.T, text string) wire.Message {
	t.Helper()
	var m wire.Message
	if err := json.Unmarshal([]byte(`{"id":"u1","role":"user","parts":[{"type":"text","text":`+
		strings.TrimSpace(mustJSON(t, text))+`}]}`), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	encoded, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func runStep(t *testing.T, m Model) ([]wire.Chunk, StepResult, error) {
	t.Helper()
	var chunks []wire.Chunk
	result, err := m.Step(context.Background(), Request{System: "You are Orbit.",
		Messages: []wire.Message{userMessage(t, "what is overdue?")}, Tools: []Tool{listTasks}},
		func(c wire.Chunk) { chunks = append(chunks, c) })
	return chunks, result, err
}

func text(chunks []wire.Chunk) string {
	var b strings.Builder
	for _, c := range chunks {
		if c.Type == wire.ChunkTextDelta {
			b.WriteString(c.Delta)
		}
	}
	return b.String()
}

func TestFakeStepEmitsChunksAndCalls(t *testing.T) {
	fake := &Fake{Steps: []FakeStep{{Text: "Looking", Calls: []ToolCall{{ID: "c1", Name: "list_tasks",
		Input: json.RawMessage(`{"query":"overdue"}`)}}, Usage: Usage{Input: 3, Output: 2}}}}
	chunks, result, err := runStep(t, fake)
	if err != nil {
		t.Fatal(err)
	}
	if text(chunks) != "Looking" || len(result.Calls) != 1 || result.Calls[0].Name != "list_tasks" ||
		result.Usage.Input != 3 || len(fake.Requests) != 1 || fake.Requests[0].System != "You are Orbit." {
		t.Fatalf("chunks = %+v, result = %+v", chunks, result)
	}
	if _, _, err := runStep(t, fake); err == nil {
		t.Fatal("a fake with no steps left must fail")
	}
}

func TestAISDKStepAgainstRecordedServer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(url string) Config
		body   string
		cached int64
	}{
		{"anthropic", func(url string) Config {
			return Config{Provider: Anthropic, BaseURL: url, APIKey: "k", Model: "claude-test"}
		}, anthropicToolStream, 4},
		{"openai_compatible", func(url string) Config {
			return Config{Provider: OpenAICompatible, BaseURL: url, APIKey: "k", Model: "m"}
		}, openAIToolStream, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := sseServer(t, http.StatusOK, tc.body)
			m, err := Open(tc.config(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			chunks, result, err := runStep(t, m)
			if err != nil {
				t.Fatal(err)
			}
			if got := text(chunks); got != "Looking" {
				t.Fatalf("text = %q", got)
			}
			if len(result.Calls) != 1 || result.Calls[0].Name != "list_tasks" || result.Calls[0].ID == "" {
				t.Fatalf("calls = %+v", result.Calls)
			}
			var input map[string]string
			if err := json.Unmarshal(result.Calls[0].Input, &input); err != nil || input["query"] != "overdue" {
				t.Fatalf("input = %s (%v)", result.Calls[0].Input, err)
			}
			if result.Usage.Input == 0 || result.Usage.Output != 20 || result.Usage.Cached != tc.cached {
				t.Fatalf("usage = %+v", result.Usage)
			}
			for _, c := range chunks {
				if c.Type == wire.ChunkStart || c.Type == wire.ChunkFinish {
					t.Fatalf("a step must not open or close the message: %+v", c)
				}
			}
		})
	}
}

func TestClassifiesProviderErrors(t *testing.T) {
	for status, want := range map[int]error{
		http.StatusUnauthorized:       ErrKeyRefused,
		http.StatusForbidden:          ErrKeyRefused,
		http.StatusTooManyRequests:    ErrRateLimited,
		http.StatusServiceUnavailable: ErrUnavailable,
		http.StatusNotFound:           ErrModelMissing,
	} {
		server := sseServer(t, status, "")
		m, err := Open(Config{Provider: OpenAICompatible, BaseURL: server.URL, APIKey: "k", Model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := runStep(t, m); !errors.Is(err, want) {
			t.Fatalf("status %d: err = %v, want %v", status, err, want)
		}
	}
}

func TestProbeReportsToolSupport(t *testing.T) {
	calls := sseServer(t, http.StatusOK, strings.ReplaceAll(openAIToolStream, "list_tasks", probeTool))
	capabilities, err := Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: calls.URL, Model: "m"})
	if err != nil || !capabilities.Tools {
		t.Fatalf("tool-calling model: %+v, %v", capabilities, err)
	}
	plain := sseServer(t, http.StatusOK, openAITextStream)
	capabilities, err = Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: plain.URL, Model: "m"})
	if err != nil || capabilities.Tools {
		t.Fatalf("model without tools: %+v, %v", capabilities, err)
	}
	refused := sseServer(t, http.StatusUnauthorized, "")
	if _, err := Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: refused.URL, Model: "m"}); !errors.Is(err, ErrKeyRefused) {
		t.Fatalf("refused key: err = %v", err)
	}
}

func TestOpenRefusesIncompleteConfig(t *testing.T) {
	for _, cfg := range []Config{{Provider: "other", Model: "m"}, {Provider: Anthropic}, {Provider: OpenAICompatible, Model: "m"}} {
		if _, err := Open(cfg); err == nil {
			t.Fatalf("Open(%+v) must fail", cfg)
		}
	}
}

// A workspace's own model connects only to public addresses, also when its name resolves to a private one.
func TestPublicOnlyRefusesPrivateAddresses(t *testing.T) {
	local := sseServer(t, http.StatusOK, strings.ReplaceAll(openAIToolStream, "list_tasks", probeTool))
	if _, err := Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: local.URL, Model: "m"}); err != nil {
		t.Fatalf("the instance model reaches a local server: %v", err)
	}
	if _, err := Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: local.URL, Model: "m", PublicOnly: true}); err == nil {
		t.Fatal("a public-only model must not reach 127.0.0.1")
	}
	named := strings.Replace(local.URL, "127.0.0.1", "localhost", 1)
	if _, err := Probe(context.Background(), Config{Provider: OpenAICompatible, BaseURL: named, Model: "m", PublicOnly: true}); err == nil {
		t.Fatal("a public-only model must not reach a name that resolves to a private address")
	}
}

// A step cut off by its deadline is an error, not a short answer: the caller must not save or use what came before.
func TestStepPastItsDeadlineFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Half"},"finish_reason":null}]}` + "\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	m, err := Open(Config{Provider: OpenAICompatible, BaseURL: server.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err = m.Step(ctx, Request{System: "You are Orbit.", Messages: []wire.Message{userMessage(t, "hi")}}, func(wire.Chunk) {})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the deadline", err)
	}
}

func TestStepThatStopsSendingFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Half"},"finish_reason":null}]}` + "\n\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done() // the provider keeps the stream open and sends nothing more
	}))
	t.Cleanup(server.Close)
	before := stallAfter
	stallAfter = 200 * time.Millisecond
	t.Cleanup(func() { stallAfter = before })
	m, err := Open(Config{Provider: OpenAICompatible, BaseURL: server.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		// no deadline from the caller: an automation run has none
		_, err := m.Step(context.Background(), Request{System: "You are Orbit.", Messages: []wire.Message{userMessage(t, "hi")}}, func(wire.Chunk) {})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatalf("err = %v, want the provider unavailable", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the step still waits for a provider that stopped sending")
	}
}

// A model that thinks in silence before its first word (hidden reasoning) is not a provider that stopped sending:
// the wait for the first chunk is longer than the wait between chunks.
func TestStepWaitsLongerForTheFirstChunk(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		time.Sleep(600 * time.Millisecond) // it reasons before it says anything
		_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}` + "\n\n" +
			`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			"data: [DONE]\n\n"))
	}))
	t.Cleanup(server.Close)
	beforeStall, beforeFirst := stallAfter, firstChunkWithin
	stallAfter, firstChunkWithin = 200*time.Millisecond, 3*time.Second
	t.Cleanup(func() { stallAfter, firstChunkWithin = beforeStall, beforeFirst })
	m, err := Open(Config{Provider: OpenAICompatible, BaseURL: server.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Step(context.Background(), Request{System: "You are Orbit.", Messages: []wire.Message{userMessage(t, "hi")}},
		func(wire.Chunk) {}); err != nil {
		t.Fatalf("err = %v, want the answer", err)
	}
}

// The provider gets each tool's whole input schema: a model that cannot see a tool's required fields guesses them
// one by one.
func TestProviderGetsTheToolSchemas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(url string) Config
		body   string
	}{
		{"anthropic", func(url string) Config {
			return Config{Provider: Anthropic, BaseURL: url, APIKey: "k", Model: "claude-test"}
		}, anthropicToolStream},
		{"openai_compatible", func(url string) Config {
			return Config{Provider: OpenAICompatible, BaseURL: url, APIKey: "k", Model: "m"}
		}, openAIToolStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			m, err := Open(tc.config(server.URL))
			if err != nil {
				t.Fatal(err)
			}
			tool := Tool{Name: "create_automation", Description: "Create an automation.", InputSchema: json.RawMessage(
				`{"type":"object","additionalProperties":false,"required":["name","schedule"],"properties":{` +
					`"name":{"type":"string","description":"A short name."},"schedule":{"type":"string"}}}`)}
			if _, err := m.Step(context.Background(), Request{System: "s", Messages: []wire.Message{userMessage(t, "hi")},
				Tools: []Tool{tool}}, func(wire.Chunk) {}); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`"required":["name","schedule"]`, `"A short name."`} {
				if !strings.Contains(string(sent), want) {
					t.Errorf("the request has no %s: %s", want, sent)
				}
			}
		})
	}
}
