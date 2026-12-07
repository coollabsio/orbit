package chat_test

// c2_live_test.go: the live events of custom emoji and stickers.

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

func TestC2ANewOrDeletedEmojiTellsEveryMemberToReadTheListAgain(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		ownerSocket, _ := lvClient(owner)
		adaSocket, _ := lvClient(ada)
		ownerSocket.drain()
		gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff\x3b")
		changed := func(step, eventType string) {
			t.Helper()
			for _, socket := range []*lvSock{ownerSocket, adaSocket} {
				frame := socket.must()
				if frame["topic"] != "chat" ||
					!reflect.DeepEqual(frame["event"], map[string]any{"type": eventType}) {
					t.Fatalf("%s: frame %v, want a chat %s", step, frame, eventType)
				}
			}
		}

		status, emoji := owner.c2AddImage("emoji", "blink", gif)
		a1Eq(t, "emoji", status, http.StatusCreated)
		changed("a new emoji", "emoji.changed")

		owner.c2Expect(http.StatusNoContent, "", "DELETE", "/chat/emoji/"+emoji["id"].(string), nil)
		for _, socket := range []*lvSock{ownerSocket, adaSocket} {
			lvTypes(t, "a deleted emoji", socket.drain(), "chat emoji.changed")
		}

		// A sticker is told the same way.
		status, _ = owner.c2AddImage("stickers", "blink", gif)
		a1Eq(t, "sticker", status, http.StatusCreated)
		changed("a new sticker", "stickers.changed")
	})
}
