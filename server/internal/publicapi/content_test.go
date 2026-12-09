package publicapi_test

// Tests of the comments, doc comments, teamspaces and trash routes, and the
// database_problem mapping.

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/teamspaces"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func eachContentBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d8a_a_test_", test)
}

// contentSetup is setup with the workspace's default teamspace, which docs need.
func contentSetup(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := setup(t, database)
	ctx := context.Background()
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := teamspaces.InsertDefault(ctx, tx, f.workspace, f.owner, timestamp.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return f
}

// num prints a JSON number (a version) without an exponent.
func num(value any) string { return strconv.FormatFloat(value.(float64), 'f', -1, 64) }

// serviceToken makes a token that acts as a service account of the owner.
func (f *fixture) serviceToken(scopes ...apitokens.Scope) client {
	f.t.Helper()
	issued, err := apitokens.NewStore(f.database).Create(context.Background(), f.workspace, f.owner, "bot",
		apitokens.Projects{All: true}, scopes, true, nil, "test", timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return client{f: f, token: issued.Token}
}

// createTask makes a task in project through the API and returns its id.
func (f *fixture) createTask(writer client, project id.ID, title string) string {
	f.t.Helper()
	statuses := writer.call("GET", f.base+"/projects/"+project.String()+"/statuses", "")
	items, _ := statuses.body["items"].([]any)
	if statuses.status != http.StatusOK || len(items) == 0 {
		f.t.Fatalf("statuses: %d %s", statuses.status, statuses.raw)
	}
	status := items[0].(map[string]any)["id"].(string)
	created := writer.call("POST", f.base+"/tasks",
		fmt.Sprintf(`{"project_id":%q,"status_id":%q,"title":%q}`, project, status, title))
	if created.status != http.StatusCreated {
		f.t.Fatalf("create task: %d %s", created.status, created.raw)
	}
	return created.body["id"].(string)
}

func expect(t *testing.T, r response, status int, code string) {
	t.Helper()
	if r.status != status || (code != "" && r.code() != code) {
		t.Fatalf("got %d %s, want %d %s", r.status, r.raw, status, code)
	}
}

func TestTaskCommentsCanBeEditedAndDeletedAndActivityIsListed(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		writer := f.token(f.owner, nil, apitokens.TasksRead, apitokens.TasksWrite)
		reader := f.token(f.owner, nil, apitokens.TasksRead)
		bot := f.serviceToken(apitokens.TasksWrite)
		task := f.createTask(writer, f.project.ID, "Write the plan")
		other := f.createProject("Other", "OTH")
		otherTask := f.createTask(writer, other.ID, "Hidden")
		comments := f.base + "/tasks/" + task + "/comments"
		comment := writer.call("POST", comments, `{"body":"First"}`)
		expect(t, comment, http.StatusCreated, "")
		path := comments + "/" + comment.body["id"].(string)
		version := num(comment.body["version"])

		expect(t, reader.call("PATCH", path, `{"expected_version":`+version+`,"body":"no"}`),
			http.StatusForbidden, "insufficient_scope")
		// A service account acts as the owner, so it cannot edit the owner's comments.
		expect(t, bot.call("PATCH", path, `{"expected_version":`+version+`,"body":"no"}`), http.StatusNotFound, "")
		edited := writer.call("PATCH", path, `{"expected_version":`+version+`,"body":"Second"}`)
		expect(t, edited, http.StatusOK, "")
		if edited.body["body"] != "Second" || num(edited.body["version"]) == version {
			t.Fatalf("edited: %s", edited.raw)
		}
		expect(t, writer.call("DELETE", path+"?expected_version="+version, ""), http.StatusConflict, "")
		expect(t, writer.call("DELETE", path+"?expected_version="+num(edited.body["version"]), ""),
			http.StatusNoContent, "")
		listed := reader.call("GET", comments, "")
		if items, _ := listed.body["items"].([]any); len(items) != 0 {
			t.Fatalf("comments: %s", listed.raw)
		}

		activity := reader.call("GET", f.base+"/tasks/"+task+"/activity?limit=1", "")
		expect(t, activity, http.StatusOK, "")
		items, _ := activity.body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("activity: %s", activity.raw)
		}
		if _, ok := items[0].(map[string]any)["action"].(string); !ok {
			t.Fatalf("activity: %s", activity.raw)
		}
		granted := f.token(f.owner, []id.ID{f.project.ID}, apitokens.TasksRead)
		expect(t, granted.call("GET", f.base+"/tasks/"+otherTask+"/activity", ""), http.StatusNotFound, "")
	})
}

func TestDocCommentsAndTeamspacesUseTheDocsScopes(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		writer := f.token(f.owner, nil, apitokens.DocsRead, apitokens.DocsWrite)
		tasksOnly := f.token(f.owner, nil, apitokens.TasksWrite)
		doc := writer.call("POST", f.base+"/docs", `{"title":"Spec","markdown":"The plan"}`)
		expect(t, doc, http.StatusCreated, "")
		path := f.base + "/docs/" + doc.body["id"].(string) + "/comments"

		expect(t, tasksOnly.call("GET", path, ""), http.StatusForbidden, "")
		expect(t, writer.call("POST", path, fmt.Sprintf(`{"body":"Both","quote":"plan","thread_id":%q}`, id.New())),
			http.StatusBadRequest, "")
		started := writer.call("POST", path, `{"body":"Is this **final**?","quote":"plan"}`)
		expect(t, started, http.StatusCreated, "")
		if author := started.body["author"].(map[string]any); author["id"] != f.owner.String() {
			t.Fatalf("started: %s", started.raw)
		}
		reply := writer.call("POST", path, fmt.Sprintf(`{"body":"Yes","thread_id":%q}`, started.body["thread_id"]))
		expect(t, reply, http.StatusCreated, "")
		threads := writer.call("GET", path, "")
		expect(t, threads, http.StatusOK, "")
		if threads.body["next_cursor"] != nil {
			t.Fatalf("threads: %s", threads.raw)
		}
		thread := threads.body["items"].([]any)[0].(map[string]any)
		thread0 := thread["comments"].([]any)
		if thread["quote"] != "plan" || thread0[0].(map[string]any)["body"] != "Is this **final**?\n" ||
			thread0[1].(map[string]any)["body"] != "Yes\n" {
			t.Fatalf("threads: %s", threads.raw)
		}

		teamspaces := writer.call("GET", f.base+"/teamspaces", "")
		expect(t, teamspaces, http.StatusOK, "")
		if teamspaces.body["items"].([]any)[0].(map[string]any)["is_default"] != true {
			t.Fatalf("teamspaces: %s", teamspaces.raw)
		}
		expect(t, tasksOnly.call("GET", f.base+"/teamspaces", ""), http.StatusForbidden, "")
	})
}

func TestTheTrashListsShowsAndRestoresTasksAndDocs(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		all := f.token(f.owner, nil, apitokens.TasksRead, apitokens.TasksWrite)
		only := []id.ID{f.project.ID}
		writer := f.token(f.owner, only, apitokens.TasksRead, apitokens.TasksWrite, apitokens.DocsRead,
			apitokens.DocsWrite)
		reader := f.token(f.owner, only, apitokens.TasksRead)
		taskID := f.createTask(all, f.project.ID, "Old task")
		other := f.createProject("Other", "OTH")
		otherTask := f.createTask(all, other.ID, "Hidden")
		for _, trashed := range []string{taskID, otherTask} {
			live := all.call("GET", f.base+"/tasks/"+trashed, "")
			expect(t, all.call("DELETE", f.base+"/tasks/"+trashed+"?expected_version="+num(live.body["version"]),
				""), http.StatusNoContent, "")
		}

		// The other project's task is trashed too, but the token does not see it.
		trash := reader.call("GET", f.base+"/tasks/trash", "")
		expect(t, trash, http.StatusOK, "")
		items, _ := trash.body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("trash: %s", trash.raw)
		}
		item := items[0].(map[string]any)
		if _, ok := item["deleted_at"].(string); item["id"] != taskID || !ok {
			t.Fatalf("trash: %s", trash.raw)
		}
		trashed := reader.call("GET", f.base+"/tasks/trash/"+item["identifier"].(string), "")
		expect(t, trashed, http.StatusOK, "")
		if _, ok := trashed.body["status"].(map[string]any)["name"].(string); trashed.body["deleted_by"] != f.owner.String() || !ok {
			t.Fatalf("trashed: %s", trashed.raw)
		}
		expect(t, reader.call("GET", f.base+"/tasks/trash/"+otherTask, ""), http.StatusNotFound, "")
		restore := f.base + "/tasks/" + taskID + "/restore"
		body := `{"expected_version":` + num(trashed.body["version"]) + `}`
		expect(t, reader.call("POST", restore, body), http.StatusForbidden, "")
		restored := writer.call("POST", restore, body)
		expect(t, restored, http.StatusOK, "")
		if restored.body["id"] != taskID {
			t.Fatalf("restored: %s", restored.raw)
		}
		expect(t, writer.call("GET", f.base+"/tasks/"+taskID, ""), http.StatusOK, "")

		doc := writer.call("POST", f.base+"/docs", `{"title":"Old"}`)
		docID := doc.body["id"].(string)
		child := writer.call("POST", f.base+"/docs", fmt.Sprintf(`{"title":"Old notes","parent_id":%q}`, docID))
		expect(t, child, http.StatusCreated, "")
		docPath := f.base + "/docs/" + docID
		doc = writer.call("GET", docPath, "")
		expect(t, writer.call("DELETE", docPath+"?expected_version="+num(doc.body["version"]), ""),
			http.StatusNoContent, "")
		expect(t, reader.call("GET", f.base+"/docs/trash", ""), http.StatusForbidden, "")
		docs := writer.call("GET", f.base+"/docs/trash", "")
		expect(t, docs, http.StatusOK, "")
		first := docs.body["items"].([]any)[0].(map[string]any)
		if first["id"] != docID {
			t.Fatalf("doc trash: %s", docs.raw)
		}
		back := writer.call("POST", docPath+"/restore", `{"expected_version":`+num(first["version"])+`}`)
		expect(t, back, http.StatusOK, "")
		// The sub-doc trashed with the doc came back with it.
		descendants, _ := back.body["restored_descendant_ids"].([]any)
		if back.body["title"] != "Old" || len(descendants) != 1 || descendants[0] != child.body["id"] {
			t.Fatalf("restored doc: %s", back.raw)
		}
		expect(t, writer.call("GET", f.base+"/docs/"+child.body["id"].(string), ""), http.StatusOK, "")
	})
}

func TestDatabaseRefusalsMapToTheirProblems(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		writer := f.token(f.owner, nil, apitokens.DocsRead, apitokens.DocsWrite)
		reader := f.token(f.owner, nil, apitokens.DocsRead)
		created := writer.call("POST", f.base+"/databases", `{"title":"Tracker"}`)
		expect(t, created, http.StatusCreated, "")
		page := f.base + "/docs/" + created.body["id"].(string) + "/database"

		expect(t, writer.call("DELETE", page+"/properties/Name", ""), http.StatusConflict, "database_title_property")
		invalid := writer.call("POST", f.base+"/databases", `{"title":"Bad","properties":[{"name":"","type":"text"}]}`)
		expect(t, invalid, http.StatusUnprocessableEntity, "validation_failed")
		if _, ok := invalid.body["errors"].(map[string]any)["properties[0].name"]; !ok {
			t.Fatalf("invalid: %s", invalid.raw)
		}
		// A view body is decoded by the agent types: a scope check first, then the fixed invalid input.
		expect(t, reader.call("POST", page+"/views", `{"name":"Board","type":"board"}`), http.StatusForbidden,
			"insufficient_scope")
		expect(t, writer.call("POST", page+"/views", `{"name":"Bad","extra":true}`), http.StatusBadRequest, "")
		views := writer.call("GET", page+"/views", "")
		expect(t, views, http.StatusOK, "")
		items, _ := views.body["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("views: %s", views.raw)
		}
		only := items[0].(map[string]any)["id"].(string)
		expect(t, writer.call("DELETE", page+"/views/"+only, ""), http.StatusConflict, "database_last_view")
		expect(t, writer.call("DELETE", page+"/views/"+id.New().String(), ""), http.StatusNotFound, "")
	})
}

// POST …/database/query on a database above the memory engine's limit (lowered here): a query the SQL engine runs
// answers, one that only the memory engine runs is refused with its term, and missing keys answer 503 with a
// Retry-After (spec 9.21).
func TestALargeDatabaseRefusesMemoryOnlyQueries(t *testing.T) {
	eachContentBackend(t, func(t *testing.T, database *db.Database) {
		f := contentSetup(t, database)
		writer := f.token(f.owner, nil, apitokens.DocsRead, apitokens.DocsWrite)
		created := writer.call("POST", f.base+"/databases",
			`{"title":"Tracker","properties":[{"name":"Points","type":"number"}]}`)
		expect(t, created, http.StatusCreated, "")
		databaseID := created.body["id"].(string)
		page := f.base + "/docs/" + databaseID
		expect(t, writer.call("POST", page+"/database/properties",
			`{"name":"Today","type":"formula","config":{"expression":"format(today())"}}`), http.StatusCreated, "")
		for i := range 3 {
			expect(t, writer.call("POST", page+"/rows", fmt.Sprintf(`{"title":"R%d","values":{"Points":%d}}`, i, i)),
				http.StatusCreated, "")
		}
		databases.LowerMemoryEngineRows(id.MustParse(databaseID), 2)
		sorted := writer.call("POST", page+"/database/query",
			`{"sorts":[{"property_id":"Points","direction":"desc"}],"limit":1}`)
		expect(t, sorted, http.StatusOK, "")
		if sorted.body["total"] != 3.0 {
			t.Fatalf("SQL query: %s", sorted.raw)
		}
		refused := writer.call("POST", page+"/database/query", `{"sorts":[{"property_id":"Today"}]}`)
		expect(t, refused, http.StatusUnprocessableEntity, "database_query_unsupported")
		if detail, _ := refused.body["detail"].(string); !strings.HasPrefix(detail, `Sort by "Today" (`) {
			t.Fatalf("detail: %s", refused.raw)
		}
		if _, err := database.Pool().ExecContext(context.Background(),
			"UPDATE pages SET title_key = NULL WHERE parent_id = $1", databaseID); err != nil {
			t.Fatal(err)
		}
		indexing := writer.call("POST", page+"/database/query", `{}`)
		expect(t, indexing, http.StatusServiceUnavailable, "database_indexing")
		if indexing.header.Get("Retry-After") != "30" {
			t.Fatalf("Retry-After %q", indexing.header.Get("Retry-After"))
		}
	})
}
