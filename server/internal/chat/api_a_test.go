package chat_test

// api_a_test.go: behavior tests (sends, counters, threads, visibility,
// channels, DMs, deletes, paging, edits and read cursors).

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaces"
)

func a1Eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %#v, want %#v", what, got, want)
	}
}

// a1General is the id of the workspace's default channel, as the user lists it.
func a1General(u user) string {
	u.w.t.Helper()
	for _, c := range u.list("GET", "/chat/conversations") {
		if c["is_default"] == true {
			return c["id"].(string)
		}
	}
	u.w.t.Fatal("no default channel")
	return ""
}

// a1Counts is (unread_count, mention_count) of the user in the conversation.
func a1Counts(u user, conversation string) [2]int {
	u.w.t.Helper()
	s := u.state(conversation)
	if s == nil {
		u.w.t.Fatalf("no state for %s", conversation)
	}
	return [2]int{num(s, "unread_count"), num(s, "mention_count")}
}

// a1Thread is "following unread_replies mention_count" of the user in the thread, or "none" without a state.
func a1Thread(u user, root string) string {
	u.w.t.Helper()
	page := u.must(http.StatusOK, "GET", "/chat/threads/"+root, nil)
	s, _ := page["state"].(map[string]any)
	if s == nil {
		return "none"
	}
	return fmt.Sprintf("%v %d %d", s["following"], num(s, "unread_replies"), num(s, "mention_count"))
}

// a1Main is the ids of a page of the conversation's main list, and the page.
func a1Main(u user, conversation, query string) ([]string, map[string]any) {
	u.w.t.Helper()
	page := u.must(http.StatusOK, "GET", "/chat/conversations/"+conversation+"/messages"+query, nil)
	ids := []string{}
	for _, item := range objects(page["items"]) {
		ids = append(ids, item["id"].(string))
	}
	return ids, page
}

// a1Listed is the conversation as the user lists it, or nil.
func a1Listed(u user, conversation string) map[string]any {
	u.w.t.Helper()
	for _, c := range u.list("GET", "/chat/conversations") {
		if c["id"] == conversation {
			return c
		}
	}
	return nil
}

// a1MemberIDs is the sorted member ids of a conversation, as the user lists it.
func a1MemberIDs(u user, conversation string) []string {
	u.w.t.Helper()
	listed := a1Listed(u, conversation)
	if listed == nil {
		u.w.t.Fatalf("%s is not listed", conversation)
	}
	return a1Sorted(listed["member_ids"])
}

func a1Sorted(value any) []string {
	out := []string{}
	for _, v := range value.([]any) {
		out = append(out, v.(string))
	}
	sort.Strings(out)
	return out
}

func a1EventTypes(written map[string]any) []string {
	out := []string{}
	for _, e := range objects(written["events"]) {
		out = append(out, e["type"].(string))
	}
	return out
}

func a1Reply(u user, conversation, root, body string) string {
	u.w.t.Helper()
	return u.send(conversation, body, map[string]any{"thread_root_id": root})["id"].(string)
}

func a1Mention(u user) string { return "<@" + u.id.String() + ">" }

// a1Invite makes a member who joins by accepting an invitation, as in the app.
func a1Invite(w *world, owner user, name string) user {
	w.t.Helper()
	ctx := context.Background()
	email := name + "@example.com"
	userID := testdb.User(w.t, w.database, email)
	store := workspaces.NewStore(w.database, false)
	_, token, err := store.Invite(ctx, w.workspace, owner.id, email, policy.Member, nil, workspaces.DeliveryManual,
		"invite", timestamp.Now())
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := store.AcceptInvitation(ctx, token, userID, email, "accept", timestamp.Now()); err != nil {
		w.t.Fatal(err)
	}
	return user{w, userID, testdb.Session(w.t, w.database, userID)}
}

func TestA1SendIsUnreadForOthersAndRepeatedSendMakesOneMessage(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := a1General(owner)
		path := "/chat/conversations/" + general + "/messages"

		first := owner.must(http.StatusOK, "POST", path, map[string]any{"body": "Hello", "nonce": "same"})
		again := owner.must(http.StatusOK, "POST", path, map[string]any{"body": "Hello", "nonce": "same"})
		a1Eq(t, "repeated send id", result(again)["id"], result(first)["id"])
		a1Eq(t, "nonce", result(first)["nonce"], "same")
		// The response carries the events for the caller: the message and the caller's state.
		a1Eq(t, "events", a1EventTypes(first), []string{"message.created", "state.changed"})

		a1Eq(t, "ada counts", a1Counts(ada, general), [2]int{1, 0})
		a1Eq(t, "owner counts", a1Counts(owner, general), [2]int{0, 0})

		read := ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
		a1Eq(t, "unread after read", result(read)["unread_count"], float64(0))
		a1Eq(t, "cursor", result(read)["last_read_message_id"], result(first)["id"])
		// A second read changes nothing and sends no event.
		read = ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
		a1Eq(t, "second read events", read["events"], []any{})
		assertCountersExact(t, database, "read")
	})
}

func TestA1MentionsBroadcastsThreadsAndSystemRowsCountByTheRules(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")
		general := a1General(owner)

		// A user mention counts for that member only; `@channel` for everyone but the author.
		owner.send(general, a1Mention(ada)+" look")
		owner.send(general, "<!channel> all")
		a1Eq(t, "ada", a1Counts(ada, general), [2]int{2, 2})
		a1Eq(t, "bob", a1Counts(bob, general), [2]int{2, 1})

		// A muted conversation still counts `@user`, not `@channel`. Unmuting shows it again.
		path := "/chat/conversations/" + general + "/state"
		muted := ada.must(http.StatusOK, "PATCH", path, map[string]any{"notify": "muted"})
		a1Eq(t, "muted mentions", result(muted)["mention_count"], float64(1))
		unmuted := ada.must(http.StatusOK, "PATCH", path, map[string]any{"notify": "mentions"})
		a1Eq(t, "unmuted mentions", result(unmuted)["mention_count"], float64(2))

		// A thread reply does not change the conversation's counts; "also in channel" does.
		root := ada.send(general, "A question")["id"].(string)
		a1Eq(t, "ada after own send", a1Counts(ada, general), [2]int{0, 0})
		a1Eq(t, "bob after root", a1Counts(bob, general), [2]int{3, 1})
		a1Reply(owner, general, root, "An answer")
		a1Eq(t, "bob after reply", a1Counts(bob, general), [2]int{3, 1})
		a1Eq(t, "ada after reply", a1Counts(ada, general), [2]int{0, 0})
		owner.send(general, "For everyone", map[string]any{"thread_root_id": root, "also_in_channel": true})
		a1Eq(t, "bob after also in channel", a1Counts(bob, general), [2]int{4, 1})
		a1Eq(t, "ada after also in channel", a1Counts(ada, general), [2]int{1, 0})

		// `@channel` does nothing in a thread.
		reply := owner.send(general, "<!channel> in a thread", map[string]any{"thread_root_id": root})
		a1Eq(t, "channel mention in thread", reply["mentions"].(map[string]any)["channel"], false)
		a1Eq(t, "bob after thread broadcast", a1Counts(bob, general), [2]int{4, 1})

		// A pin makes a system row: it is in the list, it is never unread.
		owner.must(http.StatusOK, "PUT", "/chat/messages/"+root+"/pin", map[string]any{"pinned": true})
		a1Eq(t, "bob after pin", a1Counts(bob, general), [2]int{4, 1})
		_, page := a1Main(bob, general, "")
		items := objects(page["items"])
		a1Eq(t, "last row kind", items[len(items)-1]["kind"], "pin")
		pins := bob.list("GET", "/chat/conversations/"+general+"/pins")
		a1Eq(t, "pinned", pins[0]["id"], root)
		assertCountersExact(t, database, "the counting rules")
	})
}

func TestA1ThreadIsFollowedByParticipantsAndMentionedMembers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")
		cy := w.join("cy", "member")
		general := a1General(owner)

		root := ada.send(general, "Root")["id"].(string)
		a1Eq(t, "ada before replies", a1Thread(ada, root), "none")

		// The root's author follows from the first reply; the replier has read it; others do not follow, but
		// have the reply unread.
		a1Reply(bob, general, root, "First")
		a1Eq(t, "ada", a1Thread(ada, root), "true 1 0")
		a1Eq(t, "bob", a1Thread(bob, root), "true 0 0")
		a1Eq(t, "cy", a1Thread(cy, root), "false 1 0")

		// A mention in a reply makes the member follow from that reply on.
		a1Reply(bob, general, root, a1Mention(cy)+" see this")
		a1Eq(t, "cy mentioned", a1Thread(cy, root), "true 1 1")
		a1Eq(t, "ada two replies", a1Thread(ada, root), "true 2 0")

		// Reading the thread clears it; the root's summary is in the followed list.
		read := ada.must(http.StatusOK, "POST", "/chat/threads/"+root+"/read", nil)
		a1Eq(t, "read thread", result(read)["unread_replies"], float64(0))
		followed := ada.list("GET", "/chat/threads")
		rootSummary := followed[0]["root"].(map[string]any)
		a1Eq(t, "followed root", rootSummary["id"], root)
		a1Eq(t, "followed reply count", rootSummary["reply_count"], float64(2))
		a1Eq(t, "last reply author", followed[0]["last_reply"].(map[string]any)["author_id"], bob.id.String())

		// A member who stops following still has the new replies unread (Unreads shows them), and does not
		// follow again by itself.
		follow := "/chat/threads/" + root + "/follow"
		ada.must(http.StatusOK, "PUT", follow, map[string]any{"following": false})
		a1Reply(bob, general, root, "Third")
		a1Eq(t, "unfollowed", a1Thread(ada, root), "false 1 0")
		// Following again starts from now.
		ada.must(http.StatusOK, "PUT", follow, map[string]any{"following": true})
		a1Eq(t, "followed again", a1Thread(ada, root), "true 0 0")
		a1Reply(bob, general, root, "Fourth")
		a1Eq(t, "after fourth", a1Thread(ada, root), "true 1 0")

		// Thread replies never touched the conversation's counts.
		a1Eq(t, "cy conversation", a1Counts(cy, general), [2]int{1, 0})
		assertCountersExact(t, database, "the follow rules")
	})
}

func TestA1PrivateChannelsAndDmsDoNotExistForOtherMembers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")

		secret := owner.channel("Secret Plans", "private", ada)
		message := owner.send(secret, "Only for us")["id"].(string)
		if contains(bob.conversations(), secret) {
			t.Fatal("bob lists the private channel")
		}
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"GET", "/chat/conversations/" + secret + "/messages", nil},
			{"POST", "/chat/conversations/" + secret + "/messages", map[string]any{"body": "Let me in", "nonce": "x"}},
			{"POST", "/chat/conversations/" + secret + "/read", nil},
			{"POST", "/chat/conversations/" + secret + "/join", nil},
			{"GET", "/chat/conversations/" + secret + "/pins", nil},
			{"GET", "/chat/threads/" + message, nil},
			{"PATCH", "/chat/messages/" + message, map[string]any{"body": "Changed"}},
			{"DELETE", "/chat/messages/" + message, nil},
			{"PUT", "/chat/messages/" + message + "/reactions/%F0%9F%91%8D", nil},
		} {
			status, problem := bob.call(c.method, c.path, c.body)
			if status != http.StatusNotFound {
				t.Fatalf("%s %s: status %d: %v", c.method, c.path, status, problem)
			}
			a1Eq(t, c.method+" "+c.path+" code", problem.(map[string]any)["code"], "chat_not_found")
		}
		// The name is stored normalized, and a member sees the channel.
		channel := a1Listed(ada, secret)
		a1Eq(t, "name", channel["name"], "secret-plans")
		a1Eq(t, "members", len(channel["member_ids"].([]any)), 2)

		// One set of people has one DM, whoever opens it.
		open := func(u user, with ...user) map[string]any {
			ids := []string{}
			for _, m := range with {
				ids = append(ids, m.id.String())
			}
			return result(u.must(http.StatusOK, "POST", "/chat/dms", map[string]any{"user_ids": ids}))
		}
		dm := open(ada, bob)
		same := open(bob, ada)
		a1Eq(t, "same dm", same["id"], dm["id"])
		a1Eq(t, "kind", dm["kind"], "dm")
		a1Eq(t, "self_dm", dm["self_dm"], false)
		group := open(ada, bob, owner)
		if group["id"] == dm["id"] {
			t.Fatal("the group DM is the two-person DM")
		}
		dmID := dm["id"].(string)
		if status, _ := owner.call("GET", "/chat/conversations/"+dmID+"/messages", nil); status != http.StatusNotFound {
			t.Fatalf("owner reads the DM: %d", status)
		}
		// A DM counts every message, and nobody leaves it.
		ada.send(dmID, "Hi")
		a1Eq(t, "bob dm counts", a1Counts(bob, dmID), [2]int{1, 0})
		if status, problem := bob.call("POST", "/chat/conversations/"+dmID+"/leave", nil); status != http.StatusForbidden {
			t.Fatalf("leave dm: %d %v", status, problem)
		}

		// Someone who is not in the workspace gets nothing, not even for the default channel.
		outsider := user{w, id.New(), "nothing"}
		if status, _ := outsider.call("GET", "/chat/conversations", nil); status != http.StatusUnauthorized {
			t.Fatalf("outsider: %d", status)
		}
	})
}

func TestA1PublicChannelsAreReadableByAllAndWritableByMembers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")
		general := a1General(owner)
		design := ada.channel("design", "public")
		ada.send(design, "First")

		// A member from before the channel had everyone is not in it: can read, cannot write.
		cy := w.join("cy", "member")
		ids, _ := a1Main(cy, design, "")
		a1Eq(t, "cy reads", len(ids), 1)
		status, problem := cy.call("POST", "/chat/conversations/"+design+"/messages",
			map[string]any{"body": "Hi", "nonce": "x"})
		a1Eq(t, "cy writes", status, http.StatusForbidden)
		a1Eq(t, "cy writes code", problem.(map[string]any)["code"], "chat_forbidden")

		// Joining starts with everything read, and adds a system row.
		joined := cy.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/join", nil)
		a1Eq(t, "members after join", len(result(joined)["member_ids"].([]any)), 4)
		a1Eq(t, "cy counts", a1Counts(cy, design), [2]int{0, 0})
		cy.send(design, "Hi")
		a1Eq(t, "ada counts", a1Counts(ada, design), [2]int{1, 0})
		a1Eq(t, "bob counts", a1Counts(bob, design), [2]int{2, 0})

		// A duplicate name is a conflict; an empty one is invalid.
		status, problem = bob.call("POST", "/chat/conversations", map[string]any{"name": "Design", "kind": "public"})
		a1Eq(t, fmt.Sprint("duplicate ", problem), status, http.StatusConflict)
		status, _ = bob.call("POST", "/chat/conversations", map[string]any{"name": "   ", "kind": "public"})
		a1Eq(t, "empty name", status, http.StatusUnprocessableEntity)

		// Only the creator and managers edit and archive; nobody leaves or archives the default channel.
		status, _ = bob.call("PATCH", "/chat/conversations/"+design, map[string]any{"topic": "Mine now"})
		a1Eq(t, "bob edits", status, http.StatusForbidden)
		updated := owner.must(http.StatusOK, "PATCH", "/chat/conversations/"+design, map[string]any{"topic": "Screens"})
		a1Eq(t, "topic", result(updated)["topic"], "Screens")
		for _, path := range []string{"/chat/conversations/" + general + "/leave", "/chat/conversations/" + general + "/archive"} {
			status, problem := owner.call("POST", path, nil)
			a1Eq(t, fmt.Sprint(path, " ", problem), status, http.StatusForbidden)
		}

		// An archived channel is read-only and unlisted.
		ada.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/archive", nil)
		status, _ = ada.call("POST", "/chat/conversations/"+design+"/messages", map[string]any{"body": "Too late", "nonce": "y"})
		a1Eq(t, "send to archived", status, http.StatusForbidden)
		if contains(ada.conversations(), design) {
			t.Fatal("the archived channel is listed")
		}
		// The name is free again.
		bob.channel("design", "public")
		assertCountersExact(t, database, "channel changes")
	})
}

func TestA1PublicChannelHasEveryWorkspaceMemberAndNobodyLeavesIt(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		bob := w.join("bob", "member")
		general := a1General(owner)
		design := owner.channel("design", "public")
		secret := owner.channel("secret", "private", ada, bob)
		old := owner.channel("old", "public")
		ada.send(design, "Before cy")
		ada.send(secret, "Before cy")
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+old+"/archive", nil)

		// A new public channel has every workspace member; a private one only the chosen ones.
		everyone := a1Sorted([]any{owner.id.String(), ada.id.String(), bob.id.String()})
		a1Eq(t, "design members", a1MemberIDs(bob, design), everyone)
		a1Eq(t, "bob design counts", a1Counts(bob, design), [2]int{1, 0})
		a1Eq(t, "secret members", len(a1MemberIDs(ada, secret)), 3)

		// A private channel can be left.
		bob.must(http.StatusOK, "POST", "/chat/conversations/"+secret+"/leave", nil)

		// Someone who joins the workspace joins every live public channel, with everything read.
		cy := a1Invite(w, owner, "cy")
		everyone = a1Sorted([]any{owner.id.String(), ada.id.String(), bob.id.String(), cy.id.String()})
		a1Eq(t, "design members with cy", a1MemberIDs(cy, design), everyone)
		a1Eq(t, "general members with cy", a1MemberIDs(cy, general), everyone)
		a1Eq(t, "cy design counts", a1Counts(cy, design), [2]int{0, 0})
		if contains(cy.conversations(), secret) {
			t.Fatal("cy lists the private channel")
		}
		var inOld int64
		if err := database.Pool().QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM chat_members WHERE conversation_id = $1 AND user_id = $2", old, cy.id.String()).
			Scan(&inOld); err != nil {
			t.Fatal(err)
		}
		a1Eq(t, "an archived channel gets nobody new", inOld, int64(0))

		// A private channel made public gets everyone, with everything read.
		updated := owner.must(http.StatusOK, "PATCH", "/chat/conversations/"+secret, map[string]any{"kind": "public"})
		a1Eq(t, "public secret members", len(result(updated)["member_ids"].([]any)), 4)
		a1Eq(t, "bob secret counts", a1Counts(bob, secret), [2]int{0, 0})
		a1Eq(t, "cy secret counts", a1Counts(cy, secret), [2]int{0, 0})

		// Nobody leaves a public channel or is removed from it.
		for _, c := range []struct {
			u            user
			method, path string
		}{
			{bob, "POST", "/chat/conversations/" + design + "/leave"},
			{ada, "POST", "/chat/conversations/" + secret + "/leave"},
			{owner, "DELETE", "/chat/conversations/" + design + "/members/" + ada.id.String()},
		} {
			status, problem := c.u.call(c.method, c.path, nil)
			a1Eq(t, fmt.Sprint(c.method, " ", c.path, " ", problem), status, http.StatusForbidden)
			a1Eq(t, c.path+" code", problem.(map[string]any)["code"], "chat_forbidden")
		}
		a1Eq(t, "design members at the end", a1MemberIDs(ada, design), everyone)
		assertCountersExact(t, database, "public channels")
	})
}

func TestA1DmWithOnlyYourselfIsAPlaceForNotes(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, _ := newWorld(t, database)
		me := w.join("me", "member")
		notes := result(me.must(http.StatusOK, "POST", "/chat/dms", map[string]any{"user_ids": []string{}}))
		same := result(me.must(http.StatusOK, "POST", "/chat/dms", map[string]any{"user_ids": []string{me.id.String()}}))
		a1Eq(t, "same notes", same["id"], notes["id"])
		a1Eq(t, "member ids", notes["member_ids"], []any{me.id.String()})
		a1Eq(t, "self_dm", notes["self_dm"], true)
		notesID := notes["id"].(string)
		root := me.send(notesID, "A note for "+a1Mention(me))["id"].(string)
		a1Reply(me, notesID, root, "More")
		a1Eq(t, "counts", a1Counts(me, notesID), [2]int{0, 0})
		a1Eq(t, "thread", a1Thread(me, root), "true 0 0")
		var inbox int64
		if err := database.Pool().QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM notifications WHERE recipient_user_id = $1", me.id.String()).Scan(&inbox); err != nil {
			t.Fatal(err)
		}
		a1Eq(t, "inbox", inbox, int64(0))
		assertCountersExact(t, database, "notes")
	})
}

func TestA1DeletedRootWithRepliesStaysEmptyAndOtherMessagesAreRemoved(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := a1General(owner)

		root := owner.send(general, a1Mention(ada)+" root")["id"].(string)
		first := a1Reply(ada, general, root, "First")
		second := a1Reply(ada, general, root, "Second")
		plain := owner.send(general, "Plain")["id"].(string)
		a1Eq(t, "counts", a1Counts(ada, general), [2]int{2, 1})

		// Only the author and managers delete.
		status, _ := ada.call("DELETE", "/chat/messages/"+plain, nil)
		a1Eq(t, "ada deletes", status, http.StatusForbidden)

		// A message without replies is gone, and is no longer unread for anyone.
		deleted := owner.must(http.StatusOK, "DELETE", "/chat/messages/"+plain, nil)
		a1Eq(t, "delete event", objects(deleted["events"])[0]["type"], "message.deleted")
		a1Eq(t, "counts after delete", a1Counts(ada, general), [2]int{1, 1})

		// A root with replies stays, empty; its mention no longer counts.
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+root, nil)
		ids, page := a1Main(ada, general, "")
		a1Eq(t, "ids", ids, []string{root})
		item := objects(page["items"])[0]
		a1Eq(t, "deleted", item["deleted"], true)
		a1Eq(t, "body", item["body"], "")
		a1Eq(t, "reply count", item["reply_count"], float64(2))
		a1Eq(t, "counts after root delete", a1Counts(ada, general), [2]int{0, 0})
		assertCountersExact(t, database, "a deleted root")

		// The summary follows its replies; the deleted root goes with the last one.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+second, nil)
		_, page = a1Main(ada, general, "")
		item = objects(page["items"])[0]
		a1Eq(t, "reply count after second", item["reply_count"], float64(1))
		a1Eq(t, "last reply", item["last_reply"].(map[string]any)["body"], "First")
		last := ada.must(http.StatusOK, "DELETE", "/chat/messages/"+first, nil)
		gone := []string{}
		for _, e := range objects(last["events"]) {
			if e["type"] == "message.deleted" {
				gone = append(gone, e["message_id"].(string))
			}
		}
		a1Eq(t, "deleted ids", gone, []string{first, root})
		ids, _ = a1Main(ada, general, "")
		a1Eq(t, "empty list", ids, []string{})
		assertCountersExact(t, database, "the last reply")
	})
}

func TestA1MessagesPageByIDInBothDirections(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := newWorld(t, database)
		general := a1General(owner)
		var sent []string
		for index := 0; index < 120; index++ {
			sent = append(sent, owner.send(general, fmt.Sprintf("Message %d", index))["id"].(string))
		}
		// Replies are not in the main list.
		a1Reply(owner, general, sent[5], "Reply")

		newest, page := a1Main(owner, general, "")
		a1Eq(t, "newest", newest, sent[70:])
		a1Eq(t, "newest before", page["before"], sent[70])
		a1Eq(t, "newest after", page["after"], nil)

		older, page := a1Main(owner, general, "?before="+sent[70]+"&limit=100")
		a1Eq(t, "older", older, sent[:70])
		a1Eq(t, "older before", page["before"], nil)

		around, page := a1Main(owner, general, "?around="+sent[60]+"&limit=20")
		a1Eq(t, "around", around, sent[50:70])
		a1Eq(t, "around before", page["before"], sent[50])
		a1Eq(t, "around after", page["after"], sent[69])

		newer, page := a1Main(owner, general, "?after="+sent[100])
		a1Eq(t, "newer", newer, sent[101:])
		a1Eq(t, "newer after", page["after"], nil)

		status, _ := owner.call("GET", "/chat/conversations/"+general+"/messages?before="+sent[1]+"&after="+sent[2], nil)
		a1Eq(t, "before and after", status, http.StatusUnprocessableEntity)

		threads := owner.list("GET", "/chat/conversations/"+general+"/threads")
		a1Eq(t, "threads", len(threads), 1)
		a1Eq(t, "thread root", threads[0]["id"], sent[5])
	})
}

func TestA1EditsReactionsAndLimits(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := a1General(owner)
		message := owner.send(general, "Draft")["id"].(string)
		path := "/chat/messages/" + message

		// Only the author edits; an edit that adds a mention counts for the mentioned member.
		status, _ := ada.call("PATCH", path, map[string]any{"body": "Mine"})
		a1Eq(t, "ada edits", status, http.StatusForbidden)
		edited := result(owner.must(http.StatusOK, "PATCH", path, map[string]any{"body": a1Mention(ada) + " final"}))
		if edited["edited_at"] == nil {
			t.Fatal("no edited_at")
		}
		a1Eq(t, "mentioned", edited["mentions"].(map[string]any)["user_ids"].([]any)[0], ada.id.String())
		a1Eq(t, "counts with mention", a1Counts(ada, general), [2]int{1, 1})
		owner.must(http.StatusOK, "PATCH", path, map[string]any{"body": "No mention"})
		a1Eq(t, "counts without mention", a1Counts(ada, general), [2]int{1, 0})

		status, problem := owner.call("PATCH", path, map[string]any{"body": strings.Repeat("x", 20_001)})
		a1Eq(t, "too long", status, http.StatusUnprocessableEntity)
		a1Eq(t, "too long code", problem.(map[string]any)["code"], "chat_message_too_long")

		// Adding a reaction twice is one reaction; removing one that is not there is fine.
		reaction := path + "/reactions/%F0%9F%91%8D"
		ada.must(http.StatusOK, "PUT", reaction, nil)
		reacted := result(ada.must(http.StatusOK, "PUT", reaction, nil))
		a1Eq(t, "reactions", reacted["reactions"],
			[]any{map[string]any{"emoji": "👍", "user_ids": []any{ada.id.String()}}})
		owner.must(http.StatusOK, "DELETE", reaction, nil)
		removed := result(ada.must(http.StatusOK, "DELETE", reaction, nil))
		a1Eq(t, "no reactions", removed["reactions"], []any{})
		assertCountersExact(t, database, "edits")
	})
}

func TestA1LowerMessageLimitAppliesToNewSendsAndEditsOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := newWorld(t, database)
		general := a1General(owner)
		long := owner.send(general, strings.Repeat("a", 300))["id"].(string)
		if _, err := database.Pool().ExecContext(context.Background(),
			"UPDATE instance_settings SET chat_message_max_chars = 100 WHERE id = 1"); err != nil {
			t.Fatal(err)
		}

		status, problem := owner.call("POST", "/chat/conversations/"+general+"/messages",
			map[string]any{"body": strings.Repeat("b", 101), "nonce": "over"})
		a1Eq(t, "over the limit", status, http.StatusUnprocessableEntity)
		a1Eq(t, "code", problem.(map[string]any)["code"], "chat_message_too_long")
		a1Eq(t, "detail", problem.(map[string]any)["detail"], "A message can have at most 100 characters.")
		owner.send(general, strings.Repeat("b", 100))

		// The older, longer message keeps its text; an edit must fit the new limit.
		_, page := a1Main(owner, general, "")
		if !strings.Contains(fmt.Sprint(page), strings.Repeat("a", 300)) {
			t.Fatal("the long message lost its text")
		}
		status, _ = owner.call("PATCH", "/chat/messages/"+long, map[string]any{"body": strings.Repeat("a", 299)})
		a1Eq(t, "long edit", status, http.StatusUnprocessableEntity)
		owner.must(http.StatusOK, "PATCH", "/chat/messages/"+long, map[string]any{"body": "short"})
	})
}

func TestA1MessageKeepsNoEmptyLinesAtItsStartAndEnd(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := newWorld(t, database)
		general := a1General(owner)

		// Like Discord: the lines between the text stay, the ones around it go (on a send and an edit).
		sent := owner.send(general, "\n\n  hello\n\nthere \n\n")
		a1Eq(t, "sent body", sent["body"], "hello\n\nthere")
		edited := result(owner.must(http.StatusOK, "PATCH", "/chat/messages/"+sent["id"].(string),
			map[string]any{"body": "\nedited\n\n"}))
		a1Eq(t, "edited body", edited["body"], "edited")

		// Only empty lines is an empty message.
		status, _ := owner.call("POST", "/chat/conversations/"+general+"/messages",
			map[string]any{"body": "\n \n", "nonce": "blank"})
		a1Eq(t, "blank", status, http.StatusUnprocessableEntity)
	})
}

func TestA1MarkUnreadReadAllAndRestoreMoveTheCursors(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := a1General(owner)
		design := owner.channel("design", "public", ada)

		first := owner.send(general, "One")["id"].(string)
		second := owner.send(general, a1Mention(ada)+" two")["id"].(string)
		owner.send(general, "Three")
		owner.send(design, "Sketch")
		root := ada.send(design, "Root")["id"].(string)
		a1Reply(owner, design, root, "Reply")
		ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
		a1Eq(t, "read", a1Counts(ada, general), [2]int{0, 0})

		// "Mark as unread" puts the cursor before the message and counts from there.
		unread := result(ada.must(http.StatusOK, "POST", "/chat/messages/"+second+"/unread", nil))
		a1Eq(t, "cursor", unread["last_read_message_id"], first)
		a1Eq(t, "unread", unread["unread_count"], float64(2))
		a1Eq(t, "mentions", unread["mention_count"], float64(1))
		assertCountersExact(t, database, "mark unread")

		// "Mark all as read" returns what it changed; restoring puts it back.
		all := result(ada.must(http.StatusOK, "POST", "/chat/read-all", nil))
		a1Eq(t, "changed states", len(all["states"].([]any)), 1)
		a1Eq(t, "changed threads", len(all["threads"].([]any)), 1)
		a1Eq(t, "read all", a1Counts(ada, general), [2]int{0, 0})
		for _, thread := range ada.list("GET", "/chat/threads") {
			a1Eq(t, "thread after read all", thread["state"].(map[string]any)["unread_replies"], float64(0))
		}
		assertCountersExact(t, database, "read all")

		pick := func(list any, keys ...string) []map[string]any {
			out := []map[string]any{}
			for _, s := range objects(list) {
				out = append(out, map[string]any{keys[0]: s[keys[0]], keys[1]: s[keys[1]]})
			}
			return out
		}
		ada.must(http.StatusOK, "POST", "/chat/read-restore", map[string]any{
			"states":  pick(all["states"], "conversation_id", "last_read_message_id"),
			"threads": pick(all["threads"], "root_id", "last_read_reply_id"),
		})
		a1Eq(t, "restored", a1Counts(ada, general), [2]int{2, 1})
		followed := ada.list("GET", "/chat/threads")
		a1Eq(t, "restored thread", followed[0]["state"].(map[string]any)["unread_replies"], float64(1))
		assertCountersExact(t, database, "restore")
	})
}
