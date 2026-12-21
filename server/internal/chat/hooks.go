package chat

// hooks.go: the call from the chat core into push.

import (
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// PushChatMessage sends push notifications for a new message (send, forward and an
// integration's post). The push package sets it in its mount.
var PushChatMessage = func(database *db.Database, message *MessageRecord) {}

// PushHeld sends to the user's other devices the notifications a tab of the session got after the user left it
// (the "event" of each "notify" signal). The push package sets it in its mount.
var PushHeld = func(database *db.Database, userID, sessionID id.ID, events []json.RawMessage) {}
