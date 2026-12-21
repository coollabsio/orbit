package chat

// hooks.go: the calls from the chat core into push.

import (
	"context"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// PushChatMessage sends push notifications for a new message (send, forward and an
// integration's post). The push package sets it in its mount.
var PushChatMessage = func(database *db.Database, message *MessageRecord) {}

// RingCall rings the invitees of a new DM call. For each invitee it calls ring once, with system: the user's
// iPhones ring (the in-app ring then stays quiet on them); chat sends that as call.ring to the user's tabs. The
// app's own ring goes first and the pushes after it. The push package sets it in its mount; without it every
// invitee gets the in-app ring only.
var RingCall = func(ctx context.Context, database *db.Database, workspaceID id.ID, call CallRecord, invitees []id.ID,
	ring func(userID id.ID, system bool)) {
	for _, userID := range invitees {
		ring(userID, false)
	}
}

// StopRing ends the ring of a call on the user's phones and browsers (the tabs get call.ring.stop from chat).
// exceptSession is the session whose write ended it: its phone ended its call screen itself.
var StopRing = func(ctx context.Context, database *db.Database, workspaceID, callID, userID id.ID,
	exceptSession *id.ID) {
}

// CheckRingToken is whether token is the decline token that the ring push of callID gave userID's phones (an
// Android phone declines from its call screen without a session). The push package sets it in its mount; without
// it no token declines.
var CheckRingToken = func(database *db.Database, callID, userID id.ID, token string) bool { return false }

// PushHeld sends to the user's other devices the notifications a tab of the session got after the user left it
// (the "event" of each "notify" signal). The push package sets it in its mount.
var PushHeld = func(database *db.Database, userID, sessionID id.ID, events []json.RawMessage) {}
