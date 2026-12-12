package mcp_test

// Behavior of /mcp on SQLite and Postgres (the API tests of the 0.5.1 server): credentials,
// scopes, the project grant, versions, docs scopes and the token rules.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/oauth"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/search"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

const origin = "http://orbit.test"

type fixture struct {
	t           *testing.T
	database    *db.Database
	router      *httpx.Router
	tokens      *apitokens.Store
	ownerID     id.ID
	workspaceID id.ID
}

func eachBackend(t *testing.T, test func(t *testing.T, f *fixture)) {
	testdb.EachBackendNamed(t, "go_d8b_mcp_", func(t *testing.T, database *db.Database) {
		router := httpx.NewRouter()
		tokens := apitokens.NewStore(database)
		server := mcp.NewServer(tokens, oauth.New(database, origin),
			mcp.NewTools(mcp.NewCalls(tokenapi.New(database, origin).
				WithSearch(search.NewService(database, chat.NewStore(database), nil)))), origin, "test")
		mcp.Register(router, server)
		ownerID := testdb.User(t, database, "owner@example.com")
		workspaceID := testdb.Workspace(t, database, ownerID, "Orbit")
		tx, err := database.Pool().BeginTx(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := teamspaces.InsertDefault(context.Background(), tx, workspaceID, ownerID, timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		test(t, &fixture{t: t, database: database, router: router, tokens: tokens, ownerID: ownerID,
			workspaceID: workspaceID})
	})
}

// token issues an API token of the owner.
func (f *fixture) token(projects apitokens.Projects, serviceAccount bool, scopes ...apitokens.Scope) (apitokens.Issued, error) {
	return f.tokens.Create(context.Background(), f.workspaceID, f.ownerID, "test", projects, scopes, serviceAccount,
		nil, "test", timestamp.Now())
}

func (f *fixture) mustToken(projects apitokens.Projects, scopes ...apitokens.Scope) apitokens.Issued {
	f.t.Helper()
	issued, err := f.token(projects, false, scopes...)
	if err != nil {
		f.t.Fatal(err)
	}
	return issued
}

// post sends one JSON-RPC request and returns the status and the decoded body.
func (f *fixture) post(token string, body string) (int, map[string]any) {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodPost, origin+"/mcp", strings.NewReader(body))
	request.Header.Set("content-type", "application/json")
	request.Header.Set("accept", "application/json, text/event-stream")
	if token != "" {
		request.Header.Set("authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	raw, _ := io.ReadAll(recorder.Body)
	var out map[string]any
	_ = json.Unmarshal(bytes.TrimSpace(raw), &out)
	return recorder.Code, out
}

// call runs a tool: the structured result, the refusal text, or the protocol error message.
type outcome struct {
	result  map[string]any
	refusal string
	error   string
}

func (f *fixture) call(token, tool string, args any) outcome {
	f.t.Helper()
	encoded, _ := json.Marshal(args)
	status, body := f.post(token, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`,
		tool, encoded))
	if status != http.StatusOK {
		f.t.Fatalf("%s: status %d, body %v", tool, status, body)
	}
	if rpcErr, ok := body["error"].(map[string]any); ok {
		return outcome{error: rpcErr["message"].(string)}
	}
	result := body["result"].(map[string]any)
	if result["isError"] == true {
		content := result["content"].([]any)[0].(map[string]any)
		return outcome{refusal: content["text"].(string)}
	}
	structured, _ := result["structuredContent"].(map[string]any)
	return outcome{result: structured}
}

func (f *fixture) ok(token, tool string, args any) map[string]any {
	f.t.Helper()
	got := f.call(token, tool, args)
	if got.result == nil {
		f.t.Fatalf("%s: refusal %q, error %q", tool, got.refusal, got.error)
	}
	return got.result
}

// project creates a project with an all-projects writer and returns its id and first status.
func (f *fixture) project(writer, key string) (projectID, statusID string) {
	f.t.Helper()
	created := f.ok(writer, "create_project", map[string]any{"name": "Project " + key, "key": key})
	projectID = created["id"].(string)
	statuses := f.ok(writer, "list_task_statuses", map[string]any{"project_id": projectID})
	return projectID, statuses["items"].([]any)[0].(map[string]any)["id"].(string)
}

func TestCredentialsAreCheckedOnEveryRequest(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		list := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}`
		if status, _ := f.post("", list); status != http.StatusUnauthorized {
			t.Errorf("no token: status %d", status)
		}
		if status, _ := f.post("orb_not_a_token", list); status != http.StatusUnauthorized {
			t.Errorf("unknown token: status %d", status)
		}
		issued := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead)
		if status, _ := f.post(issued.Token, list); status != http.StatusOK {
			t.Errorf("valid token: status %d", status)
		}
		if err := f.tokens.Revoke(context.Background(), f.workspaceID, issued.ID, f.ownerID, "test",
			timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if status, _ := f.post(issued.Token, list); status != http.StatusUnauthorized {
			t.Errorf("revoked token: status %d", status)
		}
		expired := timestamp.Now() - 1
		old, err := f.tokens.Create(context.Background(), f.workspaceID, f.ownerID, "old", apitokens.Projects{All: true},
			[]apitokens.Scope{apitokens.TasksRead}, false, &expired, "test", timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if status, _ := f.post(old.Token, list); status != http.StatusUnauthorized {
			t.Errorf("expired token: status %d", status)
		}
	})
}

func TestWritesNeedScopesAndStayInTheGrant(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		mine, mineStatus := f.project(writer, "MINE")
		other, otherStatus := f.project(writer, "OTHER")
		mineID, _ := id.Parse(mine)
		limited := f.mustToken(apitokens.Projects{Only: []id.ID{mineID}}, apitokens.TasksRead, apitokens.TasksWrite).Token
		reader := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead).Token

		if got := f.call(reader, "create_task", map[string]any{"project_id": mine, "status_id": mineStatus, "title": "x"}); got.error != "Connection lacks the required permission" {
			t.Errorf("read token writes: %+v", got)
		}
		if got := f.call(limited, "create_project", map[string]any{"name": "New", "key": "NEW"}); !strings.HasPrefix(got.refusal, "Creating a project needs a connection approved for all projects") {
			t.Errorf("limited token creates a project: %+v", got)
		}
		hidden := f.ok(writer, "create_task", map[string]any{"project_id": other, "status_id": otherStatus, "title": "Hidden"})
		if got := f.call(limited, "get_task", map[string]any{"task_id": hidden["id"]}); got.refusal != "Task resource is not available" {
			t.Errorf("limited token reads another project's task: %+v", got)
		}
		if got := f.call(limited, "create_task", map[string]any{"project_id": other, "status_id": otherStatus, "title": "x"}); got.refusal != "Resource is not available" {
			t.Errorf("limited token writes in another project: %+v", got)
		}
		projects := f.ok(limited, "list_projects", map[string]any{})["items"].([]any)
		if len(projects) != 1 || projects[0].(map[string]any)["id"] != mine {
			t.Errorf("limited token lists %v", projects)
		}

		task := f.ok(limited, "create_task", map[string]any{"project_id": mine, "status_id": mineStatus, "title": "Mine"})
		if got := f.call(limited, "update_task", map[string]any{"task_id": task["id"], "expected_version": 1, "title": "Stale"}); got.refusal != "The version changed; read it again before retrying" {
			t.Errorf("stale update: %+v", got)
		}
		updated := f.ok(limited, "update_task", map[string]any{"task_id": task["id"], "expected_version": task["version"], "title": "Renamed"})
		if updated["title"] != "Renamed" {
			t.Errorf("update: %v", updated)
		}
		if got := f.call(limited, "update_task", map[string]any{"task_id": task["id"], "expected_version": task["version"], "bogus": 1}); got.error != "Invalid tool arguments" {
			t.Errorf("unknown argument: %+v", got)
		}
		if got := f.call(limited, "no_such_tool", map[string]any{}); got.error != "Unknown tool" {
			t.Errorf("unknown tool: %+v", got)
		}
		read := f.ok(reader, "get_task", map[string]any{"task_id": task["id"]})
		if read["title"] != "Renamed" {
			t.Errorf("unknown argument changed the task: %v", read)
		}
	})
}

func TestDocsNeedExplicitScopes(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		tasksOnly := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead).Token
		docsRead := f.mustToken(apitokens.Projects{}, apitokens.DocsRead).Token
		docsWrite := f.mustToken(apitokens.Projects{}, apitokens.DocsRead, apitokens.DocsWrite).Token
		if got := f.call(tasksOnly, "list_docs", map[string]any{}); got.error != "Connection lacks the required permission" {
			t.Errorf("tasks token lists docs: %+v", got)
		}
		if got := f.call(docsRead, "create_doc", map[string]any{"title": "x"}); got.error != "Connection lacks the required permission" {
			t.Errorf("docs:read token writes: %+v", got)
		}
		created := f.ok(docsWrite, "create_doc", map[string]any{"title": "Plan", "markdown": "Some **bold** text"})
		read := f.ok(docsRead, "get_doc", map[string]any{"page_id": created["id"]})
		if read["title"] != "Plan" || !strings.Contains(read["markdown"].(string), "**bold**") {
			t.Errorf("get_doc: %v", read)
		}
		if _, err := f.token(apitokens.Projects{}, true, apitokens.DocsRead); err == nil {
			t.Error("a service account got a docs scope")
		}
	})
}

func TestTokenProjects(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		if _, err := f.token(apitokens.Projects{}, false, apitokens.TasksRead); err == nil {
			t.Error("a task scope without projects was accepted")
		}
		docsOnly := f.mustToken(apitokens.Projects{}, apitokens.DocsRead)
		if len(docsOnly.ProjectIDs) != 0 {
			t.Errorf("a docs token stores projects: %v", docsOnly.ProjectIDs)
		}
		all := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		// The owner's list has no creator filter: a NULL parameter that Postgres must be able to type.
		if listed, err := f.tokens.List(context.Background(), f.workspaceID, f.ownerID); err != nil || len(listed) != 2 {
			t.Errorf("list: %d tokens, %v", len(listed), err)
		}
		before := len(f.ok(all, "list_projects", map[string]any{})["items"].([]any))
		f.project(all, "LATER")
		after := f.ok(all, "list_projects", map[string]any{})["items"].([]any)
		if len(after) != before+1 {
			t.Errorf("all-projects token sees %d projects after a create, %d before", len(after), before)
		}
	})
}

// toolNames lists the tools a token sees.
func (f *fixture) toolNames(token string) []string {
	f.t.Helper()
	status, body := f.post(token, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	result, ok := body["result"].(map[string]any)
	if status != http.StatusOK || !ok {
		f.t.Fatalf("tools/list: status %d, body %v", status, body)
	}
	names := []string{}
	for _, tool := range result["tools"].([]any) {
		names = append(names, tool.(map[string]any)["name"].(string))
	}
	return names
}

func TestSearchIsListedForAReadScopeAndFindsOnlyApprovedProjects(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		approved, approvedStatus := f.project(writer, "MINE")
		other, otherStatus := f.project(writer, "OTHER")
		task := f.ok(writer, "create_task", map[string]any{"project_id": approved, "status_id": approvedStatus,
			"title": "Approved task"})["id"].(string)
		otherTask := f.ok(writer, "create_task", map[string]any{"project_id": other, "status_id": otherStatus,
			"title": "Secret task"})["id"].(string)
		approvedID, _ := id.Parse(approved)
		issued := f.mustToken(apitokens.Projects{Only: []id.ID{approvedID}}, apitokens.TasksRead)
		token := issued.Token

		if !slices.Contains(f.toolNames(token), "search") {
			t.Fatal("search is not listed for a tasks:read token")
		}
		found, _ := json.Marshal(f.ok(token, "search", map[string]any{"query": "task"}))
		if !strings.Contains(string(found), task) || strings.Contains(string(found), otherTask) {
			t.Errorf("search finds %s", found)
		}
		found, _ = json.Marshal(f.ok(token, "search", map[string]any{"query": "task", "section": "tasks"}))
		if !strings.Contains(string(found), "Approved task") {
			t.Errorf("tasks section finds %s", found)
		}

		if bad := f.call(token, "search", map[string]any{"query": strings.Repeat("a", 201)}); bad.result != nil {
			t.Errorf("a 201-character query: %v", bad.result)
		}

		// mail:read lists search; without a mail store (no app key) it finds nothing instead of refusing
		mailOnly := f.mustToken(apitokens.Projects{All: true}, apitokens.MailRead).Token
		if !slices.Contains(f.toolNames(mailOnly), "search") {
			t.Fatal("search is not listed for a mail:read token")
		}
		empty, _ := json.Marshal(f.ok(mailOnly, "search", map[string]any{"query": "task"}))
		if !strings.Contains(string(empty), `"sections":[]`) {
			t.Errorf("mail:read without mail finds %s", empty)
		}

		// a token without a read scope has no search
		if _, err := f.database.Pool().ExecContext(context.Background(),
			"UPDATE api_tokens SET scopes = 'workspace:export:personal' WHERE id = $1", issued.ID.String()); err != nil {
			t.Fatal(err)
		}
		if names := f.toolNames(token); slices.Contains(names, "search") {
			t.Errorf("search is listed without a read scope: %v", names)
		}
		if refused := f.call(token, "search", map[string]any{"query": "task"}); refused.result != nil {
			t.Errorf("search without a read scope: %v", refused.result)
		}
	})
}

// query_database on a database above the memory engine's limit (lowered here) refuses a query that only the
// memory engine runs, and answers "indexing" while keys are missing (spec 9.21).
func TestQueryDatabaseRefusesMemoryOnlyQueriesOfALargeDatabase(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		write := f.mustToken(apitokens.Projects{}, apitokens.DocsRead, apitokens.DocsWrite).Token
		created := f.ok(write, "create_database", map[string]any{"title": "Tracker",
			"properties": []any{map[string]any{"name": "Points", "type": "number"}}})
		databaseID := created["id"].(string)
		f.ok(write, "create_database_property", map[string]any{"database_id": databaseID, "name": "Today",
			"type": "formula", "config": map[string]any{"expression": "format(today())"}})
		for i := range 3 {
			f.ok(write, "create_database_row", map[string]any{"database_id": databaseID,
				"title": fmt.Sprintf("R%d", i), "values": map[string]any{"Points": i}})
		}
		databases.LowerMemoryEngineRows(id.MustParse(databaseID), 2)
		sorted := f.ok(write, "query_database", map[string]any{"database_id": databaseID,
			"sorts": []any{map[string]any{"property_id": "Points", "direction": "desc"}}, "limit": 1})
		if sorted["total"] != 3.0 {
			t.Errorf("SQL query: %v", sorted)
		}
		refused := f.call(write, "query_database", map[string]any{"database_id": databaseID,
			"sorts": []any{map[string]any{"property_id": "Today"}}})
		if !strings.HasPrefix(refused.refusal, `Sort by "Today" (`) ||
			!strings.HasSuffix(refused.refusal, " is not supported in a database this large. Send the query without that term.") {
			t.Errorf("memory-only query: %+v", refused)
		}
		if _, err := f.database.Pool().ExecContext(context.Background(),
			"UPDATE pages SET title_key = NULL WHERE parent_id = $1", databaseID); err != nil {
			t.Fatal(err)
		}
		indexing := f.call(write, "query_database", map[string]any{"database_id": databaseID})
		if indexing.refusal != databases.IndexingDetail {
			t.Errorf("keys missing: %+v", indexing)
		}
	})
}

func TestTaskDueDates(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		projectID, statusID := f.project(writer, "DUE")
		task := f.ok(writer, "create_task", map[string]any{"project_id": projectID, "status_id": statusID,
			"title": "Ship", "due_start_at": "2026-12-01", "due_at": "2026-12-05T17:00:00Z"})
		if task["due_start_at"] != "2026-12-01T12:00:00.000Z" || task["due_at"] != "2026-12-05T17:00:00.000Z" {
			t.Fatalf("create: %v %v", task["due_start_at"], task["due_at"])
		}
		for name, args := range map[string]map[string]any{
			"start without due": {"due_start_at": "2026-12-01"},
			"start after due":   {"due_start_at": "2026-12-06", "due_at": "2026-12-05"},
		} {
			args["project_id"], args["status_id"], args["title"] = projectID, statusID, "x"
			if got := f.call(writer, "create_task", args); got.result != nil {
				t.Errorf("create %s: %v", name, got.result)
			}
		}
		if got := f.call(writer, "create_task", map[string]any{"project_id": projectID, "status_id": statusID,
			"title": "x", "due_at": "next week"}); got.error != "due_at must be YYYY-MM-DD or an RFC 3339 time" {
			t.Errorf("bad date: %+v", got)
		}

		// A missing field keeps its value.
		renamed := f.ok(writer, "update_task", map[string]any{"task_id": task["id"], "expected_version": task["version"],
			"title": "Ship it"})
		if renamed["due_start_at"] != task["due_start_at"] || renamed["due_at"] != task["due_at"] {
			t.Errorf("rename changed the dates: %v %v", renamed["due_start_at"], renamed["due_at"])
		}
		if got := f.call(writer, "update_task", map[string]any{"task_id": task["id"],
			"expected_version": renamed["version"], "due_start_at": "2026-12-09"}); got.result != nil {
			t.Errorf("start moved after due: %v", got.result)
		}
		moved := f.ok(writer, "update_task", map[string]any{"task_id": task["id"], "expected_version": renamed["version"],
			"due_at": "2026-12-12"})
		if moved["due_start_at"] != task["due_start_at"] || moved["due_at"] != "2026-12-12T12:00:00.000Z" {
			t.Errorf("move: %v %v", moved["due_start_at"], moved["due_at"])
		}
		if got := f.call(writer, "update_task", map[string]any{"task_id": task["id"], "expected_version": renamed["version"],
			"due_at": "2026-12-13"}); got.refusal != "The version changed; read it again before retrying" {
			t.Errorf("stale date change: %+v", got)
		}
		// null clears; clearing the deadline also clears its start.
		cleared := f.ok(writer, "update_task", map[string]any{"task_id": task["id"], "expected_version": moved["version"],
			"due_at": nil})
		if cleared["due_start_at"] != nil || cleared["due_at"] != nil {
			t.Errorf("clear: %v %v", cleared["due_start_at"], cleared["due_at"])
		}
	})
}
