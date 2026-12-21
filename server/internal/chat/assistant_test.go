package chat_test

// assistant_test.go: the Orbit assistant in chat: its DM, its messages and the hook that asks it.

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func TestOpenOrbitDmIsPrivateToTheMember(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me, other := w.join("me", "member"), w.join("other", "member")
		dm := result(me.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))
		again := result(me.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))
		a1Eq(t, "same dm", again["id"], dm["id"])
		a1Eq(t, "kind", dm["kind"], "dm")
		a1Eq(t, "assistant", dm["assistant"], true)
		a1Eq(t, "not notes", dm["self_dm"], false)
		a1Eq(t, "members", dm["member_ids"], []any{me.id.String()})
		notes := result(me.must(http.StatusOK, "POST", "/chat/dms", map[string]any{"user_ids": []string{}}))
		if notes["id"] == dm["id"] || notes["assistant"] != false {
			t.Fatalf("the notes DM is not the Orbit DM: %v", notes)
		}
		theirs := result(other.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))
		if theirs["id"] == dm["id"] {
			t.Fatal("each member has an own Orbit DM")
		}
		for _, conversation := range other.conversations() {
			if conversation == dm["id"] {
				t.Fatal("another member sees my Orbit DM")
			}
		}
	})
}

func TestPostAsAssistantInThread(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me, outsider := w.join("me", "member"), w.join("outsider", "member")
		channel := me.channel("plans", "private")
		root := me.send(channel, "<!orbit> what is due?")["id"].(string)
		store := chat.NewStore(database)
		ctx := context.Background()
		post := chat.AssistantPost{WorkspaceID: w.workspace, ConversationID: id.MustParse(channel),
			ThreadRootID: new(id.MustParse(root)), AskerID: me.id, Body: "Two tasks are due."}
		written, err := chat.Publish(ctx, store, w.workspace, me.id, func(ctx context.Context) (*chat.Written[chat.MessageRecord], error) {
			return store.PostAsAssistant(ctx, post)
		})
		if err != nil {
			t.Fatal(err)
		}
		reply := written.Value
		if reply.Bot == nil || reply.Bot.Kind != chat.BotAssistant || reply.Bot.WebhookID != nil || reply.Bot.Name != "Orbit" {
			t.Fatalf("bot: %+v", reply.Bot)
		}
		a1Eq(t, "author is the asker", reply.AuthorID, me.id)
		a1Eq(t, "in the thread", reply.ThreadRootID.String(), root)
		thread := me.must(http.StatusOK, "GET", "/chat/threads/"+root, nil)
		replies := objects(thread["items"])
		bot := replies[len(replies)-1]["bot"].(map[string]any)
		a1Eq(t, "bot kind", bot["kind"], "assistant")
		a1Eq(t, "no webhook", bot["webhook_id"], nil)
		// The root's preview of its newest reply says Orbit wrote it, so it shows Orbit's mark.
		var preview map[string]any
		for _, m := range objects(me.must(http.StatusOK, "GET", "/chat/conversations/"+channel+"/messages", nil)["items"]) {
			if m["id"] == root {
				preview, _ = m["last_reply"].(map[string]any)
			}
		}
		if preview == nil {
			t.Fatal("the root has no reply preview")
		}
		a1Eq(t, "preview bot kind", preview["bot_kind"], "assistant")
		// The asker must still be able to write there.
		post.AskerID = outsider.id
		if _, err := store.PostAsAssistant(ctx, post); !errors.Is(err, chat.ErrNotFound) {
			t.Fatalf("an asker outside the channel: %v", err)
		}
	})
}

// asked records the calls of chat.AssistantAsked.
type asked struct {
	mu    sync.Mutex
	calls []string
}

func listenAsked(t *testing.T) *asked {
	a := &asked{}
	previous := chat.AssistantAsked
	chat.AssistantAsked = func(_ *db.Database, _ id.ID, message *chat.MessageRecord, orbitDm bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		kind := "mention"
		if orbitDm {
			kind = "dm"
		}
		a.calls = append(a.calls, kind+":"+message.Body)
	}
	t.Cleanup(func() { chat.AssistantAsked = previous })
	return a
}

func TestAssistantHookOnlyForOrbit(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me, other := w.join("me", "member"), w.join("other", "member")
		calls := listenAsked(t)
		channel := me.channel("plans", "public")
		me.send(channel, "no assistant here")
		me.send(channel, "<!orbit> summarize this")
		me.send(me.dm(other), "plain DM")
		orbit := result(me.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))["id"].(string)
		me.send(orbit, "hello")
		calls.mu.Lock()
		defer calls.mu.Unlock()
		a1Eq(t, "calls", calls.calls, []string{"mention:<!orbit> summarize this", "dm:hello"})
	})
}

func TestAssistantNoticeIsOnlyForTheAsker(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me := w.join("me", "member")
		channel := me.channel("plans", "public")
		store := chat.NewStore(database)
		written, err := store.AssistantNotice(context.Background(), w.workspace, id.MustParse(channel), nil, me.id,
			"The assistant is off in this workspace.")
		if err != nil {
			t.Fatal(err)
		}
		if written.Value.Bot == nil || written.Value.Bot.Kind != chat.BotAssistant {
			t.Fatalf("notice: %+v", written.Value)
		}
		if len(written.Events) != 1 {
			t.Fatalf("events: %+v", written.Events)
		}
		page := me.must(http.StatusOK, "GET", "/chat/conversations/"+channel+"/messages", nil)
		for _, m := range objects(page["items"]) {
			if m["bot"] != nil {
				t.Fatal("a notice is not stored")
			}
		}
	})
}

// Orbit's answer is unread for its asker, as a reply of someone else: when it arrives, and when the counts are read
// again from the messages (mark as unread, the Unreads list).
func TestAssistantAnswerIsUnreadForTheAsker(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me := w.join("me", "member")
		store := chat.NewStore(database)
		ctx := context.Background()
		answer := func(conversation string, root *id.ID) string {
			t.Helper()
			written, err := chat.Publish(ctx, store, w.workspace, chat.AssistantSenderID,
				func(ctx context.Context) (*chat.Written[chat.MessageRecord], error) {
					return store.PostAsAssistant(ctx, chat.AssistantPost{WorkspaceID: w.workspace,
						ConversationID: id.MustParse(conversation), ThreadRootID: root, AskerID: me.id, Body: "Two tasks are due."})
				})
			if err != nil {
				t.Fatal(err)
			}
			return written.Value.ID.String()
		}

		dm := result(me.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))["id"].(string)
		me.send(dm, "What is due?")
		reply := answer(dm, nil)
		a1Eq(t, "unread answer", a1Counts(me, dm), [2]int{1, 0})
		marked := result(me.must(http.StatusOK, "POST", "/chat/messages/"+reply+"/unread", nil))
		a1Eq(t, "unread after mark unread", marked["unread_count"], float64(1))
		assertCountersExact(t, database, "answer in the Orbit DM")

		channel := me.channel("plans", "private")
		root := me.send(channel, "<!orbit> what is due?")["id"].(string)
		answer(channel, new(id.MustParse(root)))
		unread, _ := a2UnreadOf(me)
		a1Eq(t, "unread thread", unread, []string{"<!orbit> what is due? 1 true"})
		assertCountersExact(t, database, "answer in a thread")
	})
}

// The asker deletes Orbit's answer to them, as their own message, in their Orbit DM and in a channel; another
// member does not.
func TestAskerDeletesOrbitsAnswer(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me, other := w.join("me", "member"), w.join("other", "member")
		store := chat.NewStore(database)
		ctx := context.Background()
		answer := func(conversation string, root *id.ID) string {
			t.Helper()
			written, err := chat.Publish(ctx, store, w.workspace, chat.AssistantSenderID,
				func(ctx context.Context) (*chat.Written[chat.MessageRecord], error) {
					return store.PostAsAssistant(ctx, chat.AssistantPost{WorkspaceID: w.workspace,
						ConversationID: id.MustParse(conversation), ThreadRootID: root, AskerID: me.id, Body: "Two tasks are due."})
				})
			if err != nil {
				t.Fatal(err)
			}
			return written.Value.ID.String()
		}
		dm := result(me.must(http.StatusOK, "POST", "/chat/dms/orbit", nil))["id"].(string)
		me.send(dm, "What is due?")
		me.must(http.StatusOK, "DELETE", "/chat/messages/"+answer(dm, nil), nil)

		channel := me.channel("plans", "public", other)
		root := me.send(channel, "<!orbit> what is due?")["id"].(string)
		reply := answer(channel, new(id.MustParse(root)))
		other.must(http.StatusForbidden, "DELETE", "/chat/messages/"+reply, nil)
		me.must(http.StatusOK, "DELETE", "/chat/messages/"+reply, nil)
	})
}

// Orbit's answer names people without notifying them: the model wrote it, and text it read could ask it to ping
// the whole channel.
func TestOrbitsAnswerNotifiesNoOneItNames(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me, other := w.join("me", "member"), w.join("other", "member")
		store := chat.NewStore(database)
		ctx := context.Background()
		channel := me.channel("plans", "public", other)
		root := me.send(channel, "<!orbit> who reviews?")["id"].(string)
		written, err := chat.Publish(ctx, store, w.workspace, chat.AssistantSenderID,
			func(ctx context.Context) (*chat.Written[chat.MessageRecord], error) {
				return store.PostAsAssistant(ctx, chat.AssistantPost{WorkspaceID: w.workspace, ConversationID: id.MustParse(channel),
					ThreadRootID: new(id.MustParse(root)), AskerID: me.id, Body: "<@" + other.id.String() + "> reviews it."})
			})
		if err != nil {
			t.Fatal(err)
		}
		var rows int
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM chat_message_mentions WHERE message_id = $1",
			written.Value.ID).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		a1Eq(t, "mention rows", rows, 0)
		assertCountersExact(t, database, "an answer that names a member")
	})
}
