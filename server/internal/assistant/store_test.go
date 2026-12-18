package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

type fixture struct {
	ws, owner, member, guest id.ID
}

func setup(t *testing.T, database *db.Database) fixture {
	t.Helper()
	f := fixture{owner: testdb.User(t, database, "owner@example.com"), member: testdb.User(t, database, "member@example.com"),
		guest: testdb.User(t, database, "guest@example.com")}
	f.ws = testdb.Workspace(t, database, f.owner, "Acme")
	testdb.Member(t, database, f.ws, f.member, "member")
	testdb.Member(t, database, f.ws, f.guest, "guest")
	return f
}

func appendMessages(t *testing.T, store *Store, ws, conv id.ID, messages ...Message) []Message {
	t.Helper()
	ctx := context.Background()
	tx, err := store.db.WorkspaceTransaction(ctx, ws.String())
	if err != nil {
		t.Fatal(err)
	}
	var out []Message
	for _, m := range messages {
		saved, err := store.AppendMessage(ctx, tx, conv, m)
		if err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		out = append(out, saved)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestConversationRoundTrip(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		conv, err := store.CreateConversation(ctx, f.ws, f.owner, "New conversation")
		if err != nil {
			t.Fatal(err)
		}
		saved := appendMessages(t, store, f.ws, conv.ID,
			Message{Role: "user", Parts: json.RawMessage(`[{"type":"text","text":"hi"}]`)},
			Message{Role: "assistant", Parts: json.RawMessage(`[{"type":"text","text":"hello"}]`)})
		if saved[0].Seq != 0 || saved[1].Seq != 1 || saved[0].ID == "" || saved[0].ID == saved[1].ID {
			t.Fatalf("saved = %+v", saved)
		}
		got, messages, err := store.GetConversation(ctx, f.ws, f.owner, conv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Title != "New conversation" || len(messages) != 2 || messages[0].Role != "user" ||
			messages[1].Role != "assistant" || string(messages[1].Parts) != `[{"type":"text","text":"hello"}]` {
			t.Fatalf("conversation = %+v, messages = %+v", got, messages)
		}
		encoded, err := json.Marshal(messages[0])
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"id":"` + saved[0].ID + `","role":"user","parts":[{"type":"text","text":"hi"}]}`; string(encoded) != want {
			t.Fatalf("UIMessage JSON = %s, want %s", encoded, want)
		}
	})
}

func TestConversationsArePrivate(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		conv, err := store.CreateConversation(ctx, f.ws, f.owner, "Mine")
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.GetConversation(ctx, f.ws, f.member, conv.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("other user's get: err = %v, want ErrNotFound", err)
		}
		list, _, err := store.ListConversations(ctx, f.ws, f.member, "", 50)
		if err != nil || len(list) != 0 {
			t.Fatalf("other user's list = %v, %v", list, err)
		}
		if err := store.RenameConversation(ctx, f.ws, f.member, conv.ID, "Stolen"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("other user's rename: err = %v", err)
		}
	})
}

func TestDeletedConversationIsHidden(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		first, _ := store.CreateConversation(ctx, f.ws, f.owner, "First")
		second, _ := store.CreateConversation(ctx, f.ws, f.owner, "Second")
		if err := store.RenameConversation(ctx, f.ws, f.owner, first.ID, "First, renamed"); err != nil {
			t.Fatal(err)
		}
		if err := store.DeleteConversation(ctx, f.ws, f.owner, second.ID); err != nil {
			t.Fatal(err)
		}
		list, _, err := store.ListConversations(ctx, f.ws, f.owner, "", 50)
		if err != nil || len(list) != 1 || list[0].ID != first.ID || list[0].Title != "First, renamed" {
			t.Fatalf("list = %+v, %v", list, err)
		}
		if _, _, err := store.GetConversation(ctx, f.ws, f.owner, second.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("deleted get: err = %v", err)
		}
	})
}

func TestListConversationsPages(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		for _, title := range []string{"a", "b", "c"} {
			if _, err := store.CreateConversation(ctx, f.ws, f.owner, title); err != nil {
				t.Fatal(err)
			}
		}
		page, cursor, err := store.ListConversations(ctx, f.ws, f.owner, "", 2)
		if err != nil || len(page) != 2 || cursor == "" {
			t.Fatalf("first page = %v, %q, %v", page, cursor, err)
		}
		rest, next, err := store.ListConversations(ctx, f.ws, f.owner, cursor, 2)
		if err != nil || len(rest) != 1 || next != "" || rest[0].ID == page[0].ID || rest[0].ID == page[1].ID {
			t.Fatalf("second page = %v, %q, %v", rest, next, err)
		}
	})
}

func TestActiveRun(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		conv, _ := store.CreateConversation(ctx, f.ws, f.owner, "Runs")
		run := RunRow{ID: id.New(), ConversationID: conv.ID, WorkspaceID: f.ws, UserID: f.owner, Origin: OriginPanel,
			Status: RunRunning, ServerID: "s1", KeySource: KeyInstance, Provider: "anthropic", Model: "m"}
		tx, err := database.WorkspaceTransaction(ctx, f.ws.String())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CreateRun(ctx, tx, run); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		active, err := store.ActiveRun(ctx, conv.ID)
		if err != nil || active == nil || active.ID != run.ID || active.Status != RunRunning {
			t.Fatalf("active = %+v, %v", active, err)
		}
		run.Status, run.Steps = RunDone, 3
		tx, _ = database.WorkspaceTransaction(ctx, f.ws.String())
		if err := store.UpdateRun(ctx, tx, run); err != nil {
			t.Fatal(err)
		}
		if err := store.AddUsage(ctx, tx, UsageRow{WorkspaceID: f.ws, UserID: f.owner, RunID: run.ID, Provider: "anthropic",
			Model: "m", KeySource: KeyInstance, InputTokens: 10, OutputTokens: 5}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if active, err := store.ActiveRun(ctx, conv.ID); err != nil || active != nil {
			t.Fatalf("after done: active = %+v, %v", active, err)
		}
		got, err := store.GetRun(ctx, run.ID)
		if err != nil || got.Steps != 3 || got.Status != RunDone || got.EndedAt == 0 {
			t.Fatalf("run = %+v, %v", got, err)
		}
		// Removing a member deletes their conversations and runs; the usage stays, so the month's count stays.
		if _, err := database.Pool().ExecContext(ctx, "DELETE FROM assistant_conversations WHERE id = $1", conv.ID); err != nil {
			t.Fatal(err)
		}
		var usage int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM assistant_usage WHERE workspace_id = $1 "+
			"AND user_id = $2 AND run_id IS NULL", f.ws, f.owner).Scan(&usage); err != nil || usage != 1 {
			t.Errorf("usage rows after the conversation went: %d, %v", usage, err)
		}
	})
}

// Conversations in the trash for 30 days go for good, with their messages and runs; newer ones stay.
func TestPurgeDeletedConversations(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f, store, ctx := setup(t, database), NewStore(database), context.Background()
		convs := map[string]id.ID{}
		for _, name := range []string{"old", "recent", "kept"} {
			conv, err := store.CreateConversation(ctx, f.ws, f.owner, name)
			if err != nil {
				t.Fatal(err)
			}
			convs[name] = conv.ID
			tx, err := database.WorkspaceTransaction(ctx, f.ws.String())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.AppendMessage(ctx, tx, conv.ID, Message{Role: "user", Parts: json.RawMessage(`[]`)}); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
		}
		for _, name := range []string{"old", "recent"} {
			if err := store.DeleteConversation(ctx, f.ws, f.owner, convs[name]); err != nil {
				t.Fatal(err)
			}
		}
		const day = int64(24 * time.Hour / time.Millisecond)
		now := int64(timestamp.Now())
		if _, err := database.Pool().ExecContext(ctx, "UPDATE assistant_conversations SET deleted_at = $2 WHERE id = $1",
			convs["old"], now-31*day); err != nil {
			t.Fatal(err)
		}
		purged, err := store.PurgeDeleted(ctx, timestamp.Millis(now-30*day))
		if err != nil || purged != 1 {
			t.Fatalf("purged %d, %v", purged, err)
		}
		for name, want := range map[string]int64{"old": 0, "recent": 1, "kept": 1} {
			var conversations, messages int64
			if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM assistant_conversations WHERE id = $1",
				convs[name]).Scan(&conversations); err != nil {
				t.Fatal(err)
			}
			if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM assistant_messages WHERE conversation_id = $1",
				convs[name]).Scan(&messages); err != nil {
				t.Fatal(err)
			}
			if conversations != want || messages != want {
				t.Errorf("%s: %d conversations and %d messages, want %d", name, conversations, messages, want)
			}
		}
	})
}
