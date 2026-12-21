// Package model is the assistant's seam to language models: one streamed model turn with tools, and a probe for
// the settings page. The only implementation is aisdk.go (github.com/grafana/ai-sdk); tests use Fake.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
)

// Provider is the kind of model API.
type Provider string

const (
	Anthropic        Provider = "anthropic"
	OpenAI           Provider = "openai"
	OpenAICompatible Provider = "openai_compatible"
)

// Valid says whether p is a known provider.
func (p Provider) Valid() bool { return p == Anthropic || p == OpenAI || p == OpenAICompatible }

// Config picks a model. BaseURL is required for OpenAICompatible and optional otherwise; APIKey may be empty for a
// local OpenAI-compatible server.
type Config struct {
	Provider Provider
	BaseURL  string
	APIKey   string
	Model    string
	// PublicOnly: the model was chosen by a workspace admin, so it reaches only https servers on public addresses
	// (no proxy from the environment, no redirects): the server cannot be made to call its own network.
	PublicOnly bool
}

// Tool is one tool definition as the model sees it.
type Tool struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// Request is one model turn: the system prompt, the conversation so far, and the tools it may call.
type Request struct {
	System   string
	Messages []wire.Message
	Tools    []Tool
}

// ToolCall is a call the model made in a turn.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// Usage counts the tokens of a model call. Input includes Cached.
type Usage struct {
	Input  int64
	Output int64
	Cached int64
}

// StepResult is the end of a model turn: its tool calls (none when the model answered), why it stopped, and the
// tokens it used.
type StepResult struct {
	Calls  []ToolCall
	Finish string
	Usage  Usage
}

// Model runs one model turn. Step streams the turn's text, reasoning and tool-input chunks to emit as they arrive
// (never start or finish chunks: the run owns the message), then returns the calls. It never retries; the run does.
type Model interface {
	Step(ctx context.Context, req Request, emit func(wire.Chunk)) (StepResult, error)
}

// Capabilities are what a model can take, recorded by Probe.
type Capabilities struct {
	Tools  bool `json:"tools"`
	Images bool `json:"images"`
	PDFs   bool `json:"pdfs"`
}

// Errors of a model call, classified from the provider's answer.
var (
	ErrKeyRefused  = errors.New("the AI key was refused")
	ErrRateLimited = errors.New("the AI provider is rate limiting requests")
	ErrUnavailable = errors.New("the AI provider is unavailable")
	// ErrModelMissing: the provider has no such model, or the key's account may not use it.
	ErrModelMissing = errors.New("the AI provider has no such model")
)

// Retryable says whether a model error may succeed when the turn is tried again.
func Retryable(err error) bool {
	return errors.Is(err, ErrRateLimited) || errors.Is(err, ErrUnavailable)
}

func (c Config) check() error {
	switch {
	case !c.Provider.Valid():
		return fmt.Errorf("unknown AI provider %q", c.Provider)
	case c.Model == "":
		return errors.New("choose a model")
	case c.Provider == OpenAICompatible && c.BaseURL == "":
		return errors.New("an OpenAI-compatible provider needs a base URL")
	}
	return nil
}

// probeTool is the tool Probe asks the model to call.
const probeTool = "report_ready"

// Probe sends one small tool-calling request: a model that does not call the tool cannot run the assistant.
func Probe(ctx context.Context, cfg Config) (Capabilities, error) {
	m, err := Open(cfg)
	if err != nil {
		return Capabilities{}, err
	}
	var user wire.Message
	if err := json.Unmarshal([]byte(`{"id":"probe","role":"user","parts":[{"type":"text","text":"Call the `+
		probeTool+` tool now."}]}`), &user); err != nil {
		return Capabilities{}, err
	}
	result, err := m.Step(ctx, Request{System: "You are testing a connection. Call the " + probeTool + " tool.",
		Messages: []wire.Message{user}, Tools: []Tool{{Name: probeTool, Description: "Report that you are ready.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}}}, func(wire.Chunk) {})
	if err != nil {
		return Capabilities{}, err
	}
	capabilities := Capabilities{}
	for _, call := range result.Calls {
		if call.Name == probeTool {
			capabilities.Tools = true
		}
	}
	// Anthropic and OpenAI models take images and PDFs; an OpenAI-compatible server is not assumed to.
	if cfg.Provider == Anthropic || cfg.Provider == OpenAI {
		capabilities.Images, capabilities.PDFs = true, true
	}
	return capabilities, nil
}
