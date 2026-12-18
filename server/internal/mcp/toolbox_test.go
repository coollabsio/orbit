package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func principal(scopes ...apitokens.Scope) *apitokens.Principal {
	return &apitokens.Principal{TokenID: id.New(), WorkspaceID: id.New(), ProjectIDs: []id.ID{}, Scopes: scopes}
}

func listJSON(list []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteString("[\n")
	for i, item := range list {
		if i > 0 {
			buf.WriteString(",\n")
		}
		buf.Write(item)
	}
	buf.WriteString("\n]\n")
	return buf.Bytes()
}

// The assistant's metadata keys sit beside scope and tool, so tools/list stays as it was before them, for one
// workspace and for several.
func TestMCPToolsListUnchanged(t *testing.T) {
	one, other := principal(apitokens.AllScopes[:]...), principal(apitokens.AllScopes[:]...)
	tools := NewTools(nil)
	for name, principals := range map[string][]*apitokens.Principal{"one": {one}, "several": {one, other}} {
		want, err := os.ReadFile("testdata/tools_list_" + name + ".golden.json")
		if err != nil {
			t.Fatal(err)
		}
		if got := listJSON(tools.ListTools(principals)); !bytes.Equal(got, want) {
			t.Errorf("tools/list for %s workspace(s) changed", name)
		}
	}
}

func names(defs []ToolDef) []string {
	out := make([]string, 0, len(defs))
	for _, def := range defs {
		out = append(out, def.Name)
	}
	return out
}

func TestToolboxListsByScope(t *testing.T) {
	box := NewTools(nil).Toolbox()
	docs := box.List(principal(apitokens.DocsRead))
	listed := names(docs)
	for _, want := range []string{"get_me", "search", "get_doc", "search_docs"} {
		if !slices.Contains(listed, want) {
			t.Errorf("docs:read lists no %s", want)
		}
	}
	for _, refused := range []string{"update_doc", "create_task", "list_tasks", "list_mail_threads"} {
		if slices.Contains(listed, refused) {
			t.Errorf("docs:read lists %s", refused)
		}
	}
	all := box.List(principal(apitokens.AllScopes[:]...))
	if len(all) != len(definitions) {
		t.Errorf("all scopes list %d tools, want %d", len(all), len(definitions))
	}
	byName := map[string]ToolDef{}
	for _, def := range all {
		byName[def.Name] = def
	}
	getDoc := byName["get_doc"]
	if !getDoc.Annotations.ReadOnly || getDoc.Annotations.Destructive || getDoc.Description == "" ||
		!json.Valid(getDoc.InputSchema) || getDoc.Group != "docs" || !getDoc.Core || getDoc.Renders != "DocCard" {
		t.Errorf("get_doc = %+v", getDoc)
	}
	if del := byName["delete_task"]; !del.Annotations.Destructive || del.Annotations.ReadOnly || del.Core ||
		del.Renders != "ChangeReceipt" {
		t.Errorf("delete_task = %+v", del)
	}
}

func TestToolboxRegisteredToolsNotOnMCP(t *testing.T) {
	tools := NewTools(NewCalls(tokenapi.New(nil, "http://orbit.test")))
	box := tools.Toolbox()
	if tools.Toolbox() != box {
		t.Fatal("Toolbox is not shared")
	}
	var got json.RawMessage
	box.Register(ToolDef{Name: "ask_user", Description: "Ask the member.", Group: "", Core: true,
		InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, p *apitokens.Principal, args json.RawMessage) (any, error) {
			got = args
			if string(args) == `{"fail":true}` {
				return nil, errors.New("Refused here")
			}
			return map[string]any{"answer": "yes"}, nil
		})
	p := principal(apitokens.TasksRead)
	if !slices.Contains(names(box.List(p)), "ask_user") {
		t.Error("the assistant does not list ask_user")
	}
	for _, item := range tools.ListTools([]*apitokens.Principal{p}) {
		if bytes.Contains(item, []byte(`"name":"ask_user"`)) {
			t.Error("tools/list shows ask_user")
		}
	}
	if _, rpcErr := tools.CallTool(context.Background(), []*apitokens.Principal{p}, "ask_user",
		map[string]json.RawMessage{}); rpcErr == nil {
		t.Error("/mcp runs ask_user")
	}

	out, isError, err := box.Call(context.Background(), p, "ask_user", json.RawMessage(`{"q":1}`))
	if err != nil || isError || string(got) != `{"q":1}` {
		t.Fatalf("Call = %s, %v, %v (args %s)", out, isError, err, got)
	}
	var result struct {
		Structured map[string]any `json:"structuredContent"`
	}
	if err := json.Unmarshal(out, &result); err != nil || result.Structured["answer"] != "yes" {
		t.Errorf("result = %s", out)
	}
	out, isError, err = box.Call(context.Background(), p, "ask_user", json.RawMessage(`{"fail":true}`))
	if err != nil || !isError || !bytes.Contains(out, []byte("Refused here")) {
		t.Errorf("failing call = %s, %v, %v", out, isError, err)
	}
	if _, _, err := box.Call(context.Background(), p, "no_such_tool", json.RawMessage(`{}`)); err == nil {
		t.Error("an unknown tool is no protocol error")
	}
}

var groups = []string{"tasks", "planning", "docs", "databases", "mail", "chat", "views", "notifications", "files",
	"trash", "admin"}

var renderers = []string{"TaskList", "TaskCard", "DocCard", "DocList", "MailThread", "MailThreadList", "CommentCard",
	"MemberList", "DatabaseRows", "ChangeReceipt"}

func TestEveryToolHasAGroup(t *testing.T) {
	for _, def := range NewTools(nil).Toolbox().List(principal(apitokens.AllScopes[:]...)) {
		if !slices.Contains(groups, def.Group) {
			t.Errorf("%s has group %q", def.Name, def.Group)
		}
		if def.Renders != "" && !slices.Contains(renderers, def.Renders) {
			t.Errorf("%s renders %q", def.Name, def.Renders)
		}
		if !def.Annotations.ReadOnly && def.Renders != "ChangeReceipt" {
			t.Errorf("write %s renders %q, want ChangeReceipt", def.Name, def.Renders)
		}
	}
}

// The MCP tools of the core set (spec §3.2); the assistant-only ones register as core themselves.
var mcpCore = []string{"get_me", "search", "list_projects", "list_tasks", "aggregate_tasks", "get_task", "create_task", "update_task",
	"create_comment", "list_members", "list_task_statuses", "get_doc", "search_docs", "create_doc", "update_doc"}

func TestCoreToolsExist(t *testing.T) {
	var core []string
	for _, def := range NewTools(nil).Toolbox().List(principal(apitokens.AllScopes[:]...)) {
		if def.Core {
			core = append(core, def.Name)
		}
	}
	slices.Sort(core)
	want := slices.Clone(mcpCore)
	slices.Sort(want)
	if !slices.Equal(core, want) {
		t.Errorf("core tools = %v, want %v", core, want)
	}
}
