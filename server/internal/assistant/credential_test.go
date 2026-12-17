package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

func toolbox(database *db.Database) *mcp.Toolbox {
	return mcp.NewTools(mcp.NewCalls(tokenapi.New(database, "http://orbit.test"))).Toolbox()
}

// call runs a tool and returns its structured result; a refusal fails the test.
func callTool(t *testing.T, box *mcp.Toolbox, p *apitokens.Principal, name string, args any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, isError, err := box.Call(context.Background(), p, name, raw)
	if err != nil || isError {
		t.Fatalf("%s: %s, %v", name, out, err)
	}
	var result struct {
		Structured map[string]any `json:"structuredContent"`
	}
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	return result.Structured
}

// createProject makes a project as user's assistant. The principal is read again after it, as the run loop does
// before each call: the project list of a principal is the one of when it was read.
func createProject(t *testing.T, store *Store, box *mcp.Toolbox, ws, user id.ID, name, key string) (projectID, statusID string) {
	t.Helper()
	p := principalOf(t, store, ws, user)
	project := callTool(t, box, p, "create_project", map[string]any{"name": name, "key": key})
	projectID, _ = project["id"].(string)
	p = principalOf(t, store, ws, user)
	statuses := callTool(t, box, p, "list_task_statuses", map[string]any{"project_id": projectID})
	items, _ := statuses["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("no statuses: %v", statuses)
	}
	statusID, _ = items[0].(map[string]any)["id"].(string)
	return projectID, statusID
}

func principalOf(t *testing.T, store *Store, ws, user id.ID) *apitokens.Principal {
	t.Helper()
	p, err := store.Principal(context.Background(), ws, user)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAssistantPrincipalFollowsRoleAndProjects(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		f := setup(t, database)
		store, box := NewStore(database), toolbox(database)
		owner, err := store.Principal(ctx, f.ws, f.owner)
		if err != nil {
			t.Fatal(err)
		}
		again, err := store.Principal(ctx, f.ws, f.owner)
		if err != nil || again.TokenID != owner.TokenID {
			t.Fatalf("the credential is not kept: %v, %v", again, err)
		}
		if owner.ActorID != f.owner || owner.CreatorID != f.owner || !owner.AllProjects || owner.ServiceAccount != nil ||
			owner.Via != "Orbit assistant" {
			t.Fatalf("owner principal = %+v", owner)
		}
		for _, scope := range []apitokens.Scope{apitokens.TasksWrite, apitokens.DocsWrite, apitokens.ChatRead,
			apitokens.MailWrite} {
			if !owner.Has(scope) {
				t.Errorf("no %s", scope)
			}
		}
		if owner.Has(apitokens.TasksImport) || owner.Has(apitokens.WebhooksManage) {
			t.Errorf("scopes = %v", owner.Scopes)
		}

		open, _ := createProject(t, store, box, f.ws, f.owner, "Open", "OPN")
		hidden, _ := createProject(t, store, box, f.ws, f.owner, "Hidden", "HID")
		if _, err := database.Pool().ExecContext(ctx, "UPDATE projects SET private = 1 WHERE id = $1", hidden); err != nil {
			t.Fatal(err)
		}
		member, err := store.Principal(ctx, f.ws, f.member)
		if err != nil {
			t.Fatal(err)
		}
		if member.TokenID == owner.TokenID {
			t.Fatal("members share a credential")
		}
		seen := make([]string, 0, len(member.ProjectIDs))
		for _, project := range member.ProjectIDs {
			seen = append(seen, project.String())
		}
		if !slices.Contains(seen, open) || slices.Contains(seen, hidden) {
			t.Errorf("member projects = %v (open %s, hidden %s)", seen, open, hidden)
		}
		owner, _ = store.Principal(ctx, f.ws, f.owner)
		if len(owner.ProjectIDs) != 2 {
			t.Errorf("owner projects = %v", owner.ProjectIDs)
		}

		if _, err := store.Principal(ctx, f.ws, f.guest); !errors.Is(err, ErrUnavailable) {
			t.Errorf("guest principal: %v", err)
		}
		if _, err := store.Principal(ctx, f.ws, testdb.User(t, database, "stranger@example.com")); !errors.Is(err, ErrUnavailable) {
			t.Errorf("stranger principal: %v", err)
		}
		if _, err := store.Principal(ctx, id.New(), f.owner); !errors.Is(err, ErrUnavailable) {
			t.Errorf("unknown workspace principal: %v", err)
		}
		if _, err := database.Pool().ExecContext(ctx, "UPDATE assistant_credentials SET disabled_at = 1 WHERE user_id = $1",
			f.member); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Principal(ctx, f.ws, f.member); !errors.Is(err, ErrUnavailable) {
			t.Errorf("disabled credential: %v", err)
		}
	})
}

func TestAssistantWritesNamedViaAssistant(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		store, box := NewStore(database), toolbox(database)
		project, status := createProject(t, store, box, f.ws, f.owner, "Engineering", "ENG")
		p := principalOf(t, store, f.ws, f.owner)
		task := callTool(t, box, p, "create_task", map[string]any{"project_id": project, "status_id": status,
			"title": "Ship the assistant"})
		activity := callTool(t, box, p, "list_task_activity", map[string]any{"task_id": task["id"]})
		items, _ := activity["items"].([]any)
		if len(items) == 0 {
			t.Fatalf("no activity: %v", activity)
		}
		event := items[len(items)-1].(map[string]any)
		metadata, _ := event["metadata"].(map[string]any)
		if event["actor_id"] != f.owner.String() || metadata["actor_via"] != "Orbit assistant" {
			t.Errorf("created event = %v", event)
		}
		me := callTool(t, box, p, "get_me", map[string]any{})
		if token, _ := me["token"].(map[string]any); token["name"] != "Orbit assistant" {
			t.Errorf("get_me token = %v", me["token"])
		}
	})
}
