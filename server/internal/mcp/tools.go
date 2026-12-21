package mcp

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

//go:embed tools.json
var toolsJSON []byte

// toolDef is one tool of tools.json: its definition as the 0.5.1 server listed it, and the scope it needs (nil: get_me,
// which every connection may call).
type toolDef struct {
	name   string
	scope  *apitokens.Scope
	raw    json.RawMessage // the tools/list item
	schema json.RawMessage // its inputSchema
	// wide is raw with the workspace_id argument (with_workspace_argument), for a connection that covers several
	// workspaces.
	wide json.RawMessage
	// tool is the definition the assistant gets: the tool's fields and the assistant keys of its item (group,
	// core, renders, touches), which tools/list never shows.
	tool ToolDef
}

// workspaceArgument is the tool argument that picks the workspace of a connection that covers several.
const workspaceArgument = "workspace_id"

var definitions = loadDefinitions()

func loadDefinitions() []toolDef {
	var items []struct {
		Scope   *apitokens.Scope    `json:"scope"`
		Group   string              `json:"group"`
		Core    bool                `json:"core"`
		Renders string              `json:"renders"`
		Touches map[string][]string `json:"touches"`
		Tool    json.RawMessage     `json:"tool"`
	}
	if err := json.Unmarshal(toolsJSON, &items); err != nil {
		panic("mcp: tools.json: " + err.Error())
	}
	defs := make([]toolDef, 0, len(items))
	for _, item := range items {
		var head struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"inputSchema"`
			Annotations struct {
				ReadOnly    bool `json:"readOnlyHint"`
				Destructive bool `json:"destructiveHint"`
				OpenWorld   bool `json:"openWorldHint"`
				Idempotent  bool `json:"idempotentHint"`
			} `json:"annotations"`
		}
		if err := json.Unmarshal(item.Tool, &head); err != nil {
			panic("mcp: tools.json: " + err.Error())
		}
		defs = append(defs, toolDef{name: head.Name, scope: item.Scope, raw: item.Tool, schema: head.InputSchema,
			wide: withWorkspaceArgument(item.Tool, head.InputSchema),
			tool: ToolDef{Name: head.Name, Description: head.Description, InputSchema: head.InputSchema,
				Annotations: Annotations(head.Annotations), Group: item.Group, Core: item.Core, Renders: item.Renders,
				Touches: item.Touches}})
	}
	return defs
}

// withWorkspaceArgument adds the workspace_id property to the tool's schema. The schema is a JSON map, so
// its keys are sorted; a Go map encodes the same way.
func withWorkspaceArgument(tool, schema json.RawMessage) json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(schema))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil {
		panic("mcp: tools.json schema: " + err.Error())
	}
	properties, _ := object["properties"].(map[string]any)
	if properties == nil {
		properties = map[string]any{}
		object["properties"] = properties
	}
	properties[workspaceArgument] = map[string]any{"type": "string",
		"description": "The workspace to use, from get_me. This connection covers several."}
	encoded, err := jsonx.Marshal(object)
	if err != nil {
		panic(err)
	}
	// The tool object's own keys keep the order of the 0.5.1 server: replace the inputSchema value in place.
	at := bytes.Index(tool, []byte(`"inputSchema":`)) + len(`"inputSchema":`)
	out := append([]byte{}, tool[:at]...)
	out = append(out, encoded...)
	return append(out, tool[at+len(schema):]...)
}

func definition(name string) *toolDef {
	for i := range definitions {
		if definitions[i].name == name {
			return &definitions[i]
		}
	}
	return nil
}

// listed says whether a connection of p may call def: search needs one of tokenapi.SearchScopes.
func listed(def *toolDef, p *apitokens.Principal) bool {
	if def.scope != nil {
		return p.Allows(*def.scope)
	}
	if def.name == "search" {
		return slices.ContainsFunc(tokenapi.SearchScopes, p.Allows)
	}
	return true
}

// requiredScope is the scope a tool needs: nil for get_me and search (which needs one of tokenapi.SearchScopes
// and searches what they cover); an unknown name needs tasks:read.
func requiredScope(name string) *apitokens.Scope {
	if def := definition(name); def != nil {
		return def.scope
	}
	scope := apitokens.TasksRead
	return &scope
}

// Tools serves tools/list and tools/call.
type Tools struct {
	calls   *calls
	toolbox *Toolbox
}

func NewTools(c *calls) *Tools {
	t := &Tools{calls: c}
	t.toolbox = &Toolbox{tools: t, extra: map[string]extraTool{}}
	return t
}

// ListTools is list_tools: the tools that some workspace of the connection may call, with the workspace_id
// argument when it covers several.
func (t *Tools) ListTools(principals []*apitokens.Principal) []json.RawMessage {
	out := []json.RawMessage{}
	for i := range definitions {
		def := &definitions[i]
		allowed := false
		for _, p := range principals {
			if listed(def, p) {
				allowed = true
				break
			}
		}
		if !allowed {
			continue
		}
		if len(principals) > 1 {
			out = append(out, def.wide)
		} else {
			out = append(out, def.raw)
		}
	}
	return out
}

func (t *Tools) Schema(name string) json.RawMessage {
	if def := definition(name); def != nil {
		return def.schema
	}
	return nil
}

// selectWorkspace is select_workspace. With one workspace, that one; the argument is not part of the tools then,
// so a call that sends it fails like any unknown argument. With several, it takes workspace_id out of the
// arguments: get_me falls back to the first, every other tool asks for it.
func selectWorkspace(principals []*apitokens.Principal, name string, arguments map[string]json.RawMessage) (*apitokens.Principal, *RPCError) {
	if len(principals) == 1 {
		return principals[0], nil
	}
	chosen, ok := arguments[workspaceArgument]
	if !ok {
		if name == "get_me" {
			return principals[0], nil
		}
		return nil, invalidParams("This connection covers several workspaces: pass workspace_id (get_me lists them)")
	}
	delete(arguments, workspaceArgument)
	var raw string
	if err := json.Unmarshal(chosen, &raw); err != nil {
		return nil, invalidParams("Invalid workspace_id")
	}
	workspaceID, rpcErr := parseID(raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	for _, p := range principals {
		if p.WorkspaceID == workspaceID {
			return p, nil
		}
	}
	return nil, invalidParams("Unknown workspace_id; get_me lists the workspaces of this connection")
}

// arguments decodes a tool's arguments and refuses unknown fields; any failure is the same protocol
// error. Field rules follow httpx.DecodeJSON (PORTING.md "Request decoding").
func arguments(raw map[string]json.RawMessage, dst any) *RPCError {
	if raw == nil {
		raw = map[string]json.RawMessage{}
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return invalidParams("Invalid tool arguments")
	}
	if err := httpx.DecodeStrict(body, dst); err != nil {
		return invalidParams("Invalid tool arguments")
	}
	return nil
}

func parseID(raw string) (id.ID, *RPCError) {
	parsed, err := id.Parse(raw)
	if err != nil {
		return id.ID{}, invalidParams("Invalid identifier")
	}
	return parsed, nil
}

func parseIDs(raw []string) ([]id.ID, *RPCError) {
	ids := make([]id.ID, 0, len(raw))
	for _, value := range raw {
		parsed, err := parseID(value)
		if err != nil {
			return nil, err
		}
		ids = append(ids, parsed)
	}
	return ids, nil
}

// structured is the structured tool result: the value with keys sorted, as text and as
// structuredContent.
func structured(value any) (json.RawMessage, error) {
	sorted, err := sortedJSON(value)
	if err != nil {
		return nil, err
	}
	text, err := jsonx.Marshal(string(sorted))
	if err != nil {
		return nil, err
	}
	return json.RawMessage(fmt.Sprintf(`{"content":[{"type":"text","text":%s}],"structuredContent":%s,"isError":false}`,
		text, sorted)), nil
}

// toolRefusal is CallToolResult::error with one text block.
func toolRefusal(message string) json.RawMessage {
	text, _ := jsonx.Marshal(message)
	return json.RawMessage(fmt.Sprintf(`{"content":[{"type":"text","text":%s}],"isError":true}`, text))
}

// sortedJSON encodes value with object keys sorted, numbers kept as written.
func sortedJSON(value any) ([]byte, error) {
	encoded, err := jsonx.Marshal(value)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var generic any
	if err := decoder.Decode(&generic); err != nil {
		return nil, err
	}
	return jsonx.Marshal(generic)
}

// CallTool is call_tool.
func (t *Tools) CallTool(ctx context.Context, principals []*apitokens.Principal, name string,
	args map[string]json.RawMessage) (json.RawMessage, *RPCError) {
	return t.calls.execute(ctx, principals, name, args)
}
