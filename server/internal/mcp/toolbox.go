package mcp

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// Annotations are the MCP tool hints the assistant's approval policy reads.
type Annotations struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	OpenWorld   bool `json:"openWorldHint"`
	Idempotent  bool `json:"idempotentHint"`
}

// ToolDef is a tool as the assistant sees it: the MCP definition and the assistant's metadata. Group is the
// find_tools group, Core sends the tool on every turn, Renders names the client renderer of its result.
type ToolDef struct {
	Name        string
	Description string
	InputSchema json.RawMessage
	Annotations Annotations
	Group       string
	Core        bool
	Renders     string
	// Touches says where a result names the resources it shows, by kind (project, task, doc, conversation): JSON
	// pointers into the structured output, or into the input with the prefix "input:"; "*" stands for each item
	// of an array, and a final "!" means the pointer must find one. Empty: the tool shows nothing of the
	// workspace that a member could not see. Nil: unknown, so the assistant treats its result as private.
	Touches map[string][]string
}

type extraTool struct {
	def ToolDef
	run func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error)
}

// Toolbox is the tool registry of the assistant: the MCP tools, run exactly as /mcp runs them, and the tools only
// the assistant has. One Toolbox per Tools; Tools.Toolbox gives it.
type Toolbox struct {
	tools *Tools
	mu    sync.RWMutex
	extra map[string]extraTool
	order []string
}

// Toolbox is the registry the assistant shares with this MCP server.
func (t *Tools) Toolbox() *Toolbox { return t.toolbox }

// Register adds a tool that only the assistant lists and calls; /mcp never shows it. A name twice panics.
func (b *Toolbox) Register(def ToolDef, run func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, dup := b.extra[def.Name]; dup || definition(def.Name) != nil {
		panic("mcp: tool registered twice: " + def.Name)
	}
	b.extra[def.Name] = extraTool{def: def, run: run}
	b.order = append(b.order, def.Name)
}

// List is the tools p may call: the MCP tools its scopes allow, in tools.json order, then the assistant's own.
func (b *Toolbox) List(p *apitokens.Principal) []ToolDef {
	out := []ToolDef{}
	for i := range definitions {
		if listed(&definitions[i], p) {
			out = append(out, definitions[i].tool)
		}
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, name := range b.order {
		out = append(out, b.extra[name].def)
	}
	return out
}

// Call runs a tool for p. The result is the MCP CallToolResult, isError says whether the tool refused; the error
// is a protocol error (an unknown tool, arguments that do not decode), which the caller reports to the model as
// a failed call.
func (b *Toolbox) Call(ctx context.Context, p *apitokens.Principal, name string, args json.RawMessage) (json.RawMessage, bool, error) {
	b.mu.RLock()
	extra, ok := b.extra[name]
	b.mu.RUnlock()
	if ok {
		value, err := extra.run(ctx, p, args)
		if err != nil {
			return toolRefusal(err.Error()), true, nil
		}
		if done, ok := value.(Result); ok {
			return done.Raw, done.IsError, nil
		}
		out, err := structured(value)
		if err != nil {
			return nil, false, err
		}
		return out, false, nil
	}
	if definition(name) == nil {
		return nil, false, invalidParams("Unknown tool")
	}
	var arguments map[string]json.RawMessage
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &arguments); err != nil {
			return nil, false, invalidParams("Invalid tool arguments")
		}
	}
	out, rpcErr := b.tools.calls.execute(ctx, []*apitokens.Principal{p}, name, arguments)
	if rpcErr != nil {
		return nil, false, rpcErr
	}
	var head struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(out, &head); err != nil {
		return nil, false, err
	}
	return out, head.IsError, nil
}

// Result is a finished CallToolResult: an assistant tool that returns one (from CallAPI) answers with it as is.
type Result struct {
	Raw     json.RawMessage
	IsError bool
}

// CallAPI runs op with p's token API authorized for scope, as an MCP tool runs, and returns its CallToolResult:
// a refusal is the text an MCP client would read. For assistant tools built on a token API operation.
func (b *Toolbox) CallAPI(ctx context.Context, p *apitokens.Principal, scope apitokens.Scope,
	op func(api *tokenapi.Authorized) (any, error)) (Result, error) {
	api, err := b.tools.calls.api.Authorize(ctx, p, scope, "assistant")
	var out json.RawMessage
	var rpcErr *RPCError
	if err != nil {
		out, rpcErr = toolError(err)
	} else {
		out, rpcErr = result(op(api))
	}
	if rpcErr != nil {
		return Result{}, rpcErr
	}
	var head struct {
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(out, &head); err != nil {
		return Result{}, err
	}
	return Result{Raw: out, IsError: head.IsError}, nil
}
