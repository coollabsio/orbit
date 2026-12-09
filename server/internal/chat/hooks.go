package chat

// hooks.go: the call from the chat core into push.

import (
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// PushChatMessage sends push notifications for a new message (send, forward and an
// integration's post). The push package sets it in its mount.
var PushChatMessage = func(database *db.Database, message *MessageRecord) {}
