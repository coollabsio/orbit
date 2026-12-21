package model

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	anthropicoption "github.com/anthropics/anthropic-sdk-go/option"
	aisdk "github.com/grafana/ai-sdk"
	"github.com/grafana/ai-sdk/provider"
	"github.com/grafana/ai-sdk/providers/anthropic"
	"github.com/grafana/ai-sdk/providers/openai"
	openaicompatible "github.com/grafana/ai-sdk/providers/openai-compatible"
	"github.com/grafana/ai-sdk/schema"
	openaioption "github.com/openai/openai-go/v3/option"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func randomSuffix() string { return id.New().String() }

// sdkModel runs one turn through grafana/ai-sdk's StreamText. Every tool is a dynamic tool without Execute, so the
// SDK stops after the turn and returns the calls; the run executes them.
type sdkModel struct {
	provider Provider
	lm       provider.LanguageModel
}

// Open makes the model of cfg. It makes no network call.
func Open(cfg Config) (Model, error) {
	if err := cfg.check(); err != nil {
		return nil, err
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	var client *http.Client
	if cfg.PublicOnly {
		client = publicClient()
	}
	var lm provider.LanguageModel
	switch cfg.Provider {
	case Anthropic:
		var opts []anthropic.Option
		if baseURL != "" {
			opts = append(opts, anthropic.WithRequestOptions(anthropicoption.WithBaseURL(baseURL+"/")))
		}
		if client != nil {
			opts = append(opts, anthropic.WithRequestOptions(anthropicoption.WithHTTPClient(client)))
		}
		lm = anthropic.New(cfg.APIKey, cfg.Model, opts...)
	case OpenAI:
		var opts []openai.Option
		if baseURL != "" {
			opts = append(opts, openai.WithRequestOptions(openaioption.WithBaseURL(baseURL+"/")))
		}
		if client != nil {
			opts = append(opts, openai.WithRequestOptions(openaioption.WithHTTPClient(client)))
		}
		lm = openai.NewResponses(cfg.APIKey, cfg.Model, opts...)
	case OpenAICompatible:
		opts := []openaicompatible.Option{openaicompatible.WithBaseURL(baseURL),
			openaicompatible.WithProviderName(string(OpenAICompatible)), openaicompatible.WithIncludeUsage(true)}
		if cfg.APIKey != "" {
			opts = append(opts, openaicompatible.WithAPIKey(cfg.APIKey))
		}
		if client != nil {
			opts = append(opts, openaicompatible.WithHTTPClient(client))
		}
		lm = openaicompatible.New(cfg.Model, opts...)
	}
	return &sdkModel{provider: cfg.Provider, lm: lm}, nil
}

// publicClient connects only to public addresses: no proxy from the environment (it would resolve the host itself,
// past the filter) and no redirects (one could point at a private address).
func publicClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = files.PublicDialer(&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second})
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ephemeral marks the system prompt and the tool block as cacheable on Anthropic: both repeat on every turn.
func (m *sdkModel) cacheOptions(kind string) provider.ProviderOptions {
	if m.provider != Anthropic {
		return nil
	}
	control := &anthropic.CacheControlType{Type: "ephemeral"}
	if kind == "tool" {
		return provider.ProviderOptions{"anthropic": anthropic.AnthropicToolOptions{CacheControl: control}}
	}
	return provider.ProviderOptions{"anthropic": anthropic.AnthropicSystemMessageOptions{CacheControl: control}}
}

// stallAfter is how long a step waits for the provider's next chunk before it gives up: a stream that stays open
// and sends nothing would hold the run (and an automation, which has no one to press Stop) forever.
var stallAfter = 2 * time.Minute

// firstChunkWithin is how long a step waits for the provider's first chunk: a model that reasons in silence (it
// sends no reasoning) can think for minutes before it says anything.
var firstChunkWithin = 10 * time.Minute

var errStalled = errors.New("the AI provider stopped sending")

func (m *sdkModel) Step(ctx context.Context, req Request, emit func(wire.Chunk)) (StepResult, error) {
	tools := aisdk.ToolSet{}
	for i, t := range req.Tools {
		input, err := schema.SchemaFromJSON(t.InputSchema)
		if err != nil {
			return StepResult{}, fmt.Errorf("tool %s: %w", t.Name, err)
		}
		tool := aisdk.Tool{Type: aisdk.UserToolDynamic, Description: t.Description, InputSchema: input}
		if i == len(req.Tools)-1 {
			tool.ProviderOptions = m.cacheOptions("tool")
		}
		tools[t.Name] = tool
	}
	opts := []aisdk.StreamOption{
		aisdk.WithSystemMessages(aisdk.SystemModelMessage{Content: req.System, ProviderOptions: m.cacheOptions("system")}),
		aisdk.WithMessages(req.Messages...),
		aisdk.WithStopWhen(aisdk.StepCountIs(1)),
		aisdk.WithMaxRetries(0),
	}
	if len(tools) > 0 {
		opts = append(opts, aisdk.WithTools(tools))
	}
	// every chunk, reasoning included, shows the provider is still at work; silence past firstChunkWithin before the
	// first chunk, or past stallAfter after one, ends the step
	stepCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	stall := time.AfterFunc(firstChunkWithin, func() { stop(errStalled) })
	defer stall.Stop()
	result := aisdk.StreamText(stepCtx, m.lm, opts...)
	for chunk := range result.ToUIMessageStream(aisdk.WithUIMessageStreamStart(false),
		aisdk.WithUIMessageStreamFinish(false)) {
		// the SDK starts the step itself, before the provider sends anything
		if chunk.Type != aisdk.ChunkStartStep {
			stall.Reset(stallAfter)
		}
		if chunk.Type == aisdk.ChunkError {
			continue // the error comes back from Err, classified
		}
		emit(chunk)
	}
	result.Wait()
	if errors.Is(context.Cause(stepCtx), errStalled) && ctx.Err() == nil {
		return StepResult{}, fmt.Errorf("%w: %w", ErrUnavailable, errStalled)
	}
	if err := result.Err(); err != nil {
		return StepResult{}, classify(err)
	}
	// the SDK ends an aborted stream without an error: what came before the deadline or the stop is not an answer
	if err := ctx.Err(); err != nil {
		return StepResult{}, err
	}
	out := StepResult{Finish: string(result.FinishReason().Unified), Usage: usage(result.Usage())}
	for _, call := range result.ToolCalls() {
		if call.Invalid {
			continue // the stream already ended it with tool-input-error; the model sees that error next step
		}
		out.Calls = append(out.Calls, ToolCall{ID: call.ToolCallID, Name: call.ToolName, Input: call.Input})
	}
	return out, nil
}

func usage(u provider.Usage) Usage {
	value := func(p *int) int64 {
		if p == nil {
			return 0
		}
		return int64(*p)
	}
	return Usage{Input: value(u.InputTokens.Total), Output: value(u.OutputTokens.Total), Cached: value(u.InputTokens.CacheRead)}
}

// classify maps a provider failure to ErrKeyRefused, ErrRateLimited, ErrModelMissing or ErrUnavailable, keeping
// the original error in the chain.
func classify(err error) error {
	var call *provider.APICallError
	if !errors.As(err, &call) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	switch {
	case call.StatusCode == http.StatusUnauthorized || call.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: %w", ErrKeyRefused, err)
	case call.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("%w: %w", ErrRateLimited, err)
	case call.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %w", ErrModelMissing, err)
	case call.StatusCode >= 500 || call.StatusCode == 0:
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}
