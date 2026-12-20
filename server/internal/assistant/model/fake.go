package model

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
)

// FakeStep is one scripted model turn: Text is streamed in one delta, then Calls are returned. Err fails the turn
// instead, after Text when both are set. Block, when set, is waited on before the turn ends (to hold a run inside a model call in tests).
type FakeStep struct {
	Text  string
	Calls []ToolCall
	Err   error
	Usage Usage
	Block <-chan struct{}
}

// Fake is a scripted Model for tests: each Step takes the next FakeStep and records its Request. A request that
// offers no tools (the call that names a conversation, which runs beside the answer) takes the next of Titles
// instead, so the answer's steps keep their order.
type Fake struct {
	mu       sync.Mutex
	Steps    []FakeStep
	Titles   []FakeStep
	Requests []Request
	next     int
	title    int
}

var errFakeExhausted = errors.New("fake model: no scripted step left")

func (f *Fake) Step(ctx context.Context, req Request, emit func(wire.Chunk)) (StepResult, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	steps, next := &f.Steps, &f.next
	if len(req.Tools) == 0 {
		steps, next = &f.Titles, &f.title
	}
	if *next >= len(*steps) {
		f.mu.Unlock()
		return StepResult{}, errFakeExhausted
	}
	step := (*steps)[*next]
	*next++
	f.mu.Unlock()
	if step.Block != nil {
		select {
		case <-step.Block:
		case <-ctx.Done():
			return StepResult{}, ctx.Err()
		}
	}
	if step.Text != "" {
		textID := "text-" + randomSuffix()
		emit(wire.Chunk{Type: wire.ChunkTextStart, ID: textID})
		emit(wire.Chunk{Type: wire.ChunkTextDelta, ID: textID, Delta: step.Text})
		if step.Err != nil {
			return StepResult{}, step.Err // the provider failed in the middle of the answer
		}
		emit(wire.Chunk{Type: wire.ChunkTextEnd, ID: textID})
	}
	if step.Err != nil {
		return StepResult{}, step.Err
	}
	dynamic := true
	var calls []ToolCall
	var offered []string
	for _, tool := range req.Tools {
		offered = append(offered, tool.Name)
	}
	for _, call := range step.Calls {
		emit(wire.Chunk{Type: wire.ChunkToolInputStart, ToolCallID: call.ID, ToolName: call.Name, Dynamic: &dynamic})
		if !slices.Contains(offered, call.Name) {
			// As the SDK does with a tool the request did not offer.
			emit(wire.Chunk{Type: wire.ChunkToolInputError, ToolCallID: call.ID, ToolName: call.Name, Dynamic: &dynamic,
				ErrorText: "AI_NoSuchToolError: Model tried to call unavailable tool '" + call.Name + "'. Available tools: " +
					strings.Join(offered, ", ") + "."})
			// and then ends the call with a masked tool error
			emit(wire.Chunk{Type: wire.ChunkToolOutputError, ToolCallID: call.ID, Dynamic: &dynamic, ErrorText: "An error occurred."})
			continue
		}
		if !json.Valid(call.Input) {
			// As the SDK does with input that does not parse: the call ends with masked input and tool errors, keeps
			// the raw text as a JSON string, and is not returned.
			raw, _ := json.Marshal(string(call.Input))
			emit(wire.Chunk{Type: wire.ChunkToolInputError, ToolCallID: call.ID, ToolName: call.Name, Dynamic: &dynamic,
				Input: raw, ErrorText: "An error occurred."})
			emit(wire.Chunk{Type: wire.ChunkToolOutputError, ToolCallID: call.ID, Dynamic: &dynamic, ErrorText: "An error occurred."})
			continue
		}
		emit(wire.Chunk{Type: wire.ChunkToolInputAvailable, ToolCallID: call.ID, ToolName: call.Name, Input: call.Input,
			Dynamic: &dynamic})
		calls = append(calls, call)
	}
	finish := "stop"
	if len(step.Calls) > 0 {
		finish = "tool-calls"
	}
	return StepResult{Calls: calls, Finish: finish, Usage: step.Usage}, nil
}

// Calls is the number of turns the fake has run.
func (f *Fake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Requests)
}

// Recorded is a copy of the requests the fake has received.
func (f *Fake) Recorded() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Request(nil), f.Requests...)
}
