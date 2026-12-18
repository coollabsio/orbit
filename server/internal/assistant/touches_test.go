package assistant

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// done is a finished call of tool with input and structured output, as a saved message holds it.
func done(callID, tool, input, output string) wire.ToolPart {
	return wire.ToolPart{ToolCallID: callID, ToolName: tool, State: wire.ToolOutputAvailable,
		Input: json.RawMessage(input), Output: json.RawMessage(output)}
}

// defsOf is the tool definitions an all-scope principal sees in box.
func defsOf(box *mcp.Toolbox) func(name string) (mcp.ToolDef, bool) {
	defs := map[string]mcp.ToolDef{}
	for _, def := range box.List(&apitokens.Principal{Scopes: allScopes(), AllProjects: true}) {
		defs[def.Name] = def
	}
	return func(name string) (mcp.ToolDef, bool) { def, ok := defs[name]; return def, ok }
}

func TestTouchesReadFromToolParts(t *testing.T) {
	box := uiToolbox()
	registerMemoryTools(box, nil)
	defs := defsOf(box)
	p1, p2, doc, task := id.New().String(), id.New().String(), id.New().String(), id.New().String()
	message := wire.Message{Role: wire.RoleAssistant, Parts: []wire.Part{
		wire.TextPart{Text: "Here is what I found."},
		done("a", "list_tasks", `{}`, `{"items":[{"id":"t1","project_id":"`+p1+`"},{"id":"t2","project_id":"`+p2+`"}]}`),
		done("b", "get_doc", `{"page_id":"`+doc+`"}`, `{"id":"`+doc+`","title":"Plan"}`),
		done("c", "list_comments", `{"task_id":"`+task+`"}`, `{"items":[]}`),
		done("d", "find_tools", `{"group":"docs"}`, `{"tools":[]}`),
		done("e", "list_members", `{}`, `{"items":[]}`),
	}}
	set, ok := touched(message, defs)
	if !ok {
		t.Fatal("every call is known")
	}
	if len(set.projects) != 2 || len(set.docs) != 1 || set.docs[0].String() != doc || len(set.tasks) != 1 ||
		set.tasks[0].String() != task {
		t.Fatalf("touched: %+v", set)
	}
	cases := map[string]wire.ToolPart{
		"a tool without touches":       done("x", "list_task_relations", `{"task_id":"`+task+`"}`, `{"items":[]}`),
		"mail is always private":       done("x", "list_mail_threads", `{}`, `{"items":[]}`),
		"a required pointer is absent": done("x", "aggregate_tasks", `{"group_by":"status"}`, `{"groups":[]}`),
		"a value that is not an id":    done("x", "get_task", `{"task_id":"ENG-1"}`, `{"project_id":"ENG"}`),
		"an unknown tool":              done("x", "no_such_tool", `{}`, `{}`),
	}
	for name, part := range cases {
		if _, ok := touched(wire.Message{Parts: []wire.Part{part}}, defs); ok {
			t.Errorf("%s counts as private", name)
		}
	}
	// A call that did not run touched nothing.
	waiting := wire.ToolPart{ToolCallID: "w", ToolName: "list_task_relations", State: wire.ToolApprovalRequested,
		Input: json.RawMessage(`{}`)}
	if _, ok := touched(wire.Message{Parts: []wire.Part{waiting}}, defs); !ok {
		t.Error("a call without output touched nothing")
	}
}

func TestTouchesOfToolsAreValid(t *testing.T) {
	box := uiToolbox()
	registerMemoryTools(box, nil)
	for _, def := range box.List(&apitokens.Principal{Scopes: allScopes(), AllProjects: true}) {
		for kind, pointers := range def.Touches {
			if !touchKinds[kind] {
				t.Errorf("%s touches %q", def.Name, kind)
			}
			for _, pointer := range pointers {
				if _, err := parseTouch(pointer); err != nil {
					t.Errorf("%s: %v", def.Name, err)
				}
			}
		}
	}
}

// channelOf makes a channel of kind (public or private) with these members, as creator.
func channelOf(t *testing.T, database *db.Database, ws, creator id.ID, kind string, members ...id.ID) id.ID {
	t.Helper()
	written, err := chat.NewStore(database).CreateChannel(context.Background(), ws, creator, chat.ChannelCreate{
		Name: "plans-" + id.New().String()[30:], Kind: chat.ConversationKind(kind), MemberIDs: members})
	if err != nil {
		t.Fatal(err)
	}
	return written.Value.ID
}

func TestPrivateProjectIsNotVisibleToAll(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := setup(t, database)
		store, box := NewStore(database), toolbox(database)
		open, _ := createProject(t, store, box, f.ws, f.owner, "Open", "OPN")
		closed, _ := createProject(t, store, box, f.ws, f.owner, "Closed", "CLS")
		if _, err := database.Pool().ExecContext(ctx, "UPDATE projects SET private = 1 WHERE id = $1", closed); err != nil {
			t.Fatal(err)
		}
		withMember := channelOf(t, database, f.ws, f.owner, "private", f.member)
		alone := channelOf(t, database, f.ws, f.owner, "private")
		check := func(where id.ID, project string) bool {
			t.Helper()
			ok, err := store.visibleToAll(ctx, f.ws, where, touchSet{projects: []id.ID{id.MustParse(project)}})
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if !check(withMember, open) {
			t.Error("an open project is visible to every member")
		}
		if check(withMember, closed) {
			t.Error("a private project the member is not in is not visible to all")
		}
		if !check(alone, closed) {
			t.Error("the owner alone sees the private project")
		}
	})
}

func TestPrivateDocAndChannelAreNotVisibleToAll(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := setup(t, database)
		store, box := NewStore(database), toolbox(database)
		p := principalOf(t, store, f.ws, f.owner)
		mine := callTool(t, box, p, "create_doc", map[string]any{"title": "Mine", "markdown": "x", "private": true})["id"].(string)
		withMember := channelOf(t, database, f.ws, f.owner, "private", f.member)
		secret := channelOf(t, database, f.ws, f.owner, "private")
		visible := func(set touchSet) bool {
			t.Helper()
			ok, err := store.visibleToAll(ctx, f.ws, withMember, set)
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}
		if visible(touchSet{docs: []id.ID{id.MustParse(mine)}}) {
			t.Error("the owner's private doc is not visible to the member")
		}
		if visible(touchSet{conversations: []id.ID{secret}}) {
			t.Error("a private channel the member is not in is not visible to all")
		}
		if !visible(touchSet{conversations: []id.ID{withMember}}) {
			t.Error("the channel itself is visible to its members")
		}
		if visible(touchSet{docs: []id.ID{id.New()}}) {
			t.Error("a doc that is gone counts as private")
		}
	})
}
