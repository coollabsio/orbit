package chat_test

// api_b_test.go: behavior tests (unread threads, categories, counters,
// search, the mention inbox, left and archived channels, DMs after a return, quotes, forwards and guests).

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// a2At walks a decoded JSON value by object keys and array indexes; nil when a step is missing.
func a2At(value any, path ...any) any {
	for _, step := range path {
		switch key := step.(type) {
		case string:
			object, ok := value.(map[string]any)
			if !ok {
				return nil
			}
			value = object[key]
		case int:
			list, ok := value.([]any)
			if !ok || key >= len(list) {
				return nil
			}
			value = list[key]
		}
	}
	return value
}

// a2General is the id of the workspace's default channel.
func a2General(u user) string {
	u.w.t.Helper()
	for _, c := range u.list("GET", "/chat/conversations") {
		if c["is_default"] == true {
			return c["id"].(string)
		}
	}
	u.w.t.Fatal("every workspace has a default channel")
	return ""
}

// a2Counts is (unread_count, mention_count) of the caller in the conversation.
func a2Counts(u user, conversation string) [2]int {
	u.w.t.Helper()
	s := u.state(conversation)
	if s == nil {
		u.w.t.Fatalf("no state for %s", conversation)
	}
	return [2]int{num(s, "unread_count"), num(s, "mention_count")}
}

// a2ThreadState is (following, unread_replies, mention_count) of the caller in the thread; nil without a state.
type a2ThreadState struct {
	following bool
	unread    int
	mentions  int
}

func a2Thread(u user, root string) *a2ThreadState {
	u.w.t.Helper()
	page := u.must(http.StatusOK, "GET", "/chat/threads/"+root, nil)
	state, _ := page["state"].(map[string]any)
	if state == nil {
		return nil
	}
	return &a2ThreadState{state["following"].(bool), num(state, "unread_replies"), num(state, "mention_count")}
}

// a2UnreadOf is "root body, unread replies, following" of each item of the Unreads list of the caller.
func a2UnreadOf(u user) ([]string, []map[string]any) {
	u.w.t.Helper()
	list := u.list("GET", "/chat/unread-threads")
	var out []string
	for _, thread := range list {
		state := thread["state"].(map[string]any)
		out = append(out, fmt.Sprintf("%v %d %v", a2At(thread, "root", "body"), num(state, "unread_replies"), state["following"]))
	}
	return out, list
}

// a2RestoreBody is the cursors of a read-all result, in the shape that read-restore takes (restore_body).
func a2RestoreBody(written map[string]any) map[string]any {
	pick := func(list any, keys [2]string) []map[string]any {
		out := []map[string]any{}
		for _, item := range list.([]any) {
			state := item.(map[string]any)
			out = append(out, map[string]any{keys[0]: state[keys[0]], keys[1]: state[keys[1]]})
		}
		return out
	}
	r := result(written)
	return map[string]any{
		"states":  pick(r["states"], [2]string{"conversation_id", "last_read_message_id"}),
		"threads": pick(r["threads"], [2]string{"root_id", "last_read_reply_id"}),
	}
}

// a2Scalar is the single integer that query returns.
func a2Scalar(t *testing.T, database *db.Database, query string, args ...any) int64 {
	t.Helper()
	var value int64
	if err := database.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func a2Exec(t *testing.T, database *db.Database, query string, args ...any) {
	t.Helper()
	if _, err := database.Pool().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// a2Forward forwards message into conversation with a fresh nonce.
func a2Forward(u user, message, conversation string) (int, map[string]any) {
	u.w.t.Helper()
	nonces++
	status, body := u.call("POST", "/chat/messages/"+message+"/forward",
		map[string]any{"conversation_id": conversation, "nonce": fmt.Sprintf("n%d", nonces)})
	object, _ := body.(map[string]any)
	return status, object
}

// a2MainIDs is the ids of a page of the main list, and the page.
func a2MainIDs(u user, conversation string) ([]string, map[string]any) {
	u.w.t.Helper()
	page := u.must(http.StatusOK, "GET", "/chat/conversations/"+conversation+"/messages", nil)
	var ids []string
	for _, item := range page["items"].([]any) {
		ids = append(ids, item.(map[string]any)["id"].(string))
	}
	return ids, page
}

// a2Listed is the message id of a page of messages.
func a2Listed(t *testing.T, page map[string]any, messageID string) map[string]any {
	t.Helper()
	for _, item := range page["items"].([]any) {
		if message := item.(map[string]any); message["id"] == messageID {
			return message
		}
	}
	t.Fatalf("%s is not listed", messageID)
	return nil
}

// a2MemberIDs is the member ids of a conversation, as the caller lists it.
func a2MemberIDs(u user, conversation string) []string {
	u.w.t.Helper()
	for _, c := range u.list("GET", "/chat/conversations") {
		if c["id"] == conversation {
			var ids []string
			for _, memberID := range c["member_ids"].([]any) {
				ids = append(ids, memberID.(string))
			}
			return ids
		}
	}
	u.w.t.Fatalf("%s is not listed", conversation)
	return nil
}

// a2Equal fails the test unless got and want are deeply equal.
func a2Equal(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: got %#v, want %#v", what, got, want)
	}
}

func a2Status(t *testing.T, what string, status, want int, body any) {
	t.Helper()
	if status != want {
		t.Fatalf("%s: status %d, want %d: %v", what, status, want, body)
	}
}

func a2Code(t *testing.T, what string, body any, want string) {
	t.Helper()
	if code := a2At(body, "code"); code != want {
		t.Fatalf("%s: code %v, want %s: %v", what, code, want, body)
	}
}

func TestA2UnreadThreadsIncludeThreadsTheMemberDoesNotFollow(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob, cy := w.join("ada", "member"), w.join("bob", "member"), w.join("cy", "member")
		general := a2General(owner)
		reply := func(u user, root, body string) string {
			return u.send(general, body, map[string]any{"thread_root_id": root})["id"].(string)
		}

		// cy follows nothing, but the replies after it joined are unread for it: in its state of the thread (so
		// opening the thread reads it) and in the Unreads list. The Threads list stays for followed threads.
		root := ada.send(general, "Root")["id"].(string)
		reply(bob, root, "First")
		reply(bob, root, "Second")
		a2Equal(t, "cy's thread", a2Thread(cy, root), &a2ThreadState{false, 2, 0})
		unread, list := a2UnreadOf(cy)
		a2Equal(t, "cy's unreads", unread, []string{"Root 2 false"})
		a2Equal(t, "last read reply", a2At(list[0], "state", "last_read_reply_id"), nil)
		a2Equal(t, "last reply", a2At(list[0], "last_reply", "body"), "Second")
		unread, _ = a2UnreadOf(ada)
		a2Equal(t, "ada's unreads", unread, []string{"Root 2 true"})
		unread, _ = a2UnreadOf(bob)
		a2Equal(t, "bob's unreads", len(unread), 0)
		a2Equal(t, "cy's followed threads", len(cy.list("GET", "/chat/threads")), 0)

		// Reading the thread does not make cy follow it; the next reply is unread again.
		cy.must(http.StatusOK, "POST", "/chat/threads/"+root+"/read", nil)
		a2Equal(t, "cy's read thread", a2Thread(cy, root), &a2ThreadState{false, 0, 0})
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's unreads after read", len(unread), 0)
		reply(bob, root, "Third")
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's unreads after third", unread, []string{"Root 1 false"})

		// A muted conversation keeps its threads out of Unreads.
		statePath := "/chat/conversations/" + general + "/state"
		cy.must(http.StatusOK, "PATCH", statePath, map[string]any{"notify": "muted"})
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's unreads when muted", len(unread), 0)
		cy.must(http.StatusOK, "PATCH", statePath, map[string]any{"notify": "mentions"})

		// A member who joins later has none of the older replies unread.
		time.Sleep(2 * time.Millisecond)
		dan := w.join("dan", "member")
		a2Equal(t, "dan's thread", a2Thread(dan, root), (*a2ThreadState)(nil))
		unread, _ = a2UnreadOf(dan)
		a2Equal(t, "dan's unreads", len(unread), 0)
		reply(bob, root, "Fourth")
		a2Equal(t, "dan's thread after fourth", a2Thread(dan, root), &a2ThreadState{false, 1, 0})

		// "Mark all as read" reads threads without a state too, and the undo puts them back.
		other := ada.send(general, "Other")["id"].(string)
		reply(bob, other, "Reply")
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's two unreads", unread, []string{"Other 1 false", "Root 2 false"})
		all := cy.must(http.StatusOK, "POST", "/chat/read-all", nil)
		a2Equal(t, "read threads", len(result(all)["threads"].([]any)), 2)
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's unreads after read-all", len(unread), 0)
		assertCountersExact(t, database, "read all with unfollowed threads")
		cy.must(http.StatusOK, "POST", "/chat/read-restore", a2RestoreBody(all))
		unread, _ = a2UnreadOf(cy)
		a2Equal(t, "cy's unreads after restore", unread, []string{"Other 1 false", "Root 2 false"})
		assertCountersExact(t, database, "restore of unfollowed threads")

		// Members who were there before the migration start with nothing unread in such threads.
		a2Exec(t, database, "UPDATE chat_members SET threads_read_to = (SELECT MAX(id) FROM chat_messages) "+
			"WHERE user_id = $1", dan.id.String())
		unread, _ = a2UnreadOf(dan)
		a2Equal(t, "dan's unreads after migration", len(unread), 0)
		reply(bob, other, "Later")
		unread, _ = a2UnreadOf(dan)
		a2Equal(t, "dan's unreads after later", unread, []string{"Other 1 false"})
	})
}

func TestA2CategoriesAndChannelOrderAreForManagers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		name := func(name string) map[string]any { return map[string]any{"name": name} }

		status, body := ada.call("POST", "/chat/categories", name("Product"))
		a2Status(t, "member creates a category", status, http.StatusForbidden, body)
		product := result(owner.must(http.StatusOK, "POST", "/chat/categories", name("Product")))["id"].(string)
		company := result(owner.must(http.StatusOK, "POST", "/chat/categories", name("Company")))["id"].(string)

		moved := owner.must(http.StatusOK, "POST", "/chat/move", map[string]any{"category_id": company, "before_id": product})
		var order []string
		for _, category := range a2At(moved, "events", 0, "categories").([]any) {
			order = append(order, category.(map[string]any)["name"].(string))
		}
		a2Equal(t, "category order", order, []string{"Company", "Product"})

		// A channel goes into a category before another channel, or to its end. Only a manager moves it.
		general := a2General(owner)
		design := owner.channel("design", "public", ada)
		docs := owner.channel("docs", "public", ada)
		place := func(category, before any) map[string]any {
			return map[string]any{"category_id": category, "before_id": before}
		}
		status, body = ada.call("POST", "/chat/conversations/"+design+"/place", place(company, nil))
		a2Status(t, "member places a channel", status, http.StatusForbidden, body)
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/place", place(company, nil))
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+docs+"/place", place(company, design))
		// Back to the channels without a category, before the default channel.
		placed := owner.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/place", place(nil, general))
		if events, _ := placed["events"].([]any); len(events) == 0 {
			t.Fatalf("a place has events: %v", placed)
		}
		listed := ada.list("GET", "/chat/conversations")
		at := func(conversation string) [2]any {
			for _, c := range listed {
				if c["id"] == conversation {
					return [2]any{c["category_id"], c["position"]}
				}
			}
			t.Fatalf("%s is not listed", conversation)
			return [2]any{}
		}
		a2Equal(t, "design", at(design), [2]any{nil, float64(0)})
		a2Equal(t, "general", at(general), [2]any{nil, float64(1)})
		a2Equal(t, "docs", at(docs), [2]any{company, float64(0)})

		// A channel of a deleted category goes to the channels without one.
		created := owner.must(http.StatusOK, "POST", "/chat/conversations",
			map[string]any{"name": "roadmap", "kind": "public", "category_id": product})
		a2Equal(t, "roadmap's category", result(created)["category_id"], product)
		owner.must(http.StatusOK, "DELETE", "/chat/categories/"+product, nil)
		var roadmap map[string]any
		for _, c := range ada.list("GET", "/chat/conversations") {
			if c["name"] == "roadmap" {
				roadmap = c
			}
		}
		a2Equal(t, "roadmap's category after delete", roadmap["category_id"], nil)
		a2Equal(t, "roadmap after the channels without a category", roadmap["position"], float64(2))
		status, categories := ada.call("GET", "/chat/categories", nil)
		a2Status(t, "categories", status, http.StatusOK, categories)
		a2Equal(t, "categories left", len(categories.([]any)), 1)
	})
}

// Random sends, replies, edits, deletes and reads by three members. After every step each stored counter must
// equal a count of the messages it stands for. Few steps to keep the run short.
func TestA2CountersStayExactUnderRandomActivity(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		members := []user{owner, w.join("ada", "member"), w.join("bob", "member")}
		general := a2General(owner)
		seed := uint64(0x9E3779B97F4A7C15)
		random := func(bound int) int {
			seed = seed*6364136223846793005 + 1442695040888963407
			return int((seed >> 33) % uint64(bound))
		}
		type live struct {
			id     string
			author int
			root   string
		}
		var messages []live

		for step := 0; step < 150; step++ {
			who := random(3)
			member := members[who]
			var body string
			switch random(6) {
			case 0:
				body = fmt.Sprintf("<@%s> hello", members[random(3)].id)
			case 1:
				body = "<!channel> all"
			case 2:
				body = fmt.Sprintf("<@%s> and <@%s>", members[0].id, members[2].id)
			default:
				body = fmt.Sprintf("Step %d", step)
			}
			action := random(12)
			pickIndex := random(1000)
			var picked *live
			if len(messages) > 0 {
				m := messages[pickIndex%len(messages)]
				picked = &m
			}
			rootOf := func(m *live) string {
				if m.root != "" {
					return m.root
				}
				return m.id
			}
			var description string
			switch {
			case action <= 2 || picked == nil:
				messages = append(messages, live{member.send(general, body)["id"].(string), who, ""})
				description = "send"
			case action <= 5:
				root := rootOf(picked)
				nonces++
				written := member.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/messages", map[string]any{
					"body": body, "thread_root_id": root, "also_in_channel": random(4) == 0,
					"nonce": fmt.Sprintf("n%d", nonces),
				})
				messages = append(messages, live{result(written)["id"].(string), who, root})
				description = "reply"
			case action == 6:
				// A deleted root is still in messages until its last reply goes.
				status, edited := members[picked.author].call("PATCH", "/chat/messages/"+picked.id, map[string]any{"body": body})
				if status != http.StatusOK && status != http.StatusNotFound {
					t.Fatalf("edit: %d %v", status, edited)
				}
				description = "edit"
			case action == 7:
				status, deleted := members[picked.author].call("DELETE", "/chat/messages/"+picked.id, nil)
				if status != http.StatusOK && status != http.StatusNotFound {
					t.Fatalf("delete: %d %v", status, deleted)
				}
				if status == http.StatusOK {
					gone := map[any]bool{}
					for _, event := range a2At(deleted, "events").([]any) {
						if a2At(event, "type") == "message.deleted" {
							gone[a2At(event, "message_id")] = true
						}
					}
					kept := messages[:0]
					for _, m := range messages {
						if !gone[m.id] {
							kept = append(kept, m)
						}
					}
					messages = kept
				}
				description = "delete"
			case action == 8:
				member.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
				description = "read"
			case action == 9:
				member.must(http.StatusOK, "POST", "/chat/messages/"+picked.id+"/unread", nil)
				description = "mark unread"
			case action == 10:
				member.must(http.StatusOK, "POST", "/chat/threads/"+rootOf(picked)+"/read", nil)
				description = "thread read"
			default:
				member.must(http.StatusOK, "PUT", "/chat/threads/"+rootOf(picked)+"/follow",
					map[string]any{"following": random(2) == 0})
				description = "follow"
			}
			assertCountersExact(t, database, fmt.Sprintf("step %d (%s)", step, description))
		}
	})
}

func TestA2SearchFindsMessagesInReadableConversationsOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		general := a2General(owner)
		secret := owner.channel("secret", "private", ada)
		release := owner.send(general, "The Über release plan is ready")["id"].(string)
		ada.send(general, "Lunch plans?")
		hidden := owner.send(secret, "The release budget")["id"].(string)
		ids := func(page map[string]any) []string {
			out := []string{}
			for _, hit := range page["items"].([]any) {
				out = append(out, a2At(hit, "message", "id").(string))
			}
			return out
		}
		postgres := database.Backend() == db.Postgres

		// Every word must match, without regard to case and accents; the last word is a prefix. Postgres search
		// does not ignore accents yet, and its index (C ctype) drops non-ASCII letters, so it checks case and
		// prefix with ASCII words only.
		query, ranges := "/chat/search?query=uber%20rel", []any{[]any{4.0, 8.0}, []any{9.0, 16.0}}
		if postgres {
			query, ranges = "/chat/search?query=READY%20rel", []any{[]any{9.0, 16.0}, []any{25.0, 30.0}}
		}
		page := ada.must(http.StatusOK, "GET", query, nil)
		a2Equal(t, "prefix search", ids(page), []string{release})
		a2Equal(t, "ranges", a2At(page, "items", 0, "ranges"), ranges)
		a2Equal(t, "cursor", page["cursor"], nil)

		// A member of the private channel finds its messages, newest first; others do not.
		a2Equal(t, "ada's search", ids(ada.must(http.StatusOK, "GET", "/chat/search?query=release", nil)),
			[]string{hidden, release})
		a2Equal(t, "bob's search", ids(bob.must(http.StatusOK, "GET", "/chat/search?query=release", nil)),
			[]string{release})
		status, body := bob.call("GET", "/chat/search?query=release&conversation_id="+secret, nil)
		a2Status(t, "bob searches the secret channel", status, http.StatusNotFound, body)

		// Filters: one conversation, one author; no words and no filter finds nothing.
		page = ada.must(http.StatusOK, "GET", "/chat/search?query=plan&author_id="+ada.id.String(), nil)
		a2Equal(t, "author filter", len(ids(page)), 1)
		page = ada.must(http.StatusOK, "GET", "/chat/search?conversation_id="+general, nil)
		a2Equal(t, "conversation filter", len(ids(page)), 2)
		page = ada.must(http.StatusOK, "GET", "/chat/search?query=%20", nil)
		a2Equal(t, "no words", len(ids(page)), 0)

		// An edited message is found by its new text only; a deleted one is not found.
		owner.must(http.StatusOK, "PATCH", "/chat/messages/"+release, map[string]any{"body": "The launch is ready"})
		a2Equal(t, "old text", len(ids(bob.must(http.StatusOK, "GET", "/chat/search?query=release", nil))), 0)
		a2Equal(t, "new text", ids(bob.must(http.StatusOK, "GET", "/chat/search?query=launch", nil)), []string{release})
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+release, nil)
		a2Equal(t, "deleted", len(ids(bob.must(http.StatusOK, "GET", "/chat/search?query=launch", nil))), 0)

		// The index is whole after edits and deletes (the integrity check of FTS5 on SQLite; Postgres has none,
		// so count the rows that differ from the messages).
		if postgres {
			stale := a2Scalar(t, database, "SELECT (SELECT count(*) FROM chat_messages m WHERE m.kind = 'message' "+
				"AND NOT EXISTS (SELECT 1 FROM chat_search s WHERE s.rowid = m.row_id AND s.body = m.body)) "+
				"+ (SELECT count(*) FROM chat_search s WHERE NOT EXISTS (SELECT 1 FROM chat_messages m "+
				"WHERE m.row_id = s.rowid AND m.kind = 'message'))")
			a2Equal(t, "stale index rows", stale, int64(0))
		} else {
			a2Exec(t, database, "INSERT INTO chat_search (chat_search) VALUES ('integrity-check')")
		}
	})
}

func TestA2AMentionInAChannelMakesAnInboxItemThatReadingTheChannelClears(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		general := a2General(owner)
		// "recipient read" of every chat notification, oldest first.
		inbox := func() []string {
			rows, err := database.Pool().QueryContext(context.Background(),
				"SELECT recipient_user_id, CASE WHEN read_at IS NULL THEN 0 ELSE 1 END FROM notifications "+
					"WHERE kind = 'chat_mentioned' ORDER BY created_at, recipient_user_id")
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := []string{}
			for rows.Next() {
				var recipient string
				var read int64
				if err := rows.Scan(&recipient, &read); err != nil {
					t.Fatal(err)
				}
				out = append(out, fmt.Sprintf("%s %v", recipient, read == 1))
			}
			return out
		}

		// `@user` notifies that member, not the author and not the others.
		message := owner.send(general, fmt.Sprintf("<@%s> and <@%s>", ada.id, owner.id))["id"].(string)
		a2Equal(t, "inbox after a mention", inbox(), []string{ada.id.String() + " false"})

		// A thread reply and a direct message never go to the inbox.
		owner.send(general, fmt.Sprintf("<@%s> in a thread", bob.id), map[string]any{"thread_root_id": message})
		dm := owner.dm(bob)
		owner.send(dm, fmt.Sprintf("<@%s> hi", bob.id))
		a2Equal(t, "inbox after a reply and a DM", len(inbox()), 1)

		// Reading the channel in chat reads the inbox item.
		ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
		a2Equal(t, "inbox after the read", inbox(), []string{ada.id.String() + " true"})

		// `@channel` notifies every member who has not muted the channel; `@here` only the members who are online
		// (nobody is, without a live socket).
		bob.must(http.StatusOK, "PATCH", "/chat/conversations/"+general+"/state", map[string]any{"notify": "muted"})
		broadcast := owner.send(general, "<!channel> all")["id"].(string)
		owner.send(general, "<!here> now")
		var unread []string
		for _, item := range inbox() {
			if recipient, ok := strings.CutSuffix(item, " false"); ok {
				unread = append(unread, recipient)
			}
		}
		a2Equal(t, "unread inbox items", unread, []string{ada.id.String()})

		// A deleted message takes its inbox items along.
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+broadcast, nil)
		for _, item := range inbox() {
			if strings.HasSuffix(item, " false") {
				t.Fatalf("an unread inbox item stays after the delete: %v", inbox())
			}
		}
	})
}

func TestA2AMemberWhoLeftDoesNotEditAndAnArchivedChannelTakesNoReactions(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		design := owner.channel("design", "private", ada)
		message := ada.send(design, "Mine")["id"].(string)

		ada.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/leave", nil)
		// The private channel is gone for the member who left.
		status, body := ada.call("PATCH", "/chat/messages/"+message, map[string]any{"body": "<!channel> changed"})
		a2Status(t, "edit after leaving", status, http.StatusNotFound, body)

		owner.must(http.StatusOK, "POST", "/chat/conversations/"+design+"/archive", nil)
		status, body = owner.call("PUT", "/chat/messages/"+message+"/reactions/%F0%9F%91%8D", nil)
		a2Status(t, "reaction in an archived channel", status, http.StatusForbidden, body)
		assertCountersExact(t, database, "left and archived")
	})
}

func TestA2ADmGetsItsMemberBackAfterTheMemberReturnsToTheWorkspace(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		open := map[string]any{"user_ids": []string{ada.id.String()}}
		dm := result(owner.must(http.StatusOK, "POST", "/chat/dms", open))
		dmID := dm["id"].(string)
		owner.send(dmID, "Hi")

		// Removed from the workspace and added again: the membership row is a new one (direct SQL).
		var membership string
		var createdAt int64
		if err := database.Pool().QueryRowContext(context.Background(),
			"DELETE FROM memberships WHERE workspace_id = $1 AND user_id = $2 RETURNING id, created_at",
			w.workspace.String(), ada.id.String()).Scan(&membership, &createdAt); err != nil {
			t.Fatal(err)
		}
		a2Exec(t, database, "INSERT INTO memberships (id, workspace_id, user_id, role, version, created_at, updated_at) "+
			"VALUES ($1, $2, $3, 'member', 0, $4, $5)", membership, w.workspace.String(), ada.id.String(), createdAt, createdAt)
		messages := "/chat/conversations/" + dmID + "/messages"
		status, body := ada.call("GET", messages, nil)
		a2Status(t, "the DM before the repair", status, http.StatusNotFound, body)

		again := result(owner.must(http.StatusOK, "POST", "/chat/dms", open))
		a2Equal(t, "the same DM", again["id"], dmID)
		a2Equal(t, "its members", len(again["member_ids"].([]any)), 2)
		ada.must(http.StatusOK, "GET", messages, nil)
		a2Equal(t, "starts with all read", a2Counts(ada, dmID), [2]int{0, 0})
		assertCountersExact(t, database, "dm repaired")
	})
}

func TestA2AReplyQuotesAMessageOfItsConversationAndKeepsTheIDOfADeletedOne(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada := w.join("ada", "member")
		general := a2General(owner)
		other := owner.channel("other", "public", ada)
		target := owner.send(general, strings.Repeat("é", 250))["id"].(string)
		before := a2Counts(owner, general)
		path := "/chat/conversations/" + general + "/messages"
		sendWith := func(u user, body map[string]any) map[string]any {
			nonces++
			body["nonce"] = fmt.Sprintf("n%d", nonces)
			return u.must(http.StatusOK, "POST", path, body)
		}

		sent := sendWith(ada, map[string]any{"body": "I agree", "reply_to_id": target})
		reply := result(sent)["id"].(string)
		a2Equal(t, "reply_to_id", result(sent)["reply_to_id"], target)
		a2Equal(t, "thread_root_id", result(sent)["thread_root_id"], nil)
		a2Equal(t, "reply_to", result(sent)["reply_to"], map[string]any{
			"id": target, "author_id": owner.id.String(), "body": strings.Repeat("é", 200), "sticker": false, "gif": false, "bot_name": nil,
		})
		// The event that the other members get carries the quote too.
		a2Equal(t, "event type", a2At(sent, "events", 0, "type"), "message.created")
		a2Equal(t, "event quote", a2At(sent, "events", 0, "message", "reply_to", "id"), target)
		// A quote is a plain message for its target's author: unread, not a mention.
		a2Equal(t, "target author's counts", a2Counts(owner, general), [2]int{before[0] + 1, before[1]})
		// A message without a quote has both fields, null.
		plain := result(sendWith(ada, map[string]any{"body": "plain"}))
		for _, field := range []string{"reply_to_id", "reply_to"} {
			if value, ok := plain[field]; !ok || value != nil {
				t.Fatalf("plain %s: %v (present %v)", field, value, ok)
			}
		}
		page := func() map[string]any { return ada.must(http.StatusOK, "GET", path, nil) }
		a2Equal(t, "listed quote", a2At(a2Listed(t, page(), reply), "reply_to", "body"), strings.Repeat("é", 200))

		// The target must be a message of the same conversation.
		elsewhere := owner.send(other, "elsewhere")["id"].(string)
		for _, bad := range []string{elsewhere, id.New().String()} {
			nonces++
			status, problem := ada.call("POST", path, map[string]any{"body": "no", "reply_to_id": bad, "nonce": fmt.Sprintf("n%d", nonces)})
			a2Status(t, "quote of "+bad, status, http.StatusNotFound, problem)
			a2Code(t, "quote of "+bad, problem, "chat_not_found")
		}
		nonces++
		status, problem := ada.call("POST", path, map[string]any{"body": "no", "reply_to_id": "not-an-id", "nonce": fmt.Sprintf("n%d", nonces)})
		a2Status(t, "quote of not-an-id", status, http.StatusUnprocessableEntity, problem)
		a2Code(t, "quote of not-an-id", problem, "validation_failed")

		// An edit of the target shows in the quote.
		owner.must(http.StatusOK, "PATCH", "/chat/messages/"+target, map[string]any{"body": "short now"})
		a2Equal(t, "edited quote", a2At(a2Listed(t, page(), reply), "reply_to", "body"), "short now")

		// The target is removed: the reply keeps its id and has nothing to quote.
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+target, nil)
		message := a2Listed(t, page(), reply)
		a2Equal(t, "kept reply_to_id", message["reply_to_id"], target)
		a2Equal(t, "no quote", message["reply_to"], nil)

		// A deleted root that stays for its replies is not quoted, by an old reply or a new one.
		root := owner.send(general, "a root")["id"].(string)
		quoting := result(sendWith(ada, map[string]any{"body": "quoting", "reply_to_id": root}))["id"].(string)
		ada.send(general, "in the thread", map[string]any{"thread_root_id": root})
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+root, nil)
		message = a2Listed(t, page(), quoting)
		a2Equal(t, "quote of a deleted root: id", message["reply_to_id"], root)
		a2Equal(t, "quote of a deleted root", message["reply_to"], nil)
		nonces++
		status, problem = ada.call("POST", path, map[string]any{"body": "no", "reply_to_id": root, "nonce": fmt.Sprintf("n%d", nonces)})
		a2Status(t, "a new quote of a deleted root", status, http.StatusNotFound, problem)

		// A deleted root that was a reply quotes nothing, though the quoted message is still there.
		quoted := owner.send(general, "still here")["id"].(string)
		answer := result(sendWith(ada, map[string]any{"body": "an answer", "reply_to_id": quoted}))["id"].(string)
		ada.send(general, "in the thread", map[string]any{"thread_root_id": answer})
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+answer, nil)
		message = a2Listed(t, page(), answer)
		a2Equal(t, "deleted answer", message["deleted"], true)
		a2Equal(t, "deleted answer's quote", message["reply_to"], nil)
		assertCountersExact(t, database, "after replies")
	})
}

// Without the file parts: chat files (upload, download, the files list) are not ported.
func TestA2AForwardIsACopyThatMentionsNobodyAndOutlivesTheOriginal(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		general := a2General(owner)
		source := owner.channel("source", "private", ada)
		target := ada.channel("target", "private", bob)

		// The original: mentions of a member of the destination and of everyone.
		body := fmt.Sprintf("<@%s> look <!channel>", bob.id)
		sent := owner.send(source, body)
		original := sent["id"].(string)
		before := a2Counts(bob, target)

		status, written := a2Forward(ada, original, target)
		a2Status(t, "forward", status, http.StatusOK, written)
		forward := result(written)
		forwardID := forward["id"].(string)
		if forwardID == original {
			t.Fatal("a forward is a new message")
		}
		a2Equal(t, "conversation", forward["conversation_id"], target)
		a2Equal(t, "author", forward["author_id"], ada.id.String())
		a2Equal(t, "kind", forward["kind"], "message")
		a2Equal(t, "body", forward["body"], body)
		for _, field := range []string{"thread_root_id", "reply_to_id", "edited_at"} {
			a2Equal(t, field, forward[field], nil)
		}
		origin := map[string]any{
			"message_id": original, "conversation_id": source, "author_id": owner.id.String(),
			"created_at": sent["created_at"], "bot_name": nil,
		}
		a2Equal(t, "forwarded", forward["forwarded"], origin)
		// The other members get the same event as for a sent message.
		a2Equal(t, "event type", a2At(written, "events", 0, "type"), "message.created")
		a2Equal(t, "event origin", a2At(written, "events", 0, "message", "forwarded"), origin)

		// It is unread for the destination's other member, and the tokens in the copied body mention nobody: no
		// counter, no mention row, no inbox item.
		a2Equal(t, "bob's counts", a2Counts(bob, target), [2]int{before[0] + 1, before[1]})
		a2Equal(t, "mentions", forward["mentions"], map[string]any{"user_ids": []any{}, "channel": false, "here": false})
		a2Equal(t, "mention rows", a2Scalar(t, database, "SELECT COUNT(*) FROM chat_message_mentions WHERE message_id = $1", forwardID), int64(0))
		a2Equal(t, "inbox items", a2Scalar(t, database, "SELECT COUNT(*) FROM notifications WHERE chat_message_id = $1", forwardID), int64(0))
		assertCountersExact(t, database, "after a forward")

		// The list, the search and the pins carry `forwarded` (the files list is not ported).
		ids, page := a2MainIDs(bob, target)
		a2Equal(t, "last listed", ids[len(ids)-1], forwardID)
		a2Equal(t, "listed origin", a2At(page, "items", len(ids)-1, "forwarded"), origin)
		found := bob.must(http.StatusOK, "GET", "/chat/search?query=look&conversation_id="+target, nil)
		if !strings.Contains(fmt.Sprint(found), forwardID) {
			t.Fatalf("search does not find the forward: %v", found)
		}
		// It is pinned and reacted to as any message, and a plain message has `forwarded: null`.
		pinned := bob.must(http.StatusOK, "PUT", "/chat/messages/"+forwardID+"/pin", map[string]any{"pinned": true})
		a2Equal(t, "pinned origin", result(pinned)["forwarded"], origin)
		pins := bob.list("GET", "/chat/conversations/"+target+"/pins")
		a2Equal(t, "pins origin", pins[0]["forwarded"], origin)
		bob.must(http.StatusOK, "PUT", "/chat/messages/"+forwardID+"/reactions/%F0%9F%91%8D", nil)
		quote := bob.send(target, "thanks", map[string]any{"reply_to_id": forwardID})
		a2Equal(t, "quote of the forward", a2At(quote, "reply_to", "id"), forwardID)
		if value, ok := quote["forwarded"]; !ok || value != nil {
			t.Fatalf("a plain message has forwarded null: %v (present %v)", value, ok)
		}

		// A forward is not edited, by its author either.
		status, problem := ada.call("PATCH", "/chat/messages/"+forwardID, map[string]any{"body": "changed"})
		a2Status(t, "edit of a forward", status, http.StatusForbidden, problem)
		a2Code(t, "edit of a forward", problem, "chat_forbidden")

		// A forward of the forward names the first original.
		status, second := a2Forward(bob, forwardID, general)
		a2Status(t, "second forward", status, http.StatusOK, second)
		a2Equal(t, "second origin", result(second)["forwarded"], origin)
		a2Equal(t, "second author", result(second)["author_id"], bob.id.String())
		a2Equal(t, "second body", result(second)["body"], body)

		// The original changes and then goes: the forwards stay as they were.
		owner.must(http.StatusOK, "PATCH", "/chat/messages/"+original, map[string]any{"body": "rewritten"})
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+original, nil)
		_, page = a2MainIDs(bob, target)
		kept := a2Listed(t, page, forwardID)
		a2Equal(t, "kept body", kept["body"], body)
		a2Equal(t, "kept origin", kept["forwarded"], origin)

		// The forwarder deletes the forward as any own message.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+forwardID, nil)
		assertCountersExact(t, database, "after the deletes")
	})
}

func TestA2AForwardNeedsAReadableSourceAndAWritableDestination(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		ada, bob := w.join("ada", "member"), w.join("bob", "member")
		general := a2General(owner)
		secret := owner.channel("secret", "private", ada)
		open := owner.channel("open", "public")
		hidden := owner.send(secret, "Hidden")["id"].(string)
		public := owner.send(general, "Public")["id"].(string)
		count := func() int64 {
			return a2Scalar(t, database, "SELECT COUNT(*) FROM chat_messages WHERE kind = 'message'")
		}
		messages := count()

		// A source the caller cannot read does not exist; nor does a destination it cannot see.
		status, problem := a2Forward(bob, hidden, general)
		a2Status(t, "unreadable source", status, http.StatusNotFound, problem)
		a2Code(t, "unreadable source", problem, "chat_not_found")
		status, problem = a2Forward(bob, public, secret)
		a2Status(t, "unseen destination", status, http.StatusNotFound, problem)
		a2Code(t, "unseen destination", problem, "chat_not_found")
		status, problem = a2Forward(bob, id.New().String(), general)
		a2Status(t, "unknown source", status, http.StatusNotFound, problem)

		// A destination the caller reads but is not a member of, or that is archived, is refused.
		cy := w.join("cy", "member")
		status, problem = a2Forward(cy, public, open)
		a2Status(t, "not a member of the destination", status, http.StatusForbidden, problem)
		a2Code(t, "not a member of the destination", problem, "chat_forbidden")
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+open+"/archive", nil)
		status, problem = a2Forward(ada, public, open)
		a2Status(t, "archived destination", status, http.StatusForbidden, problem)
		a2Code(t, "archived destination", problem, "chat_forbidden")

		// System rows and deleted roots are not forwarded; a thread reply is, into the main list.
		reply := ada.send(general, "Reply", map[string]any{"thread_root_id": public})["id"].(string)
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+public, nil)
		status, problem = a2Forward(ada, public, secret)
		a2Status(t, "deleted root", status, http.StatusNotFound, problem)
		_, page := a2MainIDs(ada, secret)
		for _, item := range page["items"].([]any) {
			if message := item.(map[string]any); message["kind"] != "message" {
				status, problem = a2Forward(ada, message["id"].(string), general)
				a2Status(t, "system row", status, http.StatusNotFound, problem)
				break
			}
		}
		a2Equal(t, "messages after the refusals", count(), messages+1)
		status, written := a2Forward(ada, reply, secret)
		a2Status(t, "forward of a reply", status, http.StatusOK, written)
		a2Equal(t, "into the main list", result(written)["thread_root_id"], nil)
		a2Equal(t, "origin of the reply", a2At(written, "result", "forwarded", "message_id"), reply)

		// The same nonce again gives the first copy, and unknown fields are refused.
		path := "/chat/messages/" + reply + "/forward"
		same := map[string]any{"conversation_id": general, "nonce": "same"}
		first := ada.must(http.StatusOK, "POST", path, same)
		again := ada.must(http.StatusOK, "POST", path, same)
		a2Equal(t, "same nonce", result(again)["id"], result(first)["id"])
		status, raw := ada.call("POST", path, map[string]any{"conversation_id": general, "nonce": "x", "body": "mine"})
		if status < 400 || status >= 500 {
			t.Fatalf("an unknown field: status %d: %v", status, raw)
		}
		status, raw = ada.call("POST", path, map[string]any{"conversation_id": general, "nonce": ""})
		a2Status(t, "empty nonce", status, http.StatusUnprocessableEntity, raw)

		// A nonce of a plain send, or of a forward of another message, is not this forward's.
		plain := ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/messages",
			map[string]any{"body": "Plain", "nonce": "plain"})
		for _, c := range [][2]string{{reply, "plain"}, {result(plain)["id"].(string), "same"}} {
			status, raw = ada.call("POST", "/chat/messages/"+c[0]+"/forward", map[string]any{"conversation_id": general, "nonce": c[1]})
			a2Status(t, "nonce "+c[1], status, http.StatusUnprocessableEntity, raw)
			a2Code(t, "nonce "+c[1], raw, "validation_failed")
		}

		// The original goes: the same nonce still gives the first copy.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+reply, nil)
		again = ada.must(http.StatusOK, "POST", path, same)
		a2Equal(t, "same nonce after the delete", result(again)["id"], result(first)["id"])
		status, problem = a2Forward(ada, reply, general)
		a2Status(t, "deleted original", status, http.StatusNotFound, problem)

		// A deleted forward that stays for its replies no longer says where it came from.
		copied := result(first)["id"].(string)
		ada.send(general, "On the copy", map[string]any{"thread_root_id": copied})
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+copied, nil)
		_, page = a2MainIDs(ada, general)
		kept := a2Listed(t, page, copied)
		a2Equal(t, "deleted copy", kept["deleted"], true)
		a2Equal(t, "deleted copy's origin", kept["forwarded"], nil)
		assertCountersExact(t, database, "after the refusals")
	})
}

func TestA2AGuestSeesOnlyItsOwnConversationsAndThePeopleInThem(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		member, stranger, guest := w.join("member", "member"), w.join("stranger", "member"), w.join("guest", "guest")
		general := a2General(owner)
		public := owner.channel("news", "public")
		publicMessage := owner.send(public, "Public plans")["id"].(string)
		owner.send(public, "Public reply", map[string]any{"thread_root_id": publicMessage})
		shared := owner.channel("with-guest", "private", member, guest)
		other := owner.channel("without-guest", "private", member)
		member.send(shared, "Hello guest plans")

		// A guest joins no public channel, not even #general, when it becomes a member or a public channel is made.
		if contains(a2MemberIDs(owner, general), guest.id.String()) {
			t.Fatal("the guest is in #general")
		}
		members := a2MemberIDs(owner, public)
		if contains(members, guest.id.String()) || !contains(members, stranger.id.String()) {
			t.Fatalf("members of the public channel: %v", members)
		}

		// It lists only its own conversation and no category.
		a2Equal(t, "guest's conversations", guest.conversations(), []string{shared})
		owner.must(http.StatusOK, "POST", "/chat/categories", map[string]any{"name": "Projects"})
		status, categories := guest.call("GET", "/chat/categories", nil)
		a2Status(t, "guest's categories", status, http.StatusOK, categories)
		a2Equal(t, "guest's categories", categories, []any{})

		// Public channels do not exist for it. (The files list is not ported, so it is not asked for here.)
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"GET", "/chat/conversations/" + public + "/messages", nil},
			{"GET", "/chat/conversations/" + general + "/messages", nil},
			{"POST", "/chat/conversations/" + public + "/join", nil},
			{"GET", "/chat/conversations/" + public + "/pins", nil},
			{"GET", "/chat/conversations/" + public + "/threads", nil},
			{"GET", "/chat/threads/" + publicMessage, nil},
			{"POST", "/chat/conversations/" + public + "/messages", map[string]any{"body": "hi", "nonce": "guest-1"}},
			{"GET", "/chat/conversations/" + other + "/messages", nil},
		} {
			status, body := guest.call(c.method, c.path, c.body)
			a2Status(t, c.method+" "+c.path, status, http.StatusNotFound, body)
		}
		// Search finds only its own conversation's messages.
		found := guest.must(http.StatusOK, "GET", "/chat/search?query=plans", nil)
		var bodies []string
		for _, item := range found["items"].([]any) {
			bodies = append(bodies, a2At(item, "message", "body").(string))
		}
		a2Equal(t, "guest's search", bodies, []string{"Hello guest plans"})
		// Even a thread it follows stays hidden once it is in a public channel.
		a2Exec(t, database, "INSERT INTO chat_thread_members (root_id, user_id, workspace_id, conversation_id, following) "+
			"VALUES ($1, $2, $3, $4, 1)", publicMessage, guest.id.String(), w.workspace.String(), public)
		status, followed := guest.call("GET", "/chat/threads", nil)
		a2Status(t, "guest's threads", status, http.StatusOK, followed)
		a2Equal(t, "guest's threads", followed, []any{})

		// It writes in its own channel, and makes no channel.
		guest.send(shared, "Hi all")
		status, body := guest.call("POST", "/chat/conversations", map[string]any{"name": "mine", "kind": "private", "member_ids": []string{}})
		a2Status(t, "guest makes a channel", status, http.StatusForbidden, body)

		// Nobody puts a guest into a public channel, or makes a channel with guests public.
		guestIDs := []string{guest.id.String()}
		status, body = owner.call("POST", "/chat/conversations/"+public+"/members", map[string]any{"user_ids": guestIDs})
		a2Status(t, "guest into a public channel", status, http.StatusForbidden, body)
		status, body = owner.call("POST", "/chat/conversations", map[string]any{"name": "open", "kind": "public", "member_ids": guestIDs})
		a2Status(t, "public channel with a guest", status, http.StatusForbidden, body)
		status, body = owner.call("PATCH", "/chat/conversations/"+shared, map[string]any{"kind": "public"})
		a2Status(t, "channel with a guest made public", status, http.StatusForbidden, body)
		// A channel manager adds the guest to another private channel.
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+other+"/members", map[string]any{"user_ids": guestIDs})

		// A DM only with people it shares a channel with, either way round.
		dm := func(u ...user) map[string]any {
			ids := []string{}
			for _, x := range u {
				ids = append(ids, x.id.String())
			}
			return map[string]any{"user_ids": ids}
		}
		guest.must(http.StatusOK, "POST", "/chat/dms", dm(member))
		member.must(http.StatusOK, "POST", "/chat/dms", dm(guest))
		status, body = guest.call("POST", "/chat/dms", dm(stranger))
		a2Status(t, "guest opens a DM with a stranger", status, http.StatusNotFound, body)
		status, body = stranger.call("POST", "/chat/dms", dm(guest))
		a2Status(t, "stranger opens a DM with the guest", status, http.StatusNotFound, body)
		status, body = guest.call("POST", "/chat/dms", dm(member, stranger))
		a2Status(t, "guest opens a group DM with a stranger", status, http.StatusNotFound, body)
	})
}

func TestA2ADmWithAGuestIsGoneOnceTheyShareNoChannel(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := newWorld(t, database)
		member, guest := w.join("member", "member"), w.join("guest", "guest")
		shared := owner.channel("with-guest", "private", member, guest)
		dm := guest.dm(member)
		guest.send(dm, "Secret plans")

		// The guest leaves the only channel it shares with the member.
		owner.must(http.StatusOK, "DELETE", "/chat/conversations/"+shared+"/members/"+guest.id.String(), nil)
		for _, u := range []user{guest, member} {
			if contains(u.conversations(), dm) {
				t.Fatalf("%s still lists the DM", u.id)
			}
			status, body := u.call("GET", "/chat/conversations/"+dm+"/messages", nil)
			a2Status(t, "read the DM", status, http.StatusNotFound, body)
			status, body = u.call("POST", "/chat/conversations/"+dm+"/messages",
				map[string]any{"body": "still there?", "nonce": "n-" + u.id.String()})
			a2Status(t, "write in the DM", status, http.StatusNotFound, body)
			found := u.must(http.StatusOK, "GET", "/chat/search?query=plans", nil)
			a2Equal(t, "search", found["items"], []any{})
		}

		// Back in a shared channel, the DM is back with its messages.
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+shared+"/members", map[string]any{"user_ids": []string{guest.id.String()}})
		if !contains(member.conversations(), dm) {
			t.Fatal("the member does not list the DM again")
		}
		member.send(dm, "Welcome back")
	})
}
