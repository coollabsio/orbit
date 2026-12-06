package tasks

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// readAudit writes an audit row about a task, as a write would.
func readAudit(t *testing.T, f *readsFixture, actor *id.ID, action string, taskID id.ID, at timestamp.Millis) {
	t.Helper()
	tx, err := f.database.Pool().BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := audit.Record(context.Background(), tx, f.ws, audit.Entry{ActorID: actor, Action: action,
		Outcome: audit.Success, ResourceType: "task", ResourceID: &taskID, RequestID: "req", Now: at}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// GET /tasks/{task_id} takes the id or the identifier in any case, also an identifier the task had before it
// moved (while no live task holds it); anything else, and a task the reader cannot see, is 404.
func TestReadsGetTaskByIDAndIdentifier(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		f.insert(t, readTask{title: "Alpha"})
		beta := f.insert(t, readTask{title: "Beta"})
		moved := f.insert(t, readTask{title: "Moved"})
		secret := f.insert(t, readTask{title: "Secret", project: f.sec, status: f.secOpen})
		ops, _, _ := f.project(t, "Operations", "OPS", false)
		exec(t, database, "INSERT INTO task_number_aliases (project_id, number, task_id) VALUES ($1, 7, $2)", ops, moved)
		for path, want := range map[string]id.ID{"ENG-2": beta, "eng-2": beta, "%20eng-2%20": beta, beta.String(): beta,
			"ops-7": moved, "ENG-3": moved, "SEC-1": secret} {
			status, body := f.ownerC.call("GET", f.base+"/"+path, "")
			if status != http.StatusOK || body["id"] != want.String() {
				t.Errorf("%q: %d %v", path, status, body)
				continue
			}
			if _, ok := body["ancestors"].([]any); !ok {
				t.Errorf("%q: ancestors %v", path, body["ancestors"])
			}
			if _, ok := body["trashed_descendant_count"]; ok {
				t.Errorf("%q: trashed_descendant_count is shown", path)
			}
		}
		for _, path := range []string{"ENG-99", "NOPE-2", "not-a-task", "2", "ENG-0", id.New().String()} {
			if status, body := f.ownerC.call("GET", f.base+"/"+path, ""); status != http.StatusNotFound ||
				body["code"] != "task_resource_not_found" {
				t.Errorf("%q: %d %v", path, status, body)
			}
		}
		for _, c := range []readsClient{f.memberC, f.outsiderC} {
			if status, _ := c.call("GET", f.base+"/SEC-1", ""); status != http.StatusNotFound {
				t.Errorf("private task: %d", status)
			}
		}
	})
}

// A task's ancestors are the visible ones, root first; a parent the reader cannot see ends the chain.
func TestReadsGetTaskListsVisibleAncestorsRootFirst(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		secret := f.insert(t, readTask{title: "Secret", project: f.sec, status: f.secOpen})
		root := f.insert(t, readTask{title: "Root", parent: &secret})
		middle := f.insert(t, readTask{title: "Middle", parent: &root})
		leaf := f.insert(t, readTask{title: "Leaf", parent: &middle})
		titles := func(c readsClient) []string {
			status, body := c.call("GET", f.base+"/"+leaf.String(), "")
			if status != http.StatusOK {
				t.Fatalf("get: %d %v", status, body)
			}
			list := []string{}
			for _, ref := range body["ancestors"].([]any) {
				list = append(list, ref.(map[string]any)["title"].(string))
			}
			return list
		}
		if got := titles(f.ownerC); !slices.Equal(got, []string{"Secret", "Root", "Middle"}) {
			t.Errorf("owner: %v", got)
		}
		if got := titles(f.memberC); !slices.Equal(got, []string{"Root", "Middle"}) {
			t.Errorf("member: %v", got)
		}
	})
}

// The task trash lists tasks trashed within 30 days in live projects, newest first, with the descendants
// trashed together with each; the preview shows a trashed task or one of a trashed project, with who trashed it.
func TestReadsTaskTrashAndTrashedTask(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		now := f.now.Int64()
		day := int64(86_400_000)
		root := f.insert(t, readTask{title: "Root", delete: now - 1_000})
		child := f.insert(t, readTask{title: "Child", parent: &root, delete: now - 1_000})
		f.insert(t, readTask{title: "Grandchild", parent: &child, delete: now - 1_000})
		f.insert(t, readTask{title: "Earlier child", parent: &root, delete: now - 5_000})
		f.insert(t, readTask{title: "Expired", delete: now - 31*day})
		f.insert(t, readTask{title: "Live"})
		f.insert(t, readTask{title: "Secret trashed", project: f.sec, status: f.secOpen, delete: now - 2_000})
		ops, opsOpen, _ := f.project(t, "Operations", "OPS", false)
		inTrashedProject := f.insert(t, readTask{title: "In trashed project", project: ops, status: opsOpen})
		exec(t, database, "UPDATE projects SET deleted_at = $1 WHERE id = $2", now-3_000, ops)
		readAudit(t, f, &f.member, "task.deleted", root, timestamp.Millis(now-1_000))

		counts := map[string]float64{}
		titles := allPages(t, f.ownerC, func(cursor string) (int, map[string]any) {
			path := f.base + "/trash?limit=2"
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			status, body := f.ownerC.call("GET", path, "")
			for _, item := range body["items"].([]any) {
				task := item.(map[string]any)
				counts[task["title"].(string)] = task["trashed_descendant_count"].(float64)
			}
			return status, body
		})
		// Root, Child and Grandchild tie on deleted_at: id descending.
		if want := []string{"Grandchild", "Child", "Root", "Secret trashed", "Earlier child"}; !slices.Equal(titles, want) {
			t.Errorf("trash: %v, want %v", titles, want)
		}
		if want := map[string]float64{"Grandchild": 0, "Child": 1, "Root": 2, "Secret trashed": 0, "Earlier child": 0}; !maps.Equal(counts, want) {
			t.Errorf("counts: %v", counts)
		}
		if _, body := f.memberC.call("GET", f.base+"/trash", ""); slices.Contains(titlesOf(t, body), "Secret trashed") {
			t.Errorf("member sees a private task in the trash: %v", body)
		}
		if status, body := f.ownerC.call("GET", f.base+"/trash?cursor=00", ""); status != http.StatusBadRequest ||
			body["code"] != "invalid_cursor" {
			t.Errorf("bad cursor: %d %v", status, body)
		}

		status, preview := f.ownerC.call("GET", f.base+"/trash/"+root.String(), "")
		if status != http.StatusOK || preview["deleted_by"] != f.member.String() || preview["title"] != "Root" ||
			preview["status"].(map[string]any)["id"] != f.open.String() || preview["labels"] == nil {
			t.Errorf("trashed task: %d %v", status, preview)
		}
		status, preview = f.ownerC.call("GET", f.base+"/trash/"+child.String(), "")
		if status != http.StatusOK || preview["deleted_by"] != nil {
			t.Errorf("trashed child: %d %v", status, preview)
		}
		status, preview = f.ownerC.call("GET", f.base+"/trash/"+inTrashedProject.String(), "")
		if status != http.StatusOK || preview["deleted_at"] != nil || preview["deleted_by"] != nil {
			t.Errorf("task in trashed project: %d %v", status, preview)
		}
		live := f.insert(t, readTask{title: "Live two"})
		for _, path := range []string{live.String(), "ENG-1", "nope", id.New().String()} {
			if status, _ := f.ownerC.call("GET", f.base+"/trash/"+path, ""); status != http.StatusNotFound {
				t.Errorf("%s: %d", path, status)
			}
		}
	})
}

// A task's activity is its own audit rows, newest first, in pages; a bad cursor is 400 and a task the reader
// cannot see is 404.
func TestReadsTaskActivityPages(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d3_core_reads_", func(t *testing.T, database *db.Database) {
		f := readsSetup(t, database)
		first := f.insert(t, readTask{title: "First"})
		second := f.insert(t, readTask{title: "Second"})
		secret := f.insert(t, readTask{title: "Secret", project: f.sec, status: f.secOpen})
		for _, action := range []string{"task.created", "task.updated", "task.commented"} {
			readAudit(t, f, &f.owner, action, first, f.now)
		}
		readAudit(t, f, &f.owner, "task.created", second, f.now)
		readAudit(t, f, &f.owner, "task.created", secret, f.now)
		var actions []string
		cursor := ""
		for range 5 {
			path := f.base + "/" + first.String() + "/activity?limit=1"
			if cursor != "" {
				path += "&cursor=" + cursor
			}
			status, body := f.ownerC.call("GET", path, "")
			if status != http.StatusOK {
				t.Fatalf("activity: %d %v", status, body)
			}
			for _, item := range body["items"].([]any) {
				event := item.(map[string]any)
				if event["resource_id"] != first.String() || event["actor_name"] == nil {
					t.Errorf("event: %v", event)
				}
				actions = append(actions, event["action"].(string))
			}
			next, ok := body["next_cursor"].(string)
			if !ok {
				break
			}
			cursor = next
		}
		if want := []string{"task.commented", "task.updated", "task.created"}; !slices.Equal(actions, want) {
			t.Errorf("actions: %v", actions)
		}
		if status, body := f.ownerC.call("GET", f.base+"/"+first.String()+"/activity?cursor=nope", ""); status != 400 ||
			body["code"] != "invalid_cursor" {
			t.Errorf("bad cursor: %d %v", status, body)
		}
		for _, c := range []struct {
			client readsClient
			path   string
		}{{f.memberC, secret.String()}, {f.outsiderC, first.String()}, {f.ownerC, "ENG-1"}, {f.ownerC, id.New().String()}} {
			if status, _ := c.client.call("GET", f.base+"/"+c.path+"/activity", ""); status != http.StatusNotFound {
				t.Errorf("%s: %d", c.path, status)
			}
		}
	})
}
