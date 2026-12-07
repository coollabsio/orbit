package chat_test

// c2_files_test.go: chat files and forwards: a file belongs to its uploader until a message
// takes it, and a forward is a copy with its files that mentions nobody.

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// c2Download is the status of a GET of a file URL (a path, or an absolute URL) by the user.
func (u user) c2Download(url string) int {
	u.w.t.Helper()
	if strings.HasPrefix(url, "http") {
		url = c2Path(u.w.t, url)
	}
	status, _, _ := u.c2Get(url)
	return status
}

// c2Forward forwards a message to a conversation with a new nonce.
func (u user) c2Forward(message, conversation string) (int, map[string]any) {
	u.w.t.Helper()
	nonces++
	status, decoded := u.call("POST", "/chat/messages/"+message+"/forward",
		map[string]any{"conversation_id": conversation, "nonce": fmt.Sprintf("f%d", nonces)})
	object, _ := decoded.(map[string]any)
	return status, object
}

func TestC2AFileIsItsUploadersUntilAMessageTakesIt(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		secret := owner.channel("secret", "private", ada)

		file := ada.c2File("plan.png", c2PNG)
		url := file["url"].(string)
		a1Eq(t, "mime", file["mime_type"], "image/png")
		a1Eq(t, "width", file["width"], float64(640))
		// Before the message is sent only the uploader can open it.
		a1Eq(t, "uploader download", ada.c2Download(url), http.StatusOK)
		a1Eq(t, "owner download before", owner.c2Download(url), http.StatusNotFound)

		// Nobody else can attach it, and an unknown id is refused.
		withFile := func(nonce string) map[string]any {
			return map[string]any{"body": "", "nonce": nonce, "file_ids": []any{file["id"]}}
		}
		messages := "/chat/conversations/" + secret + "/messages"
		owner.c2Expect(http.StatusUnprocessableEntity, "", "POST", messages, withFile("a"))

		// A message may be only a file. The file is then for the readers of the conversation.
		sent := ada.must(http.StatusOK, "POST", messages, withFile("b"))
		attachment := objects(result(sent)["attachments"])[0]
		a1Eq(t, "attachment id", attachment["id"], file["id"])
		a1Eq(t, "attachment name", attachment["file_name"], "plan.png")
		a1Eq(t, "owner download after", owner.c2Download(url), http.StatusOK)
		a1Eq(t, "bob download", bob.c2Download(url), http.StatusNotFound)
		// It cannot go to a second message.
		ada.c2Expect(http.StatusUnprocessableEntity, "", "POST", messages, withFile("c"))

		// The page and the files list carry the file.
		_, page := a1Main(owner, secret, "")
		a1Eq(t, "page attachments", len(objects(page["items"])[0]["attachments"].([]any)), 1)
		listed := ada.list("GET", "/chat/conversations/"+secret+"/files")
		a1Eq(t, "files", len(listed), 1)
		a1Eq(t, "files message", listed[0]["id"], result(sent)["id"])
		// Without text and without a file there is no message.
		ada.c2Expect(http.StatusUnprocessableEntity, "", "POST", messages, map[string]any{"body": " ", "nonce": "d"})

		// A deleted message lets its file go: the blob is quarantined and reclaimed later.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+result(sent)["id"].(string), nil)
		a1Eq(t, "download after delete", ada.c2Download(url), http.StatusNotFound)
		a1Eq(t, "file rows", c2Count(t, database, "SELECT COUNT(*) FROM chat_message_files"), int64(0))
	})
}

func TestC2AForwardIsACopyWithItsFilesThatMentionsNobodyAndOutlivesTheOriginal(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		general := a1General(owner)
		source := owner.channel("source", "private", ada)
		target := ada.channel("target", "private", bob)

		// The original: a file, and mentions of a member of the destination and of everyone.
		file := owner.c2File("plan.png", c2PNG)
		body := fmt.Sprintf("<@%s> look <!channel>", bob.id)
		sent := owner.send(source, body, map[string]any{"file_ids": []any{file["id"]}})
		original := sent["id"].(string)
		originalURL := file["url"].(string)
		before := a1Counts(bob, target)

		status, written := ada.c2Forward(original, target)
		a1Eq(t, "forward status", status, http.StatusOK)
		forward := result(written)
		forwardID := forward["id"].(string)
		if forwardID == original {
			t.Fatal("the forward has the original's id")
		}
		a1Eq(t, "conversation", forward["conversation_id"], target)
		a1Eq(t, "author", forward["author_id"], ada.id.String())
		a1Eq(t, "kind", forward["kind"], "message")
		a1Eq(t, "body", forward["body"], body)
		a1Eq(t, "thread root", forward["thread_root_id"], nil)
		a1Eq(t, "reply to", forward["reply_to_id"], nil)
		a1Eq(t, "edited", forward["edited_at"], nil)
		origin := map[string]any{
			"message_id":      original,
			"conversation_id": source,
			"author_id":       owner.id.String(),
			"created_at":      sent["created_at"],
			"bot_name":        nil,
		}
		a1Eq(t, "forwarded", forward["forwarded"], origin)
		// The other members get the same event as for a sent message.
		event := objects(written["events"])[0]
		a1Eq(t, "event type", event["type"], "message.created")
		a1Eq(t, "event forwarded", event["message"].(map[string]any)["forwarded"], origin)

		// The file is a new row with the same content, readable with the destination's access: bob is not in
		// the source and cannot open the original's file.
		copies := objects(forward["attachments"])
		a1Eq(t, "copies", len(copies), 1)
		if copies[0]["id"] == file["id"] {
			t.Fatal("the copy has the file's id")
		}
		for _, field := range []string{"file_name", "mime_type", "size_bytes", "width", "height"} {
			a1Eq(t, field, copies[0][field], file[field])
		}
		copyURL := copies[0]["url"].(string)
		a1Eq(t, "bob reads the copy", bob.c2Download(copyURL), http.StatusOK)
		a1Eq(t, "bob reads the original", bob.c2Download(originalURL), http.StatusNotFound)
		a1Eq(t, "owner reads the copy", owner.c2Download(copyURL), http.StatusNotFound)
		a1Eq(t, "blobs", c2Count(t, database, "SELECT COUNT(DISTINCT blob_id) FROM chat_message_files"), int64(1))

		// It is unread for the destination's other member, and the tokens in the copied body mention nobody: no
		// counter, no mention row, no inbox item.
		a1Eq(t, "counts", a1Counts(bob, target), [2]int{before[0] + 1, before[1]})
		a1Eq(t, "mentions", forward["mentions"], map[string]any{"user_ids": []any{}, "channel": false, "here": false})
		a1Eq(t, "mention rows", c2Count(t, database,
			"SELECT COUNT(*) FROM chat_message_mentions WHERE message_id = $1", forwardID), int64(0))
		a1Eq(t, "notifications", c2Count(t, database,
			"SELECT COUNT(*) FROM notifications WHERE chat_message_id = $1", forwardID), int64(0))
		assertCountersExact(t, database, "a forward")

		// The list, the search, the files list and the pins carry `forwarded`.
		ids, page := a1Main(bob, target, "")
		a1Eq(t, "last id", ids[len(ids)-1], forwardID)
		items := objects(page["items"])
		a1Eq(t, "listed forwarded", items[len(items)-1]["forwarded"], origin)
		found := bob.must(http.StatusOK, "GET", "/chat/search?query=look&conversation_id="+target, nil)
		if !strings.Contains(fmt.Sprint(found), forwardID) {
			t.Fatalf("search does not find the forward: %v", found)
		}
		a1Eq(t, "files forwarded", bob.list("GET", "/chat/conversations/"+target+"/files")[0]["forwarded"], origin)
		// It is pinned and reacted to as any message, and a plain message has `forwarded: null`.
		pinned := bob.must(http.StatusOK, "PUT", "/chat/messages/"+forwardID+"/pin", map[string]any{"pinned": true})
		a1Eq(t, "pinned forwarded", result(pinned)["forwarded"], origin)
		a1Eq(t, "pins forwarded", bob.list("GET", "/chat/conversations/"+target+"/pins")[0]["forwarded"], origin)
		bob.must(http.StatusOK, "PUT", "/chat/messages/"+forwardID+"/reactions/%F0%9F%91%8D", nil)
		quote := bob.send(target, "thanks", map[string]any{"reply_to_id": forwardID})
		a1Eq(t, "quote", quote["reply_to"].(map[string]any)["id"], forwardID)
		if value, ok := quote["forwarded"]; !ok || value != nil {
			t.Fatalf("a plain message has forwarded %v (present %v)", value, ok)
		}

		// A forward is not edited, by its author either.
		ada.c2Expect(http.StatusForbidden, "chat_forbidden", "PATCH", "/chat/messages/"+forwardID,
			map[string]any{"body": "changed"})

		// A forward of the forward names the first original, and copies the file again.
		status, second := bob.c2Forward(forwardID, general)
		a1Eq(t, "second status", status, http.StatusOK)
		a1Eq(t, "second forwarded", result(second)["forwarded"], origin)
		a1Eq(t, "second author", result(second)["author_id"], bob.id.String())
		a1Eq(t, "second body", result(second)["body"], body)
		secondURL := objects(result(second)["attachments"])[0]["url"].(string)
		if secondURL == copyURL {
			t.Fatal("the second forward shares the first copy's file")
		}

		// The original changes and then goes: the forwards stay as they were, files too.
		owner.must(http.StatusOK, "PATCH", "/chat/messages/"+original, map[string]any{"body": "rewritten"})
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+original, nil)
		a1Eq(t, "original file gone", owner.c2Download(originalURL), http.StatusNotFound)
		_, page = a1Main(bob, target, "")
		kept := c2Find(objects(page["items"]), "id", forwardID)
		if kept == nil {
			t.Fatal("the forward is gone")
		}
		a1Eq(t, "kept body", kept["body"], body)
		a1Eq(t, "kept forwarded", kept["forwarded"], origin)
		a1Eq(t, "kept attachments", len(kept["attachments"].([]any)), 1)
		a1Eq(t, "copy stays", bob.c2Download(copyURL), http.StatusOK)
		a1Eq(t, "second copy stays", owner.c2Download(secondURL), http.StatusOK)

		// The forwarder deletes the forward as any own message; its file row goes with it.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+forwardID, nil)
		a1Eq(t, "copy after delete", bob.c2Download(copyURL), http.StatusNotFound)
		a1Eq(t, "second after delete", owner.c2Download(secondURL), http.StatusOK)
		assertCountersExact(t, database, "the deletes")
	})
}

func TestC2AForwardNeedsAReadableSourceAndAWritableDestination(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		general := a1General(owner)
		secret := owner.channel("secret", "private", ada)
		open := owner.channel("open", "public")
		hidden := owner.send(secret, "Hidden")["id"].(string)
		public := owner.send(general, "Public")["id"].(string)
		count := func() int64 {
			return c2Count(t, database, "SELECT COUNT(*) FROM chat_messages WHERE kind = 'message'")
		}
		messages := count()
		expect := func(who user, source, destination string, want int, code string) {
			t.Helper()
			status, problem := who.c2Forward(source, destination)
			if status != want || code != "" && problem["code"] != code {
				t.Fatalf("forward %s to %s: status %d, want %d %s: %v", source, destination, status, want, code,
					problem)
			}
		}

		// A source the caller cannot read does not exist; nor does a destination it cannot see.
		expect(bob, hidden, general, http.StatusNotFound, "chat_not_found")
		expect(bob, public, secret, http.StatusNotFound, "chat_not_found")
		expect(bob, id.New().String(), general, http.StatusNotFound, "")

		// A destination the caller reads but is not a member of, or that is archived, is refused.
		cy := w.c2Join("cy", "member")
		expect(cy, public, open, http.StatusForbidden, "chat_forbidden")
		owner.must(http.StatusOK, "POST", "/chat/conversations/"+open+"/archive", nil)
		expect(ada, public, open, http.StatusForbidden, "chat_forbidden")

		// System rows and deleted roots are not forwarded; a thread reply is, into the main list.
		reply := ada.send(general, "Reply", map[string]any{"thread_root_id": public})["id"].(string)
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+public, nil)
		expect(ada, public, secret, http.StatusNotFound, "")
		_, page := a1Main(ada, secret, "")
		if system := c2FindNot(objects(page["items"]), "kind", "message"); system != nil {
			expect(ada, system["id"].(string), general, http.StatusNotFound, "")
		}
		a1Eq(t, "messages", count(), messages+1)
		status, written := ada.c2Forward(reply, secret)
		a1Eq(t, "reply forward", status, http.StatusOK)
		a1Eq(t, "reply forward root", result(written)["thread_root_id"], nil)
		a1Eq(t, "reply forward origin", result(written)["forwarded"].(map[string]any)["message_id"], reply)

		// The same nonce again gives the first copy, and unknown fields are refused.
		path := "/chat/messages/" + reply + "/forward"
		same := map[string]any{"conversation_id": general, "nonce": "same"}
		first := ada.must(http.StatusOK, "POST", path, same)
		again := ada.must(http.StatusOK, "POST", path, same)
		a1Eq(t, "same nonce", result(again)["id"], result(first)["id"])
		if status, _ := ada.call("POST", path, map[string]any{"conversation_id": general, "nonce": "x",
			"body": "mine"}); status < 400 || status > 499 {
			t.Fatalf("an unknown field: status %d", status)
		}
		ada.c2Expect(http.StatusUnprocessableEntity, "", "POST", path, map[string]any{"conversation_id": general,
			"nonce": ""})

		// A nonce of a plain send, or of a forward of another message, is not this forward's.
		plain := ada.send(general, "Plain", map[string]any{"nonce": "plain"})["id"].(string)
		for _, c := range [][2]string{{reply, "plain"}, {plain, "same"}} {
			ada.c2Expect(http.StatusUnprocessableEntity, "validation_failed", "POST", "/chat/messages/"+c[0]+"/forward",
				map[string]any{"conversation_id": general, "nonce": c[1]})
		}

		// The original goes: the same nonce still gives the first copy.
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+reply, nil)
		again = ada.must(http.StatusOK, "POST", path, same)
		a1Eq(t, "same nonce after delete", result(again)["id"], result(first)["id"])
		expect(ada, reply, general, http.StatusNotFound, "")

		// A deleted forward that stays for its replies no longer says where it came from.
		copyID := result(first)["id"].(string)
		ada.send(general, "On the copy", map[string]any{"thread_root_id": copyID})
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+copyID, nil)
		_, page = a1Main(ada, general, "")
		kept := c2Find(objects(page["items"]), "id", copyID)
		if kept == nil {
			t.Fatal("the root is gone")
		}
		a1Eq(t, "deleted", kept["deleted"], true)
		a1Eq(t, "deleted forwarded", kept["forwarded"], nil)
		assertCountersExact(t, database, "the refusals")
	})
}

func c2FindNot(items []map[string]any, field string, value any) map[string]any {
	for _, item := range items {
		if item[field] != value {
			return item
		}
	}
	return nil
}
