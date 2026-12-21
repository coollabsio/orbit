package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

// calls runs the tools (TaskTools::execute).
type calls struct {
	api *tokenapi.TokenApi
}

func NewCalls(api *tokenapi.TokenApi) *calls { return &calls{api: api} }

// handler runs one tool. Its error is either an *RPCError (a protocol error, such as bad arguments) or an
// error of tokenapi, which toolError turns into a result.
type handler func(ctx context.Context, api *tokenapi.Authorized, args map[string]json.RawMessage) (any, error)

// handlers is every tool by name; filled by the init functions of the tools_*.go files.
var handlers = map[string]handler{}

func register(name string, h handler) {
	if _, dup := handlers[name]; dup {
		panic("mcp: tool registered twice: " + name)
	}
	handlers[name] = h
}

// execute is TaskTools::execute: pick the workspace, run get_me without a scope, else authorize the tool's scope
// (before its arguments are read) and run it.
func (c *calls) execute(ctx context.Context, principals []*apitokens.Principal, name string,
	args map[string]json.RawMessage) (json.RawMessage, *RPCError) {
	principal, rpcErr := selectWorkspace(principals, name, args)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if name == "search" {
		return c.search(ctx, principal, args)
	}
	scope := requiredScope(name)
	if scope == nil {
		var empty struct{}
		if rpcErr := arguments(args, &empty); rpcErr != nil {
			return nil, rpcErr
		}
		me, err := c.api.Me(ctx, principal, principals)
		return result(me, err)
	}
	api, err := c.api.Authorize(ctx, principal, *scope, "mcp")
	if err != nil {
		return toolError(err)
	}
	run, ok := handlers[name]
	if !ok {
		if definition(name) != nil {
			// Listed but not implemented: a server fault, never "Unknown tool" for a listed tool.
			slog.Error("mcp tool is not ported", "tool", name)
			return nil, internalError("Service is unavailable")
		}
		return nil, invalidParams("Unknown tool")
	}
	value, err := run(ctx, api, args)
	return result(value, err)
}

func result(value any, err error) (json.RawMessage, *RPCError) {
	if err != nil {
		return toolError(err)
	}
	if img, ok := value.(image); ok {
		mimeType, _ := jsonx.Marshal(img.mimeType)
		return json.RawMessage(fmt.Sprintf(`{"content":[{"type":"image","data":"%s","mimeType":%s}],"isError":false}`,
			base64.StdEncoding.EncodeToString(img.data), mimeType)), nil
	}
	out, err := structured(value)
	if err != nil {
		slog.Error("mcp tool result does not encode", "error", err)
		return nil, internalError("Service is unavailable")
	}
	return out, nil
}

// decode reads a tool's arguments; the *RPCError comes back as an error only when there is one.
func decode(args map[string]json.RawMessage, dst any) error {
	if rpcErr := arguments(args, dst); rpcErr != nil {
		return rpcErr
	}
	return nil
}

func id1(raw string) (id.ID, error) {
	parsed, rpcErr := parseID(raw)
	if rpcErr != nil {
		return id.ID{}, rpcErr
	}
	return parsed, nil
}

func optionalID(raw *string) (*id.ID, error) {
	if raw == nil {
		return nil, nil
	}
	parsed, err := id1(*raw)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func ids(raw []string) ([]id.ID, error) {
	parsed, rpcErr := parseIDs(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return parsed, nil
}

// limit is Option<usize>: a uint argument, as an int for tokenapi.
func limit(raw *uint) *int {
	if raw == nil {
		return nil
	}
	n := int(min(*raw, uint(1<<31-1)))
	return &n
}

// parseDue is parse_due: a deadline day at noon UTC, or an RFC 3339 time.
func parseDue(raw *string, field string) (*timestamp.Millis, error) {
	if raw == nil {
		return nil, nil
	}
	at, ok := tokenapi.ParsePlanTime(*raw, tokenapi.NoonMS)
	if !ok {
		return nil, invalidParams(field + " must be YYYY-MM-DD or an RFC 3339 time")
	}
	return &at, nil
}

func bytesReader(data []byte) *bytes.Reader { return bytes.NewReader(data) }

// present checks that a required raw JSON argument was sent; null counts as sent.
func present(args map[string]json.RawMessage, name string) error {
	if _, ok := args[name]; !ok {
		return invalidParams("Invalid tool arguments")
	}
	return nil
}

// rawOrNull is the raw JSON of a nullable argument, null for nil.
func rawOrNull(raw *json.RawMessage) json.RawMessage {
	if raw == nil {
		return json.RawMessage("null")
	}
	return *raw
}
