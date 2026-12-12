package chat_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// "Save to Drive" checks a chat file as its download does: its uploader until a message takes it, then the
// readers of the conversation.
func TestAuthorizeFileFollowsTheDownload(t *testing.T) {
	c2Each(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		w, owner := c2World(t, database, nil)
		ada := w.c2Join("ada", "member")
		bob := w.c2Join("bob", "member")
		store := chat.NewStore(database)
		secret := owner.channel("secret", "private", ada)
		file := ada.c2File("plan.png", c2PNG)
		fileID := id.MustParse(file["id"].(string))
		refused := func(name string, actor, workspace, fileID id.ID) {
			t.Helper()
			if _, err := store.AuthorizeFile(ctx, workspace, actor, fileID); !errors.Is(err, chat.ErrNotFound) {
				t.Errorf("%s: %v", name, err)
			}
		}

		attachment, err := store.AuthorizeFile(ctx, w.workspace, ada.id, fileID)
		if err != nil || attachment.DisplayName != "plan.png" || attachment.MediaType != "image/png" ||
			attachment.StorageKey == "" || attachment.Deleted {
			t.Fatalf("%+v %v", attachment, err)
		}
		refused("another member before the message", owner.id, w.workspace, fileID)

		ada.must(http.StatusOK, "POST", "/chat/conversations/"+secret+"/messages",
			map[string]any{"body": "", "nonce": "drive", "file_ids": []any{file["id"]}})
		if _, err := store.AuthorizeFile(ctx, w.workspace, owner.id, fileID); err != nil {
			t.Fatalf("a member of the conversation: %v", err)
		}
		refused("a member outside the conversation", bob.id, w.workspace, fileID)
		refused("another workspace", ada.id, id.New(), fileID)
		refused("an unknown file", ada.id, w.workspace, id.New())
	})
}
