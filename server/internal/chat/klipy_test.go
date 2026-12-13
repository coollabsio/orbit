package chat_test

// klipy_test.go: GIFs and stickers from KLIPY: a message carries one, and members search them through Orbit with
// the key that the root user saved.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/klipy"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

// gifMedia is a GIF from KLIPY, as the composer sends it.
func gifMedia(url string) map[string]any {
	return map[string]any{"kind": "gif", "url": url, "width": 320, "height": 180, "title": " Happy cat "}
}

func TestAMessageCanCarryAKlipyGifThatForwardsQuotesAndDeletesWithIt(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		general := a1General(owner)
		messages := "/chat/conversations/" + general + "/messages"
		url := "https://static.klipy.com/ii/happy-cat.webp"

		// A GIF alone needs no text.
		sent := ada.send(general, "", map[string]any{"media": gifMedia(url)})
		gif := sent["id"].(string)
		media := map[string]any{"kind": "gif", "url": url, "width": float64(320), "height": float64(180),
			"title": "Happy cat"}
		a1Eq(t, "sent media", sent["media"], media)
		a1Eq(t, "sent body", sent["body"], "")
		var listed map[string]any
		for _, message := range objects(owner.must(http.StatusOK, "GET", messages, nil)["items"]) {
			if message["id"] == gif {
				listed = message
			}
		}
		a1Eq(t, "listed media", listed["media"], media)
		// A message without media has the field, null.
		plain := ada.send(general, "hi")
		if value, ok := plain["media"]; !ok || value != nil {
			t.Fatalf("plain media %v (present %v)", value, ok)
		}

		// Only https images on klipy.com and its subdomains, with a sane size and title.
		nonce := 0
		post := func(body map[string]any) (int, map[string]any) {
			nonce++
			body["nonce"] = "media-" + string(rune('a'+nonce))
			status, answer := ada.call("POST", messages, body)
			object, _ := answer.(map[string]any)
			return status, object
		}
		for _, bad := range []map[string]any{
			gifMedia("https://evil.com/x.gif"),
			gifMedia("https://klipy.com.evil.com/x.gif"),
			gifMedia("http://static.klipy.com/x.gif"),
			gifMedia("https://user:secret@static.klipy.com/x.gif"),
			gifMedia("https://static.klipy.com:8443/x.gif"),
			{"kind": "gif", "url": url, "width": 0, "height": 180},
			{"kind": "gif", "url": url, "width": 320, "height": 5000},
			{"kind": "gif", "url": url, "width": 320, "height": 180, "title": strings.Repeat("a", 201)},
			// Postgres text refuses NUL: a 422, not a 500.
			{"kind": "gif", "url": url, "width": 320, "height": 180, "title": "cat\x00"},
		} {
			status, problem := post(map[string]any{"body": "", "media": bad})
			if status != http.StatusUnprocessableEntity || problem["code"] != "validation_failed" {
				t.Fatalf("%v: %d %v", bad, status, problem)
			}
		}
		for _, bad := range []map[string]any{
			{"kind": "video", "url": url, "width": 320, "height": 180},
			{"kind": "gif", "url": url, "width": 320},
			{"kind": "gif", "url": url, "width": 320, "height": 180, "extra": 1},
		} {
			if status, problem := post(map[string]any{"body": "", "media": bad}); status != http.StatusBadRequest {
				t.Fatalf("%v: %d %v", bad, status, problem)
			}
		}
		// Media does not go with a custom sticker.
		status, sticker := owner.c2AddImage("stickers", "wave", c2PNG)
		a1Eq(t, "sticker", status, http.StatusCreated)
		status, problem := post(map[string]any{"body": "", "media": gifMedia(url), "sticker_id": sticker["id"]})
		if status != http.StatusUnprocessableEntity || problem["code"] != "validation_failed" {
			t.Fatalf("with a sticker: %d %v", status, problem)
		}

		// A quote and a thread preview say what the message has.
		quoting := owner.send(general, "lol", map[string]any{"reply_to_id": gif})
		replyTo := quoting["reply_to"].(map[string]any)
		a1Eq(t, "quote gif", replyTo["gif"], true)
		a1Eq(t, "quote sticker", replyTo["sticker"], false)
		root := owner.send(general, "thread")["id"].(string)
		ada.send(general, "", map[string]any{"thread_root_id": root, "media": map[string]any{
			"kind": "sticker", "url": "https://static.klipy.com/st.webp", "width": 128, "height": 128}})
		thread := ada.must(http.StatusOK, "GET", "/chat/threads/"+root, nil)
		lastReply := thread["root"].(map[string]any)["last_reply"].(map[string]any)
		a1Eq(t, "last reply sticker", lastReply["sticker"], true)
		a1Eq(t, "last reply gif", lastReply["gif"], false)
		reply := objects(thread["items"])[0]["media"].(map[string]any)
		a1Eq(t, "reply media kind", reply["kind"], "sticker")
		a1Eq(t, "reply media title", reply["title"], "")

		// A forward copies the GIF; an edit keeps it.
		target := ada.channel("target", "private")
		forward := result(ada.must(http.StatusOK, "POST", "/chat/messages/"+gif+"/forward",
			map[string]any{"conversation_id": target, "nonce": "forward-1"}))
		a1Eq(t, "forward media", forward["media"], media)
		edited := result(ada.must(http.StatusOK, "PATCH", "/chat/messages/"+gif, map[string]any{"body": "so happy"}))
		a1Eq(t, "edited media", edited["media"], media)

		// A deleted root with replies stays in the list without its media, and its row forgets the URL.
		owner.send(general, "nice", map[string]any{"thread_root_id": gif})
		ada.must(http.StatusOK, "DELETE", "/chat/messages/"+gif, nil)
		thread = ada.must(http.StatusOK, "GET", "/chat/threads/"+gif, nil)
		deleted := thread["root"].(map[string]any)
		a1Eq(t, "deleted", deleted["deleted"], true)
		if value, ok := deleted["media"]; !ok || value != nil {
			t.Fatalf("deleted media %v (present %v)", value, ok)
		}
		var kind, stored *string
		if err := database.Pool().QueryRow("SELECT media_kind, media_url FROM chat_messages WHERE id = $1", gif).
			Scan(&kind, &stored); err != nil {
			t.Fatal(err)
		}
		if kind != nil || stored != nil {
			t.Fatalf("stored %v %v", kind, stored)
		}
		// The quote of a deleted message is gone with it.
		for _, message := range objects(ada.must(http.StatusOK, "GET", messages, nil)["items"]) {
			if message["id"] == quoting["id"] && message["reply_to"] != nil {
				t.Fatalf("quote %v", message["reply_to"])
			}
		}
	})
}

func TestMembersSearchKlipyWithTheSavedKey(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		var paths []string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			if strings.Contains(r.URL.Path, "/down/") {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"has_next": true, "data": []any{
				map[string]any{"id": 1, "title": "Cat", "file": map[string]any{
					"md": map[string]any{"webp": map[string]any{"url": "https://static.klipy.com/md.webp",
						"width": 320, "height": 180, "size": 1000}},
				}},
			}}})
		}))
		defer upstream.Close()
		appKey := &[32]byte{7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7, 7}
		w, owner := c2World(t, database, func(s *chat.Services) {
			s.Klipy = klipy.NewWithClient(upstream.URL, upstream.Client())
		})
		ada := w.c2Join("ada", "member")
		saveKey := func(key string) {
			var sealed any
			if key != "" {
				var err error
				if sealed, err = secretbox.EncryptSecret(appKey, key); err != nil {
					t.Fatal(err)
				}
			}
			c2Exec(t, database, "UPDATE instance_settings SET klipy_api_key = $1 WHERE id = 1", sealed)
		}

		a1Eq(t, "status off", ada.must(http.StatusOK, "GET", "/chat/klipy", nil), map[string]any{"enabled": false})
		status, problem := ada.call("GET", "/chat/klipy/gifs?q=cat", nil)
		if status != http.StatusNotFound || problem.(map[string]any)["code"] != "klipy_not_configured" {
			t.Fatalf("%d %v", status, problem)
		}
		status, problem = ada.call("GET", "/chat/klipy/clips", nil)
		if status != http.StatusNotFound || problem.(map[string]any)["code"] != "chat_not_found" {
			t.Fatalf("%d %v", status, problem)
		}

		saveKey("klipy-key")
		a1Eq(t, "status on", ada.must(http.StatusOK, "GET", "/chat/klipy", nil), map[string]any{"enabled": true})
		page := owner.must(http.StatusOK, "GET", "/chat/klipy/stickers?q=%20cat%20&page=99", nil)
		a1Eq(t, "has next", page["has_next"], true)
		item := objects(page["items"])[0]
		a1Eq(t, "item kind", item["kind"], "sticker")
		a1Eq(t, "item full", item["full"], map[string]any{"url": "https://static.klipy.com/md.webp",
			"width": float64(320), "height": float64(180)})
		a1Eq(t, "upstream path", paths[len(paths)-1], "/klipy-key/stickers/search")
		status, problem = ada.call("GET", "/chat/klipy/gifs?q="+strings.Repeat("a", 101), nil)
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("%d %v", status, problem)
		}
		// An outsider of the workspace learns nothing.
		if status, _ := w.c2Outsider("outsider").call("GET", "/chat/klipy", nil); status != http.StatusNotFound {
			t.Fatalf("outsider %d", status)
		}

		// KLIPY down: a 502 that does not name the key.
		saveKey("down")
		status, problem = ada.call("GET", "/chat/klipy/gifs", nil)
		if status != http.StatusBadGateway || problem.(map[string]any)["code"] != "klipy_unavailable" {
			t.Fatalf("%d %v", status, problem)
		}

		// A key sealed under another app key cannot be read: GIFs are off.
		sealed, _ := secretbox.EncryptSecret(&[32]byte{9}, "other")
		c2Exec(t, database, "UPDATE instance_settings SET klipy_api_key = $1 WHERE id = 1", sealed)
		a1Eq(t, "status unreadable", ada.must(http.StatusOK, "GET", "/chat/klipy", nil),
			map[string]any{"enabled": false})
	})
}
