package workspaces_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func createAgent(t *testing.T, e *env, by client, name string) response {
	t.Helper()
	return by.do("POST", e.base+"/agents", map[string]any{"display_name": name, "title": " Triage bot ",
		"bio": ""})
}

func TestAgentIsAMemberThatCannotManageOrSignIn(t *testing.T) {
	testdb.EachBackendNamed(t, "go_agents_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		member := e.person("member@example.com")
		e.addMember(member.userID, "member")

		if denied := createAgent(t, e, member, "Bot"); denied.status != http.StatusForbidden {
			t.Fatalf("member creates agent: %d %s", denied.status, denied.raw)
		}
		if invalid := createAgent(t, e, e.owner, "  "); invalid.status != http.StatusUnprocessableEntity {
			t.Fatalf("empty name: %d %s", invalid.status, invalid.raw)
		}
		general := id.New()
		e.exec("INSERT INTO chat_conversations (id, workspace_id, kind, name, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'public', 'agents-test', $3, 1, 1)", general, e.workspace, e.owner.userID)
		created := createAgent(t, e, e.owner, " Triage ")
		if created.status != http.StatusCreated {
			t.Fatalf("create agent: %d %s", created.status, created.raw)
		}
		agent := created.obj(t)
		if agent["display_name"] != "Triage" || agent["title"] != "Triage bot" || agent["bio"] != nil {
			t.Fatalf("agent = %v", agent)
		}
		agentID, err := id.Parse(agent["user_id"].(string))
		if err != nil {
			t.Fatal(err)
		}

		// It joins the public channels, so a mention there reaches it.
		if n := e.count("SELECT COUNT(*) FROM chat_members WHERE conversation_id = $1 AND user_id = $2",
			general, agentID); n != 1 {
			t.Fatalf("agent in #general = %d", n)
		}

		// The member list shows it as an agent without an address, and nobody may promote it or hand it the
		// workspace.
		row := e.memberOf(agentID)
		if row["agent"] != true || row["email"] != "" || row["role"] != "member" || row["can_change_role"] != false ||
			row["can_transfer_ownership"] != false {
			t.Fatalf("member row = %v", row)
		}
		if row := e.memberOf(member.userID); row["agent"] != false {
			t.Fatalf("person row = %v", row)
		}
		membership := row["id"].(string)
		promote := e.owner.do("PATCH", e.base+"/members/"+membership,
			map[string]any{"role": "admin", "expected_version": row["version"]})
		if promote.status != http.StatusForbidden {
			t.Fatalf("promote agent: %d %s", promote.status, promote.raw)
		}
		transfer := e.owner.do("POST", e.base+"/transfer-ownership", map[string]any{"membership_id": membership,
			"expected_version":   e.count("SELECT version FROM workspaces WHERE id = $1", e.workspace),
			"membership_version": row["version"]})
		if transfer.status != http.StatusForbidden {
			t.Fatalf("transfer to agent: %d %s", transfer.status, transfer.raw)
		}
		role := e.owner.do("POST", e.base+"/roles", map[string]any{"name": "Agents", "permissions": []string{}})
		if role.status != http.StatusCreated {
			t.Fatalf("create role: %d %s", role.status, role.raw)
		}
		custom := e.owner.do("PUT", e.base+"/members/"+membership+"/custom-role",
			map[string]any{"role_id": role.obj(t)["id"], "expected_version": row["version"]})
		if custom.status != http.StatusUnprocessableEntity {
			t.Fatalf("custom role for agent: %d %s", custom.status, custom.raw)
		}
		if owner := e.scalar("SELECT user_id FROM memberships WHERE id = (SELECT owner_membership_id FROM workspaces WHERE id = $1)",
			e.workspace); owner != e.owner.userID.String() {
			t.Fatalf("owner = %v", owner)
		}

		// The profile can be edited by a manager only, and only on an agent.
		if denied := member.do("PATCH", e.base+"/agents/"+agentID.String(),
			map[string]any{"display_name": "X"}); denied.status != http.StatusForbidden {
			t.Fatalf("member edits agent: %d %s", denied.status, denied.raw)
		}
		if person := e.owner.do("PATCH", e.base+"/agents/"+member.userID.String(),
			map[string]any{"display_name": "X"}); person.status != http.StatusNotFound {
			t.Fatalf("edit a person as agent: %d %s", person.status, person.raw)
		}
		updated := e.owner.do("PATCH", e.base+"/agents/"+agentID.String(),
			map[string]any{"display_name": "Triage 2", "bio": "Sorts new issues."})
		if updated.status != http.StatusOK || updated.obj(t)["bio"] != "Sorts new issues." ||
			updated.obj(t)["title"] != nil {
			t.Fatalf("update agent: %d %s", updated.status, updated.raw)
		}

		// A session of an agent never authenticates.
		token := testdb.Session(t, database, agentID)
		auth := session.NewAuthenticator(database, session.SecureCookies())
		if _, err := auth.Authenticate(context.Background(), token, timestamp.Now()); !errors.Is(err, session.ErrInvalidCredential) {
			t.Fatalf("agent session: %v", err)
		}
	})
}

func TestAgentTokenActsAsTheAgent(t *testing.T) {
	testdb.EachBackendNamed(t, "go_agents_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		member := e.person("member@example.com")
		e.addMember(member.userID, "member")
		created := createAgent(t, e, e.owner, "Triage")
		if created.status != http.StatusCreated {
			t.Fatalf("create agent: %d %s", created.status, created.raw)
		}
		agentID, _ := id.Parse(created.obj(t)["user_id"].(string))
		workspaceID, _ := id.Parse(e.workspace)
		tokens := apitokens.NewStore(database)
		ctx, now := context.Background(), timestamp.Now()
		issue := func(actor, agent id.ID, scopes ...apitokens.Scope) (apitokens.Issued, error) {
			return tokens.CreateForAgent(ctx, workspaceID, actor, agent, "agent", apitokens.Projects{All: true},
				scopes, nil, "", now)
		}

		if _, err := issue(member.userID, agentID, apitokens.DocsRead); !errors.Is(err, apitokens.ErrForbidden) {
			t.Fatalf("member issues agent token: %v", err)
		}
		if _, err := issue(e.owner.userID, member.userID, apitokens.DocsRead); !errors.Is(err, apitokens.ErrNotFound) {
			t.Fatalf("token for a person: %v", err)
		}
		if _, err := issue(e.owner.userID, agentID, apitokens.WorkspaceExportPersonal); !errors.Is(err, apitokens.ErrNotFound) {
			t.Fatalf("export token for an agent: %v", err)
		}
		// Docs and tasks together: what a service account cannot hold.
		issued, err := issue(e.owner.userID, agentID, apitokens.DocsRead, apitokens.DocsWrite, apitokens.TasksWrite)
		if err != nil {
			t.Fatal(err)
		}
		if issued.AgentID == nil || *issued.AgentID != agentID || issued.AgentName == nil || *issued.AgentName != "Triage" {
			t.Fatalf("issued = %+v", issued.Record)
		}
		principal, err := tokens.Authenticate(ctx, issued.Token, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		if principal.ActorID != agentID || principal.ServiceAccount != nil {
			t.Fatalf("principal = %+v", principal)
		}
		listed, err := tokens.List(ctx, workspaceID, e.owner.userID)
		if err != nil || len(listed) != 1 || listed[0].AgentID == nil || *listed[0].AgentName != "Triage" {
			t.Fatalf("list = %+v, %v", listed, err)
		}

		// Removing the agent from the workspace ends its tokens.
		row := e.memberOf(agentID)
		removed := e.owner.do("DELETE", e.base+"/members/"+row["id"].(string)+"?expected_version=0", nil)
		if removed.status != http.StatusNoContent {
			t.Fatalf("remove agent: %d %s", removed.status, removed.raw)
		}
		if _, err := tokens.Authenticate(ctx, issued.Token, nil, now); !errors.Is(err, apitokens.ErrNotFound) {
			t.Fatalf("token after removal: %v", err)
		}
	})
}

func TestAgentAndServiceAccountNamesDoNotClash(t *testing.T) {
	testdb.EachBackendNamed(t, "go_agents_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		workspaceID, _ := id.Parse(e.workspace)
		tokens := apitokens.NewStore(database)
		ctx, now := context.Background(), timestamp.Now()
		serviceAccount := func(name string) error {
			_, err := tokens.Create(ctx, workspaceID, e.owner.userID, name, apitokens.Projects{All: true},
				[]apitokens.Scope{apitokens.TasksRead}, true, nil, "", now)
			return err
		}
		if err := serviceAccount("Deploy bot"); err != nil {
			t.Fatal(err)
		}

		// An agent may not take a service account's name, in any case, nor the GitHub integration's.
		for _, name := range []string{"deploy BOT", "GitHub"} {
			if clash := createAgent(t, e, e.owner, name); clash.status != http.StatusConflict ||
				clash.obj(t)["code"] != "agent_name_taken" {
				t.Fatalf("agent %q: %d %s", name, clash.status, clash.raw)
			}
		}
		created := createAgent(t, e, e.owner, "Triage")
		if created.status != http.StatusCreated {
			t.Fatalf("create agent: %d %s", created.status, created.raw)
		}
		agentID := created.obj(t)["user_id"].(string)
		if rename := e.owner.do("PATCH", e.base+"/agents/"+agentID, map[string]any{"display_name": "Deploy Bot"}); rename.status != http.StatusConflict {
			t.Fatalf("rename to a service account's name: %d %s", rename.status, rename.raw)
		}

		// A new service account may not take an agent's name; an existing one keeps working.
		if err := serviceAccount("triage"); !errors.Is(err, apitokens.ErrNameTaken) {
			t.Fatalf("service account named like an agent: %v", err)
		}
		if err := serviceAccount("Deploy bot"); err != nil {
			t.Fatalf("second token of an existing service account: %v", err)
		}
	})
}
