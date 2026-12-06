package tasks

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A GitHub issue makes its task once, credited to the GitHub service account and labeled GitHub; later syncs
// update that task, and closing the issue completes it.
func TestIntegrationsGithubSync(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		store := NewStore(database)
		ctx := context.Background()
		issue := GithubWorkItem{Repository: "acme/app", Number: 7, ProjectID: f.project, Title: "Crash",
			Description: "Steps", Kind: "issue", State: "open"}
		taskID, err := store.SyncGithubWorkItem(ctx, f.ws, f.member, issue, "r1", timestamp.Now())
		if err != nil {
			t.Fatalf("sync: %v", err)
		}
		var account string
		if err := database.Pool().QueryRowContext(ctx, "SELECT creator_service_account_id FROM tasks WHERE id = $1 "+
			"AND status_id = $2 AND source_url = 'https://github.com/acme/app/issues/7' AND creator_id = $3",
			taskID, f.open, f.member).Scan(&account); err != nil {
			t.Fatalf("created task: %v", err)
		}
		if e.count(t, "SELECT COUNT(*) FROM service_accounts WHERE id = $1 AND name = 'GitHub'", account) != 1 ||
			e.count(t, "SELECT COUNT(*) FROM task_labels JOIN labels ON labels.id = label_id WHERE task_id = $1 "+
				"AND labels.name = 'GitHub'", taskID) != 1 {
			t.Errorf("service account or label missing")
		}
		created := e.auditRows(t, "task.created", taskID)
		if len(created) != 1 || created[0]["actor_service_account_name"] != "GitHub" {
			t.Errorf("task.created: %v", created)
		}
		if e.count(t, "SELECT COUNT(*) FROM audit_events WHERE action = 'task.created' AND resource_id = $1 "+
			"AND actor_id IS NULL", taskID) != 1 {
			t.Errorf("task.created has a user actor")
		}
		issue.Title, issue.State, issue.StateChanged = "Crash on start", "closed", true
		again, err := store.SyncGithubWorkItem(ctx, f.ws, f.member, issue, "r2", timestamp.Now())
		if err != nil || again != taskID {
			t.Fatalf("second sync: %v %v", again, err)
		}
		if e.count(t, "SELECT COUNT(*) FROM tasks WHERE id = $1 AND title = 'Crash on start' AND status_id = $2 "+
			"AND version = 1 AND completed_at IS NOT NULL", taskID, f.done) != 1 {
			t.Errorf("task not updated")
		}
		if len(e.auditRows(t, "task.updated", taskID)) != 1 || e.count(t, "SELECT COUNT(*) FROM labels WHERE "+
			"lower(name) = 'github'") != 1 || e.count(t, "SELECT COUNT(*) FROM github_issue_links WHERE "+
			"task_id = $1 AND pull_state = 'closed'", taskID) != 1 {
			t.Errorf("second sync side effects")
		}
		// The same issue in another project, or as a pull request, conflicts with its task.
		other := issue
		other.Kind = "pull_request"
		if _, err := store.SyncGithubWorkItem(ctx, f.ws, f.member, other, "r3", timestamp.Now()); !errors.Is(err, ErrIntegrationConflict) {
			t.Errorf("kind conflict: %v", err)
		}
		// A trashed task comes back with the sync.
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now(), taskID)
		if _, err := store.SyncGithubWorkItem(ctx, f.ws, f.member, issue, "r4", timestamp.Now()); err != nil {
			t.Fatalf("restore sync: %v", err)
		}
		if e.count(t, "SELECT COUNT(*) FROM tasks WHERE id = $1 AND deleted_at IS NULL", taskID) != 1 ||
			len(e.auditRows(t, "task.restored", taskID)) != 1 {
			t.Errorf("trashed task not restored")
		}
		if _, err := store.SyncGithubWorkItem(ctx, f.ws, e.outsideID, issue, "r5", timestamp.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("outsider: %v", err)
		}
	})
}

// The startup reconcile credits the GitHub service account with linked tasks made before it existed.
func TestIntegrationsReconcileGithubAttribution(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		ctx := context.Background()
		now := timestamp.Now()
		exec(t, database, "INSERT INTO github_issue_links (workspace_id, repository, issue_number, task_id) "+
			"VALUES ($1, 'acme/app', 1, $2)", f.ws, f.c)
		tx, err := database.Pool().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := audit.Record(ctx, tx, f.ws, audit.Entry{ActorID: &f.owner, Action: "task.created",
			Outcome: audit.Success, ResourceType: "task", ResourceID: &f.c, RequestID: "r",
			Metadata: map[string]any{"x": 1}, Now: now}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := NewStore(database).ReconcileGithubAttribution(ctx, now); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		var account string
		if err := database.Pool().QueryRowContext(ctx, "SELECT id FROM service_accounts WHERE workspace_id = $1 "+
			"AND name = 'GitHub'", f.ws).Scan(&account); err != nil {
			t.Fatalf("account: %v", err)
		}
		if e.count(t, "SELECT COUNT(*) FROM tasks WHERE id = $1 AND creator_service_account_id = $2", f.c, account) != 1 ||
			e.count(t, "SELECT COUNT(*) FROM tasks WHERE creator_service_account_id IS NOT NULL") != 1 {
			t.Errorf("task attribution")
		}
		rows := e.auditRows(t, "task.created", f.c)
		if len(rows) != 1 || rows[0]["x"] != 1.0 || rows[0]["actor_service_account_id"] != account ||
			rows[0]["actor_service_account_name"] != "GitHub" {
			t.Errorf("audit metadata: %v", rows)
		}
		if e.count(t, "SELECT COUNT(*) FROM audit_events WHERE resource_id = $1 AND actor_id IS NOT NULL", f.c) != 0 {
			t.Errorf("audit actor kept")
		}
	})
}

// A Discord message makes one task per event: a replay returns it, another payload conflicts, and an event whose
// task is in the trash makes a new task.
func TestIntegrationsDiscordTask(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		e := writesSetup(t, database)
		f := e.f
		store := NewStore(database)
		ctx := context.Background()
		input := DiscordTask{SourceURL: "https://discord.com/channels/1/2/3", EventID: "evt-1",
			PayloadHash: sha256.Sum256([]byte("payload")), ProjectID: f.project, Title: "From chat", Description: "Body"}
		task, created, err := store.CreateDiscordTask(ctx, f.ws, f.member, nil, input, "r1", timestamp.Now())
		if err != nil || !created || task.Title != "From chat" || task.StatusID != f.open {
			t.Fatalf("create: %v %v %+v", created, err, task)
		}
		if e.count(t, "SELECT COUNT(*) FROM task_labels JOIN labels ON labels.id = label_id WHERE task_id = $1 "+
			"AND labels.name = 'Discord' AND labels.color = '#5865F2'", task.ID) != 1 ||
			len(e.auditRows(t, "task.created", task.ID)) != 1 {
			t.Errorf("label or audit")
		}
		replay, created, err := store.CreateDiscordTask(ctx, f.ws, f.member, nil, input, "r2", timestamp.Now())
		if err != nil || created || replay.ID != task.ID {
			t.Errorf("replay: %v %v", created, err)
		}
		changed := input
		changed.PayloadHash = sha256.Sum256([]byte("other"))
		if _, _, err := store.CreateDiscordTask(ctx, f.ws, f.member, nil, changed, "r3", timestamp.Now()); !errors.Is(err, ErrIntegrationConflict) {
			t.Errorf("conflict: %v", err)
		}
		exec(t, database, "UPDATE tasks SET deleted_at = $1 WHERE id = $2", timestamp.Now(), task.ID)
		account := id.New()
		exec(t, database, "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) "+
			"VALUES ($1, $2, 'Bot', $3, $4)", account, f.ws, f.owner, timestamp.Now())
		fresh, created, err := store.CreateDiscordTask(ctx, f.ws, f.owner, &account, changed, "r4", timestamp.Now())
		if err != nil || !created || fresh.ID == task.ID {
			t.Fatalf("after trash: %v %v", created, err)
		}
		rows := e.auditRows(t, "task.created", fresh.ID)
		if len(rows) != 1 || rows[0]["actor_service_account_name"] != "Bot" ||
			e.count(t, "SELECT COUNT(*) FROM labels WHERE lower(name) = 'discord'") != 1 {
			t.Errorf("service account create: %v", rows)
		}
		disabled := id.New()
		if _, _, err := store.CreateDiscordTask(ctx, f.ws, f.owner, &disabled, input, "r5", timestamp.Now()); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown account: %v", err)
		}
	})
}
