package assistant

import (
	"context"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/identity"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

// seedAssistantData gives user one row in each per-member assistant table of ws.
func seedAssistantData(t *testing.T, database *db.Database, ws, user id.ID) {
	t.Helper()
	ctx, now := context.Background(), int64(timestamp.Now())
	conv, err := NewStore(database).CreateConversation(ctx, ws, user, "Plans")
	if err != nil {
		t.Fatal(err)
	}
	blob := id.New()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO assistant_credentials (id, workspace_id, user_id, created_at) VALUES ($1, $2, $3, $4)",
			[]any{id.New(), ws, user, now}},
		{"INSERT INTO assistant_memories (id, workspace_id, user_id, content, source, conversation_id, created_at, " +
			"updated_at) VALUES ($1, $2, $3, 'Prefers Fridays', 'assistant', $4, $5, $5)", []any{id.New(), ws, user, conv.ID, now}},
		{"INSERT INTO assistant_automations (id, workspace_id, user_id, name, instruction, cron, timezone, created_at, " +
			"updated_at) VALUES ($1, $2, $3, 'Weekly', 'Summarize', '0 9 * * 1', 'UTC', $4, $4)", []any{id.New(), ws, user, now}},
		{"INSERT INTO assistant_member_settings (workspace_id, user_id, memory_enabled, updated_at) VALUES ($1, $2, 0, $3)",
			[]any{ws, user, now}},
		{"INSERT INTO attachment_blobs (id, workspace_id, sha256, byte_size, storage_key, created_at, quarantine_until) " +
			"VALUES ($1, $2, $1, 1, $1, $3, $3)", []any{blob, ws, now}},
		{"INSERT INTO assistant_files (id, workspace_id, user_id, conversation_id, name, media_type, size, blob_id, " +
			"created_at) VALUES ($1, $2, $3, $4, 'a.txt', 'text/plain', 1, $5, $6)", []any{id.New(), ws, user, conv.ID, blob, now}},
	} {
		if _, err := database.Pool().ExecContext(ctx, statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func assistantRows(t *testing.T, database *db.Database, ws, user id.ID) int64 {
	t.Helper()
	var total int64
	for _, table := range []string{"assistant_conversations", "assistant_credentials", "assistant_memories",
		"assistant_automations", "assistant_files", "assistant_member_settings"} {
		var n int64
		if err := database.Pool().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table+
			" WHERE workspace_id = $1 AND user_id = $2", ws, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		total += n
	}
	return total
}

// leftOnlyMarked checks that user's assistant data in ws is gone but for its conversations, hidden and waiting for the
// purge (the leave or the deletion does not cascade through the history under the write lock), then purges them.
func leftOnlyMarked(t *testing.T, database *db.Database, ws, user id.ID) {
	t.Helper()
	ctx := context.Background()
	var conversations, shown int64
	if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*), COUNT(*) - COUNT(deleted_at) FROM "+
		"assistant_conversations WHERE workspace_id = $1 AND user_id = $2", ws, user).Scan(&conversations, &shown); err != nil {
		t.Fatal(err)
	}
	if n := assistantRows(t, database, ws, user); conversations != 1 || shown != 0 || n != 1 {
		t.Fatalf("conversations = %d (%d shown), rows = %d; want 1 hidden conversation only", conversations, shown, n)
	}
	before := timestamp.Millis(time.Now().Add(-30 * 24 * time.Hour).UnixMilli())
	if _, err := NewStore(database).PurgeDeleted(ctx, before); err != nil {
		t.Fatal(err)
	}
	if n := assistantRows(t, database, ws, user); n != 0 {
		t.Fatalf("rows after the purge = %d", n)
	}
}

func TestDeleteAccountRemovesAssistantData(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := setup(t, database)
		seedAssistantData(t, database, f.ws, f.member)
		seedAssistantData(t, database, f.ws, f.owner)
		if err := identity.NewStore(database).DeleteAccount(context.Background(), f.member, "req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		leftOnlyMarked(t, database, f.ws, f.member)
		if n := assistantRows(t, database, f.ws, f.owner); n != 6 {
			t.Fatalf("owner rows = %d, want 6", n)
		}
	})
}

func TestRemoveMemberRemovesAssistantDataOfThatWorkspace(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, ctx := setup(t, database), context.Background()
		other := testdb.Workspace(t, database, f.owner, "Other")
		testdb.Member(t, database, other, f.member, "member")
		seedAssistantData(t, database, f.ws, f.member)
		seedAssistantData(t, database, other, f.member)
		var (
			membership id.ID
			version    int64
		)
		if err := database.Pool().QueryRowContext(ctx, "SELECT id, version FROM memberships WHERE workspace_id = $1 "+
			"AND user_id = $2", f.ws, f.member).Scan(&membership, &version); err != nil {
			t.Fatal(err)
		}
		if err := workspaces.NewStore(database, false).RemoveMember(ctx, f.ws, membership, f.owner, uint64(version),
			"req", timestamp.Now()); err != nil {
			t.Fatal(err)
		}
		leftOnlyMarked(t, database, f.ws, f.member)
		if n := assistantRows(t, database, other, f.member); n != 6 {
			t.Fatalf("rows in the other workspace = %d, want 6", n)
		}
	})
}
