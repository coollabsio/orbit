package orbitimport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/databases"
	"github.com/coollabsio/orbit/server/internal/pages"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jobs"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/publicapi"
	"github.com/coollabsio/orbit/server/internal/taskfilter"
	"github.com/coollabsio/orbit/server/internal/tasks"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
	"github.com/coollabsio/orbit/server/internal/views"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// Two independent HTTP instances, each with its own database, sessions and job worker.
// SQLite as the source also exercises cross-engine migration when the destination is Postgres.
func TestTwoLocalInstances(t *testing.T) {
	eachBackend(t, true, func(t *testing.T, dst *harness) {
		ctx := context.Background()
		check := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		src := newHarness(t, testdb.Sqlite(t), true)
		testdb.Member(t, src.database, src.workspaceID, testdb.User(t, src.database, "new@example.com"), "member")
		source := httptest.NewServer(src.router)
		defer source.Close()
		target := httptest.NewServer(dst.router)
		defer target.Close()
		exports := workspaceexport.NewService(src.database, src.blobs, files.NewObjectStorage(), t.TempDir(), source.URL, "test")
		tokens := apitokens.NewStore(src.database)
		publicapi.Register(src.router, publicapi.Deps{Tokens: tokens, API: tokenapi.New(src.database, source.URL), Exports: exports})
		token, err := tokens.Create(ctx, src.workspaceID, src.ownerID, "Transfer", apitokens.Projects{All: true}, []apitokens.Scope{apitokens.WorkspaceExport}, false, nil, "test", timestamp.Now())
		check(err)
		config, err := jobs.NewWorkerConfig(1)
		check(err)
		worker := jobs.NewWorker(jobs.NewJobStore(src.database), config.WithPollInterval(10*time.Millisecond))
		check(worker.WithHandler(workspaceexport.JobKind(), exports.JobHandler()))
		run, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- worker.Run(run) }()
		defer func() { cancel(); check(<-done) }()
		dst.worker()
		now := timestamp.Now()
		table, field, second := id.New(), id.New(), id.New()
		schema, _, err := databases.NewDatabaseSchema([]databases.SchemaProperty{
			{ID: id.New(), Name: "Name", Type: databases.TypeTitle}, {ID: field, Name: "Note", Type: databases.TypeText},
			{ID: second, Name: "Note", Type: databases.TypeText},
			{ID: id.New(), Name: "Ticket", Type: databases.TypeUniqueID, Config: json.RawMessage(`{"prefix":"PEN"}`)},
		}, []databases.SchemaView{{Name: "Table", Type: databases.ViewTable}})
		check(err)
		_, err = src.service.pages.CreateDatabaseWithID(ctx, table, src.workspaceID, src.ownerID, pages.CreatePage{Title: "Inventory", Space: pages.SpaceRequest{Private: ptr(true)}}, schema, "test", now)
		check(err)
		_, err = databases.NewStore(src.database).CreateRow(ctx, src.workspaceID, table, src.ownerID, databases.NewRow{Title: "Pen", Values: []databases.RawValue{{PropertyID: field, Value: "Blue"}, {PropertyID: second, Value: "Ink"}}}, "test", now)
		check(err)
		_, err = databases.NewStore(src.database).CreateProperty(ctx, src.workspaceID, table, src.ownerID, databases.NewProperty{Name: ptr("Total"), Type: databases.TypeFormula, Config: json.RawMessage(`{"expression":"6 * 7"}`)}, "test", now)
		check(err)
		project, err := src.service.tasks.CreateProject(ctx, src.workspaceID, src.ownerID, "Ship", "SHP", "#336699", false, "test", now)
		check(err)
		state := taskfilter.DefaultViewState()
		state.Filter.Children = []taskfilter.FilterNode{taskfilter.Condition{Field: taskfilter.FieldProject, Operator: taskfilter.OpIs, Value: []any{project.ID.String()}}}
		_, err = views.NewStore(src.database).CreateView(ctx, src.workspaceID, src.ownerID, views.ViewCreate{Name: "Ship view", Visibility: views.Workspace, State: state}, "test")
		check(err)
		note, err := src.service.pages.Create(ctx, src.workspaceID, src.ownerID, pages.CreatePage{Title: "First title", Space: pages.SpaceRequest{Private: ptr(true)}}, "test", now-1000000)
		check(err)
		note, err = src.service.pages.Update(ctx, src.workspaceID, note.ID, src.ownerID, note.Version, pages.Changes{Title: ptr("Final title")}, "test", now)
		check(err)
		status := id.MustParse(src.text("SELECT id FROM task_statuses WHERE project_id = $1 ORDER BY position LIMIT 1", project.ID))
		old, err := src.service.tasks.ImportTask(ctx, id.New(), src.workspaceID, src.ownerID, tasks.CreateTask{ProjectID: project.ID, StatusID: status, Title: "Old", Priority: "none"}, tasks.ImportedTask{}, "test", now)
		check(err)
		_, err = src.service.tasks.CreateComment(ctx, src.workspaceID, old.ID, src.bobID, nil, tasks.MarkdownContent("Keep me", nil), "test", now)
		check(err)
		_, err = src.service.attachments.CreateFromBytes(ctx, src.workspaceID, old.ID, src.ownerID, "note.txt", []byte("A real attachment"))
		check(err)
		check(src.service.tasks.DeleteTask(ctx, src.workspaceID, old.ID, src.ownerID, old.Version, "test", now))

		post := func(path string, data any, want int) OrbitImport {
			body, err := json.Marshal(data)
			check(err)
			req, err := http.NewRequest("POST", target.URL+dst.uri(path), bytes.NewReader(body))
			check(err)
			req.Header.Set("Cookie", dst.owner)
			req.Header.Set("Content-Type", "application/json")
			res, err := http.DefaultClient.Do(req)
			check(err)
			defer res.Body.Close()
			raw, err := io.ReadAll(res.Body)
			check(err)
			return decodeView(t, res.StatusCode, want, raw)
		}
		view := post("", map[string]string{"url": source.URL, "token": token.Token}, 201)
		for attempt := 0; attempt < 3; attempt++ {
			ready := dst.wait(view.ID, StatusReady)
			if ready.Tree == nil || len(ready.Tree.MissingMembers) != 1 || ready.Tree.MissingMembers[0] != "new@example.com" || ready.Tree.TrashedTasks != 1 {
				t.Fatalf("preview %+v", ready.Tree)
			}
			post("/"+view.ID.String()+"/start", map[string]any{"selection": map[string]any{"project_ids": []string{project.ID.String()}, "include_private_pages": true}}, 200)
			completed := dst.wait(view.ID, StatusCompleted)
			if len(completed.Report.Failures) > 0 {
				t.Fatalf("report %+v", completed.Report)
			}
			if dst.count("SELECT COUNT(*) FROM tasks WHERE title = 'Old' AND deleted_at IS NOT NULL") != 1 || dst.count("SELECT COUNT(*) FROM pages WHERE title = 'Pen'") != 1 {
				t.Fatalf("unexpected counts %+v", completed.Report)
			}
			if dst.count("SELECT COUNT(*) FROM task_comments WHERE body = 'Keep me' AND author_id = $1", dst.bobID) != 1 || dst.count("SELECT COUNT(*) FROM attachment_references") != 1 {
				t.Fatal("missing or duplicate trash content")
			}
			if dst.count("SELECT COUNT(*) FROM page_versions v JOIN pages p ON p.id = v.page_id WHERE v.title = 'First title' AND p.title = 'Final title'") != 1 {
				t.Fatal("missing or duplicate history")
			}
			saved, err := views.NewStore(dst.database).ListViews(ctx, dst.workspaceID, dst.ownerID)
			check(err)
			if len(saved) != 1 || saved[0].State == nil || saved[0].State.Filter.Children[0].(taskfilter.Condition).Value.([]any)[0] != dst.text("SELECT id FROM projects WHERE name = 'Ship'") {
				t.Fatalf("saved views %+v", saved)
			}
			dbID := id.MustParse(dst.text("SELECT id FROM pages WHERE kind = 'database' AND title = 'Inventory'"))
			rowID := id.MustParse(dst.text("SELECT id FROM pages WHERE parent_id = $1 AND title = 'Pen'", dbID))
			detail, err := databases.NewStore(dst.database).GetRow(ctx, databases.UTCScope(dst.workspaceID, dst.ownerID), dbID, rowID, nil)
			check(err)
			column := dst.text("SELECT id FROM database_properties WHERE database_id = $1 AND name = 'Note' ORDER BY position LIMIT 1", dbID)
			other := dst.text("SELECT id FROM database_properties WHERE database_id = $1 AND name = 'Note' ORDER BY position DESC LIMIT 1", dbID)
			ticket := dst.text("SELECT id FROM database_properties WHERE database_id = $1 AND name = 'Ticket'", dbID)
			total := dst.text("SELECT id FROM database_properties WHERE database_id = $1 AND name = 'Total'", dbID)
			if detail.Row.Values[total] != "42" || detail.Row.Values[column] != "Blue" || detail.Row.Values[other] != "Ink" || detail.Row.Values[ticket] != "PEN-1" {
				t.Fatalf("row %+v", detail.Row)
			}
			if attempt == 2 {
				linked := dst.text("SELECT id FROM pages WHERE title = 'New target'")
				snapshot := dst.text("SELECT content_json FROM page_versions WHERE title = 'Later source edit' AND icon = $1", "📘")
				if !strings.Contains(snapshot, "/docs/"+linked) || !strings.Contains(snapshot, table.String()) || !strings.Contains(snapshot, dbID.String()) {
					t.Fatalf("incorrect historical links or changed literal text %s", snapshot)
				}
			}
			if attempt == 1 {
				target, err := src.service.pages.Create(ctx, src.workspaceID, src.ownerID, pages.CreatePage{Title: "New target", Space: pages.SpaceRequest{Private: ptr(true)}}, "test", timestamp.Now())
				check(err)
				content := []any{
					map[string]any{"id": "db", "type": "database", "props": map[string]any{"databaseId": table.String()}, "children": []any{}},
					map[string]any{"id": "p", "type": "paragraph", "props": map[string]any{}, "children": []any{}, "content": []any{map[string]any{"type": "link", "href": "/docs/" + target.ID.String(), "content": []any{map[string]any{"type": "text", "text": table.String(), "styles": map[string]any{}}}}}},
				}
				_, err = src.service.pages.Update(ctx, src.workspaceID, note.ID, src.ownerID, note.Version, pages.Changes{Title: ptr("Later source edit"), Icon: pages.Optional[string]{Set: true, Value: ptr("📘")}, HasContent: true, Content: content}, "test", timestamp.Now())
				check(err)
				view = post("", map[string]string{"url": source.URL, "token": token.Token}, 201)
			}
			if attempt == 0 {
				exportID := src.text("SELECT id FROM workspace_exports WHERE workspace_id = $1", src.workspaceID)
				req, err := http.NewRequest("GET", source.URL+"/api/public/v1/exports/"+exportID+"/download", nil)
				check(err)
				req.Header.Set("Authorization", "Bearer "+token.Token)
				res, err := http.DefaultClient.Do(req)
				check(err)
				archive, err := io.ReadAll(res.Body)
				res.Body.Close()
				check(err)
				if res.StatusCode != 200 {
					t.Fatal(res.StatusCode)
				}
				view = dst.created(dst.upload(dst.owner, "file", archive))
			}
		}
		taskID := id.MustParse(dst.text("SELECT id FROM tasks WHERE title = 'Old'"))
		if _, err := dst.service.tasks.CreateComment(ctx, dst.workspaceID, taskID, dst.ownerID, nil, tasks.MarkdownContent("Blocked", nil), "test", timestamp.Now()); err == nil {
			t.Fatal("normal write to trash succeeded")
		}
		if _, err := dst.service.attachments.ForTrashImport(view.ID).CreateFromBytes(ctx, dst.workspaceID, taskID, dst.ownerID, "late.txt", []byte("late")); err == nil {
			t.Fatal("completed import can still attach files")
		}
		version := dst.count("SELECT version FROM tasks WHERE id = $1", taskID)
		_, err = dst.service.tasks.RestoreTask(ctx, dst.workspaceID, taskID, dst.ownerID, uint64(version), "test", timestamp.Now())
		check(err)
		filesPage, err := dst.service.attachments.List(ctx, attachments.MemberCaller(dst.ownerID), dst.workspaceID, taskID, nil, nil, 10)
		check(err)
		if len(filesPage.Items) != 1 || filesPage.Items[0].DisplayName != "note.txt" {
			t.Fatal("missing restored file")
		}
		comments, err := dst.service.tasks.Comments(ctx, dst.workspaceID, taskID, dst.ownerID, nil, 10)
		check(err)
		if len(comments.Items) != 1 || comments.Items[0].Body != "Keep me" {
			t.Fatal("missing restored comment")
		}

	})
}
