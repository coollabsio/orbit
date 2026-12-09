package chat_test

// c2_emoji_test.go: custom emoji and custom stickers: managers add them, members read them,
// and a sticker message outlives its sticker.

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// c2AddImage uploads the image of an emoji or a sticker (kind is the path segment); name goes in the query as
// it is (already URL-encoded).
func (u user) c2AddImage(kind, name string, content []byte) (int, map[string]any) {
	u.w.t.Helper()
	return u.c2Upload(u.w.path("/chat/"+kind+"?name="+name), "image", content)
}

func c2Concat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

// c2ImageLibrary is the shared walk of custom_emoji_are_added_by_managers_and_read_by_members and
// custom_stickers_are_added_by_managers_and_read_by_members.
type c2ImageLibrary struct {
	kind, table, invalid, tooLarge, taken, limitCode string
	maxBytes, limit                                  int
	// createdName is the name asked for, and the name stored for it.
	createdName, storedName string
	// refusedNames are names refused as validation_failed (URL-encoded); takenName is the stored name in
	// another case; freeName is the stored name, free again after the delete.
	refusedNames         []string
	takenName, freeName  string
	listed               []string
	filler               func(index int) string
	reactsWithStoredName bool
}

func c2RunImageLibrary(t *testing.T, database *db.Database, lib c2ImageLibrary) {
	w, owner := c2World(t, database, nil)
	ada := w.c2Join("ada", "member")
	admin := w.c2Join("grace", "admin")
	outsider := w.c2Outsider("mallory")

	// A member does not add one; an admin does.
	status, problem := ada.c2AddImage(lib.kind, "party", c2PNG)
	a1Eq(t, "member adds", status, http.StatusForbidden)
	a1Eq(t, "member adds code", problem["code"], "chat_forbidden")
	status, created := admin.c2AddImage(lib.kind, lib.createdName, c2PNG)
	a1Eq(t, "admin adds", status, http.StatusCreated)
	imageID := created["id"].(string)
	url := w.path("/chat/" + lib.kind + "/" + imageID + "/image")
	a1Eq(t, "name", created["name"], lib.storedName)
	a1Eq(t, "animated", created["animated"], false)
	a1Eq(t, "url", created["url"], url)
	a1Eq(t, "created_by", created["created_by"], admin.id.String())
	if _, ok := created["created_at"].(string); !ok {
		t.Fatalf("created_at %v", created["created_at"])
	}
	status, animated := owner.c2AddImage(lib.kind, "blink", c2GIF)
	a1Eq(t, "gif", status, http.StatusCreated)
	a1Eq(t, "gif animated", animated["animated"], true)

	// What is refused, and with which code.
	tooLarge := c2Concat(c2PNG, make([]byte, lib.maxBytes))
	largest := c2Concat(c2PNG, make([]byte, lib.maxBytes-len(c2PNG)))
	type refusal struct {
		name    string
		content []byte
		status  int
		code    string
	}
	refusals := []refusal{
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`), http.StatusUnprocessableEntity, lib.invalid},
		{"big", tooLarge, http.StatusRequestEntityTooLarge, lib.tooLarge},
	}
	for _, name := range lib.refusedNames {
		refusals = append(refusals, refusal{name, c2PNG, http.StatusUnprocessableEntity, "validation_failed"})
	}
	refusals = append(refusals, refusal{lib.takenName, c2PNG, http.StatusConflict, lib.taken})
	for _, r := range refusals {
		status, problem := admin.c2AddImage(lib.kind, r.name, r.content)
		if status != r.status || problem["code"] != r.code {
			t.Fatalf("%s: status %d, want %d %s: %v", r.name, status, r.status, r.code, problem)
		}
	}
	status, problem = admin.c2AddImage(lib.kind, "largest", largest)
	a1Eq(t, "largest", status, http.StatusCreated)
	largestID := problem["id"].(string)

	// Every member reads the list (by name) and the images.
	listed := ada.list("GET", "/chat/"+lib.kind)
	var names []string
	for _, item := range listed {
		names = append(names, item["name"].(string))
	}
	a1Eq(t, "names", names, lib.listed)
	a1Eq(t, "listed record", listed[2], created)
	status, header, body := ada.c2Get(url)
	a1Eq(t, "image status", status, http.StatusOK)
	a1Eq(t, "content type", header.Get("Content-Type"), "image/png")
	a1Eq(t, "nosniff", header.Get("X-Content-Type-Options"), "nosniff")
	a1Eq(t, "cache", header.Get("Cache-Control"), "private, max-age=31536000, immutable")
	if !bytes.Equal(body, c2PNG) {
		t.Fatalf("image bytes %q", body)
	}
	_, header, _ = ada.c2Get(animated["url"].(string))
	a1Eq(t, "gif type", header.Get("Content-Type"), "image/gif")

	if lib.reactsWithStoredName {
		// An emoji is a reaction by its name.
		message := owner.send(a1General(owner), "hello")["id"].(string)
		reacted := ada.must(http.StatusOK, "PUT", "/chat/messages/"+message+"/reactions/:"+lib.storedName+":", nil)
		a1Eq(t, "reaction", objects(result(reacted)["reactions"])[0]["emoji"], ":"+lib.storedName+":")
	}

	// Somebody who is not in the workspace gets nothing.
	outsider.c2Expect(http.StatusNotFound, "", "GET", "/chat/"+lib.kind, nil)
	status, _, _ = outsider.c2Get(url)
	a1Eq(t, "outsider image", status, http.StatusNotFound)
	status, _ = outsider.c2AddImage(lib.kind, "mine", c2PNG)
	a1Eq(t, "outsider adds", status, http.StatusNotFound)
	outsider.c2Expect(http.StatusNotFound, "", "DELETE", "/chat/"+lib.kind+"/"+imageID, nil)

	// A member does not delete; an admin does, and the image goes with it.
	ada.c2Expect(http.StatusForbidden, "", "DELETE", "/chat/"+lib.kind+"/"+imageID, nil)
	admin.c2Expect(http.StatusNoContent, "", "DELETE", "/chat/"+lib.kind+"/"+imageID, nil)
	admin.c2Expect(http.StatusNotFound, "chat_not_found", "DELETE", "/chat/"+lib.kind+"/"+imageID, nil)
	status, _, _ = ada.c2Get(url)
	a1Eq(t, "deleted image", status, http.StatusNotFound)
	a1Eq(t, "listed after delete", len(ada.list("GET", "/chat/"+lib.kind)), 2)
	// The name is free again.
	status, _ = admin.c2AddImage(lib.kind, lib.freeName, c2PNG)
	a1Eq(t, "name free again", status, http.StatusCreated)

	// A workspace has a limit.
	now := timestamp.Now()
	for index := range lib.limit - 3 {
		c2Exec(t, database, "INSERT INTO "+lib.table+" (id, workspace_id, name, mime_type, bytes, created_by, "+
			"created_at) VALUES ($1, $2, $3, 'image/png', $4, $5, $6)",
			id.New(), w.workspace, lib.filler(index), c2PNG, owner.id, now)
	}
	status, problem = admin.c2AddImage(lib.kind, "one_more", c2PNG)
	a1Eq(t, "over the limit", status, http.StatusConflict)
	a1Eq(t, "limit code", problem["code"], lib.limitCode)
	admin.c2Expect(http.StatusNoContent, "", "DELETE", "/chat/"+lib.kind+"/"+largestID, nil)
	status, _ = admin.c2AddImage(lib.kind, "one_more", c2PNG)
	a1Eq(t, "under the limit", status, http.StatusCreated)
}

func TestC2CustomEmojiAreAddedByManagersAndReadByMembers(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		c2RunImageLibrary(t, database, c2ImageLibrary{
			kind: "emoji", table: "custom_emoji", invalid: "invalid_emoji", tooLarge: "emoji_too_large",
			taken: "emoji_name_taken", limitCode: "emoji_limit_reached", maxBytes: 256 * 1024, limit: 200,
			// The name is stored in lower case.
			createdName: "Party_Parrot2", storedName: "party_parrot2",
			refusedNames: []string{"a", "with-dash", strings.Repeat("a", 33)},
			takenName:    "PARTY_parrot2", freeName: "party_parrot2",
			listed: []string{"blink", "largest", "party_parrot2"},
			filler: func(index int) string { return fmt.Sprintf("filler_%d", index) },
			// An emoji is a reaction by its name.
			reactsWithStoredName: true,
		})
	})
}

func TestC2CustomStickersAreAddedByManagersAndReadByMembers(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		c2RunImageLibrary(t, database, c2ImageLibrary{
			kind: "stickers", table: "custom_stickers", invalid: "invalid_sticker", tooLarge: "sticker_too_large",
			taken: "sticker_name_taken", limitCode: "sticker_limit_reached", maxBytes: 512 * 1024, limit: 100,
			// The name is trimmed and kept as typed.
			createdName: "%20Party%20Parrot!%20", storedName: "Party Parrot!",
			refusedNames: []string{"%20a%20", "new%0Aline", strings.Repeat("a", 31)},
			takenName:    "PARTY%20parrot!", freeName: "party%20parrot!",
			// By name, whatever the case.
			listed: []string{"blink", "largest", "Party Parrot!"},
			filler: func(index int) string { return fmt.Sprintf("filler %d", index) },
		})
	})
}

func TestC2AStickerIsAMessageWithOrWithoutTextAndOutlivesItsSticker(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		general := a1General(owner)
		messages := "/chat/conversations/" + general + "/messages"
		status, sticker := owner.c2AddImage("stickers", "wave", c2PNG)
		a1Eq(t, "sticker", status, http.StatusCreated)
		stickerID := sticker["id"].(string)
		record := map[string]any{"id": stickerID, "name": "wave", "url": sticker["url"]}
		ada.must(http.StatusOK, "POST", "/chat/conversations/"+general+"/read", nil)
		a1Eq(t, "counts before", a1Counts(ada, general), [2]int{0, 0})

		// A sticker alone: the body is empty, and the message is unread for the other member.
		sent := owner.send(general, "", map[string]any{"sticker_id": stickerID})
		alone := sent["id"].(string)
		a1Eq(t, "body", sent["body"], "")
		a1Eq(t, "sticker_id", sent["sticker_id"], stickerID)
		a1Eq(t, "sticker", sent["sticker"], record)
		a1Eq(t, "counts after", a1Counts(ada, general), [2]int{1, 0})

		// A message without a sticker has neither field set, and still needs a body.
		plain := ada.send(general, "hello")
		if value, ok := plain["sticker_id"]; !ok || value != nil {
			t.Fatalf("plain sticker_id %v (present %v)", value, ok)
		}
		if value, ok := plain["sticker"]; !ok || value != nil {
			t.Fatalf("plain sticker %v (present %v)", value, ok)
		}
		for i, body := range []map[string]any{{"body": ""}, {"body": "  ", "sticker_id": nil}} {
			body["nonce"] = fmt.Sprintf("empty%d", i)
			ada.c2Expect(http.StatusUnprocessableEntity, "validation_failed", "POST", messages, body)
		}

		// A sticker that is not one of this workspace, or no id at all.
		ada.c2Expect(http.StatusNotFound, "chat_not_found", "POST", messages,
			map[string]any{"body": "", "sticker_id": id.New().String(), "nonce": "unknown"})
		ada.c2Expect(http.StatusUnprocessableEntity, "validation_failed", "POST", messages,
			map[string]any{"body": "", "sticker_id": "wave", "nonce": "not-an-id"})

		// With text, as a quote and in a thread.
		quoting := ada.send(general, "hi <!channel>", map[string]any{"sticker_id": stickerID, "reply_to_id": alone})
		a1Eq(t, "quoting sticker", quoting["sticker"], record)
		replyTo := quoting["reply_to"].(map[string]any)
		a1Eq(t, "quote id", replyTo["id"], alone)
		a1Eq(t, "quote body", replyTo["body"], "")
		a1Eq(t, "quote sticker", replyTo["sticker"], true)
		reply := ada.send(general, "", map[string]any{"sticker_id": stickerID, "thread_root_id": alone})
		a1Eq(t, "reply sticker", reply["sticker"], record)
		thread := ada.must(http.StatusOK, "GET", "/chat/threads/"+alone, nil)
		root := thread["root"].(map[string]any)
		a1Eq(t, "reply_count", root["reply_count"], float64(1))
		lastReply := root["last_reply"].(map[string]any)
		a1Eq(t, "last reply body", lastReply["body"], "")
		a1Eq(t, "last reply sticker", lastReply["sticker"], true)
		a1Eq(t, "thread item sticker", objects(thread["items"])[0]["sticker"], record)

		// An edit changes the text and never the sticker; a sticker alone gets no empty body again.
		edit := "/chat/messages/" + alone
		owner.c2Expect(http.StatusUnprocessableEntity, "", "PATCH", edit, map[string]any{"body": " "})
		edited := result(owner.must(http.StatusOK, "PATCH", edit, map[string]any{"body": "waving"}))
		a1Eq(t, "edited body", edited["body"], "waving")
		a1Eq(t, "edited sticker", edited["sticker"], record)
		found := ada.must(http.StatusOK, "GET", "/chat/search?query=waving", nil)
		a1Eq(t, "search", len(objects(found["items"])), 1)

		// A forward keeps the sticker.
		target := ada.channel("target", "private")
		status, forward := ada.c2Forward(alone, target)
		a1Eq(t, "forward", status, http.StatusOK)
		forwardID := result(forward)["id"].(string)
		a1Eq(t, "forward sticker_id", result(forward)["sticker_id"], stickerID)
		a1Eq(t, "forward sticker", result(forward)["sticker"], record)
		a1Eq(t, "forward origin", result(forward)["forwarded"].(map[string]any)["message_id"], alone)

		// After the sticker is deleted, its messages keep the id and have no sticker.
		owner.c2Expect(http.StatusNoContent, "", "DELETE", "/chat/stickers/"+stickerID, nil)
		find := func(conversation, messageID string) map[string]any {
			t.Helper()
			_, page := a1Main(ada, conversation, "")
			found := c2Find(objects(page["items"]), "id", messageID)
			if found == nil {
				t.Fatalf("%s is not listed", messageID)
			}
			return found
		}
		message := find(general, alone)
		a1Eq(t, "kept sticker_id", message["sticker_id"], stickerID)
		a1Eq(t, "kept sticker", message["sticker"], nil)
		copied := find(target, forwardID)
		a1Eq(t, "copy sticker_id", copied["sticker_id"], stickerID)
		a1Eq(t, "copy sticker", copied["sticker"], nil)
		// A forward of it now copies the id alone.
		status, again := ada.c2Forward(alone, target)
		a1Eq(t, "forward again", status, http.StatusOK)
		a1Eq(t, "again sticker_id", result(again)["sticker_id"], stickerID)
		a1Eq(t, "again sticker", result(again)["sticker"], nil)
		// The sticker is gone for a new message.
		ada.c2Expect(http.StatusNotFound, "", "POST", messages,
			map[string]any{"body": "", "sticker_id": stickerID, "nonce": "gone"})
		assertCountersExact(t, database, "stickers")
	})
}
