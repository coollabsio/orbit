package tasks

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func (w *subrelWorld) relationsURI(taskID id.ID) string {
	return "/api/v1/workspaces/" + w.ws.String() + "/tasks/" + taskID.String() + "/relations"
}

func (w *subrelWorld) relate(token string, from id.ID, kind string, to id.ID) (int, map[string]any) {
	w.t.Helper()
	status, body := w.call(token, "POST", w.relationsURI(from), `{"type":"`+kind+`","task_id":"`+to.String()+`"}`)
	object, _ := body.(map[string]any)
	return status, object
}

func (w *subrelWorld) relations(token string, taskID id.ID) (int, []any) {
	w.t.Helper()
	status, body := w.call(token, "GET", w.relationsURI(taskID), "")
	list, _ := body.([]any)
	return status, list
}

func TestRelationsCanBeAddedListedAndRemovedWithAuditsOnBothTasks(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		owner := testdb.Session(t, database, w.owner)
		blocker := w.mainTask("Auth token refresh", "unstarted", nil)
		blocked := w.mainTask("Login fails", "unstarted", nil)

		status, created := w.relate(owner, blocker, "blocks", blocked)
		if status != http.StatusCreated || created["type"] != "blocks" || created["direction"] != "outgoing" {
			t.Fatalf("create: %d %v", status, created)
		}
		task := created["task"].(map[string]any)
		if task["id"] != blocked.String() || task["project_id"] != w.main.String() || task["number"] != 2.0 ||
			task["title"] != "Login fails" || task["status_id"] != w.status["unstarted"].String() || task["version"] != 0.0 {
			t.Fatalf("task: %v", task)
		}
		if _, ok := created["created_at"].(string); !ok {
			t.Fatalf("created_at: %v", created["created_at"])
		}

		status, fromBlocked := w.relations(owner, blocked)
		if status != http.StatusOK || len(fromBlocked) != 1 {
			t.Fatalf("list: %d %v", status, fromBlocked)
		}
		incoming := fromBlocked[0].(map[string]any)
		if incoming["id"] != created["id"] || incoming["direction"] != "incoming" ||
			incoming["task"].(map[string]any)["id"] != blocker.String() {
			t.Fatalf("incoming: %v", incoming)
		}
		_, outgoing := w.auditMetadata("task.relation_added", blocker)
		if !mapsEqual(outgoing, map[string]any{"type": "blocks", "direction": "outgoing",
			"related_task_id": blocked.String(), "related_task_project_id": w.main.String(),
			"related_task_title": "Login fails"}) {
			t.Fatalf("blocker audit: %v", outgoing)
		}
		if _, metadata := w.auditMetadata("task.relation_added", blocked); metadata["direction"] != "incoming" ||
			metadata["related_task_title"] != "Auth token refresh" {
			t.Fatalf("blocked audit: %v", metadata)
		}

		relationURI := w.relationsURI(blocked) + "/" + created["id"].(string)
		if status, _ := w.call(owner, "DELETE", relationURI, ""); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
		if _, remaining := w.relations(owner, blocker); len(remaining) != 0 {
			t.Fatalf("remaining: %v", remaining)
		}
		if n := w.count("SELECT COUNT(*) FROM audit_events WHERE action = 'task.relation_removed'"); n != 2 {
			t.Fatalf("relation_removed rows: %d", n)
		}
		if status, _ := w.call(owner, "DELETE", relationURI, ""); status != http.StatusNotFound {
			t.Fatalf("second delete: %d", status)
		}
	})
}

func TestRelationsNormaliseBlockedByAndOrderRelatedPairs(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		owner := testdb.Session(t, database, w.owner)
		first := w.mainTask("First", "unstarted", nil)
		second := w.mainTask("Second", "unstarted", nil)
		third := w.mainTask("Third", "unstarted", nil)

		status, created := w.relate(owner, first, "blocked_by", second)
		if status != http.StatusCreated || created["type"] != "blocks" || created["direction"] != "incoming" ||
			created["task"].(map[string]any)["id"] != second.String() {
			t.Fatalf("blocked_by: %d %v", status, created)
		}
		var source, target string
		if err := database.Pool().QueryRow("SELECT task_id, related_task_id FROM task_relations WHERE id = $1",
			created["id"]).Scan(&source, &target); err != nil || source != second.String() || target != first.String() {
			t.Fatalf("stored blocked_by: %s %s %v", source, target, err)
		}

		status, related := w.relate(owner, third, "related", first)
		if status != http.StatusCreated || related["type"] != "related" || related["direction"] != "incoming" {
			t.Fatalf("related: %d %v", status, related)
		}
		if err := database.Pool().QueryRow("SELECT task_id, related_task_id FROM task_relations WHERE id = $1",
			related["id"]).Scan(&source, &target); err != nil || source != first.String() || target != third.String() {
			t.Fatalf("related pair is not ordered: %s %s %v", source, target, err)
		}
	})
}

func TestRelationsConvertExistingPairsAndRejectReversedBlocksAndDuplicates(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		owner := testdb.Session(t, database, w.owner)
		first := w.mainTask("First", "unstarted", nil)
		second := w.mainTask("Second", "unstarted", nil)
		_, created := w.relate(owner, first, "blocks", second)

		if status, problem := w.relate(owner, second, "blocks", first); status != http.StatusConflict ||
			problem["code"] != "task_conflict" {
			t.Fatalf("reversed blocks: %d %v", status, problem)
		}
		if status, again := w.relate(owner, first, "blocks", second); status != http.StatusCreated ||
			again["id"] != created["id"] {
			t.Fatalf("same relation again: %d %v", status, again)
		}
		if status, converted := w.relate(owner, second, "related", first); status != http.StatusCreated ||
			converted["type"] != "related" {
			t.Fatalf("convert: %d %v", status, converted)
		}
		if n := w.count("SELECT COUNT(*) FROM task_relations WHERE type = 'related'"); n != 1 ||
			w.count("SELECT COUNT(*) FROM task_relations") != 1 {
			t.Fatal("the blocks relation was not replaced")
		}
		if n := w.count("SELECT COUNT(*) FROM audit_events WHERE action = 'task.relation_removed'"); n != 2 {
			t.Fatalf("relation_removed rows: %d", n)
		}

		if status, problem := w.relate(owner, first, "related", first); status != http.StatusUnprocessableEntity ||
			problem["detail"] != "task_id" {
			t.Fatalf("self: %d %v", status, problem)
		}
		if status, _ := w.relate(owner, first, "duplicate", second); status != http.StatusBadRequest {
			t.Fatalf("duplicate type: %d", status)
		}

		duplicate := w.mainTask("Duplicate", "duplicate", nil)
		canonical := w.mainTask("Canonical", "unstarted", nil)
		exec(t, database, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, type, created_at) "+
			"VALUES ($1, $2, $3, $4, 'duplicate', 0)", id.New(), w.ws, duplicate, canonical)
		if status, _ := w.relate(owner, canonical, "related", duplicate); status != http.StatusConflict {
			t.Fatalf("a duplicate pair must be unmarked first: %d", status)
		}
	})
}

func TestRelationsFollowVisibilityTrashAndMembership(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		owner, member := testdb.Session(t, database, w.owner), testdb.Session(t, database, w.member)
		guest, outsider := testdb.Session(t, database, w.guest), testdb.Session(t, database, w.outsider)
		first := w.mainTask("First", "unstarted", nil)
		second := w.mainTask("Second", "unstarted", nil)
		private, privateStatus := w.project(w.ws, "PRIV", true, "unstarted")
		secret := w.task(w.ws, private, privateStatus["unstarted"], "Secret", nil)

		if status, _ := w.relate(owner, first, "related", second); status != http.StatusCreated {
			t.Fatalf("related: %d", status)
		}
		_, toSecret := w.relate(owner, first, "blocks", secret)
		// The member sees the relation to the public task only, and cannot reach the private one.
		if status, list := w.relations(member, first); status != http.StatusOK || len(list) != 1 {
			t.Fatalf("member list: %d %v", status, list)
		}
		if status, _ := w.relations(member, secret); status != http.StatusNotFound {
			t.Fatalf("member list of a private task: %d", status)
		}
		if status, problem := w.relate(member, second, "blocks", secret); status != http.StatusUnprocessableEntity ||
			problem["detail"] != "task_id" {
			t.Fatalf("member relate to a private task: %d %v", status, problem)
		}
		if status, _ := w.call(member, "DELETE", w.relationsURI(first)+"/"+toSecret["id"].(string), ""); status != http.StatusNotFound {
			t.Fatalf("member delete of a hidden relation: %d", status)
		}
		for name, token := range map[string]string{"guest": guest, "outsider": outsider} {
			if status, _ := w.relations(token, first); status != http.StatusNotFound {
				t.Fatalf("%s list: %d", name, status)
			}
			if status, _ := w.relate(token, first, "related", second); status != http.StatusNotFound {
				t.Fatalf("%s create: %d", name, status)
			}
		}
		if status, _ := w.relations("", first); status != http.StatusUnauthorized {
			t.Fatalf("no session: %d", status)
		}

		// A relation to a trashed task is hidden until the task is restored.
		exec(t, database, "UPDATE tasks SET deleted_at = 1 WHERE id = $1", second)
		if _, list := w.relations(owner, first); len(list) != 1 {
			t.Fatalf("trashed: %v", list)
		}
		if status, _ := w.relations(owner, second); status != http.StatusNotFound {
			t.Fatalf("list of a trashed task: %d", status)
		}
		exec(t, database, "UPDATE tasks SET deleted_at = NULL WHERE id = $1", second)
		if _, list := w.relations(owner, first); len(list) != 2 {
			t.Fatalf("restored: %v", list)
		}
	})
}

func TestMarkingADuplicateRepointsItsDuplicatesAndReplacesAPlainPair(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		ctx := context.Background()
		owner := testdb.Session(t, database, w.owner)
		follower := w.mainTask("Follower", "duplicate", nil)
		middle := w.mainTask("Middle", "started", nil)
		target := w.mainTask("Target", "unstarted", nil)
		exec(t, database, "INSERT INTO task_relations (id, workspace_id, task_id, related_task_id, type, "+
			"previous_status_id, created_at) VALUES ($1, $2, $3, $4, 'duplicate', $5, 0)",
			id.New(), w.ws, follower, middle, w.status["started"])
		if status, _ := w.relate(owner, middle, "blocks", target); status != http.StatusCreated {
			t.Fatalf("blocks: %d", status)
		}
		actor := relationActor{UserID: w.owner}
		mark := func(taskID, targetID id.ID) error {
			tx := w.tx()
			if err := markDuplicateInTx(ctx, tx, access.ScopeAll, w.ws, actor, taskID, w.status["started"], targetID,
				"req", timestamp.Now()); err != nil {
				_ = tx.Rollback()
				return err
			}
			return tx.Commit()
		}
		if err := mark(middle, target); err != nil {
			t.Fatal(err)
		}
		if n := w.count("SELECT COUNT(*) FROM task_relations WHERE related_task_id = $1 AND type = 'duplicate'", target); n != 2 {
			t.Fatalf("duplicates of the target: %d", n)
		}
		if n := w.count("SELECT COUNT(*) FROM task_relations WHERE type = 'blocks'"); n != 0 {
			t.Fatal("the blocks pair is left")
		}
		for action, want := range map[string]int64{"task.relation_removed": 2, "task.unmarked_duplicate": 2,
			"task.marked_duplicate": 4} {
			if n := w.count("SELECT COUNT(*) FROM audit_events WHERE action = $1", action); n != want {
				t.Fatalf("%s rows: %d, want %d", action, n, want)
			}
		}
		if err := mark(middle, target); err != nil {
			t.Fatalf("the same target again: %v", err)
		}
		other := w.mainTask("Other", "unstarted", nil)
		for name, targetID := range map[string]id.ID{"self": other, "a duplicate": middle, "missing": id.New()} {
			var invalid *InvalidError
			if err := mark(other, targetID); !errors.As(err, &invalid) || invalid.Field != "duplicate_of_id" {
				t.Fatalf("%s: %v", name, err)
			}
		}

		// Purging the target releases both duplicates to their previous (or the default) status.
		exec(t, database, "UPDATE task_relations SET previous_status_id = NULL WHERE task_id = $1", middle)
		tx := w.tx()
		if err := releaseDuplicatesInTx(ctx, tx, target.String(), timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if w.statusOf(follower) != w.status["started"] || w.statusOf(middle) != w.status["unstarted"] {
			t.Fatal("duplicates were not released")
		}
		if v := w.count("SELECT version FROM tasks WHERE id = $1", follower); v != 1 {
			t.Fatalf("follower version %d", v)
		}
	})
}

func TestDeletingADuplicateRelationUnmarksTheDuplicate(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		owner := testdb.Session(t, database, w.owner)
		task := w.mainTask("Duplicate", "started", nil)
		canonical := w.mainTask("Canonical", "unstarted", nil)
		if status, body := w.call(owner, "PATCH", "/api/v1/workspaces/"+w.ws.String()+"/tasks/"+task.String(),
			`{"expected_version":0,"duplicate_of_id":"`+canonical.String()+`"}`); status != http.StatusOK {
			t.Fatalf("mark: %d %v", status, body)
		}
		_, list := w.relations(owner, canonical)
		if len(list) != 1 {
			t.Fatalf("relations: %v", list)
		}
		relation := list[0].(map[string]any)
		if relation["type"] != "duplicate" || relation["direction"] != "incoming" ||
			relation["task"].(map[string]any)["id"] != task.String() {
			t.Fatalf("relation: %v", relation)
		}
		if status, _ := w.call(owner, "DELETE", w.relationsURI(canonical)+"/"+relation["id"].(string), ""); status != http.StatusNoContent {
			t.Fatalf("delete: %d", status)
		}
		if w.statusOf(task) != w.status["started"] || w.count("SELECT version FROM tasks WHERE id = $1", task) != 2 ||
			w.count("SELECT COUNT(*) FROM task_relations") != 0 {
			t.Fatal("the duplicate was not unmarked")
		}
		if n := w.count("SELECT COUNT(*) FROM audit_events WHERE action = 'task.updated' AND resource_id = $1", task); n != 2 {
			t.Fatalf("task.updated rows: %d", n)
		}
		if n := w.count("SELECT COUNT(*) FROM audit_events WHERE action = 'task.unmarked_duplicate'"); n != 2 {
			t.Fatalf("task.unmarked_duplicate rows: %d", n)
		}
	})
}
