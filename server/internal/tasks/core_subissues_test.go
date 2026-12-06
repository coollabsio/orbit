package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/access"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// subrelWorld is a workspace with an owner, a member, a guest, an outsider and a public project Main whose
// statuses cover every category.
type subrelWorld struct {
	t                                  *testing.T
	db                                 *db.Database
	ws, owner, member, guest, outsider id.ID
	main                               id.ID
	status                             map[string]id.ID // Main's statuses by category
	router                             *httpx.Router
}

var subrelCategories = []string{"unstarted", "started", "completed", "cancelled", "duplicate"}

func subrelSetup(t *testing.T, database *db.Database) *subrelWorld {
	t.Helper()
	w := &subrelWorld{t: t, db: database, owner: testdb.User(t, database, "owner@example.com"),
		member: testdb.User(t, database, "member@example.com"), guest: testdb.User(t, database, "guest@example.com"),
		outsider: testdb.User(t, database, "outsider@example.com")}
	w.ws = testdb.Workspace(t, database, w.owner, "Acme")
	testdb.Member(t, database, w.ws, w.member, "member")
	testdb.Member(t, database, w.ws, w.guest, "guest")
	testdb.Workspace(t, database, w.outsider, "Elsewhere")
	w.main, w.status = w.project(w.ws, "MAIN", false, subrelCategories...)
	w.router = httpx.NewRouter()
	Register(w.router, session.NewAuthenticator(database, session.SecureCookies()), NewStore(database))
	return w
}

// project inserts a project of workspace with one status per category (position in argument order).
func (w *subrelWorld) project(workspace id.ID, key string, private bool, categories ...string) (id.ID, map[string]id.ID) {
	w.t.Helper()
	projectID, now := id.New(), timestamp.Now()
	exec(w.t, w.db, "INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, '#112233', $5, $6, $7)", projectID, workspace, key, key, boolFlag(private), now, now)
	statuses := map[string]id.ID{}
	for position, category := range categories {
		statusID := id.New()
		exec(w.t, w.db, "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, "+
			"position, created_at, updated_at) VALUES ($1, $2, $3, $4, '', '#000000', $5, $6, $7, $8)",
			statusID, workspace, projectID, key+" "+category, category, int64(position), now, now)
		statuses[category] = statusID
	}
	return projectID, statuses
}

// task inserts a live task (version 0) of project in status, under parent when it is not nil.
func (w *subrelWorld) task(workspace, project, status id.ID, title string, parent *id.ID) id.ID {
	w.t.Helper()
	taskID, now := id.New(), timestamp.Now()
	exec(w.t, w.db, "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, parent_task_id, "+
		"version, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, $8, $9)",
		taskID, workspace, project, status, title, w.owner, parent, now, now)
	return taskID
}

// mainTask is a task of Main in its category's status.
func (w *subrelWorld) mainTask(title, category string, parent *id.ID) id.ID {
	return w.task(w.ws, w.main, w.status[category], title, parent)
}

func (w *subrelWorld) tx() *sql.Tx {
	w.t.Helper()
	tx, err := w.db.ImmediateTransaction(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

// change is a caller's write of one task column, followed by the automation (as update_task_in_tx runs it).
func (w *subrelWorld) change(taskID id.ID, column string, value any, actor automationActor) []AutoClosed {
	w.t.Helper()
	ctx := context.Background()
	tx := w.tx()
	before, err := snapshotInTx(ctx, tx, taskID)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET "+column+" = $1, version = version + 1 WHERE id = $2",
		value, taskID); err != nil {
		w.t.Fatal(err)
	}
	after, err := snapshotInTx(ctx, tx, taskID)
	if err != nil {
		w.t.Fatal(err)
	}
	closed := []AutoClosed{}
	if err := runAutomationInTx(ctx, tx, actor, taskID, before, after, &closed); err != nil {
		w.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		w.t.Fatal(err)
	}
	return closed
}

func (w *subrelWorld) actor() automationActor {
	return automationActor{WorkspaceID: w.ws, ActorID: w.owner, RequestID: "req", Now: timestamp.Now()}
}

func (w *subrelWorld) statusOf(taskID id.ID) id.ID {
	w.t.Helper()
	var statusID id.ID
	if err := w.db.Pool().QueryRow("SELECT status_id FROM tasks WHERE id = $1", taskID).Scan(&statusID); err != nil {
		w.t.Fatal(err)
	}
	return statusID
}

func (w *subrelWorld) count(query string, args ...any) int64 {
	w.t.Helper()
	var n int64
	if err := w.db.Pool().QueryRow(query, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// auditMetadata is the metadata of the one audit row of action on resource.
func (w *subrelWorld) auditMetadata(action string, resource id.ID) (actorID *string, metadata map[string]any) {
	w.t.Helper()
	var text string
	if err := w.db.Pool().QueryRow("SELECT actor_id, metadata_json FROM audit_events WHERE action = $1 "+
		"AND resource_id = $2", action, resource).Scan(&actorID, &text); err != nil {
		w.t.Fatalf("audit %s of %s: %v", action, resource, err)
	}
	if err := json.Unmarshal([]byte(text), &metadata); err != nil {
		w.t.Fatal(err)
	}
	return actorID, metadata
}

// call sends a request through the task routes as token's user.
func (w *subrelWorld) call(token, method, path, body string) (int, any) {
	w.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	w.router.ServeHTTP(response, request)
	var decoded any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			w.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func subrelIDs(closed []AutoClosed) []id.ID {
	ids := []id.ID{}
	for _, c := range closed {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestSubIssueParentRejectsCyclesAndInvalidParents(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		ctx := context.Background()
		root := w.mainTask("Root", "unstarted", nil)
		child := w.mainTask("Child", "unstarted", &root)
		grandchild := w.mainTask("Grandchild", "unstarted", &child)

		trashed := w.mainTask("Trashed", "unstarted", nil)
		exec(t, database, "UPDATE tasks SET deleted_at = 1 WHERE id = $1", trashed)
		gone, goneStatus := w.project(w.ws, "GONE", false, "unstarted")
		inTrashedProject := w.task(w.ws, gone, goneStatus["unstarted"], "In trashed project", nil)
		exec(t, database, "UPDATE projects SET deleted_at = 1 WHERE id = $1", gone)
		other := testdb.Workspace(t, database, w.owner, "Other")
		otherProject, otherStatus := w.project(other, "OTH", false, "unstarted")
		elsewhere := w.task(other, otherProject, otherStatus["unstarted"], "Elsewhere", nil)
		private, privateStatus := w.project(w.ws, "PRIV", true, "unstarted")
		secret := w.task(w.ws, private, privateStatus["unstarted"], "Secret", nil)

		member := access.ScopeMember(w.member)
		for _, c := range []struct {
			name   string
			scope  access.Scope
			task   *id.ID
			parent id.ID
			want   error
		}{
			{"self", access.ScopeAll, &root, root, ErrParentCycle},
			{"own grandchild", access.ScopeAll, &root, grandchild, ErrParentCycle},
			{"own child", access.ScopeAll, &child, grandchild, ErrParentCycle},
			{"down the tree", access.ScopeAll, &grandchild, root, nil},
			{"new task", access.ScopeAll, nil, grandchild, nil},
			{"missing", access.ScopeAll, &root, id.New(), ErrParentInvalid},
			{"trashed", access.ScopeAll, &root, trashed, ErrParentInvalid},
			{"trashed project", access.ScopeAll, &root, inTrashedProject, ErrParentInvalid},
			{"other workspace", access.ScopeAll, nil, elsewhere, ErrParentInvalid},
			{"private project out of scope", member, &root, secret, ErrParentInvalid},
			{"private project in scope", access.ScopeAll, &root, secret, nil},
		} {
			tx := w.tx()
			err := validateParentInTx(ctx, tx, c.scope, w.ws, c.task, c.parent)
			_ = tx.Rollback()
			if !errors.Is(err, c.want) && !(err == nil && c.want == nil) {
				t.Errorf("%s: got %v, want %v", c.name, err, c.want)
			}
		}
	})
}

func TestSubIssueAncestorsAreRootFirstAndStopAtTheFirstHiddenOne(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		ctx := context.Background()
		root := w.mainTask("Root", "unstarted", nil)
		private, privateStatus := w.project(w.ws, "PRIV", true, "unstarted")
		middle := w.task(w.ws, private, privateStatus["unstarted"], "Middle", &root)
		leaf := w.mainTask("Leaf", "unstarted", &middle)

		titles := func(scope access.Scope, taskID id.ID) []string {
			t.Helper()
			refs, err := ancestors(ctx, database.Pool(), scope, taskID)
			if err != nil {
				t.Fatal(err)
			}
			titles := []string{}
			for _, ref := range refs {
				titles = append(titles, ref.Title)
			}
			return titles
		}
		refs, err := ancestors(ctx, database.Pool(), access.ScopeAll, leaf)
		if err != nil {
			t.Fatal(err)
		}
		want := []TaskRef{{ID: root, ProjectID: w.main, ProjectKey: "MAIN", Number: 1, Title: "Root"},
			{ID: middle, ProjectID: private, ProjectKey: "PRIV", Number: 1, Title: "Middle"}}
		if !slices.Equal(refs, want) {
			t.Fatalf("ancestors: %+v", refs)
		}
		if got := titles(access.ScopeAll, root); got == nil || len(got) != 0 {
			t.Fatalf("a root has no ancestors: %v", got)
		}
		// The member does not see the private middle task, so the walk stops at once.
		if got := titles(access.ScopeMember(w.member), leaf); len(got) != 0 {
			t.Fatalf("member: %v", got)
		}
		exec(t, database, "UPDATE tasks SET deleted_at = 1 WHERE id = $1", root)
		if got := titles(access.ScopeAll, leaf); !slices.Equal(got, []string{"Middle"}) {
			t.Fatalf("trashed root: %v", got)
		}
	})
}

func TestSubIssueClosingEveryChildClosesTheParentChain(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		grand := w.mainTask("Grand", "started", nil)
		parent := w.mainTask("Parent", "unstarted", &grand)
		first := w.mainTask("First", "unstarted", &parent)
		second := w.mainTask("Second", "unstarted", &parent)

		if closed := w.change(first, "status_id", w.status["completed"], w.actor()); len(closed) != 0 {
			t.Fatalf("one open child left: %v", closed)
		}
		closed := w.change(second, "status_id", w.status["cancelled"], w.actor())
		done := w.status["completed"]
		if !slices.Equal(closed, []AutoClosed{{ID: parent, StatusID: done}, {ID: grand, StatusID: done}}) {
			t.Fatalf("auto_closed: %v", closed)
		}
		if w.statusOf(parent) != done || w.statusOf(grand) != done {
			t.Fatal("the chain is not completed")
		}
		if v := w.count("SELECT version FROM tasks WHERE id = $1", grand); v != 1 {
			t.Fatalf("grand version %d", v)
		}
		actorID, metadata := w.auditMetadata("task.auto_closed", parent)
		wantMetadata := map[string]any{"source_task_id": second.String(), "source_project_id": w.main.String(),
			"from_status_id": w.status["unstarted"].String(), "to_status_id": done.String(), "reason": "sub_issues_done"}
		if actorID == nil || *actorID != w.owner.String() || !mapsEqual(metadata, wantMetadata) {
			t.Fatalf("parent audit: %v %v", actorID, metadata)
		}
		if _, metadata := w.auditMetadata("task.auto_closed", grand); metadata["source_task_id"] != parent.String() ||
			metadata["from_status_id"] != w.status["started"].String() {
			t.Fatalf("grand audit: %v", metadata)
		}
	})
}

func TestSubIssueParentStaysOpenWithoutACompletedChildOrWithItsSwitchOff(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		parent := w.mainTask("Parent", "unstarted", nil)
		only := w.mainTask("Only", "unstarted", &parent)
		if closed := w.change(only, "status_id", w.status["cancelled"], w.actor()); len(closed) != 0 {
			t.Fatalf("every child cancelled: %v", closed)
		}
		// cancelled -> completed is no new close, but now one child is completed.
		if closed := w.change(only, "status_id", w.status["completed"], w.actor()); !slices.Equal(subrelIDs(closed), []id.ID{parent}) {
			t.Fatalf("cancelled to completed: %v", closed)
		}

		exec(t, database, "UPDATE projects SET auto_close_parent = 0 WHERE id = $1", w.main)
		other := w.mainTask("Other", "unstarted", nil)
		child := w.mainTask("Child", "unstarted", &other)
		if closed := w.change(child, "status_id", w.status["completed"], w.actor()); len(closed) != 0 {
			t.Fatalf("auto_close_parent off: %v", closed)
		}
	})
}

func TestSubIssueMovingTasksBetweenParentsRunsRuleA(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		left := w.mainTask("Left", "unstarted", nil)
		w.mainTask("Left done", "completed", &left)
		leftOpen := w.mainTask("Left open", "unstarted", &left)
		right := w.mainTask("Right", "unstarted", nil)
		w.mainTask("Right done", "completed", &right)

		// The old parent loses its last open child.
		if closed := w.change(leftOpen, "parent_task_id", right, w.actor()); !slices.Equal(subrelIDs(closed), []id.ID{left}) {
			t.Fatalf("detach the open child: %v", closed)
		}
		// A closed task joining a parent whose children are all closed completes it.
		target := w.mainTask("Target", "unstarted", nil)
		w.mainTask("Target cancelled", "cancelled", &target)
		loose := w.mainTask("Loose", "completed", nil)
		if closed := w.change(loose, "parent_task_id", target, w.actor()); !slices.Equal(subrelIDs(closed), []id.ID{target}) {
			t.Fatalf("join closed: %v", closed)
		}
		if _, metadata := w.auditMetadata("task.auto_closed", target); metadata["source_task_id"] != loose.String() {
			t.Fatalf("source: %v", metadata)
		}
	})
}

func TestSubIssueClosingAParentClosesOpenDescendantsWithTheirOwnProjectStatuses(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		other, otherStatus := w.project(w.ws, "OTH", false, "unstarted", "cancelled", "completed")
		bare, bareStatus := w.project(w.ws, "BARE", false, "unstarted", "completed")
		gone, goneStatus := w.project(w.ws, "GONE", false, "unstarted", "cancelled")

		parent := w.mainTask("Parent", "started", nil)
		open := w.mainTask("Open", "unstarted", &parent)
		closedChild := w.mainTask("Closed", "completed", &parent)
		deep := w.task(w.ws, other, otherStatus["unstarted"], "Deep", &closedChild)
		noTarget := w.task(w.ws, bare, bareStatus["unstarted"], "No cancelled status", &parent)
		inTrash := w.task(w.ws, gone, goneStatus["unstarted"], "Trashed project", &parent)
		exec(t, database, "UPDATE projects SET deleted_at = 1 WHERE id = $1", gone)
		trashedChild := w.mainTask("Trashed child", "unstarted", &parent)
		exec(t, database, "UPDATE tasks SET deleted_at = 1 WHERE id = $1", trashedChild)

		closed := w.change(parent, "status_id", w.status["cancelled"], w.actor())
		got := subrelIDs(closed)
		slices.SortFunc(got, func(a, b id.ID) int { return strings.Compare(a.String(), b.String()) })
		if !slices.Equal(got, []id.ID{open, deep}) {
			t.Fatalf("auto_closed: %v (open %s, deep %s)", closed, open, deep)
		}
		if w.statusOf(open) != w.status["cancelled"] || w.statusOf(deep) != otherStatus["cancelled"] {
			t.Fatal("descendants moved to the wrong status")
		}
		if w.statusOf(closedChild) != w.status["completed"] || w.statusOf(noTarget) != bareStatus["unstarted"] ||
			w.statusOf(inTrash) != goneStatus["unstarted"] || w.statusOf(trashedChild) != w.status["unstarted"] {
			t.Fatal("a skipped task moved")
		}
		if _, metadata := w.auditMetadata("task.auto_closed", deep); metadata["reason"] != "parent_closed" ||
			metadata["source_task_id"] != parent.String() {
			t.Fatalf("deep audit: %v", metadata)
		}

		exec(t, database, "UPDATE projects SET auto_close_sub_issues = 0 WHERE id = $1", w.main)
		second := w.mainTask("Second", "unstarted", nil)
		w.mainTask("Second child", "unstarted", &second)
		if closed := w.change(second, "status_id", w.status["completed"], w.actor()); len(closed) != 0 {
			t.Fatalf("auto_close_sub_issues off: %v", closed)
		}
	})
}

func TestSubIssueAutomationOfAServiceAccountNamesItInsteadOfAUser(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		parent := w.mainTask("Parent", "unstarted", nil)
		child := w.mainTask("Child", "unstarted", &parent)
		account := id.New()
		actor := w.actor()
		actor.ServiceAccount = &ServiceAccount{ID: account, Name: "GitHub"}
		w.change(child, "status_id", w.status["completed"], actor)
		actorID, metadata := w.auditMetadata("task.auto_closed", parent)
		if actorID != nil || metadata["actor_service_account_id"] != account.String() ||
			metadata["actor_service_account_name"] != "GitHub" {
			t.Fatalf("audit: %v %v", actorID, metadata)
		}
	})
}

func TestSubIssueTrashedWithFollowsOnlyTheSameTrashTime(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		w := subrelSetup(t, database)
		ctx := context.Background()
		root := w.mainTask("Root", "unstarted", nil)
		with := w.mainTask("With", "unstarted", &root)
		withChild := w.mainTask("With child", "unstarted", &with)
		earlier := w.mainTask("Earlier", "unstarted", &root)
		earlierChild := w.mainTask("Earlier child", "unstarted", &earlier)
		live := w.mainTask("Live", "unstarted", &root)
		liveChild := w.mainTask("Live child", "unstarted", &live)
		exec(t, database, "UPDATE tasks SET deleted_at = 500 WHERE id IN ($1, $2)", earlier, earlierChild)
		exec(t, database, "UPDATE tasks SET deleted_at = 1000 WHERE id IN ($1, $2, $3)", root, with, withChild)

		got, err := trashedWith(ctx, database.Pool(), root, 1000)
		if err != nil || !slices.Equal(got, []id.ID{with, withChild}) {
			t.Fatalf("trashedWith: %v %v", got, err)
		}
		counts, err := trashedWithCounts(ctx, database.Pool(), []id.ID{root, earlier, live, id.New()})
		if err != nil || len(counts) != 2 || counts[root] != 2 || counts[earlier] != 1 {
			t.Fatalf("counts: %v %v", counts, err)
		}
		if counts, err := trashedWithCounts(ctx, database.Pool(), nil); err != nil || counts == nil || len(counts) != 0 {
			t.Fatalf("no roots: %v %v", counts, err)
		}
		descendants, err := liveDescendants(ctx, database.Pool(), root)
		if err != nil || !slices.Equal(descendants, []id.ID{live, liveChild}) {
			t.Fatalf("liveDescendants: %v %v", descendants, err)
		}
		tx := w.tx()
		for taskID, want := range map[id.ID]bool{root: false, live: true, id.New(): false} {
			if got, err := taskIsLiveInTx(ctx, tx, taskID); err != nil || got != want {
				t.Fatalf("taskIsLiveInTx(%s) = %v %v", taskID, got, err)
			}
		}
		if projectID, err := projectIDOfInTx(ctx, tx, &root); err != nil || projectID == nil || *projectID != w.main {
			t.Fatalf("projectIDOfInTx: %v %v", projectID, err)
		}
	})
}

func mapsEqual(a, b map[string]any) bool {
	left, _ := json.Marshal(a)
	right, _ := json.Marshal(b)
	return string(left) == string(right)
}
