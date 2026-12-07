package workspaces_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func testRateLimits() config.RateLimitConfig { return config.Default().RateLimits }

func nowMillis() timestamp.Millis { return timestamp.Now() }

func errorsAs[T any](err error, target *T) bool { return errors.As(err, target) }

const day = int64(24 * 60 * 60 * 1000)

func (e *env) auditEvent(action, requestID string, occurredAt int64) {
	e.t.Helper()
	e.exec("INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, request_id, "+
		"metadata_json, occurred_at) VALUES ($1, NULL, NULL, $2, 'success', 'installation', $3, '{}', $4)",
		id.New(), action, requestID, occurredAt)
}

func hasEvent(items []any, action, outcome string) bool {
	for _, item := range items {
		event := item.(map[string]any)
		if event["action"] == action && event["outcome"] == outcome {
			return true
		}
	}
	return false
}

// The account suspension route is the admin package's, so account.suspension_denied is not checked here.
func TestFailedSecurityActionsAreAuditedAndGlobalAuditIsAdminOnly(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		outsider := e.person("audit-outsider@example.com")
		invitation := e.invite(e.owner, "audit-recipient@example.com", "member")
		if mismatch := accept(outsider, invitation); mismatch.status != http.StatusForbidden {
			t.Fatalf("mismatch: %d", mismatch.status)
		}
		e.inviteAndAccept(e.owner, "audit-outsider@example.com", "member", outsider)
		if denied := outsider.do("DELETE", e.base+"?expected_version=0", nil); denied.status != http.StatusForbidden {
			t.Fatalf("member delete: %d %s", denied.status, denied.raw)
		}
		ownerInvite := e.owner.do("POST", e.base+"/invitations",
			map[string]any{"email": "owner-role@example.com", "role": "owner", "delivery": "manual"})
		if ownerInvite.status != http.StatusForbidden {
			t.Fatalf("owner invite: %d %s", ownerInvite.status, ownerInvite.raw)
		}
		forbidden := outsider.do("GET", "/api/v1/admin/audit", nil)
		if forbidden.status != http.StatusForbidden {
			t.Fatalf("outsider global audit: %d %s", forbidden.status, forbidden.raw)
		}
		global := e.owner.do("GET", "/api/v1/admin/audit", nil)
		if global.status != http.StatusOK {
			t.Fatalf("global audit: %d %s", global.status, global.raw)
		}
		items := global.obj(t)["items"].([]any)
		for _, action := range []string{"invitation.accept_failed", "workspace.delete_denied", "invitation.create_denied"} {
			if !hasEvent(items, action, "failure") {
				t.Fatalf("no failed %s in %s", action, global.raw)
			}
		}
		export := e.owner.do("GET", "/api/v1/admin/audit/export", nil)
		if export.status != http.StatusOK || export.header.Get("Content-Type") != "text/csv; charset=utf-8" {
			t.Fatalf("export: %d %v", export.status, export.header)
		}
		if denied := outsider.do("GET", "/api/v1/admin/audit/export", nil); denied.status != http.StatusForbidden {
			t.Fatalf("outsider export: %d", denied.status)
		}
	})
}

func TestGlobalAuditExportFollowsEveryCursorPage(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		now := timestamp.Now().Int64()
		for index := range 125 {
			e.auditEvent("export.test", "export", now+int64(index))
		}
		export := e.owner.do("GET", "/api/v1/admin/audit/export?action=export.test&limit=17", nil)
		if export.status != http.StatusOK {
			t.Fatalf("export: %d %s", export.status, export.raw)
		}
		lines := strings.Count(strings.TrimSuffix(string(export.raw), "\n"), "\n") + 1
		if lines-1 != 125 {
			t.Fatalf("rows: %d", lines-1)
		}
	})
}

// The export sends its status and first page before it reads the next one, so a later page that fails ends the
// stream instead of turning the response into an error.
func TestGlobalAuditExportReturnsBeforeReadingLaterPages(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		now := timestamp.Now().Int64()
		for index := range 100 {
			e.auditEvent("stream.test", "stream", now+int64(index))
		}
		e.exec("INSERT INTO audit_events (id, action, outcome, resource_type, request_id, metadata_json, occurred_at) "+
			"VALUES ('00000000-0000-0000-0000-000000000000', 'stream.test', 'success', 'installation', 'corrupt-tail', '{}', $1)",
			now-1)
		server := httptest.NewServer(e.router)
		defer server.Close()
		request, _ := http.NewRequest("GET", server.URL+"/api/v1/admin/audit/export?action=stream.test&limit=100", nil)
		request.Header.Set("Authorization", "Bearer "+e.owner.token)
		client := http.Client{Timeout: 30 * time.Second}
		got, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer got.Body.Close()
		if got.StatusCode != http.StatusOK || got.Header.Get("Content-Type") != "text/csv; charset=utf-8" {
			t.Fatalf("export: %d %v", got.StatusCode, got.Header)
		}
	})
}

func TestOwnerConstraintAndRetentionBoundWorkspaceTrash(t *testing.T) {
	testdb.EachBackendNamed(t, "go_d2_", func(t *testing.T, database *db.Database) {
		e := newEnv(t, database)
		ctx := context.Background()
		pool := database.Pool()
		ownerMembership := e.scalarString("SELECT owner_membership_id FROM workspaces WHERE id = $1", e.workspace)
		// The schema keeps the owner: their membership, its role and their account cannot go.
		if _, err := pool.ExecContext(ctx, "DELETE FROM memberships WHERE id = $1", ownerMembership); err == nil {
			t.Fatal("deleted the owner membership")
		}
		if _, err := pool.ExecContext(ctx, "UPDATE memberships SET role = 'admin' WHERE id = $1", ownerMembership); err == nil {
			t.Fatal("demoted the owner membership")
		}
		if _, err := pool.ExecContext(ctx, "DELETE FROM users WHERE id = $1", e.owner.userID); err == nil {
			t.Fatal("deleted the owner account")
		}

		if deleted := e.owner.do("DELETE", e.base+"?expected_version=0", nil); deleted.status != http.StatusNoContent {
			t.Fatalf("delete: %d %s", deleted.status, deleted.raw)
		}
		old := timestamp.Now().Int64() - 31*day
		e.exec("UPDATE workspaces SET deleted_at = $1 WHERE id = $2", old, e.workspace)
		blobID := id.New()
		e.exec("INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) "+
			"VALUES ($1, $2, 'purge-sha', 1, $3, $4, $5)", blobID, e.workspace, "blobs/"+e.workspace+"/purge", old, old)
		e.exec("INSERT INTO attachment_references (id, workspace_id, task_id, owner_id, blob_id, display_name, media_type, "+
			"byte_size, created_at) VALUES ($1, $2, $3, $4, $5, 'purge.txt', 'text/plain', 1, $6)",
			id.New(), e.workspace, id.New(), ownerMembership, blobID, old)
		e.exec("INSERT INTO pending_uploads (id, workspace_id, user_id, temporary_path, original_name, media_type, byte_size, "+
			"state, created_at, expires_at) VALUES ($1, $2, $3, '/tmp/orbit-go-d2-upload-purge', 'pending.txt', 'text/plain', 1, "+
			"'staged', $4, $5)", id.New(), e.workspace, e.owner.userID, old, old)

		// Past the 30 days of the trash, it is no longer listed or restorable.
		if trash := e.owner.do("GET", "/api/v1/workspaces/trash", nil).arr(t); len(trash) != 0 {
			t.Fatalf("trash: %v", trash)
		}
		if restore := e.owner.do("POST", e.base+"/restore", map[string]any{"expected_version": 1}); restore.status != http.StatusNotFound {
			t.Fatalf("restore: %d %s", restore.status, restore.raw)
		}

		e.auditEvent("old.event", "old", timestamp.Now().Int64()-366*day)
		summary, err := e.store.PurgeRetention(ctx, timestamp.Now())
		if err != nil {
			t.Fatal(err)
		}
		if summary.WorkspacesPurged != 1 || summary.AuditEventsPurged != 1 {
			t.Fatalf("summary: %+v", summary)
		}
		var workspacesPurged, auditPurged int64
		if err := pool.QueryRowContext(ctx, "SELECT workspaces_purged, audit_events_purged FROM maintenance_summaries "+
			"ORDER BY occurred_at DESC LIMIT 1").Scan(&workspacesPurged, &auditPurged); err != nil {
			t.Fatal(err)
		}
		if workspacesPurged != 1 || auditPurged != 1 {
			t.Fatalf("durable summary: %d %d", workspacesPurged, auditPurged)
		}
		for _, table := range []string{"workspaces", "attachment_references", "attachment_blobs", "pending_uploads"} {
			if n := e.count("SELECT COUNT(*) FROM " + table); n != 0 {
				t.Fatalf("%s was not purged: %d", table, n)
			}
		}
		// The files are deleted after the commit, from the queue (Retention.Run with a blob store).
		if queued := e.count("SELECT COUNT(*) FROM attachment_file_deletions"); queued != 2 {
			t.Fatalf("queued file deletions: %d", queued)
		}
	})
}

func (e *env) scalarString(query string, args ...any) string {
	e.t.Helper()
	var value string
	if err := e.database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		e.t.Fatal(err)
	}
	return value
}
