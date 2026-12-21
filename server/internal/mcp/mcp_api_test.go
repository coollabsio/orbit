package mcp_test

// Behavior of /mcp on SQLite and Postgres (the API tests of the 0.5.1 server): credentials,
// scopes, the project grant, versions, docs scopes and the token rules.

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/coollabsio/orbit/server/internal/platform/files"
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
		uploads := files.NewUploadService(database, files.NewLocalBlobStore(t.TempDir()),
			files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
		server := mcp.NewServer(tokens, oauth.New(database, origin),
			mcp.NewTools(mcp.NewCalls(tokenapi.New(database, origin).
				WithSearch(search.NewService(database, chat.NewStore(database), nil)).
				WithUploads(uploads))), origin, "test")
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

// read_task_attachment returns an image of an approved task as MCP image content, and nothing for another
// project's task, another task's file, a revoked token, a deleted file, a non-image or a file above the limit.
func TestReadTaskAttachmentReturnsImages(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		mine, mineStatus := f.project(writer, "IMG")
		other, otherStatus := f.project(writer, "HID")
		task := f.ok(writer, "create_task", map[string]any{"project_id": mine, "status_id": mineStatus, "title": "Shot"})
		sibling := f.ok(writer, "create_task", map[string]any{"project_id": mine, "status_id": mineStatus, "title": "Other"})
		hidden := f.ok(writer, "create_task", map[string]any{"project_id": other, "status_id": otherStatus, "title": "Hidden"})
		upload := func(taskID any, name string, data []byte) string {
			file := f.ok(writer, "upload_task_attachment", map[string]any{"task_id": taskID, "filename": name,
				"content_base64": base64.StdEncoding.EncodeToString(data)})
			return file["id"].(string)
		}
		png := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"),
			bytes.Repeat([]byte{0}, 2000)...)
		image := upload(task["id"], "shot.png", png)
		text := upload(task["id"], "notes.txt", []byte("plain notes, not an image"))
		hiddenImage := upload(hidden["id"], "hidden.png", png)

		mineID := id.MustParse(mine)
		reader := f.mustToken(apitokens.Projects{Only: []id.ID{mineID}}, apitokens.TasksRead)
		read := func(taskID any, attachmentID string) map[string]any {
			encoded, _ := json.Marshal(map[string]any{"task_id": taskID, "attachment_id": attachmentID})
			_, body := f.post(reader.Token, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_task_attachment","arguments":%s}}`, encoded))
			return body
		}
		content := read(task["id"], image)["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
		if content["type"] != "image" || content["mimeType"] != "image/png" ||
			content["data"] != base64.StdEncoding.EncodeToString(png) {
			t.Errorf("approved image: %v", content)
		}

		refused := func(name string, taskID any, attachmentID, want string) {
			t.Helper()
			got := f.call(reader.Token, "read_task_attachment", map[string]any{"task_id": taskID, "attachment_id": attachmentID})
			if got.refusal != want {
				t.Errorf("%s: %+v", name, got)
			}
		}
		refused("other project", hidden["id"], hiddenImage, "Task resource is not available")
		refused("file of another task", sibling["id"], image, "Resource is not available")
		refused("not an image", task["id"], text, "The file is not a PNG, JPEG, GIF or WebP image; use download_task_attachment")
		mcp.LowerMaxImageBytes(t.Cleanup, 1024)
		refused("too large", task["id"], image, "The file is larger than 0 MiB; use download_task_attachment for its download_path")
		mcp.LowerMaxImageBytes(t.Cleanup, 3*1024*1024)

		f.ok(writer, "delete_task_attachment", map[string]any{"task_id": task["id"], "attachment_id": image})
		if got := f.call(reader.Token, "read_task_attachment", map[string]any{"task_id": task["id"], "attachment_id": image}); got.refusal != "Resource is not available" {
			t.Errorf("deleted file: %+v", got)
		}
		second := upload(task["id"], "again.png", png)
		if err := f.tokens.Revoke(context.Background(), f.workspaceID, reader.ID, f.ownerID, "test", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(map[string]any{"task_id": task["id"], "attachment_id": second})
		if status, _ := f.post(reader.Token, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_task_attachment","arguments":%s}}`, encoded)); status != http.StatusUnauthorized {
			t.Errorf("revoked token: status %d", status)
		}
	})
}

// read_doc_file returns an image of a doc as MCP image content, and nothing for another doc's file, a non-image
// or a connection without docs access.
func TestReadDocFileReturnsImages(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		write := f.mustToken(apitokens.Projects{}, apitokens.DocsRead, apitokens.DocsWrite).Token
		doc := f.ok(write, "create_doc", map[string]any{"title": "Photos"})
		other := f.ok(write, "create_doc", map[string]any{"title": "Other"})
		upload := func(name string, data []byte) string {
			file := f.ok(write, "upload_doc_file", map[string]any{"page_id": doc["id"], "filename": name,
				"content_base64": base64.StdEncoding.EncodeToString(data)})
			return file["id"].(string)
		}
		gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
		image := upload("dot.gif", gif)
		text := upload("notes.txt", []byte("plain notes, not an image"))

		reader := f.mustToken(apitokens.Projects{}, apitokens.DocsRead).Token
		encoded, _ := json.Marshal(map[string]any{"page_id": doc["id"], "file_id": image})
		_, body := f.post(reader, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_doc_file","arguments":%s}}`, encoded))
		content := body["result"].(map[string]any)["content"].([]any)[0].(map[string]any)
		if content["type"] != "image" || content["mimeType"] != "image/gif" ||
			content["data"] != base64.StdEncoding.EncodeToString(gif) {
			t.Errorf("doc image: %v", content)
		}
		if got := f.call(reader, "read_doc_file", map[string]any{"page_id": other["id"], "file_id": image}); got.result != nil || got.refusal == "" {
			t.Errorf("file of another doc: %+v", got)
		}
		if got := f.call(reader, "read_doc_file", map[string]any{"page_id": doc["id"], "file_id": text}); got.refusal != "The file is not a PNG, JPEG, GIF or WebP image; use download_doc_file" {
			t.Errorf("not an image: %+v", got)
		}
		tasksOnly := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead).Token
		if got := f.call(tasksOnly, "read_doc_file", map[string]any{"page_id": doc["id"], "file_id": image}); got.error != "Connection lacks the required permission" {
			t.Errorf("tasks-only token: %+v", got)
		}
	})
}

// aggregate_tasks counts and sums the tasks list_tasks would list, grouped by one field, with names for each group.
func TestAggregateTasks(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		projectID, todo := f.project(writer, "AGG")
		statuses := f.ok(writer, "list_task_statuses", map[string]any{"project_id": projectID})["items"].([]any)
		var done string
		for _, s := range statuses {
			if status := s.(map[string]any); status["category"] == "completed" {
				done = status["id"].(string)
			}
		}
		create := func(status, priority string, estimate int, assignees ...string) map[string]any {
			if assignees == nil {
				assignees = []string{}
			}
			return f.ok(writer, "create_task", map[string]any{"project_id": projectID, "status_id": status, "title": "t",
				"priority": priority, "estimate": estimate, "assignee_ids": assignees})
		}
		owner := f.ownerID.String()
		first := create(todo, "high", 3, owner)
		create(todo, "high", 5)
		create(done, "low", 2, owner)

		byStatus := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "status"})
		groups := byStatus["groups"].([]any)
		if byStatus["total"] != float64(3) || byStatus["tasks"] != float64(3) || byStatus["truncated"] != false || len(groups) != 2 {
			t.Fatalf("by status: %v", byStatus)
		}
		top := groups[0].(map[string]any)
		if top["key"] != todo || top["value"] != float64(2) || top["label"] == "" {
			t.Fatalf("largest group first, named: %v", top)
		}

		// statuses belong to a project: the same name in two projects is one group, keyed by both ids
		otherProject, otherTodo := f.project(writer, "AGH")
		extra := f.ok(writer, "create_task", map[string]any{"project_id": otherProject, "status_id": otherTodo, "title": "t"})
		merged := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "status"})
		if got := merged["groups"].([]any); len(got) != 2 || got[0].(map[string]any)["value"] != float64(3) ||
			!strings.Contains(got[0].(map[string]any)["key"].(string), todo) ||
			!strings.Contains(got[0].(map[string]any)["key"].(string), otherTodo) {
			t.Fatalf("same-named statuses of two projects: %v", merged)
		}
		// cycles belong to a project too, but one is not another's: a name that repeats says its project
		cycles := map[string]string{projectID: id.New().String(), otherProject: id.New().String()}
		for project, cycle := range cycles {
			if _, err := f.database.Pool().ExecContext(context.Background(), "INSERT INTO task_cycles (id, workspace_id, "+
				"project_id, number, starts_at, ends_at, created_at, updated_at) VALUES ($1, $2, $3, 1, 1, 2, 1, 1)", cycle,
				f.workspaceID, project); err != nil {
				t.Fatal(err)
			}
		}
		for task, project := range map[string]string{first["id"].(string): projectID, extra["id"].(string): otherProject} {
			if _, err := f.database.Pool().ExecContext(context.Background(), "UPDATE tasks SET cycle_id = $1 WHERE id = $2",
				cycles[project], task); err != nil {
				t.Fatal(err)
			}
		}
		byCycle := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "cycle"})
		cycleLabels := []string{}
		for _, g := range byCycle["groups"].([]any) {
			cycleLabels = append(cycleLabels, g.(map[string]any)["label"].(string))
		}
		slices.Sort(cycleLabels)
		if !slices.Equal(cycleLabels, []string{"Cycle 1 (AGG)", "Cycle 1 (AGH)", "No cycle"}) {
			t.Fatalf("cycles of two projects: %v", byCycle)
		}
		extra = f.ok(writer, "get_task", map[string]any{"task_id": extra["id"]})
		f.ok(writer, "delete_task", map[string]any{"task_id": extra["id"], "expected_version": extra["version"]})

		byPriority := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "priority", "measure": "estimate"})
		if got := byPriority["groups"].([]any); len(got) != 2 || got[0].(map[string]any)["label"] != "High" ||
			got[0].(map[string]any)["value"] != float64(8) || byPriority["total"] != float64(10) {
			t.Fatalf("estimate by priority: %v", byPriority)
		}

		open := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "assignee", "completed": false})
		labels := map[string]float64{}
		for _, g := range open["groups"].([]any) {
			labels[g.(map[string]any)["label"].(string)] = g.(map[string]any)["value"].(float64)
		}
		if len(labels) != 2 || labels["Unassigned"] != 1 || open["tasks"] != float64(2) {
			t.Fatalf("open tasks by assignee: %v", open)
		}

		if _, err := f.database.Pool().ExecContext(context.Background(), "INSERT INTO task_time_entries (id, workspace_id, "+
			"task_id, user_id, minutes, worked_on, created_by, created_at, updated_at) VALUES ($1, $2, $3, $4, 90, "+
			"'2026-12-01', $4, 1, 1)", id.New(), f.workspaceID, first["id"], f.ownerID); err != nil {
			t.Fatal(err)
		}
		logged := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "project", "measure": "logged_minutes"})
		if got := logged["groups"].([]any); len(got) != 1 || got[0].(map[string]any)["value"] != float64(90) ||
			got[0].(map[string]any)["label"] != "Project AGG" {
			t.Fatalf("logged minutes by project: %v", logged)
		}

		weeks := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "week"})
		if got := weeks["groups"].([]any); len(got) != 1 || got[0].(map[string]any)["value"] != float64(3) {
			t.Fatalf("by week created: %v", weeks)
		}

		if got := f.call(writer, "aggregate_tasks", map[string]any{"group_by": "color"}); got.result != nil {
			t.Fatalf("unknown group_by: %+v", got)
		}
		reader := f.mustToken(apitokens.Projects{All: true}, apitokens.DocsRead).Token
		if got := f.call(reader, "aggregate_tasks", map[string]any{"group_by": "status"}); got.result != nil {
			t.Fatalf("without tasks:read: %+v", got)
		}
	})
}

// list_tasks takes the filters of the REST API, and completed and completed_after, so "what did I finish this
// week" is one call: assignee_id me, completed_after the Monday. aggregate_tasks takes the same filters.
func TestListTasksFilters(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		writer := f.mustToken(apitokens.Projects{All: true}, apitokens.TasksRead, apitokens.TasksWrite).Token
		projectID, todo := f.project(writer, "FLT")
		var done string
		for _, s := range f.ok(writer, "list_task_statuses", map[string]any{"project_id": projectID})["items"].([]any) {
			if status := s.(map[string]any); status["category"] == "completed" {
				done = status["id"].(string)
			}
		}
		owner := f.ownerID.String()
		create := func(title, status, priority string, assignees []string, due any) {
			args := map[string]any{"project_id": projectID, "status_id": status, "title": title, "priority": priority,
				"assignee_ids": assignees}
			if due != nil {
				args["due_at"] = due
			}
			f.ok(writer, "create_task", args)
		}
		create("Mine open", todo, "high", []string{owner}, "2026-12-05")
		create("Nobody's", todo, "low", []string{}, nil)
		create("Mine done", done, "low", []string{owner}, nil)

		titles := func(tool string, args map[string]any) []string {
			t.Helper()
			got := f.ok(writer, tool, args)
			out := []string{}
			for _, item := range got["items"].([]any) {
				out = append(out, item.(map[string]any)["title"].(string))
			}
			slices.Sort(out)
			return out
		}
		for name, c := range map[string]struct {
			args map[string]any
			want []string
		}{
			"me":                   {map[string]any{"assignee_id": "me"}, []string{"Mine done", "Mine open"}},
			"a member":             {map[string]any{"assignee_id": owner}, []string{"Mine done", "Mine open"}},
			"unassigned":           {map[string]any{"assignee_id": "none"}, []string{"Nobody's"}},
			"status":               {map[string]any{"status_id": todo}, []string{"Mine open", "Nobody's"}},
			"priority":             {map[string]any{"priority": "high"}, []string{"Mine open"}},
			"completed":            {map[string]any{"completed": true}, []string{"Mine done"}},
			"open":                 {map[string]any{"completed": false}, []string{"Mine open", "Nobody's"}},
			"finished by me":       {map[string]any{"assignee_id": "me", "completed_after": "2000-01-03"}, []string{"Mine done"}},
			"finished later":       {map[string]any{"completed_after": "2999-01-01"}, []string{}},
			"due before":           {map[string]any{"due_before": "2026-12-06"}, []string{"Mine open"}},
			"due after":            {map[string]any{"due_after": "2026-12-06"}, []string{}},
			"without a due date":   {map[string]any{"has_due_date": false}, []string{"Mine done", "Nobody's"}},
			"open and due already": {map[string]any{"completed": false, "has_due_date": true}, []string{"Mine open"}},
		} {
			if got := titles("list_tasks", c.args); !slices.Equal(got, c.want) {
				t.Errorf("%s: %v, want %v", name, got, c.want)
			}
		}

		mine := f.ok(writer, "aggregate_tasks", map[string]any{"group_by": "status", "assignee_id": "me",
			"completed_after": "2000-01-03"})
		if mine["tasks"] != float64(1) {
			t.Errorf("aggregate with filters: %v", mine)
		}

		for args, want := range map[string]string{
			`{"assignee_id":"bob"}`:           "assignee_id must be a member's id, me or none",
			`{"completed_after":"last week"}`: "completed_after must be YYYY-MM-DD or an RFC 3339 time",
			`{"due_before":"tomorrow"}`:       "due_before must be YYYY-MM-DD or an RFC 3339 time",
			`{"priority":"whenever"}`:         "priority must be urgent, high, medium, low or none",
		} {
			var parsed map[string]any
			_ = json.Unmarshal([]byte(args), &parsed)
			if got := f.call(writer, "list_tasks", parsed); got.error != want && got.refusal != want {
				t.Errorf("%s: %+v, want %q", args, got, want)
			}
		}
	})
}
