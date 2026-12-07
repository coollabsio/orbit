package tasks

import (
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// Deleting a task trashes its live sub-issues with it; restoring the task brings back what was trashed with it,
// and a sub-issue restored without its trashed parent comes back top-level.
func TestTrashDeleteAndRestore(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		parent := e.base + "/" + f.a.String()
		if status, resp := e.owner.call("DELETE", parent+"?expected_version=2", ""); status != 409 || resp["code"] != "conflict" {
			t.Errorf("stale delete: %d %v", status, resp)
		}
		for path, want := range map[string]int{
			parent:                              400, // expected_version is required
			parent + "?expected_version=x":      400,
			e.base + "/nope?expected_version=3": 404,
		} {
			if status, _ := e.owner.call("DELETE", path, ""); status != want {
				t.Errorf("DELETE %s: %d", path, status)
			}
		}
		if status, _ := e.anonymous.call("DELETE", parent+"?expected_version=3", ""); status != 401 {
			t.Errorf("no session: %d", status)
		}
		if status, _ := e.outsider.call("DELETE", parent+"?expected_version=3", ""); status != 404 {
			t.Errorf("outsider: %d", status)
		}
		if status, resp := e.member.call("DELETE", parent+"?expected_version=3", ""); status != http.StatusNoContent {
			t.Fatalf("delete: %d %v", status, resp)
		}
		if n := e.count(t, "SELECT COUNT(*) FROM tasks WHERE id IN ($1, $2) AND deleted_at IS NOT NULL AND version = 4",
			f.a, f.b); n != 2 {
			t.Errorf("trashed with the parent: %d", n)
		}
		if len(e.auditRows(t, "task.deleted", f.a)) != 1 || len(e.auditRows(t, "task.deleted", f.b)) != 1 {
			t.Errorf("task.deleted audit")
		}
		// The child alone: its parent is still in the trash, so it comes back top-level.
		child := e.base + "/" + f.b.String() + "/restore"
		if status, resp := e.owner.call("POST", child, `{"expected_version":3}`); status != 409 || resp["code"] != "conflict" {
			t.Errorf("stale restore: %d %v", status, resp)
		}
		if status, resp := e.owner.call("POST", child, `{}`); status != 400 {
			t.Errorf("restore without version: %d %v", status, resp)
		}
		status, restored := e.owner.call("POST", child, `{"expected_version":4}`)
		if status != 200 || restored["parent_task_id"] != nil || restored["deleted_at"] != nil || restored["version"] != 5.0 {
			t.Fatalf("restore child: %d %v", status, restored)
		}
		if rows := e.auditRows(t, "task.parent_changed", f.b); len(rows) != 1 || jsonText(t, rows[0]) !=
			`{"from":"`+f.a.String()+`","from_project_id":"`+f.project.String()+`","to":null,"to_project_id":null}` {
			t.Errorf("parent_changed: %v", rows)
		}
		if status, _ := e.owner.call("POST", child, `{"expected_version":5}`); status != 404 {
			t.Errorf("restore of a live task: %d", status)
		}
		status, restored = e.owner.call("POST", e.base+"/"+f.a.String()+"/restore", `{"expected_version":4}`)
		if status != 200 || restored["sub_issue_count"] != 0.0 {
			t.Errorf("restore parent: %d %v", status, restored)
		}
		// Past the retention, or in a trashed project, a task cannot come back.
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now().Int64()-trashRetentionMillis-1, f.c)
		if status, _ := e.owner.call("POST", e.base+"/"+f.c.String()+"/restore", `{"expected_version":3}`); status != 404 {
			t.Errorf("expired restore: %d", status)
		}
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now(), f.d)
		exec(t, database, "UPDATE projects SET deleted_at = $1 WHERE id = $2", timestamp.Now(), f.project)
		if status, _ := e.owner.call("POST", e.base+"/"+f.d.String()+"/restore", `{"expected_version":3}`); status != 404 {
			t.Errorf("restore in a trashed project: %d", status)
		}
	})
}

// Deleting forever takes the purge permission and a task in the trash; it deletes the sub-issues trashed with
// it and the attachment blobs nothing else holds.
func TestTrashPurge(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		permanent := e.base + "/" + f.a.String() + "/permanent"
		if status, resp := e.owner.call("DELETE", permanent, ""); status != 409 || resp["code"] != "task_not_trashed" {
			t.Errorf("live purge: %d %v", status, resp)
		}
		if status, resp := e.member.call("DELETE", permanent, ""); status != 403 || resp["code"] != "task_action_forbidden" {
			t.Errorf("member purge: %d %v", status, resp)
		}
		for path, want := range map[string]int{e.base + "/nope/permanent": 404, e.base + "/" + id.New().String() + "/permanent": 404} {
			if status, _ := e.owner.call("DELETE", path, ""); status != want {
				t.Errorf("DELETE %s: %d", path, status)
			}
		}
		now := timestamp.Now()
		blob := id.New()
		exec(t, database, "INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, "+
			"quarantine_until) VALUES ($1, $2, 'abc', 3, 'blobs/abc', $3, 0)", blob, f.ws, now)
		exec(t, database, "INSERT INTO attachment_references (id, workspace_id, task_id, owner_id, blob_id, display_name, "+
			"media_type, byte_size, created_at) VALUES ($1, $2, $3, $4, $5, 'a.txt', 'text/plain', 3, $6)",
			id.New(), f.ws, f.b, f.owner, blob, now)
		if status, _ := e.owner.call("DELETE", e.base+"/"+f.a.String()+"?expected_version=3", ""); status != 204 {
			t.Fatalf("delete: %d", status)
		}
		if status, resp := e.owner.call("DELETE", permanent, ""); status != http.StatusNoContent {
			t.Fatalf("purge: %d %v", status, resp)
		}
		if n := e.count(t, "SELECT COUNT(*) FROM tasks WHERE id IN ($1, $2)", f.a, f.b); n != 0 {
			t.Errorf("purged tasks left: %d", n)
		}
		if rows := e.auditRows(t, "task.purged", f.a); len(rows) != 1 || jsonText(t, rows[0]) != `{"tasks":2}` {
			t.Errorf("task.purged: %v", rows)
		}
		if e.count(t, "SELECT COUNT(*) FROM attachment_blobs WHERE id = $1", blob) != 0 ||
			e.count(t, "SELECT COUNT(*) FROM attachment_file_deletions WHERE path = 'blobs/abc'") != 1 {
			t.Errorf("blob not purged")
		}
		// The duplicate the purged task held (b duplicated c) is released; c stays.
		if n := e.count(t, "SELECT COUNT(*) FROM tasks WHERE id = $1", f.c); n != 1 {
			t.Errorf("canonical task gone")
		}
	})
}

// Emptying the trash deletes trashed tasks and trashed projects with all their tasks, but not what is past the
// retention (the retention purge handles it).
func TestTrashEmpty(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		path := e.base + "/trash/empty"
		if status, resp := e.member.call("POST", path, ""); status != 403 || resp["code"] != "task_action_forbidden" {
			t.Errorf("member: %d %v", status, resp)
		}
		if status, _ := e.outsider.call("POST", path, ""); status != 404 {
			t.Errorf("outsider: %d", status)
		}
		now := timestamp.Now()
		other, otherStatus := id.New(), id.New()
		exec(t, database, "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at, "+
			"deleted_at) VALUES ($1, $2, 'Old', 'OLD', '#112233', $3, $4, $5)", other, f.ws, now, now, now)
		exec(t, database, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
			"position, created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $5)",
			otherStatus, f.ws, other, now, now)
		for _, title := range []string{"One", "Two"} {
			exec(t, database, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, version, "+
				"created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, 0, $7, $8)",
				id.New(), f.ws, other, otherStatus, title, f.owner, now, now)
		}
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", now, f.c)
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", now.Int64()-trashRetentionMillis-1, f.d)
		status, resp := e.owner.call("POST", path, "")
		if status != 200 || jsonText(t, resp) != `{"purged_projects":1,"purged_tasks":3}` {
			t.Fatalf("empty: %d %v", status, resp)
		}
		if e.count(t, "SELECT COUNT(*) FROM tasks WHERE id IN ($1, $2)", f.c, f.d) != 1 ||
			e.count(t, "SELECT COUNT(*) FROM projects WHERE id = $1", other) != 0 {
			t.Errorf("wrong rows purged")
		}
		if len(e.auditRows(t, "task.purged", f.c)) != 1 || len(e.auditRows(t, "project.purged", other)) != 1 {
			t.Errorf("purge audit")
		}
		status, resp = e.owner.call("POST", path, "")
		if status != 200 || jsonText(t, resp) != `{"purged_projects":0,"purged_tasks":0}` {
			t.Errorf("empty again: %d %v", status, resp)
		}
	})
}
